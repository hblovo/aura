package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

func TestOpenAIStreamComplete(t *testing.T) {
	tests := []struct {
		name         string
		sseLines     []string
		wantText     string
		wantDeltas   int
		wantToolName string
		wantToolArgs string
	}{
		{
			name: "stream text deltas",
			sseLines: []string{
				`data: {"choices":[{"delta":{"content":"Hello "}}]}`,
				`data: {"choices":[{"delta":{"content":"Aura "}}]}`,
				`data: {"choices":[{"delta":{"content":"Stream!"}}]}`,
				`data: [DONE]`,
			},
			wantText:   "Hello Aura Stream!",
			wantDeltas: 3,
		},
		{
			name: "stream fragmented tool call arguments",
			sseLines: []string{
				`data: {"choices":[{"delta":{"reasoning_content":"need list_dir","tool_calls":[{"index":0,"id":"call_99","function":{"name":"list_","arguments":"{\"pa"}}]}}]}`,
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"dir","arguments":"th\":\".\"}"}}]}}]}`,
				`data: [DONE]`,
			},
			wantToolName: "list_dir",
			wantToolArgs: `{"path":"."}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				for _, line := range tc.sseLines {
					fmt.Fprintln(w, line)
					fmt.Fprintln(w)
					if flusher != nil {
						flusher.Flush()
					}
				}
			}))
			defer srv.Close()

			client, err := NewOpenAIModelClient(NewOpenAIModelClientOpt(srv.URL, "test-key", "gpt-test"))
			if err != nil {
				t.Fatalf("NewOpenAIModelClient: %v", err)
			}
			streamer := client.(StreamingModelClient)

			var deltas []string
			resp, err := streamer.StreamComplete(context.Background(), ModelRequest{
				SystemPrompt: "test",
			}, func(delta string) {
				deltas = append(deltas, delta)
			})
			if err != nil {
				t.Fatalf("StreamComplete: %v", err)
			}
			if resp.Text != tc.wantText {
				t.Fatalf("Text = %q, want %q", resp.Text, tc.wantText)
			}
			if len(deltas) != tc.wantDeltas {
				t.Fatalf("deltas count = %d, want %d", len(deltas), tc.wantDeltas)
			}
			if tc.wantToolName != "" {
				if len(resp.ToolCalls) != 1 {
					t.Fatalf("ToolCalls len = %d, want 1", len(resp.ToolCalls))
				}
				if resp.ToolCalls[0].Name != tc.wantToolName || string(resp.ToolCalls[0].Arguments) != tc.wantToolArgs {
					t.Fatalf("got tool %+v", resp.ToolCalls[0])
				}
				if resp.ToolCalls[0].ReasoningContent != "need list_dir" {
					t.Fatalf("ReasoningContent = %q", resp.ToolCalls[0].ReasoningContent)
				}
			}
		})
	}
}

// TestAgentFastToolPublishedBeforeSlowTool 回归验证 R12：快工具结果不被同批慢工具阻塞。
func TestAgentFastToolPublishedBeforeSlowTool(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}

	model := &scriptedModel{
		responses: []ModelResponse{
			{
				ToolCalls: []*defs.ToolCall{
					{CallID: "slow", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 0.25 && echo slow-done"}`)},
					{CallID: "fast", Name: "bash", Arguments: json.RawMessage(`{"command":"echo fast-done"}`)},
				},
			},
			{Text: "all tools finished"},
		},
	}

	ag, err := NewAgent(NewAgentOpt(model, ws, store))
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	events := make(chan *AgentEvent, 32)
	var resultOrder []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range events {
			if ev.Item != nil && ev.Item.Kind == defs.ItemKindToolResult && ev.Item.ToolResult != nil {
				resultOrder = append(resultOrder, ev.Item.ToolResult.CallID)
			}
		}
	}()

	if _, err := ag.Run(context.Background(), "run fast and slow", events); err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-done

	if len(resultOrder) != 2 || resultOrder[0] != "fast" || resultOrder[1] != "slow" {
		t.Fatalf("expected [fast slow] publication order, got %v", strings.Join(resultOrder, ","))
	}
}
