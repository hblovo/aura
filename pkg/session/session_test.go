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

	if err := sess.Submit(context.Background(), "start task", InputModeNormal); err != nil {
		t.Fatalf("Submit normal: %v", err)
	}

	<-model.firstStepCh
	if err := sess.Submit(context.Background(), "please change direction", InputModeSteer); err != nil {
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

	if err := sess.Submit(context.Background(), "bad mode check", InputMode("unknown")); err == nil {
		t.Fatalf("expected invalid input mode error")
	}

	if err := sess.Submit(context.Background(), "initial task", InputModeNormal); err != nil {
		t.Fatalf("Submit normal: %v", err)
	}
	<-model.startedCh
	if err := sess.Submit(context.Background(), "last moment steer", InputModeSteer); err != nil {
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
			if err := sess.Submit(ctx, "start", InputModeNormal); err != nil {
				t.Fatal(err)
			}
			select {
			case <-model.firstStepCh:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for range 200 {
				if err := sess.Submit(ctx, "follow up", tc.mode); err != nil {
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
			if err := sess.Submit(ctx, "next", tc.mode); err != nil {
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
