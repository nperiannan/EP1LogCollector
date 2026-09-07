//go:build windows
// +build windows

package main

import (
	"syscall"
	"unsafe"
)

// openBrowser opens the default browser via ShellExecuteW. This deliberately
// avoids "rundll32 url.dll,FileProtocolHandler": rundll32 is a living-off-the-land
// binary (ATT&CK T1218.011) and spawning it is a strong antivirus heuristic signal.
func openBrowser(url string) {
	shell32 := syscall.NewLazyDLL("shell32.dll")
	shellExecute := shell32.NewProc("ShellExecuteW")

	verb, err := syscall.UTF16PtrFromString("open")
	if err != nil {
		return
	}
	target, err := syscall.UTF16PtrFromString(url)
	if err != nil {
		return
	}

	const swShowNormal = 1
	shellExecute.Call(
		0, // hwnd
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0, // parameters
		0, // working directory
		swShowNormal,
	)
}
