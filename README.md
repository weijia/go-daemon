# UFS Node — RemoteStorage 上报代理（插件化）

一个纯 Go、无 CGO 的常驻代理（主要面向 Windows）。它把本节点状态按 **UFS Nodes RemoteStorage 格式**
上报到兼容 RemoteStorage 协议的服务器，并通过本地 HTTP 页面 + REST API 查看与修改配置。

**架构核心**：基础的上报与远程命令能力已**解耦为可插拔插件**（默认 `reporter`）。宿主只做"壳"
（托盘、HTTP、配置、插件管理），业务能力在 `plugins/` 下的独立子进程中实现。详见
[docs/DESIGN.md](docs/DESIGN.md) 与 [docs/REQUIREMENTS.md](docs/REQUIREMENTS.md)。

## 特性

- 系统托盘图标：宿主提供「打开配置」「退出」；"立即上报"等菜单项由 reporter 插件通过 `DesiredUI()` 声明。
- 周期性上报：默认每 15 分钟（可配置）向 RemoteStorage 服务器 `PUT` 节点 JSON；启动即上报一次。
- 符合规范的数据格式：`{ uuid, name, status, last_access }`，并默认附带本机基础信息。
- 标准 RemoteStorage 协议：`Authorization: Bearer <token>` 鉴权；目标 URL = `server` 拼接 `path_template`。
- MQTT 远程命令（可选启用）：订阅主题、AES 解密、本地执行、加密回执（配置在 reporter 桶内）。
- 本地 HTTP 配置：内置配置页按插件自报 `ConfigSchema` 动态渲染，并提供 REST API。
- 极低资源：空闲近零 CPU；插件为独立子进程，父进程（宿主）死亡自动退出（避免孤儿）。
- 编译为单一静态 `.exe`，无 CGO、无外部依赖。

## 配置字段（config.json）

配置唯一真相源是 `config.json`。上报相关配置放在 **`plugins.reporter` 桶**中（按插件名索引），
由 reporter 插件的 `ConfigSchema` 动态渲染：

| 字段 | 说明 |
|------|------|
| `uuid` | 节点唯一标识（UUID v4），自动生成 |
| `name` | 节点显示名称 |
| `autostart` | 是否开机自启（Windows 注册表 Run，默认 `true`） |
| `http.listen` | 本地 HTTP 监听地址（仅本机），默认 `127.0.0.1:9801` |
| `plugins.reporter.remotestorage.server` | 存储根地址（**含用户名路径**），如 `https://storage.5apps.com/weijia` |
| `plugins.reporter.remotestorage.user` | 存储用户段，用于 `{user}` 占位 |
| `plugins.reporter.remotestorage.token` | Bearer Token |
| `plugins.reporter.remotestorage.path_template` | 路径模板，支持 `{user}` `{uuid}`，默认 `/ufs-nodes/{uuid}.json` |
| `plugins.reporter.report.interval_minutes` | 上报间隔（分钟），默认 15 |
| `plugins.reporter.report.extra_info` | 是否附带本机基础信息 |
| `plugins.reporter.mqtt.enabled` | 是否启用 MQTT 远程命令 |
| `plugins.reporter.mqtt.broker` | Broker 地址（如 `tls://host:8883`） |
| `plugins.reporter.mqtt.topic` | 订阅主题，默认 `ufsd/cmd` |
| `plugins.reporter.mqtt.username` / `password` | Broker 鉴权 |
| `plugins.reporter.mqtt.secret` | AES 解密密钥（CryptoJS/OpenSSL 兼容） |
| `plugins.reporter.mqtt.client_id` | ClientID（留空则自动生成） |

目标 URL 计算：去掉 `server` 结尾 `/` 后拼接 `path_template`（替换 `{user}`/`{uuid}`）。
`server` 即存储根，例如 `https://storage.5apps.com/weijia` → `.../weijia/ufs-nodes/<uuid>.json`。

> 兼容性：旧版顶层 `remotestorage.*` / `report.*` / `mqtt.*` 字段在被读取时自动迁移进 `plugins.reporter` 桶。

## 本地 HTTP 接口

仅绑定 `127.0.0.1`。

- `GET  /`              内置配置页（按 `ConfigSchema` 动态渲染各插件配置段）
- `GET  /api/config`    返回当前配置 JSON + 各插件 `schemas`
- `POST /api/config`    应用并持久化新配置（间隔即时生效；监听变化自动重启 HTTP）
- `POST /api/update`    **由 reporter 插件提供**：立即触发一次上报
- `GET  /api/status`     **由 reporter 插件提供**：返回最近一次上报结果

> 基础 `config` 路由由宿主提供；`/api/update`、`/api/status` 等由插件通过 `DesiredUI()` 声明、
> 宿主转发到对应插件进程处理（纯单向 RPC）。

