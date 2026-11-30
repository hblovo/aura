package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/session"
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

	rt, err := NewRuntime(NewRuntimeOpt(echoModel{}, ws, store))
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

	conv, err := rt.CreateConversation(context.Background(), "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	sub, err := rt.Subscribe(context.Background(), conv.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	if err := rt.SubmitInput(context.Background(), conv.ID, "hello runtime", session.InputModeNormal); err != nil {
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
	sub, err := rt1.Subscribe(context.Background(), conv.ID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := rt1.SubmitInput(context.Background(), conv.ID, "delete temp", session.InputModeNormal); err != nil {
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
		errCh <- rt.SubmitInput(context.Background(), conv.ID, "first title message", session.InputModeNormal)
	}()

	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent op failed: %v", err)
		}
	}
}
