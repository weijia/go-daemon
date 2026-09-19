// Command reporter 是 go-daemon 的"上报 + 远程命令"插件（独立进程）。
// 它实现 shared.Plugin：接收宿主推送的配置、自起上报循环与 MQTT 命令通道、
// 通过 DesiredUI 声明要挂的托盘菜单与 HTTP 路由，并通过 Handle 处理宿主转发的请求。
package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/certifi/gocertifi"
	"github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-plugin"
	"go-daemon/shared"
)

// ---- 上报结果状态（并发安全）----

type ReportResult = shared.ReportResult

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

// ---- 错误分类 ----

type UploadError struct {
	Kind string
	Err  error
}

func (e *UploadError) Error() string { return fmt.Sprintf("%s: %v", e.Kind, e.Err) }
func (e *UploadError) Unwrap() error { return e.Err }

// ---- RemoteStorage 节点结构 ----

type Capability struct {
	ID     string      `json:"id"`
	Type   string      `json:"type,omitempty"`
	Label  string      `json:"label,omitempty"`
	Params interface{} `json:"params,omitempty"`
}

type Command struct {
	CmdID     string      `json:"cmd_id"`
	From      string      `json:"from,omitempty"`
	Action    string      `json:"action"`
	Params    interface{} `json:"params,omitempty"`
	CreatedAt int64       `json:"created_at,omitempty"`
	Status    string      `json:"status"`
	Result    interface{} `json:"result,omitempty"`
	UpdatedAt int64       `json:"updated_at,omitempty"`
}

type NodePayload struct {
	UUID        string        `json:"uuid"`
	Name        string        `json:"name"`
	Status      string        `json:"status"`
	LastAccess  int64         `json:"last_access"`
	Hostname    string        `json:"hostname,omitempty"`
	OS          string        `json:"os,omitempty"`
	Version     string        `json:"version,omitempty"`
	InternalIPs []string      `json:"internal_ips,omitempty"`
	ExternalIP  string        `json:"external_ip,omitempty"`
	Capabilities []Capability `json:"capabilities,omitempty"`
	Inbox       []Command     `json:"inbox,omitempty"`
	MQTT        *shared.MQTTConfig `json:"mqtt,omitempty"`
}

// ---- Reporter 插件主体 ----

type Reporter struct {
	mu       sync.Mutex
	identity shared.Identity
	cfg      shared.ReporterConfig
	client   *http.Client
	state    ReportState
	quit     chan struct{}
	quitOnce sync.Once
	retrigger chan struct{}
	executed  sync.Map
	mqttMu    sync.Mutex
	mqttCli   mqtt.Client
}

// ---- shared.Plugin 实现 ----

func (r *Reporter) Name() string              { return "reporter" }
func (r *Reporter) ProtocolVersion() int      { return shared.ProtocolVersion }

