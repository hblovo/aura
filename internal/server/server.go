// Package server 提供 Aura 常驻 HTTP/WebSocket 服务并内嵌 Mobile-First PWA 前端。
package server

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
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
	Addr      string
	Token     string
	Runtime   runtime.Runtime
	Workspace workspace.Workspace
	ModelHub  modelhub.ModelHub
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
	if strings.TrimSpace(opt.Token) == "" {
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
	httpServer := &http.Server{
		Addr:              s.opt.Addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
		mux.HandleFunc("PUT /api/v1/models/providers/{id}", s.withAuth(s.handleUpsertProvider))
		mux.HandleFunc("DELETE /api/v1/models/providers/{id}", s.withAuth(s.handleDeleteProvider))
		mux.HandleFunc("PUT /api/v1/models/routes/{id}", s.withAuth(s.handleUpsertRoute))
		mux.HandleFunc("DELETE /api/v1/models/routes/{id}", s.withAuth(s.handleDeleteRoute))
		mux.HandleFunc("PUT /api/v1/models/active", s.withAuth(s.handleSetActiveModel))
		mux.HandleFunc("POST /api/v1/models/discover", s.withAuth(s.handleDiscoverModels))
		mux.HandleFunc("POST /api/v1/models/test", s.withAuth(s.handleTestProvider))
	}
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/harnesses", s.withAuth(s.handleListHarnesses))
	mux.HandleFunc("GET /api/v1/conversations", s.withAuth(s.handleListConversations))
	mux.HandleFunc("POST /api/v1/conversations", s.withAuth(s.handleCreateConversation))
	mux.HandleFunc("GET /api/v1/conversations/{id}", s.withAuth(s.handleGetConversation))
	mux.HandleFunc("DELETE /api/v1/conversations/{id}", s.withAuth(s.handleDeleteConversation))
	mux.HandleFunc("POST /api/v1/conversations/{id}/messages", s.withAuth(s.handleSubmitMessage))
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

func (s *serverImpl) isAuthorized(r *http.Request) bool {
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
		Title     string     `json:"title"`
		HarnessID harness.ID `json:"harness_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	conv, err := s.opt.Runtime.CreateConversationWithHarness(r.Context(), body.Title, body.HarnessID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, conv)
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

func (s *serverImpl) handleSubmitMessage(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	var body struct {
		Text string            `json:"text"`
		Mode session.InputMode `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if err := s.opt.Runtime.SubmitInput(r.Context(), id, body.Text, body.Mode); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (s *serverImpl) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	id := defs.ConversationID(r.PathValue("id"))
	if err := s.opt.Runtime.Interrupt(r.Context(), id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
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
	sub, err := s.opt.Runtime.Subscribe(r.Context(), convID)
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
