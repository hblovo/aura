// Package agent 实现单次 Turn 内的模型调用、并发工具执行与时间线持久化循环。
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/storage"
	"github.com/hblovo/aura/pkg/workspace"
)

const defaultMaxSteps = 16

// ==================== Agent 与 Model 契约 ====================

// Agent 在一次 Turn 内循环调用模型并执行工具，直到模型产出最终回复或达到步数上限。
type Agent interface {
	// Run 执行主循环；events 非 nil 时调用方需读至通道关闭，Run 返回前关闭该通道。
	Run(ctx context.Context, userPrompt string, events chan<- *AgentEvent) (AgentResult, error)
}

// ModelClient 封装对底层大语言模型的单次对话请求。
type ModelClient interface {
	// Complete 根据系统提示词、历史 Item 和可用工具生成一轮回复或工具调用。
	Complete(ctx context.Context, request ModelRequest) (ModelResponse, error)
}

// StreamDelta 表示模型流式推送的单个增量分片（正文或推理过程）。
type StreamDelta struct {
	Kind defs.DeltaKind
	Text string
}

// StreamingModelClient 是支持流式增量推送的可选模型接口。
type StreamingModelClient interface {
	ModelClient
	// StreamComplete 以流式方式调用模型，每收到正文或推理分片即触发 onDelta，结束时返回完整响应与拼装好的工具调用。
	StreamComplete(ctx context.Context, request ModelRequest, onDelta func(delta StreamDelta)) (ModelResponse, error)
}

// ModelRequest 是发给模型的单次请求。
type ModelRequest struct {
	SystemPrompt string
	History      []*defs.Item
	Tools        []ToolDefinition
}

// ModelResponse 是模型单次调用返回的文本、推理过程与工具调用列表。
type ModelResponse struct {
	Text      string
	Reasoning string
	ToolCalls []*defs.ToolCall
}

// ToolDefinition 描述暴露给模型的工具契约。
type ToolDefinition struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// AgentEvent 是 Agent 在运行期间发出的实时业务事件。
type AgentEvent struct {
	// IsDelta 为 true 时表示对未落盘草稿消息的流式增量。
	IsDelta bool
	// DeltaKind 区分增量属于正文文本还是思考过程；空值默认视为正文文本。
	DeltaKind defs.DeltaKind
	// ItemID 在流式增量事件中标识所属助手消息 ID。
	ItemID defs.ItemID
	// Delta 是本次新增的流式文本片段。
	Delta string
	// Item 表示本次刚产出并已持久化的完整时间线条目。
	Item *defs.Item
}

// AgentResult 汇总一次 Run 结束后的产出。
type AgentResult struct {
	ConversationID defs.ConversationID
	SessionID      defs.SessionID
	Items          []*defs.Item
	Steps          int
}

// ==================== 实现与构造 ====================

// agentImpl 保存已校验配置和单次运行的草稿时间线。
type agentImpl struct {
	opt        AgentOpt
	draftItems []*defs.Item
}

// AgentOpt 是创建 Agent 所需的只读配置。
type AgentOpt struct {
	ConversationID defs.ConversationID
	SessionID      defs.SessionID
	TurnID         defs.TurnID
	SystemPrompt   string
	MaxSteps       int
	InitialHistory []*defs.Item
	// DrainSteer 在每次调用模型前被调用，取出运行期间收到的补充输入并注入时间线。
	DrainSteer func() []string
	// ApproveTool 在高危工具调用前向宿主请求确认；返回 false 时拦截该调用。
	ApproveTool func(ctx context.Context, req defs.ApprovalRequest) (bool, error)
	Model       ModelClient
	Workspace   workspace.Workspace
	LogStorage  storage.LogStorage
}

// NewAgentOpt 构造最小必填的 Agent 配置。
func NewAgentOpt(model ModelClient, ws workspace.Workspace, logStorage storage.LogStorage) AgentOpt {
	return AgentOpt{
		ConversationID: defs.ConversationID(defs.NewID("conv")),
		SessionID:      defs.SessionID(defs.NewID("sess")),
		SystemPrompt:   "You are Aura, a concise and capable coding assistant. Use tools to inspect and modify the workspace when needed.",
		MaxSteps:       defaultMaxSteps,
		Model:          model,
		Workspace:      ws,
		LogStorage:     logStorage,
	}
}