func (r *Reporter) Configure(cfg shared.AppConfig) error {
	var rc shared.ReporterConfig
	if len(cfg.PluginConfig) > 0 {
		if err := json.Unmarshal(cfg.PluginConfig, &rc); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.identity = cfg.Identity
	r.cfg = rc
	r.mu.Unlock()
	r.client = newSafeClient(10 * time.Second)
	r.quit = make(chan struct{})
	r.retrigger = make(chan struct{}, 1)
	go r.reportLoop()
	go r.syncMQTT()
	return nil
}

func (r *Reporter) OnConfigChanged(cfg shared.AppConfig) error {
	var rc shared.ReporterConfig
	if len(cfg.PluginConfig) > 0 {
		if err := json.Unmarshal(cfg.PluginConfig, &rc); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.cfg = rc
	r.mu.Unlock()
	select {
	case r.retrigger <- struct{}{}:
	default:
	}
	go r.syncMQTT()
	return nil
}

func (r *Reporter) Shutdown() error {
	r.quitOnce.Do(func() { close(r.quit) })
	r.mqttMu.Lock()
	if r.mqttCli != nil {
		r.mqttCli.Disconnect(250)
		r.mqttCli = nil
	}
	r.mqttMu.Unlock()
	return nil
}

func (r *Reporter) DesiredUI() (shared.DesiredUI, error) {
	return shared.DesiredUI{
		TrayItems: []shared.TrayItem{{Label: "立即上报", Tooltip: "立即向服务器上报状态"}},
		Routes: []shared.Route{
			{Method: "POST", Path: "/api/update"},
			{Method: "GET", Path: "/api/status"},
		},
	}, nil
}

func (r *Reporter) ConfigSchema() (shared.ConfigSchema, error) {
	return shared.ConfigSchema{
		Name:  "reporter",
		Title: "RemoteStorage 上报",
		Fields: []shared.Field{
			{Key: "remotestorage.server", Label: "服务器地址 Server", Type: "text", Hint: "存储根，含用户名路径"},
			{Key: "remotestorage.user", Label: "用户 User", Type: "text"},
			{Key: "remotestorage.token", Label: "Bearer Token", Type: "password"},
			{Key: "remotestorage.path_template", Label: "路径模板 PathTemplate", Type: "text", Hint: "支持 {user} {uuid}"},
			{Key: "report.interval_minutes", Label: "上报间隔（分钟）", Type: "number"},
			{Key: "report.extra_info", Label: "附带本机基础信息", Type: "bool"},
			{Key: "mqtt.enabled", Label: "启用 MQTT", Type: "bool"},
			{Key: "mqtt.broker", Label: "Broker 地址", Type: "text"},
			{Key: "mqtt.topic", Label: "订阅主题 Topic", Type: "text"},
			{Key: "mqtt.username", Label: "Broker 用户名", Type: "text"},
			{Key: "mqtt.password", Label: "Broker 密码", Type: "password"},
			{Key: "mqtt.secret", Label: "AES 解密密钥", Type: "password"},
			{Key: "mqtt.client_id", Label: "ClientID", Type: "text"},
		},
	}, nil
}

func (r *Reporter) Handle(_ string, req shared.Request) (shared.Response, error) {
	switch req.Path {
	case "/api/update":
		if err := r.UploadNow(); err != nil {
			return jsonResp(map[string]interface{}{"ok": false, "error": err.Error()}, 200)
		}
		return jsonResp(map[string]interface{}{"ok": true}, 200)
	case "/api/status":
		return jsonResp(map[string]interface{}{"status": r.state.Snapshot()}, 200)
	default:
		return shared.Response{StatusCode: 404, Body: []byte("not found")}, nil
	}
}

func (r *Reporter) OnTrayClick(_ string) error {
	return r.UploadNow()
}

func jsonResp(v interface{}, status int) (shared.Response, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return shared.Response{StatusCode: 500}, err
	}
	return shared.Response{StatusCode: status, Header: map[string]string{"Content-Type": "application/json; charset=utf-8"}, Body: b}, nil
}

// ---- 上报循环 ----

func (r *Reporter) interval() time.Duration {
	r.mu.Lock()
	m := r.cfg.Report.IntervalMinutes
	r.mu.Unlock()
	if m <= 0 {
		m = 15
	}
	return time.Duration(m) * time.Minute
}

func (r *Reporter) UploadNow() error {
	r.mu.Lock()
	cfg := r.cfg
	r.mu.Unlock()
	err := r.Sync(cfg)
	r.state.Set(err == nil, err)
	if err != nil {
		log.Printf("上报失败: %v", err)
	}
	return err
}

func (r *Reporter) reportLoop() {
	r.uploadUntilOK()
	timer := time.NewTimer(r.interval())
	for {
		select {
		case <-r.quit:
			timer.Stop()
			return
		case <-r.retrigger:
			timer.Stop()
			r.uploadUntilOK()
			timer.Reset(r.interval())
		case <-timer.C:
			r.uploadUntilOK()
		}
	}
}

func (r *Reporter) uploadUntilOK() {
	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second
	for {
		err := r.UploadNow()
		if err == nil {
			return
		}
		var ue *UploadError
		if !errorsAs(err, &ue) || ue.Kind != "network" {
			return
		}
		select {
		case <-r.quit:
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

// errorsAs 是 errors.As 的本地别名（避免重复 import errors 仅用于此处）。
func errorsAs(err error, target **UploadError) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(*UploadError); ok {
		*target = e
		return true
	}
	return false
}

// buildPayload 依据当前配置构建上报的节点 JSON 结构（不含 inbox）。
func (r *Reporter) buildPayload() NodePayload {
	p := NodePayload{
		UUID:       r.identity.UUID,
		Name:       r.identity.Name,
		Status:     "online",
		LastAccess: time.Now().UnixMilli(),
	}
	if r.cfg.Report.ExtraInfo {
		host, _ := os.Hostname()
		p.Hostname = host
		p.OS = runtime.GOOS
		p.Version = r.identity.Version
		p.InternalIPs = internalIPs()
		p.ExternalIP = externalIP()
	}
	p.Capabilities = localCapabilities()
	if r.cfg.MQTT.Enabled {
		mqtt := r.cfg.MQTT
		p.MQTT = &mqtt
	}
	return p
}

// ---- RemoteStorage 同步（读取-合并-写回）----

func (r *Reporter) Sync(cfg shared.ReporterConfig) error {
	if r.client == nil {
		r.client = newSafeClient(10 * time.Second)
	}
	target := cfg.RemoteStorage.ResolveURL(r.identity.UUID)
	if target == "" {
		return &UploadError{Kind: "invalid", Err: fmt.Errorf("目标 URL 为空")}
	}
	existing, exists, err := fetchNode(r.client, target, cfg.RemoteStorage.Token)
	if err != nil {
		return err
	}
	if !exists {
		existing = NodePayload{}
	}
	merged := r.buildPayload()
	merged.Inbox = existing.Inbox
	toExec := execInbox(&merged, &r.executed)
	body, err := json.Marshal(merged)
	if err != nil {
		return &UploadError{Kind: "invalid", Err: err}
	}
	if err := putNode(r.client, target, cfg.RemoteStorage.Token, body); err != nil {
		return err
	}
	for _, cmd := range toExec {
		mode, _ := cmd.Result.(map[string]interface{})["mode"].(string)
		if err := execPower(mode); err != nil {
			log.Printf("执行电源命令失败 mode=%s: %v", mode, err)
			markCommandFailed(&merged, cmd.CmdID, err)
			if b, e := json.Marshal(merged); e == nil {
				_ = putNode(r.client, target, cfg.RemoteStorage.Token, b)
			}
		}
	}
	return nil
}

func fetchNode(client *http.Client, url, token string) (NodePayload, bool, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return NodePayload{}, false, &UploadError{Kind: "invalid", Err: err}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return NodePayload{}, false, &UploadError{Kind: "network", Err: err}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return NodePayload{}, false, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return NodePayload{}, false, &UploadError{Kind: "auth", Err: fmt.Errorf("服务器返回 %d", resp.StatusCode)}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return NodePayload{}, false, &UploadError{Kind: "server", Err: fmt.Errorf("服务器返回 %d", resp.StatusCode)}
	}
	var n NodePayload
	if err := json.NewDecoder(resp.Body).Decode(&n); err != nil {
		return NodePayload{}, false, &UploadError{Kind: "server", Err: fmt.Errorf("节点数据解析失败: %v", err)}
	}
	return n, true, nil
}

func putNode(client *http.Client, url, token string, body []byte) error {
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return &UploadError{Kind: "invalid", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return &UploadError{Kind: "network", Err: err}
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &UploadError{Kind: "auth", Err: fmt.Errorf("服务器返回 %d（请检查 Token）", resp.StatusCode)}
	default:
		return &UploadError{Kind: "server", Err: fmt.Errorf("服务器返回 %d", resp.StatusCode)}
	}
}

func execInbox(node *NodePayload, processed *sync.Map) []Command {
	supported := map[string]bool{}
	for _, c := range node.Capabilities {
		supported[c.ID] = true
	}
	now := time.Now().UnixMilli()
	var toExec []Command
	for i := range node.Inbox {
		cmd := &node.Inbox[i]
		if cmd.Status != "pending" {
			continue
		}
		if _, done := processed.Load(cmd.CmdID); done {
			continue
		}
		if !supported[cmd.Action] {
			cmd.Status = "rejected"
			cmd.Result = map[string]interface{}{"error": "不支持的动作: " + cmd.Action}
			cmd.UpdatedAt = now
			continue
		}
		switch cmd.Action {
		case "power":
			mode, _ := cmd.Params.(map[string]interface{})["mode"].(string)
			cmd.Status = "done"
			cmd.Result = map[string]interface{}{"mode": mode, "ok": true}
			cmd.UpdatedAt = now
			processed.Store(cmd.CmdID, now)
			toExec = append(toExec, *cmd)
		default:
			cmd.Status = "rejected"
			cmd.Result = map[string]interface{}{"error": "未实现动作"}
			cmd.UpdatedAt = now
		}
	}
	return toExec
}

func markCommandFailed(node *NodePayload, cmdID string, err error) {
	now := time.Now().UnixMilli()
	for i := range node.Inbox {
		if node.Inbox[i].CmdID == cmdID {
			node.Inbox[i].Status = "failed"
			node.Inbox[i].Result = map[string]interface{}{"error": err.Error()}
			node.Inbox[i].UpdatedAt = now
			return
		}
	}
}

func execPower(mode string) error {
	switch mode {
	case "hibernate":
		return exec.Command("shutdown.exe", "/h").Start()
	case "sleep":
		return exec.Command("rundll32.exe", "powrprof.dll,SetSuspendState", "0", "1", "0").Start()
	case "shutdown":
		return exec.Command("shutdown.exe", "/s", "/t", "0").Start()
	case "restart":
		return exec.Command("shutdown.exe", "/r", "/t", "0").Start()
	default:
		return fmt.Errorf("不支持的电源模式: %s", mode)
	}
}

func localCapabilities() []Capability {
	if runtime.GOOS != "windows" {
		return nil
	}
	return []Capability{
		{
			ID:     "power",
			Type:   "action",
			Label:  "电源控制",
			Params: map[string]interface{}{"mode": []string{"sleep", "hibernate", "shutdown", "restart"}},
		},
	}
}

func internalIPs() []string {
	var ips []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := strings.ToLower(iface.Name)
		if strings.Contains(name, "docker") ||
			strings.HasPrefix(name, "br-") ||
			strings.Contains(name, "vpn") ||
			strings.HasPrefix(name, "tun") ||
			strings.HasPrefix(name, "tap") ||
			strings.HasPrefix(name, "ppp") ||
			strings.HasPrefix(name, "wg") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP
			if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			if v4 := ip.To4(); v4 != nil {
				ips = append(ips, v4.String())
			}
		}
	}
	return ips
}

