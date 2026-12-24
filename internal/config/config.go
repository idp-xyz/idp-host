// Package config reads the HOST's providers and gateways file (ADR-0001 D8, D9): the model
// endpoints the harness may call and the MCP gateways agents may use, with their credentials
// referenced as files so secrets never sit in the document itself.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	pathpkg "path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"idp-host/internal/agent"
	"idp-host/internal/ctxwin"
	"idp-host/internal/model"
	"idp-host/internal/structout"
)

// File is the document.
type File struct {
	Providers   []Provider   `yaml:"providers"`
	Gateways    []Gateway    `yaml:"gateways"`
	Classifiers []Classifier `yaml:"classifiers"` // external output classifiers (ADR-0001 D28)
	A2APeers    []A2APeer    `yaml:"a2aPeers"`    // remote A2A agents this HOST may delegate to (ADR-0001 D30)
	CMI         *CMI         `yaml:"cmi"`         // the context infrastructure runs may draw context from (ADR-0001 D32)
	Files       *Files       `yaml:"files"`       // which of a member's files may reach an external model (ADR-0001 D43)
	Structured  *Structured  `yaml:"structured"`  // the HOST's own limits for structured answers (ADR-0001 D136)
	Images      *Images      `yaml:"images"`      // what an image may be before it is shown to a model, and how many a run may have (D203)
	Runs        Runs         `yaml:"runs"`        // how many of a tenant's concurrent runs one owner may have (D320)
	// ToolTimeoutSeconds is how long one call of a gateway tool may take (default 60). A gateway with `deliveries` needs at least 55: one staging call
	// is up to 50 seconds (queue 5, render 20, check 20, reads and writes 5) and must end before the HOST gives up on it (D268).
	ToolTimeoutSeconds int `yaml:"toolTimeoutSeconds"`
}

// Runs is the deployment's limit on what one owner may take of a tenant's concurrent runs (D320). OwnerShare is a percentage of the tenant's own limit,
// 0 to 100; 0, the default, is no limit per owner. The owner is the subject of the token: where one identity stands for many people (a Workspace in static
// mode, another HOST that delegates here with one credential) they share one share, so it is left off there.
type Runs struct {
	OwnerShare int `yaml:"ownerShare"`
}

// OwnerRunShare is the owner's share: what the environment says (IDP_HOST_OWNER_RUN_SHARE; "" is not set), else the file.
func (f *File) OwnerRunShare(env string) (int, error) {
	share := f.Runs.OwnerShare
	if env != "" {
		v, err := strconv.Atoi(env)
		if err != nil {
			return 0, fmt.Errorf("IDP_HOST_OWNER_RUN_SHARE: want a whole number of percent from 0 to 100, got %q", env)
		}
		share = v
	}
	if share < 0 || share > 100 {
		return 0, fmt.Errorf("the share of an owner in the tenant's concurrent runs (runs.ownerShare, IDP_HOST_OWNER_RUN_SHARE) must be within [0, 100] percent, not %d", share)
	}
	return share, nil
}

// Delivery is the delivery service of a gateway (D268): the tools that stage a file, and the two that the HOST alone calls to commit or discard it.
type Delivery struct {
	Stage   []string `yaml:"stage"`   // the staging tools, by their exposed names (sandbox__sandbox_export_file)
	Commit  string   `yaml:"commit"`  // the one tool that gets the write ticket
	Discard string   `yaml:"discard"` // the tool that drops a stage the HOST refused
}

// ToolTimeout is the configured limit of one gateway tool call (zero: the harness's default).
func (f *File) ToolTimeout() time.Duration { return time.Duration(f.ToolTimeoutSeconds) * time.Second }

// Images are the limits of the images a member attaches (D203, D204). The defaults need no configuration.
type Images struct {
	MaxBytes       int64 `yaml:"maxBytes"`       // one image as stored by the Workspace; default 5 MiB, 1 KiB to 64 MiB. Keep it equal to IDP_WORKSPACE_FILE_VIEW_MB
	MaxPixels      int64 `yaml:"maxPixels"`      // width x height read from the header; default 25,000,000
	MaxSide        int   `yaml:"maxSide"`        // the longest side; default 8192
	MaxDecodeBytes int64 `yaml:"maxDecodeBytes"` // the estimated memory of the whole decode, scale and encode pipeline; default 192 MiB
	MaxOutputBytes int64 `yaml:"maxOutputBytes"` // one image as it is sent; default 2 MiB
	MaxPerRun      int   `yaml:"maxPerRun"`      // default 4, 1 to 10
	MaxRunBytes    int64 `yaml:"maxRunBytes"`    // the images of a run, as fetched and as sent; default 20 MiB
}

// ImageLimits are the configured limits with their defaults.
func (f *File) ImageLimits() Images {
	var im Images
	if f.Images != nil {
		im = *f.Images
	}
	def := func(v *int64, d int64) {
		if *v == 0 {
			*v = d
		}
	}
	def(&im.MaxBytes, 5<<20)
	def(&im.MaxPixels, 25_000_000)
	def(&im.MaxDecodeBytes, 192<<20)
	def(&im.MaxOutputBytes, 2<<20)
	def(&im.MaxRunBytes, 20<<20)
	if im.MaxSide == 0 {
		im.MaxSide = 8192
	}
	if im.MaxPerRun == 0 {
		im.MaxPerRun = 4
	}
	return im
}

func (im Images) validate() error {
	in := func(v, lo, hi int64) bool { return v == 0 || (v >= lo && v <= hi) }
	switch {
	case !in(im.MaxBytes, 1<<10, 64<<20):
		return errors.New("images.maxBytes must be within [1024, 67108864]")
	case !in(im.MaxPixels, 1<<10, 1<<30):
		return errors.New("images.maxPixels must be within [1024, 1073741824]")
	case !in(int64(im.MaxSide), 16, 65535):
		return errors.New("images.maxSide must be within [16, 65535]")
	case !in(im.MaxDecodeBytes, 16<<20, 2<<30):
		return errors.New("images.maxDecodeBytes must be within [16777216, 2147483648]")
	case !in(im.MaxOutputBytes, 16<<10, 32<<20):
		return errors.New("images.maxOutputBytes must be within [16384, 33554432]")
	case !in(int64(im.MaxPerRun), 1, 10):
		return errors.New("images.maxPerRun must be within [1, 10]")
	case !in(im.MaxRunBytes, 1<<20, 256<<20):
		return errors.New("images.maxRunBytes must be within [1048576, 268435456]")
	}
	l := (&File{Images: &im}).ImageLimits()
	if l.MaxBytes > l.MaxRunBytes || l.MaxOutputBytes > l.MaxRunBytes {
		return errors.New("images.maxBytes and images.maxOutputBytes must not exceed images.maxRunBytes")
	}
	return nil
}

// Structured is the HOST's own validator's setting: ValidationBudget is the most (schema node, instance node) visits one validation may make
// (default 5,000,000; 1,000 to 50,000,000). A validation that passes it is an answer that does not hold (output.invalid, stage budget), or, for a
// gateway's outputSchema, a schema that is treated as absent.
type Structured struct {
	ValidationBudget int `yaml:"validationBudget"`
}

// ValidationBudget is the configured budget, or the default.
func (f *File) ValidationBudget() int {
	if f.Structured == nil || f.Structured.ValidationBudget == 0 {
		return structout.Budget
	}
	return f.Structured.ValidationBudget
}

// Files is the ceiling on the sensitivity of the files a run may be given when its release can use an external model
// (D43; the CMI's externalModelCeiling, idp-cmi D29, for attachments). Tenants overrides it per tenant id.
type Files struct {
	ExternalModelCeiling string            `yaml:"externalModelCeiling"` // public | internal | confidential | restricted; default internal
	Tenants              map[string]string `yaml:"tenants"`
	// ViewURL is the base of the Workspace's internal file endpoints the HOST fetches an image from with its view ticket (D202): the image is
	// read from {viewUrl}/view. Absent: nothing is fetched and images are never shown (image.refused unavailable). https unless ViewInsecure;
	// no redirect is followed and no proxy is used.
	ViewURL      string `yaml:"viewUrl"`
	ViewCAFile   string `yaml:"viewCaFile"`
	ViewInsecure bool   `yaml:"viewInsecure"` // plain http to the Workspace; development and a private network that is trusted only
}

