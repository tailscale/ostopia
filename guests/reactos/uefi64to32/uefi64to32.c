// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// uefi64to32.c is a standalone 64-bit UEFI (x86_64) to 32-bit UEFI (IA32)
// chainloader. It loads \EFI\BOOT\BOOTIA32.EFI (ReactOS i386 uefildr.efi) into
// low 32-bit memory, constructs a synthetic 32-bit EFI_SYSTEM_TABLE backed by
// a 32-to-64-bit mode-switching trampoline, switches the CPU to flat 32-bit
// protected mode, and invokes the 32-bit EFI entry point.

#include <stdint.h>
#include <stddef.h>

#define EFIAPI __attribute__((ms_abi))

typedef uint64_t UINT64;
typedef uint32_t UINT32;
typedef uint16_t UINT16;
typedef uint8_t  UINT8;
typedef uint64_t UINTN;
typedef uint64_t EFI_STATUS;
typedef void    *EFI_HANDLE;
typedef void    *EFI_EVENT;
typedef uint64_t EFI_PHYSICAL_ADDRESS;
typedef uint64_t EFI_VIRTUAL_ADDRESS;
typedef uint64_t EFI_LBA;
typedef uint16_t CHAR16;

typedef struct {
    UINT32 Data1;
    UINT16 Data2;
    UINT16 Data3;
    UINT8  Data4[8];
} EFI_GUID;

#define EFI_SUCCESS              0ULL
#define EFI_ERR64(c)             (0x8000000000000000ULL | (UINT64)(c))
#define EFI_ERR32(c)             (0x80000000U | (UINT32)(c))
#define EFI_INVALID_PARAMETER    EFI_ERR64(2)
#define EFI_UNSUPPORTED          EFI_ERR64(3)
#define EFI_BUFFER_TOO_SMALL     EFI_ERR64(5)
#define EFI_NOT_READY            EFI_ERR64(6)
#define EFI_OUT_OF_RESOURCES     EFI_ERR64(9)
#define EFI_NOT_FOUND            EFI_ERR64(14)

static inline UINT32 status64_to_32(EFI_STATUS st) {
    if (st & 0x8000000000000000ULL) {
        return 0x80000000U | (UINT32)(st & 0x7FFFFFFFU);
    }
    return (UINT32)st;
}

static const EFI_GUID GUID_LOADED_IMAGE = {
    0x5B1B31A1, 0x9562, 0x11D2, {0x8E, 0x3F, 0x00, 0xA0, 0xC9, 0x69, 0x72, 0x3B}
};
static const EFI_GUID GUID_SIMPLE_FS = {
    0x0964E5B22, 0x6459, 0x11D2, {0x8E, 0x39, 0x00, 0xA0, 0xC9, 0x69, 0x72, 0x3B}
};
static const EFI_GUID GUID_BLOCK_IO = {
    0x964E5B21, 0x6459, 0x11D2, {0x8E, 0x39, 0x00, 0xA0, 0xC9, 0x69, 0x72, 0x3B}
};
static const EFI_GUID GUID_DEVICE_PATH = {
    0x09576E91, 0x6D3F, 0x11D2, {0x8E, 0x39, 0x00, 0xA0, 0xC9, 0x69, 0x72, 0x3B}
};
static const EFI_GUID GUID_GOP = {
    0x9042A9DE, 0x23DC, 0x4A38, {0x96, 0xFB, 0x7A, 0xDE, 0xD0, 0x80, 0x51, 0x6A}
};

// Minimal 64-bit UEFI definitions needed by the chainloader.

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
} EFI_CONFIGURATION_TABLE64;

typedef struct _EFI_SIMPLE_TEXT_OUTPUT64 {
    void *Reset;
    EFI_STATUS (EFIAPI *OutputString)(struct _EFI_SIMPLE_TEXT_OUTPUT64 *This, CHAR16 *String);
} EFI_SIMPLE_TEXT_OUTPUT64;

typedef struct {
    EFI_TABLE_HEADER Hdr;
    EFI_STATUS (EFIAPI *GetTime)(void *Time, void *Capabilities);
    void *SetTime;
    void *GetWakeupTime;
    void *SetWakeupTime;
    void *SetVirtualAddressMap;
    void *ConvertPointer;
    void *GetVariable;
    void *GetNextVariableName;
    void *SetVariable;
    void *GetNextHighMonotonicCount;
    void (EFIAPI *ResetSystem)(UINT32 ResetType, EFI_STATUS ResetStatus, UINTN DataSize, void *ResetData);
} EFI_RUNTIME_SERVICES64;

typedef struct {
    EFI_TABLE_HEADER Hdr;
    void *RaiseTPL;
    void *RestoreTPL;
    EFI_STATUS (EFIAPI *AllocatePages)(UINT32 Type, UINT32 MemoryType, UINTN Pages, EFI_PHYSICAL_ADDRESS *Memory);
    EFI_STATUS (EFIAPI *FreePages)(EFI_PHYSICAL_ADDRESS Memory, UINTN Pages);
    EFI_STATUS (EFIAPI *GetMemoryMap)(UINTN *MemoryMapSize, EFI_MEMORY_DESCRIPTOR *MemoryMap, UINTN *MapKey, UINTN *DescriptorSize, UINT32 *DescriptorVersion);
    EFI_STATUS (EFIAPI *AllocatePool)(UINT32 PoolType, UINTN Size, void **Buffer);
    EFI_STATUS (EFIAPI *FreePool)(void *Buffer);
    void *CreateEvent;
    void *SetTimer;
    void *WaitForEvent;
    void *SignalEvent;
    void *CloseEvent;
    void *CheckEvent;
    void *InstallProtocolInterface;
    void *ReinstallProtocolInterface;
    void *UninstallProtocolInterface;
    EFI_STATUS (EFIAPI *HandleProtocol)(EFI_HANDLE Handle, const EFI_GUID *Protocol, void **Interface);
    void *Reserved;
    void *RegisterProtocolNotify;
    EFI_STATUS (EFIAPI *LocateHandle)(UINT32 SearchType, const EFI_GUID *Protocol, void *SearchKey, UINTN *BufferSize, EFI_HANDLE *Buffer);
    void *LocateDevicePath;
    void *InstallConfigurationTable;
    void *LoadImage;
    void *StartImage;
    void *Exit;
    void *UnloadImage;
    EFI_STATUS (EFIAPI *ExitBootServices)(EFI_HANDLE ImageHandle, UINTN MapKey);
    void *GetNextMonotonicCount;
    EFI_STATUS (EFIAPI *Stall)(UINTN Microseconds);
    EFI_STATUS (EFIAPI *SetWatchdogTimer)(UINTN Timeout, UINT64 WatchdogCode, UINTN DataSize, CHAR16 *WatchdogData);
    void *ConnectController;
    void *DisconnectController;
    void *OpenProtocol;
    void *CloseProtocol;
    void *OpenProtocolInformation;
    void *ProtocolsPerHandle;
    void *LocateHandleBuffer;
    EFI_STATUS (EFIAPI *LocateProtocol)(const EFI_GUID *Protocol, void *Registration, void **Interface);
} EFI_BOOT_SERVICES64;

typedef struct {
    EFI_TABLE_HEADER           Hdr;
    CHAR16                    *FirmwareVendor;
    UINT32                     FirmwareRevision;
    EFI_HANDLE                 ConsoleInHandle;
    void                      *ConIn;
    EFI_HANDLE                 ConsoleOutHandle;
    EFI_SIMPLE_TEXT_OUTPUT64  *ConOut;
    EFI_HANDLE                 StandardErrorHandle;
    void                      *StdErr;
    EFI_RUNTIME_SERVICES64    *RuntimeServices;
    EFI_BOOT_SERVICES64       *BootServices;
    UINTN                      NumberOfTableEntries;
    EFI_CONFIGURATION_TABLE64 *ConfigurationTable;
} EFI_SYSTEM_TABLE64;

typedef struct {
    UINT32               Revision;
    EFI_HANDLE           ParentHandle;
    EFI_SYSTEM_TABLE64  *SystemTable;
    EFI_HANDLE           DeviceHandle;
    void                *FilePath;
    void                *Reserved;
    UINT32               LoadOptionsSize;
    void                *LoadOptions;
    void                *ImageBase;
    UINT64               ImageSize;
    UINT32               ImageCodeType;
    UINT32               ImageDataType;
    void                *Unload;
} EFI_LOADED_IMAGE64;

