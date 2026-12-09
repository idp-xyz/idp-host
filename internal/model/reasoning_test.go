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
		{"effort off on that provider, which has no off entry (D198: nothing would turn it off)", agent.ModelProfile{Provider: "bare", Model: "m", Effort: "off"}, "bare/m"},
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
	if got := EndpointID("openai", "https://API.DeepSeek.com/v1"); got != "openai|https://api.deepseek.com/v1" {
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

// The identity of an endpoint has the path (two vendors behind one gateway differ in it), and an explicit scope replaces it.
func TestTheEndpointIdentityHasThePathAndAnExplicitScopeReplacesIt(t *testing.T) {
	a := EndpointIDFor("openai", "https://gw.example.test/deepseek", "")
	b := EndpointIDFor("openai", "https://gw.example.test/other", "")
	if a == b || a == "" {
		t.Errorf("%q %q", a, b)
	}
	if EndpointIDFor("openai", "https://GW.example.test/deepseek/", "") != a {
		t.Error("the case of the host and a trailing slash are the same endpoint")
	}
	if EndpointIDFor("openai", "http://gw.example.test/deepseek", "") == a || EndpointIDFor("openai", "https://gw.example.test:8443/deepseek", "") == a {
		t.Error("scheme and port belong to it")
	}
	if EndpointIDFor("openai", "https://gw.example.test/deepseek?x=1", "") != a {
		t.Error("a query is not part of it")
	}
	s1, s2 := EndpointIDFor("openai", "https://one.test/v1", "shared"), EndpointIDFor("openai", "https://two.test/v1", "shared")
	if s1 != s2 || s1 == EndpointIDFor("openai", "https://one.test/v1", "") || s1 == EndpointIDFor("openai", "https://one.test/v1", "other") {
		t.Errorf("%q %q", s1, s2)
	}
	if EndpointIDFor("anthropic", "https://one.test/v1", "shared") == s1 {
		t.Error("the kind belongs to it")
	}
}

// "off" is never resolved to the nearest level that thinks (review of 306b629): with no off entry it means send nothing.
func TestOffIsNeverTheNearestThinkingLevel(t *testing.T) {
	s := ProviderSettings{Models: []ModelSettings{{Match: "*", Effort: map[string]map[string]any{EffortLow: {"thinking": map[string]any{"type": "enabled"}}, EffortHigh: {"x": 1}}}}}
	if frag, applied, _ := s.Fragment("m", EffortOff); frag != nil || applied != "" {
		t.Errorf("off became %q: %v", applied, frag)
	}
	if _, applied, _ := s.Fragment("m", EffortMedium); applied == "" {
		t.Error("the other levels still take the nearest one")
	}
}

// Review nit 9: the operator names an endpoint in the forms they have at hand; anything else is refused, not matched against nothing.
func TestAnOperatorsEndpointIsNormalisedOrRefused(t *testing.T) {
	want := "openai|https://api.deepseek.com"
	for _, in := range []string{"openai|https://api.deepseek.com", "OpenAI|HTTPS://API.DeepSeek.com/", "https://API.deepseek.com", "https://api.deepseek.com/", " https://api.deepseek.com?x=1 "} {
		if got, err := NormalizeEndpoint(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	if got, err := NormalizeEndpoint("openai|https://gw.example.test:8443/deepseek/"); err != nil || got != "openai|https://gw.example.test:8443/deepseek" {
		t.Errorf("%q %v", got, err)
	}
	if got, err := NormalizeEndpoint("OpenAI|scope:Shared-1"); err != nil || got != "openai|scope:Shared-1" {
		t.Errorf("a scope keeps its case: %q %v", got, err)
	}
	// rows stored by the earlier builds have the host alone as their identity: the purge can still name them
	for in, w := range map[string]string{"openai|api.deepseek.com": "openai|api.deepseek.com", "OpenAI|API.DeepSeek.com:8443": "openai|api.deepseek.com:8443"} {
		if got, err := NormalizeEndpoint(in); err != nil || got != w {
			t.Errorf("legacy %q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"", "api.deepseek.com", "openai|api deepseek.com", "openai|api.deepseek.com/x", "deepseek", "ftp://x.test", "openai|", "openai|scope:", "a|b|c", "https://"} {
		if got, err := NormalizeEndpoint(in); err == nil {
			t.Errorf("%q was accepted as %q", in, got)
		}
	}
}

// Review of 6804684, 3: a candidate whose provider thinks by default and has no explicit off entry for the model is refused where its off is needed, though the
// provider does not give its reasoning back and the entries are for another model of it.
func TestAModelWithNoOffEntryOfAThinksByDefaultProviderIsRefusedWhereOffIsNeeded(t *testing.T) {
	off := map[string]map[string]any{EffortOff: {"thinking": map[string]any{"type": "disabled"}}}
	s := map[string]ProviderSettings{"ds2": {ThinksByDefault: true, Models: []ModelSettings{{Match: "deepseek-flash", Effort: off}}}}
	tools := func(m agent.ModelProfile) *agent.Document { return withTools(m) }
	structured := func(m agent.ModelProfile) *agent.Document {
		return &agent.Document{Definition: agent.Definition{Model: m, Output: &agent.Output{Format: "json"}}}
	}
	for name, mk := range map[string]func(agent.ModelProfile) *agent.Document{"tools": tools, "structured": structured} {
		err := CheckThinking(s, mk(agent.ModelProfile{Provider: "ds2", Model: "deepseek-v4-pro", Effort: "off"}))
		if err == nil || !strings.Contains(err.Error(), "ds2/deepseek-v4-pro") || !strings.Contains(err.Error(), "off") {
			t.Errorf("%s, a model that matches no entry: %v", name, err)
		}
		if err := CheckThinking(s, mk(agent.ModelProfile{Provider: "ds2", Model: "deepseek-flash", Effort: "off"})); err != nil {
			t.Errorf("%s, the model with its entry: %v", name, err)
		}
		fb := agent.ModelProfile{Provider: "ds2", Model: "deepseek-flash", Effort: "off", Fallbacks: []agent.ModelRef{{Provider: "ds2", Model: "deepseek-v4-pro"}}}
		if err := CheckThinking(s, mk(fb)); err == nil || !strings.Contains(err.Error(), "deepseek-v4-pro") {
			t.Errorf("%s, a fallback with no entry: %v", name, err)
		}
	}
}