func externalIP() string {
	client := newSafeClient(3 * time.Second)
	resp, err := client.Get("https://api.ipify.org?format=text")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	return strings.TrimSpace(string(buf[:n]))
}

var certPoolLogOnce sync.Once

func safeCertPool() *x509.CertPool {
	if pool, err := gocertifi.CACerts(); err == nil {
		certPoolLogOnce.Do(func() {
			log.Printf("已加载内嵌 Mozilla CA 根证书池（共 %d 张）", len(pool.Subjects()))
		})
		return pool
	}
	log.Printf("内嵌 CA 加载失败，回退到系统证书池")
	pool, _ := x509.SystemCertPool()
	return pool
}

func newSafeClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: safeCertPool()},
		},
	}
}

// ---- MQTT 远程命令通道 ----

type mqttPayload struct {
	ID    string `json:"id"`
	MsgID string `json:"msgId"`
	User  string `json:"user"`
	Msg   string `json:"msg"`
	Time  int64  `json:"time"`
}

const defaultMQTTTopic = "ufsd/cmd"

func (r *Reporter) syncMQTT() {
	r.mu.Lock()
	cfg := r.cfg
	r.mu.Unlock()
	r.mqttMu.Lock()
	defer r.mqttMu.Unlock()
	if r.mqttCli != nil {
		r.mqttCli.Disconnect(250)
		r.mqttCli = nil
	}
	mc := cfg.MQTT
	if !mc.Enabled || strings.TrimSpace(mc.Broker) == "" {
		log.Printf("MQTT 未启用或未配置 Broker")
		return
	}
	r.connectMQTTLocked(mc)
}

