// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package plan9 builds a Plan 9 (9legacy 386) QCOW2 image for QEMU-based CI VMs.
//
// It boots the 9legacy Plan 9 ISO in QEMU, runs the Plan 9 installer via
// serial console automation, replaces the installed system with
// github.com/rsc/plan9 (9legacy with the 2025 fixes Go needs), builds its
// kernel, then configures networking and authentication. Next to the QCOW2 it
// writes the kernel and plan9.ini for booting it directly with QEMU's -kernel
// and -initrd flags.
//
// The serial console automation is a Go port of the expect-based make.bash
// from golang.org/x/build/env/plan9/.
package plan9

import (
	"context"
	"crypto/sha1"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
)

//go:embed multiboot.patch
var multibootPatch []byte

//go:embed msix.patch
var msixPatch []byte

const (
	// isoName and isoSHA256 pin the 2018-11-30 Plan 9 GCE ISO used by the Go
	// project's Plan 9 builders (decompressed SHA-1
	// b6f362a7483806036cdea26400b64519a6e8f60a), mirrored in S3 and GHCR.
	isoName   = "plan9-gce.iso"
	isoSHA256 = "92f66743b4aa32269b7ee556b0a1cfe7413db51d8d4d460d5e3f2641487bfa12"
	isoOCIRef = "ghcr.io/tailscale/ostopia/upstream-mirrors:plan9-gce-2018-11-30"

	// rscPlan9Repo and rscPlan9Rev pin github.com/rsc/plan9, which carries the
	// 2025 fixes Go needs (floating point in note handlers and monotonic time).
	rscPlan9Repo = "https://github.com/rsc/plan9"
	rscPlan9Rev  = "13bd0c334646e584ddecc1b7b106c0183b164273"

	// sshUser and sshPass are the CI guest's login credentials.
	sshUser = "glenda"
	sshPass = "glenda123"

	// kernelFile and plan9iniFile are written next to disk.qcow2 for direct
	// kernel boot under QEMU.
	kernelFile   = "9pccpuf"
	plan9iniFile = "plan9.ini"
)

var spec = image.Spec{OS: "plan9", Distro: "9legacy", Arch: "386"}

type builder struct{}

// New returns the builder for the Plan 9 (9legacy 386) CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"plan9", "9legacy"} }
func (builder) Desc() string      { return "Plan 9 (9legacy)" }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "plan9-iso")
	isoPath := filepath.Join(cacheDir, isoName)
	rscTarball := filepath.Join(cacheDir, "rsc-plan9-"+rscPlan9Rev+".tar.gz")

	manifest := ostopia.ManifestSpec{
		Spec:       spec,
		Hypervisor: image.HypervisorQEMU,
		DiskFile:   "disk.qcow2",
		KernelFile: kernelFile,
		InitrdFile: plan9iniFile,
	}
	uploadFiles := []string{"disk.qcow2", kernelFile, plan9iniFile}

	var minted *ostopia.VersionDir

	b.Target("deps", &buildy.Target{
		Desc:      "Ensure QEMU is installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return ostopia.EnsureQEMU(ctx, cfg, tc.Logf)
		},
	})

	b.Target("download", &buildy.Target{
		Desc:      "Download the Plan 9 ISO and rsc/plan9 source archive",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         isoPath,
				OCIRef:       isoOCIRef,
				S3MirrorName: isoName,
				SHA256:       isoSHA256,
			}, tc.Logf); err != nil {
				return err
			}
			return fetchRSCPlan9(ctx, tc, rscTarball)
		},
	})

	b.Target("build", &buildy.Target{
		Desc:      "Build Plan 9 (9legacy) QCOW2 image into a fresh version dir",
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, spec)
			if err != nil {
				return err
			}
			minted = vd
			tc.Logf("building %s image into %s", spec.ID(), vd.Dir)
			if err := buildImage(ctx, tc, cfg, isoPath, rscTarball, vd); err != nil {
				return err
			}
			_, err = ostopia.WriteManifest(vd, manifest)
			return err
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      "Build, record boot extents, and upload Plan 9 (9legacy) image to S3",
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built version dir available to push")
			}
			return ostopia.Publish(ctx, cfg, minted, manifest, uploadFiles, tc.Logf)
		},
	})

	return nil
}

