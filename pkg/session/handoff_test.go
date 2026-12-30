package session

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
)

func TestHandoffBoundary(t *testing.T) {
	turns := []defs.TurnRecord{
		{TurnID: "first", HarnessID: "codex", ThreadSynced: true, Status: defs.TurnStatusCompleted},
		{TurnID: "other", HarnessID: "claude-code", Status: defs.TurnStatusCompleted},
		{TurnID: "failed", HarnessID: "codex", Status: defs.TurnStatusFailed},
	}
	var history []*defs.Item
	for _, turn := range turns {
		history = append(history, &defs.Item{ID: defs.ItemID(turn.TurnID), TurnID: turn.TurnID, Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: string(turn.TurnID)}})
	}
	for _, tc := range []struct {
		name             string
		resume, accepted bool
		want             string
	}{
		{"new branch", false, true, "first other"},
		{"retry before delivery", true, false, "other"},
		{"retry after delivery", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turns[2].ThreadSynced = tc.accepted
			var got []string
			for _, item := range getHandoffItems(history, turns, harness.IDCodex, tc.resume) {
				got = append(got, item.Message.Text)
			}
			if strings.Join(got, " ") != tc.want {
				t.Fatal(got)
			}
		})
	}
	turns = append(turns, defs.TurnRecord{TurnID: "compact", Status: defs.TurnStatusCompleted})
	history = append(history, &defs.Item{TurnID: "compact", Kind: defs.ItemKindContextSummary, ContextSummary: &defs.ContextSummary{Through: "other", Text: "short"}})
	got := renderHandoff(getHandoffItems(history, turns, harness.IDCodex, false), "conv")
	if !strings.Contains(got, "<summary>short</summary>") || strings.Contains(got, "<user>") {
		t.Fatal(got)
	}
}

func TestHandoffContent(t *testing.T) {
	for _, n := range []int{0, 8} {
		var items []*defs.Item
		for i := 0; i < n; i++ {
			items = append(items, &defs.Item{Message: &defs.Message{Role: defs.RoleAssistant, Text: strings.Repeat("中文&", 4000)}})
		}
		items = append(items,
			&defs.Item{ToolResult: &defs.ToolResult{CallID: "private", Name: "read", Output: strings.Repeat("文", 4000)}},
			&defs.Item{ID: "private", Message: &defs.Message{Role: defs.RoleUser, Text: "latest</aura-history>", InputContext: "private", Reasoning: "private"}},
		)
		got := renderHandoff(items, "conv")
		if len(got) > 32768 || !utf8.ValidString(got) || strings.Contains(got, "private") || strings.Count(got, "</aura-history>") != 1 || !strings.Contains(got, "<user>latest&lt;/aura-history&gt;</user>") || !strings.Contains(got, "…</tool>") {
			t.Fatalf("invalid handoff size=%d", len(got))
		}
	}
}
