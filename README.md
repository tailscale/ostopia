# OStopia

OStopia is a Go-native build system and library for producing VM images across
many operating systems, distro versions, and CPU architectures.

It replaces copy-pasted per-OS Makefiles and shell scripts with a single
composable Go engine (`buildy`), shared QEMU/cloud-init/serial/QMP helpers
(`qemubuild`), structured multi-arch image labels (`image`), and modular guest
builders (`guests/*`).

## Image Labeling (`image.Spec`)

Every image has a structured 4-field identity (`OS`, `Distro`, `Version`,
`Arch`) with a canonical hyphenated label `<os>[-<distro>][-<version>]-<arch>`:

| Canonical ID | Arch | Short Aliases | Description |
|---|---|---|---|
| `linux-ubuntu-24.04-amd64` | `amd64` | `ubuntu-24.04` | Ubuntu 24.04 (noble) kernel + modular component rootfs |
| `linux-ubuntu-24.04-arm64` | `arm64` | `ubuntu-24.04-arm64` | Ubuntu 24.04 (noble) kernel + modular component rootfs |
| `linux-ubuntu-26.04-amd64` | `amd64` | `ubuntu`, `ubuntu-26.04`, `linux` | Ubuntu 26.04 (resolute) kernel + modular component rootfs |
| `linux-ubuntu-26.04-arm64` | `arm64` | `ubuntu-26.04-arm64`, `ubuntu-arm64` | Ubuntu 26.04 (resolute) kernel + modular component rootfs |
| `linux-ubuntu-26.04-s390x` | `s390x` | `linux-s390x`, `ubuntu-s390x` | Ubuntu 26.04 big-endian QEMU TCG image |
| `linux-ubuntu-desktop-26.04-amd64` | `amd64` | `ubuntu-desktop`, `ubuntu-desktop-26.04`, `ubuntu-desktop-lts`, `ubuntu-desktop-resolute` | Ubuntu Desktop 26.04 LTS (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-ubuntu-desktop-26.04-arm64` | `arm64` | `ubuntu-desktop-arm64`, `ubuntu-desktop-26.04-arm64`, `ubuntu-desktop-lts-arm64`, `ubuntu-desktop-resolute-arm64` | Ubuntu Desktop 26.04 LTS (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-ubuntu-desktop-26.10-amd64` | `amd64` | `ubuntu-desktop-26.10`, `ubuntu-desktop-stonking` | Ubuntu Desktop 26.10 (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-ubuntu-desktop-26.10-arm64` | `arm64` | `ubuntu-desktop-26.10-arm64`, `ubuntu-desktop-stonking-arm64` | Ubuntu Desktop 26.10 (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-debian-12-amd64` | `amd64` | `debian-12`, `debian-bookworm`, `debian-oldstable` | Debian 12 (bookworm) |
| `linux-debian-12-arm64` | `arm64` | `debian-12-arm64`, `debian-bookworm-arm64`, `debian-oldstable-arm64` | Debian 12 (bookworm) |
| `linux-debian-13-amd64` | `amd64` | `debian`, `debian-13`, `debian-trixie`, `debian-stable` | Debian 13 (trixie) |
| `linux-debian-13-arm64` | `arm64` | `debian-arm64`, `debian-13-arm64`, `debian-trixie-arm64`, `debian-stable-arm64` | Debian 13 (trixie) |
| `linux-debian-13-riscv64` | `riscv64` | `debian-riscv64`, `debian-13-riscv64`, `debian-trixie-riscv64`, `debian-stable-riscv64` | Debian 13 (trixie) |
| `linux-debian-14-amd64` | `amd64` | `debian-14`, `debian-forky`, `debian-testing` | Debian 14 (forky) |
| `linux-debian-14-arm64` | `arm64` | `debian-14-arm64`, `debian-forky-arm64`, `debian-testing-arm64` | Debian 14 (forky) |
| `linux-debian-desktop-12-amd64` | `amd64` | `debian-desktop-12`, `debian-desktop-bookworm`, `debian-desktop-oldstable` | Debian 12 Desktop (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-debian-desktop-12-arm64` | `arm64` | `debian-desktop-12-arm64`, `debian-desktop-bookworm-arm64`, `debian-desktop-oldstable-arm64` | Debian 12 Desktop (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-debian-desktop-13-amd64` | `amd64` | `debian-desktop`, `debian-desktop-13`, `debian-desktop-trixie`, `debian-desktop-stable` | Debian 13 Desktop (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-debian-desktop-13-arm64` | `arm64` | `debian-desktop-arm64`, `debian-desktop-13-arm64`, `debian-desktop-trixie-arm64`, `debian-desktop-stable-arm64` | Debian 13 Desktop (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-debian-desktop-14-amd64` | `amd64` | `debian-desktop-14`, `debian-desktop-forky`, `debian-desktop-testing` | Debian 14 Desktop (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-debian-desktop-14-arm64` | `arm64` | `debian-desktop-14-arm64`, `debian-desktop-forky-arm64`, `debian-desktop-testing-arm64` | Debian 14 Desktop (NetworkManager + GNOME, on-demand `--gui`) |
| `linux-alpine-3.25-amd64` | `amd64` | `alpine`, `alpine-3.25` | Alpine Linux 3.25 |
| `linux-alpine-3.25-arm64` | `arm64` | `alpine-arm64`, `alpine-3.25-arm64` | Alpine Linux 3.25 |
| `linux-amazonlinux-2023-amd64` | `amd64` | `amazonlinux`, `amazonlinux-2023`, `al2023` | Amazon Linux 2023 |
| `linux-amazonlinux-2023-arm64` | `arm64` | `amazonlinux-arm64`, `amazonlinux-2023-arm64`, `al2023-arm64` | Amazon Linux 2023 |
| `linux-amazonlinux-2027-amd64` | `amd64` | `amazonlinux-2027`, `al2027` | Amazon Linux 2027 (Preview) |
| `linux-amazonlinux-2027-arm64` | `arm64` | `amazonlinux-2027-arm64`, `al2027-arm64` | Amazon Linux 2027 (Preview) |
| `linux-arch-rolling-amd64` | `amd64` | `arch` | Arch Linux |
| `linux-fedora-45-amd64` | `amd64` | `fedora`, `fedora-45` | Fedora 45 |
| `linux-fedora-45-arm64` | `arm64` | `fedora-arm64`, `fedora-45-arm64` | Fedora 45 |
| `linux-rocky-8-amd64` | `amd64` | `rocky-8`, `rocky` | Rocky Linux 8.10 |
| `linux-rocky-8-arm64` | `arm64` | `rocky-8-arm64`, `rocky-arm64` | Rocky Linux 8.10 |
| `linux-nixos-26.11-amd64` | `amd64` | `nixos`, `nixos-26.11` | NixOS 26.11 |
| `linux-nixos-26.11-arm64` | `arm64` | `nixos-arm64`, `nixos-26.11-arm64` | NixOS 26.11 |
| `linux-guix-1.5.0-amd64` | `amd64` | `guix`, `guix-1.5.0` | GNU Guix 1.5.0 |
| `linux-guix-1.5.0-arm64` | `arm64` | `guix-arm64`, `guix-1.5.0-arm64` | GNU Guix 1.5.0 |
| `linux-void-rolling-amd64` | `amd64` | `void` | Void Linux (glibc) |
| `linux-void-rolling-arm64` | `arm64` | `void-arm64` | Void Linux (glibc) |
| `linux-void-musl-rolling-amd64` | `amd64` | `void-musl` | Void Linux (musl) |
| `linux-void-musl-rolling-arm64` | `arm64` | `void-musl-arm64` | Void Linux (musl) |
| `linux-chimera-rolling-amd64` | `amd64` | `chimera` | Chimera Linux (musl) |
| `linux-chimera-rolling-arm64` | `arm64` | `chimera-arm64` | Chimera Linux (musl) |
| `linux-openwrt-25.12-amd64` | `amd64` | `openwrt`, `openwrt-25.12` | OpenWrt 25.12 |
| `linux-openwrt-25.12-arm64` | `arm64` | `openwrt-arm64`, `openwrt-25.12-arm64` | OpenWrt 25.12 |
| `windows-server-2022-amd64` | `amd64` | `windows`, `windows-2022` | Windows Server 2022 + migration snapshot |
| `windows-server-2025-amd64` | `amd64` | `windows-2025` | Windows Server 2025 + migration snapshot |
| `macos-15-arm64` | `arm64` | `macos-15`, `macos-sequoia`, `sequoia` | macOS 15 (Sequoia, Tart OCI + mantsana) |
| `macos-26-arm64` | `arm64` | `macos`, `macos-26`, `macos-tahoe`, `tahoe` | macOS 26 (Tahoe, Tart OCI + mantsana) |
| `freebsd-15.2-amd64` | `amd64` | `freebsd`, `freebsd-15.2` | FreeBSD 15.2-RELEASE |
| `freebsd-15.2-arm64` | `arm64` | `freebsd-arm64`, `freebsd-15.2-arm64` | FreeBSD 15.2-RELEASE |
| `netbsd-11.1-amd64` | `amd64` | `netbsd`, `netbsd-11.1` | NetBSD 11.1 |
| `netbsd-11.1-arm64` | `arm64` | `netbsd-arm64`, `netbsd-11.1-arm64` | NetBSD 11.1 |
| `openbsd-8.0-amd64` | `amd64` | `openbsd`, `openbsd-8.0` | OpenBSD 8.0 |
| `openbsd-8.0-arm64` | `arm64` | `openbsd-arm64`, `openbsd-8.0-arm64` | OpenBSD 8.0 |
| `dragonfly-6.4.2-amd64` | `amd64` | `dragonfly`, `dragonfly-6.4.2`, `dragonflybsd` | DragonFly BSD 6.4.2 |
| `illumos-omnios-r151060-amd64` | `amd64` | `illumos`, `omnios` | illumos (OmniOS r151060) |
| `plan9-9legacy-386` | `386` | `plan9`, `9legacy` | Plan 9 (9legacy) |
| `plan9-9front-amd64` | `amd64` | `9front`, `plan9-9front` | Plan 9 (9front) |
| `android-blissos-20.2-amd64` | `amd64` | `android`, `blissos` | Android (BlissOS 20.2) |
| `fuchsia-34-amd64` | `amd64` | `fuchsia`, `fuchsia-34` | Google Fuchsia 34 (Zircon) |
| `fuchsia-34-arm64` | `arm64` | `fuchsia-arm64`, `fuchsia-34-arm64` | Google Fuchsia 34 (Zircon) |
| `haiku-r1beta6-amd64` | `amd64` | `haiku` | Haiku r1beta6 |
| `reactos-0.4.16-386` | `386` | `reactos`, `reactos-0.4.16` | ReactOS 0.4.16 |
| `serenity-rolling-amd64` | `amd64` | `serenity`, `serenityos` | SerenityOS (on-demand `--gui`, Dropbear SSH) |
| `hurd-debian-2025-amd64` | `amd64` | `hurd`, `hurd-amd64`, `debian-hurd` | Debian GNU/Hurd 2025 |
| `aix-7.3-ppc64` | `ppc64` | `aix`, `aix-7.3` | IBM AIX 7.3 (caller-supplied base image, patched QEMU pseries) |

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

## Related projects

The OStopia images exist primarily for Tailscale's CI and internal testing,
where we also use:

* **cigocacher** ([cmd](https://pkg.go.dev/tailscale.com/cmd/cigocacher)) & **gocached** ([cmd](https://pkg.go.dev/github.com/tailscale/tb/cmd/gocached) / [pkg](https://pkg.go.dev/github.com/tailscale/tb/gocache)): Go `GOCACHEPROG` client and shared remote build cache server.
* **gomodfs** ([repo](https://github.com/tailscale/gomodfs) / [cmd](https://pkg.go.dev/github.com/tailscale/gomodfs/cmd/gomodfs) / [pkg](https://pkg.go.dev/github.com/tailscale/gomodfs)): on-demand `GOMODCACHE` virtual filesystem served over FUSE, NFS, WebDAV, and WinFsp.
* **guestnet** ([pkg](https://pkg.go.dev/github.com/tailscale/tb/guestnet)): private per-VM userspace network stack (gVisor netstack) handling DHCP, DNS, IMDS, and logged egress without host bridges or firewall rules.
* **guestbd** ([cmd](https://pkg.go.dev/github.com/tailscale/tb/cmd/guestbd) / [pkg](https://pkg.go.dev/github.com/tailscale/tb/guestbd)): userspace NBD server layering ephemeral copy-on-write snapshots over shared read-only base VM images.

