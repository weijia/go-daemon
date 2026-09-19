package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"go-daemon/shared"
)

const configFileName = "config.json"

// RemoteStorageConfig / ReportConfig / MQTTConfig 已迁至 shared 包（跨进程传输类型）。

// Config 是程序完整配置，持久化于同目录 config.json。
// 上报与远程命令相关的配置放在 Plugins["reporter"] 桶中（由 reporter 插件消费）。
type Config struct {
	UUID      string                    `json:"uuid"`
	Name      string                    `json:"name"`
	Autostart bool                      `json:"autostart"`
	HTTP      HTTPConfig                `json:"http"`
	Plugins   map[string]json.RawMessage `json:"plugins"`
}

// HTTPConfig 描述本地配置服务监听地址。
type HTTPConfig struct {
	Listen string `json:"listen"`
}

// generateUUID 使用 crypto/rand 生成 UUID v4。
func generateUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// defaultConfig 生成首次运行时的默认配置。
func defaultConfig() Config {
	host, _ := os.Hostname()
	if host == "" {
		host = "node"
	}
	reporter := shared.ReporterConfig{
		RemoteStorage: shared.RemoteStorageConfig{
			Server:       "https://remotestorage.example.com",
			User:         "me",
			Token:        "",
			Scope:        "/ufs-nodes/",
			PathTemplate: "/ufs-nodes/{uuid}.json",
		},
		Report: shared.ReportConfig{IntervalMinutes: 15, ExtraInfo: true},
		MQTT:   shared.MQTTConfig{Enabled: false, Topic: ""},
	}
	bucket, _ := json.Marshal(reporter)
	return Config{
		UUID:      generateUUID(),
		Name:      host,
		Autostart: true,
		HTTP:      HTTPConfig{Listen: "127.0.0.1:9801"},
		Plugins:   map[string]json.RawMessage{"reporter": bucket},
	}
}

// Validate 校验宿主关心的配置；插件桶的语义校验交由插件自身。
func (c *Config) Validate() error {
	if c.UUID == "" {
		return fmt.Errorf("uuid 不能为空")
	}
	if c.HTTP.Listen == "" {
		return fmt.Errorf("http.listen 不能为空")
	}
	// 最佳努力：若含 reporter 桶，确认是可解析的 ReporterConfig
	if bucket, ok := c.Plugins["reporter"]; ok && len(bucket) > 0 {
		var rc shared.ReporterConfig
		if err := json.Unmarshal(bucket, &rc); err != nil {
			return fmt.Errorf("plugins.reporter 配置非法: %v", err)
		}
	}
	return nil
}

// LoadConfig 从磁盘读取配置。
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return Config{}, err
	}
	return c, nil
}

// SaveConfig 原子写盘：先写临时文件再 rename。
func SaveConfig(path string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// ensureConfig 加载配置；不存在则生成默认配置；并对旧版顶层 remotestorage/report/mqtt
// 字段做迁移，合并进 Plugins["reporter"] 桶。
func ensureConfig(path string) (Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return defaultConfig(), true, nil
		}
		return Config{}, false, err
	}
	var legacy struct {
		Config
		RemoteStorage shared.RemoteStorageConfig `json:"remotestorage"`
		Report        shared.ReportConfig        `json:"report"`
		MQTT          shared.MQTTConfig          `json:"mqtt"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return Config{}, false, err
	}
	cfg := legacy.Config
	if cfg.UUID == "" {
		cfg.UUID = generateUUID()
	}
	if cfg.HTTP.Listen == "" {
		cfg.HTTP.Listen = "127.0.0.1:9801"
	}
	if cfg.Plugins == nil {
		cfg.Plugins = map[string]json.RawMessage{}
	}
	if _, ok := cfg.Plugins["reporter"]; !ok {
		// 仅当旧字段非空时才迁移
		if legacy.RemoteStorage.Server != "" || legacy.Report.IntervalMinutes != 0 || legacy.MQTT.Broker != "" {
			rc := shared.ReporterConfig{
				RemoteStorage: legacy.RemoteStorage,
				Report:        legacy.Report,
				MQTT:          legacy.MQTT,
			}
			if rc.Report.IntervalMinutes == 0 {
				rc.Report.IntervalMinutes = 15
			}
			if b, e := json.Marshal(rc); e == nil {
				cfg.Plugins["reporter"] = b
			}
		}
	}
	return cfg, false, nil
}

// pluginsDir 返回与可执行文件同目录的 plugins 子目录。
func pluginsDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "plugins"
	}
	return filepath.Join(filepath.Dir(exe), "plugins")
}