示例：

```bash
curl http://127.0.0.1:9801/api/status
curl -X POST http://127.0.0.1:9801/api/update
```

## 运行

双击 `go-daemon.exe` 即可（首次运行生成 `config.json` 并在托盘出现图标）。右键 → 「打开配置」填写服务器信息。

> **插件必须就位**：宿主会在同目录 `plugins/` 下寻找可执行文件并按名加载。至少需 `plugins/reporter.exe`
> （见下方"构建"）。缺失时宿主照常运行，但上报/远程命令不可用。

## 构建

需要 Go 1.21+，无 CGO。宿主与每个插件是**独立二进制**。推荐直接用构建脚本：

```powershell
# Windows（PowerShell）
pwsh tools/build.ps1 -Version 0.1.0
```

```bash
# Linux / CI（bash）
VERSION=0.1.0 bash tools/build.sh
```

脚本会构建：宿主 `go-daemon.exe`（GUI）、`go-daemon-windows-headless.exe`（无托盘，供服务器/CI），
以及 `plugins/` 下每个插件目录对应的 `plugins/<name>.exe`。

手动构建等价于：

```bash
# 宿主（GUI，无 console 窗口）
go build -ldflags "-H=windowsgui -X main.version=0.1.0" -o go-daemon.exe .
# 宿主（headless）
go build -tags headless -ldflags "-X main.version=0.1.0" -o go-daemon-windows-headless.exe .

# 插件：plugin/<name> 目录 -> plugins/<name>.exe
go build -o plugins/reporter.exe ./plugin/reporter
```

> 推送 `v*.*.*` 形式的 tag（例如 `v0.1.0`）会自动触发 GitHub Actions 构建 Windows exe 并发布 Release。

## 插件开发

新增插件 = 新建 `plugin/<name>/main.go`，实现 `shared.Plugin` 并 `plugin.Serve`，再构建到 `plugins/<name>.exe`。
宿主**零改动**即可加载。

最小骨架：

```go
package main

import (
	"github.com/hashicorp/go-plugin"
	"go-daemon/shared"
)

type MyPlugin struct{ /* 状态 */ }

func (p *MyPlugin) Name() string              { return "myplugin" }
func (p *MyPlugin) ProtocolVersion() int      { return shared.ProtocolVersion }

func (p *MyPlugin) Configure(cfg shared.AppConfig) error {
	// cfg.PluginConfig 是本插件的配置桶（json.RawMessage），按需解析
	return nil
}
func (p *MyPlugin) OnConfigChanged(cfg shared.AppConfig) error { return nil }
func (p *MyPlugin) Shutdown() error                           { return nil }

func (p *MyPlugin) DesiredUI() (shared.DesiredUI, error) {
	return shared.DesiredUI{
		TrayItems: []shared.TrayItem{{Label: "我的菜单项"}},
		Routes:    []shared.Route{{Method: "GET", Path: "/api/mine"}},
	}, nil
}
func (p *MyPlugin) ConfigSchema() (shared.ConfigSchema, error) {
	return shared.ConfigSchema{
		Name: "myplugin", Title: "我的插件",
		Fields: []shared.Field{{Key: "x", Label: "X", Type: "text"}},
	}, nil
}
func (p *MyPlugin) Handle(routeID string, req shared.Request) (shared.Response, error) {
	return shared.Response{StatusCode: 200, Body: []byte("ok")}, nil
}
func (p *MyPlugin) OnTrayClick(itemID string) error { return nil }

func main() {
	p := &MyPlugin{}
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: shared.HandshakeConfig,
		Plugins: map[string]plugin.Plugin{"plugin": &shared.PluginWrapper{Impl: p}},
	})
}
```

要点：

- 宿主只认 `shared.Plugin` 接口；插件与宿主都只 import `shared`，互不依赖。
- 配置通过 `Configure` 推送（仅本插件桶），插件不读盘、不拥有配置文件。
- UI 用 `DesiredUI()` 声明（宿主拉取），不要反向回调宿主。
- `ProtocolVersion()` 必须与宿主一致，否则拒绝加载。
- 构建产物放到宿主同目录 `plugins/<name>.exe`。

## 测试

```bash
go vet ./...
go test -count=1 ./...
```

覆盖：UUID 生成、URL 解析、配置读写与默认值、配置迁移、上报 payload、错误分类、HTTP 接口、
插件加载与 RPC（含 `Handle`/`DesiredUI`/`ConfigSchema`）、托盘图标生成。

## 资源占用

- 单文件约 10 MB（宿主）；插件更小。
- 常驻：宿主 1 托盘 + 1 HTTP 服务（空闲近 0 CPU）；reporter 插件 1 上报循环 + 1 MQTT（若启用）。
- 配置写盘采用「临时文件 + rename」原子写入。
