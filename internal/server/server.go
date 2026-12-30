// Package server 提供 Aura 常驻 HTTP/WebSocket 服务并内嵌 Mobile-First PWA 前端。
package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/hblovo/aura/pkg/attachment"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/modelhub"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/workspace"
)

//go:embed web/*
var embeddedWebFS embed.FS

// Server 对外暴露 HTTP/WebSocket 协议并托管内嵌 PWA。
type Server interface {
	// Handler 返回用于测试或挂载的 http.Handler。
	Handler() http.Handler
	// Run 启动监听并在 ctx 取消时优雅关闭。
	Run(ctx context.Context) error
}

// ServerOpt 是服务端启动所需的只读配置。
type ServerOpt struct {
	// Listening 在绑定成功时通知调用方实际监听地址。
	Listening   chan<- net.Addr
	Addr        string
	LocalNoAuth bool
	Token       string
	Runtime     runtime.Runtime
	Workspace   workspace.Workspace
	ModelHub    modelhub.ModelHub
	Magpie      *modelhub.LocalMagpie
}

// NewServerOpt 构造服务端配置。
func NewServerOpt(addr, token string, rt runtime.Runtime) ServerOpt {
	return ServerOpt{
		Addr:    addr,
		Token:   token,
		Runtime: rt,
	}
}

type serverImpl struct {
	opt     ServerOpt
	handler http.Handler
}

// NewServer 创建并校验 Aura 服务端实例。
func NewServer(opt ServerOpt) (Server, error) {
	if opt.Runtime == nil {
		return nil, errors.New("runtime is required")
	}
	if strings.TrimSpace(opt.Addr) == "" {
		opt.Addr = "127.0.0.1:8790"
	}
	if opt.LocalNoAuth {
		host, _, err := net.SplitHostPort(opt.Addr)
		ip, parseErr := netip.ParseAddr(host)
		if err != nil || parseErr != nil || !ip.Unmap().IsLoopback() {
			return nil, errors.New("local access without a token requires a loopback IP listener")
		}
	} else if strings.TrimSpace(opt.Token) == "" {
		return nil, errors.New("access token is required")
	}

	s := &serverImpl{opt: opt}
	s.handler = s.buildRouter()
	return s, nil
}

func (s *serverImpl) Handler() http.Handler {
	return s.handler
}

func (s *serverImpl) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.opt.Addr)
	if err != nil {
		return err
	}
	if s.opt.Listening != nil {
		select {
		case s.opt.Listening <- listener.Addr():
		case <-ctx.Done():
			_ = listener.Close()
			return ctx.Err()
		}
	}
	httpServer := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

