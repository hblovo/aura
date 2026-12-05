package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type extensionModel struct {
	requests []ModelRequest
	calls    []*defs.ToolCall
}

func (m *extensionModel) Complete(_ context.Context, req ModelRequest) (ModelResponse, error) {
	m.requests = append(m.requests, req)
	if len(m.requests) == 1 && len(m.calls) > 0 {
		return ModelResponse{ToolCalls: m.calls}, nil
	}
	return ModelResponse{Text: "done"}, nil
}

func writeExtensionFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func runExtensionTurn(t *testing.T, dir, prompt string, model ModelClient) (AgentResult, error) {
	t.Helper()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(dir))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	ag, err := NewAgent(NewAgentOpt(model, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	return ag.Run(t.Context(), prompt, nil)
}
func modelHistory(req ModelRequest) string {
	var b strings.Builder
	for _, item := range req.History {
		if item.Message != nil {
			b.WriteString(item.Message.GetModelText(req.ConversationID))
		}
	}
	return b.String()
}

func TestNativeExtensions(t *testing.T) {
	cfg, home, repo := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("AURA_CONFIG_DIR", cfg)
	t.Setenv("HOME", home)
	project := filepath.Join(repo, "app")
	other := t.TempDir()
	writeExtensionFile(t, filepath.Join(repo, ".git"), "gitdir: unused")
	for path, text := range map[string]string{
		filepath.Join(home, ".agents", "AGENTS.md"): "GLOBAL_RULE",
		filepath.Join(repo, "AGENTS.md"):            "GIT_RULE",
		filepath.Join(project, "AGENTS.md"):         "WORK_RULE",
		filepath.Join(project, "src", "AGENTS.md"):  "FILE_RULE",
		filepath.Join(project, "src", "main.txt"):   "file text",
	} {
		writeExtensionFile(t, path, text)
	}
	plugin := t.TempDir()
	writeExtensionFile(t, filepath.Join(plugin, ".openvaala-plugin", "plugin.yaml"), `name: docs
hooks:
  SessionStart:
    - hooks: [{type: command, command: "echo START_RULE"}]
  UserPromptSubmit:
    - hooks: [{type: command, command: "echo PROMPT_RULE"}]
  PreToolUse:
    - matcher: "Bash"
      hooks: [{type: command, command: "echo guard >&2; exit 2"}]
  PostToolUse:
    - matcher: "read_file"
      hooks:
        - type: command
          command: |
            echo '{"hookSpecificOutput":{"additionalContext":"POST_RESULT"}}'
`)
	skill := "skills/review/SKILL.md"
	header := "---\nname: review\ndescription: >\n  Review changes.\n---\n"
	writeExtensionFile(t, filepath.Join(plugin, skill), header+"BODY_ONE")
	plain := &extensionModel{}
	if _, err := runExtensionTurn(t, project, "before install", plain); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(modelHistory(plain.requests[0]), "docs:review") {
		t.Fatal("plugin visible before install")
	}
	if _, err := extension.InstallPlugin(t.Context(), cfg, plugin); err != nil {
		t.Fatal(err)
	}
	calls := []*defs.ToolCall{
		{CallID: "read", Name: "read_file", Arguments: json.RawMessage(`{"path":"src/main.txt"}`)},
		{CallID: "denied", Name: "bash", Arguments: json.RawMessage(`{"command":"touch unexpected"}`)},
		{CallID: "project", Name: "write_file", Arguments: json.RawMessage(`{"executor":"memory","path":"project/MEMORY.md","content":"PROJECT_NOTE"}`)},
		{CallID: "user", Name: "write_file", Arguments: json.RawMessage(`{"executor":"memory","path":"user/MEMORY.md","content":"USER_NOTE"}`)},
	}
	for _, tc := range []struct {
		name, dir, prompt string
		calls             []*defs.ToolCall
		want, absent      []string
	}{
		{"first", project, "use /docs:review /skill:docs:review", calls, []string{"GLOBAL_RULE", "GIT_RULE", "WORK_RULE", "BODY_ONE", "START_RULE", "PROMPT_RULE"}, []string{"PROJECT_NOTE", "FILE_RULE"}},
		{"later", project, "again", nil, []string{"PROJECT_NOTE", "USER_NOTE", "/docs:review"}, []string{"BODY_ONE", "BODY_TWO"}},
		{"other-project", other, "/docs:review", nil, []string{"BODY_TWO", "USER_NOTE"}, []string{"PROJECT_NOTE", "GIT_RULE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &extensionModel{calls: tc.calls}
			result, err := runExtensionTurn(t, tc.dir, tc.prompt, m)
			if err != nil {
				t.Fatal(err)
			}
			history := modelHistory(m.requests[0])
			for _, want := range tc.want {
				if strings.Count(history, want) != 1 {
					t.Fatalf("expected one %s in %s", want, history)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(history, absent) {
					t.Fatalf("unexpected %s in %s", absent, history)
				}
			}
			if tc.calls == nil {
				return
			}
			if strings.Index(history, "GLOBAL_RULE") > strings.Index(history, "GIT_RULE") || strings.Index(history, "GIT_RULE") > strings.Index(history, "WORK_RULE") {
				t.Fatal("wrong instruction precedence")
			}
			results := map[string]*defs.ToolResult{}
			for _, item := range result.Items {
				if r := item.ToolResult; r != nil {
					results[r.CallID] = r
				}
			}
			if len(results) != 4 || !results["denied"].IsError || !strings.Contains(results["denied"].Output, "guard") ||
				!strings.Contains(results["read"].Output, "FILE_RULE") || !strings.Contains(results["read"].Output, "POST_RESULT") || results["project"].IsError || results["user"].IsError {
				t.Fatalf("tool results: %+v", result.Items)
			}
			if _, err := os.Stat(filepath.Join(project, "unexpected")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("denied command ran")
			}
			writeExtensionFile(t, filepath.Join(cfg, "plugins", "docs", skill), header+"BODY_TWO")
		})
	}
}