// Ceiling is the level that applies to a tenant.
func (f *Files) Ceiling(tenant string) string {
	if f == nil {
		return "internal"
	}
	if c, ok := f.Tenants[tenant]; ok {
		return c
	}
	return f.ExternalModelCeiling
}

func validSensitivity(s string) bool {
	switch s {
	case "public", "internal", "confidential", "restricted":
		return true
	}
	return false
}

// CMI is the idp-cmi endpoint and how the HOST authenticates to it on the caller's behalf: the same
// two modes as a gateway (delegation = RFC 8693 token exchange for the CMI audience; static = one
// cmi-reader credential for development).
type CMI struct {
	Endpoint string      `yaml:"endpoint"`
	CAFile   string      `yaml:"caFile"`
	Auth     GatewayAuth `yaml:"auth"`
	// Remember makes the HOST append an episodic memory to the CMI when a run of an agent that uses
	// CMI context completes (ADR-0001 D33). Optional; off unless enabled.
	Remember *Remember `yaml:"remember"`
	// Service is the HOST's own credential for the CMI's HOST route (redaction after a conversation deletion or a subject erasure, H6; the CMI
	// role cmi-host). Auth is the default, Tenants (by tenant id) the credential of a tenant that has its own, because the CMI takes the
	// tenant from the token. Both static or client_credentials, never delegation. Absent: the credential of cmi.remember.auth (the HOST's
	// service account, when it is static or client_credentials) is the default.
	Service *CMIService `yaml:"service"`
}

// CMIService is the HOST's own credentials for the CMI's HOST route, by tenant.
type CMIService struct {
	Auth    GatewayAuth            `yaml:"auth"`
	Tenants map[string]GatewayAuth `yaml:"tenants"`
}

// Remember configures the memory the HOST writes after a completed run (D33). Auth is the WRITER
// identity (the CMI role cmi-writer), distinct from the reader identity in cmi.auth; with static
// auth the key file is read again on every write so a refreshed token is picked up.
type Remember struct {
	Enabled     bool        `yaml:"enabled"`
	Source      string      `yaml:"source"`      // the registered CMI source; default idp-host
	TTLDays     int         `yaml:"ttlDays"`     // validUntil = completion + ttl; default 30, 1..3650
	Sensitivity string      `yaml:"sensitivity"` // public | internal | confidential | restricted; default internal
	MaxChars    int         `yaml:"maxChars"`    // runes kept of the user message and of the answer, each; default 1500, 1..8000
	Auth        GatewayAuth `yaml:"auth"`
	// Mode is what a finished run writes (ADR D34): turns (default) = one episodic record per run; facts = the facts the
	// user stated, extracted by a model and written through POST /v1/memory/facts (the assistant's answer is not stored);
	// both = the two.
	Mode  string         `yaml:"mode"`
	Facts *RememberFacts `yaml:"facts"` // required for facts and both
}

// RememberFacts names the model that extracts facts from the user's message: a provider of this configuration.
type RememberFacts struct {
	Provider string        `yaml:"provider"`
	Model    string        `yaml:"model"`
	MaxFacts int           `yaml:"maxFacts"` // per message; default 5, 1..20
	Timeout  time.Duration `yaml:"timeout"`  // default 20s
}

// A2APeer is the credential for remote agent cards under a URL prefix.
type A2APeer struct {
	Name       string `yaml:"name"`
	URLPrefix  string `yaml:"urlPrefix"` // every card URL starting with it uses this credential
	APIKey     string `yaml:"apiKey"`
	APIKeyFile string `yaml:"apiKeyFile"`
	CAFile     string `yaml:"caFile"`
}

// Classifier is an external content classifier a release's guards.output.classifier may name:
// POST {"text": ...} answered with {"allow": bool, "categories": [...]}.
type Classifier struct {
	Name           string `yaml:"name"`
	Endpoint       string `yaml:"endpoint"`
	APIKey         string `yaml:"apiKey"`     // development only
	APIKeyFile     string `yaml:"apiKeyFile"` // production
	CAFile         string `yaml:"caFile"`
	TimeoutSeconds int    `yaml:"timeoutSeconds"`
	Insecure       bool   `yaml:"insecure"` // plain http to a non-loopback host; development mode only
}

// Provider is one model endpoint.
type Provider struct {
	Name           string `yaml:"name"`
	Kind           string `yaml:"kind"` // openai | openai-responses (D331) | anthropic | gemini | harness-worker (ADR-0001 D31)
	BaseURL        string `yaml:"baseUrl"`
	APIKey         string `yaml:"apiKey"`     // development only
	APIKeyFile     string `yaml:"apiKeyFile"` // production
	UsageInStream  *bool  `yaml:"usageInStream"`
	MaxTokensField string `yaml:"maxTokensField"`
	// ReasoningEffort declares that this provider's models take reasoning_effort (kind openai): every effort is sent as its own name, off as
	// "none" (D142). Besides a release's effort that is the off of the question rewrite (D66) and of the fact extraction (D345); a provider
	// that says neither this nor an effort.off for the model is sent nothing for them.
	ReasoningEffort bool   `yaml:"reasoningEffort"`
	CAFile          string `yaml:"caFile"`
	// Insecure allows plain http to a non-loopback host; honored only in development mode.
	Insecure bool `yaml:"insecure"`
	// External says whether what is sent to this provider leaves the enterprise (D43). Absent means it does: a provider
	// is the enterprise's own only when the operator says so (external: false).
	External *bool `yaml:"external"`
	// TracePropagation says whether requests to this provider carry the W3C traceparent of the run's trace (D57). Absent:
	// it does when the provider is declared external: false and does not otherwise. The header names no content, but it
	// identifies our request to whoever receives it, and a provider outside the enterprise is a third party.
	TracePropagation *bool `yaml:"tracePropagation"`
	// Retry says how the host retries a request this provider answered with a retryable error before any text was
	// streamed (D45); every field is optional and the defaults need no configuration.
	Retry Retry `yaml:"retry"`
	// IdleTimeoutSeconds is how long a response may stay silent between two chunks before the call fails as a retryable
	// transport error (D46); 0 means 60. It does not bound a call that is still sending.
	IdleTimeoutSeconds float64 `yaml:"idleTimeoutSeconds"`
	// ReasoningRoundTrip declares that this provider wants the reasoning of its earlier answers given back (kind openai: DeepSeek's reasoning_content,
	// D174). The HOST then keeps that reasoning (sealed, per tenant) and sends it to this endpoint only, on the requests that carry tools. Every model of
	// the provider must have an explicit effort off entry, and its low, medium and high entries must say thinking enabled: the HOST turns thinking off
	// for a request that cannot give the reasoning back, and nothing else does.
	ReasoningRoundTrip bool `yaml:"reasoningRoundTrip"`
	// MaxStreamBytes bounds the bytes of one streamed answer read from this provider (kinds openai and openai-responses); 0 is the default of 8 MiB (D198). A long think at the
	// output limit of 65 536 tokens is some 20 MB of lines at 300 bytes a token, so a provider that thinks at length needs it raised.
	MaxStreamBytes int `yaml:"maxStreamBytes"`
	// ThinksByDefault says that a request without an effort makes the provider's models think (DeepSeek): an effort left empty then means on (D174).
	// A provider that gives its reasoning back must state it, true or false (an unset value is refused at startup, D190): the HOST sends the reasoning
	// back and turns thinking off by it. true also needs an explicit effort off for every model.
	ThinksByDefault *bool `yaml:"thinksByDefault"`
	// StateScope, when set, is the identity of this provider's endpoint for provider state in place of its address (D191): providers that say the same
	// scope share the reasoning they keep, on purpose, and only they. Without it the identity is the kind and the scheme, host, port and path of baseUrl.
	StateScope string `yaml:"stateScope"`
	// Models says what the host knows about the models this provider serves (D52): their context window and, if the
	// defaults derived from it do not suit, the thresholds. A model not listed keeps the behaviour of D40.
	Models []Model `yaml:"models"`
	// StructuredOutput says how this provider is asked for an answer that must be a JSON value of a schema (D129). Absent: it is not
	// constrained, the schema is described in the prompt and the HOST validates. Only kinds openai and openai-responses have the constrained modes so far.
	StructuredOutput StructuredOutput `yaml:"structuredOutput"`
}

