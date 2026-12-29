// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package fuchsia

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	zbiTypeContainer     = 0x544f4f42 // "BOOT"
	zbiTypeStorageKernel = 0x5254534b // "KSTR"
	zbiTypeStorageBootfs = 0x42534642 // "BFSB"
	zbiTypeCmdline       = 0x4c444d43 // "CMDL"
	zbiItemMagic         = 0xb5781729
	zbiItemNoCRC32       = 0x4a87e8d6
	zbiFlagVersion       = 0x00010000
	zbiFlagCompressed    = 0x00000001

	bootfsMagic    = 0xa56d3ff9
	bootfsPageSize = 4096
)

type zbiHeader struct {
	Type      uint32
	Length    uint32
	Extra     uint32
	Flags     uint32
	Reserved0 uint32
	Reserved1 uint32
	Magic     uint32
	CRC32     uint32
}

type bootfsEntry struct {
	name    []byte
	dataLen uint32
	dataOff uint32
}

// InjectAuthorizedKeys parses a Fuchsia Zircon Boot Image (ZBI), decompresses
// its BOOTFS item (BFSB), inserts or replaces "data/ssh/authorized_keys" with
// authorizedKeys, re-compresses the BOOTFS item with zstd, and returns the
// updated ZBI bytes.
func InjectAuthorizedKeys(zbiBytes, authorizedKeys []byte) ([]byte, error) {
	if len(zbiBytes) < 32 {
		return nil, fmt.Errorf("zbi too short (%d bytes)", len(zbiBytes))
	}
	var cont zbiHeader
	if err := binary.Read(bytes.NewReader(zbiBytes[:32]), binary.LittleEndian, &cont); err != nil {
		return nil, err
	}
	if cont.Type != zbiTypeContainer || cont.Magic != zbiItemMagic {
		return nil, fmt.Errorf("invalid ZBI container header (type=%#x magic=%#x)", cont.Type, cont.Magic)
	}
	end := 32 + int(cont.Length)
	if end > len(zbiBytes) {
		return nil, fmt.Errorf("truncated ZBI container: header length %d exceeds file size %d", cont.Length, len(zbiBytes))
	}

	var itemsOut bytes.Buffer
	foundBootfs := false
	pos := 32
	for pos < end {
		if pos+32 > end {
			return nil, fmt.Errorf("truncated ZBI item header at offset %d", pos)
		}
		var ih zbiHeader
		if err := binary.Read(bytes.NewReader(zbiBytes[pos:pos+32]), binary.LittleEndian, &ih); err != nil {
			return nil, err
		}
		if ih.Magic != zbiItemMagic {
			return nil, fmt.Errorf("invalid ZBI item magic %#x at offset %d", ih.Magic, pos)
		}
		itemEnd := pos + 32 + int(ih.Length)
		if itemEnd > end {
			return nil, fmt.Errorf("truncated ZBI item payload at offset %d", pos)
		}
		payload := zbiBytes[pos+32 : itemEnd]
		pos = pos + 32 + alignUp(int(ih.Length), 8)

		if ih.Type == zbiTypeStorageBootfs && !foundBootfs {
			foundBootfs = true
			var rawBFS []byte
			if ih.Flags&zbiFlagCompressed != 0 {
				dec, err := zstd.NewReader(nil)
				if err != nil {
					return nil, fmt.Errorf("creating zstd decoder: %w", err)
				}
				rawBFS, err = dec.DecodeAll(payload, nil)
				dec.Close()
				if err != nil {
					return nil, fmt.Errorf("decompressing ZBI BOOTFS: %w", err)
				}
			} else {
				rawBFS = payload
			}

			patchedBFS, err := injectBootfsFile(rawBFS, "data/ssh/authorized_keys", authorizedKeys)
			if err != nil {
				return nil, fmt.Errorf("patching ZBI BOOTFS: %w", err)
			}

			enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
			if err != nil {
				return nil, fmt.Errorf("creating zstd encoder: %w", err)
			}
			comp := enc.EncodeAll(patchedBFS, nil)
			enc.Close()

			newIH := zbiHeader{
				Type:   ih.Type,
				Length: uint32(len(comp)),
				Extra:  uint32(len(patchedBFS)),
				Flags:  zbiFlagVersion | zbiFlagCompressed,
				Magic:  zbiItemMagic,
				CRC32:  zbiItemNoCRC32,
			}
			if err := binary.Write(&itemsOut, binary.LittleEndian, newIH); err != nil {
				return nil, err
			}
			itemsOut.Write(comp)
			writeZeroPad(&itemsOut, alignUp(len(comp), 8)-len(comp))
			continue
		}

		if err := binary.Write(&itemsOut, binary.LittleEndian, ih); err != nil {
			return nil, err
		}
		itemsOut.Write(payload)
		writeZeroPad(&itemsOut, alignUp(len(payload), 8)-len(payload))
	}

	if !foundBootfs {
		return nil, fmt.Errorf("no BFSB BOOTFS item found in ZBI")
	}

	var out bytes.Buffer
	newCont := zbiHeader{
		Type:   cont.Type,
		Length: uint32(itemsOut.Len()),
		Extra:  cont.Extra,
		Flags:  cont.Flags,
		Magic:  zbiItemMagic,
		CRC32:  zbiItemNoCRC32,
	}
	if err := binary.Write(&out, binary.LittleEndian, newCont); err != nil {
		return nil, err
	}
	out.Write(itemsOut.Bytes())
	return out.Bytes(), nil
}