func (s *serverImpl) buildRouter() http.Handler {
	mux := http.NewServeMux()
	if s.opt.ModelHub != nil {
		mux.HandleFunc("GET /api/v1/models/hub", s.withAuth(s.handleGetModelHub))
		mux.HandleFunc("PUT /api/v1/models/development", s.withAuth(s.handleDevelopmentModels))
		if s.opt.Magpie != nil {
			mux.HandleFunc("POST /api/v1/models/magpie/login/{provider}", s.withAuth(s.handleSubscriptionLogin))
			for _, method := range []string{"GET", "POST", "DELETE"} {
				mux.HandleFunc(method+" /api/v1/models/magpie", s.withAuth(s.handleMagpie))
			}
		}
		mux.HandleFunc("PUT /api/v1/models/providers/{id}", s.withAuth(s.handleUpsertProvider))
		mux.HandleFunc("DELETE /api/v1/models/providers/{id}", s.withAuth(s.handleDeleteProvider))
		mux.HandleFunc("PUT /api/v1/models/routes/{id}", s.withAuth(s.handleUpsertRoute))
		mux.HandleFunc("DELETE /api/v1/models/routes/{id}", s.withAuth(s.handleDeleteRoute))
		mux.HandleFunc("PUT /api/v1/models/active", s.withAuth(s.handleSetActiveModel))
		mux.HandleFunc("POST /api/v1/models/discover", s.withAuth(s.handleDiscoverModels))
		mux.HandleFunc("POST /api/v1/models/test", s.withAuth(s.handleTestProvider))
	}
	mux.HandleFunc("GET /api/v1/models/efforts", s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		writeJSON(w, http.StatusOK, defs.GetEffortChoices(query.Get("protocol"), query.Get("model")))
	}))
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/extensions", s.withAuth(s.handleExtensions))
	mux.HandleFunc("GET /api/v1/extensions/skills/{name}", s.withAuth(s.handleExtensions))
	mux.HandleFunc("GET /api/v1/extensions/context", s.withAuth(s.handleExtensionContext))
	mux.HandleFunc("PUT /api/v1/extensions/plugins/{id}/enabled", s.withAuth(s.handleSetPluginEnabled))
	mux.HandleFunc("POST /api/v1/extensions/plugins/{id}/update", s.withAuth(s.handleUpdatePlugin))
	mux.HandleFunc("DELETE /api/v1/extensions/plugins/{id}", s.withAuth(s.handleUninstallPlugin))
	mux.HandleFunc("POST /api/v1/conversations/{id}/mcp/{server}/discover", s.withAuth(s.handleDiscoverMCP))
	mux.HandleFunc("GET /api/v1/model-choices", s.withAuth(s.handleModelChoices))
	mux.HandleFunc("GET /api/v1/harnesses", s.withAuth(s.handleListHarnesses))
	mux.HandleFunc("GET /api/v1/conversations", s.withAuth(s.handleListConversations))
	mux.HandleFunc("POST /api/v1/conversations", s.withAuth(s.handleCreateConversation))
	mux.HandleFunc("GET /api/v1/conversations/{id}", s.withAuth(s.handleGetConversation))
	mux.HandleFunc("GET /api/v1/conversations/{id}/history", s.withAuth(s.handleGetHistoryPage))
	mux.HandleFunc("PUT /api/v1/conversations/{id}/execution", s.withAuth(s.handleSetConversationExecution))
	mux.HandleFunc("PATCH /api/v1/conversations/{id}", s.withAuth(s.handleUpdateConversation))
	mux.HandleFunc("POST /api/v1/conversations/{id}/compact", s.withAuth(s.handleCompactContext))
	mux.HandleFunc("POST /api/v1/conversations/{id}/branches", s.withAuth(s.handleForkConversation))
	mux.HandleFunc("DELETE /api/v1/conversations/{id}", s.withAuth(s.handleDeleteConversation))
	mux.HandleFunc("GET /api/v1/conversations/{id}/attachments/{file}", s.withAuth(s.handleAttachment))
	mux.HandleFunc("POST /api/v1/conversations/{id}/messages", s.withAuth(s.handleSubmitMessage))
	mux.HandleFunc("GET /api/v1/conversations/{id}/messages/receipt", s.withAuth(s.handleGetMessageReceipt))
	mux.HandleFunc("POST /api/v1/conversations/{id}/pending-inputs/resume", s.withAuth(s.handleResumePendingInputs))
	mux.HandleFunc("PATCH /api/v1/conversations/{id}/pending-inputs/{input}", s.withAuth(s.handlePendingInput))
	mux.HandleFunc("DELETE /api/v1/conversations/{id}/pending-inputs/{input}", s.withAuth(s.handlePendingInput))
	mux.HandleFunc("POST /api/v1/conversations/{id}/pending-inputs/{input}/move-to-front", s.withAuth(s.handlePendingInput))
	mux.HandleFunc("POST /api/v1/conversations/{id}/pending-inputs/{input}/steer", s.withAuth(s.handlePendingInput))
	mux.HandleFunc("POST /api/v1/conversations/{id}/interrupt", s.withAuth(s.handleInterrupt))
	mux.HandleFunc("POST /api/v1/conversations/{id}/approvals/{approval_id}", s.withAuth(s.handleResolveApproval))
	mux.HandleFunc("GET /api/v1/git/status", s.withAuth(s.handleGitStatus))
	mux.HandleFunc("GET /api/v1/git/diff", s.withAuth(s.handleGitFileDiff))
	mux.HandleFunc("POST /api/v1/git/commit", s.withAuth(s.handleGitCommit))
	mux.HandleFunc("GET /api/v1/ws", s.handleWebSocket)

	webSub, err := fs.Sub(embeddedWebFS, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServer(http.FS(webSub)))
	return mux
}

