package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

	sub, err := sess.Subscribe(context.Background(), 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	if _, err := sess.Submit(context.Background(), SubmitInput{Text: "start task", Mode: InputModeNormal}); err != nil {
		t.Fatalf("Submit normal: %v", err)
	}

	// 模型开始执行时，首条用户消息可能仍在等待会话循环处理。等历史稳定后再比较两次快照。
	started := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-sub.Events:
			if !ok {
				t.Fatal("subscription closed before initial message")
			}
			if ev.Type != EventItemAdded || ev.Item.Message == nil || ev.Item.Message.Role != defs.RoleUser {
				continue
			}
		case <-started:
			t.Fatal("initial user message missing")
		}
		break
	}
	<-model.firstStepCh
	first, err := sess.GetSnapshot(t.Context())
	if err != nil || first.Context == nil {
		t.Fatal("missing context budget", err)
	}
	before := *first.Context
	first.Context.Estimated = -1
	if second, err := sess.GetSnapshot(t.Context()); err != nil || *second.Context != before {
		t.Fatal("client changed the cached context budget", err)
	}
	if _, err := sess.Submit(context.Background(), SubmitInput{Text: "please change direction", Mode: InputModeSteer}); err != nil {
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
				if snap.Context.Estimated <= before.Estimated {
					t.Fatal("context budget did not reflect appended history")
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

	sub, err := sess.Subscribe(context.Background(), 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	if _, err := sess.Submit(context.Background(), SubmitInput{Text: "bad mode check", Mode: InputMode("unknown")}); err == nil {
		t.Fatalf("expected invalid input mode error")
	}

	if _, err := sess.Submit(context.Background(), SubmitInput{Text: "initial task", Mode: InputModeNormal}); err != nil {
		t.Fatalf("Submit normal: %v", err)
	}
	<-model.startedCh
	if _, err := sess.Submit(context.Background(), SubmitInput{Text: "last moment steer", Mode: InputModeSteer}); err != nil {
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
			slow, err := sess.Subscribe(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer slow.Unsubscribe()
			if _, err := sess.Submit(ctx, SubmitInput{Text: "start", Mode: InputModeNormal}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-model.firstStepCh:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for range 200 {
				if _, err := sess.Submit(ctx, SubmitInput{Text: "follow up", Mode: tc.mode}); err != nil {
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
			fresh, err := sess.Subscribe(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.Unsubscribe()
			if len(fresh.Snapshot.PendingInputs) != 200 || fresh.Snapshot.Status != StatusRunning {
				t.Fatalf("reconnected queue = %d, status = %s", len(fresh.Snapshot.PendingInputs), fresh.Snapshot.Status)
			}
			if _, err := sess.Submit(ctx, SubmitInput{Text: "next", Mode: tc.mode}); err != nil {
				t.Fatal(err)
			}
			select {
			case ev := <-fresh.Events:
				if ev.Seq != fresh.Snapshot.EventSeq+1 || ev.PendingInputs == nil || len(*ev.PendingInputs) != 201 {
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
	blocked *atomic.Bool
	storage.LogStorage
	streamID storage.StreamID
}

func (s unavailableTurnLog) Append(ctx context.Context, path storage.StreamPath, streamID storage.StreamID, payloads ...json.RawMessage) ([]storage.LogEntryInfo, error) {
	if streamID == s.streamID && (s.blocked == nil || s.blocked.Load()) {
		return nil, os.ErrPermission
	}
	return s.LogStorage.Append(ctx, path, streamID, payloads...)
}

func TestTurnLogWriteFailure(t *testing.T) {
	for _, phase := range []string{"start", "finish and dequeue"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			log := unavailableTurnLog{LogStorage: store, streamID: "sess_turns", blocked: &atomic.Bool{}}
			model := newControlledQueueModel(0)
			release := model.holdCall(1)
			sess, err := NewSession(NewSessionOpt("conv", "sess", model, ws, log))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- sess.Run(ctx) }()
			defer func() { cancel(); <-done }()
			sub, err := sess.Subscribe(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Unsubscribe()
			if phase == "start" {
				log.blocked.Store(true)
				if _, err := sess.Submit(ctx, SubmitInput{Text: "rejected", Mode: InputModeNormal}); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("start error: %v", err)
				}
				snap, err := sess.GetSnapshot(ctx)
				if err != nil || snap.Status != StatusIdle || len(snap.Turns) != 0 || len(snap.Items) != 0 {
					t.Fatalf("phantom turn: %+v, %v", snap, err)
				}
				log.blocked.Store(false)
				if _, err := sess.Submit(ctx, SubmitInput{Text: "retry", Mode: InputModeNormal}); err != nil {
					t.Fatal(err)
				}
				return
			}
			for _, text := range []string{"first", "queued"} {
				if _, err := sess.Submit(ctx, SubmitInput{Text: text, Mode: InputModeNormal}); err != nil {
					t.Fatal(err)
				}
			}
			log.blocked.Store(true)
			close(release)
			waitForFinish := func() SessionEvent {
				t.Helper()
				for {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case ev, ok := <-sub.Events:
						if !ok {
							t.Fatal("session stopped before finishing")
						}
						if ev.Type == EventTurnFinished {
							return ev
						}
					}
				}
			}
			ev := waitForFinish()
			snap, err := sess.GetSnapshot(ctx)
			if err != nil || ev.Error == "" || ev.Turn.Status != defs.TurnStatusFailed || snap.Status != StatusIdle || len(snap.PendingInputs) != 1 {
				t.Fatalf("finish %+v, queue %+v, %v", ev, snap.PendingInputs, err)
			}
			log.blocked.Store(false)
			if _, err := sess.Submit(ctx, SubmitInput{Text: "later", Mode: InputModeNormal}); err != nil {
				t.Fatal(err)
			}
			waitForFinish()
			waitForFinish()
			snap, err = sess.GetSnapshot(ctx)
			var users []string
			for _, item := range snap.Items {
				if item.Message != nil && item.Message.Role == defs.RoleUser {
					users = append(users, item.Message.Text)
				}
			}
			if err != nil || !slices.Equal(users, []string{"first", "queued", "later"}) {
				t.Fatalf("after retry: %v, %v", users, err)
			}
		})
	}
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

				sub, err := sess.Subscribe(ctx, 0)
				if err != nil {
					t.Fatalf("Subscribe: %v", err)
				}
				defer sub.Unsubscribe()

				if _, err := sess.Submit(ctx, SubmitInput{Text: "continue after crash", Mode: InputModeNormal}); err != nil {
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

func TestSessionMCPDiscoveryLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfgDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AURA_CONFIG_DIR", cfgDir)

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "sess-mcp", Version: "1"}, nil)
	mcpSrv.AddTool(&mcp.Tool{
		Name:        "lookup",
		Description: "Lookup docs",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil))
	defer ts.Close()

	serverCfg := filepath.Join(cfgDir, "mcp_servers", "docs.yaml")
	if err := os.MkdirAll(filepath.Dir(serverCfg), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serverCfg, []byte("id: docs\ntype: http\nurl: "+ts.URL+"\nstartup_timeout_seconds: 5\n"), 0600); err != nil {
		t.Fatal(err)
	}

	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	model := &slowSteerModel{firstStepCh: make(chan struct{}), releaseCh: make(chan struct{})}
	sess, err := NewSession(NewSessionOpt("conv_mcp", "sess_mcp", model, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(ctx) }()
	defer func() { cancel(); <-done }()

	sub, err := sess.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()

	if _, err := sess.Submit(ctx, SubmitInput{Text: "hello", Mode: InputModeNormal}); err != nil {
		t.Fatal(err)
	}

	// 1. 轮次运行期间发布 Live=true 的发现结果。
	var sawLive bool
	var lastSuccess int64
	for !sawLive {
		select {
		case ev := <-sub.Events:
			if ev.Type == EventMCPUpdated && len(ev.MCPServers) == 1 {
				st := ev.MCPServers[0]
				if st.ServerID != "docs" || !st.Live || !st.OK || st.Source != "turn" || len(st.Tools) != 1 || st.Tools[0].ModelName != "mcp__docs__lookup" {
					t.Fatalf("unexpected live MCP status: %+v", st)
				}
				sawLive = true
				lastSuccess = st.LastSuccessAt
			}
		case <-ctx.Done():
			t.Fatal("timeout waiting for EventMCPUpdated")
		}
	}

	// 2. 轮次结束后将结果标记为历史（Live=false）。
	close(model.releaseCh)
	for {
		select {
		case ev := <-sub.Events:
			if ev.Type == EventTurnFinished {
				if len(ev.MCPServers) != 1 || ev.MCPServers[0].Live || !ev.MCPServers[0].OK {
					t.Fatalf("turn finished MCP should be historical: %+v", ev.MCPServers)
				}
				goto afterTurn
			}
		case <-ctx.Done():
			t.Fatal("timeout waiting for EventTurnFinished")
		}
	}

afterTurn:
	// 3. 手动检查失败应保留上次成功时间（不泄露敏感 URL）。
	failed, err := sess.DiscoverMCPServer(ctx, extension.MCPServer{
		ID:                    "docs",
		Type:                  "http",
		URL:                   "http://127.0.0.1:1/PRIVATE_PATH?token=PRIVATE_SECRET",
		StartupTimeoutSeconds: 2,
	})
	if err != nil {
		t.Fatalf("DiscoverMCPServer: %v", err)
	}
	if failed.OK || failed.LastSuccessAt != lastSuccess || failed.LastSuccessAt == 0 {
		t.Fatalf("failed manual discovery must preserve LastSuccessAt=%d, got %+v", lastSuccess, failed)
	}
	if strings.Contains(failed.Error, "PRIVATE_") {
		t.Fatalf("manual discovery error leaked secret: %q", failed.Error)
	}

	// 4. 切换为外部引擎时清空原生 MCP 发现状态，并拒绝手动检查。
	if err := sess.SetExecution(ctx, &closeTrackingExternal{}, nil); err != nil {
		t.Fatalf("SetExecution: %v", err)
	}
	snap, err := sess.GetSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.MCPServers) != 0 {
		t.Fatalf("switching harness must clear MCP statuses, got %+v", snap.MCPServers)
	}
	if _, err := sess.DiscoverMCPServer(ctx, extension.MCPServer{ID: "docs", Type: "http", URL: ts.URL}); !errors.Is(err, ErrMCPDiscoveryConflict) {
		t.Fatalf("external harness DiscoverMCPServer err = %v, want ErrMCPDiscoveryConflict", err)
	}
}

func TestSessionRequiredMCPErrorSanitized(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfgDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AURA_CONFIG_DIR", cfgDir)

	serverCfg := filepath.Join(cfgDir, "mcp_servers", "vault.yaml")
	if err := os.MkdirAll(filepath.Dir(serverCfg), 0700); err != nil {
		t.Fatal(err)
	}
	cfgBody := "id: vault\ntype: http\nrequired: true\nstartup_timeout_seconds: 2\n" +
		"url: http://127.0.0.1:1/PRIVATE_ENDPOINT?token=PRIVATE_TOKEN\n" +
		"headers: {Authorization: 'Bearer PRIVATE_AUTH'}\n"
	if err := os.WriteFile(serverCfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}

	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	storeDir := t.TempDir()
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := NewSession(NewSessionOpt("conv_secret", "sess_secret", &staticReplyModel{reply: "ok"}, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(ctx) }()
	defer func() { cancel(); <-done }()

	sub, err := sess.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()

	if _, err := sess.Submit(ctx, SubmitInput{Text: "trigger mcp", Mode: InputModeNormal}); err != nil {
		t.Fatal(err)
	}

	var finishEv SessionEvent
	for {
		select {
		case ev := <-sub.Events:
			if ev.Type == EventTurnFinished {
				finishEv = ev
				goto checkSanitized
			}
		case <-ctx.Done():
			t.Fatal("timeout waiting for EventTurnFinished")
		}
	}

checkSanitized:
	if finishEv.Error == "" {
		t.Fatal("expected required MCP turn to fail with sanitized error")
	}
	snap, err := sess.GetSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rawTurns, err := os.ReadFile(filepath.Join(storeDir, "conv_secret", "sess_secret_turns.jsonl"))
	if err != nil {
		t.Fatalf("read persisted turns log: %v", err)
	}
	checkAll := finishEv.Error + "\n" + snap.Turns[0].Error + "\n" + string(rawTurns)
	for _, secret := range []string{"PRIVATE_ENDPOINT", "PRIVATE_TOKEN", "PRIVATE_AUTH", "127.0.0.1:1"} {
		if strings.Contains(checkAll, secret) {
			t.Fatalf("session turn error/log leaked %q:\n%s", secret, checkAll)
		}
	}
}

func TestSessionMCPDiscoveryConcurrencyAndInvalidation(t *testing.T) {
	newSlowServer := func(t *testing.T, toolName string) (*httptest.Server, chan struct{}, chan struct{}) {
		t.Helper()
		entered := make(chan struct{}, 4)
		release := make(chan struct{})
		mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "slow-mcp", Version: "1"}, nil)
		mcpSrv.AddTool(&mcp.Tool{Name: toolName, InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
		})
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil)
		var firstHit atomic.Bool
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !firstHit.Swap(true) {
				entered <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			handler.ServeHTTP(w, r)
		}))
		t.Cleanup(ts.Close)
		return ts, entered, release
	}

	t.Run("concurrent discovery on same server rejects duplicate and prevents stale overwrite", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
		store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
		sess, _ := NewSession(NewSessionOpt("conv_conc", "sess_conc", &staticReplyModel{reply: "ok"}, ws, store))
		done := make(chan error, 1)
		go func() { done <- sess.Run(ctx) }()
		defer func() { cancel(); <-done }()

		slowTS, entered, release := newSlowServer(t, "old_tool")
		srv := extension.MCPServer{ID: "docs", Type: "http", URL: slowTS.URL, StartupTimeoutSeconds: 5}

		firstDone := make(chan error, 1)
		go func() {
			_, err := sess.DiscoverMCPServer(ctx, srv)
			firstDone <- err
		}()
		<-entered

		// 第二个并发发现必须立即被拒绝（ErrMCPDiscoveryBusy），无法乱序写覆盖。
		if _, err := sess.DiscoverMCPServer(ctx, srv); !errors.Is(err, ErrMCPDiscoveryBusy) {
			t.Fatalf("second concurrent discover err = %v, want ErrMCPDiscoveryBusy", err)
		}
		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first discover err = %v", err)
		}
	})

	t.Run("starting a turn invalidates in-flight manual discovery", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cfgDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("AURA_CONFIG_DIR", cfgDir)

		ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
		store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
		model := &slowSteerModel{firstStepCh: make(chan struct{}), releaseCh: make(chan struct{})}
		sess, _ := NewSession(NewSessionOpt("conv_turn_race", "sess_turn_race", model, ws, store))
		done := make(chan error, 1)
		go func() { done <- sess.Run(ctx) }()
		defer func() { cancel(); <-done }()

		slowTS, entered, release := newSlowServer(t, "stale_manual_tool")
		defer close(release)
		srv := extension.MCPServer{ID: "docs", Type: "http", URL: slowTS.URL, StartupTimeoutSeconds: 5}

		discErrCh := make(chan error, 1)
		go func() {
			_, err := sess.DiscoverMCPServer(ctx, srv)
			discErrCh <- err
		}()
		<-entered

		// 发现进行期间启动新轮次：旧发现必须被立即中止并返回冲突，不得写入快照。
		if _, err := sess.Submit(ctx, SubmitInput{Text: "start turn", Mode: InputModeNormal}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if err := <-discErrCh; !errors.Is(err, ErrMCPDiscoveryConflict) {
			t.Fatalf("in-flight discovery during turn err = %v, want ErrMCPDiscoveryConflict", err)
		}
		// 轮次运行中也应拒绝新的手动发现。
		if _, err := sess.DiscoverMCPServer(ctx, srv); !errors.Is(err, ErrMCPDiscoveryConflict) {
			t.Fatalf("discover while running err = %v, want ErrMCPDiscoveryConflict", err)
		}
		<-model.firstStepCh
		close(model.releaseCh)
		snap, err := sess.GetSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.MCPServers) != 0 {
			t.Fatalf("invalidated manual discovery must not pollute snapshot: %+v", snap.MCPServers)
		}
	})

	t.Run("switching execution invalidates in-flight manual discovery", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
		store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
		sess, _ := NewSession(NewSessionOpt("conv_exec_race", "sess_exec_race", &staticReplyModel{reply: "ok"}, ws, store))
		done := make(chan error, 1)
		go func() { done <- sess.Run(ctx) }()
		defer func() { cancel(); <-done }()

		slowTS, entered, release := newSlowServer(t, "stale_exec_tool")
		defer close(release)
		srv := extension.MCPServer{ID: "docs", Type: "http", URL: slowTS.URL, StartupTimeoutSeconds: 5}

		discErrCh := make(chan error, 1)
		go func() {
			_, err := sess.DiscoverMCPServer(ctx, srv)
			discErrCh <- err
		}()
		<-entered

		if err := sess.SetExecution(ctx, &closeTrackingExternal{}, nil); err != nil {
			t.Fatalf("SetExecution: %v", err)
		}
		if err := <-discErrCh; !errors.Is(err, ErrMCPDiscoveryConflict) {
			t.Fatalf("in-flight discovery during SetExecution err = %v, want ErrMCPDiscoveryConflict", err)
		}
		snap, err := sess.GetSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.MCPServers) != 0 {
			t.Fatalf("invalidated discovery after SetExecution must not persist: %+v", snap.MCPServers)
		}
	})
}