func injectBootfsFile(bfs []byte, relPath string, data []byte) ([]byte, error) {
	if len(bfs) < 16 {
		return nil, fmt.Errorf("bootfs too short (%d bytes)", len(bfs))
	}
	magic := binary.LittleEndian.Uint32(bfs[0:4])
	dirSize := int(binary.LittleEndian.Uint32(bfs[4:8]))
	if magic != bootfsMagic {
		return nil, fmt.Errorf("invalid bootfs magic %#x", magic)
	}
	if 16+dirSize > len(bfs) {
		return nil, fmt.Errorf("bootfs directory size %d exceeds image size %d", dirSize, len(bfs))
	}

	target := []byte(relPath)
	var entries []bootfsEntry
	dp := 16
	for dp < 16+dirSize {
		if dp+12 > 16+dirSize {
			return nil, fmt.Errorf("truncated bootfs dirent at %d", dp)
		}
		nameLen := int(binary.LittleEndian.Uint32(bfs[dp : dp+4]))
		dataLen := binary.LittleEndian.Uint32(bfs[dp+4 : dp+8])
		dataOff := binary.LittleEndian.Uint32(bfs[dp+8 : dp+12])
		if dp+12+nameLen > 16+dirSize {
			return nil, fmt.Errorf("truncated bootfs dirent name at %d", dp)
		}
		rawName := bytes.TrimRight(bfs[dp+12:dp+12+nameLen], "\x00")
		dp += 12 + alignUp(nameLen, 4)
		if !bytes.Equal(rawName, target) {
			entries = append(entries, bootfsEntry{
				name:    append([]byte(nil), rawName...),
				dataLen: dataLen,
				dataOff: dataOff,
			})
		}
	}

	oldHeaderPages := alignUp(16+dirSize, bootfsPageSize)
	if oldHeaderPages > len(bfs) {
		return nil, fmt.Errorf("bootfs header pages %d exceed image size %d", oldHeaderPages, len(bfs))
	}

	newDirSize := 12 + alignUp(len(target)+1, 4)
	for _, e := range entries {
		newDirSize += 12 + alignUp(len(e.name)+1, 4)
	}
	newHeaderPages := alignUp(16+newDirSize, bootfsPageSize)
	shift := int64(newHeaderPages) - int64(oldHeaderPages)

	existingData := bfs[oldHeaderPages:]
	paddedExistingLen := alignUp(len(existingData), bootfsPageSize)
	newFileOff := uint32(newHeaderPages + paddedExistingLen)

	for i := range entries {
		entries[i].dataOff = uint32(int64(entries[i].dataOff) + shift)
	}
	entries = append(entries, bootfsEntry{
		name:    target,
		dataLen: uint32(len(data)),
		dataOff: newFileOff,
	})
	slices.SortFunc(entries, func(a, b bootfsEntry) int {
		return bytes.Compare(a.name, b.name)
	})

	var dirBuf bytes.Buffer
	for _, e := range entries {
		nameWithNul := append(append([]byte(nil), e.name...), 0)
		_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(len(nameWithNul)))
		_ = binary.Write(&dirBuf, binary.LittleEndian, e.dataLen)
		_ = binary.Write(&dirBuf, binary.LittleEndian, e.dataOff)
		dirBuf.Write(nameWithNul)
		writeZeroPad(&dirBuf, alignUp(len(nameWithNul), 4)-len(nameWithNul))
	}

	var out bytes.Buffer
	out.Grow(newHeaderPages + paddedExistingLen + alignUp(len(data), bootfsPageSize))
	_ = binary.Write(&out, binary.LittleEndian, uint32(bootfsMagic))
	_ = binary.Write(&out, binary.LittleEndian, uint32(dirBuf.Len()))
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))
	out.Write(dirBuf.Bytes())
	writeZeroPad(&out, newHeaderPages-out.Len())
	out.Write(existingData)
	writeZeroPad(&out, paddedExistingLen-len(existingData))
	out.Write(data)
	writeZeroPad(&out, alignUp(len(data), bootfsPageSize)-len(data))
	return out.Bytes(), nil
}

