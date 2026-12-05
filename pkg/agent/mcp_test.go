package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hblovo/aura/pkg/defs"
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
