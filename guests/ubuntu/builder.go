// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmm/firecracker"
)

// Builder builds an Ubuntu Linux guest VM image (kernel, EFI kernel, and
// component-assembled ext4 + swap tail -> qcow2) using a parallel buildy DAG.
type Builder struct {
	opts       Options
	components []Component
}

// New returns an Ubuntu Builder with no components registered.
// Call [Builder.AddComponent] to attach exactly the components your policy
// requires (or use [NewDefault] for the standalone generic set).
func New(opts Options) *Builder {
	return &Builder{opts: opts.normalized()}
}

// NewDefault returns an Ubuntu Builder pre-populated via [Builder.AddComponent]
// with the standard generic components (CIGocacher, GoModFS, GoPickGo, GoSDK,
// and GHRunner without repo-specific action archives).
func NewDefault(opts Options) *Builder {
	b := New(opts)
	b.AddComponent(CIGocacher())
	b.AddComponent(GoModFS(DefaultGoModFSVersion))
	b.AddComponent(GoPickGo(DefaultGoPickGoVersion))
	b.AddComponent(GoSDK())
	b.AddComponent(GHRunner(GHRunnerConfig{}))
	return b
}

// AddComponent dynamically registers c into this Ubuntu image's buildy DAG,
// parallel extraction, and rootfs finalization.
func (ub *Builder) AddComponent(c Component) {
	ub.components = append(ub.components, c)
}

// Components returns the registered components in registration order.
func (ub *Builder) Components() []Component {
	out := make([]Component, len(ub.components))
	copy(out, ub.components)
	return out
}

// Spec implements [ostopia.Builder].
func (ub *Builder) Spec() image.Spec { return ub.opts.ImageSpec() }

// Aliases implements [ostopia.Builder].
func (ub *Builder) Aliases() []string { return ub.opts.Aliases }

// Desc implements [ostopia.Builder].
func (ub *Builder) Desc() string {
	return fmt.Sprintf("Ubuntu %s (%s) %s Linux kernel + modular component rootfs",
		ub.opts.Version, ub.opts.Codename, ub.opts.Arch)
}

