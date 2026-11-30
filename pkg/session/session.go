// Package session 实现单所有权事件循环会话，支持串行执行 Turn、运行中补充（Steer）、排队（Queue）、中断（Interrupt）与实时事件订阅。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

// ==================== 公开契约与事件 ====================

// InputMode 控制用户输入在 Session 忙碌时的处理策略。
type InputMode string

const (
	// InputModeNormal 空闲时立即启动 Turn，忙碌时排入等待队列。
	InputModeNormal InputMode = "normal"
	// InputModeSteer 忙碌时注入当前活动 Turn 的下一次模型调用前；空闲时直接启动 Turn。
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
	EventTurnStarted       EventType = "turn_started"
	EventItemAdded         EventType = "item_added"
	EventTurnFinished      EventType = "turn_finished"
	EventQueueUpdated      EventType = "queue_updated"
	EventApprovalRequested EventType = "approval_requested"
	EventApprovalResolved  EventType = "approval_resolved"
)

// SessionEvent 是 Session 向订阅客户端实时推送的状态变化事实。
type SessionEvent struct {
	Type           EventType             `json:"type"`
	ConversationID defs.ConversationID   `json:"conversation_id"`
	SessionID      defs.SessionID        `json:"session_id"`
	TurnID         defs.TurnID           `json:"turn_id,omitempty"`
	Item           *defs.Item            `json:"item,omitempty"`
	Approval       *defs.ApprovalRequest `json:"approval,omitempty"`
	Approved       *bool                 `json:"approved,omitempty"`
	Status         Status                `json:"status,omitempty"`
	QueuedCount    int                   `json:"queued_count"`
	Error          string                `json:"error,omitempty"`
}

// Snapshot 是新接入客户端用于追平历史的完整只读视图。
type Snapshot struct {
	ConversationID   defs.ConversationID     `json:"conversation_id"`
	SessionID        defs.SessionID          `json:"session_id"`
	Status           Status                  `json:"status"`
	ActiveTurnID     defs.TurnID             `json:"active_turn_id,omitempty"`
	QueuedCount      int                     `json:"queued_count"`
	Items            []*defs.Item            `json:"items"`
	PendingApprovals []*defs.ApprovalRequest `json:"pending_approvals,omitempty"`
}

// Subscription 表示一条实时事件订阅连接。
type Subscription struct {
	Events      <-chan SessionEvent
	Unsubscribe func()
}

// Session 接收用户输入、串行调度 Turn 并广播实时进度。
type Session interface {
	// GetID 返回当前 Session ID。
	GetID() defs.SessionID
	// Run 启动单 goroutine 事件循环，直到 ctx 取消并等待活动 Turn 退出后返回。
	Run(ctx context.Context) error
	// Submit 按指定模式提交一条用户输入。
	Submit(ctx context.Context, text string, mode InputMode) error
	// Interrupt 请求中断当前正在运行的 Turn；空闲时返回 nil。
	Interrupt(ctx context.Context) error
	// ResolveApproval 响应一条挂起的高危工具调用审批请求。
	ResolveApproval(ctx context.Context, approvalID string, approved bool) error
	// GetSnapshot 返回当前历史条目与运行状态快照。
	GetSnapshot(ctx context.Context) (Snapshot, error)
	// Subscribe 订阅实时事件流；调用方不用时须调用 Unsubscribe 释放。
	Subscribe(ctx context.Context) (*Subscription, error)
}

// ==================== 内部事件与请求 ====================

type sessionRequest interface {
	isSessionRequest()
}

type submitRequest struct {
	text  string
	mode  InputMode
	reply chan error
}

func (submitRequest) isSessionRequest() {}

type interruptRequest struct {
	reply chan error
}

func (interruptRequest) isSessionRequest() {}

type snapshotRequest struct {
	reply chan Snapshot
}

func (snapshotRequest) isSessionRequest() {}

