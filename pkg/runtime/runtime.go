// Package runtime 管理常驻服务内的全部对话、元信息持久化恢复与 Session 生命周期。
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

const metadataStreamID storage.StreamID = "metadata"

// ConversationSummary 是对话列表展示与持久化的元信息。
type ConversationSummary struct {
	ID            defs.ConversationID `json:"id"`
	RootSessionID defs.SessionID      `json:"root_session_id"`
	Title         string              `json:"title"`
	CreatedAt     int64               `json:"created_at"`
	Status        session.Status      `json:"status"`
}

// Runtime 持有所有活动对话，对外提供统一的创建、恢复、查询、输入、审批与实时订阅入口。
type Runtime interface {
	// Run 加载磁盘上已保存的对话并启动 Runtime 生命周期；ctx 取消时停止所有活动 Session 并等待退出。
	Run(ctx context.Context) error
	// CreateConversation 创建一个新对话并启动其根 Session。
	CreateConversation(ctx context.Context, title string) (ConversationSummary, error)
	// DeleteConversation 停止并删除指定对话及其持久化日志。
	DeleteConversation(ctx context.Context, id defs.ConversationID) error
	// ListConversations 按创建时间倒序返回全部对话摘要。
	ListConversations(ctx context.Context) ([]ConversationSummary, error)
	// GetSnapshot 返回指定对话根 Session 的完整历史与状态。
	GetSnapshot(ctx context.Context, id defs.ConversationID) (session.Snapshot, error)
	// SubmitInput 向指定对话提交用户输入（支持 normal / steer / interrupt）。
	SubmitInput(ctx context.Context, id defs.ConversationID, text string, mode session.InputMode) error
	// Interrupt 中断指定对话当前正在运行的 Turn。
	Interrupt(ctx context.Context, id defs.ConversationID) error
	// ResolveApproval 响应指定对话的一条高危工具审批请求。
	ResolveApproval(ctx context.Context, id defs.ConversationID, approvalID string, approved bool) error
	// Subscribe 订阅指定对话的实时事件流。
	Subscribe(ctx context.Context, id defs.ConversationID) (*session.Subscription, error)
}

// RuntimeOpt 是创建 Runtime 所需的只读配置。
type RuntimeOpt struct {
	SystemPrompt string
	Model        agent.ModelClient
	Workspace    workspace.Workspace
	LogStorage   storage.LogStorage
}

// NewRuntimeOpt 构造 Runtime 配置。
func NewRuntimeOpt(model agent.ModelClient, ws workspace.Workspace, logStorage storage.LogStorage) RuntimeOpt {
	return RuntimeOpt{
		Model:      model,
		Workspace:  ws,
		LogStorage: logStorage,
	}
}

type persistedConversationMeta struct {
	ID            defs.ConversationID `json:"id"`
	RootSessionID defs.SessionID      `json:"root_session_id"`
	Title         string              `json:"title"`
	CreatedAt     int64               `json:"created_at"`
}

type runtimeConversation struct {
	id            defs.ConversationID
	rootSessionID defs.SessionID
	title         string
	createdAt     int64
	session       session.Session
	cancel        context.CancelFunc
}

type runtimeImpl struct {
	opt RuntimeOpt

	mu            sync.RWMutex
	runCtx        context.Context
	conversations map[defs.ConversationID]*runtimeConversation
	tasks         sync.WaitGroup
	started       chan struct{}
}

// NewRuntime 创建并校验 Runtime 实例。
func NewRuntime(opt RuntimeOpt) (Runtime, error) {
	if opt.Model == nil {
		return nil, errors.New("model client is required")
	}
	if opt.Workspace == nil {
		return nil, errors.New("workspace is required")
	}
	if opt.LogStorage == nil {
		return nil, errors.New("log storage is required")
	}
	return &runtimeImpl{
		opt:           opt,
		conversations: make(map[defs.ConversationID]*runtimeConversation),
		started:       make(chan struct{}),
	}, nil
}

func (r *runtimeImpl) Run(ctx context.Context) error {
	r.mu.Lock()
	r.runCtx = ctx
	r.mu.Unlock()

	if err := r.restoreConversations(ctx); err != nil {
		return err
	}

	close(r.started)
	<-ctx.Done()
	r.tasks.Wait()
	return ctx.Err()
}

func (r *runtimeImpl) CreateConversation(ctx context.Context, title string) (ConversationSummary, error) {
	select {
	case <-r.started:
	case <-ctx.Done():
		return ConversationSummary{}, ctx.Err()
	}

	meta := persistedConversationMeta{
		ID:            defs.ConversationID(defs.NewID("conv")),
		RootSessionID: defs.SessionID(defs.NewID("sess")),
		Title:         title,
		CreatedAt:     time.Now().UnixMilli(),
	}
	if meta.Title == "" {
		meta.Title = "New Conversation"
	}

	if err := r.persistMeta(ctx, meta); err != nil {
		return ConversationSummary{}, err
	}
	rec, err := r.openConversation(meta)
	if err != nil {
		return ConversationSummary{}, err
	}

	return ConversationSummary{
		ID:            rec.id,
		RootSessionID: rec.rootSessionID,
		Title:         rec.title,
		CreatedAt:     rec.createdAt,
		Status:        session.StatusIdle,
	}, nil
}

