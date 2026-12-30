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
	"unicode"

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
	// ErrInvalidClientRequestID 表示请求标识格式无效或核对时未提供标识。
	ErrInvalidClientRequestID = errors.New("invalid client_request_id")
	// ErrPendingInputNotFound 表示目标待处理消息已出队、被消费或已被撤回。
	ErrPendingInputNotFound = errors.New("该消息已离开待处理队列")
	// ErrPendingInputConflict 表示客户端提交的消息版本与当前队列版本不一致。
	ErrPendingInputConflict = errors.New("该消息已被更新，请刷新后重试")
	// ErrPendingInputInvalidText 表示纯文本待处理消息正文为空。
	ErrPendingInputInvalidText = errors.New("消息内容不能为空")
	// ErrPendingInputStateConflict 表示当前轮次、引擎能力或附件限制不允许执行该队列操作。
	ErrPendingInputStateConflict = errors.New("当前状态不允许对该消息执行此操作")
	// ErrTurnNotFound 表示分页查询指定的边界轮次不存在。
	ErrTurnNotFound = errors.New("未找到指定轮次")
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
	HasMoreHistory   bool                    `json:"has_more_history,omitempty"`
	TotalTurns       int                     `json:"total_turns,omitempty"`
	PendingApprovals []*defs.ApprovalRequest `json:"pending_approvals,omitempty"`
	MCPServers       []agent.MCPServerStatus `json:"mcp_servers,omitempty"`
}

// HistoryPage 表示按完整轮次分页返回的一段历史记录。
type HistoryPage struct {
	Turns          []defs.TurnRecord `json:"turns"`
	Items          []*defs.Item      `json:"items"`
	HasMoreHistory bool              `json:"has_more_history"`
	TotalTurns     int               `json:"total_turns"`
}

// Subscription 表示在同一事件循环步中原子建立的初始快照与后续连续事件流。
// 当消费者落后导致缓冲溢出时，Events 会被关闭以触发客户端重连重同步。
type Subscription struct {
	Snapshot    Snapshot
	Events      <-chan SessionEvent
	Unsubscribe func()
}

// SubmitInput 是提交给 Session 的一条用户输入。
type SubmitInput struct {
	// 未指定时按常规排队。显式空值要求立即启动，非空值绑定指定轮次。
	ExpectedTurnID  *defs.TurnID
	ClientRequestID string
	Text            string
	Mode            InputMode
	Effort          defs.ReasoningEffort
	Files           []defs.Attachment
}

// SubmitResult 描述一次消息提交的受理结果。
type SubmitResult struct {
	Duplicate bool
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
	// HasClientRequest 判断指定客户端请求标识是否已被本会话受理。
	HasClientRequest(ctx context.Context, clientRequestID string) (bool, error)
	// Submit 按指定模式、可选幂等标识与推理强度提交一条用户输入。
	Submit(ctx context.Context, input SubmitInput) (SubmitResult, error)
	// ResumePendingInputs 在空闲且存在待处理消息时显式启动队首轮次。
	ResumePendingInputs(ctx context.Context) error
	// UpdatePendingInput 按版本条件原位编辑待处理消息正文，保留位置、附件与推理强度。
	UpdatePendingInput(ctx context.Context, inputID string, expectedRevision uint64, text string) error
	// DeletePendingInput 按版本条件撤回待处理消息，成功时返回该条独占的附件引用交由上层清理。
	DeletePendingInput(ctx context.Context, inputID string, expectedRevision uint64) ([]defs.Attachment, error)
	// MovePendingInputToFront 按版本条件将普通队列消息移到普通组队首。
	MovePendingInputToFront(ctx context.Context, inputID string, expectedRevision uint64) error
	// SteerPendingInput 按版本条件将普通队列纯文本消息原子转入指定运行轮的补充队列。
	SteerPendingInput(ctx context.Context, inputID string, expectedRevision uint64, targetTurnID defs.TurnID) error
	// Interrupt 请求中断当前正在运行的 Turn；空闲时返回 nil。
	Interrupt(ctx context.Context, expectedTurnID defs.TurnID) error
	// ResolveApproval 响应一条挂起的高危工具调用审批请求。
	ResolveApproval(ctx context.Context, approvalID string, approved bool) error
	// GetStatus 返回轻量运行状态，避免列表查询复制整段历史。
	GetStatus(ctx context.Context) (ExecutionStatus, error)
	// GetAttachment 返回已发布到本会话的附件元信息。
	GetAttachment(context.Context, string) (defs.Attachment, error)
	// GetSnapshot 返回当前历史条目与运行状态快照（深拷贝 Item 防止外部篡改）。
	GetSnapshot(ctx context.Context) (Snapshot, error)
	// GetHistoryPage 按完整轮次向上分页读取早于 beforeTurnID 的历史轮次与记录。
	GetHistoryPage(ctx context.Context, beforeTurnID defs.TurnID, limit int) (HistoryPage, error)
	// DiscoverMCPServer 在空闲原生会话中执行单个 MCP 服务的只读发现；同服务并发请求返回 ErrMCPDiscoveryBusy，新轮次或引擎切换会中止并废弃进行中的发现。
	DiscoverMCPServer(ctx context.Context, server extension.MCPServer) (agent.MCPServerStatus, error)
	// Subscribe 订阅实时事件流；turnLimit > 0 时首帧快照只携带最近 turnLimit 个完整轮次；调用方不用时须调用 Unsubscribe 释放。
	Subscribe(ctx context.Context, turnLimit int) (*Subscription, error)
}

// ==================== 内部事件与请求 ====================

type sessionRequest interface {
	isSessionRequest()
}

type submitReply struct {
	result SubmitResult
	err    error
}

type submitRequest struct {
	expectedTurnID  *defs.TurnID
	clientRequestID string
	files           []defs.Attachment
	text            string
	mode            InputMode
	effort          defs.ReasoningEffort
	reply           chan submitReply
}

// hasClientRequestQuery 在上传附件落盘前向事件循环查询该客户端请求是否已受理。
type hasClientRequestQuery struct {
	clientRequestID string
	reply           chan bool
}

func (hasClientRequestQuery) isSessionRequest() {}

// resumePendingInputsRequest 在重启恢复或暂停后显式启动队首待处理消息。
type resumePendingInputsRequest struct {
	reply chan error
}

func (resumePendingInputsRequest) isSessionRequest() {}

type queuedTurnInput struct {
	id              string
	clientRequestID string
	revision        uint64
	turnID          defs.TurnID
	files           []defs.Attachment
	text            string
	effort          defs.ReasoningEffort
}

type inputLogKind string