func (r *Reporter) connectMQTTLocked(mc shared.MQTTConfig) {
	opts := mqtt.NewClientOptions().AddBroker(mc.Broker)
	opts.SetAutoReconnect(true)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(5 * time.Second)
	opts.SetConnectTimeout(30 * time.Second)
	opts.SetCleanSession(true)
	opts.SetClientID(clientIDFor(r, mc))
	if mc.Username != "" {
		opts.SetUsername(mc.Username)
		opts.SetPassword(mc.Password)
	}
	topic := strings.TrimSpace(mc.Topic)
	if topic == "" {
		topic = defaultMQTTTopic
	}
	secret := mc.Secret
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		if topic == "" {
			return
		}
		tok := c.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) {
			r.handleMQTTMessage(c, topic, secret, m.Payload())
		})
		if tok.Wait() && tok.Error() != nil {
			log.Printf("MQTT 订阅主题 %q 失败: %v", topic, tok.Error())
			return
		}
		log.Printf("MQTT 已连接并订阅主题 %q", topic)
	})
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		log.Printf("MQTT 连接丢失: %v", err)
	})
	opts.SetReconnectingHandler(func(_ mqtt.Client, _ *mqtt.ClientOptions) {
		log.Printf("MQTT 正在尝试重连 %s …", mc.Broker)
	})
	cli := mqtt.NewClient(opts)
	cli.Connect()
	r.mqttCli = cli
	log.Printf("MQTT 客户端已创建，正在连接 %s …", mc.Broker)
}

