// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package nuttx builds an Apache NuttX 13.1.1 (amd64) UEFI QCOW2 image with
// modern VirtIO 1.0 PCI networking (MSI-X), DHCP, NSH, and Dropbear SSH
// (port 22, root/admin, pre-baked ECDSA P-256 host key in ROMFS).
//
// The kernel is compiled from pinned upstream apache/nuttx and
// apache/nuttx-apps sources inside a Debian trixie Docker build container and
// packaged onto a GPT FAT32 EFI System Partition booted via GRUB2 Multiboot2.
package nuttx

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

const (
	nuttxVersion   = "13.1.1"
	nuttxTag       = "nuttx-" + nuttxVersion
	nuttxRepo      = "https://github.com/apache/nuttx.git"
	nuttxAppsRepo  = "https://github.com/apache/nuttx-apps.git"
	guestUser      = "root"
	guestPassword  = "admin"
	dockerImageTag = "ostopia-nuttx-build:1"
)

var spec = image.Spec{OS: "nuttx", Version: nuttxVersion, Arch: "amd64"}

type builder struct{}

// New returns the builder for the Apache NuttX 13.1.1 amd64 CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"nuttx", "nuttx-" + nuttxVersion} }
func (builder) Desc() string {
	return "Apache NuttX " + nuttxVersion + " RTOS (VirtIO 1.0 PCI + MSI-X + Dropbear SSH)"
}

