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
			a.handleMQTTMessage(secret, m.Payload())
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

// handleMQTTMessage 解密并解析一条加密消息，随后在本地 shell 执行其中的命令。
func (a *App) handleMQTTMessage(secret string, payload []byte) {
	text := strings.TrimSpace(string(payload))
	if text == "" {
		return
	}
	plain, err := decryptAES(secret, text)
	if err != nil {
		log.Printf("MQTT 消息解密失败: %v", err)
		return
	}
	cmd, err := extractCommand(plain)
	if err != nil {
		log.Printf("MQTT 消息解析为命令失败: %v（明文前 80 字节: %s）", err, truncate(string(plain), 80))
		return
	}
	if cmd == "" {
		return
	}
	a.execCommand(cmd)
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

// execCommand 在本地 shell 中执行命令，并带超时与退出信号取消，输出记入日志。
// 非 Windows 使用 sh -c，Windows 使用 cmd /C。
func (a *App) execCommand(cmdStr string) {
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
		return
	}
	log.Printf("MQTT 命令执行完成，输出:\n%s", out)
}

// truncate 将字符串截断到 max 长度，便于日志展示。
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