// StructuredOutput is how a provider (or one model of it) is asked for a structured answer.
type StructuredOutput struct {
	Mode       string   `yaml:"mode"`       // none (default) | json_object | json_schema
	Strict     bool     `yaml:"strict"`     // json_schema: "strict": true
	Drop       []string `yaml:"drop"`       // keywords of the schema the provider cannot take (removed from the provider's view)
	InlineRefs bool     `yaml:"inlineRefs"` // the provider cannot follow a $ref: the view inlines the definitions
	// Limits are what the provider declares it can take of a schema; a release whose view passes one is refused when it is compiled.
	Limits struct {
		MaxDepth      int `yaml:"maxDepth"`
		MaxProperties int `yaml:"maxProperties"`
		MaxEnumValues int `yaml:"maxEnumValues"`
		MaxBytes      int `yaml:"maxBytes"`
	} `yaml:"limits"`
}

func (o StructuredOutput) policy() model.StructuredPolicy {
	return model.StructuredPolicy{Mode: o.Mode, Strict: o.Strict, Drop: o.Drop, InlineRefs: o.InlineRefs,
		Limits: structout.ViewLimits{MaxDepth: o.Limits.MaxDepth, MaxProperties: o.Limits.MaxProperties, MaxEnumValues: o.Limits.MaxEnumValues, MaxBytes: o.Limits.MaxBytes}}
}

func (o StructuredOutput) validate(kind string) error {
	switch o.Mode {
	case "", model.StructuredNone:
	case model.StructuredJSONObject, model.StructuredJSONSchema:
		if !model.SpeaksOpenAI(kind) {
			return errors.New("structuredOutput.mode json_object and json_schema are for kind openai and kind openai-responses only: the other kinds are asked in the prompt")
		}
	default:
		return errors.New("structuredOutput.mode must be none, json_object or json_schema")
	}
	if o.Strict && o.Mode != model.StructuredJSONSchema {
		return errors.New("structuredOutput.strict is for mode json_schema")
	}
	if l := o.Limits; l.MaxDepth < 0 || l.MaxProperties < 0 || l.MaxEnumValues < 0 || l.MaxBytes < 0 {
		return errors.New("structuredOutput.limits must not be negative")
	}
	for _, k := range o.Drop {
		if k == "" || k == "type" || k == "properties" || k == "required" || k == "additionalProperties" {
			return fmt.Errorf("structuredOutput.drop may not name %q", k)
		}
	}
	return nil
}

// ProviderSettings is what each provider's configuration says about the thinking effort and the structured answers of its models, by provider name.
func (f *File) ProviderSettings() map[string]model.ProviderSettings {
	out := map[string]model.ProviderSettings{}
	for _, p := range f.Providers {
		ps := model.ProviderSettings{Structured: p.StructuredOutput.policy(), RoundTrip: p.ReasoningRoundTrip, ThinksByDefault: p.thinks(), Endpoint: model.EndpointIDFor(p.Kind, p.BaseURL, p.StateScope)}
		for _, m := range p.Models {
			if len(m.Effort) == 0 && m.StructuredOutput == nil {
				continue
			}
			ms := model.ModelSettings{Match: m.pattern(), Effort: m.Effort, EffortFallback: m.EffortFallback, DropParams: m.DropParams}
			if m.StructuredOutput != nil {
				pol := m.StructuredOutput.policy()
				ms.Structured = &pol
			}
			ps.Models = append(ps.Models, ms)
		}
		if p.Kind == model.KindOpenAIResponses {
			ps = model.ResponsesSettings(ps) // D333: the capability of the kind, and an entry for each effort
		}
		out[p.Name] = ps
	}
	return out
}

// Model is what the operator says about one model of a provider (D52). Without contextWindow the host does not know the
// window: nothing of D52 applies to the model (D40's numbers stay, arguments are not shortened, there is no hint and no
// refusal before the call); the other fields then only override D40's numbers.
type Model struct {
	Name string `yaml:"name"`
	// Match is a pattern (path.Match syntax) over the model names this entry's effort and structuredOutput settings are for; the first entry
	// that matches a model is its own. Default: Name. An entry may have Match and no Name: then it has no window and no limits of its own.
	Match string `yaml:"match"`
	// Effort is the request fragment of each thinking effort (off, low, medium, high), deep-merged into the request body (D127): what it
	// contains is the model server's own parameter. EffortFallback says what an unlisted level gets: nearest (default) or none.
	// DropParams are the top-level parameters not sent when a fragment is.
	Effort           map[string]map[string]any `yaml:"effort"`
	EffortFallback   string                    `yaml:"effortFallback"`
	DropParams       []string                  `yaml:"dropParams"`
	StructuredOutput *StructuredOutput         `yaml:"structuredOutput"` // overrides the provider's
	// Vision says the model can see images (D203): the HOST gives it the member's images, in the user message of the run. Kinds openai and openai-responses only. The
	// numbers that follow say what an image costs it (D205): ImagePixelsPerToken (default 784), ImageMaxTokens (16,384), ImageMinTokens (256), and
	// ImageMaxPixels the most pixels of an image sent to it (2,000,000). They are valid with vision: true only.
	Vision              bool `yaml:"vision"`
	ImagePixelsPerToken int  `yaml:"imagePixelsPerToken"`
	ImageMaxTokens      int  `yaml:"imageMaxTokens"`
	ImageMinTokens      int  `yaml:"imageMinTokens"`
	ImageMaxPixels      int  `yaml:"imageMaxPixels"`
	// (the settings of D52 and D60 follow)
	ContextWindow int `yaml:"contextWindow"` // tokens, the most one request and its answer may hold
	// MaxOutputTokens is the most the model may write in one answer (D60): sent as the output limit of every request to it,
	// lowered to what is left of the window when the window is known. Zero means model.DefaultMaxOutputTokens (32,768), applied only where contextWindow is known.
	// A release's own value can be lower, never higher.
	MaxOutputTokens int `yaml:"maxOutputTokens"`
	// RunawayRetry is the sampling of the retry after an answer that did not end (D60). All optional.
	RunawayRetry struct {
		KeepSampling    bool    `yaml:"keepSampling"`    // true: the retry repeats the request unchanged
		Temperature     float64 `yaml:"temperature"`     // (0, 2]; default 0.7, used when the release sets none; the release's own is kept when above 0
		PresencePenalty float64 `yaml:"presencePenalty"` // [0, 2]; default 0.5; sent by kind openai only
	} `yaml:"runawayRetry"`
	Context struct {
		WaterMarkShare  float64 `yaml:"waterMarkShare"`  // (0.2, 0.9]; default 0.6: a batch of shortening is called when the estimate passes it (D58), older content is cut and, if that is not enough, cut further
		HintShare       float64 `yaml:"hintShare"`       // (0.3, 0.95]; default 0.8: above it, the model is told the context is filling; above the water mark
		ToolResultBytes int     `yaml:"toolResultBytes"` // 1 KiB to 1 MiB; default an eighth of the window in bytes, 4 KiB to 64 KiB (16 KiB at 131,072)
		KeepToolResults int     `yaml:"keepToolResults"` // 1 to 50; default 6
		OldResultBytes  int     `yaml:"oldResultBytes"`  // 200 bytes to 1 MiB; default 1,200 at 131,072 tokens, scaled with the window within 512 to 4,096
		ArgumentBytes   int     `yaml:"argumentBytes"`   // 200 bytes to 1 MiB; default OldResultBytes
		KeepBudgetNotes bool    `yaml:"keepBudgetNotes"` // D59: the budget notes of earlier steps stay in what the model reads until a batch of shortening drops them
	} `yaml:"context"`
}

