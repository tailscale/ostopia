// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Standalone AArch64 UEFI ZBI loader for Google Fuchsia (Zircon arm64).
//
// Reads \EFI\FUCHSIA\FUCHSIA.ZBI from the boot ESP, translates ACPI tables
// (RSDP, MADT GICv3+ITS and CPU topology, GTDT Generic Timer, FADT PSCI,
// SPCR UART supporting both PL011 and 16550 MMIO) and the UEFI memory map
// into Zircon ZBI items, calls ExitBootServices, disables the MMU, and jumps
// to Zircon's KRN8 entry point.
//
// Built with:
//   clang --target=aarch64-unknown-windows -fuse-ld=lld -O2 \
//     -ffreestanding -fno-stack-protector -mno-stack-arg-probe -nostdlib \
//     -Wl,-subsystem:efi_application -Wl,-entry:efi_main \
//     bootaa64.c -o BOOTAA64.EFI

#include <stddef.h>
#include <stdint.h>

typedef uint64_t UINT64;
typedef uint32_t UINT32;
typedef uint16_t UINT16;
typedef uint8_t  UINT8;
typedef uint64_t UINTN;
typedef uint64_t EFI_STATUS;
typedef void    *EFI_HANDLE;
typedef uint64_t EFI_PHYSICAL_ADDRESS;
typedef uint16_t CHAR16;

typedef struct {
    UINT32 Data1;
    UINT16 Data2;
    UINT16 Data3;
    UINT8  Data4[8];
} EFI_GUID;

#define EFI_SUCCESS 0ULL

static const EFI_GUID GUID_LOADED_IMAGE = {
    0x5B1B31A1, 0x9562, 0x11D2, {0x8E, 0x3F, 0x00, 0xA0, 0xC9, 0x69, 0x72, 0x3B}
};
static const EFI_GUID GUID_SIMPLE_FS = {
    0x0964E5B22, 0x6459, 0x11D2, {0x8E, 0x39, 0x00, 0xA0, 0xC9, 0x69, 0x72, 0x3B}
};
static const EFI_GUID GUID_ACPI20 = {
    0x8868E871, 0xE4F1, 0x11D3, {0xBC, 0x22, 0x00, 0x80, 0xC7, 0x3C, 0x88, 0x81}
};

typedef struct {
    UINT64 Signature;
    UINT32 Revision;
    UINT32 HeaderSize;
    UINT32 CRC32;
    UINT32 Reserved;
} EFI_TABLE_HEADER;

typedef struct {
    UINT32 Type;
    UINT32 Pad;
    UINT64 PhysicalStart;
    UINT64 VirtualStart;
    UINT64 NumberOfPages;
    UINT64 Attribute;
} EFI_MEMORY_DESCRIPTOR;

typedef struct {
    EFI_GUID VendorGuid;
    void    *VendorTable;
} EFI_CONFIGURATION_TABLE;

typedef struct _EFI_SIMPLE_TEXT_OUTPUT {
    void *Reset;
    EFI_STATUS (*OutputString)(struct _EFI_SIMPLE_TEXT_OUTPUT *This, const CHAR16 *String);
} EFI_SIMPLE_TEXT_OUTPUT;

typedef struct {
    EFI_TABLE_HEADER Hdr;
    void *RaiseTPL;
    void *RestoreTPL;
    EFI_STATUS (*AllocatePages)(UINT32 Type, UINT32 MemoryType, UINTN Pages, EFI_PHYSICAL_ADDRESS *Memory);
    EFI_STATUS (*FreePages)(EFI_PHYSICAL_ADDRESS Memory, UINTN Pages);
    EFI_STATUS (*GetMemoryMap)(UINTN *MemoryMapSize, EFI_MEMORY_DESCRIPTOR *MemoryMap, UINTN *MapKey, UINTN *DescriptorSize, UINT32 *DescriptorVersion);
    EFI_STATUS (*AllocatePool)(UINT32 PoolType, UINTN Size, void **Buffer);
    EFI_STATUS (*FreePool)(void *Buffer);
    void *CreateEvent, *SetTimer, *WaitForEvent, *SignalEvent, *CloseEvent, *CheckEvent;
    void *InstallProtocolInterface, *ReinstallProtocolInterface, *UninstallProtocolInterface;
    EFI_STATUS (*HandleProtocol)(EFI_HANDLE Handle, const EFI_GUID *Protocol, void **Interface);
    void *Reserved, *RegisterProtocolNotify, *LocateHandle, *LocateDevicePath, *InstallConfigurationTable;
    void *LoadImage, *StartImage, *Exit, *UnloadImage;
    EFI_STATUS (*ExitBootServices)(EFI_HANDLE ImageHandle, UINTN MapKey);
    void *GetNextMonotonicCount, *Stall;
    EFI_STATUS (*SetWatchdogTimer)(UINTN Timeout, UINT64 WatchdogCode, UINTN DataSize, CHAR16 *WatchdogData);
} EFI_BOOT_SERVICES;

