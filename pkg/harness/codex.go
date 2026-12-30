package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/modelhub"
)

// CodexSessionOpt 是创建 Codex app-server 会话驱动所需的只读配置。
type CodexSessionOpt struct {
	ModelTarget    *modelhub.RouteTarget
	ModelHub       modelhub.ModelHub
	Command        string
	Args           []string
	Env            []string
	WorkspaceDir   string
	ResumeThreadID string
}

// NewCodexSessionOpt 构造默认使用 `codex app-server` 的配置。
func NewCodexSessionOpt(workspaceDir, resumeThreadID string) CodexSessionOpt {
	return CodexSessionOpt{
		Command:        "codex",
		Args:           []string{"app-server"},
		WorkspaceDir:   workspaceDir,
		ResumeThreadID: resumeThreadID,
	}
}

type activeCodexTurn struct {
	turnID             string
	pendingCompletions []codexCompletion
	completionAccepted bool
	callbacks          TurnCallbacks
	msgIDs             map[string]defs.ItemID
	msgTexts           map[string]*strings.Builder
	done               chan error
}

type codexSessionImpl struct {
	opt CodexSessionOpt

	mu           sync.Mutex
	started      bool
	closed       bool
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stderrTail   *tailBuffer
	exitCh       chan struct{}
	exitErr      error
	nextReqID    atomic.Int64
	pendingCalls map[string]chan rpcEnvelope
	threadModel  string

	defaultEffort    string
	supportedEfforts []string
	effortOverridden bool
	nativeThreadID   string
	activeTurn       *activeCodexTurn
}

// NewCodexSession 构造 Codex app-server 外部会话实例；首次执行轮次时按需拉起子进程并完成握手。
func NewCodexSession(opt CodexSessionOpt) (ExternalSession, error) {
	if strings.TrimSpace(opt.Command) == "" {
		return nil, errors.New("codex command is required")
	}
	if strings.TrimSpace(opt.WorkspaceDir) == "" {
		return nil, errors.New("workspace directory is required")
	}
	return &codexSessionImpl{
		opt:            opt,
		pendingCalls:   make(map[string]chan rpcEnvelope),
		nativeThreadID: strings.TrimSpace(opt.ResumeThreadID),
	}, nil
}

func (c *codexSessionImpl) GetHarnessID() ID {
	return IDCodex
}

func (c *codexSessionImpl) GetEffortChoices() []defs.EffortChoice {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.supportedEfforts) > 0 {
		return defs.GetAdvertisedEffortChoices(c.supportedEfforts)
	}
	return defs.GetEffortChoices("codex", c.threadModel)
}

func (c *codexSessionImpl) GetNativeThreadID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nativeThreadID
}

