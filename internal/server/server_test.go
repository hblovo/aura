package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type stubModel struct{}

func (stubModel) Complete(_ context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	return agent.ModelResponse{Text: "hello from ws server"}, nil
}

func TestServerHTTPAndWebSocket(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatalf("NewFileLogStorage: %v", err)
	}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(stubModel{}, ws, store))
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

	srv, err := NewServer(NewServerOpt("127.0.0.1:0", "secret-token", rt))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. 验证嵌入的 PWA 首页与未授权拦截。
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}

	unauthResp, err := http.Get(ts.URL + "/api/v1/conversations")
	if err != nil {
		t.Fatalf("GET unauth: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	// 2. 创建对话并连接 WebSocket 接收实时事件。
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/conversations", bytes.NewReader([]byte(`{"title":"Mobile Test"}`)))
	req.Header.Set("Authorization", "Bearer secret-token")
	createResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST conversation: %v", err)
	}
	defer createResp.Body.Close()
	var conv runtime.ConversationSummary
	if err := json.NewDecoder(createResp.Body).Decode(&conv); err != nil {
		t.Fatalf("decode conversation: %v", err)
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws?conversation_id=" + string(conv.ID) + "&token=secret-token"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	conn, _, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.CloseNow()

	msgReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/messages", bytes.NewReader([]byte(`{"text":"ping","mode":"normal"}`)))
	msgReq.Header.Set("Authorization", "Bearer secret-token")
	msgResp, err := http.DefaultClient.Do(msgReq)
	if err != nil {
		t.Fatalf("POST message: %v", err)
	}
	msgResp.Body.Close()
	if msgResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST message status = %d, want 202", msgResp.StatusCode)
	}

	gotAssistant := false
	for !gotAssistant {
		_, data, err := conn.Read(wsCtx)
		if err != nil {
			t.Fatalf("ws Read: %v", err)
		}
		var ev session.SessionEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		if ev.Type == session.EventItemAdded && ev.Item != nil && ev.Item.Message != nil && ev.Item.Message.Text == "hello from ws server" {
			gotAssistant = true
		}
	}
}

// TestGitReviewBoundCommit 回归验证 R5：仅提交已审阅文件，外部改动后旧 review_hash 被拒绝 (409)。
func TestGitReviewBoundCommit(t *testing.T) {
	dir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(dir))
	if err != nil {
		t.Fatalf("NewLocalWorkspace: %v", err)
	}

	initCmd := `git init && git config user.name "test" && git config user.email "test@example.com" && echo "v1" > a.txt && echo "v1" > b.txt && git add -A && git commit -m "init"`
	if res, err := ws.RunCommand(context.Background(), workspace.CommandRequest{Command: initCmd}); err != nil || res.ExitCode != 0 {
		t.Fatalf("git init failed: err=%v out=%s", err, res.Output)
	}

	// 制造 unstaged (a.txt) 和 untracked (c.txt) 变更。
	if err := ws.WriteFile(context.Background(), "a.txt", []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := ws.WriteFile(context.Background(), "c.txt", []byte("new\n"), 0o644); err != nil {
		t.Fatalf("write c.txt: %v", err)
	}

	snap, err := inspectGitReview(context.Background(), ws)
	if err != nil {
		t.Fatalf("inspectGitReview: %v", err)
	}
	if snap.ReviewHash == "" || len(snap.Files) != 2 {
		t.Fatalf("unexpected snap: %+v", snap)
	}

	// 模拟外部修改 b.txt，旧 review_hash 必须失效。
	if err := ws.WriteFile(context.Background(), "b.txt", []byte("surprise\n"), 0o644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	if _, err := commitReviewedFiles(context.Background(), ws, "stale commit", snap.ReviewHash, []string{"a.txt"}); err != errReviewStale {
		t.Fatalf("expected errReviewStale, got %v", err)
	}

	// 刷新审阅后，只提交 a.txt，确保 b.txt 与 c.txt 保留在工作区未提交。
	snap2, err := inspectGitReview(context.Background(), ws)
	if err != nil {
		t.Fatalf("inspectGitReview 2: %v", err)
	}
	if _, err := commitReviewedFiles(context.Background(), ws, "only a", snap2.ReviewHash, []string{"a.txt"}); err != nil {
		t.Fatalf("commitReviewedFiles: %v", err)
	}

	after, err := inspectGitReview(context.Background(), ws)
	if err != nil {
		t.Fatalf("inspectGitReview after: %v", err)
	}
	if len(after.Files) != 2 {
		t.Fatalf("expected b.txt and c.txt to remain uncommitted, got %+v", after.Files)
	}
}
