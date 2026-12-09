package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"idp-host/internal/model"
)

// The README's DeepSeek example, as the HOST reads it.
const deepseekYAML = `
providers:
  - name: deepseek
    kind: openai
    baseUrl: https://api.deepseek.com
    apiKey: sk-test
    external: true
    reasoningRoundTrip: true
    thinksByDefault: true
    structuredOutput: {mode: json_object}
    models:
      - name: deepseek-flash
        match: "deepseek-flash"
        contextWindow: 1000000
        maxOutputTokens: 65536
        effort:
          off: {thinking: {type: disabled}}
          low: {thinking: {type: enabled}, reasoning_effort: low}
          medium: {thinking: {type: enabled}, reasoning_effort: high}
          high: {thinking: {type: enabled}, reasoning_effort: high}
`

func TestADeepSeekProviderIsReadWithItsRoundTripAndItsEndpoint(t *testing.T) {
	f, err := load(t, deepseekYAML)
	if err != nil {
		t.Fatal(err)
	}
	s := f.ProviderSettings()["deepseek"]
	if !s.RoundTrip || !s.ThinksByDefault || s.Endpoint != "openai|https://api.deepseek.com" {
		t.Errorf("%+v", s)
	}
	if _, ok := s.OffFragment("deepseek-flash"); !ok {
		t.Error("no off fragment")
	}
	if _, ok := s.OffFragment("deepseek-v4-pro"); ok {
		t.Error("a model no entry names has no off")
	}
}

// Startup refuses a provider that gives its reasoning back unless every model has an explicit off, and says thinking enabled where it asks for it.
func TestStartupRefusesARoundTripProviderWithoutAnExplicitOffEntry(t *testing.T) {
	head := "providers:\n  - name: deepseek\n    kind: openai\n    baseUrl: https://api.deepseek.com\n    reasoningRoundTrip: true\n    thinksByDefault: true\n    models:\n"
	for _, c := range []struct{ models, want string }{
		{"      - name: deepseek-flash\n        effort: {high: {thinking: {type: enabled}}}\n", "explicit effort.off"},
		{"      - name: deepseek-flash\n        effort: {off: {thinking: {type: disabled}}, high: {reasoning_effort: high}}\n", "thinking: {type: enabled}"},
		{"      - name: deepseek-flash\n        effort: {off: {thinking: {type: disabled}}, low: {thinking: {type: disabled}}}\n", "thinking: {type: enabled}"},
		{"      - name: deepseek-flash\n        contextWindow: 100000\n", "models with an effort entry"},
		{"      - match: \"deepseek-flash\"\n        effort: {off: {thinking: {type: disabled}}}\n      - name: deepseek-v4-pro\n        contextWindow: 100000\n", "every model"},
	} {
		_, err := load(t, head+c.models)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.models, err, c.want)
		}
	}
	if _, err := load(t, "providers:\n  - name: deepseek\n    kind: openai\n    baseUrl: https://api.deepseek.com\n    reasoningRoundTrip: true\n"); err == nil {
		t.Error("a round-trip provider without models was accepted")
	}
	if _, err := load(t, "providers:\n  - name: a\n    kind: anthropic\n    baseUrl: https://api.example.test\n    reasoningRoundTrip: true\n"); err == nil || !strings.Contains(err.Error(), "kind openai") {
		t.Errorf("%v", err)
	}
	// a window entry beside the effort entry of the same model is fine
	if _, err := load(t, head+"      - name: deepseek-flash\n        contextWindow: 100000\n      - match: \"deepseek-*\"\n        effort: {off: {thinking: {type: disabled}}, high: {thinking: {type: enabled}}}\n"); err != nil {
		t.Errorf("%v", err)
	}
	_ = model.EffortOff
}

// The example in the README is a configuration this HOST accepts (so that the document cannot drift from the code).
func TestTheReadmesDeepSeekExampleLoads(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	i := strings.Index(text, "```yaml\nproviders:\n  - name: deepseek")
	if i < 0 {
		t.Fatal("the example is not in the README")
	}
	block := text[i+len("```yaml\n"):]
	block = block[:strings.Index(block, "```")]
	key := filepath.Join(t.TempDir(), "deepseek.key")
	if err := os.WriteFile(key, []byte("sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block, "apiKeyFile: /etc/idp/deepseek.key") {
		t.Fatal("the example names no key file")
	}
	f, err := load(t, strings.Replace(block, "/etc/idp/deepseek.key", key, 1))
	if err != nil {
		t.Fatal(err)
	}
	p := f.Providers[0]
	if p.BaseURL != "https://api.deepseek.com" || !p.ReasoningRoundTrip || p.ThinksByDefault == nil || !*p.ThinksByDefault || p.External == nil || !*p.External || p.StructuredOutput.Mode != "json_object" {
		t.Errorf("%+v", p)
	}
	s := f.ProviderSettings()["deepseek"]
	for _, name := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		if _, ok := s.OffFragment(name); !ok {
			t.Errorf("no off for %s", name)
		}
	}
	if _, ok := s.OffFragment("deepseek-v4-flash"); ok {
		t.Error("the retired name has an entry: names are written out, not matched with a wildcard")
	}
	if w := f.ModelContext()["deepseek/deepseek-flash"].Window; w != 1000000 {
		t.Errorf("window %d", w)
	}
}

