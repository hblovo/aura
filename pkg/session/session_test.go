package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type slowSteerModel struct {
	mu          sync.Mutex
	calls       int
	firstStepCh chan struct{}
	releaseCh   chan struct{}
	sawSteer    bool
}

func (m *slowSteerModel) Complete(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.calls++
	callNum := m.calls
	m.mu.Unlock()

	if callNum == 1 {
		close(m.firstStepCh)
		select {
		case <-m.releaseCh:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
		return agent.ModelResponse{
			ToolCalls: []*defs.ToolCall{
				{CallID: "c1", Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)},
			},
		}, nil
	}

	for _, item := range req.History {
		if item.Kind == defs.ItemKindMessage && item.Message != nil && strings.Contains(item.Message.Text, "change direction") {
			m.mu.Lock()
			m.sawSteer = true
			m.mu.Unlock()
		}
	}
	return agent.ModelResponse{Text: "steered reply"}, nil
}

func TestSessionSteerAndQueue(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}

	model := &slowSteerModel{
		firstStepCh: make(chan struct{}),
		releaseCh:   make(chan struct{}),
	}
	sess, err := NewSession(NewSessionOpt("conv_test", "sess_root", model, ws, store))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- sess.Run(runCtx) }()
	defer func() {
		cancel()
		<-runDone
	}()

	sub, err := sess.Subscribe(context.Background())
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	if err := sess.Submit(context.Background(), "start task", InputModeNormal, ""); err != nil {
		t.Fatalf("Submit normal: %v", err)
	}

	<-model.firstStepCh
	if err := sess.Submit(context.Background(), "please change direction", InputModeSteer, ""); err != nil {
		t.Fatalf("Submit steer: %v", err)
	}
	close(model.releaseCh)

	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-sub.Events:
			if ev.Type == EventTurnFinished {
				model.mu.Lock()
				saw := model.sawSteer
				model.mu.Unlock()
				if !saw {
					t.Fatalf("expected model to observe steered message in active turn")
				}
				snap, err := sess.GetSnapshot(context.Background())
				if err != nil {
					t.Fatalf("GetSnapshot: %v", err)
				}
				if snap.Status != StatusIdle {
					t.Fatalf("expected idle status, got %s", snap.Status)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn finished")
		}
	}
}

type lastMomentModel struct {
	mu        sync.Mutex
	calls     int
	startedCh chan struct{}
	releaseCh chan struct{}
}