// fetchRSCPlan9 fetches rscPlan9Rev from rscPlan9Repo and archives it to dst.
func fetchRSCPlan9(ctx context.Context, tc *buildy.TargetContext, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tc.Logf("fetching rsc/plan9 %s from %s", rscPlan9Rev, rscPlan9Repo)
	repoDir := dst + ".git"
	_ = os.RemoveAll(repoDir)
	defer os.RemoveAll(repoDir)

	tmpTar := dst + ".tmp"
	defer os.Remove(tmpTar)

	if err := tc.Command(ctx, "git", "init", "-q", "--bare", repoDir); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if err := tc.Command(ctx, "git", "-C", repoDir, "fetch", "-q", "--depth", "1", rscPlan9Repo, rscPlan9Rev); err != nil {
		return fmt.Errorf("git fetch rsc/plan9: %w", err)
	}
	if err := tc.Command(ctx, "git", "-C", repoDir, "archive", "--format=tar.gz", "--prefix=plan9/", "-o", tmpTar, rscPlan9Rev); err != nil {
		return fmt.Errorf("git archive rsc/plan9: %w", err)
	}
	return os.Rename(tmpTar, dst)
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, isoPath, rscTarball string, vd *ostopia.VersionDir) error {
	if _, err := os.Stat(isoPath); err != nil {
		return fmt.Errorf("ISO not found: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "plan9-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	cisshdPath := filepath.Join(tmpDir, "cisshd")
	cicheckPath := filepath.Join(tmpDir, "cicheck")
	tc.Logf("building plan9/386 cisshd")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "plan9", "386", "-s -w"); err != nil {
		return fmt.Errorf("building cisshd: %w", err)
	}
	tc.Logf("building plan9/386 cicheck")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cicheck", cicheckPath, "plan9", "386", "-s -w"); err != nil {
		return fmt.Errorf("building cicheck: %w", err)
	}
	cisshdBin, err := os.ReadFile(cisshdPath)
	if err != nil {
		return err
	}

	diskSize := cfg.ExtraOr("disk-size", "10G")
	ramMB := cfg.ExtraOr("ram", "1024")
	cpus := cfg.ExtraOr("cpus", "2")

	rawDisk := filepath.Join(tmpDir, "disk.raw")
	outDisk := filepath.Join(vd.Dir, "disk.qcow2")

	// The transfer disk carries rsc/plan9 into the guest in phase 1 and the
	// built kernel back out in phase 3, as a tar archive on a raw disk. It is
	// the guest's second SCSI disk, /dev/sd01.
	xferDisk := filepath.Join(tmpDir, "xfer.raw")
	kernelPatch := append(append([]byte(nil), multibootPatch...), '\n')
	kernelPatch = append(kernelPatch, msixPatch...)
	if err := writeOverlayTar(ctx, xferDisk, rscTarball, kernelPatch, cicheckPath, tc.Logf); err != nil {
		return err
	}
	xferArgs := []string{
		"-drive", fmt.Sprintf("if=none,id=xfer,format=raw,file=%s", xferDisk),
		"-device", "scsi-hd,drive=xfer",
	}

	tc.Logf("creating raw disk image (%s)...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-f", "raw", rawDisk, diskSize); err != nil {
		return fmt.Errorf("creating raw disk: %w", err)
	}

	if err := phase1Install(ctx, tc, tmpDir, ramMB, cpus, rawDisk, isoPath, xferArgs); err != nil {
		return fmt.Errorf("phase 1 (install): %w", err)
	}
	if err := phase2Configure(ctx, tc, tmpDir, ramMB, cpus, rawDisk, isoPath, cisshdBin); err != nil {
		return fmt.Errorf("phase 2 (configure): %w", err)
	}
	if err := phase3Kernel(ctx, tc, tmpDir, ramMB, cpus, rawDisk, isoPath, xferDisk, xferArgs, vd.Dir); err != nil {
		return fmt.Errorf("phase 3 (kernel): %w", err)
	}
	if err := phase4Verify(ctx, tc, tmpDir, ramMB, cpus, rawDisk, vd.Dir); err != nil {
		return fmt.Errorf("phase 4 (verify): %w", err)
	}

	tc.Logf("converting raw disk to qcow2 at %s...", outDisk)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "compression_type=zstd", rawDisk, outDisk); err != nil {
		return fmt.Errorf("converting disk to qcow2: %w", err)
	}
	if fi, err := os.Stat(outDisk); err == nil {
		tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

// phase1Install installs Plan 9 onto rawDisk via the installer and overlays rsc/plan9.
func phase1Install(ctx context.Context, tc *buildy.TargetContext, tmpDir, ramMB, cpus, rawDisk, isoPath string, xferArgs []string) error {
	tc.Logf("Phase 1: Running Plan 9 installer...")
	serialSock := filepath.Join(tmpDir, "serial.sock")
	monitorSock := filepath.Join(tmpDir, "monitor.sock")

	vm, err := startPlan9QEMU(ctx, tc, ramMB, cpus, rawDisk, serialSock, monitorSock, append(append([]string(nil), xferArgs...), "-cdrom", isoPath, "-boot", "d")...)
	if err != nil {
		return err
	}
	defer stopVM(vm)

	serial, err := dialSerial(ctx, serialSock, vm.Done, tc.Logf)
	if err != nil {
		return err
	}
	defer serial.Close()

	// Drive the Plan 9 installer. Prompts and responses match
	// golang.org/x/build/env/plan9/make.bash exactly.
	steps := []struct {
		prompt  string
		timeout time.Duration
		reply   string
		delay   time.Duration
	}{
		{"Selection:", 10 * time.Minute, "1", 0},
		{"Plan 9", 30 * time.Second, "", 5 * time.Second},
	}
	if err := serial.WaitFor(steps[0].prompt, steps[0].timeout); err != nil {
		return err
	}
	if err := serial.Send(steps[0].reply); err != nil {
		return err
	}
	if err := serial.WaitFor(steps[1].prompt, steps[1].timeout); err != nil {
		return err
	}
	time.Sleep(steps[1].delay) // wait for kernel boot

	installerSteps := []struct {
		prompt  string
		timeout time.Duration
		reply   string
	}{
		{"use DMA for ide drives[yes]:", 10 * time.Minute, ""},
		{"mouseport is (ps2, ps2intellimouse, 0, 1, 2)[ps2]:", 2 * time.Minute, "ps2intellimouse"},
		{"vgasize [640x480x8]:", 30 * time.Second, "1280x1024x32"},
		{"monitor is [xga]:", 30 * time.Second, "vesa"},
		{"% ", 30 * time.Second, "inst/textonly"},
		{"Task to do [configfs]:", 30 * time.Second, ""},
		{"File system (fossil, fossil+venti)[fossil]:", 30 * time.Second, ""},
		{"Task to do [partdisk]:", 30 * time.Second, ""},
		// The choices include the transfer disk, sd01.
		{"Disk to partition (", 30 * time.Second, "sd00"},
		{"Install mbr (y, n)[no default]:", 30 * time.Second, "y"},
		{">>> ", 30 * time.Second, "w"},
		{">>> ", 30 * time.Second, "q"},
		{"Task to do [prepdisk]:", 30 * time.Second, ""},
		{"Plan 9 partition to subdivide (/dev/sd00/plan9)[/dev/sd00/plan9]:", 30 * time.Second, ""},
		{">>> ", 30 * time.Second, "w"},
		{">>> ", 30 * time.Second, "q"},
		{"Task to do [fmtfossil]:", 30 * time.Second, ""},
		{"Fossil partition to format (/dev/sd00/fossil)[/dev/sd00/fossil]:", 30 * time.Second, ""},
		{"Task to do [mountfs]:", 30 * time.Second, ""},
		{"Fossil partition (/dev/sd00/fossil)[/dev/sd00/fossil]:", 30 * time.Second, ""},
		{"Task to do [configdist]:", 30 * time.Second, ""},
		{"Distribution is from (local, net)[local]:", 30 * time.Second, ""},
		{"Task to do [mountdist]:", 30 * time.Second, ""},
		{"Distribution disk [no default]:", 30 * time.Second, "/dev/sdD0/data"},
		{"Location of archives [browse]:", 30 * time.Second, "/"},
		{"Task to do [copydist]:", 30 * time.Second, ""},
	}
	for _, st := range installerSteps {
		if err := serial.WaitFor(st.prompt, st.timeout); err != nil {
			return err
		}
		if err := serial.Send(st.reply); err != nil {
			return err
		}
	}

	// Waiting for copydist to finish takes a long time.
	if err := serial.WaitFor("Task to do [bootsetup]:", 10*time.Minute); err != nil {
		return err
	}

	// Copy rsc/plan9 over the new file system using the installer's "!" shell
	// escape. The running system is the CD's, so nothing being replaced is in use.
	if err := serial.RunChecked("!@{cd /n/newfs && tar xf /dev/sd01/data} && echo OVERLAY^OK || echo OVERLAY^FAILED",
		"OVERLAYOK", "OVERLAYFAILED", 10*time.Minute); err != nil {
		return err
	}

	finishSteps := []struct {
		prompt  string
		timeout time.Duration
		reply   string
	}{
		{"Task to do [bootsetup]:", 30 * time.Second, ""},
		{"Enable boot method (floppy, plan9, win9x, winnt)[no default]:", 30 * time.Second, "plan9"},
		{"Install the Plan 9 master boot record (y, n)[no default]:", 30 * time.Second, "y"},
		{"Task to do [finish]:", 30 * time.Second, ""},
	}
	for _, st := range finishSteps {
		if err := serial.WaitFor(st.prompt, st.timeout); err != nil {
			return err
		}
		if err := serial.Send(st.reply); err != nil {
			return err
		}
	}

	if err := serial.WaitFor("Feel free to turn off your computer.", 2*time.Minute); err != nil {
		return err
	}
	tc.Logf("Phase 1 complete: Plan 9 installed on disk.")
	return nil
}

// phase2Configure boots from disk, configures networking and auth, builds the
// 386 CPU kernel, and installs cisshd.
func phase2Configure(ctx context.Context, tc *buildy.TargetContext, tmpDir, ramMB, cpus, rawDisk, isoPath string, cisshdBin []byte) error {
	tc.Logf("Phase 2: Configuring Plan 9...")
	serialSock := filepath.Join(tmpDir, "serial2.sock")
	monitorSock := filepath.Join(tmpDir, "monitor2.sock")

	vm, err := startPlan9QEMU(ctx, tc, ramMB, cpus, rawDisk, serialSock, monitorSock, "-cdrom", isoPath, "-boot", "c")
	if err != nil {
		return err
	}
	defer stopVM(vm)

	serial, err := dialSerial(ctx, serialSock, vm.Done, tc.Logf)
	if err != nil {
		return err
	}
	defer serial.Close()

	if err := serial.WaitFor("Plan 9", 2*time.Minute); err != nil {
		return err
	}
	time.Sleep(5 * time.Second)

	if err := serial.WaitFor("term% ", 10*time.Minute); err != nil {
		return err
	}
	if err := serial.Send(""); err != nil {
		return err
	}

	// Create the machine configuration directory and configure networking.
	cmds := []string{
		"mkdir /cfg/helix",
		"dircp /cfg/example /cfg/helix",
		// Configure DHCP and DNS on boot.
		"echo ip/ipconfig -o mtu >>/cfg/helix/cpurc",
		"echo ndb/dns -r >>/cfg/helix/cpurc",
		// Remove a bogus default route that confuses Plan 9 networking.
		"echo 'echo remove 10.0.0.0 /104 10.0.0.0 >/net/iproute' >>/cfg/helix/cpurc",
		// Mount ramfs on /tmp.
		"echo ramfs -su >>/cfg/helix/cpustart",
		"echo 'mount -c /srv/ramfs /tmp' >>/cfg/helix/cpustart",
		// Start rio on demand when booted with ostopiagui=1 on the multiboot
		// command line (headless CI boots omit it and stay text-only).
		"echo 'if(~ $\"ostopiagui 1){' >>/cfg/helix/cpustart",
		"echo '  @{' >>/cfg/helix/cpustart",
		"echo '    home=/usr/glenda' >>/cfg/helix/cpustart",
		"echo '    cd $home' >>/cfg/helix/cpustart",
		"echo '    bind -a ''#v'' /dev' >>/cfg/helix/cpustart",
		"echo '    bind -a ''#m'' /dev' >>/cfg/helix/cpustart",
		"echo '    @{rfork n; aux/realemu >/dev/null >[2=1]; aux/vga -l $vgasize}' >>/cfg/helix/cpustart",
		"echo '    bind -a ''#i'' /dev' >>/cfg/helix/cpustart",
		"echo '    aux/mouse $mouseport >/dev/null >[2=1]' >>/cfg/helix/cpustart",
		"echo '    upas/fs >/dev/null >[2=1]' >>/cfg/helix/cpustart",
		"echo '    plumber' >>/cfg/helix/cpustart",
		"echo '    font=/lib/font/bit/pelm/euro.9.font' >>/cfg/helix/cpustart",
		"echo '    rio -i /usr/glenda/bin/rc/riostart >/dev/null >[2=1]' >>/cfg/helix/cpustart",
		"echo '  } &' >>/cfg/helix/cpustart",
		"echo '}' >>/cfg/helix/cpustart",
		// Populate the faces window with iconic Bell Labs faces on GUI boots.
		"echo '@{sleep 2; vwhois glenda pjw@plan9.bell-labs.com rob@plan9.bell-labs.com ken@plan9.bell-labs.com dmr@plan9.bell-labs.com} &' >>/usr/glenda/bin/rc/riostart",
		// Disable aux/timesync because every boot is a cold boot with the RTC
		// set from the host, and cpurc otherwise waits for the first NTP exchange.
		"sed 's/aux\\/timesync -n/# aux\\/timesync -n/' /rc/bin/cpurc >/tmp/cpurc",
		"cp /tmp/cpurc /rc/bin/cpurc",
	}
	for _, c := range cmds {
		if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
			return err
		}
		if err := serial.Send(c); err != nil {
			return err
		}
	}

	// Build rsc/plan9's 386 CPU server kernel, with multiboot.patch applied,
	// into /386/9pccpuf. Phase 3 installs it on 9fat for 9load and exports it
	// for booting with QEMU's -kernel.
	if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
		return err
	}
	if err := serial.RunChecked("@{cd /sys/src/9/pc && mk 'CONF=pccpuf' install >/tmp/mk.log >[2=1]} && echo KERNEL^BUILT || {echo KERNEL^FAILED; tail -20 /tmp/mk.log}",
		"KERNELBUILT", "KERNELFAILED", 10*time.Minute); err != nil {
		return err
	}

	if err := installCisshd(serial, cisshdBin); err != nil {
		return err
	}

	// Remove 'exec rio' from glenda's profile so the system boots to a text
	// console instead of the graphical window manager.
	if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
		return err
	}
	if err := serial.Send("sed /exec/d $home/lib/profile >$home/lib/profile.new && mv $home/lib/profile.new $home/lib/profile"); err != nil {
		return err
	}

	// Set up authentication keys.
	authSteps := []struct {
		prompt  string
		timeout time.Duration
		reply   string
	}{
		{"term% ", 30 * time.Second, "auth/wrkey"},
		{"authid: ", 2 * time.Minute, sshUser},
		{"authdom: ", 30 * time.Second, "plan9"},
		{"auth password: ", 30 * time.Second, sshPass},
		{"secstore password: ", 30 * time.Second, sshPass},
		{"term% ", 30 * time.Second, "fshalt"},
	}
	for _, st := range authSteps {
		if err := serial.WaitFor(st.prompt, st.timeout); err != nil {
			return err
		}
		if err := serial.Send(st.reply); err != nil {
			return err
		}
	}

	if err := serial.WaitFor("done halting", 2*time.Minute); err != nil {
		return err
	}
	tc.Logf("Phase 2 complete: Plan 9 configured.")
	return nil
}

