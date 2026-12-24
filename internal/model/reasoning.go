package model

// Reasoning that is given back (ADR-0001 D174): which endpoint a provider's state belongs to, and when a request thinks.

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"idp-host/internal/agent"
)

// EndpointID is EndpointIDFor without a scope.
func EndpointID(kind, baseURL string) string { return EndpointIDFor(kind, baseURL, "") }

// EndpointIDFor is the identity of an endpoint for provider state: the provider kind and the scheme, host, port and path of the base URL (two vendors behind
// one gateway differ in the path; query and a trailing slash do not count; scheme and host are lower case). The configured name and the model do not
// decide. An explicit scope (stateScope) replaces the address: providers that say the same scope share their state on purpose, and only they.
func EndpointIDFor(kind, baseURL, scope string) string {
	kind = strings.ToLower(kind)
	if scope != "" {
		return kind + "|scope:" + scope
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return kind + "|" + strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")
}

var legacyHostRE = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)

// NormalizeEndpoint reads the endpoint an operator names (purge-reasoning -endpoint) into the identity that is stored: an identity (kind|address or
// kind|scope:name, in any case but the scope's), or the URL of the provider (kind openai). Anything else is refused, so that a purge never silently
// matches nothing for want of a normal form.
func NormalizeEndpoint(in string) (string, error) {
	in = strings.TrimSpace(in)
	kind, rest := "openai", in
	if i := strings.Index(in, "|"); i >= 0 {
		kind, rest = strings.ToLower(strings.TrimSpace(in[:i])), strings.TrimSpace(in[i+1:])
		if kind == "" || strings.Contains(rest, "|") {
			return "", errors.New("an endpoint is kind|address, kind|scope:name, or the URL of the provider")
		}
	}
	if strings.Contains(in, "|") && legacyHostRE.MatchString(rest) {
		return kind + "|" + strings.ToLower(rest), nil // the identity of the builds before D191: the host alone
	}
	if name, ok := strings.CutPrefix(rest, "scope:"); ok && strings.Contains(in, "|") {
		if name == "" {
			return "", errors.New("an endpoint scope needs a name")
		}
		return EndpointIDFor(kind, "", name), nil
	}
	u, err := url.Parse(rest)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("endpoint %q is not an identity (openai|https://host/path) or an http(s) URL", in)
	}
	return EndpointIDFor(kind, rest, ""), nil
}

// Thinks says whether a request to the model with this effort asks it to think: a level above off, or no effort at a provider whose models think
// by default (D174). The provider's own settings are the only source; a provider the configuration does not list does not think by default.
func (p ProviderSettings) Thinks(effort string) bool {
	switch effort {
	case EffortOff:
		return false
	case EffortLow, EffortMedium, EffortHigh:
		return true
	}
	return p.ThinksByDefault
}

// OffFragment is the request fragment that turns thinking off for the model, and whether the operator wrote one for it. Only an explicit "off"
// entry counts: the nearest-level rule of Fragment must never pick another level for off.
func (p ProviderSettings) OffFragment(name string) (map[string]any, bool) {
	m := p.For(name)
	if m == nil {
		return nil, false
	}
	f, ok := m.Effort[EffortOff]
	return f, ok
}

// ThinkingBlocksTools says which candidate of the release keeps it from having tools: one that is asked to think and can do so neither beside tools as it is
// (ThinksFreely, D333) nor by being given its reasoning back (RoundTrip; D137, D174). "" when none does. The release's effort is its own; a candidate thinks
// by its provider's settings.
func ThinkingBlocksTools(settings map[string]ProviderSettings, m agent.ModelProfile) string {
	for _, ref := range Candidates(m) {
		s := settings[ref.Provider]
		if s.Thinks(m.Effort) && !s.RoundTrip && !s.ThinksFreely {
			return ref.Provider + "/" + ref.Model
		}
	}
	return ""
}

// NoTools reports whether a run of the definition gets no tool by any path: a structured answer (D132), or a candidate that thinks and cannot in a request that
// carries tools (D137, D174, D333).
func NoTools(settings map[string]ProviderSettings, def *agent.Definition) bool {
	return def.NoTools() || ThinkingBlocksTools(settings, def.Model) != ""
}

// StepLimit is how many steps a run of the effective definition may make: one where it gets no tool, or only the caller's, who answers them in another run (D19). The
// harness runs by it, and the API decides by it whether a message to a run in progress can still be given to a step (D400).
func StepLimit(settings map[string]ProviderSettings, def *agent.Definition, callerTools bool) int {
	if callerTools || NoTools(settings, def) {
		return 1
	}
	return def.Limits.MaxSteps
}

// CheckThinking is the compile and activation check of a release with tools (D137, D174): every candidate that is asked to think must be able to beside
// tools (ThinkingBlocksTools), and one that gives its reasoning back must have an explicit way to be asked not to. It names the candidate.
func CheckThinking(settings map[string]ProviderSettings, doc *agent.Document) error {
	eff := doc.Effective()
	if doc.Definition.Output != nil {
		// A structured answer has no tools (D132), but json_object together with thinking is not confirmed by DeepSeek's documents, which the owner
		// treats as rejected (D188): a candidate that thinks by default needs the release to say effort off, unless its kind is known to take both (D333).
		// The off entry must exist where the reasoning is given back.
		if doc.Definition.Model.Effort != EffortOff {
			for _, ref := range Candidates(doc.Definition.Model) {
				if s := settings[ref.Provider]; s.ThinksByDefault && !s.ThinksFreely {
					return fmt.Errorf("a release with structured output needs model.effort off: candidate %s thinks by default, and json_object with thinking is not confirmed by its provider", ref.Provider+"/"+ref.Model)
				}
			}
		}
		return checkOffEntries(settings, doc)
	}
	if len(eff.Tools.Allow) == 0 && len(eff.Context.Tools) == 0 && len(eff.Subagents) == 0 && !hasOnDemand(doc) {
		return nil
	}
	if who := ThinkingBlocksTools(settings, doc.Definition.Model); who != "" {
		if doc.Definition.Model.Effort == "" {
			return fmt.Errorf("model %s thinks when no effort is set and cannot think in a request that carries tools: %s", who, cannotThinkWithTools)
		}
		return fmt.Errorf("model.effort %s with tools: candidate %s cannot think in a request that carries tools: %s", doc.Definition.Model.Effort, who, cannotThinkWithTools)
	}
	return checkOffEntries(settings, doc)
}

// cannotThinkWithTools is why a candidate is refused, and what helps, by what a provider can do and not by its kind.
const cannotThinkWithTools = "its provider neither takes an effort beside tools nor is given its reasoning back (reasoningRoundTrip); a release with tools needs model.effort off, or candidates that all can"

func checkOffEntries(settings map[string]ProviderSettings, doc *agent.Document) error {
	for _, ref := range Candidates(doc.Definition.Model) {
		s := settings[ref.Provider]
		if s.RoundTrip || s.ThinksByDefault {
			// a provider that thinks by default has no way to be asked not to without an off entry that matches the model: "off" would send nothing
			// and the model would think (D198; the startup checks the models that are named, this one the models a release names)
			if _, ok := s.OffFragment(ref.Model); !ok {
				return fmt.Errorf("candidate %s/%s thinks by default or gives its reasoning back, and no entry of the configuration gives its model an explicit effort off", ref.Provider, ref.Model)
			}
		}
	}
	return nil
}

func hasOnDemand(doc *agent.Document) bool {
	for _, s := range doc.Skills {
		for _, r := range s.Definition.Resources {
			if r.OnDemand {
				return true
			}
		}
	}
	return false
}