// NewAgent 创建并校验单次运行的 Agent 实例。
func NewAgent(opt AgentOpt) (Agent, error) {
	if opt.Model == nil {
		return nil, errors.New("model client is required")
	}
	if opt.Workspace == nil {
		return nil, errors.New("workspace is required")
	}
	if opt.LogStorage == nil {
		return nil, errors.New("log storage is required")
	}
	if opt.ConversationID == "" {
		opt.ConversationID = defs.ConversationID(defs.NewID("conv"))
	}
	if opt.SessionID == "" {
		opt.SessionID = defs.SessionID(defs.NewID("sess"))
	}
	if opt.MaxSteps <= 0 {
		opt.MaxSteps = defaultMaxSteps
	}
	initial := make([]*defs.Item, len(opt.InitialHistory))
	copy(initial, opt.InitialHistory)
	return &agentImpl{opt: opt, draftItems: initial}, nil
}

// Run 执行用户输入落盘、模型推理与工具并发执行主循环。
func (a *agentImpl) Run(ctx context.Context, userPrompt string, events chan<- *AgentEvent) (AgentResult, error) {
	if events != nil {
		defer close(events)
	}
	if strings.TrimSpace(userPrompt) == "" {
		return AgentResult{}, errors.New("user prompt is required")
	}

	userItem := &defs.Item{
		ID:        defs.ItemID(defs.NewID("item")),
		Kind:      defs.ItemKindMessage,
		CreatedAt: time.Now().UnixMilli(),
		Message: &defs.Message{
			Role: defs.RoleUser,
			Text: userPrompt,
		},
	}
	if err := a.recordItem(ctx, userItem, events); err != nil {
		return AgentResult{}, err
	}

	tools := builtinToolDefinitions()
	steps := 0
	for steps < a.opt.MaxSteps {
		if err := ctx.Err(); err != nil {
			return a.buildResult(steps), err
		}
		if a.opt.DrainSteer != nil {
			for _, steerText := range a.opt.DrainSteer() {
				if strings.TrimSpace(steerText) == "" {
					continue
				}
				steerItem := &defs.Item{
					ID:        defs.ItemID(defs.NewID("item")),
					Kind:      defs.ItemKindMessage,
					CreatedAt: time.Now().UnixMilli(),
					Message: &defs.Message{
						Role: defs.RoleUser,
						Text: steerText,
					},
				}
				if err := a.recordItem(ctx, steerItem, events); err != nil {
					return a.buildResult(steps), err
				}
			}
		}
		steps++

		msgID := defs.ItemID(defs.NewID("item"))
		req := ModelRequest{
			SystemPrompt: a.opt.SystemPrompt,
			History:      a.draftItems,
			Tools:        tools,
		}
		var (
			resp ModelResponse
			err  error
		)
		if streamer, ok := a.opt.Model.(StreamingModelClient); ok {
			resp, err = streamer.StreamComplete(ctx, req, func(delta StreamDelta) {
				if delta.Text != "" && events != nil {
					kind := delta.Kind
					if kind == "" {
						kind = defs.DeltaKindText
					}
					events <- &AgentEvent{IsDelta: true, DeltaKind: kind, ItemID: msgID, Delta: delta.Text}
				}
			})
		} else {
			resp, err = a.opt.Model.Complete(ctx, req)
		}
		if err != nil {
			errItem := &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindError,
				CreatedAt: time.Now().UnixMilli(),
				Error:     &defs.ErrorItem{Message: err.Error()},
			}
			if recErr := a.recordItem(ctx, errItem, events); recErr != nil {
				return a.buildResult(steps), errors.Join(err, recErr)
			}
			return a.buildResult(steps), err
		}

		if strings.TrimSpace(resp.Text) != "" || strings.TrimSpace(resp.Reasoning) != "" {
			msgItem := &defs.Item{
				ID:        msgID,
				Kind:      defs.ItemKindMessage,
				CreatedAt: time.Now().UnixMilli(),
				Message: &defs.Message{
					Role:      defs.RoleAssistant,
					Text:      resp.Text,
					Reasoning: resp.Reasoning,
				},
			}
			if err := a.recordItem(ctx, msgItem, events); err != nil {
				return a.buildResult(steps), err
			}
		}

		if len(resp.ToolCalls) == 0 {
			return a.buildResult(steps), nil
		}

		for _, call := range resp.ToolCalls {
			if call.CallID == "" {
				call.CallID = defs.NewID("call")
			}
			callItem := &defs.Item{
				ID:        defs.ItemID(defs.NewID("item")),
				Kind:      defs.ItemKindToolCall,
				CreatedAt: time.Now().UnixMilli(),
				ToolCall:  call,
			}
			if err := a.recordItem(ctx, callItem, events); err != nil {
				return a.buildResult(steps), err
			}
		}

		if err := a.executeAndRecordTools(ctx, resp.ToolCalls, events); err != nil {
			return a.buildResult(steps), err
		}
	}

	return a.buildResult(steps), fmt.Errorf("agent reached max steps (%d)", a.opt.MaxSteps)
}