// Settings are the model's settings as the harness uses them.
func (m Model) Settings() ctxwin.Settings {
	c := m.Context
	return ctxwin.Settings{Window: m.ContextWindow, MarkShare: c.WaterMarkShare, HintShare: c.HintShare, ToolResultBytes: c.ToolResultBytes,
		KeepResults: c.KeepToolResults, OldBytes: c.OldResultBytes, ArgumentBytes: c.ArgumentBytes, KeepNotes: c.KeepBudgetNotes}
}

func (m Model) pattern() string {
	if m.Match != "" {
		return m.Match
	}
	return m.Name
}

func (m Model) validate(kind string) error {
	if m.Name == "" && m.Match != "" {
		m.Name = "(match)" // an entry that only says how to ask the models it matches
	}
	if m.Match != "" {
		if _, err := pathpkg.Match(m.Match, ""); err != nil {
			return errors.New("match is not a pattern")
		}
	}
	for level, frag := range m.Effort {
		if level != model.EffortOff && level != model.EffortLow && level != model.EffortMedium && level != model.EffortHigh {
			return fmt.Errorf("effort level %q must be off, low, medium or high", level)
		}
		check := model.CheckFragment
		if kind == model.KindOpenAIResponses {
			check = model.CheckResponsesFragment // D334: a list of what is allowed, not of what is reserved
		}
		if err := check(frag); err != nil {
			return fmt.Errorf("effort.%s: %w", level, err)
		}
	}
	if kind == model.KindOpenAIResponses {
		if err := m.validateResponses(); err != nil {
			return err
		}
	}
	if m.EffortFallback != "" && m.EffortFallback != "nearest" && m.EffortFallback != "none" {
		return errors.New("effortFallback must be nearest or none")
	}
	for _, k := range m.DropParams {
		if k == "" || model.ReservedKey(k) || strings.EqualFold(k, "generationConfig") {
			return fmt.Errorf("dropParams may not name %q", k)
		}
	}
	if (len(m.DropParams) > 0 || m.EffortFallback != "") && len(m.Effort) == 0 {
		return errors.New("dropParams and effortFallback need effort")
	}
	if m.StructuredOutput != nil {
		if err := m.StructuredOutput.validate(kind); err != nil {
			return err
		}
	}
	if err := m.validateImages(kind); err != nil {
		return err
	}
	c := m.Context
	inRange := func(v, lo, hi int) bool { return v == 0 || (v >= lo && v <= hi) }
	shareOK := func(v, lo, hi float64) bool { return v == 0 || (v > lo && v <= hi) }
	switch {
	case m.Name == "":
		return errors.New("a model needs a name (or a match)")
	case m.ContextWindow < 0 || (m.ContextWindow > 0 && (m.ContextWindow < 4096 || m.ContextWindow > 16<<20)):
		return errors.New("contextWindow must be within [4096, 16777216] tokens")
	case m.MaxOutputTokens != 0 && (m.MaxOutputTokens < 16 || m.MaxOutputTokens > 1<<20):
		return errors.New("maxOutputTokens must be within [16, 1048576] tokens (0 = default 32768)")
	case m.ContextWindow > 0 && m.MaxOutputTokens >= m.ContextWindow:
		return errors.New("maxOutputTokens must be below contextWindow")
	case m.RunawayRetry.Temperature < 0 || m.RunawayRetry.Temperature > 2:
		return errors.New("runawayRetry.temperature must be within (0, 2] (0 = default 0.7)")
	case m.RunawayRetry.PresencePenalty < 0 || m.RunawayRetry.PresencePenalty > 2:
		return errors.New("runawayRetry.presencePenalty must be within [0, 2] (0 = default 0.5)")
	case !shareOK(c.WaterMarkShare, 0.2, 0.9):
		return errors.New("context.waterMarkShare must be within (0.2, 0.9]")
	case !shareOK(c.HintShare, 0.3, 0.95):
		return errors.New("context.hintShare must be within (0.3, 0.95]")
	case c.WaterMarkShare > 0 && c.HintShare > 0 && c.WaterMarkShare >= c.HintShare:
		return errors.New("context.waterMarkShare must be below context.hintShare")
	case c.WaterMarkShare > 0 && c.HintShare == 0 && c.WaterMarkShare >= ctxwin.DefaultHintShare:
		return errors.New("context.waterMarkShare must be below the default hintShare of 0.8; set hintShare too")
	case c.HintShare > 0 && c.WaterMarkShare == 0 && c.HintShare <= ctxwin.DefaultMarkShare:
		return errors.New("context.hintShare must be above the default waterMarkShare of 0.6; set waterMarkShare too")
	case !inRange(c.ToolResultBytes, 1<<10, 1<<20):
		return errors.New("context.toolResultBytes must be within [1024, 1048576]")
	case !inRange(c.KeepToolResults, 1, 50):
		return errors.New("context.keepToolResults must be within [1, 50]")
	case !inRange(c.OldResultBytes, 200, 1<<20):
		return errors.New("context.oldResultBytes must be within [200, 1048576]")
	case !inRange(c.ArgumentBytes, 200, 1<<20):
		return errors.New("context.argumentBytes must be within [200, 1048576]")
	}
	return nil
}

// validateResponses is what a model of kind openai-responses may not say (D333, D334): what the adapter would not do is refused, not passed over.
func (m Model) validateResponses() error {
	for _, k := range m.DropParams {
		if err := model.CheckResponsesDropParam(k); err != nil {
			return err
		}
	}
	switch {
	case m.EffortFallback != "":
		return errors.New("effortFallback is not for kind openai-responses: each of the four efforts has an entry, and what the configuration says goes over it")
	case m.RunawayRetry.PresencePenalty != 0:
		return errors.New("runawayRetry.presencePenalty is not for kind openai-responses: it is never sent")
	}
	return nil
}

func (m Model) validateImages(kind string) error {
	set := m.ImagePixelsPerToken != 0 || m.ImageMaxTokens != 0 || m.ImageMinTokens != 0 || m.ImageMaxPixels != 0
	if !m.Vision {
		if set {
			return errors.New("imagePixelsPerToken, imageMaxTokens, imageMinTokens and imageMaxPixels need vision: true")
		}
		return nil
	}
	if !model.SpeaksOpenAI(kind) {
		return errors.New("vision: true is for kind openai and kind openai-responses only: no other adapter sends images (the model would be asked without them)")
	}
	if m.Name == "" || m.Match != "" {
		return errors.New("vision: true belongs to a model that is named (name), not to a match pattern")
	}
	in := func(v, lo, hi int) bool { return v == 0 || (v >= lo && v <= hi) }
	switch {
	case !in(m.ImagePixelsPerToken, 16, 65536):
		return errors.New("imagePixelsPerToken must be within [16, 65536]")
	case !in(m.ImageMaxTokens, 32, 1<<20):
		return errors.New("imageMaxTokens must be within [32, 1048576]")
	case !in(m.ImageMinTokens, 1, 1<<20):
		return errors.New("imageMinTokens must be within [1, 1048576]")
	case !in(m.ImageMaxPixels, 10_000, 100_000_000):
		return errors.New("imageMaxPixels must be within [10000, 100000000]")
	case m.ImageMinTokens != 0 && m.ImageMaxTokens != 0 && m.ImageMinTokens > m.ImageMaxTokens:
		return errors.New("imageMinTokens must not exceed imageMaxTokens")
	}
	p := m.imagePolicy()
	if p.MinTokens > p.MaxTokens {
		return errors.New("imageMinTokens must not exceed imageMaxTokens")
	}
	return nil
}

