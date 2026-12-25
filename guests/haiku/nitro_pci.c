//go:build ignore

// This file implements a Haiku x86_64 PCI host controller kernel add-on
// (busses/pci/x86/driver_v1) that works under both QEMU and AWS Nitro
// Sandboxes.
//
// On AWS Nitro Sandboxes, bus 0 contains only a dummy 440FX host bridge while
// the PCIe root complex starts on bus 1, and Nitro's VirtIO PCI functions
// advertise class 07:80:00 (Communication controller) rather than storage or
// network classes. Haiku's PCI bus manager only starts discovery at bus 0, and
// its device manager filters boot-disk probes by PCI mass-storage class (01).
// When bus 0 has no PCI-to-PCI bridge and 01:00.0 is populated, this driver
// exposes a read-only Type-1 bridge at 00:01.0 -> bus 1 and reports standard
// VirtIO PCI class codes for 1af4:104x/1050 devices.

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

typedef int32_t status_t;
typedef uint32_t type_code;

#define B_OK                    0
#define B_ERROR                 ((status_t)-1)
#define B_BAD_VALUE             ((status_t)0x80000003)
#define B_DEV_UNSUPPORTED_IOCTL ((status_t)0x8000600e)
#define B_PCI_OUT_OF_RANGE      ((status_t)0x80007011)

#define B_STRING_TYPE           ((type_code)0x43535452) // 'CSTR'
#define B_IO_PORT               2

typedef struct device_node device_node;
typedef struct pci_resource_range pci_resource_range;

typedef struct io_resource {
	uint32_t type;
	uint32_t base;
	uint32_t length;
} io_resource;

typedef struct device_attr {
	const char *name;
	type_code   type;
	uint32_t    _pad;
	union {
		const char *string;
		uint64_t    ui64;
		uint8_t     raw[16];
	} value;
} device_attr;

typedef struct module_info {
	const char *name;
	uint32_t    flags;
	uint32_t    _pad;
	status_t  (*std_ops)(int32_t op, ...);
} module_info;

typedef struct module_dependency {
	const char   *name;
	module_info **var;
} module_dependency;

// device_manager_info matches Haiku's kernel device_manager_info layout.
typedef struct device_manager_info {
	module_info info;                                              // +0x00
	status_t  (*rescan_node)(device_node *node);                   // +0x18
	status_t  (*register_node)(device_node *parent,                // +0x20
	              const char *moduleName, const device_attr *attrs,
	              const io_resource *ioResources, device_node **node);
	void       *_unused[14];                                       // +0x28..0x90
	status_t  (*get_attr_string)(const device_node *node,          // +0x98
	              const char *name, const char **value, bool recursive);
} device_manager_info;

// pci_controller_module_info matches Haiku's 152-byte controller vtable.
typedef struct pci_controller_module_info {
	module_info info;                                              // +0x00
	float     (*supports_device)(device_node *parent);             // +0x18
	status_t  (*register_device)(device_node *parent);             // +0x20
	status_t  (*init_driver)(device_node *node, void **cookie);    // +0x28
	void      (*uninit_driver)(void *cookie);                      // +0x30
	status_t  (*register_child_devices)(void *cookie);             // +0x38
	status_t  (*rescan_child_devices)(void *cookie);               // +0x40
	void      (*device_removed)(void *cookie);                     // +0x48
	status_t  (*suspend)(void *cookie, int32_t state);             // +0x50
	status_t  (*resume)(void *cookie);                             // +0x58
	status_t  (*read_pci_config)(void *cookie, uint8_t bus,        // +0x60
	              uint8_t device, uint8_t function, uint16_t offset,
	              uint8_t size, uint32_t *value);
	status_t  (*write_pci_config)(void *cookie, uint8_t bus,       // +0x68
	              uint8_t device, uint8_t function, uint16_t offset,
	              uint8_t size, uint32_t value);
	status_t  (*get_max_bus_devices)(void *cookie, int32_t *count);// +0x70
	status_t  (*read_pci_irq)(void *cookie, uint8_t bus,           // +0x78
	              uint8_t device, uint8_t function, uint8_t pin,
	              uint8_t *irq);
	status_t  (*write_pci_irq)(void *cookie, uint8_t bus,          // +0x80
	              uint8_t device, uint8_t function, uint8_t pin,
	              uint8_t irq);
	status_t  (*get_range)(void *cookie, uint32_t index,           // +0x88
	              pci_resource_range *range);
	status_t  (*finalize)(void *cookie);                           // +0x90
} pci_controller_module_info;

