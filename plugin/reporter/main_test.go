package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go-daemon/shared"
)

func newTestReporter(serverURL string) *Reporter {
	r := &Reporter{
		identity: shared.Identity{UUID: "u1", Name: "n1", Version: "dev"},
		cfg: shared.ReporterConfig{
			RemoteStorage: shared.RemoteStorageConfig{
				Server:       serverURL,
				User:         "me",
				Token:        "tok",
				PathTemplate: "/p/{uuid}.json",
			},
			Report: shared.ReportConfig{ExtraInfo: false},
		},
	}
	r.client = newSafeClient(5 * time.Second)
	r.quit = make(chan struct{})
	return r
}

func TestBuildPayload(t *testing.T) {
	r := newTestReporter("http://example.com")
	r.cfg.Report.ExtraInfo = true
	p := r.buildPayload()
	if p.UUID != "u1" || p.Name != "n1" || p.Status != "online" || p.Version != "dev" {
		t.Fatalf("payload 基础字段异常: %+v", p)
	}
	if p.MQTT != nil {
		t.Fatal("MQTT 未启用时应为 nil")
	}
}

func TestSyncNetworkError(t *testing.T) {
	r := newTestReporter("http://127.0.0.1:1") // 必然连接失败
	err := r.Sync(r.cfg)
	ue, ok := err.(*UploadError)
	if !ok {
		t.Fatalf("期望 *UploadError，得到 %T: %v", err, err)
	}
	if ue.Kind != "network" {
		t.Fatalf("期望 network，得到 %s", ue.Kind)
	}
}

func TestSyncAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	r := newTestReporter(srv.URL)
	err := r.Sync(r.cfg)
	ue, ok := err.(*UploadError)
	if !ok {
		t.Fatalf("期望 *UploadError，得到 %T: %v", err, err)
	}
	if ue.Kind != "auth" {
		t.Fatalf("期望 auth，得到 %s", ue.Kind)
	}
}

func TestSyncServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	r := newTestReporter(srv.URL)
	err := r.Sync(r.cfg)
	ue, ok := err.(*UploadError)
	if !ok {
		t.Fatalf("期望 *UploadError，得到 %T: %v", err, err)
	}
	if ue.Kind != "server" {
		t.Fatalf("期望 server，得到 %s", ue.Kind)
	}
}

func TestSyncSuccess(t *testing.T) {
	var putBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	r := newTestReporter(srv.URL)
	if err := r.Sync(r.cfg); err != nil {
		t.Fatalf("Sync 失败: %v", err)
	}
	var np NodePayload
	if err := json.Unmarshal(putBody, &np); err != nil {
		t.Fatalf("PUT 体非法: %v", err)
	}
	if np.UUID != "u1" {
		t.Fatalf("PUT 体 uuid 错误: %s", np.UUID)
	}
}

func TestExecInbox(t *testing.T) {
	node := NodePayload{
		Capabilities: []Capability{{ID: "power", Type: "action"}},
		Inbox: []Command{
			{CmdID: "c1", Action: "power", Params: map[string]interface{}{"mode": "shutdown"}, Status: "pending"},
			{CmdID: "c2", Action: "unsupported", Status: "pending"},
		},
	}
	var processed sync.Map
	toExec := execInbox(&node, &processed)
	if len(toExec) != 1 || toExec[0].CmdID != "c1" {
		t.Fatalf("应只执行 power 命令，得到 %+v", toExec)
	}
	if _, done := processed.Load("c1"); !done {
		t.Fatal("c1 应标记为已处理")
	}
	// 再次执行应被幂等跳过
	node2 := node
	toExec2 := execInbox(&node2, &processed)
	if len(toExec2) != 0 {
		t.Fatalf("已处理的命令不应重复执行: %+v", toExec2)
	}
	if node.Inbox[1].Status != "rejected" {
		t.Fatalf("不支持的动作应被拒绝，状态=%s", node.Inbox[1].Status)
	}
}