typedef struct {
    EFI_TABLE_HEADER         Hdr;
    CHAR16                  *FirmwareVendor;
    UINT32                   FirmwareRevision;
    EFI_HANDLE               ConsoleInHandle;
    void                    *ConIn;
    EFI_HANDLE               ConsoleOutHandle;
    EFI_SIMPLE_TEXT_OUTPUT  *ConOut;
    EFI_HANDLE               StandardErrorHandle;
    void                    *StdErr;
    void                    *RuntimeServices;
    EFI_BOOT_SERVICES       *BootServices;
    UINTN                    NumberOfTableEntries;
    EFI_CONFIGURATION_TABLE *ConfigurationTable;
} EFI_SYSTEM_TABLE;

typedef struct {
    UINT32            Revision;
    EFI_HANDLE        ParentHandle;
    EFI_SYSTEM_TABLE *SystemTable;
    EFI_HANDLE        DeviceHandle;
} EFI_LOADED_IMAGE;

typedef struct _EFI_FILE {
    UINT64 Revision;
    EFI_STATUS (*Open)(struct _EFI_FILE *This, struct _EFI_FILE **NewHandle, const CHAR16 *FileName, UINT64 OpenMode, UINT64 Attributes);
    EFI_STATUS (*Close)(struct _EFI_FILE *This);
    void *Delete;
    EFI_STATUS (*Read)(struct _EFI_FILE *This, UINTN *BufferSize, void *Buffer);
} EFI_FILE;

typedef struct _EFI_SIMPLE_FS {
    UINT64 Revision;
    EFI_STATUS (*OpenVolume)(struct _EFI_SIMPLE_FS *This, EFI_FILE **Root);
} EFI_SIMPLE_FS;

// ZBI constants matching upstream Fuchsia sdk/lib/zbi-format.
#define ZBI_TYPE_CONTAINER                  0x544f4f42u
#define ZBI_TYPE_KERNEL_ARM64               0x384e524bu
#define ZBI_TYPE_CPU_TOPOLOGY               0x43505533u
#define ZBI_TYPE_MEM_CONFIG                 0x434d454du
#define ZBI_TYPE_KERNEL_DRIVER              0x5652444bu
#define ZBI_TYPE_ACPI_RSDP                  0x50445352u
#define ZBI_TYPE_EFI_SYSTEM_TABLE           0x53494645u
#define ZBI_ITEM_MAGIC                      0xb5781729u
#define ZBI_ITEM_NO_CRC32                   0x4a87e8d6u
#define ZBI_FLAGS_VERSION                   0x00010000u

#define ZBI_KERNEL_DRIVER_ARM_PSCI          0x49435350u
#define ZBI_KERNEL_DRIVER_ARM_GIC_V3        0x33434947u
#define ZBI_KERNEL_DRIVER_ARM_GENERIC_TIMER 0x4d495441u
#define ZBI_KERNEL_DRIVER_PL011_UART        0x55304c50u
#define ZBI_KERNEL_DRIVER_I8250_MMIO32_UART 0x4d353238u
#define ZBI_KERNEL_DRIVER_I8250_MMIO8_UART  0x42353238u

#define ZBI_MEM_TYPE_RAM        1u
#define ZBI_MEM_TYPE_PERIPHERAL 2u
#define ZBI_MEM_TYPE_RESERVED   3u

typedef struct {
    UINT32 type;
    UINT32 length;
    UINT32 extra;
    UINT32 flags;
    UINT32 reserved0;
    UINT32 reserved1;
    UINT32 magic;
    UINT32 crc32;
} zbi_header_t;

typedef struct {
    UINT64 entry;
    UINT64 reserve_memory_size;
} zbi_kernel_t;

typedef struct {
    UINT64 mmio_phys;
    UINT32 irq;
    UINT32 flags;
} zbi_dcfg_simple_t;

typedef struct {
    UINT8  use_hvc;
    UINT8  reserved[7];
    UINT64 shutdown_args[3];
    UINT64 reboot_args[3];
    UINT64 reboot_bootloader_args[3];
    UINT64 reboot_recovery_args[3];
} zbi_dcfg_arm_psci_driver_t;