func (s *serverImpl) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func isDirectLocalRequest(r *http.Request) bool {
	host := (&url.URL{Host: r.Host}).Hostname()
	ip, _ := netip.ParseAddr(host)
	if !isLoopbackRequest(r) || !(host == "localhost" || ip.Unmap().IsLoopback()) ||
		r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.Header.Get("Forwarded") != "" ||
		r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		return origin == "http://"+r.Host
	}
	return true
}

func (s *serverImpl) isAuthorized(r *http.Request) bool {
	if s.opt.LocalNoAuth {
		return isDirectLocalRequest(r)
	}
	auth := r.Header.Get("Authorization")
	candidate := ""
	if strings.HasPrefix(auth, "Bearer ") {
		candidate = strings.TrimPrefix(auth, "Bearer ")
	} else {
		candidate = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.opt.Token)) == 1
}

func (s *serverImpl) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *serverImpl) handleModelChoices(w http.ResponseWriter, r *http.Request) {
	hub := s.opt.ModelHub
	var snapshot modelhub.HubSnapshot
	if hub != nil {
		snapshot = hub.GetSnapshot()
	}
	var root string
	if s.opt.Workspace != nil {
		root = s.opt.Workspace.GetRootDirectory()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, harness.ModelCatalog{Workspace: root, Choices: harness.GetModelChoices(harness.ProbeAll(r.Context()), snapshot)})
}

func (s *serverImpl) handleListHarnesses(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"harnesses": harness.ProbeAll(r.Context())})
}

func (s *serverImpl) handleListConversations(w http.ResponseWriter, r *http.Request) {
	list, err := s.opt.Runtime.ListConversations(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": list})
}

func (s *serverImpl) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title       string                `json:"title"`
		HarnessID   harness.ID            `json:"harness_id"`
		ModelTarget *modelhub.RouteTarget `json:"model_target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	conv, err := s.opt.Runtime.CreateConversationWithHarness(r.Context(), body.Title, body.HarnessID, body.ModelTarget)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, conv)
}

func (s *serverImpl) handleSetConversationExecution(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HarnessID   harness.ID            `json:"harness_id"`
		ModelTarget *modelhub.RouteTarget `json:"model_target"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil || body.HarnessID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请选择执行引擎"})
		return
	}
	if err := s.opt.Runtime.SetConversationExecution(r.Context(), defs.ConversationID(r.PathValue("id")), body.HarnessID, body.ModelTarget); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *serverImpl) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	snap, err := s.opt.Runtime.GetSnapshot(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func parsePositiveLimit(raw string, fallback, maxLimit int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return min(n, maxLimit)
}

func (s *serverImpl) handleGetHistoryPage(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	beforeTurn := defs.TurnID(strings.TrimSpace(r.URL.Query().Get("before_turn")))
	limit := parsePositiveLimit(r.URL.Query().Get("limit"), 20, 200)
	page, err := s.opt.Runtime.GetHistoryPage(r.Context(), id, beforeTurn, limit)
	if err != nil {
		if errors.Is(err, runtime.ErrConversationNotFound) || errors.Is(err, session.ErrTurnNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *serverImpl) handleGetMessageReceipt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ids := r.URL.Query()["client_request_id"]
	if len(ids) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请提供一个 client_request_id"})
		return
	}
	accepted, err := s.opt.Runtime.IsMessageAccepted(r.Context(), defs.ConversationID(r.PathValue("id")), ids[0])
	switch {
	case errors.Is(err, runtime.ErrConversationNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
	case errors.Is(err, session.ErrInvalidClientRequestID):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "暂时无法核对消息"})
	default:
		writeJSON(w, http.StatusOK, map[string]bool{"accepted": accepted})
	}
}

