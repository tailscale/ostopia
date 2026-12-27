// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

// onDemandGUISetupSnippet configures a desktop Linux guest so that default
// boots stop at multi-user.target (fast headless CI with authentic desktop
// networking daemons running and no X/Wayland/display-manager overhead), while
// booting with either the SMBIOS Type 11 systemd credential
// (io.systemd.credential:ostopia.gui=1) or kernel parameter ostopia.gui=1
// starts graphical.target on demand.
const onDemandGUISetupSnippet = `
systemctl set-default multi-user.target
cat <<'EOF' > /etc/systemd/system/ostopia-gui.service
[Unit]
Description=Start graphical.target when requested via SMBIOS credential or kernel cmdline
After=multi-user.target
ConditionCredential=|ostopia.gui
ConditionKernelCommandLine=|ostopia.gui=1

[Service]
Type=oneshot
ExecStart=/bin/systemctl start --no-block graphical.target

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable ostopia-gui.service
`

// grubHeadlessSetupSnippet configures GRUB for zero-delay headless serial boot
// so the built image boots cleanly without a VGA device on QEMU, thv, and Nitro.
const grubHeadlessSetupSnippet = `
if [ -f /etc/default/grub ]; then
	mkdir -p /etc/default/grub.d
	cat <<'EOF' > /etc/default/grub.d/99-ostopia-serial.cfg
GRUB_TIMEOUT=0
GRUB_RECORDFAIL_TIMEOUT=0
GRUB_GFXPAYLOAD_LINUX=text
EOF
	if [ "$(uname -m)" = "x86_64" ]; then
		cat <<'EOF' >> /etc/default/grub.d/99-ostopia-serial.cfg
GRUB_TERMINAL="serial"
GRUB_SERIAL_COMMAND="serial --speed=115200 --unit=0 --word=8 --parity=no --stop=1"
EOF
	fi
	update-grub
fi
`