// phase3Kernel installs the 386 CPU kernel on 9fat, updates plan9.ini, and
// exports 9pccpuf and plan9.ini into outDir.
func phase3Kernel(ctx context.Context, tc *buildy.TargetContext, tmpDir, ramMB, cpus, rawDisk, isoPath, xferDisk string, xferArgs []string, outDir string) error {
	tc.Logf("Phase 3: Setting up 386 cpu kernel...")
	serialSock := filepath.Join(tmpDir, "serial3.sock")
	monitorSock := filepath.Join(tmpDir, "monitor3.sock")

	vm, err := startPlan9QEMU(ctx, tc, ramMB, cpus, rawDisk, serialSock, monitorSock, append(append([]string(nil), xferArgs...), "-cdrom", isoPath, "-boot", "c")...)
	if err != nil {
		return err
	}
	defer stopVM(vm)

	serial, err := dialSerial(ctx, serialSock, vm.Done, tc.Logf)
	if err != nil {
		return err
	}
	defer serial.Close()

	if err := serial.WaitFor("Plan 9", 2*time.Minute); err != nil {
		return err
	}
	time.Sleep(5 * time.Second)

	if err := serial.WaitFor("term% ", 10*time.Minute); err != nil {
		return err
	}
	if err := serial.Send(""); err != nil {
		return err
	}

	phase3Cmds := []string{
		// Mount the 9fat partition.
		"9fat:",
		// Copy the 386 CPU kernel onto 9fat.
		"cp /386/9pccpuf /n/9fat",
		// Update plan9.ini to use the CPU kernel.
		"sed s/9pcf/9pccpuf/ /n/9fat/plan9.ini >/tmp/plan9.ini",
		"mv /tmp/plan9.ini /n/9fat/plan9.ini",
		// Skip USB because the VM has no USB devices, and boot otherwise waits
		// about 3 seconds twice for USB disks that never appear. The values
		// are quoted because a bare word=value is an rc syntax error.
		"echo 'nousbboot=1' >>/n/9fat/plan9.ini",
		"echo '*nousbprobe=1' >>/n/9fat/plan9.ini",
		// Write the kernel and plan9.ini for booting with QEMU's -kernel to
		// /tmp/export for the transfer disk. Drop *nomp=1 (added by the
		// installer) so APIC/MSI-X interrupts work under Nitro Sandboxes, and
		// append the partition table that 9load normally adds.
		"mkdir -p /tmp/export",
		"cp /386/9pccpuf /tmp/export/9pccpuf",
		"x=`{cat '#ec/sd00part'}",
		"{grep -v '^\\*nomp=' /n/9fat/plan9.ini; echo 'sd00part='^$\"x} >/tmp/export/plan9.ini",
		// Update disk device references and unmount 9fat.
		"sed s/sd00/sd00/ /n/9fat/plan9.ini >/tmp/plan9.ini",
		"mv /tmp/plan9.ini /n/9fat/plan9.ini",
		"unmount /n/9fat",
		// Update fossil.conf if needed.
		"fossil/conf /dev/sd00/fossil | sed s/sd00/sd00/ >/tmp/fossil.conf",
		"fossil/conf -w /dev/sd00/fossil /tmp/fossil.conf",
		"rm /tmp/fossil.conf",
	}
	for _, c := range phase3Cmds {
		if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
			return err
		}
		if err := serial.Send(c); err != nil {
			return err
		}
	}

	if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
		return err
	}
	if err := serial.RunChecked("@{cd /tmp/export && tar c 9pccpuf plan9.ini >/dev/sd01/data} && echo EXPORT^OK || echo EXPORT^FAILED",
		"EXPORTOK", "EXPORTFAILED", 2*time.Minute); err != nil {
		return err
	}

	if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
		return err
	}
	if err := serial.Send("fshalt"); err != nil {
		return err
	}
	if err := serial.WaitFor("done halting", 2*time.Minute); err != nil {
		return err
	}

	// Stop the VM before reading the exported archive from xferDisk.
	serial.Close()
	stopVM(vm)

	if err := readExport(xferDisk, outDir, tc.Logf, kernelFile, plan9iniFile); err != nil {
		return err
	}
	tc.Logf("Phase 3 complete: 386 cpu kernel installed.")
	return nil
}

