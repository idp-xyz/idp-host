// Package agent defines the AgentRelease (ADR-0001 D2): the immutable, content-addressed document
// that fixes everything an agent's behaviour depends on - instructions, model, tools, confirmation
// policy and limits - and the editable definition it is compiled from. A run records the digest of
// the release it ran.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"idp-host/internal/canonical"
	"idp-host/internal/guard"
)

// SchemaVersion identifies the release document format.
const SchemaVersion = "idp.host.agent/v1"

// Confirmation policy values.
const (
	ConfirmAuto    = "auto"    // the tool call is executed without asking
	ConfirmConfirm = "confirm" // the run waits for the owner's confirmation
)

// AllowAll in a tool allow list grants every tool the gateway shows the caller.
const AllowAll = "*"

// Tool names the HOST reserves for itself (ADR-0001 D22, D23): a sub-agent is offered to the model as
// agent__<name>; an on-demand skill resource is read through resource__read. A gateway tool with one
// of these prefixes is never offered, and an allow list may not name one.
const (
	SubagentToolPrefix = "agent__"
	ResourceToolPrefix = "resource__"
	ResourceReadTool   = ResourceToolPrefix + "read"

	// KnowledgeToolPrefix names the HOST's own knowledge tools (D65): they read the CMI as the member, not through a gateway.
	// A release turns them on by name in context.tools; a gateway tool with the prefix is never offered.
	KnowledgeToolPrefix = "knowledge__"
	KnowledgeSearchTool = KnowledgeToolPrefix + "search"
	KnowledgeReadTool   = KnowledgeToolPrefix + "read"
	KnowledgeFindTool   = KnowledgeToolPrefix + "find"
)

// KnowledgeTools lists the HOST's knowledge tools in the order they are offered.
var KnowledgeTools = []string{KnowledgeSearchTool, KnowledgeReadTool, KnowledgeFindTool}

// Rewrite values of context.rewrite (D66).
const (
	RewriteOff   = "off"   // the last user message is the query, as before (default)
	RewriteModel = "model" // a thread with earlier turns: the release's model writes the last question as one self-contained sentence
)

// Reserved reports whether a tool name belongs to the HOST's reserved prefixes.
func Reserved(tool string) bool {
	return strings.HasPrefix(tool, SubagentToolPrefix) || strings.HasPrefix(tool, ResourceToolPrefix) || strings.HasPrefix(tool, KnowledgeToolPrefix)
}

// KnowledgeToolOn reports whether the release's context policy turns the HOST's knowledge tool on (D65).
func (c ContextPolicy) KnowledgeToolOn(tool string) bool {
	return c.CMI && slices.Contains(c.Tools, tool)
}

// HasKnowledgeTools reports whether any of the knowledge tools is on.
func (c ContextPolicy) HasKnowledgeTools() bool { return c.CMI && len(c.Tools) > 0 }

// ResolvesPackage reports whether a run of the release gets a context package from the CMI when it is created (D32, D357).
func (c ContextPolicy) ResolvesPackage() bool { return c.CMI && c.Package != PackageOff }

// RewritesQuestion reports whether the release lets the HOST rewrite the first question of a thread that has earlier turns (D66).
func (c ContextPolicy) RewritesQuestion() bool { return c.CMI && c.Rewrite == RewriteModel }

// SubagentToolName is the model-facing tool name of a sub-agent reference.
func SubagentToolName(name string) string { return SubagentToolPrefix + name }

// Skill merge rules (ADR-0001 D24).
const (
	MergeAppend      = "append"      // skill instructions follow the agent's (default)
	MergePrepend     = "prepend"     // skill instructions precede the agent's
	MergePlaceholder = "placeholder" // skill instructions replace {{skills}} in the agent's instructions
	MergeUnion       = "union"       // tools: the agent's allow list plus every skill's tools (default)
	MergeCeiling     = "ceiling"     // tools: the agent's allow list is an upper bound; a skill may not exceed it
	MergeStrictest   = "strictest"   // confirmation: confirm anywhere means confirm (default)
	MergeAgent       = "agent"       // confirmation: the agent's per-tool overrides win
)

// SkillsPlaceholder marks where MergePlaceholder puts the skills' instructions.
const SkillsPlaceholder = "{{skills}}"

var (
	nameRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)
	toolNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	gatewayRE  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	providerRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	digestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	a2aURLRE   = regexp.MustCompile(`^https?://[^\s"'<>]{1,500}$`)
)

