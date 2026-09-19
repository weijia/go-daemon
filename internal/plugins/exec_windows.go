//go:build windows

package plugins

import (
	"os/exec"
	"syscall"
)

// suppressConsole 在 Windows 下启动插件子进程时设置 CREATE_NO_WINDOW，
// 避免无控制台的 GUI 宿主拉起控制台子进程时弹出多余的控制台窗口。
// 仅影响窗口创建，不改变 go-plugin 通过管道连接的 stdio。
func suppressConsole(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= 0x08000000 // CREATE_NO_WINDOW
}
