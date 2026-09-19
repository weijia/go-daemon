package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"go-daemon/shared"
)

func newTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	app, err := NewApp(p)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestHTTPServerConfigAPI(t *testing.T) {
	app := newTestApp(t)
	srv := httptest.NewServer(app.buildRoutes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/config")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config 状态 %d", resp.StatusCode)
	}
	var out struct {
		Config  Config                     `json:"config"`
		Schemas map[string]shared.ConfigSchema `json:"schemas"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Config.UUID == "" {
		t.Fatal("返回的 uuid 为空")
	}

	// 修改 reporter 桶中的上报间隔并保存
	cfg := out.Config
	var rc shared.ReporterConfig
	if err := json.Unmarshal(cfg.Plugins["reporter"], &rc); err != nil {
		t.Fatal(err)
	}
	rc.Report.IntervalMinutes = 7
	b, _ := json.Marshal(rc)
	cfg.Plugins["reporter"] = b

	body, _ := json.Marshal(cfg)
	r, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/config", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/config 状态 %d", resp2.StatusCode)
	}
	var got shared.ReporterConfig
	if err := json.Unmarshal(app.Config().Plugins["reporter"], &got); err != nil {
		t.Fatal(err)
	}
	if got.Report.IntervalMinutes != 7 {
		t.Fatalf("间隔未生效: %d", got.Report.IntervalMinutes)
	}
}

func TestHTTPServerInvalidConfig(t *testing.T) {
	app := newTestApp(t)
	srv := httptest.NewServer(app.buildRoutes())
	defer srv.Close()

	bad := Config{UUID: "", HTTP: HTTPConfig{Listen: "127.0.0.1:1"}}
	body, _ := json.Marshal(bad)
	r, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/config", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法配置应返回 400，得到 %d", resp.StatusCode)
	}
}
