package modelhub

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
)

type stubModel struct {
	text string
}

func (s stubModel) Complete(_ context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	return agent.ModelResponse{Text: s.text}, nil
}

func TestModelHubProvidersDiscoveryAndFailover(t *testing.T) {
	// 1. 构造一个总会返回 429 限流的主供应商（OpenAI 协议）和一个正常的备选供应商（Anthropic 协议）。
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat","max_input_tokens":2048},{"id":"deepseek-reasoner"}]}`))
		case "/v1/chat/completions":
			http.Error(w, `{"error":{"message":"rate limit"}}`, http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if r.Header.Get("x-api-key") != "ant-secret-9999" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5","max_input_tokens":8192}]}`))
		case "/v1/messages":
			if r.Header.Get("x-api-key") != "ant-secret-9999" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"served by anthropic fallback"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fallbackSrv.Close()

	storePath := filepath.Join(t.TempDir(), "model_hub.json")
	hub, err := NewModelHub(NewModelHubOpt(storePath, stubModel{text: "startup"}, "Demo 模式"))
	if err != nil {
		t.Fatalf("NewModelHub: %v", err)
	}

	// 保存两个不同协议的供应商。
	p1, err := hub.UpsertProvider(ProviderConfig{
		ID:       "deepseek",
		PresetID: "deepseek",
		Name:     "DeepSeek",
		Protocol: ProtocolOpenAI,
		BaseURL:  primarySrv.URL + "/v1",
		APIKey:   "sk-deepseek-1234",
	})
	if err != nil {
		t.Fatalf("UpsertProvider deepseek: %v", err)
	}
	if !p1.HasKey || p1.KeyHint == "sk-deepseek-1234" {
		t.Fatalf("expected masked key hint, got %+v", p1)
	}

	_, err = hub.UpsertProvider(ProviderConfig{
		ID:       "anthropic",
		PresetID: "anthropic",
		Name:     "Anthropic",
		Protocol: ProtocolAnthropic,
		BaseURL:  fallbackSrv.URL,
		APIKey:   "ant-secret-9999",
	})
	if err != nil {
		t.Fatalf("UpsertProvider anthropic: %v", err)
	}

	// 实时探测模型目录。
	disc, err := hub.DiscoverModels(context.Background(), DiscoverRequest{ProviderID: "deepseek"})
	if err != nil || len(disc.Models) != 2 {
		t.Fatalf("DiscoverModels deepseek: disc=%+v err=%v", disc, err)
	}

	// 返回的切片和输入上限由调用方独立持有。
	for _, source := range []string{"discover", "provider"} {
		t.Run(source, func(t *testing.T) {
			cfg, err := hub.GetProviderForModel(RouteTarget{ProviderID: "deepseek", Model: "deepseek-chat"})
			if err != nil {
				t.Fatal(err)
			}
			if source == "discover" {
				disc.Models[0] = "caller"
				disc.InputLimits["deepseek-chat"] = 1
			} else {
				cfg.Models[1] = "caller"
				cfg.InputLimits["deepseek-chat"] = 1
			}
			if got := hub.GetSnapshot().Providers[0]; slices.Contains(got.Models, "caller") || got.InputLimits["deepseek-chat"] != 2048 {
				t.Fatalf("caller changed hub models: %v", got)
			}
		})
	}

	// 连通性测试（Anthropic 协议）。
	testRes, err := hub.TestProvider(context.Background(), DiscoverRequest{ProviderID: "anthropic"})
	if err != nil || !testRes.OK || testRes.ModelCount != 1 {
		t.Fatalf("TestProvider anthropic: res=%+v err=%v", testRes, err)
	}

	// 创建并激活「便宜优先」容灾路由：主用 DeepSeek (429) -> 备选 Anthropic (200)。
	_, err = hub.UpsertRoute(RouteGroup{
		ID:       "budget-first",
		Name:     "便宜优先",
		Strategy: "budget_first",
		Targets: []RouteTarget{
			{ProviderID: "deepseek", Model: "deepseek-chat"},
			{ProviderID: "anthropic", Model: "claude-sonnet-4-5"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertRoute: %v", err)
	}
	snap, err := hub.SetActive(ActiveSelection{Mode: ActiveModeRoute, RouteID: "budget-first"})
	if err != nil {
		t.Fatalf("SetActive route: %v", err)
	}
	if snap.Active.Mode != ActiveModeRoute {
		t.Fatalf("expected ActiveModeRoute, got %+v", snap.Active)
	}

	for _, tc := range []struct {
		target *RouteTarget
		want   int
	}{
		{nil, 2048}, {&RouteTarget{ProviderID: "anthropic", Model: "claude-sonnet-4-5"}, 8192}, {&RouteTarget{ProviderID: "deepseek", Model: "deepseek-reasoner"}, 0},
	} {
		_, limit, err := hub.GetConversationModel(tc.target)
		if err != nil || limit != tc.want || hub.GetInputTokenLimit(tc.target) != tc.want {
			t.Fatalf("target %+v: got limit %d, want %d, error %v", tc.target, limit, tc.want, err)
		}
	}
	// 发起真实请求：应自动从 DeepSeek 429 容灾切换到 Anthropic。
	reply, err := hub.GetTurnModel().Complete(context.Background(), agent.ModelRequest{})
	if err != nil {
		t.Fatalf("failover Complete failed: %v", err)
	}
	if reply.Text != "served by anthropic fallback" {
		t.Fatalf("reply = %q, want served by anthropic fallback", reply.Text)
	}

	after := hub.GetSnapshot()
	if !after.LastRouting.UsedFallback || after.LastRouting.ProviderID != "anthropic" || after.LastRouting.Attempts != 2 {
		t.Fatalf("unexpected last routing state: %+v", after.LastRouting)
	}

	// 重启后从磁盘恢复完整供应商、路由组和激活状态。
	reloaded, err := NewModelHub(NewModelHubOpt(storePath, stubModel{text: "startup"}, "Demo 模式"))
	if err != nil {
		t.Fatalf("reload NewModelHub: %v", err)
	}
	reply2, err := reloaded.GetTurnModel().Complete(context.Background(), agent.ModelRequest{})
	if err != nil || reply2.Text != "served by anthropic fallback" {
		t.Fatalf("reloaded Complete: reply=%+v err=%v", reply2, err)
	}
}

func TestProbePersistenceFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"unsaved"}]}`))
	}))
	defer srv.Close()
	for _, action := range []string{"discover", "test"} {
		t.Run(action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "models.json")
			hub, err := NewModelHub(NewModelHubOpt(path, stubModel{}, "test"))
			if err != nil {
				t.Fatal(err)
			}
			old, err := hub.UpsertProvider(ProviderConfig{ID: "probe", Name: "Probe", Protocol: ProtocolOpenAI, BaseURL: srv.URL, APIKey: "test", Models: []string{"saved"}})
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := hub.DiscoverModels(t.Context(), DiscoverRequest{ProviderID: old.ID, APIKey: "temporary"})
			if err != nil || !slices.Contains(catalog.Models, "unsaved") || !slices.Equal(hub.GetSnapshot().Providers[0].Models, old.Models) {
				t.Fatalf("temporary probe affected saved models: %v, %v", catalog, err)
			}
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			req := DiscoverRequest{ProviderID: old.ID}
			if action == "discover" {
				if _, err := hub.DiscoverModels(t.Context(), req); err == nil {
					t.Error("discover reported success")
				}
			} else if res, err := hub.TestProvider(t.Context(), req); err == nil && res.OK {
				t.Error("test reported success")
			}
			got := hub.GetSnapshot().Providers[0]
			if !slices.Equal(got.Models, old.Models) || got.LastStatus != old.LastStatus {
				t.Fatalf("uncommitted probe published: %+v", got)
			}
		})
	}
}

func TestModelHubKeyPreservationAndSecurity(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "hub.json")
	hub, err := NewModelHub(NewModelHubOpt(storePath, stubModel{text: "startup"}, "Demo"))
	if err != nil {
		t.Fatalf("NewModelHub: %v", err)
	}

	_, err = hub.UpsertProvider(ProviderConfig{
		ID:       "openai",
		PresetID: "openai",
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://api.openai.com/v1",
		APIKey:   "sk-original-key-1234",
	})
	if err != nil {
		t.Fatalf("UpsertProvider initial: %v", err)
	}

	// 同一地址更新时留空 APIKey 应保留原密钥。
	updated, err := hub.UpsertProvider(ProviderConfig{
		ID:           "openai",
		PresetID:     "openai",
		Protocol:     ProtocolOpenAI,
		BaseURL:      "https://api.openai.com/v1",
		DefaultModel: "gpt-5",
	})
	if err != nil || !updated.HasKey {
		t.Fatalf("same-url update lost key: view=%+v err=%v", updated, err)
	}

	// 更换远程地址时留空 APIKey 必须拒绝，防止把旧密钥泄露给新主机。
	if _, err := hub.UpsertProvider(ProviderConfig{
		ID:       "openai",
		PresetID: "openai",
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://evil.example.com/v1",
	}); err == nil {
		t.Fatalf("expected error when switching base_url without new api_key")
	}

	// 远程非 HTTPS 必须拒绝。
	if _, err := hub.UpsertProvider(ProviderConfig{
		ID:       "bad-http",
		PresetID: "custom",
		Protocol: ProtocolOpenAI,
		BaseURL:  "http://remote.example.com/v1",
		APIKey:   "sk-test",
	}); err == nil {
		t.Fatalf("expected error for non-https remote endpoint")
	}
}

func TestModelHubDirectStreamCompleteForwardsReasoningAndText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		lines := []string{
			`data: {"choices":[{"delta":{"reasoning_content":"analyzing "}}]}`,
			`data: {"choices":[{"delta":{"content":"done"}}]}`,
			`data: [DONE]`,
		}
		for _, line := range lines {
			fmt.Fprintln(w, line)
			fmt.Fprintln(w)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	hub, err := NewModelHub(NewModelHubOpt(filepath.Join(t.TempDir(), "hub.json"), stubModel{text: "startup"}, "Demo"))
	if err != nil {
		t.Fatalf("NewModelHub: %v", err)
	}
	if _, err := hub.UpsertProvider(ProviderConfig{
		ID:           "kimi",
		PresetID:     "kimi",
		Protocol:     ProtocolOpenAI,
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test-1234",
		DefaultModel: "kimi-k3.1-pro",
	}); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	if _, err := hub.SetActive(ActiveSelection{Mode: ActiveModeProvider, ProviderID: "kimi", Model: "kimi-k3.1-pro"}); err != nil {
		t.Fatalf("SetActive: %v", err)
	}

	streamer, ok := any(hub).(agent.StreamingModelClient)
	if !ok {
		t.Fatalf("ModelHub must implement agent.StreamingModelClient")
	}
	var got []agent.StreamDelta
	resp, err := streamer.StreamComplete(context.Background(), agent.ModelRequest{}, func(d agent.StreamDelta) {
		got = append(got, d)
	})
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if resp.Reasoning != "analyzing " || resp.Text != "done" {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if len(got) != 2 || got[0].Kind != defs.DeltaKindReasoning || got[1].Kind != defs.DeltaKindText {
		t.Fatalf("unexpected deltas: %+v", got)
	}
}

func TestDiscoverLocalMagpie(t *testing.T) {
	for _, tc := range []struct {
		name        string
		gatewayName string
		catalog     []string
	}{
		{"plugin model", "magpie", []string{"local/example"}},
		{"no enabled sources", "magpie", nil},
		{"different local service", "other", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/hello", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"name":%q}`, tc.gatewayName)
			})
			mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
				if tc.gatewayName != "magpie" || r.Header.Get("Authorization") != "Bearer magpie-aura" {
					t.Error("unexpected catalog request")
				}
				var data []map[string]string
				for _, id := range tc.catalog {
					data = append(data, map[string]string{"id": id})
				}
				json.NewEncoder(w).Encode(map[string]any{"data": data})
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			root := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", root)
			if err := os.Mkdir(filepath.Join(root, "magpie"), 0700); err != nil {
				t.Fatal(err)
			}
			settings := fmt.Sprintf(`{"port":%d}`, srv.Listener.Addr().(*net.TCPAddr).Port)
			if err := os.WriteFile(filepath.Join(root, "magpie", "settings.json"), []byte(settings), 0600); err != nil {
				t.Fatal(err)
			}
			hub, err := NewModelHub(NewModelHubOpt(filepath.Join(root, "hub.json"), stubModel{}, "test"))
			if err != nil {
				t.Fatal(err)
			}
			result, err := hub.DiscoverModels(context.Background(), DiscoverRequest{PresetID: "magpie"})
			if tc.gatewayName != "magpie" {
				if err == nil {
					t.Fatal("expected gateway identification error")
				}
				return
			}
			if err != nil || !slices.Equal(result.Models, tc.catalog) || result.BaseURL != srv.URL+"/v1" {
				t.Fatalf("discover = %+v, err = %v", result, err)
			}
			if len(hub.GetSnapshot().Providers) != 0 {
				t.Fatal("discovery saved a provider before selection")
			}
			_, err = hub.UpsertProvider(ProviderConfig{ID: "local", PresetID: "magpie", BaseURL: result.BaseURL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = hub.DiscoverModels(t.Context(), DiscoverRequest{ProviderID: "local", PresetID: "magpie"})
			saved := hub.GetSnapshot().Providers[0]
			if err != nil || saved.LastStatus != "ok" || !slices.Equal(saved.Models, tc.catalog) {
				t.Fatalf("saved local catalog = %+v, err = %v", saved, err)
			}
		})
	}
}

func TestClaudeEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, preset                 string
		protocol                     Protocol
		base, key, wantBase, wantKey string
	}{
		{"Kimi China", "kimi", ProtocolOpenAI, "https://api.moonshot.cn/v1/", "test", "https://api.moonshot.cn/anthropic", "test"},
		{"Kimi global", "kimi", ProtocolOpenAI, "https://api.moonshot.ai/v1", "test", "https://api.moonshot.ai/anthropic", "test"},
		{"custom Kimi URL", "kimi", ProtocolOpenAI, "https://example.org/v1", "test", "", ""},
		{"local Magpie", "magpie", ProtocolOpenAI, "http://127.0.0.1:3425/v1", "", "http://127.0.0.1:3425", "magpie-aura"},
		{"remote Magpie", "magpie", ProtocolOpenAI, "https://example.org/llm/v1", "test", "https://example.org/llm", "test"},
		{"Messages", "custom", ProtocolAnthropic, "https://example.org/messages-api/v1", "test", "https://example.org/messages-api", "test"},
		{"OpenAI only", "custom", ProtocolOpenAI, "https://example.org/v1", "test", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := ProviderConfig{PresetID: tc.preset, Protocol: tc.protocol, BaseURL: tc.base, APIKey: tc.key}
			base, key := p.GetClaudeEndpoint()
			if base != tc.wantBase || key != tc.wantKey {
				t.Fatalf("unexpected Claude endpoint %q or credential", base)
			}
		})
	}
}

