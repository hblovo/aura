package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/modelhub"
)

// acpSessionImpl 将一个外部 ACP 会话绑定到 Aura Session，跨轮次复用适配器进程。
type acpSessionImpl struct {
	opt              ACPSessionOpt
	turnMu           sync.Mutex
	mu               sync.Mutex
	sessionID        string
	closed           bool
	cancelTurn       context.CancelFunc
	process          *acpProcess
	supportsImages   bool
	model            string
	contextFile      string
	effortConfigID   string
	supportedEfforts []string
	defaultEffort    string
	appliedEffort    string
}

// ACPSessionOpt 指定适配器启动命令、工作目录和待恢复的原生会话。
type ACPSessionOpt struct {
	ModelTarget     *modelhub.RouteTarget
	ModelHub        modelhub.ModelHub
	HarnessID       ID
	Command         string
	Args            []string
	WorkspaceDir    string
	ResumeSessionID string
	// DisableTools 用于只接收文本材料的独立 Claude Code 评审。
	DisableTools bool
}

// NewClaudeACPSessionOpt 使用本机安装的 Claude Agent SDK 适配器。
func NewClaudeACPSessionOpt(workspaceDir, resumeID string) ACPSessionOpt {
	return ACPSessionOpt{HarnessID: IDClaudeCode, Command: "claude-agent-acp", WorkspaceDir: workspaceDir, ResumeSessionID: resumeID}
}

// NewACPSession 创建 ACP 驱动，首次执行输入时再启动适配器。
func NewACPSession(opt ACPSessionOpt) (ExternalSession, error) {
	if opt.HarnessID == "" || opt.Command == "" || !filepath.IsAbs(opt.WorkspaceDir) {
		return nil, errors.New("ACP requires a harness ID, command and absolute workspace directory")
	}
	if opt.ModelTarget != nil && (opt.ModelHub == nil || opt.HarnessID != IDClaudeCode) {
		return nil, errors.New("Claude 模型绑定需要配置模型来源")
	}
	opt.Args = append([]string(nil), opt.Args...)
	return &acpSessionImpl{opt: opt, sessionID: opt.ResumeSessionID}, nil
}

