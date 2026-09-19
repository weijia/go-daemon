package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"
)

// version 由编译期 -ldflags "-X main.version=..." 注入，默认 dev。
var version = "dev"

func configPath() string {
	exe, err := os.Executable()
	if err != nil {
		return configFileName
	}
	return filepath.Join(filepath.Dir(exe), configFileName)
}

func main() {
	httpAddr := flag.String("http", "", "覆盖 HTTP 监听地址，例如 0.0.0.0:9801（仅本进程生效，不写盘）")
	flag.Parse()

	path := configPath()
	app, err := NewApp(path)
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}
	if *httpAddr != "" {
		app.setListen(*httpAddr)
		log.Printf("HTTP 监听地址已由命令行覆盖为 %s（仅本进程生效，不写盘）", *httpAddr)
	}
	app.Start()
	runTray(app)
}