// Review of 306b629, 2: thinksByDefault says how a request thinks; getting it wrong is a 400 at the second step, so it is checked.
func TestThinksByDefaultIsCheckedAndStatedByARoundTripProvider(t *testing.T) {
	head := func(extra string) string {
		return "providers:\n  - name: deepseek\n    kind: openai\n    baseUrl: https://api.deepseek.com\n" + extra + "    models:\n"
	}
	low := "      - name: deepseek-flash\n        effort: {low: {thinking: {type: enabled}}}\n"
	off := "      - name: deepseek-flash\n        effort: {off: {thinking: {type: disabled}}, low: {thinking: {type: enabled}}}\n"
	for _, c := range []struct{ name, yaml, want string }{
		{"thinksByDefault without an off entry", head("    thinksByDefault: true\n") + low, "explicit effort.off"},
		{"thinksByDefault with no model entry", head("    thinksByDefault: true\n"), "effort entry"},
		{"round trip without thinksByDefault stated", head("    reasoningRoundTrip: true\n") + off, "thinksByDefault"},
	} {
		if _, err := load(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	for name, y := range map[string]string{
		"thinksByDefault with an off entry":        head("    thinksByDefault: true\n") + off,
		"round trip, thinksByDefault: false":       head("    reasoningRoundTrip: true\n    thinksByDefault: false\n") + off,
		"neither declared, no off entry needed":    head("") + low,
		"thinksByDefault false without round trip": head("    thinksByDefault: false\n") + low,
	} {
		if _, err := load(t, y); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Review of 306b629, 3: two round-trip providers behind one gateway differ in the path; two that would share an identity are refused unless they say so.
func TestRoundTripProvidersThatShareAnEndpointIdentityAreRefusedUnlessTheySaySo(t *testing.T) {
	p := func(name, url, extra string) string {
		return "  - name: " + name + "\n    kind: openai\n    baseUrl: " + url + "\n    reasoningRoundTrip: true\n    thinksByDefault: true\n" + extra +
			"    models:\n      - name: m\n        effort: {off: {thinking: {type: disabled}}, low: {thinking: {type: enabled}}}\n"
	}
	f, err := load(t, "providers:\n"+p("a", "https://gw.example.test/deepseek", "")+p("b", "https://gw.example.test/other", ""))
	if err != nil {
		t.Fatal(err)
	}
	if s := f.ProviderSettings(); s["a"].Endpoint == s["b"].Endpoint || s["a"].Endpoint == "" {
		t.Errorf("%q %q", s["a"].Endpoint, s["b"].Endpoint)
	}
	for name, y := range map[string]string{
		"the same endpoint under two names": p("a", "https://api.example.test/v1", "") + p("b", "https://API.example.test/v1/", ""),
		"one scope, one side only":          p("a", "https://one.example.test/v1", "    stateScope: s\n") + p("b", "https://one.example.test/v1", ""),
	} {
		if name == "one scope, one side only" {
			if _, err := load(t, "providers:\n"+y); err != nil {
				t.Errorf("%s: %v (different identities: allowed)", name, err)
			}
			continue
		}
		if _, err := load(t, "providers:\n"+y); err == nil || !strings.Contains(err.Error(), "stateScope") {
			t.Errorf("%s: %v", name, err)
		}
	}
	same, err := load(t, "providers:\n"+p("a", "https://one.example.test/v1", "    stateScope: s\n")+p("b", "https://two.example.test/v1", "    stateScope: s\n"))
	if err != nil {
		t.Fatalf("on purpose: %v", err)
	}
	if s := same.ProviderSettings(); s["a"].Endpoint != s["b"].Endpoint {
		t.Error("the same scope is one identity")
	}
}

// Review of 6804684: the operator sets how many bytes of an answer the HOST reads from one provider (the default 8 MiB is below a long answer at 65 536 tokens).
func TestMaxStreamBytesIsReadAndChecked(t *testing.T) {
	head := "providers:\n  - name: p\n    kind: openai\n    baseUrl: https://api.example.test/v1\n"
	f, err := load(t, head+"    maxStreamBytes: 33554432\n")
	if err != nil || f.Providers[0].MaxStreamBytes != 33554432 {
		t.Fatalf("%v %+v", err, f)
	}
	if f, err = load(t, head); err != nil || f.Providers[0].MaxStreamBytes != 0 {
		t.Errorf("default: %v", err)
	}
	for _, bad := range []string{"-1", "1024", "2147483648"} {
		if _, err := load(t, head+"    maxStreamBytes: "+bad+"\n"); err == nil || !strings.Contains(err.Error(), "maxStreamBytes") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// Review nit 5: a scope shared between providers sends the reasoning to every one of them; one that is outside the enterprise and one that is not
// do not share.
func TestAStateScopeIsNotSharedAcrossTheExternalBoundary(t *testing.T) {
	p := func(name, host, external string) string {
		return "  - name: " + name + "\n    kind: openai\n    baseUrl: https://" + host + "/v1\n    external: " + external + "\n    reasoningRoundTrip: true\n    thinksByDefault: true\n    stateScope: shared\n" +
			"    models:\n      - name: m\n        effort: {off: {thinking: {type: disabled}}, low: {thinking: {type: enabled}}}\n"
	}
	if _, err := load(t, "providers:\n"+p("a", "one.example.test", "true")+p("b", "two.example.test", "false")); err == nil || !strings.Contains(err.Error(), "external") {
		t.Errorf("%v", err)
	}
	if _, err := load(t, "providers:\n"+p("a", "one.example.test", "true")+p("b", "two.example.test", "true")); err != nil {
		t.Errorf("the same side: %v", err)
	}
}
