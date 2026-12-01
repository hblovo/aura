// Package runtime 管理常驻服务内的全部对话、元信息持久化恢复与 Session 生命周期。
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

const metadataStreamID storage.StreamID = "metadata"

// ConversationSummary 是对话列表展示与持久化的不可变元信息摘要。
type ConversationSummary struct {
	ID             defs.ConversationID `json:"id"`
	RootSessionID  defs.SessionID      `json:"root_session_id"`
	Title          string              `json:"title"`
	HarnessID      harness.ID          `json:"harness_id"`
	NativeThreadID string              `json:"native_thread_id,omitempty"`
	CreatedAt      int64               `json:"created_at"`
	Status         session.Status      `json:"status"`
}

// Runtime 持有所有活动对话，对外提供统一的创建、恢复、查询、输入、审批与实时订阅入口。
type Runtime interface {
	// Run 加载磁盘上已保存的对话并启动 Runtime 生命周期；ctx 取消时停止所有活动 Session 并等待退出。
	Run(ctx context.Context) error
	// CreateConversation 使用默认内置引擎创建一个新对话并启动其根 Session。
	CreateConversation(ctx context.Context, title string) (ConversationSummary, error)
	// CreateConversationWithHarness 使用指定执行引擎（builtin / codex 等）创建新对话。
	CreateConversationWithHarness(ctx context.Context, title string, harnessID harness.ID) (ConversationSummary, error)
	// DeleteConversation 按“拒绝新写入 -> 等待 Session 退出 -> 删除存储 -> 移出内存”的顺序删除对话。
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
	SystemPrompt     string
	Model            agent.ModelClient
	Workspace        workspace.Workspace
	LogStorage       storage.LogStorage
	HarnessFactories map[harness.ID]harness.Factory
}

// NewRuntimeOpt 构造 Runtime 配置（默认注册 Codex app-server 外部引擎工厂）。
func NewRuntimeOpt(model agent.ModelClient, ws workspace.Workspace, logStorage storage.LogStorage) RuntimeOpt {
	return RuntimeOpt{
		Model:      model,
		Workspace:  ws,
		LogStorage: logStorage,
		HarnessFactories: map[harness.ID]harness.Factory{
			harness.IDCodex: func(workspaceDir, resumeThreadID string) (harness.ExternalSession, error) {
				return harness.NewCodexSession(harness.NewCodexSessionOpt(workspaceDir, resumeThreadID))
			},
		},
	}
}

type persistedConversationMeta struct {
	ID             defs.ConversationID `json:"id"`
	RootSessionID  defs.SessionID      `json:"root_session_id"`
	Title          string              `json:"title"`
	HarnessID      harness.ID          `json:"harness_id,omitempty"`
	NativeThreadID string              `json:"native_thread_id,omitempty"`
	CreatedAt      int64               `json:"created_at"`
}

type runtimeConversation struct {
	id             defs.ConversationID
	rootSessionID  defs.SessionID
	title          string
	harnessID      harness.ID
	nativeThreadID string
	createdAt      int64
	deleting       bool
	session        session.Session
	cancel         context.CancelFunc
	done           chan struct{}
}

type runtimeImpl struct {
	opt RuntimeOpt

	mu            sync.RWMutex
	runCtx        context.Context
	startErr      error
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
	lifecycleCtx, cancelLifecycle := context.WithCancel(ctx)
	defer cancelLifecycle()

	r.mu.Lock()
	r.runCtx = lifecycleCtx
	r.mu.Unlock()

	if err := r.restoreConversations(lifecycleCtx); err != nil {
		// 恢复中途失败时取消内部生命周期，确保已先行启动的 Session 退出并被 Wait 回收。
		cancelLifecycle()
		r.startErr = err
		close(r.started)
		r.tasks.Wait()
		return err
	}

	close(r.started)
	<-ctx.Done()
	r.tasks.Wait()
	return ctx.Err()
}

