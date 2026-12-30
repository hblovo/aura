package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/defs"
)

// TestHelperCodexAppServer 作为真实 OS 子进程运行，模拟 Codex app-server 的 stdio JSON-RPC 2.0 协议行为。
func TestHelperCodexAppServer(t *testing.T) {
	if os.Getenv("AURA_TEST_CODEX_HELPER") != "1" {
		return
	}
	mode := os.Getenv("AURA_TEST_CODEX_MODE")
	scanner := bufio.NewScanner(os.Stdin)
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}

	var turnID string
	turnNumber := 0
	for scanner.Scan() {
		var env rpcEnvelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			continue
		}
		switch env.Method {
		case "initialize":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"serverInfo": map[string]string{"name": "fake-codex"}}})
		case "initialized":
			// notification
		case "model/list":
			writeJSON(map[string]any{"id": env.ID, "result": map[string]any{"data": []any{map[string]any{"model": "fixture", "defaultReasoningEffort": "medium", "supportedReasoningEfforts": []map[string]string{{"reasoningEffort": "low"}, {"reasoningEffort": "medium"}, {"reasoningEffort": "high"}}}}}})
		case "thread/start":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"model": "fixture", "thread": map[string]string{"id": "thr_created_1"}}})
		case "thread/resume":
			var p struct {
				ThreadID string `json:"threadId"`
			}
			_ = json.Unmarshal(env.Params, &p)
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"thread": map[string]string{"id": p.ThreadID}}})
		case "thread/inject_items":
			var p struct {
				ThreadID string
				Items    []struct {
					Role    string
					Content []struct{ Type, Text string }
				}
			}
			if json.Unmarshal(env.Params, &p) != nil || p.ThreadID == "" || len(p.Items) != 1 || p.Items[0].Role != "developer" || len(p.Items[0].Content) != 1 || p.Items[0].Content[0].Text != "rules\n\nhistory" {
				os.Exit(14)
			}
			writeJSON(map[string]any{"id": env.ID, "result": map[string]string{}})
		case "turn/start":
			turnNumber++
			turnID = fmt.Sprintf("turn_%d", turnNumber)
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"turn": map[string]string{"id": turnID}}})

			switch mode {
			case "handoff":
				var p struct{ Input []struct{ Type, Text string } }
				if json.Unmarshal(env.Params, &p) != nil || len(p.Input) != 1 || p.Input[0].Type != "text" || p.Input[0].Text != "original" {
					os.Exit(15)
				}
				writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]string{"id": turnID, "status": "completed"}}})
			case "sequence":
				if turnNumber == 1 {
					writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]string{"id": turnID, "status": "completed"}}})
					continue
				}
				for _, status := range []string{os.Getenv("AURA_TEST_STALE"), "completed"} {
					stale := map[string]any{"id": "turn_1", "status": status}
					if status == "failed" {
						stale["error"] = map[string]string{"message": "stale"}
					}
					writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": stale}})
				}
				fallthrough
			case "terminal":
				writeJSON(map[string]any{"method": "turn/completed", "params": json.RawMessage(os.Getenv("AURA_TEST_COMPLETION"))})
			case "image":
				var p struct{ Input []struct{ Type, URL string } }
				if json.Unmarshal(env.Params, &p) != nil || len(p.Input) != 2 || p.Input[1].Type != "image" || p.Input[1].URL != "data:image/png;base64,YWJj" {
					os.Exit(13)
				}
				writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]string{"id": turnID, "status": "completed"}}})
			case "effort":
				var p struct{ Effort string }
				_ = json.Unmarshal(env.Params, &p)
				writeJSON(map[string]any{"method": "item/agentMessage/delta", "params": map[string]string{"itemId": "effort", "delta": p.Effort}})
				writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]string{"id": turnID, "status": "completed"}}})
			case "crash":
				fmt.Fprintln(os.Stderr, "simulated fatal crash")
				os.Exit(2)

			case "wait_interrupt":
				// 挂起直到收到 turn/interrupt。

			case "approval_and_stream":
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "item/started",
					"params":  map[string]any{"item": map[string]any{"id": "cmd_1", "type": "commandExecution", "command": "git status"}},
				})
				// 向宿主发起服务端审批请求，等待宿主的响应帧。
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv_appr_1",
					"method":  "item/commandExecution/requestApproval",
					"params":  map[string]any{"itemId": "cmd_1", "command": "rm -rf build", "reason": "clean build artifacts"},
				})
				if scanner.Scan() {
					var decisionEnv struct {
						Result struct {
							Decision string `json:"decision"`
						} `json:"result"`
					}
					_ = json.Unmarshal(scanner.Bytes(), &decisionEnv)
					status := "completed"
					out := "cleaned"
					if decisionEnv.Result.Decision != "accept" {
						status = "declined"
						out = ""
					}
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "item/completed",
						"params":  map[string]any{"item": map[string]any{"id": "cmd_1", "type": "commandExecution", "status": status, "aggregatedOutput": out}},
					})
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "item/agentMessage/delta",
						"params":  map[string]any{"itemId": "msg_1", "delta": "Decision was: "},
					})
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "item/agentMessage/delta",
						"params":  map[string]any{"itemId": "msg_1", "delta": decisionEnv.Result.Decision},
					})
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "item/completed",
						"params":  map[string]any{"item": map[string]any{"id": "msg_1", "type": "agentMessage", "text": ""}},
					})
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "turn/completed",
						"params":  map[string]any{"turn": map[string]any{"id": turnID, "status": "completed"}},
					})
				}
			}
		case "turn/interrupt":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{}})
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "turn/completed",
				"params":  map[string]any{"turn": map[string]any{"id": turnID, "status": "interrupted"}},
			})
		}
	}
	os.Exit(0)
}

