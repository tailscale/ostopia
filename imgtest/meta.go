// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/ostopia/vmm/qemu"
)

var (
	hostMetaOnce sync.Once
	cachedHost   string
	cachedHostOS string
	cachedOStRev string

	vmmMetaMu    sync.Mutex
	vmmMetaCache = map[string]vmmMeta{}
)

type vmmMeta struct {
	VMM        string
	Version    string
	Commit     string
	CommitTime time.Time
	Dirty      bool
}

var (
	qemuVersionRE = regexp.MustCompile(`version\s+([0-9]+\.[0-9]+(?:\.[0-9]+)*)`)
	thvCommitRE   = regexp.MustCompile(`-g([0-9a-f]{6,40})`)
	fcVersionRE   = regexp.MustCompile(`Firecracker\s+v?([0-9]+\.[0-9]+(?:\.[0-9]+)*)`)
)

func initHostMeta() {
	hostMetaOnce.Do(func() {
		if h, err := os.Hostname(); err == nil {
			if before, _, ok := strings.Cut(h, "."); ok {
				h = before
			}
			cachedHost = h
		}
		cachedHostOS = detectHostOSVersion()
		cachedOStRev = detectOStopiaCommit()
	})
}

func detectHostOSVersion() string {
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/etc/os-release")
		if err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
					return strings.Trim(v, `"'`)
				}
			}
		}
		return "Linux"
	case "darwin":
		if out, err := exec.Command("sw_vers", "-productVersion").Output(); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				return "macOS " + v
			}
		}
		return "macOS"
	case "windows":
		if out, err := exec.Command("cmd", "/c", "ver").Output(); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				return v
			}
		}
		return "Windows"
	default:
		return runtime.GOOS
	}
}

func detectOStopiaCommit() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		var rev string
		var dirty bool
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if len(rev) > 10 {
			rev = rev[:10]
		}
		if rev != "" {
			if dirty {
				return rev + "-dirty"
			}
			return rev
		}
	}
	if out, err := exec.Command("git", "rev-parse", "--short=10", "HEAD").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func detectAccel(spec image.Spec, be vmboot.Backend) string {
	switch be {
	case vmboot.BackendTHVNitro:
		return "nitro"
	case vmboot.BackendFirecracker:
		return "kvm"
	case vmboot.BackendMantsana:
		return "vz"
	case vmboot.BackendTHVKVM:
		switch runtime.GOOS {
		case "windows":
			return "whpx"
		case "darwin":
			if spec.OS == "macos" {
				return "vz"
			}
			return "hvf"
		default:
			return "kvm"
		}
	case vmboot.BackendQEMU:
		_, machine, _ := qemu.BootDefaultsForArch(spec.Arch)
		if strings.Contains(machine, "accel=kvm") {
			return "kvm"
		}
		if strings.Contains(machine, "accel=hvf") {
			if vmboot.NeedsTCGOnDarwinHVF(spec) {
				return "tcg"
			}
			return "hvf"
		}
		if strings.Contains(machine, "accel=whpx") {
			return "whpx"
		}
		return "tcg"
	default:
		return ""
	}
}

func resolveVMMMeta(spec image.Spec, be vmboot.Backend, opts Options) vmmMeta {
	var bin string
	var vmmName string
	switch be {
	case vmboot.BackendQEMU:
		vmmName = "qemu"
		bin = opts.QEMUBin
		if bin == "" {
			bin, _, _ = qemu.BootDefaultsForArch(spec.Arch)
		}
	case vmboot.BackendTHVKVM, vmboot.BackendTHVNitro:
		vmmName = "thv"
		bin = opts.Options.Normalized().THVBin
	case vmboot.BackendFirecracker:
		vmmName = "firecracker"
		bin = opts.FirecrackerBin
		if bin == "" {
			bin = "firecracker"
		}
	case vmboot.BackendMantsana:
		return vmmMeta{VMM: "mantsana", Version: cachedHostOS}
	default:
		return vmmMeta{VMM: string(be)}
	}

	cacheKey := vmmName + "|" + bin + "|" + opts.THVRepo
	vmmMetaMu.Lock()
	if m, ok := vmmMetaCache[cacheKey]; ok {
		vmmMetaMu.Unlock()
		return m
	}
	vmmMetaMu.Unlock()

	m := vmmMeta{VMM: vmmName}
	if bin != "" {
		if out, err := exec.Command(bin, "--version").CombinedOutput(); err == nil {
			line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
			switch vmmName {
			case "qemu":
				if sm := qemuVersionRE.FindStringSubmatch(line); len(sm) == 2 {
					m.Version = sm[1]
				} else {
					m.Version = line
				}
			case "thv":
				m.Version = strings.TrimSpace(strings.TrimPrefix(line, "thv "))
				if strings.HasSuffix(m.Version, "-dirty") {
					m.Dirty = true
				}
				if sm := thvCommitRE.FindStringSubmatch(m.Version); len(sm) == 2 {
					m.Commit = sm[1]
				}
				if m.Commit != "" {
					if t, ok := resolveTHVCommitTime(opts.THVRepo, bin, m.Commit); ok {
						m.CommitTime = t
					}
				}
			case "firecracker":
				if sm := fcVersionRE.FindStringSubmatch(line); len(sm) == 2 {
					m.Version = sm[1]
				} else {
					m.Version = line
				}
			}
		}
	}

	vmmMetaMu.Lock()
	vmmMetaCache[cacheKey] = m
	vmmMetaMu.Unlock()
	return m
}