_Static_assert(sizeof(io_resource) == 12, "io_resource size");
_Static_assert(sizeof(device_attr) == 32, "device_attr size");
_Static_assert(offsetof(device_manager_info, register_node) == 0x20, "register_node offset");
_Static_assert(offsetof(device_manager_info, get_attr_string) == 0x98, "get_attr_string offset");
_Static_assert(sizeof(pci_controller_module_info) == 0x98, "pci_controller_module_info size");

extern void dprintf(const char *fmt, ...);
extern void acquire_spinlock(volatile int32_t *lock);
extern int strcmp(const char *a, const char *b);
extern status_t _Z19ioapic_routing_initv(void);

uint32_t _gSharedObjectHaikuABI = 0x00040000;
uint32_t _gSharedObjectHaikuVersion = 0x00000a00;

device_manager_info *gDeviceManager;

typedef struct x86_pci_state {
	volatile int32_t lock;
	bool             synth_root_bridge;
} x86_pci_state;

static x86_pci_state sState;

// kSynthBridgeCfg is a synthetic Type-1 PCI-to-PCI bridge header at 00:01.0
// bridging bus 0 to bus 1..0x3f when bus 0 has no hardware bridge.
static const uint8_t kSynthBridgeCfg[256] = {
	[0x00] = 0x0f, [0x01] = 0x1d, // Vendor ID: 0x1d0f (Amazon)
	[0x02] = 0x00, [0x03] = 0x02, // Device ID: 0x0200
	[0x04] = 0x07, [0x05] = 0x00, // Command: I/O + Memory + Bus Master
	[0x06] = 0x00, [0x07] = 0x00, // Status
	[0x08] = 0x00,                // Revision
	[0x09] = 0x00, [0x0a] = 0x04, [0x0b] = 0x06, // Class: 06:04:00 PCI bridge
	[0x0e] = 0x01,                // Header Type: Type 1 bridge
	[0x18] = 0x00,                // Primary Bus: 0
	[0x19] = 0x01,                // Secondary Bus: 1
	[0x1a] = 0x3f,                // Subordinate Bus: 0x3f
	[0x1c] = 0xf0, [0x1d] = 0x00, // I/O window disabled
	[0x20] = 0xf0, [0x21] = 0xff, [0x22] = 0x00, [0x23] = 0x00, // Mem window disabled
	[0x24] = 0xf0, [0x25] = 0xff, [0x26] = 0x00, [0x27] = 0x00, // Prefetch disabled
	[0x3c] = 0xff, [0x3d] = 0x00, // No legacy IRQ
};

static inline void outl_p(uint16_t port, uint32_t val) {
	__asm__ volatile("outl %0, %1" : : "a"(val), "Nd"(port));
}
static inline void outw_p(uint16_t port, uint16_t val) {
	__asm__ volatile("outw %0, %1" : : "a"(val), "Nd"(port));
}
static inline void outb_p(uint16_t port, uint8_t val) {
	__asm__ volatile("outb %0, %1" : : "a"(val), "Nd"(port));
}
static inline uint32_t inl_p(uint16_t port) {
	uint32_t val;
	__asm__ volatile("inl %1, %0" : "=a"(val) : "Nd"(port));
	return val;
}
static inline uint16_t inw_p(uint16_t port) {
	uint16_t val;
	__asm__ volatile("inw %1, %0" : "=a"(val) : "Nd"(port));
	return val;
}
static inline uint8_t inb_p(uint16_t port) {
	uint8_t val;
	__asm__ volatile("inb %1, %0" : "=a"(val) : "Nd"(port));
	return val;
}

static inline uint64_t lock_irq(volatile int32_t *lock) {
	uint64_t flags;
	__asm__ volatile("pushfq; popq %0; cli" : "=r"(flags) : : "memory");
	int32_t old = 1;
	__asm__ volatile("xchgl %0, %1" : "+r"(old), "+m"(*lock) : : "memory");
	if (old != 0)
		acquire_spinlock(lock);
	return flags;
}

static inline void unlock_irq(volatile int32_t *lock, uint64_t flags) {
	__asm__ volatile("" : : : "memory");
	*lock = 0;
	if (flags & 0x200)
		__asm__ volatile("sti" : : : "memory");
}

static uint32_t cf8_addr(uint8_t bus, uint8_t dev, uint8_t fn, uint16_t off) {
	return 0x80000000u | ((uint32_t)bus << 16) | ((uint32_t)(dev & 0x1f) << 11)
		| ((uint32_t)(fn & 0x07) << 8) | ((uint32_t)off & 0xfcu);
}

