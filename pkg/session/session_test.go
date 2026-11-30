package session

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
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
