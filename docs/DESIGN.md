# UFS Node — 设计文档

> 配套需求见 [REQUIREMENTS.md](./REQUIREMENTS.md)。

## 1. 架构总览

```
┌─────────────────────────── 宿主 (package main) ───────────────────────────┐
│  config.json (唯一真相源) │ tray 壳 │ HTTP 壳 │ App.Quit/ApplyConfig         │
│                         │            │                                     │
│                    internal/plugins.Manager  ── Dispense ──┐               │
└───────────────────────────┬──────────────────────────────┼──────────────┘
                              │ go-plugin (net/rpc, 单向)    │
                Configure / OnConfigChanged / Handle / OnTrayClick / Shutdown / DesiredUI / ConfigSchema / ProtocolVersion
                              │                              │
┌─────────────────────────────┴──────────────┐   ┌──────────┴───────────────┐
│  plugins/reporter.exe (子进程)               │   │ 未来任意 plugins/<name>.exe │
│  上报 + MQTT 命令通道（shared.Plugin 实现）   │   │ 同接口，宿主零改动          │
└────────────────────────────────────────────┘   └───────────────────────────┘

shared 包：接口 + 握手 + 传输类型（宿主与插件都只 import 它，互不 import 对方）
```

设计要点：**宿主只认识 `shared.Plugin` 接口，不认识 reporter 的具体类型**。所有"宿主触发点"
（启动、退出、配置变更、点击、请求）都通过接口驱动插件。

## 2. 目录结构

```
shared/plugin.go          # Plugin 接口、HandshakeConfig、传输类型、go-plugin RPC 包装
internal/plugins/manager.go # 插件管理器：扫描/加载/版本校验/配置推送/UI 收集/关闭
plugin/reporter/          # reporter 插件（独立 main，实现 shared.Plugin）
  ├ main.go               # 接口实现 + 上报循环 + MQTT 通道
  ├ crypto.go             # AES（OpenSSL/CryptoJS 兼容）加解密
  ├ parent_windows.go     # 父进程死亡看护（Windows）
  └ parent_unix.go        # 父进程死亡看护（Unix）
config.go / app.go / httpserver*.go / tray_*.go / main.go  # 宿主壳
```

## 3. 插件接口（shared.Plugin）

```go
type Plugin interface {
    Name() string
    ProtocolVersion() int
    Configure(cfg AppConfig) error
    OnConfigChanged(cfg AppConfig) error
    Shutdown() error
    DesiredUI() (DesiredUI, error)          // 宿主问：要挂什么菜单/路由
    ConfigSchema() (ConfigSchema, error)    // 宿主问：要哪些配置字段
    Handle(routeID string, req Request) (Response, error) // 宿主转发 HTTP 请求
    OnTrayClick(itemID string) error        // 宿主转发菜单点击
}
```

RPC 方向**只有"宿主→插件"一种**（net/rpc 原生最稳）。UI 注册采用"宿主拉取 `DesiredUI()`"
而非"插件回调宿主"，彻底避开反向 RPC。go-plugin 把 `Plugin` 方法包装为 `Plugin.*` RPC 服务，
参数/返回必须是导出类型（`HandleArgs`/`TrayClickArgs` 已导出）。

## 4. 传输类型

- `AppConfig{ Identity Identity; PluginConfig json.RawMessage }`：宿主只给本插件自己的桶。
- `Identity{ UUID, Name, Version }`：全局身份，所有插件都需要。
- `ReporterConfig{ RemoteStorage, Report, MQTT }`：reporter 桶的反序列化结构（`shared` 内）。
- `DesiredUI{ TrayItems, Routes }`、`ConfigSchema{ Name, Title, Fields }`、`Request`/`Response`。

## 5. 配置模型：单一真相源 + 每插件桶 + Schema 驱动

- 宿主 `Config.Plugins map[string]json.RawMessage` 是每插件一个桶，按插件名索引。
- 宿主 `Configure` 推送 `AppConfig{PluginConfig: cfg.Plugins[name]}`（仅该插件的桶）。
- 配置页 `GET /api/config` 返回 `config + schemas`；保存时按 `ConfigSchema` 字段路径重建嵌套桶。
- 旧版顶层 `remotestorage.*`/`report.*`/`mqtt.*` 在 `ensureConfig` 中自动迁移进 `plugins.reporter`。