func (m Model) imagePolicy() model.ImagePolicy {
	return model.ImagePolicy{Vision: m.Vision, PixelsPerToken: m.ImagePixelsPerToken, MaxTokens: m.ImageMaxTokens, MinTokens: m.ImageMinTokens, MaxPixels: m.ImageMaxPixels}.WithDefaults()
}

// ModelImages is what the configuration says about the images of every named model that can see, by "provider/model" (D203). A model that is
// not in it cannot see.
func (f *File) ModelImages() map[string]model.ImagePolicy {
	out := map[string]model.ImagePolicy{}
	for _, p := range f.Providers {
		for _, m := range p.Models {
			if m.Vision && m.Name != "" {
				out[p.Name+"/"+m.Name] = m.imagePolicy()
			}
		}
	}
	return out
}

// ModelContext is the context settings of every model that has an entry, by "provider/model" (D52).
func (f *File) ModelContext() map[string]ctxwin.Settings {
	out := map[string]ctxwin.Settings{}
	for _, p := range f.Providers {
		for _, m := range p.Models {
			if m.Name == "" {
				continue
			}
			out[p.Name+"/"+m.Name] = m.Settings()
		}
	}
	return out
}

// ModelOutput is the output settings of every model that has an entry, by "provider/model" (D60).
func (f *File) ModelOutput() map[string]model.OutputPolicy {
	out := map[string]model.OutputPolicy{}
	for _, p := range f.Providers {
		for _, m := range p.Models {
			if m.Name == "" {
				continue
			}
			r := m.RunawayRetry
			out[p.Name+"/"+m.Name] = model.OutputPolicy{MaxOutputTokens: m.MaxOutputTokens,
				Retry: model.RunawayRetry{Keep: r.KeepSampling, Temperature: r.Temperature, PresencePenalty: r.PresencePenalty}}
		}
	}
	return out
}

// Retry is the retry policy toward one provider (D45). Zero values take the defaults in internal/model.
type Retry struct {
	Attempts             int     `yaml:"attempts"`             // requests in all per candidate, 1..10 (default 3; 1 = never retry)
	BackoffSeconds       float64 `yaml:"backoffSeconds"`       // the wait before the first retry, doubling after that (default 1)
	MaxBackoffSeconds    float64 `yaml:"maxBackoffSeconds"`    // cap of a computed wait (default 20)
	MaxRetryAfterSeconds float64 `yaml:"maxRetryAfterSeconds"` // a Retry-After above this is not waited for (default 60, at most 600)
}

// validate checks the provider's retry and idle settings (D45, D46).
func (p Provider) validate() error {
	r := p.Retry
	switch {
	case r.Attempts < 0 || r.Attempts > 10:
		return errors.New("retry.attempts must be within [1, 10] (0 = default 3)")
	case r.BackoffSeconds < 0 || r.BackoffSeconds > 60:
		return errors.New("retry.backoffSeconds must be within (0, 60] (0 = default 1)")
	case r.MaxBackoffSeconds < 0 || r.MaxBackoffSeconds > 300:
		return errors.New("retry.maxBackoffSeconds must be within (0, 300] (0 = default 20)")
	case r.MaxRetryAfterSeconds < 0 || r.MaxRetryAfterSeconds > 600:
		return errors.New("retry.maxRetryAfterSeconds must be within (0, 600] (0 = default 60)")
	case r.BackoffSeconds > 0 && r.MaxBackoffSeconds > 0 && r.MaxBackoffSeconds < r.BackoffSeconds:
		return errors.New("retry.maxBackoffSeconds must not be below retry.backoffSeconds")
	case p.IdleTimeoutSeconds < 0 || p.IdleTimeoutSeconds > 3600:
		return errors.New("idleTimeoutSeconds must be within (0, 3600] (0 = default 60)")
	}
	if p.Kind == model.KindOpenAIResponses && (p.UsageInStream != nil || p.MaxTokensField != "" || p.ReasoningEffort) {
		return errors.New("usageInStream, maxTokensField and reasoningEffort are settings of Chat Completions (kind openai): kind openai-responses always gets the usage, sends max_output_tokens, and has an entry for each effort")
	}
	names := map[string]bool{}
	if err := p.StructuredOutput.validate(p.Kind); err != nil {
		return err
	}
	if err := p.validateReasoning(); err != nil {
		return err
	}
	if p.MaxStreamBytes != 0 && (p.MaxStreamBytes < 64<<10 || p.MaxStreamBytes > 1<<30) {
		return errors.New("maxStreamBytes must be within [65536, 1073741824] bytes (0 = 8 MiB)")
	}
	for _, m := range p.Models {
		if err := m.validate(p.Kind); err != nil {
			return fmt.Errorf("models[%q]: %w", m.Name+m.Match, err)
		}
		if p.ReasoningEffort && len(m.Effort) > 0 {
			return fmt.Errorf("models[%q]: reasoningEffort: true and an effort of the model both say how to ask for it; use one", m.Name+m.Match)
		}
		if m.Name == "" {
			continue
		}
		if names[m.Name] {
			return fmt.Errorf("models[%q]: listed twice", m.Name)
		}
		names[m.Name] = true
	}
	return nil
}