func alignUp(n, align int) int {
	return (n + align - 1) &^ (align - 1)
}

func writeZeroPad(buf *bytes.Buffer, n int) {
	if n <= 0 {
		return
	}
	var zeros [64]byte
	for n > 0 {
		k := min(n, len(zeros))
		buf.Write(zeros[:k])
		n -= k
	}
}

// PatchARM64NitroZBI adapts an arm64 Fuchsia ZBI for UEFI booting on AWS Nitro
// Graviton sandboxes (thv-nitro).
//
// It applies two targeted binary patches (verifying every original byte before
// modifying) and appends cmdline as a ZBI_TYPE_CMDLINE item:
//  1. In zircon/vmzircon/image.elf (inside KSTR), shifts the GICv3 ITS
//     pre-mapped PCI DeviceID stride from slot<<3 (QEMU bus 0 slots 0..31) to
//     slot<<8 (AWS Nitro buses 0..31 dev 0 fn 0) so MSI-X LPIs from VirtIO
//     devices behind Nitro's PCIe switch are delivered.
//  2. In driver/virt.so (inside BFSB), updates the hardcoded QEMU PCIe root
//     constants (ECAM 0x20000000, bus range 1..15 skipping the bus-0 UART,
//     MMIO32 0x84000000..0x90000000, MMIO64 0x400000000000, and legacy IRQ
//     base 48 avoiding Nitro's SPCR UART IRQ 37).
func PatchARM64NitroZBI(zbiBytes []byte, cmdline string) ([]byte, error) {
	return patchARM64ZBI(zbiBytes, cmdline, patchNitroKernelBootfs, patchNitroVirtDriverBootfs)
}

