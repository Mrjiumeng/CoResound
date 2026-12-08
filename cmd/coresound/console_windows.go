// Copyright (c) 2026 CoResound contributors.

//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleCP = kernel32.NewProc("SetConsoleOutputCP")
	procSetTitle     = kernel32.NewProc("SetConsoleTitleW")
)

// setupConsole switches the Windows console to UTF-8 so Chinese output is not
// mojibake, and gives the double-click window a readable title.
func setupConsole() {
	_, _, _ = procSetConsoleCP.Call(65001)
	title, err := syscall.UTF16PtrFromString("音源共响 CoResound")
	if err != nil {
		return
	}
	_, _, _ = procSetTitle.Call(uintptr(unsafe.Pointer(title)))
}