func (m *lastMomentModel) Complete(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()

	if n == 1 {
		close(m.startedCh)
		select {
		case <-m.releaseCh:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
		return agent.ModelResponse{Text: "first final answer"}, nil
	}
	return agent.ModelResponse{Text: "second turn handled last-moment steer"}, nil
}

// TestSessionLastMomentSteerRollover 回归验证 R3：最后一次模型调用返回前提交的补充不会悬空，而是自动滚入下一轮。
func TestSessionLastMomentSteerRollover(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}
	model := &lastMomentModel{
		startedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	sess, err := NewSession(NewSessionOpt("conv_r3", "sess_r3", model, ws, store))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sess.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	sub, err := sess.Subscribe(context.Background())
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	if err := sess.Submit(context.Background(), "bad mode check", InputMode("unknown"), ""); err == nil {
		t.Fatalf("expected invalid input mode error")
	}

	if err := sess.Submit(context.Background(), "initial task", InputModeNormal, ""); err != nil {
		t.Fatalf("Submit normal: %v", err)
	}
	<-model.startedCh
	if err := sess.Submit(context.Background(), "last moment steer", InputModeSteer, ""); err != nil {
		t.Fatalf("Submit steer: %v", err)
	}
	close(model.releaseCh)

	finishedTurns := 0
	deadline := time.After(5 * time.Second)
	for finishedTurns < 2 {
		select {
		case ev := <-sub.Events:
			if ev.Type == EventTurnFinished {
				finishedTurns++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for rollover second turn, finishedTurns=%d", finishedTurns)
		}
	}

	snap, err := sess.GetSnapshot(context.Background())
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	foundSteerReply := false
	for _, item := range snap.Items {
		if item.Kind == defs.ItemKindMessage && item.Message != nil && strings.Contains(item.Message.Text, "second turn handled last-moment steer") {
			foundSteerReply = true
		}
	}
	if !foundSteerReply {
		t.Fatalf("expected last-moment steer to execute as follow-up turn")
	}
}

type closeTrackingExternal struct {
	closedCount atomic.Int32
}

func (e *closeTrackingExternal) GetHarnessID() harness.ID  { return harness.IDCodex }
func (e *closeTrackingExternal) GetNativeThreadID() string { return "thr_test" }
func (e *closeTrackingExternal) Steer(_ context.Context, _ string) error {
	return harness.ErrSteerUnsupported
}
func (e *closeTrackingExternal) RunTurn(_ context.Context, _ string, _ harness.TurnCallbacks) error {
	return nil
}
func (e *closeTrackingExternal) Close() error {
	e.closedCount.Add(1)
	return nil
}

// TestSessionRunClosesExternalOnceOnAllExitPaths 回归验证 R4 收尾路径：
// 无论在 loadHistory 遇到已取消 context、历史读取失败，还是启动后正常取消退出，External 都必须准确关闭一次。
func TestSessionRunClosesExternalOnceOnAllExitPaths(t *testing.T) {
	tests := []struct {
		name  string
		runFn func(t *testing.T, sess Session, storeDir string) error
		check func(t *testing.T, err error)
	}{
		{
			name: "canceled context before loadHistory",
			runFn: func(_ *testing.T, sess Session, _ string) error {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return sess.Run(ctx)
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Run err = %v, want context.Canceled", err)
				}
			},
		},
		{
			name: "corrupt history log line during loadHistory",
			runFn: func(t *testing.T, sess Session, storeDir string) error {
				t.Helper()
				convDir := filepath.Join(storeDir, "conv_close")
				if err := os.MkdirAll(convDir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(convDir, "sess_close.jsonl"), []byte("{corrupt-line\n"), 0o644); err != nil {
					t.Fatalf("write corrupt history: %v", err)
				}
				return sess.Run(context.Background())
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "corrupt") {
					t.Fatalf("Run err = %v, want corrupt log error", err)
				}
			},
		},
		{
			name: "normal cancel after event loop started",
			runFn: func(t *testing.T, sess Session, _ string) error {
				t.Helper()
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- sess.Run(ctx) }()
				if _, err := sess.GetStatus(context.Background()); err != nil {
					t.Fatalf("GetStatus: %v", err)
				}
				cancel()
				return <-done
			},
			check: func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Run err = %v, want context.Canceled", err)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				t.Fatalf("NewLocalWorkspace: %v", err)
			}
			storeDir := t.TempDir()
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
			if err != nil {
				t.Fatalf("NewFileLogStorage: %v", err)
			}

			ext := &closeTrackingExternal{}
			opt := NewSessionOpt("conv_close", "sess_close", nil, ws, store)
			opt.External = ext
			sess, err := NewSession(opt)
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}

			runErr := tc.runFn(t, sess, storeDir)
			tc.check(t, runErr)

			if got := ext.closedCount.Load(); got != 1 {
				t.Fatalf("External.Close count = %d, want 1", got)
			}

			// 二次调用 Run 应立即报已启动错误，且不得再次触发 External.Close。
			if err := sess.Run(context.Background()); err == nil {
				t.Fatalf("expected second Run to return error")
			}
			if got := ext.closedCount.Load(); got != 1 {
				t.Fatalf("External.Close count after second Run = %d, want 1", got)
			}
		})
	}
}

