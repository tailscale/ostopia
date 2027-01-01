#!/usr/bin/env bash
#
# Usage: ./provision.sh
#
# provision.sh installs all the tools that CI runners need available in the
# Firecracker image. It is invoked within a privileged container environment by
# image.sh.
set -euo pipefail

# The chroot inherits the container's hostname but has its own /etc/hosts
# from debootstrap. Add the hostname so sudo doesn't warn about it.
echo "127.0.0.1 $(hostname)" >> /etc/hosts

DPKG_ARCH="$(dpkg --print-architecture)"

if compgen -G "/mnt/root/linux-image-*.deb" >/dev/null; then
    echo "=== provision.sh: installing kernel .deb ==="
    eatmydata dpkg -i /mnt/root/linux-image-*.deb
fi

# /sbin/init will be the guest VM's init system (this will be configured via
# kernel boot args).
if [ ! -e /sbin/init ]; then
    ln -sf /usr/lib/systemd/systemd /sbin/init
fi

echo "=== provision.sh: creating ubuntu user ==="
# GitHub Actions runner and other things that run on the guest VM will run as
# ubuntu user.
# Use explicit uid/gid 1234 (not the default 1000) so we don't accidentally
# depend on matching the build host's uid, which also happens to be 1000.
groupadd -g 1234 ubuntu
useradd -m -s /bin/bash -u 1234 -g 1234 ubuntu
passwd -d ubuntu
passwd -d root
usermod -aG sudo ubuntu
sed -i 's/#PermitEmptyPasswords no/PermitEmptyPasswords yes/' /etc/ssh/sshd_config
echo "PasswordAuthentication yes" >> /etc/ssh/sshd_config

# This prevents systemd from waiting for serial console devices (we pass
# console via kernel boot args).
systemctl mask serial-getty@ttyS0.service serial-getty@ttyAMA0.service

# Ensure DNS works during provisoning by adding a fallback nameserver
# (systemd-resolved may not be fully functional in chroot environment)
# https://wiki.archlinux.org/title/Chroot
if ! grep -q nameserver /etc/resolv.conf 2>/dev/null; then
    echo "nameserver 8.8.8.8" >> /etc/resolv.conf
fi

# shellcheck source=/dev/null # linux platform-specific path, don't naively
# try to follow it on other platforms, e.g. macOS
# For Ubuntu 24.04 VERSION_CODENAME=noble
VERSION_CODENAME="$(. /etc/os-release && echo "$VERSION_CODENAME")"

echo "=== provision.sh: configuring apt repos ==="
# dnsutils seemed to be needed for DNS resolution to work at all
# nfs-common so that we can use Go module cache over NFS https://github.com/tailscale/gomodfs
# Docker, build-essential,jq are needed for CI tests.
# postgres is also used in some corp tests.
# amazon-ecr-credential-helper provides docker-credential-ecr-login for k8s-operator e2e tests.
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg
chmod a+r /etc/apt/keyrings/docker.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable" \
  > /etc/apt/sources.list.d/docker.list

curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc | gpg --dearmor -o /etc/apt/keyrings/postgresql.gpg
chmod a+r /etc/apt/keyrings/postgresql.gpg
echo "deb [arch=$DPKG_ARCH signed-by=/etc/apt/keyrings/postgresql.gpg] https://apt.postgresql.org/pub/repos/apt $VERSION_CODENAME-pgdg main" \
  > /etc/apt/sources.list.d/pgdg.list

if [ "$DPKG_ARCH" = "amd64" ] || [ "$DPKG_ARCH" = "i386" ]; then
    UBUNTU_ARCHIVE="https://archive.ubuntu.com/ubuntu"
    UBUNTU_SECURITY="https://security.ubuntu.com/ubuntu"
else
    UBUNTU_ARCHIVE="https://ports.ubuntu.com/ubuntu-ports"
    UBUNTU_SECURITY="https://ports.ubuntu.com/ubuntu-ports"
fi

cat <<EOF >> /etc/apt/sources.list
deb $UBUNTU_ARCHIVE $VERSION_CODENAME universe
deb $UBUNTU_ARCHIVE $VERSION_CODENAME-updates main universe
deb $UBUNTU_SECURITY $VERSION_CODENAME-security main universe
EOF

# Download packages in parallel to reduce wall-clock time.
cat > /etc/apt/apt.conf.d/99parallel-downloads <<'EOF'
APT::Acquire::Queue-Mode "access";
Acquire::http::Pipeline-Depth "10";
Acquire::Languages "none";
EOF