func (r *runtimeImpl) CreateConversation(ctx context.Context, title string) (ConversationSummary, error) {
	return r.CreateConversationWithHarness(ctx, title, harness.IDBuiltin)
}

func (r *runtimeImpl) CreateConversationWithHarness(ctx context.Context, title string, harnessID harness.ID) (ConversationSummary, error) {
	if err := r.waitStarted(ctx); err != nil {
		return ConversationSummary{}, err
	}
	if harnessID == "" {
		harnessID = harness.IDBuiltin
	}
	if harnessID != harness.IDBuiltin {
		if _, ok := r.opt.HarnessFactories[harnessID]; !ok {
			return ConversationSummary{}, fmt.Errorf("unsupported harness %q", harnessID)
		}
	}

	meta := persistedConversationMeta{
		ID:            defs.ConversationID(defs.NewID("conv")),
		RootSessionID: defs.SessionID(defs.NewID("sess")),
		Title:         title,
		HarnessID:     harnessID,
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
		ID:             rec.id,
		RootSessionID:  rec.rootSessionID,
		Title:          meta.Title,
		HarnessID:      rec.harnessID,
		NativeThreadID: rec.nativeThreadID,
		CreatedAt:      rec.createdAt,
		Status:         session.StatusIdle,
	}, nil
}

func (r *runtimeImpl) DeleteConversation(ctx context.Context, id defs.ConversationID) error {
	if err := r.waitStarted(ctx); err != nil {
		return err
	}

	r.mu.Lock()
	rec, ok := r.conversations[id]
	if !ok || rec.deleting {
		r.mu.Unlock()
		return errors.New("conversation not found")
	}
	rec.deleting = true
	cancel := rec.cancel
	done := rec.done
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if err := r.opt.LogStorage.DeletePath(ctx, storage.StreamPath(id)); err != nil {
		return err
	}

	r.mu.Lock()
	delete(r.conversations, id)
	r.mu.Unlock()
	return nil
}

