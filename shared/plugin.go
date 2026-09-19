// Package shared 定义宿主与插件之间的通用契约：接口、握手配置、跨进程传输类型，
// 以及 go-plugin 的 RPC 包装（Server/Client）。宿主与插件都只 import 本包，
// 互不 import 对方，实现依赖倒置。
package shared

import (
	"encoding/json"
	"net/rpc"
	"strings"
	"time"

	"github.com/hashicorp/go-plugin"
)

// ProtocolVersion 是宿主与插件之间的协议版本，必须两端一致。任何接口变更都应递增。
const ProtocolVersion = 1

// HandshakeConfig 是 go-plugin 握手配置（Magic Cookie + 协议版本）。
var HandshakeConfig = plugin.HandshakeConfig{
	MagicCookieKey:   "UFS_NODE_PLUGIN",
	MagicCookieValue: "ufs-node",
	ProtocolVersion:  ProtocolVersion,
}

// ---- 跨进程传输类型 ----

// Identity 是节点的全局身份，所有插件都需要。
type Identity struct {
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// AppConfig 是宿主推给插件的配置：全局身份 + 仅本插件自己的配置桶（json.RawMessage）。
// 只传本插件桶以隔离其他插件的密钥。
type AppConfig struct {
	Identity     Identity        `json:"identity"`
	PluginConfig json.RawMessage `json:"plugin_config"`
}

// RemoteStorageConfig 描述如何连接 RemoteStorage 服务器（标准协议，Bearer Token 鉴权）。
type RemoteStorageConfig struct {
	Server       string `json:"server"`
	User         string `json:"user"`
	Token        string `json:"token"`
	Scope        string `json:"scope"`
	PathTemplate string `json:"path_template"`
}

// ResolveURL 根据 server + path_template 计算 PUT 目标 URL，替换 {user}/{uuid} 占位符。
func (c RemoteStorageConfig) ResolveURL(uuid string) string {
	tmpl := c.PathTemplate
	if strings.TrimSpace(tmpl) == "" {
		tmpl = "/ufs-nodes/{uuid}.json"
	}
	repl := strings.NewReplacer("{user}", c.User, "{uuid}", uuid)
	path := repl.Replace(tmpl)
	base := strings.TrimRight(c.Server, "/")
	return base + path
}

// ReportConfig 描述上报行为。
type ReportConfig struct {
	IntervalMinutes int  `json:"interval_minutes"`
	ExtraInfo       bool `json:"extra_info"`
}

// MQTTConfig 描述 MQTT 远程命令通道配置。
type MQTTConfig struct {
	Enabled  bool   `json:"enabled"`
	Broker   string `json:"broker"`
	Topic    string `json:"topic"`
	Username string `json:"username"`
	Password string `json:"password"`
	Secret   string `json:"secret"`
	ClientID string `json:"client_id"`
}

// ReporterConfig 是 reporter 插件配置桶的结构（对应 config.json 的 plugins["reporter"]）。
type ReporterConfig struct {
	RemoteStorage RemoteStorageConfig `json:"remotestorage"`
	Report        ReportConfig        `json:"report"`
	MQTT          MQTTConfig          `json:"mqtt"`
}

// ---- UI / schema / RPC 传输类型 ----

// TrayItem 是插件希望宿主为其添加的托盘菜单项。
type TrayItem struct {
	Label   string `json:"label"`
	Tooltip string `json:"tooltip"`
}

// Route 是插件希望宿主为其挂载的 HTTP 路由。
type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// DesiredUI 是插件在 Configure 后声明想要的 UI（菜单项 + 路由）。宿主拉取，不反向回调。
type DesiredUI struct {
	TrayItems []TrayItem `json:"tray_items"`
	Routes    []Route    `json:"routes"`
}

// Request 是宿主转发给插件的 HTTP 请求。
type Request struct {
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Header map[string]string `json:"header"`
	Body   []byte            `json:"body"`
}

// Response 是插件处理请求后返回给宿主的 HTTP 响应。
type Response struct {
	StatusCode int               `json:"status_code"`
	Header     map[string]string `json:"header"`
	Body       []byte            `json:"body"`
}

// ConfigSchema 描述插件需要的配置字段，宿主据此通用渲染配置页。
type ConfigSchema struct {
	Name   string  `json:"name"`
	Title  string  `json:"title"`
	Fields []Field `json:"fields"`
}

// Field 是单个配置字段描述；Fields 支持嵌套（对象），Items 支持数组（未来扩展）。
type Field struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"` // "text"|"password"|"number"|"bool"|"select"
	Hint    string   `json:"hint,omitempty"`
	Options []string `json:"options,omitempty"` // select 用
	Fields  []Field  `json:"fields,omitempty"`  // 嵌套对象
}

