package harness

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"
)

// ProbeAll 探测本机可用的内置与外部执行引擎列表。
func ProbeAll(ctx context.Context) []Descriptor {
	out := []Descriptor{
		{
			ID:               IDBuiltin,
			Name:             "Aura Native",
			Protocol:         "native",
			Available:        true,
			StatusReason:     "内置流式工具循环（使用 Model Hub 当前模型）",
			SupportsSteer:    true,
			SupportsApproval: true,
			SupportsResume:   true,
		},
	}

	out = append(out, probeBinary(ctx, Descriptor{
		ID:               IDCodex,
		Name:             "Codex",
		Protocol:         "codex-app-server",
		Command:          "codex",
		SupportsSteer:    true,
		SupportsApproval: true,
		SupportsResume:   true,
	}, []string{"codex"}, "--version"))

	out = append(out, probeBinary(ctx, Descriptor{
		ID:               IDClaudeCode,
		Name:             "Claude Code",
		Protocol:         "acp",
		Command:          "claude-agent-acp",
		SupportsSteer:    false,
		SupportsApproval: true,
		SupportsResume:   true,
	}, []string{"claude-agent-acp", "claude"}, "--version"))

	out = append(out, probeBinary(ctx, Descriptor{
		ID:               IDAntigravity,
		Name:             "Antigravity",
		Protocol:         "acp",
		Command:          "agy",
		SupportsSteer:    false,
		SupportsApproval: true,
		SupportsResume:   true,
	}, []string{"agy"}, "--version"))

	return out
}

func probeBinary(ctx context.Context, base Descriptor, candidates []string, versionFlag string) Descriptor {
	var resolved string
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			resolved = p
			base.Command = c
			break
		}
	}
	if resolved == "" {
		base.Available = false
		base.StatusReason = "未在本机 PATH 中检测到 " + strings.Join(candidates, " / ")
		return base
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, resolved, versionFlag)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		base.Available = true
		base.StatusReason = "已检测到可执行文件 " + resolved
		return base
	}

	firstLine := strings.TrimSpace(strings.SplitN(out.String(), "\n", 2)[0])
	base.Available = true
	base.Version = firstLine
	base.StatusReason = "已就绪"
	return base
}
