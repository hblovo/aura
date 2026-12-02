// Package session 实现单所有权事件循环会话，支持串行执行 Turn、运行中补充（Steer）、排队（Queue）、中断（Interrupt）与实时事件订阅。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

// ==================== 公开契约与事件 ====================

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
	EventTurnStarted       EventType = "turn_started"
	EventItemDelta         EventType = "item_delta"
	EventItemAdded         EventType = "item_added"
	EventTurnFinished      EventType = "turn_finished"
	EventQueueUpdated      EventType = "queue_updated"
	EventApprovalRequested EventType = "approval_requested"
	EventApprovalResolved  EventType = "approval_resolved"
)

// SessionEvent 是 Session 向订阅客户端实时推送的状态变化事实。
type SessionEvent struct {
	// Seq 是单调递增的事件位置序号；首帧 snapshot 为基线序号，后续事件严格按 Seq+1 连续递增。
	Seq            uint64                `json:"seq"`
	Type           EventType             `json:"type"`
	ConversationID defs.ConversationID   `json:"conversation_id"`
	SessionID      defs.SessionID        `json:"session_id"`
	TurnID         defs.TurnID           `json:"turn_id,omitempty"`
	Turn           *defs.TurnRecord      `json:"turn,omitempty"`
	ItemID         defs.ItemID           `json:"item_id,omitempty"`
	DeltaKind      defs.DeltaKind        `json:"delta_kind,omitempty"`
	Delta          string                `json:"delta,omitempty"`
	Item           *defs.Item            `json:"item,omitempty"`
	Snapshot       *Snapshot             `json:"snapshot,omitempty"`
	Approval       *defs.ApprovalRequest `json:"approval,omitempty"`
	Approved       *bool                 `json:"approved,omitempty"`
	Status         Status                `json:"status,omitempty"`
	QueuedCount    int                   `json:"queued_count"`
	Error          string                `json:"error,omitempty"`
}