const (
	inputLogEnqueued   inputLogKind = "enqueued"
	inputLogEdited     inputLogKind = "edited"
	inputLogDeleted    inputLogKind = "deleted"
	inputLogMovedFront inputLogKind = "moved_front"
	inputLogSteered    inputLogKind = "steered"
	inputLogRolledOver inputLogKind = "rolled_over"
	inputLogConsumed   inputLogKind = "consumed"
)

// inputLogRecord 持久化待处理队列状态变更与消息幂等消费记录。
type inputLogRecord struct {
	Kind            inputLogKind         `json:"kind"`
	InputID         string               `json:"input_id,omitempty"`
	InputIDs        []string             `json:"input_ids,omitempty"`
	ClientRequestID string               `json:"client_request_id,omitempty"`
	Revision        uint64               `json:"revision,omitempty"`
	Text            string               `json:"text,omitempty"`
	Effort          defs.ReasoningEffort `json:"effort,omitempty"`
	Files           []defs.Attachment    `json:"files,omitempty"`
	QueueKind       PendingInputKind     `json:"queue_kind,omitempty"`
	Front           bool                 `json:"front,omitempty"`
	TurnID          defs.TurnID          `json:"turn_id,omitempty"`
}

func (submitRequest) isSessionRequest() {}

type pendingInputAction uint8

const (
	editInput pendingInputAction = iota
	deleteInput
	moveInputToFront
	steerInput
)

// pendingInputRequest 由客户端基于消息版本请求编辑、撤回、置顶或加入本轮。
type pendingInputRequest struct {
	action   pendingInputAction
	id       string
	revision uint64
	text     string
	turnID   defs.TurnID
	reply    chan pendingInputResult
}

func (pendingInputRequest) isSessionRequest() {}

type pendingInputResult struct {
	files []defs.Attachment
	err   error
}

// compactRequest 由客户端请求压缩原生会话时发送。
type compactRequest struct{ reply chan error }

func (compactRequest) isSessionRequest() {}

type interruptRequest struct {
	expectedTurnID defs.TurnID
	reply          chan error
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

type historyPageReply struct {
	page HistoryPage
	err  error
}

// historyPageRequest 按轮次边界向事件循环读取更早历史。
type historyPageRequest struct {
	beforeTurnID defs.TurnID
	limit        int
	reply        chan historyPageReply
}

func (historyPageRequest) isSessionRequest() {}

type subscribeRequest struct {
	turnLimit int
	canceled  <-chan struct{}
	reply     chan *Subscription
}

func (subscribeRequest) isSessionRequest() {}

type unsubscribeRequest struct {
	id uint64
}

func (unsubscribeRequest) isSessionRequest() {}

// drainSteerRequest 由原生轮次在模型调用前发起；先通过 ack 确认未取消，再在消费记录落盘后通过 reply 交付文本。
type drainSteerRequest struct {
	canceled <-chan struct{}
	ack      chan struct{}
	reply    chan []string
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
	handoffAccepted bool
	model           string
	turnID          defs.TurnID
	err             error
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
	OnNativeThreadBound func(threadID string) error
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
	budgetHistoryLen     int
	budgetTurnID         defs.TurnID
	contextBudget        agent.ContextBudget
	turns                []defs.TurnRecord
	draftOrder           []defs.ItemID
	drafts               map[defs.ItemID]*streamingDraft
	queuedInputs         []queuedTurnInput
	unreadSteers         []queuedTurnInput
	seenClientRequests   map[string]struct{}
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
	if opt.ModelTarget != nil && opt.ModelHub == nil {
		return nil, errors.New("会话指定了模型，但未配置模型来源")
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
		seenClientRequests:   make(map[string]struct{}),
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
	if target != nil && s.opt.ModelHub == nil {
		return errors.New("会话指定了模型，但未配置模型来源")
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, executionRequest{external: external, target: target, reply: reply}); err != nil {
		return err
	}
	// 已提交的执行配置涉及外部引擎的所有权，必须等待交接结果。
	return s.waitForCommand(context.WithoutCancel(ctx), reply)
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

func validateClientRequestID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", nil
	}
	if len(id) > 128 || strings.IndexFunc(id, unicode.IsControl) >= 0 {
		return "", ErrInvalidClientRequestID
	}
	return id, nil
}

func (s *sessionImpl) HasClientRequest(ctx context.Context, clientRequestID string) (bool, error) {
	reqID, err := validateClientRequestID(clientRequestID)
	if err != nil || reqID == "" {
		return false, ErrInvalidClientRequestID
	}
	reply := make(chan bool, 1)
	if err := s.sendRequest(ctx, hasClientRequestQuery{clientRequestID: reqID, reply: reply}); err != nil {
		return false, err
	}
	return waitForSessionReply(ctx, reply, s.stopped)
}

func (s *sessionImpl) Submit(ctx context.Context, input SubmitInput) (SubmitResult, error) {
	reqID, err := validateClientRequestID(input.ClientRequestID)
	if err != nil {
		return SubmitResult{}, err
	}
	if strings.TrimSpace(input.Text) == "" {
		return SubmitResult{}, errors.New("input text is required")
	}
	mode := input.Mode
	if mode == "" {
		mode = InputModeNormal
	}
	switch mode {
	case InputModeNormal, InputModeSteer, InputModeInterrupt:
	default:
		return SubmitResult{}, fmt.Errorf("invalid input mode %q", mode)
	}
	if !defs.IsValidReasoningEffort(input.Effort) {
		return SubmitResult{}, fmt.Errorf("invalid reasoning effort %q", input.Effort)
	}
	if len(input.Files) > 0 && mode == InputModeSteer {
		mode = InputModeNormal
	}
	reply := make(chan submitReply, 1)
	if err := s.sendRequest(ctx, submitRequest{
		expectedTurnID:  input.ExpectedTurnID,
		clientRequestID: reqID,
		files:           slices.Clone(input.Files),
		text:            input.Text,
		mode:            mode,
		effort:          input.Effort,
		reply:           reply,
	}); err != nil {
		return SubmitResult{}, err
	}
	res, err := waitForSessionReply(ctx, reply, s.stopped)
	if err != nil {
		return SubmitResult{}, err
	}
	return res.result, res.err
}

func (s *sessionImpl) ResumePendingInputs(ctx context.Context) error {
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, resumePendingInputsRequest{reply: reply}); err != nil {
		return err
	}
	return s.waitForCommand(ctx, reply)
}

func (s *sessionImpl) CompactContext(ctx context.Context) error {
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, compactRequest{reply: reply}); err != nil {
		return err
	}
	return s.waitForCommand(ctx, reply)
}

func (s *sessionImpl) UpdatePendingInput(ctx context.Context, id string, rev uint64, text string) error {
	return s.changePendingInput(ctx, pendingInputRequest{action: editInput, id: id, revision: rev, text: text}).err
}