func (c *codexSessionImpl) RunTurn(ctx context.Context, prompt string, callbacks TurnCallbacks) error {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("prompt is required")
	}
	if err := c.ensureStarted(ctx); err != nil {
		return err
	}

	turnState := &activeCodexTurn{
		callbacks: callbacks,
		msgIDs:    make(map[string]defs.ItemID),
		msgTexts:  make(map[string]*strings.Builder),
		done:      make(chan error, 1),
	}

	c.mu.Lock()
	if c.activeTurn != nil {
		c.mu.Unlock()
		return errors.New("codex turn already active")
	}
	threadID := c.nativeThreadID
	model := c.threadModel
	c.activeTurn = turnState
	exitCh := c.exitCh
	effort := defs.GetModelEffort("codex", c.threadModel, callbacks.ReasoningEffort)
	if len(c.supportedEfforts) > 0 {
		effort = defs.GetAdvertisedEffort(callbacks.ReasoningEffort, c.supportedEfforts)
	}
	if callbacks.ReasoningEffort == "" && c.effortOverridden {
		effort = c.defaultEffort
	}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.activeTurn == turnState {
			c.activeTurn = nil
		}
		c.mu.Unlock()
	}()

	if callbacks.OnModel != nil && model != "" {
		callbacks.OnModel(model)
	}
	// 线程恢复会复用最初的指令。把本轮资料单独追加到模型历史，不进入用户输入或标题。
	if text := strings.TrimSpace(callbacks.Instructions + "\n\n" + callbacks.Handoff); text != "" {
		item := map[string]any{"type": "message", "role": "developer", "content": []map[string]string{{"type": "input_text", "text": text}}}
		if err := c.call(ctx, "thread/inject_items", map[string]any{"threadId": threadID, "items": []any{item}}, nil); err != nil {
			return fmt.Errorf("Codex 交接未完成，未发送用户输入: %w", err)
		}
		if callbacks.Handoff != "" && callbacks.OnHandoff != nil {
			callbacks.OnHandoff()
		}
	}
	input := []map[string]string{{"type": "text", "text": prompt}}
	for _, image := range callbacks.Images {
		input = append(input, map[string]string{"type": "image", "url": image.DataURL()})
	}
	startParams := map[string]any{
		"threadId": threadID,
		"cwd":      c.opt.WorkspaceDir,
		"input":    input,
	}
	if effort != "" {
		startParams["effort"] = effort
	}
	var startRes struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := c.call(ctx, "turn/start", startParams, &startRes); err != nil {
		return fmt.Errorf("codex turn/start: %w", err)
	}

	if startRes.Turn.ID == "" {
		return errors.New("missing codex turn/start turn.id")
	}
	c.mu.Lock()
	c.effortOverridden = callbacks.ReasoningEffort != "" && effort != ""
	turnState.turnID = startRes.Turn.ID
	var accepted *codexCompletion
	for i := range turnState.pendingCompletions {
		completion := &turnState.pendingCompletions[i]
		if turnState.acceptCompletion(*completion) {
			accepted = completion
			break
		}
	}
	turnState.pendingCompletions = nil
	c.mu.Unlock()
	if accepted != nil {
		turnState.handleCompletion(*accepted)
	}

	select {
	case err := <-turnState.done:
		return err
	case <-ctx.Done():
		c.sendInterrupt(threadID, startRes.Turn.ID)
		select {
		case err := <-turnState.done:
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
			return ctx.Err()
		case <-time.After(2 * time.Second):
			return ctx.Err()
		}
	case <-exitCh:
		return c.unexpectedExitError()
	}
}

func (c *codexSessionImpl) Steer(ctx context.Context, text string) error {
	c.mu.Lock()
	turn := c.activeTurn
	threadID := c.nativeThreadID
	c.mu.Unlock()
	if turn == nil || turn.turnID == "" {
		return ErrSteerUnsupported
	}
	params := map[string]any{
		"threadId":       threadID,
		"expectedTurnId": turn.turnID,
		"input": []map[string]string{
			{"type": "text", "text": text},
		},
	}
	if err := c.call(ctx, "turn/steer", params, nil); err != nil {
		return fmt.Errorf("%w: %v", ErrSteerUnsupported, err)
	}
	return nil
}

func (c *codexSessionImpl) Close() error {
	c.stopProcess(true)
	return nil
}

// 握手失败只回收该进程，保留原线程绑定供下一次显式输入恢复。
func (c *codexSessionImpl) stopProcess(permanent bool) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = permanent
	cmd := c.cmd
	stdin := c.stdin
	exitCh := c.exitCh
	c.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-exitCh:
		case <-time.After(1500 * time.Millisecond):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exitCh
		}
	}
}