// Register implements [ostopia.Builder].
func (ub *Builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	spec := ub.Spec()
	workDir := filepath.Join(cfg.OutputRoot, ".work", spec.ID())
	compDir := filepath.Join(workDir, "components")
	env := &Env{
		Spec:          spec,
		Config:        cfg,
		WorkDir:       workDir,
		ComponentsDir: compDir,
	}

	kernelPath := filepath.Join(workDir, "kernel")
	kernelEFIPath := filepath.Join(workDir, "kernel.efi")
	rootfsPath := filepath.Join(workDir, "rootfs.ext4")
	debCacheDir := filepath.Join(cfg.CacheRoot, "debs-"+ub.opts.Codename+"-"+ub.opts.Arch)

	kernelBuildImg := "ostopia-kernel-" + spec.ID() + ":latest"
	rootfsEnvImg := "ostopia-rootfs-env-" + ub.opts.Arch + ":latest"
	rootfsBaseImg := "ostopia-rootfs-base-" + spec.ID() + ":latest"

	// Resolve kernel version and signed sha256sums.asc once per run so HashFunc
	// and Docker build see the exact same CDN snapshot.
	var (
		kernelOnce sync.Once
		kernelVer  string
		kernelSums []byte
		kernelErr  error
	)
	resolveKernel := func(ctx context.Context) (string, []byte, error) {
		kernelOnce.Do(func() {
			series := cfg.ExtraOr("kernel-series", ub.opts.KernelSeries)
			pinned := cfg.ExtraOr("kernel-version", ub.opts.KernelVersion)
			kernelVer, kernelSums, kernelErr = resolveKernelRelease(ctx, series, pinned)
		})
		return kernelVer, kernelSums, kernelErr
	}

	var kernelCache buildy.Cache
	if cfg.ECRRepo != "" {
		kernelCache = buildy.NewDockerBuildxCache(buildy.DockerBuildxCacheConfig{
			ECRRepo:   cfg.ECRRepo,
			AWSRegion: cfg.S3Region,
			CacheTag:  "kernel-buildcache-" + ub.opts.Arch,
		})
	}
	kernelConfigPath := "assets/kernel-config-" + ub.opts.Arch
	if _, err := fs.Stat(assetsFS, kernelConfigPath); err != nil {
		return fmt.Errorf("no embedded kernel config for arch %q (%s): %w", ub.opts.Arch, kernelConfigPath, err)
	}
	kernelAddArchPath := "assets/kernel-config-additions-" + ub.opts.Arch
	if _, err := fs.Stat(assetsFS, kernelAddArchPath); err != nil {
		return fmt.Errorf("no embedded kernel config additions for arch %q (%s): %w", ub.opts.Arch, kernelAddArchPath, err)
	}

	b.Target("kernel", &buildy.Target{
		Desc: "Build Linux guest kernel and EFI-stub kernel (" + ub.opts.Arch + ")",
		Inputs: buildy.Inputs{
			DockerContext: map[string]buildy.ContextSource{
				"Dockerfile":                   buildy.EmbedFileSource(assetsFS, "assets/Dockerfile.kernel"),
				"kernel-config":                buildy.EmbedFileSource(assetsFS, kernelConfigPath),
				"kernel-config-additions":      buildy.EmbedFileSource(assetsFS, "assets/kernel-config-additions"),
				"kernel-config-additions-arch": buildy.EmbedFileSource(assetsFS, kernelAddArchPath),
				"kernel.org-autosigner.asc":    buildy.EmbedFileSource(assetsFS, "assets/kernel.org-autosigner.asc"),
			},
			HashFunc: func(ctx context.Context, w io.Writer) error {
				ver, _, err := resolveKernel(ctx)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "kernel=%s arch=%s\n", ver, ub.opts.Arch)
				return err
			},
		},
		Output: buildy.FileOutput(kernelPath),
		Cache:  kernelCache,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			ver, sums, err := resolveKernel(ctx)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(tc.DockerContextDir, "sha256sums.asc"), sums, 0644); err != nil {
				return err
			}
			if cfg.Buildy.UseCache && cfg.ECRRepo != "" {
				if err := buildy.EnsureECRLogin(ctx, cfg.ECRRepo, cfg.S3Region); err != nil {
					return err
				}
			}
			args := []string{
				"buildx", "build",
				"--platform", "linux/" + ub.opts.Arch,
				"--tag", kernelBuildImg,
				"--load",
				"--build-arg", "KERNEL_SOURCE_VERSION=" + ver,
				"--build-arg", "KERNEL_ARCH=" + ub.opts.Arch,
			}
			args = append(args, buildy.CacheFromArgs(tc.CacheVars)...)
			if ct := tc.CacheVars["CACHE_TO"]; ct != "" {
				args = append(args, ct)
			}
			args = append(args, tc.DockerContextDir)
			if err := tc.Command(ctx, "docker", args...); err != nil {
				return err
			}
			if err := os.MkdirAll(workDir, 0755); err != nil {
				return err
			}
			cid, err := tc.CommandOutput(ctx, "docker", "create", kernelBuildImg, "/nonexistent")
			if err != nil {
				return err
			}
			defer func() { _ = exec.Command("docker", "rm", cid).Run() }()
			if err := tc.Command(ctx, "docker", "cp", cid+":/root/kernel", kernelPath); err != nil {
				return err
			}
			return tc.Command(ctx, "docker", "cp", cid+":/root/kernel.efi", kernelEFIPath)
		},
	})

	b.Target("rootfs-docker-env", &buildy.Target{
		Desc: "Build lightweight Docker environment for Ubuntu debootstrap",
		Inputs: buildy.Inputs{
			DockerContext: map[string]buildy.ContextSource{
				"Dockerfile": buildy.EmbedFileSource(assetsFS, "assets/Dockerfile.rootfs"),
			},
			HashFunc: func(_ context.Context, w io.Writer) error {
				_, err := fmt.Fprintf(w, "arch=%s\n", ub.opts.Arch)
				return err
			},
		},
		Output: buildy.DockerOutput(rootfsEnvImg),
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return tc.Command(ctx, "docker", "buildx", "build",
				"--platform", "linux/"+ub.opts.Arch,
				"--tag", rootfsEnvImg,
				"--load", tc.DockerContextDir)
		},
	})

	var baseCache buildy.Cache
	if cfg.ECRRepo != "" {
		basePrefix := "component-rootfs-base-" + ub.opts.Codename + "-" + ub.opts.Arch
		baseCache = buildy.NewECRCache(buildy.ECRCacheConfig{
			ECRRepo:    cfg.ECRRepo,
			AWSRegion:  cfg.S3Region,
			LocalImage: rootfsBaseImg,
			TagPrefix:  basePrefix,
			S3Bucket:   cfg.S3Bucket,
			S3KMSKeyID: cfg.S3KMSKey,
		})
	}
	b.Target("rootfs-base", &buildy.Target{
		Desc: fmt.Sprintf("Build Ubuntu %s (%s) base rootfs Docker image", ub.opts.Version, ub.opts.Arch),
		Deps: []string{"rootfs-docker-env"},
		Inputs: buildy.Inputs{
			Embed: []buildy.EmbedInput{{
				FS:    assetsFS,
				Paths: []string{"assets/base.sh", "assets/provision.sh"},
			}},
			HashFunc: func(ctx context.Context, w io.Writer) error {
				idx, err := fetchUbuntuSecurityIndex(ctx, ub.opts.Codename, ub.opts.Arch)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "codename=%s arch=%s\n%s", ub.opts.Codename, ub.opts.Arch, idx)
				return err
			},
		},
		Output: buildy.DockerOutput(rootfsBaseImg),
		Cache:  baseCache,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := os.MkdirAll(debCacheDir, 0755); err != nil {
				return err
			}
			scriptsDir, err := extractAssetsToTemp([]string{"assets/base.sh", "assets/provision.sh"})
			if err != nil {
				return err
			}
			defer os.RemoveAll(scriptsDir)

			containerName := "rootfs-base-build-" + spec.ID()
			_ = exec.Command("docker", "rm", "-f", containerName).Run()
			err = tc.Command(ctx, "docker", "run", "--privileged", "--name", containerName,
				"--platform", "linux/"+ub.opts.Arch,
				"-e", "UBUNTU_CODENAME="+ub.opts.Codename,
				"-e", "UBUNTU_ARCH="+ub.opts.Arch,
				"--tmpfs", "/tmp",
				"--tmpfs", "/run",
				"--tmpfs", "/scratch:exec,dev,size=8G",
				"-v", scriptsDir+":/scripts:ro",
				"-v", debCacheDir+":/deb-cache",
				rootfsEnvImg,
				"/bin/bash", "/scripts/base.sh")
			if err != nil {
				_ = exec.Command("docker", "rm", "-f", containerName).Run()
				return err
			}
			if err := tc.Command(ctx, "docker", "commit", containerName, rootfsBaseImg); err != nil {
				_ = exec.Command("docker", "rm", "-f", containerName).Run()
				return err
			}
			return tc.Command(ctx, "docker", "rm", containerName)
		},
	})

	ext4Deps := []string{"rootfs-base"}
	for _, comp := range ub.components {
		tName, err := comp.Register(b, env)
		if err != nil {
			return fmt.Errorf("registering component %q: %w", comp.Name(), err)
		}
		ext4Deps = append(ext4Deps, tName)
	}

	b.Target("ext4-img", &buildy.Target{
		Desc:   fmt.Sprintf("Assemble %dG sparse ext4 rootfs (+ %dG swap tail) from base and %d components", ub.opts.Ext4GiB, ub.opts.SwapGiB, len(ub.components)),
		Deps:   ext4Deps,
		Output: buildy.FileOutput(rootfsPath),
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return assembleExt4(ctx, env, tc, ub.opts, rootfsBaseImg, rootfsPath, ub.components)
		},
	})

	b.Target("ensure-qemu-img", &buildy.Target{
		Desc:      "Ensure qemu-img is installed on PATH",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return ostopia.EnsureBins(ctx, []string{"qemu-img"}, tc.Logf)
		},
	})

	var minted *ostopia.VersionDir
	b.Target("build", &buildy.Target{
		Desc:      "Package kernel, kernel.efi, disk.qcow2, and manifest.json into a fresh version dir",
		Deps:      []string{"kernel", "ext4-img", "ensure-qemu-img"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			ver, _, err := resolveKernel(ctx)
			if err != nil {
				return err
			}
			vd, err := ostopia.MintVersionDir(cfg, spec)
			if err != nil {
				return err
			}
			minted = vd
			tc.Logf("packaging %s image into %s", spec.ID(), vd.Dir)
			if err := copyFileSimple(kernelPath, filepath.Join(vd.Dir, "kernel")); err != nil {
				return err
			}
			if err := copyFileSimple(kernelEFIPath, filepath.Join(vd.Dir, "kernel.efi")); err != nil {
				return err
			}
			if err := tc.Command(ctx, "qemu-img", "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "compression_type=zstd", rootfsPath, filepath.Join(vd.Dir, "disk.qcow2")); err != nil {
				return err
			}
			_, err = ostopia.WriteManifest(vd, ostopia.ManifestSpec{
				Spec:          spec,
				Hypervisor:    ub.opts.Hypervisor,
				DiskFile:      "disk.qcow2",
				KernelFile:    "kernel",
				EFIKernelFile: "kernel.efi",
				KernelVersion: ver,
			})
			return err
		},
	})

	pushDeps := []string{"build"}
	if ub.opts.EnsureFirecrackerInS3 {
		b.Target("ensure-firecracker", &buildy.Target{
			Desc:      "Ensure pinned Firecracker binary is present in S3",
			AlwaysRun: true,
			Run: func(ctx context.Context, tc *buildy.TargetContext) error {
				return ostopia.EnsureFirecrackerInS3(ctx, cfg, firecracker.S3Key, firecracker.ReleaseURL, firecracker.TarballBinaryPath, firecracker.SHA256, tc.Logf)
			},
		})
		pushDeps = append(pushDeps, "ensure-firecracker")
	}

	b.Target("push", &buildy.Target{
		Desc:      fmt.Sprintf("Package, record boot extents, and upload %s image to S3", spec.ID()),
		Deps:      pushDeps,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no packaged Ubuntu version dir available to push")
			}
			ver, _, err := resolveKernel(ctx)
			if err != nil {
				return err
			}
			mSpec := ostopia.ManifestSpec{
				Spec:          spec,
				Hypervisor:    ub.opts.Hypervisor,
				DiskFile:      "disk.qcow2",
				KernelFile:    "kernel",
				EFIKernelFile: "kernel.efi",
				KernelVersion: ver,
			}
			return ostopia.Publish(ctx, cfg, minted, mSpec, []string{"kernel", "kernel.efi", "disk.qcow2"}, tc.Logf)
		},
	})

	return nil
}