func seconds(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// RetryPolicy is the provider's retry settings as the harness uses them.
func (p Provider) RetryPolicy() model.RetryPolicy {
	return model.RetryPolicy{Attempts: p.Retry.Attempts, Backoff: seconds(p.Retry.BackoffSeconds),
		MaxBackoff: seconds(p.Retry.MaxBackoffSeconds), MaxRetryAfter: seconds(p.Retry.MaxRetryAfterSeconds)}
}

// IdleTimeout is the provider's idle timeout (zero = the adapter's default).
func (p Provider) IdleTimeout() time.Duration { return seconds(p.IdleTimeoutSeconds) }

// IsExternal: unless declared otherwise, a provider is outside the enterprise.
func (p Provider) IsExternal() bool { return p.External == nil || *p.External }

// PropagatesTrace reports whether requests to the provider carry the trace context (D57): what the operator said, else
// only for a provider that is the enterprise's own.
func (p Provider) PropagatesTrace() bool {
	if p.TracePropagation != nil {
		return *p.TracePropagation
	}
	return !p.IsExternal()
}

// Gateway is one MCP Infrastructure gateway.
type Gateway struct {
	Name     string      `yaml:"name"`
	Endpoint string      `yaml:"endpoint"`
	CAFile   string      `yaml:"caFile"`
	Auth     GatewayAuth `yaml:"auth"`
	// ExternalTools are patterns (path.Match syntax, over the exposed tool names such as "web__*") of the tools whose
	// calls send content outside the enterprise. A release that may use one of them is screened like one that may use an
	// external model (D44; platform ADR-0003 D7).
	ExternalTools []string `yaml:"externalTools"`
	// ConfirmTools are patterns of the tools whose calls always wait for the member's confirmation, whatever the release's
	// confirmation policy says (D44; platform ADR-0003 D8): control that does not depend on the release's author.
	ConfirmTools []string `yaml:"confirmTools"`
	// NeverResendTools are patterns of the tools whose call, if it was in progress when a worker stopped, is never sent
	// again whatever the gateway's annotations say (D47): the operator's way to tighten what the catalog claims.
	NeverResendTools []string `yaml:"neverResendTools"`
	// ParallelCalls is how many calls of one step that only read run at once toward this gateway (D53): 0 is the default (4),
	// 1 runs every call one at a time, at most 32. SequentialTools are patterns of the tools that never run beside another
	// call although the gateway lists them as read-only; it is not neverResendTools, which says nothing about running together.
	ParallelCalls   int      `yaml:"parallelCalls"`
	SequentialTools []string `yaml:"sequentialTools"`
	// Deliveries is the delivery service of the gateway (D268): the staging tools, and the commit and discard tools the HOST calls with the run's write ticket.
	// Without it the HOST offers none of the gateway's tools that deliver files: there is no mode that delivers a file unchecked (D288).
	Deliveries []Delivery `yaml:"deliveries"`
	// DataTools are the exact names of the tools a surface release may read data from (ADR-0001 D300); empty: none.
	DataTools []string `yaml:"dataTools"`
	// The data-flow rule (ADR-0001 D347): once a run has read internal data, a guarded tool is called only when it is one of those that stay. The lists are used
	// by name and nothing else. PublicResultTools are patterns of the tools whose RESULTS are public web content; a call of any other tool is an internal one
	// (externalTools says something else: what a call sends out). GuardedTools are patterns of the tools the rule holds. AfterInternalTools are the exact names of the
	// guarded tools that a run may still call afterwards; a guarded tool that is not on it is refused, one added later included.
	PublicResultTools  []string `yaml:"publicResultTools"`
	GuardedTools       []string `yaml:"guardedTools"`
	AfterInternalTools []string `yaml:"afterInternalTools"`
}

// GatewayAuth is how the HOST authenticates to the gateway on the user's behalf.
type GatewayAuth struct {
	Mode             string `yaml:"mode"` // delegation | static | client_credentials
	TokenEndpoint    string `yaml:"tokenEndpoint"`
	ClientID         string `yaml:"clientId"`
	ClientSecret     string `yaml:"clientSecret"`
	ClientSecretFile string `yaml:"clientSecretFile"`
	Audience         string `yaml:"audience"`
	ActorToken       bool   `yaml:"actorToken"`
	APIKey           string `yaml:"apiKey"`
	APIKeyFile       string `yaml:"apiKeyFile"`
	CAFile           string `yaml:"caFile"` // for the token endpoint
	// SessionBound (delegation): the exchange also yields a refresh token bound to the user's session, and a run renews
	// its credential with it until the user signs out (ADR-0001 D38). The authorization server must allow it (Keycloak:
	// the client's "Allow refresh token in Standard Token Exchange" = same session).
	SessionBound bool `yaml:"sessionBound"`
}

// serviceAuth validates the HOST's own credential for a downstream service and reads its secret: client_credentials or static only.
func serviceAuth(where string, a *GatewayAuth) error {
	var err error
	switch a.Mode {
	case "client_credentials":
		if a.TokenEndpoint == "" || a.ClientID == "" || a.Audience == "" {
			return fmt.Errorf("%s: client_credentials needs tokenEndpoint, clientId and audience", where)
		}
		if a.ClientSecret, err = secret(a.ClientSecret, a.ClientSecretFile); err != nil || a.ClientSecret == "" {
			return fmt.Errorf("%s: client_credentials needs clientSecret[File]", where)
		}
	case "static":
		if a.APIKey, err = secret(a.APIKey, a.APIKeyFile); err != nil || a.APIKey == "" {
			return fmt.Errorf("%s: static auth needs apiKey[File]", where)
		}
	default:
		return fmt.Errorf("%s: mode must be client_credentials or static (the service credential is the HOST's own, not a delegation)", where)
	}
	return nil
}

// dataToolRE is an exact tool name: a pattern in dataTools would let a release widen what the operator named (D300).
var dataToolRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// Load reads and validates the file; secrets referenced by file are read into the Secret fields.
func Load(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, errEOF(err)) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.Structured != nil && f.Structured.ValidationBudget != 0 && (f.Structured.ValidationBudget < 1000 || f.Structured.ValidationBudget > 50_000_000) {
		return nil, errors.New("structured.validationBudget must be within [1000, 50000000]")
	}
	if _, err := f.OwnerRunShare(""); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range f.Providers {
		p := &f.Providers[i]
		if !nameRE.MatchString(p.Name) || seen["p:"+p.Name] {
			return nil, fmt.Errorf("providers[%d]: name %q invalid or duplicated", i, p.Name)
		}
		seen["p:"+p.Name] = true
		if !model.SpeaksOpenAI(p.Kind) && p.Kind != "anthropic" && p.Kind != "gemini" && p.Kind != "harness-worker" {
			return nil, fmt.Errorf("provider %s: kind must be openai, openai-responses, anthropic, gemini or harness-worker", p.Name)
		}
		if p.BaseURL == "" {
			return nil, fmt.Errorf("provider %s: baseUrl is required", p.Name)
		}
		if err := p.validate(); err != nil {
			return nil, fmt.Errorf("provider %s: %w", p.Name, err)
		}
		if p.APIKey, err = secret(p.APIKey, p.APIKeyFile); err != nil {
			return nil, fmt.Errorf("provider %s: %w", p.Name, err)
		}
	}
	if err := f.checkStateIdentities(); err != nil {
		return nil, err
	}
	for i := range f.A2APeers {
		p := &f.A2APeers[i]
		if !nameRE.MatchString(p.Name) || seen["a:"+p.Name] {
			return nil, fmt.Errorf("a2aPeers[%d]: name %q invalid or duplicated", i, p.Name)
		}
		seen["a:"+p.Name] = true
		if !strings.HasPrefix(p.URLPrefix, "https://") && !strings.HasPrefix(p.URLPrefix, "http://") {
			return nil, fmt.Errorf("a2a peer %s: urlPrefix must be an http(s) URL", p.Name)
		}
		if p.APIKey, err = secret(p.APIKey, p.APIKeyFile); err != nil {
			return nil, fmt.Errorf("a2a peer %s: %w", p.Name, err)
		}
	}
	for i := range f.Classifiers {
		c := &f.Classifiers[i]
		if !nameRE.MatchString(c.Name) || seen["c:"+c.Name] {
			return nil, fmt.Errorf("classifiers[%d]: name %q invalid or duplicated", i, c.Name)
		}
		seen["c:"+c.Name] = true
		if c.Endpoint == "" {
			return nil, fmt.Errorf("classifier %s: endpoint is required", c.Name)
		}
		if c.TimeoutSeconds < 0 || c.TimeoutSeconds > 60 {
			return nil, fmt.Errorf("classifier %s: timeoutSeconds must be within [0, 60]", c.Name)
		}
		if c.APIKey, err = secret(c.APIKey, c.APIKeyFile); err != nil {
			return nil, fmt.Errorf("classifier %s: %w", c.Name, err)
		}
	}
	if f.Files == nil {
		f.Files = &Files{}
	}
	if f.Files.ExternalModelCeiling == "" {
		f.Files.ExternalModelCeiling = "internal"
	}
	if !validSensitivity(f.Files.ExternalModelCeiling) {
		return nil, errors.New("files: externalModelCeiling must be public, internal, confidential or restricted")
	}
	for tenant, level := range f.Files.Tenants {
		if tenant == "" || !validSensitivity(level) {
			return nil, fmt.Errorf("files: tenants[%q] must be public, internal, confidential or restricted", tenant)
		}
	}
	if f.Images != nil {
		if err := f.Images.validate(); err != nil {
			return nil, err
		}
	}
	if u := f.Files.ViewURL; u != "" {
		pu, perr := url.Parse(u)
		switch {
		case perr != nil || pu.Host == "" || pu.User != nil || pu.RawQuery != "" || pu.Fragment != "" || (pu.Scheme != "https" && pu.Scheme != "http"):
			return nil, errors.New("files.viewUrl must be an http(s) URL without credentials, query or fragment")
		case pu.Scheme == "http" && !f.Files.ViewInsecure:
			return nil, errors.New("files.viewUrl is plain http: set files.viewInsecure: true to say that the network to the Workspace is trusted")
		}
	}
	if c := f.CMI; c != nil {
		if c.Endpoint == "" {
			return nil, errors.New("cmi: endpoint is required")
		}
		switch c.Auth.Mode {
		case "delegation":
			if c.Auth.TokenEndpoint == "" || c.Auth.ClientID == "" {
				return nil, errors.New("cmi: delegation needs tokenEndpoint and clientId")
			}
			if c.Auth.ClientSecret, err = secret(c.Auth.ClientSecret, c.Auth.ClientSecretFile); err != nil {
				return nil, fmt.Errorf("cmi: %w", err)
			}
			if c.Auth.ClientSecret == "" {
				return nil, errors.New("cmi: delegation needs clientSecret[File]")
			}
		case "client_credentials":
			if c.Auth.TokenEndpoint == "" || c.Auth.ClientID == "" || c.Auth.Audience == "" {
				return nil, errors.New("cmi: client_credentials needs tokenEndpoint, clientId and audience")
			}
			if c.Auth.ClientSecret, err = secret(c.Auth.ClientSecret, c.Auth.ClientSecretFile); err != nil {
				return nil, fmt.Errorf("cmi: %w", err)
			}
			if c.Auth.ClientSecret == "" {
				return nil, errors.New("cmi: client_credentials needs clientSecret[File]")
			}
		case "static":
			if c.Auth.APIKey, err = secret(c.Auth.APIKey, c.Auth.APIKeyFile); err != nil {
				return nil, fmt.Errorf("cmi: %w", err)
			}
			if c.Auth.APIKey == "" {
				return nil, errors.New("cmi: static auth needs apiKey[File]")
			}
		default:
			return nil, errors.New("cmi: auth.mode must be delegation, client_credentials or static")
		}
		if sv := c.Service; sv != nil {
			if sv.Auth.Mode != "" {
				if err := serviceAuth("cmi.service.auth", &sv.Auth); err != nil {
					return nil, err
				}
			}
			for tenant, a := range sv.Tenants {
				a := a
				if err := serviceAuth("cmi.service.tenants."+tenant, &a); err != nil {
					return nil, err
				}
				sv.Tenants[tenant] = a
			}
		}
		if r := c.Remember; r != nil {
			if r.Source == "" {
				r.Source = "idp-host"
			}
			if !nameRE.MatchString(r.Source) {
				return nil, errors.New("cmi.remember: source must be a CMI source name (lower-case letters, digits, hyphens)")
			}
			if r.TTLDays == 0 {
				r.TTLDays = 30
			}
			if r.TTLDays < 1 || r.TTLDays > 3650 {
				return nil, errors.New("cmi.remember: ttlDays must be within [1, 3650]")
			}
			if r.Sensitivity == "" {
				r.Sensitivity = "internal"
			}
			switch r.Sensitivity {
			case "public", "internal", "confidential", "restricted":
			default:
				return nil, errors.New("cmi.remember: sensitivity must be public, internal, confidential or restricted")
			}
			if r.MaxChars == 0 {
				r.MaxChars = 1500
			}
			if r.MaxChars < 1 || r.MaxChars > 8000 {
				return nil, errors.New("cmi.remember: maxChars must be within [1, 8000]")
			}
			switch r.Mode {
			case "", "turns":
				r.Mode = "turns"
			case "facts", "both":
				f := r.Facts
				if f == nil || f.Provider == "" || f.Model == "" {
					return nil, errors.New("cmi.remember: mode " + r.Mode + " needs facts.provider and facts.model")
				}
				if f.MaxFacts == 0 {
					f.MaxFacts = 5
				}
				if f.MaxFacts < 1 || f.MaxFacts > 20 {
					return nil, errors.New("cmi.remember: facts.maxFacts must be within [1, 20]")
				}
				if f.Timeout == 0 {
					f.Timeout = 20 * time.Second
				}
			default:
				return nil, errors.New("cmi.remember: mode must be turns, facts or both")
			}
			if r.Enabled {
				a := &r.Auth
				switch a.Mode {
				case "":
					return nil, errors.New("cmi.remember: auth (the writer identity) is required when enabled")
				case "delegation":
					if a.TokenEndpoint == "" || a.ClientID == "" {
						return nil, errors.New("cmi.remember: delegation needs tokenEndpoint and clientId")
					}
					if a.ClientSecret, err = secret(a.ClientSecret, a.ClientSecretFile); err != nil {
						return nil, fmt.Errorf("cmi.remember: %w", err)
					}
					if a.ClientSecret == "" {
						return nil, errors.New("cmi.remember: delegation needs clientSecret[File]")
					}
				case "client_credentials":
					if a.TokenEndpoint == "" || a.ClientID == "" || a.Audience == "" {
						return nil, errors.New("cmi.remember: client_credentials needs tokenEndpoint, clientId and audience")
					}
					if a.ClientSecret, err = secret(a.ClientSecret, a.ClientSecretFile); err != nil {
						return nil, fmt.Errorf("cmi.remember: %w", err)
					}
					if a.ClientSecret == "" {
						return nil, errors.New("cmi.remember: client_credentials needs clientSecret[File]")
					}
				case "static":
					if a.APIKey, err = secret(a.APIKey, a.APIKeyFile); err != nil {
						return nil, fmt.Errorf("cmi.remember: %w", err)
					}
					if a.APIKey == "" {
						return nil, errors.New("cmi.remember: static auth needs apiKey[File]")
					}
				default:
					return nil, errors.New("cmi.remember: auth.mode must be delegation, client_credentials or static")
				}
			}
		}
	}
	for i := range f.Gateways {
		g := &f.Gateways[i]
		if !nameRE.MatchString(g.Name) || seen["g:"+g.Name] {
			return nil, fmt.Errorf("gateways[%d]: name %q invalid or duplicated", i, g.Name)
		}
		seen["g:"+g.Name] = true
		if g.Endpoint == "" {
			return nil, fmt.Errorf("gateway %s: endpoint is required", g.Name)
		}
		switch g.Auth.Mode {
		case "delegation":
			if g.Auth.TokenEndpoint == "" || g.Auth.ClientID == "" {
				return nil, fmt.Errorf("gateway %s: delegation needs tokenEndpoint and clientId", g.Name)
			}
			if g.Auth.ClientSecret, err = secret(g.Auth.ClientSecret, g.Auth.ClientSecretFile); err != nil {
				return nil, fmt.Errorf("gateway %s: %w", g.Name, err)
			}
			if g.Auth.ClientSecret == "" {
				return nil, fmt.Errorf("gateway %s: delegation needs clientSecret[File]", g.Name)
			}
		case "static":
			if g.Auth.SessionBound {
				return nil, fmt.Errorf("gateway %s: sessionBound needs mode delegation", g.Name)
			}
			if g.Auth.APIKey, err = secret(g.Auth.APIKey, g.Auth.APIKeyFile); err != nil {
				return nil, fmt.Errorf("gateway %s: %w", g.Name, err)
			}
			if g.Auth.APIKey == "" {
				return nil, fmt.Errorf("gateway %s: static auth needs apiKey[File]", g.Name)
			}
		default:
			return nil, fmt.Errorf("gateway %s: auth.mode must be delegation or static", g.Name)
		}
		if err := validateDeliveries(g.Name, g.Deliveries); err != nil {
			return nil, err
		}
		if g.ParallelCalls < 0 || g.ParallelCalls > 32 {
			return nil, fmt.Errorf("gateway %s: parallelCalls must be within [0, 32] (0 is the default, 1 is one call at a time)", g.Name)
		}
		named := map[string]bool{}
		for _, n := range g.DataTools {
			if !dataToolRE.MatchString(n) || named[n] {
				return nil, fmt.Errorf("gateway %s: dataTools entry %q is not one exact tool name, or is named twice", g.Name, n)
			}
			named[n] = true
		}
		for key, patterns := range map[string][]string{"externalTools": g.ExternalTools, "confirmTools": g.ConfirmTools, "neverResendTools": g.NeverResendTools, "sequentialTools": g.SequentialTools,
			"publicResultTools": g.PublicResultTools, "guardedTools": g.GuardedTools} {
			for _, pat := range patterns {
				if _, err := pathpkg.Match(pat, ""); pat == "" || err != nil {
					return nil, fmt.Errorf("gateway %s: %s pattern %q is not a valid tool name pattern", g.Name, key, pat)
				}
			}
		}
	}
	for _, g := range f.Gateways {
		if err := validateDataFlow(g); err != nil {
			return nil, fmt.Errorf("gateway %s: %w", g.Name, err)
		}
	}
	if f.ToolTimeoutSeconds < 0 {
		return nil, errors.New("toolTimeoutSeconds must not be negative")
	}
	for _, g := range f.Gateways {
		if len(g.Deliveries) > 0 && f.ToolTimeoutSeconds != 0 && f.ToolTimeoutSeconds < 55 {
			return nil, fmt.Errorf("gateway %s delivers in two stages: toolTimeoutSeconds must be at least 55 (one staging call takes up to 50 s), not %d", g.Name, f.ToolTimeoutSeconds)
		}
	}
	return &f, nil
}

