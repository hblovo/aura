// Package runtime 管理常驻服务内的全部对话、元信息持久化恢复与 Session 生命周期。
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/attachment"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/modelhub"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

const metadataStreamID storage.StreamID = "metadata"

// ErrConversationNotFound 表示目标会话不存在。
var ErrConversationNotFound = errors.New("conversation not found")

// ConversationSummary 是对话列表展示与持久化的不可变元信息摘要。
type ConversationSummary struct {
	EffortChoices []defs.EffortChoice `json:"effort_choices,omitempty"`
	ConversationMeta
	Status session.Status `json:"status"`
}

// SubmitInputRequest 描述一次向对话提交的消息与原始上传附件。
type SubmitInputRequest struct {
	ExpectedTurnID      *defs.TurnID
	ExpectedHarnessID   harness.ID
	ExpectedModelTarget *modelhub.RouteTarget
	ClientRequestID     string
	Text                string
	Mode                session.InputMode
	Effort              defs.ReasoningEffort
	Files               []attachment.Upload
}

// Runtime 持有所有活动对话，对外提供统一的创建、恢复、查询、输入、审批与实时订阅入口。
type Runtime interface {
	// RewindConversation 从所选轮次提问之前创建会话。
	RewindConversation(context.Context, defs.ConversationID, defs.TurnID) (ConversationSummary, error)
	// CompactContext 在指定会话中启动压缩。
	CompactContext(context.Context, defs.ConversationID) error
	// Run 加载磁盘上已保存的对话并启动 Runtime 生命周期；ctx 取消时停止所有活动 Session 并等待退出。
	Run(ctx context.Context) error
	// CreateConversation 使用默认内置引擎创建一个新对话并启动其根 Session。
	CreateConversation(ctx context.Context, title string) (ConversationSummary, error)
	// CreateConversationWithHarness 使用指定执行引擎（builtin / codex 等）创建新对话。
	CreateConversationWithHarness(ctx context.Context, title string, harnessID harness.ID, target *modelhub.RouteTarget) (ConversationSummary, error)
	// SetConversationExecution 更新当前对话的执行引擎和模型。
	SetConversationExecution(ctx context.Context, id defs.ConversationID, engine harness.ID, target *modelhub.RouteTarget) error
	// UpdateConversation 修改名称或置顶状态。
	UpdateConversation(ctx context.Context, id defs.ConversationID, title *string, pinned *bool) error
	// ForkConversation 复制截至指定终态轮次的记录并创建独立会话。
	ForkConversation(ctx context.Context, id defs.ConversationID, through defs.TurnID) (ConversationSummary, error)
	// DeleteConversation 按“拒绝新写入 -> 等待 Session 退出 -> 删除存储 -> 移出内存”的顺序删除对话。
	DeleteConversation(ctx context.Context, id defs.ConversationID) error
	// ListConversations 按创建时间倒序返回全部对话摘要。
	ListConversations(ctx context.Context) ([]ConversationSummary, error)
	// GetConversation 返回单个对话的元信息与实时运行状态摘要。
	GetConversation(ctx context.Context, id defs.ConversationID) (ConversationSummary, error)
	// DiscoverMCPServer 在指定空闲原生会话中执行单个 MCP 服务的只读发现并同步状态。
	DiscoverMCPServer(ctx context.Context, id defs.ConversationID, server extension.MCPServer) (agent.MCPServerStatus, error)
	// GetAttachment 读取指定对话已发布的附件快照。
	GetAttachment(context.Context, defs.ConversationID, string) (defs.Attachment, []byte, error)
	// GetSnapshot 返回指定对话根 Session 的完整历史与状态。
	GetSnapshot(ctx context.Context, id defs.ConversationID) (session.Snapshot, error)
	// GetHistoryPage 按完整轮次分页读取早于 beforeTurnID 的历史轮次与记录。
	GetHistoryPage(ctx context.Context, id defs.ConversationID, beforeTurnID defs.TurnID, limit int) (session.HistoryPage, error)
	// IsMessageAccepted 指定会话曾受理该请求吗？受理不代表已执行或仍在队列中。
	IsMessageAccepted(ctx context.Context, id defs.ConversationID, clientRequestID string) (bool, error)
	// SubmitInput 向指定对话提交用户输入（支持幂等标识、normal / steer / interrupt、推理强度与附件）。
	SubmitInput(ctx context.Context, id defs.ConversationID, req SubmitInputRequest) (session.SubmitResult, error)
	// ResumePendingInputs 在重启恢复或暂停后显式启动指定会话的队首待处理消息。
	ResumePendingInputs(ctx context.Context, id defs.ConversationID) error
	// UpdatePendingInput 按版本条件原位编辑指定会话的待处理消息正文。
	UpdatePendingInput(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64, text string) error
	// DeletePendingInput 按版本条件撤回指定会话的待处理消息，并清理其独占附件快照。
	DeletePendingInput(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64) error
	// MovePendingInputToFront 按版本条件将普通队列消息移至队首。
	MovePendingInputToFront(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64) error
	// SteerPendingInput 按版本条件将普通队列纯文本消息转入指定运行轮。
	SteerPendingInput(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64, targetTurnID defs.TurnID) error
	// Interrupt 中断指定对话当前正在运行的 Turn。
	Interrupt(ctx context.Context, id defs.ConversationID, expectedTurnID defs.TurnID) error
	// ResolveApproval 响应指定对话的一条高危工具审批请求。
	ResolveApproval(ctx context.Context, id defs.ConversationID, approvalID string, approved bool) error
	// Subscribe 订阅指定对话的实时事件流；turnLimit > 0 时首帧快照只包含最近 turnLimit 个完整轮次。
	Subscribe(ctx context.Context, id defs.ConversationID, turnLimit int) (*session.Subscription, error)
}

