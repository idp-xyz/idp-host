package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"idp-host/internal/structout"
)

// Output is a release's structured output (ADR-0001 D127-D135): the answer is one JSON value that conforms to Schema, which the HOST
// validates with the full schema whatever the provider was asked.
type Output struct {
	Format string `json:"format"` // json
	// Schema is kept as it was written, the order of its keys included: a provider generates the fields in the order the schema lists them.
	Schema   json.RawMessage `json:"schema"`
	Delivery string          `json:"delivery,omitempty"` // message (default): the answer is a JSON text message; activity: an ACTIVITY_SNAPSHOT
	// ActivityType is the type of the activity an answer is delivered as; the release alone names it, never the model.
	ActivityType string `json:"activityType,omitempty"`
	MaxBytes     int    `json:"maxBytes,omitempty"`    // the longest answer in bytes; default 64 KiB, at most 256 KiB
	MaxDepth     int    `json:"maxDepth,omitempty"`    // the deepest nesting of the answer; default 32, at most 64
	MaxAttempts  int    `json:"maxAttempts,omitempty"` // model calls in all for an answer that does not hold (the first and the others): default 2, at most 2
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
	if o.MaxBytes < 1 || o.MaxBytes > structout.MaxMaxBytes {
		bad("output.maxBytes must be within [1, %d]", structout.MaxMaxBytes)
	}
	if o.MaxDepth < 1 || o.MaxDepth > structout.MaxMaxDepth {
		bad("output.maxDepth must be within [1, %d]", structout.MaxMaxDepth)
	}
	if o.MaxAttempts < 1 || o.MaxAttempts > 2 {
		bad("output.maxAttempts must be 1 or 2")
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
	case d.Definition.Model.Effort != "":
		return fmt.Errorf("model.effort is only for a release without %s", what)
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