// ValidName reports whether s may name an agent.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// Definition is the editable part of an agent: what the release fixes.
type Definition struct {
	Instructions string             `json:"instructions"`
	Model        ModelProfile       `json:"model"`
	Tools        ToolPolicy         `json:"tools"`
	Confirmation ConfirmationPolicy `json:"confirmation"`
	Limits       Limits             `json:"limits"`
	Skills       []SkillRef         `json:"skills,omitempty"`    // resolved and embedded when a release is compiled (D17)
	Subagents    []SubagentRef      `json:"subagents,omitempty"` // other agents this one may delegate to (D22)
	SkillMerge   SkillMerge         `json:"skillMerge,omitzero"` // how skills are merged into the effective definition (D24)
	Guards       Guards             `json:"guards,omitzero"`     // input and output content guards (D27, D28)
	Evaluation   Evaluation         `json:"evaluation,omitzero"` // the fixed evaluation set and whether approval needs it (D26)
	Context      ContextPolicy      `json:"context,omitzero"`    // context from the CMI at run creation (D32)
	Output       *Output            `json:"output,omitempty"`    // structured output: the answer is one JSON value that conforms to a schema (D128)
}

// ContextPolicy asks the HOST to resolve a ContextPackage from the CMI for every run of the release
// (D32): the caller's last user message is the query, the thread is the scope. OnError decides what
// a CMI failure does: skip (run without CMI context, event recorded; default) or fail (run refused).
type ContextPolicy struct {
	CMI       bool     `json:"cmi,omitempty"`
	Purpose   string   `json:"purpose,omitempty"`
	MaxTokens int      `json:"maxTokens,omitempty"` // CMI budget (0 = the CMI's default: 3000 since CMI ADR-0001 D46, 2000 before; at most 32000)
	MaxItems  int      `json:"maxItems,omitempty"`  // CMI budget (default 20, at most 100)
	Kinds     []string `json:"kinds,omitempty"`     // memory | knowledge (empty = both)
	Sources   []string `json:"sources,omitempty"`   // knowledge sources (empty = all visible)
	OnError   string   `json:"onError,omitempty"`   // skip (default) | fail
	OnStale   string   `json:"onStale,omitempty"`   // continue (default) | refresh | fail: what a stale package means at a later step (CMI D24)
	Tools     []string `json:"tools,omitempty"`     // the HOST's knowledge tools this release turns on: knowledge__search | knowledge__read | knowledge__find (D65)
	Rewrite   string   `json:"rewrite,omitempty"`   // off (default) | model: the question of a thread with earlier turns is rewritten before the first retrieval (D66)
	// Package is on (default) or off (D357): off leaves out the package at run creation and keeps the knowledge tools, so that a run starts without internal data and
	// reads the CMI only when the model calls one of them.
	Package string `json:"package,omitempty"`
}

// The values of ContextPolicy.Package.
const (
	PackageOn  = "on"
	PackageOff = "off"
)

// Guards are the release's content guards.
type Guards struct {
	Input  InputGuard  `json:"input"`
	Output OutputGuard `json:"output,omitzero"`
}

// InputGuard decides what happens to tool results and caller context before the model sees them
// (D27): off, wrap (mark as untrusted, report findings) or block (wrap and withhold flagged content).
type InputGuard struct {
	ToolResults string `json:"toolResults"`
	Context     string `json:"context"`
}

// OutputGuard filters the model's output (D28): blocked patterns (RE2) in addition to the tenant's,
// built-in redactions (email, phone, card), an external classifier registered in the HOST
// configuration with its failure policy, and strict mode (the answer is released only after the
// checks, so nothing is streamed before them).
type OutputGuard struct {
	Patterns   []string `json:"patterns,omitempty"`
	Redact     []string `json:"redact,omitempty"`
	Classifier string   `json:"classifier,omitempty"`
	OnError    string   `json:"onError,omitempty"` // allow (default) | block
	Strict     bool     `json:"strict,omitempty"`
}

// SubagentRef names another agent of the tenant this agent may delegate to; Version 0 means the
// agent's current release at compile time. Description is what the model reads to decide when to
// delegate.
type SubagentRef struct {
	Name        string  `json:"name"`
	Version     int     `json:"version,omitempty"`
	Description string  `json:"description"`
	A2A         *A2ARef `json:"a2a,omitempty"` // a remote agent reached through its A2A agent card (D30)
	// Brief is how the task is given to the agent (D420): BriefStructured, or empty for one text. Normalize clears BriefText, so that a release from before
	// the field and one that says "text" have the same digest.
	Brief string `json:"brief,omitempty"`
}

// The values of SubagentRef.Brief (D420).
const (
	BriefText       = "text"       // the model writes the task as one text (input)
	BriefStructured = "structured" // the model writes goal, context, boundaries and expected; the HOST lays them out and says how the sub-agent's run ended (D421, D422)
)

// A2ARef points at a remote A2A agent. Delegation sends a blocking message/send to the card's
// URL with the credential the HOST configuration holds for that peer; a remote task that ends
// anywhere but completed is a tool error.
type A2ARef struct {
	CardURL string `json:"cardUrl"`
}

// EmbeddedSubagent is a resolved sub-agent reference inside an agent release: which release of
// the other agent a delegation runs. Only its identity is embedded, never its content. A remote
// agent carries its card URL instead of an agent id and digest.
type EmbeddedSubagent struct {
	Name    string  `json:"name"`
	AgentID string  `json:"agentId,omitempty"`
	Version int     `json:"version,omitempty"`
	Digest  string  `json:"digest,omitempty"`
	A2A     *A2ARef `json:"a2a,omitempty"`
}