typedef struct _EFI_FILE64 {
    UINT64 Revision;
    EFI_STATUS (EFIAPI *Open)(struct _EFI_FILE64 *This, struct _EFI_FILE64 **NewHandle, const CHAR16 *FileName, UINT64 OpenMode, UINT64 Attributes);
    EFI_STATUS (EFIAPI *Close)(struct _EFI_FILE64 *This);
    void *Delete;
    EFI_STATUS (EFIAPI *Read)(struct _EFI_FILE64 *This, UINTN *BufferSize, void *Buffer);
} EFI_FILE64;

typedef struct _EFI_SIMPLE_FS64 {
    UINT64 Revision;
    EFI_STATUS (EFIAPI *OpenVolume)(struct _EFI_SIMPLE_FS64 *This, EFI_FILE64 **Root);
} EFI_SIMPLE_FS64;

typedef struct {
    UINT32 MediaId;
    UINT8  RemovableMedia;
    UINT8  MediaPresent;
    UINT8  LogicalPartition;
    UINT8  ReadOnly;
    UINT8  WriteCaching;
    UINT8  _pad[3];
    UINT32 BlockSize;
    UINT32 IoAlign;
    UINT32 _pad2;
    EFI_LBA LastBlock;
    EFI_LBA LowestAlignedLba;
    UINT32 LogicalBlocksPerPhysicalBlock;
    UINT32 OptimalTransferLengthGranularity;
} EFI_BLOCK_IO_MEDIA;

typedef struct _EFI_BLOCK_IO64 {
    UINT64              Revision;
    EFI_BLOCK_IO_MEDIA *Media;
    EFI_STATUS (EFIAPI *Reset)(struct _EFI_BLOCK_IO64 *This, UINT8 ExtendedVerification);
    EFI_STATUS (EFIAPI *ReadBlocks)(struct _EFI_BLOCK_IO64 *This, UINT32 MediaId, EFI_LBA Lba, UINTN BufferSize, void *Buffer);
    void               *WriteBlocks;
    void               *FlushBlocks;
} EFI_BLOCK_IO64;

typedef struct {
    UINT32 Version;
    UINT32 HorizontalResolution;
    UINT32 VerticalResolution;
    UINT32 PixelFormat;
    UINT32 RedMask;
    UINT32 GreenMask;
    UINT32 BlueMask;
    UINT32 ReservedMask;
    UINT32 PixelsPerScanLine;
} EFI_GOP_MODE_INFO;

typedef struct {
    UINT32             MaxMode;
    UINT32             Mode;
    EFI_GOP_MODE_INFO *Info;
    UINTN              SizeOfInfo;
    UINT64             FrameBufferBase;
    UINTN              FrameBufferSize;
} EFI_GOP_MODE64;

typedef struct _EFI_GOP64 {
    void           *QueryMode;
    void           *SetMode;
    void           *Blt;
    EFI_GOP_MODE64 *Mode;
} EFI_GOP64;

// Exact 32-bit IA32 UEFI table and protocol layouts (verified with i686-w64-mingw32-gcc).

typedef struct {
    EFI_GUID VendorGuid;
    UINT32   VendorTable;
} EFI_CONFIGURATION_TABLE32;

typedef struct {
    UINT32 Reset;
    UINT32 ReadKeyStroke;
    UINT32 WaitForKey;
} EFI_SIMPLE_TEXT_INPUT32;

typedef struct {
    UINT32 Reset;
    UINT32 OutputString;
    UINT32 TestString;
    UINT32 QueryMode;
    UINT32 SetMode;
    UINT32 SetAttribute;
    UINT32 ClearScreen;
    UINT32 SetCursorPosition;
    UINT32 EnableCursor;
    UINT32 Mode;
} EFI_SIMPLE_TEXT_OUTPUT32;

typedef struct {
    EFI_TABLE_HEADER Hdr;
    UINT32 GetTime;
    UINT32 SetTime;
    UINT32 GetWakeupTime;
    UINT32 SetWakeupTime;
    UINT32 SetVirtualAddressMap;
    UINT32 ConvertPointer;
    UINT32 GetVariable;
    UINT32 GetNextVariableName;
    UINT32 SetVariable;
    UINT32 GetNextHighMonotonicCount;
    UINT32 ResetSystem;
    UINT32 UpdateCapsule;
    UINT32 QueryCapsuleCapabilities;
    UINT32 QueryVariableInfo;
} EFI_RUNTIME_SERVICES32;

typedef struct {
    EFI_TABLE_HEADER Hdr;
    UINT32 RaiseTPL;
    UINT32 RestoreTPL;
    UINT32 AllocatePages;
    UINT32 FreePages;
    UINT32 GetMemoryMap;
    UINT32 AllocatePool;
    UINT32 FreePool;
    UINT32 CreateEvent;
    UINT32 SetTimer;
    UINT32 WaitForEvent;
    UINT32 SignalEvent;
    UINT32 CloseEvent;
    UINT32 CheckEvent;
    UINT32 InstallProtocolInterface;
    UINT32 ReinstallProtocolInterface;
    UINT32 UninstallProtocolInterface;
    UINT32 HandleProtocol;
    UINT32 Reserved;
    UINT32 RegisterProtocolNotify;
    UINT32 LocateHandle;
    UINT32 LocateDevicePath;
    UINT32 InstallConfigurationTable;
    UINT32 LoadImage;
    UINT32 StartImage;
    UINT32 Exit;
    UINT32 UnloadImage;
    UINT32 ExitBootServices;
    UINT32 GetNextMonotonicCount;
    UINT32 Stall;
    UINT32 SetWatchdogTimer;
    UINT32 ConnectController;
    UINT32 DisconnectController;
    UINT32 OpenProtocol;
    UINT32 CloseProtocol;
    UINT32 OpenProtocolInformation;
    UINT32 ProtocolsPerHandle;
    UINT32 LocateHandleBuffer;
    UINT32 LocateProtocol;
    UINT32 InstallMultipleProtocolInterfaces;
    UINT32 UninstallMultipleProtocolInterfaces;
    UINT32 CalculateCrc32;
    UINT32 CopyMem;
    UINT32 SetMem;
    UINT32 CreateEventEx;
} EFI_BOOT_SERVICES32;

typedef struct {
    EFI_TABLE_HEADER Hdr;
    UINT32 FirmwareVendor;
    UINT32 FirmwareRevision;
    UINT32 ConsoleInHandle;
    UINT32 ConIn;
    UINT32 ConsoleOutHandle;
    UINT32 ConOut;
    UINT32 StandardErrorHandle;
    UINT32 StdErr;
    UINT32 RuntimeServices;
    UINT32 BootServices;
    UINT32 NumberOfTableEntries;
    UINT32 ConfigurationTable;
} EFI_SYSTEM_TABLE32;

typedef struct {
    UINT32 Revision;
    UINT32 ParentHandle;
    UINT32 SystemTable;
    UINT32 DeviceHandle;
    UINT32 FilePath;
    UINT32 Reserved;
    UINT32 LoadOptionsSize;
    UINT32 LoadOptions;
    UINT32 ImageBase;
    UINT32 _pad36;
    UINT64 ImageSize;
    UINT32 ImageCodeType;
    UINT32 ImageDataType;
    UINT32 Unload;
    UINT32 _pad60;
} EFI_LOADED_IMAGE32;

typedef struct {
    UINT64 Revision;
    UINT32 Media;
    UINT32 Reset;
    UINT32 ReadBlocks;
    UINT32 WriteBlocks;
    UINT32 FlushBlocks;
    UINT32 _pad28;
} EFI_BLOCK_IO32;

typedef struct {
    UINT32 MaxMode;
    UINT32 Mode;
    UINT32 Info;
    UINT32 SizeOfInfo;
    UINT64 FrameBufferBase;
    UINT32 FrameBufferSize;
    UINT32 _pad28;
} EFI_GOP_MODE32;

typedef struct {
    UINT32 QueryMode;
    UINT32 SetMode;
    UINT32 Blt;
    UINT32 Mode;
} EFI_GOP32;