// PatchARM64CloudHVZBI adapts an arm64 Fuchsia ZBI for UEFI booting on
// Cloud Hypervisor (thv-kvm).
//
// It applies two targeted binary patches (verifying every original byte before
// modifying) and appends cmdline as a ZBI_TYPE_CMDLINE item:
//  1. In zircon/vmzircon/image.elf (inside KSTR), fixes Zircon's GICv3 ITS
//     driver for Linux KVM's vgic-its: stock arm_gicv3.rs maps the exact same
//     pINTID (8192+idx) onto all 32 PCI slots (0..31), which Linux KVM's
//     vgic_its_map_lpi() rejects as -EEXIST for every slot >= 1 after slot 0
//     claims irq->mapped. We assign each PCI slot (0..6) a disjoint 32-LPI
//     slice (8192 + (7-slot)*32 + idx, all within 8192..8447), enable LPIs in
//     the initial LPI_PROP fill (0xa3), switch GITS_CMD_INV(dev=0) to
//     GITS_CMD_INVALL(coll=0), and mask handle_irq's LPI index modulo 32 so
//     every slot's LPI dispatches cleanly to LPI_HANDLERS[idx].
//  2. In driver/virt.so (inside BFSB), updates the hardcoded QEMU PCIe root
//     constants to Cloud Hypervisor's layout (ECAM 0x30000000, MMIO32 size
//     0x20000000, MMIO64 base 0x200000000).
func PatchARM64CloudHVZBI(zbiBytes []byte, cmdline string) ([]byte, error) {
	return patchARM64ZBI(zbiBytes, cmdline, patchCloudHVKernelBootfs, patchCloudHVVirtDriverBootfs)
}

func patchARM64ZBI(zbiBytes []byte, cmdline string, kernelPatch, bootfsPatch func([]byte) error) ([]byte, error) {
	if len(zbiBytes) < 32 {
		return nil, fmt.Errorf("zbi too short (%d bytes)", len(zbiBytes))
	}
	var cont zbiHeader
	if err := binary.Read(bytes.NewReader(zbiBytes[:32]), binary.LittleEndian, &cont); err != nil {
		return nil, err
	}
	if cont.Type != zbiTypeContainer || cont.Magic != zbiItemMagic {
		return nil, fmt.Errorf("invalid ZBI container header (type=%#x magic=%#x)", cont.Type, cont.Magic)
	}
	end := 32 + int(cont.Length)
	if end > len(zbiBytes) {
		return nil, fmt.Errorf("truncated ZBI container: header length %d exceeds file size %d", cont.Length, len(zbiBytes))
	}

	var itemsOut bytes.Buffer
	patchedKernel := kernelPatch == nil
	patchedVirt := bootfsPatch == nil
	pos := 32
	for pos < end {
		if pos+32 > end {
			return nil, fmt.Errorf("truncated ZBI item header at offset %d", pos)
		}
		var ih zbiHeader
		if err := binary.Read(bytes.NewReader(zbiBytes[pos:pos+32]), binary.LittleEndian, &ih); err != nil {
			return nil, err
		}
		if ih.Magic != zbiItemMagic {
			return nil, fmt.Errorf("invalid ZBI item magic %#x at offset %d", ih.Magic, pos)
		}
		itemEnd := pos + 32 + int(ih.Length)
		if itemEnd > end {
			return nil, fmt.Errorf("truncated ZBI item payload at offset %d", pos)
		}
		payload := zbiBytes[pos+32 : itemEnd]
		pos = pos + 32 + alignUp(int(ih.Length), 8)

		if (ih.Type == zbiTypeStorageKernel && !patchedKernel) || (ih.Type == zbiTypeStorageBootfs && !patchedVirt) {
			raw, err := decompressZBIItem(ih, payload)
			if err != nil {
				return nil, err
			}
			if ih.Type == zbiTypeStorageKernel {
				if err := kernelPatch(raw); err != nil {
					return nil, fmt.Errorf("patching KSTR vmzircon: %w", err)
				}
				patchedKernel = true
			} else {
				if err := bootfsPatch(raw); err != nil {
					return nil, fmt.Errorf("patching BFSB driver/virt.so: %w", err)
				}
				patchedVirt = true
			}
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
			if err != nil {
				return nil, fmt.Errorf("creating zstd encoder: %w", err)
			}
			comp := enc.EncodeAll(raw, nil)
			enc.Close()

			newIH := zbiHeader{
				Type:   ih.Type,
				Length: uint32(len(comp)),
				Extra:  uint32(len(raw)),
				Flags:  (ih.Flags &^ zbiFlagCompressed) | zbiFlagVersion | zbiFlagCompressed,
				Magic:  zbiItemMagic,
				CRC32:  zbiItemNoCRC32,
			}
			if err := binary.Write(&itemsOut, binary.LittleEndian, newIH); err != nil {
				return nil, err
			}
			itemsOut.Write(comp)
			writeZeroPad(&itemsOut, alignUp(len(comp), 8)-len(comp))
			continue
		}

		if err := binary.Write(&itemsOut, binary.LittleEndian, ih); err != nil {
			return nil, err
		}
		itemsOut.Write(payload)
		writeZeroPad(&itemsOut, alignUp(len(payload), 8)-len(payload))
	}

	if !patchedKernel {
		return nil, fmt.Errorf("no KSTR kernel storage item found in ZBI")
	}
	if !patchedVirt {
		return nil, fmt.Errorf("no BFSB BOOTFS item found in ZBI")
	}

	if cmdline != "" {
		cmdPayload := append([]byte(cmdline), 0)
		cmdIH := zbiHeader{
			Type:   zbiTypeCmdline,
			Length: uint32(len(cmdPayload)),
			Flags:  zbiFlagVersion,
			Magic:  zbiItemMagic,
			CRC32:  zbiItemNoCRC32,
		}
		if err := binary.Write(&itemsOut, binary.LittleEndian, cmdIH); err != nil {
			return nil, err
		}
		itemsOut.Write(cmdPayload)
		writeZeroPad(&itemsOut, alignUp(len(cmdPayload), 8)-len(cmdPayload))
	}

	var out bytes.Buffer
	newCont := zbiHeader{
		Type:   cont.Type,
		Length: uint32(itemsOut.Len()),
		Extra:  cont.Extra,
		Flags:  cont.Flags,
		Magic:  zbiItemMagic,
		CRC32:  zbiItemNoCRC32,
	}
	if err := binary.Write(&out, binary.LittleEndian, newCont); err != nil {
		return nil, err
	}
	out.Write(itemsOut.Bytes())
	return out.Bytes(), nil
}

