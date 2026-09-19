//go:build !windows

package plugins

import "os/exec"

// suppressConsole 在非 Windows 平台为空实现（无控制台窗口概念）。
func suppressConsole(cmd *exec.Cmd) {}
