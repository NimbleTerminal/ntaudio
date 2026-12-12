// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

//go:build darwin && !ios

package main

import (
	"os"
	"syscall"
	"unsafe"
)

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	return errno == 0
}

func enableRawMode(f *os.File) (restore func(), ok bool) {
	if f == nil {
		return func() {}, false
	}
	var orig syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&orig)), 0, 0, 0)
	if errno != 0 {
		return func() {}, false
	}
	raw := orig
	raw.Lflag &^= syscall.ECHO | syscall.ICANON
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	_, _, errno = syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCSETA, uintptr(unsafe.Pointer(&raw)), 0, 0, 0)
	if errno != 0 {
		return func() {}, false
	}
	return func() {
		_, _, _ = syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCSETA, uintptr(unsafe.Pointer(&orig)), 0, 0, 0)
	}, true
}
