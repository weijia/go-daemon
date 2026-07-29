//go:build headless

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// runTray headless 构建下不启动系统托盘，主 goroutine 阻塞直到收到退出信号。
// 这样在无图形界面的 Linux 服务器上可作为纯后台守护运行：上报循环与 HTTP
// 服务照常工作，退出时优雅关闭它们。
func runTray(app *App) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	app.Quit()
}