typedef struct {
    UINT64 mmio_phys;
    UINT64 gicd_offset;
    UINT64 gicr_offset;
    UINT64 gicr_stride;
    UINT64 its_phys;
    UINT32 ipi_base;
    UINT8  optional;
    UINT8  reserved1[3];
} zbi_dcfg_arm_gic_v3_driver_t;

typedef struct {
    UINT32 irq_phys;
    UINT32 irq_virt;
    UINT32 irq_sphys;
    UINT32 freq_override;
} zbi_dcfg_arm_generic_timer_driver_t;

typedef struct {
    UINT64 paddr;
    UINT64 length;
    UINT32 type;
    UINT32 reserved;
} zbi_mem_range_t;

typedef struct {
    UINT8 cluster_1_id;
    UINT8 cluster_2_id;
    UINT8 cluster_3_id;
    UINT8 cpu_id;
    UINT8 gic_id;
} zbi_topology_arm64_info_t;

typedef struct {
    UINT64 discriminant;
    union {
        zbi_topology_arm64_info_t arm64;
        UINT8 raw[24];
    };
} zbi_topology_arch_info_t;

typedef struct {
    zbi_topology_arch_info_t architecture_info;
    UINT16 flags;
    UINT16 logical_ids[4];
    UINT8  logical_id_count;
    UINT8  _pad[5];
} zbi_topology_processor_t;

typedef struct {
    UINT64 discriminant;
    union {
        zbi_topology_processor_t processor;
        UINT8 raw[48];
    };
} zbi_topology_entity_t;

typedef struct {
    zbi_topology_entity_t entity;
    UINT16 parent_index;
    UINT16 _pad[3];
} zbi_topology_node_t;

static void zmem(void *p, size_t n) {
    UINT8 *b = (UINT8 *)p;
    for (size_t i = 0; i < n; i++) b[i] = 0;
}

static void cpymem(void *dst, const void *src, size_t n) {
    UINT8 *d = (UINT8 *)dst;
    const UINT8 *s = (const UINT8 *)src;
    for (size_t i = 0; i < n; i++) d[i] = s[i];
}

static int guid_eq(const EFI_GUID *a, const EFI_GUID *b) {
    const UINT8 *pa = (const UINT8 *)a, *pb = (const UINT8 *)b;
    for (size_t i = 0; i < 16; i++) {
        if (pa[i] != pb[i]) return 0;
    }
    return 1;
}

static EFI_SYSTEM_TABLE *gST;

static void efi_puts(const char *s) {
    if (!gST || !gST->ConOut) return;
    CHAR16 buf[256];
    size_t i = 0;
    while (*s && i < 253) {
        if (*s == '\n') buf[i++] = '\r';
        buf[i++] = (CHAR16)(UINT8)*s++;
    }
    buf[i] = 0;
    gST->ConOut->OutputString(gST->ConOut, buf);
}

static void efi_hex64(UINT64 v) {
    static const char h[] = "0123456789abcdef";
    char buf[19];
    buf[0] = '0';
    buf[1] = 'x';
    for (int i = 0; i < 16; i++) buf[2 + i] = h[(v >> (60 - i * 4)) & 0xF];
    buf[18] = 0;
    efi_puts(buf);
}

static void zbi_append(UINT8 *zbi_base, UINT32 type, UINT32 extra, const void *payload, UINT32 len) {
    zbi_header_t *cont = (zbi_header_t *)zbi_base;
    UINT32 off = sizeof(zbi_header_t) + cont->length;
    zbi_header_t *hdr = (zbi_header_t *)(zbi_base + off);
    hdr->type = type;
    hdr->length = len;
    hdr->extra = extra;
    hdr->flags = ZBI_FLAGS_VERSION;
    hdr->reserved0 = 0;
    hdr->reserved1 = 0;
    hdr->magic = ZBI_ITEM_MAGIC;
    hdr->crc32 = ZBI_ITEM_NO_CRC32;
    if (len > 0) cpymem(zbi_base + off + sizeof(zbi_header_t), payload, len);
    UINT32 padded = (len + 7u) & ~7u;
    for (UINT32 i = len; i < padded; i++) zbi_base[off + sizeof(zbi_header_t) + i] = 0;
    cont->length += sizeof(zbi_header_t) + padded;
}

static UINT16 rd16(const UINT8 *p) {
    return (UINT16)p[0] | ((UINT16)p[1] << 8);
}

static UINT32 rd32(const UINT8 *p) {
    return (UINT32)p[0] | ((UINT32)p[1] << 8) | ((UINT32)p[2] << 16) | ((UINT32)p[3] << 24);
}

