//go:build windows

package main

import (
	"log"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

// watchdog 监听父进程（宿主）PID，父进程死亡则退出，避免孤儿插件进程。
// Windows 用 OpenProcess + GetExitCodeProcess 判断存活（STILL_ACTIVE=259）。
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
			if !processAlive(uint32(pid)) {
				log.Printf("父进程 %d 已退出，插件退出", pid)
				os.Exit(0)
			}
			time.Sleep(2 * time.Second)
		}
	}()
}

func processAlive(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}
