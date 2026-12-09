package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

	sub, err := sess.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()

	if err := sess.Submit(ctx, "hello", InputModeNormal, ""); err != nil {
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

	sub, err := sess.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()

	if err := sess.Submit(ctx, "trigger mcp", InputModeNormal, ""); err != nil {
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
		if err := sess.Submit(ctx, "start turn", InputModeNormal, ""); err != nil {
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
