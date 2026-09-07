//go:build !windows
// +build !windows

package main

import (
	"os/exec"
	"runtime"
)

// openBrowser opens the default browser on the host OS.
func openBrowser(url string) {
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("open", url)
	} else {
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}
