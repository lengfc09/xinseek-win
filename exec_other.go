//go:build !windows

package main

import "os/exec"

// hideExecWindow 在非 Windows 平台无事可做（见 exec_windows.go）。
func hideExecWindow(cmd *exec.Cmd) {}
