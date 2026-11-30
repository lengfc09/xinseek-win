//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// hideExecWindow 让子进程不闪控制台窗口：GUI（无控制台）进程拉起
// 控制台命令（tasklist 等）时 Windows 会弹一个黑色命令窗，必须显式隐藏。
func hideExecWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
