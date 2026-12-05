package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpSession struct {
	client *mcp.ClientSession
	cancel context.CancelFunc
}

type mcpTool struct {
	session *mcp.ClientSession
	name    string
	timeout time.Duration
}

func (a *agentImpl) connectServers(ctx context.Context, servers []extension.MCPServer) ([]ToolDefinition, error) {
	var tools []ToolDefinition
	a.mcpTools = map[string]mcpTool{}
	for _, s := range servers {
		if s.Disabled {
			continue
		}
		defs, err := a.connectServer(ctx, s)
		if err != nil {
			if s.Required || ctx.Err() != nil {
				return nil, fmt.Errorf("MCP %s: %w", s.ID, err)
			}
			slog.Warn("跳过不可用的 MCP 服务", "server", s.ID, "error", err)
			continue
		}
		tools = append(tools, defs...)
	}
	return tools, nil
}

func (a *agentImpl) connectServer(ctx context.Context, s extension.MCPServer) ([]ToolDefinition, error) {
	// SSE 的首个 GET 在握手后继续承载回复，启动超时只约束握手和发现阶段。
	start, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(time.Duration(cmp.Or(s.StartupTimeoutSeconds, 30))*time.Second, cancel)
	connected := false
	defer func() {
		timer.Stop()
		if !connected {
			cancel()
		}
	}()
	var transport mcp.Transport
	if s.Type == "stdio" {
		cmd := exec.CommandContext(start, s.Command, s.Args...)
		cmd.Dir = a.opt.Workspace.GetRootDirectory()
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
		return nil, err
	}
	defer func() {
		if !connected {
			session.Close()
		}
	}()
	targets := map[string]mcpTool{}
	var definitions []ToolDefinition
	if caps := session.InitializeResult().Capabilities; caps != nil && caps.Tools != nil {
		for tool, err := range session.Tools(start, nil) {
			if err != nil {
				return nil, err
			}
			if len(s.Tools) > 0 && !slices.Contains(s.Tools, tool.Name) {
				continue
			}
			name := getMCPToolName(s.ID, tool.Name)
			if _, ok := targets[name]; ok {
				return nil, fmt.Errorf("duplicate tool %q", name)
			}
			if _, ok := a.mcpTools[name]; ok {
				return nil, fmt.Errorf("duplicate tool %q", name)
			}
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil {
				return nil, err
			}
			targets[name] = mcpTool{session: session, name: tool.Name, timeout: time.Duration(cmp.Or(s.ToolTimeoutSeconds, 300)) * time.Second}
			definitions = append(definitions, ToolDefinition{Name: name, Description: tool.Description, Parameters: schema})
		}
	}
	if !timer.Stop() {
		return nil, fmt.Errorf("MCP discovery timed out")
	}
	connected = true
	for name, t := range targets {
		a.mcpTools[name] = t
	}
	a.mcpSessions = append(a.mcpSessions, mcpSession{session, cancel})
	return definitions, nil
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
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	result, err := t.session.CallTool(ctx, &mcp.CallToolParams{Name: t.name, Arguments: call.Arguments})
	if err != nil {
		return toolError(call, err.Error())
	}
	data, err := json.Marshal(result)
	if err != nil {
		return toolError(call, err.Error())
	}
	return &defs.ToolResult{CallID: call.CallID, Name: call.Name, Output: string(data), IsError: result.IsError}
}
