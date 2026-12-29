// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	modws2_32      = syscall.NewLazyDLL("ws2_32.dll")
	procWS2Socket  = modws2_32.NewProc("socket")
	procWS2Accept  = modws2_32.NewProc("accept")
	procWS2Recv    = modws2_32.NewProc("recv")
	procWS2Send    = modws2_32.NewProc("send")
	procWS2Shut    = modws2_32.NewProc("shutdown")
	procWS2Close   = modws2_32.NewProc("closesocket")
	wsaStartupOnce sync.Once
	wsaStartupErr  error
)

// listenTCP creates a synchronous Winsock2 TCP listener.
// It avoids Go's overlapped AcceptEx/IOCP path, which can stall in ReactOS afd.sys.
func listenTCP(addr string) (net.Listener, error) {
	wsaStartupOnce.Do(func() {
		var d syscall.WSAData
		wsaStartupErr = syscall.WSAStartup(0x0202, &d)
	})
	if wsaStartupErr != nil {
		return nil, wsaStartupErr
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("invalid port %q", portStr)
	}
	var ip4 [4]byte
	if host != "" && host != "0.0.0.0" {
		ip := net.ParseIP(host).To4()
		if ip == nil {
			return nil, fmt.Errorf("unsupported IPv4 listen host %q", host)
		}
		copy(ip4[:], ip)
	}

	r1, _, e1 := procWS2Socket.Call(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if r1 == ^uintptr(0) {
		return nil, fmt.Errorf("socket: %w", e1)
	}
	fd := syscall.Handle(r1)
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)

	sa := &syscall.SockaddrInet4{Port: port, Addr: ip4}
	if err := syscall.Bind(fd, sa); err != nil {
		procWS2Close.Call(uintptr(fd))
		return nil, fmt.Errorf("bind %s: %w", addr, err)
	}
	if err := syscall.Listen(fd, 16); err != nil {
		procWS2Close.Call(uintptr(fd))
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	laddr := &net.TCPAddr{IP: net.IP(ip4[:]), Port: port}
	return &ws2Listener{fd: fd, addr: laddr}, nil
}

type ws2Listener struct {
	fd   syscall.Handle
	addr *net.TCPAddr
}

func (l *ws2Listener) Accept() (net.Conn, error) {
	var raw [16]byte
	rlen := int32(len(raw))
	r1, _, e1 := procWS2Accept.Call(uintptr(l.fd), uintptr(unsafe.Pointer(&raw[0])), uintptr(unsafe.Pointer(&rlen)))
	if r1 == ^uintptr(0) {
		return nil, fmt.Errorf("accept: %w", e1)
	}
	rport := int(binary.BigEndian.Uint16(raw[2:4]))
	rip := net.IPv4(raw[4], raw[5], raw[6], raw[7])
	return &ws2Conn{
		fd:    syscall.Handle(r1),
		laddr: l.addr,
		raddr: &net.TCPAddr{IP: rip, Port: rport},
	}, nil
}

func (l *ws2Listener) Close() error {
	procWS2Close.Call(uintptr(l.fd))
	return nil
}

func (l *ws2Listener) Addr() net.Addr { return l.addr }

type ws2Conn struct {
	fd    syscall.Handle
	laddr net.Addr
	raddr net.Addr
	once  sync.Once
}

func (c *ws2Conn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	r1, _, e1 := procWS2Recv.Call(uintptr(c.fd), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0)
	n := int32(r1)
	if n < 0 {
		return 0, e1
	}
	if n == 0 {
		return 0, io.EOF
	}
	return int(n), nil
}

func (c *ws2Conn) Write(b []byte) (int, error) {
	total := 0
	for total < len(b) {
		r1, _, e1 := procWS2Send.Call(uintptr(c.fd), uintptr(unsafe.Pointer(&b[total])), uintptr(len(b)-total), 0)
		n := int32(r1)
		if n < 0 {
			return total, e1
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
		total += int(n)
	}
	return total, nil
}

func (c *ws2Conn) Close() error {
	c.once.Do(func() {
		procWS2Shut.Call(uintptr(c.fd), 2)
		procWS2Close.Call(uintptr(c.fd))
	})
	return nil
}

func (c *ws2Conn) LocalAddr() net.Addr                { return c.laddr }
func (c *ws2Conn) RemoteAddr() net.Addr               { return c.raddr }
func (c *ws2Conn) SetDeadline(t time.Time) error      { return nil }
func (c *ws2Conn) SetReadDeadline(t time.Time) error  { return nil }
func (c *ws2Conn) SetWriteDeadline(t time.Time) error { return nil }
