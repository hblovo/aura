package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hblovo/aura/internal/server"
	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/modelhub"
	"github.com/hblovo/aura/pkg/runtime"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
	qrcode "github.com/skip2/go-qrcode"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "app-server", "codex":
		if err := runCodexClient(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "subscription":
		if len(os.Args) != 4 || os.Args[2] != "login" || (os.Args[3] != "codex" && os.Args[3] != "claude") {
			fmt.Fprintln(os.Stderr, "usage: aura subscription login codex|claude")
			os.Exit(1)
		}
		exe, err := os.Executable()
		if err == nil {
			binary := filepath.Join(filepath.Dir(exe), "libexec", "magpie")
			// 将终端直接交给 Magpie 处理风险提示、回调和授权码。
			err = syscall.Exec(binary, []string{binary, "accounts", "add", os.Args[3]}, os.Environ())
		}
		fmt.Fprintln(os.Stderr, "请使用包含 Magpie 的 Aura 发行包", err)
		os.Exit(1)
	case "develop":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := runDevelop(ctx, os.Args[2:], os.Stderr)
		stop()
		if err != nil && !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "aura develop:", err)
			os.Exit(1)
		}
	case "plugin":
		if err := runPluginCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "aura serve failed: %v\n", err)
			os.Exit(1)
		}
	case "demo":
		if err := runDemo(context.Background()); err != nil {
			fmt.Fprintf(os.Stderr, "aura demo failed: %v\n", err)
			os.Exit(1)
		}
	case "run":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: aura run \"<prompt>\"")
			os.Exit(1)
		}
		prompt := strings.Join(os.Args[2:], " ")
		if err := runWithAPI(context.Background(), prompt); err != nil {
			fmt.Fprintf(os.Stderr, "aura run failed: %v\n", err)
			os.Exit(1)
		}
	default:
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("Aura — One Agent. Any Device. Anywhere.")
	fmt.Println("  aura app-server                     Serve Codex over stdio using AURA_URL")
	fmt.Println("  aura codex app                     Launch Codex Desktop against a running Aura on macOS")
	fmt.Println("  aura subscription login codex|claude   Authorize a local Magpie subscription")
	fmt.Println(`  aura develop [--test "go test -count=1 ./..."] "<task>"   Codex edits, Aura tests, Claude Code reviews`)
	fmt.Println("  aura serve [--addr 127.0.0.1:8790] [--token <secret> | --no-local-auth]   Start runtime server with embedded mobile PWA")
	fmt.Println("  aura plugin install [--ref <ref>] [--path <subdir>] <dir|git-url>  Install a native agent plugin")
	fmt.Println("  aura plugin update <plugin-id>                                     Update an installed plugin with rollback")
	fmt.Println("  aura plugin uninstall <plugin-id>                                  Uninstall an installed plugin")
	fmt.Println("  aura plugin <enable|disable> <plugin-id>                           Enable or disable an installed plugin")
	fmt.Println("  aura plugin list                                                   List installed plugins and their status")
	fmt.Println("  aura demo                                               Run a zero-key end-to-end tool loop demo")
	fmt.Println("  aura run \"<prompt>\"                                     Run once against an OpenAI-compatible API")
}

func runPluginCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aura plugin <install|update|uninstall|enable|disable|list> [arg]")
	}
	dir, err := extension.GetDirectory()
	if err != nil {
		return err
	}
	switch args[0] {
	case "install":
		fs := flag.NewFlagSet("plugin install", flag.ContinueOnError)
		ref := fs.String("ref", "", "git branch, tag, or commit to install")
		subpath := fs.String("path", "", "subdirectory inside the source repository or directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: aura plugin install [--ref <ref>] [--path <subdir>] <directory|https-git-url>")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		name, err := extension.InstallPluginWithOptions(ctx, dir, extension.InstallPluginOpt{
			Source:  fs.Arg(0),
			Ref:     *ref,
			Subpath: *subpath,
		})
		if err != nil {
			return err
		}
		fmt.Println("Installed plugin", name)
		return nil
	case "update":
		if len(args) != 2 {
			return errors.New("usage: aura plugin update <plugin-id>")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		res, err := extension.UpdatePlugin(ctx, dir, args[1], "")
		if err != nil {
			return err
		}
		if res.Updated {
			fmt.Printf("Updated plugin %s (%s -> %s)\n", res.ID, shortCommit(res.PreviousCommit, res.PreviousVersion), shortCommit(res.Commit, res.Version))
		} else {
			fmt.Printf("Plugin %s is already up to date (%s)\n", res.ID, shortCommit(res.Commit, res.Version))
		}
		return nil
	case "uninstall":
		if len(args) != 2 {
			return errors.New("usage: aura plugin uninstall <plugin-id>")
		}
		if _, err := extension.UninstallPlugin(dir, args[1], ""); err != nil {
			return err
		}
		fmt.Println("Uninstalled plugin", args[1])
		return nil
	case "enable", "disable":
		if len(args) != 2 {
			return fmt.Errorf("usage: aura plugin %s <plugin-id>", args[0])
		}
		enabled := args[0] == "enable"
		res, err := extension.SetPluginEnabled(dir, args[1], enabled, "")
		if err != nil {
			return err
		}
		if res.Enabled {
			fmt.Println("Enabled plugin", res.ID)
		} else {
			fmt.Println("Disabled plugin", res.ID)
		}
		return nil
	case "list":
		if len(args) != 1 {
			return errors.New("usage: aura plugin list")
		}
		plugins, _, err := extension.ListInstalledPlugins(dir)
		if err != nil {
			return err
		}
		for _, p := range plugins {
			detail := p.Version
			if p.Error != "" {
				detail = p.Error
			} else if p.Source != nil {
				src := p.Source.Type
				if p.Source.Ref != "" {
					src += "@" + p.Source.Ref
				}
				if p.Source.Commit != "" {
					src += "#" + p.Source.Commit[:min(7, len(p.Source.Commit))]
				}
				if p.Source.Subpath != "" {
					src += ":" + p.Source.Subpath
				}
				if detail != "" {
					detail += "\t" + src
				} else {
					detail = src
				}
			}
			fmt.Printf("%s\t%s\t%s\n", p.ID, p.Status, detail)
		}
		return nil
	default:
		return errors.New("usage: aura plugin <install|update|uninstall|enable|disable|list> [arg]")
	}
}

