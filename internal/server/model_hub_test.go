package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/modelhub"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

func TestServerModelHubLifecycle(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"o4-mini"}]}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"live-ok"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	hub, err := modelhub.NewModelHub(modelhub.NewModelHubOpt(filepath.Join(t.TempDir(), "model_hub.json"), stubModel{}, "Demo"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(hub, ws, store))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	opt := NewServerOpt("127.0.0.1:0", "tok", rt)
	opt.ModelHub = hub
	opt.Magpie = modelhub.NewLocalMagpie(modelhub.LocalMagpieOpt{Hub: hub})
	srv, err := NewServer(opt)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, tc := range []struct {
		name, method, remote, token, forwarded string
		status                                 int
	}{
		{"missing token", "GET", "127.0.0.1:3000", "", "", 401},
		{"LAN connect", "POST", "192.0.2.1:3100", "tok", "", 403},
		{"LAN stop", "DELETE", "192.0.2.1:3100", "tok", "", 403},
		{"proxy connect", "POST", "127.0.0.1:3000", "tok", "192.0.2.1", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/v1/models/magpie", nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d", rec.Code, tc.status)
			}
		})
	}

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	for _, tc := range []struct {
		name, method, path, body, forwarded string
		status                              int
	}{
		{"login proxy", "POST", "magpie/login/codex", "{}", "192.0.2.1", 403},
		{"reject arbitrary subscription", "POST", "magpie/login/other", "{}", "", 409},
		{"reject missing consent", "POST", "magpie/login/claude", "{}", "", 409},
		{"reject secrets", "POST", "magpie/login/codex", `{"token":"example"}`, "", 400},
		{"development proxy", "PUT", "development", `{"codex":{},"claude":{}}`, "192.0.2.1", 403},
		{"partial selection", "PUT", "development", `{"codex":{}}`, "", 400},
		{"missing model", "PUT", "development", `{"codex":{"provider_id":"a","model":"test"},"claude":{}}`, "", 422},
		{"reset models", "PUT", "development", `{"codex":{},"claude":{}}`, "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1/api/v1/models/"+tc.path, bytes.NewBufferString(tc.body))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("got %d, want %d", rec.Code, tc.status)
			}
		})
	}
	// 1. 获取初始星系快照。
	resp := doReq(http.MethodGet, "/api/v1/models/hub", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET hub = %d", resp.StatusCode)
	}
	var initHub modelHubResponse
	if err := json.NewDecoder(resp.Body).Decode(&initHub); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(initHub.Presets) < 12 || !initHub.CanManageSecrets {
		t.Fatalf("unexpected initial hub: presets=%d canManage=%v", len(initHub.Presets), initHub.CanManageSecrets)
	}

	// 2. 添加供应商并探测模型目录。
	resp = doReq(http.MethodPut, "/api/v1/models/providers/openai", map[string]any{
		"preset_id":     "openai",
		"name":          "OpenAI",
		"protocol":      "openai",
		"base_url":      upstream.URL + "/v1",
		"api_key":       "sk-test-1234",
		"default_model": "gpt-5",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT provider = %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(http.MethodPost, "/api/v1/models/discover", map[string]any{"provider_id": "openai"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST discover = %d", resp.StatusCode)
	}
	var disc modelhub.DiscoverResult
	if err := json.NewDecoder(resp.Body).Decode(&disc); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(disc.Models) != 2 {
		t.Fatalf("discovered models = %v, want 2", disc.Models)
	}

	// 3. 激活并验证模型请求走通。
	resp = doReq(http.MethodPut, "/api/v1/models/active", map[string]any{
		"mode":        "provider",
		"provider_id": "openai",
		"model":       "gpt-5",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT active = %d", resp.StatusCode)
	}
	resp.Body.Close()

	reply, err := hub.GetTurnModel().Complete(context.Background(), agent.ModelRequest{})
	if err != nil || reply.Text != "live-ok" {
		t.Fatalf("reply=%+v err=%v", reply, err)
	}
}