static float pci_supports_device(device_node *parent) {
	const char *bus = NULL;
	if (gDeviceManager->get_attr_string(parent, "device/bus", &bus, false) < 0)
		return -1.0f;
	return strcmp(bus, "root") == 0 ? 1.0f : 0.0f;
}

static status_t pci_register_device(device_node *parent) {
	static const io_resource resources[2] = {
		{ B_IO_PORT, 0xcf8, 8 },
		{ 0, 0, 0 },
	};
	static const device_attr attrs[3] = {
		{ "device/pretty name", B_STRING_TYPE, 0, { .string = "X86 PCI Host Controller" } },
		{ "device/fixed child", B_STRING_TYPE, 0, { .string = "bus_managers/pci/root/driver_v1" } },
		{ NULL, 0, 0, { .string = NULL } },
	};
	return gDeviceManager->register_node(parent, "busses/pci/x86/driver_v1",
		attrs, resources, NULL);
}

static status_t pci_read_config(void *cookie, uint8_t bus, uint8_t dev,
	uint8_t fn, uint16_t off, uint8_t size, uint32_t *value);

static status_t pci_init_driver(device_node *node, void **cookie) {
	(void)node;
	outl_p(0xcf8, 0x80000000u);
	if (inl_p(0xcf8) != 0x80000000u)
		return B_ERROR;

	sState.lock = 0;
	sState.synth_root_bridge = false;

	uint32_t id_00_01 = 0xffffffffu;
	uint32_t id_01_00 = 0xffffffffu;
	pci_read_config(&sState, 0, 1, 0, 0, 4, &id_00_01);
	pci_read_config(&sState, 1, 0, 0, 0, 4, &id_01_00);

	if (id_00_01 == 0xffffffffu && (id_01_00 & 0xffffu) != 0xffffu
			&& (id_01_00 & 0xffffu) != 0x0000u) {
		// Ensure no real PCI-to-PCI bridge already exists on bus 0.
		bool has_bus0_bridge = false;
		for (uint8_t d = 0; d < 32; d++) {
			uint32_t vid = 0xffffffffu;
			pci_read_config(&sState, 0, d, 0, 0, 4, &vid);
			if ((vid & 0xffffu) == 0xffffu)
				continue;
			uint32_t cls = 0;
			pci_read_config(&sState, 0, d, 0, 0x08, 4, &cls);
			if (((cls >> 16) & 0xffffu) == 0x0604u) {
				has_bus0_bridge = true;
				break;
			}
		}
		if (!has_bus0_bridge) {
			sState.synth_root_bridge = true;
			dprintf("PCI: synthesizing 00:01.0 bridge to bus 1\n");
		}
	}

	dprintf("PCI: mechanism 1 controller found\n");
	*cookie = &sState;
	return B_OK;
}

static void pci_uninit_driver(void *cookie) {
	(void)cookie;
}

static status_t pci_read_config(void *cookie, uint8_t bus, uint8_t dev,
	uint8_t fn, uint16_t off, uint8_t size, uint32_t *value) {
	if (off > 0xff)
		return B_PCI_OUT_OF_RANGE;
	if (dev >= 32 || fn >= 8)
		return B_BAD_VALUE;

	x86_pci_state *st = (x86_pci_state *)cookie;
	if (st->synth_root_bridge && bus == 0 && dev == 1) {
		if (fn != 0) {
			*value = (size == 1) ? 0xffu : (size == 2) ? 0xffffu : 0xffffffffu;
			return B_OK;
		}
		if (size == 1) {
			*value = kSynthBridgeCfg[off];
			return B_OK;
		}
		if (size == 2 && off + 2 <= 256) {
			*value = (uint32_t)kSynthBridgeCfg[off]
				| ((uint32_t)kSynthBridgeCfg[off + 1] << 8);
			return B_OK;
		}
		if (size == 4 && off + 4 <= 256) {
			*value = (uint32_t)kSynthBridgeCfg[off]
				| ((uint32_t)kSynthBridgeCfg[off + 1] << 8)
				| ((uint32_t)kSynthBridgeCfg[off + 2] << 16)
				| ((uint32_t)kSynthBridgeCfg[off + 3] << 24);
			return B_OK;
		}
		return B_BAD_VALUE;
	}

	if (size != 1 && size != 2 && size != 4)
		return B_BAD_VALUE;

	uint64_t flags = lock_irq(&st->lock);
	if (st->synth_root_bridge && off >= 0x08 && off + size <= 0x0c) {
		outl_p(0xcf8, cf8_addr(bus, dev, fn, 0x08));
		uint32_t reg08 = inl_p(0xcfc);
		if ((reg08 >> 8) == 0x078000u) {
			outl_p(0xcf8, cf8_addr(bus, dev, fn, 0x00));
			uint32_t id = inl_p(0xcfc);
			if ((id & 0xffffu) == 0x1af4u) {
				uint32_t cls = 0x078000u;
				switch (id >> 16) {
				case 0x1041: cls = 0x020000u; break; // virtio-net
				case 0x1042: cls = 0x018000u; break; // virtio-blk
				case 0x1044: cls = 0x00ff00u; break; // virtio-rng
				case 0x1048: cls = 0x010000u; break; // virtio-scsi
				case 0x1050: cls = 0x038000u; break; // virtio-gpu
				}
				reg08 = (reg08 & 0xffu) | (cls << 8);
			}
		}
		unlock_irq(&st->lock, flags);
		uint32_t shifted = reg08 >> ((off & 3) * 8);
		if (size == 1)
			*value = shifted & 0xffu;
		else if (size == 2)
			*value = shifted & 0xffffu;
		else
			*value = shifted;
		return B_OK;
	}

	outl_p(0xcf8, cf8_addr(bus, dev, fn, off));
	uint16_t data_port = 0xcfc + (off & 3);
	if (size == 1)
		*value = inb_p(data_port);
	else if (size == 2)
		*value = inw_p(data_port);
	else
		*value = inl_p(0xcfc);
	unlock_irq(&st->lock, flags);
	return B_OK;
}