// RuntimeOpt 是创建 Runtime 所需的只读配置。
type RuntimeOpt struct {
	ContextBudgetTokens int
	ModelHub            modelhub.ModelHub
	SystemPrompt        string
	Model               agent.ModelClient
	Workspace           workspace.Workspace
	LogStorage          storage.LogStorage
	HarnessFactories    map[harness.ID]harness.Factory
}

// NewRuntimeOpt 构造 Runtime 配置（默认注册 Codex 和 Claude ACP 引擎）。
func NewRuntimeOpt(model agent.ModelClient, ws workspace.Workspace, logStorage storage.LogStorage) RuntimeOpt {
	return RuntimeOpt{
		Model:      model,
		Workspace:  ws,
		LogStorage: logStorage,
		HarnessFactories: map[harness.ID]harness.Factory{
			harness.IDClaudeCode: func(workspaceDir, resumeID string) (harness.ExternalSession, error) {
				return harness.NewACPSession(harness.NewClaudeACPSessionOpt(workspaceDir, resumeID))
			},
			harness.IDCodex: func(workspaceDir, resumeThreadID string) (harness.ExternalSession, error) {
				return harness.NewCodexSession(harness.NewCodexSessionOpt(workspaceDir, resumeThreadID))
			},
		},
	}
}

// ConversationMeta 保存会话身份、引擎绑定以及侧栏展示信息。
type ConversationMeta struct {
	Pinned           bool                  `json:"pinned,omitempty"`
	BranchedFrom     defs.ConversationID   `json:"branched_from,omitempty"`
	BranchBeforeTurn bool                  `json:"branch_before_turn,omitempty"`
	BranchTurn       defs.TurnID           `json:"branch_turn,omitempty"`
	ID               defs.ConversationID   `json:"id"`
	RootSessionID    defs.SessionID        `json:"root_session_id"`
	Title            string                `json:"title"`
	HarnessID        harness.ID            `json:"harness_id,omitempty"`
	ModelTarget      *modelhub.RouteTarget `json:"model_target,omitempty"`
	NativeThreadID   string                `json:"native_thread_id,omitempty"`
	// 暂存非活动引擎的线程，切回时取走。分支不继承任何线程。
	DormantThreads map[harness.ID]string `json:"dormant_threads,omitempty"`
	CreatedAt      int64                 `json:"created_at"`
}