func (s *acpSessionImpl) RunTurn(ctx context.Context, prompt string, callbacks TurnCallbacks) (err error) {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("prompt is required")
	}
	if !s.turnMu.TryLock() {
		return errors.New("ACP turn already running")
	}
	defer s.turnMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("ACP session is closed")
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cancelTurn = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		s.cancelTurn = nil
		s.mu.Unlock()
		if err != nil {
			s.stopProcess()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.process != nil {
		select {
		case <-s.process.exited:
			s.stopProcess()
		default:
		}
	}
	if s.process == nil {
		s.process, err = startACPProcess(s.opt)
		if err != nil {
			return err
		}
		setupCtx, endSetup := context.WithTimeout(ctx, 30*time.Second)
		err = s.openSession(setupCtx, callbacks)
		endSetup()
		if err != nil {
			return err
		}
	}
	if callbacks.OnModel != nil && s.model != "" {
		callbacks.OnModel(s.model)
	}
	turn := acpTurn{sessionID: s.GetNativeThreadID(), callbacks: callbacks, tools: make(map[string]acpTool)}
	if s.effortConfigID != "" {
		effort := defs.GetAdvertisedEffort(callbacks.ReasoningEffort, s.supportedEfforts)
		if effort == "" {
			effort = s.defaultEffort
		}
		if effort != s.appliedEffort {
			params := map[string]string{"sessionId": turn.sessionID, "configId": s.effortConfigID, "value": effort}
			if err := s.process.request(ctx, "session/set_config_option", params, nil, nil); err != nil {
				return err
			}
			s.appliedEffort = effort
		}
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if len(callbacks.Images) > 0 && !s.supportsImages {
		return errors.New("当前 ACP 适配器未声明图片输入能力，请切换支持图片的引擎")
	}
	content := []map[string]string{{"type": "text", "text": prompt}}
	for _, image := range callbacks.Images {
		content = append(content, map[string]string{"type": "image", "mimeType": image.MediaType, "data": image.Data})
	}
	if s.contextFile != "" {
		// 用户正文不进命令行。每次独占创建，完成、中断和错误都清理本轮资料。
		file, err := os.OpenFile(s.contextFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer os.Remove(s.contextFile)
		defer os.Remove(s.contextFile + ".sent")
		output := map[string]string{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": strings.TrimSpace(callbacks.Instructions + "\n\n" + callbacks.Handoff),
		}
		writeErr := json.NewEncoder(file).Encode(map[string]any{"hookSpecificOutput": output})
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}
	params := map[string]any{"sessionId": turn.sessionID, "prompt": content}
	err = s.process.request(ctx, "session/prompt", params, &result, &turn)
	if s.contextFile != "" {
		if _, readErr := os.Stat(s.contextFile + ".sent"); readErr == nil {
			if callbacks.Handoff != "" && callbacks.OnHandoff != nil {
				callbacks.OnHandoff()
			}
		} else if err == nil {
			return errors.New("Claude Code 未读取本轮上下文，请检查 UserPromptSubmit Hook 是否启用；请核对本轮结果，未自动重发")
		}
	}
	if err != nil {
		return err
	}
	if err = turn.flushMessage(ctx); err != nil {
		return err
	}
	switch result.StopReason {
	case "end_turn":
		return nil
	case "cancelled":
		return context.Canceled
	default:
		return fmt.Errorf("ACP prompt stopped: %q", result.StopReason)
	}
}

func (s *acpSessionImpl) openSession(ctx context.Context, callbacks TurnCallbacks) error {
	var init struct {
		Version int `json:"protocolVersion"`
		Caps    struct {
			Load   bool `json:"loadSession"`
			Prompt struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	params := map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}, "clientInfo": map[string]string{"name": "aura", "version": "1"}}
	if err := s.process.request(ctx, "initialize", params, &init, nil); err != nil {
		return err
	}
	if init.Version != 1 {
		return fmt.Errorf("unsupported ACP protocol version %d", init.Version)
	}
	s.supportsImages = init.Caps.Prompt.Image
	params = map[string]any{"cwd": s.opt.WorkspaceDir, "mcpServers": []any{}}
	options := make(map[string]any)
	settings := map[string]any{}
	if callbacks.Instructions != "" || callbacks.Handoff != "" {
		if s.opt.HarnessID != IDClaudeCode {
			return errors.New("此 ACP 引擎不支持独立上下文交接")
		}
		// Claude 恢复会话时沿用原系统提示。只给本次 SDK 会话附加逐轮上下文，不写用户配置。
		dir, err := os.MkdirTemp("", "aura-context-")
		if err != nil {
			return err
		}
		s.contextFile = filepath.Join(dir, "input.json")
		path := "'" + strings.ReplaceAll(s.contextFile, "'", `'\''`) + "'"
		hook := map[string]string{"type": "command", "command": "/bin/cat " + path + " && /bin/mv " + path + " " + path + ".sent"}
		settings["hooks"] = map[string]any{"UserPromptSubmit": []any{map[string]any{"hooks": []any{hook}}}}
	}
	if target := s.opt.ModelTarget; target != nil {
		provider, err := s.opt.ModelHub.GetProviderForModel(*target)
		if err != nil {
			return err
		}
		base, key := provider.GetClaudeEndpoint()
		if base == "" {
			return errors.New("模型来源未提供 Anthropic Messages 接口")
		}
		// 地址、凭据和模型在同一次 SDK 初始化中交付，优先于磁盘里的其他模型配置。
		env := map[string]string{
			"ANTHROPIC_BASE_URL": base, "ANTHROPIC_API_KEY": key, "ANTHROPIC_AUTH_TOKEN": "",
			"ANTHROPIC_CUSTOM_HEADERS": "", "CLAUDE_CODE_OAUTH_TOKEN": "",
			"CLAUDE_CODE_USE_BEDROCK": "0", "CLAUDE_CODE_USE_VERTEX": "0", "CLAUDE_CODE_USE_FOUNDRY": "0",
		}
		for _, name := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL"} {
			env[name] = target.Model
		}
		settings["model"], settings["env"], settings["apiKeyHelper"] = target.Model, env, ""
		options["model"], options["env"] = target.Model, env
	}
	if len(settings) > 0 {
		options["settings"], options["settingsDelivery"] = settings, "initialize"
	}
	if s.opt.DisableTools {
		options["tools"] = []string{}
		// 允许用户级路由和凭据，忽略项目与工作目录内的配置。
		options["settingSources"] = []string{"user"}
		options["strictMcpConfig"] = true
		options["allowDangerouslySkipPermissions"] = false
		options["persistSession"] = false
	}
	if len(options) > 0 {
		params["_meta"] = map[string]any{"claudeCode": map[string]any{"options": options}}
	}
	var opened struct {
		ID     string `json:"sessionId"`
		Models struct {
			Current string `json:"currentModelId"`
		} `json:"models"`
		Configs []json.RawMessage `json:"configOptions"`
	}
	method := "session/new"
	if id := s.GetNativeThreadID(); id != "" {
		if !init.Caps.Load {
			return errors.New("ACP adapter does not support restoring this session")
		}
		method = "session/load"
		params["sessionId"] = id
	}
	if err := s.process.request(ctx, method, params, &opened, nil); err != nil {
		return err
	}
	if method == "session/new" {
		if opened.ID == "" {
			return errors.New("ACP returned an empty session ID")
		}
		s.mu.Lock()
		s.sessionID = opened.ID
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.model = opened.Models.Current
	if s.opt.ModelTarget != nil {
		s.model = s.opt.ModelTarget.Model
	}
	s.effortConfigID = ""
	s.supportedEfforts = nil
	for _, raw := range opened.Configs {
		var config struct {
			ID           string
			Category     string
			Type         string
			CurrentValue string
			Options      []struct{ Value string }
		}
		if json.Unmarshal(raw, &config) != nil {
			continue
		}
		if (config.Category == "model" || config.ID == "model") && s.model == "" {
			s.model = config.CurrentValue
		}
		if config.Type != "select" || config.Category != "thought_level" {
			continue
		}
		s.effortConfigID = config.ID
		s.defaultEffort, s.appliedEffort = config.CurrentValue, config.CurrentValue
		for _, option := range config.Options {
			if option.Value == "default" {
				s.defaultEffort = "default"
			}
			s.supportedEfforts = append(s.supportedEfforts, option.Value)
		}
	}
	return nil
}

func (s *acpSessionImpl) GetHarnessID() ID { return s.opt.HarnessID }
func (s *acpSessionImpl) GetEffortChoices() []defs.EffortChoice {
	s.mu.Lock()
	defer s.mu.Unlock()
	return defs.GetAdvertisedEffortChoices(s.supportedEfforts)
}
func (s *acpSessionImpl) GetNativeThreadID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}
func (s *acpSessionImpl) Steer(context.Context, string) error { return ErrSteerUnsupported }
func (s *acpSessionImpl) Close() error {
	s.mu.Lock()
	s.closed = true
	if s.cancelTurn != nil {
		s.cancelTurn()
	}
	s.mu.Unlock()
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	s.stopProcess()
	return nil
}
func (s *acpSessionImpl) stopProcess() {
	if p := s.process; p != nil {
		p.kill()
		p.stdin.Close()
		p.stdout.Close()
		<-p.exited
		s.process = nil
	}
	if s.contextFile != "" {
		_ = os.Remove(filepath.Dir(s.contextFile))
		s.contextFile = ""
	}
}

type acpProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *os.File
	scanner   *bufio.Scanner
	exited    chan struct{}
	writeMu   sync.Mutex
	requestID int
}

