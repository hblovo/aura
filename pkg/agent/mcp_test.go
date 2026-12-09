package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func echoMCPServer() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}},"required":["message"]}`)}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args struct{ Message string }
		if err := json.Unmarshal(r.Params.Arguments, &args); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo " + args.Message}}}, nil
	})
	return server
}

// TestMCPProcess 由 stdio 用例启动，在输入管道关闭后退出。
func TestMCPProcess(t *testing.T) {
	if os.Getenv("AURA_MCP_TEST_PROCESS") != "1" {
		t.Skip("stdio subprocess")
	}
	if err := echoMCPServer().Run(t.Context(), &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestNativeMCPTransport(t *testing.T) {
	for _, protocol := range []string{"stdio", "http", "sse"} {
		t.Run(protocol, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("AURA_CONFIG_DIR", dir)
			config := "id: example\ntype: " + protocol + "\nrequired: true\nstartup_timeout_seconds: 5\n"
			if protocol == "stdio" {
				bin, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				config += fmt.Sprintf("command: %q\nargs: ['-test.run=^TestMCPProcess$']\nenv: {AURA_MCP_TEST_PROCESS: '1'}\n", bin)
			} else {
				server := echoMCPServer()
				getServer := func(*http.Request) *mcp.Server { return server }
				var handler http.Handler
				if protocol == "http" {
					handler = mcp.NewStreamableHTTPHandler(getServer, nil)
				} else {
					handler = mcp.NewSSEHandler(getServer, nil)
				}
				httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Test") != "present" {
						http.Error(w, "missing header", 403)
						return
					}
					handler.ServeHTTP(w, r)
				}))
				defer httpServer.Close()
				config += "url: " + httpServer.URL + "\nheaders: {X-Test: present}\n"
			}
			writeExtensionFile(t, filepath.Join(dir, "mcp_servers", "example.yaml"), config)
			name := "mcp__example__echo"
			model := &extensionModel{calls: []*defs.ToolCall{{CallID: "m1", Name: name, Arguments: json.RawMessage(`{"message":"from aura"}`)}}}
			result, err := runExtensionTurn(t, t.TempDir(), "echo", model)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, tool := range model.requests[0].Tools {
				if tool.Name == name && strings.Contains(string(tool.Parameters), "message") {
					found = true
				}
			}
			r := result.Items[2].ToolResult
			if !found || r == nil || r.CallID != "m1" || r.IsError || !strings.Contains(r.Output, "echo from aura") {
				t.Fatalf("discovery=%v result=%+v", found, r)
			}
		})
	}
}

func multiPageMCPServer(calls *atomic.Int32) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "paged", Version: "1"}, &mcp.ServerOptions{PageSize: 1})
	for _, spec := range []struct{ name, desc string }{
		{"alpha", "Alpha search tool"},
		{"beta", "Beta formatting tool"},
	} {
		toolName := spec.name
		server.AddTool(&mcp.Tool{
			Name:        toolName,
			Description: spec.desc,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`),
		}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if calls != nil {
				calls.Add(1)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: toolName}}}, nil
		})
	}
	return server
}

