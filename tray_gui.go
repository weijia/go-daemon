//go:build !headless

package main

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"log"
	"os/exec"
	"runtime"

	"github.com/getlantern/systray"
	"go-daemon/shared"
)

//go:embed appicon_tray.png
var appIconPNG []byte

// runTray 启动系统托盘（阻塞直到退出）。
func runTray(app *App) {
	systray.Run(func() {
		onReady(app)
	}, func() {
		app.Quit()
	})
}

func onReady(app *App) {
	systray.SetIcon(makeIcon())
	systray.SetTitle("UFS Node")
	systray.SetTooltip("UFS Node - 插件化上报代理")

	mOpen := systray.AddMenuItem("打开配置", "在浏览器中打开配置页")
	mQuit := systray.AddMenuItem("退出", "退出程序")

	// 宿主自有菜单项
	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				app.openConfig()
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()

	// 插件声明的菜单项（LoadAll 已在 Start 中完成，此处仅挂载）
	app.trayMu.Lock()
	regs := make([]trayReg, 0, len(app.trayItems))
	for _, reg := range app.trayItems {
		regs = append(regs, reg)
	}
	app.trayMu.Unlock()
	for _, reg := range regs {
		mi := systray.AddMenuItem(reg.item.Label, reg.item.Tooltip)
		p := reg.p
		id := reg.item.Label // 仅用于日志；插件 OnTrayClick 忽略具体 id
		_ = id
		go func(p shared.Plugin, ch <-chan struct{}) {
			for range ch {
				if err := p.OnTrayClick(reg.item.Label); err != nil {
					log.Printf("托盘点击处理失败: %v", err)
				}
			}
		}(p, mi.ClickedCh)
	}
}

// openConfig 用默认浏览器打开本地配置页。
func (a *App) openConfig() {
	a.mu.RLock()
	listen := a.cfg.HTTP.Listen
	a.mu.RUnlock()
	openBrowser("http://" + listen + "/")
}

func openBrowser(url string) {
	var cmd string
	var args []string
	switch runtime.GOOS {
	case "windows":
		cmd = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", url}
	case "darwin":
		cmd = "open"
		args = []string{url}
	default:
		cmd = "xdg-open"
		args = []string{url}
	}
	_ = exec.Command(cmd, args...).Start()
}

// makeIcon 将构建期内嵌的托盘 PNG 包成 ICO 容器。
func makeIcon() []byte {
	if len(appIconPNG) == 0 {
		log.Printf("内嵌托盘 PNG 为空，使用空白托盘图标")
		return nil
	}
	return pngToICO(appIconPNG)
}

// pngToICO 将 PNG 字节包成单帧 ICO 容器（reserved/type/count + ICONDIRENTRY + PNG 数据）。
func pngToICO(pngData []byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0}) // reserved
	buf.Write([]byte{1, 0}) // image type = icon
	buf.Write([]byte{1, 0}) // image count = 1
	buf.WriteByte(0)         // width
	buf.WriteByte(0)         // height
	buf.WriteByte(0)         // colors
	buf.WriteByte(0)         // reserved
	buf.Write([]byte{1, 0})                 // color planes
	buf.Write([]byte{32, 0})                // bits per pixel
	binary.Write(&buf, binary.LittleEndian, uint32(len(pngData)))
	binary.Write(&buf, binary.LittleEndian, uint32(6+16)) // offset of PNG data
	buf.Write(pngData)
	return buf.Bytes()
}