func (c *codexSessionImpl) ensureStarted(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("codex session is closed")
	}
	if c.started {
		select {
		case <-c.exitCh:
			c.started = false
		default:
			c.mu.Unlock()
			return nil
		}
	}

	args := append([]string{}, c.opt.Args...)
	env := append([]string{}, c.opt.Env...)
	if target := c.opt.ModelTarget; target != nil {
		p, err := c.opt.ModelHub.GetProviderForModel(*target)
		if err != nil {
			c.mu.Unlock()
			return err
		}
		if p.Protocol != modelhub.ProtocolOpenAI {
			c.mu.Unlock()
			return errors.New("Codex 需要 Responses 接口")
		}
		url, _ := json.Marshal(p.BaseURL)
		model, _ := json.Marshal(target.Model)
		args = append(args, "-c", "model="+string(model), "-c", `model_provider="aura"`, "-c", `model_providers.aura.name="Aura"`, "-c", "model_providers.aura.base_url="+string(url), "-c", `model_providers.aura.wire_api="responses"`)
		if key := p.GetOpenAIKey(); key != "" {
			args = append(args, "-c", `model_providers.aura.env_key="AURA_CODEX_PROVIDER_KEY"`, "-c", `shell_environment_policy.exclude=["AURA_CODEX_PROVIDER_KEY"]`)
			env = append(env, "AURA_CODEX_PROVIDER_KEY="+key)
		}
	}
	cmd := exec.Command(c.opt.Command, args...)
	cmd.Dir = c.opt.WorkspaceDir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	stderrTail := &tailBuffer{limit: 8 * 1024}
	cmd.Stderr = stderrTail

	if err := cmd.Start(); err != nil {
		c.mu.Unlock()
		return fmt.Errorf("start %s: %w", c.opt.Command, err)
	}

	exitCh := make(chan struct{})
	c.cmd = cmd
	c.stdin = stdin
	c.stderrTail = stderrTail
	c.exitCh = exitCh
	c.started = true
	resumeID := c.nativeThreadID
	c.mu.Unlock()

	go c.readLoop(stdout)
	go func() {
		waitErr := cmd.Wait()
		c.mu.Lock()
		c.exitErr = waitErr
		for id, ch := range c.pendingCalls {
			delete(c.pendingCalls, id)
			close(ch)
		}
		turn := c.activeTurn
		c.mu.Unlock()
		close(exitCh)
		if turn != nil {
			select {
			case turn.done <- c.unexpectedExitError():
			default:
			}
		}
	}()

	initParams := map[string]any{
		"clientInfo": map[string]string{
			"name":    "aura",
			"title":   "Aura Runtime",
			"version": "0.1.0",
		},
	}
	if err := c.call(ctx, "initialize", initParams, nil); err != nil {
		c.stopProcess(false)
		return fmt.Errorf("codex initialize failed: %w", err)
	}
	if err := c.notify("initialized", map[string]any{}); err != nil {
		c.stopProcess(false)
		return fmt.Errorf("codex initialized notify failed: %w", err)
	}

	var threadRes struct {
		Model  string `json:"model"`
		Effort string `json:"reasoningEffort"`
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	params := map[string]any{"cwd": c.opt.WorkspaceDir}
	method := "thread/start"
	if resumeID != "" {
		method = "thread/resume"
		params["threadId"] = resumeID
	}
	if target := c.opt.ModelTarget; target != nil {
		params["model"] = target.Model
		params["modelProvider"] = "aura"
	}
	err = c.call(ctx, method, params, &threadRes)
	if err != nil {
		c.stopProcess(false)
		return fmt.Errorf("codex thread setup failed: %w", err)
	}
	var supported []string
	if c.opt.ModelTarget != nil {
		threadRes.Model = c.opt.ModelTarget.Model
		if fallback := defs.GetKimiDefaultEffort(threadRes.Model); fallback != "" {
			// Codex 的轮次覆盖会沿用到后续输入，保留能被该供应商接受的初始值。
			if mapped := defs.GetModelEffort("codex", threadRes.Model, defs.ReasoningEffort(threadRes.Effort)); mapped != "" {
				threadRes.Effort = mapped
			} else {
				threadRes.Effort = fallback
			}
		}
	}
	if threadRes.Model != "" && (c.opt.ModelTarget == nil || threadRes.Effort == "") {
		var catalog struct {
			Data []struct {
				Model   string `json:"model"`
				ID      string `json:"id"`
				Default string `json:"defaultReasoningEffort"`
				Levels  []struct {
					Effort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		params := map[string]any{"includeHidden": true}
		for {
			if err := c.call(ctx, "model/list", params, &catalog); err != nil {
				c.stopProcess(false)
				return fmt.Errorf("codex model/list: %w", err)
			}
			found := false
			for _, m := range catalog.Data {
				if m.Model != threadRes.Model && m.ID != threadRes.Model {
					continue
				}
				found = true
				for _, level := range m.Levels {
					supported = append(supported, level.Effort)
				}
				if threadRes.Effort == "" {
					threadRes.Effort = m.Default
				}
				break
			}
			if found || catalog.NextCursor == "" {
				break
			}
			params["cursor"] = catalog.NextCursor
			catalog.NextCursor = ""
		}
	}

	c.mu.Lock()
	if threadRes.Thread.ID != "" {
		c.nativeThreadID = threadRes.Thread.ID
	}
	c.threadModel = threadRes.Model
	c.defaultEffort = threadRes.Effort
	c.supportedEfforts = supported
	c.effortOverridden = false
	c.mu.Unlock()
	return nil
}

func (c *codexSessionImpl) sendInterrupt(threadID, turnID string) {
	if turnID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.call(ctx, "turn/interrupt", map[string]any{
		"threadId": threadID,
		"turnId":   turnID,
	}, nil)
}

func (c *codexSessionImpl) call(ctx context.Context, method string, params any, out any) error {
	reqID := fmt.Sprintf("%d", c.nextReqID.Add(1))
	rawParams, err := json.Marshal(params)
	if err != nil {
		return err
	}
	replyCh := make(chan rpcEnvelope, 1)

	c.mu.Lock()
	if c.closed || !c.started {
		c.mu.Unlock()
		return errors.New("codex session not running")
	}
	c.pendingCalls[reqID] = replyCh
	exitCh := c.exitCh
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pendingCalls, reqID)
		c.mu.Unlock()
	}()

	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  method,
		"params":  json.RawMessage(rawParams),
	})
	if err != nil {
		return err
	}
	if err := c.writeLine(frame); err != nil {
		return err
	}

	select {
	case env, ok := <-replyCh:
		if !ok {
			return c.unexpectedExitError()
		}
		if env.Error != nil {
			return fmt.Errorf("rpc error %d: %s", env.Error.Code, env.Error.Message)
		}
		if out != nil && len(env.Result) > 0 {
			return json.Unmarshal(env.Result, out)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-exitCh:
		return c.unexpectedExitError()
	}
}