func TestDevelopmentModels(t *testing.T) {
	opt := NewModelHubOpt(filepath.Join(t.TempDir(), "hub.json"), stubModel{}, "demo")
	hub, err := NewModelHub(opt)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []ProviderConfig{
		{ID: "a", PresetID: "custom", Protocol: ProtocolOpenAI, BaseURL: "http://localhost:3001/v1", Models: []string{"edit"}},
		{ID: "b", PresetID: "custom", Protocol: ProtocolAnthropic, BaseURL: "http://localhost:3002/v1", Models: []string{"review"}},
	} {
		if _, err := hub.UpsertProvider(p); err != nil {
			t.Fatal(err)
		}
	}
	a, b := RouteTarget{ProviderID: "a", Model: "edit"}, RouteTarget{ProviderID: "b", Model: "review"}
	var saved DevelopmentModels
	for _, tc := range []struct {
		name   string
		models DevelopmentModels
		valid  bool
	}{
		{"independent", DevelopmentModels{a, b}, true},
		{"incorrect codex protocol", DevelopmentModels{b, b}, false},
		{"incorrect claude protocol", DevelopmentModels{a, a}, false},
		{"unknown", DevelopmentModels{a, RouteTarget{ProviderID: "b", Model: "other"}}, false},
		{"reset one", DevelopmentModels{Claude: b}, true},
		{"reset both", DevelopmentModels{}, true},
		{"restore", DevelopmentModels{a, b}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := hub.SetDevelopmentModels(tc.models)
			if (err == nil) != tc.valid {
				t.Fatalf("save: %v", err)
			}
			if tc.valid {
				saved = tc.models
			}
			reloaded, err := NewModelHub(opt)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot := reloaded.GetSnapshot(); snapshot.Development != saved || hub.GetSnapshot().Development != saved || snapshot.Active.Mode != ActiveModeStartup {
				t.Fatal("unexpected saved or active model")
			}
		})
	}
	if err := hub.DeleteProvider("b"); err != nil {
		t.Fatal(err)
	}
	if err := hub.ValidateDevelopmentModels(hub.GetSnapshot().Development); err == nil {
		t.Fatal("removed reviewer must stop development")
	}
}