func (r *runtimeImpl) ListConversations(ctx context.Context) ([]ConversationSummary, error) {
	if err := r.waitStarted(ctx); err != nil {
		return nil, err
	}

	type listItem struct {
		summary ConversationSummary
		sess    session.Session
	}

	// 在读锁内完整复制不可变摘要字段，避免与并发更新标题产生数据竞争。
	r.mu.RLock()
	items := make([]listItem, 0, len(r.conversations))
	for _, rec := range r.conversations {
		if rec.deleting {
			continue
		}
		items = append(items, listItem{
			summary: ConversationSummary{
				ID:             rec.id,
				RootSessionID:  rec.rootSessionID,
				Title:          rec.title,
				HarnessID:      rec.harnessID,
				NativeThreadID: rec.nativeThreadID,
				CreatedAt:      rec.createdAt,
				Status:         session.StatusIdle,
			},
			sess: rec.session,
		})
	}
	r.mu.RUnlock()

	summaries := make([]ConversationSummary, 0, len(items))
	for _, item := range items {
		if status, err := item.sess.GetStatus(ctx); err == nil {
			item.summary.Status = status
		}
		summaries = append(summaries, item.summary)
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
	if rec.deleting {
		r.mu.Unlock()
		return errors.New("conversation is being deleted")
	}
	if rec.title == "New Conversation" && len(text) > 0 {
		newTitle := text
		if runes := []rune(text); len(runes) > 36 {
			newTitle = string(runes[:36]) + "…"
		}
		updatedMeta = &persistedConversationMeta{
			ID:             rec.id,
			RootSessionID:  rec.rootSessionID,
			Title:          newTitle,
			HarnessID:      rec.harnessID,
			NativeThreadID: rec.nativeThreadID,
			CreatedAt:      rec.createdAt,
		}
	}
	r.mu.Unlock()

	if updatedMeta != nil {
		if err := r.persistMeta(ctx, *updatedMeta); err != nil {
			return fmt.Errorf("persist conversation title: %w", err)
		}
		r.mu.Lock()
		if rec.title == "New Conversation" {
			rec.title = updatedMeta.Title
		}
		r.mu.Unlock()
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
		return fmt.Errorf("list conversation paths: %w", err)
	}
	for _, p := range paths {
		page, err := r.opt.LogStorage.List(ctx, storage.ListLogEntriesRequest{
			Path:     p,
			StreamID: metadataStreamID,
		})
		if err != nil {
			return fmt.Errorf("read metadata for %s: %w", p, err)
		}
		if len(page.Items) == 0 {
			continue
		}
		var meta persistedConversationMeta
		if err := json.Unmarshal(page.Items[len(page.Items)-1].Payload, &meta); err != nil {
			return fmt.Errorf("corrupt metadata for %s: %w", p, err)
		}
		if meta.ID == "" || meta.RootSessionID == "" {
			return fmt.Errorf("incomplete metadata for %s", p)
		}
		if _, err := r.openConversation(meta); err != nil {
			return fmt.Errorf("restore conversation %s: %w", meta.ID, err)
		}
	}
	return nil
}

func (r *runtimeImpl) openConversation(meta persistedConversationMeta) (*runtimeConversation, error) {
	harnessID := meta.HarnessID
	if harnessID == "" {
		harnessID = harness.IDBuiltin
	}

	opt := session.NewSessionOpt(meta.ID, meta.RootSessionID, r.opt.Model, r.opt.Workspace, r.opt.LogStorage)
	opt.SystemPrompt = r.opt.SystemPrompt
	if harnessID != harness.IDBuiltin {
		factory, ok := r.opt.HarnessFactories[harnessID]
		if !ok {
			return nil, fmt.Errorf("unsupported harness %q", harnessID)
		}
		ext, err := factory(r.opt.Workspace.GetRootDirectory(), meta.NativeThreadID)
		if err != nil {
			return nil, err
		}
		opt.External = ext
		convID := meta.ID
		opt.OnNativeThreadBound = func(threadID string) {
			r.saveNativeThreadID(convID, threadID)
		}
	}

	sess, err := session.NewSession(opt)
	if err != nil {
		if opt.External != nil {
			_ = opt.External.Close()
		}
		return nil, err
	}

	r.mu.Lock()
	runCtx := r.runCtx
	if runCtx == nil || runCtx.Err() != nil {
		r.mu.Unlock()
		if opt.External != nil {
			_ = opt.External.Close()
		}
		return nil, errors.New("runtime is stopping")
	}
	sessCtx, cancel := context.WithCancel(runCtx)
	done := make(chan struct{})
	record := &runtimeConversation{
		id:             meta.ID,
		rootSessionID:  meta.RootSessionID,
		title:          meta.Title,
		harnessID:      harnessID,
		nativeThreadID: meta.NativeThreadID,
		createdAt:      meta.CreatedAt,
		session:        sess,
		cancel:         cancel,
		done:           done,
	}
	r.conversations[meta.ID] = record
	r.tasks.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.tasks.Done()
		defer close(done)
		defer cancel()
		_ = sess.Run(sessCtx)
	}()
	return record, nil
}

func (r *runtimeImpl) saveNativeThreadID(id defs.ConversationID, threadID string) {
	r.mu.Lock()
	rec, ok := r.conversations[id]
	if !ok || rec.deleting || rec.nativeThreadID == threadID {
		r.mu.Unlock()
		return
	}
	rec.nativeThreadID = threadID
	meta := persistedConversationMeta{
		ID:             rec.id,
		RootSessionID:  rec.rootSessionID,
		Title:          rec.title,
		HarnessID:      rec.harnessID,
		NativeThreadID: rec.nativeThreadID,
		CreatedAt:      rec.createdAt,
	}
	runCtx := r.runCtx
	r.mu.Unlock()

	if runCtx != nil {
		_ = r.persistMeta(runCtx, meta)
	}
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
		return r.startErr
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
	if ok && rec.deleting {
		ok = false
	}
	r.mu.RUnlock()
	if !ok {
		return nil, errors.New("conversation not found")
	}
	return rec, nil
}
