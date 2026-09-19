package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"go-daemon/internal/plugins"
	"go-daemon/shared"
)

// App 是程序的中心状态：持配置、HTTP 服务、插件管理器。
// 上报与远程命令已解耦到 reporter 插件，App 只通过插件管理器交互。
type App struct {
	cfgPath string
	mu      sync.RWMutex
	cfg     Config
	httpMu  sync.Mutex
	httpSrv *http.Server
	quit    chan struct{}
	quitOnce sync.Once

	plugins   *plugins.Manager
	identity  shared.Identity
	trayMu    sync.Mutex
	trayItems map[string]trayReg
	routeMu   sync.Mutex
	routes    map[string]routeEntry
}

type routeEntry struct {
	p  shared.Plugin
	rt shared.Route
}

type trayReg struct {
	item shared.TrayItem
	p    shared.Plugin
}

// NewApp 加载或生成配置，并构造 App（含插件管理器）。
func NewApp(cfgPath string) (*App, error) {
	cfg, created, err := ensureConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	if created {
		if err := SaveConfig(cfgPath, cfg); err != nil {
			return nil, err
		}
	}
	a := &App{
		cfgPath:  cfgPath,
		cfg:      cfg,
		quit:     make(chan struct{}),
		trayItems: map[string]trayReg{},
		routes:    map[string]routeEntry{},
	}
	a.identity = shared.Identity{UUID: cfg.UUID, Name: cfg.Name, Version: version}
	a.applyAutostart()
	a.plugins = plugins.New(pluginsDir(), a.registerTray, a.registerRoute)
	return a, nil
}

func (a *App) registerTray(itemID string, item shared.TrayItem, p shared.Plugin) {
	a.trayMu.Lock()
	a.trayItems[itemID] = trayReg{item: item, p: p}
	a.trayMu.Unlock()
	log.Printf("插件声明托盘菜单: %s", item.Label)
}

func (a *App) registerRoute(routeID string, rt shared.Route, p shared.Plugin) {
	a.routeMu.Lock()
	a.routes[routeID] = routeEntry{p: p, rt: rt}
	a.routeMu.Unlock()
	log.Printf("插件声明路由: %s %s", rt.Method, rt.Path)
}

// applyAutostart 将当前配置中的 autostart 状态同步到系统。
func (a *App) applyAutostart() {
	a.mu.RLock()
	enabled := a.cfg.Autostart
	a.mu.RUnlock()
	if err := SetAutostart(enabled); err != nil {
		log.Printf("设置开机自启失败: %v", err)
	}
}

// Config 返回当前配置的副本。
func (a *App) Config() Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

// ApplyConfig 校验、持久化新配置，重启 HTTP（若监听变化），并广播给插件。
func (a *App) ApplyConfig(newCfg Config) error {
	if err := newCfg.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	oldListen := a.cfg.HTTP.Listen
	a.cfg = newCfg
	a.mu.Unlock()
	if err := SaveConfig(a.cfgPath, newCfg); err != nil {
		return err
	}
	a.applyAutostart()
	if newCfg.HTTP.Listen != oldListen {
		a.restartHTTP()
	}
	a.plugins.ApplyConfig(newCfg.Plugins, a.identity)
	return nil
}

// setListen 运行期设置 HTTP 监听地址（不持久化），应在 Start 前调用。
func (a *App) setListen(addr string) {
	a.mu.Lock()
	a.cfg.HTTP.Listen = addr
	a.mu.Unlock()
}

// Start 加载插件并启动本地 HTTP 服务。
func (a *App) Start() {
	a.plugins.LoadAll(a.Config().Plugins, a.identity)
	go a.listenHTTP()
}

// listenHTTP 在配置地址上启动 HTTP 服务（基础路由 + 插件动态路由）。
func (a *App) listenHTTP() {
	a.mu.RLock()
	listen := a.cfg.HTTP.Listen
	a.mu.RUnlock()
	srv := &http.Server{
		Addr:         listen,
		Handler:      a.buildRoutes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	a.httpMu.Lock()
	a.httpSrv = srv
	a.httpMu.Unlock()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("HTTP 服务错误: %v", err)
	}
}

// restartHTTP 优雅关闭当前 HTTP 服务并以最新配置重启。
func (a *App) restartHTTP() {
	a.httpMu.Lock()
	old := a.httpSrv
	a.httpMu.Unlock()
	if old != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = old.Shutdown(ctx)
		cancel()
	}
	go a.listenHTTP()
}

// Quit 释放资源：关闭插件、HTTP 服务。
func (a *App) Quit() {
	a.quitOnce.Do(func() {
		close(a.quit)
		a.plugins.ShutdownAll()
		a.httpMu.Lock()
		srv := a.httpSrv
		a.httpMu.Unlock()
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = srv.Shutdown(ctx)
			cancel()
		}
	})
}
