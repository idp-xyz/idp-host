package model

// What the operator says about the models of a provider besides their window and output limit (ADR-0001 D127, D129): the request fragments
// that set a thinking effort, and what the provider can be asked and told when the answer must be a JSON value of a schema.

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"idp-host/internal/agent"
	"idp-host/internal/structout"
)

// Efforts in the order of the thinking they ask for.
var effortOrder = []string{EffortOff, EffortLow, EffortMedium, EffortHigh}

// Structured modes of a provider.
const (
	StructuredNone       = "none"        // the schema is described in the prompt, the HOST validates (default)
	StructuredJSONObject = "json_object" // response_format json_object, and the prompt says json and describes the schema
	StructuredJSONSchema = "json_schema" // response_format json_schema with the schema's provider view
)

// StructuredPolicy is how one model is asked for a structured answer.
type StructuredPolicy struct {
	Mode       string               // StructuredNone (default), StructuredJSONObject or StructuredJSONSchema
	Strict     bool                 // json_schema: "strict": true
	Drop       []string             // keywords the provider cannot take
	InlineRefs bool                 // the provider cannot follow a $ref
	Limits     structout.ViewLimits // what the provider declares it can take of a schema
}

// Transform is the provider view's transformation.
func (p StructuredPolicy) Transform() structout.Transform {
	return structout.Transform{Drop: p.Drop, InlineRefs: p.InlineRefs, Typed: p.Strict, MaxBytes: p.Limits.MaxBytes}
}

// Constrains says whether the provider is asked to constrain its output (the schema is sent apart from the prompt).
func (p StructuredPolicy) Constrains() bool {
	return p.Mode == StructuredJSONObject || p.Mode == StructuredJSONSchema
}

// ModelSettings are the settings of the models whose name matches Match (path.Match syntax); the first entry that matches a model is its own.
type ModelSettings struct {
	Match string
	// Effort is the request fragment of each level (off, low, medium, high), deep-merged into the request body. A level that is not
	// listed is the nearest listed one (EffortFallback "nearest", the default) or nothing is sent for it ("none").
	Effort         map[string]map[string]any
	EffortFallback string
	// DropParams are top-level parameters of the request that are not sent when an effort fragment is (a model that thinks may refuse a
	// temperature).
	DropParams []string
	Structured *StructuredPolicy
}

// ProviderSettings are what the operator says about a provider's models.
type ProviderSettings struct {
	Models     []ModelSettings
	Structured StructuredPolicy // the default of the provider's models
	// RoundTrip is the provider's declaration that it wants its reasoning given back (reasoningRoundTrip, D174): the HOST keeps it, and sends it
	// to this endpoint only. ThinksByDefault says that a request without an effort thinks (DeepSeek). Endpoint is EndpointID of the provider.
	RoundTrip       bool
	ThinksByDefault bool
	Endpoint        string
	// ThinksFreely is a capability of the provider's kind (D333): a request may think whatever else it asks for, function tools (although no reasoning is
	// given back) and a structured answer included. No setting of the operator's says it.
	ThinksFreely bool
	// Default is the entry of the models no entry of Models matches; nil: they have none.
	Default *ModelSettings
}

// For is the settings of a model: the first entry that matches it, else Default, which may be nil.
func (p ProviderSettings) For(name string) *ModelSettings {
	for i := range p.Models {
		if ok, _ := path.Match(p.Models[i].Match, name); ok {
			return &p.Models[i]
		}
	}
	return p.Default
}

// StructuredFor is how the model is asked for a structured answer.
func (p ProviderSettings) StructuredFor(name string) StructuredPolicy {
	if m := p.For(name); m != nil && m.Structured != nil {
		return *m.Structured
	}
	return p.Structured
}

// Fragment is the request fragment for a requested effort and the level it is for ("" when nothing is to be sent: no effort asked, no entry
// for the model, or no listed level to take).
func (p ProviderSettings) Fragment(name, effort string) (frag map[string]any, applied string, drop []string) {
	m := p.For(name)
	if m == nil || effort == "" || len(m.Effort) == 0 {
		return nil, "", nil
	}
	if f, ok := m.Effort[effort]; ok {
		return f, effort, m.DropParams
	}
	if m.EffortFallback == "none" || effort == EffortOff {
		return nil, "", nil // off is never the nearest level that thinks: without an off entry, nothing is sent for it (D190)
	}
	want := slices.Index(effortOrder, effort)
	if want < 0 {
		return nil, "", nil
	}
	best, bestDist := "", 99
	for i, level := range effortOrder { // the nearest listed level; of two equally near, the one that thinks less
		if _, ok := m.Effort[level]; !ok {
			continue
		}
		if d := max(i-want, want-i); d < bestDist {
			best, bestDist = level, d
		}
	}
	if best == "" {
		return nil, "", nil
	}
	return m.Effort[best], best, m.DropParams
}

// ReservedKeys are the top-level keys of a request that no fragment may set and no dropParams may name: the conversation, the tools, the stream, the answer's
// format, and the parameters the HOST itself decides (the output limit, the stream options, the number of choices) or that would make the provider constrain
// the answer apart from the HOST's own settings (a grammar, a guided schema). Keys are compared with the case, the underscores and the hyphens removed, at
// every depth (D144), so that camelCase, snake_case and kebab-case spellings of the same name are one.
var ReservedKeys = []string{"model", "messages", "input", "contents", "system", "systemInstruction", "tools", "tool_choice", "toolConfig", "stream", "response_format",
	"max_tokens", "max_completion_tokens", "stream_options", "n", "grammar", "json_schema", "guided_json", "guided_regex", "guided_grammar",
	"safety_settings", "cached_content", "functions", "function_call"}

