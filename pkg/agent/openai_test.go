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
		name              string
		sseLines          []string
		wantText          string
		wantReasoning     string
		wantTextDeltas    int
		wantReasonDeltas  int
		wantToolName      string
		wantToolArgs      string
		wantToolReasoning string
	}{
		{
			name: "stream text deltas",
			sseLines: []string{
				`data: {"choices":[{"delta":{"content":"Hello "}}]}`,
				`data: {"choices":[{"delta":{"content":"Aura "}}]}`,
				`data: {"choices":[{"delta":{"content":"Stream!"}}]}`,
				`data: [DONE]`,
			},
			wantText:       "Hello Aura Stream!",
			wantTextDeltas: 3,
		},
		{
			name: "stream reasoning then content deltas",
			sseLines: []string{
				`data: {"choices":[{"delta":{"reasoning_content":"step 1, "}}]}`,
				`data: {"choices":[{"delta":{"reasoning":"step 2"}}]}`,
				`data: {"choices":[{"delta":{"content":"Final "}}]}`,
				`data: {"choices":[{"delta":{"content":"Answer"}}]}`,
				`data: [DONE]`,
			},
			wantText:         "Final Answer",
			wantReasoning:    "step 1, step 2",
			wantTextDeltas:   2,
			wantReasonDeltas: 2,
		},
		{
			name: "stream fragmented tool call arguments",
			sseLines: []string{
				`data: {"choices":[{"delta":{"reasoning_content":"need list_dir","tool_calls":[{"index":0,"id":"call_99","function":{"name":"list_","arguments":"{\"pa"}}]}}]}`,
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"dir","arguments":"th\":\".\"}"}}]}}]}`,
				`data: [DONE]`,
			},
			wantReasoning:     "need list_dir",
			wantReasonDeltas:  1,
			wantToolName:      "list_dir",
			wantToolArgs:      `{"path":"."}`,
			wantToolReasoning: "need list_dir",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Effort string `json:"reasoning_effort"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Effort != "max" {
					t.Errorf("Kimi stream effort = %q, err = %v", payload.Effort, err)
				}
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

			client, err := NewOpenAIModelClient(NewOpenAIModelClientOpt(srv.URL, "test-key", "kimi-k3.1-pro"))
			if err != nil {
				t.Fatalf("NewOpenAIModelClient: %v", err)
			}
			streamer := client.(StreamingModelClient)

			var textDeltas, reasonDeltas []string
			resp, err := streamer.StreamComplete(context.Background(), ModelRequest{
				SystemPrompt:    "test",
				ReasoningEffort: defs.ReasoningEffortXHigh,
			}, func(delta StreamDelta) {
				if delta.Kind == defs.DeltaKindReasoning {
					reasonDeltas = append(reasonDeltas, delta.Text)
				} else {
					textDeltas = append(textDeltas, delta.Text)
				}
			})
			if err != nil {
				t.Fatalf("StreamComplete: %v", err)
			}
			if resp.Text != tc.wantText {
				t.Fatalf("Text = %q, want %q", resp.Text, tc.wantText)
			}
			if resp.Reasoning != tc.wantReasoning {
				t.Fatalf("Reasoning = %q, want %q", resp.Reasoning, tc.wantReasoning)
			}
			if len(textDeltas) != tc.wantTextDeltas {
				t.Fatalf("text deltas count = %d, want %d", len(textDeltas), tc.wantTextDeltas)
			}
			if len(reasonDeltas) != tc.wantReasonDeltas {
				t.Fatalf("reasoning deltas count = %d, want %d", len(reasonDeltas), tc.wantReasonDeltas)
			}
			if tc.wantToolName != "" {
				if len(resp.ToolCalls) != 1 {
					t.Fatalf("ToolCalls len = %d, want 1", len(resp.ToolCalls))
				}
				if resp.ToolCalls[0].Name != tc.wantToolName || string(resp.ToolCalls[0].Arguments) != tc.wantToolArgs {
					t.Fatalf("got tool %+v", resp.ToolCalls[0])
				}
				if resp.ToolCalls[0].ReasoningContent != tc.wantToolReasoning {
					t.Fatalf("ReasoningContent = %q, want %q", resp.ToolCalls[0].ReasoningContent, tc.wantToolReasoning)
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