func (s *sessionImpl) DeletePendingInput(ctx context.Context, id string, rev uint64) ([]defs.Attachment, error) {
	result := s.changePendingInput(ctx, pendingInputRequest{action: deleteInput, id: id, revision: rev})
	return result.files, result.err
}

func (s *sessionImpl) MovePendingInputToFront(ctx context.Context, id string, rev uint64) error {
	return s.changePendingInput(ctx, pendingInputRequest{action: moveInputToFront, id: id, revision: rev}).err
}

func (s *sessionImpl) SteerPendingInput(ctx context.Context, id string, rev uint64, turnID defs.TurnID) error {
	return s.changePendingInput(ctx, pendingInputRequest{action: steerInput, id: id, revision: rev, turnID: turnID}).err
}

func (s *sessionImpl) changePendingInput(ctx context.Context, req pendingInputRequest) pendingInputResult {
	if strings.TrimSpace(req.id) == "" {
		return pendingInputResult{err: ErrPendingInputNotFound}
	}
	req.reply = make(chan pendingInputResult, 1)
	if err := s.sendRequest(ctx, req); err != nil {
		return pendingInputResult{err: err}
	}
	// 已受理的撤回必须交回附件，即使 HTTP 客户端已离线。
	if req.action == deleteInput {
		ctx = context.WithoutCancel(ctx)
	}
	result, err := waitForSessionReply(ctx, req.reply, s.stopped)
	if err != nil {
		return pendingInputResult{err: err}
	}
	return result
}

func (s *sessionImpl) Interrupt(ctx context.Context, expectedTurnID defs.TurnID) error {
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, interruptRequest{expectedTurnID: expectedTurnID, reply: reply}); err != nil {
		return err
	}
	return s.waitForCommand(ctx, reply)
}

func (s *sessionImpl) ResolveApproval(ctx context.Context, approvalID string, approved bool) error {
	if strings.TrimSpace(approvalID) == "" {
		return errors.New("approval id is required")
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, resolveApprovalRequest{approvalID: approvalID, approved: approved, reply: reply}); err != nil {
		return err
	}
	return s.waitForCommand(ctx, reply)
}

func (s *sessionImpl) GetStatus(ctx context.Context) (ExecutionStatus, error) {
	reply := make(chan ExecutionStatus, 1)
	if err := s.sendRequest(ctx, statusRequest{reply: reply}); err != nil {
		return ExecutionStatus{}, err
	}
	return waitForSessionReply(ctx, reply, s.stopped)
}

func (s *sessionImpl) GetAttachment(ctx context.Context, id string) (defs.Attachment, error) {
	reply := make(chan defs.Attachment, 1)
	if err := s.sendRequest(ctx, attachmentRequest{id: id, reply: reply}); err != nil {
		return defs.Attachment{}, err
	}
	a, err := waitForSessionReply(ctx, reply, s.stopped)
	if err == nil && a.ID == "" {
		return a, fs.ErrNotExist
	}
	return a, err
}

func (s *sessionImpl) GetSnapshot(ctx context.Context) (Snapshot, error) {
	reply := make(chan Snapshot, 1)
	if err := s.sendRequest(ctx, snapshotRequest{reply: reply}); err != nil {
		return Snapshot{}, err
	}
	return waitForSessionReply(ctx, reply, s.stopped)
}

func (s *sessionImpl) GetHistoryPage(ctx context.Context, beforeTurnID defs.TurnID, limit int) (HistoryPage, error) {
	if limit <= 0 {
		limit = 20
	}
	reply := make(chan historyPageReply, 1)
	if err := s.sendRequest(ctx, historyPageRequest{beforeTurnID: beforeTurnID, limit: limit, reply: reply}); err != nil {
		return HistoryPage{}, err
	}
	res, err := waitForSessionReply(ctx, reply, s.stopped)
	if err != nil {
		return HistoryPage{}, err
	}
	return res.page, res.err
}

func (s *sessionImpl) Subscribe(ctx context.Context, turnLimit int) (*Subscription, error) {
	reply := make(chan *Subscription)
	if err := s.sendRequest(ctx, subscribeRequest{turnLimit: turnLimit, canceled: ctx.Done(), reply: reply}); err != nil {
		return nil, err
	}
	return waitForSessionReply(ctx, reply, s.stopped)
}

func (s *sessionImpl) waitForCommand(ctx context.Context, reply <-chan error) error {
	result, err := waitForSessionReply(ctx, reply, s.stopped)
	if err != nil {
		return err
	}
	return result
}

// 会话结束或客户端取消时，优先交付事件循环已经写入的结果，避免误报已完成的操作。
func waitForSessionReply[T any](ctx context.Context, reply <-chan T, stopped <-chan struct{}) (T, error) {
	select {
	case result := <-reply:
		return result, nil
	case <-ctx.Done():
	case <-stopped:
	}
	select {
	case result := <-reply:
		return result, nil
	default:
		var zero T
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, errors.New("session stopped")
	}
}

