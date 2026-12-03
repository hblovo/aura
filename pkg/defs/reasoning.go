package defs

import (
	"slices"
	"strings"
)

// ReasoningEffort 表示用户为下一轮选择的强度；空值使用模型默认策略。
type ReasoningEffort string

const (
	ReasoningEffortDefault ReasoningEffort = ""
	ReasoningEffortLow     ReasoningEffort = "low"
	ReasoningEffortMedium  ReasoningEffort = "medium"
	ReasoningEffortHigh    ReasoningEffort = "high"
	ReasoningEffortXHigh   ReasoningEffort = "xhigh"
	ReasoningEffortMax     ReasoningEffort = "max"
)

// EffortChoice 表示模型的一档强度及可映射到该档的历史偏好。
type EffortChoice struct {
	Value   ReasoningEffort   `json:"value"`
	Label   string            `json:"label"`
	Aliases []ReasoningEffort `json:"aliases,omitempty"`
}

var effortScale = [...]EffortChoice{
	{Value: ReasoningEffortLow, Label: "低"}, {Value: ReasoningEffortMedium, Label: "中"},
	{Value: ReasoningEffortHigh, Label: "高"}, {Value: ReasoningEffortXHigh, Label: "超高"},
	{Value: ReasoningEffortMax, Label: "最高"},
}

func effortIndex(effort ReasoningEffort) int {
	return slices.IndexFunc(effortScale[:], func(c EffortChoice) bool { return c.Value == effort })
}

// IsValidReasoningEffort 判断输入是否为统一档位或默认值？
func IsValidReasoningEffort(effort ReasoningEffort) bool {
	return effort == "" || effortIndex(effort) >= 0
}

// GetAdvertisedEffort 优先使用引擎声明的同名档位，缺档时向下取最近一级；低于下限时使用最低档。
func GetAdvertisedEffort(effort ReasoningEffort, supported []string) string {
	i := effortIndex(effort)
	if i < 0 {
		return ""
	}
	for j := i; j >= 0; j-- {
		v := string(effortScale[j].Value)
		if slices.Contains(supported, v) {
			return v
		}
	}
	for _, c := range effortScale[i+1:] {
		if slices.Contains(supported, string(c.Value)) {
			return string(c.Value)
		}
	}
	return ""
}

// 按模型系列边界匹配，带日期或速度后缀的模型沿用该系列规则。
func matchesModel(model string, ids ...string) bool {
	for _, id := range ids {
		if model == id || strings.HasPrefix(model, id+"-") {
			return true
		}
	}
	return false
}

// GetModelEffort 将统一档位映射到一次实际请求的能力；未知模型交由上游使用默认值。
func GetModelEffort(protocol, model string, effort ReasoningEffort) string {
	i := effortIndex(effort)
	if i < 0 {
		return ""
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if _, id, ok := strings.Cut(model, "/"); ok {
		model = id
	}
	if (protocol == "openai" || protocol == "codex" || protocol == "anthropic") && GetKimiDefaultEffort(model) != "" {
		return [...]string{"low", "high", "high", "max", "max"}[i]
	}
	if (protocol == "openai" || protocol == "codex" || protocol == "anthropic") && matchesModel(model, "deepseek-v4", "deepseek-flash") {
		return [...]string{"low", "high", "high", "high", "max"}[i]
	}
	three := [...]string{"low", "medium", "high", "high", "high"}
	four := [...]string{"low", "medium", "high", "xhigh", "xhigh"}
	switch protocol {
	case "openai", "codex":
		switch {
		case strings.HasPrefix(model, "gpt-6"):
			return string(effort)
		case matchesModel(model, "gpt-5-pro", "o1-pro", "o3-pro"):
			return "high"
		case matchesModel(model, "gpt-5.2-pro", "gpt-5.4-pro", "gpt-5.5-pro"):
			return [...]string{"medium", "medium", "high", "xhigh", "xhigh"}[i]
		case matchesModel(model, "gpt-5.2", "gpt-5.3", "gpt-5.4", "gpt-5.5", "gpt-5.1-codex-max"):
			return four[i]

		case matchesModel(model, "gpt-5", "gpt-5.1", "o1", "o3", "o4-mini"):
			return three[i]

		}
	case "anthropic":
		switch {
		case matchesModel(model, "claude-opus-5", "claude-opus-4-7", "claude-opus-4-8", "claude-sonnet-5", "claude-haiku-5-5", "claude-fable-5", "claude-mythos-5"):
			return string(effort)
		case matchesModel(model, "claude-opus-4-6", "claude-sonnet-4-6"):
			return [...]string{"low", "medium", "high", "high", "max"}[i]
		case matchesModel(model, "claude-opus-4-5"):
			return three[i]
		}
	case "gemini":
		switch {
		case model == "gemini-2.5-pro" || model == "gemini-2.5-flash" || model == "gemini-2.5-flash-lite":
			return [...]string{"128", "1024", "4096", "8192", "16384"}[i]
		case matchesModel(model, "gemini-3.1-flash-lite-image"):
			return ""
		case matchesModel(model, "gemini-4-neon", "gemini-4-hydrogen"):
			return four[i]
		case matchesModel(model, "gemini-3-pro"):
			return [...]string{"low", "low", "high", "high", "high"}[i]
		case matchesModel(model, "gemini-3.1-pro", "gemini-3-flash", "gemini-3.1-flash-lite", "gemini-3.5-flash-lite", "gemini-3.6-flash", "gemini-3.8-flash", "gemini-4-carbon", "gemini-4-argon"):
			return three[i]
		}
	}
	return ""
}

// GetKimiDefaultEffort 返回 Kimi 模型在未指定强度时的档位，供有状态的引擎恢复默认。
func GetKimiDefaultEffort(model string) string {
	if _, id, ok := strings.Cut(model, "/"); ok {
		model = id
	}
	switch {
	case matchesModel(model, "kimi-k3.1-pro", "k3.1-pro", "kimi-k3", "k3"):
		return "high"
	case matchesModel(model, "kimi-k2.8", "k2.8", "kimi-for-coding"):
		return "max"
	}
	return ""
}

// GetEffortChoices 仅返回模型实际可选的档位，同一上游值只占一个刻度。
func GetEffortChoices(protocol, model string) []EffortChoice {
	choices := []EffortChoice{}
	for _, c := range effortScale {
		choices = appendEffectiveChoice(choices, c, GetModelEffort(protocol, model, c.Value))
	}
	return choices
}

// GetAdvertisedEffortChoices 生成外部引擎协商后的可选档位。
func GetAdvertisedEffortChoices(supported []string) []EffortChoice {
	choices := []EffortChoice{}
	for _, c := range effortScale {
		choices = appendEffectiveChoice(choices, c, GetAdvertisedEffort(c.Value, supported))
	}
	return choices
}

func appendEffectiveChoice(choices []EffortChoice, requested EffortChoice, effective string) []EffortChoice {
	if effective == "" {
		return choices
	}
	index := effortIndex(ReasoningEffort(effective))
	if index < 0 {
		// 数字预算通过原档位提交，名称直接展示该档对应的 token 数。
		requested.Label = effective + " tokens"
		return append(choices, requested)
	}
	if i := slices.IndexFunc(choices, func(c EffortChoice) bool { return c.Value == ReasoningEffort(effective) }); i >= 0 {
		if requested.Value != choices[i].Value {
			choices[i].Aliases = append(choices[i].Aliases, requested.Value)
		}
		return choices
	}
	c := effortScale[index]
	if requested.Value != c.Value {
		c.Aliases = []ReasoningEffort{requested.Value}
	}
	return append(choices, c)
}
