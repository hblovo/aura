// Package session 实现单所有权事件循环会话，支持串行执行 Turn、运行中补充（Steer）、排队（Queue）、中断（Interrupt）与实时事件订阅。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/attachment"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/modelhub"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

// ==================== 公开契约与事件 ====================

var (
	// ErrMCPDiscoveryBusy 表示当前会话的同一 MCP 服务已有进行中的手动检查。
	ErrMCPDiscoveryBusy = errors.New("该 MCP 服务正在检查中，请稍候")
	// ErrMCPDiscoveryConflict 表示会话运行中、使用外部引擎或发现期间状态变更导致请求失效。
	ErrMCPDiscoveryConflict = errors.New("当前会话状态不支持手动检查 MCP 服务")
	// ErrPendingInputNotFound 表示目标待处理消息已出队、被消费或已被撤回。
	ErrPendingInputNotFound = errors.New("该消息已离开待处理队列")
	// ErrPendingInputConflict 表示客户端提交的消息版本与当前队列版本不一致。
	ErrPendingInputConflict = errors.New("该消息已被更新，请刷新后重试")
	// ErrPendingInputInvalidText 表示纯文本待处理消息正文为空。
	ErrPendingInputInvalidText = errors.New("消息内容不能为空")
	// ErrPendingInputStateConflict 表示当前轮次、引擎能力或附件限制不允许执行该队列操作。
	ErrPendingInputStateConflict = errors.New("当前状态不允许对该消息执行此操作")
)

// PendingInputKind 区分待处理消息会在当前轮读取还是在后续轮次执行。
type PendingInputKind string

const (
	PendingInputCurrentTurn PendingInputKind = "current_turn"
	PendingInputNextTurn    PendingInputKind = "next_turn"
)

// PendingInput 是对外公开的待处理消息只读视图，按实际消费顺序排列。
type PendingInput struct {
	ID          string            `json:"id"`
	Revision    uint64            `json:"revision"`
	Kind        PendingInputKind  `json:"kind"`
	Text        string            `json:"text"`
	TurnID      defs.TurnID       `json:"turn_id,omitempty"`
	Attachments []defs.Attachment `json:"attachments,omitempty"`
}

// InputMode 控制用户输入在 Session 忙碌时的处理策略。
type InputMode string

const (
	// InputModeNormal 空闲时立即启动 Turn，忙碌时排入等待队列。
	InputModeNormal InputMode = "normal"
	// InputModeSteer 忙碌时注入当前活动 Turn 的下一次模型调用前；若本轮来不及消费则自动转为下一轮，空闲时直接启动 Turn。
	InputModeSteer InputMode = "steer"
	// InputModeInterrupt 中断当前活动 Turn，并将本条输入置顶立即执行。
	InputModeInterrupt InputMode = "interrupt"
)

// Status 表示 Session 当前的运行状态。
type Status string

const (
	StatusIdle    Status = "idle"
	StatusRunning Status = "running"
)

// EventType 标识 Session 对外广播的事件类别。
type EventType string

const (
	EventSnapshot          EventType = "snapshot"
	EventExecutionChanged  EventType = "execution_changed"
	EventTurnStarted       EventType = "turn_started"
	EventItemDelta         EventType = "item_delta"
	EventItemAdded         EventType = "item_added"
	EventTurnFinished      EventType = "turn_finished"
	EventQueueUpdated      EventType = "queue_updated"
	EventApprovalRequested EventType = "approval_requested"
	EventApprovalResolved  EventType = "approval_resolved"
	EventMCPUpdated        EventType = "mcp_updated"
)

// SessionEvent 是 Session 向订阅客户端实时推送的状态变化事实。
type SessionEvent struct {
	Context *agent.ContextBudget `json:"context,omitempty"`
	// Seq 是单调递增的事件位置序号；首帧 snapshot 为基线序号，后续事件严格按 Seq+1 连续递增。
	Seq            uint64                  `json:"seq"`
	Type           EventType               `json:"type"`
	ConversationID defs.ConversationID     `json:"conversation_id"`
	SessionID      defs.SessionID          `json:"session_id"`
	TurnID         defs.TurnID             `json:"turn_id,omitempty"`
	Turn           *defs.TurnRecord        `json:"turn,omitempty"`
	ItemID         defs.ItemID             `json:"item_id,omitempty"`
	DeltaKind      defs.DeltaKind          `json:"delta_kind,omitempty"`
	Delta          string                  `json:"delta,omitempty"`
	Item           *defs.Item              `json:"item,omitempty"`
	Snapshot       *Snapshot               `json:"snapshot,omitempty"`
	Approval       *defs.ApprovalRequest   `json:"approval,omitempty"`
	Approved       *bool                   `json:"approved,omitempty"`
	Status         Status                  `json:"status,omitempty"`
	PendingInputs  *[]PendingInput         `json:"pending_inputs,omitempty"`
	Error          string                  `json:"error,omitempty"`
	MCPServers     []agent.MCPServerStatus `json:"mcp_servers,omitempty"`
}

// Snapshot 是新接入或重连客户端用于建立状态基线的完整只读视图。
type Snapshot struct {
	Context          *agent.ContextBudget    `json:"context,omitempty"`
	EventSeq         uint64                  `json:"event_seq"`
	ConversationID   defs.ConversationID     `json:"conversation_id"`
	SessionID        defs.SessionID          `json:"session_id"`
	Status           Status                  `json:"status"`
	ActiveTurnID     defs.TurnID             `json:"active_turn_id,omitempty"`
	PendingInputs    []PendingInput          `json:"pending_inputs"`
	Items            []*defs.Item            `json:"items"`
	DraftItems       []*defs.Item            `json:"draft_items"`
	Turns            []defs.TurnRecord       `json:"turns,omitempty"`
	PendingApprovals []*defs.ApprovalRequest `json:"pending_approvals,omitempty"`
	MCPServers       []agent.MCPServerStatus `json:"mcp_servers,omitempty"`
}

// Subscription 表示在同一事件循环步中原子建立的初始快照与后续连续事件流。
// 当消费者落后导致缓冲溢出时，Events 会被关闭以触发客户端重连重同步。
type Subscription struct {
	Snapshot    Snapshot
	Events      <-chan SessionEvent
	Unsubscribe func()
}

// Session 接收用户输入、串行调度 Turn 并广播实时进度。
type Session interface {
	// CompactContext 在空闲时启动可中断的手动压缩。
	CompactContext(context.Context) error
	// SetExecution 在空闲时接管下一轮使用的引擎和模型。
	SetExecution(context.Context, harness.ExternalSession, *modelhub.RouteTarget) error
	// GetID 返回当前 Session ID。
	GetID() defs.SessionID
	// Run 启动单 goroutine 事件循环，直到 ctx 取消并等待活动 Turn 退出后返回。
	Run(ctx context.Context) error
	// Submit 按指定模式与可选推理强度提交一条用户输入。
	Submit(ctx context.Context, text string, mode InputMode, effort defs.ReasoningEffort, files ...defs.Attachment) error
	// UpdatePendingInput 按版本条件原位编辑待处理消息正文，保留位置、附件与推理强度。
	UpdatePendingInput(ctx context.Context, inputID string, expectedRevision uint64, text string) error
	// DeletePendingInput 按版本条件撤回待处理消息，成功时返回该条独占的附件引用交由上层清理。
	DeletePendingInput(ctx context.Context, inputID string, expectedRevision uint64) ([]defs.Attachment, error)
	// MovePendingInputToFront 按版本条件将普通队列消息移到普通组队首。
	MovePendingInputToFront(ctx context.Context, inputID string, expectedRevision uint64) error
	// SteerPendingInput 按版本条件将普通队列纯文本消息原子转入指定运行轮的补充队列。
	SteerPendingInput(ctx context.Context, inputID string, expectedRevision uint64, targetTurnID defs.TurnID) error
	// Interrupt 请求中断当前正在运行的 Turn；空闲时返回 nil。
	Interrupt(ctx context.Context) error
	// ResolveApproval 响应一条挂起的高危工具调用审批请求。
	ResolveApproval(ctx context.Context, approvalID string, approved bool) error
	// GetStatus 返回轻量运行状态，避免列表查询复制整段历史。
	GetStatus(ctx context.Context) (ExecutionStatus, error)
	// GetAttachment 返回已发布到本会话的附件元信息。
	GetAttachment(context.Context, string) (defs.Attachment, error)
	// GetSnapshot 返回当前历史条目与运行状态快照（深拷贝 Item 防止外部篡改）。
	GetSnapshot(ctx context.Context) (Snapshot, error)
	// DiscoverMCPServer 在空闲原生会话中执行单个 MCP 服务的只读发现；同服务并发请求返回 ErrMCPDiscoveryBusy，新轮次或引擎切换会中止并废弃进行中的发现。
	DiscoverMCPServer(ctx context.Context, server extension.MCPServer) (agent.MCPServerStatus, error)
	// Subscribe 订阅实时事件流；调用方不用时须调用 Unsubscribe 释放。
	Subscribe(ctx context.Context) (*Subscription, error)
}