static UINT64 rd64(const UINT8 *p) {
    return (UINT64)rd32(p) | ((UINT64)rd32(p + 4) << 32);
}

static const UINT8 *find_acpi_table(const UINT8 *rsdp, const char sig[4]) {
    if (!rsdp) return NULL;
    UINT64 xsdt_addr = rd64(rsdp + 24);
    if (!xsdt_addr) return NULL;
    const UINT8 *xsdt = (const UINT8 *)(uintptr_t)xsdt_addr;
    UINT32 len = rd32(xsdt + 4);
    if (len < 36) return NULL;
    UINT32 n = (len - 36) / 8;
    for (UINT32 i = 0; i < n; i++) {
        const UINT8 *tbl = (const UINT8 *)(uintptr_t)rd64(xsdt + 36 + i * 8);
        if (tbl && tbl[0] == sig[0] && tbl[1] == sig[1] && tbl[2] == sig[2] && tbl[3] == sig[3]) {
            return tbl;
        }
    }
    return NULL;
}

// Clean D-cache to PoC over [addr, addr+len) so Zircon observes all bytes with MMU off.
static void dcache_clean(const void *addr, size_t len) {
    UINT64 p = (UINT64)(uintptr_t)addr & ~63ULL;
    UINT64 end = (UINT64)(uintptr_t)addr + len;
    while (p < end) {
        __asm__ volatile("dc cvac, %0" : : "r"(p) : "memory");
        p += 64;
    }
    __asm__ volatile("dsb sy\nisb" ::: "memory");
}

static void __attribute__((noreturn)) jump_to_zircon(UINT64 entry_addr, UINT64 data_zbi_addr) {
    __asm__ volatile(
        "msr daifset, #0xf\n"
        "mrs x2, CurrentEL\n"
        "cmp x2, #8\n"
        "b.eq 2f\n"
        "mrs x3, sctlr_el1\n"
        "bic x3, x3, #1\n"
        "bic x3, x3, #4\n"
        "msr sctlr_el1, x3\n"
        "b 3f\n"
        "2:\n"
        "mrs x3, sctlr_el2\n"
        "bic x3, x3, #1\n"
        "bic x3, x3, #4\n"
        "msr sctlr_el2, x3\n"
        "3:\n"
        "dsb sy\n"
        "isb\n"
        "ic iallu\n"
        "dsb sy\n"
        "isb\n"
        "mov x0, %1\n"
        "mov x1, xzr\n"
        "mov x2, xzr\n"
        "mov x3, xzr\n"
        "br %0\n"
        : : "r"(entry_addr), "r"(data_zbi_addr) : "x0", "x1", "x2", "x3", "memory"
    );
    for (;;) {}
}

