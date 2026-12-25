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

| Canonical ID | Short Aliases | Description |
|---|---|---|
| `linux-ubuntu-24.04-amd64` | `ubuntu`, `ubuntu-24.04`, `linux` | Ubuntu 24.04 (noble) kernel + modular component rootfs |
| `linux-ubuntu-24.04-arm64` | `ubuntu-24.04-arm64`, `ubuntu-arm64` | Ubuntu 24.04 (noble) arm64 kernel + modular component rootfs |
| `linux-ubuntu-26.04-amd64` | `ubuntu-26.04` | Ubuntu 26.04 (resolute) amd64 kernel + modular component rootfs |
| `linux-ubuntu-26.04-arm64` | `ubuntu-26.04-arm64` | Ubuntu 26.04 (resolute) arm64 kernel + modular component rootfs |
| `linux-ubuntu-26.04-s390x` | `linux-s390x`, `ubuntu-s390x` | Ubuntu 26.04 big-endian s390x QEMU TCG image |
| `linux-alpine-3.25-amd64` | `alpine`, `alpine-3.25` | Alpine Linux 3.25 |
| `linux-arch-rolling-amd64` | `arch` | Arch Linux |
| `linux-fedora-45-amd64` | `fedora`, `fedora-45` | Fedora 45 |
| `linux-rocky-8-amd64` | `rocky-8`, `rocky` | Rocky Linux 8.10 |
| `linux-nixos-26.11-amd64` | `nixos`, `nixos-26.11` | NixOS 26.11 |
| `linux-void-rolling-amd64` | `void` | Void Linux (glibc) |
| `linux-openwrt-25.12-amd64` | `openwrt`, `openwrt-25.12` | OpenWrt 25.12 |
| `windows-server-2022-amd64` | `windows`, `windows-2022` | Windows Server 2022 + migration snapshot |
| `windows-server-2025-amd64` | `windows-2025` | Windows Server 2025 + migration snapshot |
| `freebsd-15.0-amd64` | `freebsd`, `freebsd-15.0` | FreeBSD 15.0-RELEASE |
| `openbsd-8.0-amd64` | `openbsd`, `openbsd-8.0` | OpenBSD 8.0 |
| `illumos-omnios-r151060-amd64` | `illumos`, `omnios` | illumos (OmniOS r151060) |
| `plan9-9legacy-386` | `plan9`, `9legacy` | Plan 9 (9legacy 386) |
| `plan9-9front-amd64` | `9front`, `plan9-9front` | Plan 9 (9front amd64) |
| `android-blissos-20.2-amd64` | `android`, `blissos` | Android (BlissOS 20.2) |
| `haiku-r1beta6-amd64` | `haiku` | Haiku r1beta6 |
| `hurd-debian-2025-amd64` | `hurd`, `hurd-amd64`, `debian-hurd` | Debian GNU/Hurd 2025 |
| `hostkernel-nitro-6.18-amd64` | `nitrohostkernel`, `nitro-host-kernel` | Nitro Sandbox host Linux kernel `.deb` |

## Quick Examples

```sh
go run ./cmd/ostopia list
go run ./cmd/ostopia list --os=linux --arch=arm64
go run ./cmd/ostopia ubuntu --list-targets
go run ./cmd/ostopia linux-ubuntu-24.04-amd64 --graph push
go run ./cmd/ostopia alpine build
go run ./cmd/ostopia ubuntu --use-cache --web=:8080 build
```

## Using OStopia as a Library (Modular Ubuntu Policy)

`guests/ubuntu` separates the base Ubuntu OS build from repository-specific
cache policy. External wrappers (such as a private repo's CI image builder)
start from `ubuntu.New` or pass `CustomizeUbuntu` to `all.NewRegistry` and
dynamically attach their own components via `AddComponent`:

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

## Package Overview

- `buildy`: Two-phase Go-native DAG build engine (`Run` + `HashFunc`, isolated
  `DockerContext`, `embed.FS` hashing, `tb/sparse` output hashing, S3/ECR/buildx
  caches with unstable-to-stable fallback reads, plain CI logs, and `--web`
  HTTP status UI).
- `image`: Structured `Spec` labels, `Manifest`, `ImageMetadata`, and local/S3
  resolvers (`ResolveVersion`, `ResolveVersionS3`).
- `ostopia` (root package): `Config`, `Builder`, alias-aware `Registry`,
  `Download`, flock-serialized `EnsureBins`, `EnsureQEMU`, `EnsureFirecrackerInS3`,
  `MintVersionDir`, `WriteManifest`, and `Publish`.
- `vmm/qemu`, `vmm/firecracker`: Pinned VMM release constants and embedded
  `Dockerfile.qemu`.
- `qemubuild`: Arch-aware QEMU VM runner, dynamic free SSH ports, SSH helpers,
  `CloudInitBuilder`, `SerialConsole`, and `QMPClient`.
- `guests/*`: Individual OS builders and `guests/all` registry wiring.
- `cmd/ostopia`: Standalone CLI.