func (c *codexSessionImpl) notify(method string, params any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return err
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  json.RawMessage(rawParams),
	})
	if err != nil {
		return err
	}
	return c.writeLine(frame)
}

func (c *codexSessionImpl) writeLine(frame []byte) error {
	c.mu.Lock()
	stdin := c.stdin
	c.mu.Unlock()
	if stdin == nil {
		return errors.New("stdin closed")
	}
	_, err := stdin.Write(append(frame, '\n'))
	return err
}

func (c *codexSessionImpl) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var env rpcEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		// 1. 响应帧（无 method，有 id）
		if env.Method == "" && len(env.ID) > 0 {
			key := normalizeRPCID(env.ID)
			c.mu.Lock()
			ch, ok := c.pendingCalls[key]
			c.mu.Unlock()
			if ok {
				select {
				case ch <- env:
				default:
				}
			}
			continue
		}
		// 2. 服务端发起的请求帧（既有 method 又有 id，主要是审批请求）
		if env.Method != "" && len(env.ID) > 0 {
			go c.handleServerRequest(env)
			continue
		}
		// 3. 通知帧
		c.handleNotification(env)
	}
}

func (c *codexSessionImpl) handleServerRequest(env rpcEnvelope) {
	c.mu.Lock()
	turn := c.activeTurn
	c.mu.Unlock()

	if turn == nil || turn.callbacks.Approve == nil {
		_ = c.replyDecision(env.ID, "decline")
		return
	}

	var payload struct {
		ItemID  string   `json:"itemId"`
		Command any      `json:"command"`
		Reason  string   `json:"reason"`
		Grant   []string `json:"grantRoot"`
	}
	_ = json.Unmarshal(env.Params, &payload)

	summary := formatCommandField(payload.Command)
	if summary == "" {
		summary = env.Method
	}
	reason := payload.Reason
	if reason == "" {
		reason = "Codex 请求执行操作"
	}

	approved, err := turn.callbacks.Approve(context.Background(), defs.ApprovalRequest{
		ID:       defs.NewID("appr"),
		CallID:   payload.ItemID,
		ToolName: env.Method,
		Summary:  summary,
		Reason:   reason,
	})
	if err != nil || !approved {
		_ = c.replyDecision(env.ID, "decline")
		return
	}
	_ = c.replyDecision(env.ID, "accept")
}