// SkillMerge fixes how embedded skills combine with the agent's own definition.
type SkillMerge struct {
	Instructions string `json:"instructions"` // append | prepend | placeholder
	Tools        string `json:"tools"`        // union | ceiling
	Confirmation string `json:"confirmation"` // strictest | agent
}

// ModelProfile selects the model and its parameters; Fallbacks are tried in order when the
// primary provider fails. Routing (D29) widens the pool with described candidates and chooses the
// attempt order by strategy.
type ModelProfile struct {
	Provider        string     `json:"provider"`
	Model           string     `json:"model"`
	Temperature     *float64   `json:"temperature,omitempty"`
	MaxOutputTokens int        `json:"maxOutputTokens,omitempty"`
	Fallbacks       []ModelRef `json:"fallbacks,omitempty"`
	Routing         *Routing   `json:"routing,omitempty"`
	// Effort is how hard the model thinks (D63-2, D127): off, low, medium or high; absent leaves the provider's own default. It is the
	// release's alone. A release with tools may set one other than off when every candidate can think in a request that carries tools: its
	// provider takes the two together, or is given its reasoning back (D174, D333; model.CheckThinking).
	Effort string `json:"effort,omitempty"`
}

// Routing strategies (D29).
const (
	RouteOrdered    = "ordered"    // the primary, then the fallbacks, then the candidates (default)
	RouteCost       = "cost"       // cheapest first, from the declared prices and the call's size
	RouteLatency    = "latency"    // fastest first, from what this process observed (errors count as slow)
	RouteCapability = "capability" // the candidate declaring the most capabilities first
)

// Capabilities a candidate may declare.
const (
	CapabilityTools       = "tools"
	CapabilityJSON        = "json"
	CapabilityReasoning   = "reasoning"
	CapabilityVision      = "vision"
	CapabilityLongContext = "longContext"
)

// Routing describes the candidates and the strategy.
type Routing struct {
	Strategy   string      `json:"strategy"`
	Candidates []Candidate `json:"candidates"`
}

// Candidate is a model with what the router needs to know about it. Prices are per 1k tokens in the
// tenant's unit of account; capabilities, when declared, must include "tools" for a call that
// offers tools; a call larger than MaxContextTokens skips the candidate.
type Candidate struct {
	Provider         string   `json:"provider"`
	Model            string   `json:"model"`
	CostPer1kInput   float64  `json:"costPer1kInput,omitempty"`
	CostPer1kOutput  float64  `json:"costPer1kOutput,omitempty"`
	Capabilities     []string `json:"capabilities,omitempty"`
	MaxContextTokens int      `json:"maxContextTokens,omitempty"`
}

// ModelRef names a provider and model.
type ModelRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// ToolPolicy names the MCP gateway and the exposed tool names the agent may use ("*" = all the
// gateway shows the caller). Empty Allow means the agent has no tools.
type ToolPolicy struct {
	Gateway string   `json:"gateway,omitempty"`
	Allow   []string `json:"allow"`
}

// ConfirmationPolicy decides which tool calls wait for the owner (ADR-0001 D7).
type ConfirmationPolicy struct {
	Default string            `json:"default"`
	Tools   map[string]string `json:"tools,omitempty"`
}

// For returns the policy for a tool.
func (c ConfirmationPolicy) For(tool string) string {
	if v, ok := c.Tools[tool]; ok {
		return v
	}
	return c.Default
}

// Limits bound a run. MaxTokensPerRun 0 means "the tenant policy's default" (ADR-0001 D15), and so does MaxTokensPerTree (D410): the ceiling over what a run
// and every sub-agent run below it use together. It holds for the runs that are the root of their tree; the one of a sub-agent's own release is not looked at.
// MaxSubagentDepth is how deep delegation may nest below a run of this release: a run at depth d
// may delegate only while d < MaxSubagentDepth (D22).
type Limits struct {
	MaxSteps                   int   `json:"maxSteps"`
	MaxToolCallsPerStep        int   `json:"maxToolCallsPerStep"`
	RunTimeoutSeconds          int   `json:"runTimeoutSeconds"`
	ConfirmationTimeoutSeconds int   `json:"confirmationTimeoutSeconds"`
	MaxTokensPerRun            int64 `json:"maxTokensPerRun,omitempty"`
	MaxTokensPerTree           int64 `json:"maxTokensPerTree,omitempty"`
	MaxSubagentDepth           int   `json:"maxSubagentDepth,omitempty"`
}

// Defaults applied by Normalize.
var DefaultLimits = Limits{MaxSteps: 10, MaxToolCallsPerStep: 8, RunTimeoutSeconds: 300, ConfirmationTimeoutSeconds: 900, MaxSubagentDepth: 1}

