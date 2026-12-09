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
	if !s.RoundTrip || !s.ThinksByDefault || s.Endpoint != "openai|api.deepseek.com" {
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
	head := "providers:\n  - name: deepseek\n    kind: openai\n    baseUrl: https://api.deepseek.com\n    reasoningRoundTrip: true\n    models:\n"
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
	if p.BaseURL != "https://api.deepseek.com" || !p.ReasoningRoundTrip || !p.ThinksByDefault || p.External == nil || !*p.External || p.StructuredOutput.Mode != "json_object" {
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