// Thunk operation IDs passed from 32-bit stubs to dispatch64.
enum {
    OP_UNSUPPORTED = 0,
    OP_ALLOCATE_PAGES,
    OP_FREE_PAGES,
    OP_GET_MEMORY_MAP,
    OP_ALLOCATE_POOL,
    OP_FREE_POOL,
    OP_CHECK_EVENT,
    OP_HANDLE_PROTOCOL,
    OP_LOCATE_HANDLE,
    OP_EXIT_BOOT_SERVICES,
    OP_STALL,
    OP_LOCATE_PROTOCOL,
    OP_COPY_MEM,
    OP_SET_MEM,
    OP_CONOUT_OUTPUT,
    OP_CONIN_READKEY,
    OP_BLOCKIO_RESET,
    OP_BLOCKIO_READ,
    OP_RT_GET_TIME,
    OP_RT_RESET_SYSTEM,
    OP_MAX
};

typedef struct __attribute__((packed)) {
    UINT16 limit;
    UINT64 base;
} DESC_PTR64;

typedef struct __attribute__((packed)) {
    UINT16 limit;
    UINT32 base;
} DESC_PTR32;

#define MAX_BLK_HANDLES 32
#define MAX_CFG_TABLES  32

typedef struct {
    EFI_HANDLE      handle64;
    EFI_BLOCK_IO64 *bio64;
    UINT32          handle32;
    EFI_BLOCK_IO32  bio32;
    EFI_BLOCK_IO_MEDIA media32;
    UINT32          devpath32;
} BLK_MAP_ENTRY;

// BRIDGE_STATE lives in low identity-mapped memory (< 256 MiB) so both 32-bit
// and 64-bit mode-switch code can access it directly via 32-bit addresses.
typedef struct {
    // Fixed offsets accessed directly by assembly trampoline:
    UINT64 gdt_bridge[5];   // +0x00: 0x00 null, 0x08 code32, 0x10 data32, 0x18 code64, 0x20 data64
    DESC_PTR64 gdtr_bridge; // +0x28 (10 bytes: works for both 64-bit and 32-bit lgdt!)
    UINT16 _pad32[3];       // +0x32
    DESC_PTR64 gdtr64;      // +0x38 (10 bytes)
    UINT16 _pad42[3];       // +0x42
    DESC_PTR64 idtr64;      // +0x48 (10 bytes)
    UINT16 _pad52[3];       // +0x52
    UINT64 cr3_64;          // +0x58
    UINT64 cr4_64;          // +0x60
    UINT64 rsp64;           // +0x68
    UINT64 dispatch64_fn;   // +0x70
    UINT32 entry32;         // +0x78
    UINT32 image_handle32;  // +0x7C
    UINT32 st32_addr;       // +0x80
    UINT32 esp32_init;      // +0x84
    UINT32 esp32_saved;     // +0x88
    UINT32 op_id;           // +0x8C
    UINT32 args32_ptr;      // +0x90
    UINT32 ret32;           // +0x94
    UINT16 ds64;            // +0x98
    UINT16 cs64;            // +0x9A
    UINT16 _pad9c[2];       // +0x9C
    UINT32 thunk32_addr;    // +0xA0
    UINT32 mode64_ret_addr; // +0xA4
    UINT32 mode32_ret_addr; // +0xA8
    UINT32 compat32_addr;   // +0xAC
    UINT32 mode64_cs_addr;  // +0xB0

    // C-only state below:
    EFI_HANDLE           image_handle64;
    EFI_SYSTEM_TABLE64  *st64;
    UINTN                last_map_key64;
    UINT32               num_blk;
    BLK_MAP_ENTRY        blk[MAX_BLK_HANDLES];
    UINT32               boot_dev_handle32;
    EFI_LOADED_IMAGE32   loaded_img32;
    int                  has_gop;
    EFI_GOP32            gop32;
    EFI_GOP_MODE32       gop_mode32;
    EFI_GOP_MODE_INFO    gop_info32;
    EFI_SYSTEM_TABLE32   st32;
    EFI_BOOT_SERVICES32  bs32;
    EFI_RUNTIME_SERVICES32 rt32;
    EFI_SIMPLE_TEXT_INPUT32  conin32;
    EFI_SIMPLE_TEXT_OUTPUT32 conout32;
    EFI_CONFIGURATION_TABLE32 cfg32[MAX_CFG_TABLES];
    CHAR16               vendor32[16];
    UINT32               stubs[OP_MAX];
    UINT8                stub_code[OP_MAX * 16];
    UINT8                devpath_arena[8192];
    UINT32               devpath_used;
    UINT8                mmap_scratch[32768];
} BRIDGE_STATE;

_Static_assert(offsetof(BRIDGE_STATE, gdtr_bridge)     == 0x28, "gdtr_bridge");
_Static_assert(offsetof(BRIDGE_STATE, gdtr64)          == 0x38, "gdtr64");
_Static_assert(offsetof(BRIDGE_STATE, idtr64)          == 0x48, "idtr64");
_Static_assert(offsetof(BRIDGE_STATE, cr3_64)          == 0x58, "cr3_64");
_Static_assert(offsetof(BRIDGE_STATE, cr4_64)          == 0x60, "cr4_64");
_Static_assert(offsetof(BRIDGE_STATE, rsp64)           == 0x68, "rsp64");
_Static_assert(offsetof(BRIDGE_STATE, dispatch64_fn)   == 0x70, "dispatch64_fn");
_Static_assert(offsetof(BRIDGE_STATE, entry32)         == 0x78, "entry32");
_Static_assert(offsetof(BRIDGE_STATE, image_handle32)  == 0x7C, "image_handle32");
_Static_assert(offsetof(BRIDGE_STATE, st32_addr)       == 0x80, "st32_addr");
_Static_assert(offsetof(BRIDGE_STATE, esp32_init)      == 0x84, "esp32_init");
_Static_assert(offsetof(BRIDGE_STATE, esp32_saved)     == 0x88, "esp32_saved");
_Static_assert(offsetof(BRIDGE_STATE, op_id)           == 0x8C, "op_id");
_Static_assert(offsetof(BRIDGE_STATE, args32_ptr)      == 0x90, "args32_ptr");
_Static_assert(offsetof(BRIDGE_STATE, ret32)           == 0x94, "ret32");
_Static_assert(offsetof(BRIDGE_STATE, ds64)            == 0x98, "ds64");
_Static_assert(offsetof(BRIDGE_STATE, cs64)            == 0x9A, "cs64");
_Static_assert(offsetof(BRIDGE_STATE, thunk32_addr)    == 0xA0, "thunk32_addr");
_Static_assert(offsetof(BRIDGE_STATE, mode64_ret_addr) == 0xA4, "mode64_ret_addr");
_Static_assert(offsetof(BRIDGE_STATE, mode32_ret_addr) == 0xA8, "mode32_ret_addr");
_Static_assert(offsetof(BRIDGE_STATE, compat32_addr)   == 0xAC, "compat32_addr");
_Static_assert(offsetof(BRIDGE_STATE, mode64_cs_addr)  == 0xB0, "mode64_cs_addr");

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
    const UINT8 *pa = (const UINT8 *)a;
    const UINT8 *pb = (const UINT8 *)b;
    for (size_t i = 0; i < 16; i++) {
        if (pa[i] != pb[i]) return 0;
    }
    return 1;
}

static inline void outb(UINT16 port, UINT8 v) {
    __asm__ volatile("outb %0, %1" : : "a"(v), "Nd"(port));
}

static inline UINT8 inb(UINT16 port) {
    UINT8 v;
    __asm__ volatile("inb %1, %0" : "=a"(v) : "Nd"(port));
    return v;
}

static void com1_putc(char c) {
    for (int i = 0; i < 10000; i++) {
        UINT8 lsr = inb(0x3FD);
        if (lsr == 0xFF || (lsr & 0x20)) break;
    }
    outb(0x3F8, (UINT8)c);
}

static void com1_puts(const char *s) {
    while (*s) {
        if (*s == '\n') com1_putc('\r');
        com1_putc(*s++);
    }
}

static void com1_hex32(UINT32 v) {
    static const char hex[] = "0123456789abcdef";
    for (int i = 28; i >= 0; i -= 4) com1_putc(hex[(v >> i) & 0xF]);
}