// phase4Verify boots the image the way CI guests do, with QEMU loading the
// kernel and plan9.ini directly, and runs cicheck to verify kernel fixes.
func phase4Verify(ctx context.Context, tc *buildy.TargetContext, tmpDir, ramMB, cpus, rawDisk, outDir string) error {
	tc.Logf("Phase 4: Checking the kernel...")
	serialSock := filepath.Join(tmpDir, "serial4.sock")
	monitorSock := filepath.Join(tmpDir, "monitor4.sock")

	vm, err := startPlan9QEMU(ctx, tc, ramMB, cpus, rawDisk, serialSock, monitorSock,
		"-kernel", filepath.Join(outDir, kernelFile),
		"-initrd", filepath.Join(outDir, plan9iniFile))
	if err != nil {
		return err
	}
	defer stopVM(vm)

	serial, err := dialSerial(ctx, serialSock, vm.Done, tc.Logf)
	if err != nil {
		return err
	}
	defer serial.Close()

	if err := serial.WaitFor("helix# ", 5*time.Minute); err != nil {
		return err
	}
	if err := serial.RunChecked("/386/bin/cicheck && echo CICHECK^PASSED || echo CICHECK^FAILED",
		"CICHECKPASSED", "CICHECKFAILED", 2*time.Minute); err != nil {
		return err
	}

	if err := serial.WaitFor("helix# ", 30*time.Second); err != nil {
		return err
	}
	if err := serial.Send("fshalt"); err != nil {
		return err
	}
	if err := serial.WaitFor("done halting", 2*time.Minute); err != nil {
		return err
	}
	tc.Logf("Phase 4 complete: kernel checked.")
	return nil
}

