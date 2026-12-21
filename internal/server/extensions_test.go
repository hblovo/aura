package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/harness"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/session"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestExtensionViews(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AURA_CONFIG_DIR", config)
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(root))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(stubModel{}, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	opt := NewServerOpt("", "secret", rt)
	opt.Workspace = ws
	srv, err := NewServer(opt)
	if err != nil {
		t.Fatal(err)
	}

	put := func(path, content string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("config/skills/check/SKILL.md", "---\ndescription: User skill\n---\nSKILL_BODY")
	put("config/plugins/docs/.aura-plugin/plugin.yaml", "name: docs\nversion: '2'\n")
	put("config/hooks/guard.yaml", "hooks:\n  PreToolUse:\n    - matcher: Read\n      hooks: [{type: command, command: PRIVATE_COMMAND}]\n")
	put("config/mcp_servers/wiki.yaml", "id: wiki\ntype: http\nurl: https://example.org/PRIVATE_URL\nheaders: {Authorization: PRIVATE_KEY}\n")
	put("AGENTS.md", "RULES")
	put("config/memory/user/MEMORY.md", strings.Repeat("m", workspace.MemoryIndexLimit)+"PRIVATE_TAIL")

	for _, tc := range []struct {
		name, path string
		anonymous  bool
		status     int
		want       []string
	}{
		{"目录鉴权", "", true, 401, nil},
		{"正文鉴权", "/skills/check", true, 401, nil},
		{"上下文鉴权", "/context", true, 401, nil},
		{"目录仅含展示字段", "", false, 200, []string{`"source":"用户"`, `"matcher":"Read"`, `"name":"docs"`, `"id":"wiki"`}},
		{"按名称预览", "/skills/check", false, 200, []string{"SKILL_BODY"}},
		{"拒绝路径", "/skills/..%2FAGENTS.md", false, 404, nil},
		{"规则与记忆上限", "/context", false, 200, []string{"RULES", "8 KiB"}},
		{"配置损坏", "", false, 422, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status == 422 {
				t.Setenv("AURA_CONFIG_DIR", filepath.Join(root, "broken"))
				put("broken/hooks/broken.yaml", "PRIVATE_CONFIG: [")
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/extensions"+tc.path, nil)
			if !tc.anonymous {
				req.Header.Set("Authorization", "Bearer secret")
			}
			res := httptest.NewRecorder()
			srv.Handler().ServeHTTP(res, req)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d", res.Code, tc.status)
			}
			if !tc.anonymous && res.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("扩展内容应禁止缓存")
			}
			body := res.Body.String()
			if strings.Contains(body, "PRIVATE_") || (tc.path == "" && strings.Contains(body, "SKILL_BODY")) {
				t.Fatal("响应泄露了私有配置或正文")
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("缺少 %q", want)
				}
			}
		})
	}
}

