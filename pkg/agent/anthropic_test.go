package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
)

func TestAnthropicModelClientComplete(t *testing.T) {
	tests := []struct {
		name      string
		respBody  string
		wantText  string
		wantTools int
	}{
		{
			name:      "text and tool_use response",
			respBody:  `{"content":[{"type":"text","text":"Let me check."},{"type":"tool_use","id":"toolu_1","name":"read_file","input":{"path":"go.mod"}}]}`,
			wantText:  "Let me check.",
			wantTools: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/messages" {
					t.Errorf("path = %s, want /v1/messages", r.URL.Path)
				}
				if r.Header.Get("x-api-key") != "ant-key" {
					t.Errorf("x-api-key = %q, want ant-key", r.Header.Get("x-api-key"))
				}
				if r.Header.Get("anthropic-version") == "" {
					t.Errorf("missing anthropic-version header")
				}
				var req anthropicRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if req.Model != "claude-sonnet-4-5" || len(req.Messages) == 0 {
					t.Errorf("unexpected payload: %+v", req)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			client, err := NewAnthropicModelClient(NewAnthropicModelClientOpt(srv.URL, "ant-key", "claude-sonnet-4-5"))
			if err != nil {
				t.Fatalf("NewAnthropicModelClient: %v", err)
			}
			resp, err := client.Complete(context.Background(), ModelRequest{
				SystemPrompt: "You are Aura.",
				History: []*defs.Item{
					{Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: "read go.mod"}},
				},
				Tools: []ToolDefinition{
					{Name: "read_file", Description: "read file", Parameters: json.RawMessage(`{"type":"object"}`)},
				},
			})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if resp.Text != tc.wantText || len(resp.ToolCalls) != tc.wantTools {
				t.Fatalf("got text=%q tools=%d, want text=%q tools=%d", resp.Text, len(resp.ToolCalls), tc.wantText, tc.wantTools)
			}
		})
	}
}
