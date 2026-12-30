package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type echoModel struct{}

func (echoModel) Complete(_ context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	return agent.ModelResponse{Text: "ok from runtime"}, nil
}

type riskyModel struct {
	step int
}

func (m *riskyModel) Complete(_ context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	m.step++
	if m.step == 1 {
		return agent.ModelResponse{
			ToolCalls: []*defs.ToolCall{
				{CallID: "risk_1", Name: "bash", Arguments: json.RawMessage(`{"command":"rm -rf /tmp/nonexistent-aura-test"}`)},
			},
		}, nil
	}
	return agent.ModelResponse{Text: "handled rejection"}, nil
}

func TestRuntimeLifecycle(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}

	opt := NewRuntimeOpt(echoModel{}, ws, store)
	opt.HarnessFactories[harness.IDCodex] = func(_, _ string) (harness.ExternalSession, error) {
		return nil, os.ErrPermission
	}
	rt, err := NewRuntime(opt)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- rt.Run(runCtx) }()
	defer func() {
		cancel()
		<-runDone
	}()

	if _, err := rt.CreateConversationWithHarness(t.Context(), "rejected", harness.IDCodex, nil); err == nil {
		t.Fatal("unexpectedly created a conversation with unavailable harness")
	}
	if paths, err := store.ListPaths(t.Context()); err != nil || len(paths) != 0 {
		t.Fatalf("failed creation left a conversation for the next startup: %v, %v", paths, err)
	}
	conv, err := rt.CreateConversation(context.Background(), "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	sub, err := rt.Subscribe(context.Background(), conv.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	if _, err := rt.SubmitInput(context.Background(), conv.ID, SubmitInputRequest{Text: "hello runtime", Mode: session.InputModeNormal}); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-sub.Events:
			if ev.Type == session.EventTurnFinished {
				list, err := rt.ListConversations(context.Background())
				if err != nil || len(list) != 1 {
					t.Fatalf("ListConversations: %v, len=%d", err, len(list))
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn finish")
		}
	}
}

