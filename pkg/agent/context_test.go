package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type contextTestModel struct {
	requests   []ModelRequest
	summaryErr error
	cancel     context.CancelFunc
	readFile   bool
}

func (m *contextTestModel) Complete(_ context.Context, req ModelRequest) (ModelResponse, error) {
	m.requests = append(m.requests, req)
	if len(req.Tools) == 0 {
		if m.cancel != nil {
			m.cancel()
		}
		return ModelResponse{Text: "保留设计目标与已完成检查"}, m.summaryErr
	}
	if m.readFile {
		m.readFile = false
		return ModelResponse{ToolCalls: []*defs.ToolCall{{CallID: "inspect", Name: "read_file", Arguments: json.RawMessage(`{"path":"large.txt"}`)}}}, nil
	}
	return ModelResponse{Text: "continued"}, nil
}

func TestContextCompaction(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		manual, failed, canceled, tool, oversized bool
	}{
		{name: "automatic with long history"},
		{name: "manual short history", manual: true},
		{name: "failed summary preserves original", manual: true, failed: true},
		{name: "canceled summary preserves original", manual: true, canceled: true},
		{name: "large tool result within first turn", tool: true},
		{name: "single oversized user input", oversized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			model := &contextTestModel{readFile: tc.tool}
			if tc.canceled {
				model.cancel = cancel
			}
			if tc.failed {
				model.summaryErr = errors.New("provider unavailable")
			}
			opt := NewAgentOpt(model, ws, store)
			opt.TurnID = "new"
			opt.ContextBudgetTokens = 1024
			opt.CompactOnly = tc.manual
			source := "legacy-text"
			if !tc.manual {
				source += strings.Repeat("长", 1500)
			}
			opt.InitialHistory = []*defs.Item{{ID: "old", TurnID: "previous", Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: source}}}
			if tc.tool || tc.oversized {
				opt.InitialHistory = nil
			}
			if tc.tool {
				if err := ws.WriteFile(ctx, "large.txt", []byte(strings.Repeat("证据", 1200)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			input := "继续执行"
			if tc.oversized {
				input = strings.Repeat("问", 2200)
			}
			agent, err := NewAgent(opt)
			if err != nil {
				t.Fatal(err)
			}
			result, err := agent.Run(ctx, input, nil)
			if tc.failed || tc.canceled || tc.oversized {
				if err == nil {
					t.Fatal("expected failure")
				}
				if tc.oversized {
					if len(model.requests) != 0 || len(result.Items) != 1 || result.Items[0].Message.Text != input {
						t.Fatal("oversized input was sent or lost")
					}
				} else if len(result.Items) != 1 || result.Items[0].Message.Text != source {
					t.Fatal("original history changed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var marker *defs.ContextSummary
			for _, item := range result.Items {
				if item.Kind == defs.ItemKindContextSummary {
					marker = item.ContextSummary
				}
			}
			if marker == nil || marker.Through == "" {
				t.Fatal("missing checkpoint")
			}
			if tc.manual {
				if len(model.requests) != 1 || len(model.requests[0].Tools) != 0 || len(result.Items) != 2 || result.Items[0].Message.Text != source {
					t.Fatal("manual compaction changed transcript or ran tools")
				}
				if GetContextBudget(result.Items, opt.SystemPrompt, opt.ContextBudgetTokens).CanCompact {
					t.Fatal("summary alone is compactable")
				}
				return
			}
			if len(model.requests) < 3 {
				t.Fatal("expected multi-part compaction")
			}
			final := model.requests[len(model.requests)-1]
			if len(final.History) != 2 || final.History[0].Message == nil || !strings.Contains(final.History[0].Message.Text, marker.Text) || final.History[1].Message.Text != input {
				t.Fatalf("unexpected model context: %+v", final.History)
			}
			if !tc.tool && marker.Through != "old" {
				t.Fatal("latest user input was summarized")
			}
			var summaryCalls int
			for _, req := range model.requests {
				if len(req.Tools) != 0 {
					continue
				}
				summaryCalls++
				if len(req.History) != 1 || estimateTokens(req.History[0].Message.Text)+estimateTokens(req.SystemPrompt) > opt.ContextBudgetTokens {
					t.Fatal("summary request exceeded budget")
				}
				if summaryCalls > 1 && !strings.Contains(req.History[0].Message.Text, marker.Text) {
					t.Fatal("previous partial summary lost")
				}
			}
			if summaryCalls < 2 {
				t.Fatal("expected multiple budgeted summary requests")
			}
		})
	}
}

func TestContextRetainsRecentToolBatch(t *testing.T) {
	for _, size := range []int{1200, 4000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			model := &contextTestModel{}
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			opt := NewAgentOpt(model, ws, store)
			opt.ContextBudgetTokens = 1024
			opt.TurnID = "next"
			opt.InitialHistory = []*defs.Item{
				{ID: "early", TurnID: "prior", Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: strings.Repeat("长", size)}},
				{ID: "question", TurnID: "recent", Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: "读取文件"}},
				{ID: "a", TurnID: "recent", Kind: defs.ItemKindToolCall, ToolCall: &defs.ToolCall{Name: "read_file", CallID: "a"}},
				{ID: "b", TurnID: "recent", Kind: defs.ItemKindToolCall, ToolCall: &defs.ToolCall{Name: "read_file", CallID: "b"}},
				{ID: "rb", TurnID: "recent", Kind: defs.ItemKindToolResult, ToolResult: &defs.ToolResult{Name: "read_file", CallID: "b", Output: "B"}},
				{ID: "ra", TurnID: "recent", Kind: defs.ItemKindToolResult, ToolResult: &defs.ToolResult{Name: "read_file", CallID: "a", Output: "A"}},
			}
			ag, err := NewAgent(opt)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ag.Run(context.Background(), "接着做", nil)
			if err != nil {
				t.Fatal(err)
			}
			req := model.requests[len(model.requests)-1]
			if len(req.History) != 7 || req.History[0].ContextSummary == nil || req.History[0].ContextSummary.Through != "early" || req.SystemPrompt != opt.SystemPrompt {
				t.Fatal("missing summary, recent batch, or system rules")
			}
			for i, id := range []defs.ItemID{"question", "a", "b", "rb", "ra"} {
				if req.History[i+1].ID != id {
					t.Fatal("tool batch split or reordered")
				}
			}
		})
	}
}