func (a *agentImpl) recordItem(ctx context.Context, item *defs.Item, events chan<- *AgentEvent) error {
	if item.TurnID == "" && a.opt.TurnID != "" {
		item.TurnID = a.opt.TurnID
	}
	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if _, err := a.opt.LogStorage.Append(
		ctx,
		storage.StreamPath(a.opt.ConversationID),
		storage.StreamID(a.opt.SessionID),
		payload,
	); err != nil {
		return err
	}
	a.draftItems = append(a.draftItems, item)
	if events != nil {
		events <- &AgentEvent{Item: item}
	}
	return nil
}

// executeAndRecordTools 并发执行一批工具调用，按先完成先发布的顺序逐条落盘并推送结果（R12）。
func (a *agentImpl) executeAndRecordTools(ctx context.Context, calls []*defs.ToolCall, events chan<- *AgentEvent) error {
	resCh := make(chan *defs.ToolResult, len(calls))
	var wg sync.WaitGroup
	for _, call := range calls {
		wg.Add(1)
		go func(tc *defs.ToolCall) {
			defer wg.Done()
			resCh <- a.executeSingleTool(ctx, tc)
		}(call)
	}
	go func() {
		wg.Wait()
		close(resCh)
	}()

	var firstRecordErr error
	for res := range resCh {
		if firstRecordErr != nil {
			continue
		}
		resItem := &defs.Item{
			ID:         defs.ItemID(defs.NewID("item")),
			Kind:       defs.ItemKindToolResult,
			CreatedAt:  time.Now().UnixMilli(),
			ToolResult: res,
		}
		if err := a.recordItem(ctx, resItem, events); err != nil {
			firstRecordErr = err
		}
	}
	return firstRecordErr
}