// Measure total byte length of a packed EFI_DEVICE_PATH_PROTOCOL.
static UINT32 devpath_len(const UINT8 *dp) {
    UINT32 off = 0;
    while (off < 4096) {
        UINT8 type = dp[off];
        UINT8 sub  = dp[off + 1];
        UINT16 len = (UINT16)dp[off + 2] | ((UINT16)dp[off + 3] << 8);
        if (len < 4) break;
        off += len;
        if (type == 0x7F && sub == 0xFF) break;
    }
    return off;
}

// 64-bit C dispatcher invoked from the assembly trampoline whenever 32-bit
// uefildr calls any synthetic EFI_BOOT_SERVICES, EFI_RUNTIME_SERVICES, ConOut,
// ConIn, or BlockIo method.
static UINT32 EFIAPI dispatch64(BRIDGE_STATE *S) {
    UINT32 *a = (UINT32 *)(uintptr_t)S->args32_ptr;
    EFI_BOOT_SERVICES64 *BS = S->st64->BootServices;
    EFI_RUNTIME_SERVICES64 *RT = S->st64->RuntimeServices;
    EFI_STATUS st = EFI_UNSUPPORTED;

    switch (S->op_id) {
    case OP_ALLOCATE_PAGES: {
        // (Type, MemoryType, Pages, EFI_PHYSICAL_ADDRESS *Memory)
        UINT32 alloc_type = a[0];
        UINT32 mem_type   = a[1];
        UINTN  pages      = (UINTN)a[2];
        UINT64 *mem_ptr   = (UINT64 *)(uintptr_t)a[3];
        EFI_PHYSICAL_ADDRESS addr = mem_ptr ? *mem_ptr : 0;
        if (alloc_type == 0) {
            // AllocateAnyPages: clamp below 1 GiB so 32-bit uefildr can address it.
            alloc_type = 1; // AllocateMaxAddress
            addr = 0x3FFFFFFFULL;
        }
        st = BS->AllocatePages(alloc_type, mem_type, pages, &addr);
        if (st == EFI_SUCCESS && mem_ptr) {
            *mem_ptr = addr;
        }
        return status64_to_32(st);
    }
    case OP_FREE_PAGES: {
        // (EFI_PHYSICAL_ADDRESS Memory [lo, hi], UINTN Pages)
        UINT64 addr = (UINT64)a[0] | ((UINT64)a[1] << 32);
        UINTN pages = (UINTN)a[2];
        st = BS->FreePages(addr, pages);
        return status64_to_32(st);
    }
    case OP_ALLOCATE_POOL: {
        // (PoolType, Size, VOID **Buffer32)
        UINT32 pool_type = a[0];
        UINTN  size      = (UINTN)a[1];
        UINT32 *out_ptr  = (UINT32 *)(uintptr_t)a[2];
        UINTN pages = (size + 4095) / 4096;
        if (pages == 0) pages = 1;
        EFI_PHYSICAL_ADDRESS addr = 0x3FFFFFFFULL;
        st = BS->AllocatePages(1 /* AllocateMaxAddress */, pool_type, pages, &addr);
        if (st == EFI_SUCCESS && out_ptr) {
            *out_ptr = (UINT32)addr;
        }
        return status64_to_32(st);
    }
    case OP_FREE_POOL:
        return 0; // EFI_SUCCESS (page-backed low allocations are reclaimed on boot)

    case OP_GET_MEMORY_MAP: {
        // (UINT32 *MapSize, EFI_MEMORY_DESCRIPTOR *Map, UINT32 *MapKey, UINT32 *DescSize, UINT32 *DescVer)
        UINT32 *sz32   = (UINT32 *)(uintptr_t)a[0];
        UINT8  *buf32  = (UINT8 *)(uintptr_t)a[1];
        UINT32 *key32  = (UINT32 *)(uintptr_t)a[2];
        UINT32 *dsz32  = (UINT32 *)(uintptr_t)a[3];
        UINT32 *dver32 = (UINT32 *)(uintptr_t)a[4];

        UINTN map_sz64 = sizeof(S->mmap_scratch);
        UINTN key64 = 0, dsz64 = 0;
        UINT32 dver64 = 0;
        st = BS->GetMemoryMap(&map_sz64, (EFI_MEMORY_DESCRIPTOR *)S->mmap_scratch, &key64, &dsz64, &dver64);
        if (st != EFI_SUCCESS) {
            return status64_to_32(st);
        }
        S->last_map_key64 = key64;

        // Filter out descriptors starting >= 4 GiB and clamp any crossing 4 GiB.
        UINT32 out_count = 0;
        UINT32 in_count = (dsz64 > 0) ? (UINT32)(map_sz64 / dsz64) : 0;
        for (UINT32 i = 0; i < in_count; i++) {
            EFI_MEMORY_DESCRIPTOR *d = (EFI_MEMORY_DESCRIPTOR *)(S->mmap_scratch + i * dsz64);
            if (d->PhysicalStart >= 0x100000000ULL) continue;
            out_count++;
        }
        UINT32 needed = out_count * (UINT32)dsz64;
        if (dsz32) *dsz32 = (UINT32)dsz64;
        if (dver32) *dver32 = dver64;
        if (key32) *key32 = (UINT32)key64;
        if (!sz32 || *sz32 < needed || !buf32) {
            if (sz32) *sz32 = needed;
            return status64_to_32(EFI_BUFFER_TOO_SMALL);
        }
        UINT32 dst_idx = 0;
        for (UINT32 i = 0; i < in_count; i++) {
            EFI_MEMORY_DESCRIPTOR *d = (EFI_MEMORY_DESCRIPTOR *)(S->mmap_scratch + i * dsz64);
            if (d->PhysicalStart >= 0x100000000ULL) continue;
            UINT8 *dst = buf32 + dst_idx * dsz64;
            cpymem(dst, d, dsz64);
            EFI_MEMORY_DESCRIPTOR *od = (EFI_MEMORY_DESCRIPTOR *)dst;
            UINT64 max_pages = (0x100000000ULL - od->PhysicalStart) >> 12;
            if (od->NumberOfPages > max_pages) od->NumberOfPages = max_pages;
            dst_idx++;
        }
        *sz32 = needed;
        return 0;
    }
    case OP_EXIT_BOOT_SERVICES: {
        // (Handle32, MapKey32)
        st = BS->ExitBootServices(S->image_handle64, S->last_map_key64);
        if (st != EFI_SUCCESS) {
            // Refresh memory map key once if firmware updated the map.
            UINTN map_sz64 = sizeof(S->mmap_scratch);
            UINTN key64 = 0, dsz64 = 0;
            UINT32 dver64 = 0;
            if (BS->GetMemoryMap(&map_sz64, (EFI_MEMORY_DESCRIPTOR *)S->mmap_scratch, &key64, &dsz64, &dver64) == EFI_SUCCESS) {
                S->last_map_key64 = key64;
                st = BS->ExitBootServices(S->image_handle64, key64);
            }
        }
        return status64_to_32(st);
    }
    case OP_LOCATE_HANDLE: {
        // (SearchType, Protocol*, SearchKey, UINT32 *BufferSize, UINT32 *Buffer)
        UINT32 search_type = a[0];
        const EFI_GUID *proto = (const EFI_GUID *)(uintptr_t)a[1];
        UINT32 *bsz = (UINT32 *)(uintptr_t)a[3];
        UINT32 *buf = (UINT32 *)(uintptr_t)a[4];
        if (search_type == 2 /* ByProtocol */ && proto && (guid_eq(proto, &GUID_BLOCK_IO) || guid_eq(proto, &GUID_DEVICE_PATH))) {
            UINT32 need = S->num_blk * 4;
            if (!bsz || *bsz < need || !buf) {
                if (bsz) *bsz = need;
                return status64_to_32(EFI_BUFFER_TOO_SMALL);
            }
            for (UINT32 i = 0; i < S->num_blk; i++) {
                buf[i] = S->blk[i].handle32;
            }
            *bsz = need;
            return 0;
        }
        return status64_to_32(EFI_NOT_FOUND);
    }
    case OP_HANDLE_PROTOCOL: {
        // (Handle32, Protocol*, UINT32 *Interface)
        UINT32 h = a[0];
        const EFI_GUID *proto = (const EFI_GUID *)(uintptr_t)a[1];
        UINT32 *out = (UINT32 *)(uintptr_t)a[2];
        if (!proto || !out) return status64_to_32(EFI_INVALID_PARAMETER);

        if (h == S->image_handle32 && guid_eq(proto, &GUID_LOADED_IMAGE)) {
            *out = (UINT32)(uintptr_t)&S->loaded_img32;
            return 0;
        }
        for (UINT32 i = 0; i < S->num_blk; i++) {
            if (S->blk[i].handle32 == h) {
                if (guid_eq(proto, &GUID_BLOCK_IO)) {
                    *out = (UINT32)(uintptr_t)&S->blk[i].bio32;
                    return 0;
                }
                if (guid_eq(proto, &GUID_DEVICE_PATH) && S->blk[i].devpath32) {
                    *out = S->blk[i].devpath32;
                    return 0;
                }
                return status64_to_32(EFI_UNSUPPORTED);
            }
        }
        return status64_to_32(EFI_UNSUPPORTED);
    }
    case OP_LOCATE_PROTOCOL: {
        // (Protocol*, Registration, UINT32 *Interface)
        const EFI_GUID *proto = (const EFI_GUID *)(uintptr_t)a[0];
        UINT32 *out = (UINT32 *)(uintptr_t)a[2];
        if (proto && out && guid_eq(proto, &GUID_GOP) && S->has_gop) {
            *out = (UINT32)(uintptr_t)&S->gop32;
            return 0;
        }
        return status64_to_32(EFI_NOT_FOUND);
    }
    case OP_BLOCKIO_RESET:
        return 0;
    case OP_BLOCKIO_READ: {
        // (This32, MediaId, LbaLo, LbaHi, BufferSize, Buffer32)
        UINT32 this32 = a[0];
        UINT32 media_id = a[1];
        UINT64 lba = (UINT64)a[2] | ((UINT64)a[3] << 32);
        UINTN  bsz = (UINTN)a[4];
        void  *buf = (void *)(uintptr_t)a[5];
        for (UINT32 i = 0; i < S->num_blk; i++) {
            if ((UINT32)(uintptr_t)&S->blk[i].bio32 == this32) {
                st = S->blk[i].bio64->ReadBlocks(S->blk[i].bio64, media_id, lba, bsz, buf);
                return status64_to_32(st);
            }
        }
        return status64_to_32(EFI_INVALID_PARAMETER);
    }
    case OP_STALL:
        st = BS->Stall((UINTN)a[0]);
        return status64_to_32(st);
    case OP_CHECK_EVENT:
    case OP_CONIN_READKEY:
        return status64_to_32(EFI_NOT_READY);
    case OP_CONOUT_OUTPUT: {
        const CHAR16 *ws = (const CHAR16 *)(uintptr_t)a[1];
        if (ws) {
            for (UINT32 i = 0; ws[i] != 0 && i < 256; i++) {
                char ch = (ws[i] < 0x80) ? (char)ws[i] : '?';
                if (ch == '\n') com1_putc('\r');
                com1_putc(ch);
            }
            com1_putc('\r');
            com1_putc('\n');
        }
        return 0;
    }
    case OP_COPY_MEM:
        cpymem((void *)(uintptr_t)a[0], (const void *)(uintptr_t)a[1], a[2]);
        return 0;
    case OP_SET_MEM: {
        UINT8 *p = (UINT8 *)(uintptr_t)a[0];
        UINT32 n = a[1];
        UINT8  v = (UINT8)a[2];
        for (UINT32 i = 0; i < n; i++) p[i] = v;
        return 0;
    }
    case OP_RT_GET_TIME:
        st = RT->GetTime((void *)(uintptr_t)a[0], (void *)(uintptr_t)a[1]);
        return status64_to_32(st);
    case OP_RT_RESET_SYSTEM:
        RT->ResetSystem(a[0], (EFI_STATUS)a[1], (UINTN)a[2], (void *)(uintptr_t)a[3]);
        return 0;
    default:
        return status64_to_32(EFI_UNSUPPORTED);
    }
}

