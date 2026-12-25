package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

type queueBlockingModel struct {
	mu        sync.Mutex
	calls     int
	startedCh chan int
	release1  chan struct{}
}

func (m *queueBlockingModel) Complete(ctx context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()
	m.startedCh <- n
	if n == 1 {
		select {
		case <-m.release1:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
	}
	return agent.ModelResponse{Text: "ok"}, nil
}

func TestPendingInputsHTTPAPIAndAttachmentCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	root := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(root))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	model := &queueBlockingModel{startedCh: make(chan int, 8), release1: make(chan struct{})}
	rtOpt := runtime.NewRuntimeOpt(model, ws, store)
	rtOpt.HarnessFactories[harness.IDCodex] = func(string, string) (harness.ExternalSession, error) {
		return noopExternalSession{}, nil
	}
	rt, err := runtime.NewRuntime(rtOpt)
	if err != nil {
		t.Fatal(err)
	}
	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Run(ctx) }()
	defer func() { cancel(); <-rtDone }()

	srvOpt := NewServerOpt("", "secret", rt)
	srvOpt.Workspace = ws
	srv, err := NewServer(srvOpt)
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doJSON := func(method, path string, body any, ifMatch string, authed bool) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if raw, ok := body.(json.RawMessage); ok {
			buf.Write(raw)
		} else if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if authed {
			req.Header.Set("Authorization", "Bearer secret")
		}
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	uploadMessage := func(convID defs.ConversationID, text, fileName, fileBody string) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("text", text)
		_ = mw.WriteField("mode", "normal")
		part, err := mw.CreateFormFile("files", fileName)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte(fileBody))
		_ = mw.Close()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/conversations/"+string(convID)+"/messages", &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("upload status=%d body=%s", resp.StatusCode, raw)
		}
	}

	convA, err := rt.CreateConversation(ctx, "A")
	if err != nil {
		t.Fatal(err)
	}
	convB, err := rt.CreateConversation(ctx, "B")
	if err != nil {
		t.Fatal(err)
	}
	extConv, err := rt.CreateConversationWithHarness(ctx, "EXT", harness.IDCodex, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 启动 convA 第 1 轮并阻塞。
	if _, err := rt.SubmitInput(ctx, convA.ID, runtime.SubmitInputRequest{Text: "running", Mode: session.InputModeNormal}); err != nil {
		t.Fatal(err)
	}
	<-model.startedCh

	// 建立两条 WebSocket 同步验证实时广播。
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws?conversation_id=" + string(convA.ID) + "&token=secret"
	ws1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws1.CloseNow()
	_, firstFrame, err := ws1.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(firstFrame), `"pending_inputs":[]`) {
		t.Fatalf("initial snapshot should contain empty pending_inputs: %s", firstFrame)
	}

	// 两条队列消息分别上传同名文件 notes.txt（内容不同），另排一条纯文本。
	uploadMessage(convA.ID, "msg1", "notes.txt", "CONTENT_ONE")
	uploadMessage(convA.ID, "msg2", "notes.txt", "CONTENT_TWO")
	if _, err := rt.SubmitInput(ctx, convA.ID, runtime.SubmitInputRequest{Text: "plain3", Mode: session.InputModeNormal}); err != nil {
		t.Fatal(err)
	}

	snap, err := rt.GetSnapshot(ctx, convA.ID)
	if err != nil || len(snap.PendingInputs) != 3 {
		t.Fatalf("snap pending = %+v err=%v", snap.PendingInputs, err)
	}
	in1, in2, in3 := snap.PendingInputs[0], snap.PendingInputs[1], snap.PendingInputs[2]
	file1ID := in1.Attachments[0].ID
	file2ID := in2.Attachments[0].ID
	if file1ID == file2ID {
		t.Fatalf("same-filename uploads must get distinct attachment IDs")
	}

	// 1. 鉴权、428 缺条件、412 版本不匹配、404 会话不存在、422 空正文、409 跨会话 ID。
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		body    any
		ifMatch string
		authed  bool
		want    int
	}{
		{"unauth", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in3.ID, map[string]string{"text": "x"}, `"1"`, false, http.StatusUnauthorized},
		{"missing if-match", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in3.ID, map[string]string{"text": "x"}, "", true, http.StatusPreconditionRequired},
		{"malformed if-match", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in3.ID, map[string]string{"text": "x"}, `1`, true, http.StatusPreconditionFailed},
		{"stale if-match", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in3.ID, map[string]string{"text": "x"}, `"99"`, true, http.StatusPreconditionFailed},
		{"missing conv", http.MethodDelete, "/api/v1/conversations/conv_missing/pending-inputs/" + in3.ID, nil, `"1"`, true, http.StatusNotFound},
		{"cross conv id", http.MethodDelete, "/api/v1/conversations/" + string(convB.ID) + "/pending-inputs/" + in3.ID, nil, `"1"`, true, http.StatusConflict},
		{"empty pure text", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in3.ID, map[string]string{"text": "  "}, `"1"`, true, http.StatusUnprocessableEntity},
		{"padded revision", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in2.ID, map[string]string{"text": "x"}, `"01"`, true, http.StatusPreconditionFailed},
		{"trailing document", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in2.ID, json.RawMessage(`{"text":"x"} {}`), `"1"`, true, http.StatusBadRequest},
		{"missing text preserves attachment caption", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in2.ID, map[string]string{}, `"1"`, true, http.StatusBadRequest},
		{"null text preserves attachment caption", http.MethodPatch, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in2.ID, map[string]any{"text": nil}, `"1"`, true, http.StatusBadRequest},
		{"attachment steer rejected", http.MethodPost, "/api/v1/conversations/" + string(convA.ID) + "/pending-inputs/" + in2.ID + "/steer", map[string]any{"turn_id": snap.ActiveTurnID}, `"1"`, true, http.StatusConflict},
		{"external steer rejected", http.MethodPost, "/api/v1/conversations/" + string(extConv.ID) + "/pending-inputs/qin_none/steer", map[string]any{"turn_id": "t1"}, `"1"`, true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doJSON(tc.method, tc.path, tc.body, tc.ifMatch, tc.authed)
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d want=%d body=%s", resp.StatusCode, tc.want, raw)
			}
		})
	}

	// 2. 正常编辑 msg2 -> msg2-edited（204），撤回 msg1（204）并验证 msg1 的同名附件已删除无法下载。
	rPatch := doJSON(http.MethodPatch, "/api/v1/conversations/"+string(convA.ID)+"/pending-inputs/"+in2.ID, map[string]string{"text": "msg2-edited"}, `"1"`, true)
	rPatch.Body.Close()
	if rPatch.StatusCode != http.StatusNoContent {
		t.Fatalf("patch status=%d, want 204", rPatch.StatusCode)
	}
	rDel := doJSON(http.MethodDelete, "/api/v1/conversations/"+string(convA.ID)+"/pending-inputs/"+in1.ID, nil, `"1"`, true)
	rDel.Body.Close()
	if rDel.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status=%d, want 204", rDel.StatusCode)
	}
	// 置顶 plain3 -> 204。
	rMove := doJSON(http.MethodPost, "/api/v1/conversations/"+string(convA.ID)+"/pending-inputs/"+in3.ID+"/move-to-front", nil, `"1"`, true)
	rMove.Body.Close()
	if rMove.StatusCode != http.StatusNoContent {
		t.Fatalf("move-to-front status=%d, want 204", rMove.StatusCode)
	}

	// 释放第 1 轮，让 plain3 和 msg2-edited 依次执行。
	close(model.release1)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, _ := rt.GetSnapshot(ctx, convA.ID)
		if s.Status == session.StatusIdle && len(s.Turns) == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 已撤回 msg1 的同名附件不可下载（404）；未撤回 msg2 的同名附件可下载且字节完整（CONTENT_TWO）。
	rAtt1 := doJSON(http.MethodGet, "/api/v1/conversations/"+string(convA.ID)+"/attachments/"+file1ID, nil, "", true)
	rAtt1.Body.Close()
	if rAtt1.StatusCode != http.StatusNotFound {
		t.Fatalf("withdrawn attachment status=%d, want 404", rAtt1.StatusCode)
	}
	rAtt2 := doJSON(http.MethodGet, "/api/v1/conversations/"+string(convA.ID)+"/attachments/"+file2ID, nil, "", true)
	body2, _ := io.ReadAll(rAtt2.Body)
	rAtt2.Body.Close()
	if rAtt2.StatusCode != http.StatusOK || string(body2) != "CONTENT_TWO" {
		t.Fatalf("remaining attachment status=%d body=%q, want 200 CONTENT_TWO", rAtt2.StatusCode, string(body2))
	}

	// 已出队消费的 msg2 撤回失败（409），其附件依然可下载（200）。
	rLateDel := doJSON(http.MethodDelete, "/api/v1/conversations/"+string(convA.ID)+"/pending-inputs/"+in2.ID, nil, `"2"`, true)
	rLateDel.Body.Close()
	if rLateDel.StatusCode != http.StatusConflict {
		t.Fatalf("late delete status=%d, want 409", rLateDel.StatusCode)
	}
	rAtt2Again := doJSON(http.MethodGet, "/api/v1/conversations/"+string(convA.ID)+"/attachments/"+file2ID, nil, "", true)
	rAtt2Again.Body.Close()
	if rAtt2Again.StatusCode != http.StatusOK {
		t.Fatalf("attachment after failed late delete status=%d, want 200", rAtt2Again.StatusCode)
	}
}