func resolveKernelRelease(ctx context.Context, series, pinned string) (string, []byte, error) {
	major, _, _ := strings.Cut(series, ".")
	url := fmt.Sprintf("https://cdn.kernel.org/pub/linux/kernel/v%s.x/sha256sums.asc", major)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("fetching %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("fetching %s: %s", url, resp.Status)
	}
	sums, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}
	if pinned != "" {
		return pinned, sums, nil
	}
	ver, err := latestKernelInSums(sums, series)
	if err != nil {
		return "", nil, err
	}
	return ver, sums, nil
}

func latestKernelInSums(sums []byte, series string) (string, error) {
	re := regexp.MustCompile(`linux-(` + regexp.QuoteMeta(series) + `(?:\.[0-9]+)?)\.tar\.xz`)
	matches := re.FindAllSubmatch(sums, -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("no Linux %s release found in kernel.org sha256sums.asc", series)
	}
	var vers []string
	for _, m := range matches {
		vers = append(vers, string(m[1]))
	}
	slices.SortFunc(vers, compareVersionStrings)
	return vers[len(vers)-1], nil
}

func compareVersionStrings(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := max(len(pa), len(pb))
	for i := range n {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func fetchUbuntuSecurityIndex(ctx context.Context, codename, arch string) (string, error) {
	host := "https://security.ubuntu.com/ubuntu"
	if arch != "amd64" && arch != "i386" {
		host = "https://ports.ubuntu.com/ubuntu-ports"
	}
	url := fmt.Sprintf("%s/dists/%s-security/InRelease", host, codename)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetching %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	re := regexp.MustCompile(` (main|universe)/binary-` + regexp.QuoteMeta(arch) + `/Packages$`)
	var lines []string
	for line := range strings.SplitSeq(string(b), "\n") {
		if re.MatchString(line) {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return "", fmt.Errorf("%s contained no %s Packages entries", url, arch)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func extractAssetsToTemp(paths []string) (string, error) {
	dir, err := os.MkdirTemp("", "ostopia-ubuntu-assets-*")
	if err != nil {
		return "", err
	}
	for _, p := range paths {
		data, err := fs.ReadFile(assetsFS, p)
		if err != nil {
			os.RemoveAll(dir)
			return "", err
		}
		dst := filepath.Join(dir, filepath.Base(p))
		mode := fs.FileMode(0644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0755
		}
		if err := os.WriteFile(dst, data, mode); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

func copyFileSimple(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
