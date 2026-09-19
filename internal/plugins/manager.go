// Package plugins 是宿主侧的插件管理器：扫描插件目录、加载（go-plugin 子进程）、
// 比对协议版本、推送配置、收集插件声明的 UI（菜单/路由）、广播配置变更、优雅关闭。
package plugins

import (
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-plugin"
	"go-daemon/shared"
)

// Manager 管理所有已加载插件。onTray/onRoute 由宿主提供，用于把插件声明的
// UI 真正挂到 systray / HTTP 服务上。
type Manager struct {
	mu      sync.Mutex
	entries map[string]*entry
	onTray  func(itemID string, item shared.TrayItem, p shared.Plugin)
	onRoute func(routeID string, rt shared.Route, p shared.Plugin)
	dir     string
}

type entry struct {
	name   string
	client *plugin.Client
	plugin shared.Plugin
}

// New 创建管理器。dir 为插件目录；onTray/onRoute 为宿主回调。
func New(dir string, onTray func(string, shared.TrayItem, shared.Plugin), onRoute func(string, shared.Route, shared.Plugin)) *Manager {
	return &Manager{
		entries: map[string]*entry{},
		onTray:  onTray,
		onRoute: onRoute,
		dir:     dir,
	}
}

// LoadAll 扫描 dir 下所有可执行文件，对每个在 plugins 配置里有对应桶的插件进行加载。
func (m *Manager) LoadAll(plugins map[string]json.RawMessage, identity shared.Identity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	files, err := os.ReadDir(m.dir)
	if err != nil {
		log.Printf("插件目录读取失败 %s: %v", m.dir, err)
		return
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		base := strings.TrimSuffix(name, suffix)
		bucket, ok := plugins[base]
		if !ok {
			log.Printf("插件 %s 无对应配置桶，跳过", base)
			continue
		}
		m.loadOne(base, filepath.Join(m.dir, name), bucket, identity)
	}
}

func (m *Manager) loadOne(name, path string, bucket json.RawMessage, identity shared.Identity) {
	cmd := exec.Command(path)
	suppressConsole(cmd)
	cmd.Env = append(os.Environ(), "UFS_PARENT_PID="+strconv.Itoa(os.Getpid()))
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig: shared.HandshakeConfig,
		Plugins:         map[string]plugin.Plugin{"plugin": &shared.PluginWrapper{}},
		Cmd:             cmd,
	})
	rpcClient, err := client.Client()
	if err != nil {
		log.Printf("插件 %s 连接失败: %v", name, err)
		client.Kill()
		return
	}
	raw, err := rpcClient.Dispense("plugin")
	if err != nil {
		log.Printf("插件 %s Dispense 失败: %v", name, err)
		client.Kill()
		return
	}
	p, ok := raw.(shared.Plugin)
	if !ok {
		log.Printf("插件 %s 未实现 shared.Plugin", name)
		client.Kill()
		return
	}
	if p.ProtocolVersion() != shared.ProtocolVersion {
		log.Printf("插件 %s 协议版本不匹配（插件 %d / 宿主 %d）", name, p.ProtocolVersion(), shared.ProtocolVersion)
		client.Kill()
		return
	}
	appCfg := shared.AppConfig{Identity: identity, PluginConfig: bucket}
	if err := p.Configure(appCfg); err != nil {
		log.Printf("插件 %s Configure 失败: %v", name, err)
		client.Kill()
		return
	}
	if ui, err := p.DesiredUI(); err != nil {
		log.Printf("插件 %s DesiredUI 失败: %v", name, err)
	} else {
		for i, item := range ui.TrayItems {
			id := name + "#t" + strconv.Itoa(i)
			if m.onTray != nil {
				m.onTray(id, item, p)
			}
		}
		for i, rt := range ui.Routes {
			id := name + "#r" + strconv.Itoa(i)
			if m.onRoute != nil {
				m.onRoute(id, rt, p)
			}
		}
	}
	m.entries[name] = &entry{name: name, client: client, plugin: p}
	go func(n string, c *plugin.Client) {
		for {
			if c.Exited() {
				log.Printf("插件 %s 已退出", n)
				return
			}
			time.Sleep(2 * time.Second)
		}
	}(name, client)
	log.Printf("插件 %s 加载成功", name)
}

// ApplyConfig 广播配置变更给所有已加载插件。
func (m *Manager) ApplyConfig(plugins map[string]json.RawMessage, identity shared.Identity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, e := range m.entries {
		bucket, ok := plugins[name]
		if !ok {
			continue
		}
		if err := e.plugin.OnConfigChanged(shared.AppConfig{Identity: identity, PluginConfig: bucket}); err != nil {
			log.Printf("插件 %s OnConfigChanged 失败: %v", name, err)
		}
	}
}

// ShutdownAll 关闭所有插件并终止子进程。
func (m *Manager) ShutdownAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, e := range m.entries {
		if err := e.plugin.Shutdown(); err != nil {
			log.Printf("插件 %s Shutdown 失败: %v", name, err)
		}
		e.client.Kill()
	}
	m.entries = map[string]*entry{}
}

// Schemas 返回各插件的配置 schema（供宿主渲染配置页）。
func (m *Manager) Schemas() map[string]shared.ConfigSchema {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]shared.ConfigSchema{}
	for name, e := range m.entries {
		if s, err := e.plugin.ConfigSchema(); err == nil {
			out[name] = s
		}
	}
	return out
}

// Plugin 按名返回已加载插件（用于转发点击/请求）。
func (m *Manager) Plugin(name string) (shared.Plugin, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[name]
	if !ok {
		return nil, false
	}
	return e.plugin, true
}
