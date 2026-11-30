package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type scriptedModel struct {
	responses []ModelResponse
	index     int
}

func (m *scriptedModel) Complete(_ context.Context, _ ModelRequest) (ModelResponse, error) {
	if m.index >= len(m.responses) {
		return ModelResponse{Text: "done"}, nil
	}
	resp := m.responses[m.index]
	m.index++
	return resp, nil
}

func TestAgentRunLoop(t *testing.T) {
	tests := []struct {
		name          string
		responses     []ModelResponse
		wantSteps     int
		wantFinalText string
	}{
		{
			name: "write then read file in parallel tool loop",
			responses: []ModelResponse{
				{
					ToolCalls: []*defs.ToolCall{
						{
							CallID:    "c1",
							Name:      "write_file",
							Arguments: json.RawMessage(`{"path":"note.txt","content":"aura-mvp"}`),
						},
					},
				},
				{
					ToolCalls: []*defs.ToolCall{
						{
							CallID:    "c2",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"path":"note.txt"}`),
						},
						{
							CallID:    "c3",
							Name:      "list_dir",
							Arguments: json.RawMessage(`{"path":"."}`),
						},
					},
				},
				{
					Text: "Verified note.txt contains aura-mvp.",
				},
			},
			wantSteps:     3,
			wantFinalText: "Verified note.txt contains aura-mvp.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				t.Fatalf("NewLocalWorkspace: %v", err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			if err != nil {
				t.Fatalf("NewFileLogStorage: %v", err)
			}

			ag, err := NewAgent(NewAgentOpt(&scriptedModel{responses: tc.responses}, ws, store))
			if err != nil {
				t.Fatalf("NewAgent: %v", err)
			}

			events := make(chan *AgentEvent, 32)
			var seen int
			doneEvents := make(chan struct{})
			go func() {
				defer close(doneEvents)
				for range events {
					seen++
				}
			}()

			result, err := ag.Run(context.Background(), "create and verify note.txt", events)
			<-doneEvents
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if result.Steps != tc.wantSteps {
				t.Fatalf("Steps = %d, want %d", result.Steps, tc.wantSteps)
			}
			if seen != len(result.Items) {
				t.Fatalf("seen events = %d, want %d", seen, len(result.Items))
			}

			last := result.Items[len(result.Items)-1]
			if last.Kind != defs.ItemKindMessage || last.Message == nil || !strings.Contains(last.Message.Text, tc.wantFinalText) {
				t.Fatalf("unexpected final item: %+v", last)
			}

			page, err := store.List(context.Background(), storage.ListLogEntriesRequest{
				Path:     storage.StreamPath(result.ConversationID),
				StreamID: storage.StreamID(result.SessionID),
			})
			if err != nil {
				t.Fatalf("store.List: %v", err)
			}
			if len(page.Items) != len(result.Items) {
				t.Fatalf("persisted %d items, want %d", len(page.Items), len(result.Items))
			}
		})
	}
}