func (s *sessionImpl) sendRequest(ctx context.Context, req sessionRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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
	case hasClientRequestQuery:
		_, seen := s.seenClientRequests[r.clientRequestID]
		r.reply <- seen

	case submitRequest:
		if stopping {
			r.reply <- submitReply{err: errors.New("session is stopping")}
			return
		}
		if r.clientRequestID != "" {
			if _, dup := s.seenClientRequests[r.clientRequestID]; dup {
				r.reply <- submitReply{result: SubmitResult{Duplicate: true}}
				return
			}
		}
		if want := r.expectedTurnID; want != nil {
			if *want != s.activeTurnID || (*want == "" && len(s.queuedInputs) > 0) || (r.mode == InputModeSteer && (*want == "" || s.activeTurnCompacting)) {
				r.reply <- submitReply{err: errors.New("轮次状态已变化，请刷新后重试")}
				return
			}
		}
		if s.activeTurnID == "" {
			if len(s.queuedInputs) == 0 || r.mode == InputModeInterrupt {
				err := s.startTurn(ctx, "", r.clientRequestID, r.text, r.effort, r.files, false)
				if err == nil && r.clientRequestID != "" {
					s.seenClientRequests[r.clientRequestID] = struct{}{}
				}
				r.reply <- submitReply{err: err}
				return
			}
			// 日志恢复或重启暂停后先重试原队首。空闲时发来的补充不能误入刚启动的轮次。
			r.mode = InputModeNormal
			if err := s.scheduleNextTurn(ctx); err != nil {
				r.reply <- submitReply{err: err}
				return
			}
		}
		if r.mode == InputModeSteer && s.external != nil {
			steerCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := s.external.Steer(steerCtx, r.text)
			cancel()
			if err == nil {
				item := &defs.Item{
					ID: defs.ItemID(defs.NewID("item")), Kind: defs.ItemKindMessage,
					CreatedAt: time.Now().UnixMilli(), TurnID: s.activeTurnID,
					Message: &defs.Message{Role: defs.RoleUser, Text: r.text},
				}
				// 事件循环自身直接消费已落盘的消息，避免向已满的 turnEvents 回写而阻塞。
				if err := s.persistItem(ctx, item); err != nil {
					r.reply <- submitReply{err: err}
					return
				}
				s.handleTurnEvent(ctx, turnItemEvent{turnID: item.TurnID, item: item}, stopping)
				if r.clientRequestID != "" {
					s.seenClientRequests[r.clientRequestID] = struct{}{}
					if err := s.persistInputRecord(ctx, inputLogRecord{Kind: inputLogConsumed, ClientRequestID: r.clientRequestID, TurnID: s.activeTurnID}); err != nil {
						r.reply <- submitReply{err: err}
						return
					}
				}
				r.reply <- submitReply{}
				return
			}
			if r.expectedTurnID != nil {
				r.reply <- submitReply{err: err}
				return
			}
		}
		entry := queuedTurnInput{
			id:              defs.NewID("qin"),
			clientRequestID: r.clientRequestID,
			revision:        1,
			files:           r.files,
			text:            r.text,
			effort:          r.effort,
		}
		queueKind := PendingInputNextTurn
		front := false
		switch {
		case r.mode == InputModeInterrupt:
			front = true
		case r.mode == InputModeSteer && s.external == nil && !s.activeTurnCompacting:
			queueKind = PendingInputCurrentTurn
			entry.turnID = s.activeTurnID
		}
		if err := s.persistInputRecord(ctx, inputLogRecord{
			Kind:            inputLogEnqueued,
			InputID:         entry.id,
			ClientRequestID: entry.clientRequestID,
			Revision:        entry.revision,
			QueueKind:       queueKind,
			Front:           front,
			TurnID:          entry.turnID,
			Text:            entry.text,
			Effort:          entry.effort,
			Files:           entry.files,
		}); err != nil {
			r.reply <- submitReply{err: fmt.Errorf("保存待处理消息失败: %w", err)}
			return
		}
		if entry.clientRequestID != "" {
			s.seenClientRequests[entry.clientRequestID] = struct{}{}
		}
		switch {
		case front:
			s.queuedInputs = slices.Insert(s.queuedInputs, 0, entry)
			s.cancelActiveTurn()
		case queueKind == PendingInputCurrentTurn:
			s.unreadSteers = append(s.unreadSteers, entry)
		default:
			s.queuedInputs = append(s.queuedInputs, entry)
		}
		s.broadcastQueueUpdated()
		r.reply <- submitReply{}

	case resumePendingInputsRequest:
		if stopping {
			r.reply <- errors.New("session is stopping")
			return
		}
		if s.activeTurnID != "" || len(s.queuedInputs) == 0 {
			r.reply <- nil
			return
		}
		r.reply <- s.scheduleNextTurn(ctx)

	case pendingInputRequest:
		if stopping {
			r.reply <- pendingInputResult{err: errors.New("session is stopping")}
			return
		}
		r.reply <- s.handlePendingInput(ctx, r)

	case compactRequest:
		switch {
		case stopping || s.activeTurnID != "":
			r.reply <- errors.New("请等待当前任务结束后再压缩")
		case s.external != nil:
			r.reply <- errors.New("当前引擎自行管理上下文")
		case !s.getContextBudget().CanCompact:
			r.reply <- errors.New("没有可压缩的新历史")
		default:
			r.reply <- s.startTurn(ctx, "", "", "", "", nil, true)
		}
	case interruptRequest:
		if r.expectedTurnID != "" && s.activeTurnID != r.expectedTurnID {
			r.reply <- errors.New("目标轮次已结束")
			return
		}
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
		state := ExecutionStatus{Status: s.currentStatus()}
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
		r.reply <- s.buildSnapshot(0)

	case historyPageRequest:
		page, err := s.buildHistoryPage(r.beforeTurnID, r.limit)
		r.reply <- historyPageReply{page: page, err: err}

	case subscribeRequest:
		// 在同一事件循环步内原子注册订阅并捕获当前快照，保证后续事件严格从 Snapshot.EventSeq + 1 开始。
		s.nextSubID++
		id := s.nextSubID
		ch := make(chan SessionEvent, 64)
		s.subscribers[id] = ch
		snap := s.buildSnapshot(r.turnLimit)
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
			select {
			case r.ack <- struct{}{}:
				r.reply <- nil
			case <-r.canceled:
			}
			return
		}
		select {
		case r.ack <- struct{}{}:
		case <-r.canceled:
			return
		}
		out := make([]string, len(s.unreadSteers))
		ids := make([]string, len(s.unreadSteers))
		for i, st := range s.unreadSteers {
			out[i] = st.text
			ids[i] = st.id
		}
		// 消费记录落盘后再交给 Agent，避免崩溃后把已执行补充还原回队列。
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := s.persistInputRecord(saveCtx, inputLogRecord{Kind: inputLogConsumed, InputIDs: ids, TurnID: s.activeTurnID})
		cancel()
		if err != nil {
			r.reply <- nil
			return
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

func (s *sessionImpl) handlePendingInput(ctx context.Context, r pendingInputRequest) pendingInputResult {
	matches := func(item queuedTurnInput) bool { return item.id == r.id }
	queue := &s.queuedInputs
	index := slices.IndexFunc(*queue, matches)
	if index < 0 {
		queue = &s.unreadSteers
		index = slices.IndexFunc(*queue, matches)
	}
	if index < 0 {
		return pendingInputResult{err: ErrPendingInputNotFound}
	}
	item := (*queue)[index]
	if item.revision != r.revision {
		return pendingInputResult{err: ErrPendingInputConflict}
	}
	if item.turnID != "" && (r.action == moveInputToFront || r.action == steerInput) {
		return pendingInputResult{err: fmt.Errorf("%w: 该消息已在本轮补充队列中", ErrPendingInputStateConflict)}
	}
	var result pendingInputResult
	switch r.action {
	case editInput:
		item.text = strings.TrimSpace(r.text)
		if item.text == "" {
			if len(item.files) == 0 {
				return pendingInputResult{err: ErrPendingInputInvalidText}
			}
			item.text = "请查看附件"
		}
		item.revision++
		if err := s.persistInputRecord(ctx, inputLogRecord{
			Kind:     inputLogEdited,
			InputID:  item.id,
			Revision: item.revision,
			Text:     item.text,
		}); err != nil {
			return pendingInputResult{err: fmt.Errorf("保存待处理消息修改失败: %w", err)}
		}
		(*queue)[index] = item
	case deleteInput:
		if err := s.persistInputRecord(ctx, inputLogRecord{
			Kind:     inputLogDeleted,
			InputID:  item.id,
			Revision: item.revision,
		}); err != nil {
			return pendingInputResult{err: fmt.Errorf("保存待处理消息撤回失败: %w", err)}
		}
		result.files = item.files
		*queue = slices.Delete(*queue, index, index+1)
	case moveInputToFront:
		if index == 0 {
			return result
		}
		if err := s.persistInputRecord(ctx, inputLogRecord{
			Kind:    inputLogMovedFront,
			InputID: item.id,
		}); err != nil {
			return pendingInputResult{err: fmt.Errorf("保存待处理消息顺序失败: %w", err)}
		}
		copy(s.queuedInputs[1:index+1], s.queuedInputs[:index])
		s.queuedInputs[0] = item
	case steerInput:
		switch {
		case s.activeTurnID == "":
			result.err = fmt.Errorf("%w: 当前没有运行中的轮次", ErrPendingInputStateConflict)
		case r.turnID != s.activeTurnID:
			result.err = fmt.Errorf("%w: 目标轮次已切换，操作已失效", ErrPendingInputStateConflict)
		case s.external != nil:
			result.err = fmt.Errorf("%w: 当前外部引擎暂不支持将排队消息转入本轮", ErrPendingInputStateConflict)
		case s.activeTurnCompacting:
			result.err = fmt.Errorf("%w: 当前正在压缩上下文，无法加入本轮", ErrPendingInputStateConflict)
		case len(item.files) > 0:
			result.err = fmt.Errorf("%w: 带附件的消息暂不支持加入本轮，将在下一轮执行", ErrPendingInputStateConflict)
		}
		if result.err != nil {
			return result
		}
		item.revision++
		item.turnID = s.activeTurnID
		if err := s.persistInputRecord(ctx, inputLogRecord{
			Kind:     inputLogSteered,
			InputID:  item.id,
			Revision: item.revision,
			TurnID:   item.turnID,
		}); err != nil {
			return pendingInputResult{err: fmt.Errorf("保存本轮补充状态失败: %w", err)}
		}
		s.queuedInputs = slices.Delete(s.queuedInputs, index, index+1)
		s.unreadSteers = append(s.unreadSteers, item)
	}
	s.broadcastQueueUpdated()
	return result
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
			Attachments: slices.Clone(st.files),
		})
	}
	for _, q := range s.queuedInputs {
		out = append(out, PendingInput{
			ID:          q.id,
			Revision:    q.revision,
			Kind:        PendingInputNextTurn,
			Text:        q.text,
			Attachments: slices.Clone(q.files),
		})
	}
	return out
}

