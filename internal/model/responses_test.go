package model

import (
	"reflect"
	"strings"
	"testing"

	"idp-host/internal/agent"
)

// D334: what a fragment and dropParams of kind openai-responses may say is a list of what is allowed: everything else is refused, however it is written.
func TestTheFragmentsOfAResponsesProviderAreAnAllowList(t *testing.T) {
	for _, ok := range []map[string]any{
		{"reasoning": map[string]any{"effort": "xhigh"}}, {"text": map[string]any{"verbosity": "low"}}, {"service_tier": "flex"}, {},
	} {
		if err := CheckResponsesFragment(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range []map[string]any{
		{"store": true}, {"store": false}, {"include": []any{}}, {"previous_response_id": "resp_1"}, {"truncation": "auto"}, {"conversation": "c"}, {"background": true}, {"user": "u"},
		{"safety_identifier": "u"}, {"metadata": map[string]any{"a": "b"}}, {"prompt_cache_key": "k"}, {"instructions": "x"}, {"max_output_tokens": 5}, {"temperature": 1}, {"presence_penalty": 1},
		{"model": "x"}, {"input": []any{}}, {"tools": []any{}}, {"stream": false}, {"top_p": 0.9}, {"Service_Tier": "flex"}, {"serviceTier": "flex"}, // top_p: refused by the API while the model thinks (V22)
		{"reasoning": map[string]any{"summary": "auto"}}, {"reasoning": map[string]any{"effort": "low", "context": "all_turns"}}, {"reasoning": "low"}, {"reasoning": map[string]any{"effort": map[string]any{"store": true}}},
		{"reasoning": map[string]any{"effort": ""}}, {"reasoning": map[string]any{"effort": 3}}, {"text": map[string]any{"format": map[string]any{"type": "text"}}}, {"service_tier": 7}, {"service_tier": ""},
		{"service_tier": []any{"x"}}, {"reasoning_effort": "low"}, {"thinking": map[string]any{"type": "enabled"}},
	} {
		if err := CheckResponsesFragment(bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	for k, ok := range map[string]bool{"service_tier": true, "top_p": false, "store": false, "include": false, "text": false, "reasoning": false, "temperature": false, "instructions": false,
		"max_output_tokens": false, "stream": false, "": false} {
		if err := CheckResponsesDropParam(k); (err == nil) != ok {
			t.Errorf("dropParams %q: %v", k, err)
		}
	}
}

// D333: the entries of the four levels exist for every model whatever the operator wrote (without an entry for off, a runaway would be asked again as it was),
// what the operator wrote goes over them, and the capability is the kind's.
func TestTheDefaultEffortsOfAResponsesProvider(t *testing.T) {
	effort := func(v string) map[string]any { return map[string]any{"reasoning": map[string]any{"effort": v}} }
	own := map[string]map[string]any{"high": effort("xhigh"), "low": {"text": map[string]any{"verbosity": "low"}}}
	in := ProviderSettings{Models: []ModelSettings{{Match: "gpt-5*", Effort: own}, {Match: "gpt-6*", Structured: &StructuredPolicy{Mode: StructuredJSONObject}}}}
	s := ResponsesSettings(in)
	if !s.ThinksFreely || !s.ThinksByDefault || s.RoundTrip {
		t.Errorf("%+v", s)
	}
	for _, c := range []struct {
		model, level string
		want         map[string]any
	}{
		{"gpt-5.5", "off", effort("none")}, {"gpt-5.5", "high", effort("xhigh")}, {"gpt-5.5", "medium", effort("medium")},
		{"gpt-5.5", "low", map[string]any{"reasoning": map[string]any{"effort": "low"}, "text": map[string]any{"verbosity": "low"}}},
		{"gpt-6.1", "off", effort("none")}, {"gpt-6.1", "high", effort("high")}, // an entry for something else only
		{"o9", "low", effort("low")}, {"vendor/any/name", "off", effort("none")}, // no entry
	} {
		frag, applied, _ := s.Fragment(c.model, c.level)
		if applied != c.level || !reflect.DeepEqual(frag, c.want) {
			t.Errorf("%s %s: %v (%s), want %v", c.model, c.level, frag, applied, c.want)
		}
		if _, ok := s.OffFragment(c.model); !ok {
			t.Errorf("%s has no off", c.model)
		}
	}
	if s.StructuredFor("gpt-6.1").Mode != StructuredJSONObject {
		t.Error("the entry's structured answer was lost")
	}
	if len(own) != 2 || len(own["low"]) != 1 {
		t.Errorf("the operator's own entries were written to: %v", own)
	}
}

// D333 (P3): a candidate of this kind may think in a release with tools and in one with a structured answer; a release that also names a candidate that may
// not is refused as before, and that candidate is the one named.
func TestACandidateThatThinksFreelyMayHaveToolsAndAStructuredAnswer(t *testing.T) {
	s := thinkers()
	s["gpt"] = ResponsesSettings(ProviderSettings{})
	structured := func(m agent.ModelProfile) *agent.Document {
		return &agent.Document{Definition: agent.Definition{Model: m, Output: &agent.Output{Format: "json"}}}
	}
	gpt := func(effort string, fallbacks ...agent.ModelRef) agent.ModelProfile {
		return agent.ModelProfile{Provider: "gpt", Model: "gpt-5.5", Effort: effort, Fallbacks: fallbacks}
	}
	local, ds, bare := agent.ModelRef{Provider: "local", Model: "m"}, agent.ModelRef{Provider: "ds", Model: "deepseek-flash"}, agent.ModelRef{Provider: "bare", Model: "b"}
	for _, c := range []struct {
		name string
		doc  *agent.Document
		want string
	}{
		{"tools, high", withTools(gpt("high")), ""}, {"tools, no effort", withTools(gpt("")), ""}, {"tools, off", withTools(gpt("off")), ""},
		{"tools, high, a fallback that gives its reasoning back", withTools(gpt("high", ds)), ""},
		{"tools, low, a Chat fallback", withTools(gpt("low", local)), "local/m"},
		{"tools, no effort, a Chat fallback that does not think by default", withTools(gpt("", local)), ""},
		{"tools, no effort, a fallback that thinks by default and may not", withTools(gpt("", bare)), "bare/b"},
		{"structured, high", structured(gpt("high")), ""}, {"structured, no effort", structured(gpt("")), ""},
		{"structured, no effort, a fallback that D188 is about", structured(gpt("", ds)), "ds/deepseek-flash"},
	} {
		err := CheckThinking(s, c.doc)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if who := ThinkingBlocksTools(s, gpt("high", local)); who != "local/m" {
		t.Errorf("%q", who)
	}
}
