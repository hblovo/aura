package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
)

// hookInput 是生命周期事件发生时交给命令的标准输入。
type hookInput struct {
	Event          string              `json:"hook_event_name"`
	SessionID      defs.ConversationID `json:"session_id"`
	TurnID         defs.TurnID         `json:"turn_id"`
	Directory      string              `json:"cwd"`
	Source         string              `json:"source,omitempty"`
	Prompt         string              `json:"prompt,omitempty"`
	ToolName       string              `json:"tool_name,omitempty"`
	CallID         string              `json:"tool_use_id,omitempty"`
	Arguments      json.RawMessage     `json:"tool_input,omitempty"`
	Result         *defs.ToolResult    `json:"tool_response,omitempty"`
	LastMessage    string              `json:"last_assistant_message,omitempty"`
	StopHookActive bool                `json:"stop_hook_active,omitempty"`
}

type hookOutput struct {
	Continue   *bool  `json:"continue"`
	StopReason string `json:"stopReason"`
	Decision   string `json:"decision"`
	Reason     string `json:"reason"`
	Specific   struct {
		Context    string          `json:"additionalContext"`
		Permission string          `json:"permissionDecision"`
		Reason     string          `json:"permissionDecisionReason"`
		Updated    json.RawMessage `json:"updatedInput"`
	} `json:"hookSpecificOutput"`
}

type hookOutcome struct {
	Context, Block string
	Arguments      json.RawMessage
}

var errHookStop = errors.New("turn stopped by hook")

func (a *agentImpl) runHooks(ctx context.Context, input hookInput) (hookOutcome, error) {
	var outcome hookOutcome
	input.SessionID = a.opt.ConversationID
	input.TurnID = a.opt.TurnID
	input.Directory = a.opt.Workspace.GetRootDirectory()
	var extra []string
	for _, h := range a.catalog.Hooks[input.Event] {
		if h.Matcher != nil && (input.ToolName != "" || input.Source != "") && !h.Matcher.MatchString(cmp.Or(input.ToolName, input.Source)) {
			continue
		}
		out, err := runHookCommand(ctx, h, input)
		if err != nil {
			if ctx.Err() != nil {
				return outcome, ctx.Err()
			}
			if h.OnFailure == "block" {
				outcome.Block = err.Error()
				break
			}
			slog.Warn("Hook 执行失败", "event", input.Event, "error", err)
			continue
		}
		if out.Continue != nil && !*out.Continue {
			return outcome, fmt.Errorf("%w: %s", errHookStop, cmp.Or(out.StopReason, input.Event))
		}
		if out.Decision == "block" || (input.Event == "PreToolUse" && out.Specific.Permission == "deny") {
			outcome.Block = cmp.Or(out.Specific.Reason, out.Reason, "blocked by hook")
			break
		}
		if input.Event == "PreToolUse" && len(out.Specific.Updated) > 0 && string(out.Specific.Updated) != "null" {
			outcome.Arguments = out.Specific.Updated
			input.Arguments = outcome.Arguments
		}
		if out.Specific.Context != "" {
			extra = append(extra, out.Specific.Context)
		}
	}
	outcome.Context = strings.Join(extra, "\n\n")
	return outcome, nil
}

type hookBuffer struct {
	data      bytes.Buffer
	truncated bool
}

func (b *hookBuffer) Write(p []byte) (int, error) {
	n := min(len(p), (64<<10)-b.data.Len())
	b.data.Write(p[:n])
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

func runHookCommand(ctx context.Context, h extension.Hook, input hookInput) (hookOutput, error) {
	var out hookOutput
	data, err := json.Marshal(input)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cmp.Or(h.Timeout, 60))*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if h.Script != "" {
		cmd = exec.CommandContext(ctx, h.Script, h.Args...)
	} else {
		cmd = exec.CommandContext(ctx, "bash", "-c", h.Command)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Dir = input.Directory
	if h.PluginRoot != "" {
		cmd.Env = append(os.Environ(), "AURA_PLUGIN_ROOT="+h.PluginRoot, "OPENVAALA_PLUGIN_ROOT="+h.PluginRoot)
	}
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr hookBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 2 {
			out.Decision = "block"
			out.Reason = strings.TrimSpace(stderr.data.String())
			return out, nil
		}
		return out, fmt.Errorf("%s: %w: %s", input.Event, err, stderr.data.String())
	}
	if stdout.truncated {
		return out, errors.New("hook output exceeds 64 KiB")
	}
	body := strings.TrimSpace(stdout.data.String())
	if strings.HasPrefix(body, "{") {
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			return out, err
		}
		if input.Event == "PreToolUse" && out.Specific.Permission != "" && out.Specific.Permission != "allow" && out.Specific.Permission != "deny" {
			return out, fmt.Errorf("invalid permissionDecision %q", out.Specific.Permission)
		}
	} else if input.Event == "SessionStart" || input.Event == "UserPromptSubmit" {
		out.Specific.Context = body
	}
	return out, nil
}