## 6. 生命周期与数据流

1. 启动：`App.Start` → `manager.LoadAll(dir, identity)` → 对每个可执行文件 `NewClient`+`Dispense`，
   比对 `ProtocolVersion`，调 `Configure(bucket)`，再 `DesiredUI()` 收集菜单/路由交给宿主注册。
2. 配置变更：`POST /api/config` → `App.ApplyConfig` → `manager.ApplyConfig` → 各插件 `OnConfigChanged`。
3. 菜单点击：宿主 `systray` 点击 → `plugin.OnTrayClick(itemID)`（插件忽略具体 id）。
4. HTTP 请求：宿主把插件声明的路由转发 → `plugin.Handle(routeID, req)` → 返回 `Response`。
5. 退出：`App.Quit` → `plugin.Shutdown()` → `client.Kill()`。

## 7. 关键设计决策与理由

| 决策 | 理由 |
|------|------|
| 路 B（插件自声明 UI，宿主拉取 `DesiredUI`） | 避免 net/rpc 反向调用（MuxBroker 难维护，Terraform 因此换 gRPC）；单向 RPC 最稳 |
| 配置走"每插件桶"+`json.RawMessage` | 宿主不 import 插件类型，避免循环依赖；与 Vault/Terraform 一致 |
| `ConfigSchema` 驱动配置页 | 宿主不硬编码插件字段；通用渲染 + 统一 UX |
| 协议版本 `ProtocolVersion` 校验 | 插件接口演进时老插件被清晰拒绝，而非运行时 gob 炸 |
| MQTT 进 reporter 插件 | 远程命令与上报同生命周期、共享配置；配置页 MQTT 段由 schema 动态渲染 |
| `UFS_PARENT_PID` + 看护 goroutine | 宿主被强杀时插件自动退出，避免孤儿进程 |
| 桶隔离（只传本插件配置） | 插件间密钥不互见 |

## 8. 错误处理与上线约定

- 上报失败分 `network` / `auth` / `server` / `invalid` 四类（`UploadError.Kind`），网络未通时退避重试。
- 插件加载失败仅记日志并跳过该插件，**不阻塞宿主**。
- 插件进程异常退出：Manager 的 `Exited()` 轮询会记录日志（后续可加自动重启）。

## 9. 可后续迭代

以下为本次未实现、但架构已预留扩展点的后续项（按优先级）：

1. **嵌套/数组型配置字段**：`ConfigSchema.Field` 已留 `Fields`（对象嵌套）与 `Items`（数组）字段，
   配置页重建逻辑可扩展支持复杂结构。
2. **校验错误定位到字段**：为 `OnConfigChanged` 增加返回字段路径（如 `plugins.reporter.remotestorage.server`），
   配置页可精确高亮出错控件，而非笼统 400。
3. **插件热升级 / 热加载**：监听 `plugins/` 目录变化，对变更插件 `client.Kill()` 后重新 `Dispense`，
   无需重启宿主。
4. **插件自动重启与健康探针**：当前仅 `Exited()` 轮询记日志；可加"崩溃 N 次内自动重启"与心跳上报。
5. **插件日志回传宿主**：插件 stdout/stderr 经 go-plugin 的 `ReattachConfig` / 标准流转发到宿主日志，
   便于排查（当前插件日志只在自身进程可见）。
6. **gRPC 替代 net/rpc**：若出现真正的"宿主↔插件双向流"需求（如事件订阅），迁移到 go-plugin gRPC，
   借 `MuxBroker` 实现双向流（接口不变，仅包装层切换）。
7. **多插件同名路由冲突**：当前同路径后者覆盖；可加前缀/优先级消解（如 `plugins.reporter` 路由加 `/p/reporter` 前缀）。
8. **插件最小权限沙箱**：若插件来源不可全信，可在 `exec.Cmd` 上叠加 Windows Job Object /
   Linux seccomp 限制网络/文件范围。
9. **远程配置下发**：由插件主动 `Pull` 而非仅靠宿主 `Push`（适合中心化管控场景）。
10. **签名校验插件二进制**：加载前校验 `plugins/<name>.exe` 签名/哈希，防止未授权插件被加载。