echo "=== provision.sh: apt-get update ==="
eatmydata apt-get update
# debootstrap installs from the release "pocket" (Debian "suite") only; pick up -updates and -security.
echo "=== provision.sh: apt-get full-upgrade ==="
eatmydata apt-get full-upgrade -y
echo "=== provision.sh: apt-get install ==="
eatmydata apt-get install -y --no-install-recommends \
	dnsutils nfs-common \
	docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin \
	amazon-ecr-credential-helper \
	build-essential pkg-config jq unzip \
	e2fsprogs \
	postgresql-17 postgresql-contrib-17 libreadline-dev postgresql-client-17 \
	screen tmux less \
	mtr-tiny nmap tcpdump lsof psmisc strace iputils-ping \
	emacs-nox vim nano \
	sysstat lsb-release file zstd

# Playwright chromium system dependencies, so the "playwright
# install-deps chromium" step in CI jobs is fast: most packages will
# already be installed, avoiding apt-get downloads on each run.
# This is the "ubuntu24.04-x64" chromium + tools list from
# packages/playwright-core/src/server/registry/nativeDeps.ts in the
# playwright repo (v1.59.1, the version pinned in
# control/adminhttp/panel/pnpm-lock.yaml). If a playwright upgrade starts
# failing with "Host system is missing dependencies", refresh this list
# from that file.
#
# We might do this differently later (e.g. nixpkgs' playwright-driver
# with its patched browsers, which would need no system deps at all),
# but this is the simple thing for now. Note that this only covers the
# shared libraries and fonts; the browser binaries themselves are still
# downloaded separately (see tailscale/corp#42044 for caching those).
echo "=== provision.sh: apt-get install (playwright chromium deps) ==="
if [ "$VERSION_CODENAME" = "jammy" ]; then
	T64_PKGS=(libasound2 libatk-bridge2.0-0 libatk1.0-0 libatspi2.0-0 libcups2 libglib2.0-0)
else
	T64_PKGS=(libasound2t64 libatk-bridge2.0-0t64 libatk1.0-0t64 libatspi2.0-0t64 libcups2t64 libglib2.0-0t64)
fi
eatmydata apt-get install -y --no-install-recommends \
	`# chromium deps` \
	"${T64_PKGS[@]}" \
	libcairo2 libdbus-1-3 libdrm2 libgbm1 \
	libnspr4 libnss3 libpango-1.0-0 libx11-6 libxcb1 libxcomposite1 \
	libxdamage1 libxext6 libxfixes3 libxkbcommon0 libxrandr2 \
	`# tools` \
	xvfb fonts-noto-color-emoji fonts-unifont libfontconfig1 libfreetype6 \
	xfonts-cyrillic xfonts-scalable fonts-liberation fonts-ipafont-gothic \
	fonts-wqy-zenhei fonts-tlwg-loma-otf fonts-freefont-ttf

# The AWS CLI isn't packaged for noble, so use Amazon's installer. Latest at
# image-build time is fine; consumers (e.g. the k8s-operator-e2e workflow)
# only need a recent-ish v2.
echo "=== provision.sh: installing aws cli ==="
case "$DPKG_ARCH" in
    amd64) AWS_ARCH="x86_64" ;;
    arm64) AWS_ARCH="aarch64" ;;
    *) echo "unsupported arch for awscli: $DPKG_ARCH" >&2; exit 1 ;;
esac
curl -fsSL "https://awscli.amazonaws.com/awscli-exe-linux-${AWS_ARCH}.zip" -o /tmp/awscliv2.zip
unzip -q /tmp/awscliv2.zip -d /tmp
/tmp/aws/install
rm -rf /tmp/awscliv2.zip /tmp/aws

# kind and kubectl, to run Kubernetes clusters in the VM. Each one is a
# pinned release, checked against the SHA-256 that its project publishes.
# Keep kind at the sigs.k8s.io/kind version in tailscale.com's go.mod.
echo "=== provision.sh: installing kind and kubectl ==="
KIND_VERSION=v0.33.0
KUBECTL_VERSION=v1.37.4
case "$DPKG_ARCH" in
    amd64)
        KIND_SHA256=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
        KUBECTL_SHA256=dbb78632a3ce9f64c5dbe98bf4200d3063ef67f806745cdf95caf0e1497f4ca8
        ;;
    arm64)
        KIND_SHA256=20022bee6cfcd5086cb7234d218e3454e6090022f2a8f55d1fa7fcf42c3867a2
        KUBECTL_SHA256=266da77a984d697e61062c7e37ddfee81b95804913ea7e564a9188a04784d871
        ;;
    *) echo "unsupported arch for kind/kubectl: $DPKG_ARCH" >&2; exit 1 ;;