// ==================== 内部事件与请求 ====================

type sessionRequest interface {
	isSessionRequest()
}

type submitRequest struct {
	files  []defs.Attachment
	text   string
	mode   InputMode
	effort defs.ReasoningEffort
	reply  chan error
}

type queuedTurnInput struct {
	id       string
	revision uint64
	turnID   defs.TurnID
	files    []defs.Attachment
	text     string
	effort   defs.ReasoningEffort
}

func (submitRequest) isSessionRequest() {}

// updatePendingInputRequest 由客户端请求原位编辑待处理消息正文时发送。
type updatePendingInputRequest struct {
	inputID          string
	expectedRevision uint64
	text             string
	reply            chan error
}

func (updatePendingInputRequest) isSessionRequest() {}

type deletePendingInputResult struct {
	files []defs.Attachment
	err   error
}

// deletePendingInputRequest 由客户端请求撤回待处理消息时发送。
type deletePendingInputRequest struct {
	inputID          string
	expectedRevision uint64
	reply            chan deletePendingInputResult
}

func (deletePendingInputRequest) isSessionRequest() {}

// movePendingInputToFrontRequest 由客户端请求将普通队列消息置顶时发送。
type movePendingInputToFrontRequest struct {
	inputID          string
	expectedRevision uint64
	reply            chan error
}

func (movePendingInputToFrontRequest) isSessionRequest() {}

// steerPendingInputRequest 由客户端请求将普通队列纯文本消息加入指定运行轮时发送。
type steerPendingInputRequest struct {
	inputID          string
	expectedRevision uint64
	targetTurnID     defs.TurnID
	reply            chan error
}

func (steerPendingInputRequest) isSessionRequest() {}

// compactRequest 由客户端请求压缩原生会话时发送。
type compactRequest struct{ reply chan error }

func (compactRequest) isSessionRequest() {}

type interruptRequest struct {
	reply chan error
}

func (interruptRequest) isSessionRequest() {}

type ExecutionStatus struct {
	Status        Status
	EffortChoices []defs.EffortChoice
}

// executionRequest 在 Runtime 保存新配置后让空闲会话接管新的执行引擎。
type executionRequest struct {
	external harness.ExternalSession
	target   *modelhub.RouteTarget
	reply    chan error
}

func (executionRequest) isSessionRequest() {}

type statusRequest struct {
	reply chan ExecutionStatus
}

func (statusRequest) isSessionRequest() {}

// attachmentRequest 在客户端读取文件时按本会话已发布的消息查找附件。
type attachmentRequest struct {
	id    string
	reply chan defs.Attachment
}

func (attachmentRequest) isSessionRequest() {}

type snapshotRequest struct {
	reply chan Snapshot
}

func (snapshotRequest) isSessionRequest() {}

type subscribeRequest struct {
	canceled <-chan struct{}
	reply    chan *Subscription
}

func (subscribeRequest) isSessionRequest() {}

type unsubscribeRequest struct {
	id uint64
}

func (unsubscribeRequest) isSessionRequest() {}

type drainSteerRequest struct {
	reply chan []string
}

func (drainSteerRequest) isSessionRequest() {}

type approvalAskRequest struct {
	req   defs.ApprovalRequest
	reply chan bool
}

func (approvalAskRequest) isSessionRequest() {}

type resolveApprovalRequest struct {
	approvalID string
	approved   bool
	reply      chan error
}

func (resolveApprovalRequest) isSessionRequest() {}

type activeMCPDiscovery struct {
	discoveryID uint64
	generation  uint64
	cancel      context.CancelFunc
}

type mcpDiscoveryTicket struct {
	discoveryID uint64
	generation  uint64
	ctx         context.Context
	cancel      context.CancelFunc
}

type beginMCPDiscoveryResult struct {
	ticket mcpDiscoveryTicket
	err    error
}

// beginMCPDiscoveryRequest 在单协程事件循环内登记一次手动 MCP 发现，拒绝同服务并发与非法状态。
type beginMCPDiscoveryRequest struct {
	serverID string
	reply    chan beginMCPDiscoveryResult
}

func (beginMCPDiscoveryRequest) isSessionRequest() {}

type finishMCPDiscoveryResult struct {
	status agent.MCPServerStatus
	err    error
}

// finishMCPDiscoveryRequest 在手动 MCP 发现结束后向事件循环提交结果并释放进行中登记。
type finishMCPDiscoveryRequest struct {
	serverID    string
	discoveryID uint64
	generation  uint64
	canceled    bool
	status      agent.MCPServerStatus
	reply       chan finishMCPDiscoveryResult
}

func (finishMCPDiscoveryRequest) isSessionRequest() {}

type pendingApproval struct {
	req   defs.ApprovalRequest
	reply chan bool
}

type turnEvent interface {
	isTurnEvent()
}

type turnDeltaEvent struct {
	turnID defs.TurnID
	itemID defs.ItemID
	kind   defs.DeltaKind
	delta  string
}

func (turnDeltaEvent) isTurnEvent() {}

type turnItemEvent struct {
	turnID defs.TurnID
	item   *defs.Item
}

func (turnItemEvent) isTurnEvent() {}

type turnFinishedEvent struct {
	turnID defs.TurnID
	err    error
}

func (turnFinishedEvent) isTurnEvent() {}

// turnMCPDiscoveredEvent 由原生轮次在完成 MCP 工具发现后发出。
type turnMCPDiscoveredEvent struct {
	turnID   defs.TurnID
	statuses []agent.MCPServerStatus
}

func (turnMCPDiscoveredEvent) isTurnEvent() {}

// ==================== 实现与构造 ====================

// SessionOpt 是创建 Session 所需的只读依赖配置。
type SessionOpt struct {
	ContextBudgetTokens int
	ConversationID      defs.ConversationID
	SessionID           defs.SessionID
	SystemPrompt        string
	Model               agent.ModelClient
	ModelTarget         *modelhub.RouteTarget
	ModelHub            modelhub.ModelHub
	External            harness.ExternalSession
	OnNativeThreadBound func(threadID string)
	Workspace           workspace.Workspace
	LogStorage          storage.LogStorage
}

// NewSessionOpt 构造 Session 配置。
func NewSessionOpt(
	conversationID defs.ConversationID,
	sessionID defs.SessionID,
	model agent.ModelClient,
	ws workspace.Workspace,
	logStorage storage.LogStorage,
) SessionOpt {
	return SessionOpt{
		ConversationID: conversationID,
		SessionID:      sessionID,
		Model:          model,
		Workspace:      ws,
		LogStorage:     logStorage,
	}
}

type streamingDraft struct {
	createdAt int64
	text      strings.Builder
	reasoning strings.Builder
}

type sessionImpl struct {
	opt         SessionOpt
	external    harness.ExternalSession
	modelTarget *modelhub.RouteTarget

	requests   chan sessionRequest
	turnEvents chan turnEvent
	runStarted chan struct{}
	stopped    chan struct{}
	tasks      sync.WaitGroup

	// 以下业务状态仅由 Run 事件循环单协程读写，无需加锁。
	nativeSessionStarted bool
	eventSeq             uint64
	history              []*defs.Item
	turns                []defs.TurnRecord
	draftOrder           []defs.ItemID
	drafts               map[defs.ItemID]*streamingDraft
	queuedInputs         []queuedTurnInput
	unreadSteers         []queuedTurnInput
	activeTurnID         defs.TurnID
	activeTurnCompacting bool
	cancelActiveTurn     context.CancelFunc
	approvalOrder        []string
	pendingApprovals     map[string]*pendingApproval
	mcpGeneration        uint64
	nextDiscoveryID      uint64
	activeMCPDiscoveries map[string]*activeMCPDiscovery
	mcpStatuses          map[string]agent.MCPServerStatus
	nextSubID            uint64
	subscribers          map[uint64]chan SessionEvent
}