// Low-memory assembly trampoline block copied verbatim into low identity-mapped
// RAM (< 256 MiB). All offsets inside BRIDGE_STATE are hardcoded to match the
// struct header above.
extern UINT8 tramp_start[];
extern UINT8 tramp_end[];
extern UINT8 tramp_enter32[];
extern UINT8 tramp_compat32[];
extern UINT8 tramp_thunk32[];
extern UINT8 tramp_back64[];
extern UINT8 tramp_back64_cs[];
extern UINT8 tramp_back32[];

__asm__(
".text\n"
".align 16\n"
"tramp_start:\n"

// void enter32(BRIDGE_STATE *S) -- RCX = S (lives < 256 MiB)
"tramp_enter32:\n"
".code64\n"
"    cli\n"
"    pushq %rbx\n"
"    pushq %rbp\n"
"    pushq %rdi\n"
"    pushq %rsi\n"
"    pushq %r12\n"
"    pushq %r13\n"
"    pushq %r14\n"
"    pushq %r15\n"
"    sgdt 0x38(%rcx)\n"
"    sidt 0x48(%rcx)\n"
"    movq %cr3, %rax\n"
"    movq %rax, 0x58(%rcx)\n"
"    movq %cr4, %rax\n"
"    movq %rax, 0x60(%rcx)\n"
"    movq %rsp, 0x68(%rcx)\n"
"    movw %ds, %ax\n"
"    movw %ax, 0x98(%rcx)\n"
"    movw %cs, %ax\n"
"    movw %ax, 0x9A(%rcx)\n"
"    movq %rcx, %rbx\n"          // RBX = S (low 32-bit addr)
"    lgdt 0x28(%rbx)\n"          // Load bridge GDT (0x08=code32, 0x10=data32, 0x18=code64)
"    movl 0xAC(%rbx), %eax\n"    // compat32_addr in low memory
"    pushq $0x08\n"
"    pushq %rax\n"
"    lretq\n"

"tramp_compat32:\n"
".code32\n"
"    movw $0x10, %ax\n"
"    movw %ax, %ds\n"
"    movw %ax, %es\n"
"    movw %ax, %fs\n"
"    movw %ax, %gs\n"
"    movw %ax, %ss\n"
// Disable CR0.PG, IA32_EFER.LME, and CR4.PAE to enter pure 32-bit protected mode.
"    movl %cr0, %eax\n"
"    andl $0x7FFFFFFF, %eax\n"
"    movl %eax, %cr0\n"
"    movl $0xC0000080, %ecx\n"
"    rdmsr\n"
"    andl $0xFFFFFEFF, %eax\n"
"    wrmsr\n"
"    movl %cr4, %eax\n"
"    andl $0xFFFFFFDF, %eax\n"
"    movl %eax, %cr4\n"
// Set up 32-bit stack and call BOOTIA32.EFI EfiEntry(ImageHandle32, &ST32).
"    movl 0x84(%ebx), %esp\n"
"    pushl 0x80(%ebx)\n"         // SystemTable32
"    pushl 0x7C(%ebx)\n"         // ImageHandle32
"    movl 0x78(%ebx), %eax\n"    // entry32
"    call *%eax\n"
"1:  hlt\n"
"    jmp 1b\n"

// Thunk called by 32-bit UEFI stubs:
// Stack on entry: [esp+0]=S_ptr, [esp+4]=op_id, [esp+8]=retaddr, [esp+12]=arg0...
"tramp_thunk32:\n"
".code32\n"
"    pushl %ebx\n"
"    pushl %ebp\n"
"    pushl %esi\n"
"    pushl %edi\n"
// Stack now: [esp+0..12]=edi,esi,ebp,ebx; [esp+16]=S_ptr; [esp+20]=op_id; [esp+24]=retaddr; [esp+28]=arg0
"    movl 16(%esp), %ebx\n"
"    movl 20(%esp), %eax\n"
"    movl %eax, 0x8C(%ebx)\n"    // S->op_id
"    leal 28(%esp), %eax\n"
"    movl %eax, 0x90(%ebx)\n"    // S->args32_ptr
"    movl %esp, 0x88(%ebx)\n"    // S->esp32_saved
// Switch 32-bit protected mode -> 64-bit long mode using saved UEFI paging.
"    lgdt 0x28(%ebx)\n"
"    movl 0x60(%ebx), %eax\n"    // S->cr4_64 (PAE enabled)
"    movl %eax, %cr4\n"
"    movl 0x58(%ebx), %eax\n"    // S->cr3_64 (low 32 bits)
"    movl %eax, %cr3\n"
"    movl $0xC0000080, %ecx\n"
"    rdmsr\n"
"    orl  $0x00000100, %eax\n"    // IA32_EFER.LME
"    wrmsr\n"
"    movl %cr0, %eax\n"
"    orl  $0x80000000, %eax\n"    // CR0.PG
"    movl %eax, %cr0\n"
"    pushl $0x18\n"
"    pushl 0xA4(%ebx)\n"         // mode64_ret_addr
"    lret\n"

"tramp_back64:\n"
".code64\n"
"    movw $0x20, %ax\n"
"    movw %ax, %ds\n"
"    movw %ax, %es\n"
"    movw %ax, %ss\n"
"    lgdt 0x38(%rbx)\n"          // Restore 64-bit UEFI GDT
"    lidt 0x48(%rbx)\n"          // Restore 64-bit UEFI IDT
"    movq 0x68(%rbx), %rsp\n"
"    movzwq 0x9A(%rbx), %rax\n"  // Reload 64-bit UEFI CS via lretq
"    pushq %rax\n"
"    movl 0xB0(%rbx), %eax\n"    // mode64_cs_addr
"    pushq %rax\n"
"    lretq\n"
"tramp_back64_cs:\n"
"    movw 0x98(%rbx), %ax\n"
"    movw %ax, %ds\n"
"    movw %ax, %es\n"
"    movw %ax, %ss\n"
"    andq $-16, %rsp\n"
"    subq $40, %rsp\n"           // MS x64 shadow space + 16-byte align
"    movq %rbx, %rcx\n"
"    movq 0x70(%rbx), %rax\n"    // dispatch64_fn
"    call *%rax\n"
"    movl %eax, 0x94(%rbx)\n"    // S->ret32
// Switch 64-bit long mode -> 32-bit protected mode and return to caller.
"    cli\n"
"    lgdt 0x28(%rbx)\n"
"    movl 0xA8(%rbx), %eax\n"    // mode32_ret_addr
"    pushq $0x08\n"
"    pushq %rax\n"
"    lretq\n"

"tramp_back32:\n"
".code32\n"
"    movw $0x10, %ax\n"
"    movw %ax, %ds\n"
"    movw %ax, %es\n"
"    movw %ax, %fs\n"
"    movw %ax, %gs\n"
"    movw %ax, %ss\n"
"    movl %cr0, %eax\n"
"    andl $0x7FFFFFFF, %eax\n"
"    movl %eax, %cr0\n"
"    movl $0xC0000080, %ecx\n"
"    rdmsr\n"
"    andl $0xFFFFFEFF, %eax\n"
"    wrmsr\n"
"    movl %cr4, %eax\n"
"    andl $0xFFFFFFDF, %eax\n"
"    movl %eax, %cr4\n"
"    movl 0x88(%ebx), %esp\n"    // Restore 32-bit ESP
"    movl 0x94(%ebx), %eax\n"    // Return EAX = S->ret32
"    popl %edi\n"
"    popl %esi\n"
"    popl %ebp\n"
"    popl %ebx\n"
"    addl $8, %esp\n"            // Pop S_ptr + op_id pushed by stub
"    ret\n"
"tramp_end:\n"
".code64\n"
);

