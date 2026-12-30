package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/defs"
)

// TestACPAdapterProcess 作为独立子进程发送协议帧，并校验宿主返回的单次审批选项。
func TestACPAdapterProcess(t *testing.T) {
	if os.Getenv("AURA_TEST_ACP") != "1" {
		return
	}
	lines := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	reply := func(id json.RawMessage, result any) {
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result}); err != nil {
			os.Exit(2)
		}
	}
	notify := func(update any) {
		enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "native-session", "update": update}})
	}
	chunk := func(text string) {
		notify(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
	}
	var hook string
	var promptID json.RawMessage
	var input string
	effort := "default"
	configs := []map[string]any{{"id": "effort", "category": "thought_level", "type": "select", "currentValue": "default", "options": []map[string]string{{"value": "default"}, {"value": "low"}, {"value": "high"}}}}
	for lines.Scan() {
		var msg rpcEnvelope
		if json.Unmarshal(lines.Bytes(), &msg) != nil {
			os.Exit(3)
		}
		if (msg.Method == "session/new" || msg.Method == "session/load") && os.Getenv("AURA_TEST_HOOK") != "" {
			var p struct {
				Meta struct {
					ClaudeCode struct {
						Options struct {
							Settings struct {
								Hooks struct {
									UserPromptSubmit []struct{ Hooks []struct{ Command string } }
								}
							}
						}
					}
				} `json:"_meta"`
			}
			if json.Unmarshal(msg.Params, &p) != nil {
				os.Exit(14)
			}
			hook = p.Meta.ClaudeCode.Options.Settings.Hooks.UserPromptSubmit[0].Hooks[0].Command
		}
		switch msg.Method {
		case "initialize":
			reply(msg.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]bool{"image": os.Getenv("AURA_TEST_ACP_NO_IMAGES") != "1"}}})
		case "session/new":
			reply(msg.ID, map[string]any{"sessionId": "native-session", "configOptions": configs})
		case "session/load":
			var loaded struct{ SessionID string }
			if json.Unmarshal(msg.Params, &loaded) != nil || loaded.SessionID != "native-session" {
				os.Exit(4)
			}
			chunk("old reply")
			reply(msg.ID, map[string]any{"configOptions": configs})
		case "session/set_config_option":
			var config struct{ SessionID, ConfigID, Value string }
			if json.Unmarshal(msg.Params, &config) != nil || config.SessionID != "native-session" || config.ConfigID != "effort" {
				os.Exit(12)
			}
			effort = config.Value
			reply(msg.ID, map[string]any{"configOptions": configs})
		case "session/prompt":
			var params struct {
				SessionID string
				Prompt    []struct{ Text, Type, MimeType, Data string }
			}
			if json.Unmarshal(msg.Params, &params) != nil || params.SessionID != "native-session" || len(params.Prompt) == 0 {
				os.Exit(5)
			}
			promptID = msg.ID
			input = params.Prompt[0].Text
			if hook != "" {
				if input != "original" || len(params.Prompt) != 1 || strings.Contains(hook, "history") {
					os.Exit(15)
				}
				parts := strings.Split(hook, "'")
				if len(parts) < 3 {
					os.Exit(16)
				}
				path := parts[1]
				data, err := os.ReadFile(path)
				var output struct {
					HookSpecificOutput struct{ AdditionalContext string }
				}
				if err != nil || json.Unmarshal(data, &output) != nil || output.HookSpecificOutput.AdditionalContext != "rules\n\nhistory" {
					os.Exit(17)
				}
				if os.Getenv("AURA_TEST_HOOK") == "read" && os.Rename(path, path+".sent") != nil {
					os.Exit(18)
				}
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			if input == "image-test" {
				if len(params.Prompt) != 2 || params.Prompt[1].Type != "image" || params.Prompt[1].Data != "YWJj" || params.Prompt[1].MimeType != "image/png" {
					os.Exit(13)
				}
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			if input == "effort" {
				chunk(effort)
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			chunk("one")
			if input == "crash" {
				os.Exit(7)
			}
			if input == "interrupt" {
				continue
			}
			notify(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-1", "title": "read", "rawInput": map[string]string{"path": "README.md"}})
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "approval-request", "method": "session/request_permission", "params": map[string]any{
				"sessionId": "native-session", "toolCall": map[string]string{"toolCallId": "tool-1", "title": "read"},
				"options": []map[string]string{{"kind": "allow_always", "optionId": "persistent"}, {"kind": "allow_once", "optionId": "allow"}, {"kind": "reject_once", "optionId": "reject"}},
			}})
		case "session/cancel":
			reply(promptID, map[string]string{"stopReason": "cancelled"})
		case "":
			var res struct{ Outcome struct{ OptionID string } }
			if json.Unmarshal(msg.Result, &res) != nil || res.Outcome.OptionID != input {
				os.Exit(8)
			}
			status := "completed"
			if input == "reject" {
				status = "failed"
			}
			notify(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-1", "status": status, "rawOutput": "done"})
			chunk("two")
			reply(promptID, map[string]string{"stopReason": "end_turn"})
		default:
			os.Exit(6)
		}
	}
	os.Exit(0)
}