// installCisshd installs bin as /386/bin/cisshd in the guest and starts it at
// boot, in place of the image's SSH1 server on port 22.
//
// The guest downloads it over plain HTTP from the host, which QEMU's user
// networking makes reachable at 10.0.2.2.
func installCisshd(serial *serialConsole, bin []byte) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bin)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	port := ln.Addr().(*net.TCPAddr).Port
	sum := sha1.Sum(bin)

	cmds := []string{
		// The terminal kernel does not configure the network automatically.
		"ip/ipconfig",
		fmt.Sprintf("hget http://10.0.2.2:%d/cisshd >/386/bin/cisshd", port),
		"chmod 775 /386/bin/cisshd",
		// Free port 22 from aux/listen's SSH1 aux/sshserve.
		"rm -f /rc/bin/service/tcp22",
		fmt.Sprintf("echo '/386/bin/cisshd ''--password=%s'' >>/sys/log/cisshd >[2=1] &' >>/cfg/helix/cpurc", sshPass),
	}
	for _, c := range cmds {
		// hget is slow, so allow 5 minutes per prompt.
		if err := serial.WaitFor("term% ", 5*time.Minute); err != nil {
			return err
		}
		if err := serial.Send(c); err != nil {
			return err
		}
	}
	if err := serial.WaitFor("term% ", 30*time.Second); err != nil {
		return err
	}
	if err := serial.Send("sha1sum /386/bin/cisshd"); err != nil {
		return err
	}
	return serial.WaitFor(hex.EncodeToString(sum[:]), 30*time.Second)
}