func decompressZBIItem(ih zbiHeader, payload []byte) ([]byte, error) {
	if ih.Flags&zbiFlagCompressed == 0 {
		return append([]byte(nil), payload...), nil
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, fmt.Errorf("creating zstd decoder: %w", err)
	}
	defer dec.Close()
	return dec.DecodeAll(payload, nil)
}

func findBootfsFile(bfs []byte, wantName string) ([]byte, error) {
	if len(bfs) < 16 {
		return nil, fmt.Errorf("bootfs too short (%d bytes)", len(bfs))
	}
	if binary.LittleEndian.Uint32(bfs[0:4]) != bootfsMagic {
		return nil, fmt.Errorf("invalid bootfs magic")
	}
	dirSize := int(binary.LittleEndian.Uint32(bfs[4:8]))
	if 16+dirSize > len(bfs) {
		return nil, fmt.Errorf("bootfs directory overflows image")
	}
	dp := 16
	for dp < 16+dirSize {
		nameLen := int(binary.LittleEndian.Uint32(bfs[dp : dp+4]))
		dataLen := int(binary.LittleEndian.Uint32(bfs[dp+4 : dp+8]))
		dataOff := int(binary.LittleEndian.Uint32(bfs[dp+8 : dp+12]))
		name := string(bytes.TrimRight(bfs[dp+12:dp+12+nameLen], "\x00"))
		dp += 12 + alignUp(nameLen, 4)
		if name == wantName {
			if dataOff+dataLen > len(bfs) {
				return nil, fmt.Errorf("bootfs entry %q overflows image", wantName)
			}
			return bfs[dataOff : dataOff+dataLen], nil
		}
	}
	return nil, fmt.Errorf("bootfs entry %q not found", wantName)
}

func patchU32(buf []byte, off int, wantOld, newVal uint32, label string) error {
	if off < 0 || off+4 > len(buf) {
		return fmt.Errorf("%s: offset %#x out of bounds (len=%#x)", label, off, len(buf))
	}
	got := binary.LittleEndian.Uint32(buf[off : off+4])
	if got != wantOld {
		return fmt.Errorf("%s at %#x: got %#08x, want %#08x", label, off, got, wantOld)
	}
	binary.LittleEndian.PutUint32(buf[off:off+4], newVal)
	return nil
}