type runtimeConversation struct {
	metaMu   sync.Mutex
	meta     ConversationMeta
	deleting bool
	session  session.Session
	cancel   context.CancelFunc
	done     chan struct{}
	runErr   error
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
	r.mu.Lock()
	if r.runCtx != nil {
		r.mu.Unlock()
		cancelLifecycle()
		return errors.New("runtime already started")
	}
	r.runCtx = lifecycleCtx
	r.mu.Unlock()
	defer func() {
		// 与 openConversation 注册任务共用临界区，停止接收新会话后再等待退出。
		r.mu.Lock()
		cancelLifecycle()
		r.mu.Unlock()
		r.tasks.Wait()
	}()
	r.startErr = r.restoreConversations(lifecycleCtx)
	close(r.started)
	if r.startErr != nil {
		return r.startErr
	}
	<-ctx.Done()
	return ctx.Err()
}

func (r *runtimeImpl) CreateConversation(ctx context.Context, title string) (ConversationSummary, error) {
	return r.CreateConversationWithHarness(ctx, title, harness.IDBuiltin, nil)
}

func (r *runtimeImpl) CreateConversationWithHarness(ctx context.Context, title string, harnessID harness.ID, target *modelhub.RouteTarget) (ConversationSummary, error) {
	if err := r.waitStarted(ctx); err != nil {
		return ConversationSummary{}, err
	}
	if harnessID == "" {
		harnessID = harness.IDBuiltin
	}
	if err := r.validateExecution(harnessID, target); err != nil {
		return ConversationSummary{}, err
	}
	if target != nil {
		pinned := *target
		target = &pinned
	}
	meta := ConversationMeta{
		ModelTarget:   target,
		ID:            defs.ConversationID(defs.NewID("conv")),
		RootSessionID: defs.SessionID(defs.NewID("sess")),
		Title:         title,
		HarnessID:     harnessID,
		CreatedAt:     time.Now().UnixMilli(),
	}
	if meta.Title == "" {
		meta.Title = "New Conversation"
	}

	summary, err := r.startConversation(ctx, meta)
	if err != nil {
		cleanupErr := r.opt.LogStorage.DeletePath(context.WithoutCancel(ctx), storage.StreamPath(meta.ID))
		return ConversationSummary{}, errors.Join(err, cleanupErr)
	}
	return summary, nil
}

func (r *runtimeImpl) validateExecution(harnessID harness.ID, target *modelhub.RouteTarget) error {
	if harnessID != harness.IDBuiltin {
		if _, ok := r.opt.HarnessFactories[harnessID]; !ok {
			return fmt.Errorf("unsupported harness %q", harnessID)
		}
	}

	if target != nil {
		if r.opt.ModelHub == nil {
			return errors.New("模型来源未配置")
		}
		p, err := r.opt.ModelHub.GetProviderForModel(*target)
		if err != nil {
			return err
		}
		switch harnessID {
		case harness.IDBuiltin:
			return nil
		case harness.IDCodex:
			if p.Protocol == modelhub.ProtocolOpenAI {
				return nil
			}
		case harness.IDClaudeCode:
			if endpoint, _ := p.GetClaudeEndpoint(); endpoint != "" {
				return nil
			}
		}
		return errors.New("此引擎不支持该模型来源")
	}
	return nil
}