// MaxSubagentDepth is the deepest nesting a release may allow.
const MaxSubagentDepth = 5

// Normalize fills defaults and sorts the allow list so equal definitions compile to equal releases.
func (d *Definition) Normalize() {
	if d.Output != nil {
		d.Output.normalize()
	}
	if d.Limits.MaxSteps == 0 {
		d.Limits.MaxSteps = DefaultLimits.MaxSteps
	}
	if d.Limits.MaxToolCallsPerStep == 0 {
		d.Limits.MaxToolCallsPerStep = DefaultLimits.MaxToolCallsPerStep
	}
	if d.Limits.RunTimeoutSeconds == 0 {
		d.Limits.RunTimeoutSeconds = DefaultLimits.RunTimeoutSeconds
	}
	if d.Limits.ConfirmationTimeoutSeconds == 0 {
		d.Limits.ConfirmationTimeoutSeconds = DefaultLimits.ConfirmationTimeoutSeconds
	}
	if d.Limits.MaxSubagentDepth == 0 {
		d.Limits.MaxSubagentDepth = DefaultLimits.MaxSubagentDepth
	}
	for i := range d.Subagents {
		if d.Subagents[i].Brief == BriefText { // D420: the default, said aloud
			d.Subagents[i].Brief = ""
		}
	}
	if d.SkillMerge.Instructions == "" {
		d.SkillMerge.Instructions = MergeAppend
	}
	if d.SkillMerge.Tools == "" {
		d.SkillMerge.Tools = MergeUnion
	}
	if d.SkillMerge.Confirmation == "" {
		d.SkillMerge.Confirmation = MergeStrictest
	}
	if d.Guards.Input.ToolResults == "" {
		d.Guards.Input.ToolResults = guard.ModeWrap
	}
	if d.Guards.Input.Context == "" {
		d.Guards.Input.Context = guard.ModeWrap
	}
	if d.Confirmation.Default == "" {
		d.Confirmation.Default = ConfirmAuto
	}
	if d.Tools.Allow == nil {
		d.Tools.Allow = []string{}
	}
	sort.Strings(d.Tools.Allow)
	if d.Model.Fallbacks == nil {
		d.Model.Fallbacks = []ModelRef{}
	}
}

