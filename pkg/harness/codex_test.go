package harness

import (
	"bufio"
	"context"
	"encoding/json"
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
		case "turn/start":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{"turn": map[string]string{"id": "turn_1"}}})

			switch mode {
			case "image":
				var p struct{ Input []struct{ Type, URL string } }
				if json.Unmarshal(env.Params, &p) != nil || len(p.Input) != 2 || p.Input[1].Type != "image" || p.Input[1].URL != "data:image/png;base64,YWJj" {
					os.Exit(13)
				}
				writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]string{"status": "completed"}}})
			case "effort":
				var p struct{ Effort string }
				_ = json.Unmarshal(env.Params, &p)
				writeJSON(map[string]any{"method": "item/agentMessage/delta", "params": map[string]string{"itemId": "effort", "delta": p.Effort}})
				writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]string{"status": "completed"}}})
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
						"params":  map[string]any{"turn": map[string]any{"status": "completed"}},
					})
				}
			}
		case "turn/interrupt":
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{}})
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"method":  "turn/completed",
				"params":  map[string]any{"turn": map[string]any{"status": "interrupted"}},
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
		if err == nil {
			t.Fatalf("expected context cancellation error on interrupt")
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