// SetConversationExecution 与提交消息共用会话锁；空闲检查、持久化和配置交接之间不会插入新一轮。
func (r *runtimeImpl) SetConversationExecution(ctx context.Context, id defs.ConversationID, engine harness.ID, target *modelhub.RouteTarget) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	if err := r.validateExecution(engine, target); err != nil {
		return err
	}
	rec.metaMu.Lock()
	defer rec.metaMu.Unlock()
	if rec.deleting {
		return errors.New("conversation is being deleted")
	}
	next := rec.meta
	if next.HarnessID == engine && (next.ModelTarget == target || next.ModelTarget != nil && target != nil && *next.ModelTarget == *target) {
		return nil
	}
	state, err := rec.session.GetStatus(ctx)
	if err != nil {
		return err
	}
	if state.Status != session.StatusIdle {
		return errors.New("请等待当前任务结束后切换配置")
	}
	if engine != next.HarnessID {
		next.DormantThreads = maps.Clone(next.DormantThreads)
		if next.NativeThreadID != "" {
			if next.DormantThreads == nil {
				next.DormantThreads = make(map[harness.ID]string)
			}
			next.DormantThreads[next.HarnessID] = next.NativeThreadID
		}
		next.NativeThreadID = next.DormantThreads[engine]
		delete(next.DormantThreads, engine)
	}
	next.HarnessID, next.ModelTarget = engine, nil
	if target != nil {
		pinned := *target
		next.ModelTarget = &pinned
	}
	external, err := r.newExternalSession(next)
	if err != nil {
		return err
	}
	if err = r.saveConversationMeta(ctx, rec, next); err == nil {
		err = rec.session.SetExecution(context.WithoutCancel(ctx), external, next.ModelTarget)
	}
	if err != nil && external != nil {
		_ = external.Close()
	}
	return err
}

func (r *runtimeImpl) startConversation(ctx context.Context, meta ConversationMeta) (ConversationSummary, error) {
	if err := r.persistMeta(ctx, meta); err != nil {
		return ConversationSummary{}, err
	}
	if _, err := r.openConversation(meta); err != nil {
		return ConversationSummary{}, err
	}
	return ConversationSummary{ConversationMeta: meta.copyForClient(), Status: session.StatusIdle}, nil
}

func (r *runtimeImpl) UpdateConversation(ctx context.Context, id defs.ConversationID, title *string, pinned *bool) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	rec.metaMu.Lock()
	defer rec.metaMu.Unlock()
	next := rec.meta
	if title != nil {
		next.Title = strings.TrimSpace(*title)
		if next.Title == "" || len([]rune(next.Title)) > 200 {
			return errors.New("请输入 1 到 200 个字符的会话名称")
		}
	}
	if pinned != nil {
		next.Pinned = *pinned
	}
	if next.Title == rec.meta.Title && next.Pinned == rec.meta.Pinned {
		return nil
	}
	return r.saveConversationMeta(ctx, rec, next)
}

func (r *runtimeImpl) DeleteConversation(ctx context.Context, id defs.ConversationID) error {
	if err := r.waitStarted(ctx); err != nil {
		return err
	}

	r.mu.RLock()
	rec := r.conversations[id]
	r.mu.RUnlock()
	if rec == nil {
		return ErrConversationNotFound
	}

	rec.metaMu.Lock()
	rec.deleting = true
	rec.cancel()
	rec.metaMu.Unlock()
	<-rec.done
	// 已接受的删除必须收尾，即使发起删除的浏览器已经离开。
	if err := attachment.DeleteConversationFiles(r.opt.Workspace.GetRootDirectory(), id); err != nil {
		return err
	}
	if err := r.opt.LogStorage.DeletePath(context.WithoutCancel(ctx), storage.StreamPath(id)); err != nil {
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

	r.mu.RLock()
	records := make([]*runtimeConversation, 0, len(r.conversations))
	for _, rec := range r.conversations {
		records = append(records, rec)
	}
	r.mu.RUnlock()
	summaries := make([]ConversationSummary, 0, len(records))
	for _, rec := range records {
		summary, err := rec.getSummary(ctx)
		if errors.Is(err, ErrConversationNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].Pinned != summaries[j].Pinned {
			return summaries[i].Pinned
		}
		if summaries[i].CreatedAt == summaries[j].CreatedAt {
			return summaries[i].ID > summaries[j].ID
		}
		return summaries[i].CreatedAt > summaries[j].CreatedAt
	})
	return summaries, nil
}

