package model

// What is particular to the provider kind openai-responses (ADR-0001 D331 to D336): OpenAI's Responses API. Its settings are an allow-list, its efforts have
// entries of their own, and its models may think in a request that carries tools or asks for a structured answer.

import (
	"fmt"
	"slices"
)

// The provider kinds that speak an API of OpenAI.
const (
	KindOpenAI          = "openai"           // Chat Completions, and the many servers that speak it
	KindOpenAIResponses = "openai-responses" // POST /responses
)

// SpeaksOpenAI says whether the kind is one of the two whose adapters send images and a constrained answer format.
func SpeaksOpenAI(kind string) bool { return kind == KindOpenAI || kind == KindOpenAIResponses }

// responsesLeaves is all a fragment of this kind may set, by path (D334). It is a list of what is allowed, not of what is reserved: the API has parameters
// that keep the conversation at the provider (store, previous_response_id, conversation, background), drop old input without a word (truncation) or name the
// member (user, safety_identifier, metadata, prompt_cache_key), and it gets new ones. The names are compared as they are written: another spelling is another name.
// top_p is not in it: the API refuses it, like a temperature, while the model thinks.
var responsesLeaves = []string{"reasoning.effort", "text.verbosity", "service_tier"}

const responsesAllowed = "kind openai-responses takes reasoning.effort, text.verbosity and service_tier"

// CheckResponsesFragment refuses a request fragment that sets anything but what the kind allows.
func CheckResponsesFragment(frag map[string]any) error { return checkResponses(frag, "") }

func checkResponses(frag map[string]any, prefix string) error {
	for k, v := range frag {
		path := prefix + k
		if slices.Contains(responsesLeaves, path) {
			if text, ok := v.(string); !ok || text == "" {
				return fmt.Errorf("%s must be a text", path)
			}
			continue
		}
		inner, isMap := v.(map[string]any)
		if !isMap || prefix != "" || (k != "reasoning" && k != "text") {
			return fmt.Errorf("a request fragment may not set %q: %s", path, responsesAllowed)
		}
		if err := checkResponses(inner, path+"."); err != nil {
			return err
		}
	}
	return nil
}

// CheckResponsesDropParam refuses a dropParams entry of this kind that names anything but the one top-level parameter a fragment may set: store, include and
// the answer's format (text) are the HOST's.
func CheckResponsesDropParam(k string) error {
	if k != "service_tier" {
		return fmt.Errorf("dropParams may not name %q: kind openai-responses lets it name service_tier only", k)
	}
	return nil
}

// ResponsesSettings are the settings of a provider of this kind (D333): what the operator wrote, over an entry for each of the four efforts, for every model.
// They are made here and not in the adapter because the HOST decides by them: without an entry for off it would ask a runaway answer again as it was. The
// capability is the kind's: with this API an effort goes together with function tools although no reasoning is given back, and with a structured answer.
// A request without an effort thinks (the API's default is medium).
func ResponsesSettings(ps ProviderSettings) ProviderSettings {
	ps.ThinksByDefault, ps.ThinksFreely, ps.RoundTrip = true, true, false
	efforts := func(own map[string]map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for level, value := range map[string]string{EffortOff: "none", EffortLow: "low", EffortMedium: "medium", EffortHigh: "high"} {
			out[level] = map[string]any{"reasoning": map[string]any{"effort": value}}
			MergeInto(out[level], own[level])
		}
		return out
	}
	models := append([]ModelSettings(nil), ps.Models...)
	for i := range models {
		models[i].Effort = efforts(models[i].Effort)
	}
	ps.Models = models
	if ps.Default == nil {
		ps.Default = &ModelSettings{Match: "*", Effort: efforts(nil)}
	}
	return ps
}