func (s *serverImpl) handleSubmitMessage(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	var body struct {
		ExpectedTurnID      *defs.TurnID          `json:"expected_turn_id"`
		ExpectedHarnessID   harness.ID            `json:"expected_harness_id"`
		ExpectedModelTarget *modelhub.RouteTarget `json:"expected_model_target"`
		ClientRequestID     string                `json:"client_request_id"`
		Text                string                `json:"text"`
		Mode                session.InputMode     `json:"mode"`
		ReasoningEffort     defs.ReasoningEffort  `json:"reasoning_effort"`
	}
	var files []attachment.Upload
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, attachment.MaxTotalBytes+(1<<20))
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无法读取附件，单条消息合计最多 16 MiB"})
			return
		}
		defer r.MultipartForm.RemoveAll()
		body.ClientRequestID = r.PostFormValue("client_request_id")
		body.Text = r.PostFormValue("text")
		body.Mode = session.InputMode(r.PostFormValue("mode"))
		body.ReasoningEffort = defs.ReasoningEffort(r.PostFormValue("reasoning_effort"))
		headers := r.MultipartForm.File["files"]
		if len(headers) == 0 || len(headers) > attachment.MaxFiles {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "每条消息可附 1 至 4 个文件"})
			return
		}
		for _, header := range headers {
			if header.Size > attachment.MaxFileBytes {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "单文件最多 8 MiB"})
				return
			}
			f, err := header.Open()
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无法读取附件"})
				return
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "附件读取失败"})
				return
			}
			files = append(files, attachment.Upload{Name: header.Filename, Data: data})
		}
	} else if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if strings.TrimSpace(body.ClientRequestID) == "" {
		body.ClientRequestID = r.Header.Get("Idempotency-Key")
	}
	res, err := s.opt.Runtime.SubmitInput(r.Context(), id, runtime.SubmitInputRequest{
		ExpectedTurnID: body.ExpectedTurnID, ExpectedHarnessID: body.ExpectedHarnessID, ExpectedModelTarget: body.ExpectedModelTarget,
		ClientRequestID: body.ClientRequestID,
		Text:            body.Text,
		Mode:            body.Mode,
		Effort:          body.ReasoningEffort,
		Files:           files,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true, "duplicate": res.Duplicate})
}

func (s *serverImpl) handleResumePendingInputs(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	if err := s.opt.Runtime.ResumePendingInputs(r.Context(), id); err != nil {
		writePendingInputError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseIfMatchRevision(r *http.Request) (uint64, int, string) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		return 0, http.StatusPreconditionRequired, "缺少 If-Match 版本条件"
	}
	if len(r.Header.Values("If-Match")) != 1 || len(raw) < 3 || raw[1] == '0' || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return 0, http.StatusPreconditionFailed, "无效的版本条件"
	}
	rev, err := strconv.ParseUint(raw[1:len(raw)-1], 10, 64)
	if err != nil || rev == 0 {
		return 0, http.StatusPreconditionFailed, "无效的版本条件"
	}
	return rev, 0, ""
}

func writePendingInputError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, runtime.ErrConversationNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
	case errors.Is(err, session.ErrPendingInputConflict):
		writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": err.Error()})
	case errors.Is(err, session.ErrPendingInputNotFound), errors.Is(err, session.ErrPendingInputStateConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, session.ErrPendingInputInvalidText):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func (s *serverImpl) handlePendingInput(w http.ResponseWriter, r *http.Request) {
	rev, code, msg := parseIfMatchRevision(r)
	if code != 0 {
		writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	id := defs.ConversationID(r.PathValue("id"))
	input := r.PathValue("input")
	var err error
	switch {
	case r.Method == http.MethodDelete:
		err = s.opt.Runtime.DeletePendingInput(r.Context(), id, input, rev)
	case r.Method == http.MethodPatch:
		var body struct {
			Text *string `json:"text"`
		}
		data, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if readErr != nil || json.Unmarshal(data, &body) != nil || body.Text == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected a JSON object with a text string"})
			return
		}
		err = s.opt.Runtime.UpdatePendingInput(r.Context(), id, input, rev, *body.Text)
	case strings.HasSuffix(r.Pattern, "/move-to-front"):
		err = s.opt.Runtime.MovePendingInputToFront(r.Context(), id, input, rev)
	default:
		var body struct {
			TurnID defs.TurnID `json:"turn_id"`
		}
		data, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if readErr != nil || len(bytes.TrimSpace(data)) != 0 && json.Unmarshal(data, &body) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		err = s.opt.Runtime.SteerPendingInput(r.Context(), id, input, rev, body.TurnID)
	}
	if err != nil {
		writePendingInputError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAttachment 只提供本会话已发布到消息中的文件快照。
func (s *serverImpl) handleAttachment(w http.ResponseWriter, r *http.Request) {
	a, data, err := s.opt.Runtime.GetAttachment(r.Context(), defs.ConversationID(r.PathValue("id")), r.PathValue("file"))
	if err != nil {
		if a.ID == "" {
			http.NotFound(w, r)
		} else {
			writeJSON(w, http.StatusGone, map[string]string{"error": "附件缺失或内容已改变"})
		}
		return
	}
	w.Header().Set("Content-Type", a.MediaType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	http.ServeContent(w, r, a.Name, time.Time{}, bytes.NewReader(data))
}

func (s *serverImpl) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	if err := s.opt.Runtime.Interrupt(r.Context(), id, defs.TurnID(r.URL.Query().Get("turn_id"))); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *serverImpl) handleUpdateConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title  *string `json:"title"`
		Pinned *bool   `json:"pinned"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil || body.Title == nil && body.Pinned == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少有效会话修改"})
		return
	}
	if err := s.opt.Runtime.UpdateConversation(r.Context(), defs.ConversationID(r.PathValue("id")), body.Title, body.Pinned); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *serverImpl) handleCompactContext(w http.ResponseWriter, r *http.Request) {
	if err := s.opt.Runtime.CompactContext(r.Context(), defs.ConversationID(r.PathValue("id"))); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (s *serverImpl) handleForkConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Through defs.TurnID `json:"through_turn_id"`
		Before  defs.TurnID `json:"before_turn_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的分支起点"})
		return
	}
	if body.Before != "" && body.Through != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请选择一个分支边界"})
		return
	}
	var branch runtime.ConversationSummary
	var err error
	id := defs.ConversationID(r.PathValue("id"))
	if body.Before != "" {
		branch, err = s.opt.Runtime.RewindConversation(r.Context(), id, body.Before)
	} else {
		branch, err = s.opt.Runtime.ForkConversation(r.Context(), id, body.Through)
	}
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, branch)
}

