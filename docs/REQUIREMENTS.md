# UFS Node — 需求文档

> 本文档描述 UFS Node 的功能性与非功能性需求。配套设计见 [DESIGN.md](./DESIGN.md)。

## 1. 背景与目标

UFS Node 是一个常驻本机（主要面向 Windows）的上报代理：按配置间隔把节点状态上报到兼容
RemoteStorage 协议的服务器，并通过本地 HTTP 页面 + REST API 提供查看/配置。

核心目标：**把"上报到 RemoteStorage"以及"被远程命令控制（MQTT）"等业务能力，与宿主壳解耦**，
使其成为可插拔的插件，从而支持后续在不改动宿主的前提下新增/替换插件（如日志采集、健康探针等）。

## 2. 功能需求

### 2.1 宿主壳（package main）

- 持有唯一配置真相源 `config.json`，提供 HTTP 配置页（`GET /`）与 REST API。
- 仅提供"壳"能力：系统托盘、本地 HTTP 服务、插件管理、开机自启；**自身不再实现上报/MQTT**。
- 启动、退出、配置变更、手动触发等宿主事件，通过插件接口驱动已加载的插件。

### 2.2 插件机制

- 插件为独立子进程（go-plugin），宿主按 `plugins/` 目录加载。
- 任何插件必须满足 `shared.Plugin` 接口（见设计文档）。
- 宿主与插件**只通过 `shared` 包交互**，互不 import 对方（依赖倒置）。
- 宿主在加载时校验协议版本（`ProtocolVersion`），不匹配直接拒绝。
- 宿主为插件提供父进程死亡看护所需的 `UFS_PARENT_PID` 环境变量。

### 2.3 reporter 插件（首个插件，含 MQTT）

- 接收宿主推送的配置（仅自己的桶 `plugins.reporter`），实现：
  - 周期性/手动上报节点状态到 RemoteStorage（读-合并-写回，含命令 inbox 执行）。
  - MQTT 远程命令通道（订阅主题、AES 解密、本地执行、加密回执）。
- 通过 `DesiredUI()` 声明托盘菜单项（如"立即上报"）与 HTTP 路由（`POST /api/update`、`GET /api/status`）。
- 通过 `ConfigSchema()` 声明它需要的配置字段，供宿主配置页动态渲染。

### 2.4 配置

- 单一真相源：`config.json`。插件配置以"每插件一个桶"`plugins["<name>"]` 承载（`json.RawMessage`），宿主只搬运不解析。
- 全局身份（`uuid`/`name`/`version`）由宿主统一下发（`AppConfig.Identity`）。
- 配置页按插件自报的 `ConfigSchema` 通用渲染，宿主不硬编码任何插件字段语义。
- 旧版顶层 `remotestorage.*` / `report.*` / `mqtt.*` 字段在被读取时自动迁移进 `plugins.reporter` 桶（向后兼容）。

### 2.5 安全

- 远程命令默认禁用；启用需显式配置 broker 与 AES 密钥。
- MQTT 消息必须经 AES（CryptoJS/OpenSSL 兼容）解密；命令在本地以受控上下文（`context`，5 分钟超时，宿主退出即取消）执行。
- 插件配置桶隔离：宿主 `Configure` 只传本插件自己的桶，插件看不到其他插件配置。

### 2.6 协议与版本

- 通信使用 go-plugin net/rpc；握手含 Magic Cookie + `ProtocolVersion=1`。
- 插件实现 `ProtocolVersion() int`，宿主在 Dispense 前比对，不一致拒绝加载。

## 3. 非功能需求

- **解耦**：宿主不依赖任何业务字段；新增插件零改动宿主代码（仅放二进制进 `plugins/`）。
- **资源**：空闲近零 CPU；仅在定时/手动/请求时发起网络。
- **跨平台**：纯 Go 无 CGO；宿主可在 Windows/Linux 构建（headless 标签用于无托盘环境）。
- **安全**：远程命令受密钥保护；插件进程在父死后自动退出（避免孤儿）。

## 4. 约束与假设

- 插件是可信本地二进制（与宿主同源构建），不做完整沙箱。
- 本地 HTTP 仅绑定 `127.0.0.1`，外部不可直接访问。
- 配置写盘采用"临时文件 + rename"原子写入。

## 5. 验收标准

- 宿主启动后能发现并加载 `plugins/reporter.exe`，插件上报成功、MQTT（若启用）可收发。
- 配置页正确渲染 reporter 的全部字段；修改保存后插件即时/下次生效。
- 协议版本不匹配的插件被拒绝加载并给出清晰错误。
- `go vet ./...`、`go test ./...` 全绿。
