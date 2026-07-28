package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestBuildPayload(t *testing.T) {
	c := defaultConfig()
	c.Report.ExtraInfo = true
	b, err := BuildPayload(c)
	if err != nil {
		t.Fatal(err)
	}
	var p NodePayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.UUID != c.UUID || p.Name != c.Name || p.Status != "online" || p.LastAccess == 0 {
		t.Fatalf("payload 异常: %+v", p)
	}
	if p.OS == "" || p.Version == "" {
		t.Fatalf("缺少本机信息: %+v", p)
	}

	c.Report.ExtraInfo = false
	b2, _ := BuildPayload(c)
	var p2 NodePayload
	_ = json.Unmarshal(b2, &p2)
	if p2.OS != "" || p2.Version != "" {
		t.Fatalf("extra_info=false 时不应包含本机信息: %+v", p2)
	}
}

func TestUploadClassifies(t *testing.T) {
	cases := []struct {
		code     int
		wantKind string
		success  bool
	}{
		{http.StatusOK, "", true},
		{http.StatusCreated, "", true},
		{http.StatusUnauthorized, "auth", false},
		{http.StatusForbidden, "auth", false},
		{http.StatusInternalServerError, "server", false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				t.Errorf("期望 PUT，得到 %s", r.Method)
			}
			if r.Header.Get("Authorization") != "Bearer tok" {
				t.Error("缺少 Bearer 鉴权头")
			}
			if r.Header.Get("Content-Type") != "application/json" {
				t.Error("缺少 Content-Type")
			}
			w.WriteHeader(tc.code)
		}))
		cfg := Config{
			UUID: "u", Name: "n",
			RemoteStorage: RemoteStorageConfig{Server: srv.URL, User: "u", Token: "tok", PathTemplate: "/{uuid}.json"},
		}
		err := Upload(cfg, srv.Client())
		srv.Close()
		if tc.success {
			if err != nil {
				t.Fatalf("code %d: 期望成功，得到 %v", tc.code, err)
			}
			continue
		}
		ue, ok := err.(*UploadError)
		if !ok {
			t.Fatalf("code %d: 期望 *UploadError，得到 %T", tc.code, err)
		}
		if ue.Kind != tc.wantKind {
			t.Fatalf("code %d: 期望 kind=%q，得到 %q", tc.code, tc.wantKind, ue.Kind)
		}
	}
}

func TestUploadNetworkError(t *testing.T) {
	cfg := Config{UUID: "u", RemoteStorage: RemoteStorageConfig{Server: "http://127.0.0.1:1", PathTemplate: "/{uuid}.json"}}
	err := Upload(cfg, http.DefaultClient)
	if err == nil {
		t.Fatal("期望网络错误")
	}
	ue, ok := err.(*UploadError)
	if !ok || ue.Kind != "network" {
		t.Fatalf("网络错误分类错误: %v", err)
	}
}

func TestExecInbox(t *testing.T) {
	node := NodePayload{
		Capabilities: []Capability{{ID: "power", Type: "action"}},
		Inbox: []Command{
			{CmdID: "c1", Action: "power", Params: map[string]interface{}{"mode": "hibernate"}, Status: "pending"},
			{CmdID: "c2", Action: "relay1", Status: "pending"},
			{CmdID: "c3", Action: "power", Params: map[string]interface{}{"mode": "shutdown"}, Status: "done"},
		},
	}
	processed := &sync.Map{}
	toExec := execInbox(&node, processed)

	if node.Inbox[0].Status != "done" {
		t.Fatalf("c1 应为 done，实际 %s", node.Inbox[0].Status)
	}
	res, ok := node.Inbox[0].Result.(map[string]interface{})
	if !ok || res["mode"] != "hibernate" || res["ok"] != true {
		t.Fatalf("c1 result 异常: %+v", node.Inbox[0].Result)
	}
	if node.Inbox[1].Status != "rejected" {
		t.Fatalf("c2 应为 rejected，实际 %s", node.Inbox[1].Status)
	}
	if node.Inbox[2].Status != "done" {
		t.Fatalf("c3 应保持 done，实际 %s", node.Inbox[2].Status)
	}
	if len(toExec) != 1 || toExec[0].CmdID != "c1" {
		t.Fatalf("toExec 应仅含 c1，得到 %+v", toExec)
	}

	// 幂等：c1 已在 processed 中，不应重复进入 toExec
	toExec2 := execInbox(&node, processed)
	if len(toExec2) != 0 {
		t.Fatalf("重复执行不应产生 toExec，得到 %+v", toExec2)
	}
}