// NewSession 创建并校验 Session 实例；不隐式启动协程。
func NewSession(opt SessionOpt) (Session, error) {
	if opt.ConversationID == "" {
		return nil, errors.New("conversation id is required")
	}
	if opt.SessionID == "" {
		return nil, errors.New("session id is required")
	}
	if opt.Model == nil && opt.External == nil {
		return nil, errors.New("model client or external harness is required")
	}
	if opt.Workspace == nil {
		return nil, errors.New("workspace is required")
	}
	if opt.LogStorage == nil {
		return nil, errors.New("log storage is required")
	}
	if opt.SystemPrompt == "" {
		opt.SystemPrompt = agent.DefaultSystemPrompt
	}
	external, target := opt.External, opt.ModelTarget
	opt.External, opt.ModelTarget = nil, nil
	return &sessionImpl{
		opt:                  opt,
		external:             external,
		modelTarget:          target,
		requests:             make(chan sessionRequest, 32),
		turnEvents:           make(chan turnEvent, 64),
		runStarted:           make(chan struct{}, 1),
		stopped:              make(chan struct{}),
		drafts:               make(map[defs.ItemID]*streamingDraft),
		pendingApprovals:     make(map[string]*pendingApproval),
		activeMCPDiscoveries: make(map[string]*activeMCPDiscovery),
		mcpStatuses:          make(map[string]agent.MCPServerStatus),
		subscribers:          make(map[uint64]chan SessionEvent),
	}, nil
}

func (s *sessionImpl) DiscoverMCPServer(ctx context.Context, server extension.MCPServer) (agent.MCPServerStatus, error) {
	if err := ctx.Err(); err != nil {
		return agent.MCPServerStatus{}, err
	}
	beginReply := make(chan beginMCPDiscoveryResult, 1)
	if err := s.sendRequest(ctx, beginMCPDiscoveryRequest{serverID: server.ID, reply: beginReply}); err != nil {
		return agent.MCPServerStatus{}, err
	}
	var ticket mcpDiscoveryTicket
	select {
	case res := <-beginReply:
		if res.err != nil {
			return agent.MCPServerStatus{}, res.err
		}
		ticket = res.ticket
	case <-s.stopped:
		return agent.MCPServerStatus{}, errors.New("session stopped")
	}

	var status agent.MCPServerStatus
	if ctx.Err() == nil {
		stopLink := context.AfterFunc(ctx, ticket.cancel)
		status, _ = agent.DiscoverMCPServer(ticket.ctx, s.opt.Workspace.GetRootDirectory(), server)
		stopLink()
	}
	ticket.cancel()

	finishReply := make(chan finishMCPDiscoveryResult, 1)
	select {
	case s.requests <- finishMCPDiscoveryRequest{
		serverID:    server.ID,
		discoveryID: ticket.discoveryID,
		generation:  ticket.generation,
		canceled:    ctx.Err() != nil,
		status:      status,
		reply:       finishReply,
	}:
	case <-s.stopped:
		if ctx.Err() != nil {
			return agent.MCPServerStatus{}, ctx.Err()
		}
		return agent.MCPServerStatus{}, ErrMCPDiscoveryConflict
	}
	select {
	case res := <-finishReply:
		if res.err != nil && ctx.Err() != nil {
			return agent.MCPServerStatus{}, ctx.Err()
		}
		return res.status, res.err
	case <-s.stopped:
		if ctx.Err() != nil {
			return agent.MCPServerStatus{}, ctx.Err()
		}
		return agent.MCPServerStatus{}, ErrMCPDiscoveryConflict
	}
}

func (s *sessionImpl) SetExecution(ctx context.Context, external harness.ExternalSession, target *modelhub.RouteTarget) error {
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, executionRequest{external: external, target: target, reply: reply}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) GetID() defs.SessionID {
	return s.opt.SessionID
}

func (s *sessionImpl) Run(ctx context.Context) error {
	select {
	case s.runStarted <- struct{}{}:
	default:
		return errors.New("session already started")
	}
	defer func() {
		if s.external != nil {
			_ = s.external.Close()
		}
		close(s.stopped)
	}()

	if err := s.loadHistory(ctx); err != nil {
		return err
	}

	stopping := false
	for {
		if stopping && s.activeTurnID == "" {
			s.closeAllSubscribers()
			s.tasks.Wait()
			return ctx.Err()
		}

		var ctxDone <-chan struct{}
		if !stopping {
			ctxDone = ctx.Done()
		}

		select {
		case <-ctxDone:
			stopping = true
			s.mcpGeneration++
			s.cancelAllManualMCPDiscoveries()
			if s.cancelActiveTurn != nil {
				s.cancelActiveTurn()
			}
		case req := <-s.requests:
			s.handleRequest(ctx, req, stopping)
		case ev := <-s.turnEvents:
			s.handleTurnEvent(ctx, ev, stopping)
		}
	}
}

