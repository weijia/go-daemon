//go:build !windows

package main

import (
	"log"
	"os"
	"strconv"
	"syscall"
	"time"
)

// watchdog 监听父进程（宿主）PID，父进程死亡则退出，避免孤儿插件进程。
func watchdog() {
	pidStr := os.Getenv("UFS_PARENT_PID")
	if pidStr == "" {
		return
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		return
	}
	go func() {
		for {
			p, err := os.FindProcess(pid)
			if err != nil || p.Signal(syscall.Signal(0)) != nil {
				log.Printf("父进程 %d 已退出，插件退出", pid)
				os.Exit(0)
			}
			time.Sleep(2 * time.Second)
		}
	}()
}