// Snapshot 是新接入或重连客户端用于建立状态基线的完整只读视图。
type Snapshot struct {
	EventSeq         uint64                  `json:"event_seq"`
	ConversationID   defs.ConversationID     `json:"conversation_id"`
	SessionID        defs.SessionID          `json:"session_id"`
	Status           Status                  `json:"status"`
	ActiveTurnID     defs.TurnID             `json:"active_turn_id,omitempty"`
	QueuedCount      int                     `json:"queued_count"`
	Items            []*defs.Item            `json:"items"`
	DraftItems       []*defs.Item            `json:"draft_items"`
	Turns            []defs.TurnRecord       `json:"turns,omitempty"`
	PendingApprovals []*defs.ApprovalRequest `json:"pending_approvals,omitempty"`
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
	// GetStatus 返回轻量运行状态，避免列表查询复制整段历史。
	GetStatus(ctx context.Context) (Status, error)
	// GetSnapshot 返回当前历史条目与运行状态快照（深拷贝 Item 防止外部篡改）。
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

type statusRequest struct {
	reply chan Status
}

func (statusRequest) isSessionRequest() {}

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

// ==================== 实现与构造 ====================

// SessionOpt 是创建 Session 所需的只读依赖配置。
type SessionOpt struct {
	ConversationID      defs.ConversationID
	SessionID           defs.SessionID
	SystemPrompt        string
	Model               agent.ModelClient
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
	opt SessionOpt

	requests   chan sessionRequest
	turnEvents chan turnEvent
	runStarted chan struct{}
	stopped    chan struct{}
	tasks      sync.WaitGroup

	// 以下业务状态仅由 Run 事件循环单协程读写，无需加锁。
	eventSeq         uint64
	history          []*defs.Item
	turns            []defs.TurnRecord
	draftOrder       []defs.ItemID
	drafts           map[defs.ItemID]*streamingDraft
	queuedInputs     []string
	unreadSteers     []string
	activeTurnID     defs.TurnID
	cancelActiveTurn context.CancelFunc
	approvalOrder    []string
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
	if opt.Model == nil && opt.External == nil {
		return nil, errors.New("model client or external harness is required")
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
		drafts:           make(map[defs.ItemID]*streamingDraft),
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
	defer func() {
		if s.opt.External != nil {
			_ = s.opt.External.Close()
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
	switch mode {
	case InputModeNormal, InputModeSteer, InputModeInterrupt:
	default:
		return fmt.Errorf("invalid input mode %q", mode)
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

func (s *sessionImpl) GetStatus(ctx context.Context) (Status, error) {
	reply := make(chan Status, 1)
	if err := s.sendRequest(ctx, statusRequest{reply: reply}); err != nil {
		return StatusIdle, err
	}
	select {
	case status := <-reply:
		return status, nil
	case <-ctx.Done():
		return StatusIdle, ctx.Err()
	case <-s.stopped:
		return StatusIdle, errors.New("session stopped")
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
				if s.opt.External != nil {
					steerCtx, cancelSteer := context.WithTimeout(ctx, 2*time.Second)
					err := s.opt.External.Steer(steerCtx, r.text)
					cancelSteer()
					if err == nil {
						steerItem := &defs.Item{
							ID:        defs.ItemID(defs.NewID("item")),
							Kind:      defs.ItemKindMessage,
							CreatedAt: time.Now().UnixMilli(),
							Message:   &defs.Message{Role: defs.RoleUser, Text: r.text},
						}
						_ = s.appendAndEmitExternalItem(ctx, s.activeTurnID, steerItem)
						r.reply <- nil
						return
					}
				}
				s.unreadSteers = append(s.unreadSteers, r.text)
				s.broadcast(SessionEvent{
					Type:           EventQueueUpdated,
					ConversationID: s.opt.ConversationID,
					SessionID:      s.opt.SessionID,
					Status:         StatusRunning,
					QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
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
		case InputModeNormal:
			if s.activeTurnID == "" {
				s.startTurn(ctx, r.text)
			} else {
				s.queuedInputs = append(s.queuedInputs, r.text)
				s.broadcast(SessionEvent{
					Type:           EventQueueUpdated,
					ConversationID: s.opt.ConversationID,
					SessionID:      s.opt.SessionID,
					Status:         StatusRunning,
					QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
				})
			}
		}
		r.reply <- nil

	case interruptRequest:
		if s.cancelActiveTurn != nil {
			s.cancelActiveTurn()
		}
		r.reply <- nil

	case statusRequest:
		if s.activeTurnID != "" {
			r.reply <- StatusRunning
		} else {
			r.reply <- StatusIdle
		}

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
		copy(out, s.unreadSteers)
		s.unreadSteers = nil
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
			QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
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
			QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
		})
		r.reply <- nil
	}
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
		EventSeq:         s.eventSeq,
		ConversationID:   s.opt.ConversationID,
		SessionID:        s.opt.SessionID,
		Status:           status,
		ActiveTurnID:     s.activeTurnID,
		QueuedCount:      len(s.queuedInputs) + len(s.unreadSteers),
		Items:            itemsCopy,
		DraftItems:       drafts,
		Turns:            turnsCopy,
		PendingApprovals: approvals,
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
			QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
		})
	case turnItemEvent:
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
			QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
		})
	case turnFinishedEvent:
		if s.activeTurnID == e.turnID {
			s.activeTurnID = ""
			s.cancelActiveTurn = nil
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
		// 本轮未能消费的补充输入自动回滚到队列头部，保证每条已接受补充都会被执行。
		if len(s.unreadSteers) > 0 {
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
			ConversationID: s.opt.ConversationID,
			SessionID:      s.opt.SessionID,
			TurnID:         e.turnID,
			Turn:           &recCopy,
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

	now := time.Now().UnixMilli()
	turnRec := defs.TurnRecord{
		TurnID:    turnID,
		Status:    defs.TurnStatusRunning,
		StartedAt: now,
		UpdatedAt: now,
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
		QueuedCount:    len(s.queuedInputs) + len(s.unreadSteers),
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

	if s.opt.External != nil {
		s.tasks.Add(1)
		go func() {
			defer s.tasks.Done()
			defer cancel()

			userItem := &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindMessage,
				CreatedAt: time.Now().UnixMilli(),
				Message:   &defs.Message{Role: defs.RoleUser, Text: prompt},
			}
			if err := s.appendAndEmitExternalItem(turnCtx, turnID, userItem); err != nil {
				s.turnEvents <- turnFinishedEvent{turnID: turnID, err: err}
				return
			}

			prevThreadID := s.opt.External.GetNativeThreadID()
			runErr := s.opt.External.RunTurn(turnCtx, prompt, harness.TurnCallbacks{
				OnDelta: func(itemID defs.ItemID, delta string) {
					s.turnEvents <- turnDeltaEvent{turnID: turnID, itemID: itemID, delta: delta}
				},
				OnItem: func(itemCtx context.Context, item *defs.Item) error {
					return s.appendAndEmitExternalItem(itemCtx, turnID, item)
				},
				Approve: approveFn,
			})
			if curThreadID := s.opt.External.GetNativeThreadID(); curThreadID != "" && curThreadID != prevThreadID && s.opt.OnNativeThreadBound != nil {
				s.opt.OnNativeThreadBound(curThreadID)
			}
			s.turnEvents <- turnFinishedEvent{turnID: turnID, err: runErr}
		}()
		return
	}

	model := s.opt.Model
	if source, ok := model.(interface{ GetTurnModel() agent.ModelClient }); ok {
		model = source.GetTurnModel()
	}
	opt := agent.NewAgentOpt(model, s.opt.Workspace, s.opt.LogStorage)
	opt.ConversationID = s.opt.ConversationID
	opt.SessionID = s.opt.SessionID
	opt.TurnID = turnID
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
	opt.ApproveTool = approveFn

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
		s.turnEvents <- turnFinishedEvent{turnID: turnID, err: runErr}
	}()
}

func (s *sessionImpl) appendAndEmitExternalItem(ctx context.Context, turnID defs.TurnID, item *defs.Item) error {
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
	for _, entry := range page.Items {
		var item defs.Item
		if err := json.Unmarshal(entry.Payload, &item); err != nil {
			return err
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
	resolvedCalls := make(map[string]struct{})
	for _, item := range s.history {
		if item.Kind == defs.ItemKindToolResult && item.ToolResult != nil && item.ToolResult.CallID != "" {
			resolvedCalls[item.ToolResult.CallID] = struct{}{}
		}
	}

	repairedTurnIDs := make(map[defs.TurnID]bool)
	now := time.Now().UnixMilli()
	for _, item := range s.history {
		if item.Kind != defs.ItemKindToolCall || item.ToolCall == nil || item.ToolCall.CallID == "" {
			continue
		}
		if _, ok := resolvedCalls[item.ToolCall.CallID]; ok {
			continue
		}
		repairItem := &defs.Item{
			ID:        defs.ItemID(defs.NewID("item")),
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
		resolvedCalls[item.ToolCall.CallID] = struct{}{}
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
				ID:        defs.ItemID(defs.NewID("item")),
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
	if item.Message != nil {
		m := *item.Message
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
