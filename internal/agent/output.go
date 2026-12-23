package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"idp-host/internal/structout"
)

// Output is a release's structured output (ADR-0001 D127-D135): the answer is one JSON value that conforms to Schema, which the HOST
// validates with the full schema whatever the provider was asked.
type Output struct {
	Format string `json:"format"` // json
	// Schema is kept as it was written, the order of its keys included: a provider generates the fields in the order the schema lists them.
	Schema   json.RawMessage `json:"schema,omitempty"`
	Delivery string          `json:"delivery,omitempty"` // message (default): the answer is a JSON text message; activity: an ACTIVITY_SNAPSHOT
	// ActivityType is the type of the activity an answer is delivered as; the release alone names it, never the model.
	ActivityType string `json:"activityType,omitempty"`
	MaxBytes     int    `json:"maxBytes,omitempty"`    // the longest answer in bytes; default 64 KiB, at most 256 KiB
	MaxDepth     int    `json:"maxDepth,omitempty"`    // the deepest nesting of the answer; default 32, at most 64
	MaxAttempts  int    `json:"maxAttempts,omitempty"` // model calls in all for an answer that does not hold (the first and the others): default 2, at most 2
	// Surface makes the answer an A2UI component graph that the HOST binds to business data outside the model (ADR-0001 D297-D310).
	Surface *Surface `json:"surface,omitempty"`
}

// Delivery modes of an Output.
const (
	DeliverMessage  = "message"
	DeliverActivity = "activity"
)

// Efforts of ModelProfile.Effort.
const (
	EffortOff    = "off"
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
)

// ActivitySurface is the activity type the HOST keeps for the surfaces it renders itself (H4); idp.* is reserved too.
const ActivitySurface = "a2ui-surface"

// ActivityPrefix is the namespace of the HOST's own activity types.
const ActivityPrefix = "idp."

var activityTypeRE = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z0-9-]+)*(/[a-z0-9-]+)*$`)

// ValidActivityType says whether a release may name the activity type.
func ValidActivityType(s string) bool {
	return len(s) <= 128 && activityTypeRE.MatchString(s) && s != ActivitySurface && s != "idp" && !strings.HasPrefix(s, ActivityPrefix)
}

func validEffort(e string) bool {
	return e == "" || e == EffortOff || e == EffortLow || e == EffortMedium || e == EffortHigh
}

func (o *Output) normalize() {
	if o.Delivery == "" {
		o.Delivery = DeliverMessage
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = structout.DefaultMaxBytes
	}
	if o.MaxDepth == 0 {
		o.MaxDepth = structout.DefaultMaxDepth
	}
	if o.MaxAttempts == 0 {
		o.MaxAttempts = 2
	}
}

// validate reports every problem of the output block (bad appends them).
func (o *Output) validate(bad func(format string, a ...any)) {
	if o.Format != "json" {
		bad("output.format must be json")
	}
	if o.MaxBytes < 1 || o.MaxBytes > structout.MaxMaxBytes {
		bad("output.maxBytes must be within [1, %d]", structout.MaxMaxBytes)
	}
	if o.MaxDepth < 1 || o.MaxDepth > structout.MaxMaxDepth {
		bad("output.maxDepth must be within [1, %d]", structout.MaxMaxDepth)
	}
	if o.MaxAttempts < 1 || o.MaxAttempts > 2 {
		bad("output.maxAttempts must be 1 or 2")
	}
	if o.Surface != nil {
		o.validateSurface(bad)
		return
	}
	switch o.Delivery {
	case DeliverMessage:
		if o.ActivityType != "" {
			bad("output.activityType is for delivery activity only")
		}
	case DeliverActivity:
		if !ValidActivityType(o.ActivityType) {
			bad("output.activityType is required with delivery activity: lower case words, dots and slashes (at most 128 characters), not a2ui-surface and not idp.*")
		}
	default:
		bad("output.delivery must be message or activity")
	}
	if _, err := structout.Compile(o.Schema); err != nil {
		bad("output.schema: %v", err)
	}
}

// toolFree reports, for the effective definition of a release, whether it offers the model no tool by any path (D132): no gateway tool, no
// HOST knowledge tool, no sub-agent, no on-demand skill resource.
func (d *Document) toolFree() string {
	eff := d.Effective()
	switch {
	case len(eff.Tools.Allow) > 0:
		return "tools"
	case len(eff.Context.Tools) > 0:
		return "knowledge tools"
	case len(eff.Subagents) > 0:
		return "sub-agents"
	}
	for _, s := range d.Skills {
		for _, r := range s.Definition.Resources {
			if r.OnDemand {
				return "on-demand skill resources"
			}
		}
	}
	return ""
}

func (d *Document) validateToolFree() error {
	what := d.toolFree()
	switch {
	case what == "":
		return nil
	case d.Definition.Output != nil:
		return fmt.Errorf("a release with structured output has no %s (output)", what)
	}
	return nil
}

// NoToolsReason says what keeps a definition from being tool free, for the checks that do not have the skills at hand (the draft).
func (d *Definition) noTools() string {
	switch {
	case len(d.Tools.Allow) > 0:
		return "tools"
	case len(d.Context.Tools) > 0:
		return "knowledge tools"
	case len(d.Subagents) > 0:
		return "sub-agents"
	}
	return ""
}

// NoTools reports whether the definition must offer no tool by any path whatever the providers are: a structured answer (D132). A thinking effort
// keeps tools away only where a candidate cannot think in a request that carries tools (D137, D174, D333), which the providers' settings decide: see
// model.ThinkingBlocksTools.
func (d *Definition) NoTools() bool {
	return d.Output != nil
}

// nulField names the first place in a definition (or skill definition) that holds U+0000, "" when none does.
func nulField(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&generic) != nil {
		return ""
	}
	var walk func(x any, path string) string
	walk = func(x any, path string) string {
		switch t := x.(type) {
		case string:
			if strings.ContainsRune(t, 0) {
				return path
			}
		case []any:
			for i, e := range t {
				if p := walk(e, fmt.Sprintf("%s[%d]", path, i)); p != "" {
					return p
				}
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				if strings.ContainsRune(k, 0) {
					return path + ".(a key)"
				}
				if q := walk(t[k], p); q != "" {
					return q
				}
			}
		}
		return ""
	}
	return walk(generic, "")
}