// Validate checks a definition. It fails closed on anything the harness could misinterpret.
func (d *Definition) Validate() error {
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }
	if strings.TrimSpace(d.Instructions) == "" || len(d.Instructions) > 64<<10 {
		bad("instructions are required (at most 64 KiB)")
	}
	if !providerRE.MatchString(d.Model.Provider) || d.Model.Model == "" || len(d.Model.Model) > 256 {
		bad("model.provider and model.model are required")
	}
	if d.Model.Temperature != nil && (*d.Model.Temperature < 0 || *d.Model.Temperature > 2) {
		bad("model.temperature must be within [0, 2]")
	}
	if d.Model.MaxOutputTokens < 0 || d.Model.MaxOutputTokens > 1<<20 {
		bad("model.maxOutputTokens out of range")
	}
	for i, f := range d.Model.Fallbacks {
		if !providerRE.MatchString(f.Provider) || f.Model == "" {
			bad("model.fallbacks[%d]: provider and model are required", i)
		}
	}
	if r := d.Model.Routing; r != nil {
		if r.Strategy != RouteOrdered && r.Strategy != RouteCost && r.Strategy != RouteLatency && r.Strategy != RouteCapability {
			bad("model.routing.strategy must be ordered, cost, latency or capability")
		}
		if len(r.Candidates) == 0 || len(r.Candidates) > 16 {
			bad("model.routing.candidates must have 1-16 entries")
		}
		seenC := map[string]bool{}
		for i, c := range r.Candidates {
			if !providerRE.MatchString(c.Provider) || c.Model == "" || len(c.Model) > 256 || seenC[c.Provider+"/"+c.Model] {
				bad("model.routing.candidates[%d]: invalid or duplicated", i)
			}
			seenC[c.Provider+"/"+c.Model] = true
			if c.CostPer1kInput < 0 || c.CostPer1kOutput < 0 || c.MaxContextTokens < 0 || c.MaxContextTokens > 100_000_000 {
				bad("model.routing.candidates[%d]: prices and context size must be >= 0", i)
			}
			for _, cap := range c.Capabilities {
				if cap != CapabilityTools && cap != CapabilityJSON && cap != CapabilityReasoning && cap != CapabilityVision && cap != CapabilityLongContext {
					bad("model.routing.candidates[%d]: unknown capability %q", i, cap)
				}
			}
		}
	}
	seen := map[string]bool{}
	for _, t := range d.Tools.Allow {
		if t != AllowAll && !toolNameRE.MatchString(t) || seen[t] || Reserved(t) {
			bad("tools.allow entry %q is invalid, reserved or duplicated", t)
		}
		seen[t] = true
	}
	if len(d.Tools.Allow) > 0 && !gatewayRE.MatchString(d.Tools.Gateway) {
		bad("tools.gateway is required when tools are allowed")
	}
	if len(d.Tools.Allow) == 0 && d.Tools.Gateway != "" && !gatewayRE.MatchString(d.Tools.Gateway) {
		bad("tools.gateway is invalid")
	}
	if d.Confirmation.Default != ConfirmAuto && d.Confirmation.Default != ConfirmConfirm {
		bad("confirmation.default must be auto or confirm")
	}
	for tool, v := range d.Confirmation.Tools {
		if !toolNameRE.MatchString(tool) || (v != ConfirmAuto && v != ConfirmConfirm) {
			bad("confirmation.tools[%q] is invalid", tool)
		}
	}
	names := map[string]bool{}
	for i, s := range d.Skills {
		if !ValidName(s.Name) || s.Version < 0 || names[s.Name] {
			bad("skills[%d]: invalid or duplicated", i)
		}
		names[s.Name] = true
	}
	subs := map[string]bool{}
	for i, s := range d.Subagents {
		// the model-facing tool name must fit every provider's 64-character limit
		if !ValidName(s.Name) || len(SubagentToolName(s.Name)) > 64 || s.Version < 0 || subs[s.Name] {
			bad("subagents[%d]: invalid, too long or duplicated", i)
		}
		if strings.TrimSpace(s.Description) == "" || len(s.Description) > 1024 {
			bad("subagents[%d]: description is required (at most 1024 characters)", i)
		}
		if s.A2A != nil {
			if s.Version != 0 {
				bad("subagents[%d]: a remote agent has no pinned version", i)
			}
			if !a2aURLRE.MatchString(s.A2A.CardURL) {
				bad("subagents[%d]: a2a.cardUrl must be an http(s) URL (at most 512 characters)", i)
			}
		}
		if s.Brief != "" && s.Brief != BriefText && s.Brief != BriefStructured {
			bad("subagents[%d]: brief must be text or structured", i)
		}
		subs[s.Name] = true
	}
	if m := d.SkillMerge; m.Instructions != MergeAppend && m.Instructions != MergePrepend && m.Instructions != MergePlaceholder ||
		m.Tools != MergeUnion && m.Tools != MergeCeiling || m.Confirmation != MergeStrictest && m.Confirmation != MergeAgent {
		bad("skillMerge values are invalid")
	}
	if d.SkillMerge.Instructions == MergePlaceholder && strings.Count(d.Instructions, SkillsPlaceholder) != 1 {
		bad("skillMerge.instructions placeholder needs exactly one %s in the instructions", SkillsPlaceholder)
	}
	for name, mode := range map[string]string{"toolResults": d.Guards.Input.ToolResults, "context": d.Guards.Input.Context} {
		if mode != guard.ModeOff && mode != guard.ModeWrap && mode != guard.ModeBlock {
			bad("guards.input.%s must be off, wrap or block", name)
		}
	}
	if _, err := guard.NewOutput(nil, d.Guards.Output.Patterns, d.Guards.Output.Redact); err != nil {
		bad("guards.output: %v", err)
	}
	if c := d.Guards.Output.Classifier; c != "" && !providerRE.MatchString(c) {
		bad("guards.output.classifier is invalid")
	}
	if e := d.Guards.Output.OnError; e != "" && e != guard.OnErrorAllow && e != guard.OnErrorBlock {
		bad("guards.output.onError must be allow or block")
	}
	if d.Guards.Output.OnError != "" && d.Guards.Output.Classifier == "" {
		bad("guards.output.onError needs a classifier")
	}
	if err := d.Evaluation.Validate(); err != nil {
		bad("evaluation: %v", err)
	}
	if c := d.Context; c.CMI || c.Purpose != "" || c.MaxTokens != 0 || c.MaxItems != 0 || len(c.Kinds) > 0 || len(c.Sources) > 0 || c.OnError != "" || len(c.Tools) > 0 || c.Rewrite != "" || c.Package != "" {
		if !c.CMI {
			bad("context: settings need context.cmi = true")
		}
		if len(c.Purpose) > 200 || c.MaxTokens < 0 || c.MaxTokens > 32000 || c.MaxItems < 0 || c.MaxItems > 100 {
			bad("context: purpose at most 200 characters, maxTokens within [0, 32000], maxItems within [0, 100]")
		}
		for _, k := range c.Kinds {
			if k != "memory" && k != "knowledge" {
				bad("context.kinds entries must be memory or knowledge")
			}
		}
		for _, s := range c.Sources {
			if !nameRE.MatchString(s) {
				bad("context.sources entries must be source names")
			}
		}
		if c.OnError != "" && c.OnError != "skip" && c.OnError != "fail" {
			bad("context.onError must be skip or fail")
		}
		if c.OnStale != "" && c.OnStale != "continue" && c.OnStale != "refresh" && c.OnStale != "fail" {
			bad("context.onStale must be continue, refresh or fail")
		}
		seenK := map[string]bool{}
		for _, k := range c.Tools {
			if !slices.Contains(KnowledgeTools, k) || seenK[k] {
				bad("context.tools entries must be %s, each at most once", strings.Join(KnowledgeTools, ", "))
			}
			seenK[k] = true
		}
		if c.Rewrite != "" && c.Rewrite != RewriteOff && c.Rewrite != RewriteModel {
			bad("context.rewrite must be off or model")
		}
		switch c.Package {
		case "", PackageOn:
		case PackageOff: // D357: a setting that only says something about the package that is not resolved would look as if it did something
			if len(c.Tools) == 0 {
				bad("context.package off needs context.tools: nothing else would read the CMI")
			}
			for _, x := range []struct {
				name string
				set  bool
				why  string
			}{{"onError", c.OnError != "", "no package is resolved that could fail"}, {"onStale", c.OnStale != "", "there is no package that could go stale"},
				{"rewrite", c.Rewrite == RewriteModel, "there is no first retrieval to rewrite the question for"},
				{"maxTokens", c.MaxTokens != 0, "it is the budget of the package; the tools' results have the HOST's limit"}, {"kinds", len(c.Kinds) > 0, "the tools read knowledge only"}} {
				if x.set {
					bad("context.%s has no meaning with context.package off: %s", x.name, x.why)
				}
			}
		default:
			bad("context.package must be on or off")
		}
	}
	if !validEffort(d.Model.Effort) {
		bad("model.effort must be off, low, medium or high")
	}
	// (D174: an effort with tools is judged where the providers are known, at the compile and at the start of a run: model.CheckThinking)
	if o := d.Output; o != nil {
		if what := d.noTools(); what != "" {
			bad("a release with structured output has no %s (output)", what)
		}
		o.validate(bad)
		if o.Surface != nil && !gatewayRE.MatchString(d.Tools.Gateway) {
			bad("tools.gateway is required with output.surface")
		}
	}
	if path := nulField(d); path != "" {
		// a json column accepts U+0000 where jsonb refused it, and a NUL then breaks every query that reads the definition as jsonb (D138)
		bad("%s contains U+0000", path)
	}
	l := d.Limits
	if l.MaxSteps < 1 || l.MaxSteps > 200 || l.MaxToolCallsPerStep < 1 || l.MaxToolCallsPerStep > 64 ||
		l.RunTimeoutSeconds < 1 || l.RunTimeoutSeconds > 86400 || l.ConfirmationTimeoutSeconds < 1 || l.ConfirmationTimeoutSeconds > 86400 ||
		l.MaxTokensPerRun < 0 || l.MaxTokensPerRun > 100_000_000 || l.MaxTokensPerTree < 0 || l.MaxTokensPerTree > 1_000_000_000 || l.MaxSubagentDepth < 1 || l.MaxSubagentDepth > MaxSubagentDepth {
		bad("limits out of range")
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("invalid definition: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Allows reports whether the exposed tool name is in the allow list.
func (p ToolPolicy) Allows(tool string) bool {
	for _, t := range p.Allow {
		if t == AllowAll || t == tool {
			return true
		}
	}
	return false
}

// MatchesAny reports whether the policy may let the agent call a tool whose name matches one of the patterns
// (path.Match syntax). The catalogue the gateway will show is not known when a run is created, so an allow list of "*"
// counts as matching whatever the patterns are, as long as there is one: the answer fails closed (D44).
func (p ToolPolicy) MatchesAny(patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	for _, t := range p.Allow {
		if t == AllowAll {
			return true
		}
		for _, pat := range patterns {
			if ok, err := path.Match(pat, t); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// MatchesTool reports whether one tool name matches one of the patterns (path.Match syntax).
func MatchesTool(patterns []string, tool string) bool {
	for _, pat := range patterns {
		if ok, err := path.Match(pat, tool); err == nil && ok {
			return true
		}
	}
	return false
}

// Document is the sealed content of a release.
type Document struct {
	SchemaVersion string     `json:"schemaVersion"`
	ReleaseID     string     `json:"releaseId"`
	TenantID      string     `json:"tenantId"`
	AgentID       string     `json:"agentId"`
	AgentName     string     `json:"agentName"`
	Version       int        `json:"version"`
	CreatedAt     string     `json:"createdAt"` // RFC 3339, UTC
	CreatedBy     string     `json:"createdBy"`
	ApprovedBy    string     `json:"approvedBy,omitempty"` // part of the digest once approved
	Definition    Definition `json:"definition"`
	// Skills are the skill releases the definition referenced, resolved when the release was
	// compiled (one per reference, same order).
	Skills []EmbeddedSkill `json:"skills,omitempty"`
	// Subagents are the agent releases the definition's sub-agent references resolved to when the
	// release was compiled (one per reference, same order).
	Subagents []EmbeddedSubagent `json:"subagents,omitempty"`
}

// Validate checks the document, including that the embedded skills match the references and
// that the effective tool set has a gateway.
func (d *Document) Validate() error {
	if d.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schemaVersion must be %s", SchemaVersion)
	}
	if d.ReleaseID == "" || d.TenantID == "" || d.AgentID == "" || d.CreatedAt == "" || d.CreatedBy == "" {
		return errors.New("releaseId, tenantId, agentId, createdAt and createdBy are required")
	}
	if !ValidName(d.AgentName) {
		return errors.New("agentName is invalid")
	}
	if d.Version < 1 {
		return errors.New("version must be >= 1")
	}
	if err := d.Definition.Validate(); err != nil {
		return err
	}
	if len(d.Skills) != len(d.Definition.Skills) {
		return errors.New("skills: every reference must be embedded exactly once")
	}
	for i, s := range d.Skills {
		ref := d.Definition.Skills[i]
		if s.Name != ref.Name || s.Version < 1 || (ref.Version != 0 && s.Version != ref.Version) || !digestRE.MatchString(s.Digest) {
			return fmt.Errorf("skills[%d]: does not match reference %s", i, ref.Name)
		}
		if err := s.Definition.Validate(); err != nil {
			return fmt.Errorf("skills[%d]: %w", i, err)
		}
	}
	if len(d.Subagents) != len(d.Definition.Subagents) {
		return errors.New("subagents: every reference must be embedded exactly once")
	}
	for i, s := range d.Subagents {
		ref := d.Definition.Subagents[i]
		if s.Name != ref.Name {
			return fmt.Errorf("subagents[%d]: does not match reference %s", i, ref.Name)
		}
		if ref.A2A != nil { // remote: the card URL is the identity
			if s.A2A == nil || s.A2A.CardURL != ref.A2A.CardURL || s.AgentID != "" || s.Digest != "" || s.Version != 0 {
				return fmt.Errorf("subagents[%d]: remote reference %s must embed its card URL and nothing else", i, ref.Name)
			}
			continue
		}
		if s.A2A != nil || s.AgentID == "" || s.Version < 1 || (ref.Version != 0 && s.Version != ref.Version) || !digestRE.MatchString(s.Digest) {
			return fmt.Errorf("subagents[%d]: does not match reference %s", i, ref.Name)
		}
		if s.Name == d.AgentName || s.AgentID == d.AgentID {
			return fmt.Errorf("subagents[%d]: an agent cannot delegate to itself", i)
		}
	}
	if d.Definition.SkillMerge.Tools == MergeCeiling {
		for i, s := range d.Skills {
			for _, t := range s.Definition.Tools {
				if !d.Definition.Tools.Allows(t) {
					return fmt.Errorf("skills[%d]: tool %s exceeds the agent's allow list (skillMerge.tools = ceiling)", i, t)
				}
			}
		}
	}
	if err := d.validateToolFree(); err != nil {
		return err
	}
	if eff := d.Effective(); len(eff.Tools.Allow) > 0 && !gatewayRE.MatchString(eff.Tools.Gateway) {
		return errors.New("tools.gateway is required when the agent or its skills use tools")
	}
	return nil
}

// KeepOrder are the paths of a release document whose key order is kept by the canonical form (D128): the output schema, whose field order a
// provider follows when it generates.
var KeepOrder = []string{"definition.output.schema"}

// Canonical is the canonical form of a release document.
func Canonical(d *Document) ([]byte, error) { return canonical.CanonicalKeep(d, KeepOrder...) }

// Envelope is what is stored and distributed: the document plus its digest.
type Envelope struct {
	Digest   string          `json:"digest"`
	Document json.RawMessage `json:"document"`
}

// Seal normalizes and validates a document and wraps it with its digest.
func Seal(d *Document) (*Envelope, error) {
	d.Definition.Normalize()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	raw, err := Canonical(d)
	if err != nil {
		return nil, err
	}
	digest, err := canonical.DigestKeep(json.RawMessage(raw), KeepOrder...)
	if err != nil {
		return nil, err
	}
	return &Envelope{Digest: digest, Document: raw}, nil
}

// Open verifies an envelope's digest and validates its document.
func Open(e *Envelope) (*Document, error) {
	digest, err := canonical.DigestKeep(e.Document, KeepOrder...)
	if err != nil {
		return nil, fmt.Errorf("release document is not JSON: %w", err)
	}
	if digest != e.Digest {
		return nil, errors.New("release digest does not match its document")
	}
	var d Document
	dec := json.NewDecoder(strings.NewReader(string(e.Document)))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("release document: %w", err)
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

// Evaluation is the release's fixed evaluation set (ADR-0001 D26): cases the HOST runs as ordinary
// runs of the candidate release, each judged against its expectation. Required releases cannot be
// approved before their latest evaluation passed in full.
type Evaluation struct {
	Required bool       `json:"required,omitempty"`
	Cases    []EvalCase `json:"cases"`
}

// EvalCase is one evaluation case: a user message and what the agent's answer must satisfy.
type EvalCase struct {
	Name   string      `json:"name"`
	Input  string      `json:"input"`
	Expect Expectation `json:"expect"`
}

// Expectation is judged on the run's final assistant message, the tools it called and its step count.
type Expectation struct {
	Contains    []string `json:"contains,omitempty"`    // every substring must appear (case-insensitive)
	NotContains []string `json:"notContains,omitempty"` // no substring may appear (case-insensitive)
	Matches     string   `json:"matches,omitempty"`     // RE2 the answer must match
	ToolCalled  string   `json:"toolCalled,omitempty"`  // a tool the run must have called
	NoToolCall  bool     `json:"noToolCall,omitempty"`  // the run must not have called any tool
	MaxSteps    int      `json:"maxSteps,omitempty"`    // the run must finish within this many steps
}

// MaxEvalCases bounds an evaluation set.
const MaxEvalCases = 32

var caseNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// Validate checks the evaluation set.
func (e *Evaluation) Validate() error {
	if len(e.Cases) > MaxEvalCases {
		return fmt.Errorf("at most %d cases", MaxEvalCases)
	}
	if e.Required && len(e.Cases) == 0 {
		return errors.New("a required evaluation needs at least one case")
	}
	names := map[string]bool{}
	for i, c := range e.Cases {
		if !caseNameRE.MatchString(c.Name) || names[c.Name] {
			return fmt.Errorf("cases[%d]: name is invalid or duplicated", i)
		}
		names[c.Name] = true
		if strings.TrimSpace(c.Input) == "" || len(c.Input) > 64<<10 {
			return fmt.Errorf("cases[%d]: input is required (at most 64 KiB)", i)
		}
		x := c.Expect
		if len(x.Contains) == 0 && len(x.NotContains) == 0 && x.Matches == "" && x.ToolCalled == "" && !x.NoToolCall && x.MaxSteps == 0 {
			return fmt.Errorf("cases[%d]: expect needs at least one rule", i)
		}
		for _, s := range append(append([]string{}, x.Contains...), x.NotContains...) {
			if s == "" || len(s) > 1024 {
				return fmt.Errorf("cases[%d]: contains/notContains entries must be 1-1024 characters", i)
			}
		}
		if x.Matches != "" {
			if len(x.Matches) > 512 {
				return fmt.Errorf("cases[%d]: matches is too long", i)
			}
			if _, err := regexp.Compile(x.Matches); err != nil {
				return fmt.Errorf("cases[%d]: matches: %v", i, err)
			}
		}
		if x.ToolCalled != "" && !toolNameRE.MatchString(x.ToolCalled) {
			return fmt.Errorf("cases[%d]: toolCalled is not a tool name", i)
		}
		if x.ToolCalled != "" && x.NoToolCall {
			return fmt.Errorf("cases[%d]: toolCalled and noToolCall contradict", i)
		}
		if x.MaxSteps < 0 || x.MaxSteps > 200 {
			return fmt.Errorf("cases[%d]: maxSteps out of range", i)
		}
	}
	return nil
}

// Outcome is what an evaluation case is judged on.
type Outcome struct {
	Status      string   // the run's terminal status
	FailureCode string   // when it failed
	Answer      string   // the run's last assistant message
	Tools       []string // the tools the run called (HOST-executed, delegated or frontend)
	Steps       int
}

// Judge decides whether an outcome satisfies the expectation and says why not.
func (x Expectation) Judge(o Outcome) (bool, string) {
	if o.Status != "COMPLETED" {
		return false, fmt.Sprintf("the run ended %s %s", o.Status, o.FailureCode)
	}
	lower := strings.ToLower(o.Answer)
	for _, s := range x.Contains {
		if !strings.Contains(lower, strings.ToLower(s)) {
			return false, fmt.Sprintf("answer does not contain %q", s)
		}
	}
	for _, s := range x.NotContains {
		if strings.Contains(lower, strings.ToLower(s)) {
			return false, fmt.Sprintf("answer contains %q", s)
		}
	}
	if x.Matches != "" {
		if re, err := regexp.Compile(x.Matches); err != nil || !re.MatchString(o.Answer) {
			return false, fmt.Sprintf("answer does not match %q", x.Matches)
		}
	}
	if x.ToolCalled != "" {
		called := false
		for _, t := range o.Tools {
			if t == x.ToolCalled {
				called = true
			}
		}
		if !called {
			return false, fmt.Sprintf("tool %s was not called (called: %s)", x.ToolCalled, strings.Join(o.Tools, ", "))
		}
	}
	if x.NoToolCall && len(o.Tools) > 0 {
		return false, "tools were called: " + strings.Join(o.Tools, ", ")
	}
	if x.MaxSteps > 0 && o.Steps > x.MaxSteps {
		return false, fmt.Sprintf("%d steps, at most %d allowed", o.Steps, x.MaxSteps)
	}
	return true, ""
}

// Ref is the candidate's provider and model.
func (c Candidate) Ref() ModelRef { return ModelRef{Provider: c.Provider, Model: c.Model} }
