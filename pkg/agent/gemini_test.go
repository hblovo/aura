package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
)

func TestGeminiModelClientComplete(t *testing.T) {
	tests := []struct {
		name      string
		respBody  string
		wantText  string
		wantTools int
	}{
		{
			name:      "text and functionCall response",
			respBody:  `{"candidates":[{"content":{"role":"model","parts":[{"text":"Checking workspace."},{"functionCall":{"name":"list_dir","args":{"path":"."}}}]}}]}`,
			wantText:  "Checking workspace.",
			wantTools: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/models/gemini-2.5-pro:generateContent" {
					t.Errorf("path = %s, want /models/gemini-2.5-pro:generateContent", r.URL.Path)
				}
				if r.Header.Get("x-goog-api-key") != "gem-key" {
					t.Errorf("x-goog-api-key = %q, want gem-key", r.Header.Get("x-goog-api-key"))
				}
				var req geminiRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if p := req.Contents[0].Parts; len(p) != 2 || p[1].InlineData["data"] != "YWJj" || p[1].InlineData["mimeType"] != "image/png" {
					t.Errorf("expected inline image: %+v", p)
				}
				if req.GenerationConfig == nil || req.GenerationConfig.ThinkingConfig.Budget != 4096 {
					t.Errorf("generationConfig = %+v", req.GenerationConfig)
				}
				if req.SystemInstruction == nil || len(req.Contents) == 0 {
					t.Errorf("unexpected payload: %+v", req)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			client, err := NewGeminiModelClient(NewGeminiModelClientOpt(srv.URL, "gem-key", "gemini-2.5-pro"))
			if err != nil {
				t.Fatalf("NewGeminiModelClient: %v", err)
			}
			resp, err := client.Complete(context.Background(), ModelRequest{
				Images: []defs.InputImage{{MediaType: "image/png", Data: "YWJj"}}, ImageItemID: "photo",
				ReasoningEffort: defs.ReasoningEffortHigh,
				SystemPrompt:    "You are Aura.",
				History: []*defs.Item{
					{ID: "photo", Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: "list dir"}},
				},
				Tools: []ToolDefinition{
					{Name: "list_dir", Description: "list dir", Parameters: json.RawMessage(`{"type":"object"}`)},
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