esac
curl -fsSL --retry 3 -o /tmp/kind "https://github.com/kubernetes-sigs/kind/releases/download/${KIND_VERSION}/kind-linux-${DPKG_ARCH}"
echo "$KIND_SHA256  /tmp/kind" | sha256sum -c --quiet
install -m 0755 /tmp/kind /usr/local/bin/kind
curl -fsSL --retry 3 -o /tmp/kubectl "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${DPKG_ARCH}/kubectl"
echo "$KUBECTL_SHA256  /tmp/kubectl" | sha256sum -c --quiet
install -m 0755 /tmp/kubectl /usr/local/bin/kubectl
rm -f /tmp/kind /tmp/kubectl

echo "=== provision.sh: post-apt config (docker, postgres, systemd, cleanup) ==="
usermod -aG docker ubuntu

# The postgresql-17 package creates the 17/main cluster during install, and
# its postgresql.conf includes conf.d. CI test data is disposable, so turn
# off durability to make tests faster. Each test does DROP DATABASE, which
# forces a checkpoint. With fsync on, these checkpoints wait on disk syncs.
# See tailscale/corp#51553.
cat > /etc/postgresql/17/main/conf.d/99-ci.conf <<'EOF'
max_connections = 1000
fsync = off
full_page_writes = off
synchronous_commit = off
EOF
chown postgres:postgres /etc/postgresql/17/main/conf.d/99-ci.conf

# Additional caching is installed by components inside the Makefile
# such as the component-pnpmcache Makefile target.

# Preserve the image's existing iptables config and keep its IPv4 and IPv6
# tools on the same backend. The kernel also supports nftables because nested
# workloads, including UBI-based k8s-operator containers, use the nft backend.
#
# TODO(tomhjp): With nft support now built into the kernel, we can probably
# remove this with some further testing against our current CI jobs.
if [ -x /usr/sbin/iptables-legacy ]; then
    update-alternatives --set iptables /usr/sbin/iptables-legacy
fi
if [ -x /usr/sbin/ip6tables-legacy ]; then
    update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy
fi

# Socket-activate Docker so it starts on first use rather than at boot,
# saving ~0.3s off VM boot time. docker.service Wants containerd, so
# containerd also starts on first use.
systemctl disable docker.service containerd.service
systemctl enable docker.socket

# Disable NFS client daemons we do not need because gomodfs uses NFSv3 with
# explicit port/mountport and nolock. Enabling nfs-client.target pulls in
# run-rpc_pipefs.mount before remote-fs.target, which often hits systemd's
# 5/1s mountinfo ratelimit during early boot and stalls SSH logins by ~1s.
systemctl disable nfs-client.target rpcbind.service rpcbind.socket
systemctl mask run-rpc_pipefs.mount

# Move binfmt_misc mounting and registration off the critical path to ssh.socket.
# By default, sysinit.target pulls in proc-sys-fs-binfmt_misc.automount and
# systemd-binfmt.service with Before=sysinit.target. Registering python3's
# binfmt.d entry trips the autofs mount during early boot, pushing PID 1 over
# its hardcoded 5/1s /proc/self/mountinfo ratelimit and stalling ssh.socket by
# ~930ms on multi-vCPU VMs. Mask the automount (saving one mountinfo event) and
# defer both the direct mount and systemd-binfmt until after ssh.socket,
# user-runtime-dir@1234.service, and multi-user.target are active so binfmt_misc
# still works without delaying SSH or first login.
systemctl mask proc-sys-fs-binfmt_misc.automount
mkdir -p /etc/systemd/system/proc-sys-fs-binfmt_misc.mount.d
cat > /etc/systemd/system/proc-sys-fs-binfmt_misc.mount.d/after-boot.conf <<'EOF'
[Unit]
After=sockets.target ssh.socket user-runtime-dir@1234.service multi-user.target
EOF
sed -e 's/^Before=sysinit\.target shutdown\.target$/Before=shutdown.target/' \
    -e 's/^After=proc-sys-fs-binfmt_misc\.automount$/Requires=proc-sys-fs-binfmt_misc.mount/' \
    -e 's/^After=local-fs\.target$/After=local-fs.target sockets.target ssh.socket user-runtime-dir@1234.service multi-user.target/' \
    /usr/lib/systemd/system/systemd-binfmt.service \
    > /etc/systemd/system/systemd-binfmt.service
if grep -q '^Before=.*sysinit\.target' /etc/systemd/system/systemd-binfmt.service; then
    echo "ERROR: failed to remove Before=sysinit.target from systemd-binfmt.service" >&2
    exit 1
fi