func helperCodexOpt(t *testing.T, mode, resumeID string) CodexSessionOpt {
	t.Helper()
	return CodexSessionOpt{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperCodexAppServer$"},
		Env: []string{
			"AURA_TEST_CODEX_HELPER=1",
			"AURA_TEST_CODEX_MODE=" + mode,
		},
		WorkspaceDir:   t.TempDir(),
		ResumeThreadID: resumeID,
	}
}

func TestCodexSessionLifecycle(t *testing.T) {
	t.Run("handshake, approval accept, delta stream, and resume", func(t *testing.T) {
		sess, err := NewCodexSession(helperCodexOpt(t, "approval_and_stream", ""))
		if err != nil {
			t.Fatalf("NewCodexSession: %v", err)
		}
		defer sess.Close()

		var deltas []string
		var items []*defs.Item
		approvedCalled := false

		err = sess.RunTurn(context.Background(), "clean and build", TurnCallbacks{
			OnDelta: func(_ defs.ItemID, delta string) {
				deltas = append(deltas, delta)
			},
			OnItem: func(_ context.Context, item *defs.Item) error {
				items = append(items, item)
				return nil
			},
			Approve: func(_ context.Context, req defs.ApprovalRequest) (bool, error) {
				approvedCalled = true
				if !strings.Contains(req.Summary, "rm -rf build") {
					t.Errorf("unexpected approval summary: %q", req.Summary)
				}
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if !approvedCalled {
			t.Fatalf("expected approval callback to be invoked")
		}
		if sess.GetNativeThreadID() != "thr_created_1" {
			t.Fatalf("NativeThreadID = %q, want thr_created_1", sess.GetNativeThreadID())
		}
		if strings.Join(deltas, "") != "Decision was: accept" {
			t.Fatalf("deltas = %q", strings.Join(deltas, ""))
		}
		if len(items) != 3 {
			t.Fatalf("items len = %d, want 3 (tool_call, tool_result, message)", len(items))
		}

		// 验证使用已保存的 NativeThreadID 恢复线程。
		resumed, err := NewCodexSession(helperCodexOpt(t, "approval_and_stream", "thr_resumed_42"))
		if err != nil {
			t.Fatalf("NewCodexSession resume: %v", err)
		}
		defer resumed.Close()
		err = resumed.RunTurn(context.Background(), "check status", TurnCallbacks{
			Approve: func(_ context.Context, _ defs.ApprovalRequest) (bool, error) { return false, nil },
		})
		if err != nil {
			t.Fatalf("RunTurn resumed: %v", err)
		}
		if resumed.GetNativeThreadID() != "thr_resumed_42" {
			t.Fatalf("resumed thread id = %q, want thr_resumed_42", resumed.GetNativeThreadID())
		}
	})

	t.Run("mid-turn interrupt cancels cleanly", func(t *testing.T) {
		sess, err := NewCodexSession(helperCodexOpt(t, "wait_interrupt", ""))
		if err != nil {
			t.Fatalf("NewCodexSession: %v", err)
		}
		defer sess.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		err = sess.RunTurn(ctx, "long job", TurnCallbacks{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded, got %v", err)
		}
	})

	t.Run("unexpected child process crash surfaces explicit error", func(t *testing.T) {
		sess, err := NewCodexSession(helperCodexOpt(t, "crash", ""))
		if err != nil {
			t.Fatalf("NewCodexSession: %v", err)
		}
		defer sess.Close()

		err = sess.RunTurn(context.Background(), "trigger crash", TurnCallbacks{})
		if err == nil || !strings.Contains(err.Error(), "exited unexpectedly") {
			t.Fatalf("expected unexpected exit error, got %v", err)
		}
	})
}

func TestCodexEffortPerTurn(t *testing.T) {
	s, err := NewCodexSession(helperCodexOpt(t, "effort", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		value defs.ReasoningEffort
		want  string
	}{{"max", "high"}, {"", "medium"}, {"low", "low"}} {
		var got string
		err := s.RunTurn(ctx, "effort", TurnCallbacks{ReasoningEffort: tc.value, OnDelta: func(_ defs.ItemID, delta string) { got += delta }})
		if err != nil || got != tc.want {
			t.Fatalf("effort %q: got %q / %v, want %q", tc.value, got, err, tc.want)
		}
	}
}

func TestCodexImageInput(t *testing.T) {
	s, err := NewCodexSession(helperCodexOpt(t, "image", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.RunTurn(ctx, "inspect", TurnCallbacks{Images: []defs.InputImage{{MediaType: "image/png", Data: "YWJj"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestCodexTurnCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, params string
		wantErr      error
		message      string
	}{
		{"completed", `{"turn":{"id":"turn_1","status":"completed"}}`, nil, ""},
		{"interrupted", `{"turn":{"id":"turn_1","status":"interrupted"}}`, context.Canceled, ""},
		{"failed", `{"turn":{"id":"turn_1","status":"failed","error":{"message":"quota exhausted"}}}`, nil, "quota exhausted"},
		{"missing ID", `{"turn":{"status":"completed"}}`, nil, ""},
		{"missing", `{"turn":{"id":"turn_1"}}`, nil, ""},
		{"unknown", `{"turn":{"id":"turn_1","status":"unexpected"}}`, nil, ""},
		{"malformed", `{"turn":{"id":"turn_1","status":"completed","error":42}}`, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt := helperCodexOpt(t, "terminal", "")
			opt.Env = append(opt.Env, "AURA_TEST_COMPLETION="+tc.params)
			sess, err := NewCodexSession(opt)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var messages []string
			err = sess.RunTurn(ctx, "test", TurnCallbacks{OnItem: func(_ context.Context, item *defs.Item) error {
				if item.Kind == defs.ItemKindError {
					messages = append(messages, item.Error.Message)
				}
				return nil
			}})
			switch {
			case tc.name == "completed":
				if err != nil {
					t.Fatal(err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
			case tc.message != "":
				if err == nil || err.Error() != tc.message || len(messages) != 1 || messages[0] != tc.message {
					t.Fatalf("error %v, events %v", err, messages)
				}
			default:
				if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected protocol error, got %v", err)
				}
			}
		})
	}
}

func TestCodexConsecutiveTurnCompletion(t *testing.T) {
	for _, tc := range []struct {
		stale, status string
		want          error
	}{
		{"failed", "completed", nil},
		{"completed", "interrupted", context.Canceled},
	} {
		t.Run(tc.stale, func(t *testing.T) {
			opt := helperCodexOpt(t, "sequence", "")
			opt.Env = append(opt.Env, "AURA_TEST_STALE="+tc.stale, "AURA_TEST_COMPLETION="+fmt.Sprintf(`{"turn":{"id":"turn_2","status":%q}}`, tc.status))
			sess, err := NewCodexSession(opt)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := sess.RunTurn(ctx, "first", TurnCallbacks{}); err != nil {
				t.Fatal(err)
			}
			err = sess.RunTurn(ctx, "second", TurnCallbacks{OnItem: func(_ context.Context, item *defs.Item) error {
				if item.Kind == defs.ItemKindError {
					t.Errorf("unexpected error event: %v", item.Error)
				}
				return nil
			}})
			if !errors.Is(err, tc.want) {
				t.Fatalf("second turn: want %v, got %v", tc.want, err)
			}
		})
	}
}

func TestCodexHandoff(t *testing.T) {
	for _, resume := range []string{"", "thr_previous"} {
		t.Run("thread_"+resume, func(t *testing.T) {
			s, err := NewCodexSession(helperCodexOpt(t, "handoff", resume))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			accepted := false
			err = s.RunTurn(ctx, "original", TurnCallbacks{Instructions: "rules", Handoff: "history", OnHandoff: func() { accepted = true }})
			if err != nil || !accepted {
				t.Fatalf("delivery=%t, err=%v", accepted, err)
			}
		})
	}
}
