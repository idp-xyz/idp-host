package config

import (
	"strings"
	"testing"

	"idp-host/internal/model"
)

func TestAModelEntryGivesTheEffortFragmentsAndHowToAskForAStructuredAnswer(t *testing.T) {
	f, err := load(t, `
providers:
  - name: local
    kind: openai
    baseUrl: http://model:8080/v1
    structuredOutput: {mode: json_schema, strict: true, inlineRefs: true, drop: [minItems, maxItems], limits: {maxDepth: 8, maxProperties: 100}}
    models:
      - match: "qwen*"
        effort:
          off: {chat_template_kwargs: {enable_thinking: false}}
          low: {chat_template_kwargs: {enable_thinking: true}}
        effortFallback: nearest
        dropParams: [temperature]
      - name: plain
        contextWindow: 32768
      - match: "deepseek-*"
        structuredOutput: {mode: json_object}
`)
	if err != nil {
		t.Fatal(err)
	}
	ps := f.ProviderSettings()["local"]
	frag, applied, drop := ps.Fragment("qwen3-35b", model.EffortMedium)
	if applied != "low" || len(drop) != 1 || drop[0] != "temperature" || frag["chat_template_kwargs"] == nil {
		t.Errorf("%v %q %v", frag, applied, drop)
	}
	if _, applied, _ := ps.Fragment("plain", model.EffortLow); applied != "" {
		t.Errorf("an entry without effort: %q", applied)
	}
	if pol := ps.StructuredFor("qwen3"); pol.Mode != model.StructuredJSONSchema || !pol.Strict || !pol.InlineRefs || pol.Limits.MaxDepth != 8 || len(pol.Drop) != 2 {
		t.Errorf("the provider's own: %+v", pol)
	}
	if pol := ps.StructuredFor("deepseek-chat"); pol.Mode != model.StructuredJSONObject {
		t.Errorf("a model's override: %+v", pol)
	}
	// a match-only entry does not become a model with a window of its own
	if _, ok := f.ModelContext()["local/"]; ok {
		t.Error("a nameless entry has settings")
	}
	if f.ModelContext()["local/plain"].Window != 32768 {
		t.Error("the named entry lost its window")
	}
}

func TestTheEffortAndStructuredSettingsAreValidated(t *testing.T) {
	head := "providers:\n  - name: local\n    kind: openai\n    baseUrl: http://model:8080/v1\n"
	for _, c := range []struct{ yaml, want string }{
		{"    models:\n      - match: x\n        effort: {max: {a: 1}}\n", "effort level"},
		{"    models:\n      - match: x\n        effort: {low: {messages: []}}\n", "may not set"},
		{"    models:\n      - match: x\n        effort: {low: {response_format: {}}}\n", "may not set"},
		{"    models:\n      - match: x\n        effort: {low: {stream: true}}\n", "may not set"},
		{"    models:\n      - match: x\n        effort: {low: {a: 1}}\n        effortFallback: closest\n", "effortFallback"},
		{"    models:\n      - match: x\n        dropParams: [temperature]\n", "need effort"},
		{"    models:\n      - match: x\n        effort: {low: {a: 1}}\n        dropParams: [model]\n", "dropParams"},
		{"    models:\n      - match: \"[\"\n        effort: {low: {a: 1}}\n", "pattern"},
		{"    models:\n      - effort: {low: {a: 1}}\n", "name"},
		{"    reasoningEffort: true\n    models:\n      - match: x\n        effort: {low: {a: 1}}\n", "use one"},
		{"    structuredOutput: {mode: xml}\n", "mode"},
		{"    structuredOutput: {mode: json_object, strict: true}\n", "strict"},
		{"    structuredOutput: {limits: {maxDepth: -1}}\n", "limits"},
		{"    structuredOutput: {mode: json_schema, drop: [type]}\n", "drop"},
	} {
		if _, err := load(t, head+c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.yaml, err, c.want)
		}
	}
	// the native modes of the other kinds are not implemented
	if _, err := load(t, "providers:\n  - name: a\n    kind: anthropic\n    baseUrl: https://api.example/\n    structuredOutput: {mode: json_schema}\n"); err == nil || !strings.Contains(err.Error(), "kind openai") {
		t.Errorf("%v", err)
	}
	if _, err := load(t, head+"    reasoningEffort: true\n"); err != nil {
		t.Errorf("the old switch alone stays valid: %v", err)
	}
}

func TestTheValidationBudgetIsConfigurable(t *testing.T) {
	f, err := load(t, "structured: {validationBudget: 5000}\n")
	if err != nil || f.ValidationBudget() != 5000 {
		t.Fatalf("%v", err)
	}
	if f, _ := load(t, ""); f.ValidationBudget() != 5000000 {
		t.Errorf("default %d", f.ValidationBudget())
	}
	for _, b := range []string{"10", "100000000"} {
		if _, err := load(t, "structured: {validationBudget: "+b+"}\n"); err == nil || !strings.Contains(err.Error(), "validationBudget") {
			t.Errorf("%s: %v", b, err)
		}
	}
}