func TestPluginToggleAndMCPDiscoverAPI(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	root := t.TempDir()
	config := filepath.Join(root, "config")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AURA_CONFIG_DIR", config)

	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(root))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(stubModel{}, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Run(ctx) }()
	defer func() { cancel(); <-rtDone }()

	opt := NewServerOpt("", "secret", rt)
	opt.Workspace = ws
	srv, err := NewServer(opt)
	if err != nil {
		t.Fatal(err)
	}

	putFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "api-mcp", Version: "1"}, nil)
	mcpSrv.AddTool(&mcp.Tool{
		Name:        "search",
		Description: "Search API docs",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "unused"}}}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil))
	defer ts.Close()

	stdioMarker := filepath.Join(root, "stdio-spawned.txt")
	putFile("config/plugins/docs/.aura-plugin/plugin.yaml", "name: docs\nversion: '1.0'\n")
	putFile("config/plugins/docs/skills/check/SKILL.md", "---\nname: check\ndescription: Check docs\n---\nBODY")
	putFile("config/mcp_servers/httpdocs.yaml", "id: httpdocs\ntype: http\nurl: "+ts.URL+"\nstartup_timeout_seconds: 5\n")
	putFile("config/mcp_servers/disabled.yaml", "id: disabled\ntype: http\nurl: "+ts.URL+"\ndisabled: true\n")
	putFile("config/mcp_servers/stdio.yaml", "id: stdio\ntype: stdio\ncommand: /bin/sh\nargs: ['-c', 'echo spawned > "+stdioMarker+"']\n")

	doReq := func(method, path string, body any, authed bool) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		if authed {
			req.Header.Set("Authorization", "Bearer secret")
		}
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, req)
		return res
	}

	// 1. 打开目录不得启动任何 stdio 进程。
	res := doReq(http.MethodGet, "/api/v1/extensions", nil, true)
	if res.Code != http.StatusOK {
		t.Fatalf("GET /extensions status=%d body=%s", res.Code, res.Body.String())
	}
	if _, err := os.Stat(stdioMarker); !os.IsNotExist(err) {
		t.Fatal("opening catalog must not spawn stdio MCP process")
	}
	var cat extensionCatalog
	if err := json.Unmarshal(res.Body.Bytes(), &cat); err != nil {
		t.Fatal(err)
	}
	if cat.Version == "" || len(cat.Plugins) != 1 || len(cat.Skills) != 1 {
		t.Fatalf("unexpected catalog: %+v", cat)
	}

	// 2. 插件启停鉴权、缺少版本返回 400、停用、幂等重复、版本冲突与不存在。
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/docs/enabled", map[string]any{"enabled": false, "version": cat.Version}, false); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth toggle status=%d, want 401", r.Code)
	}
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/docs/enabled", map[string]any{"enabled": false}, true); r.Code != http.StatusBadRequest {
		t.Fatalf("missing version status=%d, want 400", r.Code)
	}
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/missing/enabled", map[string]any{"enabled": false, "version": cat.Version}, true); r.Code != http.StatusNotFound {
		t.Fatalf("missing plugin status=%d, want 404", r.Code)
	}
	rDisable := doReq(http.MethodPut, "/api/v1/extensions/plugins/docs/enabled", map[string]any{"enabled": false, "version": cat.Version}, true)
	if rDisable.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rDisable.Code, rDisable.Body.String())
	}
	// 用旧版本再次提交返回 409。
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/docs/enabled", map[string]any{"enabled": true, "version": cat.Version}, true); r.Code != http.StatusConflict {
		t.Fatalf("stale version status=%d, want 409", r.Code)
	}
	var toggleRes struct {
		Version string `json:"version"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal(rDisable.Body.Bytes(), &toggleRes); err != nil {
		t.Fatal(err)
	}
	// 相同状态重复提交返回 200。
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/docs/enabled", map[string]any{"enabled": false, "version": toggleRes.Version}, true); r.Code != http.StatusOK {
		t.Fatalf("idempotent disable status=%d, want 200", r.Code)
	}

	// 3. 损坏插件自救：GET 返回 422 但仍含脱敏 plugins 列表，可停用自救，重新启用返回 422。
	putFile("config/plugins/bad/.aura-plugin/plugin.yaml", "name: PRIVATE_BAD_NAME\n")
	rBroken := doReq(http.MethodGet, "/api/v1/extensions", nil, true)
	if rBroken.Code != http.StatusUnprocessableEntity {
		t.Fatalf("broken catalog status=%d, want 422", rBroken.Code)
	}
	if strings.Contains(rBroken.Body.String(), "PRIVATE_") {
		t.Fatalf("broken catalog leaked private data: %s", rBroken.Body.String())
	}
	var brokenCat extensionCatalog
	if err := json.Unmarshal(rBroken.Body.Bytes(), &brokenCat); err != nil || len(brokenCat.Plugins) != 2 {
		t.Fatalf("broken catalog should still list installed plugins: err=%v body=%s", err, rBroken.Body.String())
	}
	rRescue := doReq(http.MethodPut, "/api/v1/extensions/plugins/bad/enabled", map[string]any{"enabled": false, "version": brokenCat.Version}, true)
	if rRescue.Code != http.StatusOK {
		t.Fatalf("rescue disable status=%d body=%s", rRescue.Code, rRescue.Body.String())
	}
	var rescueRes struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(rRescue.Body.Bytes(), &rescueRes)
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/bad/enabled", map[string]any{"enabled": true, "version": rescueRes.Version}, true); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("re-enable broken plugin status=%d, want 422", r.Code)
	}

	// 4. 手动按会话发现 MCP 工具 API。
	conv, err := rt.CreateConversation(ctx, "mcp test")
	if err != nil {
		t.Fatal(err)
	}
	if r := doReq(http.MethodPost, "/api/v1/conversations/"+string(conv.ID)+"/mcp/httpdocs/discover", nil, false); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth discover status=%d, want 401", r.Code)
	}
	if r := doReq(http.MethodPost, "/api/v1/conversations/"+string(conv.ID)+"/mcp/disabled/discover", nil, true); r.Code != http.StatusConflict {
		t.Fatalf("disabled server discover status=%d, want 409", r.Code)
	}
	if r := doReq(http.MethodPost, "/api/v1/conversations/"+string(conv.ID)+"/mcp/missing/discover", nil, true); r.Code != http.StatusNotFound {
		t.Fatalf("missing server discover status=%d, want 404", r.Code)
	}
	rDisc := doReq(http.MethodPost, "/api/v1/conversations/"+string(conv.ID)+"/mcp/httpdocs/discover", nil, true)
	if rDisc.Code != http.StatusOK {
		t.Fatalf("discover status=%d body=%s", rDisc.Code, rDisc.Body.String())
	}
	var st agent.MCPServerStatus
	if err := json.Unmarshal(rDisc.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.OK || len(st.Tools) != 1 || st.Tools[0].ModelName != "mcp__httpdocs__search" {
		t.Fatalf("unexpected discover status: %+v", st)
	}
	snap, err := rt.GetSnapshot(ctx, conv.ID)
	if err != nil || len(snap.MCPServers) != 1 || snap.MCPServers[0].ServerID != "httpdocs" {
		t.Fatalf("snapshot missing recorded MCP discovery: err=%v mcp=%+v", err, snap.MCPServers)
	}

	// 5. 并发 MCP 发现：第一个请求阻塞期间，第二个同会话同服务请求必须返回 409。
	slowEntered := make(chan struct{}, 2)
	slowRelease := make(chan struct{})
	slowHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil)
	var slowFirst atomic.Bool
	slowTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slowFirst.Swap(true) {
			slowEntered <- struct{}{}
			select {
			case <-slowRelease:
			case <-r.Context().Done():
				return
			}
		}
		slowHandler.ServeHTTP(w, r)
	}))
	defer slowTS.Close()
	putFile("config/mcp_servers/slowdocs.yaml", "id: slowdocs\ntype: http\nurl: "+slowTS.URL+"\nstartup_timeout_seconds: 5\n")

	firstResCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstResCh <- doReq(http.MethodPost, "/api/v1/conversations/"+string(conv.ID)+"/mcp/slowdocs/discover", nil, true)
	}()
	<-slowEntered
	if rBusy := doReq(http.MethodPost, "/api/v1/conversations/"+string(conv.ID)+"/mcp/slowdocs/discover", nil, true); rBusy.Code != http.StatusConflict {
		close(slowRelease)
		t.Fatalf("concurrent discover status=%d, want 409 body=%s", rBusy.Code, rBusy.Body.String())
	}
	close(slowRelease)
	if rFirst := <-firstResCh; rFirst.Code != http.StatusOK {
		t.Fatalf("first slow discover status=%d body=%s", rFirst.Code, rFirst.Body.String())
	}
}

type blockingTurnModel struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

func (m *blockingTurnModel) Complete(ctx context.Context, _ agent.ModelRequest) (agent.ModelResponse, error) {
	m.mu.Lock()
	m.calls++
	callNum := m.calls
	m.mu.Unlock()
	if callNum == 1 {
		close(m.started)
		select {
		case <-m.release:
		case <-ctx.Done():
			return agent.ModelResponse{}, ctx.Err()
		}
	}
	return agent.ModelResponse{Text: "done"}, nil
}

type noopExternalSession struct{}

func (noopExternalSession) GetHarnessID() harness.ID                                     { return harness.IDCodex }
func (noopExternalSession) Steer(context.Context, string) error                          { return harness.ErrSteerUnsupported }
func (noopExternalSession) RunTurn(context.Context, string, harness.TurnCallbacks) error { return nil }
func (noopExternalSession) GetNativeThreadID() string                                    { return "" }
func (noopExternalSession) Close() error                                                 { return nil }

func TestRunningTurnPluginDisableAndConflictEndpoints(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	root := t.TempDir()
	config := filepath.Join(root, "config")
	storeDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AURA_CONFIG_DIR", config)

	putFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	putFile("config/plugins/docs/.aura-plugin/plugin.yaml", "name: docs\nversion: '1'\n")
	putFile("config/plugins/docs/skills/check/SKILL.md", "---\nname: check\ndescription: Check\n---\nPLUGIN_SKILL_BODY")
	putFile("config/mcp_servers/httpdocs.yaml", "id: httpdocs\ntype: http\nurl: http://127.0.0.1:1/unused\nstartup_timeout_seconds: 2\n")

	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(root))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
	if err != nil {
		t.Fatal(err)
	}
	model := &blockingTurnModel{started: make(chan struct{}), release: make(chan struct{})}
	rtOpt := runtime.NewRuntimeOpt(model, ws, store)
	rtOpt.HarnessFactories[harness.IDCodex] = func(string, string) (harness.ExternalSession, error) {
		return noopExternalSession{}, nil
	}
	rt, err := runtime.NewRuntime(rtOpt)
	if err != nil {
		t.Fatal(err)
	}
	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Run(ctx) }()
	defer func() { cancel(); <-rtDone }()

	srvOpt := NewServerOpt("", "secret", rt)
	srvOpt.Workspace = ws
	srv, err := NewServer(srvOpt)
	if err != nil {
		t.Fatal(err)
	}

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer secret")
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, req)
		return res
	}

	// 创建两个内置会话与一个外部引擎会话。
	conv1, err := rt.CreateConversation(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	conv2, err := rt.CreateConversation(ctx, "c2")
	if err != nil {
		t.Fatal(err)
	}
	extConv, err := rt.CreateConversationWithHarness(ctx, "ext", harness.IDCodex, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 外部引擎手动发现必须返回 409。
	if r := doReq(http.MethodPost, "/api/v1/conversations/"+string(extConv.ID)+"/mcp/httpdocs/discover", nil); r.Code != http.StatusConflict {
		t.Fatalf("external harness discover status=%d, want 409", r.Code)
	}

	// 启动 conv1 第 1 轮（携带 /docs:check），阻塞在模型调用期间。
	if _, err := rt.SubmitInput(ctx, conv1.ID, runtime.SubmitInputRequest{Text: "/docs:check turn1", Mode: session.InputModeNormal}); err != nil {
		t.Fatal(err)
	}
	<-model.started

	// 运行期间手动 MCP 发现必须返回 409。
	if r := doReq(http.MethodPost, "/api/v1/conversations/"+string(conv1.ID)+"/mcp/httpdocs/discover", nil); r.Code != http.StatusConflict {
		close(model.release)
		t.Fatalf("running turn discover status=%d, want 409", r.Code)
	}

	// 运行期间停用 docs 插件：第 1 轮继续完成且已带入 PLUGIN_SKILL_BODY。
	var cat extensionCatalog
	_ = json.Unmarshal(doReq(http.MethodGet, "/api/v1/extensions", nil).Body.Bytes(), &cat)
	if r := doReq(http.MethodPut, "/api/v1/extensions/plugins/docs/enabled", map[string]any{"enabled": false, "version": cat.Version}); r.Code != http.StatusOK {
		close(model.release)
		t.Fatalf("disable during running turn status=%d body=%s", r.Code, r.Body.String())
	}
	close(model.release)

	waitIdleTurns := func(id defs.ConversationID, wantTurns int) session.Snapshot {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap, err := rt.GetSnapshot(ctx, id)
			if err == nil && len(snap.Turns) == wantTurns && snap.Status == session.StatusIdle {
				return snap
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %d idle turns on %s", wantTurns, id)
		return session.Snapshot{}
	}

	snap1 := waitIdleTurns(conv1.ID, 1)
	if !strings.Contains(snap1.Items[0].Message.InputContext, "PLUGIN_SKILL_BODY") {
		t.Fatalf("running turn 1 should keep its loaded plugin context: %+v", snap1.Items[0].Message)
	}

	// 第 2 轮（以及共享配置目录的 conv2）立即生效：不再注入 PLUGIN_SKILL_BODY。
	if _, err := rt.SubmitInput(ctx, conv1.ID, runtime.SubmitInputRequest{Text: "/docs:check turn2", Mode: session.InputModeNormal}); err != nil {
		t.Fatal(err)
	}
	snap2 := waitIdleTurns(conv1.ID, 2)
	var turn2User *defs.Item
	for _, it := range snap2.Items {
		if it.TurnID == snap2.Turns[1].TurnID && it.Message != nil && it.Message.Role == defs.RoleUser {
			turn2User = it
		}
	}
	if turn2User == nil || strings.Contains(turn2User.Message.InputContext, "PLUGIN_SKILL_BODY") {
		t.Fatalf("turn 2 should not see disabled plugin skill: %+v", turn2User)
	}

	if _, err := rt.SubmitInput(ctx, conv2.ID, runtime.SubmitInputRequest{Text: "/docs:check conv2", Mode: session.InputModeNormal}); err != nil {
		t.Fatal(err)
	}
	snapConv2 := waitIdleTurns(conv2.ID, 1)
	if strings.Contains(snapConv2.Items[0].Message.InputContext, "PLUGIN_SKILL_BODY") {
		t.Fatalf("second conversation sharing config dir must also see disabled plugin: %+v", snapConv2.Items[0].Message)
	}
}

func TestPluginUpdateAndUninstallHTTP(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("AURA_CONFIG_DIR", cfg)
	wsDir := t.TempDir()
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(wsDir))
	if err != nil {
		t.Fatal(err)
	}
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(&blockingTurnModel{started: make(chan struct{}), release: make(chan struct{})}, ws, store))
	if err != nil {
		t.Fatal(err)
	}
	srvOpt := NewServerOpt("127.0.0.1:0", "secret", rt)
	srvOpt.Workspace = ws
	srv, err := NewServer(srvOpt)
	if err != nil {
		t.Fatal(err)
	}
	handler := srv.Handler()

	// 安装一个本地来源插件。
	src := t.TempDir()
	putFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	putFile(filepath.Join(src, ".aura-plugin", "plugin.yaml"), "name: helper\nversion: \"1.0\"\n")
	if _, err := extension.InstallPlugin(t.Context(), cfg, src); err != nil {
		t.Fatal(err)
	}
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	var cat extensionCatalog
	_ = json.Unmarshal(doReq(http.MethodGet, "/api/v1/extensions", nil).Body.Bytes(), &cat)
	if len(cat.Plugins) != 1 || cat.Plugins[0].Source == nil || cat.Plugins[0].Source.Type != "local" || cat.Plugins[0].Source.Location != "" {
		t.Fatalf("expected sanitized local plugin source in extensions response: %+v", cat.Plugins)
	}

	// 缺少版本返回 400；多份 JSON 垃圾返回 400；过期版本返回 409。
	if r := doReq(http.MethodPost, "/api/v1/extensions/plugins/helper/update", map[string]any{}); r.Code != http.StatusBadRequest {
		t.Fatalf("update missing version = %d, want 400", r.Code)
	}
	junkReq := httptest.NewRequest(http.MethodPost, "/api/v1/extensions/plugins/helper/update", strings.NewReader(`{"version":"v1"}{"extra":true}`))
	junkReq.Header.Set("Authorization", "Bearer secret")
	junkRec := httptest.NewRecorder()
	handler.ServeHTTP(junkRec, junkReq)
	if junkRec.Code != http.StatusBadRequest {
		t.Fatalf("update trailing json = %d, want 400", junkRec.Code)
	}
	if r := doReq(http.MethodPost, "/api/v1/extensions/plugins/helper/update", map[string]any{"version": "stale"}); r.Code != http.StatusConflict {
		t.Fatalf("update stale version = %d, want 409", r.Code)
	}

	// 无变更更新返回 200 且 updated=false；损坏清单返回 422（不是 500）。
	noopRec := doReq(http.MethodPost, "/api/v1/extensions/plugins/helper/update", map[string]any{"version": cat.Version})
	var noopUpd extension.PluginUpdateResult
	_ = json.Unmarshal(noopRec.Body.Bytes(), &noopUpd)
	if noopRec.Code != http.StatusOK || noopUpd.Updated || noopUpd.CatalogVersion != cat.Version {
		t.Fatalf("noop update = (%d, %+v)", noopRec.Code, noopUpd)
	}
	putFile(filepath.Join(src, ".aura-plugin", "plugin.yaml"), "name: [invalid")
	if r := doReq(http.MethodPost, "/api/v1/extensions/plugins/helper/update", map[string]any{"version": cat.Version}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("broken manifest update status = %d, want 422 (body=%s)", r.Code, r.Body.String())
	}

	// 本地插件升级到 1.1 后调用 HTTP update 成功。
	putFile(filepath.Join(src, ".aura-plugin", "plugin.yaml"), "name: helper\nversion: \"1.1\"\n")
	updRec := doReq(http.MethodPost, "/api/v1/extensions/plugins/helper/update", map[string]any{"version": cat.Version})
	if updRec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", updRec.Code, updRec.Body.String())
	}
	var upd extension.PluginUpdateResult
	_ = json.Unmarshal(updRec.Body.Bytes(), &upd)
	if !upd.Updated || upd.Version != "1.1" {
		t.Fatalf("unexpected update response: %+v", upd)
	}

	// 卸载接口：缺版本 400、过期版本 409、正确版本 200。
	if r := doReq(http.MethodDelete, "/api/v1/extensions/plugins/helper", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("uninstall missing version = %d, want 400", r.Code)
	}
	if r := doReq(http.MethodDelete, "/api/v1/extensions/plugins/helper?version=stale", nil); r.Code != http.StatusConflict {
		t.Fatalf("uninstall stale version = %d, want 409", r.Code)
	}
	if r := doReq(http.MethodDelete, "/api/v1/extensions/plugins/helper?version="+upd.CatalogVersion, nil); r.Code != http.StatusOK {
		t.Fatalf("uninstall status=%d body=%s", r.Code, r.Body.String())
	}
}