func (builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"docker"},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, outQCOW2 string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return fmt.Errorf("OVMF firmware not found (install ovmf)")
	}

	tmpDir, err := os.MkdirTemp("", "nuttx-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	dockerfile := `FROM debian:trixie
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential bison flex gettext gperf libncurses-dev \
    kconfig-frontends genromfs git curl ca-certificates python3 \
    dropbear-bin grub-efi-amd64-bin dosfstools mtools fdisk \
    xxd file unzip patch \
    && rm -rf /var/lib/apt/lists/*
`
	if err := os.WriteFile(filepath.Join(tmpDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	tc.Logf("building Apache NuttX Docker build image %s...", dockerImageTag)
	if err := tc.Command(ctx, "docker", "build", "-q", "-t", dockerImageTag, tmpDir); err != nil {
		return fmt.Errorf("docker build %s: %w", dockerImageTag, err)
	}

	buildScript := strings.NewReplacer(
		"@NUTTX_TAG@", nuttxTag,
		"@NUTTX_REPO@", nuttxRepo,
		"@NUTTX_APPS_REPO@", nuttxAppsRepo,
	).Replace(`#!/bin/bash
set -euo pipefail

cd /work
git clone --depth 1 --branch @NUTTX_TAG@ @NUTTX_REPO@ nuttx
git clone --depth 1 --branch @NUTTX_TAG@ @NUTTX_APPS_REPO@ apps

# Patch NuttX Dropbear's NSH session bridge to emit an RFC 4254 "exit-status"
# channel request before closing so strict SSH clients (such as Go's x/crypto/ssh)
# observe the command exit code instead of failing with ExitMissingError.
python3 - /work/apps/netutils/dropbear/dropbear_nshsession.c << 'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace('#include "session.h"\n', '#include "session.h"\n#include "buffer.h"\n#include "packet.h"\n#include "ssh.h"\n', 1)
s = s.replace('  volatile bool done;\n', '  volatile bool done;\n  int exitcode;\n  bool exit_sent;\n', 1)
s = s.replace(
    '  sess->nsh_pid = -1;\n  sess->done = true;\n',
    '  sess->exitcode = (ret >= 0 && WIFEXITED(status)) ? WEXITSTATUS(status) : 0;\n  sess->nsh_pid = -1;\n  sess->done = true;\n',
    1,
)
old_close = """static int dropbear_sesscheckclose(FAR struct dropbear_channel *channel)
{
  FAR struct dropbear_nshsession_s *sess = channel->typedata;

  return sess != NULL && sess->done;
}"""
new_close = """static int dropbear_sesscheckclose(FAR struct dropbear_channel *channel)
{
  FAR struct dropbear_nshsession_s *sess = channel->typedata;

  if (sess != NULL && sess->done)
    {
      if (!sess->exit_sent && !channel->sent_close)
        {
          sess->exit_sent = true;
          CHECKCLEARTOWRITE();
          buf_putbyte(ses.writepayload, SSH_MSG_CHANNEL_REQUEST);
          buf_putint(ses.writepayload, channel->remotechan);
          buf_putstring(ses.writepayload, "exit-status", 11);
          buf_putbyte(ses.writepayload, 0);
          buf_putint(ses.writepayload, sess->exitcode);
          encrypt_packet();
        }
      return 1;
    }
  return 0;
}"""
assert old_close in s, "dropbear_sesscheckclose not found"
s = s.replace(old_close, new_close, 1)
open(p, "w").write(s)
PY

# Patch NuttX VirtIO 1.0 modern PCI driver for Cloud Hypervisor (thv-kvm) and
# AWS Nitro (thv-nitro):
# 1. Split 64-bit queue_desc/queue_avail/queue_used writes into two 32-bit
#    MMIO writes (Cloud Hypervisor and Nitro only handle 32-bit common_cfg
#    writes for queue addresses).
# 2. Allocate per-queue MSI-X vectors (entry 0 for config, entry k+1 for
#    queue k) so Nitro does not drop interrupts when multiple queues share
#    vector 0.
# 3. Accumulate device_status bits in virtio_pci_modern_set_status (per
#    VirtIO 1.0 spec 3.1.1: ACK | DRIVER | FEATURES_OK | DRIVER_OK == 0x0f),
#    negotiate VIRTIO_F_VERSION_1 (bit 32), and reset via set_status.
python3 - /work/nuttx/drivers/virtio/virtio-pci.h /work/nuttx/drivers/virtio/virtio-pci.c /work/nuttx/drivers/virtio/virtio-pci-modern.c /work/nuttx/drivers/virtio/virtio-net.c << 'PY'
import sys
hp, cp, mp, np = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]

sh = open(hp).read()
old_h = "  int                                irq;\n"
new_h = "  int                                irq;\n  int                                irqs[4];\n  int                                nirqs;\n"
assert old_h in sh
open(hp, "w").write(sh.replace(old_h, new_h, 1))

sc = open(cp).read()
old_c = r"""  ret = pci_alloc_irq(vpdev->dev, &vpdev->irq, 1);
  if (ret != 1)
    {
      vrterr("Failed to allocate MSI, ret=%d\n", ret);
      goto err_with_enable;
    }

  vrtinfo("Interrupt mode: attaching MSI %d to %p\n",
          vpdev->irq, virtio_pci_interrupt);

  ret = pci_connect_irq(vpdev->dev, &vpdev->irq, 1);
  if (ret < 0)
    {
      vrterr("Failed to connect MSI %d, try legacy irq mode\n", ret);
      pci_release_irq(vpdev->dev, &vpdev->irq, 1);
      ret = pci_get_irq(vpdev->dev);
      if (ret < 0)
        {
          vrterr("Failed to get legacy irq %d\n", ret);
          goto err_with_enable;
        }

      vpdev->irq = ret;
      vpdev->intx = true;
    }

  irq_attach(vpdev->irq, virtio_pci_interrupt, vpdev);"""
new_c = r"""  ret = pci_alloc_irq(vpdev->dev, vpdev->irqs, 4);
  if (ret < 1)
    {
      vrterr("Failed to allocate MSI, ret=%d\n", ret);
      goto err_with_enable;
    }

  vpdev->nirqs = ret;
  vpdev->irq = vpdev->irqs[0];
  vrtinfo("Interrupt mode: attaching %d MSI vectors starting at %d to %p\n",
          vpdev->nirqs, vpdev->irq, virtio_pci_interrupt);

  ret = pci_connect_irq(vpdev->dev, vpdev->irqs, vpdev->nirqs);
  if (ret < 0)
    {
      vrterr("Failed to connect MSI %d, try legacy irq mode\n", ret);
      pci_release_irq(vpdev->dev, vpdev->irqs, vpdev->nirqs);
      vpdev->nirqs = 0;
      ret = pci_get_irq(vpdev->dev);
      if (ret < 0)
        {
          vrterr("Failed to get legacy irq %d\n", ret);
          goto err_with_enable;
        }

      vpdev->irq = ret;
      vpdev->irqs[0] = ret;
      vpdev->nirqs = 1;
      vpdev->intx = true;
    }

  for (int i = 0; i < vpdev->nirqs; i++)
    {
      irq_attach(vpdev->irqs[i], virtio_pci_interrupt, vpdev);
    }"""
assert old_c in sc, "virtio-pci.c alloc block not found"
sc = sc.replace(old_c, new_c, 1)
old_rst = "  vdev->func->set_features(vdev, VIRTIO_CONFIG_STATUS_RESET);"
new_rst = "  vdev->func->set_status(vdev, VIRTIO_CONFIG_STATUS_RESET);"
assert old_rst in sc, "virtio-pci.c reset block not found"
sc = sc.replace(old_rst, new_rst, 1)
open(cp, "w").write(sc)

sm = open(mp).read()
old_m = """  pci_write_io_qword(vpdev->dev, (uintptr_t)&cfg->queue_desc,
                     up_addrenv_va_to_pa(vq->vq_ring.desc));
  pci_write_io_qword(vpdev->dev, (uintptr_t)&cfg->queue_avail,
                     up_addrenv_va_to_pa(vq->vq_ring.avail));
  pci_write_io_qword(vpdev->dev, (uintptr_t)&cfg->queue_used,
                     up_addrenv_va_to_pa(vq->vq_ring.used));

#if CONFIG_DRIVERS_VIRTIO_PCI_POLLING_PERIOD <= 0
  if (!vpdev->intx)
    {
      pci_write_io_word(vpdev->dev, (uintptr_t)&cfg->queue_msix_vector, 0);"""
new_m = """  {
    uint64_t pa;
    pa = (uint64_t)up_addrenv_va_to_pa(vq->vq_ring.desc);
    pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->queue_desc, (uint32_t)pa);
    pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->queue_desc + 4, (uint32_t)(pa >> 32));
    pa = (uint64_t)up_addrenv_va_to_pa(vq->vq_ring.avail);
    pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->queue_avail, (uint32_t)pa);
    pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->queue_avail + 4, (uint32_t)(pa >> 32));
    pa = (uint64_t)up_addrenv_va_to_pa(vq->vq_ring.used);
    pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->queue_used, (uint32_t)pa);
    pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->queue_used + 4, (uint32_t)(pa >> 32));
  }

#if CONFIG_DRIVERS_VIRTIO_PCI_POLLING_PERIOD <= 0
  if (!vpdev->intx)
    {
      uint16_t vec = 0;
      if (vpdev->nirqs > 1)
        {
          pci_write_io_word(vpdev->dev, (uintptr_t)&cfg->config_msix_vector, 0);
          vec = (vq->vq_queue_index + 1 < vpdev->nirqs) ? (vq->vq_queue_index + 1) : 1;
        }
      pci_write_io_word(vpdev->dev, (uintptr_t)&cfg->queue_msix_vector, vec);"""
assert old_m in sm, "virtio-pci-modern.c block not found"
sm = sm.replace(old_m, new_m, 1)

old_st = """  pci_write_io_byte(vpdev->dev, (uintptr_t)&cfg->device_status, status);"""
new_st = """  if (status != 0)
    {
      uint8_t cur = 0;
      pci_read_io_byte(vpdev->dev, (uintptr_t)&cfg->device_status, &cur);
      status |= cur;
    }

  pci_write_io_byte(vpdev->dev, (uintptr_t)&cfg->device_status, status);"""
assert old_st in sm, "virtio-pci-modern.c set_status not found"
sm = sm.replace(old_st, new_st, 1)

old_ft = """  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature_select, 0);
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature, features);
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature_select, 1);
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature,
                     features >> 32);"""
new_ft = """  features |= (1ULL << 32); /* VIRTIO_F_VERSION_1 */
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature_select, 0);
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature, (uint32_t)features);
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature_select, 1);
  pci_write_io_dword(vpdev->dev, (uintptr_t)&cfg->driver_feature,
                     (uint32_t)(features >> 32));"""
assert old_ft in sm, "virtio-pci-modern.c set_features not found"
sm = sm.replace(old_ft, new_ft, 1)
open(mp, "w").write(sm)

# VirtIO 1.0 (VIRTIO_F_VERSION_1) requires the 12-byte virtio_net_hdr
# including num_buffers, whereas NuttX's virtio-net.c defined the legacy
# 10-byte struct.
sn = open(np).read()
old_nh = """  uint16_t csum_start;
  uint16_t csum_offset;
} end_packed_struct;"""
new_nh = """  uint16_t csum_start;
  uint16_t csum_offset;
  uint16_t num_buffers;
} end_packed_struct;"""
assert old_nh in sn, "virtio-net.c virtio_net_hdr_s not found"
open(np, "w").write(sn.replace(old_nh, new_nh, 1))
PY

# Patch NuttX x86_64 early boot and PCI bus scanning for AWS Nitro:
# 1. Skip unconditional wrmsr(MSR_MTRR_DEF_TYPE) in intel64_head.S, which
#    raises #GP(0) (triple fault) on AWS Nitro Sandboxes where MTRR MSRs are
#    not writable (UEFI/hypervisor already configures caching via PAT).
# 2. Fall back to loapic_id = i in intel64_cpu.c when ACPI MADT has no Type 0
#    Local APIC entries (AWS Nitro uses MADT Type 9 Local x2APIC entries).
# 3. When CONFIG_PCI_ASSIGN_ALL_BUSES is off, read PCI_SECONDARY_BUS from
#    PCI-to-PCI bridges instead of recursing on bus 0, and scan peer root
#    buses (e.g. Nitro's PC01 at bus 1) when not reached from bus 0.
# 4. Support QEMU TCG and Windows WHPX alongside KVM/Nitro:
#    - In intel64_check_capability.c, do not hard-require TSC-deadline in CPUID
#      (TCG omits it).
#    - In intel64_freq.c, cascade TSC frequency discovery: CPUID 0x40000010 ->
#      CPUID 0x15 -> CPUID 0x16 -> 1 GHz fallback instead of calling PANIC().
#    - In intel64_tsc_oneshot.c, fall back from IA32_TSC_DEADLINE to standard
#      LAPIC oneshot (MSR_X2APIC_TMICT) at runtime when CPUID.01H:ECX[24] == 0.
python3 - /work/nuttx/arch/x86_64/src/intel64/intel64_head.S /work/nuttx/arch/x86_64/src/intel64/intel64_cpu.c /work/nuttx/drivers/pci/pci.c /work/nuttx/arch/x86_64/src/intel64/intel64_freq.c /work/nuttx/arch/x86_64/src/intel64/intel64_check_capability.c /work/nuttx/arch/x86_64/src/intel64/intel64_tsc_oneshot.c << 'PY'
import sys
hp, cpup, pp, fp, capp, osp = sys.argv[1:7]

sh = open(hp).read()
old_mtrr = """\tmovl    $MSR_MTRR_DEF_TYPE, %ecx
\trdmsr
\tor      $MTRR_ENABLE,   %eax
\twrmsr"""
new_mtrr = """\t/* Skip MSR_MTRR_DEF_TYPE write: hypervisors such as AWS Nitro trap it. */"""
assert old_mtrr in sh, "MSR_MTRR_DEF_TYPE block not found"
open(hp, "w").write(sh.replace(old_mtrr, new_mtrr, 1))

scpu = open(cpup).read()
old_cpu = """      ret = acpi_lapic_get(i, &lapic);
      if (ret == OK)
        {
          g_cpu_priv[i].loapic_id = lapic->apic_id;"""
new_cpu = """      ret = acpi_lapic_get(i, &lapic);
      if (ret == OK || i == 0)
        {
          g_cpu_priv[i].loapic_id = (ret == OK) ? lapic->apic_id : i;"""
assert old_cpu in scpu, "intel64_cpu.c acpi_lapic_get block not found"
open(cpup, "w").write(scpu.replace(old_cpu, new_cpu, 1))

sp = open(pp).read()
old_br = """#ifdef CONFIG_PCI_ASSIGN_ALL_BUSES
            child_bus->number = bus->ctrl->busno++;
#endif"""
new_br = """#ifdef CONFIG_PCI_ASSIGN_ALL_BUSES
            child_bus->number = bus->ctrl->busno++;
#else
            {
              uint8_t sec = 0;
              pci_read_config_byte(dev, PCI_SECONDARY_BUS, &sec);
              if (sec == 0 || sec <= bus->number)
                {
                  kmm_free(child_bus);
                  continue;
                }
              child_bus->number = sec;
            }
#endif"""
assert old_br in sp, "pci.c bridge block not found"
sp = sp.replace(old_br, new_br, 1)

old_reg = """  pci_scan_bus(bus);
  pci_register_bus_devices(bus);"""
new_reg = """  pci_scan_bus(bus);
  pci_register_bus_devices(bus);

  /* Scan peer root buses (such as AWS Nitro's PC01 starting at bus 1) that
   * are not children of any bridge on bus 0.
   */
  for (uint8_t bno = 1; bno < 16; bno++)
    {
      bool seen = false;
      FAR struct pci_bus_s *stack[32];
      int top = 0;
      stack[top++] = bus;
      while (top > 0)
        {
          FAR struct pci_bus_s *cur = stack[--top];
          FAR struct pci_bus_s *ch;
          if (cur->number == bno)
            {
              seen = true;
              break;
            }
          list_for_every_entry(&cur->children, ch, struct pci_bus_s, node)
            {
              if (top < 32)
                {
                  stack[top++] = ch;
                }
            }
        }
      if (seen)
        {
          continue;
        }
      struct pci_bus_s probe_bus;
      memset(&probe_bus, 0, sizeof(probe_bus));
      probe_bus.ctrl = ctrl;
      probe_bus.number = bno;
      uint32_t vid = 0;
      if (pci_bus_read_config_dword(&probe_bus, 0, PCI_VENDOR_ID, &vid) == 0 &&
          vid != 0xffffffff && vid != 0x00000000 &&
          vid != 0x0000ffff && vid != 0xffff0000)
        {
          FAR struct pci_bus_s *peer = pci_alloc_bus();
          if (peer != NULL)
            {
              peer->ctrl = ctrl;
              peer->number = bno;
              list_add_tail(&bus->children, &peer->node);
              pci_scan_bus(peer);
              pci_register_bus_devices(peer);
            }
        }
    }"""
assert old_reg in sp, "pci.c register block not found"
sp = sp.replace(old_reg, new_reg, 1)
open(pp, "w").write(sp)

sf = open(fp).read()
old_freq = """      g_x86_64_timer_freq = x86_64_timer_tsc_freq_vmware();"""
new_freq = """      g_x86_64_timer_freq = x86_64_timer_tsc_freq_vmware();
      if (g_x86_64_timer_freq == 0)
        {
          g_x86_64_timer_freq = x86_64_timer_tsc_freq_15h();
        }
      if (g_x86_64_timer_freq == 0)
        {
          uint32_t eax = 0, ebx = 0, ecx = 0, edx = 0;
          x86_64_cpuid(0x16, 0, &eax, &ebx, &ecx, &edx);
          if ((eax & 0xffff) != 0)
            {
              g_x86_64_timer_freq = (unsigned long)(eax & 0xffff) * 1000000ul;
            }
        }
      if (g_x86_64_timer_freq == 0)
        {
          /* Fallback to 1 GHz (matches QEMU TCG 1 ns virtual TSC). */
          g_x86_64_timer_freq = 1000000000ul;
        }"""
assert old_freq in sf, "intel64_freq.c vmware tsc block not found"
open(fp, "w").write(sf.replace(old_freq, new_freq, 1))

scap = open(capp).read()
old_cap = """#ifdef CONFIG_ARCH_INTEL64_TSC_DEADLINE
  require |= X86_64_CPUID_01_TSCDEA;
#endif"""
new_cap = """/* TSC-deadline is detected dynamically at runtime (fallback to LAPIC oneshot on TCG). */"""
assert old_cap in scap, "intel64_check_capability.c TSCDEA block not found"
open(capp, "w").write(scap.replace(old_cap, new_cap, 1))

sos = open(osp).read()
old_os1 = """static uint64_t g_tsc_offset;"""
new_os1 = """static uint64_t g_tsc_offset;
static int g_has_tsc_deadline = -1;

static inline_function int intel64_has_tsc_deadline(void)
{
  if (g_has_tsc_deadline < 0)
    {
      uint32_t ecx = 0;
      __asm__ volatile("cpuid" : "=c"(ecx) : "a"(1) : "rbx", "rdx");
      g_has_tsc_deadline = (ecx & (1u << 24)) ? 1 : 0;
      if (!g_has_tsc_deadline)
        {
          /* Divide-by-1 LAPIC timer for oneshot fallback. */
          write_msr(MSR_X2APIC_TDCR, 0xb);
        }
    }
  return g_has_tsc_deadline;
}"""
assert old_os1 in sos, "intel64_tsc_oneshot.c g_tsc_offset not found"
sos = sos.replace(old_os1, new_os1, 1)

old_os2 = """#ifdef CONFIG_ARCH_INTEL64_TSC_DEADLINE
  write_msr(MSR_X2APIC_LVTT, TMR_IRQ | MSR_X2APIC_LVTT_TSC_DEADLINE |
            (1 << 16));
#else"""
new_os2 = """#ifdef CONFIG_ARCH_INTEL64_TSC_DEADLINE
  if (intel64_has_tsc_deadline())
    write_msr(MSR_X2APIC_LVTT, TMR_IRQ | MSR_X2APIC_LVTT_TSC_DEADLINE |
              (1 << 16));
  else
    write_msr(MSR_X2APIC_LVTT, TMR_IRQ | (1 << 16));
#else"""
assert old_os2 in sos, "intel64_tsc_oneshot.c mask_tmr not found"
sos = sos.replace(old_os2, new_os2, 1)

old_os3 = """#ifdef CONFIG_ARCH_INTEL64_TSC_DEADLINE
  write_msr(MSR_X2APIC_LVTT, TMR_IRQ | MSR_X2APIC_LVTT_TSC_DEADLINE);
#else"""
new_os3 = """#ifdef CONFIG_ARCH_INTEL64_TSC_DEADLINE
  if (intel64_has_tsc_deadline())
    write_msr(MSR_X2APIC_LVTT, TMR_IRQ | MSR_X2APIC_LVTT_TSC_DEADLINE);
  else
    write_msr(MSR_X2APIC_LVTT, TMR_IRQ);
#else"""
assert old_os3 in sos, "intel64_tsc_oneshot.c unmask_tmr not found"
sos = sos.replace(old_os3, new_os3, 1)

old_os4 = """static inline_function void intel64_tsc_set_compare(uint64_t deadline)
{
  write_msr(MSR_IA32_TSC_DEADLINE, deadline);
}"""
new_os4 = """static inline_function void intel64_tsc_set_compare(uint64_t deadline)
{
  if (intel64_has_tsc_deadline())
    {
      write_msr(MSR_IA32_TSC_DEADLINE, deadline);
      return;
    }
  if (deadline == UINT64_MAX)
    {
      write_msr(MSR_X2APIC_TMICT, 0);
      return;
    }
  uint64_t now = rdtsc();
  uint64_t delta = (deadline > now) ? (deadline - now) : 1;
  if (delta > 0xffffffffull)
    {
      delta = 0xffffffffull;
    }
  write_msr(MSR_X2APIC_TMICT, (uint32_t)delta);
}"""
assert old_os4 in sos, "intel64_tsc_oneshot.c set_compare not found"
sos = sos.replace(old_os4, new_os4, 1)
open(osp, "w").write(sos)
PY

cd /work/nuttx
./tools/configure.sh qemu-intel64:nsh

# Enable Multiboot2, LAPIC TSC-deadline timer with runtime fallback to LAPIC
# oneshot (and FXSAVE instead of XSAVE so host XCR0 AVX sizes never halt boot),
# PCI + MSI-X + VirtIO 1.0 (net/blk), 64-bit PCI MMIO highmem page allocator,
# networking + DHCP, ROMFS /etc, and Dropbear SSH (port 22 + exec).
kconfig-tweak --enable CONFIG_ARCH_MULTIBOOT2
kconfig-tweak --enable CONFIG_ARCH_INTEL64_TSC_DEADLINE
kconfig-tweak --enable CONFIG_ARCH_INTEL64_TSC_FREQ_VMWARE
kconfig-tweak --disable CONFIG_ARCH_X86_64_HAVE_XSAVE
kconfig-tweak --disable CONFIG_ARCH_INTEL64_HAVE_PCID
kconfig-tweak --enable CONFIG_ARCH_SETJMP_H
kconfig-tweak --enable CONFIG_BOARDCTL_RESET
kconfig-tweak --enable CONFIG_ALLOW_BSD_COMPONENTS
kconfig-tweak --enable CONFIG_MM_PGALLOC
kconfig-tweak --enable CONFIG_DEV_SIMPLE_ADDRENV
kconfig-tweak --enable CONFIG_SCHED_HPWORK
kconfig-tweak --enable CONFIG_SCHED_LPWORK
kconfig-tweak --enable CONFIG_PIPES
kconfig-tweak --enable CONFIG_PCI
kconfig-tweak --enable CONFIG_PCI_MSIX
kconfig-tweak --enable CONFIG_DRIVERS_VIRTIO
kconfig-tweak --enable CONFIG_DRIVERS_VIRTIO_PCI
kconfig-tweak --enable CONFIG_DRIVERS_VIRTIO_NET
kconfig-tweak --set-val CONFIG_DRIVERS_VIRTIO_NET_BUFNUM 16
kconfig-tweak --enable CONFIG_DRIVERS_VIRTIO_BLK
kconfig-tweak --disable CONFIG_DRIVERS_VIRTIO_RNG
kconfig-tweak --enable CONFIG_DEV_URANDOM
kconfig-tweak --enable CONFIG_DEV_URANDOM_RANDOM_POOL
kconfig-tweak --enable CONFIG_CRYPTO
kconfig-tweak --enable CONFIG_CRYPTO_AES
kconfig-tweak --enable CONFIG_CRYPTO_SW_AES
kconfig-tweak --enable CONFIG_CRYPTO_RANDOM_POOL
kconfig-tweak --enable CONFIG_CRYPTO_CRYPTODEV
kconfig-tweak --enable CONFIG_CRYPTO_CRYPTODEV_SOFTWARE_CRYPTO
kconfig-tweak --enable CONFIG_CRYPTO_SHA2_256_HMAC
kconfig-tweak --enable CONFIG_CRYPTO_CHACHA20_DJB
kconfig-tweak --enable CONFIG_CRYPTO_POLY1305
kconfig-tweak --enable CONFIG_NET
kconfig-tweak --set-val CONFIG_NET_ETH_PKTSIZE 1514
kconfig-tweak --set-val CONFIG_NET_LL_GUARDSIZE 40
kconfig-tweak --set-val CONFIG_IOB_BUFSIZE 1554
kconfig-tweak --set-val CONFIG_IOB_NBUFFERS 64
kconfig-tweak --enable CONFIG_NET_TCP
kconfig-tweak --enable CONFIG_NET_TCP_WRITE_BUFFERS
kconfig-tweak --enable CONFIG_NET_UDP
kconfig-tweak --enable CONFIG_NET_ICMP
kconfig-tweak --enable CONFIG_NET_ICMP_SOCKET
kconfig-tweak --enable CONFIG_NET_ARP
kconfig-tweak --enable CONFIG_NET_BROADCAST
kconfig-tweak --enable CONFIG_NET_STATISTICS
kconfig-tweak --enable CONFIG_NETDB_DNSCLIENT
kconfig-tweak --enable CONFIG_NETDEV_LATEINIT
kconfig-tweak --enable CONFIG_LIBC_NETDB
kconfig-tweak --enable CONFIG_LIBC_GAISTRERROR
kconfig-tweak --enable CONFIG_NETUTILS_CODECS
kconfig-tweak --enable CONFIG_CODECS_BASE64
kconfig-tweak --enable CONFIG_NETUTILS_DHCPC
kconfig-tweak --enable CONFIG_NETUTILS_NETLIB
kconfig-tweak --enable CONFIG_NETINIT_NETLOCAL
kconfig-tweak --enable CONFIG_NETINIT_DHCPC
kconfig-tweak --disable CONFIG_NETINIT_NOMAC
kconfig-tweak --enable CONFIG_SYSTEM_DHCPC_RENEW
kconfig-tweak --enable CONFIG_NSH_NETINIT
kconfig-tweak --disable CONFIG_NSH_DISABLE_IFCONFIG
kconfig-tweak --disable CONFIG_NSH_DISABLE_IFUPDOWN
kconfig-tweak --disable CONFIG_NSH_DISABLE_PING
kconfig-tweak --disable CONFIG_NSH_DISABLE_UNAME
kconfig-tweak --disable CONFIG_NSH_DISABLE_FREE
kconfig-tweak --disable CONFIG_NSH_DISABLE_PS
kconfig-tweak --disable CONFIG_NSH_DISABLE_REBOOT
kconfig-tweak --enable CONFIG_PSEUDOTERM
kconfig-tweak --enable CONFIG_FS_ROMFS
kconfig-tweak --enable CONFIG_ETC_ROMFS
kconfig-tweak --enable CONFIG_NSH_ROMFSETC
kconfig-tweak --enable CONFIG_NSH_ARCHROMFS
kconfig-tweak --disable CONFIG_TESTING_OSTEST
kconfig-tweak --disable CONFIG_DEBUG_ASSERTIONS

make olddefconfig >/dev/null
kconfig-tweak --enable CONFIG_FSUTILS_PASSWD
kconfig-tweak --enable CONFIG_FSUTILS_PASSWD_READONLY
kconfig-tweak --enable CONFIG_NETUTILS_DROPBEAR
kconfig-tweak --enable CONFIG_NETUTILS_DROPBEAR_EXEC
kconfig-tweak --set-val CONFIG_NETUTILS_DROPBEAR_PORT 22
kconfig-tweak --disable CONFIG_NETUTILS_DROPBEAR_GENERATE_HOSTKEY
make olddefconfig >/dev/null

# Build ROMFS /etc with pre-baked ECDSA P-256 host key, root:admin PBKDF2
# passwd entry, and rcS startup script launching DHCP and Dropbear SSH.
ROMDIR=/work/romfs
mkdir -p "$ROMDIR/init.d" "$ROMDIR/dropbear"
dropbearkey -t ecdsa -s 256 -f "$ROMDIR/dropbear/dropbear_ecdsa_host_key" >/dev/null
python3 - "$ROMDIR/passwd" << 'PY'
import hashlib, base64, sys
salt = b"ostopia-nuttx-1!"
dk = hashlib.pbkdf2_hmac("sha256", b"admin", salt, 1000, dklen=32)
def b64u(b):
    return base64.urlsafe_b64encode(b).decode().rstrip("=")
open(sys.argv[1], "w").write(f"root:$pbkdf2-sha256$1000${b64u(salt)}${b64u(dk)}:0:0:/\n")
PY
cat > "$ROMDIR/init.d/rcS" << 'RCS'
echo "Starting OStopia Apache NuttX..."
ifup eth0
renew eth0
ifconfig
dropbear &
RCS
chmod 0755 "$ROMDIR/init.d/rcS"

genromfs -f /work/romfs.img -d "$ROMDIR" -V "NuttXBootVol"
xxd -i /work/romfs.img \
  | sed 's/unsigned char _work_romfs_img\[\]/const unsigned char romfs_img[]/' \
  | sed 's/unsigned int _work_romfs_img_len/const unsigned int romfs_img_len/' \
  > boards/x86_64/qemu/qemu-intel64/src/romfs.h

make -j$(nproc) >/dev/null

# Package stripped NuttX Multiboot2 ELF into a 64 MiB GPT FAT32 UEFI disk.
mkdir -p /work/esp/EFI/BOOT /work/esp/boot/grub
strip --strip-debug -o /work/esp/boot/nuttx /work/nuttx/nuttx
cat > /work/esp/boot/grub/grub.cfg << 'GRUB'
serial --unit=0 --speed=115200
terminal_input serial
terminal_output serial
set timeout=0
set default=0
menuentry "Apache NuttX" {
    search --no-floppy --file --set=root /boot/nuttx
    echo 'Loading Apache NuttX (Multiboot2)...'
    multiboot2 /boot/nuttx
    boot
}
GRUB
grub-mkstandalone -O x86_64-efi -o /work/esp/EFI/BOOT/BOOTX64.EFI \
  --modules="part_gpt fat normal multiboot2 search search_fs_file serial terminal boot" \
  "boot/grub/grub.cfg=/work/esp/boot/grub/grub.cfg"

IMG=/work/nuttx.raw
truncate -s 64M "$IMG"
sfdisk -q "$IMG" << 'PART'
label: gpt
start=2048, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name="EFI"
PART
dd if=/dev/zero of=/work/esp.fat bs=1M count=62 status=none
mkfs.vfat -F 32 -n NUTTX /work/esp.fat >/dev/null
mcopy -s -i /work/esp.fat /work/esp/* ::/
dd if=/work/esp.fat of="$IMG" bs=512 seek=2048 conv=notrunc status=none
`)

	scriptPath := filepath.Join(tmpDir, "build.sh")
	if err := os.WriteFile(scriptPath, []byte(buildScript), 0o755); err != nil {
		return err
	}

	workDir := filepath.Join(tmpDir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	tc.Logf("cloning and compiling Apache NuttX %s (qemu-intel64 + VirtIO 1.0 + Dropbear SSH)...", nuttxVersion)
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", workDir+":/work",
		"-v", scriptPath+":/build.sh:ro",
		dockerImageTag, "/build.sh"); err != nil {
		// Clean up root-owned build files inside workDir before returning.
		_ = tc.Command(ctx, "docker", "run", "--rm", "-v", workDir+":/work", dockerImageTag, "sh", "-c", "rm -rf /work/*")
		return fmt.Errorf("compiling NuttX: %w", err)
	}

	rawDisk := filepath.Join(tmpDir, "nuttx.raw")
	if err := qemubuild.CopyFile(filepath.Join(workDir, "nuttx.raw"), rawDisk); err != nil {
		return err
	}
	_ = tc.Command(ctx, "docker", "run", "--rm", "-v", workDir+":/work", dockerImageTag, "sh", "-c", "rm -rf /work/*")

	// Verify live UEFI boot and Dropbear SSH exec commands under QEMU.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	bin, machine, cpu := qemu.BootDefaultsForArch("amd64")
	verifyLog := filepath.Join(tmpDir, "verify-serial.log")
	args := []string{
		"-name", "nuttx-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "1",
		"-m", "512",
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-drive", fmt.Sprintf("file=%s,format=raw,if=virtio,snapshot=on", rawDisk),
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-serial", "file:" + verifyLog,
		"-display", "none",
	}
	tc.Logf("verifying Apache NuttX %s UEFI boot and Dropbear SSH (port %d)...", nuttxVersion, sshPort)
	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, verifyLog, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting verify VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 2*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		<-vm.Done
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, cmd := range []string{"uname -a", "free", "ps"} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "reboot", tc.Logf)
	sc.Close()
	if err := vm.Wait(15 * time.Second); err != nil {
		vm.Kill()
		_ = vm.Wait(5 * time.Second)
	}

	tc.Logf("compacting raw disk to zstd QCOW2 -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", rawDisk, outQCOW2); err != nil {
		return fmt.Errorf("compacting qcow2: %w", err)
	}
	if fi, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}