func (s *sessionImpl) Submit(ctx context.Context, text string, mode InputMode, effort defs.ReasoningEffort, files ...defs.Attachment) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("input text is required")
	}
	if mode == "" {
		mode = InputModeNormal
	}
	switch mode {
	case InputModeNormal, InputModeSteer, InputModeInterrupt:
	default:
		return fmt.Errorf("invalid input mode %q", mode)
	}
	if !defs.IsValidReasoningEffort(effort) {
		return fmt.Errorf("invalid reasoning effort %q", effort)
	}
	if len(files) > 0 && mode == InputModeSteer {
		mode = InputModeNormal
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, submitRequest{files: files, text: text, mode: mode, effort: effort, reply: reply}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) CompactContext(ctx context.Context) error {
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, compactRequest{reply: reply}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) UpdatePendingInput(ctx context.Context, inputID string, expectedRevision uint64, text string) error {
	if strings.TrimSpace(inputID) == "" {
		return ErrPendingInputNotFound
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, updatePendingInputRequest{
		inputID:          inputID,
		expectedRevision: expectedRevision,
		text:             text,
		reply:            reply,
	}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) DeletePendingInput(ctx context.Context, inputID string, expectedRevision uint64) ([]defs.Attachment, error) {
	if strings.TrimSpace(inputID) == "" {
		return nil, ErrPendingInputNotFound
	}
	reply := make(chan deletePendingInputResult, 1)
	if err := s.sendRequest(ctx, deletePendingInputRequest{
		inputID:          inputID,
		expectedRevision: expectedRevision,
		reply:            reply,
	}); err != nil {
		return nil, err
	}
	// 请求进入事件循环后不再因客户端断线放弃等待，确保已接受的撤回能将独占附件交回 Runtime 完成清理。
	select {
	case res := <-reply:
		return res.files, res.err
	case <-s.stopped:
		return nil, errors.New("session stopped")
	}
}

func (s *sessionImpl) MovePendingInputToFront(ctx context.Context, inputID string, expectedRevision uint64) error {
	if strings.TrimSpace(inputID) == "" {
		return ErrPendingInputNotFound
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, movePendingInputToFrontRequest{
		inputID:          inputID,
		expectedRevision: expectedRevision,
		reply:            reply,
	}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) SteerPendingInput(ctx context.Context, inputID string, expectedRevision uint64, targetTurnID defs.TurnID) error {
	if strings.TrimSpace(inputID) == "" {
		return ErrPendingInputNotFound
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, steerPendingInputRequest{
		inputID:          inputID,
		expectedRevision: expectedRevision,
		targetTurnID:     targetTurnID,
		reply:            reply,
	}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) Interrupt(ctx context.Context) error {
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, interruptRequest{reply: reply}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) ResolveApproval(ctx context.Context, approvalID string, approved bool) error {
	if strings.TrimSpace(approvalID) == "" {
		return errors.New("approval id is required")
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, resolveApprovalRequest{approvalID: approvalID, approved: approved, reply: reply}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("session stopped")
	}
}

func (s *sessionImpl) GetStatus(ctx context.Context) (ExecutionStatus, error) {
	reply := make(chan ExecutionStatus, 1)
	if err := s.sendRequest(ctx, statusRequest{reply: reply}); err != nil {
		return ExecutionStatus{}, err
	}
	select {
	case status := <-reply:
		return status, nil
	case <-ctx.Done():
		return ExecutionStatus{}, ctx.Err()
	case <-s.stopped:
		return ExecutionStatus{}, errors.New("session stopped")
	}
}

func (s *sessionImpl) GetAttachment(ctx context.Context, id string) (defs.Attachment, error) {
	reply := make(chan defs.Attachment, 1)
	if err := s.sendRequest(ctx, attachmentRequest{id: id, reply: reply}); err != nil {
		return defs.Attachment{}, err
	}
	select {
	case a := <-reply:
		if a.ID == "" {
			return a, fs.ErrNotExist
		}
		return a, nil
	case <-ctx.Done():
		return defs.Attachment{}, ctx.Err()
	case <-s.stopped:
		return defs.Attachment{}, errors.New("session stopped")
	}
}

func (s *sessionImpl) GetSnapshot(ctx context.Context) (Snapshot, error) {
	reply := make(chan Snapshot, 1)
	if err := s.sendRequest(ctx, snapshotRequest{reply: reply}); err != nil {
		return Snapshot{}, err
	}
	select {
	case snap := <-reply:
		return snap, nil
	case <-ctx.Done():
		return Snapshot{}, ctx.Err()
	case <-s.stopped:
		return Snapshot{}, errors.New("session stopped")
	}
}

func (s *sessionImpl) Subscribe(ctx context.Context) (*Subscription, error) {
	reply := make(chan *Subscription)
	if err := s.sendRequest(ctx, subscribeRequest{canceled: ctx.Done(), reply: reply}); err != nil {
		return nil, err
	}
	select {
	case sub := <-reply:
		return sub, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.stopped:
		return nil, errors.New("session stopped")
	}
}

func (s *sessionImpl) sendRequest(ctx context.Context, req sessionRequest) error {
	select {
	case <-s.stopped:
		return errors.New("session stopped")
	case <-ctx.Done():
		return ctx.Err()
	case s.requests <- req:
		return nil
	}
}

func (s *sessionImpl) handleRequest(ctx context.Context, req sessionRequest, stopping bool) {
	switch r := req.(type) {
	case submitRequest:
		if stopping {
			r.reply <- errors.New("session is stopping")
			return
		}
		switch r.mode {
		case InputModeSteer:
			if s.activeTurnID != "" {
				if s.external != nil {
					steerCtx, cancelSteer := context.WithTimeout(ctx, 2*time.Second)
					err := s.external.Steer(steerCtx, r.text)
					cancelSteer()
					if err == nil {
						steerItem := &defs.Item{
							ID:        defs.ItemID(defs.NewID("item")),
							Kind:      defs.ItemKindMessage,
							CreatedAt: time.Now().UnixMilli(),
							Message:   &defs.Message{Role: defs.RoleUser, Text: r.text},
						}
						_ = s.appendAndEmitItem(ctx, s.activeTurnID, steerItem)
						r.reply <- nil
						return
					}
				}
				entry := queuedTurnInput{
					id:       defs.NewID("qin"),
					revision: 1,
					files:    cloneAttachments(r.files),
					text:     r.text,
					effort:   r.effort,
				}
				if s.canSteerActiveTurn() && len(entry.files) == 0 {
					entry.turnID = s.activeTurnID
					s.unreadSteers = append(s.unreadSteers, entry)
				} else {
					s.queuedInputs = append(s.queuedInputs, entry)
				}
				s.broadcastQueueUpdated()
			} else {
				s.startTurn(ctx, r.text, r.effort, r.files, false)
			}
		case InputModeInterrupt:
			entry := queuedTurnInput{
				id:       defs.NewID("qin"),
				revision: 1,
				files:    cloneAttachments(r.files),
				text:     r.text,
				effort:   r.effort,
			}
			s.queuedInputs = append([]queuedTurnInput{entry}, s.queuedInputs...)
			if s.cancelActiveTurn != nil {
				s.broadcastQueueUpdated()
				s.cancelActiveTurn()
			} else {
				s.scheduleNextTurn(ctx)
			}
		case InputModeNormal:
			if s.activeTurnID == "" {
				s.startTurn(ctx, r.text, r.effort, r.files, false)
			} else {
				s.queuedInputs = append(s.queuedInputs, queuedTurnInput{
					id:       defs.NewID("qin"),
					revision: 1,
					files:    cloneAttachments(r.files),
					text:     r.text,
					effort:   r.effort,
				})
				s.broadcastQueueUpdated()
			}
		}
		r.reply <- nil

	case updatePendingInputRequest:
		if stopping {
			r.reply <- errors.New("session is stopping")
			return
		}
		target := s.findPendingInput(r.inputID)
		if target == nil {
			r.reply <- ErrPendingInputNotFound
			return
		}
		if target.revision != r.expectedRevision {
			r.reply <- ErrPendingInputConflict
			return
		}
		nextText := strings.TrimSpace(r.text)
		if nextText == "" {
			if len(target.files) > 0 {
				nextText = "请查看附件"
			} else {
				r.reply <- ErrPendingInputInvalidText
				return
			}
		}
		target.text = nextText
		target.revision++
		s.broadcastQueueUpdated()
		r.reply <- nil

	case deletePendingInputRequest:
		if stopping {
			r.reply <- deletePendingInputResult{err: errors.New("session is stopping")}
			return
		}
		files, err := s.removePendingInput(r.inputID, r.expectedRevision)
		if err != nil {
			r.reply <- deletePendingInputResult{err: err}
			return
		}
		s.broadcastQueueUpdated()
		r.reply <- deletePendingInputResult{files: files}

	case movePendingInputToFrontRequest:
		if stopping {
			r.reply <- errors.New("session is stopping")
			return
		}
		for i := range s.unreadSteers {
			if s.unreadSteers[i].id == r.inputID {
				if s.unreadSteers[i].revision != r.expectedRevision {
					r.reply <- ErrPendingInputConflict
					return
				}
				r.reply <- fmt.Errorf("%w: 该消息已在本轮补充队列中", ErrPendingInputStateConflict)
				return
			}
		}
		idx := -1
		for i := range s.queuedInputs {
			if s.queuedInputs[i].id == r.inputID {
				idx = i
				break
			}
		}
		if idx < 0 {
			r.reply <- ErrPendingInputNotFound
			return
		}
		if s.queuedInputs[idx].revision != r.expectedRevision {
			r.reply <- ErrPendingInputConflict
			return
		}
		if idx > 0 {
			item := s.queuedInputs[idx]
			copy(s.queuedInputs[1:idx+1], s.queuedInputs[0:idx])
			s.queuedInputs[0] = item
			s.broadcastQueueUpdated()
		}
		r.reply <- nil

	case steerPendingInputRequest:
		if stopping {
			r.reply <- errors.New("session is stopping")
			return
		}
		for i := range s.unreadSteers {
			if s.unreadSteers[i].id == r.inputID {
				if s.unreadSteers[i].revision != r.expectedRevision {
					r.reply <- ErrPendingInputConflict
					return
				}
				r.reply <- fmt.Errorf("%w: 该消息已在本轮补充队列中", ErrPendingInputStateConflict)
				return
			}
		}
		idx := -1
		for i := range s.queuedInputs {
			if s.queuedInputs[i].id == r.inputID {
				idx = i
				break
			}
		}
		if idx < 0 {
			r.reply <- ErrPendingInputNotFound
			return
		}
		item := s.queuedInputs[idx]
		if item.revision != r.expectedRevision {
			r.reply <- ErrPendingInputConflict
			return
		}
		switch {
		case s.activeTurnID == "":
			r.reply <- fmt.Errorf("%w: 当前没有运行中的轮次", ErrPendingInputStateConflict)
			return
		case r.targetTurnID == "" || r.targetTurnID != s.activeTurnID:
			r.reply <- fmt.Errorf("%w: 目标轮次已切换，操作已失效", ErrPendingInputStateConflict)
			return
		case s.external != nil:
			r.reply <- fmt.Errorf("%w: 当前外部引擎暂不支持将排队消息转入本轮", ErrPendingInputStateConflict)
			return
		case s.activeTurnCompacting:
			r.reply <- fmt.Errorf("%w: 当前正在压缩上下文，无法加入本轮", ErrPendingInputStateConflict)
			return
		case len(item.files) > 0:
			r.reply <- fmt.Errorf("%w: 带附件的消息暂不支持加入本轮，将在下一轮执行", ErrPendingInputStateConflict)
			return
		}
		s.queuedInputs = slices.Delete(s.queuedInputs, idx, idx+1)
		item.revision++
		item.turnID = s.activeTurnID
		s.unreadSteers = append(s.unreadSteers, item)
		s.broadcastQueueUpdated()
		r.reply <- nil

	case compactRequest:
		switch {
		case stopping || s.activeTurnID != "":
			r.reply <- errors.New("请等待当前任务结束后再压缩")
		case s.external != nil:
			r.reply <- errors.New("当前引擎自行管理上下文")
		case !s.getContextBudget().CanCompact:
			r.reply <- errors.New("没有可压缩的新历史")
		default:
			s.startTurn(ctx, "", "", nil, true)
			r.reply <- nil
		}
	case interruptRequest:
		if s.cancelActiveTurn != nil {
			s.cancelActiveTurn()
		}
		r.reply <- nil

	case executionRequest:
		if stopping || s.activeTurnID != "" {
			r.reply <- errors.New("请等待当前任务结束后切换配置")
			return
		}
		if s.external != nil {
			_ = s.external.Close()
		}
		s.external, s.modelTarget = r.external, r.target
		s.mcpGeneration++
		s.cancelAllManualMCPDiscoveries()
		clear(s.mcpStatuses)
		s.broadcast(SessionEvent{Type: EventExecutionChanged, Context: s.getContextBudget(), ConversationID: s.opt.ConversationID, SessionID: s.opt.SessionID})
		r.reply <- nil
	case statusRequest:
		state := ExecutionStatus{Status: StatusIdle}
		if s.activeTurnID != "" {
			state.Status = StatusRunning
		}
		if engine, ok := s.external.(interface{ GetEffortChoices() []defs.EffortChoice }); ok {
			state.EffortChoices = engine.GetEffortChoices()
		}
		r.reply <- state

	case attachmentRequest:
		for _, item := range s.history {
			if item.Message == nil {
				continue
			}
			for _, a := range item.Message.Attachments {
				if a.ID == r.id {
					r.reply <- a
					return
				}
			}
		}
		r.reply <- defs.Attachment{}
	case snapshotRequest:
		r.reply <- s.buildSnapshot()

	case subscribeRequest:
		// 在同一事件循环步内原子注册订阅并捕获当前快照，保证后续事件严格从 Snapshot.EventSeq + 1 开始。
		s.nextSubID++
		id := s.nextSubID
		ch := make(chan SessionEvent, 64)
		s.subscribers[id] = ch
		snap := s.buildSnapshot()
		sub := &Subscription{
			Snapshot: snap,
			Events:   ch,
			Unsubscribe: func() {
				select {
				case s.requests <- unsubscribeRequest{id: id}:
				case <-s.stopped:
				}
			},
		}

		select {
		case r.reply <- sub:
		case <-r.canceled:
			delete(s.subscribers, id)
			close(ch)
		}

	case unsubscribeRequest:
		if ch, ok := s.subscribers[r.id]; ok {
			delete(s.subscribers, r.id)
			close(ch)
		}

	case drainSteerRequest:
		if len(s.unreadSteers) == 0 {
			r.reply <- nil
			return
		}
		out := make([]string, len(s.unreadSteers))
		for i, st := range s.unreadSteers {
			out[i] = st.text
		}
		s.unreadSteers = nil
		s.broadcastQueueUpdated()
		r.reply <- out

	case approvalAskRequest:
		s.pendingApprovals[r.req.ID] = &pendingApproval{req: r.req, reply: r.reply}
		s.approvalOrder = append(s.approvalOrder, r.req.ID)
		cp := r.req
		s.broadcast(SessionEvent{
			Type:           EventApprovalRequested,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         s.activeTurnID,
			Approval:       &cp,
			Status:         StatusRunning,
		})

	case resolveApprovalRequest:
		pending, ok := s.pendingApprovals[r.approvalID]
		if !ok {
			r.reply <- errors.New("approval request not found")
			return
		}
		delete(s.pendingApprovals, r.approvalID)
		s.approvalOrder = slices.DeleteFunc(s.approvalOrder, func(id string) bool { return id == r.approvalID })
		pending.reply <- r.approved
		cp := pending.req
		decision := r.approved
		s.broadcast(SessionEvent{
			Type:           EventApprovalResolved,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         s.activeTurnID,
			Approval:       &cp,
			Approved:       &decision,
			Status:         StatusRunning,
		})
		r.reply <- nil

	case beginMCPDiscoveryRequest:
		if stopping {
			r.reply <- beginMCPDiscoveryResult{err: fmt.Errorf("%w: 会话正在停止", ErrMCPDiscoveryConflict)}
			return
		}
		if s.external != nil {
			r.reply <- beginMCPDiscoveryResult{err: fmt.Errorf("%w: 当前会话使用外部引擎，MCP 服务由其宿主自行管理", ErrMCPDiscoveryConflict)}
			return
		}
		if s.activeTurnID != "" {
			r.reply <- beginMCPDiscoveryResult{err: fmt.Errorf("%w: 当前轮次正在运行，请等待本轮结束后再手动检查", ErrMCPDiscoveryConflict)}
			return
		}
		if _, busy := s.activeMCPDiscoveries[r.serverID]; busy {
			r.reply <- beginMCPDiscoveryResult{err: ErrMCPDiscoveryBusy}
			return
		}
		s.nextDiscoveryID++
		discID := s.nextDiscoveryID
		discCtx, cancel := context.WithCancel(ctx)
		s.activeMCPDiscoveries[r.serverID] = &activeMCPDiscovery{
			discoveryID: discID,
			generation:  s.mcpGeneration,
			cancel:      cancel,
		}
		r.reply <- beginMCPDiscoveryResult{
			ticket: mcpDiscoveryTicket{
				discoveryID: discID,
				generation:  s.mcpGeneration,
				ctx:         discCtx,
				cancel:      cancel,
			},
		}

	case finishMCPDiscoveryRequest:
		if active, ok := s.activeMCPDiscoveries[r.serverID]; ok && active.discoveryID == r.discoveryID {
			active.cancel()
			delete(s.activeMCPDiscoveries, r.serverID)
		}
		if r.canceled {
			r.reply <- finishMCPDiscoveryResult{err: context.Canceled}
			return
		}
		if stopping || s.external != nil || s.activeTurnID != "" || r.generation != s.mcpGeneration {
			r.reply <- finishMCPDiscoveryResult{err: fmt.Errorf("%w: 检查期间会话已开始新轮次或切换引擎", ErrMCPDiscoveryConflict)}
			return
		}
		if prev, ok := s.mcpStatuses[r.serverID]; ok && !r.status.OK && prev.LastSuccessAt > 0 {
			r.status.LastSuccessAt = prev.LastSuccessAt
		}
		stored := agent.CloneMCPStatus(r.status)
		stored.Live = false
		s.mcpStatuses[stored.ServerID] = stored
		s.broadcast(SessionEvent{
			Type:           EventMCPUpdated,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			Status:         s.currentStatus(),
			MCPServers:     s.snapshotMCPStatuses(),
		})
		r.reply <- finishMCPDiscoveryResult{status: agent.CloneMCPStatus(stored)}
	}
}

func (s *sessionImpl) canSteerActiveTurn() bool {
	return s.activeTurnID != "" && s.external == nil && !s.activeTurnCompacting
}

func (s *sessionImpl) findPendingInput(id string) *queuedTurnInput {
	for i := range s.unreadSteers {
		if s.unreadSteers[i].id == id {
			return &s.unreadSteers[i]
		}
	}
	for i := range s.queuedInputs {
		if s.queuedInputs[i].id == id {
			return &s.queuedInputs[i]
		}
	}
	return nil
}

func (s *sessionImpl) removePendingInput(id string, expectedRevision uint64) ([]defs.Attachment, error) {
	for i := range s.unreadSteers {
		if s.unreadSteers[i].id == id {
			if s.unreadSteers[i].revision != expectedRevision {
				return nil, ErrPendingInputConflict
			}
			files := cloneAttachments(s.unreadSteers[i].files)
			s.unreadSteers = slices.Delete(s.unreadSteers, i, i+1)
			return files, nil
		}
	}
	for i := range s.queuedInputs {
		if s.queuedInputs[i].id == id {
			if s.queuedInputs[i].revision != expectedRevision {
				return nil, ErrPendingInputConflict
			}
			files := cloneAttachments(s.queuedInputs[i].files)
			s.queuedInputs = slices.Delete(s.queuedInputs, i, i+1)
			return files, nil
		}
	}
	return nil, ErrPendingInputNotFound
}

func (s *sessionImpl) snapshotPendingInputs() []PendingInput {
	out := make([]PendingInput, 0, len(s.unreadSteers)+len(s.queuedInputs))
	for _, st := range s.unreadSteers {
		out = append(out, PendingInput{
			ID:          st.id,
			Revision:    st.revision,
			Kind:        PendingInputCurrentTurn,
			Text:        st.text,
			TurnID:      st.turnID,
			Attachments: cloneAttachments(st.files),
		})
	}
	for _, q := range s.queuedInputs {
		out = append(out, PendingInput{
			ID:          q.id,
			Revision:    q.revision,
			Kind:        PendingInputNextTurn,
			Text:        q.text,
			Attachments: cloneAttachments(q.files),
		})
	}
	return out
}

func (s *sessionImpl) broadcastQueueUpdated() {
	list := s.snapshotPendingInputs()
	s.broadcast(SessionEvent{
		Type:           EventQueueUpdated,
		ConversationID: s.opt.ConversationID,
		SessionID:      s.opt.SessionID,
		Status:         s.currentStatus(),
		PendingInputs:  &list,
	})
}

func cloneAttachments(files []defs.Attachment) []defs.Attachment {
	if len(files) == 0 {
		return nil
	}
	out := make([]defs.Attachment, len(files))
	copy(out, files)
	return out
}

func (s *sessionImpl) cancelAllManualMCPDiscoveries() {
	for id, active := range s.activeMCPDiscoveries {
		active.cancel()
		delete(s.activeMCPDiscoveries, id)
	}
}

func (s *sessionImpl) currentStatus() Status {
	if s.activeTurnID != "" {
		return StatusRunning
	}
	return StatusIdle
}

func (s *sessionImpl) snapshotMCPStatuses() []agent.MCPServerStatus {
	if len(s.mcpStatuses) == 0 {
		return nil
	}
	out := make([]agent.MCPServerStatus, 0, len(s.mcpStatuses))
	for _, id := range slices.Sorted(maps.Keys(s.mcpStatuses)) {
		out = append(out, agent.CloneMCPStatus(s.mcpStatuses[id]))
	}
	return out
}

func getExportHint(id defs.ConversationID, turnID defs.TurnID) string {
	return "需要向用户交付文件时，请将最终文件写入工作区相对目录 " + attachment.ExportDirectory(id, turnID) + "，由 Aura 附到回复；每轮最多 4 个普通文件，单文件 8 MiB，合计 16 MiB。"
}

func (s *sessionImpl) getContextLimit(modelLimit int) int {
	limit := s.opt.ContextBudgetTokens
	if limit <= 0 {
		limit = agent.DefaultContextBudget
	}
	if modelLimit > 0 {
		return min(limit, modelLimit)
	}
	return limit
}

func (s *sessionImpl) getContextBudget() *agent.ContextBudget {
	if s.external != nil {
		return nil
	}
	turnID := s.activeTurnID
	if turnID == "" && len(s.turns) > 0 {
		turnID = s.turns[len(s.turns)-1].TurnID
	}
	modelLimit := 0
	if s.modelTarget != nil {
		modelLimit = s.opt.ModelHub.GetInputTokenLimit(s.modelTarget)
	} else if hub, ok := s.opt.Model.(modelhub.ModelHub); ok {
		modelLimit = hub.GetInputTokenLimit(nil)
	}
	budget := agent.GetContextBudget(s.history, s.opt.SystemPrompt+"\n"+getExportHint(s.opt.ConversationID, turnID), s.getContextLimit(modelLimit))
	return &budget
}

func (s *sessionImpl) buildSnapshot() Snapshot {
	itemsCopy := cloneItems(s.history)
	drafts := make([]*defs.Item, 0, len(s.draftOrder))
	for _, id := range s.draftOrder {
		if d, ok := s.drafts[id]; ok {
			drafts = append(drafts, &defs.Item{
				ID:        id,
				Kind:      defs.ItemKindMessage,
				CreatedAt: d.createdAt,
				Message: &defs.Message{
					Role:      defs.RoleAssistant,
					Text:      d.text.String(),
					Reasoning: d.reasoning.String(),
				},
			})
		}
	}
	turnsCopy := make([]defs.TurnRecord, len(s.turns))
	copy(turnsCopy, s.turns)
	approvals := make([]*defs.ApprovalRequest, 0, len(s.approvalOrder))
	for _, id := range s.approvalOrder {
		if p, ok := s.pendingApprovals[id]; ok {
			cp := p.req
			approvals = append(approvals, &cp)
		}
	}
	status := StatusIdle
	if s.activeTurnID != "" {
		status = StatusRunning
	}
	return Snapshot{
		Context:          s.getContextBudget(),
		EventSeq:         s.eventSeq,
		ConversationID:   s.opt.ConversationID,
		SessionID:        s.opt.SessionID,
		Status:           status,
		ActiveTurnID:     s.activeTurnID,
		PendingInputs:    s.snapshotPendingInputs(),
		Items:            itemsCopy,
		DraftItems:       drafts,
		Turns:            turnsCopy,
		PendingApprovals: approvals,
		MCPServers:       s.snapshotMCPStatuses(),
	}
}

func (s *sessionImpl) handleTurnEvent(ctx context.Context, ev turnEvent, stopping bool) {
	switch e := ev.(type) {
	case turnDeltaEvent:
		if s.activeTurnID != e.turnID || e.itemID == "" || e.delta == "" {
			return
		}
		kind := e.kind
		if kind == "" {
			kind = defs.DeltaKindText
		}
		s.markTurnFirstToken(e.turnID)
		d, ok := s.drafts[e.itemID]
		if !ok {
			d = &streamingDraft{createdAt: time.Now().UnixMilli()}
			s.drafts[e.itemID] = d
			s.draftOrder = append(s.draftOrder, e.itemID)
		}
		if kind == defs.DeltaKindReasoning {
			d.reasoning.WriteString(e.delta)
		} else {
			d.text.WriteString(e.delta)
		}
		s.broadcast(SessionEvent{
			Type:           EventItemDelta,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			ItemID:         e.itemID,
			DeltaKind:      kind,
			Delta:          e.delta,
			Status:         StatusRunning,
		})
	case turnItemEvent:
		if s.external == nil && e.item != nil && e.item.Message != nil && e.item.Message.Role == defs.RoleUser {
			s.nativeSessionStarted = true
		}
		if e.item != nil {
			if e.item.Kind != defs.ItemKindMessage || (e.item.Message != nil && e.item.Message.Role != defs.RoleUser) {
				s.markTurnFirstToken(e.turnID)
			}
		}
		if e.item != nil && e.item.ID != "" {
			if _, ok := s.drafts[e.item.ID]; ok {
				delete(s.drafts, e.item.ID)
				s.draftOrder = slices.DeleteFunc(s.draftOrder, func(id defs.ItemID) bool { return id == e.item.ID })
			}
		}
		s.history = append(s.history, e.item)
		s.broadcast(SessionEvent{
			Type:           EventItemAdded,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Item:           cloneItem(e.item),
			Status:         StatusRunning,
		})
	case turnMCPDiscoveredEvent:
		if s.activeTurnID != e.turnID || s.external != nil {
			return
		}
		for _, st := range e.statuses {
			cp := agent.CloneMCPStatus(st)
			if prev, ok := s.mcpStatuses[cp.ServerID]; ok && !cp.OK && prev.LastSuccessAt > 0 {
				cp.LastSuccessAt = prev.LastSuccessAt
			}
			s.mcpStatuses[cp.ServerID] = cp
		}
		s.broadcast(SessionEvent{
			Type:           EventMCPUpdated,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Status:         StatusRunning,
			MCPServers:     s.snapshotMCPStatuses(),
		})
	case turnFinishedEvent:
		if s.activeTurnID == e.turnID {
			s.activeTurnID = ""
			s.activeTurnCompacting = false
			s.cancelActiveTurn = nil
		}
		for id, st := range s.mcpStatuses {
			if st.Live {
				st.Live = false
				s.mcpStatuses[id] = st
			}
		}
		s.draftOrder = nil
		clear(s.drafts)
		s.approvalOrder = nil
		for id, pending := range s.pendingApprovals {
			delete(s.pendingApprovals, id)
			select {
			case pending.reply <- false:
			default:
			}
		}
		// 本轮未能消费的补充输入按原顺序回滚到普通队首，沿用原 ID 并递增版本。
		rolledOver := len(s.unreadSteers) > 0
		if rolledOver {
			for i := range s.unreadSteers {
				s.unreadSteers[i].revision++
				s.unreadSteers[i].turnID = ""
			}
			s.queuedInputs = append(s.unreadSteers, s.queuedInputs...)
			s.unreadSteers = nil
		}
		errMsg := ""
		termStatus := defs.TurnStatusCompleted
		if e.err != nil {
			errMsg = e.err.Error()
			if errors.Is(e.err, context.Canceled) {
				termStatus = defs.TurnStatusInterrupted
			} else {
				termStatus = defs.TurnStatusFailed
			}
		}
		rec := s.finishTurnRecord(e.turnID, termStatus, errMsg)
		_ = s.persistTurnRecord(context.Background(), rec)
		recCopy := rec
		s.broadcast(SessionEvent{
			Type:           EventTurnFinished,
			Context:        s.getContextBudget(),
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Turn:           &recCopy,
			Status:         StatusIdle,
			Error:          errMsg,
			MCPServers:     s.snapshotMCPStatuses(),
		})
		if rolledOver {
			s.broadcastQueueUpdated()
		}
		if !stopping {
			s.scheduleNextTurn(ctx)
		}
	}
}

func (s *sessionImpl) scheduleNextTurn(ctx context.Context) {
	if s.activeTurnID != "" || len(s.queuedInputs) == 0 {
		return
	}
	next := s.queuedInputs[0]
	s.queuedInputs = s.queuedInputs[1:]
	s.startTurn(ctx, next.text, next.effort, next.files, false)
	s.broadcastQueueUpdated()
}

func (s *sessionImpl) startTurn(ctx context.Context, prompt string, effort defs.ReasoningEffort, files []defs.Attachment, compactOnly bool) {
	turnID := defs.TurnID(defs.NewID("turn"))
	turnCtx, cancel := context.WithCancel(ctx)
	s.activeTurnID = turnID
	s.activeTurnCompacting = compactOnly
	s.cancelActiveTurn = cancel
	s.mcpGeneration++
	s.cancelAllManualMCPDiscoveries()

	now := time.Now().UnixMilli()
	turnRec := defs.TurnRecord{
		Compaction: compactOnly,
		TurnID:     turnID,
		Status:     defs.TurnStatusRunning,
		StartedAt:  now,
		UpdatedAt:  now,
	}
	s.turns = append(s.turns, turnRec)
	_ = s.persistTurnRecord(ctx, turnRec)

	historySnapshot := cloneItems(s.history)

	turnRecCopy := turnRec
	s.broadcast(SessionEvent{
		Type:           EventTurnStarted,
		ConversationID: s.opt.ConversationID,
		SessionID:      s.opt.SessionID,
		TurnID:         turnID,
		Turn:           &turnRecCopy,
		Status:         StatusRunning,
	})

	approveFn := func(callCtx context.Context, req defs.ApprovalRequest) (bool, error) {
		reply := make(chan bool, 1)
		select {
		case s.requests <- approvalAskRequest{req: req, reply: reply}:
		case <-callCtx.Done():
			return false, callCtx.Err()
		case <-s.stopped:
			return false, errors.New("session stopped")
		}
		select {
		case approved := <-reply:
			return approved, nil
		case <-callCtx.Done():
			return false, callCtx.Err()
		case <-s.stopped:
			return false, errors.New("session stopped")
		}
	}

	workspaceDir := s.opt.Workspace.GetRootDirectory()
	exportHint := getExportHint(s.opt.ConversationID, turnID)
	finish := func(runErr error) {
		if runErr == nil && !compactOnly {
			var artifacts []defs.Attachment
			artifacts, runErr = attachment.Collect(workspaceDir, s.opt.ConversationID, turnID)
			if runErr == nil && len(artifacts) > 0 {
				runErr = s.appendAndEmitItem(turnCtx, turnID, &defs.Item{ID: defs.ItemID(defs.NewID("item")), Kind: defs.ItemKindMessage, CreatedAt: time.Now().UnixMilli(), Message: &defs.Message{Role: defs.RoleAssistant, Attachments: artifacts}})
				if runErr != nil {
					attachment.Remove(workspaceDir, s.opt.ConversationID, artifacts)
				}
			}
			if runErr != nil {
				runErr = fmt.Errorf("收取交付文件失败: %w", runErr)
			}
		}
		s.turnEvents <- turnFinishedEvent{turnID: turnID, err: runErr}
	}

	if s.external != nil {
		s.tasks.Add(1)
		go func() {
			defer s.tasks.Done()
			defer cancel()

			userItem := &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindMessage,
				CreatedAt: time.Now().UnixMilli(),
				Message:   &defs.Message{Role: defs.RoleUser, Text: prompt, Attachments: files},
			}
			if err := s.appendAndEmitItem(turnCtx, turnID, userItem); err != nil {
				s.turnEvents <- turnFinishedEvent{turnID: turnID, err: err}
				return
			}

			prevThreadID := s.external.GetNativeThreadID()
			externalPrompt := userItem.Message.GetModelText(s.opt.ConversationID)
			if prevThreadID == "" && len(historySnapshot) > 0 {
				historySnapshot = agent.GetContextHistory(historySnapshot)
				for _, item := range historySnapshot {
					if item.Message != nil && len(item.Message.Attachments) > 0 {
						item.Message.Text = item.Message.GetModelText(s.opt.ConversationID)
						item.Message.InputContext = ""
					}
				}
				history, err := json.Marshal(historySnapshot)
				if err != nil {
					s.turnEvents <- turnFinishedEvent{turnID: turnID, err: err}
					return
				}
				externalPrompt = "以下 JSON 为本次对话的历史记录，仅作上下文。\n" + string(history) + "\n\n用户本轮输入：\n" + externalPrompt
			}
			images, err := attachment.GetImages(workspaceDir, s.opt.ConversationID, files)
			if err != nil {
				finish(err)
				return
			}
			runErr := s.external.RunTurn(turnCtx, externalPrompt+"\n\n"+exportHint, harness.TurnCallbacks{
				Images:          images,
				ReasoningEffort: effort,
				OnDelta: func(itemID defs.ItemID, delta string) {
					s.turnEvents <- turnDeltaEvent{turnID: turnID, itemID: itemID, kind: defs.DeltaKindText, delta: delta}
				},
				OnReasoningDelta: func(itemID defs.ItemID, delta string) {
					s.turnEvents <- turnDeltaEvent{turnID: turnID, itemID: itemID, kind: defs.DeltaKindReasoning, delta: delta}
				},
				OnItem: func(itemCtx context.Context, item *defs.Item) error {
					return s.appendAndEmitItem(itemCtx, turnID, item)
				},
				Approve: approveFn,
			})
			if curThreadID := s.external.GetNativeThreadID(); curThreadID != "" && curThreadID != prevThreadID && s.opt.OnNativeThreadBound != nil {
				s.opt.OnNativeThreadBound(curThreadID)
			}
			finish(runErr)
		}()
		return
	}

	model := s.opt.Model
	var modelErr error
	modelLimit := 0
	if s.modelTarget != nil {
		model, modelLimit, modelErr = s.opt.ModelHub.GetConversationModel(s.modelTarget)
	} else if hub, ok := model.(modelhub.ModelHub); ok {
		model, modelLimit, modelErr = hub.GetConversationModel(nil)
	} else if source, ok := model.(interface{ GetTurnModel() agent.ModelClient }); ok {
		model = source.GetTurnModel()
	}
	opt := agent.NewAgentOpt(model, s.opt.Workspace, s.opt.LogStorage)
	opt.ConversationID = s.opt.ConversationID
	opt.SessionID = s.opt.SessionID
	opt.TurnID = turnID
	opt.ReasoningEffort = effort
	opt.Attachments = files
	opt.SystemPrompt = s.opt.SystemPrompt + "\n" + exportHint
	opt.InitialHistory = historySnapshot
	opt.SessionStartSource = ""
	if !s.nativeSessionStarted && !compactOnly && modelErr == nil {
		opt.SessionStartSource = "startup"
		if len(historySnapshot) > 0 {
			opt.SessionStartSource = "resume"
		}

	}
	opt.CompactOnly = compactOnly
	opt.ContextBudgetTokens = s.getContextLimit(modelLimit)
	opt.DrainSteer = func() []string {
		reply := make(chan []string, 1)
		select {
		case s.requests <- drainSteerRequest{reply: reply}:
		case <-turnCtx.Done():
			return nil
		case <-s.stopped:
			return nil
		}
		select {
		case steers := <-reply:
			return steers
		case <-turnCtx.Done():
			return nil
		case <-s.stopped:
			return nil
		}
	}
	opt.ApproveTool = approveFn

	s.tasks.Add(1)
	go func() {
		defer s.tasks.Done()
		defer cancel()

		if modelErr != nil {
			s.turnEvents <- turnFinishedEvent{turnID: turnID, err: modelErr}
			return
		}
		ag, err := agent.NewAgent(opt)
		if err != nil {
			s.turnEvents <- turnFinishedEvent{turnID: turnID, err: err}
			return
		}

		agentEvents := make(chan *agent.AgentEvent, 32)
		var forwardWG sync.WaitGroup
		forwardWG.Add(1)
		go func() {
			defer forwardWG.Done()
			for ev := range agentEvents {
				if len(ev.MCPServers) > 0 {
					s.turnEvents <- turnMCPDiscoveredEvent{turnID: turnID, statuses: ev.MCPServers}
				}
				if ev.IsDelta {
					s.turnEvents <- turnDeltaEvent{turnID: turnID, itemID: ev.ItemID, kind: ev.DeltaKind, delta: ev.Delta}
					continue
				}
				if ev.Item != nil {
					s.turnEvents <- turnItemEvent{turnID: turnID, item: ev.Item}
				}
			}
		}()

		_, runErr := ag.Run(turnCtx, prompt, agentEvents)
		forwardWG.Wait()
		finish(runErr)
	}()
}

func (s *sessionImpl) appendAndEmitItem(ctx context.Context, turnID defs.TurnID, item *defs.Item) error {
	if item.TurnID == "" && turnID != "" {
		item.TurnID = turnID
	}
	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if _, err := s.opt.LogStorage.Append(
		ctx,
		storage.StreamPath(s.opt.ConversationID),
		storage.StreamID(s.opt.SessionID),
		payload,
	); err != nil {
		return err
	}
	s.turnEvents <- turnItemEvent{turnID: turnID, item: item}
	return nil
}

func (s *sessionImpl) turnsStreamID() storage.StreamID {
	return storage.StreamID(string(s.opt.SessionID) + "_turns")
}

func (s *sessionImpl) markTurnFirstToken(turnID defs.TurnID) {
	for i := len(s.turns) - 1; i >= 0; i-- {
		if s.turns[i].TurnID == turnID {
			if s.turns[i].FirstTokenAt == 0 {
				s.turns[i].FirstTokenAt = time.Now().UnixMilli()
			}
			return
		}
	}
}

func (s *sessionImpl) finishTurnRecord(turnID defs.TurnID, status defs.TurnStatus, errMsg string) defs.TurnRecord {
	now := time.Now().UnixMilli()
	for i := len(s.turns) - 1; i >= 0; i-- {
		if s.turns[i].TurnID == turnID {
			s.turns[i].Status = status
			s.turns[i].Error = errMsg
			s.turns[i].UpdatedAt = now
			return s.turns[i]
		}
	}
	rec := defs.TurnRecord{
		TurnID:    turnID,
		Status:    status,
		Error:     errMsg,
		StartedAt: now,
		UpdatedAt: now,
	}
	s.turns = append(s.turns, rec)
	return rec
}

func (s *sessionImpl) persistTurnRecord(ctx context.Context, rec defs.TurnRecord) error {
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = time.Now().UnixMilli()
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.opt.LogStorage.Append(ctx, storage.StreamPath(s.opt.ConversationID), s.turnsStreamID(), payload)
	return err
}

func (s *sessionImpl) loadHistory(ctx context.Context) error {
	page, err := s.opt.LogStorage.List(ctx, storage.ListLogEntriesRequest{
		Path:     storage.StreamPath(s.opt.ConversationID),
		StreamID: storage.StreamID(s.opt.SessionID),
	})
	if err != nil {
		return err
	}
	positions := map[defs.ItemID]int{}
	through := -1
	for index, entry := range page.Items {
		var item defs.Item
		if err := json.Unmarshal(entry.Payload, &item); err != nil {
			return err
		}
		if item.Kind == defs.ItemKindContextSummary {
			if item.ContextSummary == nil || strings.TrimSpace(item.ContextSummary.Text) == "" {
				return errors.New("会话日志中的摘要为空")
			}
			position, ok := positions[item.ContextSummary.Through]
			if !ok || position <= through {
				return errors.New("会话日志中的摘要边界无效")
			}
			through = position
		} else {
			positions[item.ID] = index
		}
		s.history = append(s.history, &item)
	}

	turnsPage, err := s.opt.LogStorage.List(ctx, storage.ListLogEntriesRequest{
		Path:     storage.StreamPath(s.opt.ConversationID),
		StreamID: s.turnsStreamID(),
	})
	if err != nil {
		return err
	}
	var turnOrder []defs.TurnID
	latestTurns := make(map[defs.TurnID]defs.TurnRecord)
	for _, entry := range turnsPage.Items {
		var rec defs.TurnRecord
		if err := json.Unmarshal(entry.Payload, &rec); err != nil {
			return fmt.Errorf("corrupt turn record: %w", err)
		}
		prev, exists := latestTurns[rec.TurnID]
		if !exists {
			turnOrder = append(turnOrder, rec.TurnID)
			if rec.StartedAt == 0 {
				rec.StartedAt = rec.UpdatedAt
			}
		} else {
			if rec.StartedAt == 0 {
				rec.StartedAt = prev.StartedAt
			}
			if rec.FirstTokenAt == 0 {
				rec.FirstTokenAt = prev.FirstTokenAt
			}
		}
		latestTurns[rec.TurnID] = rec
	}

	if err := s.repairInterruptedState(ctx, turnOrder, latestTurns); err != nil {
		return err
	}
	s.turns = make([]defs.TurnRecord, 0, len(turnOrder))
	for _, turnID := range turnOrder {
		s.turns = append(s.turns, latestTurns[turnID])
	}
	return nil
}

// repairInterruptedState 在启动恢复时检查未闭合轮次与未落盘结果的工具调用，
// 写入明确的结果未知/中断条目并闭合轮次，不盲目重做有副作用的操作。
func (s *sessionImpl) repairInterruptedState(ctx context.Context, turnOrder []defs.TurnID, latestTurns map[defs.TurnID]defs.TurnRecord) error {
	type turnCall struct {
		turnID defs.TurnID
		callID string
	}
	resolvedCalls := make(map[turnCall]bool)
	repairedTurnIDs := make(map[defs.TurnID]bool)
	for _, item := range s.history {
		switch {
		case item.Kind == defs.ItemKindToolResult && item.ToolResult != nil:
			resolvedCalls[turnCall{item.TurnID, item.ToolResult.CallID}] = true
			if strings.HasPrefix(string(item.ID), "recovery_result_") {
				repairedTurnIDs[item.TurnID] = true
			}
		case item.Kind == defs.ItemKindError && item.ID == defs.ItemID("recovery_error_"+item.TurnID):
			repairedTurnIDs[item.TurnID] = true
		}
	}

	now := time.Now().UnixMilli()
	for _, item := range s.history {
		if item.Kind != defs.ItemKindToolCall || item.ToolCall == nil || item.ToolCall.CallID == "" {
			continue
		}
		key := turnCall{item.TurnID, item.ToolCall.CallID}
		if resolvedCalls[key] {
			continue
		}
		repairItem := &defs.Item{
			ID:        "recovery_result_" + item.ID,
			TurnID:    item.TurnID,
			Kind:      defs.ItemKindToolResult,
			CreatedAt: now,
			ToolResult: &defs.ToolResult{
				CallID:  item.ToolCall.CallID,
				Name:    item.ToolCall.Name,
				Output:  "interrupted before tool result was persisted; side-effect outcome is unknown — verify workspace state before retrying",
				IsError: true,
			},
		}
		payload, err := json.Marshal(repairItem)
		if err != nil {
			return err
		}
		if _, err := s.opt.LogStorage.Append(ctx, storage.StreamPath(s.opt.ConversationID), storage.StreamID(s.opt.SessionID), payload); err != nil {
			return err
		}
		s.history = append(s.history, repairItem)
		resolvedCalls[key] = true
		if item.TurnID != "" {
			repairedTurnIDs[item.TurnID] = true
		}
	}

	for _, turnID := range turnOrder {
		rec := latestTurns[turnID]
		if rec.Status != defs.TurnStatusRunning {
			continue
		}
		if !repairedTurnIDs[turnID] {
			errItem := &defs.Item{
				ID:        defs.ItemID("recovery_error_" + turnID),
				TurnID:    turnID,
				Kind:      defs.ItemKindError,
				CreatedAt: now,
				Error:     &defs.ErrorItem{Message: "turn interrupted by runtime restart before completion"},
			}
			payload, err := json.Marshal(errItem)
			if err != nil {
				return err
			}
			if _, err := s.opt.LogStorage.Append(ctx, storage.StreamPath(s.opt.ConversationID), storage.StreamID(s.opt.SessionID), payload); err != nil {
				return err
			}
			s.history = append(s.history, errItem)
		}
		repairedRec := defs.TurnRecord{
			Compaction:   rec.Compaction,
			TurnID:       turnID,
			Status:       defs.TurnStatusInterrupted,
			Error:        "runtime restarted before turn finished",
			StartedAt:    rec.StartedAt,
			FirstTokenAt: rec.FirstTokenAt,
			UpdatedAt:    now,
		}
		if err := s.persistTurnRecord(ctx, repairedRec); err != nil {
			return err
		}
		latestTurns[turnID] = repairedRec
	}
	return nil
}

// broadcast 递增事件序号并推送；当慢消费者缓冲已满时关闭并剔除该订阅，促使客户端通过快照重同步而非静默丢事件。
func (s *sessionImpl) broadcast(ev SessionEvent) {
	s.eventSeq++
	ev.Seq = s.eventSeq
	for id, ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
			delete(s.subscribers, id)
			close(ch)
		}
	}
}

func (s *sessionImpl) closeAllSubscribers() {
	for id, ch := range s.subscribers {
		delete(s.subscribers, id)
		close(ch)
	}
}

func cloneItems(items []*defs.Item) []*defs.Item {
	out := make([]*defs.Item, len(items))
	for i, item := range items {
		out[i] = cloneItem(item)
	}
	return out
}

func cloneItem(item *defs.Item) *defs.Item {
	if item == nil {
		return nil
	}
	cp := *item
	if item.ContextSummary != nil {
		summary := *item.ContextSummary
		cp.ContextSummary = &summary
	}
	if item.Message != nil {
		m := *item.Message
		m.Attachments = append([]defs.Attachment(nil), m.Attachments...)
		cp.Message = &m
	}
	if item.ToolCall != nil {
		tc := *item.ToolCall
		if item.ToolCall.Arguments != nil {
			tc.Arguments = append(json.RawMessage(nil), item.ToolCall.Arguments...)
		}
		cp.ToolCall = &tc
	}
	if item.ToolResult != nil {
		tr := *item.ToolResult
		cp.ToolResult = &tr
	}
	if item.Error != nil {
		e := *item.Error
		cp.Error = &e
	}
	return &cp
}