static status_t pci_write_config(void *cookie, uint8_t bus, uint8_t dev,
	uint8_t fn, uint16_t off, uint8_t size, uint32_t value) {
	if (off > 0xff)
		return B_PCI_OUT_OF_RANGE;
	if (dev >= 32 || fn >= 8)
		return B_BAD_VALUE;

	x86_pci_state *st = (x86_pci_state *)cookie;
	if (st->synth_root_bridge && bus == 0 && dev == 1)
		return B_OK;

	if (size != 1 && size != 2 && size != 4)
		return B_BAD_VALUE;

	uint64_t flags = lock_irq(&st->lock);
	outl_p(0xcf8, cf8_addr(bus, dev, fn, off));
	uint16_t data_port = 0xcfc + (off & 3);
	if (size == 1)
		outb_p(data_port, (uint8_t)value);
	else if (size == 2)
		outw_p(data_port, (uint16_t)value);
	else
		outl_p(0xcfc, value);
	unlock_irq(&st->lock, flags);
	return B_OK;
}

static status_t pci_get_max_bus_devices(void *cookie, int32_t *count) {
	(void)cookie;
	*count = 32;
	return B_OK;
}

static status_t pci_read_irq(void *cookie, uint8_t bus, uint8_t dev,
	uint8_t fn, uint8_t pin, uint8_t *irq) {
	(void)cookie; (void)bus; (void)dev; (void)fn; (void)pin; (void)irq;
	return B_DEV_UNSUPPORTED_IOCTL;
}

static status_t pci_write_irq(void *cookie, uint8_t bus, uint8_t dev,
	uint8_t fn, uint8_t pin, uint8_t irq) {
	(void)cookie; (void)bus; (void)dev; (void)fn; (void)pin; (void)irq;
	return B_DEV_UNSUPPORTED_IOCTL;
}

static status_t pci_get_range(void *cookie, uint32_t index,
	pci_resource_range *range) {
	(void)cookie; (void)index; (void)range;
	return B_BAD_VALUE;
}

static status_t pci_finalize(void *cookie) {
	(void)cookie;
	_Z19ioapic_routing_initv();
	return B_OK;
}

pci_controller_module_info gPciControllerDriver = {
	.info = {
		.name = "busses/pci/x86/driver_v1",
		.flags = 0,
		.std_ops = NULL,
	},
	.supports_device = pci_supports_device,
	.register_device = pci_register_device,
	.init_driver = pci_init_driver,
	.uninit_driver = pci_uninit_driver,
	.read_pci_config = pci_read_config,
	.write_pci_config = pci_write_config,
	.get_max_bus_devices = pci_get_max_bus_devices,
	.read_pci_irq = pci_read_irq,
	.write_pci_irq = pci_write_irq,
	.get_range = pci_get_range,
	.finalize = pci_finalize,
};

module_dependency module_dependencies[] = {
	{ "system/device_manager/v1", (module_info **)&gDeviceManager },
	{ NULL, NULL },
};

module_info *modules[] = {
	(module_info *)&gPciControllerDriver,
	NULL,
};
