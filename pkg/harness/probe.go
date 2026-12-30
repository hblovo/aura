package harness

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/hblovo/aura/pkg/modelhub"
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

	out = append(out,
		probeBinary(ctx, Descriptor{ID: IDClaudeCode, Name: "Claude Code", Protocol: "acp", Command: "claude-agent-acp", SupportsApproval: true, SupportsResume: true}, []string{"claude-agent-acp"}, "--version"),
		Descriptor{ID: IDAntigravity, Name: "Antigravity", Protocol: "acp", Command: "agy acp", StatusReason: "Aura 尚未接入 Antigravity ACP"},
	)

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
		base.Available = false
		base.StatusReason = "无法获取 " + base.Command + " 版本"
		return base
	}

	firstLine := strings.TrimSpace(strings.SplitN(out.String(), "\n", 2)[0])
	base.Available = true
	base.Version = firstLine
	base.StatusReason = "已检测到 CLI，首次运行时连接引擎"
	return base
}

// GetModelChoices 仅列举已安装引擎和兼容来源，不触发模型调用或修改全局选择。
func GetModelChoices(engines []Descriptor, hub modelhub.HubSnapshot) []ModelChoice {
	var choices []ModelChoice
	for _, e := range engines {
		if !e.Available {
			continue
		}
		name, label := e.Name, "本机配置"
		if e.ID == IDBuiltin {
			name, label = "Aura", hub.ActiveLabel
			if hub.Active.Mode == modelhub.ActiveModeStartup && hub.StartupModelID == "" {
				label = "演示模式"
			}
		}
		choices = append(choices, ModelChoice{Engine: e.ID, EngineName: name, Source: label, Protocol: string(e.ID)})
		for _, p := range hub.Providers {
			if !p.Enabled || e.ID == IDCodex && p.Protocol != modelhub.ProtocolOpenAI || e.ID == IDClaudeCode && !p.SupportsClaude {
				continue
			}
			seen := map[string]bool{}
			for _, model := range append([]string{p.DefaultModel}, p.Models...) {
				if model == "" || seen[model] {
					continue
				}
				seen[model] = true
				choices = append(choices, ModelChoice{Engine: e.ID, EngineName: name, Source: p.Name, Logo: p.PresetID, Protocol: string(p.Protocol), Target: &modelhub.RouteTarget{ProviderID: p.ID, Model: model}})
			}
		}
	}
	return choices
}
