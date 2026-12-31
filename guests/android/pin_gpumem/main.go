// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Command pin_gpumem pins an empty 8x8 BPF hash map at
// /sys/fs/bpf/map_gpuMem_gpu_mem_total_map so Android's libmeminfo
// ReadProcessGpuUsageKb succeeds on upstream Linux kernels that lack Android
// GKI's out-of-tree gpu_mem_total tracepoint.
package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	bpfMapCreate   = 0
	bpfObjPin      = 6
	bpfMapTypeHash = 1
)

type mapCreateAttr struct {
	mapType    uint32
	keySize    uint32
	valueSize  uint32
	maxEntries uint32
	mapFlags   uint32
}

type objPinAttr struct {
	pathname  uint64
	bpfFD     uint32
	fileFlags uint32
}

func main() {
	const path = "/sys/fs/bpf/map_gpuMem_gpu_mem_total_map"
	if _, err := os.Stat(path); err == nil {
		return
	}
	attr := mapCreateAttr{
		mapType:    bpfMapTypeHash,
		keySize:    8,
		valueSize:  8,
		maxEntries: 1024,
	}
	fd, _, errno := syscall.Syscall(unix.SYS_BPF, bpfMapCreate, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr))
	if errno != 0 {
		fmt.Fprintf(os.Stderr, "bpf MAP_CREATE: %v\n", errno)
		os.Exit(1)
	}
	pbytes := append([]byte(path), 0)
	pattr := objPinAttr{
		pathname: uint64(uintptr(unsafe.Pointer(&pbytes[0]))),
		bpfFD:    uint32(fd),
	}
	_, _, errno = syscall.Syscall(unix.SYS_BPF, bpfObjPin, uintptr(unsafe.Pointer(&pattr)), unsafe.Sizeof(pattr))
	if errno != 0 {
		fmt.Fprintf(os.Stderr, "bpf OBJ_PIN: %v\n", errno)
		os.Exit(1)
	}
	_ = os.Chmod(path, 0o444)
}