// controlledQueueModel 按步骤释放模型调用并记录每次收到的用户输入与历史，用于精确验证队列消费边界。
type controlledQueueModel struct {
	mu           sync.Mutex
	calls        int
	callToolStep int
	enteredCh    chan int
	releaseChs   map[int]chan struct{}
	seenHist     [][]*defs.Item
}

func newControlledQueueModel(callToolStep int) *controlledQueueModel {
	return &controlledQueueModel{
		callToolStep: callToolStep,
		enteredCh:    make(chan int, 16),
		releaseChs:   make(map[int]chan struct{}),
	}
}

func (m *controlledQueueModel) holdCall(n int) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := make(chan struct{})
	m.releaseChs[n] = ch
	return ch
}

func (m *controlledQueueModel) Complete(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	cp := make([]*defs.Item, len(req.History))
	copy(cp, req.History)
	m.seenHist = append(m.seenHist, cp)
	release := m.releaseChs[n]
	m.mu.Unlock()

	m.enteredCh <- n
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
	}
	if n == m.callToolStep {
		return agent.ModelResponse{
			ToolCalls: []*defs.ToolCall{{CallID: "q_call_1", Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)}},
		}, nil
	}
	return agent.ModelResponse{Text: "reply"}, nil
}

func TestSessionPendingInputLifecycleAndBoundaries(t *testing.T) {
	t.Run("phase1 edit withdraw attachments and execution order", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
		store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
		model := newControlledQueueModel(0)
		rel1 := model.holdCall(1)

		sess, err := NewSession(NewSessionOpt("conv_q1", "sess_q1", model, ws, store))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- sess.Run(ctx) }()
		defer func() { cancel(); <-done }()

		sub, err := sess.Subscribe(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()

		// 启动第 1 轮并阻塞。
		if _, err := sess.Submit(ctx, SubmitInput{Text: "turn-1", Mode: InputModeNormal}); err != nil {
			t.Fatal(err)
		}
		<-model.enteredCh

		// 依次排队 A、B（带附件）、C（带附件）。
		attB := defs.Attachment{ID: "file_b", Name: "b.txt", Size: 4, MediaType: "text/plain", SHA256: "deadbeef"}
		attC := defs.Attachment{ID: "file_c", Name: "c.txt", Size: 4, MediaType: "text/plain", SHA256: "cafebabe"}
		if _, err := sess.Submit(ctx, SubmitInput{Text: "A", Mode: InputModeNormal}); err != nil {
			t.Fatal(err)
		}
		if _, err := sess.Submit(ctx, SubmitInput{Text: "B", Mode: InputModeNormal, Files: []defs.Attachment{attB}}); err != nil {
			t.Fatal(err)
		}
		if _, err := sess.Submit(ctx, SubmitInput{Text: "C", Mode: InputModeNormal, Files: []defs.Attachment{attC}}); err != nil {
			t.Fatal(err)
		}

		snap, err := sess.GetSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.PendingInputs) != 3 {
			t.Fatalf("pending = %d, want 3", len(snap.PendingInputs))
		}
		idA, idB, idC := snap.PendingInputs[0].ID, snap.PendingInputs[1].ID, snap.PendingInputs[2].ID

		// 纯文本置空返回 ErrPendingInputInvalidText。
		if err := sess.UpdatePendingInput(ctx, idA, 1, "   "); !errors.Is(err, ErrPendingInputInvalidText) {
			t.Fatalf("empty pure-text update err = %v, want ErrPendingInputInvalidText", err)
		}
		// 带附件置空回退为默认正文「请查看附件」，保留附件与位置。
		if err := sess.UpdatePendingInput(ctx, idB, 1, "   "); err != nil {
			t.Fatalf("attachment default text update: %v", err)
		}
		// 再次编辑 B（rev 2 -> 3）并验证旧版本冲突。
		if err := sess.UpdatePendingInput(ctx, idB, 1, "stale"); !errors.Is(err, ErrPendingInputConflict) {
			t.Fatalf("stale update err = %v, want ErrPendingInputConflict", err)
		}
		if err := sess.UpdatePendingInput(ctx, idB, 2, "B-prime"); err != nil {
			t.Fatalf("update B: %v", err)
		}
		// 撤回 C（rev 1），应返回 C 独占的附件引用。
		if _, err := sess.DeletePendingInput(ctx, idB, 2); !errors.Is(err, ErrPendingInputConflict) {
			t.Fatalf("stale delete err = %v, want ErrPendingInputConflict", err)
		}
		removedFiles, err := sess.DeletePendingInput(ctx, idC, 1)
		if err != nil || len(removedFiles) != 1 || removedFiles[0].ID != "file_c" {
			t.Fatalf("delete C: files=%+v err=%v", removedFiles, err)
		}

		snapAfter, err := sess.GetSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snapAfter.PendingInputs) != 2 ||
			snapAfter.PendingInputs[0].ID != idA || snapAfter.PendingInputs[0].Revision != 1 ||
			snapAfter.PendingInputs[1].ID != idB || snapAfter.PendingInputs[1].Revision != 3 ||
			snapAfter.PendingInputs[1].Text != "B-prime" || len(snapAfter.PendingInputs[1].Attachments) != 1 {
			t.Fatalf("unexpected pending inputs after edit/delete: %+v", snapAfter.PendingInputs)
		}

		// 释放第 1 轮，后续两轮依次消费 A 与 B-prime，C 永不被消费。
		close(rel1)
		<-model.enteredCh // turn 2 (A)
		<-model.enteredCh // turn 3 (B-prime)
		for {
			s, _ := sess.GetSnapshot(ctx)
			if s.Status == StatusIdle && len(s.Turns) == 3 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		// 已出队消费的 A 不允许再编辑或撤回。
		if err := sess.UpdatePendingInput(ctx, idA, 1, "too late"); !errors.Is(err, ErrPendingInputNotFound) {
			t.Fatalf("post-dequeue update err = %v, want ErrPendingInputNotFound", err)
		}
		finalSnap, _ := sess.GetSnapshot(ctx)
		var userTexts []string
		for _, it := range finalSnap.Items {
			if it.Message != nil && it.Message.Role == defs.RoleUser {
				userTexts = append(userTexts, it.Message.Text)
			}
		}
		wantTexts := []string{"turn-1", "A", "B-prime"}
		if !slices.Equal(userTexts, wantTexts) {
			t.Fatalf("executed user texts = %v, want %v", userTexts, wantTexts)
		}
	})

	t.Run("phase2 move-to-front steer rollover and wire JSON rules", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
		store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
		model := newControlledQueueModel(1) // step 1 返回工具调用，从而在 step 2 之前调用 DrainSteer
		rel1 := model.holdCall(1)
		rel2 := model.holdCall(2)

		sess, err := NewSession(NewSessionOpt("conv_q2", "sess_q2", model, ws, store))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- sess.Run(ctx) }()
		defer func() { cancel(); <-done }()

		sub, err := sess.Subscribe(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Unsubscribe()

		if _, err := sess.Submit(ctx, SubmitInput{Text: "turn-1", Mode: InputModeNormal}); err != nil {
			t.Fatal(err)
		}
		<-model.enteredCh

		att := defs.Attachment{ID: "file_att", Name: "doc.txt", Size: 3, MediaType: "text/plain", SHA256: "1234"}
		_, _ = sess.Submit(ctx, SubmitInput{Text: "Q1", Mode: InputModeNormal})
		_, _ = sess.Submit(ctx, SubmitInput{Text: "Q2", Mode: InputModeNormal, Files: []defs.Attachment{att}})
		_, _ = sess.Submit(ctx, SubmitInput{Text: "Q3", Mode: InputModeNormal})

		snap, _ := sess.GetSnapshot(ctx)
		turn1ID := snap.ActiveTurnID
		id1, id2, id3 := snap.PendingInputs[0].ID, snap.PendingInputs[1].ID, snap.PendingInputs[2].ID

		// 置顶 Q3 -> [Q3, Q1, Q2]；重复置顶队首返回 nil。
		if err := sess.MovePendingInputToFront(ctx, id3, 1); err != nil {
			t.Fatalf("MovePendingInputToFront Q3: %v", err)
		}
		if err := sess.MovePendingInputToFront(ctx, id3, 1); err != nil {
			t.Fatalf("idempotent MovePendingInputToFront Q3: %v", err)
		}

		// 带附件的 Q2 不允许转入本轮；过期 turnID 也不允许。
		if err := sess.SteerPendingInput(ctx, id2, 1, turn1ID); !errors.Is(err, ErrPendingInputStateConflict) {
			t.Fatalf("steer attachment err = %v, want ErrPendingInputStateConflict", err)
		}
		if err := sess.SteerPendingInput(ctx, id1, 1, "turn_wrong"); !errors.Is(err, ErrPendingInputStateConflict) {
			t.Fatalf("steer wrong turn err = %v, want ErrPendingInputStateConflict", err)
		}

		// 将纯文本 Q1 原子转入本轮（沿用原 ID、revision 变为 2），并在读取前原位编辑为 Q1-edited。
		if err := sess.SteerPendingInput(ctx, id1, 1, turn1ID); err != nil {
			t.Fatalf("SteerPendingInput Q1: %v", err)
		}
		if err := sess.UpdatePendingInput(ctx, id1, 2, "Q1-edited"); err != nil {
			t.Fatalf("edit steered Q1: %v", err)
		}

		// 释放 step 1 -> 工具执行完毕 -> step 2 消费 Q1-edited。
		close(rel1)
		<-model.enteredCh // step 2 of turn 1

		// 此时 Q1-edited 已被消费，尝试编辑返回 ErrPendingInputNotFound。
		if err := sess.UpdatePendingInput(ctx, id1, 3, "after drain"); !errors.Is(err, ErrPendingInputNotFound) {
			t.Fatalf("edit after drain err = %v, want ErrPendingInputNotFound", err)
		}

		// 在 step 2 阻塞期间再提交两条未消费补充 U1、U2，随后结束 turn 1，验证按原顺序回退到普通队首并先于 Q3 执行。
		_, _ = sess.Submit(ctx, SubmitInput{Text: "U1", Mode: InputModeSteer})
		_, _ = sess.Submit(ctx, SubmitInput{Text: "U2", Mode: InputModeSteer})
		close(rel2)

		// 等待所有后续轮次（U1、U2、Q3、Q2）全部完成。
		for {
			s, _ := sess.GetSnapshot(ctx)
			if s.Status == StatusIdle && len(s.Turns) == 5 && len(s.PendingInputs) == 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		// 验证最终执行顺序：turn-1 + Q1-edited（本轮内） -> U1 -> U2 -> Q3 -> Q2。
		finalSnap, _ := sess.GetSnapshot(ctx)
		var userTexts []string
		for _, it := range finalSnap.Items {
			if it.Message != nil && it.Message.Role == defs.RoleUser {
				userTexts = append(userTexts, it.Message.Text)
			}
		}
		wantTexts := []string{"turn-1", "Q1-edited", "U1", "U2", "Q3", "Q2"}
		if !slices.Equal(userTexts, wantTexts) {
			t.Fatalf("userTexts = %v, want %v", userTexts, wantTexts)
		}

		// 校验事件流 JSON 契约：queue_updated 清空时显式输出 "pending_inputs":[]，item_added/item_delta 不携带 pending_inputs。
		sawEmptyQueueJSON := false
		for {
			select {
			case ev := <-sub.Events:
				raw, _ := json.Marshal(ev)
				if ev.Type == EventQueueUpdated && strings.Contains(string(raw), `"pending_inputs":[]`) {
					sawEmptyQueueJSON = true
				}
				if (ev.Type == EventItemDelta || ev.Type == EventItemAdded) && strings.Contains(string(raw), "pending_inputs") {
					t.Fatalf("non-queue event should omit pending_inputs: %s", raw)
				}
			default:
				goto checkedEvents
			}
		}
	checkedEvents:
		if !sawEmptyQueueJSON {
			t.Fatal("expected queue_updated event with explicit empty pending_inputs []")
		}
	})
}