func startACPProcess(opt ACPSessionOpt) (*acpProcess, error) {
	cmd := exec.Command(opt.Command, opt.Args...)
	cmd.Dir = opt.WorkspaceDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, writer, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	cmd.Stdout = writer
	if err = cmd.Start(); err != nil {
		stdin.Close()
		out.Close()
		writer.Close()
		return nil, fmt.Errorf("start %s: %w", opt.Command, err)
	}
	writer.Close()
	p := &acpProcess{cmd: cmd, stdin: stdin, stdout: out, scanner: bufio.NewScanner(out), exited: make(chan struct{})}
	p.scanner.Buffer(make([]byte, 64*1024), 16<<20)
	go func() { _ = cmd.Wait(); close(p.exited) }()
	return p, nil
}

func (p *acpProcess) kill() {
	select {
	case <-p.exited:
	default:
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (p *acpProcess) send(frame rpcEnvelope) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	frame.JSONRPC = "2.0"
	return json.NewEncoder(p.stdin).Encode(frame)
}

func (p *acpProcess) request(ctx context.Context, method string, params any, result any, turn *acpTurn) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	p.requestID++
	id := json.RawMessage(strconv.Itoa(p.requestID))
	// 取消先通知适配器；无响应或初始化卡住时强制释放管道，保证 RunTurn 能退出。
	finished := make(chan struct{})
	watchDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(watchDone)
		kill := func() { p.kill(); p.stdout.Close(); p.stdin.Close() }
		if turn == nil {
			kill()
			return
		}
		killed := make(chan struct{})
		timer := time.AfterFunc(time.Second, func() { kill(); close(killed) })
		cancelParams, _ := json.Marshal(map[string]string{"sessionId": turn.sessionID})
		_ = p.send(rpcEnvelope{Method: "session/cancel", Params: cancelParams})
		select {
		case <-finished:
		case <-killed:
		}
		if !timer.Stop() {
			<-killed
		}
	})
	defer func() {
		close(finished)
		if !stop() {
			<-watchDone
		}
	}()
	err = p.send(rpcEnvelope{ID: id, Method: method, Params: raw})
	if err == nil {
		err = p.readResponse(ctx, id, result, turn)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("ACP %s: %w", method, err)
	}
	return nil
}