# Start ubuntu's systemd user manager at boot rather than on ciguestlet's
# first SSH login, where pam_systemd waits on it.
mkdir -p /var/lib/systemd/linger
touch /var/lib/systemd/linger/ubuntu

# Mount the gomodfs Go module cache during boot when ciguestlet asks for it
# on the kernel command line, rather than after ciguestlet's first SSH login.
# Without ciguestlet.gomodfs_src= the unit doesn't run, and ciguestlet mounts
# it over SSH as before.
#
# If ciguestlet also passes ciguestlet.gomodfs_store=, the URL of a gomodfs
# remote store API, the guest runs gomodfs itself with that store and mounts
# it with FUSE, so that file system operations don't leave the guest. If that
# mount doesn't come up, it mounts gomodfs_src over NFS instead.
cat > /usr/local/sbin/ciguestlet-gomodfs-server <<'EOF'
#!/bin/sh
# ciguestlet-gomodfs-server runs gomodfs, mounting the Go module cache with
# FUSE, with the remote store named on the kernel command line.
set -eu
store=
for arg in $(cat /proc/cmdline); do
	case $arg in
	ciguestlet.gomodfs_store=*) store=${arg#*=} ;;
	esac
done
[ -n "$store" ]
mnt=/home/ubuntu/go/pkg/mod
# A restart after a crash finds the dead mount in the way.
# Use findmnt instead of mountpoint so we don't stat a dead FUSE mountpoint.
if findmnt -n "$mnt" >/dev/null 2>&1; then umount -l "$mnt"; fi
install -d -o ubuntu -g ubuntu /home/ubuntu/go /home/ubuntu/go/pkg "$mnt"
exec /usr/local/bin/gomodfs --mount="$mnt" --remote-store="$store" --mem-limit-mb=512
EOF
chmod 0755 /usr/local/sbin/ciguestlet-gomodfs-server
cat > /etc/systemd/system/ciguestlet-gomodfs-server.service <<'EOF'
[Unit]
Description=gomodfs FUSE mount of the Go module cache
ConditionKernelCommandLine=ciguestlet.gomodfs_store
ConditionPathExists=/usr/local/bin/gomodfs
DefaultDependencies=no
After=local-fs.target

[Service]
Type=exec
# Root, to mount FUSE with mount(2) and allow_other (gomodfs's defaults as
# root); the image has no fusermount.
ExecStart=/usr/local/sbin/ciguestlet-gomodfs-server
Restart=on-failure
RestartSec=1s
EOF

cat > /usr/local/sbin/ciguestlet-gomodfs <<'EOF'
#!/bin/sh
# ciguestlet-gomodfs mounts the gomodfs module cache named by ciguestlet on the
# kernel command line and then tells ciguestlet that it's mounted, and from
# which server: the guest's own (see ciguestlet-gomodfs-server) or ciguestlet's.
set -eu
src= opts=
for arg in $(cat /proc/cmdline); do
	case $arg in
	ciguestlet.gomodfs_src=*) src=${arg#*=} ;;
	ciguestlet.gomodfs_opts=*) opts=${arg#*=} ;;
	esac
done
[ -n "$src" ] && [ -n "$opts" ]
mnt=/home/ubuntu/go/pkg/mod
install -d -o ubuntu -g ubuntu /home/ubuntu/go /home/ubuntu/go/pkg /home/ubuntu/.cache
server=ciguestlet
if systemctl -q is-active ciguestlet-gomodfs-server.service; then
	# Wait up to about 3s for its FUSE mount; it takes milliseconds.
	i=0
	while [ $i -lt 60 ] && [ "$(findmnt -n -o SOURCE "$mnt" || true)" != gomodfs ] && systemctl -q is-active ciguestlet-gomodfs-server.service; do
		sleep 0.05
		i=$((i + 1))
	done
	if [ "$(findmnt -n -o SOURCE "$mnt" || true)" = gomodfs ]; then
		server=guest
	else
		echo "the guest's gomodfs didn't mount; mounting $src" >&2
	fi
fi
if [ "$server" != guest ]; then
	# Stop the server even if it is in auto-restart, so a later restart
	# does not unmount the NFS fallback.
	systemctl stop ciguestlet-gomodfs-server.service 2>/dev/null || true
	if findmnt -n "$mnt" >/dev/null 2>&1; then umount -l "$mnt"; fi
	install -d -o ubuntu -g ubuntu "$mnt"
	mount -t nfs -o "$opts" "$src" "$mnt"
fi
# So that ./tool/go finds the Tailscale Go toolchain via gomodfs.
rm -rf /home/ubuntu/.cache/tsgo
ln -s "$mnt/tsgo-linux-$(dpkg --print-architecture)" /home/ubuntu/.cache/tsgo
chown -h ubuntu:ubuntu /home/ubuntu/.cache/tsgo
curl -fsS -m 2 --retry 3 --retry-delay 0 -X POST "http://169.254.169.254/ciguestlet/gomodfs-mounted?server=$server" >/dev/null
EOF
chmod 0755 /usr/local/sbin/ciguestlet-gomodfs
cat > /etc/systemd/system/ciguestlet-gomodfs.service <<'EOF'
[Unit]
Description=Mount the gomodfs Go module cache for ciguestlet
ConditionKernelCommandLine=ciguestlet.gomodfs_src
DefaultDependencies=no
# Mounting NFS before remote-fs.target sometimes held up logins by about 1s.
After=local-fs.target remote-fs.target ciguestlet-gomodfs-server.service
Wants=ciguestlet-gomodfs-server.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/ciguestlet-gomodfs

[Install]
WantedBy=multi-user.target
EOF
systemctl enable ciguestlet-gomodfs.service

# Tell ciguestlet what this image can do, in the version string that sshd
# sends first on every connection. It must match tailscale.io/ci/ciconst's
# GuestVersionPrefix and LinuxGuestVersion; TestProvisionGuestVersion checks.
echo "VersionAddendum ciguestlet-guest-v2" > /etc/ssh/sshd_config.d/ciguestlet.conf

# https://github.com/firecracker-microvm/firecracker/blob/8208ee8ca0ab6e43fe0c22a7d9cb41b5045d4ef4/resources/chroot.sh#L49
rm -f /etc/systemd/system/multi-user.target.wants/systemd-resolved.service
rm -f /etc/systemd/system/dbus-org.freedesktop.resolve1.service
rm -f /etc/systemd/system/sysinit.target.wants/systemd-timesyncd.service


# https://github.com/firecracker-microvm/firecracker/blob/8208ee8ca0ab6e43fe0c22a7d9cb41b5045d4ef4/resources/chroot.sh#L67-L69
ln -s /dev/null /etc/systemd/network/99-default.link

# https://github.com/firecracker-microvm/firecracker/blob/8208ee8ca0ab6e43fe0c22a7d9cb41b5045d4ef4/resources/chroot.sh#L67-L69
systemctl disable e2scrub_reap.service
rm -vf /etc/systemd/system/timers.target.wants/*

# https://github.com/firecracker-microvm/firecracker/blob/8208ee8ca0ab6e43fe0c22a7d9cb41b5045d4ef4/resources/chroot.sh#L67-L69
rm -rf /usr/share/{doc,man,info,locale}

# GitHub Actions runner is installed by the ghrunner component tarball
# (cmd/ciguestlet/build/linuxbase/ghrunner), extracted in image.sh.

echo "fc-ubuntu" > /etc/hostname
cat > /etc/hosts <<EOF
127.0.0.1   localhost
127.0.1.1   fc-ubuntu
EOF

# Nix is installed by the component-nix Makefile target.

# Terraform providers and .terraformrc are installed by the
# component-terraform Makefile target.

echo "=== provision.sh: final fixups ==="
# Make /etc/resolv.conf a link so that nameservers can be configured via kernel boot args.
# https://github.com/firecracker-microvm/firecracker/issues/5172
rm -rf /etc/resolv.conf
ln -s /proc/net/pnp /etc/resolv.conf

# Aggressive dirty page tunables to minimize background writeback to disk.
# Let pages stay dirty in memory as long as possible since these VMs are
# short-lived and disposable.
cat > /etc/sysctl.d/99-ci-yolo-disk.conf <<'EOF'
# Allow up to 80% of memory to be dirty before processes must do writeback.
vm.dirty_ratio = 80
# Don't start background writeback until 70% of memory is dirty.
vm.dirty_background_ratio = 70
# Let dirty pages linger for 1 hour before they're considered "old".
vm.dirty_expire_centisecs = 360000
# Only wake the writeback thread once per hour.
vm.dirty_writeback_centisecs = 360000
EOF

# inotify limits for kind: a kind node runs kubelet + many containers which
# collectively consume far more watches/instances than the Ubuntu defaults.
# https://kind.sigs.k8s.io/docs/user/known-issues/#pod-errors-due-to-too-many-open-files
cat > /etc/sysctl.d/99-kind.conf <<'EOF'
fs.inotify.max_user_watches = 524288
fs.inotify.max_user_instances = 512
EOF

# GitHub Actions CI workflows use this file to distinguish ephemeral runners.
touch /home/ubuntu/.is-ephemeral-build-vm
