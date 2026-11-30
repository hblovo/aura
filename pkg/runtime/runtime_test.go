package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type echoModel struct{}

func (echoModel) Complete(_ context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	return agent.ModelResponse{Text: "ok from runtime"}, nil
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
