// Copyright (c) 2026 CoResound contributors.

//go:build windows

package core

import "syscall"

// setReuseAddr lets several processes on the same machine bind the same UDP
// discovery port, which is required to run multiple room instances locally.
func setReuseAddr(fd uintptr) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
}

// setBroadcast allows sending to 255.255.255.255 for zero-config discovery.
func setBroadcast(fd uintptr) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
}
