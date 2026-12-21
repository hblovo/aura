package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type forkTestHarness struct{ fakeExternalHarness }

func (f *forkTestHarness) RunTurn(ctx context.Context, prompt string, cb harness.TurnCallbacks) error {
	if f.threadID == "" {
		f.threadID = defs.NewID("thread")
	}
	return f.fakeExternalHarness.RunTurn(ctx, prompt, cb)
}

func TestForkConversationExternalContext(t *testing.T) {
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
			opt := NewRuntimeOpt(echoModel{}, ws, store)
			opt.HarnessFactories[engine] = func(_, resume string) (harness.ExternalSession, error) {
				return &forkTestHarness{fakeExternalHarness{threadID: resume}}, nil
			}
			start := func() (Runtime, func()) {
				rt, err := NewRuntime(opt)
				if err != nil {
					t.Fatal(err)
				}
				life, stop := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- rt.Run(life) }()
				return rt, func() { stop(); <-done }
			}
			rt, stop := start()
			defer func() { stop() }()
			send := func(id defs.ConversationID, text string) session.Snapshot {
				sub, err := rt.Subscribe(ctx, id, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer sub.Unsubscribe()
				if _, err := rt.SubmitInput(ctx, id, SubmitInputRequest{Text: text, Mode: session.InputModeNormal}); err != nil {
					t.Fatal(err)
				}
				for {
					select {
					case e := <-sub.Events:
						if e.Type != session.EventTurnFinished {
							continue
						}
						if e.Turn.Status != defs.TurnStatusCompleted {
							t.Fatal(e.Turn)
						}
						snap, err := rt.GetSnapshot(ctx, id)
						if err != nil {
							t.Fatal(err)
						}
						return snap
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			parent, err := rt.CreateConversationWithHarness(ctx, "源对话", engine, nil)
			if err != nil {
				t.Fatal(err)
			}
			first := send(parent.ID, "included-marker")
			second := send(parent.ID, "excluded-marker")
			if err := rt.CompactContext(ctx, parent.ID); err == nil || second.Context != nil {
				t.Fatal("external engine offered Aura compaction")
			}
			for i, turn := range second.Turns {
				rewound, err := rt.RewindConversation(ctx, parent.ID, turn.TurnID)
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := rt.GetSnapshot(ctx, rewound.ID)
				if err != nil || len(snapshot.Turns) != i || rewound.BranchTurn != turn.TurnID || !rewound.BranchBeforeTurn || rewound.NativeThreadID != "" {
					t.Fatalf("rewind: %+v %v", rewound, err)
				}
				continued := send(rewound.ID, "revised")
				reply := continued.Items[len(continued.Items)-1].Message.Text
				if strings.Contains(reply, "excluded-marker") || strings.Contains(reply, "included-marker") != (i == 1) {
					t.Fatalf("incorrect rewind context: %s", reply)
				}
				if err := rt.DeleteConversation(ctx, rewound.ID); err != nil {
					t.Fatal(err)
				}
			}
			list, err := rt.ListConversations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			thread := list[0].NativeThreadID
			branch, err := rt.ForkConversation(ctx, parent.ID, first.Turns[0].TurnID)
			if err != nil {
				t.Fatal(err)
			}
			if branch.BranchedFrom != parent.ID || branch.NativeThreadID != "" || branch.HarnessID != engine {
				t.Fatal(branch)
			}
			if err := rt.DeleteConversation(ctx, parent.ID); err != nil {
				t.Fatal(err)
			}
			stop()
			rt, stop = start()
			next := send(branch.ID, "first branch input")
			reply := next.Items[len(next.Items)-1].Message.Text
			if !strings.Contains(reply, "included-marker") || strings.Contains(reply, "excluded-marker") {
				t.Fatalf("wrong branch context: %s", reply)
			}
			list, err = rt.ListConversations(ctx)
			if err != nil || len(list) != 1 || list[0].NativeThreadID == thread || list[0].NativeThreadID == "" {
				t.Fatalf("branch thread: %+v %v", list, err)
			}
			latest := send(branch.ID, "second branch input")
			if strings.Contains(latest.Items[len(latest.Items)-1].Message.Text, "included-marker") {
				t.Fatal("history injected twice")
			}
		})
	}
}
