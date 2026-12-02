package main

import (
	"context"
	"encoding/json"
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
	fmt.Println("  aura serve [--addr 127.0.0.1:8790] [--token <secret>]   Start runtime server with embedded mobile PWA")
	fmt.Println("  aura demo                                               Run a zero-key end-to-end tool loop demo")
	fmt.Println("  aura run \"<prompt>\"                                     Run once against an OpenAI-compatible API")
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8790", "listen address")
	tokenFlag := fs.String("token", "", "access token (auto-generated and saved in .aura/token if empty)")
	if err := fs.Parse(args); err != nil {
		return err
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

	token, err := loadOrCreateToken(filepath.Join(cwd, ".aura", "token"), *tokenFlag)
	if err != nil {
		return err
	}

	model, modeDesc, err := buildModelClient()
	if err != nil {
		return err
	}

	configDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	hub, err := modelhub.NewModelHub(modelhub.NewModelHubOpt(
		filepath.Join(configDir, "Aura", "model_hub.json"),
		model,
		modeDesc,
	))
	if err != nil {
		return err
	}
	modeDesc = hub.GetSnapshot().ActiveLabel
	rt, err := runtime.NewRuntime(runtime.NewRuntimeOpt(hub, ws, store))
	if err != nil {
		return err
	}
	srvOpt := server.NewServerOpt(*addr, token, rt)
	srvOpt.Workspace = ws
	srvOpt.ModelHub = hub
	srv, err := server.NewServer(srvOpt)
	if err != nil {
		return err
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancelRun := context.WithCancel(sigCtx)
	defer cancelRun()

	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Run(runCtx) }()

	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(runCtx) }()

	localURL := fmt.Sprintf("http://%s/#token=%s", *addr, token)
	fmt.Printf("Aura Runtime listening on http://%s (%s)\n", *addr, modeDesc)
	fmt.Printf("Open PWA: %s\n", localURL)
	if lanURL := buildLANURL(*addr, token); lanURL != "" {
		fmt.Printf("Mobile LAN URL: %s\n", lanURL)
		if qr, err := qrcode.New(lanURL, qrcode.Medium); err == nil {
			fmt.Println(qr.ToSmallString(false))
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
		return &interactiveDemoModel{}, "demo mode (set AURA_API_KEY to use a live model)", nil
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
	return client, "model=" + modelName, nil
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