func TestSlowSubscriptionRecoversQueuedInputs(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode InputMode
	}{{"queued", InputModeNormal}, {"steered", InputModeSteer}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			model := &slowSteerModel{firstStepCh: make(chan struct{}), releaseCh: make(chan struct{})}
			sess, err := NewSession(NewSessionOpt("slow", "root", model, ws, store))
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- sess.Run(ctx) }()
			defer func() { cancel(); <-done }()
			slow, err := sess.Subscribe(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer slow.Unsubscribe()
			if err := sess.Submit(ctx, "start", InputModeNormal, ""); err != nil {
				t.Fatal(err)
			}
			select {
			case <-model.firstStepCh:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for range 200 {
				if err := sess.Submit(ctx, "follow up", tc.mode, ""); err != nil {
					t.Fatal(err)
				}
			}
			for {
				select {
				case _, open := <-slow.Events:
					if open {
						continue
					}
				case <-ctx.Done():
					t.Fatal("slow subscription remained open")
				}
				break
			}
			fresh, err := sess.Subscribe(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.Unsubscribe()
			if fresh.Snapshot.QueuedCount != 200 || fresh.Snapshot.Status != StatusRunning {
				t.Fatalf("reconnected queue = %d, status = %s", fresh.Snapshot.QueuedCount, fresh.Snapshot.Status)
			}
			if err := sess.Submit(ctx, "next", tc.mode, ""); err != nil {
				t.Fatal(err)
			}
			select {
			case ev := <-fresh.Events:
				if ev.Seq != fresh.Snapshot.EventSeq+1 || ev.QueuedCount != 201 {
					t.Fatalf("next event = %+v", ev)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

type staticReplyModel struct {
	mu          sync.Mutex
	lastHistory []*defs.Item
	reply       string
}

func (m *staticReplyModel) Complete(_ context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.lastHistory = append([]*defs.Item(nil), req.History...)
	m.mu.Unlock()
	return agent.ModelResponse{Text: m.reply}, nil
}

// unavailableTurnLog 模拟恢复条目已写入、轮次终态暂时无法落盘。
type unavailableTurnLog struct {
	storage.LogStorage
	streamID storage.StreamID
}

func (s unavailableTurnLog) Append(ctx context.Context, path storage.StreamPath, streamID storage.StreamID, payloads ...json.RawMessage) ([]storage.LogEntryInfo, error) {
	if streamID == s.streamID {
		return nil, os.ErrPermission
	}
	return s.LogStorage.Append(ctx, path, streamID, payloads...)
}

func TestSessionRestartRepairsInterruptedTurnAndUnresolvedToolCall(t *testing.T) {
	const (
		convID = defs.ConversationID("conv_recover")
		sessID = defs.SessionID("sess_recover")
		turnID = defs.TurnID("turn_crashed")
	)

	tests := []struct {
		name           string
		seedItems      []*defs.Item
		wantTotalItems int
		verifyRepaired func(t *testing.T, items []*defs.Item)
	}{
		{
			name: "unresolved tool call gets its own result when turns reuse a call id",
			seedItems: []*defs.Item{
				{
					ID: "item_old_call", TurnID: "turn_old", Kind: defs.ItemKindToolCall,
					ToolCall: &defs.ToolCall{CallID: "call_crash_1", Name: "list_dir", Arguments: json.RawMessage(`{}`)},
				},
				{
					ID: "item_old_result", TurnID: "turn_old", Kind: defs.ItemKindToolResult,
					ToolResult: &defs.ToolResult{CallID: "call_crash_1", Name: "list_dir", Output: "ok"},
				},
				{
					ID:        "item_u1",
					TurnID:    turnID,
					Kind:      defs.ItemKindMessage,
					CreatedAt: 1000,
					Message:   &defs.Message{Role: defs.RoleUser, Text: "run dangerous command"},
				},
				{
					ID:        "item_tc1",
					TurnID:    turnID,
					Kind:      defs.ItemKindToolCall,
					CreatedAt: 1001,
					ToolCall:  &defs.ToolCall{CallID: "call_crash_1", Name: "bash", Arguments: json.RawMessage(`{"command":"rm -rf tmp"}`)},
				},
			},
			wantTotalItems: 5,
			verifyRepaired: func(t *testing.T, items []*defs.Item) {
				t.Helper()
				last := items[len(items)-1]
				if last.Kind != defs.ItemKindToolResult || last.ToolResult == nil {
					t.Fatalf("last item = %+v, want ToolResult", last)
				}
				if last.ToolResult.CallID != "call_crash_1" || !last.ToolResult.IsError {
					t.Fatalf("repaired ToolResult = %+v, want call_crash_1 with IsError=true", last.ToolResult)
				}
				if !strings.Contains(last.ToolResult.Output, "outcome is unknown") {
					t.Fatalf("repaired ToolResult output = %q, want mention of unknown outcome", last.ToolResult.Output)
				}
			},
		},
		{
			name: "interrupted llm turn without tool call gets explicit error item",
			seedItems: []*defs.Item{
				{
					ID:        "item_u1",
					TurnID:    turnID,
					Kind:      defs.ItemKindMessage,
					CreatedAt: 1000,
					Message:   &defs.Message{Role: defs.RoleUser, Text: "explain architecture"},
				},
			},
			wantTotalItems: 2,
			verifyRepaired: func(t *testing.T, items []*defs.Item) {
				t.Helper()
				last := items[len(items)-1]
				if last.Kind != defs.ItemKindError || last.Error == nil {
					t.Fatalf("last item = %+v, want ErrorItem", last)
				}
				if !strings.Contains(last.Error.Message, "runtime restart") {
					t.Fatalf("repaired ErrorItem = %q, want mention of runtime restart", last.Error.Message)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			if err != nil {
				t.Fatalf("NewLocalWorkspace: %v", err)
			}
			storeDir := t.TempDir()
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
			if err != nil {
				t.Fatalf("NewFileLogStorage: %v", err)
			}

			// 模拟进程崩溃前：turns 流仅写入 running，items 流存在未闭合条目。
			turnPayload, err := json.Marshal(defs.TurnRecord{
				TurnID:    turnID,
				Status:    defs.TurnStatusRunning,
				UpdatedAt: 1000,
			})
			if err != nil {
				t.Fatalf("marshal turn record: %v", err)
			}
			if _, err := store.Append(ctx, storage.StreamPath(convID), storage.StreamID(string(sessID)+"_turns"), turnPayload); err != nil {
				t.Fatalf("append turn record: %v", err)
			}
			for _, item := range tc.seedItems {
				payload, err := json.Marshal(item)
				if err != nil {
					t.Fatalf("marshal item: %v", err)
				}
				if _, err := store.Append(ctx, storage.StreamPath(convID), storage.StreamID(sessID), payload); err != nil {
					t.Fatalf("append item: %v", err)
				}
			}

			// 模拟恢复中途再次退出，下一次启动应复用已写入的修复条目。
			blocked := unavailableTurnLog{LogStorage: store, streamID: storage.StreamID(string(sessID) + "_turns")}
			sess, err := NewSession(NewSessionOpt(convID, sessID, &staticReplyModel{}, ws, blocked))
			if err != nil {
				t.Fatal(err)
			}
			if err := sess.Run(ctx); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("repair with unavailable turn log: got %v", err)
			}

			// 首次重启恢复。
			runAndSnapshot := func(model agent.ModelClient, followUp bool) Snapshot {
				runCtx, runCancel := context.WithCancel(ctx)
				sess, err := NewSession(NewSessionOpt(convID, sessID, model, ws, store))
				if err != nil {
					runCancel()
					t.Fatalf("NewSession: %v", err)
				}
				done := make(chan error, 1)
				go func() { done <- sess.Run(runCtx) }()
				defer func() {
					runCancel()
					<-done
				}()

				snap, err := sess.GetSnapshot(ctx)
				if err != nil {
					t.Fatalf("GetSnapshot: %v", err)
				}
				if !followUp {
					return snap
				}

				sub, err := sess.Subscribe(ctx)
				if err != nil {
					t.Fatalf("Subscribe: %v", err)
				}
				defer sub.Unsubscribe()

				if err := sess.Submit(ctx, "continue after crash", InputModeNormal, ""); err != nil {
					t.Fatalf("Submit: %v", err)
				}
				for {
					select {
					case ev := <-sub.Events:
						if ev.Type == EventTurnFinished {
							if ev.Error != "" {
								t.Fatalf("follow-up turn error = %q", ev.Error)
							}
							after, err := sess.GetSnapshot(ctx)
							if err != nil {
								t.Fatalf("GetSnapshot after follow-up: %v", err)
							}
							return after
						}
					case <-ctx.Done():
						t.Fatalf("timeout waiting for follow-up turn")
					}
				}
			}

			firstSnap := runAndSnapshot(&staticReplyModel{reply: "ok"}, false)
			if len(firstSnap.Items) != tc.wantTotalItems {
				t.Fatalf("first restart items = %d, want %d", len(firstSnap.Items), tc.wantTotalItems)
			}
			tc.verifyRepaired(t, firstSnap.Items)
			if len(firstSnap.Turns) != 1 || firstSnap.Turns[0].Status != defs.TurnStatusInterrupted {
				t.Fatalf("recovered turns = %+v", firstSnap.Turns)
			}

			// 二次重启必须幂等，不得重复写入修复条目。
			secondSnap := runAndSnapshot(&staticReplyModel{reply: "ok"}, false)
			if len(secondSnap.Items) != tc.wantTotalItems {
				t.Fatalf("second restart items = %d, want %d (must be idempotent)", len(secondSnap.Items), tc.wantTotalItems)
			}

			// 恢复后可继续正常对话，且模型收到的历史已包含修复后的完整上下文。
			model := &staticReplyModel{reply: "recovered cleanly"}
			afterSnap := runAndSnapshot(model, true)
			if len(afterSnap.Items) != tc.wantTotalItems+2 {
				t.Fatalf("items after follow-up = %d, want %d", len(afterSnap.Items), tc.wantTotalItems+2)
			}
			model.mu.Lock()
			gotHistoryLen := len(model.lastHistory)
			model.mu.Unlock()
			if gotHistoryLen != tc.wantTotalItems+1 {
				t.Fatalf("model received history len = %d, want %d", gotHistoryLen, tc.wantTotalItems+1)
			}
		})
	}
}