type subscribeRequest struct {
	reply chan *Subscription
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

type pendingApproval struct {
	req   defs.ApprovalRequest
	reply chan bool
}

type turnEvent interface {
	isTurnEvent()
}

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

// ==================== 实现与构造 ====================

// SessionOpt 是创建 Session 所需的只读依赖配置。
type SessionOpt struct {
	ConversationID defs.ConversationID
	SessionID      defs.SessionID
	SystemPrompt   string
	Model          agent.ModelClient
	Workspace      workspace.Workspace
	LogStorage     storage.LogStorage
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

type sessionImpl struct {
	opt SessionOpt

	requests   chan sessionRequest
	turnEvents chan turnEvent
	runStarted chan struct{}
	stopped    chan struct{}
	tasks      sync.WaitGroup

	// 以下业务状态仅由 Run 事件循环单协程读写，无需加锁。
	history          []*defs.Item
	queuedInputs     []string
	unreadSteers     []string
	activeTurnID     defs.TurnID
	cancelActiveTurn context.CancelFunc
	pendingApprovals map[string]*pendingApproval
	nextSubID        uint64
	subscribers      map[uint64]chan SessionEvent
}

// NewSession 创建并校验 Session 实例；不隐式启动协程。
func NewSession(opt SessionOpt) (Session, error) {
	if opt.ConversationID == "" {
		return nil, errors.New("conversation id is required")
	}
	if opt.SessionID == "" {
		return nil, errors.New("session id is required")
	}
	if opt.Model == nil {
		return nil, errors.New("model client is required")
	}
	if opt.Workspace == nil {
		return nil, errors.New("workspace is required")
	}
	if opt.LogStorage == nil {
		return nil, errors.New("log storage is required")
	}
	return &sessionImpl{
		opt:              opt,
		requests:         make(chan sessionRequest, 32),
		turnEvents:       make(chan turnEvent, 64),
		runStarted:       make(chan struct{}, 1),
		stopped:          make(chan struct{}),
		pendingApprovals: make(map[string]*pendingApproval),
		subscribers:      make(map[uint64]chan SessionEvent),
	}, nil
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
	defer close(s.stopped)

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

func (s *sessionImpl) Submit(ctx context.Context, text string, mode InputMode) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("input text is required")
	}
	if mode == "" {
		mode = InputModeNormal
	}
	reply := make(chan error, 1)
	if err := s.sendRequest(ctx, submitRequest{text: text, mode: mode, reply: reply}); err != nil {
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
	reply := make(chan *Subscription, 1)
	if err := s.sendRequest(ctx, subscribeRequest{reply: reply}); err != nil {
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
				s.unreadSteers = append(s.unreadSteers, r.text)
				s.broadcast(SessionEvent{
					Type:           EventQueueUpdated,
					ConversationID: s.opt.ConversationID,
					SessionID:      s.opt.SessionID,
					Status:         StatusRunning,
					QueuedCount:    len(s.queuedInputs),
				})
			} else {
				s.startTurn(ctx, r.text)
			}
		case InputModeInterrupt:
			s.queuedInputs = append([]string{r.text}, s.queuedInputs...)
			if s.cancelActiveTurn != nil {
				s.cancelActiveTurn()
			} else {
				s.scheduleNextTurn(ctx)
			}
		default:
			if s.activeTurnID == "" {
				s.startTurn(ctx, r.text)
			} else {
				s.queuedInputs = append(s.queuedInputs, r.text)
				s.broadcast(SessionEvent{
					Type:           EventQueueUpdated,
					ConversationID: s.opt.ConversationID,
					SessionID:      s.opt.SessionID,
					Status:         StatusRunning,
					QueuedCount:    len(s.queuedInputs),
				})
			}
		}
		r.reply <- nil

	case interruptRequest:
		if s.cancelActiveTurn != nil {
			s.cancelActiveTurn()
		}
		r.reply <- nil

	case snapshotRequest:
		itemsCopy := make([]*defs.Item, len(s.history))
		copy(itemsCopy, s.history)
		approvals := make([]*defs.ApprovalRequest, 0, len(s.pendingApprovals))
		for _, p := range s.pendingApprovals {
			cp := p.req
			approvals = append(approvals, &cp)
		}
		status := StatusIdle
		if s.activeTurnID != "" {
			status = StatusRunning
		}
		r.reply <- Snapshot{
			ConversationID:   s.opt.ConversationID,
			SessionID:        s.opt.SessionID,
			Status:           status,
			ActiveTurnID:     s.activeTurnID,
			QueuedCount:      len(s.queuedInputs),
			Items:            itemsCopy,
			PendingApprovals: approvals,
		}

	case subscribeRequest:
		s.nextSubID++
		id := s.nextSubID
		ch := make(chan SessionEvent, 64)
		s.subscribers[id] = ch
		r.reply <- &Subscription{
			Events: ch,
			Unsubscribe: func() {
				select {
				case s.requests <- unsubscribeRequest{id: id}:
				case <-s.stopped:
				}
			},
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
		copy(out, s.unreadSteers)
		s.unreadSteers = nil
		r.reply <- out

	case approvalAskRequest:
		s.pendingApprovals[r.req.ID] = &pendingApproval{req: r.req, reply: r.reply}
		cp := r.req
		s.broadcast(SessionEvent{
			Type:           EventApprovalRequested,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         s.activeTurnID,
			Approval:       &cp,
			Status:         StatusRunning,
			QueuedCount:    len(s.queuedInputs),
		})

	case resolveApprovalRequest:
		pending, ok := s.pendingApprovals[r.approvalID]
		if !ok {
			r.reply <- errors.New("approval request not found")
			return
		}
		delete(s.pendingApprovals, r.approvalID)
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
			QueuedCount:    len(s.queuedInputs),
		})
		r.reply <- nil
	}
}