func TestMessageSubmitIdempotencyAndAttachmentDedup(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	model := &queueBlockingModel{startedCh: make(chan int, 8), release1: make(chan struct{})}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(model, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Run(ctx) }()
	defer func() {
		select {
		case <-model.release1:
		default:
			close(model.release1)
		}
		cancel()
		<-rtDone
	}()

	srvOpt := NewServerOpt("127.0.0.1:0", "secret", rt)
	srvOpt.Workspace = ws
	srv, err := NewServer(srvOpt)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	conv, err := rt.CreateConversation(ctx, "Idem")
	if err != nil {
		t.Fatal(err)
	}

	postJSON := func(path string, body any, idempotencyKey string) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	postMultipart := func(reqID, text, filename, content string) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("client_request_id", reqID)
		_ = mw.WriteField("text", text)
		_ = mw.WriteField("mode", "normal")
		fw, _ := mw.CreateFormFile("files", filename)
		_, _ = fw.Write([]byte(content))
		mw.Close()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/messages", &buf)
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. 空闲直启 JSON 幂等：重试返回 duplicate=true，不启动第二轮。
	msgPath := "/api/v1/conversations/" + string(conv.ID) + "/messages"
	if code, out := postJSON(msgPath, map[string]any{"client_request_id": "req_turn_1", "text": "first"}, ""); code != http.StatusAccepted || out["duplicate"] != false {
		t.Fatalf("first submit = (%d, %+v)", code, out)
	}
	<-model.startedCh
	if code, out := postJSON(msgPath, map[string]any{"client_request_id": "req_turn_1", "text": "first"}, ""); code != http.StatusAccepted || out["duplicate"] != true {
		t.Fatalf("duplicate idle submit = (%d, %+v)", code, out)
	}

	// 2. 运行中带附件上传幂等：重试返回 duplicate=true，队列只有 1 条且磁盘附件目录只有 1 份。
	if code, out := postMultipart("req_upload_1", "with file", "spec.txt", "SPEC_BYTES"); code != http.StatusAccepted || out["duplicate"] != false {
		t.Fatalf("first upload = (%d, %+v)", code, out)
	}
	if code, out := postMultipart("req_upload_1", "with file", "spec.txt", "SPEC_BYTES"); code != http.StatusAccepted || out["duplicate"] != true {
		t.Fatalf("duplicate upload = (%d, %+v)", code, out)
	}

	// 3. Idempotency-Key 头兜底同样生效。
	if code, out := postJSON(msgPath, map[string]any{"text": "hdr idem"}, "req_hdr_1"); code != http.StatusAccepted || out["duplicate"] != false {
		t.Fatalf("first header idem = (%d, %+v)", code, out)
	}
	if code, out := postJSON(msgPath, map[string]any{"text": "hdr idem"}, "req_hdr_1"); code != http.StatusAccepted || out["duplicate"] != true {
		t.Fatalf("dup header idem = (%d, %+v)", code, out)
	}

	other, err := rt.CreateConversation(ctx, "Other")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, id, query string
		status          int
		accepted        bool
	}{
		{"unauthorized", string(conv.ID), "req_turn_1", 401, false},
		{"missing conversation", "conv_missing", "req_turn_1", 404, false},
		{"empty", string(conv.ID), "%20", 400, false},
		{"invalid", string(conv.ID), "abc%0Adef", 400, false},
		{"multiple", string(conv.ID), "x&client_request_id=req_turn_1", 400, false},
		{"other conversation", string(other.ID), "req_turn_1", 200, false},
		{"not seen", string(conv.ID), "req_missing", 200, false},
		{"running", string(conv.ID), "req_turn_1", 200, true},
		{"queued attachment", string(conv.ID), "req_upload_1", 200, true},
		{"header", string(conv.ID), "req_hdr_1", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/conversations/"+tc.id+"/messages/receipt?client_request_id="+tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.status != http.StatusUnauthorized {
				req.Header.Set("Authorization", "Bearer secret")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("receipt status = %d, want %d", resp.StatusCode, tc.status)
			}
			if tc.status == http.StatusOK {
				var result map[string]bool
				if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
					t.Fatal(err)
				}
				accepted, present := result["accepted"]
				if !present || len(result) != 1 || accepted != tc.accepted || resp.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("receipt = %v, headers = %v", result, resp.Header)
				}
			}
		})
	}

	snap, err := rt.GetSnapshot(ctx, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.PendingInputs) != 2 {
		t.Fatalf("pending inputs = %+v, want 2", snap.PendingInputs)
	}
	attDir := filepath.Join(wsDir, ".aura", "conversations", string(conv.ID), "attachments")
	entries, err := os.ReadDir(attDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("attachment dirs = %d (err=%v), want exactly 1", len(entries), err)
	}

	// 4. ResumePendingInputs HTTP 端点校验（未鉴权 401、未知会话 404、合法会话 204）。
	reqNoAuth, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/pending-inputs/resume", nil)
	rNoAuth, _ := http.DefaultClient.Do(reqNoAuth)
	rNoAuth.Body.Close()
	if rNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("resume no-auth = %d, want 401", rNoAuth.StatusCode)
	}
	if code, _ := postJSON("/api/v1/conversations/conv_missing/pending-inputs/resume", nil, ""); code != http.StatusNotFound {
		t.Fatalf("resume missing conv = %d, want 404", code)
	}
	if code, _ := postJSON("/api/v1/conversations/"+string(conv.ID)+"/pending-inputs/resume", nil, ""); code != http.StatusNoContent {
		t.Fatalf("resume valid conv = %d, want 204", code)
	}

	// 5. History 分页端点与 WebSocket turn_limit 校验。
	reqHistNoAuth, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/history?limit=1", nil)
	rHistNoAuth, _ := http.DefaultClient.Do(reqHistNoAuth)
	rHistNoAuth.Body.Close()
	if rHistNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("history no-auth = %d, want 401", rHistNoAuth.StatusCode)
	}
	reqHistMiss, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/conversations/"+string(conv.ID)+"/history?before_turn=turn_missing&limit=5", nil)
	reqHistMiss.Header.Set("Authorization", "Bearer secret")
	rHistMiss, _ := http.DefaultClient.Do(reqHistMiss)
	rHistMiss.Body.Close()
	if rHistMiss.StatusCode != http.StatusNotFound {
		t.Fatalf("history missing turn = %d, want 404", rHistMiss.StatusCode)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws?conversation_id=" + string(conv.ID) + "&token=secret&turn_limit=1"
	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.CloseNow()
	_, frame, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Snapshot session.Snapshot `json:"snapshot"`
	}
	if err := json.Unmarshal(frame, &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Snapshot.Turns) != 1 || env.Snapshot.TotalTurns < 1 {
		t.Fatalf("ws turn_limit=1 snapshot turns=%d total=%d", len(env.Snapshot.Turns), env.Snapshot.TotalTurns)
	}
}