func (r *runtimeImpl) GetConversation(ctx context.Context, id defs.ConversationID) (ConversationSummary, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return ConversationSummary{}, err
	}
	return rec.getSummary(ctx)
}

func (meta ConversationMeta) copyForClient() ConversationMeta {
	meta.DormantThreads = nil
	if meta.ModelTarget != nil {
		target := *meta.ModelTarget
		meta.ModelTarget = &target
	}
	return meta
}

func (rec *runtimeConversation) getSummary(ctx context.Context) (ConversationSummary, error) {
	rec.metaMu.Lock()
	defer rec.metaMu.Unlock()
	if rec.deleting {
		return ConversationSummary{}, ErrConversationNotFound
	}
	state, err := rec.session.GetStatus(ctx)
	if err != nil {
		return ConversationSummary{}, err
	}
	return ConversationSummary{ConversationMeta: rec.meta.copyForClient(), Status: state.Status, EffortChoices: state.EffortChoices}, nil
}

func (r *runtimeImpl) DiscoverMCPServer(ctx context.Context, id defs.ConversationID, server extension.MCPServer) (agent.MCPServerStatus, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return agent.MCPServerStatus{}, err
	}
	return rec.session.DiscoverMCPServer(ctx, server)
}

func (r *runtimeImpl) CompactContext(ctx context.Context, id defs.ConversationID) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	// 和切换引擎使用相同的会话锁，防止在配置落盘和交接之间启动压缩。
	rec.metaMu.Lock()
	defer rec.metaMu.Unlock()
	if rec.deleting {
		return ErrConversationNotFound
	}
	return rec.session.CompactContext(ctx)
}

func (r *runtimeImpl) GetSnapshot(ctx context.Context, id defs.ConversationID) (session.Snapshot, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return session.Snapshot{}, err
	}
	return rec.session.GetSnapshot(ctx)
}

func (r *runtimeImpl) GetHistoryPage(ctx context.Context, id defs.ConversationID, beforeTurnID defs.TurnID, limit int) (session.HistoryPage, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return session.HistoryPage{}, err
	}
	return rec.session.GetHistoryPage(ctx, beforeTurnID, limit)
}

func (r *runtimeImpl) GetAttachment(ctx context.Context, id defs.ConversationID, fileID string) (defs.Attachment, []byte, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return defs.Attachment{}, nil, err
	}
	a, err := rec.session.GetAttachment(ctx, fileID)
	if err != nil {
		return defs.Attachment{}, nil, err
	}
	data, err := attachment.Read(r.opt.Workspace.GetRootDirectory(), id, a)
	return a, data, err
}

func (r *runtimeImpl) IsMessageAccepted(ctx context.Context, id defs.ConversationID, clientRequestID string) (bool, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return false, err
	}
	return rec.session.HasClientRequest(ctx, clientRequestID)
}

