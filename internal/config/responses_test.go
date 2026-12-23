package config

// Kind openai-responses in the configuration (ADR-0001 D331, D333, D334, D336).

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"idp-host/internal/model"
)

const responsesHead = "providers:\n  - name: gpt\n    kind: openai-responses\n    baseUrl: https://api.openai.com/v1\n"

func TestAResponsesProviderIsReadWithItsDefaultEffortsAndItsCapability(t *testing.T) {
	f, err := load(t, responsesHead+`    maxStreamBytes: 1048576
    structuredOutput: {mode: json_schema, strict: true}
    models:
      - {name: gpt-5.5, contextWindow: 400000, vision: true}
      - match: "gpt-6*"
        effort:
          high: {reasoning: {effort: xhigh}, text: {verbosity: low}, service_tier: flex}
        dropParams: [service_tier]
        structuredOutput: {mode: json_object}
`)
	if err != nil {
		t.Fatal(err)
	}
	s := f.ProviderSettings()["gpt"]
	if !s.ThinksFreely || !s.ThinksByDefault || s.RoundTrip {
		t.Errorf("%+v", s)
	}
	for _, c := range []struct{ name, level, want string }{
		{"gpt-5.5", "off", "none"}, {"gpt-5.5", "low", "low"}, {"gpt-5.5", "medium", "medium"}, {"gpt-5.5", "high", "high"},
		{"gpt-6.1-sol", "off", "none"}, {"gpt-6.1-sol", "high", "xhigh"}, {"not/listed", "off", "none"},
	} {
		frag, applied, _ := s.Fragment(c.name, c.level)
		if r, _ := frag["reasoning"].(map[string]any); applied != c.level || r["effort"] != c.want {
			t.Errorf("%s %s: %v", c.name, c.level, frag)
		}
	}
	if _, ok := s.OffFragment("gpt-5.5"); !ok { // a window-only entry
		t.Error("no off: a runaway would be asked again as it was")
	}
	if s.StructuredFor("gpt-5.5").Mode != model.StructuredJSONSchema || s.StructuredFor("gpt-6.1-sol").Mode != model.StructuredJSONObject {
		t.Error("the structured modes")
	}
	if !f.ModelImages()["gpt/gpt-5.5"].Vision || f.ModelContext()["gpt/gpt-5.5"].Window != 400000 {
		t.Error("the images or the window of the model")
	}
	// the other kinds are as they were: no capability, no entry nobody wrote
	f, err = load(t, "providers:\n  - {name: local, kind: openai, baseUrl: 'http://127.0.0.1:1/v1', models: [{name: m, contextWindow: 8192}]}\n")
	if err != nil {
		t.Fatal(err)
	}
	if s := f.ProviderSettings()["local"]; s.ThinksFreely || s.ThinksByDefault || s.For("m") != nil || !reflect.DeepEqual(s.Models, []model.ModelSettings(nil)) {
		t.Errorf("%+v", s)
	}
}

// D345: the question rewrite and the fact extraction ask for off, which this kind sends as "none". For a model that refuses it the operator says what off is.
func TestAResponsesProviderMaySayWhatOffIs(t *testing.T) {
	f, err := load(t, responsesHead+"    models:\n      - match: old-*\n        effort: {off: {reasoning: {effort: minimal}}}\n")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"old-1": "minimal", "gpt-5.5": "none"} {
		frag, applied, _ := f.ProviderSettings()["gpt"].Fragment(name, model.EffortOff)
		if r, _ := frag["reasoning"].(map[string]any); applied != model.EffortOff || r["effort"] != want {
			t.Errorf("%s: %v", name, frag)
		}
	}
}

// The README's example, as the HOST reads it.
func TestTheReadmesExampleOfAResponsesProviderLoads(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(raw), "种类 `openai-responses`（ADR D331")
	_, after, ok2 := strings.Cut(after, "```yaml\n")
	example, _, ok3 := strings.Cut(after, "```")
	if !ok || !ok2 || !ok3 {
		t.Fatal("the README has no such example")
	}
	f, err := load(t, strings.Replace(example, "apiKeyFile: /run/secrets/openai", "apiKey: k", 1))
	if err != nil {
		t.Fatal(err)
	}
	frag, applied, _ := f.ProviderSettings()["gpt"].Fragment("gpt-5.5", model.EffortHigh)
	if r, _ := frag["reasoning"].(map[string]any); applied != "high" || r["effort"] != "xhigh" || !f.ModelImages()["gpt/gpt-5.5"].Vision {
		t.Errorf("%v", frag)
	}
}

// D334 (R1): what could make the provider keep the conversation, drop some of it or be told who the member is does not get through the settings.
func TestTheSettingsOfAResponsesProviderAreAnAllowList(t *testing.T) {
	frag := func(s string) string { return "    models:\n      - match: gpt-*\n        effort: {high: " + s + "}\n" }
	for _, c := range []struct{ yaml, want string }{
		{frag("{store: true}"), `"store"`}, {frag("{include: []}"), `"include"`}, {frag("{previous_response_id: resp_1}"), `"previous_response_id"`}, {frag("{truncation: auto}"), `"truncation"`},
		{frag("{conversation: c}"), `"conversation"`}, {frag("{background: true}"), `"background"`}, {frag("{user: u}"), `"user"`}, {frag("{metadata: {a: b}}"), `"metadata"`},
		{frag("{max_output_tokens: 5}"), `"max_output_tokens"`}, {frag("{temperature: 1}"), `"temperature"`}, {frag("{reasoning_effort: low}"), `"reasoning_effort"`},
		{frag("{reasoning: {effort: low, summary: auto}}"), `"reasoning.summary"`}, {frag("{text: {format: {type: text}}}"), `"text.format"`},
		{frag("{top_p: 0.5}"), `"top_p"`}, {frag("{service_tier: flex}") + "        dropParams: [top_p]\n", `"top_p"`},
		{frag("{service_tier: flex}") + "        dropParams: [store]\n", `"store"`}, {frag("{service_tier: flex}") + "        dropParams: [include]\n", `"include"`}, {frag("{service_tier: flex}") + "        dropParams: [text]\n", `"text"`},
		{frag("{service_tier: flex}") + "        effortFallback: none\n", "effortFallback"},
		{"    usageInStream: true\n", "usageInStream"}, {"    usageInStream: false\n", "usageInStream"}, {"    maxTokensField: max_completion_tokens\n", "maxTokensField"},
		{"    reasoningEffort: true\n", "reasoningEffort"}, {"    reasoningRoundTrip: true\n    thinksByDefault: true\n", "reasoningRoundTrip"}, {"    thinksByDefault: true\n", "thinksByDefault"},
		{"    stateScope: s\n", "stateScope"}, {"    models:\n      - {name: m, runawayRetry: {presencePenalty: 0.5}}\n", "presencePenalty"},
	} {
		if _, err := load(t, responsesHead+c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %s", c.yaml, err, c.want)
		}
	}
	// the kind is named where kinds are
	if _, err := load(t, "providers:\n  - {name: a, kind: openai-response, baseUrl: 'https://a.test'}\n"); err == nil || !strings.Contains(err.Error(), "openai-responses") {
		t.Errorf("%v", err)
	}
}