// Emit a 16-byte 32-bit stub that pushes op_id, pushes S_ptr, and jumps to tramp_thunk32.
static UINT32 make_stub(BRIDGE_STATE *S, UINT32 op_id) {
    UINT8 *p = &S->stub_code[op_id * 16];
    UINT32 stub_addr = (UINT32)(uintptr_t)p;
    UINT32 s_addr = (UINT32)(uintptr_t)S;
    // 68 <imm32 op_id>   ; push op_id
    p[0] = 0x68;
    p[1] = (UINT8)(op_id & 0xFF);
    p[2] = (UINT8)((op_id >> 8) & 0xFF);
    p[3] = (UINT8)((op_id >> 16) & 0xFF);
    p[4] = (UINT8)((op_id >> 24) & 0xFF);
    // 68 <imm32 S>       ; push S
    p[5] = 0x68;
    p[6] = (UINT8)(s_addr & 0xFF);
    p[7] = (UINT8)((s_addr >> 8) & 0xFF);
    p[8] = (UINT8)((s_addr >> 16) & 0xFF);
    p[9] = (UINT8)((s_addr >> 24) & 0xFF);
    // E9 <rel32>         ; jmp thunk32_addr
    UINT32 rel = S->thunk32_addr - (stub_addr + 15);
    p[10] = 0xE9;
    p[11] = (UINT8)(rel & 0xFF);
    p[12] = (UINT8)((rel >> 8) & 0xFF);
    p[13] = (UINT8)((rel >> 16) & 0xFF);
    p[14] = (UINT8)((rel >> 24) & 0xFF);
    p[15] = 0x90;
    return stub_addr;
}

// Load a PE32 (i386) image from fileBuf into low 32-bit memory and apply base relocations.
static int load_pe32(EFI_BOOT_SERVICES64 *BS, const UINT8 *fileBuf, UINTN fileLen,
                     UINT32 *outBase, UINT32 *outSize, UINT32 *outEntry) {
    if (fileLen < 0x200 || fileBuf[0] != 'M' || fileBuf[1] != 'Z') return -1;
    UINT32 peOff = *(const UINT32 *)(fileBuf + 0x3C);
    if (peOff + 0xF8 > fileLen) return -2;
    if (fileBuf[peOff] != 'P' || fileBuf[peOff + 1] != 'E') return -3;

    UINT16 numSec  = *(const UINT16 *)(fileBuf + peOff + 6);
    UINT16 optSize = *(const UINT16 *)(fileBuf + peOff + 20);
    const UINT8 *opt = fileBuf + peOff + 24;
    if (*(const UINT16 *)opt != 0x010B) return -4; // Must be PE32 (i386)

    UINT32 entryRva   = *(const UINT32 *)(opt + 16);
    UINT32 prefBase   = *(const UINT32 *)(opt + 28);
    UINT32 sizeOfImg  = *(const UINT32 *)(opt + 56);
    UINT32 sizeOfHdrs = *(const UINT32 *)(opt + 60);
    UINT32 numRva     = *(const UINT32 *)(opt + 92);
    UINT32 relocRva   = (numRva > 5) ? *(const UINT32 *)(opt + 96 + 5 * 8) : 0;
    UINT32 relocSize  = (numRva > 5) ? *(const UINT32 *)(opt + 96 + 5 * 8 + 4) : 0;

    UINTN pages = (sizeOfImg + 4095) / 4096;
    EFI_PHYSICAL_ADDRESS imgBase = prefBase;
    EFI_STATUS st = BS->AllocatePages(2 /* AllocateAddress */, 2 /* EfiLoaderData */, pages, &imgBase);
    if (st != EFI_SUCCESS) {
        imgBase = 0x1FFFFFFFULL;
        st = BS->AllocatePages(1 /* AllocateMaxAddress */, 2 /* EfiLoaderData */, pages, &imgBase);
        if (st != EFI_SUCCESS) return -5;
    }

    UINT8 *dst = (UINT8 *)(uintptr_t)imgBase;
    zmem(dst, pages * 4096);
    cpymem(dst, fileBuf, sizeOfHdrs);

    const UINT8 *sec = opt + optSize;
    for (UINT16 i = 0; i < numSec; i++, sec += 40) {
        UINT32 vaddr = *(const UINT32 *)(sec + 12);
        UINT32 rawSz = *(const UINT32 *)(sec + 16);
        UINT32 rawPtr = *(const UINT32 *)(sec + 20);
        if (rawSz > 0 && rawPtr + rawSz <= fileLen && vaddr + rawSz <= sizeOfImg) {
            cpymem(dst + vaddr, fileBuf + rawPtr, rawSz);
        }
    }

    // Apply PE32 IMAGE_REL_BASED_HIGHLOW (type 3) relocations if moved from prefBase.
    UINT32 delta = (UINT32)imgBase - prefBase;
    if (delta != 0 && relocRva != 0 && relocSize != 0) {
        UINT32 off = 0;
        while (off + 8 <= relocSize) {
            const UINT8 *blk = dst + relocRva + off;
            UINT32 pageRva = *(const UINT32 *)(blk + 0);
            UINT32 blkSz   = *(const UINT32 *)(blk + 4);
            if (blkSz < 8) break;
            UINT32 count = (blkSz - 8) / 2;
            const UINT16 *ents = (const UINT16 *)(blk + 8);
            for (UINT32 i = 0; i < count; i++) {
                UINT16 type = ents[i] >> 12;
                UINT16 roff = ents[i] & 0x0FFF;
                if (type == 3 /* HIGHLOW */) {
                    UINT32 *patch = (UINT32 *)(dst + pageRva + roff);
                    *patch += delta;
                }
            }
            off += blkSz;
        }
    }

    *outBase  = (UINT32)imgBase;
    *outSize  = sizeOfImg;
    *outEntry = (UINT32)imgBase + entryRva;
    return 0;
}