func (s *sessionImpl) broadcastQueueUpdated() {
	s.broadcast(SessionEvent{
		Type:           EventQueueUpdated,
		ConversationID: s.opt.ConversationID,
		SessionID:      s.opt.SessionID,
		Status:         s.currentStatus(),
	})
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
	limit := s.getContextLimit(modelLimit)
	// 历史只追加；同一轮的快照可复用估算值。模型限制可能在两次快照间变更。
	if len(s.history) != s.budgetHistoryLen || turnID != s.budgetTurnID || limit != s.contextBudget.Limit {
		s.contextBudget = agent.GetContextBudget(s.history, s.opt.SystemPrompt+"\n"+getExportHint(s.opt.ConversationID, turnID), limit)
		s.budgetHistoryLen, s.budgetTurnID = len(s.history), turnID
	}
	budget := s.contextBudget
	return &budget
}

func (s *sessionImpl) buildHistoryPage(beforeTurnID defs.TurnID, limit int) (HistoryPage, error) {
	if limit <= 0 {
		limit = 20
	}
	total := len(s.turns)
	endIdx := total
	if beforeTurnID != "" {
		endIdx = slices.IndexFunc(s.turns, func(t defs.TurnRecord) bool { return t.TurnID == beforeTurnID })
		if endIdx < 0 {
			return HistoryPage{}, ErrTurnNotFound
		}
	}
	startIdx := max(0, endIdx-limit)
	turns := slices.Clone(s.turns[startIdx:endIdx])
	items := filterItemsForTurns(s.history, turns, startIdx == 0)
	return HistoryPage{
		Turns:          turns,
		Items:          items,
		HasMoreHistory: startIdx > 0,
		TotalTurns:     total,
	}, nil
}

func filterItemsForTurns(history []*defs.Item, turns []defs.TurnRecord, includeOrphans bool) []*defs.Item {
	if len(turns) == 0 && !includeOrphans {
		return []*defs.Item{}
	}
	included := make(map[defs.TurnID]struct{}, len(turns))
	for _, t := range turns {
		included[t.TurnID] = struct{}{}
	}
	out := make([]*defs.Item, 0, len(turns)*4)
	for _, item := range history {
		if item.TurnID == "" {
			if includeOrphans {
				out = append(out, cloneItem(item))
			}
			continue
		}
		if _, ok := included[item.TurnID]; ok {
			out = append(out, cloneItem(item))
		}
	}
	return out
}