func clientIDFor(r *Reporter, mc shared.MQTTConfig) string {
	if mc.ClientID != "" {
		return mc.ClientID
	}
	id := r.identity.UUID
	if len(id) > 8 {
		id = id[:8]
	}
	return "ufsd-" + id
}

func (r *Reporter) handleMQTTMessage(c mqtt.Client, topic, secret string, payload []byte) {
	text := strings.TrimSpace(string(payload))
	if text == "" {
		return
	}
	plain, err := decryptAES(secret, text)
	if err != nil {
		log.Printf("MQTT 消息解密失败: %v", err)
		return
	}
	var src mqttPayload
	_ = json.Unmarshal(plain, &src)
	cmd, err := extractCommand(plain)
	if err != nil {
		log.Printf("MQTT 消息解析为命令失败: %v（明文前 80 字节: %s）", err, truncate(string(plain), 80))
		r.publishReply(c, topic, secret, src, "", err)
		return
	}
	if cmd == "" {
		return
	}
	out, execErr := r.execCommand(cmd)
	r.publishReply(c, topic, secret, src, out, execErr)
}

func extractCommand(plain []byte) (string, error) {
	var p mqttPayload
	if err := json.Unmarshal(plain, &p); err == nil && strings.TrimSpace(p.Msg) != "" {
		return strings.TrimSpace(p.Msg), nil
	}
	return strings.TrimSpace(string(plain)), nil
}

func (r *Reporter) execCommand(cmdStr string) (string, error) {
	log.Printf("MQTT 收到远程命令，准备执行: %s", cmdStr)
	var name string
	var args []string
	if runtime.GOOS == "windows" {
		name = "cmd"
		args = []string{"/C", cmdStr}
	} else {
		name = "sh"
		args = []string{"-c", cmdStr}
	}
	ctx, cancel := contextWithQuit(r)
	defer cancel()
	go func() {
		select {
		case <-r.quit:
			cancel()
		case <-ctx.Done():
		}
	}()
	c := exec.CommandContext(ctx, name, args...)
	out, err := c.CombinedOutput()
	if err != nil {
		log.Printf("MQTT 命令执行失败: %v\n输出:\n%s", err, out)
		return string(out), err
	}
	log.Printf("MQTT 命令执行完成，输出:\n%s", out)
	return string(out), nil
}

type mqttReply struct {
	ID     string `json:"id"`
	MsgID  string `json:"msgId"`
	User   string `json:"user"`
	OK     bool   `json:"ok"`
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
	Time   int64  `json:"time"`
}

func (r *Reporter) publishReply(c mqtt.Client, topic, secret string, src mqttPayload, output string, execErr error) {
	if c == nil || !c.IsConnected() {
		log.Printf("MQTT 回复未发送：客户端未连接")
		return
	}
	ok := execErr == nil
	var errMsg string
	if execErr != nil {
		errMsg = execErr.Error()
	}
	rep := mqttReply{
		ID:     src.ID,
		MsgID:  src.MsgID,
		User:   src.User,
		OK:     ok,
		Output: output,
		Error:  errMsg,
		Time:   time.Now().UnixMilli(),
	}
	plain, err := json.Marshal(rep)
	if err != nil {
		log.Printf("MQTT 回复序列化失败: %v", err)
		return
	}
	cipherB64, err := encryptAES(secret, plain)
	if err != nil {
		log.Printf("MQTT 回复加密失败: %v", err)
		return
	}
	replyTopic := topic + "/reply"
	tok := c.Publish(replyTopic, 1, false, cipherB64)
	go func() {
		if tok.Wait() && tok.Error() != nil {
			log.Printf("MQTT 回复发布到 %q 失败: %v", replyTopic, tok.Error())
		} else {
			log.Printf("MQTT 回复已发布到 %q（msgId=%s, ok=%v）", replyTopic, src.MsgID, ok)
		}
	}()
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ---- 主函数：作为 go-plugin 子进程运行 ----

func main() {
	r := &Reporter{}
	go watchdog() // 父进程死亡则退出，避免孤儿
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: shared.HandshakeConfig,
		Plugins: map[string]plugin.Plugin{
			"plugin": &shared.PluginWrapper{Impl: r},
		},
	})
	r.Shutdown()
}