// validateDataFlow refuses lists that would leave the data-flow rule open (D353): guarded tools with no word on what is public, everything public, and among the tools
// that stay anything but the exact name of a guarded tool (a pattern would let in a tool that is added later).
func validateDataFlow(g Gateway) error {
	if len(g.GuardedTools) > 0 && len(g.PublicResultTools) == 0 {
		return errors.New("guardedTools needs publicResultTools: without it no call is known not to read internal data")
	}
	for _, pat := range g.PublicResultTools {
		if strings.Trim(pat, "*?") == "" {
			return fmt.Errorf("publicResultTools pattern %q matches every tool: name the tools whose results are public web content", pat)
		}
	}
	named := map[string]bool{}
	for _, n := range g.AfterInternalTools {
		if !dataToolRE.MatchString(n) || named[n] {
			return fmt.Errorf("afterInternalTools entry %q is not one exact tool name, or is named twice", n)
		}
		if !agent.MatchesTool(g.GuardedTools, n) {
			return fmt.Errorf("afterInternalTools entry %q is matched by no pattern of guardedTools", n)
		}
		named[n] = true
	}
	return nil
}

// validateDeliveries checks the delivery entries of a gateway (D268): every tool of an entry has the same target prefix (the part before the last "__"),
// a name appears once in the whole gateway, and the commit and discard tools are tools of their own.
func validateDeliveries(gateway string, ds []Delivery) error {
	seen := map[string]bool{}
	prefix := func(name string) string {
		if i := strings.LastIndex(name, "__"); i > 0 && i+2 < len(name) {
			return name[:i]
		}
		return ""
	}
	for i, d := range ds {
		where := fmt.Sprintf("gateway %s: deliveries[%d]", gateway, i)
		if len(d.Stage) == 0 || d.Commit == "" || d.Discard == "" {
			return fmt.Errorf("%s: stage, commit and discard are all needed", where)
		}
		names := append(append([]string(nil), d.Stage...), d.Commit, d.Discard)
		want := prefix(d.Commit)
		for _, n := range names {
			switch {
			case prefix(n) == "":
				return fmt.Errorf("%s: %q is not a tool name with a target prefix (target__tool)", where, n)
			case prefix(n) != want:
				return fmt.Errorf("%s: %q has another target prefix than %q: one delivery service is one target", where, n, d.Commit)
			case seen[n]:
				return fmt.Errorf("%s: %q is named twice", where, n)
			}
			seen[n] = true
		}
	}
	return nil
}

