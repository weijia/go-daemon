package main

import (
	"context"
	"encoding/json"
	"log"
	"os/exec"
	"runtime"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// mqttPayload 对应 mqtt-client.js 发送的加密 JSON 结构体。
type mqttPayload struct {
	ID    string `json:"id"`
	MsgID string `json:"msgId"`
	User  string `json:"user"`
	Msg   string `json:"msg"` // 真正的命令字符串
	Time  int64  `json:"time"`
}

// defaultMQTTTopic 是默认的订阅主题（用户未填写时使用）。
const defaultMQTTTopic = "ufsd/cmd"

// Start 与 ApplyConfig 中调用：根据当前配置连接或断开 MQTT。
// 在独立 goroutine 中调用，避免连接阻塞主流程。
func (a *App) syncMQTT() {
	cfg := a.Config() // 先读取配置（加锁顺序：a.mu 早于 mqttMu）
	a.mqttMu.Lock()
	defer a.mqttMu.Unlock()
	a.syncMQTTLocked(cfg)
}

func (a *App) syncMQTTLocked(cfg Config) {
	// 断开旧连接
	if a.mqttCli != nil {
		a.mqttCli.Disconnect(250)
		a.mqttCli = nil
	}
	mc := cfg.MQTT
	if !mc.Enabled || strings.TrimSpace(mc.Broker) == "" {
		log.Printf("MQTT 未启用或未配置 Broker，已保持断开")
		return
	}
	a.connectMQTTLocked(mc)
}

func (a *App) connectMQTTLocked(mc MQTTConfig) {
	opts := mqtt.NewClientOptions().AddBroker(mc.Broker)
	opts.SetAutoReconnect(true)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(5 * time.Second)
	opts.SetConnectTimeout(30 * time.Second)
	opts.SetCleanSession(true)
	opts.SetClientID(clientIDFor(a, mc))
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
			a.handleMQTTMessage(c, topic, secret, m.Payload())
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
	cli.Connect() // 异步连接；结果由 OnConnect / 重连处理器反馈
	a.mqttCli = cli
	log.Printf("MQTT 客户端已创建，正在连接 %s …", mc.Broker)
}

func clientIDFor(a *App, mc MQTTConfig) string {
	if mc.ClientID != "" {
		return mc.ClientID
	}
	cfg := a.Config()
	id := cfg.UUID
	if len(id) > 8 {
		id = id[:8]
	}
	return "ufsd-" + id
}

// handleMQTTMessage 解密并解析一条加密消息，随后在本地 shell 执行其中的命令，
// 执行结果（含 stdout/stderr 与成功与否）加密后发布到 <topic>/reply 供控制端收取。
func (a *App) handleMQTTMessage(c mqtt.Client, topic, secret string, payload []byte) {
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
	_ = json.Unmarshal(plain, &src) // 仅用于回复时回带 id/msgId/user
	cmd, err := extractCommand(plain)
	if err != nil {
		log.Printf("MQTT 消息解析为命令失败: %v（明文前 80 字节: %s）", err, truncate(string(plain), 80))
		a.publishReply(c, topic, secret, src, "", err)
		return
	}
	if cmd == "" {
		return
	}
	out, execErr := a.execCommand(cmd)
	a.publishReply(c, topic, secret, src, out, execErr)
}

// extractCommand 从解密后的明文提取要执行的命令。
// 参考 mqtt-client.js 下发的是 JSON（含 msg 字段），优先解析；
// 若不是合法 JSON 或不含 msg，则将整段明文当作命令执行（满足“收到的字符串就是命令”）。
func extractCommand(plain []byte) (string, error) {
	var p mqttPayload
	if err := json.Unmarshal(plain, &p); err == nil && strings.TrimSpace(p.Msg) != "" {
		return strings.TrimSpace(p.Msg), nil
	}
	return strings.TrimSpace(string(plain)), nil
}

// execCommand 在本地 shell 中执行命令，并带超时与退出信号取消。
// 非 Windows 使用 sh -c，Windows 使用 cmd /C。
// 返回合并后的输出（stdout+stderr）与执行错误（若有）。
func (a *App) execCommand(cmdStr string) (string, error) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// 进程退出时一并取消在途命令
	go func() {
		select {
		case <-a.quit:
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

// mqttReply 是被控端执行命令后回传的结构体，发布到 <topic>/reply。
// 与入站消息对称：整体经同一 secret 加密，控制端用相同 secret 解密。
type mqttReply struct {
	ID     string `json:"id"`
	MsgID  string `json:"msgId"`
	User   string `json:"user"`
	OK     bool   `json:"ok"`
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
	Time   int64  `json:"time"`
}

// publishReply 将执行结果加密后发布到 <topic>/reply，供控制端按 msgId 关联收取。
func (a *App) publishReply(c mqtt.Client, topic, secret string, src mqttPayload, output string, execErr error) {
	if c == nil || !c.IsConnected() {
		log.Printf("MQTT 回复未发送：客户端未连接，无法发布到 %s/reply", topic)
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
	// 与入站命令对称，使用同一 secret 加密（OpenSSL 兼容格式），控制端用相同 secret 解密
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

// truncate 将字符串截断到 max 长度，便于日志展示。
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
