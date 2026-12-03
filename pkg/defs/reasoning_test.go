package defs

import (
	"slices"
	"testing"
)

func TestModelEffortScale(t *testing.T) {
	for _, tc := range []struct {
		protocol, model string
		want            []string
	}{
		{"openai", "kimi-k3.1-pro", []string{"low", "high", "high", "max", "max"}},
		{"codex", "k3.1-pro-highspeed", []string{"low", "high", "high", "max", "max"}},
		{"openai", "deepseek-v4-pro", []string{"low", "high", "high", "high", "max"}},
		{"anthropic", "claude-opus-4-6", []string{"low", "medium", "high", "high", "max"}},
		{"anthropic", "claude-sonnet-5-5", []string{"low", "medium", "high", "xhigh", "max"}},
		{"gemini", "models/gemini-3.1-pro-preview", []string{"low", "medium", "high", "high", "high"}},
		{"gemini", "gemini-2.5-pro", []string{"128", "1024", "4096", "8192", "16384"}},
		{"openai", "gpt-4.1", []string{"", "", "", "", ""}},
	} {
		t.Run(tc.protocol+"/"+tc.model, func(t *testing.T) {
			var got []string
			for _, c := range effortScale {
				if !IsValidReasoningEffort(c.Value) || c.Label == "" {
					t.Fatalf("invalid choice %+v", c)
				}
				got = append(got, GetModelEffort(tc.protocol, tc.model, c.Value))
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if GetModelEffort(tc.protocol, tc.model, "") != "" {
				t.Fatal("default must omit override")
			}
		})
	}
}

func TestEffortChoices(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  []ReasoningEffort
	}{
		{"kimi-k3.1-pro", []ReasoningEffort{"low", "high", "max"}},
		{"gpt-5.2", []ReasoningEffort{"low", "medium", "high", "xhigh"}},
		{"gpt-5-pro", []ReasoningEffort{"high"}},
		{"gpt-4.1", nil},
	} {
		t.Run(tc.model, func(t *testing.T) {
			choices := GetEffortChoices("openai", tc.model)
			var got []ReasoningEffort
			for _, c := range choices {
				got = append(got, c.Value)
				for _, alias := range c.Aliases {
					if GetModelEffort("openai", tc.model, alias) != string(c.Value) {
						t.Fatalf("invalid alias: %+v", c)
					}
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