func shortCommit(commit, version string) string {
	if commit != "" {
		return commit[:min(7, len(commit))]
	}
	if version != "" {
		return version
	}
	return "unknown"
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8790", "listen address")
	tokenFlag := fs.String("token", "", "access token (auto-generated and saved in .aura/token if empty)")
	contextBudget := fs.Int("context-budget", agent.DefaultContextBudget, "estimated input token budget for the native agent")
	localNoAuth := fs.Bool("no-local-auth", false, "allow same-origin access on a loopback IP without a token")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *contextBudget < 1024 {
		return errors.New("--context-budget must be at least 1024 tokens")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(cwd))
	if err != nil {
		return err
	}
	storeDir := filepath.Join(cwd, ".aura", "conversations")
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
	if err != nil {
		return err
	}

	var token string
	if *localNoAuth && *tokenFlag != "" {
		return errors.New("--token and --no-local-auth are mutually exclusive")
	}
	if !*localNoAuth {
		token, err = loadOrCreateToken(filepath.Join(cwd, ".aura", "token"), *tokenFlag)
		if err != nil {
			return err
		}
	}

	model, startupID, err := buildModelClient()
	if err != nil {
		return err
	}

	configDir, err := extension.GetDirectory()
	if err != nil {
		return err
	}
	modeDesc := "demo mode (set AURA_API_KEY to use a live model)"
	if startupID != "" {
		modeDesc = "model=" + startupID
	}
	hubOpt := modelhub.NewModelHubOpt(
		filepath.Join(configDir, "model_hub.json"),
		model,
		modeDesc,
	)
	hubOpt.StartupModelID = startupID
	hub, err := modelhub.NewModelHub(hubOpt)
	if err != nil {
		return err
	}
	modeDesc = hub.GetSnapshot().ActiveLabel
	rtOpt := runtime.NewRuntimeOpt(hub, ws, store)
	rtOpt.ContextBudgetTokens = *contextBudget
	rtOpt.ModelHub = hub
	rt, err := runtime.NewRuntime(rtOpt)
	if err != nil {
		return err
	}
	srvOpt := server.NewServerOpt(*addr, token, rt)
	srvOpt.LocalNoAuth = *localNoAuth
	srvOpt.Workspace = ws
	srvOpt.ModelHub = hub
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	gateway := modelhub.NewLocalMagpie(modelhub.LocalMagpieOpt{
		Hub: hub, Binary: filepath.Join(filepath.Dir(executable), "libexec", "magpie"),
	})
	srvOpt.Magpie = gateway
	listening := make(chan net.Addr, 1)
	srvOpt.Listening = listening
	srv, err := server.NewServer(srvOpt)
	if err != nil {
		return err
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancelRun := context.WithCancel(sigCtx)
	defer cancelRun()

	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(runCtx) }()

	// 监听成功后再启动网关和会话，避免把用户引导到占用同一端口的旧服务。
	var bound net.Addr
	select {
	case err := <-srvDone:
		return err
	case bound = <-listening:
	}
	host, _, _ := net.SplitHostPort(*addr)
	_, port, _ := net.SplitHostPort(bound.String())
	listenAddr := net.JoinHostPort(host, port)

	gatewayDone := make(chan struct{})
	go func() {
		defer close(gatewayDone)
		gateway.Run(runCtx)
	}()
	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Run(runCtx) }()

	fmt.Printf("Aura Runtime listening on http://%s (%s)\n", listenAddr, modeDesc)
	if os.Getenv("AURA_HIDE_LOGIN") != "1" {
		localURL := fmt.Sprintf("http://%s/", listenAddr)
		if !*localNoAuth {
			localURL += "#token=" + token
		}
		fmt.Printf("Open PWA: %s\n", localURL)
		if lanURL := buildLANURL(listenAddr, token); lanURL != "" {
			fmt.Printf("Mobile LAN URL: %s\n", lanURL)
			if qr, err := qrcode.New(lanURL, qrcode.Medium); err == nil {
				fmt.Println(qr.ToSmallString(false))
			}
		}
	}

	var firstErr error
	select {
	case err := <-srvDone:
		cancelRun()
		rtErr := <-rtDone
		if sigCtx.Err() == nil {
			if err != nil {
				firstErr = err
			} else if rtErr != nil && rtErr != context.Canceled {
				firstErr = rtErr
			}
		}
	case err := <-rtDone:
		cancelRun()
		srvErr := <-srvDone
		if sigCtx.Err() == nil {
			if err != nil {
				firstErr = err
			} else if srvErr != nil && srvErr != context.Canceled {
				firstErr = srvErr
			}
		}
	}
	<-gatewayDone
	return firstErr
}

func loadOrCreateToken(tokenFile, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override), nil
	}
	if data, err := os.ReadFile(tokenFile); err == nil {
		if existing := strings.TrimSpace(string(data)); existing != "" {
			return existing, nil
		}
	}
	generated := defs.NewID("aura") + defs.NewID("")
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(tokenFile, []byte(generated+"\n"), 0o600); err != nil {
		return "", err
	}
	return generated, nil
}

func buildLANURL(addr, token string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (host != "0.0.0.0" && host != "" && host != "::") {
		return ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil || ipNet.IP.IsLoopback() {
				continue
			}
			return fmt.Sprintf("http://%s:%s/#token=%s", ipNet.IP.String(), port, token)
		}
	}
	return ""
}

func buildModelClient() (agent.ModelClient, string, error) {
	apiKey := os.Getenv("AURA_API_KEY")
	if strings.TrimSpace(apiKey) == "" {
		return &interactiveDemoModel{}, "", nil
	}
	baseURL := os.Getenv("AURA_BASE_URL")
	modelName := os.Getenv("AURA_MODEL")
	if modelName == "" {
		modelName = "gpt-4o-mini"
	}
	client, err := agent.NewOpenAIModelClient(agent.NewOpenAIModelClientOpt(baseURL, apiKey, modelName))
	if err != nil {
		return nil, "", err
	}
	return client, modelName, nil
}

func runDemo(ctx context.Context) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	return executeAgent(ctx, cwd, &demoModel{}, "Inspect this workspace and summarize what Aura files exist.")
}

func runWithAPI(ctx context.Context, prompt string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	baseURL := os.Getenv("AURA_BASE_URL")
	apiKey := os.Getenv("AURA_API_KEY")
	model := os.Getenv("AURA_MODEL")
	if model == "" {
		model = "gpt-4o-mini"
	}
	client, err := agent.NewOpenAIModelClient(agent.NewOpenAIModelClientOpt(baseURL, apiKey, model))
	if err != nil {
		return err
	}
	return executeAgent(ctx, cwd, client, prompt)
}