func errEOF(err error) error {
	if err != nil && err.Error() == "EOF" {
		return err
	}
	return errors.New("not eof")
}

func secret(inline, file string) (string, error) {
	if inline != "" && file != "" {
		return "", errors.New("give either the inline value or the file, not both")
	}
	if file == "" {
		return inline, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// validateReasoning is the startup check of a provider that gives its reasoning back (D174): only kind openai does; it needs models; each model entry
// has an explicit off entry (the nearest-level rule must never choose a level for off), and its low, medium and high entries say thinking enabled so that
// a provider whose default is off is not left thinking-less by the very entry that asks for thinking. A model no entry names has no way to be turned off
// and is refused at the compile and at the call.
func (p Provider) thinks() bool { return p.ThinksByDefault != nil && *p.ThinksByDefault }

func (p Provider) validateReasoning() error {
	if !p.ReasoningRoundTrip && p.ThinksByDefault == nil && p.StateScope == "" {
		return nil
	}
	if p.Kind != "openai" {
		return errors.New("reasoningRoundTrip, thinksByDefault and stateScope are for kind openai (Chat Completions); kind openai-responses says for itself how its models think")
	}
	if p.StateScope != "" && !p.ReasoningRoundTrip {
		return errors.New("stateScope is for a provider with reasoningRoundTrip")
	}
	if p.ReasoningRoundTrip && p.ThinksByDefault == nil {
		return errors.New("reasoningRoundTrip needs thinksByDefault stated, true or false: the HOST turns thinking off by it")
	}
	if !p.ReasoningRoundTrip && !p.thinks() {
		return nil
	}
	if p.ReasoningEffort {
		return errors.New("reasoningRoundTrip and thinksByDefault need per-model effort entries; reasoningEffort: true cannot say how thinking is turned off for them")
	}
	var entries []Model // the entries that say how to ask for an effort, in the order they match
	for _, m := range p.Models {
		if len(m.Effort) == 0 {
			continue // a window or a limit only
		}
		if _, ok := m.Effort[model.EffortOff]; !ok {
			return fmt.Errorf("models[%q]: reasoningRoundTrip and thinksByDefault need an explicit effort.off (the fragment that turns thinking off); the nearest other level is never used for it", m.pattern())
		}
		for _, level := range []string{model.EffortLow, model.EffortMedium, model.EffortHigh} {
			frag, ok := m.Effort[level]
			if !ok {
				continue
			}
			if t, _ := frag["thinking"].(map[string]any); t == nil || t["type"] != "enabled" {
				return fmt.Errorf("models[%q]: effort.%s must say thinking: {type: enabled}", m.pattern(), level)
			}
		}
		entries = append(entries, m)
	}
	if len(entries) == 0 {
		return errors.New("reasoningRoundTrip and thinksByDefault need models with an effort entry (an explicit off at least)")
	}
	for _, m := range p.Models { // every model that is named has an entry that says how to turn it off
		if m.Name == "" {
			continue
		}
		found := false
		for _, e := range entries {
			if ok, _ := pathpkg.Match(e.pattern(), m.Name); ok {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("models[%q]: reasoningRoundTrip and thinksByDefault need an effort entry with an explicit off for every model", m.Name)
		}
	}
	return nil
}

// checkStateIdentities refuses two round-trip providers that would share the reasoning they keep without having said so (D191): the same identity (kind and
// address, so the same endpoint under two names) when no stateScope names it on purpose. Providers with different paths on one gateway have different
// identities, and providers that say the same stateScope share it by their own word.
func (f *File) checkStateIdentities() error {
	byID := map[string]string{}
	scopeSide := map[string]struct {
		name     string
		external bool
	}{}
	for _, p := range f.Providers {
		if !p.ReasoningRoundTrip {
			continue
		}
		id := model.EndpointIDFor(p.Kind, p.BaseURL, p.StateScope)
		if first, ok := scopeSide[id]; ok && p.StateScope != "" && first.external != p.IsExternal() {
			return fmt.Errorf("providers %s and %s share stateScope %q and differ in external: reasoning is sent to every provider that shares a scope, and not across the boundary of D43/D44", first.name, p.Name, p.StateScope)
		}
		if p.StateScope != "" {
			if _, ok := scopeSide[id]; !ok {
				scopeSide[id] = struct {
					name     string
					external bool
				}{p.Name, p.IsExternal()}
			}
		}
		if other, ok := byID[id]; ok && p.StateScope == "" {
			return fmt.Errorf("providers %s and %s are the same endpoint for provider state (%s): say stateScope on both if they are to share it, or give them different addresses", other, p.Name, id)
		} else if !ok {
			byID[id] = p.Name
		}
	}
	return nil
}
