// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build linux

package main

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	tcgets = 0x5401
	tcsets = 0x5402
)

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), tcgets, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	return errno == 0
}

func enableRawMode(f *os.File) (restore func(), ok bool) {
	if f == nil {
		return func() {}, false
	}
	var orig syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), tcgets, uintptr(unsafe.Pointer(&orig)), 0, 0, 0)
	if errno != 0 {
		return func() {}, false
	}
	raw := orig
	raw.Lflag &^= syscall.ECHO | syscall.ICANON
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	_, _, errno = syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), tcsets, uintptr(unsafe.Pointer(&raw)), 0, 0, 0)
	if errno != 0 {
		return func() {}, false
	}
	return func() {
		_, _, _ = syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), tcsets, uintptr(unsafe.Pointer(&orig)), 0, 0, 0)
	}, true
}