func TestACPSession(t *testing.T) {
	t.Setenv("AURA_TEST_ACP", "1")
	for _, tc := range []struct{ name, prompt, resume string }{
		{"new session grants once", "allow", ""},
		{"restored session rejects once", "reject", "native-session"},
		{"interrupt running prompt", "interrupt", ""},
		{"adapter exits during prompt", "crash", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			opt := NewClaudeACPSessionOpt(t.TempDir(), tc.resume)
			opt.Command = exe
			opt.Args = []string{"-test.run=^TestACPAdapterProcess$"}
			s, err := NewACPSession(opt)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			var items []*defs.Item
			var deltas []string
			approved := false
			callbacks := TurnCallbacks{
				OnDelta: func(_ defs.ItemID, d string) {
					deltas = append(deltas, d)
					if tc.prompt == "interrupt" {
						cancel()
					}
				},
				OnItem: func(_ context.Context, item *defs.Item) error { items = append(items, item); return nil },
				Approve: func(_ context.Context, req defs.ApprovalRequest) (bool, error) {
					if req.ID == "" || req.CallID != "tool-1" {
						t.Errorf("bad approval %+v", req)
					}
					approved = true
					return tc.prompt == "allow", nil
				},
			}
			err = s.RunTurn(ctx, tc.prompt, callbacks)
			if s.GetNativeThreadID() != "native-session" {
				t.Fatalf("session ID %q", s.GetNativeThreadID())
			}
			switch tc.prompt {
			case "interrupt":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupt: %v", err)
				}
			case "crash":
				if err == nil {
					t.Fatal("adapter exit reported success")
				}
			default:
				if err != nil || !approved || !slices.Equal(deltas, []string{"one", "two"}) {
					t.Fatalf("err=%v approval=%v deltas=%v", err, approved, deltas)
				}
				if len(items) != 4 || items[0].Message.Text != "one" || items[1].ToolCall.CallID != "tool-1" || items[2].ToolResult.CallID != "tool-1" || items[2].ToolResult.IsError != (tc.prompt == "reject") || items[3].Message.Text != "two" {
					t.Fatalf("unexpected transcript: %+v", items)
				}
				if err := s.RunTurn(ctx, tc.prompt, callbacks); err != nil {
					t.Fatalf("next turn: %v", err)
				}
			}
		})
	}
}

func TestACPEffortPerTurn(t *testing.T) {
	t.Setenv("AURA_TEST_ACP", "1")
	for _, resume := range []string{"", "native-session"} {
		t.Run("resume="+resume, func(t *testing.T) {
			opt := NewClaudeACPSessionOpt(t.TempDir(), resume)
			opt.Command = os.Args[0]
			opt.Args = []string{"-test.run=^TestACPAdapterProcess$"}
			s, err := NewACPSession(opt)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, tc := range []struct {
				value defs.ReasoningEffort
				want  string
			}{{"max", "high"}, {"low", "low"}, {"", "default"}} {
				var got string
				err := s.RunTurn(ctx, "effort", TurnCallbacks{ReasoningEffort: tc.value, OnDelta: func(_ defs.ItemID, delta string) { got += delta }})
				if err != nil || got != tc.want {
					t.Fatalf("effort %q: got %q / %v, want %q", tc.value, got, err, tc.want)
				}
			}
		})
	}
}

func TestACPImageInput(t *testing.T) {
	t.Setenv("AURA_TEST_ACP", "1")
	for _, tc := range []struct {
		name, disable string
		wantErr       bool
	}{{"supported", "", false}, {"unavailable", "1", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AURA_TEST_ACP_NO_IMAGES", tc.disable)
			opt := NewClaudeACPSessionOpt(t.TempDir(), "")
			opt.Command = os.Args[0]
			opt.Args = []string{"-test.run=^TestACPAdapterProcess$"}
			s, err := NewACPSession(opt)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = s.RunTurn(ctx, "image-test", TurnCallbacks{Images: []defs.InputImage{{MediaType: "image/png", Data: "YWJj"}}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("image prompt: %v", err)
			}
		})
	}
}

func TestClaudeHandoff(t *testing.T) {
	t.Setenv("AURA_TEST_ACP", "1")
	for _, tc := range []struct{ name, resume, hook string }{
		{"new", "", "read"}, {"restored", "native-session", "read"}, {"hook disabled", "native-session", "skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AURA_TEST_HOOK", tc.hook)
			opt := NewClaudeACPSessionOpt(t.TempDir(), tc.resume)
			opt.Command = os.Args[0]
			opt.Args = []string{"-test.run=^TestACPAdapterProcess$"}
			s, err := NewACPSession(opt)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			for i := 0; i < 2; i++ {
				accepted := false
				err = s.RunTurn(ctx, "original", TurnCallbacks{Instructions: "rules", Handoff: "history", OnHandoff: func() { accepted = true }})
				if tc.hook == "skip" {
					if err == nil || !strings.Contains(err.Error(), "UserPromptSubmit") || accepted {
						t.Fatalf("unread handoff: %t %v", accepted, err)
					}
					return
				}
				if err != nil || !accepted {
					t.Fatalf("delivery=%t, err=%v", accepted, err)
				}
			}
		})
	}
}