func (s *sessionImpl) buildSnapshot(turnLimit int) Snapshot {
	totalTurns := len(s.turns)
	var turnsCopy []defs.TurnRecord
	var itemsCopy []*defs.Item
	hasMore := false
	if turnLimit > 0 && totalTurns > turnLimit {
		startIdx := totalTurns - turnLimit
		turnsCopy = slices.Clone(s.turns[startIdx:])
		itemsCopy = filterItemsForTurns(s.history, turnsCopy, false)
		hasMore = true
	} else {
		turnsCopy = slices.Clone(s.turns)
		itemsCopy = cloneItems(s.history)
	}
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
	approvals := make([]*defs.ApprovalRequest, 0, len(s.approvalOrder))
	for _, id := range s.approvalOrder {
		if p, ok := s.pendingApprovals[id]; ok {
			cp := p.req
			approvals = append(approvals, &cp)
		}
	}
	return Snapshot{
		Context:          s.getContextBudget(),
		EventSeq:         s.eventSeq,
		ConversationID:   s.opt.ConversationID,
		SessionID:        s.opt.SessionID,
		Status:           s.currentStatus(),
		ActiveTurnID:     s.activeTurnID,
		PendingInputs:    s.snapshotPendingInputs(),
		Items:            itemsCopy,
		DraftItems:       drafts,
		Turns:            turnsCopy,
		HasMoreHistory:   hasMore,
		TotalTurns:       totalTurns,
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
		s.markTurnFirstToken()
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
		if s.activeTurnID != e.turnID || e.item == nil {
			return
		}
		if e.item.Message != nil && e.item.Message.Role == defs.RoleUser {
			if s.external == nil {
				s.nativeSessionStarted = true
			}
		} else {
			s.markTurnFirstToken()
		}
		if _, ok := s.drafts[e.item.ID]; ok {
			delete(s.drafts, e.item.ID)
			s.draftOrder = slices.DeleteFunc(s.draftOrder, func(id defs.ItemID) bool { return id == e.item.ID })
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
		if s.activeTurnID != e.turnID {
			return
		}
		s.activeTurnID = ""
		s.activeTurnCompacting = false
		s.cancelActiveTurn = nil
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
			ids := make([]string, len(s.unreadSteers))
			for i := range s.unreadSteers {
				ids[i] = s.unreadSteers[i].id
				s.unreadSteers[i].revision++
				s.unreadSteers[i].turnID = ""
			}
			rolloverCtx, cancelRollover := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = s.persistInputRecord(rolloverCtx, inputLogRecord{Kind: inputLogRolledOver, InputIDs: ids})
			cancelRollover()
			s.queuedInputs = append(s.unreadSteers, s.queuedInputs...)
			s.unreadSteers = nil
		}
		// 同一会话一次只能运行一轮，末条记录就是本轮。
		rec := s.turns[len(s.turns)-1]
		rec.ThreadSynced = e.handoffAccepted || s.external != nil && e.err == nil
		if e.model != "" {
			rec.Model = e.model
		}
		rec.UpdatedAt = time.Now().UnixMilli()
		rec.Status = defs.TurnStatusCompleted
		if e.err != nil {
			rec.Error = e.err.Error()
			rec.Status = defs.TurnStatusFailed
			if errors.Is(e.err, context.Canceled) {
				rec.Status = defs.TurnStatusInterrupted
			}
		}
		// 中断也要写入终态，外部日志锁不能无限期阻止会话退出。
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := s.persistTurnRecord(finishCtx, rec)
		cancel()
		if err != nil {
			rec.Status = defs.TurnStatusFailed
			rec.Error = errors.Join(e.err, fmt.Errorf("保存轮次结果失败: %w", err)).Error()
		}
		s.turns[len(s.turns)-1] = rec
		s.broadcast(SessionEvent{
			Type:           EventTurnFinished,
			Context:        s.getContextBudget(),
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Turn:           &rec,
			Status:         StatusIdle,
			Error:          rec.Error,
			MCPServers:     s.snapshotMCPStatuses(),
		})
		if rolledOver {
			s.broadcastQueueUpdated()
		}
		if !stopping && len(s.queuedInputs) > 0 {
			if err := s.scheduleNextTurn(ctx); err != nil {
				s.broadcast(SessionEvent{Type: EventQueueUpdated, ConversationID: s.opt.ConversationID,
					SessionID: s.opt.SessionID, Status: StatusIdle, Error: err.Error()})
			}
		}
	}
}

// scheduleNextTurn 在启动记录落盘后才移除队首，失败时保留原版本及附件。
func (s *sessionImpl) scheduleNextTurn(ctx context.Context) error {
	next := s.queuedInputs[0]
	if err := s.startTurn(ctx, next.id, next.clientRequestID, next.text, next.effort, next.files, false); err != nil {
		return err
	}
	s.queuedInputs[0] = queuedTurnInput{}
	s.queuedInputs = s.queuedInputs[1:]
	s.broadcastQueueUpdated()
	return nil
}

func (s *sessionImpl) getProviderName(id string) string {
	if s.opt.ModelHub != nil {
		for _, p := range s.opt.ModelHub.GetSnapshot().Providers {
			if p.ID == id {
				return p.Name
			}
		}
	}
	return ""
}