func patchNitroKernelBootfs(kstr []byte) error {
	img, err := findBootfsFile(kstr, "zircon/vmzircon/image.elf")
	if err != nil {
		return err
	}
	ef, err := elf.NewFile(bytes.NewReader(img))
	if err != nil {
		return fmt.Errorf("parsing vmzircon ELF: %w", err)
	}
	defer ef.Close()

	vaToOff := func(va uint64) (int, error) {
		for _, p := range ef.Progs {
			if p.Type == elf.PT_LOAD && va >= p.Vaddr && va < p.Vaddr+p.Filesz {
				return int(p.Off + (va - p.Vaddr)), nil
			}
		}
		return 0, fmt.Errorf("vaddr %#x not in any PT_LOAD segment", va)
	}

	// Shift GICv3 ITS DeviceID step from 1<<35 (slot<<3, QEMU bus 0 slots 0..31)
	// to 1<<40 (slot<<8, AWS Nitro PCIe buses 0..31 dev 0 fn 0) in gic_init_its
	// (MAPD loop) and msi_alloc_block (MAPTI loop).
	patches := []struct {
		va      uint64
		wantOld uint32
		newVal  uint32
		label   string
	}{
		{0x7421d0, 0xb25d73f6, 0xb2585ff6, "gic_init_its MAPD init (-1<<35 -> -1<<40)"},
		{0x7421e8, 0xd2c00119, 0xd2c02019, "gic_init_its MAPD step (1<<35 -> 1<<40)"},
		{0x777eac, 0xd2c00113, 0xd2c02013, "msi_alloc_block MAPTI step (1<<35 -> 1<<40)"},
	}
	for _, p := range patches {
		off, err := vaToOff(p.va)
		if err != nil {
			return err
		}
		if err := patchU32(img, off, p.wantOld, p.newVal, p.label); err != nil {
			return err
		}
	}
	return nil
}

func patchNitroVirtDriverBootfs(bfs []byte) error {
	pkgIdx, err := findBootfsFile(bfs, "data/bootfs_packages")
	if err != nil {
		return err
	}
	var virtPkgMerkle string
	for _, ln := range strings.Split(string(pkgIdx), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok && k == "virt/0" {
			virtPkgMerkle = v
			break
		}
	}
	if virtPkgMerkle == "" {
		return fmt.Errorf("virt/0 package not found in data/bootfs_packages")
	}
	far, err := findBootfsFile(bfs, "blob/"+virtPkgMerkle)
	if err != nil {
		return err
	}
	const key = "driver/virt.so="
	idx := bytes.Index(far, []byte(key))
	if idx < 0 {
		return fmt.Errorf("driver/virt.so entry not found in virt/0 FAR")
	}
	rest := far[idx+len(key):]
	if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	virtBlob, err := findBootfsFile(bfs, "blob/"+string(rest))
	if err != nil {
		return err
	}

	// Verify and update kVirtPcieMcfg at 0x2940:
	//   address=0x20000000, segment=0, start_bus=1 (skip bus 0 UART), end_bus=0x0f.
	if got := binary.LittleEndian.Uint64(virtBlob[0x2940:0x2948]); got != 0x3f000000 {
		return fmt.Errorf("virt.so kVirtPcieMcfg.address: got %#x, want 0x3f000000", got)
	}
	binary.LittleEndian.PutUint64(virtBlob[0x2940:0x2948], 0x20000000)
	binary.LittleEndian.PutUint16(virtBlob[0x2948:0x294a], 0)
	virtBlob[0x294a] = 1
	virtBlob[0x294b] = 0x0f

	// Verify and update kVirtPcieMmio32 at 0x2830: [0x84000000, 0x90000000).
	if gotBase, gotSz := binary.LittleEndian.Uint64(virtBlob[0x2830:0x2838]), binary.LittleEndian.Uint64(virtBlob[0x2838:0x2840]); gotBase != 0x10000000 || gotSz != 0x2eff0000 {
		return fmt.Errorf("virt.so kVirtPcieMmio32: got (%#x, %#x)", gotBase, gotSz)
	}
	binary.LittleEndian.PutUint64(virtBlob[0x2830:0x2838], 0x84000000)
	binary.LittleEndian.PutUint64(virtBlob[0x2838:0x2840], 0x0c000000)

	// Patch MMIO64 window, ECAM physical VMO base (bus 1 = 0x20100000),
	// non-colliding legacy IRQ base (48..51 instead of 35..38 which collides
	// with Nitro's SPCR UART IRQ 37), and start_bus_num=1 in GetPciPlatformInfo.
	patches := []struct {
		off     int
		wantOld uint32
		newVal  uint32
		label   string
	}{
		{0x21420, 0xd2c01008, 0xd2c80008, "kVirtPcieMmio64 (0x80_0000_0000 -> 0x4000_0000_0000)"},
		{0x50864, 0x52a7e001, 0x52a40201, "ECAM VMO base (0x3f000000 -> 0x20100000)"},
		{0x41364, 0x52800474, 0x52800614, "CreateInterrupts base (35 -> 48)"},
		{0x413d8, 0x71009e9f, 0x7100d29f, "CreateInterrupts end (39 -> 52)"},
		{0x413f8, 0x0f018469, 0x0f018609, "CreateInterrupts routing base (35 -> 48)"},
		{0x42a94, 0x52800478, 0x52800618, "GetPciPlatformInfo IRQ base (35 -> 48)"},
		{0x42af8, 0x5281e00a, 0x5281e02a, "GetPciPlatformInfo start/end bus (0..15 -> 1..15)"},
	}
	for _, p := range patches {
		if err := patchU32(virtBlob, p.off, p.wantOld, p.newVal, p.label); err != nil {
			return err
		}
	}
	return nil
}