// startPlan9QEMU starts a QEMU instance with the given disk and serial/monitor
// sockets. Plan 9 (i386) runs under qemu-system-x86_64 with a 32-bit-friendly
// CPU baseline so the same QEMU build serves all CI guests.
func startPlan9QEMU(ctx context.Context, tc *buildy.TargetContext, ramMB, cpus, diskPath, serialSock, monitorSock string, extraArgs ...string) (*qemubuild.VM, error) {
	args := []string{
		"-machine", qemu.Machine,
		"-cpu", "qemu32",
		"-nographic",
		"-m", ramMB,
		"-smp", cpus,
		"-net", "user",
		"-net", "nic,model=virtio",
		"-vga", "none",
		"-drive", fmt.Sprintf("if=none,id=hd,file=%s", diskPath),
		"-device", "virtio-scsi-pci,id=scsi",
		"-device", "scsi-hd,drive=hd",
		"-serial", fmt.Sprintf("unix:%s,server,nowait", serialSock),
		"-monitor", fmt.Sprintf("unix:%s,server,nowait", monitorSock),
	}
	args = append(args, extraArgs...)

	vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, "", tc.Output(), tc.Logf)
	if err != nil {
		return nil, err
	}
	tc.Logf("  QEMU PID: %d", vm.Cmd.Process.Pid)
	return vm, nil
}

