package model

import (
	"strings"
	"testing"

	"idp-host/internal/agent"
)

func thinkers() map[string]ProviderSettings {
	off := map[string]map[string]any{EffortOff: {"thinking": map[string]any{"type": "disabled"}}}
	return map[string]ProviderSettings{
		"ds":    {RoundTrip: true, ThinksByDefault: true, Models: []ModelSettings{{Match: "deepseek-*", Effort: off}}},
		"ds-nb": {RoundTrip: true, ThinksByDefault: true, Models: []ModelSettings{{Match: "other", Effort: off}}}, // no off for the model asked
		"local": {},
		"bare":  {ThinksByDefault: true}, // thinks by default and does not give its reasoning back
	}
}

func withTools(m agent.ModelProfile) *agent.Document {
	return &agent.Document{Definition: agent.Definition{Model: m, Tools: agent.ToolPolicy{Gateway: "edge", Allow: []string{"x"}}}}
}

// R10: a release with tools whose candidate thinks and cannot give its reasoning back is refused at the compile, naming the candidate.
func TestR10AToolsReleaseWithANonRoundTripCandidateIsRefusedAtCompile(t *testing.T) {
	s := thinkers()
	for _, c := range []struct {
		name string
		m    agent.ModelProfile
		want string // "" = accepted
	}{
		{"round trip, effort high", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: "high"}, ""},
		{"round trip, no effort (thinks by default)", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash"}, ""},
		{"round trip, effort off", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: "off"}, ""},
		{"effort high, a local fallback", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: "high", Fallbacks: []agent.ModelRef{{Provider: "local", Model: "m"}}}, "local/m"},
		{"effort high, local primary", agent.ModelProfile{Provider: "local", Model: "m", Effort: "high"}, "local/m"},
		{"no effort, a local fallback that does not think by default", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Fallbacks: []agent.ModelRef{{Provider: "local", Model: "m"}}}, ""},
		{"no effort, a thinking provider that keeps no reasoning", agent.ModelProfile{Provider: "bare", Model: "m"}, "bare/m"},
		{"effort off on that provider", agent.ModelProfile{Provider: "bare", Model: "m", Effort: "off"}, ""},
		{"a routing candidate that cannot", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: "low", Routing: &agent.Routing{Candidates: []agent.Candidate{{Provider: "local", Model: "m"}}}}, "local/m"},
		{"a round-trip model without an explicit off entry", agent.ModelProfile{Provider: "ds-nb", Model: "deepseek-flash", Effort: "high"}, "explicit effort off"},
	} {
		err := CheckThinking(s, withTools(c.m))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// without tools nothing of this applies, and a structured answer has none whatever the effort
	if err := CheckThinking(s, &agent.Document{Definition: agent.Definition{Model: agent.ModelProfile{Provider: "local", Model: "m", Effort: "high"}}}); err != nil {
		t.Errorf("no tools: %v", err)
	}
}

func TestTheEffectiveModeAndTheOffFragment(t *testing.T) {
	s := thinkers()
	if !s["ds"].Thinks("") || s["ds"].Thinks(EffortOff) || !s["ds"].Thinks(EffortLow) || s["local"].Thinks("") || !s["local"].Thinks(EffortHigh) {
		t.Error("Thinks")
	}
	if _, ok := s["ds"].OffFragment("deepseek-flash"); !ok {
		t.Error("off")
	}
	// the nearest level is never an off
	low := ProviderSettings{Models: []ModelSettings{{Match: "*", Effort: map[string]map[string]any{EffortLow: {"a": 1}}}}}
	if _, ok := low.OffFragment("m"); ok {
		t.Error("an off was found where none is written")
	}
	if got := EndpointID("openai", "https://API.DeepSeek.com/v1"); got != "openai|api.deepseek.com" {
		t.Errorf("%q", got)
	}
	if EndpointID("openai", "http://127.0.0.1:8080") == EndpointID("openai", "http://127.0.0.1:9090") || EndpointID("openai", "https://a.test") == EndpointID("anthropic", "https://a.test") {
		t.Error("the endpoint is the kind and the host with its port")
	}
}

// D188: a release with a structured answer is refused when a candidate thinks by default, unless the release says effort off; the refusal names it.
func TestAStructuredReleaseWithAThinksByDefaultCandidateNeedsEffortOff(t *testing.T) {
	s := thinkers()
	structured := func(m agent.ModelProfile) *agent.Document {
		return &agent.Document{Definition: agent.Definition{Model: m, Output: &agent.Output{Format: "json"}}}
	}
	for _, c := range []struct {
		name string
		m    agent.ModelProfile
		want string
	}{
		{"no effort", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash"}, "ds/deepseek-flash"},
		{"effort high", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: "high"}, "ds/deepseek-flash"},
		{"effort off", agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: "off"}, ""},
		{"a fallback that thinks by default", agent.ModelProfile{Provider: "local", Model: "m", Fallbacks: []agent.ModelRef{{Provider: "bare", Model: "b"}}}, "bare/b"},
		{"nothing thinks by default", agent.ModelProfile{Provider: "local", Model: "m", Effort: "high"}, ""},
		{"off, but a candidate with no off entry", agent.ModelProfile{Provider: "ds-nb", Model: "deepseek-flash", Effort: "off"}, "explicit effort off"},
	} {
		err := CheckThinking(s, structured(c.m))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