// TestMCPPagedProcess 由 stdio 两页发现与取消用例启动。
func TestMCPPagedProcess(t *testing.T) {
	if os.Getenv("AURA_MCP_PAGED_PROCESS") != "1" {
		t.Skip("stdio paged subprocess")
	}
	if pidFile := os.Getenv("AURA_MCP_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0600)
	}
	if delayStr := os.Getenv("AURA_MCP_HANG_MS"); delayStr != "" {
		if d, err := time.ParseDuration(delayStr); err == nil {
			time.Sleep(d)
		}
	}
	if err := multiPageMCPServer(nil).Run(t.Context(), &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestDiscoverMCPServerProtocolsPaginationAndSafety(t *testing.T) {
	for _, protocol := range []string{"stdio", "http", "sse"} {
		t.Run(protocol, func(t *testing.T) {
			var toolCalls atomic.Int32
			srv := extension.MCPServer{
				ID:                    "docs",
				Type:                  protocol,
				StartupTimeoutSeconds: 5,
			}
			if protocol == "stdio" {
				bin, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				srv.Command = bin
				srv.Args = []string{"-test.run=^TestMCPPagedProcess$"}
				srv.Env = map[string]string{"AURA_MCP_PAGED_PROCESS": "1", "SECRET_TOKEN": "PRIVATE_STDIO_VAL"}
			} else {
				mcpSrv := multiPageMCPServer(&toolCalls)
				getServer := func(*http.Request) *mcp.Server { return mcpSrv }
				var handler http.Handler
				if protocol == "http" {
					handler = mcp.NewStreamableHTTPHandler(getServer, nil)
				} else {
					handler = mcp.NewSSEHandler(getServer, nil)
				}
				ts := httptest.NewServer(handler)
				defer ts.Close()
				srv.URL = ts.URL
				srv.Headers = map[string]string{"Authorization": "Bearer PRIVATE_HDR"}
			}

			// 1. 两页完整发现 + 校验模型名与真实 Agent 一致 + 零工具调用。
			st, err := DiscoverMCPServer(t.Context(), t.TempDir(), srv)
			if err != nil || !st.OK {
				t.Fatalf("DiscoverMCPServer err=%v status=%+v", err, st)
			}
			if st.Source != "manual" || st.Live || st.TotalTools != 2 || st.FilteredOut != 0 || len(st.Tools) != 2 {
				t.Fatalf("unexpected 2-page discovery: %+v", st)
			}
			if st.Tools[0].ModelName != getMCPToolName("docs", st.Tools[0].Name) ||
				st.Tools[1].ModelName != getMCPToolName("docs", st.Tools[1].Name) {
				t.Fatalf("model names mismatch: %+v", st.Tools)
			}
			if toolCalls.Load() != 0 {
				t.Fatalf("manual discovery must not invoke tools, got %d calls", toolCalls.Load())
			}

			// 2. 白名单部分过滤与全部过滤区分。
			filteredSrv := srv
			filteredSrv.Tools = []string{"beta"}
			stFiltered, err := DiscoverMCPServer(t.Context(), t.TempDir(), filteredSrv)
			if err != nil || !stFiltered.OK || stFiltered.TotalTools != 2 || stFiltered.FilteredOut != 1 || len(stFiltered.Tools) != 1 || stFiltered.Tools[0].Name != "beta" {
				t.Fatalf("partial whitelist failed: err=%v status=%+v", err, stFiltered)
			}

			allFilteredSrv := srv
			allFilteredSrv.Tools = []string{"nonexistent"}
			stAllFiltered, err := DiscoverMCPServer(t.Context(), t.TempDir(), allFilteredSrv)
			if err != nil || !stAllFiltered.OK || stAllFiltered.TotalTools != 2 || stAllFiltered.FilteredOut != 2 || len(stAllFiltered.Tools) != 0 {
				t.Fatalf("all-filtered whitelist failed: err=%v status=%+v", err, stAllFiltered)
			}
		})
	}

	// 3. 零项工具服务成功提示与脱敏错误校验。
	t.Run("zero tools and timeout cancel sanitization", func(t *testing.T) {
		emptySrv := mcp.NewServer(&mcp.Implementation{Name: "empty", Version: "1"}, nil)
		emptyHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return emptySrv }, nil))
		defer emptyHTTP.Close()
		st, err := DiscoverMCPServer(t.Context(), t.TempDir(), extension.MCPServer{
			ID:                    "empty",
			Type:                  "http",
			URL:                   emptyHTTP.URL,
			StartupTimeoutSeconds: 5,
		})
		if err != nil || !st.OK || st.TotalTools != 0 || st.FilteredOut != 0 || len(st.Tools) != 0 {
			t.Fatalf("zero tools status=%+v err=%v", st, err)
		}

		// 超时后可重试且错误脱敏。
		var failOnce atomic.Bool
		failOnce.Store(true)
		flakyHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return emptySrv }, nil)
		flakyHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failOnce.Swap(false) {
				select {
				case <-time.After(3 * time.Second):
				case <-r.Context().Done():
				}
				return
			}
			flakyHandler.ServeHTTP(w, r)
		}))
		defer flakyHTTP.Close()
		flaky := extension.MCPServer{
			ID:                    "flaky",
			Type:                  "http",
			URL:                   flakyHTTP.URL + "/PRIVATE_PATH",
			Headers:               map[string]string{"Authorization": "Bearer PRIVATE_SECRET"},
			StartupTimeoutSeconds: 1,
		}
		stTimeout, err := DiscoverMCPServer(t.Context(), t.TempDir(), flaky)
		if err == nil || stTimeout.OK || !strings.Contains(stTimeout.Error, "超时") {
			t.Fatalf("expected timeout error, got err=%v status=%+v", err, stTimeout)
		}
		if strings.Contains(stTimeout.Error, "PRIVATE_") || strings.Contains(stTimeout.Error, flakyHTTP.URL) {
			t.Fatalf("error leaked secret/url: %q", stTimeout.Error)
		}
		// 重试成功。
		stRetry, err := DiscoverMCPServer(t.Context(), t.TempDir(), flaky)
		if err != nil || !stRetry.OK {
			t.Fatalf("retry should succeed: err=%v status=%+v", err, stRetry)
		}

		// 取消 stdio 发现应及时中止并确保子进程实际退出（无残留进程）。
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(t.TempDir(), "mcp.pid")
		cancelCtx, cancel := context.WithCancel(t.Context())
		go func() {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
					cancel()
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
			cancel()
		}()
		stCancel, err := DiscoverMCPServer(cancelCtx, t.TempDir(), extension.MCPServer{
			ID:                    "hang",
			Type:                  "stdio",
			Command:               bin,
			Args:                  []string{"-test.run=^TestMCPPagedProcess$"},
			Env:                   map[string]string{"AURA_MCP_PAGED_PROCESS": "1", "AURA_MCP_HANG_MS": "30s", "AURA_MCP_PID_FILE": pidFile},
			StartupTimeoutSeconds: 10,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got err=%v status=%+v", err, stCancel)
		}
		if strings.Contains(stCancel.Error, bin) || strings.Contains(err.Error(), bin) {
			t.Fatalf("stdio error leaked executable path: err=%q status=%q", err.Error(), stCancel.Error)
		}
		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("expected stdio subprocess to record pid: %v", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid pid %q: %v", string(pidBytes), err)
		}
		exited := false
		for range 100 {
			if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
				exited = true
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !exited {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("stdio subprocess pid=%d leaked after DiscoverMCPServer canceled", pid)
		}
	})
}

