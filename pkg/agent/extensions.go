package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/hblovo/aura/pkg/defs"
	"github.com/hblovo/aura/pkg/extension"
	"github.com/hblovo/aura/pkg/workspace"
)

func (a *agentImpl) loadExtensions(ctx context.Context) (string, error) {
	dir, err := extension.GetDirectory()
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	ws := a.opt.Workspace
	a.catalog, err = extension.LoadCatalog(dir, ws.GetRootDirectory(), home)
	if err != nil {
		return "", err
	}
	rules, err := workspace.GetAgentsInstructions(ctx, ws, home)
	if err != nil {
		return "", err
	}
	var contextText strings.Builder
	contextText.WriteString(rules)
	a.memory = workspace.NewMemoryFiles(dir, ws.GetRootDirectory())
	for _, path := range []string{"user/MEMORY.md", "project/MEMORY.md"} {
		text, truncated, err := a.memory.Read(path, workspace.MemoryIndexLimit)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.Warn("读取记忆索引失败", "path", path, "error", err)
			continue
		}
		fmt.Fprintf(&contextText, "\n已保存的跨会话记忆 (%s)\n%s\n", path, strings.ToValidUTF8(text, ""))
		if truncated {
			contextText.WriteString("索引已截断，可用 read_file executor=memory 读取。\n")
		}
	}
	if len(a.catalog.Skills) > 0 {
		contextText.WriteString("\n可用技能（按需使用 read_file 读取对应 SKILL.md）：\n")
		for _, name := range slices.Sorted(maps.Keys(a.catalog.Skills)) {
			s := a.catalog.Skills[name]
			fmt.Fprintf(&contextText, "/%s — %s (%s)\n", name, s.Description, s.Path)
		}
	}
	return contextText.String(), nil
}

var skillReference = regexp.MustCompile(`^/(skill:)?([a-z0-9]+(-[a-z0-9]+)*:)?[a-z0-9]+(-[a-z0-9]+)*$`)

func (a *agentImpl) getPromptContext(ctx context.Context, prompt string) (string, error) {
	var text strings.Builder
	seen := map[string]bool{}
	for _, token := range strings.Fields(prompt) {
		if !skillReference.MatchString(token) {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(token, "/"), "skill:")
		s, ok := a.catalog.Skills[name]
		if !ok {
			if strings.HasPrefix(token, "/skill:") {
				return "", fmt.Errorf("skill %q is not available", name)
			}
			continue
		}
		if !seen[name] {
			body, err := s.GetContent()
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&text, "\n用户引用的技能 %s (%s)\n%s\n", name, s.Path, body)
			seen[name] = true
		}
	}
	out, err := a.runHooks(ctx, hookInput{Event: "UserPromptSubmit", Prompt: prompt})
	if err != nil {
		return "", err
	}
	if out.Block != "" {
		return "", fmt.Errorf("UserPromptSubmit: %s", out.Block)
	}
	text.WriteString(out.Context)
	return text.String(), nil
}

func (a *agentImpl) getExtendedHistory(userItem *defs.Item, extra string) []*defs.Item {
	history := a.getTurnHistory(userItem)
	if extra == "" {
		return history
	}
	contextItem := &defs.Item{Kind: defs.ItemKindMessage, Message: &defs.Message{Role: defs.RoleUser, Text: extra}}
	return append([]*defs.Item{contextItem}, history...)
}

func (a *agentImpl) executeWithHooks(ctx context.Context, call *defs.ToolCall) (*defs.ToolResult, error) {
	event := hookInput{Event: "PreToolUse", ToolName: call.Name, CallID: call.CallID, Arguments: call.Arguments}
	pre, err := a.runHooks(ctx, event)
	if err != nil {
		return toolError(call, err.Error()), err
	}
	if pre.Block != "" {
		return toolError(call, "PreToolUse: "+pre.Block), nil
	}
	effective := *call
	if pre.Arguments != nil {
		effective.Arguments = pre.Arguments
	}
	result := a.executeSingleTool(ctx, &effective)
	event.Event = "PostToolUse"
	event.Arguments = effective.Arguments
	event.Result = result
	post, err := a.runHooks(ctx, event)
	if err != nil {
		result.Output += "\n" + err.Error()
		result.IsError = true
		return result, err
	}
	if pre.Arguments != nil {
		result.Output += "\nPreToolUse updatedInput: " + string(effective.Arguments)
	}
	for _, extra := range []string{pre.Context, post.Context, post.Block} {
		if extra != "" {
			result.Output += "\n" + extra
		}
	}
	if post.Block != "" {
		result.IsError = true
	}
	return result, nil
}
