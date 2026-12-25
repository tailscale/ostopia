// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package image

import (
	jsonv1 "encoding/json"
	"fmt"
	"os"
)

// MetadataPath is the HTTP path on a guest-facing IMDS server that serves an
// [ImageMetadata] JSON object describing the base image the guest booted from.
const MetadataPath = "/ciguestlet/image-metadata"

// ImageMetadata is the JSON response served at [MetadataPath].
type ImageMetadata struct {
	Spec       *Spec      `json:"spec,omitzero"`
	OS         string     `json:"os,omitzero"`
	Hypervisor Hypervisor `json:"hypervisor,omitzero"`
	Manifest   *Manifest  `json:"manifest,omitzero"`
	TartImage  string     `json:"tart_image,omitzero"`
}

// Channel is a release channel for a guest VM image.
type Channel string

const (
	// ChannelStable serves production CI and default guest VMs.
	ChannelStable Channel = "stable"

	// ChannelUnstable marks a candidate image published for pre-merge
	// validation. Version directories holding one are suffixed with
	// UnstableVersionSuffix.
	ChannelUnstable Channel = "unstable"
)

// UnstableVersionSuffix is appended to the <timestamp>-<githash> version
// directory name of an unstable image, e.g.
// "2026-06-04T091200Z-a1b2c3d4e5-unstable".
const UnstableVersionSuffix = "-unstable"

// Manifest holds metadata about a built VM image, written as manifest.json
// alongside the image artifacts locally and in S3.
type Manifest struct {
	Schema          int               `json:"schema"`
	ID              string            `json:"id,omitzero"`                // canonical Spec.ID(), e.g. "linux-ubuntu-24.04-amd64"
	OS              string            `json:"os"`                         // OS family or legacy OS identifier
	Distro          string            `json:"distro,omitzero"`            // distro or variant, e.g. "ubuntu", "alpine", "server"
	OSVersion       string            `json:"os_version,omitzero"`        // OS release version, e.g. "24.04", "2025", "15.0"
	Arch            string            `json:"arch,omitzero"`              // target CPU arch, e.g. "amd64", "arm64", "s390x"
	Hypervisor      Hypervisor        `json:"hypervisor,omitzero"`        // optional VMM hint ("qemu", "firecracker")
	DiskFile        string            `json:"disk_file"`                  // disk image filename, e.g. "disk.qcow2"
	KernelFile      string            `json:"kernel_file,omitzero"`       // direct-boot kernel filename, e.g. "kernel"
	InitrdFile      string            `json:"initrd_file,omitzero"`       // initial RAM disk or plan9.ini filename
	EFIKernelFile   string            `json:"efi_kernel_file,omitzero"`   // EFI-stub kernel filename, e.g. "kernel.efi"
	SnapshotFile    string            `json:"snapshot_file,omitzero"`     // optional VM migration snapshot filename
	BootExtentsFile string            `json:"boot_extents_file,omitzero"` // optional boot extents archive filename
	Channel         Channel           `json:"channel"`                    // release channel (ChannelStable or ChannelUnstable)
	BuildTime       string            `json:"build_time"`
	GitHash         string            `json:"git_hash"`
	Version         string            `json:"version,omitzero"` // version dir holding the image
	BuildHost       BuildHost         `json:"build_host"`
	QEMU            *QEMUInfo         `json:"qemu,omitzero"`
	Firecracker     *FirecrackerInfo  `json:"firecracker,omitzero"`
	Buildkite       map[string]string `json:"buildkite,omitzero"`
}

// Spec returns the structured [Spec] recorded in m.
func (m *Manifest) Spec() Spec {
	return Spec{
		OS:      m.OS,
		Distro:  m.Distro,
		Version: m.OSVersion,
		Arch:    m.Arch,
	}
}

// BuildHost holds the build host's metadata at image build time.
type BuildHost struct {
	Hostname string `json:"hostname"`
	GOOS     string `json:"goos"`
	GOARCH   string `json:"goarch"`
}

// QEMUInfo holds image metadata for QEMU-built guest images.
type QEMUInfo struct {
	Binary    string `json:"binary"`
	Version   string `json:"version"`
	CPU       string `json:"cpu,omitempty"`
	Machine   string `json:"machine"`
	USBTablet bool   `json:"usb_tablet,omitzero"`
}

// FirecrackerInfo holds Linux kernel metadata for direct-boot Linux images.
type FirecrackerInfo struct {
	KernelVersion string `json:"kernel_version"`
}

// WriteFile encodes m as indented JSON and writes it to path.
func (m *Manifest) WriteFile(path string) error {
	buf, err := jsonv1.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling manifest: %w", err)
	}
	buf = append(buf, '\n')
	if err := os.WriteFile(path, buf, 0644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
