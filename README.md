# OStopia

OStopia is a Go-native build system and library for producing VM images across
many operating systems, distro versions, and CPU architectures.

The purpose is to be base images for Tailscale's CI system (where we want
images to boot very quickly, like sub-500ms for some of them) and debugging
Tailscale client issues on different systems (e.g.
[Linux DNS](https://tailscale.com/blog/sisyphean-dns-client-linux)), where we
often need [GUI desktop support](#gui).

OStopia currently includes definitions for 114 guest images, 103 of which are
[pre-built](https://github.com/orgs/tailscale/packages?repo_name=ostopia) and
can serve cached byte ranges on demand from
[guestbd](https://pkg.go.dev/github.com/tailscale/tb/guestbd).

### Linux

* [Alpine 3.25](https://alpinelinux.org/): amd64, arm64
* [Amazon Linux](https://aws.amazon.com/linux/)
  * 2023: amd64, arm64
  * 2027 (Preview): amd64, arm64
* [Arch Linux](https://archlinux.org/): amd64, arm64 ([Arch Linux ARM](https://archlinuxarm.org/))
* [Chimera Linux](https://chimera-linux.org/) (musl): amd64, arm64
* [Debian](https://www.debian.org/)
  * 12 (bookworm, oldstable)
    - Server: 386 (modern and softfloat i686), amd64, arm64
    - Desktop: amd64, arm64
  * 13 (trixie, stable)
    - Server: amd64, arm64
    - Desktop: amd64, arm64
  * 14 (forky, testing)
    - Server: amd64, arm64
    - Desktop: amd64, arm64
* [Fedora 45](https://fedoraproject.org/): amd64, arm64
* [Flatcar Container Linux](https://www.flatcar.org/): amd64, arm64
* [Gentoo Linux](https://www.gentoo.org/): amd64, arm64
* [GNU Guix 1.5.0](https://guix.gnu.org/): amd64, arm64
* [NixOS 26.11](https://nixos.org/): amd64, arm64
* [openSUSE](https://www.opensuse.org/)
  * Leap 16.1: amd64, arm64
  * Tumbleweed: amd64, arm64
* [OpenWrt 25.12](https://openwrt.org/): amd64, arm64
* [Rocky Linux](https://rockylinux.org/): 8.10, 9.9, 10.3 (amd64, arm64)
* [Ubuntu](https://ubuntu.com/)
  * 22.04 (jammy): Server, amd64 + arm64
  * 24.04 (noble): Server, amd64 + arm64
  * 26.04 (resolute) LTS: Server, amd64 + arm64
  * 26.04 (resolute) LTS: Desktop, amd64 + arm64
  * 26.10 (stonking): Desktop, amd64 + arm64
* [Void Linux](https://voidlinux.org/)
  * glibc: amd64, arm64
  * musl: amd64, arm64

### Linux (emulated)

* Debian 13 (trixie) Server: riscv64[^qemu] ([#2119](https://github.com/tailscale/tailscale/issues/2119))
* Ubuntu 26.04 (resolute) Server: s390x[^qemu] (big-endian bugs e.g. [#23041](https://github.com/tailscale/tailscale/issues/23041) and [#23054](https://github.com/tailscale/tailscale/issues/23054))

### BSD

* [FreeBSD 15.2-RELEASE](https://www.freebsd.org/) ([#63](https://github.com/tailscale/tailscale/issues/63), [#5573](https://github.com/tailscale/tailscale/issues/5573)): amd64, arm64
* [OPNsense 26.7](https://opnsense.org/) (FreeBSD firewall/router): amd64
* [OpenBSD 8.0](https://www.openbsd.org/) ([#815](https://github.com/tailscale/tailscale/issues/815)): amd64, arm64
* [NetBSD 11.1](https://www.netbsd.org/): amd64, arm64
* [DragonFly BSD 6.4.2](https://www.dragonflybsd.org/): amd64

### Windows

* [Server 2022](https://www.microsoft.com/windows-server)[^byo][^snapshot]: amd64
* [Server 2025](https://www.microsoft.com/windows-server)[^byo][^snapshot]: amd64
* [Windows 10 Pro (22H2)](https://www.microsoft.com/windows)[^byo]: amd64
* [Windows 11 Pro](https://www.microsoft.com/windows/windows-11)[^byo]: amd64, arm64
* [Windows 11 IoT Enterprise LTSC 2024 eval](https://learn.microsoft.com/windows/iot/iot-enterprise/ltsc/)[^byo]: arm64

### macOS

Currently just reusing the [Tart](https://github.com/cirruslabs/tart)
images and not mirroring themselves again, but `./cmd/ostopia` runs them
directly using a Go-based program using
[Code-Hex/vz](https://github.com/Code-Hex/vz), the Go bindings for Apple's
Virtualization.framework.

* [macOS 15 Sequoia](https://www.apple.com/macos/): arm64
* [macOS 26 Tahoe](https://www.apple.com/macos/): arm64
* [macOS 27 Golden Gate](https://www.apple.com/macos/): arm64

### Other systems

* [Android](https://source.android.com/)
  * [AOSP](https://source.android.com/) 8.1, 11, 12, 13, 14, 15, 16, 17: amd64, arm64
  * [BlissOS 20.2](https://blissos.org/): amd64
* [Apache NuttX 13.1.1](https://nuttx.apache.org/) (POSIX RTOS, Dropbear SSH): amd64
* [FreeDOS 1.4](https://www.freedos.org/): 386 (VNC playground, no SSH)
* [Google Fuchsia 34](https://fuchsia.dev/): amd64, arm64
* [Haiku r1beta6](https://www.haiku-os.org/) ([#22937](https://github.com/tailscale/tailscale/issues/22937)): amd64
* [IBM AIX 7.3](https://www.ibm.com/products/aix)[^byo] ([#11361](https://github.com/tailscale/tailscale/issues/11361)): ppc64
* [illumos (OmniOS r151060)](https://omnios.org/) ([#697](https://github.com/tailscale/tailscale/issues/697)): amd64
* [Inferno OS 4e](https://www.vitanuova.com/inferno/): 386
* [SerenityOS](https://serenityos.org/): amd64
* [Plan 9](https://9p.io/plan9/) ([blog](https://tailscale.com/blog/plan9-port)): [9legacy](https://github.com/rsc/plan9) (386), [9front](https://9front.org/) (amd64, arm64)
* [ReactOS](https://reactos.org/): 0.4.17 (386 and amd64, UEFI + VirtIO 1.0)
* [Redox OS](https://redox-os.org/) 0.9.0
  * Server: amd64
  * Desktop (orbital login): amd64
* [Debian](https://www.debian.org/) [GNU/Hurd](https://www.gnu.org/software/hurd/) 2025: amd64
* [xnulinux](https://github.com/AFK-surf/xnulinux) (open-source XNU + [PureDarwin](https://github.com/AFK-surf/PureDarwin), no Apple proprietary pieces): arm64

[^qemu]: Runs only under QEMU TCG emulation (no KVM available for this
  architecture on any host we support).

[^byo]: Builder code only; bring your own install media.

[^snapshot]: Also ships a fast-restore migration snapshot (vm-state.bin) so
  boots resume from RAM instead of cold booting.

## Image Labeling (`image.Spec`)

Every image has a structured 4-field identity (`OS`, `Distro`, `Version`,
`Arch`) with a canonical hyphenated label `<os>[-<distro>][-<version>]-<arch>`.
Bare distro aliases (such as `debian`) point at the current stable/default
release. Run `go run ./cmd/ostopia list` to see every registered image with
its aliases.

## Quick Examples

```console
$ go run ./cmd/ostopia list --os=linux --arch=arm64
  linux-ubuntu-24.04-arm64       Ubuntu 24.04 (noble) arm64 Linux kernel + modular component rootfs [ubuntu-24.04-arm64, ubuntu-arm64]
  linux-ubuntu-26.04-arm64       Ubuntu 26.04 (resolute) arm64 Linux kernel + modular component rootfs [ubuntu-26.04-arm64]

$ go run ./cmd/ostopia ubuntu --list-targets
Targets for linux-ubuntu-24.04-amd64:
  kernel                       Build Linux guest kernel and EFI-stub kernel (amd64)
  rootfs-docker-env            Build lightweight Docker environment for Ubuntu debootstrap
  rootfs-base                  Build Ubuntu 24.04 (amd64) base rootfs Docker image
  component-cigocacher         Build cigocacher binary (GOCACHEPROG client)
  component-gomodfs            Build gomodfs FUSE/NFS Go module cache binary
  component-gopickgo           Build gopickgo (go/gofmt toolchain wrapper)
  component-gosdk              Download latest stable Go SDK into /home/ubuntu/sdk
  component-ghrunner           Download GitHub Actions runner and optional action archive cache
  ext4-img                     Assemble 80G sparse ext4 rootfs (+ 40G swap tail) from base and 5 components
  ensure-qemu-img              Ensure qemu-img is installed on PATH
  build                        Package kernel, kernel.efi, disk.qcow2, and manifest.json into a fresh version dir
  push                         Package, record boot extents, and upload linux-ubuntu-24.04-amd64 image to S3

$ go run ./cmd/ostopia linux-ubuntu-24.04-amd64 --graph push
kernel
rootfs-docker-env
rootfs-base -> rootfs-docker-env
component-cigocacher
component-gomodfs
component-gopickgo
component-gosdk
component-ghrunner
ext4-img -> rootfs-base, component-cigocacher, component-gomodfs, component-gopickgo, component-gosdk, component-ghrunner
ensure-qemu-img
build -> kernel, ext4-img, ensure-qemu-img
push -> build

$ go run ./cmd/ostopia alpine build
$ go run ./cmd/ostopia ubuntu --use-cache --web=:8080 build

$ go run ./cmd/ostopia test --backends=qemu,thv-kvm alpine netbsd
IMAGE                          BACKEND      STATUS SSH        DETAILS
linux-alpine-3.25-amd64        qemu         PASS   17.5s      Linux alpine-ci 7.3.7-1-virt ... x86_64 Linux
linux-alpine-3.25-amd64        thv-kvm      PASS   15.73s     Linux alpine-ci 7.3.7-1-virt ... x86_64 Linux
netbsd-11.1-amd64              qemu         PASS   16.4s      NetBSD netbsd-ci 11.1 ... amd64
netbsd-11.1-amd64              thv-kvm      PASS   15.13s     NetBSD netbsd-ci 11.1 ... amd64
```

## Using OStopia as a Library

OStopia lets callers (e.g. our `corp` private repo) customize the images (at
least the Ubuntu one so far) by adding stuff to them. e.g.:

```go
reg := all.NewRegistry(&all.Options{
    CustomizeUbuntu: func(ub *ubuntu.Builder) {
        ub.AddComponent(ubuntu.Nix(ubuntu.NixConfig{
            RepoRoot:   repoRoot,
            InputFiles: []string{"shell.nix", "flake.lock", "nix/*"},
        }))
        ub.AddComponent(ubuntu.Terraform(ubuntu.TerraformConfig{
            SearchRoot: filepath.Join(repoRoot, "deploy", "terraform"),
        }))
        ub.AddComponent(ubuntu.PNPMCache(ubuntu.PNPMCacheConfig{
            RepoRoot:          repoRoot,
            PNPMWrapper:       "tool/pnpm",
            NodeWrapper:       "tool/node",
            RevFiles:          []string{"pnpm.rev", "node.rev"},
            RequirePlaywright: true,
        }))
        ub.AddComponent(ubuntu.ToolCache(ubuntu.ToolCacheConfig{
            RepoRoot:    repoRoot,
            DownloadLib: "tool/lib/download.sh",
            Tools:       myRepoTools,
        }))
    },
})
```

Deployment settings (`S3Bucket`, `S3KMSKey`, `ECRRepo`, `LayoutFunc`, and
`RecordBootExtents`) are injected via `ostopia.Config`.

## OCI Publishing (`ghcr.io`)

Images can be built and published manually to `ghcr.io` via the
`.github/workflows/build-image.yml` (`workflow_dispatch`) workflow or locally
with `ostopia oci push`:

```console
$ go run ./cmd/ostopia oci push --repo-prefix=ghcr.io/tailscale/ostopia freebsd
$ go run ./cmd/ostopia oci inspect ghcr.io/tailscale/ostopia/freebsd:15.2
$ go run ./cmd/ostopia oci pull ghcr.io/tailscale/ostopia/freebsd:15.2
$ go run ./cmd/ostopia boot ghcr.io/tailscale/ostopia/freebsd:15.2
$ go run ./cmd/ostopia test ghcr.io/tailscale/ostopia/freebsd:15.2
```

Each image is published to `ghcr.io/tailscale/ostopia/<name>` (dropping the
`linux-` prefix for Linux distros, e.g. `ubuntu:24.04`, `freebsd:15.2`,
`plan9-9front:latest`) with three tags:

* Multi-arch OCI Image Index: `<version>` (or `<version>-unstable`)
* Per-arch manifest tag: `<version>-<arch>` (or `<version>-unstable-<arch>`)
* Immutable build tag: `<version>-<build-version>-<arch>`

The OCI manifest stores `manifest.json` as its `config`, small boot files
(`kernel`, `kernel.efi`, `initrd`, `boot-extents.tar.zst`) first, a packed
SHA-256 block-hash layer (`blockhashes.v1`, 256 KiB or 512 KiB blocks per
annotation), and 64 MiB uncompressed slices of a cluster-compressed
`disk.qcow2`. Clients can either full-pull or boot lazily via
`oci.Image.OpenLazyDisk` (`bootextents.Prefetch` + `bradfitz/qcow2` + verified
HTTP `Range` block caching) while validating every byte client-side.

## History

OStopia started as a small subset of this living in Tailscale's internal
repository, where it had grown into too much Makefile and shell code to be
maintainable. It now replaces those copy-pasted per-OS Makefiles and scripts
with a single composable Go engine (`buildy`), shared QEMU/cloud-init/serial/
QMP helpers (`qemubuild`), structured multi-arch image labels (`image`), and
modular guest builders (`guests/*`).

## Image consistency goals

Every image aims to be a consistent base regardless of OS.

### Booting

Images boot under QEMU (KVM or TCG emulation) and, where the guest OS allows,
[thv](https://github.com/tailscale/thv/) KVM and thv Nitro Sandboxes. During
boot, the guest gets DHCP from
[guestnet](https://pkg.go.dev/github.com/tailscale/tb/guestnet), the private
per-VM userspace network stack (no host bridges or firewall rules), and SSH
comes up with a well-known password for automation.

### Block layer

The built `disk.qcow2` is cluster-compressed with zstd and published to
`ghcr.io` in 64 MiB slices with a verified SHA-256 block-hash index.
[guestbd](https://pkg.go.dev/github.com/tailscale/tb/guestbd) serves it over
NBD with an ephemeral copy-on-write snapshot, so a VM boots straight from the
registry and only faults in the byte ranges it actually reads, with
[boot extents](#boot-extents) prefetched ahead of the boot.

### GUI

Many images include GUI desktop support, usually loaded only when requested by
the VMM: for UEFI guests the VMM passes an SMBIOS Type 11 value
(`io.systemd.credential:ostopia.gui=1` for Linux, or the equivalent boot
argument for Plan 9), and for BIOS guests the flag is substituted into the
kernel command line. This keeps CI boots fast and headless while still
allowing interactive desktop sessions on demand, including auto-login
desktops for interactive use via yardparty.

### CI needs

CI builds need fast Go caches, so images where we plan to compile ship
[cigocacher](https://pkg.go.dev/tailscale.com/cmd/cigocacher) wired as the
machine-level `GOCACHEPROG` to the shared remote build cache, and
[gomodfs](https://github.com/tailscale/gomodfs) where useful, mounting the
shared Go module cache over FUSE/NFS (WinFsp on Windows via
[go-winfsp](https://github.com/winfsp/go-winfsp)).

### Extendable by private repos

Private repositories can reuse the builders as a library: e.g. Tailscale's
corp repo instantiates the Ubuntu CI image and adds components to the base
image before it's published internally.

## Boot Extents

VM disk images are multiple gigabytes, and CI hosts often boot newly published
images on demand over the network (through `guestbd` backed by object storage)
rather than downloading the full `disk.qcow2` before starting the VM. Cold
booting over lazy remote reads would otherwise stall on thousands of small
random fetches.

To avoid that, `ostopia.Config.RecordBootExtents` lets a caller boot a freshly
built image through `guestbd` right before publishing and record every 4 KiB
page of the logical disk the guest reads on its way to SSH readiness (excluding
pages the guest writes before reading). The
[`bootextents`](https://pkg.go.dev/github.com/tailscale/ostopia/bootextents)
package implements the recorder, archive format, and streaming prefetcher. The
result is saved next to the disk as `boot-extents.tar.zst` and referenced from
`manifest.json` via `boot_extents_file`:

* `meta.json`: format version and image metadata.
* `extents.csv`: `offset,length` pairs of the logical disk, ordered by first read.
* `data/<offset>`: the raw contents of each recorded extent in the same order.

When a CI host starts a VM from an uncached image, it streams this single
compact archive sequentially to pre-warm its `guestbd` cache, giving near-local
boot latency while the rest of the disk stays lazily fetched on demand.

Standalone OStopia can record `boot-extents.tar.zst` directly during smoke
testing via `ostopia test --record-boot-extents <image>`.

## Related projects

The OStopia images exist primarily for Tailscale's CI and internal testing,
where we also use:

* **cigocacher** ([cmd](https://pkg.go.dev/tailscale.com/cmd/cigocacher)) & **gocached** ([cmd](https://pkg.go.dev/github.com/tailscale/tb/cmd/gocached) / [pkg](https://pkg.go.dev/github.com/tailscale/tb/gocache)): Go `GOCACHEPROG` client and shared remote build cache server.
* **gomodfs** ([repo](https://github.com/tailscale/gomodfs) / [cmd](https://pkg.go.dev/github.com/tailscale/gomodfs/cmd/gomodfs) / [pkg](https://pkg.go.dev/github.com/tailscale/gomodfs)): on-demand `GOMODCACHE` virtual filesystem served over FUSE, NFS, WebDAV, and WinFsp.
* **guestnet** ([pkg](https://pkg.go.dev/github.com/tailscale/tb/guestnet)): private per-VM userspace network stack (gVisor netstack) handling DHCP, DNS, IMDS, and logged egress without host bridges or firewall rules.
* **guestbd** ([cmd](https://pkg.go.dev/github.com/tailscale/tb/cmd/guestbd) / [pkg](https://pkg.go.dev/github.com/tailscale/tb/guestbd)): userspace NBD server layering ephemeral copy-on-write snapshots over shared read-only base VM images.


## AI Policy

Pre-AI, [@bradfitz](https://github.com/bradfitz) created much of the
original [Go build system](https://build.golang.org)
([github](https://github.com/golang/build/)) with hard, manual
labor, exercising his fingers while burning the midnight oil. Later at
Tailscale he, [@irbekrm](https://github.com/irbekrm), and
[@tomhjp](https://github.com/tomhjp) created Tailscale's internal version. It
was very tedious, and Brad's experience with Go's earlier build system was
both motivational and depressing: it was proof that it was possible, but also
proof that it was tedious. But then AI busted in to 2026 like the Kool-Aid
Man through a brick wall and has enabled it to be much less tedious. So now
we can give AI the crap jobs, letting it add/update/fix/consistency-ify our
images, including adding some just for fun. All work and no whimsy makes
Brad a dull boy.

So, yes, we use AI for a lot of this. But we're still driving the boat.