func (a *agentImpl) executeSingleTool(ctx context.Context, call *defs.ToolCall) *defs.ToolResult {
	switch call.Name {
	case "list_dir":
		var args struct {
			Path string `json:"path"`
		}
		if len(call.Arguments) > 0 {
			if err := json.Unmarshal(call.Arguments, &args); err != nil {
				return toolError(call, fmt.Sprintf("invalid arguments: %v", err))
			}
		}
		entries, err := a.opt.Workspace.ReadDirectory(ctx, args.Path)
		if err != nil {
			return toolError(call, err.Error())
		}
		var b strings.Builder
		for _, e := range entries {
			if e.IsDir {
				fmt.Fprintf(&b, "%s/\n", e.Name)
			} else {
				fmt.Fprintf(&b, "%s (%d bytes)\n", e.Name, e.Size)
			}
		}
		return &defs.ToolResult{CallID: call.CallID, Name: call.Name, Output: b.String()}

	case "read_file":
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return toolError(call, fmt.Sprintf("invalid arguments: %v", err))
		}
		content, truncated, err := a.opt.Workspace.ReadFile(ctx, args.Path, 0)
		if err != nil {
			return toolError(call, err.Error())
		}
		if truncated {
			content += "\n...[truncated]"
		}
		return &defs.ToolResult{CallID: call.CallID, Name: call.Name, Output: content}

	case "write_file":
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return toolError(call, fmt.Sprintf("invalid arguments: %v", err))
		}
		if err := a.opt.Workspace.WriteFile(ctx, args.Path, []byte(args.Content), 0o644); err != nil {
			return toolError(call, err.Error())
		}
		return &defs.ToolResult{CallID: call.CallID, Name: call.Name, Output: fmt.Sprintf("wrote %d bytes to %s", len(args.Content), args.Path)}

	case "bash":
		var args struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return toolError(call, fmt.Sprintf("invalid arguments: %v", err))
		}
		if reason, risky := detectDangerousCommand(args.Command); risky && a.opt.ApproveTool != nil {
			approved, err := a.opt.ApproveTool(ctx, defs.ApprovalRequest{
				ID:       defs.NewID("appr"),
				CallID:   call.CallID,
				ToolName: call.Name,
				Summary:  args.Command,
				Reason:   reason,
			})
			if err != nil {
				return toolError(call, fmt.Sprintf("approval interrupted: %v", err))
			}
			if !approved {
				return toolError(call, "command rejected by user")
			}
		}
		res, err := a.opt.Workspace.RunCommand(ctx, workspace.CommandRequest{Command: args.Command})
		if err != nil {
			return toolError(call, err.Error())
		}
		out := fmt.Sprintf("exit_code=%d\n%s", res.ExitCode, res.Output)
		if res.TimedOut {
			out += "\n[timed out]"
		}
		if res.Truncated {
			out += "\n...[truncated]"
		}
		return &defs.ToolResult{
			CallID:  call.CallID,
			Name:    call.Name,
			Output:  out,
			IsError: res.ExitCode != 0 || res.TimedOut,
		}

	default:
		return toolError(call, fmt.Sprintf("unknown tool %q", call.Name))
	}
}

func (a *agentImpl) buildResult(steps int) AgentResult {
	items := make([]*defs.Item, len(a.draftItems))
	copy(items, a.draftItems)
	return AgentResult{
		ConversationID: a.opt.ConversationID,
		SessionID:      a.opt.SessionID,
		Items:          items,
		Steps:          steps,
	}
}

func toolError(call *defs.ToolCall, msg string) *defs.ToolResult {
	return &defs.ToolResult{
		CallID:  call.CallID,
		Name:    call.Name,
		Output:  msg,
		IsError: true,
	}
}

func detectDangerousCommand(cmd string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	rules := []struct {
		pattern string
		reason  string
	}{
		{"rm ", "删除文件或目录操作"},
		{"rm\t", "删除文件或目录操作"},
		{"git push", "推送代码到远端仓库"},
		{"git reset --hard", "强制重置工作区变更"},
		{"sudo ", "提权执行系统命令"},
		{"chmod ", "修改文件权限"},
		{"chown ", "修改文件所有者"},
		{"kill ", "终止系统进程"},
		{"killall ", "批量终止系统进程"},
	}
	for _, r := range rules {
		if strings.Contains(lower, r.pattern) {
			return r.reason, true
		}
	}
	return "", false
}

func builtinToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "list_dir",
			Description: "List files and subdirectories inside the workspace.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Directory path relative to workspace root"}},"additionalProperties":false}`),
		},
		{
			Name:        "read_file",
			Description: "Read UTF-8 text content from a file in the workspace.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"File path relative to workspace root"}},"required":["path"],"additionalProperties":false}`),
		},
		{
			Name:        "write_file",
			Description: "Write complete content to a file inside the workspace root.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}`),
		},
		{
			Name:        "bash",
			Description: "Execute a bash command inside the workspace directory.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}`),
		},
	}
}