// stopVM kills vm if it is still running and waits for it to exit.
func stopVM(vm *qemubuild.VM) {
	if vm == nil {
		return
	}
	select {
	case <-vm.Done:
		vm.Done <- nil
	default:
		vm.Kill()
		<-vm.Done
		vm.Done <- nil
	}
}

// serialConsole wraps a connection to a QEMU serial console Unix socket,
// providing expect-like Send and WaitFor methods.
type serialConsole struct {
	conn net.Conn
	buf  string
	logf func(string, ...any)
}

func dialSerial(ctx context.Context, sockPath string, vmDone <-chan error, logf func(string, ...any)) (*serialConsole, error) {
	// Retry until the socket is available because QEMU may take a moment to listen.
	deadline := time.Now().Add(30 * time.Second)
	for {
		conn, err := net.Dial("unix", sockPath)
		if err == nil {
			return &serialConsole{conn: conn, logf: logf}, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for serial socket %s", sockPath)
		}
		select {
		case err := <-vmDone:
			return nil, fmt.Errorf("QEMU exited before serial socket %s connected: %v", sockPath, err)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *serialConsole) Close() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}

// Send writes a line to the serial console with a trailing newline.
func (s *serialConsole) Send(cmd string) error {
	if _, err := s.conn.Write([]byte(cmd + "\n")); err != nil {
		return fmt.Errorf("serial send %q: %w", cmd, err)
	}
	if s.logf != nil {
		s.logf("  > %s", cmd)
	}
	return nil
}

// WaitFor reads from the serial console until the given prompt string appears
// or timeout expires.
func (s *serialConsole) WaitFor(prompt string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	_ = s.conn.SetReadDeadline(deadline)

	buf := make([]byte, 4096)
	for {
		if idx := strings.Index(s.buf, prompt); idx >= 0 {
			s.buf = s.buf[idx+len(prompt):]
			return nil
		}
		n, err := s.conn.Read(buf)
		if n > 0 {
			s.buf += string(buf[:n])
		}
		if err != nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("timeout waiting for %q (got: ...%s)", prompt, last200(s.buf))
			}
			return fmt.Errorf("serial read error waiting for %q: %w", prompt, err)
		}
	}
}

func last200(s string) string {
	if len(s) > 200 {
		return s[len(s)-200:]
	}
	return s
}