func (r *runtimeImpl) SubmitInput(ctx context.Context, id defs.ConversationID, req SubmitInputRequest) (session.SubmitResult, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return session.SubmitResult{}, err
	}

	rec.metaMu.Lock()
	defer rec.metaMu.Unlock()
	if rec.deleting {
		return session.SubmitResult{}, errors.New("conversation is being deleted")
	}
	reqID := strings.TrimSpace(req.ClientRequestID)
	// 重试已受理请求时直接去重，不重复落盘附件、不重复修改标题。
	if reqID != "" {
		seen, err := rec.session.HasClientRequest(ctx, reqID)
		if err != nil {
			return session.SubmitResult{}, err
		}
		if seen {
			return session.SubmitResult{Duplicate: true}, nil
		}
	}
	if req.ExpectedHarnessID != "" {
		selected, want := rec.meta.ModelTarget, req.ExpectedModelTarget
		if req.ExpectedHarnessID != rec.meta.HarnessID || (selected != want && (selected == nil || want == nil || *selected != *want)) {
			return session.SubmitResult{}, errors.New("执行配置已被其他客户端修改")
		}
	}
	attachments, err := attachment.Save(r.opt.Workspace.GetRootDirectory(), id, req.Files)
	if err != nil {
		return session.SubmitResult{}, err
	}
	text := req.Text
	title := text
	if len(attachments) > 0 && strings.TrimSpace(text) == "" {
		title = attachments[0].Name
		text = "请查看附件"
	}
	var result session.SubmitResult
	defer func() {
		if err != nil || result.Duplicate {
			attachment.Remove(r.opt.Workspace.GetRootDirectory(), id, attachments)
		}
	}()
	if rec.meta.Title == "New Conversation" && strings.TrimSpace(text) != "" {
		next := rec.meta
		runes := []rune(title)
		next.Title = title
		if len(runes) > 36 {
			next.Title = string(runes[:36]) + "…"
		}
		err = r.saveConversationMeta(ctx, rec, next)
	}
	if err != nil {
		return session.SubmitResult{}, err
	}
	if len(attachments) > 0 || reqID != "" {
		ctx = context.WithoutCancel(ctx)
	}
	result, err = rec.session.Submit(ctx, session.SubmitInput{
		ExpectedTurnID:  req.ExpectedTurnID,
		ClientRequestID: reqID,
		Text:            text,
		Mode:            req.Mode,
		Effort:          req.Effort,
		Files:           attachments,
	})
	return result, err
}

func (r *runtimeImpl) ResumePendingInputs(ctx context.Context, id defs.ConversationID) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	rec.metaMu.Lock()
	defer rec.metaMu.Unlock()
	if rec.deleting {
		return ErrConversationNotFound
	}
	return rec.session.ResumePendingInputs(ctx)
}

func (r *runtimeImpl) UpdatePendingInput(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64, text string) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.UpdatePendingInput(ctx, inputID, expectedRevision, text)
}

func (r *runtimeImpl) DeletePendingInput(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	files, err := rec.session.DeletePendingInput(ctx, inputID, expectedRevision)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		// 撤回已被 Session 接受，立即清理该条独占附件，不受客户端断线影响。
		attachment.Remove(r.opt.Workspace.GetRootDirectory(), id, files)
	}
	return nil
}

func (r *runtimeImpl) MovePendingInputToFront(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.MovePendingInputToFront(ctx, inputID, expectedRevision)
}

func (r *runtimeImpl) SteerPendingInput(ctx context.Context, id defs.ConversationID, inputID string, expectedRevision uint64, targetTurnID defs.TurnID) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.SteerPendingInput(ctx, inputID, expectedRevision, targetTurnID)
}

func (r *runtimeImpl) Interrupt(ctx context.Context, id defs.ConversationID, expectedTurnID defs.TurnID) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.Interrupt(ctx, expectedTurnID)
}

func (r *runtimeImpl) ResolveApproval(ctx context.Context, id defs.ConversationID, approvalID string, approved bool) error {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return err
	}
	return rec.session.ResolveApproval(ctx, approvalID, approved)
}

func (r *runtimeImpl) Subscribe(ctx context.Context, id defs.ConversationID, turnLimit int) (*session.Subscription, error) {
	rec, err := r.getConversation(ctx, id)
	if err != nil {
		return nil, err
	}
	return rec.session.Subscribe(ctx, turnLimit)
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
		var meta ConversationMeta
		if err := json.Unmarshal(page.Items[len(page.Items)-1].Payload, &meta); err != nil {
			return fmt.Errorf("corrupt metadata for %s: %w", p, err)
		}
		if meta.ID == "" || meta.RootSessionID == "" {
			return fmt.Errorf("incomplete metadata for %s", p)
		}
		if storage.StreamPath(meta.ID) != p {
			return fmt.Errorf("metadata id %q does not match conversation path %q", meta.ID, p)
		}
		if _, err := r.openConversation(meta); err != nil {
			return fmt.Errorf("restore conversation %s: %w", meta.ID, err)
		}
	}
	// 所有会话并行加载历史。首次状态查询通过事件循环，确保修复和校验已经结束。
	for id, rec := range r.conversations {
		if _, err := rec.session.GetStatus(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			<-rec.done
			return fmt.Errorf("restore conversation %s: %w", id, rec.runErr)
		}
	}
	return nil
}