func (s *serverImpl) handleDeleteConversation(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	if err := s.opt.Runtime.DeleteConversation(r.Context(), id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *serverImpl) handleResolveApproval(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	approvalID := r.PathValue("approval_id")
	var body struct {
		Approved bool `json:"approved"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if err := s.opt.Runtime.ResolveApproval(r.Context(), id, approvalID, body.Approved); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *serverImpl) handleGitStatus(w http.ResponseWriter, r *http.Request) {
	if s.opt.Workspace == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "workspace not configured"})
		return
	}
	snap, err := inspectGitReview(r.Context(), s.opt.Workspace)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *serverImpl) handleGitFileDiff(w http.ResponseWriter, r *http.Request) {
	if s.opt.Workspace == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "workspace not configured"})
		return
	}
	relPath := r.URL.Query().Get("path")
	snap, err := inspectGitFileDiff(r.Context(), s.opt.Workspace, relPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *serverImpl) handleGitCommit(w http.ResponseWriter, r *http.Request) {
	if s.opt.Workspace == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "workspace not configured"})
		return
	}
	var body struct {
		Message    string   `json:"message"`
		ReviewHash string   `json:"review_hash"`
		Files      []string `json:"files"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	out, err := commitReviewedFiles(r.Context(), s.opt.Workspace, body.Message, body.ReviewHash, body.Files)
	if errors.Is(err, errReviewStale) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"output": out})
}

func (s *serverImpl) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	convID := defs.ConversationID(r.URL.Query().Get("conversation_id"))
	turnLimit := parsePositiveLimit(r.URL.Query().Get("turn_limit"), 0, 200)
	sub, err := s.opt.Runtime.Subscribe(r.Context(), convID, turnLimit)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	defer sub.Unsubscribe()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	ctx := conn.CloseRead(r.Context())

	// 首帧发送与订阅同一事件循环步捕获的基线快照：{type:"snapshot",snapshot:{...,draft_items:[...]}}
	snapCopy := sub.Snapshot
	initialFrame := struct {
		Type     session.EventType `json:"type"`
		Snapshot *session.Snapshot `json:"snapshot"`
	}{
		Type:     session.EventSnapshot,
		Snapshot: &snapCopy,
	}
	if err := writeWSJSON(ctx, conn, initialFrame); err != nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.Events:
			if !ok {
				_ = conn.Close(websocket.StatusGoingAway, "resync required")
				return
			}
			if err := writeWSJSON(ctx, conn, ev); err != nil {
				return
			}
		}
	}
}

func writeWSJSON(ctx context.Context, conn *websocket.Conn, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, payload)
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}