func (s *sessionImpl) handleTurnEvent(ctx context.Context, ev turnEvent, stopping bool) {
	switch e := ev.(type) {
	case turnItemEvent:
		s.history = append(s.history, e.item)
		s.broadcast(SessionEvent{
			Type:           EventItemAdded,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Item:           e.item,
			Status:         StatusRunning,
			QueuedCount:    len(s.queuedInputs),
		})
	case turnFinishedEvent:
		if s.activeTurnID == e.turnID {
			s.activeTurnID = ""
			s.cancelActiveTurn = nil
		}
		for id, pending := range s.pendingApprovals {
			delete(s.pendingApprovals, id)
			select {
			case pending.reply <- false:
			default:
			}
		}
		errMsg := ""
		if e.err != nil {
			errMsg = e.err.Error()
		}
		s.broadcast(SessionEvent{
			Type:           EventTurnFinished,
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Status:         StatusIdle,
			QueuedCount:    len(s.queuedInputs),
			Error:          errMsg,
		})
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
	s.startTurn(ctx, next)
}

func (s *sessionImpl) startTurn(ctx context.Context, prompt string) {
	turnID := defs.TurnID(defs.NewID("turn"))
	turnCtx, cancel := context.WithCancel(ctx)
	s.activeTurnID = turnID
	s.cancelActiveTurn = cancel

	historySnapshot := make([]*defs.Item, len(s.history))
	copy(historySnapshot, s.history)

	s.broadcast(SessionEvent{
		Type:           EventTurnStarted,
		ConversationID: s.opt.ConversationID,
		SessionID:      s.opt.SessionID,
		TurnID:         turnID,
		Status:         StatusRunning,
		QueuedCount:    len(s.queuedInputs),
	})

	opt := agent.NewAgentOpt(s.opt.Model, s.opt.Workspace, s.opt.LogStorage)
	opt.ConversationID = s.opt.ConversationID
	opt.SessionID = s.opt.SessionID
	if s.opt.SystemPrompt != "" {
		opt.SystemPrompt = s.opt.SystemPrompt
	}
	opt.InitialHistory = historySnapshot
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
	opt.ApproveTool = func(callCtx context.Context, req defs.ApprovalRequest) (bool, error) {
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

	s.tasks.Add(1)
	go func() {
		defer s.tasks.Done()
		defer cancel()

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
				s.turnEvents <- turnItemEvent{turnID: turnID, item: ev.Item}
			}
		}()

		_, runErr := ag.Run(turnCtx, prompt, agentEvents)
		forwardWG.Wait()
		s.turnEvents <- turnFinishedEvent{turnID: turnID, err: runErr}
	}()
}

func (s *sessionImpl) loadHistory(ctx context.Context) error {
	page, err := s.opt.LogStorage.List(ctx, storage.ListLogEntriesRequest{
		Path:     storage.StreamPath(s.opt.ConversationID),
		StreamID: storage.StreamID(s.opt.SessionID),
	})
	if err != nil {
		return err
	}
	for _, entry := range page.Items {
		var item defs.Item
		if err := json.Unmarshal(entry.Payload, &item); err != nil {
			return err
		}
		s.history = append(s.history, &item)
	}
	return nil
}

func (s *sessionImpl) broadcast(ev SessionEvent) {
	for _, ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (s *sessionImpl) closeAllSubscribers() {
	for id, ch := range s.subscribers {
		delete(s.subscribers, id)
		close(ch)
	}
}