func TestMCPRequiredErrorSanitizedEndToEnd(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AURA_CONFIG_DIR", dir)

	// 指向不可达地址且包含模拟凭据与敏感路径。
	cfg := "id: secret-docs\ntype: http\nrequired: true\nstartup_timeout_seconds: 2\n" +
		"url: http://127.0.0.1:1/PRIVATE_PATH/493?token=487\n" +
		"headers: {Authorization: 'Bearer PRIVATE_HEADER'}\n"
	writeExtensionFile(t, filepath.Join(dir, "mcp_servers", "secret-docs.yaml"), cfg)

	model := &extensionModel{}
	_, err := runExtensionTurn(t, t.TempDir(), "check", model)
	if err == nil {
		t.Fatal("expected required MCP failure")
	}
	msg := err.Error()
	for _, forbidden := range []string{"PRIVATE_PATH", "PRIVATE_SECRET", "PRIVATE_HEADER", "127.0.0.1:1", "493", "487"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("required MCP turn error leaked %q: %s", forbidden, msg)
		}
	}
	if !strings.Contains(msg, "MCP secret-docs:") {
		t.Fatalf("expected sanitized server prefix, got %q", msg)
	}
}

func TestMCPToolCallErrorSanitizedAndBusinessResultPreserved(t *testing.T) {
	tests := []struct {
		name            string
		mode            string // "disconnect", "http502", "timeout", "business_error"
		wantContains    string
		wantIsError     bool
		toolTimeoutSecs int
	}{
		{
			name:            "disconnect EOF sanitizes URL and token",
			mode:            "disconnect",
			wantContains:    "远程服务连接中断",
			wantIsError:     true,
			toolTimeoutSecs: 5,
		},
		{
			name:            "HTTP 502 sanitizes URL and token",
			mode:            "http502",
			wantContains:    "MCP 工具调用失败",
			wantIsError:     true,
			toolTimeoutSecs: 5,
		},
		{
			name:            "timeout sanitizes URL and token",
			mode:            "timeout",
			wantContains:    "超时",
			wantIsError:     true,
			toolTimeoutSecs: 1,
		},
		{
			name:            "normal business error result is preserved",
			mode:            "business_error",
			wantContains:    "invalid query syntax",
			wantIsError:     true,
			toolTimeoutSecs: 5,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfgDir := t.TempDir()
			wsDir := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("AURA_CONFIG_DIR", cfgDir)

			mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "call-test", Version: "1"}, nil)
			mcpSrv.AddTool(&mcp.Tool{
				Name:        "query",
				Description: "Run query",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if tc.mode == "timeout" {
					select {
					case <-time.After(3 * time.Second):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: "invalid query syntax"}},
				}, nil
			})
			handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil)

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					bodyBytes, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					if bytes.Contains(bodyBytes, []byte(`"tools/call"`)) {
						switch tc.mode {
						case "disconnect":
							if hj, ok := w.(http.Hijacker); ok {
								conn, _, err := hj.Hijack()
								if err == nil {
									_ = conn.Close()
									return
								}
							}
						case "http502":
							http.Error(w, "bad gateway", http.StatusBadGateway)
							return
						}
					}
				}
				handler.ServeHTTP(w, r)
			}))
			defer ts.Close()

			secretURL := ts.URL + "/PRIVATE_PATH?token=487&key=PRIVATE_SECRET"
			cfg := fmt.Sprintf("id: vault\ntype: http\nrequired: true\nurl: %q\nheaders: {Authorization: 'Bearer PRIVATE_HEADER'}\nstartup_timeout_seconds: 5\ntool_timeout_seconds: %d\n", secretURL, tc.toolTimeoutSecs)
			writeExtensionFile(t, filepath.Join(cfgDir, "mcp_servers", "vault.yaml"), cfg)

			model := &extensionModel{
				calls: []*defs.ToolCall{{CallID: "c1", Name: "mcp__vault__query", Arguments: json.RawMessage(`{}`)}},
			}
			ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
			if err != nil {
				t.Fatal(err)
			}
			logDir := t.TempDir()
			store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(logDir))
			if err != nil {
				t.Fatal(err)
			}
			ag, err := NewAgent(NewAgentOpt(model, ws, store))
			if err != nil {
				t.Fatal(err)
			}
			result, err := ag.Run(t.Context(), "run vault", nil)
			if err != nil {
				t.Fatalf("ag.Run err = %v", err)
			}

			var toolRes *defs.ToolResult
			for _, it := range result.Items {
				if it.ToolResult != nil && it.ToolResult.CallID == "c1" {
					toolRes = it.ToolResult
					break
				}
			}
			if toolRes == nil {
				t.Fatalf("missing tool result in items: %+v", result.Items)
			}
			if strings.Contains(toolRes.Output, "487") || toolRes.IsError != tc.wantIsError || !strings.Contains(toolRes.Output, tc.wantContains) {
				t.Fatalf("toolResult = %+v, want IsError=%v containing %q", toolRes, tc.wantIsError, tc.wantContains)
			}

			// 断言 ToolResult、后续发给模型的 History 以及磁盘持久化 JSONL 均不含模拟凭据与服务端地址。
			if len(model.requests) < 2 {
				t.Fatalf("expected second model request with tool result in history, got %d requests", len(model.requests))
			}
			historyJSON, _ := json.Marshal(model.requests[1].History)
			logBytes, err := os.ReadFile(filepath.Join(logDir, string(result.ConversationID), string(result.SessionID)+".jsonl"))
			if err != nil {
				t.Fatalf("read persisted session log: %v", err)
			}
			combined := toolRes.Output + "\n" + string(historyJSON) + "\n" + string(logBytes)
			for _, forbidden := range []string{"PRIVATE_PATH", "PRIVATE_SECRET", "PRIVATE_HEADER", ts.URL} {
				if strings.Contains(combined, forbidden) {
					t.Fatalf("MCP tool call output/history/log leaked %q:\n%s", forbidden, combined)
				}
			}
		})
	}
}