func (p *acpProcess) readResponse(ctx context.Context, id json.RawMessage, result any, turn *acpTurn) error {
	for p.scanner.Scan() {
		var frame rpcEnvelope
		if err := json.Unmarshal(p.scanner.Bytes(), &frame); err != nil {
			return err
		}
		if frame.JSONRPC != "2.0" {
			return errors.New("invalid ACP JSON-RPC frame")
		}
		if frame.Method != "" {
			if len(frame.ID) > 0 {
				if err := p.handleAgentRequest(ctx, frame, turn); err != nil {
					return err
				}
			} else if turn != nil && frame.Method == "session/update" {
				if err := turn.handleUpdate(ctx, frame.Params); err != nil {
					return err
				}
			}
			continue
		}
		if string(frame.ID) != string(id) {
			return fmt.Errorf("unexpected response ID %s", frame.ID)
		}
		if frame.Error != nil {
			return fmt.Errorf("%d: %s", frame.Error.Code, frame.Error.Message)
		}
		if len(frame.Result) == 0 {
			return errors.New("missing ACP result")
		}
		if result != nil {
			return json.Unmarshal(frame.Result, result)
		}
		return nil
	}
	if err := p.scanner.Err(); err != nil {
		return err
	}
	return errors.New("adapter closed its output")
}

func (p *acpProcess) handleAgentRequest(ctx context.Context, frame rpcEnvelope, turn *acpTurn) error {
	if frame.Method != "session/request_permission" {
		return p.send(rpcEnvelope{ID: frame.ID, Error: &rpcError{Code: -32601, Message: "unsupported client method"}})
	}
	var params struct {
		SessionID string  `json:"sessionId"`
		ToolCall  acpTool `json:"toolCall"`
		Options   []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		return err
	}
	outcome := map[string]string{"outcome": "cancelled"}
	if turn != nil && params.SessionID == turn.sessionID && turn.callbacks.Approve != nil && params.ToolCall.ID != "" {
		tool := params.ToolCall
		previous := turn.tools[tool.ID]
		if tool.Title == "" {
			tool.Title = previous.Title
		}
		if len(tool.RawInput) == 0 {
			tool.RawInput = previous.RawInput
		}
		summary := tool.Title
		if len(tool.RawInput) > 0 {
			summary += "\n" + string(tool.RawInput)
		}
		req := defs.ApprovalRequest{ID: defs.NewID("approval"), CallID: tool.ID, ToolName: tool.Title, Summary: summary, Reason: "外部引擎请求单次授权"}
		allowed, err := turn.callbacks.Approve(ctx, req)
		if err != nil && ctx.Err() == nil {
			return err
		}
		kind := "reject_once"
		if allowed {
			kind = "allow_once"
		}
		if err == nil {
			for _, option := range params.Options {
				if option.Kind == kind && option.ID != "" {
					outcome = map[string]string{"outcome": "selected", "optionId": option.ID}
					break
				}
			}
		}
	}
	raw, _ := json.Marshal(map[string]any{"outcome": outcome})
	return p.send(rpcEnvelope{ID: frame.ID, Result: raw})
}