EFI_STATUS efi_main(EFI_HANDLE ImageHandle, EFI_SYSTEM_TABLE *SystemTable) {
    gST = SystemTable;
    EFI_BOOT_SERVICES *BS = SystemTable->BootServices;
    BS->SetWatchdogTimer(0, 0, 0, NULL);
    // Locate the ACPI 2.0 RSDP first so MCFG selects the right ZBI for this VMM:
    // Cloud Hypervisor (thv-kvm, MCFG 0x30000000) loads \EFI\FUCHSIA\CLOUDHV.ZBI,
    // while AWS Nitro (thv-nitro, MCFG 0x20000000) loads \EFI\FUCHSIA\FUCHSIA.ZBI.
    const UINT8 *rsdp = NULL;
    for (UINTN i = 0; i < SystemTable->NumberOfTableEntries; i++) {
        if (guid_eq(&SystemTable->ConfigurationTable[i].VendorGuid, &GUID_ACPI20)) {
            rsdp = (const UINT8 *)SystemTable->ConfigurationTable[i].VendorTable;
            break;
        }
    }
    const UINT8 *mcfg = find_acpi_table(rsdp, "MCFG");
    int isCloudHV = 0;
    if (mcfg && rd32(mcfg + 4) >= 60 && rd64(mcfg + 44) == 0x30000000ULL) {
        isCloudHV = 1;
    }

    // Open the selected ZBI from the ESP that launched this loader.
    EFI_LOADED_IMAGE *li = NULL;
    if (BS->HandleProtocol(ImageHandle, &GUID_LOADED_IMAGE, (void **)&li) != EFI_SUCCESS || !li) {
        efi_puts("fuchsia-uefi-arm64: HandleProtocol(LoadedImage) failed\n");
        return 1;
    }
    EFI_SIMPLE_FS *sfs = NULL;
    if (BS->HandleProtocol(li->DeviceHandle, &GUID_SIMPLE_FS, (void **)&sfs) != EFI_SUCCESS || !sfs) {
        efi_puts("fuchsia-uefi-arm64: HandleProtocol(SimpleFS) failed\n");
        return 1;
    }
    EFI_FILE *root = NULL;
    if (sfs->OpenVolume(sfs, &root) != EFI_SUCCESS || !root) {
        efi_puts("fuchsia-uefi-arm64: OpenVolume failed\n");
        return 1;
    }
    static const CHAR16 nitroZbiPath[] = L"\\EFI\\FUCHSIA\\FUCHSIA.ZBI";
    static const CHAR16 cloudHvZbiPath[] = L"\\EFI\\FUCHSIA\\CLOUDHV.ZBI";
    const CHAR16 *zbiPath = isCloudHV ? cloudHvZbiPath : nitroZbiPath;
    efi_puts(isCloudHV ? "fuchsia-uefi-arm64: loading \\EFI\\FUCHSIA\\CLOUDHV.ZBI\n"
                       : "fuchsia-uefi-arm64: loading \\EFI\\FUCHSIA\\FUCHSIA.ZBI\n");
    EFI_FILE *zf = NULL;
    if (root->Open(root, &zf, zbiPath, 1 /* Read */, 0) != EFI_SUCCESS || !zf) {
        efi_puts("fuchsia-uefi-arm64: open ZBI failed\n");
        return 1;
    }

    UINTN maxZbi = 48ULL * 1024 * 1024;
    EFI_PHYSICAL_ADDRESS rawZbiAddr = 0;
    if (BS->AllocatePages(0, 2 /* EfiLoaderData */, maxZbi / 4096, &rawZbiAddr) != EFI_SUCCESS) {
        efi_puts("fuchsia-uefi-arm64: AllocatePages(rawZbi) failed\n");
        return 1;
    }
    UINTN rawZbiLen = maxZbi;
    if (zf->Read(zf, &rawZbiLen, (void *)(uintptr_t)rawZbiAddr) != EFI_SUCCESS || rawZbiLen < 96) {
        efi_puts("fuchsia-uefi-arm64: Read ZBI failed\n");
        return 1;
    }
    zf->Close(zf);
    root->Close(root);

    UINT8 *raw = (UINT8 *)(uintptr_t)rawZbiAddr;
    zbi_header_t *cont = (zbi_header_t *)raw;
    zbi_header_t *kitem = (zbi_header_t *)(raw + sizeof(zbi_header_t));
    if (cont->type != ZBI_TYPE_CONTAINER || kitem->type != ZBI_TYPE_KERNEL_ARM64) {
        efi_puts("fuchsia-uefi-arm64: invalid ZBI or missing KRN8 item\n");
        return 1;
    }
    zbi_kernel_t *khdr = (zbi_kernel_t *)(raw + 2 * sizeof(zbi_header_t));
    UINT64 kEntryOff = khdr->entry;
    UINT64 kReserve = khdr->reserve_memory_size;
    UINT32 kItemPadded = (kitem->length + 7u) & ~7u;
    UINT64 kTotalBytes = 2 * sizeof(zbi_header_t) + kItemPadded + kReserve;

    // Allocate a 64 KiB-aligned buffer for the kernel ZBI container plus reserve tail.
    UINTN kAllocPages = (kTotalBytes + 65536 + 4095) / 4096;
    EFI_PHYSICAL_ADDRESS kRawAddr = 0;
    if (BS->AllocatePages(0, 2, kAllocPages, &kRawAddr) != EFI_SUCCESS) {
        efi_puts("fuchsia-uefi-arm64: AllocatePages(kernel) failed\n");
        return 1;
    }
    UINT64 kAligned = (kRawAddr + 65535ULL) & ~65535ULL;
    UINT8 *kBuf = (UINT8 *)(uintptr_t)kAligned;
    zmem(kBuf, kTotalBytes);
    zbi_header_t *kCont = (zbi_header_t *)kBuf;
    *kCont = *cont;
    kCont->length = sizeof(zbi_header_t) + kItemPadded;
    cpymem(kBuf + sizeof(zbi_header_t), kitem, sizeof(zbi_header_t) + kItemPadded);

    // Allocate a 64 KiB-aligned buffer for the data ZBI items plus scratch headroom.
    UINT32 restOff = 2 * sizeof(zbi_header_t) + kItemPadded;
    UINT32 restLen = (sizeof(zbi_header_t) + cont->length) - restOff;
    UINTN dAllocPages = (sizeof(zbi_header_t) + restLen + 262144 + 65536) / 4096;
    EFI_PHYSICAL_ADDRESS dRawAddr = 0;
    if (BS->AllocatePages(0, 2, dAllocPages, &dRawAddr) != EFI_SUCCESS) {
        efi_puts("fuchsia-uefi-arm64: AllocatePages(dataZbi) failed\n");
        return 1;
    }
    UINT64 dAligned = (dRawAddr + 65535ULL) & ~65535ULL;
    UINT8 *dBuf = (UINT8 *)(uintptr_t)dAligned;
    zbi_header_t *dCont = (zbi_header_t *)dBuf;
    *dCont = *cont;
    dCont->length = restLen;
    cpymem(dBuf + sizeof(zbi_header_t), raw + restOff, restLen);

    // Populate Zircon ARM64 hardware ZBI items from the ACPI 2.0 RSDP.
    if (rsdp) {
        UINT64 rsdpPhys = (UINT64)(uintptr_t)rsdp;
        zbi_append(dBuf, ZBI_TYPE_ACPI_RSDP, 0, &rsdpPhys, sizeof(rsdpPhys));
    }
    UINT64 stPhys = (UINT64)(uintptr_t)SystemTable;
    zbi_append(dBuf, ZBI_TYPE_EFI_SYSTEM_TABLE, 0, &stPhys, sizeof(stPhys));

    // Parse MADT for GICv3 distributor, redistributor, ITS, and SMP CPU topology.
    const UINT8 *madt = find_acpi_table(rsdp, "APIC");
    if (madt) {
        UINT32 mlen = rd32(madt + 4);
        UINT64 gicd = 0, gicr = 0, its = 0;
        static zbi_topology_node_t cpus[64];
        UINT32 ncpu = 0;
        UINT32 off = 44;
        while (off + 2 <= mlen) {
            UINT8 etype = madt[off];
            UINT8 elen = madt[off + 1];
            if (elen < 2 || off + elen > mlen) break;
            if (etype == 0x0B && elen >= 76) { // GICC
                UINT32 flags = rd32(madt + off + 12);
                UINT64 mpidr = rd64(madt + off + 68);
                UINT64 gicr_cpu = rd64(madt + off + 60);
                if (gicr == 0 && gicr_cpu != 0) gicr = gicr_cpu;
                if ((flags & 1) && ncpu < 64) {
                    zmem(&cpus[ncpu], sizeof(cpus[ncpu]));
                    cpus[ncpu].entity.discriminant = 1; // PROCESSOR
                    cpus[ncpu].entity.processor.architecture_info.discriminant = 1; // ARM64
                    cpus[ncpu].entity.processor.architecture_info.arm64.cpu_id = (UINT8)(mpidr & 0xFF);
                    cpus[ncpu].entity.processor.architecture_info.arm64.cluster_1_id = (UINT8)((mpidr >> 8) & 0xFF);
                    cpus[ncpu].entity.processor.architecture_info.arm64.cluster_2_id = (UINT8)((mpidr >> 16) & 0xFF);
                    cpus[ncpu].entity.processor.architecture_info.arm64.cluster_3_id = (UINT8)((mpidr >> 32) & 0xFF);
                    cpus[ncpu].entity.processor.architecture_info.arm64.gic_id = (UINT8)ncpu;
                    cpus[ncpu].entity.processor.flags = (ncpu == 0) ? 3 : 0; // PRIMARY|INTERRUPT
                    cpus[ncpu].entity.processor.logical_ids[0] = (UINT16)ncpu;
                    cpus[ncpu].entity.processor.logical_id_count = 1;
                    cpus[ncpu].parent_index = 0xFFFF;
                    ncpu++;
                }
            } else if (etype == 0x0C && elen >= 24) { // GICD
                gicd = rd64(madt + off + 8);
            } else if (etype == 0x0E && elen >= 16) { // GICR
                gicr = rd64(madt + off + 4);
            } else if (etype == 0x0F && elen >= 16) { // GIC ITS
                if (its == 0) its = rd64(madt + off + 8);
            }
            off += elen;
        }
        if (ncpu > 0) {
            zbi_append(dBuf, ZBI_TYPE_CPU_TOPOLOGY, 0, cpus, ncpu * sizeof(zbi_topology_node_t));
        }
        if (gicd && gicr) {
            UINT64 base = (gicd < gicr) ? gicd : gicr;
            zbi_dcfg_arm_gic_v3_driver_t g;
            zmem(&g, sizeof(g));
            g.mmio_phys = base;
            g.gicd_offset = gicd - base;
            g.gicr_offset = gicr - base;
            g.gicr_stride = 0x20000;
            g.its_phys = its;
            zbi_append(dBuf, ZBI_TYPE_KERNEL_DRIVER, ZBI_KERNEL_DRIVER_ARM_GIC_V3, &g, sizeof(g));
            efi_puts("fuchsia-uefi-arm64: GICv3 gicd="); efi_hex64(gicd);
            efi_puts(" gicr="); efi_hex64(gicr);
            efi_puts(" its="); efi_hex64(its); efi_puts("\n");
        }
    }

    // Re-home sub-page PCIe switch-port BAR0s on AWS Nitro bus 3 onto 4 KiB
    // boundaries so Zircon bus-pci's zx_vmo_create_physical() succeeds for
    // every downstream port and discovers virtio-blk, virtio-net, and virtio-rng.
    if (mcfg) {
        UINT32 mclen = rd32(mcfg + 4);
        UINT32 nextBridgeBar = 0x84210000u;
        for (UINT32 o = 44; o + 16 <= mclen; o += 16) {
            UINT64 base = rd64(mcfg + o);
            UINT8 b0 = mcfg[o + 10];
            UINT8 b1 = mcfg[o + 11];
            if (base != 0x20000000ULL || b0 > 3 || b1 < 3) continue;
            for (UINT32 dev = 0; dev < 32; dev++) {
                for (UINT32 fn = 0; fn < 8; fn++) {
                    UINT64 cfg = base + (3ULL << 20) + ((UINT64)dev << 15) + ((UINT64)fn << 12);
                    UINT32 id = *(volatile UINT32 *)(uintptr_t)cfg;
                    if (id == 0xFFFFFFFFu || id == 0) {
                        if (fn == 0) break;
                        continue;
                    }
                    UINT32 cls = *(volatile UINT32 *)(uintptr_t)(cfg + 8);
                    UINT32 bar0 = *(volatile UINT32 *)(uintptr_t)(cfg + 0x10);
                    if ((cls >> 16) == 0x0604 && (bar0 & 0xFF0u) != 0) {
                        *(volatile UINT32 *)(uintptr_t)(cfg + 0x10) = nextBridgeBar;
                        nextBridgeBar += 0x1000u;
                    }
                }
            }
        }
    }

    // Parse GTDT for ARM Generic Timer GSIVs.
    const UINT8 *gtdt = find_acpi_table(rsdp, "GTDT");
    if (gtdt && rd32(gtdt + 4) >= 72) {
        zbi_dcfg_arm_generic_timer_driver_t t;
        zmem(&t, sizeof(t));
        t.irq_sphys = rd32(gtdt + 48);
        t.irq_phys = rd32(gtdt + 56);
        t.irq_virt = rd32(gtdt + 64);
        zbi_append(dBuf, ZBI_TYPE_KERNEL_DRIVER, ZBI_KERNEL_DRIVER_ARM_GENERIC_TIMER, &t, sizeof(t));
    }

    // Parse FADT for PSCI HVC vs SMC conduit.
    const UINT8 *fadt = find_acpi_table(rsdp, "FACP");
    {
        zbi_dcfg_arm_psci_driver_t psci;
        zmem(&psci, sizeof(psci));
        if (fadt && rd32(fadt + 4) >= 131) {
            UINT16 arm_boot_arch = rd16(fadt + 129);
            psci.use_hvc = (arm_boot_arch & 2) ? 1 : 0;
        } else {
            psci.use_hvc = 1;
        }
        zbi_append(dBuf, ZBI_TYPE_KERNEL_DRIVER, ZBI_KERNEL_DRIVER_ARM_PSCI, &psci, sizeof(psci));
    }

    // Parse SPCR for UART, supporting both PL011 (0x03) and 16550 MMIO (0x00/0x01/0x12).
    UINT64 uartPhys = 0;
    const UINT8 *spcr = find_acpi_table(rsdp, "SPCR");
    if (spcr && rd32(spcr + 4) >= 60) {
        UINT8 itype = spcr[36];
        UINT8 acc_sz = spcr[43];
        UINT64 uaddr = rd64(spcr + 44);
        UINT32 uirq = rd32(spcr + 54);
        zbi_dcfg_simple_t u;
        zmem(&u, sizeof(u));
        u.mmio_phys = uaddr;
        u.irq = uirq;
        UINT32 kdrv = 0;
        if (itype == 0x03) {
            kdrv = ZBI_KERNEL_DRIVER_PL011_UART;
        } else if (itype == 0x00 || itype == 0x01 || itype == 0x12) {
            kdrv = (acc_sz == 1) ? ZBI_KERNEL_DRIVER_I8250_MMIO8_UART : ZBI_KERNEL_DRIVER_I8250_MMIO32_UART;
        }
        if (kdrv && uaddr) {
            uartPhys = uaddr;
            zbi_append(dBuf, ZBI_TYPE_KERNEL_DRIVER, kdrv, &u, sizeof(u));
            efi_puts("fuchsia-uefi-arm64: SPCR addr="); efi_hex64(uaddr);
            efi_puts(" irq="); efi_hex64(uirq); efi_puts("\n");
        }
    }

    // Snapshot the UEFI memory map into ZBI_TYPE_MEM_CONFIG and call ExitBootServices.
    static UINT8 mmapBuf[32768];
    static zbi_mem_range_t memRanges[512];
    UINTN mapSz = sizeof(mmapBuf), mapKey = 0, descSz = 0;
    UINT32 descVer = 0;
    EFI_STATUS st = BS->GetMemoryMap(&mapSz, (EFI_MEMORY_DESCRIPTOR *)mmapBuf, &mapKey, &descSz, &descVer);
    if (st != EFI_SUCCESS) {
        efi_puts("fuchsia-uefi-arm64: GetMemoryMap failed\n");
        return st;
    }
    UINT32 nr = 0;
    UINTN count = (descSz > 0) ? (mapSz / descSz) : 0;
    for (UINTN i = 0; i < count && nr < 509; i++) {
        EFI_MEMORY_DESCRIPTOR *d = (EFI_MEMORY_DESCRIPTOR *)(mmapBuf + i * descSz);
        UINT32 ztype = ZBI_MEM_TYPE_RESERVED;
        switch (d->Type) {
        case 1: // EfiLoaderCode
        case 2: // EfiLoaderData
        case 3: // EfiBootServicesCode
        case 4: // EfiBootServicesData
        case 7: // EfiConventionalMemory
            ztype = ZBI_MEM_TYPE_RAM;
            break;
        case 11: // EfiMemoryMappedIO
        case 12: // EfiMemoryMappedIOPortSpace
            ztype = ZBI_MEM_TYPE_PERIPHERAL;
            break;
        }
        if (nr > 0 && memRanges[nr - 1].type == ztype &&
            memRanges[nr - 1].paddr + memRanges[nr - 1].length == d->PhysicalStart) {
            memRanges[nr - 1].length += d->NumberOfPages << 12;
        } else {
            memRanges[nr].paddr = d->PhysicalStart;
            memRanges[nr].length = d->NumberOfPages << 12;
            memRanges[nr].type = ztype;
            memRanges[nr].reserved = 0;
            nr++;
        }
    }
    // Cover low MMIO (GICv3, ITS, ECAM) and UART/PCIe MMIO32 windows as peripheral ranges.
    memRanges[nr].paddr = 0x00000000ULL;
    memRanges[nr].length = 0x40000000ULL;
    memRanges[nr].type = ZBI_MEM_TYPE_PERIPHERAL;
    memRanges[nr].reserved = 0;
    nr++;
    if (uartPhys >= 0x40000000ULL) {
        memRanges[nr].paddr = uartPhys & ~0xFFFULL;
        memRanges[nr].length = 0x10000000ULL;
        memRanges[nr].type = ZBI_MEM_TYPE_PERIPHERAL;
        memRanges[nr].reserved = 0;
        nr++;
    }
    zbi_append(dBuf, ZBI_TYPE_MEM_CONFIG, 0, memRanges, nr * sizeof(zbi_mem_range_t));

    efi_puts("fuchsia-uefi-arm64: jumping to Zircon at ");
    efi_hex64(kAligned + kEntryOff);
    efi_puts("\n");

    st = BS->ExitBootServices(ImageHandle, mapKey);
    if (st != EFI_SUCCESS) {
        mapSz = sizeof(mmapBuf);
        if (BS->GetMemoryMap(&mapSz, (EFI_MEMORY_DESCRIPTOR *)mmapBuf, &mapKey, &descSz, &descVer) == EFI_SUCCESS) {
            st = BS->ExitBootServices(ImageHandle, mapKey);
        }
    }
    if (st != EFI_SUCCESS) {
        efi_puts("fuchsia-uefi-arm64: ExitBootServices failed\n");
        return st;
    }

    dcache_clean(kBuf, kTotalBytes);
    dcache_clean(dBuf, sizeof(zbi_header_t) + dCont->length);
    jump_to_zircon(kAligned + kEntryOff, dAligned);
}
