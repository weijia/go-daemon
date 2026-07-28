package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

// version 由编译期 -ldflags "-X main.version=..." 注入，默认 dev。
var version = "dev"

// UploadError 对上报失败按类别归类，便于在状态页/日志中区分处理。
type UploadError struct {
	Kind string // "auth" | "network" | "server" | "invalid"
	Err  error
}

func (e *UploadError) Error() string { return fmt.Sprintf("%s: %v", e.Kind, e.Err) }
func (e *UploadError) Unwrap() error { return e.Err }

// Capability 描述本节点可被远程控制的能力（详见 UFS Nodes RemoteStorage 格式文档）。
type Capability struct {
	ID     string      `json:"id"`
	Type   string      `json:"type,omitempty"`
	Label  string      `json:"label,omitempty"`
	Params interface{} `json:"params,omitempty"`
}

// Command 是发往本节点的控制命令（inbox 队列项）。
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

// NodePayload 是 RemoteStorage 节点 JSON 结构，符合 UFS Nodes 规范并附带基础本机信息与控制字段。
type NodePayload struct {
	UUID        string       `json:"uuid"`
	Name        string       `json:"name"`
	Status      string       `json:"status"`
	LastAccess  int64        `json:"last_access"`
	Hostname    string       `json:"hostname,omitempty"`
	OS          string       `json:"os,omitempty"`
	Version     string       `json:"version,omitempty"`
	Capabilities []Capability `json:"capabilities,omitempty"`
	Inbox       []Command    `json:"inbox,omitempty"`
}

// BuildPayload 依据配置构建上报的 JSON 字节（仅含本机心跳字段，不含 inbox/能力）。
func BuildPayload(cfg Config) ([]byte, error) {
	p := NodePayload{
		UUID:       cfg.UUID,
		Name:       cfg.Name,
		Status:     "online",
		LastAccess: time.Now().UnixMilli(),
	}
	if cfg.Report.ExtraInfo {
		host, _ := os.Hostname()
		p.Hostname = host
		p.OS = runtime.GOOS
		p.Version = version
	}
	return json.Marshal(p)
}

// localCapabilities 返回本节点对外声明的能力；当前仅 Windows 暴露电源控制（power）。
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

// Upload 将本节点状态 PUT 到 RemoteStorage（整文件覆盖，仅用于测试/简单注册，生产路径见 Sync）。
func Upload(cfg Config, client *http.Client) error {
	if client == nil {
		client = http.DefaultClient
	}
	target := cfg.ResolveURL()
	if target == "" {
		return &UploadError{Kind: "invalid", Err: fmt.Errorf("目标 URL 为空")}
	}
	body, err := BuildPayload(cfg)
	if err != nil {
		return &UploadError{Kind: "invalid", Err: err}
	}
	return putNode(client, target, cfg.RemoteStorage.Token, body)
}

// Sync 读取远端节点文件，合并本机心跳与待执行命令，再写回。
// 遵循"读取-合并-写回"原则，不整文件覆盖，避免清掉控制端写入的 inbox。
func Sync(cfg Config, client *http.Client, processed *sync.Map) error {
	if client == nil {
		client = http.DefaultClient
	}
	target := cfg.ResolveURL()
	if target == "" {
		return &UploadError{Kind: "invalid", Err: fmt.Errorf("目标 URL 为空")}
	}

	// 1. GET 现有节点；404 表示节点尚不存在，其它错误直接返回（避免误覆盖 inbox）
	existing, exists, err := fetchNode(client, target, cfg.RemoteStorage.Token)
	if err != nil {
		return err
	}
	if !exists {
		existing = NodePayload{}
	}

	// 2. 合并本机字段：保留 existing 的 inbox，能力以本地声明为准覆盖
	merged := existing
	merged.UUID = cfg.UUID
	merged.Name = cfg.Name
	merged.Status = "online"
	merged.LastAccess = time.Now().UnixMilli()
	if cfg.Report.ExtraInfo {
		host, _ := os.Hostname()
		merged.Hostname = host
		merged.OS = runtime.GOOS
		merged.Version = version
	}
	merged.Capabilities = localCapabilities()

	// 3. 处理 inbox 中待执行命令（仅标记状态，OS 执行在写回之后）
	toExec := execInbox(&merged, processed)

	// 4. 写回合并后的节点
	body, err := json.Marshal(merged)
	if err != nil {
		return &UploadError{Kind: "invalid", Err: err}
	}
	if err := putNode(client, target, cfg.RemoteStorage.Token, body); err != nil {
		return err
	}

	// 5. 写回成功后再执行实际的电源操作（机器将休眠/关机，无法再回执）
	for _, cmd := range toExec {
		mode, _ := cmd.Result.(map[string]interface{})["mode"].(string)
		if err := execPower(mode); err != nil {
			log.Printf("执行电源命令失败 mode=%s: %v", mode, err)
			markCommandFailed(&merged, cmd.CmdID, err)
			if b, e := json.Marshal(merged); e == nil {
				_ = putNode(client, target, cfg.RemoteStorage.Token, b) // 尽力回填失败状态
			}
		}
	}
	return nil
}

// fetchNode 读取远端节点文件。exists=false 表示 404（节点尚不存在）。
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

// putNode 将节点 JSON PUT 到 RemoteStorage。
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

// execInbox 扫描 inbox 中 pending 且本节点支持的动作，标记状态并收集需执行的命令。
// 返回需在写回成功后执行的命令（当前为 power 类），以确保回执先于机器休眠/关机落地。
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
			continue // 幂等：已执行过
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

// markCommandFailed 将指定命令标记为 failed（尽力回执）。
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

// execPower 执行 Windows 电源操作。非 Windows 因能力未声明不会到达此处。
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