// ReportResult 是精简的上报状态（供 /api/status 返回）。
type ReportResult struct {
	LastAttempt time.Time `json:"last_attempt"`
	LastSuccess bool      `json:"last_success"`
	LastError   string    `json:"last_error,omitempty"`
}

// ---- Plugin 接口（纯单向 RPC：宿主调插件）----

type Plugin interface {
	Name() string
	ProtocolVersion() int
	Configure(cfg AppConfig) error
	OnConfigChanged(cfg AppConfig) error
	Shutdown() error
	DesiredUI() (DesiredUI, error)
	ConfigSchema() (ConfigSchema, error)
	Handle(routeID string, req Request) (Response, error)
	OnTrayClick(itemID string) error
}

// ---- go-plugin RPC 包装 ----

// PluginWrapper 实现 plugin.Plugin，供插件进程 plugin.Serve 使用。
type PluginWrapper struct {
	plugin.Plugin
	Impl Plugin
}

func (w *PluginWrapper) Server(*plugin.MuxBroker) (interface{}, error) {
	return &PluginRPCServer{Impl: w.Impl}, nil
}

func (w *PluginWrapper) Client(_ *plugin.MuxBroker, c *rpc.Client) (interface{}, error) {
	return &PluginRPC{client: c}, nil
}

// PluginRPCServer 是插件侧 RPC 服务包装，方法名对应 "Plugin.<Method>"。
type PluginRPCServer struct{ Impl Plugin }

type HandleArgs struct {
	RouteID string
	Req     Request
}
type TrayClickArgs struct{ ItemID string }

func (s *PluginRPCServer) Name(_ *struct{}, resp *string) error              { *resp = s.Impl.Name(); return nil }
func (s *PluginRPCServer) ProtocolVersion(_ *struct{}, resp *int) error      { *resp = s.Impl.ProtocolVersion(); return nil }
func (s *PluginRPCServer) Configure(args *AppConfig, _ *struct{}) error      { return s.Impl.Configure(*args) }
func (s *PluginRPCServer) OnConfigChanged(args *AppConfig, _ *struct{}) error { return s.Impl.OnConfigChanged(*args) }
func (s *PluginRPCServer) Shutdown(_ *struct{}, _ *struct{}) error           { return s.Impl.Shutdown() }
func (s *PluginRPCServer) DesiredUI(_ *struct{}, resp *DesiredUI) error {
	v, err := s.Impl.DesiredUI()
	*resp = v
	return err
}
func (s *PluginRPCServer) ConfigSchema(_ *struct{}, resp *ConfigSchema) error {
	v, err := s.Impl.ConfigSchema()
	*resp = v
	return err
}
func (s *PluginRPCServer) Handle(args *HandleArgs, resp *Response) error {
	v, err := s.Impl.Handle(args.RouteID, args.Req)
	*resp = v
	return err
}
func (s *PluginRPCServer) OnTrayClick(args *TrayClickArgs, _ *struct{}) error {
	return s.Impl.OnTrayClick(args.ItemID)
}

// PluginRPC 是宿主侧 RPC 客户端代理，实现 Plugin 接口（方法转发到插件进程）。
type PluginRPC struct{ client *rpc.Client }

func (p *PluginRPC) Name() string {
	var r string
	_ = p.client.Call("Plugin.Name", &struct{}{}, &r)
	return r
}
func (p *PluginRPC) ProtocolVersion() int {
	var r int
	_ = p.client.Call("Plugin.ProtocolVersion", &struct{}{}, &r)
	return r
}
func (p *PluginRPC) Configure(cfg AppConfig) error { return p.client.Call("Plugin.Configure", &cfg, &struct{}{}) }
func (p *PluginRPC) OnConfigChanged(cfg AppConfig) error {
	return p.client.Call("Plugin.OnConfigChanged", &cfg, &struct{}{})
}
func (p *PluginRPC) Shutdown() error { return p.client.Call("Plugin.Shutdown", &struct{}{}, &struct{}{}) }
func (p *PluginRPC) DesiredUI() (DesiredUI, error) {
	var r DesiredUI
	err := p.client.Call("Plugin.DesiredUI", &struct{}{}, &r)
	return r, err
}
func (p *PluginRPC) ConfigSchema() (ConfigSchema, error) {
	var r ConfigSchema
	err := p.client.Call("Plugin.ConfigSchema", &struct{}{}, &r)
	return r, err
}
func (p *PluginRPC) Handle(routeID string, req Request) (Response, error) {
	var r Response
	err := p.client.Call("Plugin.Handle", &HandleArgs{routeID, req}, &r)
	return r, err
}
func (p *PluginRPC) OnTrayClick(itemID string) error {
	return p.client.Call("Plugin.OnTrayClick", &TrayClickArgs{itemID}, &struct{}{})
}