func (r *runtimeImpl) DeleteConversation(ctx context.Context, id defs.ConversationID) error {
	r.mu.Lock()
	rec, ok := r.conversations[id]
	if ok {
		delete(r.conversations, id)
	}
	r.mu.Unlock()

	if !ok {
		return errors.New("conversation not found")
	}
	if rec.cancel != nil {
		rec.cancel()
	}
	return r.opt.LogStorage.DeletePath(ctx, storage.StreamPath(id))
}

func (r *runtimeImpl) ListConversations(ctx context.Context) ([]ConversationSummary, error) {
	if err := r.waitStarted(ctx); err != nil {
		return nil, err
	}
	r.mu.RLock()
	records := make([]*runtimeConversation, 0, len(r.conversations))
	for _, rec := range r.conversations {
		records = append(records, rec)
	}
	r.mu.RUnlock()

	summaries := make([]ConversationSummary, 0, len(records))
	for _, rec := range records {
		status := session.StatusIdle
		if snap, err := rec.session.GetSnapshot(ctx); err == nil {
			status = snap.Status
		}
		summaries = append(summaries, ConversationSummary{
			ID:            rec.id,
			RootSessionID: rec.rootSessionID,
			Title:         rec.title,
			CreatedAt:     rec.createdAt,
			Status:        status,
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].CreatedAt > summaries[j].CreatedAt
	})
	return summaries, nil
}

func (r *runtimeImpl) GetSnapshot(ctx context.Context, id defs.ConversationID) (session.Snapshot, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return session.Snapshot{}, err
	}
	return rec.session.GetSnapshot(ctx)
}

func (r *runtimeImpl) SubmitInput(ctx context.Context, id defs.ConversationID, text string, mode session.InputMode) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}

	var updatedMeta *persistedConversationMeta
	r.mu.Lock()
	if rec.title == "New Conversation" && len(text) > 0 {
		runes := []rune(text)
		if len(runes) > 36 {
			rec.title = string(runes[:36]) + "…"
		} else {
			rec.title = text
		}
		updatedMeta = &persistedConversationMeta{
			ID:            rec.id,
			RootSessionID: rec.rootSessionID,
			Title:         rec.title,
			CreatedAt:     rec.createdAt,
		}
	}
	r.mu.Unlock()

	if updatedMeta != nil {
		_ = r.persistMeta(ctx, *updatedMeta)
	}
	return rec.session.Submit(ctx, text, mode)
}

func (r *runtimeImpl) Interrupt(ctx context.Context, id defs.ConversationID) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.Interrupt(ctx)
}

func (r *runtimeImpl) ResolveApproval(ctx context.Context, id defs.ConversationID, approvalID string, approved bool) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.ResolveApproval(ctx, approvalID, approved)
}

func (r *runtimeImpl) Subscribe(ctx context.Context, id defs.ConversationID) (*session.Subscription, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return nil, err
	}
	return rec.session.Subscribe(ctx)
}

func (r *runtimeImpl) restoreConversations(ctx context.Context) error {
	paths, err := r.opt.LogStorage.ListPaths(ctx)
	if err != nil {
		return err
	}
	for _, p := range paths {
		page, err := r.opt.LogStorage.List(ctx, storage.ListLogEntriesRequest{
			Path:     p,
			StreamID: metadataStreamID,
		})
		if err != nil || len(page.Items) == 0 {
			continue
		}
		var meta persistedConversationMeta
		if err := json.Unmarshal(page.Items[len(page.Items)-1].Payload, &meta); err != nil {
			continue
		}
		if meta.ID == "" || meta.RootSessionID == "" {
			continue
		}
		_, _ = r.openConversation(meta)
	}
	return nil
}

func (r *runtimeImpl) openConversation(meta persistedConversationMeta) (*runtimeConversation, error) {
	opt := session.NewSessionOpt(meta.ID, meta.RootSessionID, r.opt.Model, r.opt.Workspace, r.opt.LogStorage)
	opt.SystemPrompt = r.opt.SystemPrompt
	sess, err := session.NewSession(opt)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	runCtx := r.runCtx
	if runCtx == nil || runCtx.Err() != nil {
		r.mu.Unlock()
		return nil, errors.New("runtime is stopping")
	}
	sessCtx, cancel := context.WithCancel(runCtx)
	record := &runtimeConversation{
		id:            meta.ID,
		rootSessionID: meta.RootSessionID,
		title:         meta.Title,
		createdAt:     meta.CreatedAt,
		session:       sess,
		cancel:        cancel,
	}
	r.conversations[meta.ID] = record
	r.tasks.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.tasks.Done()
		defer cancel()
		_ = sess.Run(sessCtx)
	}()
	return record, nil
}

func (r *runtimeImpl) persistMeta(ctx context.Context, meta persistedConversationMeta) error {
	payload, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	_, err = r.opt.LogStorage.Append(ctx, storage.StreamPath(meta.ID), metadataStreamID, payload)
	return err
}

func (r *runtimeImpl) waitStarted(ctx context.Context) error {
	select {
	case <-r.started:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *runtimeImpl) getConversation(ctx context.Context, id defs.ConversationID) (*runtimeConversation, error) {
	if err := r.waitStarted(ctx); err != nil {
		return nil, err
	}
	r.mu.RLock()
	rec, ok := r.conversations[id]
	r.mu.RUnlock()
	if !ok {
		return nil, errors.New("conversation not found")
	}
	return rec, nil
}