func resolveTHVCommitTime(thvRepo, thvBin, commit string) (time.Time, bool) {
	candidates := []string{}
	if thvRepo != "" {
		candidates = append(candidates, thvRepo)
	}
	// If thvBin lives inside a Cargo target directory (e.g. .../thv/target/release/thv),
	// probe its ancestor directories for a git checkout.
	if thvBin != "" {
		dir := filepath.Dir(thvBin)
		for range 4 {
			if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
				candidates = append(candidates, dir)
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	for _, repo := range candidates {
		out, err := exec.Command("git", "-C", repo, "show", "-s", "--format=%cI", commit).Output()
		if err != nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(out))); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func populateResultMeta(res *Result, spec image.Spec, img *image.Image, imgDir string, oimg *oci.Image, be vmboot.Backend, opts Options) {
	initHostMeta()
	res.GUI = opts.GUI
	res.Host = cachedHost
	res.HostOS = runtime.GOOS
	res.HostArch = runtime.GOARCH
	res.HostOSVersion = cachedHostOS
	res.Accel = detectAccel(spec, be)
	res.TestedAt = time.Now().UTC().Truncate(time.Second)
	res.OStopiaCommit = cachedOStRev

	vm := resolveVMMMeta(spec, be, opts)
	res.VMM = vm.VMM
	res.VMMVersion = vm.Version
	res.VMMCommit = vm.Commit
	res.VMMCommitTime = vm.CommitTime
	res.VMMDirty = vm.Dirty

	if oimg != nil {
		res.ImageRef = oimg.Ref.String()
		res.ImageDigest = oimg.ManifestDigest
		res.DiskSizeBytes = oimg.DiskSize
		if oimg.Manifest != nil {
			res.ImageVersion = oimg.Manifest.Version
			res.ImageChannel = string(oimg.Manifest.Channel)
		}
		if oimg.BootExtents != nil {
			res.BootExtentsArchiveBytes = oimg.BootExtents.Size
		}
	} else if img != nil {
		res.ImageVersion = img.Manifest.Version
		res.ImageChannel = string(img.Manifest.Channel)
		if res.ImageVersion == "" && imgDir != "" {
			res.ImageVersion = filepath.Base(imgDir)
		}
		if img.Disk != "" {
			if st, err := os.Stat(img.Disk); err == nil {
				res.DiskSizeBytes = st.Size()
			}
		}
	}

	// Read local boot-extents metadata if recorded or already present next to disk.
	bePath := res.BootExtentsPath
	if bePath == "" && img != nil && img.BootExtents != "" {
		bePath = img.BootExtents
	}
	if bePath == "" && oimg != nil && oimg.ManifestDigest != "" && opts.OCICacheDir != "" {
		key := strings.TrimPrefix(oimg.ManifestDigest, "sha256:")
		if len(key) > 16 {
			key = key[:16]
		}
		cand := filepath.Join(opts.OCICacheDir, key, bootextents.FileName)
		if _, err := os.Stat(cand); err == nil {
			bePath = cand
		}
	}
	if bePath == "" && oimg == nil && imgDir != "" {
		cand := filepath.Join(imgDir, bootextents.FileName)
		if _, err := os.Stat(cand); err == nil {
			bePath = cand
		}
	}
	if bePath != "" {
		if st, err := os.Stat(bePath); err == nil {
			res.BootExtentsArchiveBytes = st.Size()
		}
		if f, err := os.Open(bePath); err == nil {
			if br, err := bootextents.NewReader(f); err == nil {
				res.BootExtentsBytes = br.Meta.Bytes
				res.BootExtentsCount = br.Meta.Extents
				br.Close()
			}
			_ = f.Close()
		}
	}
}