func patchCloudHVKernelBootfs(kstr []byte) error {
	img, err := findBootfsFile(kstr, "zircon/vmzircon/image.elf")
	if err != nil {
		return err
	}
	ef, err := elf.NewFile(bytes.NewReader(img))
	if err != nil {
		return fmt.Errorf("parsing vmzircon ELF: %w", err)
	}
	defer ef.Close()

	vaToOff := func(va uint64) (int, error) {
		for _, p := range ef.Progs {
			if p.Type == elf.PT_LOAD && va >= p.Vaddr && va < p.Vaddr+p.Filesz {
				return int(p.Off + (va - p.Vaddr)), nil
			}
		}
		return 0, fmt.Errorf("vaddr %#x not in any PT_LOAD segment", va)
	}

	// Fix Zircon arm_gicv3.rs for Linux KVM vgic-its:
	//  - Enable all LPIs in the initial LPI_PROP fill (0xa2 -> 0xa3).
	//  - Replace GITS_CMD_INV(dev=0) with GITS_CMD_INVALL(coll=0).
	//  - Assign each PCI slot (0..6) a disjoint 32-LPI pINTID slice
	//    (8192 + x26*32 + idx) so Linux KVM's vgic_its_map_lpi() does not
	//    reject slots 1..6 with -EEXIST when slot 0 already claimed 8192+idx.
	//  - Mask handle_irq's LPI vector to 8192 + (vector & 0x1f) when indexing
	//    LPI_HANDLERS while keeping the real vector in w21 for ICC_EOIR1_EL1.
	patches := []struct {
		va      uint64
		wantOld uint32
		newVal  uint32
		label   string
	}{
		{0x741d48, 0x52801440, 0x52801460, "gic_init_its LPI_PROP fill (0xa2 -> 0xa3 enabled)"},
		{0x743fb4, 0x540006c0, 0xd503201f, "gic_lpi_set_enable_locked always flush MAPTI/INVALL queue (nop early return)"},
		{0x74406c, 0x52800180, 0x528001a0, "gic_lpi_set_enable_locked GITS_CMD_INV -> GITS_CMD_INVALL"},
		{0x744070, 0xaa1303e1, 0xaa1f03e1, "gic_lpi_set_enable_locked dw1 = 0 for INVALL"},
		{0x77707c, 0x92405e69, 0x92401269, "handle_irq LPI idx mask (x9 = x19 & 0x1f)"},
		{0x777084, 0xd503201f, 0xb2730129, "handle_irq LPI idx base (orr x9, x9, #0x2000)"},
		{0x777f24, 0x5280041a, 0x528000fa, "msi_alloc_block MAPTI slot count (32 -> 7)"},
		{0x777f44, 0xb4ffff68, 0x8b1a9782, "msi_alloc_block unique pINTID per slot (add x2, x28, x26, lsl #37)"},
		{0x777f4c, 0xb2530382, 0xb2530042, "msi_alloc_block LPI_BASE bit (orr x2, x2, #0x200000000000)"},
	}
	for _, p := range patches {
		off, err := vaToOff(p.va)
		if err != nil {
			return err
		}
		if err := patchU32(img, off, p.wantOld, p.newVal, p.label); err != nil {
			return err
		}
	}
	return nil
}