func (c *codexSessionImpl) replyDecision(rawID json.RawMessage, decision string) error {
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      rawID,
		"result": map[string]string{
			"decision": decision,
		},
	})
	if err != nil {
		return err
	}
	return c.writeLine(frame)
}

func (c *codexSessionImpl) handleNotification(env rpcEnvelope) {
	c.mu.Lock()
	turn := c.activeTurn
	c.mu.Unlock()
	if turn == nil {
		return
	}

	switch env.Method {
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if json.Unmarshal(env.Params, &p) == nil && p.Delta != "" && turn.callbacks.OnReasoningDelta != nil {
			auraID := ensureAuraMsgID(turn, "reasoning:"+p.ItemID)
			turn.callbacks.OnReasoningDelta(auraID, p.Delta)
		}

	case "item/agentMessage/delta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if json.Unmarshal(env.Params, &p) == nil && p.Delta != "" {
			auraID := ensureAuraMsgID(turn, p.ItemID)
			buf := ensureMsgBuf(turn, p.ItemID)
			buf.WriteString(p.Delta)
			if turn.callbacks.OnDelta != nil {
				turn.callbacks.OnDelta(auraID, p.Delta)
			}
		}

	case "item/started":
		var p struct {
			Item struct {
				ID      string `json:"id"`
				Type    string `json:"type"`
				Command any    `json:"command"`
			} `json:"item"`
		}
		if json.Unmarshal(env.Params, &p) == nil && p.Item.Type == "commandExecution" && turn.callbacks.OnItem != nil {
			args, _ := json.Marshal(map[string]string{"command": formatCommandField(p.Item.Command)})
			_ = turn.callbacks.OnItem(context.Background(), &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindToolCall,
				CreatedAt: time.Now().UnixMilli(),
				ToolCall: &defs.ToolCall{
					CallID:    p.Item.ID,
					Name:      "codex_command",
					Arguments: args,
				},
			})
		}

	case "item/completed":
		var p struct {
			Item struct {
				ID               string `json:"id"`
				Type             string `json:"type"`
				Text             string `json:"text"`
				AggregatedOutput string `json:"aggregatedOutput"`
				ExitCode         *int   `json:"exitCode"`
				Status           string `json:"status"`
			} `json:"item"`
		}
		if json.Unmarshal(env.Params, &p) != nil || turn.callbacks.OnItem == nil {
			return
		}
		switch p.Item.Type {
		case "agentMessage":
			text := p.Item.Text
			if text == "" {
				if b, ok := turn.msgTexts[p.Item.ID]; ok {
					text = b.String()
				}
			}
			if strings.TrimSpace(text) != "" {
				auraID := ensureAuraMsgID(turn, p.Item.ID)
				_ = turn.callbacks.OnItem(context.Background(), &defs.Item{
					ID:        auraID,
					Kind:      defs.ItemKindMessage,
					CreatedAt: time.Now().UnixMilli(),
					Message: &defs.Message{
						Role: defs.RoleAssistant,
						Text: text,
					},
				})
			}
		case "commandExecution":
			isErr := p.Item.Status == "failed" || p.Item.Status == "declined" || (p.Item.ExitCode != nil && *p.Item.ExitCode != 0)
			out := p.Item.AggregatedOutput
			if out == "" && p.Item.Status == "declined" {
				out = "command declined by user"
			}
			_ = turn.callbacks.OnItem(context.Background(), &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindToolResult,
				CreatedAt: time.Now().UnixMilli(),
				ToolResult: &defs.ToolResult{
					CallID:  p.Item.ID,
					Name:    "codex_command",
					Output:  out,
					IsError: isErr,
				},
			})
		}

	case "turn/completed":
		var completion codexCompletion
		completion.decodeErr = json.Unmarshal(env.Params, &completion)
		c.mu.Lock()
		if turn.turnID == "" {
			// 读循环可能在 RunTurn 处理启动响应前就收到终态。
			turn.pendingCompletions = append(turn.pendingCompletions, completion)
			c.mu.Unlock()
			return
		}
		accepted := turn.acceptCompletion(completion)
		c.mu.Unlock()
		if accepted {
			turn.handleCompletion(completion)
		}
	}
}