func TestIncompleteHistoryRejected(t *testing.T) {
	for _, tc := range []struct{ name, stream, payload string }{
		{"null item", "items", `null`},
		{"missing content", "items", `{"id":"m","kind":"message"}`},
		{"missing turn id", "items_turns", `{"status":"running"}`},
		{"invalid status", "items_turns", `{"turn_id":"t","status":"unknown"}`},
		{"corrupt input record", "items_inputs", `{"kind":"unknown"}`},
		{"missing enqueue id", "items_inputs", `{"kind":"enqueued","revision":1,"queue_kind":"next_turn"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			if _, err := store.Append(ctx, "conv", storage.StreamID(tc.stream), json.RawMessage(tc.payload)); err != nil {
				t.Fatal(err)
			}
			sess, err := NewSession(NewSessionOpt("conv", "items", &staticReplyModel{}, ws, store))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- sess.Run(ctx) }()
			_, queryErr := sess.GetStatus(ctx)
			cancel()
			if err := <-done; queryErr == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("invalid log accepted: query %v, session %v", queryErr, err)
			}
		})
	}
}

func TestSessionRestoreSummaryAcrossPages(t *testing.T) {
	for _, valid := range []bool{true, false} {
		t.Run(fmt.Sprintf("valid=%v", valid), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ws, _ := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
			store, _ := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
			var raw []json.RawMessage
			for i := range 260 {
				item := defs.Item{ID: defs.ItemID(fmt.Sprintf("item_%d", i)), Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: "record"}}
				if i == 128 || i == 259 {
					item.Kind, item.Message = defs.ItemKindContextSummary, nil
					through := defs.ItemID("item_127")
					if valid && i == 259 {
						through = "item_129"
					}
					item.ContextSummary = &defs.ContextSummary{Through: through, Text: "summary"}
				}
				data, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, data)
			}
			if _, err := store.Append(ctx, "conv", "sess", raw...); err != nil {
				t.Fatal(err)
			}
			sess, err := NewSession(NewSessionOpt("conv", "sess", &staticReplyModel{}, ws, store))
			if err != nil {
				t.Fatal(err)
			}
			if !valid {
				if err := sess.Run(ctx); err == nil || !strings.Contains(err.Error(), "摘要边界无效") {
					t.Fatalf("invalid boundary: %v", err)
				}
				return
			}
			done := make(chan error, 1)
			go func() { done <- sess.Run(ctx) }()
			defer func() { cancel(); <-done }()
			snap, err := sess.GetSnapshot(ctx)
			if err != nil || len(snap.Items) != len(raw) || len(agent.GetContextHistory(snap.Items)) != 130 {
				t.Fatalf("recovered %d items, %v", len(snap.Items), err)
			}
		})
	}
}

// BenchmarkSessionReadAndUpdate 通过真实会话循环测量重连快照和离线客户端的排队操作。
func BenchmarkSessionReadAndUpdate(b *testing.B) {
	for _, tc := range []struct {
		name    string
		history int
		pending int
	}{
		{"Snapshot32x1KiB", 32, 0},
		{"Snapshot256x16KiB", 256, 0},
		{"Update32", 0, 32},
		{"Update4096", 0, 4096},
		{"SubscribedUpdate32", 0, 32},
		{"SubscribedUpdate4096", 0, 4096},
		{"Restore256x16KiB", 256, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx, cancel := context.WithCancel(b.Context())
			defer cancel()
			dir := b.TempDir()
			b.Setenv("AURA_CONFIG_DIR", dir)
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(dir))
			if err != nil {
				b.Fatal(err)
			}
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(dir))
			if err != nil {
				b.Fatal(err)
			}
			model := &lastMomentModel{startedCh: make(chan struct{}), releaseCh: make(chan struct{})}
			sess, err := NewSession(NewSessionOpt("conv", "items", model, ws, store))
			if err != nil {
				b.Fatal(err)
			}
			if tc.history > 0 {
				size := 1024
				if tc.history == 256 {
					size *= 16
				}
				entries := make([]json.RawMessage, tc.history)
				for i := range entries {
					item := defs.Item{ID: defs.ItemID(defs.NewID("item")), Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleAssistant, Text: strings.Repeat("a", size)}}
					entries[i], err = json.Marshal(item)
					if err != nil {
						b.Fatal(err)
					}
				}
				if _, err := store.Append(ctx, "conv", "items", entries...); err != nil {
					b.Fatal(err)
				}
			}
			if strings.HasPrefix(tc.name, "Restore") {
				for b.Loop() {
					instance, err := NewSession(NewSessionOpt("conv", "items", model, ws, store))
					if err != nil {
						b.Fatal(err)
					}
					run, stop := context.WithCancel(ctx)
					done := make(chan error, 1)
					go func() { done <- instance.Run(run) }()
					snap, err := instance.GetSnapshot(ctx)
					stop()
					if runErr := <-done; !errors.Is(runErr, context.Canceled) || err != nil || len(snap.Items) != tc.history {
						b.Fatal("restore failed", err, runErr)
					}
				}
				return
			}
			done := make(chan error, 1)
			go func() { done <- sess.Run(ctx) }()
			defer func() { cancel(); <-done }()
			if tc.pending > 0 {
				if _, err := sess.Submit(ctx, SubmitInput{Text: "hold", Mode: InputModeNormal}); err != nil {
					b.Fatal(err)
				}
				<-model.startedCh
				for range tc.pending {
					if _, err := sess.Submit(ctx, SubmitInput{Text: "queued", Mode: InputModeNormal}); err != nil {
						b.Fatal(err)
					}
				}
			}
			snap, err := sess.GetSnapshot(ctx)
			if err != nil {
				b.Fatal(err)
			}
			if tc.pending > 0 {
				first := snap.PendingInputs[0]
				var events <-chan SessionEvent
				if strings.HasPrefix(tc.name, "Subscribed") {
					sub, err := sess.Subscribe(ctx, 0)
					if err != nil {
						b.Fatal(err)
					}
					defer sub.Unsubscribe()
					events = sub.Events
					if len(sub.Snapshot.PendingInputs) != tc.pending {
						b.Fatal("missing initial snapshot")
					}
				}
				for b.Loop() {
					if err := sess.UpdatePendingInput(ctx, first.ID, first.Revision, "edited"); err != nil {
						b.Fatal(err)
					}
					first.Revision++
					if events != nil {
						ev := <-events
						if ev.Type != EventQueueUpdated || ev.PendingInputs == nil || len(*ev.PendingInputs) != tc.pending || (*ev.PendingInputs)[0].Revision != first.Revision {
							b.Fatal("missing queue update")
						}
					}
				}
				return
			}
			for b.Loop() {
				next, err := sess.GetSnapshot(ctx)
				if err != nil || len(next.Items) != tc.history || *next.Context != *snap.Context {
					b.Fatal("snapshot mismatch", err)
				}
			}
		})
	}
}

func TestSubmitIdempotencyAcrossRestart(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	convID := defs.ConversationID("conv_idem")
	sessID := defs.SessionID("sess_idem")

	// 第 1 次运行：空闲直启 + 忙碌入队，各重试一次，校验只启动 1 轮且队列只有 1 条。
	model1 := newControlledQueueModel(0)
	_ = model1.holdCall(1)
	sess1, err := NewSession(NewSessionOpt(convID, sessID, model1, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- sess1.Run(ctx1) }()

	// 非法 client_request_id 返回错误，空正文不污染请求标识。
	if _, err := sess1.Submit(ctx1, SubmitInput{ClientRequestID: "bad\nid", Text: "x"}); err == nil {
		t.Fatal("expected control char client_request_id error")
	}
	if _, err := sess1.Submit(ctx1, SubmitInput{ClientRequestID: "req_idle", Text: "   "}); err == nil {
		t.Fatal("expected empty text error")
	}

	res, err := sess1.Submit(ctx1, SubmitInput{ClientRequestID: "req_idle", Text: "first turn", Mode: InputModeNormal})
	if err != nil || res.Duplicate {
		t.Fatalf("first submit = (%+v, %v), want non-duplicate nil", res, err)
	}
	<-model1.enteredCh

	// 重复提交 req_idle：去重，不入队也不启动新轮。
	res, err = sess1.Submit(ctx1, SubmitInput{ClientRequestID: "req_idle", Text: "first turn", Mode: InputModeNormal})
	if err != nil || !res.Duplicate {
		t.Fatalf("duplicate idle submit = (%+v, %v), want duplicate nil", res, err)
	}
	// 运行中提交 req_queue 两次：队列里只出现一条。
	res, err = sess1.Submit(ctx1, SubmitInput{ClientRequestID: "req_queue", Text: "queued turn", Mode: InputModeNormal})
	if err != nil || res.Duplicate {
		t.Fatalf("first queue submit = (%+v, %v)", res, err)
	}
	res, err = sess1.Submit(ctx1, SubmitInput{ClientRequestID: "req_queue", Text: "queued turn", Mode: InputModeNormal})
	if err != nil || !res.Duplicate {
		t.Fatalf("duplicate queue submit = (%+v, %v)", res, err)
	}
	snap, err := sess1.GetSnapshot(ctx1)
	if err != nil || len(snap.PendingInputs) != 1 || snap.PendingInputs[0].Text != "queued turn" {
		t.Fatalf("pending inputs = %+v err=%v", snap.PendingInputs, err)
	}

	// 优雅停止（保留未消费队列）后重启：req_idle 和 req_queue 仍保持去重。
	cancel1()
	<-done1

	model2 := newControlledQueueModel(0)
	sess2, err := NewSession(NewSessionOpt(convID, sessID, model2, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- sess2.Run(ctx2) }()
	defer func() { cancel2(); <-done2 }()

	for _, id := range []string{"req_idle", "req_queue"} {
		seen, err := sess2.HasClientRequest(ctx2, id)
		if err != nil || !seen {
			t.Fatalf("HasClientRequest(%q) = (%v, %v), want true", id, seen, err)
		}
		dupRes, err := sess2.Submit(ctx2, SubmitInput{ClientRequestID: id, Text: "retry after restart", Mode: InputModeNormal})
		if err != nil || !dupRes.Duplicate {
			t.Fatalf("retry %q after restart = (%+v, %v), want duplicate", id, dupRes, err)
		}
	}
	snap2, err := sess2.GetSnapshot(ctx2)
	if err != nil || snap2.Status != StatusIdle || len(snap2.PendingInputs) != 1 {
		t.Fatalf("restored snap = status:%s pending:%+v err=%v", snap2.Status, snap2.PendingInputs, err)
	}
}

func TestPendingInputRestartRecoveryAndConsumedBoundaries(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	convID := defs.ConversationID("conv_recover_queue")
	sessID := defs.SessionID("sess_recover_queue")

	model1 := newControlledQueueModel(1)
	rel1 := model1.holdCall(1)
	_ = model1.holdCall(2)
	sess1, err := NewSession(NewSessionOpt(convID, sessID, model1, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- sess1.Run(ctx1) }()

	if _, err := sess1.Submit(ctx1, SubmitInput{Text: "turn-1", Mode: InputModeNormal}); err != nil {
		t.Fatal(err)
	}
	<-model1.enteredCh

	att1 := defs.Attachment{ID: "file_1", Name: "a.txt", Size: 4, MediaType: "text/plain", SHA256: "aaaa"}
	att3 := defs.Attachment{ID: "file_3", Name: "c.txt", Size: 4, MediaType: "text/plain", SHA256: "cccc"}
	_, _ = sess1.Submit(ctx1, SubmitInput{Text: "Q1", Mode: InputModeNormal, Files: []defs.Attachment{att1}})
	_, _ = sess1.Submit(ctx1, SubmitInput{Text: "Q2-delete", Mode: InputModeNormal})
	_, _ = sess1.Submit(ctx1, SubmitInput{Text: "Q3", Mode: InputModeNormal, Files: []defs.Attachment{att3}})
	_, _ = sess1.Submit(ctx1, SubmitInput{Text: "S1-consumed", Mode: InputModeSteer})

	snap, _ := sess1.GetSnapshot(ctx1)
	var idQ1, idQ2, idQ3 string
	for _, p := range snap.PendingInputs {
		switch p.Text {
		case "Q1":
			idQ1 = p.ID
		case "Q2-delete":
			idQ2 = p.ID
		case "Q3":
			idQ3 = p.ID
		}
	}
	// 变更顺序、编辑、撤回：普通队列变为 [Q3-edited (rev 2), Q1 (rev 1)]。
	if err := sess1.MovePendingInputToFront(ctx1, idQ3, 1); err != nil {
		t.Fatal(err)
	}
	if err := sess1.UpdatePendingInput(ctx1, idQ3, 1, "Q3-edited"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess1.DeletePendingInput(ctx1, idQ2, 1); err != nil {
		t.Fatal(err)
	}

	// 放行 step 1 -> step 2 读取并消费 S1-consumed；在 step 2 阻塞期间再提交未消费补充 S2-unconsumed，随后停止服务。
	close(rel1)
	<-model1.enteredCh
	if _, err := sess1.Submit(ctx1, SubmitInput{Text: "S2-unconsumed", Mode: InputModeSteer}); err != nil {
		t.Fatal(err)
	}
	cancel1()
	<-done1

	// 模拟第 1 次重启：不应自动执行任何工具或轮次，待处理队列按 [S2-unconsumed(rev 2), Q3-edited(rev 2), Q1(rev 1)] 恢复。
	model2 := newControlledQueueModel(0)
	sess2, err := NewSession(NewSessionOpt(convID, sessID, model2, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- sess2.Run(ctx2) }()

	snap2, err := sess2.GetSnapshot(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	if snap2.Status != StatusIdle {
		t.Fatalf("status after restart = %s, want idle", snap2.Status)
	}
	if len(snap2.PendingInputs) != 3 {
		t.Fatalf("restored pending inputs = %+v, want 3", snap2.PendingInputs)
	}
	if snap2.PendingInputs[0].Text != "S2-unconsumed" || snap2.PendingInputs[0].Kind != PendingInputNextTurn || snap2.PendingInputs[0].Revision != 2 {
		t.Fatalf("pending[0] = %+v", snap2.PendingInputs[0])
	}
	if snap2.PendingInputs[1].Text != "Q3-edited" || snap2.PendingInputs[1].Revision != 2 || len(snap2.PendingInputs[1].Attachments) != 1 || snap2.PendingInputs[1].Attachments[0].ID != att3.ID {
		t.Fatalf("pending[1] = %+v", snap2.PendingInputs[1])
	}
	if snap2.PendingInputs[2].ID != idQ1 || len(snap2.PendingInputs[2].Attachments) != 1 || snap2.PendingInputs[2].Attachments[0].ID != att1.ID {
		t.Fatalf("pending[2] = %+v", snap2.PendingInputs[2])
	}
	// 确认重启期间未误调模型。
	select {
	case step := <-model2.enteredCh:
		t.Fatalf("unexpected auto-run on restart: step %d", step)
	default:
	}

	// 再次重启，确认回滚幂等（S2 版本保持 2，不重复递增）。
	cancel2()
	<-done2

	sess3, err := NewSession(NewSessionOpt(convID, sessID, model2, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	done3 := make(chan error, 1)
	go func() { done3 <- sess3.Run(ctx3) }()
	defer func() { cancel3(); <-done3 }()

	snap3, err := sess3.GetSnapshot(ctx3)
	if err != nil || len(snap3.PendingInputs) != 3 || snap3.PendingInputs[0].Revision != 2 {
		t.Fatalf("second restart snap = %+v err=%v", snap3.PendingInputs, err)
	}

	// 重启后撤回 Q1：必须交回独占附件 att1。
	deletedFiles, err := sess3.DeletePendingInput(ctx3, idQ1, 1)
	if err != nil || len(deletedFiles) != 1 || deletedFiles[0].ID != att1.ID {
		t.Fatalf("DeletePendingInput(Q1) = (%+v, %v), want att1", deletedFiles, err)
	}

	// 显式恢复执行队列：依次执行 S2-unconsumed 与 Q3-edited（携带 att3），绝不重复执行 S1-consumed 或 Q2-delete。
	if err := sess3.ResumePendingInputs(ctx3); err != nil {
		t.Fatalf("ResumePendingInputs: %v", err)
	}
	for {
		s, _ := sess3.GetSnapshot(ctx3)
		if s.Status == StatusIdle && len(s.PendingInputs) == 0 && len(s.Turns) == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	finalSnap, _ := sess3.GetSnapshot(ctx3)
	var userTexts []string
	var q3Files []defs.Attachment
	for _, it := range finalSnap.Items {
		if it.Message != nil && it.Message.Role == defs.RoleUser {
			userTexts = append(userTexts, it.Message.Text)
			if it.Message.Text == "Q3-edited" {
				q3Files = it.Message.Attachments
			}
		}
	}
	wantTexts := []string{"turn-1", "S1-consumed", "S2-unconsumed", "Q3-edited"}
	if !slices.Equal(userTexts, wantTexts) {
		t.Fatalf("userTexts = %v, want %v", userTexts, wantTexts)
	}
	if len(q3Files) != 1 || q3Files[0].ID != att3.ID {
		t.Fatalf("Q3-edited attachments = %+v, want att3", q3Files)
	}
}

func TestSessionHistoryPaginationAndWindowedSubscribe(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	convID := defs.ConversationID("conv_page")
	sessID := defs.SessionID("sess_page")
	ctx := context.Background()

	// 写入 1 条无 turn_id 的历史孤立消息 + 25 个完整轮次（第 15 轮为压缩摘要轮）。
	orphanPayload, _ := json.Marshal(&defs.Item{
		ID: "item_orphan", Kind: defs.ItemKindMessage, CreatedAt: 1000,
		Message: &defs.Message{Role: defs.RoleUser, Text: "legacy orphan"},
	})
	if _, err := store.Append(ctx, storage.StreamPath(convID), storage.StreamID(sessID), orphanPayload); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 25; i++ {
		turnID := defs.TurnID(fmt.Sprintf("turn_%02d", i))
		rec := defs.TurnRecord{
			Compaction: i == 15,
			TurnID:     turnID,
			Status:     defs.TurnStatusCompleted,
			StartedAt:  int64(2000 + i*100),
			UpdatedAt:  int64(2050 + i*100),
		}
		recPayload, _ := json.Marshal(rec)
		if _, err := store.Append(ctx, storage.StreamPath(convID), storage.StreamID(string(sessID)+"_turns"), recPayload); err != nil {
			t.Fatal(err)
		}
		var item *defs.Item
		if i == 15 {
			item = &defs.Item{
				ID:             defs.ItemID(fmt.Sprintf("item_%02d_sum", i)),
				TurnID:         turnID,
				Kind:           defs.ItemKindContextSummary,
				CreatedAt:      rec.UpdatedAt,
				ContextSummary: &defs.ContextSummary{Through: "item_14_u", Text: "compaction summary"},
			}
		} else {
			item = &defs.Item{
				ID:        defs.ItemID(fmt.Sprintf("item_%02d_u", i)),
				TurnID:    turnID,
				Kind:      defs.ItemKindMessage,
				CreatedAt: rec.StartedAt,
				Message:   &defs.Message{Role: defs.RoleUser, Text: fmt.Sprintf("msg-%02d", i)},
			}
		}
		itemPayload, _ := json.Marshal(item)
		if _, err := store.Append(ctx, storage.StreamPath(convID), storage.StreamID(sessID), itemPayload); err != nil {
			t.Fatal(err)
		}
	}

	sess, err := NewSession(NewSessionOpt(convID, sessID, newControlledQueueModel(0), ws, store))
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- sess.Run(runCtx) }()
	defer func() { cancel(); <-done }()

	// 首帧窗口订阅：只返回最近 10 轮（turn_16..turn_25），不包含更早轮次和孤立条目。
	sub, err := sess.Subscribe(runCtx, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	if !sub.Snapshot.HasMoreHistory || sub.Snapshot.TotalTurns != 25 || len(sub.Snapshot.Turns) != 10 {
		t.Fatalf("windowed snapshot = hasMore:%v total:%d turns:%d", sub.Snapshot.HasMoreHistory, sub.Snapshot.TotalTurns, len(sub.Snapshot.Turns))
	}
	if sub.Snapshot.Turns[0].TurnID != "turn_16" || sub.Snapshot.Turns[9].TurnID != "turn_25" || len(sub.Snapshot.Items) != 10 {
		t.Fatalf("unexpected window range: first=%s last=%s items=%d", sub.Snapshot.Turns[0].TurnID, sub.Snapshot.Turns[9].TurnID, len(sub.Snapshot.Items))
	}

	// 第 1 页更早历史：turn_06..turn_15（包含压缩摘要轮 turn_15）。
	page1, err := sess.GetHistoryPage(runCtx, sub.Snapshot.Turns[0].TurnID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !page1.HasMoreHistory || page1.TotalTurns != 25 || len(page1.Turns) != 10 || page1.Turns[0].TurnID != "turn_06" || page1.Turns[9].TurnID != "turn_15" {
		t.Fatalf("page1 = %+v", page1)
	}
	if page1.Items[len(page1.Items)-1].Kind != defs.ItemKindContextSummary {
		t.Fatalf("expected compaction summary in page1, got %+v", page1.Items[len(page1.Items)-1])
	}

	// 最早一页：turn_01..turn_05 + 孤立历史条目，HasMoreHistory = false。
	page2, err := sess.GetHistoryPage(runCtx, page1.Turns[0].TurnID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if page2.HasMoreHistory || len(page2.Turns) != 5 || page2.Turns[0].TurnID != "turn_01" || len(page2.Items) != 6 || page2.Items[0].ID != "item_orphan" {
		t.Fatalf("page2 = hasMore:%v turns:%d items:%d firstItem:%v", page2.HasMoreHistory, len(page2.Turns), len(page2.Items), page2.Items[0].ID)
	}

	// 不存在的边界轮次返回 ErrTurnNotFound。
	if _, err := sess.GetHistoryPage(runCtx, "turn_missing", 10); !errors.Is(err, ErrTurnNotFound) {
		t.Fatalf("missing beforeTurn err = %v, want ErrTurnNotFound", err)
	}
}
