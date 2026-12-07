package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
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

	for _, tc := range []struct{ method, path string }{{"GET", "/api/v1/conversations/test/attachments/file_test"}, {"POST", "/api/v1/conversations/test/messages"}} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s = %d", tc.method, tc.path, resp.StatusCode)
		}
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
	if snap.Files[0].Additions != 1 || snap.Files[0].Deletions != 1 {
		t.Fatalf("expected +1/-1 numstat for a.txt, got %+v", snap.Files[0])
	}
	if snap.Files[1].Additions != 1 || snap.Files[1].Status != "??" {
		t.Fatalf("expected +1 untracked for c.txt, got %+v", snap.Files[1])
	}

	// 单文件精确 Diff：已修改文件、未跟踪文件与未变更文件拒绝。
	diffA, err := inspectGitFileDiff(context.Background(), ws, "a.txt")
	if err != nil || diffA.Additions != 1 || diffA.Deletions != 1 || !strings.Contains(diffA.Diff, "+v2") {
		t.Fatalf("inspectGitFileDiff a.txt: diff=%+v err=%v", diffA, err)
	}
	diffC, err := inspectGitFileDiff(context.Background(), ws, "c.txt")
	if err != nil || diffC.Additions != 1 || !strings.Contains(diffC.Diff, "+new") {
		t.Fatalf("inspectGitFileDiff c.txt: diff=%+v err=%v", diffC, err)
	}
	if _, err := inspectGitFileDiff(context.Background(), ws, "b.txt"); err == nil {
		t.Fatalf("expected error for unchanged file b.txt")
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

// wsClientView 模拟前端按“首帧 snapshot 基线 + 严格连续 seq”维护的本地视图。
type wsClientView struct {
	convID    defs.ConversationID
	hasSnap   bool
	lastSeq   uint64
	status    session.Status
	items     []*defs.Item
	drafts    map[defs.ItemID]string
	approvals map[string]*defs.ApprovalRequest
}

func newWSClientView(convID defs.ConversationID) *wsClientView {
	return &wsClientView{
		convID:    convID,
		drafts:    make(map[defs.ItemID]string),
		approvals: make(map[string]*defs.ApprovalRequest),
	}
}

func (v *wsClientView) apply(t *testing.T, ev session.SessionEvent) {
	t.Helper()
	if !v.hasSnap {
		if ev.Type != session.EventSnapshot || ev.Snapshot == nil {
			t.Fatalf("expected initial frame to be snapshot, got %+v", ev)
		}
		if ev.Snapshot.ConversationID != v.convID {
			t.Fatalf("snapshot convID = %s, want %s", ev.Snapshot.ConversationID, v.convID)
		}
		v.hasSnap = true
		v.lastSeq = ev.Snapshot.EventSeq
		v.status = ev.Snapshot.Status
		v.items = append([]*defs.Item(nil), ev.Snapshot.Items...)
		clear(v.drafts)
		for _, d := range ev.Snapshot.DraftItems {
			if d != nil && d.Message != nil {
				v.drafts[d.ID] = d.Message.Text
			}
		}
		clear(v.approvals)
		for _, a := range ev.Snapshot.PendingApprovals {
			if a != nil {
				cp := *a
				v.approvals[a.ID] = &cp
			}
		}
		return
	}

	if ev.ConversationID != v.convID {
		t.Fatalf("cross-conversation event: got %s, want %s", ev.ConversationID, v.convID)
	}
	if ev.Seq != v.lastSeq+1 {
		t.Fatalf("non-contiguous seq: got %d, want %d (type=%s)", ev.Seq, v.lastSeq+1, ev.Type)
	}
	v.lastSeq = ev.Seq
	if ev.Status != "" {
		v.status = ev.Status
	}
	switch ev.Type {
	case session.EventItemDelta:
		v.drafts[ev.ItemID] += ev.Delta
	case session.EventItemAdded:
		if ev.Item != nil {
			delete(v.drafts, ev.Item.ID)
			v.items = append(v.items, ev.Item)
		}
	case session.EventApprovalRequested:
		if ev.Approval != nil {
			cp := *ev.Approval
			v.approvals[ev.Approval.ID] = &cp
		}
	case session.EventApprovalResolved:
		if ev.Approval != nil {
			delete(v.approvals, ev.Approval.ID)
		}
	case session.EventTurnFinished:
		clear(v.drafts)
		clear(v.approvals)
	}
}

type scriptedSyncModel struct {
	mu           sync.Mutex
	mode         string
	calls        int
	chunk1SentCh chan struct{}
	releaseCh    chan struct{}
}

func (m *scriptedSyncModel) Complete(ctx context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	return m.StreamComplete(ctx, req, nil)
}

func (m *scriptedSyncModel) StreamComplete(ctx context.Context, req agent.ModelRequest, onDelta func(delta agent.StreamDelta)) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.calls++
	callNum := m.calls
	mode := m.mode
	m.mu.Unlock()

	emit := func(s string) {
		if onDelta != nil {
			onDelta(agent.StreamDelta{Kind: defs.DeltaKindText, Text: s})
		}
	}
	emitReasoning := func(s string) {
		if onDelta != nil {
			onDelta(agent.StreamDelta{Kind: defs.DeltaKindReasoning, Text: s})
		}
	}

	switch mode {
	case "reasoning_and_text":
		emitReasoning("thinking...")
		close(m.chunk1SentCh)
		select {
		case <-m.releaseCh:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
		emit("Final Reply")
		return agent.ModelResponse{Reasoning: "thinking...", Text: "Final Reply"}, nil

	case "approval_flow":
		if callNum == 1 {
			emit("checking ")
			emit("workspace")
			return agent.ModelResponse{
				Text: "checking workspace",
				ToolCalls: []*defs.ToolCall{
					{CallID: "rm_call", Name: "bash", Arguments: json.RawMessage(`{"command":"sudo echo aura-review"}`)},
				},
			}, nil
		}
		emit("cleanup ")
		emit("skipped")
		return agent.ModelResponse{Text: "cleanup skipped"}, nil

	case "pause_mid_stream":
		emit("Alpha-")
		close(m.chunk1SentCh)
		select {
		case <-m.releaseCh:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
		emit("Beta")
		return agent.ModelResponse{Text: "Alpha-Beta"}, nil

	default:
		lastUser := ""
		for _, it := range req.History {
			if it.Kind == defs.ItemKindMessage && it.Message != nil && it.Message.Role == defs.RoleUser {
				lastUser = it.Message.Text
			}
		}
		if strings.Contains(lastUser, "slowA") {
			select {
			case <-m.releaseCh:
			case <-ctx.Done():
				return agent.ModelResponse{}, ctx.Err()
			}
		}
		reply := "reply:" + lastUser
		emit(reply)
		return agent.ModelResponse{Text: reply}, nil
	}
}

// TestDualWebSocketSyncAndRecovery 回归验证 R2：
// 1. 手机断线期间桌面处理审批并结束，手机重连后看到同一历史、待批列表与终态；
// 2. 流式输出中途接入/重连，正确继承草稿并续接后续增量；
// 3. 切换会话时旧连接隔离，切回后获取最新收敛状态。
func TestDualWebSocketSyncAndRecovery(t *testing.T) {
	setupEnv := func(t *testing.T, model agent.ModelClient) (*httptest.Server, func()) {
		t.Helper()
		ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
		if err != nil {
			t.Fatalf("NewLocalWorkspace: %v", err)
		}
		store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
		if err != nil {
			t.Fatalf("NewFileLogStorage: %v", err)
		}
		rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(model, ws, store))
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- rt.Run(runCtx) }()

		srv, err := NewServer(NewServerOpt("127.0.0.1:0", "r2-token", rt))
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		cleanup := func() {
			ts.Close()
			cancel()
			<-runDone
		}
		return ts, cleanup
	}

	postJSON := func(t *testing.T, url, body string, wantCode int, out any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer r2-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", url, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != wantCode {
			t.Fatalf("POST %s status = %d, want %d", url, resp.StatusCode, wantCode)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatalf("decode response: %v", err)
			}
		}
	}

	dialConvWS := func(t *testing.T, ctx context.Context, tsURL string, convID defs.ConversationID) (*websocket.Conn, *wsClientView) {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(tsURL, "http") + "/api/v1/ws?conversation_id=" + string(convID) + "&token=r2-token"
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("websocket.Dial: %v", err)
		}
		view := newWSClientView(convID)
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read initial snapshot frame: %v", err)
		}
		var ev session.SessionEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("unmarshal initial frame: %v", err)
		}
		view.apply(t, ev)
		return conn, view
	}

	readNext := func(t *testing.T, ctx context.Context, conn *websocket.Conn, view *wsClientView) session.SessionEvent {
		t.Helper()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws Read: %v", err)
		}
		var ev session.SessionEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("unmarshal ws event: %v", err)
		}
		view.apply(t, ev)
		return ev
	}

	t.Run("mobile disconnects during desktop approval and reconnects to identical state", func(t *testing.T) {
		ts, cleanup := setupEnv(t, &scriptedSyncModel{mode: "approval_flow"})
		defer cleanup()

		var conv runtime.ConversationSummary
		postJSON(t, ts.URL+"/api/v1/conversations", `{"title":"R2 Approval"}`, http.StatusCreated, &conv)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		desktopConn, desktopView := dialConvWS(t, ctx, ts.URL, conv.ID)
		defer desktopConn.CloseNow()
		mobileConn1, mobileView1 := dialConvWS(t, ctx, ts.URL, conv.ID)

		postJSON(t, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/messages", `{"text":"clean build","mode":"normal"}`, http.StatusAccepted, nil)

		var approvalID string
		for approvalID == "" {
			ev := readNext(t, ctx, desktopConn, desktopView)
			if ev.Type == session.EventApprovalRequested && ev.Approval != nil {
				approvalID = ev.Approval.ID
			}
		}
		for len(mobileView1.approvals) == 0 {
			readNext(t, ctx, mobileConn1, mobileView1)
		}

		// 手机断线；桌面端在其离线期间拒绝审批并跑完本轮。
		mobileConn1.CloseNow()

		postJSON(t, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/approvals/"+approvalID, `{"approved":false}`, http.StatusOK, nil)

		for {
			ev := readNext(t, ctx, desktopConn, desktopView)
			if ev.Type == session.EventTurnFinished {
				break
			}
		}

		// 手机重连：仅凭首帧 snapshot 基线即可与桌面端完全收敛一致。
		mobileConn2, mobileView2 := dialConvWS(t, ctx, ts.URL, conv.ID)
		defer mobileConn2.CloseNow()

		if mobileView2.lastSeq != desktopView.lastSeq {
			t.Fatalf("mobile seq = %d, desktop seq = %d", mobileView2.lastSeq, desktopView.lastSeq)
		}
		if mobileView2.status != session.StatusIdle || desktopView.status != session.StatusIdle {
			t.Fatalf("status mismatch: mobile=%s desktop=%s", mobileView2.status, desktopView.status)
		}
		if len(mobileView2.approvals) != 0 || len(desktopView.approvals) != 0 {
			t.Fatalf("expected 0 pending approvals, got mobile=%d desktop=%d", len(mobileView2.approvals), len(desktopView.approvals))
		}
		if len(mobileView2.drafts) != 0 || len(desktopView.drafts) != 0 {
			t.Fatalf("expected 0 remaining drafts, got mobile=%d desktop=%d", len(mobileView2.drafts), len(desktopView.drafts))
		}
		if !reflect.DeepEqual(mobileView2.items, desktopView.items) {
			t.Fatalf("history mismatch:\nmobile=%+v\ndesktop=%+v", mobileView2.items, desktopView.items)
		}
	})

	t.Run("mid-stream connect inherits streaming draft and continues contiguously", func(t *testing.T) {
		model := &scriptedSyncModel{
			mode:         "pause_mid_stream",
			chunk1SentCh: make(chan struct{}),
			releaseCh:    make(chan struct{}),
		}
		ts, cleanup := setupEnv(t, model)
		defer cleanup()

		var conv runtime.ConversationSummary
		postJSON(t, ts.URL+"/api/v1/conversations", `{"title":"R2 Draft"}`, http.StatusCreated, &conv)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		desktopConn, desktopView := dialConvWS(t, ctx, ts.URL, conv.ID)
		defer desktopConn.CloseNow()

		postJSON(t, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/messages", `{"text":"stream test","mode":"normal"}`, http.StatusAccepted, nil)

		<-model.chunk1SentCh
		for len(desktopView.drafts) == 0 {
			readNext(t, ctx, desktopConn, desktopView)
		}

		// 手机在流式输出中途接入，首帧 snapshot 必须包含当前草稿前缀 "Alpha-"。
		mobileConn, mobileView := dialConvWS(t, ctx, ts.URL, conv.ID)
		defer mobileConn.CloseNow()
		if len(mobileView.drafts) != 1 {
			t.Fatalf("expected 1 streaming draft in snapshot, got %+v", mobileView.drafts)
		}
		for _, text := range mobileView.drafts {
			if text != "Alpha-" {
				t.Fatalf("draft prefix = %q, want Alpha-", text)
			}
		}

		close(model.releaseCh)

		for {
			if readNext(t, ctx, desktopConn, desktopView).Type == session.EventTurnFinished {
				break
			}
		}
		for {
			if readNext(t, ctx, mobileConn, mobileView).Type == session.EventTurnFinished {
				break
			}
		}

		if len(mobileView.drafts) != 0 || !reflect.DeepEqual(mobileView.items, desktopView.items) {
			t.Fatalf("converged state mismatch: drafts=%+v mobileItems=%+v desktopItems=%+v", mobileView.drafts, mobileView.items, desktopView.items)
		}
	})

	t.Run("switching conversations isolates streams and catches up on return", func(t *testing.T) {
		model := &scriptedSyncModel{
			mode:      "switch",
			releaseCh: make(chan struct{}),
		}
		ts, cleanup := setupEnv(t, model)
		defer cleanup()

		var convA, convB runtime.ConversationSummary
		postJSON(t, ts.URL+"/api/v1/conversations", `{"title":"Conv A"}`, http.StatusCreated, &convA)
		postJSON(t, ts.URL+"/api/v1/conversations", `{"title":"Conv B"}`, http.StatusCreated, &convB)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		connA1, viewA1 := dialConvWS(t, ctx, ts.URL, convA.ID)
		postJSON(t, ts.URL+"/api/v1/conversations/"+string(convA.ID)+"/messages", `{"text":"slowA","mode":"normal"}`, http.StatusAccepted, nil)
		for viewA1.status != session.StatusRunning {
			readNext(t, ctx, connA1, viewA1)
		}

		// 用户切去 Conv B（关闭旧连接 A1），同时让 Conv A 在后台结束。
		connA1.CloseNow()
		connB, viewB := dialConvWS(t, ctx, ts.URL, convB.ID)
		defer connB.CloseNow()

		close(model.releaseCh)
		postJSON(t, ts.URL+"/api/v1/conversations/"+string(convB.ID)+"/messages", `{"text":"quickB","mode":"normal"}`, http.StatusAccepted, nil)
		for {
			if readNext(t, ctx, connB, viewB).Type == session.EventTurnFinished {
				break
			}
		}

		// 等 Conv A 后台收尾后切回 Conv A，验证无串台且终态完整可见。
		deadline := time.Now().Add(3 * time.Second)
		for {
			connA2, viewA2 := dialConvWS(t, ctx, ts.URL, convA.ID)
			connA2.CloseNow()
			if viewA2.status == session.StatusIdle && len(viewA2.items) == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("convA did not converge after switch back: status=%s items=%d", viewA2.status, len(viewA2.items))
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("reasoning stream draft recovery and turn telemetry", func(t *testing.T) {
		model := &scriptedSyncModel{
			mode:         "reasoning_and_text",
			chunk1SentCh: make(chan struct{}),
			releaseCh:    make(chan struct{}),
		}
		ts, cleanup := setupEnv(t, model)
		defer cleanup()

		var conv runtime.ConversationSummary
		postJSON(t, ts.URL+"/api/v1/conversations", `{"title":"Reasoning"}`, http.StatusCreated, &conv)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		desktopConn, desktopView := dialConvWS(t, ctx, ts.URL, conv.ID)
		defer desktopConn.CloseNow()

		postJSON(t, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/messages", `{"text":"think hard","mode":"normal"}`, http.StatusAccepted, nil)

		<-model.chunk1SentCh
		var sawReasoningDelta bool
		for !sawReasoningDelta {
			ev := readNext(t, ctx, desktopConn, desktopView)
			if ev.Type == session.EventItemDelta && ev.DeltaKind == defs.DeltaKindReasoning && ev.Delta == "thinking..." {
				sawReasoningDelta = true
			}
		}

		// 思考阶段中途重连，快照应包含草稿中的 Reasoning 以及包含 StartedAt/FirstTokenAt 的运行中 TurnRecord。
		mobileConn, mobileView := dialConvWS(t, ctx, ts.URL, conv.ID)
		defer mobileConn.CloseNow()
		snapReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/conversations/"+string(conv.ID), nil)
		snapReq.Header.Set("Authorization", "Bearer r2-token")
		snapResp, err := http.DefaultClient.Do(snapReq)
		if err != nil {
			t.Fatalf("GET conversation snapshot: %v", err)
		}
		if snapResp.StatusCode != http.StatusOK {
			t.Fatalf("GET conversation snapshot status = %d, want 200", snapResp.StatusCode)
		}
		var midSnap session.Snapshot
		if err := json.NewDecoder(snapResp.Body).Decode(&midSnap); err != nil {
			t.Fatalf("decode snapshot: %v", err)
		}
		_ = snapResp.Body.Close()

		if len(midSnap.DraftItems) != 1 || midSnap.DraftItems[0].Message == nil || midSnap.DraftItems[0].Message.Reasoning != "thinking..." {
			t.Fatalf("mid-thought draft missing reasoning: %+v", midSnap.DraftItems)
		}
		if len(midSnap.Turns) != 1 || midSnap.Turns[0].Status != defs.TurnStatusRunning || midSnap.Turns[0].StartedAt == 0 || midSnap.Turns[0].FirstTokenAt < midSnap.Turns[0].StartedAt {
			t.Fatalf("unexpected running turn telemetry: %+v", midSnap.Turns)
		}

		close(model.releaseCh)
		var finishedEv session.SessionEvent
		for {
			ev := readNext(t, ctx, desktopConn, desktopView)
			if ev.Type == session.EventTurnFinished {
				finishedEv = ev
				break
			}
		}
		for {
			if readNext(t, ctx, mobileConn, mobileView).Type == session.EventTurnFinished {
				break
			}
		}

		if finishedEv.Turn == nil || finishedEv.Turn.Status != defs.TurnStatusCompleted || finishedEv.Turn.FirstTokenAt == 0 {
			t.Fatalf("unexpected finished turn record: %+v", finishedEv.Turn)
		}
		if len(desktopView.items) != 2 || desktopView.items[1].Message == nil || desktopView.items[1].Message.Reasoning != "thinking..." || desktopView.items[1].Message.Text != "Final Reply" {
			t.Fatalf("final assistant item mismatch: %+v", desktopView.items)
		}
	})
}

// TestLocalNoAuth 验证仅本机同源调用可省略令牌，并拒绝将此模式绑定到外部接口。
func TestLocalNoAuth(t *testing.T) {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(stubModel{}, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() { cancel(); <-done }()
	opt := NewServerOpt("0.0.0.0:8790", "", rt)
	opt.LocalNoAuth = true
	if _, err := NewServer(opt); err == nil {
		t.Fatal("unrestricted listener accepted")
	}
	opt.Addr = "127.0.0.1:8790"
	srv, err := NewServer(opt)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, host, remote, origin, forwarded string
		want                                  int
	}{
		{"local", "127.0.0.1:8790", "127.0.0.1:3444", "", "", 200},
		{"same origin", "localhost:8790", "[::1]:3444", "http://localhost:8790", "", 200},
		{"nonlocal peer", "localhost:8790", "192.0.2.1:3444", "", "", 401},
		{"foreign hostname", "elsewhere.test", "127.0.0.1:3444", "", "", 401},
		{"foreign origin", "127.0.0.1:8790", "127.0.0.1:3444", "http://elsewhere.test", "", 401},
		{"forwarded", "127.0.0.1:8790", "127.0.0.1:3444", "", "192.0.2.1", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "http://"+tc.host+"/api/v1/conversations", nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("got %d want %d", w.Code, tc.want)
			}
		})
	}
}