type codexCompletion struct {
	decodeErr error
	Turn      struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"turn"`
}

// 调用方持有会话锁，只接收本轮的首个终态。缺少 ID 的帧按协议错误处理。
func (turn *activeCodexTurn) acceptCompletion(p codexCompletion) bool {
	if turn.completionAccepted || (p.Turn.ID != "" && p.Turn.ID != turn.turnID) {
		return false
	}
	turn.completionAccepted = true
	return true
}

func (turn *activeCodexTurn) handleCompletion(p codexCompletion) {
	var turnErr error
	switch err := p.decodeErr; {
	case err != nil:
		turnErr = fmt.Errorf("invalid codex turn/completed: %w", err)
	case p.Turn.ID == "":
		turnErr = errors.New("missing codex turn/completed turn.id")
	case p.Turn.Status == "completed":
	case p.Turn.Status == "interrupted":
		turnErr = context.Canceled
	case p.Turn.Status == "failed":
		msg := "codex turn failed"
		if p.Turn.Error != nil && p.Turn.Error.Message != "" {
			msg = p.Turn.Error.Message
		}
		turnErr = errors.New(msg)
		if turn.callbacks.OnItem != nil {
			_ = turn.callbacks.OnItem(context.Background(), &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindError,
				CreatedAt: time.Now().UnixMilli(),
				Error:     &defs.ErrorItem{Message: msg},
			})
		}
	default:
		turnErr = fmt.Errorf("unexpected codex turn/completed status %q", p.Turn.Status)
	}
	select {
	case turn.done <- turnErr:
	default:
	}
}

func (c *codexSessionImpl) unexpectedExitError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tail := ""
	if c.stderrTail != nil {
		tail = strings.TrimSpace(c.stderrTail.String())
	}
	if tail != "" {
		return fmt.Errorf("codex app-server exited unexpectedly: %v (%s)", c.exitErr, tail)
	}
	if c.exitErr != nil {
		return fmt.Errorf("codex app-server exited unexpectedly: %w", c.exitErr)
	}
	return errors.New("codex app-server exited unexpectedly")
}

func ensureAuraMsgID(turn *activeCodexTurn, nativeID string) defs.ItemID {
	if id, ok := turn.msgIDs[nativeID]; ok {
		return id
	}
	id := defs.ItemID(defs.NewID("item"))
	turn.msgIDs[nativeID] = id
	return id
}

func ensureMsgBuf(turn *activeCodexTurn, nativeID string) *strings.Builder {
	if b, ok := turn.msgTexts[nativeID]; ok {
		return b
	}
	b := &strings.Builder{}
	turn.msgTexts[nativeID] = b
	return b
}

func normalizeRPCID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

func formatCommandField(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.limit:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