func (r *runtimeImpl) openConversation(meta ConversationMeta) (*runtimeConversation, error) {
	if meta.HarnessID == "" {
		meta.HarnessID = harness.IDBuiltin
	}

	opt := session.NewSessionOpt(meta.ID, meta.RootSessionID, r.opt.Model, r.opt.Workspace, r.opt.LogStorage)
	opt.SystemPrompt = r.opt.SystemPrompt
	opt.ContextBudgetTokens = r.opt.ContextBudgetTokens
	opt.ModelTarget = meta.ModelTarget
	opt.ModelHub = r.opt.ModelHub
	external, err := r.newExternalSession(meta)
	if err != nil {
		return nil, err
	}
	opt.External = external
	record := &runtimeConversation{meta: meta, done: make(chan struct{})}
	opt.OnNativeThreadBound = func(threadID string) error {
		record.metaMu.Lock()
		defer record.metaMu.Unlock()
		if record.meta.NativeThreadID == threadID {
			return nil
		}
		next := record.meta
		next.NativeThreadID = threadID
		return r.saveConversationMeta(r.runCtx, record, next)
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
	record.session, record.cancel = sess, cancel
	r.conversations[meta.ID] = record
	r.tasks.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.tasks.Done()
		defer close(record.done)
		defer cancel()
		record.runErr = sess.Run(sessCtx)
	}()
	return record, nil
}

func (r *runtimeImpl) newExternalSession(meta ConversationMeta) (harness.ExternalSession, error) {
	if meta.HarnessID == harness.IDBuiltin {
		return nil, nil
	}
	factory, ok := r.opt.HarnessFactories[meta.HarnessID]
	if !ok {
		return nil, fmt.Errorf("unsupported harness %q", meta.HarnessID)
	}
	dir := r.opt.Workspace.GetRootDirectory()
	if meta.HarnessID == harness.IDCodex && meta.ModelTarget != nil {
		config := harness.NewCodexSessionOpt(dir, meta.NativeThreadID)
		config.ModelTarget, config.ModelHub = meta.ModelTarget, r.opt.ModelHub
		return harness.NewCodexSession(config)
	}
	if meta.HarnessID == harness.IDClaudeCode && meta.ModelTarget != nil {
		config := harness.NewClaudeACPSessionOpt(dir, meta.NativeThreadID)
		config.ModelTarget, config.ModelHub = meta.ModelTarget, r.opt.ModelHub
		return harness.NewACPSession(config)
	}
	return factory(dir, meta.NativeThreadID)
}

// saveConversationMeta 在该会话元信息锁内先落盘，再发布新的状态。
func (r *runtimeImpl) saveConversationMeta(ctx context.Context, rec *runtimeConversation, next ConversationMeta) error {
	if rec.deleting {
		return errors.New("conversation is being deleted")
	}
	if err := r.persistMeta(ctx, next); err != nil {
		return err
	}
	rec.meta = next
	return nil
}

func (r *runtimeImpl) persistMeta(ctx context.Context, meta ConversationMeta) error {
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
		if r.startErr != nil {
			return r.startErr
		}
		return r.runCtx.Err()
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
		return nil, ErrConversationNotFound
	}
	rec.metaMu.Lock()
	deleting := rec.deleting
	rec.metaMu.Unlock()
	if deleting {
		return nil, errors.New("conversation is being deleted")
	}
	return rec, nil
}
