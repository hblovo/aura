// Package runtime 管理常驻服务内的全部对话与 Session 生命周期。
package runtime

import (
	"context"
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

// ConversationSummary 是对话列表展示的轻量元信息。
type ConversationSummary struct {
	ID            defs.ConversationID `json:"id"`
	RootSessionID defs.SessionID      `json:"root_session_id"`
	Title         string              `json:"title"`
	CreatedAt     int64               `json:"created_at"`
	Status        session.Status      `json:"status"`
}

// Runtime 持有所有活动对话，对外提供统一的创建、查询、输入与实时订阅入口。
type Runtime interface {
	// Run 启动 Runtime 生命周期；ctx 取消时停止所有活动 Session 并等待退出。
	Run(ctx context.Context) error
	// CreateConversation 创建一个新对话并启动其根 Session。
	CreateConversation(ctx context.Context, title string) (ConversationSummary, error)
	// ListConversations 按创建时间倒序返回全部对话摘要。
	ListConversations(ctx context.Context) ([]ConversationSummary, error)
	// GetSnapshot 返回指定对话根 Session 的完整历史与状态。
	GetSnapshot(ctx context.Context, id defs.ConversationID) (session.Snapshot, error)
	// SubmitInput 向指定对话提交用户输入（支持 normal / steer / interrupt）。
	SubmitInput(ctx context.Context, id defs.ConversationID, text string, mode session.InputMode) error
	// Interrupt 中断指定对话当前正在运行的 Turn。
	Interrupt(ctx context.Context, id defs.ConversationID) error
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

type runtimeConversation struct {
	id            defs.ConversationID
	rootSessionID defs.SessionID
	title         string
	createdAt     int64
	session       session.Session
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
	close(r.started)
	r.mu.Unlock()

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

	convID := defs.ConversationID(defs.NewID("conv"))
	sessID := defs.SessionID(defs.NewID("sess"))
	if title == "" {
		title = "New Conversation"
	}

	opt := session.NewSessionOpt(convID, sessID, r.opt.Model, r.opt.Workspace, r.opt.LogStorage)
	opt.SystemPrompt = r.opt.SystemPrompt
	sess, err := session.NewSession(opt)
	if err != nil {
		return ConversationSummary{}, err
	}

	r.mu.Lock()
	runCtx := r.runCtx
	if runCtx.Err() != nil {
		r.mu.Unlock()
		return ConversationSummary{}, errors.New("runtime is stopping")
	}
	record := &runtimeConversation{
		id:            convID,
		rootSessionID: sessID,
		title:         title,
		createdAt:     time.Now().UnixMilli(),
		session:       sess,
	}
	r.conversations[convID] = record
	r.tasks.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.tasks.Done()
		_ = sess.Run(runCtx)
	}()

	return ConversationSummary{
		ID:            record.id,
		RootSessionID: record.rootSessionID,
		Title:         record.title,
		CreatedAt:     record.createdAt,
		Status:        session.StatusIdle,
	}, nil
}

func (r *runtimeImpl) ListConversations(ctx context.Context) ([]ConversationSummary, error) {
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
	rec, err := r.getConversation(id)
	if err != nil {
		return session.Snapshot{}, err
	}
	return rec.session.GetSnapshot(ctx)
}

func (r *runtimeImpl) SubmitInput(ctx context.Context, id defs.ConversationID, text string, mode session.InputMode) error {
	rec, err := r.getConversation(id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if rec.title == "New Conversation" && len(text) > 0 {
		runes := []rune(text)
		if len(runes) > 36 {
			rec.title = string(runes[:36]) + "…"
		} else {
			rec.title = text
		}
	}
	r.mu.Unlock()
	return rec.session.Submit(ctx, text, mode)
}

func (r *runtimeImpl) Interrupt(ctx context.Context, id defs.ConversationID) error {
	rec, err := r.getConversation(id)
	if err != nil {
		return err
	}
	return rec.session.Interrupt(ctx)
}

func (r *runtimeImpl) Subscribe(ctx context.Context, id defs.ConversationID) (*session.Subscription, error) {
	rec, err := r.getConversation(id)
	if err != nil {
		return nil, err
	}
	return rec.session.Subscribe(ctx)
}

func (r *runtimeImpl) getConversation(id defs.ConversationID) (*runtimeConversation, error) {
	r.mu.RLock()
	rec, ok := r.conversations[id]
	r.mu.RUnlock()
	if !ok {
		return nil, errors.New("conversation not found")
	}
	return rec, nil
}