EFI_STATUS EFIAPI efi_main(EFI_HANDLE ImageHandle, EFI_SYSTEM_TABLE64 *SystemTable) {
    EFI_BOOT_SERVICES64 *BS = SystemTable->BootServices;
    BS->SetWatchdogTimer(0, 0, 0, NULL);
    com1_puts("uefi64to32: starting 64->32 UEFI chainloader\n");

    EFI_LOADED_IMAGE64 *li64 = NULL;
    if (BS->HandleProtocol(ImageHandle, &GUID_LOADED_IMAGE, (void **)&li64) != EFI_SUCCESS || !li64) {
        com1_puts("uefi64to32: failed to get LoadedImage\n");
        return EFI_NOT_FOUND;
    }

    // Open boot volume and read \EFI\BOOT\BOOTIA32.EFI.
    EFI_SIMPLE_FS64 *sfs = NULL;
    if (BS->HandleProtocol(li64->DeviceHandle, &GUID_SIMPLE_FS, (void **)&sfs) != EFI_SUCCESS || !sfs) {
        com1_puts("uefi64to32: failed to get SimpleFileSystem\n");
        return EFI_NOT_FOUND;
    }
    EFI_FILE64 *root = NULL;
    if (sfs->OpenVolume(sfs, &root) != EFI_SUCCESS || !root) {
        com1_puts("uefi64to32: OpenVolume failed\n");
        return EFI_NOT_FOUND;
    }
    static const CHAR16 bootPath[] = L"\\EFI\\BOOT\\BOOTIA32.EFI";
    EFI_FILE64 *f = NULL;
    if (root->Open(root, &f, bootPath, 1 /* Read */, 0) != EFI_SUCCESS || !f) {
        com1_puts("uefi64to32: failed to open \\EFI\\BOOT\\BOOTIA32.EFI\n");
        return EFI_NOT_FOUND;
    }

    UINTN fileMax = 2 * 1024 * 1024;
    void *fileBuf = NULL;
    if (BS->AllocatePool(2 /* EfiLoaderData */, fileMax, &fileBuf) != EFI_SUCCESS || !fileBuf) {
        com1_puts("uefi64to32: AllocatePool failed\n");
        return EFI_OUT_OF_RESOURCES;
    }
    UINTN fileLen = fileMax;
    if (f->Read(f, &fileLen, fileBuf) != EFI_SUCCESS || fileLen == 0) {
        com1_puts("uefi64to32: Read BOOTIA32.EFI failed\n");
        return EFI_NOT_FOUND;
    }
    f->Close(f);
    root->Close(root);

    UINT32 ia32Base = 0, ia32Size = 0, ia32Entry = 0;
    int lrc = load_pe32(BS, (const UINT8 *)fileBuf, fileLen, &ia32Base, &ia32Size, &ia32Entry);
    BS->FreePool(fileBuf);
    if (lrc != 0) {
        com1_puts("uefi64to32: load_pe32 failed\n");
        return EFI_INVALID_PARAMETER;
    }
    com1_puts("uefi64to32: loaded BOOTIA32.EFI base=0x");
    com1_hex32(ia32Base);
    com1_puts(" entry=0x");
    com1_hex32(ia32Entry);
    com1_puts("\n");

    // Allocate low-RAM (< 256 MiB) area for BRIDGE_STATE + trampoline + 64 KiB 32-bit stack.
    UINTN totalBytes = sizeof(BRIDGE_STATE) + 4096 + 65536;
    UINTN totalPages = (totalBytes + 4095) / 4096;
    EFI_PHYSICAL_ADDRESS lowAddr = 0x0FFFFFFFULL;
    if (BS->AllocatePages(1 /* AllocateMaxAddress */, 2 /* EfiLoaderData */, totalPages, &lowAddr) != EFI_SUCCESS) {
        com1_puts("uefi64to32: low AllocatePages failed\n");
        return EFI_OUT_OF_RESOURCES;
    }
    zmem((void *)(uintptr_t)lowAddr, totalPages * 4096);

    BRIDGE_STATE *S = (BRIDGE_STATE *)(uintptr_t)lowAddr;
    UINT8 *trampDst = (UINT8 *)(uintptr_t)((lowAddr + sizeof(BRIDGE_STATE) + 63) & ~63ULL);
    UINTN trampLen = (UINTN)(tramp_end - tramp_start);
    cpymem(trampDst, tramp_start, trampLen);

    UINT32 trampBase = (UINT32)(uintptr_t)trampDst;
    S->compat32_addr   = trampBase + (UINT32)(tramp_compat32  - tramp_start);
    S->thunk32_addr    = trampBase + (UINT32)(tramp_thunk32   - tramp_start);
    S->mode64_ret_addr = trampBase + (UINT32)(tramp_back64    - tramp_start);
    S->mode64_cs_addr  = trampBase + (UINT32)(tramp_back64_cs - tramp_start);
    S->mode32_ret_addr = trampBase + (UINT32)(tramp_back32    - tramp_start);
    S->dispatch64_fn   = (UINT64)(uintptr_t)&dispatch64;

    // Populate the bridge GDT (0x08=code32, 0x10=data32, 0x18=code64, 0x20=data64).
    S->gdt_bridge[0] = 0x0000000000000000ULL;
    S->gdt_bridge[1] = 0x00CF9A000000FFFFULL; // 0x08: 32-bit flat code
    S->gdt_bridge[2] = 0x00CF92000000FFFFULL; // 0x10: 32-bit flat data
    S->gdt_bridge[3] = 0x00AF9A000000FFFFULL; // 0x18: 64-bit code
    S->gdt_bridge[4] = 0x00CF92000000FFFFULL; // 0x20: 64-bit data
    S->gdtr_bridge.limit = sizeof(S->gdt_bridge) - 1;
    S->gdtr_bridge.base  = (UINT32)(uintptr_t)&S->gdt_bridge[0];

    S->image_handle64 = ImageHandle;
    S->st64           = SystemTable;
    S->entry32        = ia32Entry;
    S->image_handle32 = 0x2000;
    S->st32_addr      = (UINT32)(uintptr_t)&S->st32;
    S->esp32_init     = (UINT32)(lowAddr + totalPages * 4096 - 16);

    for (UINT32 op = 0; op < OP_MAX; op++) {
        S->stubs[op] = make_stub(S, op);
    }

    // Enumerate all 64-bit BlockIO handles and create matching 32-bit proxies.
    EFI_HANDLE handles64[MAX_BLK_HANDLES];
    UINTN hBufSz = sizeof(handles64);
    if (BS->LocateHandle(2 /* ByProtocol */, &GUID_BLOCK_IO, NULL, &hBufSz, handles64) == EFI_SUCCESS) {
        UINTN cnt = hBufSz / sizeof(EFI_HANDLE);
        if (cnt > MAX_BLK_HANDLES) cnt = MAX_BLK_HANDLES;
        for (UINTN i = 0; i < cnt; i++) {
            EFI_BLOCK_IO64 *bio64 = NULL;
            if (BS->HandleProtocol(handles64[i], &GUID_BLOCK_IO, (void **)&bio64) != EFI_SUCCESS || !bio64 || !bio64->Media) {
                continue;
            }
            BLK_MAP_ENTRY *e = &S->blk[S->num_blk];
            e->handle64 = handles64[i];
            e->bio64    = bio64;
            e->handle32 = 0x1000 + S->num_blk;
            e->media32  = *bio64->Media;
            e->bio32.Revision    = bio64->Revision;
            e->bio32.Media       = (UINT32)(uintptr_t)&e->media32;
            e->bio32.Reset       = S->stubs[OP_BLOCKIO_RESET];
            e->bio32.ReadBlocks  = S->stubs[OP_BLOCKIO_READ];
            e->bio32.WriteBlocks = S->stubs[OP_UNSUPPORTED];
            e->bio32.FlushBlocks = S->stubs[OP_UNSUPPORTED];

            void *dp64 = NULL;
            if (BS->HandleProtocol(handles64[i], &GUID_DEVICE_PATH, &dp64) == EFI_SUCCESS && dp64) {
                UINT32 len = devpath_len((const UINT8 *)dp64);
                if (len > 0 && S->devpath_used + len <= sizeof(S->devpath_arena)) {
                    UINT8 *dpDst = &S->devpath_arena[S->devpath_used];
                    cpymem(dpDst, dp64, len);
                    e->devpath32 = (UINT32)(uintptr_t)dpDst;
                    S->devpath_used = (S->devpath_used + len + 7) & ~7U;
                }
            }
            if (handles64[i] == li64->DeviceHandle) {
                S->boot_dev_handle32 = e->handle32;
            }
            S->num_blk++;
        }
    }

    // Build 32-bit LoadedImage protocol for BOOTIA32.EFI.
    S->loaded_img32.Revision        = 0x1000;
    S->loaded_img32.SystemTable     = S->st32_addr;
    S->loaded_img32.DeviceHandle    = S->boot_dev_handle32;
    S->loaded_img32.ImageBase       = ia32Base;
    S->loaded_img32.ImageSize       = ia32Size;
    S->loaded_img32.ImageCodeType   = 1; // EfiLoaderCode
    S->loaded_img32.ImageDataType   = 2; // EfiLoaderData

    // Mirror GOP protocol if available and below 4 GiB.
    EFI_GOP64 *gop64 = NULL;
    if (BS->LocateProtocol(&GUID_GOP, NULL, (void **)&gop64) == EFI_SUCCESS &&
        gop64 && gop64->Mode && gop64->Mode->Info &&
        gop64->Mode->FrameBufferBase != 0 &&
        gop64->Mode->FrameBufferBase < 0x100000000ULL) {
        S->has_gop = 1;
        S->gop_info32 = *gop64->Mode->Info;
        S->gop_mode32.MaxMode         = gop64->Mode->MaxMode;
        S->gop_mode32.Mode            = gop64->Mode->Mode;
        S->gop_mode32.Info            = (UINT32)(uintptr_t)&S->gop_info32;
        S->gop_mode32.SizeOfInfo      = (UINT32)gop64->Mode->SizeOfInfo;
        S->gop_mode32.FrameBufferBase = gop64->Mode->FrameBufferBase;
        S->gop_mode32.FrameBufferSize = (UINT32)gop64->Mode->FrameBufferSize;
        S->gop32.QueryMode = S->stubs[OP_UNSUPPORTED];
        S->gop32.SetMode   = S->stubs[OP_UNSUPPORTED];
        S->gop32.Blt       = S->stubs[OP_UNSUPPORTED];
        S->gop32.Mode      = (UINT32)(uintptr_t)&S->gop_mode32;
    }

    // Fill all BS32 and RT32 slots with OP_UNSUPPORTED, then bind implemented ops.
    UINT32 *bs_slots = &S->bs32.RaiseTPL;
    size_t bs_count = (sizeof(EFI_BOOT_SERVICES32) - sizeof(EFI_TABLE_HEADER)) / sizeof(UINT32);
    for (size_t i = 0; i < bs_count; i++) bs_slots[i] = S->stubs[OP_UNSUPPORTED];
    S->bs32.Hdr.Signature  = 0x56524553544F4F42ULL; // "BOOTSERV"
    S->bs32.Hdr.Revision   = 0x00020046;
    S->bs32.Hdr.HeaderSize = sizeof(EFI_BOOT_SERVICES32);
    S->bs32.AllocatePages    = S->stubs[OP_ALLOCATE_PAGES];
    S->bs32.FreePages        = S->stubs[OP_FREE_PAGES];
    S->bs32.GetMemoryMap     = S->stubs[OP_GET_MEMORY_MAP];
    S->bs32.AllocatePool     = S->stubs[OP_ALLOCATE_POOL];
    S->bs32.FreePool         = S->stubs[OP_FREE_POOL];
    S->bs32.CheckEvent       = S->stubs[OP_CHECK_EVENT];
    S->bs32.HandleProtocol   = S->stubs[OP_HANDLE_PROTOCOL];
    S->bs32.LocateHandle     = S->stubs[OP_LOCATE_HANDLE];
    S->bs32.ExitBootServices = S->stubs[OP_EXIT_BOOT_SERVICES];
    S->bs32.Stall            = S->stubs[OP_STALL];
    S->bs32.LocateProtocol   = S->stubs[OP_LOCATE_PROTOCOL];
    S->bs32.CopyMem          = S->stubs[OP_COPY_MEM];
    S->bs32.SetMem           = S->stubs[OP_SET_MEM];

    UINT32 *rt_slots = &S->rt32.GetTime;
    size_t rt_count = (sizeof(EFI_RUNTIME_SERVICES32) - sizeof(EFI_TABLE_HEADER)) / sizeof(UINT32);
    for (size_t i = 0; i < rt_count; i++) rt_slots[i] = S->stubs[OP_UNSUPPORTED];
    S->rt32.Hdr.Signature  = 0x56524553544E5552ULL; // "RUNTSERV"
    S->rt32.Hdr.Revision   = 0x00020046;
    S->rt32.Hdr.HeaderSize = sizeof(EFI_RUNTIME_SERVICES32);
    S->rt32.GetTime     = S->stubs[OP_RT_GET_TIME];
    S->rt32.ResetSystem = S->stubs[OP_RT_RESET_SYSTEM];

    S->conin32.Reset         = S->stubs[OP_UNSUPPORTED];
    S->conin32.ReadKeyStroke = S->stubs[OP_CONIN_READKEY];
    S->conin32.WaitForKey    = 0;

    UINT32 *co_slots = &S->conout32.Reset;
    for (size_t i = 0; i < 9; i++) co_slots[i] = S->stubs[OP_UNSUPPORTED];
    S->conout32.OutputString = S->stubs[OP_CONOUT_OUTPUT];

    // Copy 64-bit ConfigurationTable entries whose VendorTable fits in 32 bits (ACPI RSDP, SMBIOS).
    UINT32 cfgCount = 0;
    for (UINTN i = 0; i < SystemTable->NumberOfTableEntries && cfgCount < MAX_CFG_TABLES; i++) {
        UINT64 vt = (UINT64)(uintptr_t)SystemTable->ConfigurationTable[i].VendorTable;
        if (vt != 0 && vt < 0x100000000ULL) {
            S->cfg32[cfgCount].VendorGuid  = SystemTable->ConfigurationTable[i].VendorGuid;
            S->cfg32[cfgCount].VendorTable = (UINT32)vt;
            cfgCount++;
        }
    }

    static const CHAR16 vend[] = L"OStopia32";
    cpymem(S->vendor32, vend, sizeof(vend));
    S->st32.Hdr.Signature        = 0x5453595320494249ULL; // "IBI SYST"
    S->st32.Hdr.Revision         = 0x00020046;
    S->st32.Hdr.HeaderSize       = sizeof(EFI_SYSTEM_TABLE32);
    S->st32.FirmwareVendor       = (UINT32)(uintptr_t)S->vendor32;
    S->st32.FirmwareRevision     = 1;
    S->st32.ConIn                = (UINT32)(uintptr_t)&S->conin32;
    S->st32.ConOut               = (UINT32)(uintptr_t)&S->conout32;
    S->st32.StdErr               = (UINT32)(uintptr_t)&S->conout32;
    S->st32.RuntimeServices      = (UINT32)(uintptr_t)&S->rt32;
    S->st32.BootServices         = (UINT32)(uintptr_t)&S->bs32;
    S->st32.NumberOfTableEntries = cfgCount;
    S->st32.ConfigurationTable   = (UINT32)(uintptr_t)&S->cfg32[0];

    com1_puts("uefi64to32: entering 32-bit protected mode -> BOOTIA32.EFI\n");
    void (EFIAPI *enter32_fn)(BRIDGE_STATE *) = (void (EFIAPI *)(BRIDGE_STATE *))(uintptr_t)(trampBase + (UINT32)(tramp_enter32 - tramp_start));
    enter32_fn(S);
    return EFI_SUCCESS;
}
