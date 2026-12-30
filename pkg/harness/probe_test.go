package harness

import (
	"slices"
	"testing"

	"github.com/hblovo/aura/pkg/modelhub"
)

func TestModelChoices(t *testing.T) {
	hub := modelhub.HubSnapshot{Providers: []modelhub.ProviderView{
		{ID: "local", Enabled: true, DefaultModel: "vendor/m", Models: []string{"vendor/m", "m2"}, Protocol: modelhub.ProtocolOpenAI, SupportsClaude: true},
		{ID: "anthropic", Enabled: true, DefaultModel: "vendor/m", Protocol: modelhub.ProtocolAnthropic, SupportsClaude: true},
		{ID: "off", DefaultModel: "vendor/m", Protocol: modelhub.ProtocolOpenAI},
	}}
	for _, tc := range []struct {
		id   ID
		want []string
	}{
		{IDBuiltin, []string{"default", "local/vendor/m", "local/m2", "anthropic/vendor/m"}},
		{IDCodex, []string{"default", "local/vendor/m", "local/m2"}},
		{IDClaudeCode, []string{"default", "local/vendor/m", "local/m2", "anthropic/vendor/m"}},
	} {
		t.Run(string(tc.id), func(t *testing.T) {
			engines := []Descriptor{{ID: tc.id, Available: true}, {ID: IDAntigravity}}
			var got []string
			for _, choice := range GetModelChoices(engines, hub) {
				if choice.Engine != tc.id {
					t.Fatal(choice)
				}
				if choice.Target == nil {
					got = append(got, "default")
				} else {
					got = append(got, choice.Target.ProviderID+"/"+choice.Target.Model)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