func TestRuntimeRestoreAndApproval(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}

	// 1. 首次运行触发高危命令审批并拒绝，随后关闭 Runtime。
	rt1, err := NewRuntime(NewRuntimeOpt(&riskyModel{}, ws, store))
	if err != nil {
		t.Fatalf("NewRuntime 1: %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- rt1.Run(ctx1) }()

	conv, err := rt1.CreateConversation(context.Background(), "Risky Task")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	sub, err := rt1.Subscribe(context.Background(), conv.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if _, err := rt1.SubmitInput(context.Background(), conv.ID, SubmitInputRequest{Text: "delete temp", Mode: session.InputModeNormal}); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}

	rejected := false
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev := <-sub.Events:
			if ev.Type == session.EventApprovalRequested && ev.Approval != nil {
				if err := rt1.ResolveApproval(context.Background(), conv.ID, ev.Approval.ID, false); err != nil {
					t.Fatalf("ResolveApproval: %v", err)
				}
				rejected = true
			}
			if ev.Type == session.EventTurnFinished {
				break loop
			}
		case <-deadline:
			t.Fatalf("timed out waiting for approval flow")
		}
	}
	sub.Unsubscribe()
	cancel1()
	<-done1

	if !rejected {
		t.Fatalf("expected approval request to be triggered")
	}

	// 2. 重启新的 Runtime，验证自动恢复对话与完整历史。
	rt2, err := NewRuntime(NewRuntimeOpt(echoModel{}, ws, store))
	if err != nil {
		t.Fatalf("NewRuntime 2: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- rt2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()

	list, err := rt2.ListConversations(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != conv.ID {
		t.Fatalf("restored list = %+v, err=%v", list, err)
	}
	snap, err := rt2.GetSnapshot(context.Background(), conv.ID)
	if err != nil {
		t.Fatalf("GetSnapshot after restore: %v", err)
	}
	foundRejectedResult := false
	for _, item := range snap.Items {
		if item.Kind == defs.ItemKindToolResult && item.ToolResult != nil && strings.Contains(item.ToolResult.Output, "rejected by user") {
			foundRejectedResult = true
		}
	}
	if !foundRejectedResult {
		t.Fatalf("expected restored history to include rejected tool result")
	}
}

// TestRuntimeConcurrentListAndFirstSubmit 回归验证 R1：并发列会话与首次提交改标题无 data race。
func TestRuntimeConcurrentListAndFirstSubmit(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}
	rt, err := NewRuntime(NewRuntimeOpt(echoModel{}, ws, store))
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	conv, err := rt.CreateConversation(context.Background(), "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	errCh := make(chan error, 2)
	go func() {
		for range 20 {
			if _, err := rt.ListConversations(context.Background()); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()
	go func() {
		_, err := rt.SubmitInput(context.Background(), conv.ID, SubmitInputRequest{Text: "first title message", Mode: session.InputModeNormal})
		errCh <- err
	}()

	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent op failed: %v", err)
		}
	}
}

type fakeExternalHarness struct {
	engine   harness.ID
	threadID string
}

func (f *fakeExternalHarness) GetHarnessID() harness.ID {
	if f.engine != "" {
		return f.engine
	}
	return harness.IDCodex
}
func (f *fakeExternalHarness) GetNativeThreadID() string { return f.threadID }
func (f *fakeExternalHarness) Steer(_ context.Context, _ string) error {
	return harness.ErrSteerUnsupported
}
func (f *fakeExternalHarness) Close() error { return nil }
func (f *fakeExternalHarness) RunTurn(ctx context.Context, prompt string, cb harness.TurnCallbacks) error {
	if f.threadID == "" {
		f.threadID = "codex_thread_abc"
	}
	msgID := defs.ItemID(defs.NewID("item"))
	if cb.OnDelta != nil {
		cb.OnDelta(msgID, "external ")
		cb.OnDelta(msgID, "reply")
	}
	if cb.OnItem != nil {
		return cb.OnItem(ctx, &defs.Item{
			ID:        msgID,
			Kind:      defs.ItemKindMessage,
			CreatedAt: time.Now().UnixMilli(),
			Message:   &defs.Message{Role: defs.RoleAssistant, Text: "external reply for " + cb.Handoff + prompt},
		})
	}
	return nil
}

func TestRuntimeExternalHarnessAndThreadPersist(t *testing.T) {
	wsDir := t.TempDir()
	storeDir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}

	var restoredThreadArg string
	makeOpt := func() RuntimeOpt {
		opt := NewRuntimeOpt(echoModel{}, ws, store)
		opt.HarnessFactories = map[harness.ID]harness.Factory{
			harness.IDCodex: func(_, resumeThreadID string) (harness.ExternalSession, error) {
				restoredThreadArg = resumeThreadID
				return &fakeExternalHarness{threadID: resumeThreadID}, nil
			},
		}
		return opt
	}

	rt1, err := NewRuntime(makeOpt())
	if err != nil {
		t.Fatalf("NewRuntime 1: %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- rt1.Run(ctx1) }()

	conv, err := rt1.CreateConversationWithHarness(context.Background(), "Codex Job", harness.IDCodex, nil)
	if err != nil {
		t.Fatalf("CreateConversationWithHarness: %v", err)
	}
	sub, err := rt1.Subscribe(context.Background(), conv.ID, 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if _, err := rt1.SubmitInput(context.Background(), conv.ID, SubmitInputRequest{Text: "inspect repo", Mode: session.InputModeNormal}); err != nil {
		t.Fatalf("SubmitInput: %v", err)
	}

	sawDelta := false
	deadline := time.After(5 * time.Second)
waitLoop:
	for {
		select {
		case ev := <-sub.Events:
			if ev.Type == session.EventItemDelta {
				sawDelta = true
			}
			if ev.Type == session.EventTurnFinished {
				break waitLoop
			}
		case <-deadline:
			t.Fatalf("timed out waiting for external turn")
		}
	}
	sub.Unsubscribe()
	cancel1()
	<-done1

	if !sawDelta {
		t.Fatalf("expected item_delta event from external harness")
	}

	// 重启后验证 HarnessID 与 NativeThreadID 自动恢复并传入工厂。
	rt2, err := NewRuntime(makeOpt())
	if err != nil {
		t.Fatalf("NewRuntime 2: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- rt2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()

	list, err := rt2.ListConversations(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("ListConversations: %v, len=%d", err, len(list))
	}
	if list[0].HarnessID != harness.IDCodex || list[0].NativeThreadID != "codex_thread_abc" {
		t.Fatalf("unexpected restored summary: %+v", list[0])
	}
	if restoredThreadArg != "codex_thread_abc" {
		t.Fatalf("expected factory to receive codex_thread_abc, got %q", restoredThreadArg)
	}
}

func TestExternalThreadWriteRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(dir))
	ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	opt := NewRuntimeOpt(echoModel{}, ws, store)
	opt.HarnessFactories[harness.IDCodex] = func(_, _ string) (harness.ExternalSession, error) {
		return &fakeExternalHarness{}, nil
	}
	rt, err := NewRuntime(opt)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() { cancel(); <-done }()
	conv, err := rt.CreateConversationWithHarness(ctx, "external", harness.IDCodex, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.Subscribe(ctx, conv.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	meta := filepath.Join(dir, string(conv.ID), "metadata.jsonl")
	if err := os.Rename(meta, meta+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(meta, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		text   string
		status defs.TurnStatus
		thread string
	}{
		{"first", defs.TurnStatusFailed, ""},
		{"retry", defs.TurnStatusCompleted, "codex_thread_abc"},
	} {
		if tc.thread != "" {
			if err := os.Remove(meta); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(meta+".saved", meta); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rt.SubmitInput(ctx, conv.ID, SubmitInputRequest{Text: tc.text, Mode: session.InputModeNormal}); err != nil {
			t.Fatal(err)
		}
		for ev := range sub.Events {
			if ev.Type != session.EventTurnFinished {
				continue
			}
			if ev.Turn.Status != tc.status {
				t.Fatalf("%s: %+v", tc.text, ev.Turn)
			}
			break
		}
		summary, err := rt.GetConversation(ctx, conv.ID)
		if err != nil || summary.NativeThreadID != tc.thread {
			t.Fatalf("%s: thread = %s, %v", tc.text, summary.NativeThreadID, err)
		}
	}
}

type trackingExternalSession struct {
	closedCount *atomic.Int32
	closedCh    chan struct{}
}

func (s *trackingExternalSession) GetHarnessID() harness.ID  { return harness.IDCodex }
func (s *trackingExternalSession) GetNativeThreadID() string { return "thr_started" }
func (s *trackingExternalSession) Steer(_ context.Context, _ string) error {
	return harness.ErrSteerUnsupported
}
func (s *trackingExternalSession) RunTurn(_ context.Context, _ string, _ harness.TurnCallbacks) error {
	return nil
}
func (s *trackingExternalSession) Close() error {
	if s.closedCount.Add(1) == 1 {
		close(s.closedCh)
	}
	return nil
}

// TestRuntimeRestoreFailureReclaimsStartedSessions 回归验证 R4：恢复正常会话后遇到损坏或不完整元信息时，
// 父 context 保持有效，Run 取消并回收已启动 Session 后返回原始恢复错误，且公开查询返回同一启动错误。
func TestRuntimeRestoreFailureReclaimsStartedSessions(t *testing.T) {
	tests := []struct {
		name        string
		prepareBad  func(t *testing.T, store storage.LogStorage, storeDir string)
		wantErrPart string
	}{
		{
			name: "incomplete metadata json after valid session",
			prepareBad: func(t *testing.T, store storage.LogStorage, _ string) {
				t.Helper()
				if _, err := store.Append(context.Background(), "conv_z_incomplete", "metadata", json.RawMessage(`{"id":""}`)); err != nil {
					t.Fatalf("append incomplete metadata: %v", err)
				}
			},
			wantErrPart: "incomplete metadata for conv_z_incomplete",
		},
		{
			name: "corrupt metadata log line after valid session",
			prepareBad: func(t *testing.T, _ storage.LogStorage, storeDir string) {
				t.Helper()
				badDir := filepath.Join(storeDir, "conv_z_corrupt")
				if err := os.MkdirAll(badDir, 0o755); err != nil {
					t.Fatalf("mkdir corrupt dir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(badDir, "metadata.jsonl"), []byte("{not-valid-json\n"), 0o644); err != nil {
					t.Fatalf("write corrupt metadata.jsonl: %v", err)
				}
			},
			wantErrPart: "conv_z_corrupt",
		},
		{
			name: "metadata belonging to another conversation",
			prepareBad: func(t *testing.T, store storage.LogStorage, _ string) {
				if _, err := store.Append(t.Context(), "conv_z_mismatch", "metadata", json.RawMessage(`{"id":"conv_a_valid","root_session_id":"sess_a_valid"}`)); err != nil {
					t.Fatal(err)
				}
			},
			wantErrPart: "conv_z_mismatch",
		},
		{
			name: "corrupt session history after valid session",
			prepareBad: func(t *testing.T, store storage.LogStorage, _ string) {
				if _, err := store.Append(t.Context(), "conv_z_history", "metadata", json.RawMessage(`{"id":"conv_z_history","root_session_id":"items"}`)); err != nil {
					t.Fatal(err)
				}
				if _, err := store.Append(t.Context(), "conv_z_history", "items", json.RawMessage(`"invalid item"`)); err != nil {
					t.Fatal(err)
				}
			},
			wantErrPart: "conv_z_history",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wsDir := t.TempDir()
			storeDir := t.TempDir()
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
			if err != nil {
				t.Fatalf("NewLocalWorkspace: %v", err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
			if err != nil {
				t.Fatalf("NewFileLogStorage: %v", err)
			}

			// 先持久化一条排序靠前的合法外部引擎会话（conv_a_* 排在 conv_z_* 之前，保证先被恢复启动）。
			validMeta := `{"id":"conv_a_valid","root_session_id":"sess_a_valid","title":"Valid Session","harness_id":"codex","native_thread_id":"thr_started","created_at":1000}`
			if _, err := store.Append(context.Background(), "conv_a_valid", "metadata", json.RawMessage(validMeta)); err != nil {
				t.Fatalf("append valid metadata: %v", err)
			}
			tc.prepareBad(t, store, storeDir)

			var closedCount atomic.Int32
			closedCh := make(chan struct{})
			var openedCount atomic.Int32

			opt := NewRuntimeOpt(echoModel{}, ws, store)
			opt.HarnessFactories = map[harness.ID]harness.Factory{
				harness.IDCodex: func(_, _ string) (harness.ExternalSession, error) {
					openedCount.Add(1)
					return &trackingExternalSession{
						closedCount: &closedCount,
						closedCh:    closedCh,
					}, nil
				},
			}

			rt, err := NewRuntime(opt)
			if err != nil {
				t.Fatalf("NewRuntime: %v", err)
			}

			// 父 context 在整段断言期间保持有效；cleanupCancel 仅在测试失败退出时兜底防止泄露。
			parentCtx, cleanupCancel := context.WithCancel(context.Background())
			t.Cleanup(cleanupCancel)

			// 启动前先挂一个并发查询者，验证恢复失败后阻塞的查询能立即拿到启动错误。
			queryErrCh := make(chan error, 1)
			go func() {
				_, qErr := rt.ListConversations(parentCtx)
				queryErrCh <- qErr
			}()

			runDone := make(chan error, 1)
			go func() {
				runDone <- rt.Run(parentCtx)
			}()

			var runErr error
			select {
			case runErr = <-runDone:
			case <-time.After(1 * time.Second):
				t.Fatalf("Runtime.Run hung without cancelling started sessions while parent context remained valid")
			}

			// 1. 验证父 context 仍然保持有效。
			if err := parentCtx.Err(); err != nil {
				t.Fatalf("parent context must remain valid, got %v", err)
			}

			// 2. 验证正常会话确实曾被启动，且在恢复中止后已被取消回收。
			if openedCount.Load() != 1 {
				t.Fatalf("expected 1 started session before failure, got %d", openedCount.Load())
			}
			select {
			case <-closedCh:
			case <-time.After(1 * time.Second):
				t.Fatalf("expected started session to be closed and reclaimed")
			}
			if closedCount.Load() != 1 {
				t.Fatalf("expected session Close count 1, got %d", closedCount.Load())
			}

			// 3. 验证 Run 返回原始恢复错误。
			if runErr == nil || !strings.Contains(runErr.Error(), tc.wantErrPart) {
				t.Fatalf("Run err = %v, want substring %q", runErr, tc.wantErrPart)
			}

			// 4. 验证并发及后续公开 API 查询者均获得同一启动错误。
			select {
			case qErr := <-queryErrCh:
				if qErr == nil || !strings.Contains(qErr.Error(), tc.wantErrPart) {
					t.Fatalf("concurrent ListConversations err = %v, want substring %q", qErr, tc.wantErrPart)
				}
			case <-time.After(1 * time.Second):
				t.Fatalf("concurrent ListConversations hung")
			}

			if _, err := rt.GetSnapshot(parentCtx, "conv_a_valid"); err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("GetSnapshot err = %v, want startup error %q", err, tc.wantErrPart)
			}
			if _, err := rt.CreateConversation(parentCtx, "after fail"); err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("CreateConversation err = %v, want startup error %q", err, tc.wantErrPart)
			}
		})
	}
}

// TestConversationExecutionSwitch 验证运行中拒绝换引擎，新线程接收当前历史，随后按原线程续聊。
func TestConversationExecutionSwitch(t *testing.T) {
	for _, engine := range []harness.ID{harness.IDCodex, harness.IDClaudeCode} {
		t.Run(string(engine), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			opt := NewRuntimeOpt(&riskyModel{}, ws, store)
			opt.HarnessFactories[engine] = func(_, resume string) (harness.ExternalSession, error) {
				return &fakeExternalHarness{engine: engine, threadID: resume}, nil
			}
			start := func() (Runtime, func()) {
				rt, err := NewRuntime(opt)
				if err != nil {
					t.Fatal(err)
				}
				life, stop := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() { defer close(done); _ = rt.Run(life) }()
				return rt, func() { stop(); <-done }
			}
			rt, stop := start()
			defer func() { stop() }()
			c, err := rt.CreateConversation(ctx, "切换验收")
			if err != nil {
				t.Fatal(err)
			}
			sub, err := rt.Subscribe(ctx, c.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { sub.Unsubscribe() }()
			wait := func(kind session.EventType) session.SessionEvent {
				for {
					select {
					case e, ok := <-sub.Events:
						if !ok {
							t.Fatal("subscription closed")
						}
						if e.Type == kind {
							return e
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			send := func(text string) {
				if _, err := rt.SubmitInput(ctx, c.ID, SubmitInputRequest{Text: text, Mode: session.InputModeNormal}); err != nil {
					t.Fatal(err)
				}
			}
			send("留给下一轮的标记")
			ask := wait(session.EventApprovalRequested)
			if err := rt.SetConversationExecution(ctx, c.ID, engine, nil); err == nil {
				t.Fatal("accepted switch during approval")
			}
			if err := rt.ResolveApproval(ctx, c.ID, ask.Approval.ID, false); err != nil {
				t.Fatal(err)
			}
			wait(session.EventTurnFinished)
			if err := rt.SetConversationExecution(ctx, c.ID, engine, nil); err != nil {
				t.Fatal(err)
			}
			wait(session.EventExecutionChanged)
			sub.Unsubscribe()
			stop()
			rt, stop = start()
			sub, err = rt.Subscribe(ctx, c.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			for i, text := range []string{"继续历史", "再次继续"} {
				send(text)
				wait(session.EventTurnFinished)
				snap, err := rt.GetSnapshot(ctx, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				reply := snap.Items[len(snap.Items)-1].Message.Text
				if snap.SessionID != c.RootSessionID || len(snap.Turns) != 2+i || !strings.Contains(reply, text) || strings.Contains(reply, "留给下一轮的标记") != (i == 0) {
					t.Fatalf("unexpected turn %d: %s", i, reply)
				}
			}
			if err := rt.SetConversationExecution(ctx, c.ID, harness.IDBuiltin, nil); err != nil {
				t.Fatal(err)
			}
			list, err := rt.ListConversations(ctx)
			if err != nil || len(list) != 1 || list[0].ID != c.ID || list[0].NativeThreadID != "" || list[0].HarnessID != harness.IDBuiltin {
				t.Fatalf("after switch back: %+v, %v", list, err)
			}
		})
	}
}
