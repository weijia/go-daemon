package main

import (
	"encoding/json"
	"io"
	"net/http"

	"go-daemon/shared"
)

// buildRoutes 构建本地 HTTP 服务的路由：基础路由 + 插件动态声明的路由。
func (a *App) buildRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleIndex)
	mux.HandleFunc("/api/config", a.handleConfig)

	a.routeMu.Lock()
	entries := make([]routeEntry, 0, len(a.routes))
	for _, e := range a.routes {
		entries = append(entries, e)
	}
	a.routeMu.Unlock()
	for _, e := range entries {
		e := e
		mux.HandleFunc(e.rt.Path, func(w http.ResponseWriter, r *http.Request) {
			a.forwardRoute(e, w, r)
		})
	}
	return mux
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(configPageHTML))
}

// handleConfig: GET 返回配置 + 各插件 schema；POST 应用新配置。
func (a *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.mu.RLock()
		cfg := a.cfg
		a.mu.RUnlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{"config": cfg, "schemas": a.plugins.Schemas()})
	case http.MethodPost:
		var newCfg Config
		if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置 JSON 解析失败: " + err.Error()})
			return
		}
		if err := a.ApplyConfig(newCfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "config": a.Config()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// forwardRoute 将插件声明的 HTTP 路由请求转发给对应插件进程。
func (a *App) forwardRoute(e routeEntry, w http.ResponseWriter, r *http.Request) {
	if r.Method != e.rt.Method {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	_ = r.Body.Close()
	header := map[string]string{}
	for k := range r.Header {
		header[k] = r.Header.Get(k)
	}
	resp, err := e.p.Handle(e.rt.Path, shared.Request{Method: r.Method, Path: r.URL.Path, Header: header, Body: body})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for k, v := range resp.Header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(resp.Body)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
