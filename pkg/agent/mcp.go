package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPToolInfo 描述向模型暴露的单个 MCP 工具展示信息，不含凭据或本地命令。
type MCPToolInfo struct {
	Name        string          `json:"name"`
	ModelName   string          `json:"model_name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// MCPServerStatus 记录单个 MCP 服务在会话中的最近一次发现摘要。
type MCPServerStatus struct {
	ServerID      string        `json:"server_id"`
	Source        string        `json:"source"`
	Live          bool          `json:"live"`
	OK            bool          `json:"ok"`
	CheckedAt     int64         `json:"checked_at,omitempty"`
	LastSuccessAt int64         `json:"last_success_at,omitempty"`
	TurnID        defs.TurnID   `json:"turn_id,omitempty"`
	TotalTools    int           `json:"total_tools"`
	FilteredOut   int           `json:"filtered_out,omitempty"`
	Tools         []MCPToolInfo `json:"tools,omitempty"`
	Error         string        `json:"error,omitempty"`
	ConfigVersion string        `json:"config_version,omitempty"`
}

// CloneMCPStatuses 深拷贝一组 MCP 发现摘要，避免跨 goroutine 共享切片。
func CloneMCPStatuses(list []MCPServerStatus) []MCPServerStatus {
	if len(list) == 0 {
		return nil
	}
	out := make([]MCPServerStatus, len(list))
	for i, s := range list {
		out[i] = CloneMCPStatus(s)
	}
	return out
}

// CloneMCPStatus 深拷贝单个 MCP 发现摘要。
func CloneMCPStatus(s MCPServerStatus) MCPServerStatus {
	if len(s.Tools) > 0 {
		tools := make([]MCPToolInfo, len(s.Tools))
		for i, t := range s.Tools {
			cp := t
			if t.Parameters != nil {
				cp.Parameters = append(json.RawMessage(nil), t.Parameters...)
			}
			tools[i] = cp
		}
		s.Tools = tools
	}
	return s
}

type mcpSession struct {
	client *mcp.ClientSession
	cancel context.CancelFunc
}

type mcpTool struct {
	session   *mcp.ClientSession
	transport string
	name      string
	timeout   time.Duration
}

// mcpSafeError 对外只暴露脱敏后的错误文本，仅保留取消与超时哨兵以维持 errors.Is 语义。
type mcpSafeError struct {
	serverID string
	message  string
	cause    error
}

func (e *mcpSafeError) Error() string {
	if e.serverID != "" {
		return fmt.Sprintf("MCP %s: %s", e.serverID, e.message)
	}
	return e.message
}

func (e *mcpSafeError) Unwrap() error {
	return e.cause
}

func newSafeMCPError(ctx context.Context, s extension.MCPServer, err error, timedOut bool) (string, error) {
	var cause error
	switch {
	case timedOut && ctx.Err() == nil:
		cause = context.DeadlineExceeded
		err = context.DeadlineExceeded
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		cause = context.Canceled
		err = context.Canceled
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		cause = context.DeadlineExceeded
		err = context.DeadlineExceeded
	}
	msg := sanitizeMCPError(err, s)
	return msg, &mcpSafeError{serverID: s.ID, message: msg, cause: cause}
}

// DiscoverMCPServer 使用原生初始化、分页、白名单与命名规则执行一次只读工具发现，并在返回前释放连接和进程。
func DiscoverMCPServer(ctx context.Context, workspaceDir string, s extension.MCPServer) (MCPServerStatus, error) {
	_, _, _, _, status, err := connectAndDiscoverMCPServer(ctx, workspaceDir, s, nil, false)
	status.Source = "manual"
	status.Live = false
	return status, err
}

func (a *agentImpl) connectServers(ctx context.Context, servers []extension.MCPServer) ([]ToolDefinition, []MCPServerStatus, error) {
	var tools []ToolDefinition
	var statuses []MCPServerStatus
	a.mcpTools = map[string]mcpTool{}
	workspaceDir := a.opt.Workspace.GetRootDirectory()
	for _, s := range servers {
		if s.Disabled {
			continue
		}
		session, cancel, targets, defsList, status, err := connectAndDiscoverMCPServer(ctx, workspaceDir, s, a.mcpTools, true)
		status.Source = "turn"
		status.TurnID = a.opt.TurnID
		status.Live = err == nil
		statuses = append(statuses, status)
		if err != nil {
			if s.Required || ctx.Err() != nil {
				return nil, statuses, err
			}
			slog.Warn("跳过不可用的 MCP 服务", "server", s.ID, "error", err)
			continue
		}
		for name, t := range targets {
			a.mcpTools[name] = t
		}
		a.mcpSessions = append(a.mcpSessions, mcpSession{session, cancel})
		tools = append(tools, defsList...)
	}
	return tools, statuses, nil
}

func connectAndDiscoverMCPServer(
	ctx context.Context,
	workspaceDir string,
	s extension.MCPServer,
	existingNames map[string]mcpTool,
	keepOpen bool,
) (*mcp.ClientSession, context.CancelFunc, map[string]mcpTool, []ToolDefinition, MCPServerStatus, error) {
	now := time.Now().UnixMilli()
	status := MCPServerStatus{
		ServerID:      s.ID,
		CheckedAt:     now,
		ConfigVersion: s.ConfigHash(),
	}
	// SSE 的首个 GET 在握手后继续承载回复，启动超时只约束握手和发现阶段。
	start, cancel := context.WithCancel(ctx)
	var timedOut atomic.Bool
	timer := time.AfterFunc(time.Duration(cmp.Or(s.StartupTimeoutSeconds, 30))*time.Second, func() {
		timedOut.Store(true)
		cancel()
	})
	connected := false
	defer func() {
		timer.Stop()
		if !connected || !keepOpen {
			cancel()
		}
	}()
	var transport mcp.Transport
	if s.Type == "stdio" {
		cmd := exec.CommandContext(start, s.Command, s.Args...)
		cmd.Dir = workspaceDir
		cmd.Env = os.Environ()
		for k, v := range s.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		transport = &mcp.CommandTransport{Command: cmd, TerminateDuration: 500 * time.Millisecond}
	} else {
		endpoint, _ := url.Parse(s.URL)
		client := &http.Client{Transport: mcpHTTPTransport{endpoint: endpoint, headers: s.Headers}}
		if s.Type == "sse" {
			transport = &mcp.SSEClientTransport{Endpoint: s.URL, HTTPClient: client}
		} else {
			transport = &mcp.StreamableClientTransport{Endpoint: s.URL, HTTPClient: client}
		}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "aura", Version: "1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	session, err := client.Connect(start, transport, nil)
	if err != nil {
		msg, safeErr := newSafeMCPError(ctx, s, err, timedOut.Load())
		status.Error = msg
		return nil, nil, nil, nil, status, safeErr
	}
	defer func() {
		if !connected || !keepOpen {
			_ = session.Close()
		}
	}()
	targets := map[string]mcpTool{}
	var definitions []ToolDefinition
	var toolInfos []MCPToolInfo
	totalTools := 0
	filteredOut := 0
	if caps := session.InitializeResult().Capabilities; caps != nil && caps.Tools != nil {
		for tool, err := range session.Tools(start, nil) {
			if err != nil {
				msg, safeErr := newSafeMCPError(ctx, s, err, timedOut.Load())
				status.Error = msg
				return nil, nil, nil, nil, status, safeErr
			}
			totalTools++
			if len(s.Tools) > 0 && !slices.Contains(s.Tools, tool.Name) {
				filteredOut++
				continue
			}
			name := getMCPToolName(s.ID, tool.Name)
			if _, ok := targets[name]; ok {
				msg, safeErr := newSafeMCPError(ctx, s, fmt.Errorf("duplicate tool %q", name), false)
				status.Error = msg
				return nil, nil, nil, nil, status, safeErr
			}
			if _, ok := existingNames[name]; ok {
				msg, safeErr := newSafeMCPError(ctx, s, fmt.Errorf("duplicate tool %q", name), false)
				status.Error = msg
				return nil, nil, nil, nil, status, safeErr
			}
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil {
				msg, safeErr := newSafeMCPError(ctx, s, err, false)
				status.Error = msg
				return nil, nil, nil, nil, status, safeErr
			}
			targets[name] = mcpTool{session: session, transport: s.Type, name: tool.Name, timeout: time.Duration(cmp.Or(s.ToolTimeoutSeconds, 300)) * time.Second}
			definitions = append(definitions, ToolDefinition{Name: name, Description: tool.Description, Parameters: schema})
			toolInfos = append(toolInfos, MCPToolInfo{
				Name:        tool.Name,
				ModelName:   name,
				Description: tool.Description,
				Parameters:  schema,
			})
		}
	}
	if !timer.Stop() {
		msg, safeErr := newSafeMCPError(ctx, s, context.DeadlineExceeded, true)
		status.Error = msg
		return nil, nil, nil, nil, status, safeErr
	}
	connected = true
	status.OK = true
	status.CheckedAt = time.Now().UnixMilli()
	status.LastSuccessAt = status.CheckedAt
	status.TotalTools = totalTools
	status.FilteredOut = filteredOut
	status.Tools = toolInfos
	if !keepOpen {
		return nil, nil, nil, definitions, status, nil
	}
	return session, cancel, targets, definitions, status, nil
}

// 传输错误文本可能包含凭据和 URL，只返回预定义的错误描述。
func sanitizeMCPError(err error, s extension.MCPServer) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "检查已取消"
	}
	msg := err.Error()
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(msg), "timed out") {
		return "连接或发现超时"
	}
	if strings.Contains(msg, "duplicate tool") {
		return "发现重复的工具名称"
	}
	if strings.Contains(msg, "outside configured origin") {
		return "服务重定向超出已配置来源"
	}
	if s.Type == "stdio" {
		if errors.Is(err, exec.ErrNotFound) || strings.Contains(msg, "no such file") || strings.Contains(msg, "executable file not found") {
			return "启动本机进程失败：未找到可执行文件"
		}
		return "启动或连接本机进程失败"
	}
	return "连接远程 MCP 服务失败"
}

var invalidToolChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func getMCPToolName(id, name string) string {
	raw := "mcp__" + id + "__" + name
	safe := invalidToolChar.ReplaceAllString(raw, "_")
	if safe != raw || len(safe) > 64 {
		hash := sha256.Sum256([]byte(raw))
		return fmt.Sprintf("%s_%x", safe[:min(47, len(safe))], hash[:8])
	}
	return safe
}

type mcpHTTPTransport struct {
	endpoint *url.URL
	headers  map[string]string
}

func (t mcpHTTPTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.EqualFold(r.URL.Host, t.endpoint.Host) || r.URL.Scheme != t.endpoint.Scheme {
		return nil, fmt.Errorf("MCP request outside configured origin")
	}
	req := r.Clone(r.Context())
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (t mcpTool) call(ctx context.Context, call *defs.ToolCall) *defs.ToolResult {
	callCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	result, err := t.session.CallTool(callCtx, &mcp.CallToolParams{Name: t.name, Arguments: call.Arguments})
	if err != nil {
		return toolError(call, sanitizeMCPCallError(ctx, callCtx, err, t.transport))
	}
	data, err := json.Marshal(result)
	if err != nil {
		return toolError(call, "序列化 MCP 工具结果失败")
	}
	return &defs.ToolResult{CallID: call.CallID, Name: call.Name, Output: string(data), IsError: result.IsError}
}

func sanitizeMCPCallError(parentCtx, callCtx context.Context, err error, transport string) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(parentCtx.Err(), context.Canceled) {
		return "MCP 工具调用已取消"
	}
	msg := err.Error()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) || strings.Contains(strings.ToLower(msg), "timed out") {
		return "MCP 工具调用超时"
	}
	if strings.Contains(msg, "outside configured origin") {
		return "MCP 工具调用失败：服务重定向超出已配置来源"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(msg, "EOF") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "broken pipe") {
		if transport == "stdio" {
			return "MCP 工具调用失败：本机服务连接中断"
		}
		return "MCP 工具调用失败：远程服务连接中断"
	}
	return "MCP 工具调用失败"
}
