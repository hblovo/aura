package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hblovo/aura/pkg/agent"
	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/storage/file"
	"github.com/hblovo/aura/pkg/workspace"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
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
	fmt.Println("Aura MVP CLI")
	fmt.Println("  aura demo                 Run a local zero-key end-to-end tool loop demo")
	fmt.Println("  aura run \"<prompt>\"       Run against an OpenAI-compatible API (AURA_API_KEY, AURA_BASE_URL, AURA_MODEL)")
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

// demoModel 是内置零依赖演示模型，用于在不配置 API Key 时验证真实工具执行与 JSONL 落盘主链。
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