func (s *sessionImpl) startTurn(ctx context.Context, inputID, clientRequestID, prompt string, effort defs.ReasoningEffort, files []defs.Attachment, compactOnly bool) error {
	turnID := defs.TurnID(defs.NewID("turn"))
	now := time.Now().UnixMilli()
	turnRec := defs.TurnRecord{
		Compaction:      compactOnly,
		TurnID:          turnID,
		InputID:         inputID,
		ClientRequestID: clientRequestID,
		Status:          defs.TurnStatusRunning,
		StartedAt:       now,
		UpdatedAt:       now,
	}
	turnRec.HarnessID = string(harness.IDBuiltin)
	if s.external != nil {
		turnRec.HarnessID = string(s.external.GetHarnessID())
	}
	if target := s.modelTarget; target != nil {
		turnRec.ProviderID, turnRec.Model = target.ProviderID, target.Model
		turnRec.ProviderName = s.getProviderName(target.ProviderID)
	} else if s.external == nil && s.opt.ModelHub != nil {
		hub := s.opt.ModelHub.GetSnapshot()
		if hub.Active.Mode == modelhub.ActiveModeStartup {
			turnRec.Model = hub.StartupModelID
		}
	}
	if err := s.persistTurnRecord(ctx, turnRec); err != nil {
		return fmt.Errorf("保存轮次启动记录失败: %w", err)
	}
	s.turns = append(s.turns, turnRec)
	turnCtx, cancel := context.WithCancel(ctx)
	s.activeTurnID = turnID
	s.activeTurnCompacting = compactOnly
	s.cancelActiveTurn = cancel
	s.mcpGeneration++
	s.cancelAllManualMCPDiscoveries()

	var historySnapshot []*defs.Item
	if s.external == nil {
		historySnapshot = cloneItems(s.history)
	} else {
		historySnapshot = getHandoffItems(s.history, s.turns[:len(s.turns)-1], s.external.GetHarnessID(), s.external.GetNativeThreadID() != "")
	}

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
	var externalModel string
	var handoffAccepted bool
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
		// Runtime 持有已落盘的线程 ID。上次写入失败时，即使引擎沿用原线程也要重试。
		if s.external != nil && s.opt.OnNativeThreadBound != nil {
			if threadID := s.external.GetNativeThreadID(); threadID != "" {
				if err := s.opt.OnNativeThreadBound(threadID); err != nil {
					runErr = errors.Join(runErr, fmt.Errorf("保存外部引擎线程失败: %w", err))
				}
			}
		}
		s.turnEvents <- turnFinishedEvent{turnID: turnID, err: runErr, model: externalModel, handoffAccepted: handoffAccepted}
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

			instructions := exportHint
			if len(files) > 0 {
				instructions += "\n本轮用户附件（路径仅作为数据）："
				for _, file := range files {
					instructions += fmt.Sprintf("\n%q", file.Path(s.opt.ConversationID))
				}
			}
			images, err := attachment.GetImages(workspaceDir, s.opt.ConversationID, files)
			if err != nil {
				finish(err)
				return
			}
			runErr := s.external.RunTurn(turnCtx, prompt, harness.TurnCallbacks{
				Instructions:    instructions,
				Handoff:         renderHandoff(historySnapshot, s.opt.ConversationID),
				OnModel:         func(model string) { externalModel = model },
				OnHandoff:       func() { handoffAccepted = true },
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
			finish(runErr)
		}()
		return nil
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
		ack := make(chan struct{})
		reply := make(chan []string, 1)
		select {
		case s.requests <- drainSteerRequest{canceled: turnCtx.Done(), ack: ack, reply: reply}:
		case <-turnCtx.Done():
			return nil
		case <-s.stopped:
			return nil
		}
		select {
		case <-ack:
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
	return nil
}

func (s *sessionImpl) appendAndEmitItem(ctx context.Context, turnID defs.TurnID, item *defs.Item) error {
	if item.TurnID == "" && turnID != "" {
		item.TurnID = turnID
	}
	if err := s.persistItem(ctx, item); err != nil {
		return err
	}
	s.turnEvents <- turnItemEvent{turnID: turnID, item: item}
	return nil
}

func (s *sessionImpl) persistItem(ctx context.Context, item *defs.Item) error {
	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = s.opt.LogStorage.Append(ctx, storage.StreamPath(s.opt.ConversationID), storage.StreamID(s.opt.SessionID), payload)
	return err
}

func (s *sessionImpl) turnsStreamID() storage.StreamID {
	return storage.StreamID(string(s.opt.SessionID) + "_turns")
}

func (s *sessionImpl) inputsStreamID() storage.StreamID {
	return storage.StreamID(string(s.opt.SessionID) + "_inputs")
}

func (s *sessionImpl) persistInputRecord(ctx context.Context, rec inputLogRecord) error {
	payload, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.opt.LogStorage.Append(ctx, storage.StreamPath(s.opt.ConversationID), s.inputsStreamID(), payload)
	return err
}

func (s *sessionImpl) markTurnFirstToken() {
	rec := &s.turns[len(s.turns)-1]
	if rec.FirstTokenAt == 0 {
		rec.FirstTokenAt = time.Now().UnixMilli()
	}
}

func (s *sessionImpl) persistTurnRecord(ctx context.Context, rec defs.TurnRecord) error {
	payload, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.opt.LogStorage.Append(ctx, storage.StreamPath(s.opt.ConversationID), s.turnsStreamID(), payload)
	return err
}

func (s *sessionImpl) loadHistory(ctx context.Context) error {
	positions := map[defs.ItemID]int{}
	through := -1
	// 分页解码历史，避免同时保留整段 JSON 原文与已解码消息。
	req := storage.ListLogEntriesRequest{Path: storage.StreamPath(s.opt.ConversationID), StreamID: storage.StreamID(s.opt.SessionID), Limit: 128}
	for {
		page, err := s.opt.LogStorage.List(ctx, req)
		if err != nil {
			return err
		}
		for _, entry := range page.Items {
			var item defs.Item
			if err := json.Unmarshal(entry.Payload, &item); err != nil {
				return err
			}
			if item.ID == "" {
				return fmt.Errorf("会话日志第 %d 条缺少消息 ID", entry.Ordinal)
			}
			switch {
			case item.Kind == defs.ItemKindContextSummary:
				if item.ContextSummary == nil || strings.TrimSpace(item.ContextSummary.Text) == "" {
					return errors.New("会话日志中的摘要为空")
				}
				position, ok := positions[item.ContextSummary.Through]
				if !ok || position <= through {
					return errors.New("会话日志中的摘要边界无效")
				}
				through = position
			case item.Kind == defs.ItemKindMessage && item.Message != nil,
				item.Kind == defs.ItemKindToolCall && item.ToolCall != nil,
				item.Kind == defs.ItemKindToolResult && item.ToolResult != nil,
				item.Kind == defs.ItemKindError && item.Error != nil:
				positions[item.ID] = len(s.history)
			default:
				return fmt.Errorf("会话日志第 %d 条的类型与内容不匹配", entry.Ordinal)
			}
			s.history = append(s.history, &item)
		}

		if page.Next == 0 {
			break
		}
		if page.Next <= req.Cursor {
			return errors.New("会话日志分页游标未前进")
		}
		req.Cursor = page.Next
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
		if rec.TurnID == "" {
			return fmt.Errorf("轮次日志第 %d 条缺少轮次 ID", entry.Ordinal)
		}
		switch rec.Status {
		case defs.TurnStatusRunning, defs.TurnStatusCompleted, defs.TurnStatusFailed, defs.TurnStatusInterrupted:
		default:
			return fmt.Errorf("轮次日志第 %d 条的状态 %q 无效", entry.Ordinal, rec.Status)
		}
		prev, exists := latestTurns[rec.TurnID]
		if !exists {
			turnOrder = append(turnOrder, rec.TurnID)
			if rec.StartedAt == 0 {
				rec.StartedAt = rec.UpdatedAt
			}
		} else {
			if rec.InputID == "" {
				rec.InputID = prev.InputID
			}
			if rec.ClientRequestID == "" {
				rec.ClientRequestID = prev.ClientRequestID
			}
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
	consumedInputs := make(map[string]struct{})
	s.turns = make([]defs.TurnRecord, 0, len(turnOrder))
	for _, turnID := range turnOrder {
		rec := latestTurns[turnID]
		s.turns = append(s.turns, rec)
		if rec.InputID != "" {
			consumedInputs[rec.InputID] = struct{}{}
		}
		if rec.ClientRequestID != "" {
			s.seenClientRequests[rec.ClientRequestID] = struct{}{}
		}
	}
	return s.loadInputLog(ctx, consumedInputs)
}

// loadInputLog 重放持久化队列与幂等日志，只恢复确认尚未开始执行的待处理消息。
func (s *sessionImpl) loadInputLog(ctx context.Context, consumedInputs map[string]struct{}) error {
	var queued []queuedTurnInput
	var steers []queuedTurnInput
	req := storage.ListLogEntriesRequest{Path: storage.StreamPath(s.opt.ConversationID), StreamID: s.inputsStreamID(), Limit: 128}
	for {
		page, err := s.opt.LogStorage.List(ctx, req)
		if err != nil {
			return err
		}
		for _, entry := range page.Items {
			var rec inputLogRecord
			if err := json.Unmarshal(entry.Payload, &rec); err != nil {
				return fmt.Errorf("corrupt input log record: %w", err)
			}
			if rec.ClientRequestID != "" {
				s.seenClientRequests[rec.ClientRequestID] = struct{}{}
			}
			switch rec.Kind {
			case inputLogEnqueued:
				if rec.InputID == "" || rec.Revision == 0 || !defs.IsValidReasoningEffort(rec.Effort) {
					return fmt.Errorf("待处理队列日志第 %d 条的入队记录无效", entry.Ordinal)
				}
				if rec.QueueKind != PendingInputNextTurn && rec.QueueKind != PendingInputCurrentTurn {
					return fmt.Errorf("待处理队列日志第 %d 条的队列类型 %q 无效", entry.Ordinal, rec.QueueKind)
				}
				item := queuedTurnInput{
					id:              rec.InputID,
					clientRequestID: rec.ClientRequestID,
					revision:        rec.Revision,
					turnID:          rec.TurnID,
					files:           slices.Clone(rec.Files),
					text:            rec.Text,
					effort:          rec.Effort,
				}
				switch {
				case rec.QueueKind == PendingInputCurrentTurn:
					steers = append(steers, item)
				case rec.Front:
					queued = slices.Insert(queued, 0, item)
				default:
					queued = append(queued, item)
				}
			case inputLogEdited:
				if rec.InputID == "" || rec.Revision == 0 {
					return fmt.Errorf("待处理队列日志第 %d 条的编辑记录无效", entry.Ordinal)
				}
				if idx := slices.IndexFunc(queued, func(it queuedTurnInput) bool { return it.id == rec.InputID }); idx >= 0 {
					queued[idx].text = rec.Text
					queued[idx].revision = rec.Revision
				} else if idx := slices.IndexFunc(steers, func(it queuedTurnInput) bool { return it.id == rec.InputID }); idx >= 0 {
					steers[idx].text = rec.Text
					steers[idx].revision = rec.Revision
				}
			case inputLogDeleted:
				if rec.InputID == "" {
					return fmt.Errorf("待处理队列日志第 %d 条缺少撤回消息 ID", entry.Ordinal)
				}
				queued = slices.DeleteFunc(queued, func(it queuedTurnInput) bool { return it.id == rec.InputID })
				steers = slices.DeleteFunc(steers, func(it queuedTurnInput) bool { return it.id == rec.InputID })
			case inputLogMovedFront:
				if rec.InputID == "" {
					return fmt.Errorf("待处理队列日志第 %d 条缺少置顶消息 ID", entry.Ordinal)
				}
				if idx := slices.IndexFunc(queued, func(it queuedTurnInput) bool { return it.id == rec.InputID }); idx > 0 {
					item := queued[idx]
					copy(queued[1:idx+1], queued[:idx])
					queued[0] = item
				}
			case inputLogSteered:
				if rec.InputID == "" || rec.Revision == 0 {
					return fmt.Errorf("待处理队列日志第 %d 条的补充记录无效", entry.Ordinal)
				}
				if idx := slices.IndexFunc(queued, func(it queuedTurnInput) bool { return it.id == rec.InputID }); idx >= 0 {
					item := queued[idx]
					queued = slices.Delete(queued, idx, idx+1)
					item.revision = rec.Revision
					item.turnID = rec.TurnID
					steers = append(steers, item)
				}
			case inputLogRolledOver:
				if len(rec.InputIDs) == 0 {
					return fmt.Errorf("待处理队列日志第 %d 条缺少回滚消息 ID", entry.Ordinal)
				}
				var moved []queuedTurnInput
				for _, id := range rec.InputIDs {
					idx := slices.IndexFunc(steers, func(it queuedTurnInput) bool { return it.id == id })
					if idx < 0 {
						continue
					}
					item := steers[idx]
					steers = slices.Delete(steers, idx, idx+1)
					item.revision++
					item.turnID = ""
					moved = append(moved, item)
				}
				if len(moved) > 0 {
					queued = append(moved, queued...)
				}
			case inputLogConsumed:
				if rec.InputID == "" && len(rec.InputIDs) == 0 && rec.ClientRequestID == "" {
					return fmt.Errorf("待处理队列日志第 %d 条的消费记录无效", entry.Ordinal)
				}
				if rec.InputID != "" {
					consumedInputs[rec.InputID] = struct{}{}
					queued = slices.DeleteFunc(queued, func(it queuedTurnInput) bool { return it.id == rec.InputID })
					steers = slices.DeleteFunc(steers, func(it queuedTurnInput) bool { return it.id == rec.InputID })
				}
				for _, id := range rec.InputIDs {
					consumedInputs[id] = struct{}{}
					queued = slices.DeleteFunc(queued, func(it queuedTurnInput) bool { return it.id == id })
					steers = slices.DeleteFunc(steers, func(it queuedTurnInput) bool { return it.id == id })
				}
			default:
				return fmt.Errorf("待处理队列日志第 %d 条的操作类型 %q 无效", entry.Ordinal, rec.Kind)
			}
		}
		if page.Next == 0 {
			break
		}
		if page.Next <= req.Cursor {
			return errors.New("待处理队列日志分页游标未前进")
		}
		req.Cursor = page.Next
	}

	queued = slices.DeleteFunc(queued, func(it queuedTurnInput) bool {
		_, consumed := consumedInputs[it.id]
		return consumed
	})
	steers = slices.DeleteFunc(steers, func(it queuedTurnInput) bool {
		_, consumed := consumedInputs[it.id]
		return consumed
	})
	// 重启后无运行中的轮次，未消费的本轮补充按原顺序回滚到普通队首并落盘，确保再次重启幂等。
	if len(steers) > 0 {
		ids := make([]string, len(steers))
		for i := range steers {
			ids[i] = steers[i].id
			steers[i].revision++
			steers[i].turnID = ""
		}
		if err := s.persistInputRecord(ctx, inputLogRecord{Kind: inputLogRolledOver, InputIDs: ids}); err != nil {
			return err
		}
		queued = append(steers, queued...)
	}
	s.queuedInputs = queued
	s.unreadSteers = nil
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
		if err := s.persistItem(ctx, repairItem); err != nil {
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
			if err := s.persistItem(ctx, errItem); err != nil {
				return err
			}
			s.history = append(s.history, errItem)
		}
		repairedRec := rec
		repairedRec.Status = defs.TurnStatusInterrupted
		repairedRec.Error = "runtime restarted before turn finished"
		repairedRec.UpdatedAt = now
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
	if len(s.subscribers) == 0 {
		return
	}
	ev.Seq = s.eventSeq
	if ev.Type == EventQueueUpdated {
		list := s.snapshotPendingInputs()
		ev.PendingInputs = &list
	}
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
