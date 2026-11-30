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
