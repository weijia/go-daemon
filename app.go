package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// ReportResult 是 /api/status 返回的精简上报状态。
type ReportResult struct {
	LastAttempt time.Time `json:"last_attempt"`
	LastSuccess bool      `json:"last_success"`
	LastError   string    `json:"last_error,omitempty"`
}

// ReportState 记录最近一次上报结果，并发安全。
type ReportState struct {
	mu          sync.RWMutex
	LastAttempt time.Time
	LastSuccess bool
	LastError   string
}

func (r *ReportState) Set(success bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.LastAttempt = time.Now()
	r.LastSuccess = success
	if err != nil {
		r.LastError = err.Error()
	} else {
		r.LastError = ""
	}
}

func (r *ReportState) Snapshot() ReportResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return ReportResult{
		LastAttempt: r.LastAttempt,
		LastSuccess: r.LastSuccess,
		LastError:   r.LastError,
	}
}

// App 是程序的中心状态：持有配置、上报状态、HTTP 服务与定时上报循环。
type App struct {
	cfgPath   string
	mu        sync.RWMutex
	cfg       Config
	client    *http.Client
	state     ReportState
	httpMu    sync.Mutex
	httpSrv   *http.Server
	retrigger chan struct{}
	quit      chan struct{}
	quitOnce  sync.Once
	executed  sync.Map // 已执行命令的 cmd_id 集合，保证 inbox 命令幂等不重复执行

	mqttMu  sync.Mutex
	mqttCli mqtt.Client // MQTT 远程命令通道连接（nil 表示未连接）
}

// NewApp 加载或生成配置，并构造 App。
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
	app := &App{
		cfgPath:   cfgPath,
		cfg:       cfg,
		client:    newSafeClient(10 * time.Second),
		retrigger: make(chan struct{}, 1),
		quit:      make(chan struct{}),
	}
	app.applyAutostart()
	return app, nil
}

// applyAutostart 将当前配置中的 autostart 状态同步到系统（如 Windows 注册表 Run 项）。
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

func (a *App) interval() time.Duration {
	a.mu.RLock()
	m := a.cfg.Report.IntervalMinutes
	a.mu.RUnlock()
	if m <= 0 {
		m = 15
	}
	return time.Duration(m) * time.Minute
}

// UploadNow 立即上报一次，并记录结果。
func (a *App) UploadNow() error {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	err := Sync(cfg, a.client, &a.executed)
	a.state.Set(err == nil, err)
	if err != nil {
		log.Printf("上报失败: %v", err)
	}
	return err
}

// ApplyConfig 校验、持久化新配置，并重启定时上报（间隔变化时）；若监听地址变化则优雅重启 HTTP 服务。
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

	// 同步开机自启状态（如 Windows 注册表）
	a.applyAutostart()

	// 触发定时循环以应用新的间隔
	select {
	case a.retrigger <- struct{}{}:
	default:
	}

	if newCfg.HTTP.Listen != oldListen {
		a.restartHTTP()
	}

	// 根据最新配置（重）连接 MQTT 远程命令通道（异步，避免阻塞保存响应）
	go a.syncMQTT()
	return nil
}

// reportLoop 启动即上报一次（网络未通则等待），之后按配置间隔循环上报。
func (a *App) reportLoop() {
	a.uploadUntilOK()
	for {
		timer := time.NewTimer(a.interval())
		select {
		case <-a.quit:
			timer.Stop()
			return
		case <-a.retrigger:
			timer.Stop()
			continue
		case <-timer.C:
			a.uploadUntilOK()
		}
	}
}

// uploadUntilOK 尝试上报；若因网络未连通失败，则持续退避重试，直到上报成功
// 或收到退出信号。非网络错误（auth/server/invalid）立即返回，不再重试。
// 这样无论是开机/重启瞬间网络尚未就绪，还是运行中网络抖动，都不会丢失上报，
// 网络一恢复即补报。
func (a *App) uploadUntilOK() {
	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second
	for {
		err := a.UploadNow()
		if err == nil {
			return
		}
		var ue *UploadError
		if !errors.As(err, &ue) || ue.Kind != "network" {
			return // 非网络错误无需重试
		}
		select {
		case <-a.quit:
			return
		case <-time.After(backoff):
			log.Printf("网络未连通，%v 后重试上报: %v", backoff, err)
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// setListen 运行期设置 HTTP 监听地址（不持久化），应在 Start 前调用，
// 以避免与 listenHTTP 的启动竞态。用于命令行 -http 参数临时开放外部访问。
func (a *App) setListen(addr string) {
	a.mu.Lock()
	a.cfg.HTTP.Listen = addr
	a.mu.Unlock()
}

// Start 启动上报循环、本地 HTTP 服务，并按配置连接 MQTT 远程命令通道。
func (a *App) Start() {
	go a.reportLoop()
	go a.listenHTTP()
	go a.syncMQTT()
}

// listenHTTP 在配置地址上启动 HTTP 服务。
func (a *App) listenHTTP() {
	a.mu.RLock()
	listen := a.cfg.HTTP.Listen
	a.mu.RUnlock()
	srv := &http.Server{
		Addr:         listen,
		Handler:      a.routes(),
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

// Quit 释放资源：关闭上报循环、MQTT 通道与 HTTP 服务。
func (a *App) Quit() {
	a.quitOnce.Do(func() {
		close(a.quit)
		a.mqttMu.Lock()
		if a.mqttCli != nil {
			a.mqttCli.Disconnect(250)
			a.mqttCli = nil
		}
		a.mqttMu.Unlock()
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