func patchCloudHVVirtDriverBootfs(bfs []byte) error {
	pkgIdx, err := findBootfsFile(bfs, "data/bootfs_packages")
	if err != nil {
		return err
	}
	var virtPkgMerkle string
	for _, ln := range strings.Split(string(pkgIdx), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok && k == "virt/0" {
			virtPkgMerkle = v
			break
		}
	}
	if virtPkgMerkle == "" {
		return fmt.Errorf("virt/0 package not found in data/bootfs_packages")
	}
	far, err := findBootfsFile(bfs, "blob/"+virtPkgMerkle)
	if err != nil {
		return err
	}
	const key = "driver/virt.so="
	idx := bytes.Index(far, []byte(key))
	if idx < 0 {
		return fmt.Errorf("driver/virt.so entry not found in virt/0 FAR")
	}
	rest := far[idx+len(key):]
	if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	virtBlob, err := findBootfsFile(bfs, "blob/"+string(rest))
	if err != nil {
		return err
	}

	// Cloud Hypervisor (thv-kvm) aarch64 PCIe layout (thv/arch/src/aarch64/layout.rs):
	//   ECAM   = [0x30000000, 0x31000000) (bus 0..15)
	//   MMIO32 = [0x10000000, 0x30000000) (size 0x20000000)
	//   MMIO64 = [0x200000000, 0x400000000) (PCI_HIGH_BASE = 8 GiB, size 8 GiB)
	if got := binary.LittleEndian.Uint64(virtBlob[0x2940:0x2948]); got != 0x3f000000 {
		return fmt.Errorf("virt.so kVirtPcieMcfg.address: got %#x, want 0x3f000000", got)
	}
	binary.LittleEndian.PutUint64(virtBlob[0x2940:0x2948], 0x30000000)

	if gotBase, gotSz := binary.LittleEndian.Uint64(virtBlob[0x2830:0x2838]), binary.LittleEndian.Uint64(virtBlob[0x2838:0x2840]); gotBase != 0x10000000 || gotSz != 0x2eff0000 {
		return fmt.Errorf("virt.so kVirtPcieMmio32: got (%#x, %#x)", gotBase, gotSz)
	}
	binary.LittleEndian.PutUint64(virtBlob[0x2838:0x2840], 0x20000000)

	patches := []struct {
		off     int
		wantOld uint32
		newVal  uint32
		label   string
	}{
		{0x21420, 0xd2c01008, 0xd2c00048, "kVirtPcieMmio64 (0x80_0000_0000 -> 0x2_0000_0000)"},
		{0x50864, 0x52a7e001, 0x52a60001, "ECAM VMO base (0x3f000000 -> 0x30000000)"},
	}
	for _, p := range patches {
		if err := patchU32(virtBlob, p.off, p.wantOld, p.newVal, p.label); err != nil {
			return err
		}
	}
	return nil
}