// reservedPaths are the reserved keys below a top-level key, in the normalised spelling: Gemini's output limit and the settings that make it constrain the
// answer itself.
var reservedPaths = []string{"generationconfig.maxoutputtokens", "generationconfig.responsemimetype", "generationconfig.responseschema", "generationconfig.responsejsonschema"}

func normKey(k string) string {
	return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(k))
}

// ReservedKey reports whether a top-level request key is reserved.
func ReservedKey(k string) bool {
	nk := normKey(k)
	for _, r := range ReservedKeys {
		if normKey(r) == nk {
			return true
		}
	}
	return false
}

// CheckFragment refuses a fragment that sets a reserved key at any depth. The one top-level key a fragment may carry that is also the HOST's own is
// "generationConfig", spelled so (the adapter merges into it): its other spellings are the same key and are refused.
func CheckFragment(frag map[string]any) error {
	return checkFragment(frag, "", true)
}

func checkFragment(frag map[string]any, prefix string, top bool) error {
	for k, v := range frag {
		nk := normKey(k)
		full := prefix + nk
		if top && ReservedKey(k) {
			return fmt.Errorf("a request fragment may not set %q", k)
		}
		if top && nk == "generationconfig" && k != "generationConfig" {
			return fmt.Errorf("a request fragment may not set %q (write generationConfig)", k)
		}
		for _, rp := range reservedPaths {
			if full == rp {
				return fmt.Errorf("a request fragment may not set %q", full)
			}
		}
		if m, ok := v.(map[string]any); ok {
			if err := checkFragment(m, full+".", false); err != nil {
				return err
			}
		}
	}
	return nil
}

// MergeInto deep-merges a fragment into a request body: objects merge, anything else of the fragment replaces.
func MergeInto(body, frag map[string]any) {
	for k, v := range frag {
		fm, fok := v.(map[string]any)
		bm, bok := body[k].(map[string]any)
		if fok && bok {
			MergeInto(bm, fm)
			continue
		}
		if fok { // copy, so that the fragment of the configuration is never shared with a request
			c := map[string]any{}
			MergeInto(c, fm)
			body[k] = c
			continue
		}
		body[k] = v
	}
}

// ApplyEffort adds the effort fragment to a request body and removes the parameters the model's entry says go with it; it returns the level
// applied ("" when nothing was).
func (p ProviderSettings) ApplyEffort(body map[string]any, name, effort string) string {
	frag, applied, drop := p.Fragment(name, effort)
	if applied == "" {
		return ""
	}
	MergeInto(body, frag)
	for _, k := range drop {
		delete(body, k)
	}
	return applied
}

// CandidateView is what the compile of a release found for one candidate model that is to answer with structured output.
type CandidateView struct {
	Provider string   `json:"provider"`
	Model    string   `json:"model"`
	Mode     string   `json:"mode"`
	Dropped  []string `json:"dropped,omitempty"` // the keywords the provider view lacks
	Bytes    int      `json:"bytes"`
}

// Candidates lists the models a definition may ask: the primary, the fallbacks and the routing candidates, each once.
func Candidates(m agent.ModelProfile) []agent.ModelRef {
	out := []agent.ModelRef{{Provider: m.Provider, Model: m.Model}}
	out = append(out, m.Fallbacks...)
	if m.Routing != nil {
		for _, c := range m.Routing.Candidates {
			out = append(out, c.Ref())
		}
	}
	seen := map[agent.ModelRef]bool{}
	uniq := out[:0]
	for _, r := range out {
		if !seen[r] {
			seen[r] = true
			uniq = append(uniq, r)
		}
	}
	return uniq
}

// CheckOutput is the compile and activation check of a release with structured output: for every candidate the provider view of the schema is
// made and held against the limits the candidate's provider declares. It fails closed, saying which candidate and which limit. A provider the
// configuration does not list has no declared limits and is asked in the prompt only.
func CheckOutput(settings map[string]ProviderSettings, def agent.Definition) ([]CandidateView, error) {
	if def.Output == nil {
		return nil, nil
	}
	var views []CandidateView
	for _, ref := range Candidates(def.Model) {
		pol := settings[ref.Provider].StructuredFor(ref.Model)
		mode := pol.Mode
		if mode == "" {
			mode = StructuredNone
		}
		schema, err := def.Output.AnswerSchema()
		if err != nil {
			return nil, fmt.Errorf("output.schema: %w", err)
		}
		_, st, err := structout.View(schema, pol.Transform())
		if err != nil {
			return nil, fmt.Errorf("output.schema for %s/%s: %w", ref.Provider, ref.Model, err)
		}
		if pol.Constrains() {
			if err := pol.Limits.Check(st); err != nil {
				return nil, fmt.Errorf("output.schema is not accepted by %s/%s: %w", ref.Provider, ref.Model, err)
			}
		}
		views = append(views, CandidateView{Provider: ref.Provider, Model: ref.Model, Mode: mode, Dropped: st.Dropped, Bytes: st.Bytes})
	}
	return views, nil
}

// SchemaOf is the schema of a request's output, raw as the release holds it.
type StructuredRequest struct {
	Name   string          // the name some providers want for the schema
	Schema json.RawMessage // the full schema as the release wrote it; an adapter makes the provider view
}