func executeAgent(ctx context.Context, rootDir string, model agent.ModelClient, prompt string) error {
	ws, err := workspace.NewLocalWorkspace(workspace.NewLocalWorkspaceOpt(rootDir))
	if err != nil {
		return err
	}
	storeDir := filepath.Join(rootDir, ".aura", "conversations")
	store, err := file.NewFileLogStorage(file.NewFileLogStorageOpt(storeDir))
	if err != nil {
		return err
	}

	ag, err := agent.NewAgent(agent.NewAgentOpt(model, ws, store))
	if err != nil {
		return err
	}

	events := make(chan *agent.AgentEvent, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range events {
			if ev.IsDelta || ev.Item == nil {
				continue
			}
			printItem(ev.Item)
		}
	}()

	res, err := ag.Run(ctx, prompt, events)
	<-done
	if err != nil {
		return err
	}

	fmt.Printf("\n[done] steps=%d items=%d log=%s\n",
		res.Steps,
		len(res.Items),
		filepath.Join(storeDir, string(res.ConversationID), string(res.SessionID)+".jsonl"),
	)
	return nil
}

func printItem(item *defs.Item) {
	switch item.Kind {
	case defs.ItemKindMessage:
		if item.Message != nil {
			fmt.Printf("[%s] %s\n", item.Message.Role, item.Message.Text)
		}
	case defs.ItemKindToolCall:
		if item.ToolCall != nil {
			fmt.Printf("[tool:call] %s %s\n", item.ToolCall.Name, string(item.ToolCall.Arguments))
		}
	case defs.ItemKindToolResult:
		if item.ToolResult != nil {
			preview := strings.TrimSpace(item.ToolResult.Output)
			if len(preview) > 200 {
				preview = preview[:200] + "..."
			}
			fmt.Printf("[tool:result] %s (err=%v): %s\n", item.ToolResult.Name, item.ToolResult.IsError, preview)
		}
	case defs.ItemKindError:
		if item.Error != nil {
			fmt.Printf("[error] %s\n", item.Error.Message)
		}
	}
}

// demoModel 是内置零依赖演示模型，用于单次 CLI demo 验证工具执行与 JSONL 落盘主链。
type demoModel struct {
	step int
}

func (m *demoModel) Complete(_ context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	m.step++
	switch m.step {
	case 1:
		return agent.ModelResponse{
			ToolCalls: []*defs.ToolCall{
				{CallID: "demo_1", Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)},
				{CallID: "demo_2", Name: "read_file", Arguments: json.RawMessage(`{"path":"go.mod"}`)},
			},
		}, nil
	case 2:
		return agent.ModelResponse{
			ToolCalls: []*defs.ToolCall{
				{CallID: "demo_3", Name: "bash", Arguments: json.RawMessage(`{"command":"go version"}`)},
			},
		}, nil
	default:
		return agent.ModelResponse{
			Text: fmt.Sprintf("Aura MVP Demo completed! Processed %d timeline items with parallel local tools and JSONL persistence.", len(req.History)),
		}, nil
	}
}

// interactiveDemoModel 用于无 API Key 时的 aura serve 交互式体验：首步检查目录，第二步回复用户。
type interactiveDemoModel struct{}

func (m *interactiveDemoModel) Complete(_ context.Context, req agent.ModelRequest) (agent.ModelResponse, error) {
	if len(req.Tools) == 0 && len(req.History) == 1 && req.History[0].Message != nil {
		excerpt := []rune(req.History[0].Message.Text)
		if len(excerpt) > 160 {
			excerpt = excerpt[:160]
		}
		return agent.ModelResponse{Text: "Demo 历史摘录：" + string(excerpt)}, nil
	}
	if len(req.History) > 0 && req.History[len(req.History)-1].Kind == defs.ItemKindMessage {
		return agent.ModelResponse{
			ToolCalls: []*defs.ToolCall{
				{CallID: defs.NewID("call"), Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)},
			},
		}, nil
	}
	return agent.ModelResponse{
		Text: fmt.Sprintf("Aura Demo 模式已收到你的指令并检查了当前工作区（当前时间线共 %d 条记录）。配置 AURA_API_KEY 后即可接入真实模型。", len(req.History)),
	}, nil
}
