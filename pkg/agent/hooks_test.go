package agent

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
)

func TestHookDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, event, handler, prompt string
		call                         bool
		wantError, wantResult        string
		wantSteps                    int
	}{
		{name: "reject submitted prompt", event: "UserPromptSubmit", handler: "echo rejected >&2; exit 2", prompt: "reject this", wantError: "rejected"},
		{name: "explicit missing skill", event: "Stop", handler: "true", prompt: "/skill:missing", wantError: "not available"},
		{name: "replace tool arguments", event: "PreToolUse", handler: `echo '{"hookSpecificOutput":{"updatedInput":{"command":"echo rewritten"}}}'`, call: true, wantResult: "exit_code=0\nrewritten", wantSteps: 2},
		{name: "request one more model step", event: "Stop", handler: `case "$(cat)" in *'"stop_hook_active":true'*) ;; *) echo '{"decision":"block","reason":"verify again"}';; esac`, wantSteps: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := t.TempDir()
			t.Setenv("AURA_CONFIG_DIR", cfg)
			t.Setenv("HOME", t.TempDir())
			writeExtensionFile(t, filepath.Join(cfg, "hooks", "guard.yaml"), "hooks:\n  "+tc.event+":\n    - hooks:\n        - type: command\n          command: |\n            "+tc.handler+"\n")
			m := &extensionModel{}
			if tc.call {
				m.calls = []*defs.ToolCall{{Name: "bash", CallID: "original", Arguments: json.RawMessage(`{"command":"echo original"}`)}}
			}
			prompt := tc.prompt
			if prompt == "" {
				prompt = "run"
			}
			result, err := runExtensionTurn(t, t.TempDir(), prompt, m)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || len(m.requests) != 0 {
					t.Fatalf("error=%v requests=%d", err, len(m.requests))
				}
				return
			}
			if err != nil || result.Steps != tc.wantSteps {
				t.Fatalf("steps=%d err=%v", result.Steps, err)
			}
			if tc.call {
				r := result.Items[2].ToolResult
				if r == nil || r.CallID != "original" || r.IsError || !strings.Contains(r.Output, tc.wantResult) {
					t.Fatalf("unexpected result %+v", r)
				}
			}
		})
	}
}
