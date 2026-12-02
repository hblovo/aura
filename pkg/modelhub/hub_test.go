package modelhub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"},{"id":"deepseek-reasoner"}]}`))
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
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5"}]}`))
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