type acpTool struct {
	ID        string          `json:"toolCallId"`
	Title     string          `json:"title"`
	Status    string          `json:"status"`
	RawInput  json.RawMessage `json:"rawInput"`
	RawOutput json.RawMessage `json:"rawOutput"`
}

type acpTurn struct {
	sessionID string
	callbacks TurnCallbacks
	messageID defs.ItemID
	text      strings.Builder
	thought   strings.Builder
	tools     map[string]acpTool
}

func (t *acpTurn) handleUpdate(ctx context.Context, raw json.RawMessage) error {
	var params struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Type string `json:"sessionUpdate"`
			acpTool
			Content json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	if params.SessionID != t.sessionID {
		return fmt.Errorf("unexpected ACP session ID %q", params.SessionID)
	}
	u := params.Update
	switch u.Type {
	case "agent_message_chunk", "agent_thought_chunk":
		var content struct {
			Type string
			Text string
		}
		if err := json.Unmarshal(u.Content, &content); err != nil {
			return err
		}
		if content.Type != "text" || content.Text == "" {
			return nil
		}
		if t.messageID == "" {
			t.messageID = defs.ItemID(defs.NewID("item"))
		}
		if u.Type == "agent_thought_chunk" {
			t.thought.WriteString(content.Text)
			return nil
		}
		t.text.WriteString(content.Text)
		if t.callbacks.OnDelta != nil {
			t.callbacks.OnDelta(t.messageID, content.Text)
		}
	case "tool_call", "tool_call_update":
		if u.ID == "" {
			return errors.New("missing ACP tool call ID")
		}
		if err := t.flushMessage(ctx); err != nil {
			return err
		}
		tool, exists := t.tools[u.ID]
		if u.Type == "tool_call" {
			if exists {
				return fmt.Errorf("duplicate ACP tool call %q", u.ID)
			}
			tool = u.acpTool
			if err := t.emit(ctx, &defs.Item{Kind: defs.ItemKindToolCall, ToolCall: &defs.ToolCall{CallID: u.ID, Name: tool.Title, Arguments: tool.RawInput}}); err != nil {
				return err
			}
		} else if !exists {
			return fmt.Errorf("unknown ACP tool call %q", u.ID)
		}
		if u.Title != "" {
			tool.Title = u.Title
		}
		if len(u.RawInput) > 0 {
			tool.RawInput = u.RawInput
		}
		if len(u.RawOutput) > 0 {
			tool.RawOutput = u.RawOutput
		} else if len(u.Content) > 0 {
			tool.RawOutput = u.Content
		}
		if u.Status == "completed" || u.Status == "failed" {
			delete(t.tools, u.ID)
			output := string(tool.RawOutput)
			if len(output) > 0 && output[0] == '"' {
				if err := json.Unmarshal(tool.RawOutput, &output); err != nil {
					return err
				}
			}
			return t.emit(ctx, &defs.Item{Kind: defs.ItemKindToolResult, ToolResult: &defs.ToolResult{CallID: u.ID, Name: tool.Title, Output: output, IsError: u.Status == "failed"}})
		}
		t.tools[u.ID] = tool
	}
	return nil
}

func (t *acpTurn) flushMessage(ctx context.Context) error {
	if t.messageID == "" {
		return nil
	}
	item := &defs.Item{ID: t.messageID, Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleAssistant, Text: t.text.String(), Reasoning: t.thought.String()}}
	t.messageID = ""
	t.text.Reset()
	t.thought.Reset()
	return t.emit(ctx, item)
}
func (t *acpTurn) emit(ctx context.Context, item *defs.Item) error {
	if t.callbacks.OnItem == nil {
		return nil
	}
	if item.ID == "" {
		item.ID = defs.ItemID(defs.NewID("item"))
	}
	item.CreatedAt = time.Now().UnixMilli()
	return t.callbacks.OnItem(ctx, item)
}
