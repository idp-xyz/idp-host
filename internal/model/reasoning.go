package model

// Reasoning that is given back (ADR-0001 D174): which endpoint a provider's state belongs to, and when a request thinks.

import (
	"fmt"
	"net/url"
	"strings"

	"idp-host/internal/agent"
)

// EndpointID is the identity of an endpoint for provider state: the provider kind and the host (with its port) of the base URL. The configured
// name does not decide (two names for one endpoint share state; a name moved to another host does not), and neither does the model.
func EndpointID(kind, baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(kind) + "|" + strings.ToLower(u.Host)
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

// ThinkingBlocksTools says which candidate of the release keeps it from having tools: one that is asked to think and does not give its reasoning
// back (D137, D174). "" when none does. The release's effort is its own; a candidate thinks by its provider's settings.
func ThinkingBlocksTools(settings map[string]ProviderSettings, m agent.ModelProfile) string {
	for _, ref := range Candidates(m) {
		s := settings[ref.Provider]
		if s.Thinks(m.Effort) && !s.RoundTrip {
			return ref.Provider + "/" + ref.Model
		}
	}
	return ""
}

// CheckThinking is the compile and activation check of a release with tools (D137, D174): every candidate that is asked to think must give its
// reasoning back, and a candidate that does must have an explicit way to be asked not to. It names the candidate.
func CheckThinking(settings map[string]ProviderSettings, doc *agent.Document) error {
	eff := doc.Effective()
	if doc.Definition.Output != nil {
		// A structured answer has no tools (D132), but json_object together with thinking is not confirmed by DeepSeek's documents, which the owner
		// treats as rejected (D188): a candidate that thinks by default needs the release to say effort off. The off entry must exist where it is given back.
		if doc.Definition.Model.Effort != EffortOff {
			for _, ref := range Candidates(doc.Definition.Model) {
				if settings[ref.Provider].ThinksByDefault {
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
			return fmt.Errorf("model %s thinks when no effort is set and does not give its reasoning back: a release with tools needs model.effort off, or candidates that all declare reasoningRoundTrip", who)
		}
		return fmt.Errorf("model.effort %s with tools: candidate %s does not give its reasoning back (reasoningRoundTrip), so a release with tools needs effort off or candidates that all declare it", doc.Definition.Model.Effort, who)
	}
	return checkOffEntries(settings, doc)
}

func checkOffEntries(settings map[string]ProviderSettings, doc *agent.Document) error {
	for _, ref := range Candidates(doc.Definition.Model) {
		s := settings[ref.Provider]
		if s.RoundTrip {
			if _, ok := s.OffFragment(ref.Model); !ok {
				return fmt.Errorf("candidate %s/%s gives its reasoning back and has no explicit effort off entry in the configuration", ref.Provider, ref.Model)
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
