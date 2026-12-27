// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
)

var (
	modKernel32             = syscall.NewLazyDLL("kernel32.dll")
	procCreatePipe          = modKernel32.NewProc("CreatePipe")
	procSetHandleInfo       = modKernel32.NewProc("SetHandleInformation")
	procCreateProcessW      = modKernel32.NewProc("CreateProcessW")
	procGetExitCodeProcess  = modKernel32.NewProc("GetExitCodeProcess")
	procWaitForSingleObject = modKernel32.NewProc("WaitForSingleObject")
)

const (
	handleFlagInherit = 0x00000001
	startfUseStd      = 0x00000100
	createNoWindow    = 0x08000000
	infiniteWait      = 0xFFFFFFFF
)

type win32SecurityAttrs struct {
	Length        uint32
	Descriptor    uintptr
	InheritHandle uint32
}

type win32StartupInfo struct {
	Cb            uint32
	Reserved      *uint16
	Desktop       *uint16
	Title         *uint16
	X             uint32
	Y             uint32
	XSize         uint32
	YSize         uint32
	XCountChars   uint32
	YCountChars   uint32
	FillAttribute uint32
	Flags         uint32
	ShowWindow    uint16
	CbReserved2   uint16
	Reserved2     *byte
	StdInput      syscall.Handle
	StdOutput     syscall.Handle
	StdError      syscall.Handle
}

type win32ProcInfo struct {
	Process   syscall.Handle
	Thread    syscall.Handle
	ProcessID uint32
	ThreadID  uint32
}

type childProc struct {
	procHandle syscall.Handle
	stdin      *os.File
	stdout     *os.File
	stderr     *os.File
}

func createInheritablePipe(childReads bool) (parent, child syscall.Handle, err error) {
	sa := win32SecurityAttrs{
		Length:        uint32(unsafe.Sizeof(win32SecurityAttrs{})),
		InheritHandle: 1,
	}
	var r, w syscall.Handle
	ret, _, e1 := procCreatePipe.Call(
		uintptr(unsafe.Pointer(&r)),
		uintptr(unsafe.Pointer(&w)),
		uintptr(unsafe.Pointer(&sa)),
		0,
	)
	if ret == 0 {
		return 0, 0, fmt.Errorf("CreatePipe: %w", e1)
	}
	if childReads {
		parent, child = w, r
	} else {
		parent, child = r, w
	}
	// Ensure the parent side of the pipe is NOT inherited by the child process,
	// otherwise EOF will never arrive when one end closes.
	_, _, _ = procSetHandleInfo.Call(uintptr(parent), handleFlagInherit, 0)
	return parent, child, nil
}

// startChild spawns cmd.exe using legacy NT 5.2 CreateProcessW without
// Vista+ PROC_THREAD_ATTRIBUTE_LIST APIs, piping stdin/stdout/stderr through
// standard anonymous pipes (since ReactOS cmd.exe cannot read from sockets).
func startChild(command string) (*childProc, error) {
	inP, inC, err := createInheritablePipe(true)
	if err != nil {
		return nil, err
	}
	outP, outC, err := createInheritablePipe(false)
	if err != nil {
		_ = syscall.CloseHandle(inP)
		_ = syscall.CloseHandle(inC)
		return nil, err
	}
	errP, errC, err := createInheritablePipe(false)
	if err != nil {
		_ = syscall.CloseHandle(inP)
		_ = syscall.CloseHandle(inC)
		_ = syscall.CloseHandle(outP)
		_ = syscall.CloseHandle(outC)
		return nil, err
	}

	cmdLine := `C:\ReactOS\system32\cmd.exe`
	if command != "" {
		cmdLine = `C:\ReactOS\system32\cmd.exe /C ` + command
	}
	cmdPtr, err := syscall.UTF16PtrFromString(cmdLine)
	if err != nil {
		return nil, err
	}

	si := win32StartupInfo{
		Cb:        uint32(unsafe.Sizeof(win32StartupInfo{})),
		Flags:     startfUseStd,
		StdInput:  inC,
		StdOutput: outC,
		StdError:  errC,
	}
	var pi win32ProcInfo
	ret, _, e1 := procCreateProcessW.Call(
		0,
		uintptr(unsafe.Pointer(cmdPtr)),
		0,
		0,
		1, // bInheritHandles = TRUE
		createNoWindow,
		0,
		0,
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	// Always close child pipe ends in parent immediately after CreateProcessW.
	_ = syscall.CloseHandle(inC)
	_ = syscall.CloseHandle(outC)
	_ = syscall.CloseHandle(errC)

	if ret == 0 {
		_ = syscall.CloseHandle(inP)
		_ = syscall.CloseHandle(outP)
		_ = syscall.CloseHandle(errP)
		return nil, fmt.Errorf("CreateProcessW(%q): %w", cmdLine, e1)
	}
	_ = syscall.CloseHandle(pi.Thread)

	return &childProc{
		procHandle: pi.Process,
		stdin:      os.NewFile(uintptr(inP), "stdin"),
		stdout:     os.NewFile(uintptr(outP), "stdout"),
		stderr:     os.NewFile(uintptr(errP), "stderr"),
	}, nil
}

func (c *childProc) Stdin() io.WriteCloser { return c.stdin }
func (c *childProc) Stdout() io.ReadCloser { return c.stdout }
func (c *childProc) Stderr() io.ReadCloser { return c.stderr }

func (c *childProc) Wait() uint32 {
	_, _, _ = procWaitForSingleObject.Call(uintptr(c.procHandle), infiniteWait)
	var code uint32
	_, _, _ = procGetExitCodeProcess.Call(uintptr(c.procHandle), uintptr(unsafe.Pointer(&code)))
	_ = syscall.CloseHandle(c.procHandle)
	_ = c.stdout.Close()
	_ = c.stderr.Close()
	return code
}
