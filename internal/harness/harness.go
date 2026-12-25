// Package harness is the HOST's reasoning loop (ADR-0001 D4): under a worker's claim it builds the
// model request from the release and the thread, calls the model, turns the model's tool calls
// into gateway calls (after the release's allow list and confirmation policy), records every step,
// message, tool call and usage as events, and ends the turn as completed, failed, canceled or
// waiting for the owner. It holds no business state. The only calls it makes without the model are
// D41's: at the step limit it delivers the files a run made in a sandbox workspace and never exported.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/trace"

	"idp-host/internal/a2a"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/canonical"
	"idp-host/internal/cmiclient"
	"idp-host/internal/credential"
	"idp-host/internal/ctxwin"
	"idp-host/internal/guard"
	"idp-host/internal/mcpclient"
	"idp-host/internal/memfacts"
	"idp-host/internal/model"
	"idp-host/internal/observability"
	"idp-host/internal/run"
	"idp-host/internal/structout"
)

// Store is what the harness needs from the run store. Every method is fenced by the claim.
type Store interface {
	Context(ctx context.Context, c *run.Claim) (*run.Context, error)
	AppendEvents(ctx context.Context, c *run.Claim, events []agui.Event) error
	AppendMessages(ctx context.Context, c *run.Claim, msgs []agui.Message, events []agui.Event) error
	// StartStep starts the next step and gives it the member's messages that wait for the run (D401), none when a cancel is pending. maxTokensPerTree (at most one) is
	// the ceiling over a tree in the run's own release (D410); the step may be the run's closing one (D412).
	StartStep(ctx context.Context, c *run.Claim, maxSteps int, maxTokensPerRun int64, provider, model string, maxTokensPerTree ...int64) (start run.StepStart, cancelRequested bool, err error)
	// TreeSpent reports whether the ceiling over the run's whole tree is reached (D412); own is the one of the run's own release.
	TreeSpent(ctx context.Context, c *run.Claim, own int64) (bool, error)
	// CancelRequested reads whether the owner asked to cancel the run, without taking it; run.ErrFenced for a lost claim (D46).
	CancelRequested(ctx context.Context, c *run.Claim) (bool, error)
	FinishStep(ctx context.Context, c *run.Claim, st run.Step, events []agui.Event) error
	// AppendAssistantTurn stores a step's assistant message with the records of its tool calls in one transaction (D47).
	AppendAssistantTurn(ctx context.Context, c *run.Claim, msg agui.Message, calls []run.ToolCall, events []agui.Event) error
	RecordToolCalls(ctx context.Context, c *run.Claim, calls []run.ToolCall, events []agui.Event) error
	UpdateToolCall(ctx context.Context, c *run.Claim, id, state, result string, isError bool, events []agui.Event) error
	// AnswerToolCall sets a call's final state and result and appends its tool message, with the events, in one
	// transaction (D47): a stop between the two can no longer leave a finished call whose tool message is missing.
	//
	// D49: src, when not nil, is what the call's result adds to the run's sources. It is written in the same transaction, so
	// that a call is answered once and its sources are recorded once, however often a worker stops and the run is resumed.
	AnswerToolCall(ctx context.Context, c *run.Claim, id, state, result string, isError bool, msg agui.Message, src *run.SourceBatch, events []agui.Event) error
	// AnswerCited is AnswerToolCall for a result the HOST numbers (D70): the store takes the run tree's counter (the root's row, locked
	// first), calls cite with the number the next source gets, writes the answer cite made and moves the counter by the numbers it
	// used, all in one transaction. A call is answered once and numbered once; the counter has no gap, and the lock is held only for
	// that transaction, which waits for nothing outside the database.
	AnswerCited(ctx context.Context, c *run.Claim, id string, cite run.CiteFunc) error
	// CiteContext takes count numbers of the tree's counter for context entries a refresh brings in (D70) and records the sources
	// that sources(first) makes for them, in one transaction. It returns the first number.
	CiteContext(ctx context.Context, c *run.Claim, count int, sources func(first int) []run.Source) (int, error)
	// CheckSources compares the citation marks of the final answer with the run's sources, stores the result with the run and
	// appends idp.host/run.sources, in one transaction (D49). It does nothing, and writes no event, when the run has no
	// sources and nothing was dropped and the check found no unverified number.
	CheckSources(ctx context.Context, c *run.Claim, answer string) error
	// Release gives the claim up at once instead of letting the lease run out (D47): the run stays RUNNING, as when a worker
	// dies, but the next Claim may take it immediately. Fenced by the claim's epoch like every other write.
	Release(ctx context.Context, c *run.Claim) error
	Finish(ctx context.Context, c *run.Claim, status, failureCode, failureMessage string, events []agui.Event) error
	// MessagesWaiting looks, without the run's lock, whether messages of the member wait for the run; FinishUnlessWaiting completes the run, or writes nothing and answers
	// run.ErrMessagesWaiting when some do (D403). Neither counts them once a cancel was requested.
	MessagesWaiting(ctx context.Context, c *run.Claim) (bool, error)
	FinishUnlessWaiting(ctx context.Context, c *run.Claim, events []agui.Event) error
	Credential(ctx context.Context, c *run.Claim) (string, error)
	FileTickets(ctx context.Context, c *run.Claim) (*run.FileTickets, error) // the member's file tickets (D37)
	// the run's delegated credential with its refresh token, and its renewal (D38)
	RunCredential(ctx context.Context, c *run.Claim) (*credential.Token, error)
	SaveCredential(ctx context.Context, c *run.Claim, tok *credential.Token) error
	// sub-agent runs (D22)
	CreateChildRun(ctx context.Context, c *run.Claim, in run.ChildRunInput) (*run.Run, error)
	ChildOutcome(ctx context.Context, c *run.Claim, childID string) (*run.ChildOutcome, error)
	// DataFlow reads from the run's stored rows what the data-flow rule needs at a claim (D350): the calls that were sent and, with addresses, which user
	// messages of the thread a member wrote and how often the run asked for an address nobody else had (D355, D356).
	DataFlow(ctx context.Context, c *run.Claim, addresses bool) (*run.DataFlow, error)
}

// Gateway is one configured MCP Infrastructure gateway.
type Gateway struct {
	Name     string
	Endpoint string
	Client   *mcpclient.Client
	// StaticBearer, when set, is used instead of the run's delegated credential (development).
	StaticBearer string
	// Refresh renews a session-bound delegated credential (D38); nil when the gateway's credential is not renewable.
	Refresh func(ctx context.Context, refreshToken string) (*credential.Token, error)
	// ExternalTools are patterns of the tools whose calls send content outside the enterprise (D44); the API screens runs
	// by them at creation and a child run is created under them. ConfirmTools are patterns of the tools whose calls
	// always wait for the member, whatever the release's confirmation policy says (D44; platform ADR-0003 D8).
	ExternalTools []string
	ConfirmTools  []string
	// NeverResendTools are patterns of the tools whose call that was in progress when a worker stopped is not sent again
	// by the worker that resumes the run, whatever the gateway's annotations say (D47).
	NeverResendTools []string
	// ParallelCalls is how many read-only calls of one step run at once toward this gateway (D53): 0 is the default (4), 1
	// runs every call one at a time as before. SequentialTools are patterns of the tools that never run beside another call
	// even though the gateway lists them as read-only (an upstream with a rate limit, a tool whose reads share a cursor).
	ParallelCalls   int
	SequentialTools []string
	// Deliveries is the gateway's delivery service, when the operator configured one (D268): the gateway delivers in two stages.
	Deliveries []Delivery
	// DataTools are the names of the tools a surface release may read data from (ADR-0001 D300): the operator names each one.
	DataTools []string
	// The data-flow rule (D347): patterns of the tools whose results are public web content (a call of any other tool is an internal one), patterns of the tools
	// that are held once a run has read internal data, and the exact names of those that such a run may still call.
	PublicResultTools, GuardedTools, AfterInternalTools []string
}

// credentialLeeway: a delegated credential this close to its expiry is renewed before a gateway call.
const credentialLeeway = time.Minute

// Metrics receives what the harness observes; nil disables.
type Metrics interface {
	StepFinished(provider, model, outcome string, latency time.Duration, usage model.Usage)
	ToolCall(gateway, outcome string, latency time.Duration)
	RunFinished(status string)
	Guard(kind, outcome string) // kind: input | output; outcome: flagged | blocked | redacted | classifier_error
}

// interruptionMetrics is implemented by a Metrics that counts tool calls that were cut short (D47).
type interruptionMetrics interface {
	ToolInterrupted(resent bool, reason string)
}

// authorizationMetrics is implemented by a Metrics that counts the calls that answered "the member has not authorized this
// service" (D61).
type authorizationMetrics interface {
	AuthorizationRequired()
}

// extractionMetrics is implemented by a Metrics that counts the model calls of the fact extraction (D346). They are no step of a run: StepFinished is not
// told of them, so the series of the runs' own model calls stay what they were.
type extractionMetrics interface {
	ExtractionCall(outcome string, latency time.Duration, usage model.Usage) // outcome: answered | error
}

// Harness runs claims.
type Harness struct {
	// CheckBudget is how long the HOST may take, from the staged delivery it receives to the commit it sends, to check the file (default 60 s, D268).
	CheckBudget time.Duration
	checkOnce   sync.Once
	defaultOnce sync.Once
	dropWarned  sync.Map // gateway + tool already warned of as withheld (D288): a warning once per process, not one per turn
	checkSem    chan struct{}
	Store       Store
	Providers   *model.Registry
	Gateways    map[string]*Gateway
	Metrics     Metrics
	Log         *slog.Logger
	Now         func() time.Time
	// Classifiers are the external output classifiers of the HOST configuration, by name (D28).
	Classifiers map[string]guard.Classifier
	// Router orders model candidates (D29); nil means a fresh router per harness.
	Router *model.Router
	// A2A delegates to remote agents (D30); nil disables remote sub-agents.
	A2A *a2a.Client
	// CMI verifies (and, with a static key, refreshes) the run's context package at each step (CMI D24);
	// nil disables. CMIKey is the HOST's own cmi-reader credential; without one a stale package can
	// only be reported or fail the run, not refreshed.
	CMI    *cmiclient.Client
	CMIKey string
	// CMIToken is the HOST's own credential for the CMI, minted and refreshed by itself (D36); set
	// instead of CMIKey, which is a token that stops working when it expires.
	CMIToken func(context.Context) (string, error)
	// CMIRefresh renews a session-bound member credential for the CMI (D68); nil when the CMI credential is not renewable.
	CMIRefresh func(ctx context.Context, refreshToken string) (*credential.Token, error)
	// Remember appends an episodic memory to the CMI when a run of a CMI-context agent completes
	// (D33); nil disables. The write happens after the terminal transition and never affects the run.
	Remember *cmiclient.Remember
	memWG    sync.WaitGroup

	// Tracer, when set, records the span of each turn of a run (continuing the trace of the request that created it), of
	// each request to a model and of each gateway tool call (D57). nil: no span is made, no request carries a trace context
	// and nothing is allocated for them. TraceProviders names the providers that are sent the W3C traceparent; one not
	// listed is not (the default for a provider outside the enterprise).
	Tracer         trace.Tracer
	TraceProviders map[string]bool

	// Retry is the retry policy toward each provider by name (D45); a provider without an entry gets the defaults.
	Retry map[string]model.RetryPolicy
	// RewriteTimeout bounds the question rewrite's model call (D66); zero is DefaultRewriteTimeout.
	RewriteTimeout time.Duration
	// CancelPoll is how often a run in progress asks the store whether its owner asked to cancel it (default 1 s, D46).
	CancelPoll time.Duration

	panicHook func(where string) // tests: panics are injected here, to see that none takes the process down

	// Processor is called with the validated answer of an agent that delivers an activity (D133); nil: none.
	Processor OutputProcessor

	DeltaFlush  time.Duration // how often streamed text is persisted (default 50 ms)
	ToolTimeout time.Duration // per tool call (default 60 s)
	// The bounds of a surface's data (ADR-0001 D303): one fetch (default 10 s) and the whole binding (default 30 s). Only tests set them.
	SurfaceFetchTimeout, SurfaceBindTimeout time.Duration
	// D40, D52: ToolResultLimit is the bytes of one tool result handed to the model (default 16 KiB), the model reads the
	// last KeepToolResults tool results whole (default 6), an older one longer than OldToolResultBytes (default 1200) is
	// shown as its head and tail. Left zero, they are derived from the model's context window when the configuration gives
	// one (ModelContext), otherwise they are D40's numbers; a value set here wins over the derived one, a value the operator
	// sets for a model wins over both.
	ToolResultLimit    int
	KeepToolResults    int
	OldToolResultBytes int
	// ModelContext is what the operator says about each model's context window and thresholds (D52), by "provider/model".
	// A model without an entry keeps D40's behaviour exactly.
	ModelContext map[string]ctxwin.Settings
	// ModelOutput is what the operator says about each model's output limit and the sampling of the retry after a runaway
	// answer (D60), by "provider/model". A model without an entry gets the defaults.
	ModelOutput  map[string]model.OutputPolicy
	NewMessageID func() string
	// ProviderSettings is what the configuration says about each provider's models (D127, D174, D333): the effort fragments, whether the provider gives
	// its reasoning back (reasoningRoundTrip), whether it thinks by default, whether it may think whatever else is asked, and the identity of its endpoint. A provider without an entry
	// keeps no reasoning, sends none, and does not think by default.
	ProviderSettings map[string]model.ProviderSettings
	// ModelImages says which models can see images and what an image costs them (D203, D205), by "provider/model". A model that is not in it
	// cannot see. Images is how the images are fetched and prepared (D202); the zero value shows none.
	ModelImages map[string]model.ImagePolicy
	Images      ImageConfig
}

// The caps of provider state (D174): one message's reasoning, and all of a thread's. Variables so that tests measure them in kilobytes.
var (
	reasoningMessageCap = 256 << 10
	reasoningThreadCap  = 4 << 20
)

// noTools reports whether the run offers no tool by any path: a structured answer (D132), or a candidate that thinks and cannot in a request that carries
// tools (D137, D174, D333).
func (t *turn) noTools() bool {
	return model.NoTools(t.h.ProviderSettings, &t.def)
}

// defaults fills in what was not set, once: the runs of a worker share the harness and may start together (D430).
func (h *Harness) defaults() { h.defaultOnce.Do(h.setDefaults) }

func (h *Harness) setDefaults() {
	if h.CancelPoll == 0 {
		h.CancelPoll = time.Second
	}
	if h.DeltaFlush == 0 {
		h.DeltaFlush = 50 * time.Millisecond
	}
	if h.ToolTimeout == 0 {
		h.ToolTimeout = 60 * time.Second
	}
	if h.NewMessageID == nil {
		h.NewMessageID = model.NewMessageID
	}
	if h.Now == nil {
		h.Now = time.Now
	}
	if h.Log == nil {
		h.Log = slog.Default()
	}
	if h.Router == nil {
		h.Router = model.NewRouter()
	}
}

type turn struct {
	contextVerified bool // the CMI package was checked (and found stale or unanswerable) once already (D24)
	h               *Harness
	// ctx is the worker's: the claim lives while it does, and every write to the store uses it. callCtx ends when ctx
	// does and also at the run's deadline and when the owner cancels (D46): every call to the model, a gateway, a remote
	// agent or the CMI uses it, so that none of them outlives the run, and what must still be written when it ends (the
	// step, the tool call, the end of the run) can be.
	ctx            context.Context
	callCtx        context.Context
	stopCalls      context.CancelCauseFunc
	attempts       int              // model requests made in the step in progress, retries and fallbacks included (D45)
	attemptLog     []map[string]any // what each of those requests took and how it ended (D54)
	runaway        runawayNote      // the last attempt of the step that did not end (D60), for the failure message
	askedWait      time.Duration    // the longest Retry-After that was refused in the step in progress (D45)
	askedCap       time.Duration    // what the provider that asked it is waited for, at most
	claim          *run.Claim
	rc             *run.Context
	def            agent.Definition
	messages       []agui.Message
	gateway        *Gateway
	tools          []model.ToolSpec
	frontend       map[string]bool
	visible        map[string]bool
	stop           <-chan struct{}                      // closed when the worker was told to stop (D47); nil when there is no worker
	external       map[string]bool                      // gateway tool -> it sends content outside the enterprise, by the operator's patterns or the gateway's marker, as listed now (D44, D51)
	gatewayExt     map[string]bool                      // the tools the gateway itself marks external, whatever the operator's patterns say (D61)
	marked         map[string]bool                      // the part of external that is only the gateway's marker (D51): no pattern of the operator names it
	repeatable     map[string]bool                      // gateway tool -> its annotations as listed now say that calling it again does no harm (D47)
	readOnly       map[string]bool                      // gateway tool -> the gateway lists it with readOnlyHint true: it may run beside other calls (D53)
	credMu         ctxLock                              // guards cred and credErr: the calls of a group ask for the bearer at once (D53); a wait for it ends with the call
	shownMu        sync.Mutex                           // guards shown
	shown          map[string]string                    // the headings and sheets shown neutralised, by what the model reads, to what the document wrote (D82)
	cmiMu          ctxLock                              // guards cmiCred and cmiFailed, apart from the gateway credential: neither waits for the other
	credErr        error                                // a renewal that failed for good: asked again, the answer is the same (D53)
	subagents      map[string]agent.EmbeddedSubagent    // by tool name (D22)
	resources      map[string]map[string]agent.Resource // on-demand skill resources by skill and name (D23)
	waiting        bool                                 // a delegated call's child run has not ended yet
	output         *guard.Output                        // the tenant's and the release's output filter (D28)
	flagged        map[string]bool                      // untrusted content already reported in this turn (D27)
	stageWithheld  bool                                 // the last call was a file that the two stages did not deliver (the salvage goes on to the next file)
	stageSvc       map[string]*Delivery                 // staging tool -> its delivery service, for the services whose commit and discard tool this turn's list has (D268)
	serviceOnly    map[string]bool                      // the commit and discard tools of a delivery service: never offered, never called by a model
	heldBack       map[string]bool                      // the delivering tools this turn did not offer (D288): a call of one is answered with the fixed text of D290
	nameMarks      map[string]nameMarker                // delivering tool -> the property that is its file name (D262)
	fileProps      map[string]map[string]string         // gateway tool -> property -> fileAttachment | fileDelivery (D37)
	cred           *credential.Token                    // the run's delegated gateway credential, as last loaded or renewed (D38)
	tickets        *run.FileTickets                     // loaded at the first file-taking call
	step           int                                  // the model step in progress (D41)
	closing        bool                                 // it is the run's closing step (D412): the answer, without tools, and then the end
	lastResult     *mcpclient.CallResult                // the gateway result of the call execute just finished
	limits         ctxwin.Limits                        // the thresholds of the model this run asks, from its window (D52)
	corr           ctxwin.Correction                    // the estimate's correction by the provider's usage reports (D52)
	lastView       string                               // the items shortened at the previous step, to record only a change
	sticky         map[string]int                       // the limit each item was cut to at an earlier step of this run (D52)
	batch          batchState                           // where the run is in D58's batches of shortening
	notes          []keptNote                           // D59: the budget notes of earlier steps that stay in the view
	viewRaw        float64                              // the raw estimate of the request now being sent
	viewFixed      float64                              // ... and corrected
	hint           string                               // what the budget note adds about the context this step
	cmiCred        *credential.Token                    // the member's credential for the CMI, as last loaded or renewed (D68)
	cmiLoaded      bool                                 // cmiCred was asked of the store
	cmiFailed      bool                                 // the member's CMI credential could not be renewed: no more calls this turn (D68)
	kTools         []string                             // the knowledge tools this turn offers (setupKnowledge)
	structDoc      *structout.Document                  // the structured answer of the attempt being judged (D130)
	surface        *surfaceState                        // a surface release's data tools and surface id (D301); nil otherwise
	openStep       *run.Step                            // the step of a call that returned, until FinishStep: a panic in between records its real usage
	inCall         bool                                 // a model call is in progress (the open step's usage is not recorded yet)
	callPrompt     int                                  // its estimated prompt tokens
	callSpent      *spentUsage                          // what the attempts of it that did not hold used
	attemptUsage   *model.Usage                         // the usage of the attempt that held, apart from the attempts before it (metrics are per attempt)
	lastPrompt     int                                  // the prompt tokens of the last attempt, for the estimate's correction
	outSchema      map[string]json.RawMessage           // the outputSchema each outward tool listed, pinned for the turn (D71)
	lg             *loopGuard                           // the failures of the run's tools, rebuilt from the stored thread (D152)
	openWorld      map[string]bool                      // gateway tool -> the gateway lists it with openWorldHint true
	memberText     map[string]bool                      // gateway tool -> its input schema names idp-member-text somewhere: every string of a call of it is checked (D150, D170)
	dropped        map[string]string                    // assistant message id -> why its reasoning was not kept in this run (D174)
	reasoningAdded int                                  // bytes of reasoning kept in this run, for the thread's cap
	gapNoted       bool                                 // idp.host/reasoning.unavailable was written in this run
	learnedThinks  map[string]bool                      // candidates that refused a request as one that thinks (D198)
	endText        string                               // the words a dead-ended run ends with, said in an earlier message (D174)
	extraRaw       float64                              // the raw estimate of the reasoning the request in flight carries (D174, D332)
	items          map[string]heldItems                 // assistant message id -> the provider's reasoning items for it, of this claim (D332)
	itemBytes      int                                  // the bytes of them, for the claim's cap
	itemsOff       map[string]bool                      // the candidates that refused a request with items: they are sent no more of them
	mtRefused      map[string]refusal                   // the calls of a step that were refused before they were written (D237): by id, and why
	mtRedacted     map[string]int                       // the calls whose text the release's redactions changed: by id, how many things (D241)
	img            *imageRun                            // the images of this claim (D202)
	resumed        bool                                 // the run had taken steps before this claim: image.shown says so
	imageHints     []imageHint                          // where this step's messages have the lines that stand for the images of earlier messages (D342)
	lastImages     *imageUsage                          // what the request that was answered carried of images, for the usage event
	flow           flowState                            // whether the run has read internal data, and what follows (D347)
	answered       bool                                 // the run has its answer and turned back for a message that waits; the step that gets it has not started (D403)
}

// imageUsage is what is recorded of a request with images in place of the correction of D52 (D206): the estimate of the images and what the
// provider's count leaves over once the text's estimate and the images' are taken from it.
type imageUsage struct{ tokens, residual int }

// ctxLock is a mutex whose wait ends with a context: a call that is cancelled or past its deadline does not stay queued behind a renewal that
// may take half a minute. The zero value is ready.
type ctxLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *ctxLock) init() { l.once.Do(func() { l.ch = make(chan struct{}, 1) }) }

func (l *ctxLock) lock(ctx context.Context) error {
	l.init()
	select {
	case l.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *ctxLock) unlock() { <-l.ch }

// Formats a gateway tool's input schema gives a property that takes a member's file (D37): the model writes
// attachment:N or output there, and the HOST puts the run's ticket in its place just before the call.
const (
	fileAttachment = "idp-attachment"
	fileDelivery   = "idp-delivery"
)

var attachmentRE = regexp.MustCompile(`^attachment:([1-9][0-9]?)$`)

// guardBlock ends a model call whose output the guard refused.
type guardBlock struct {
	rule   string
	detail string
}

func (g *guardBlock) Error() string { return "output guard: " + g.rule }

func (t *turn) guardMetric(kind, outcome string) {
	if t.h.Metrics != nil {
		t.h.Metrics.Guard(kind, outcome)
	}
}

// Run executes one claim to its next resting state. It returns run.ErrFenced when the claim was
// lost; any other error means the run was finished as failed (or the failure could not be stored).
func (h *Harness) Run(ctx context.Context, c *run.Claim) (err error) {
	h.defaults()
	var t *turn
	defer func() {
		// D141: a panic of this turn ends this run, as an internal error, and never the process: the step that was open is finished with the usage known
		// (estimated when the call was cut), and the stack is logged
		if r := recover(); r != nil {
			h.Log.Error("run panicked", "run", c.RunID, "tenant", c.TenantID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = h.abortTurn(c, t, fmt.Sprint(r))
		}
	}()
	rc, err := h.Store.Context(ctx, c)
	if err != nil {
		if errors.Is(err, run.ErrFenced) {
			return err
		}
		return h.fail(ctx, c, run.FailReleaseGone, "the run's release cannot be loaded: "+err.Error())
	}
	ctx, endTurn := h.startTurn(ctx, rc) // D57
	defer func() { endTurn(err) }()
	if run.Overdue(rc.Run.DeadlineAt, h.Now()) {
		// D35: a run claimed after its deadline does nothing more, not even a call its owner confirmed
		return h.fail(ctx, c, run.FailTimeout, timeoutMessage)
	}
	t = &turn{h: h, ctx: ctx, claim: c, rc: rc, def: rc.Release.Effective(), messages: rc.Messages, stop: run.StopChan(ctx), frontend: map[string]bool{}, visible: map[string]bool{}, external: map[string]bool{}, marked: map[string]bool{}, gatewayExt: map[string]bool{}, repeatable: map[string]bool{}, readOnly: map[string]bool{}, openWorld: map[string]bool{}, memberText: map[string]bool{},
		subagents: map[string]agent.EmbeddedSubagent{}, resources: rc.Release.OnDemandResources()}
	t.resumed = rc.Run.StepCount > 0
	t.flow.gw = h.Gateways[t.def.Tools.Gateway] // (before the tools of a run that gets none are taken away: the calls it sent earlier are still judged)
	callerTools := rc.Run.Input.ToolExecution == run.ToolExecutionCaller
	t.def.Limits.MaxSteps = model.StepLimit(h.ProviderSettings, &t.def, callerTools) // one step where the run gets no tool, or only the caller's (D400: the API asks the same function)
	if t.noTools() {
		if t.def.Output == nil && (len(t.def.Tools.Allow) > 0 || len(t.def.Context.Tools) > 0 || len(rc.Release.Subagents) > 0 || len(rc.Run.Input.Tools) > 0 || len(t.resources) > 0) {
			// D192: the release was compiled when its candidates could think beside tools, and one no longer can: its tools are withheld, and the run says so
			cand := model.ThinkingBlocksTools(h.ProviderSettings, t.def.Model)
			if err := h.Store.AppendEvents(ctx, c, []agui.Event{agui.Custom(agui.CustomReasoningToolsWithheld, map[string]any{"candidate": cand, "effort": t.def.Model.Effort})}); err != nil {
				return err
			}
		}
		// D132: an agent whose answer is structured output, or that thinks (an effort other than off), gets no tool by any path: no gateway tool, no frontend tool, no knowledge tool, no
		// sub-agent, no skill resource, and one model step (the attempts at a valid answer are within the step)
		t.def.Tools = agent.ToolPolicy{Allow: []string{}}
		t.def.Context.Tools = nil
		t.resources = nil
	} else if callerTools {
		// ADR-0001 D19: the caller executes every tool. No gateway tools are offered (the release's
		// and its skills' alike), no sub-agents and no resources, and the run is one model call: a
		// final answer, or proposals the caller executes and answers in its next run.
		t.def.Tools = agent.ToolPolicy{Allow: []string{}}
		t.resources = nil
	} else if rc.Run.Depth < t.def.Limits.MaxSubagentDepth {
		for _, sub := range rc.Release.Subagents {
			t.subagents[agent.SubagentToolName(sub.Name)] = sub
		}
	}
	if m := rc.Run.Input.MaxOutputTokens; m > 0 && (t.def.Model.MaxOutputTokens == 0 || m < t.def.Model.MaxOutputTokens) {
		t.def.Model.MaxOutputTokens = m
	}
	t.flagged = map[string]bool{}
	t.limits = h.limitsFor(t.def)
	defer t.watch()()
	out, err := guard.NewOutput(rc.BlockedPatterns, t.def.Guards.Output.Patterns, t.def.Guards.Output.Redact)
	if err != nil {
		return h.fail(ctx, c, run.FailInternal, "output guard: "+err.Error())
	}
	t.output = out
	for _, ft := range rc.Run.Input.Tools {
		if !t.noTools() {
			t.frontend[ft.Name] = true
		}
	}
	// a previous turn's confirmations
	for _, tc := range rc.ToolCalls {
		if tc.State == run.CallPendingConfirmation {
			return h.Store.Finish(ctx, c, run.StatusAwaitingInput, "", "", nil) // nothing changed; keep waiting
		}
	}
	perr := t.proceed()
	var pe *panicError
	if errors.As(perr, &pe) { // a goroutine of the turn panicked
		return h.abortTurn(c, t, pe.what)
	}
	return t.settle(perr)
}

// abortTurn fails a run whose turn panicked, under a context of its own (the run's may be the one that ended).
func (h *Harness) abortTurn(c *run.Claim, t *turn, why string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if t != nil && t.openStep != nil {
		st := *t.openStep // the call returned and the step was not finished yet: its usage is real
		st.ErrorCode = "panic"
		_ = h.Store.FinishStep(ctx, c, st, nil)
	} else if t != nil && t.inCall && t.step > 0 {
		st := run.Step{Step: t.step, Provider: t.def.Model.Provider, Model: t.def.Model.Model, ErrorCode: "panic", UsageEstimated: true,
			PromptTokens: t.callPrompt, CompletionTokens: 0}
		if t.callSpent != nil {
			st.PromptTokens += t.callSpent.PromptTokens
			st.CompletionTokens += t.callSpent.CompletionTokens
		}
		_ = h.Store.FinishStep(ctx, c, st, nil)
	}
	return h.fail(ctx, c, run.FailInternal, "the run stopped on an internal error")
}

// proceed prepares the tools, resolves the decided calls and runs the loop.
func (t *turn) proceed() error {
	if t.stopping() {
		return errStopped // boundary 1 (D47): nothing has been done yet
	}
	if err := t.flowLoad(); err != nil {
		return err // D353: a run whose mark cannot be read does nothing
	}
	if err := t.prepareTools(); err != nil {
		return err
	}
	if err := t.flowStarted(); err != nil {
		return err
	}
	t.loopRebuild() // D152
	if rest, err := t.repairLastTurn(); err != nil || rest != "" {
		return err
	}
	if err := t.resolveDecided(); err != nil {
		return err
	}
	if t.waiting {
		return t.h.Store.Finish(t.ctx, t.claim, run.StatusAwaitingSubagent, "", "", nil)
	}
	return t.loop()
}

// repairLastTurn handles data written before D47, in which a step could stop half written (D47). The thread ends with an
// assistant message that has tool calls, followed by the tool messages that were written. Two things can be missing:
//  1. the records of its calls (the message and the records were two transactions): they are created as not started and the
//     calls are classified and run as dispatch would have run them. Nothing of them was sent anywhere, so running them is
//     not a repetition. Their TOOL_CALL events were written with the message and are not written again.
//  2. the tool message of a call that is finished (finished_at set) in a final state (DONE, FAILED, DENIED, REJECTED,
//     EXPIRED; its state and its message were two transactions): the message is appended from the result stored with the call, so that the next
//     model request is not refused for a tool call without its answer. A call recorded as DENIED, REJECTED or EXPIRED
//     that is not finished yet was never answered: resolveDecided answers it, so it is not repaired here too.
//
// It returns the status the run was left in, "" to go on.
func (t *turn) repairLastTurn() (string, error) {
	// the assistant message is the last one that is not a tool message
	i := len(t.messages) - 1
	for i >= 0 && t.messages[i].Role == agui.RoleTool {
		i--
	}
	if i < 0 || t.messages[i].Role != agui.RoleAssistant || len(t.messages[i].ToolCalls) == 0 {
		return "", nil
	}
	msg := t.messages[i]
	answered := map[string]bool{}
	for _, m := range t.messages[i+1:] {
		answered[m.ToolCallID] = true
	}
	records := map[string]run.ToolCall{}
	for _, tc := range t.rc.LastCalls {
		if tc.MessageID == msg.ID {
			records[tc.ID] = tc
		}
	}
	var missing []agui.ToolCall
	for _, call := range msg.ToolCalls {
		tc, ok := records[call.ID]
		switch {
		case !ok && !answered[call.ID]:
			// D47-14: a call that already has its tool message is not a half-written step. In caller mode the thread is
			// the caller's own history (it ran the tool and answered it in this request): HOST never recorded that call in
			// this run and must not create it again or run it.
			missing = append(missing, call)
		case !answered[call.ID] && finalState(tc.State) && !tc.FinishedAt.IsZero():
			content := tc.Result
			answer := agui.Message{ID: t.toolMessageID(tc.ID), Role: agui.RoleTool, ToolCallID: tc.ID, Content: content}
			if tc.IsError {
				answer.Error = "the call did not succeed"
				if answer.Content == "" {
					answer.Content = "error: " + answer.Error
				}
			}
			t.h.Log.Warn("a finished tool call had no tool message; it is written from the stored result", "run", t.claim.RunID, "toolCall", tc.ID, "state", tc.State)
			if err := t.h.Store.AppendMessages(t.ctx, t.claim, []agui.Message{answer}, []agui.Event{agui.ToolCallResult(answer.ID, tc.ID, answer.Content)}); err != nil {
				return "", err
			}
			t.messages = append(t.messages, answer)
		}
	}
	if len(missing) == 0 {
		return "", nil
	}
	msg.ToolCalls = missing
	t.step = t.rc.Run.StepCount
	recs, events, interrupts := t.classify(t.step, msg)
	t.h.Log.Warn("the last assistant message had tool calls without records; they are created and run", "run", t.claim.RunID, "calls", len(recs))
	if err := t.h.Store.RecordToolCalls(t.ctx, t.claim, recs, events); err != nil {
		return "", err
	}
	return t.dispatch(recs, interrupts)
}

// finalState: the states a tool call ends in, after which its tool message is due (D47).
func finalState(state string) bool {
	switch state {
	case run.CallDone, run.CallFailed, run.CallDenied, run.CallRejected, run.CallExpired:
		return true
	}
	return false
}

const timeoutMessage = "the run exceeded its time limit"

// Why the calls of a run in progress were cut short (D46): the causes of t.callCtx.
var (
	errDeadline        = errors.New("the run's deadline passed")
	errCancelRequested = errors.New("the owner asked to cancel the run")
	// errInterrupted is what a step of the turn returns once it has recorded what it had to (the step's row, the call's
	// state) after t.callCtx ended; settle turns it into the end of the run.
	errInterrupted = errors.New("a call in progress was cut short")
	// errStopped is what a step returns when the worker was told to stop and it reached a boundary at which nothing is
	// half done (D47); settle hands the run over.
	errStopped = errors.New("the worker was told to stop")
)

// stopping reports whether the worker was told to stop (D47): nothing new may be started, what is in progress finishes.
func (t *turn) stopping() bool {
	select {
	case <-t.stop:
		return true
	default:
		return false
	}
}

// watch gives the turn its call context and returns the function that stops watching (D46). The context ends at the
// run's deadline (D35: a run that exceeded its time limit does nothing more, so nothing in progress may go on) and when
// the store says the owner asked to cancel: the store is asked every CancelPoll, because the worker's heartbeat comes
// only every third of the lease (10 s by default) and a cancel should be seen within about a second. A claim the store
// no longer honours ends it too: the next write would be refused anyway.
func (t *turn) watch() func() {
	t.callCtx, t.stopCalls = context.WithCancelCause(t.ctx)
	if t.h.Tracer != nil {
		t.callCtx = observability.WithToolTrace(t.callCtx, t.toolTrace()) // D57: the gateway client starts a span per tools/call
	}
	done := make(chan struct{})
	var timer *time.Timer
	if d := t.rc.Run.DeadlineAt; !d.IsZero() {
		timer = time.AfterFunc(d.Sub(t.h.Now()), func() { t.stopCalls(errDeadline) })
	}
	go func() {
		defer func() { // D141: the cancel watcher dying is logged and never takes the process down
			if r := recover(); r != nil {
				t.h.Log.Error("cancel watcher panicked", "run", t.claim.RunID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			}
		}()
		t.h.hook("watcher")
		tick := time.NewTicker(t.h.CancelPoll)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.callCtx.Done():
				return
			case <-tick.C:
				switch requested, err := t.h.Store.CancelRequested(t.ctx, t.claim); {
				case errors.Is(err, run.ErrFenced):
					t.stopCalls(run.ErrFenced)
				case err != nil:
					t.h.Log.Warn("cancel check failed", "run", t.claim.RunID, "error", err)
				case requested:
					t.stopCalls(errCancelRequested)
				}
			}
		}
	}()
	return func() {
		close(done)
		if timer != nil {
			timer.Stop()
		}
		t.stopCalls(nil)
	}
}

// settle ends the run as the cause of an interrupted call says: failed RUN_TIMEOUT as the deadline check of the loop does
// (D35), canceled as the check at the start of a step does, and for a lost claim or a stopped worker nothing more
// is written (run.ErrFenced, as before). An error of the store that every claim would meet again ends the run too (D325).
func (t *turn) settle(err error) error {
	if errors.Is(err, errStopped) {
		// D47: the turn stopped at a boundary and everything it stored is consistent; the claim is given up so that the next
		// worker takes the run at once. Past the grace period t.ctx is gone and the lease runs out as after a crash.
		if t.ctx.Err() != nil {
			return run.ErrFenced
		}
		if rerr := t.h.Store.Release(t.ctx, t.claim); rerr != nil {
			return rerr
		}
		t.h.Log.Info("run handed over: the worker was told to stop", "run", t.claim.RunID)
		return nil
	}
	if errors.Is(err, run.ErrCallIDRepeated) {
		// D325: the next claim would fail the same way, after another model call: the run ends here (any other error of the store is left to the next claim)
		t.h.Log.Error("a tool call could not be recorded: its id is in use in the run", "run", t.claim.RunID, "error", err)
		return t.h.fail(t.ctx, t.claim, run.FailInternal, "a tool call could not be recorded: its id is already in use in this run")
	}
	if !errors.Is(err, errInterrupted) {
		return err
	}
	switch cause := context.Cause(t.callCtx); {
	case errors.Is(cause, errDeadline):
		return t.h.fail(t.ctx, t.claim, run.FailTimeout, timeoutMessage)
	case errors.Is(cause, errCancelRequested):
		return t.canceled()
	}
	return run.ErrFenced
}

// ours reports whether the call context ended because of the deadline or a cancel, as opposed to the claim being lost
// or the worker stopping: only then is there something to record, and the store still honours the claim.
func (t *turn) ours() bool {
	cause := context.Cause(t.callCtx)
	return errors.Is(cause, errDeadline) || errors.Is(cause, errCancelRequested)
}

// processorFailed ends a step whose answer the output processor could not deliver: no event of it is written and no assistant message is stored.
func (t *turn) processorFailed(st run.Step, perr error) error {
	h := t.h
	if errors.Is(perr, run.ErrFenced) {
		t.recordSpentStep(st)
		return run.ErrFenced
	}
	if errors.Is(perr, errInterrupted) || t.callCtx.Err() != nil {
		st.ErrorCode = t.interruptCode()
		if t.ours() {
			_ = h.Store.FinishStep(t.ctx, t.claim, st, nil)
		} else {
			t.recordSpentStep(st)
		}
		return t.settle(errInterrupted)
	}
	_ = h.Store.FinishStep(t.ctx, t.claim, st, nil)
	if code, message, ok := surfaceFailureOf(perr); ok && t.surface != nil {
		return h.fail(t.ctx, t.claim, code, message)
	}
	return h.fail(t.ctx, t.claim, run.FailInternal, "the output processor failed")
}

// interruptCode is the error code of the step a call cut short ends (D46): deadline or canceled.
func (t *turn) interruptCode() string {
	if errors.Is(context.Cause(t.callCtx), errDeadline) {
		return "deadline"
	}
	return "canceled"
}

// interruptedCall records the tool call that was running when t.callCtx ended as FAILED with a message that says it was
// interrupted (D46): the thread keeps the assistant message's tool calls answered, so that a later run on it is not
// refused by the provider, and whoever reads the call knows the gateway may or may not have done it. It always returns
// errInterrupted; tc is nil for a call that has no record (listing the tools, renewing a credential).
func (t *turn) interruptedCall(tc *run.ToolCall) error {
	if tc != nil && t.ours() {
		reason := t.interruptCode() // deadline | canceled
		if m, ok := t.h.Metrics.(interruptionMetrics); ok {
			m.ToolInterrupted(false, reason)
		}
		if err := t.answerWith(*tc, run.CallFailed, "", "interrupted: "+t.interruptReason()+" while this call was running; the tool may or may not have completed it",
			t.interruptedEvent(*tc, false, reason)); err != nil {
			return err
		}
	}
	return errInterrupted
}

func (t *turn) interruptReason() string {
	if errors.Is(context.Cause(t.callCtx), errDeadline) {
		return "the run's time limit passed"
	}
	return "the owner canceled the run"
}

func (h *Harness) fail(ctx context.Context, c *run.Claim, code, msg string) error {
	if h.Metrics != nil {
		h.Metrics.RunFinished(run.StatusFailed)
	}
	if err := h.Store.Finish(ctx, c, run.StatusFailed, code, msg, []agui.Event{agui.RunError(msg, code)}); err != nil {
		return err
	}
	return &run.Failure{Code: code, Message: msg}
}

// listGatewayTools is the gateway's catalogue as it is listed to the run's caller now; a failure has ended the run (or is errInterrupted).
func (t *turn) listGatewayTools(gw *Gateway) ([]mcpclient.Tool, error) {
	h := t.h
	bearer, err := t.gatewayBearer()
	if err != nil {
		return nil, t.credentialFailure(nil, err)
	}
	lctx, cancel := context.WithTimeout(t.callCtx, h.ToolTimeout)
	tools, err := gw.Client.ListTools(lctx, gw.Endpoint, bearer)
	cancel()
	if err != nil && t.callCtx.Err() != nil {
		return nil, errInterrupted
	}
	if mcpclient.Unauthorized(err) { // D38: renewed once; a credential the gateway still refuses ends the run
		if bearer, err = t.refusedBearer(bearer); err != nil {
			return nil, t.credentialFailure(nil, err)
		}
		lctx, cancel := context.WithTimeout(t.callCtx, h.ToolTimeout)
		tools, err = gw.Client.ListTools(lctx, gw.Endpoint, bearer)
		cancel()
		if err != nil && t.callCtx.Err() != nil {
			return nil, errInterrupted
		}
		if mcpclient.Unauthorized(err) {
			return nil, t.credentialFailure(nil, refusedCredential())
		}
	}
	if err != nil {
		return nil, h.fail(t.ctx, t.claim, run.FailGateway, "tools/list failed: "+sanitize(err))
	}
	return tools, nil
}

// prepareTools resolves the gateway credential and the tool catalog the model may use.
func (t *turn) prepareTools() error {
	h := t.h
	if err := t.setupKnowledge(); err != nil {
		return err
	}
	if decl := t.surfaceDecl(); decl != nil {
		return t.prepareSurface(decl) // D301: the data tools are the HOST's: nothing is planned, shown or offered
	}
	if len(t.def.Tools.Allow) > 0 {
		gw := h.Gateways[t.def.Tools.Gateway]
		if gw == nil {
			return h.fail(t.ctx, t.claim, run.FailGateway, "gateway "+t.def.Tools.Gateway+" is not configured")
		}
		t.gateway = gw
		tools, err := t.listGatewayTools(gw)
		if err != nil {
			return err
		}
		t.planDeliveries(gw, tools) // D268: the delivery service's own tools, and the staging tools that may be offered
		for _, tool := range tools {
			if !t.def.Tools.Allows(tool.Name) {
				continue
			}
			if t.serviceOnly[tool.Name] {
				continue // D268: the commit and discard tools are the HOST's: no model is offered them, whatever the release allows
			}
			if props := fileProperties(tool.InputSchema); hasFormat(props, fileDelivery) && (t.stageSvc[tool.Name] == nil || tool.Annotations.ReadOnlyHint) {
				// a tool that takes a file to deliver and is not a staging tool of a ready service (or says it only reads, which would put it in a parallel group)
				// is not offered, whether or not the gateway has a delivery service: the write ticket goes to the commit tool and to nothing else (D288)
				h.warnDropped(gw, tool.Name)
				t.deliveryEvent("tool_dropped", "")
				t.heldBack[tool.Name] = true // a call of it is answered plainly, not as a tool that does not exist (D290)
				continue
			}
			if agent.Reserved(tool.Name) {
				h.Log.Warn("gateway tool uses a reserved prefix and is ignored", "tool", tool.Name)
				continue
			}
			t.visible[tool.Name] = true
			if byPattern := agent.MatchesTool(gw.ExternalTools, tool.Name); byPattern || tool.External {
				t.external[tool.Name] = true
				t.marked[tool.Name] = tool.External && !byPattern
				t.gatewayExt[tool.Name] = tool.External
				if len(tool.OutputSchema) > 0 {
					if t.outSchema == nil {
						t.outSchema = map[string]json.RawMessage{}
					}
					t.outSchema[tool.Name] = tool.OutputSchema
				}
			}
			if tool.SafeToRepeat() {
				t.repeatable[tool.Name] = true
			}
			if tool.Annotations.OpenWorldHint {
				t.openWorld[tool.Name] = true
			}
			if memberTextTool(tool.InputSchema) {
				t.memberText[tool.Name] = true
			}
			if tool.Annotations.ReadOnlyHint {
				t.readOnly[tool.Name] = true // D53: only the gateway's read-only statement, not idempotent
			}
			if nm, ok := fileNameMarker(tool.InputSchema); ok {
				if t.nameMarks == nil {
					t.nameMarks = map[string]nameMarker{}
				}
				t.nameMarks[tool.Name] = nm
			}
			if props := fileProperties(tool.InputSchema); len(props) > 0 {
				if t.fileProps == nil {
					t.fileProps = map[string]map[string]string{}
				}
				t.fileProps[tool.Name] = props
			}
			desc := tool.Description
			if desc == "" {
				desc = tool.Title
			}
			if !t.mayOffer(tool.Name) {
				continue // D148: a run that cannot deliver a file is not offered a tool that delivers one; a call of it is refused with what to do instead
			}
			t.tools = append(t.tools, model.ToolSpec{Name: tool.Name, Description: desc, Parameters: tool.InputSchema})
		}
	}
	for _, ft := range t.rc.Run.Input.Tools {
		if t.noTools() {
			break // D132
		}
		if t.visible[ft.Name] || agent.Reserved(ft.Name) {
			h.Log.Warn("frontend tool shadows a gateway or HOST tool and is ignored", "tool", ft.Name)
			delete(t.frontend, ft.Name)
			continue
		}
		t.tools = append(t.tools, model.ToolSpec{Name: ft.Name, Description: ft.Description, Parameters: ft.Parameters})
	}
	// HOST tools (D22, D23): sub-agents and on-demand skill resources, in release order
	for _, ref := range t.rc.Release.Definition.Subagents {
		if t.noTools() {
			break // D132
		}
		name := agent.SubagentToolName(ref.Name)
		if _, ok := t.subagents[name]; !ok {
			continue
		}
		parameters := textBriefParameters
		if ref.Brief == agent.BriefStructured {
			parameters = briefParameters // D421
		}
		t.tools = append(t.tools, model.ToolSpec{Name: name, Description: ref.Description, Parameters: json.RawMessage(parameters)})
	}
	if len(t.resources) > 0 {
		var names []string
		for _, s := range t.rc.Release.Skills {
			for _, r := range s.Definition.Resources {
				if r.OnDemand {
					names = append(names, s.Name+"/"+r.Name)
				}
			}
		}
		t.tools = append(t.tools, model.ToolSpec{Name: agent.ResourceReadTool, Description: "Read a reference document published with one of your skills. Available: " + strings.Join(names, ", ") + ".",
			Parameters: json.RawMessage(`{"type":"object","properties":{"skill":{"type":"string"},"name":{"type":"string"}},"required":["skill","name"],"additionalProperties":false}`)})
	}
	// D65: the HOST's knowledge tools, when the release turns them on
	for _, name := range t.knowledgeEnabled() {
		t.tools = append(t.tools, knowledgeSpecs[name])
	}
	return nil
}

// fileProperties returns the top-level properties of a tool's input schema that take a member's file.
func hasFormat(props map[string]string, format string) bool {
	for _, f := range props {
		if f == format {
			return true
		}
	}
	return false
}

func fileProperties(schema json.RawMessage) map[string]string {
	var s struct {
		Properties map[string]struct {
			Format string `json:"format"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	var out map[string]string
	for name, p := range s.Properties {
		if p.Format == fileAttachment || p.Format == fileDelivery {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = p.Format
		}
	}
	return out
}

// fileArguments puts the run's tickets in place of attachment:N and output in a file-taking call's arguments (D37). It
// returns the arguments to send, whether the call delivers a file, and a message for the model when the call cannot be
// made. The recorded call, the confirmation and the event log keep what the model wrote.
func (t *turn) fileArguments(tc run.ToolCall) (json.RawMessage, bool, string, error) {
	if r := t.memberTextRefusal(tc); r != "" {
		return nil, false, r, nil // D150: nothing is rewritten; the call is not made
	}
	if !t.mayOffer(tc.Tool) {
		return nil, false, refusalCannotDeliver, nil // D148: also when the call left the target out
	}
	props := t.fileProps[tc.Tool]
	if len(props) == 0 {
		return json.RawMessage(tc.Arguments), false, "", nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		return json.RawMessage(tc.Arguments), false, "", nil // the gateway reports malformed arguments
	}
	in := t.rc.Run.Input
	delivers := false
	for name, format := range props {
		raw, ok := args[name]
		if !ok {
			continue
		}
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return nil, false, name + " must be a string", nil
		}
		if err := t.loadTickets(); err != nil {
			return nil, false, "", err
		}
		var ticket string
		switch format {
		case fileAttachment:
			m := attachmentRE.FindStringSubmatch(v)
			if m == nil {
				return nil, false, fmt.Sprintf("%s must be attachment:N, one of the files attached to this request (%d attached)", name, len(in.Attachments)), nil
			}
			n, _ := strconv.Atoi(m[1])
			if n > len(in.Attachments) || t.tickets == nil || n > len(t.tickets.Read) {
				return nil, false, fmt.Sprintf("there is no %s: %d files are attached to this request", v, len(in.Attachments)), nil
			}
			ticket = t.tickets.Read[n-1]
		case fileDelivery:
			if v != "output" {
				return nil, false, name + " must be output", nil
			}
			if !in.Delivery || t.tickets == nil || t.tickets.Write == "" {
				return nil, false, "files cannot be delivered from this request", nil
			}
			if t.stageSvc[tc.Tool] == nil {
				return nil, false, "this tool is not available to this run", nil // D288: no other tool is given a write ticket, with a delivery service or without
			}
			ticket, delivers = "output", true // D268: a staging tool is given no ticket: the commit tool gets it, after the check
		}
		args[name], _ = json.Marshal(ticket)
	}
	out, err := json.Marshal(args)
	return out, delivers, "", err
}

// loadTickets loads the run's file tickets once, when the run has files to attach or deliver, or earlier images to show.
func (t *turn) loadTickets() error {
	in := t.rc.Run.Input
	if t.tickets == nil && (len(in.Attachments) > 0 || len(in.EarlierImages) > 0 || in.Delivery) {
		tk, err := t.h.Store.FileTickets(t.ctx, t.claim)
		if err != nil {
			return err
		}
		if tk == nil {
			tk = &run.FileTickets{}
		}
		t.tickets = tk
	}
	return nil
}

// delivered reads what a delivering call returned (structuredContent.deliveredFile) as the file.delivered event.
func delivered(tc run.ToolCall, res *mcpclient.CallResult) (agui.Event, bool) {
	var s struct {
		File *struct {
			Ref       string `json:"ref"`
			Name      string `json:"name"`
			MediaType string `json:"mediaType"`
			Size      int64  `json:"size"`
			SHA256    string `json:"sha256"`
		} `json:"deliveredFile"`
	}
	if json.Unmarshal(res.StructuredContent, &s) != nil || s.File == nil || s.File.Ref == "" {
		return agui.Event{}, false
	}
	f := s.File
	return agui.Custom(agui.CustomFileDelivered, map[string]any{"toolCallId": tc.ID, "ref": f.Ref, "name": f.Name, "mediaType": f.MediaType, "size": f.Size, "sha256": f.SHA256}), true
}

// renewBudget is how long one renewal of a credential that a tree shares may take, waiting for the run that holds the lease included: the
// lease (16 s), the longest call to the authorization server (15 s) and a second. A run that waits behind a holder that crashed can thus take
// the lease over when it runs out and still make its own call.
const renewBudget = 32 * time.Second

// boundedRefresh gives the call to the authorization server its own limit, apart from the time a renewal may wait.
func boundedRefresh(f func(ctx context.Context, refreshToken string) (*credential.Token, error)) func(ctx context.Context, refreshToken string) (*credential.Token, error) {
	return func(ctx context.Context, rt string) (*credential.Token, error) {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return f(c, rt)
	}
}

// credentialRenewer is what a store adds to Store to renew the credential that the runs of a tree share (D76); a store without it keeps
// the older way, where each run renews and saves its own.
type credentialRenewer interface {
	RenewRunCredential(ctx context.Context, c *run.Claim, seen *credential.Token, force bool, renew func(ctx context.Context, refreshToken string) (*credential.Token, error)) (*credential.Token, error)
}

// gatewayBearer returns the bearer for the gateway (D38): the static one, or the run's delegated credential, renewed with
// its refresh token when it expires within credentialLeeway. A credential that has expired and cannot be renewed, or a
// session that has ended, is a *run.Failure: the run ends with it.
func (t *turn) gatewayBearer() (string, error) { return t.bearerFor(false, "") }

// refusedBearer is the bearer to use after the gateway refused the token `refused` (D38): the credential is renewed. D53:
// the calls of a group may all be refused with the same token; the first one that gets here renews, and the others find the
// credential already different from the one they were refused with and use the renewed one, so the authorization server
// is asked once and no call renews a credential a sibling has just obtained.
func (t *turn) refusedBearer(refused string) (string, error) { return t.bearerFor(true, refused) }

func (t *turn) bearerFor(force bool, refused string) (string, error) {
	gw, h := t.gateway, t.h
	if gw.StaticBearer != "" {
		return gw.StaticBearer, nil
	}
	if err := t.credMu.lock(t.callCtx); err != nil {
		return "", errInterrupted
	}
	defer t.credMu.unlock()
	if t.credErr != nil {
		return "", t.credErr
	}
	renewer, hasRenewer := h.Store.(credentialRenewer)
	if t.cred == nil || (hasRenewer && t.cred.Shared) {
		// a credential that is the root's (D76) is read again before every call: a root that ended or was canceled has cleared it, and a
		// sub-agent must not go on with the token it read earlier; one renewed by another run of the tree is taken
		tok, err := h.Store.RunCredential(t.ctx, t.claim)
		if err != nil {
			var f *run.Failure
			if errors.As(err, &f) && t.cred != nil {
				t.credErr = f // the holder's credential is gone: the same answer for every later call of the turn
			}
			return "", err
		}
		t.cred = tok
	}
	if force && t.cred.AccessToken != refused {
		return t.cred.AccessToken, nil // renewed meanwhile by a call that was refused with the same token (D53)
	}
	now := h.Now()
	valid := t.cred.ExpiresAt.IsZero() || now.Before(t.cred.ExpiresAt)
	if !force && (t.cred.ExpiresAt.IsZero() || t.cred.ExpiresAt.Sub(now) > credentialLeeway) {
		return t.cred.AccessToken, nil
	}
	if gw.Refresh == nil || t.cred.RefreshToken == "" {
		if valid && !force {
			return t.cred.AccessToken, nil
		}
		t.credErr = &run.Failure{Code: run.FailCredential, Message: "the delegated credential expired at " + t.cred.ExpiresAt.UTC().Format(time.RFC3339) +
			" and cannot be renewed: send the request again"}
		return "", t.credErr
	}
	var tok *credential.Token
	var err error
	// the whole renewal, waiting for a holder included, may take the lease and the longest call (renewBudget); the call itself is bounded apart
	rctx, cancel := context.WithTimeout(t.callCtx, renewBudget)
	if hasRenewer {
		// D76: one run of the tree renews at a time, under a lease on the holder's row, with nothing locked across the call to the
		// authorization server; the others use what it stored
		tok, err = renewer.RenewRunCredential(rctx, t.claim, t.cred, force, boundedRefresh(gw.Refresh))
	} else {
		tok, err = boundedRefresh(gw.Refresh)(rctx, t.cred.RefreshToken)
	}
	cancel()
	if err != nil && t.callCtx.Err() != nil {
		return "", errInterrupted
	}
	if errors.Is(err, run.ErrFenced) {
		return "", err
	}
	if f := new(run.Failure); errors.As(err, &f) {
		t.credErr = f
		return "", f
	}
	if err != nil {
		if errors.Is(err, credential.ErrSessionEnded) {
			t.credErr = &run.Failure{Code: run.FailCredential, Message: "the user's session has ended (signed out, idle too long or at its maximum length), " +
				"so the run can no longer act for them: sign in and send the request again"}
			return "", t.credErr
		}
		if valid && !force { // the authorization server did not answer: the current credential still works for now
			h.Log.Warn("renewing the delegated credential failed", "run", t.claim.RunID, "error", err)
			return t.cred.AccessToken, nil
		}
		t.credErr = &run.Failure{Code: run.FailCredential, Message: "the delegated credential could not be renewed: " + sanitize(err)}
		return "", t.credErr
	}
	if !hasRenewer {
		if err := h.Store.SaveCredential(t.ctx, t.claim, tok); err != nil {
			return "", err
		}
	}
	tok.Shared = t.cred.Shared
	t.cred = tok
	return tok.AccessToken, nil
}

// toolCallError is what the model reads of a refused call: the JSON-RPC error and, when the gateway refused the
// arguments, its reason (for example a missing required property), so that the model can correct the call instead of
// repeating it. The run's file tickets never appear in it (D37).
func (t *turn) toolCallError(err error) string {
	msg := sanitize(err)
	var rpc *mcpclient.RPCError
	if errors.As(err, &rpc) {
		// the model reads the gateway's message (it is how it corrects a call); it is stored with the thread, which erasure purges (H6)
		words := rpc.Message
		if len(words) > 4096 { // D172: the gateway's words are theirs, and kept with the thread
			cut := 4096
			for cut > 0 && !utf8.RuneStart(words[cut]) {
				cut--
			}
			words = words[:cut] + "…"
		}
		msg = fmt.Sprintf("MCP error %d: %s", rpc.Code, words)
	}
	if errors.As(err, &rpc) && rpc.Code == -32602 && len(rpc.Data) > 0 {
		var d struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(rpc.Data, &d) == nil && strings.TrimSpace(d.Reason) != "" {
			r := strings.TrimSpace(d.Reason)
			if len(r) > 600 {
				cut := 600
				for cut > 0 && !utf8.RuneStart(r[cut]) {
					cut--
				}
				r = r[:cut] + "…"
			}
			msg += ": " + r
		}
	}
	return t.redactTickets(msg)
}

// redactTickets removes the run's file tickets from text the model will read.
func (t *turn) redactTickets(s string) string {
	if t.tickets == nil {
		return s
	}
	for _, tk := range slices.Concat(t.tickets.Read, t.tickets.View, t.tickets.Earlier, []string{t.tickets.Write}) {
		if tk != "" {
			s = strings.ReplaceAll(s, tk, "[file ticket]")
		}
	}
	return s
}

func refusedCredential() error {
	return &run.Failure{Code: run.FailCredential, Message: "the gateway refuses the run's delegated credential even after renewing it"}
}

// credentialFailure ends the run for a credential it cannot use (D38), answering the call it was about to make (if any)
// with the reason; an error that is not a *run.Failure is returned as it is.
func (t *turn) credentialFailure(tc *run.ToolCall, err error) error {
	var f *run.Failure
	if !errors.As(err, &f) {
		return err
	}
	if tc != nil {
		if aerr := t.answer(*tc, run.CallFailed, "", f.Message); aerr != nil {
			return aerr
		}
	}
	return t.h.fail(t.ctx, t.claim, f.Code, f.Message)
}

func sanitize(err error) string {
	if err == nil {
		return ""
	}
	var rpc *mcpclient.RPCError
	var he *mcpclient.HTTPError
	switch {
	case errors.As(err, &rpc):
		return rpc.Error() // H6: the code and the length of the gateway's message, not the message
	case errors.As(err, &he):
		return he.Error()
	}
	s := err.Error()
	if len(s) > 200 {
		cut := 200
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

// resolveDecided executes confirmed calls and answers rejected or expired ones.
func (t *turn) resolveDecided() error {
	calls := t.rc.ToolCalls
	if t.gateway != nil && t.gateway.parallelLimit() > 1 {
		calls = t.inCallOrder(calls) // D53: what is left of a step is answered in the order the model asked for it
	}
	for _, tc := range calls {
		switch tc.State {
		case run.CallConfirmed:
			if _, err := t.execute(tc); err != nil {
				return err
			}
		case run.CallExecuting:
			if err := t.resumeExecuting(tc); err != nil {
				return err
			}
		case run.CallDenied:
			// recorded as denied, and the worker stopped before it was answered (D47)
			reason := tc.Result
			if reason == "" {
				reason = "tool not available to this agent"
			}
			if err := t.answerDenied(tc, reason); err != nil {
				return err
			}
		case run.CallRejected, run.CallExpired:
			reason := "the user rejected this tool call"
			if tc.State == run.CallExpired {
				reason = "the confirmation request expired"
			}
			if err := t.answer(tc, tc.State, "", reason); err != nil {
				return err
			}
		case run.CallDelegated:
			if err := t.collect(tc); err != nil {
				return err
			}
		}
	}
	return nil
}

// collect answers a delegated call from its child run when that run has ended; otherwise the turn
// keeps waiting.
func (t *turn) collect(tc run.ToolCall) error {
	out, err := t.h.Store.ChildOutcome(t.ctx, t.claim, tc.ChildRunID)
	if err != nil {
		return err
	}
	if !run.Terminal(out.Status) {
		t.waiting = true
		return nil
	}
	name := strings.TrimPrefix(tc.Tool, agent.SubagentToolPrefix)
	errText := ""
	switch out.Status {
	case run.StatusCompleted:
		// D49: what the sub-agent found is a source of this run too, so that a number in this run's answer that came from the
		// sub-agent's text can be looked up here; the sub-agent's own list stays with its run
		if !t.structuredBrief(name) {
			return t.answerSourced(tc, run.CallDone, out.Output, "", out.Sources)
		}
	case run.StatusCanceled:
		errText = "sub-agent " + name + " was canceled"
	default:
		errText = fmt.Sprintf("sub-agent %s failed: %s: %s", name, out.FailureCode, out.FailureMessage)
	}
	if !t.structuredBrief(name) {
		return t.answer(tc, run.CallFailed, "", errText)
	}
	return t.answerBrief(tc, errText, out, false)
}

// answerBrief answers a call with a structured brief from how the sub-agent's run ended (D422): with what it said last, also when it failed or was cancelled half-way, the sources of it, and
// the HOST's note.
func (t *turn) answerBrief(tc run.ToolCall, errText string, out *run.ChildOutcome, remote bool) error {
	state := run.CallDone
	if errText != "" {
		state = run.CallFailed
	}
	return t.answerNote(tc, state, out.Output, errText, hostNote{advice: briefNote(out, remote)}, out.Sources)
}

// delegate creates the child run of a sub-agent call. The call rests as DELEGATED; a store refusal
// (quota, missing release) becomes the tool's error result and the model continues. A remote
// (A2A) agent is called synchronously instead: the answer is the tool result. marked says that the run had read internal data
// before this call: the task text may carry it, so the child starts marked (D352).
func (t *turn) delegate(tc run.ToolCall, marked bool) error {
	sub := t.subagents[tc.Tool]
	structured := t.structuredBrief(sub.Name)
	task, err := briefText(tc.Arguments, structured)
	if err != nil {
		return t.answer(tc, run.CallFailed, "", err.Error())
	}
	if sub.A2A != nil {
		if t.h.A2A == nil {
			return t.answer(tc, run.CallFailed, "", "remote agents are not enabled on this host")
		}
		if spent, err := t.h.Store.TreeSpent(t.ctx, t.claim, t.def.Limits.MaxTokensPerTree); err != nil {
			return err
		} else if spent { // D412 (for an agent of the tenant, CreateChildRun says so)
			return t.answer(tc, run.CallFailed, "", "delegation refused: "+run.TreeSpentRefusal)
		}
		if err := t.h.Store.UpdateToolCall(t.ctx, t.claim, tc.ID, run.CallExecuting, "", false, []agui.Event{agui.Custom(agui.CustomSubagentStarted, map[string]any{"toolCallId": tc.ID, "agent": sub.Name, "remote": sub.A2A.CardURL})}); err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(t.callCtx, a2a.Deadline(t.h.Now(), t.rc.Run.DeadlineAt))
		start := t.h.Now()
		res, err := t.h.A2A.Send(cctx, sub.A2A.CardURL, run.ChildRunID(t.rc.Run.ID, tc.ID), "m_"+tc.ID, task)
		cancel()
		if t.h.Metrics != nil {
			outcome := "ok"
			if err != nil {
				outcome = "error"
			}
			t.h.Metrics.ToolCall("a2a:"+sub.Name, outcome, t.h.Now().Sub(start))
		}
		if err != nil {
			if t.callCtx.Err() != nil {
				return t.interruptedCall(&tc)
			}
			if structured {
				return t.remoteFailed(tc, sub.Name, res, err)
			}
			return t.answerNote(tc, run.CallFailed, "", "remote agent "+sub.Name+": "+t.remoteText(sanitize(err)), hostNote{signal: signalRemote}, nil)
		}
		answer := t.remoteText(res.Text)
		if structured {
			return t.answerBrief(tc, "", &run.ChildOutcome{Status: run.StatusCompleted, Output: answer}, true)
		}
		return t.answer(tc, run.CallDone, answer, "")
	}
	if _, err := t.h.Store.CreateChildRun(t.ctx, t.claim, run.ChildRunInput{ToolCallID: tc.ID, Agent: sub, Input: task, Gateway: t.def.Tools.Gateway, ExternalTools: t.externalToolPatterns(),
		Traceparent: observability.Traceparent(t.ctx), InternalDataRead: marked, MaxTokensPerTree: t.def.Limits.MaxTokensPerTree}); err != nil { // D57: the child's turn continues from this turn's span
		if errors.Is(err, run.ErrFenced) || t.ctx.Err() != nil {
			return err
		}
		var ref *run.Refusal
		if errors.As(err, &ref) {
			return t.answer(tc, run.CallFailed, "", "delegation refused: "+ref.Message)
		}
		return err
	}
	t.waiting = true
	return nil
}

// remoteText is what a remote agent wrote, as this thread may hold it.
func (t *turn) remoteText(text string) string {
	if t.numbering() { // D72: a remote agent's numbers are not this thread's (a local sub-agent's are, and are not neutralised)
		return run.NeutraliseText(text, t.limits.ToolResultBytes)
	}
	return text
}

// remoteFailed answers a call with a structured brief whose remote agent did not complete the task (D422). The state and the error it gave are words of its own, so they come as the
// result, which is untrusted, and the error is the HOST's.
func (t *turn) remoteFailed(tc run.ToolCall, name string, res *a2a.Result, err error) error {
	out := &run.ChildOutcome{Status: run.StatusFailed}
	if res != nil {
		out.Output = t.remoteText(res.Text)
	}
	note := hostNote{advice: briefNote(out, true)}
	if out.Output == "" {
		out.Output = t.remoteText(sanitize(err))
	}
	return t.answerNote(tc, run.CallFailed, out.Output, "remote agent "+name+" did not complete the task", note, nil)
}

// readResource answers a resource__read call from the release's own content.
func (t *turn) readResource(tc run.ToolCall) error {
	state, result, errText := t.resourceResult(tc)
	return t.answer(tc, state, result, errText)
}

// resourceResult is what a resource__read call comes to; it reads the release only.
func (t *turn) resourceResult(tc run.ToolCall) (state, result, errText string) {
	var args struct {
		Skill string `json:"skill"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		return run.CallFailed, "", "skill and name are required"
	}
	r, ok := t.resources[args.Skill][args.Name]
	if !ok {
		return run.CallFailed, "", fmt.Sprintf("no on-demand resource %s/%s", args.Skill, args.Name)
	}
	return run.CallDone, r.Content, ""
}

// answer appends the tool message for a call and marks the call resolved.
func (t *turn) answer(tc run.ToolCall, state, result, errText string) error {
	return t.answerWith(tc, state, result, errText)
}

// answerWith is answer with events written in the same transaction as the call's new state.
func (t *turn) answerWith(tc run.ToolCall, state, result, errText string, events ...agui.Event) error {
	return t.answerSourced(tc, state, result, errText, nil, events...)
}

// answerSourced is answerWith that also records the sources the call's result carried (D49), in the same transaction.
func (t *turn) answerSourced(tc run.ToolCall, state, result, errText string, src *run.SourceBatch, events ...agui.Event) error {
	return t.answerNote(tc, state, result, errText, hostNote{}, src, events...)
}

// hostNote is what the HOST writes on a tool message besides the result (D156).
type hostNote struct{ signal, advice, kind string }

// toolMessage is the thread's message of a call's answer, stamped with the run that wrote it.
func (t *turn) toolMessage(tc run.ToolCall, result, errText string, n hostNote) agui.Message {
	return agui.Message{ID: t.toolMessageID(tc.ID), Role: agui.RoleTool, ToolCallID: tc.ID, Content: result, Error: errText,
		Host: &agui.HostMeta{Run: t.rc.Run.ID, Signal: n.signal, Advice: n.advice, AdviceKind: n.kind}}
}

// answerNote is answerSourced with the HOST's note on the message.
func (t *turn) answerNote(tc run.ToolCall, state, result, errText string, n hostNote, src *run.SourceBatch, events ...agui.Event) error {
	msg := t.toolMessage(tc, result, errText, n)
	content := result
	if errText != "" {
		if content == "" {
			content = "error: " + errText
		}
	}
	// D47: the call's final state and its tool message are one write
	if err := t.h.Store.AnswerToolCall(t.ctx, t.claim, tc.ID, state, content, errText != "", msg, src, append(events, agui.ToolCallResult(msg.ID, tc.ID, content))); err != nil {
		return err
	}
	t.messages = append(t.messages, msg)
	return nil
}

// buildAnswer is the answer of a call as the store writes it (see answerSourced).
func (t *turn) buildAnswer(tc run.ToolCall, state, result, errText string, src *run.SourceBatch, used int, events ...agui.Event) run.Answer {
	return t.buildAnswerNote(tc, state, result, errText, hostNote{}, src, used, events...)
}

// buildAnswerNote is buildAnswer with the HOST's note on the message (the progress advice of a successful web call is one).
func (t *turn) buildAnswerNote(tc run.ToolCall, state, result, errText string, n hostNote, src *run.SourceBatch, used int, events ...agui.Event) run.Answer {
	msg := t.toolMessage(tc, result, errText, n)
	content := result
	if errText != "" && content == "" {
		content = "error: " + errText
	}
	return run.Answer{State: state, Result: content, IsError: errText != "", Msg: msg, Src: src, Used: used,
		Events: append(append([]agui.Event(nil), events...), agui.ToolCallResult(msg.ID, tc.ID, content))}
}

// answerCited answers a call whose result the HOST numbers (D70): build is called with the tree's next number once the store holds the
// counter, and the answer it returns is written with the counter moved by the numbers it took.
func (t *turn) answerCited(tc run.ToolCall, build func(first int, tree *run.TreeNumbers) run.Answer) error {
	var msg agui.Message
	if err := t.h.Store.AnswerCited(t.ctx, t.claim, tc.ID, func(first int, tree *run.TreeNumbers) (run.Answer, error) {
		a := build(first, tree)
		msg = a.Msg
		return a, nil
	}); err != nil {
		return err
	}
	t.messages = append(t.messages, msg)
	return nil
}

// answerWeb answers the successful call of an outward tool (D71). With no structured citations the text goes to the model as it was
// and the result is recorded as having no numbers; otherwise the text is made by run.RenderWeb with the HOST's numbers.
func (t *turn) answerWeb(tc run.ToolCall, o callOutcome, events []agui.Event) error {
	wc := *o.web
	note := hostNote{advice: o.advice, kind: o.adviceKind} // (a success has no failure signal; the progress advice, when it is due, is written)
	limit := t.limits.ToolResultBytes
	// the text is written from the structure when it is valid against the schema the tool listed; idp-web's own text is then not read
	st, reason := run.ParseStructured(t.callCtx, o.schema, o.structured)
	if st == nil && wc.Declared == 0 {
		result := o.result
		if t.numbering() {
			result = run.NeutraliseText(result, limit) // D72: it has no number of its own to keep, and nothing in it may look like one
		}
		if wc.Present { // an empty list of citations: a search that found nothing, not a result without numbers
			return t.answerNote(tc, o.state, result, o.errText, note, nil, events...)
		}
		ev := agui.Custom(agui.CustomCitationsUnnumbered, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": "no_structured_citations", "structure": reason})
		return t.answerNote(tc, o.state, result, o.errText, note, &run.SourceBatch{Unnumbered: 1}, append(events, ev)...)
	}
	return t.answerCited(tc, func(first int, tree *run.TreeNumbers) run.Answer {
		var r run.WebRendered
		if st != nil {
			r = st.Render(tc.Tool, first, tree.KnownWeb, limit)
		} else {
			r = run.RenderWeb(o.result, wc, first, tree.KnownWeb, limit)
			r.Render = run.RenderText
		}
		nums := make([]map[string]any, 0, len(r.Sources))
		for _, s := range r.Sources {
			nums = append(nums, map[string]any{"n": s.N, "webN": s.WebN})
		}
		info := map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "render": r.Render, "mode": r.Mode, "numbers": nums, "taken": r.Used, "notShown": r.NotShown, "invalid": wc.Invalid}
		if st == nil {
			info["structure"] = reason // why the text was rewritten instead
		}
		ev := agui.Custom(agui.CustomCitationsNumbered, info)
		src := &run.SourceBatch{Items: r.Sources, Invalid: wc.Invalid, Excess: wc.Excess + r.NotShown}
		if st != nil {
			src.Invalid = 0
		}
		return t.buildAnswerNote(tc, o.state, r.Text, o.errText, note, src, r.Used, append(append([]agui.Event(nil), events...), ev)...)
	})
}

// callOutcome is what a gateway call came to (D53), before anything of it is written: the one-at-a-time path and a
// group's committer write it the same way.
type callOutcome struct {
	state, result, errText string
	structured             json.RawMessage // the result's structuredContent, and the outputSchema the tool listed for it (D71)
	schema                 json.RawMessage
	web                    *run.WebCitations // D71: the structured citations of a result of an outward tool, which the HOST numbers
	authConn               string            // D61: the connection the member has not authorized, when the result says so
	deliver                *agui.Event       // the file.delivered event of a delivering call
	res                    *mcpclient.CallResult
	signal                 string       // D156: how the call failed, as the loop guard reads it (class[:code], or "ignored"); the HOST's note on the message
	advice                 string       // the loop guard's advice, which the model reads after the result
	adviceKind             string       // agui.AdviceProgress for the progress check's advice (D211); "" for a failure's
	ok                     bool         // the call went through and the tool did not report an error
	interrupted            bool         // the deadline or a cancel reached the call (D46)
	failure                error        // the credential cannot be used (D38), or a store error from asking for it: the run ends with it
	err                    error        // a store error before the call was sent
	skipped                bool         // a group's call that was not started
	extra                  []agui.Event // events written with the call's answer (file.withheld, D268)
}

// execute runs a confirmed or automatic call: a sub-agent delegation, a resource read, or a gateway
// call whose result is recorded.
func (t *turn) execute(tc run.ToolCall) (bool, error) {
	h := t.h
	t.lastResult = nil
	t.stageWithheld = false
	if t.stopping() {
		return false, errStopped // boundary 5 (D47): no call is started once the worker was told to stop; this one stays as it is
	}
	if t.held(tc.Tool, false) {
		return t.settleOutcome(tc, t.heldOutcome(tc)) // D351: judged again right before it is sent: the row may be from before the run was marked, or from an older worker
	}
	if t.stageSvc[tc.Tool] != nil && t.lg != nil && t.lg.isWithdrawn(tc.Tool) {
		return false, t.answerDenied(tc, t.withdrawnText()) // D268: the service was withdrawn: nothing stages again, the salvage included
	}
	marked := t.flow.read != ""
	if err := t.sending(tc); err != nil {
		return false, err
	}
	if _, ok := t.subagents[tc.Tool]; ok {
		return true, t.delegate(tc, marked)
	}
	if tc.Tool == agent.ResourceReadTool && t.resources != nil {
		return true, t.readResource(tc)
	}
	if t.knowledgeOn(tc.Tool) {
		return t.knowledgeCall(tc)
	}
	if strings.HasPrefix(tc.Tool, agent.KnowledgeToolPrefix) {
		// a call of a knowledge tool this turn does not serve (it was confirmed or recorded in a turn that had the credential) is never
		// sent anywhere: the prefix is the HOST's, and no gateway tool of that name is offered (D69)
		return false, t.answer(tc, run.CallFailed, "", tc.Tool+" is not available to this run")
	}
	if t.gateway == nil {
		return false, t.answer(tc, run.CallFailed, "", "no gateway configured")
	}
	args, delivers, refusal, err := t.fileArguments(tc)
	if err != nil {
		return false, err
	}
	if refusal != "" {
		return t.settleOutcome(tc, t.hostRefusal(tc, refusal)) // counted by the loop guard like any failure
	}
	if err := h.Store.UpdateToolCall(t.ctx, t.claim, tc.ID, run.CallExecuting, "", false, nil); err != nil {
		return false, err
	}
	t.ensureLimits()
	o := t.invoke(t.callCtx, tc, args, delivers)
	t.lastResult = o.res
	return t.settleOutcome(tc, o)
}

// settleOutcome writes what a call came to: the call's final state with its tool message (D47), the sources (D49) and the
// delivered file's event. A call the deadline or a cancel reached is recorded as interrupted (D46), a credential that
// cannot be used ends the run (D38).
func (t *turn) settleOutcome(tc run.ToolCall, o callOutcome) (bool, error) {
	switch {
	case o.interrupted:
		return false, t.interruptedCall(&tc)
	case o.err != nil:
		return false, o.err
	case o.failure != nil:
		return false, t.credentialFailure(&tc, o.failure)
	}
	if o.deliver != nil {
		if err := t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{*o.deliver}); err != nil {
			return false, err
		}
	}
	var events []agui.Event
	events = append(events, o.extra...)
	if o.authConn != "" {
		events = append(events, agui.Custom(agui.CustomAuthorizationRequired, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "connection": o.authConn}))
	}
	events = append(events, t.loopObserve(tc, &o)...) // D152: the call has run; what it came to is counted and the advice follows its result
	if n := t.mtRedacted[tc.ID]; n > 0 && o.ok {      // D241: the model is told what was redacted, outside what is untrusted
		o.advice = strings.TrimSpace(o.advice + "\n" + redactionAdvice(n))
		if o.adviceKind == "" && !strings.Contains(o.advice, "\n") {
			o.adviceKind = agui.AdviceRedacted
		}
	}
	var err error
	if o.web != nil && o.ok {
		err = t.answerWeb(tc, o, events)
	} else {
		err = t.answerNote(tc, o.state, o.result, o.errText, hostNote{signal: o.signal, advice: o.advice, kind: o.adviceKind}, nil, events...)
	}
	if err != nil {
		return o.ok, err
	}
	if o.authConn != "" {
		if m, ok := t.h.Metrics.(authorizationMetrics); ok {
			m.AuthorizationRequired()
		}
	}
	return o.ok, nil
}

// invoke sends a gateway call with the run's credential, once more with a renewed one when the gateway refuses it
// (D38), and decides what the call came to. It writes nothing and changes nothing of the turn that a sibling call reads:
// the calls of a group run it at once (D53). ctx is what the call is bounded by (the turn's call context, or the group's).
func (t *turn) invoke(ctx context.Context, tc run.ToolCall, args json.RawMessage, delivers bool) callOutcome {
	h := t.h
	reached := func() bool { return t.callCtx.Err() != nil } // D46: the deadline or a cancel
	bearer, err := t.gatewayBearer()
	if errors.Is(err, errInterrupted) {
		return callOutcome{interrupted: true}
	}
	if err != nil {
		return callOutcome{failure: err}
	}
	start := h.Now()
	cctx, cancel := context.WithTimeout(ctx, h.ToolTimeout)
	res, err := t.gateway.Client.CallTool(cctx, t.gateway.Endpoint, bearer, tc.Tool, args)
	timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded) // the HOST's own tool timeout (it is not the run's deadline: that is `reached`)
	cancel()
	if err != nil && reached() {
		return callOutcome{interrupted: true}
	}
	if err != nil && ctx.Err() != nil {
		return callOutcome{skipped: true} // the group was given up by its own committer: nothing is recorded for this call
	}
	if mcpclient.Unauthorized(err) {
		// D38: the gateway refused the credential before it reached the tool, so the call is made again once with a
		// renewed one; a refusal after that ends the run instead of handing the model an error it cannot fix
		if bearer, err = t.refusedBearer(bearer); errors.Is(err, errInterrupted) {
			return callOutcome{interrupted: true}
		} else if err != nil {
			return callOutcome{failure: err}
		}
		cctx, cancel := context.WithTimeout(ctx, h.ToolTimeout)
		res, err = t.gateway.Client.CallTool(cctx, t.gateway.Endpoint, bearer, tc.Tool, args)
		timedOut = errors.Is(cctx.Err(), context.DeadlineExceeded)
		cancel()
		if err != nil && reached() {
			return callOutcome{interrupted: true}
		}
		if err != nil && ctx.Err() != nil {
			return callOutcome{skipped: true}
		}
		if mcpclient.Unauthorized(err) {
			return callOutcome{failure: refusedCredential()}
		}
	}
	outcome := "ok"
	if err != nil {
		outcome = "error"
		if h.Metrics != nil {
			h.Metrics.ToolCall(t.gateway.Name, outcome, h.Now().Sub(start))
		}
		return callOutcome{state: run.CallFailed, errText: "tool call failed: " + t.toolCallError(err), signal: signalForError(err, timedOut)}
	}
	if svc := t.stageSvc[tc.Tool]; svc != nil && delivers {
		// D268: a staging tool: the file is checked and committed or discarded; what the model reads is what the HOST wrote of it
		if o, handled := t.stageOutcome(ctx, tc, svc, args, res, start); handled {
			outcome := "ok"
			if !o.ok {
				outcome = "tool_error"
			}
			if h.Metrics != nil && !o.interrupted && o.failure == nil && o.err == nil {
				h.Metrics.ToolCall(t.gateway.Name, outcome, h.Now().Sub(start))
			}
			return o
		}
	}
	res.Staged = nil // a result of any other call: nothing reads a staged delivery there (D268)
	text := t.redactTickets(res.Text(t.limits.ToolResultBytes))
	// D72: in a run that numbers citations what a tool returns cannot carry a number of its own. The text of an outward tool's result is
	// handled when it is numbered (answerWeb); everything else - the tool that failed, the sandbox, any other gateway tool - is neutralised here.
	if t.numbering() && (res.IsError || !t.external[tc.Tool]) {
		text = run.NeutraliseText(text, t.limits.ToolResultBytes)
	}
	if res.IsError {
		outcome = "tool_error"
	}
	if h.Metrics != nil {
		h.Metrics.ToolCall(t.gateway.Name, outcome, h.Now().Sub(start))
	}
	if res.IsError {
		o := callOutcome{state: run.CallFailed, result: text, errText: "the tool reported an error", res: res, signal: signalForResult(res)}
		// D61: a tool the gateway marked external (the bridge's tools) says in the structured part that the member has not
		// authorized its service. For any other tool the key means nothing. The model reads the tool's own text, as before.
		if t.gatewayExt[tc.Tool] {
			if conn, ok := run.ParseAuthorizationRequired(res.StructuredContent); ok {
				o.authConn = conn
			}
		}
		return o
	}
	o := callOutcome{state: run.CallDone, result: text, res: res, ok: true}
	if delivers {
		if ev, ok := delivered(tc, res); ok {
			o.deliver = &ev
		}
	}
	// D49, D70, D71: the citations of a tool that sends content outside the enterprise become sources of this run, numbered by the HOST
	// when the result is written (settleOutcome); the text the model reads has the HOST's numbers, never idp-web's.
	if t.external[tc.Tool] {
		wc := run.ParseWebCitations(res.StructuredContent)
		wc.Cut = res.TextLen() > t.limits.ToolResultBytes // the text the model would have read was cut for D40: a header in it proves nothing
		o.web = &wc
		o.structured, o.schema = res.StructuredContent, t.outSchema[tc.Tool]
	}
	return o
}

type streamer struct {
	mu         sync.Mutex
	t          *turn
	msgID      string
	started    bool
	buf        strings.Builder
	full       strings.Builder // everything streamed so far (output guard, D28)
	chk        *guard.Stream   // the output guard's check of it, kept as the text grows (D241)
	out        *guard.Output
	strict     bool   // release nothing before the final checks
	structured bool   // the answer is structured output (D130): nothing is streamed, and what was received does not count as sent
	blocked    string // the blocked pattern that ended the stream
	reasoned   int    // bytes of the provider's reasoning received: not shown, not guarded as output, but spent (D174)
	last       time.Time
	err        error
	cancel     context.CancelFunc
}

// recordSpentStep is what a worker whose claim was lost mid-call still does (H6): the store refuses the write but, for a run that was erased,
// records the call's (estimated) usage on the step this worker opened, so that deleting a conversation cannot refund the budget. The worker's
// own context may be gone already (the heartbeat saw the fence), so the write has a context of its own.
func (t *turn) recordSpentStep(st run.Step) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.ctx), 5*time.Second)
	defer cancel()
	_ = t.h.Store.FinishStep(ctx, t.claim, st, nil)
}

// estimate fills the usage of a step whose call was cut short with what is known: the completion tokens counted from the text streamed so far,
// the prompt tokens as the harness estimated the request before it was sent. The step says so (UsageEstimated). A step that has usage is left alone.
func (s *streamer) estimate(st *run.Step, prompt int) {
	if st.PromptTokens+st.CompletionTokens > 0 {
		return
	}
	s.mu.Lock()
	streamed := s.full.String()
	s.mu.Unlock()
	s.mu.Lock()
	reasoned := s.reasoned
	s.mu.Unlock()
	st.PromptTokens, st.CompletionTokens, st.UsageEstimated = prompt, model.EstimateTokens(streamed)+(reasoned+3)/4, true // D174: the reasoning received counts
}

func (s *streamer) delta(d model.Delta) {
	if d.Text == "" && d.Reasoning == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reasoned += len(d.Reasoning)
	if d.Text == "" {
		return
	}
	if s.err != nil || s.blocked != "" {
		return
	}
	s.full.WriteString(d.Text)
	if s.chk == nil {
		s.chk = s.out.NewStream() // D241: the whole text, in every form, and each byte normalised once
	}
	if rule := s.chk.Add(d.Text); rule != "" {
		s.blocked = rule
		s.buf.Reset()
		s.cancel()
		return
	}
	if s.strict {
		return
	}
	s.buf.WriteString(d.Text)
	if s.t.h.Now().Sub(s.last) >= s.t.h.DeltaFlush {
		s.flushLocked()
	}
}

func (s *streamer) flushLocked() {
	if s.buf.Len() == 0 || s.err != nil {
		return
	}
	var events []agui.Event
	if !s.started {
		events = append(events, agui.TextMessageStart(s.msgID, agui.RoleAssistant))
		s.started = true
	}
	chunk, n := s.out.Redact(s.buf.String())
	if n > 0 {
		s.t.guardMetric("output", "redacted")
	}
	events = append(events, agui.TextMessageContent(s.msgID, chunk))
	s.buf.Reset()
	s.last = s.t.h.Now()
	if err := s.t.h.Store.AppendEvents(s.t.ctx, s.t.claim, events); err != nil {
		s.err = err
		s.cancel()
	}
}

// streamed reports whether any text was received: from then on the attempt cannot be replaced by another (D45).
func (s *streamer) streamed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.structured {
		return s.started // D131: nothing of a structured answer is sent before it is validated, so a failed attempt may be replaced by another
	}
	return s.full.Len() > 0
}

func (s *streamer) finish() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
	return s.err
}

// loop runs model steps until the run rests.
func (t *turn) loop() error {
	h := t.h
	for {
		if t.overAnswered() {
			return t.end(h.finish) // D403
		}
		if run.Overdue(t.rc.Run.DeadlineAt, h.Now()) {
			return h.fail(t.ctx, t.claim, run.FailTimeout, timeoutMessage)
		}
		if t.stopping() {
			return errStopped // boundary 2 (D47): every earlier step is stored and answered; no step is started
		}
		primary := t.def.Model
		start, cancelRequested, err := h.Store.StartStep(t.ctx, t.claim, t.def.Limits.MaxSteps, t.def.Limits.MaxTokensPerRun, primary.Provider, primary.Model, t.def.Limits.MaxTokensPerTree)
		if over, ferr := t.refusedAnswered(start, cancelRequested, err); over {
			return ferr // D403
		}
		if errors.Is(err, run.ErrStepLimit) {
			// D41: a finished file can still be in the workspace. Deliver it before the run is failed, while
			// the write ticket is still there. A store or credential error already finished the run.
			n, serr := t.salvage()
			if serr != nil {
				return serr
			}
			return h.fail(t.ctx, t.claim, run.FailStepLimit, stepLimitMessage(t.def.Limits.MaxSteps, n))
		}
		var f *run.Failure
		if errors.As(err, &f) { // a budget decision (D15)
			return h.fail(t.ctx, t.claim, f.Code, f.Message)
		}
		if err != nil {
			return err
		}
		step := start.Step
		t.step, t.closing = step, start.Closing
		if start.Answered {
			return t.end(h.finish) // D412: the worker before this one stored the answer of the closing step and died before it ended the run; a cancel comes too late for it (D46)
		}
		if cancelRequested {
			return t.canceled()
		}
		t.deliver(start) // D401
		if step > 1 {
			if failed, err := t.verifyContext(); err != nil || failed {
				return err
			}
		}
		resp, st, err := t.callModel(step)
		t.inCall = false // (cleared here, not by a defer: a panic must still find the call open)
		if err == nil {
			open := st // D144: from here until the step is finished the step is open with the usage the call really had
			t.openStep = &open
		}
		if err != nil {
			if errors.Is(err, errStopped) {
				// boundary 3 (D47): the attempt that was in progress failed and no other is started; the step's row is closed
				// and the next worker starts a new step
				if ferr := h.Store.FinishStep(t.ctx, t.claim, st, nil); ferr != nil {
					return ferr
				}
				if h.Metrics != nil {
					h.Metrics.StepFinished(st.Provider, st.Model, st.ErrorCode, st.Latency, model.Usage{})
				}
				return err
			}
			if errors.Is(err, errInterrupted) {
				// D46: the deadline or a cancel cut the call short; the step's row says which, and the run ends as
				// the cause says (settle). A lost claim or a stopped worker writes nothing.
				if t.ours() {
					_ = h.Store.FinishStep(t.ctx, t.claim, st, nil)
					if h.Metrics != nil {
						h.Metrics.StepFinished(st.Provider, st.Model, st.ErrorCode, st.Latency, model.Usage{})
					}
				} else {
					t.recordSpentStep(st)
				}
				return err
			}
			if errors.Is(err, run.ErrFenced) || t.ctx.Err() != nil {
				if st.UsageEstimated || st.PromptTokens+st.CompletionTokens > 0 { // D137: a call that was spent is recorded, real usage or estimated
					t.recordSpentStep(st)
				}
				return run.ErrFenced
			}
			var oi *outputInvalid
			if errors.As(err, &oi) {
				_ = h.Store.FinishStep(t.ctx, t.claim, st, nil)
				// (each attempt was counted with its own provider and model when it ended)
				return h.fail(t.ctx, t.claim, run.FailOutputInvalid, "the model's answer did not conform to the output schema of the agent")
			}
			var gb *guardBlock
			if errors.As(err, &gb) {
				_ = h.Store.FinishStep(t.ctx, t.claim, st, []agui.Event{agui.Custom(agui.CustomGuardBlocked, map[string]any{"step": step, "rule": gb.rule, "detail": gb.detail})})
				if h.Metrics != nil {
					h.Metrics.StepFinished(st.Provider, st.Model, "guard_blocked", st.Latency, model.Usage{})
				}
				t.guardMetric("output", "blocked")
				return h.fail(t.ctx, t.claim, run.FailGuard, "the output guard refused the answer: "+gb.rule)
			}
			_ = h.Store.FinishStep(t.ctx, t.claim, st, nil)
			if h.Metrics != nil {
				h.Metrics.StepFinished(st.Provider, st.Model, "error", st.Latency, model.Usage{})
			}
			message := "model call failed: " + st.ErrorCode
			if t.askedWait > 0 {
				message += fmt.Sprintf(": the provider asked to wait %d seconds before the next request, longer than the %d seconds this host waits",
					int(t.askedWait.Round(time.Second)/time.Second), int(t.askedCap/time.Second))
			}
			if model.IsProviderStreamCode(st.ErrorCode) {
				// D50: the provider's words are not shown to the member; the host log holds them
				message += ": the model server reported an error while answering"
			}
			if st.ErrorCode == model.CodeOutputRunaway {
				message = t.runaway.message()
			}
			if st.ErrorCode == model.CodeContextLength {
				// D40: the thread itself is what does not fit, so the same request would be refused again
				message = "the conversation no longer fits the model's context window; start a new conversation, or ask for less at a time"
			}
			return h.fail(t.ctx, t.claim, run.FailModel, message)
		}
		if t.callCtx.Err() == nil {
			// D46: a cancel the owner asked for before the answer is stored wins over it; asked after, it comes too late
			// and the run completes. The poll is made here, besides the watcher's, so that an answer that arrives
			// within a poll interval of the cancel does not hide it.
			if requested, cerr := h.Store.CancelRequested(t.ctx, t.claim); errors.Is(cerr, run.ErrFenced) {
				t.recordSpentStep(st) // D137: the call was spent whatever became of the conversation
				return cerr
			} else if cerr == nil && requested {
				t.stopCalls(errCancelRequested)
			}
		}
		if t.callCtx.Err() != nil {
			st.ErrorCode = t.interruptCode()
			if t.ours() {
				if resp.Message.Content != "" && (t.def.Output == nil || t.def.Output.Delivery == agent.DeliverMessage) { // its text was streamed: close it, it is not stored (an activity opened no text message)
					if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.TextMessageEnd(resp.Message.ID)}); aerr != nil {
						return aerr
					}
				}
				_ = h.Store.FinishStep(t.ctx, t.claim, st, nil)
				if h.Metrics != nil {
					h.Metrics.StepFinished(st.Provider, st.Model, st.ErrorCode, st.Latency, resp.Usage)
				}
			} else {
				t.recordSpentStep(st) // D137: a claim that was lost (the conversation deleted) still records what the call used
			}
			return t.settle(errInterrupted)
		}
		if h.Metrics != nil {
			h.Metrics.StepFinished(st.Provider, st.Model, st.StopReason, st.Latency, t.metricUsage(resp.Usage))
		}
		events := []agui.Event{}
		if o := t.def.Output; o != nil && o.Delivery == agent.DeliverActivity && resp.Message.Content != "" {
			processor := h.Processor
			if o.Surface != nil {
				processor = surfaceProcessor{t} // D304: no generic snapshot: its content is the model's JSON, which no renderer reads
			} else {
				events = append(events, agui.ActivitySnapshot(resp.Message.ID, o.ActivityType, json.RawMessage(resp.Message.Content)))
			}
			if processor != nil { // D133: it sees the validated answer and returns events; the thread already holds the answer
				more, perr := processor.Process(t.callCtx, ProcessInput{ThreadID: t.rc.Run.ThreadID, RunID: t.claim.RunID, ActivityType: o.Activity(), Output: json.RawMessage(resp.Message.Content)})
				if perr != nil {
					return t.processorFailed(st, perr)
				}
				events = append(events, more...)
			}
		} else if resp.Message.Content != "" {
			events = append(events, agui.TextMessageEnd(resp.Message.ID))
		}
		cutCalls := 0
		if resp.StopReason == model.StopLength && len(resp.Message.ToolCalls) > 0 {
			// D55: the output limit or the window stopped the answer while it wrote tool calls. Their arguments are cut (even
			// where they parse), so none is run, recorded or streamed, and the stored message keeps only what was said: a
			// stored call nobody answers would make the next request of the thread invalid for a provider.
			cutCalls = len(resp.Message.ToolCalls)
			names := make([]string, 0, cutCalls)
			for _, c := range resp.Message.ToolCalls {
				names = append(names, t.writtenToolName(c.Function.Name)) // D256: a name the model made up is not written
			}
			resp.Message.ToolCalls = nil
			events = append(events, agui.Custom(agui.CustomModelCutOff, map[string]any{"step": step, "finishReason": model.StopLength, "toolCalls": cutCalls, "tools": names}))
		}
		if t.closing && len(resp.Message.ToolCalls) > 0 {
			// D412: no tool could be called in the closing step, and not every server keeps to that (D171). The calls are neither run, recorded nor streamed, as D55's are
			// not: the run ends here, and a stored call nobody answers would make the next request of the thread invalid.
			cutCalls = len(resp.Message.ToolCalls)
			resp.Message.ToolCalls = nil
			h.Log.Warn("the model called tools in the closing step; they are not run", "run", t.claim.RunID, "step", step, "calls", cutCalls)
		}
		resp.Message.ToolCalls = t.freshCallIDs(resp.Message.ToolCalls)  // D323: before anything is remembered of a call by its id
		resp.Message.ToolCalls = t.precheckCalls(resp.Message.ToolCalls) // D237: before anything of the calls is written or shown
		for _, call := range resp.Message.ToolCalls {
			events = append(events, agui.ToolCallStart(call.ID, call.Function.Name, resp.Message.ID), agui.ToolCallArgs(call.ID, call.Function.Arguments), agui.ToolCallEnd(call.ID))
		}
		events = append(events, agui.Custom(agui.CustomUsage, t.usageEvent(step, st, resp.Usage)),
			agui.StepFinished(run.StepName(step)))
		if err := h.Store.FinishStep(t.ctx, t.claim, st, nil); err != nil {
			return err
		}
		t.openStep = nil
		if cutCalls == 0 || resp.Message.Content != "" { // (the message is stored: see below)
			if ev, ok := t.unopenableEvent(); ok {
				// D226: written once per run, in the transaction of the first assistant message the run stores, which carries the mark: a worker that
				// takes the run again finds it in the thread
				if resp.Message.Host == nil {
					resp.Message.Host = &agui.HostMeta{}
				}
				resp.Message.Host.Run, resp.Message.Host.Unopenable = t.rc.Run.ID, true
				events = append(events, ev)
			}
		}
		var calls []run.ToolCall
		var interrupts []map[string]any
		if len(resp.Message.ToolCalls) > 0 {
			// D47: the message and the records of its calls are written in one transaction
			var classified []agui.Event
			calls, classified, interrupts = t.classify(step, resp.Message)
			events = append(events, classified...)
			if err := h.Store.AppendAssistantTurn(t.ctx, t.claim, resp.Message, calls, events); err != nil {
				return err
			}
		} else {
			stored := []agui.Message{resp.Message}
			if cutCalls > 0 && resp.Message.Content == "" {
				stored = nil // nothing was said: an empty assistant message is refused by providers (D55)
			}
			if err := h.Store.AppendMessages(t.ctx, t.claim, stored, events); err != nil {
				return err
			}
		}
		if cutCalls == 0 || resp.Message.Content != "" {
			t.messages = append(t.messages, resp.Message)
		}
		if len(resp.Message.ToolCalls) == 0 {
			if resp.StopReason == model.StopLength {
				// D40: an answer the model could not finish is not an answer; say why instead of ending as completed
				msg := fmt.Sprintf("the model's answer was cut off: its context window or output limit is full (%d input tokens at step %d)", resp.Usage.PromptTokens, step)
				if cutCalls > 0 {
					msg += fmt.Sprintf("; it was writing %d tool call(s), which were not run", cutCalls)
				}
				return h.fail(t.ctx, t.claim, run.FailModel, msg)
			}
			if t.closing && strings.TrimSpace(resp.Message.Content) == "" {
				return h.fail(t.ctx, t.claim, run.FailBudget, run.TreeSpentMessage) // D412: the one closing step brought no answer
			}
			if err := t.complete(); !errors.Is(err, run.ErrMessagesWaiting) {
				return err
			}
			continue // D403: a message of the member waits: the next step is given it
		}
		rest, err := t.dispatch(calls, interrupts)
		if err != nil {
			return err
		}
		if rest != "" {
			return nil
		}
		if t.loopDeadEnd() {
			return t.endToolLoop()
		}
	}
}

// end completes the run: finish is how the store is asked, and may find that messages wait (run.ErrMessagesWaiting: nothing was written, and the run is not counted).
func (t *turn) end(finish func(ctx context.Context, c *run.Claim, events []agui.Event) error) error {
	x, remember := t.exchange()
	subject := ""
	if remember && t.h.Remember.Exchanger != nil {
		// delegation needs the owner's stored token, which is only readable while the claim is live
		subject, _ = t.h.Store.Credential(t.ctx, t.claim)
	}
	// D49: the citation marks of the answer are checked against the sources before the run ends; this marks and never blocks
	if err := t.h.Store.CheckSources(t.ctx, t.claim, t.finalAnswer()); err != nil {
		return err
	}
	if err := finish(t.ctx, t.claim, []agui.Event{agui.RunFinished(t.rc.Run.ThreadID, t.rc.Run.ID, agui.OutcomeSuccess, nil)}); err != nil {
		return err
	}
	if t.h.Metrics != nil {
		t.h.Metrics.RunFinished(run.StatusCompleted) // D403: once, when the run has ended
	}
	if remember {
		t.h.remember(x, subject)
	}
	return nil
}

// exchange says whether this turn's run is to be remembered (D33) and what was said: a caller's run
// of an agent with context.cmi, owned by a subject, ending in a final answer (no tool calls) to a
// non-empty user message. Sub-agent and evaluation runs are not remembered.
func (t *turn) exchange() (cmiclient.Exchange, bool) {
	if t.def.Output != nil {
		return cmiclient.Exchange{}, false // D133: no JSON is handed to the CMI and no fact is extracted from it
	}
	r := t.h.Remember
	run := t.rc.Run
	if r == nil || !t.def.Context.CMI || run.Owner == "" || run.ParentRunID != "" || run.Purpose != "" || len(t.messages) == 0 {
		return cmiclient.Exchange{}, false
	}
	last := t.messages[len(t.messages)-1]
	if t.endText != "" { // a run that ended in the dead end of D171/D173 has a tool message last and its words in an earlier assistant message (D192)
		last = agui.Message{Role: agui.RoleAssistant, Content: t.endText}
	}
	if last.Role != agui.RoleAssistant || len(last.ToolCalls) > 0 || strings.TrimSpace(last.Content) == "" {
		return cmiclient.Exchange{}, false
	}
	user := t.question()
	if user == "" {
		return cmiclient.Exchange{}, false
	}
	now := time.Now
	if t.h.Now != nil {
		now = t.h.Now
	}
	x := cmiclient.Exchange{RunID: run.ID, ThreadID: run.ThreadID, Agent: t.rc.Release.AgentName, Subject: run.Owner, Message: user, Answer: t.finalAnswer(), At: now()}
	// H6 (design 5.2): before every attempt the write asks whether the run was erased since (its conversation deleted, its subject erased)
	if g, ok := t.h.Store.(interface {
		RunErased(ctx context.Context, tenant, runID string) (bool, error)
	}); ok {
		tenant := t.claim.TenantID
		x.Skip = func(ctx context.Context) bool {
			erased, err := g.RunErased(ctx, tenant, run.ID)
			return err == nil && erased
		}
	}
	return x, true
}

// remember writes the memory off the run's path: a goroutine with its own deadline, so the stream's
// end is not delayed and a failure is only logged (without content) and counted.
func (h *Harness) remember(x cmiclient.Exchange, subject string) {
	h.memWG.Add(1)
	go func() {
		defer h.memWG.Done()
		defer func() {
			if r := recover(); r != nil { // D141: logged, never the process
				h.Log.Error("memory writer panicked", "run", x.RunID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			}
		}()
		h.hook("memory")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		count := func(outcome string) {
			if m, ok := h.Metrics.(interface{ MemoryWrite(outcome string) }); ok {
				m.MemoryWrite(outcome)
			}
		}
		token := func(context.Context) (string, error) { return subject, nil }
		if h.Remember.Mode != "facts" { // turns (default) and both: the episodic record of the run (D33)
			outcome, err := h.Remember.Write(ctx, x, token)
			count(outcome)
			if outcome == cmiclient.OutcomeRefusedErasing {
				h.Log.Info("memory not written: the subject is being erased", "run", x.RunID)
			}
			if err != nil {
				h.Log.Warn("memory not written", "run", x.RunID, "outcome", outcome, "error", sanitize(err))
			}
		}
		if h.Remember.Mode == "facts" || h.Remember.Mode == "both" { // the facts the user stated (D34)
			if m, ok := h.Metrics.(extractionMetrics); ok {
				x.ModelCall = func(c memfacts.Call) {
					outcome := "answered"
					if c.Err != nil {
						outcome = "error"
					}
					m.ExtractionCall(outcome, c.Latency, c.Usage)
				}
			}
			outcomes, err := h.Remember.Learn(ctx, x, token)
			for _, o := range outcomes {
				count(o)
				if o == cmiclient.OutcomeRefusedErasing {
					h.Log.Info("fact not written: the subject is being erased", "run", x.RunID)
				}
			}
			if err != nil {
				line := []any{"run", x.RunID, "outcomes", outcomes, "error", sanitize(err)}
				if me := (*model.Error)(nil); errors.As(err, &me) {
					line = append(line, providerNames(me)...)
				}
				h.Log.Warn("facts not learned", line...)
			}
		}
	}()
}

// WaitMemory waits for the memory writes in flight (shutdown and tests).
func (h *Harness) WaitMemory() { h.memWG.Wait() }

func (t *turn) canceled() error {
	if t.h.Metrics != nil {
		t.h.Metrics.RunFinished(run.StatusCanceled)
	}
	return t.h.Store.Finish(t.ctx, t.claim, run.StatusCanceled, "CANCELED", "canceled by the owner", []agui.Event{agui.RunError("canceled by the owner", "CANCELED")})
}

// callModel runs one model call with fallbacks, streaming text into the event log.
func (t *turn) callModel(step int) (*model.Response, run.Step, error) {
	h := t.h
	st := run.Step{Step: step, Provider: t.def.Model.Provider, Model: t.def.Model.Model}
	msgs, err := t.guardedMessages()
	if err != nil {
		return nil, st, err
	}
	if t.refuseUnfit(t.viewFixed) {
		// D52: the estimate says the request cannot fit the window even with everything shortened that may be: the model is
		// not called, since the answer would be D40's refusal, paid for
		st.ErrorCode = model.CodeContextLength
		h.Log.Warn("request cannot fit the model's context window; not sent", "run", t.claim.RunID, "step", step, "estimateTokens", int(t.viewFixed), "window", t.limits.Window)
		return nil, st, &model.Error{Code: model.CodeContextLength}
	}
	// D41: the last steps of a run that can deliver a file are offered only the delivery tools
	tools := t.modelTools()
	// D29: the router decides the attempt order from the call's needs and what it observed
	parts := []string{t.def.Instructions}
	for _, m := range msgs {
		parts = append(parts, m.Content)
	}
	for _, tool := range tools {
		parts = append(parts, tool.Description, string(tool.Parameters))
	}
	needs := model.Needs{Tools: len(tools) > 0, EstimatedInput: model.EstimateTokens(parts...), MaxOutputTokens: t.def.Model.MaxOutputTokens}
	if err := t.ensureImages(); err != nil { // D202: once per claim, before the first candidate that can see is asked, and only if one can; not for a step that is refused above (D235)
		return nil, st, err
	}
	t.imageRouting(&needs) // D206: images count for a candidate that can see them, and only for it
	refs, decisions := h.Router.Order(t.def.Model, needs)
	if len(refs) == 0 {
		st.ErrorCode = "no_candidate"
		return nil, st, &model.Error{Code: "no_candidate"}
	}
	if model.StrategyName(t.def.Model) != agent.RouteOrdered {
		if err := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomModelRouted, map[string]any{"step": step, "strategy": model.StrategyName(t.def.Model),
			"estimatedInputTokens": needs.EstimatedInput, "order": decisions})}); err != nil {
			return nil, st, err
		}
	}
	st.Provider, st.Model = refs[0].Provider, refs[0].Model
	t.attempts, t.askedWait, t.askedCap, t.attemptLog = 0, 0, 0, nil
	t.inCall, t.callPrompt = true, needs.EstimatedInput
	var lastErr error
	var failed []run.CandidateFailure // D56: who did not answer, in the order asked
	var spent spentUsage              // D131: what the attempts whose answer did not hold used; the step records the sum
	invalidN := 0
	t.callSpent = &spent
	// D131, D137: whatever else happens after an answer that did not hold, the step owes what those attempts used, and the run ends as OUTPUT_INVALID
	owe := func() {
		if st.PromptTokens+st.CompletionTokens < spent.PromptTokens+spent.CompletionTokens {
			st.PromptTokens, st.CompletionTokens = spent.PromptTokens, spent.CompletionTokens
		}
	}
	finalErr := func(e error) error {
		if invalidN > 0 {
			owe()
			st.ErrorCode = "output_invalid"
			return &outputInvalid{}
		}
		return e
	}
	refused := -1 // D56: the largest window (0: not known) of a candidate that refused the request as too big; -1: none did
	for i, ref := range refs {
		if refused >= 0 && !t.windowAbove(ref, refused) {
			// D56: a candidate refused the request's size; one that is not known to hold more would refuse it too
			h.Log.Warn("model candidate skipped: no larger context window than the one that refused the request", "run", t.claim.RunID, "step", step, "provider", ref.Provider, "model", ref.Model)
			continue
		}
		p, ok := h.Providers.Get(ref.Provider)
		if !ok {
			lastErr = &model.Error{Code: "unknown_provider"}
			continue
		}
		st.Provider, st.Model = ref.Provider, ref.Model
		policy := h.retryPolicy(ref.Provider)
		temperature, presence := t.def.Model.Temperature, (*float64)(nil)
		ps := h.ProviderSettings[ref.Provider]
		forceOff, offRetried := false, false // D174: thinking is turned off for the rest of this candidate's attempts (a 400 that was not expected, a runaway)
		for attempt := 1; ; attempt++ {
			// D174: the reasoning the provider gave for the earlier assistant messages goes back to the endpoint it came from, or thinking goes off
			plan := t.planReplay(ref, tools)
			effort, sentReasoning := t.def.Model.Effort, plan.reasoning
			if plan.off || forceOff || (t.def.Output != nil && ps.ThinksByDefault && !ps.ThinksFreely) {
				// (D188: a structured answer is never asked of a provider that thinks by default with thinking on: json_object with thinking is not confirmed;
				// where it is, the kind says so, D333)
				effort, sentReasoning = model.EffortOff, nil
			}
			if _, hasOff := ps.OffFragment(ref.Model); plan.unusable || (effort == model.EffortOff && (ps.RoundTrip || ps.ThinksByDefault) && !hasOff) {
				// thinking has to be off and the model has no off entry to say so: "off" would send nothing and the model would think (D198)
				h.Log.Warn("model candidate skipped: thinking must be off and the model has no effort off entry", "run", t.claim.RunID, "step", step, "provider", ref.Provider, "model", ref.Model)
				lastErr = &model.Error{Code: "no_thinking_off"}
				failed = append(failed, run.CandidateFailure{Provider: ref.Provider, Model: ref.Model, Code: "no_thinking_off"})
				st.ErrorCode = "no_thinking_off"
				break
			}
			items, itemTokens := t.itemsFor(ref, effort) // D332: what this very candidate reasoned earlier in the claim
			t.extraRaw = itemTokens
			if len(sentReasoning) > 0 {
				t.extraRaw += plan.tokens
			}
			if plan.off {
				if nerr := t.noteGap(step, ref, plan.reason); nerr != nil {
					return nil, st, nerr
				}
			}
			// the safety net's condition (D190): a provider that gives its reasoning back, a request with tools whose effort was not explicitly off, and an
			// assistant message in it (the first request of a thread has none, and a 400 there is not about reasoning that was never given)
			thinkingWithTools := ps.RoundTrip && len(tools) > 0 && effort != model.EffortOff && t.hasAssistantMessage()
			lim := t.outputLimit(ref) // D60: an output limit is always sent
			ci, ierr := t.candidateImages(step, ref, msgs)
			if ierr != nil {
				return nil, st, ierr
			}
			t.attempts++
			msgID := h.NewMessageID()
			mctx, cancel := context.WithCancel(t.callCtx)
			mctx, endSpan := t.startModelSpan(mctx, step, attempt, ref) // D57
			s := &streamer{t: t, msgID: msgID, last: h.Now(), cancel: cancel, out: t.output, strict: t.def.Guards.Output.Strict || t.def.Output != nil, structured: t.def.Output != nil}
			start := h.Now()
			watch := model.NewStopwatch(h.Now) // D54: the adapter says when the request was sent and when the first output came
			resp, err := p.Complete(mctx, model.Request{Model: ref.Model, Instructions: t.def.Instructions, Messages: ci.msgs, Images: ci.images, Tools: tools, ToolChoiceNone: t.forbidAll() || t.surface != nil,
				Temperature: temperature, PresencePenalty: presence, MaxOutputTokens: lim.tokens, Effort: effort, Reasoning: sentReasoning, ReasoningItems: items, Output: t.structuredRequest(), Watch: watch}, s.delta)
			cancel()
			h.hook("model-call")
			st.Latency = h.Now().Sub(start)
			timing := watch.Timing()
			if err == nil && t.def.Output != nil && s.blocked == "" {
				// D131: the answer is parsed once and validated against the full schema; one that does not hold is not sent, not told to the router,
				// and replaced by the next candidate within the release's attempts and the budget that is left. D137: this never depends on the call
				// context being alive: when the deadline, a cancel or a fence ended it, nothing of the answer is used and the step is cut.
				var doc *structout.Document
				var bad map[string]any
				var cerr error
				if t.callCtx.Err() == nil {
					doc, bad, cerr = t.checkAnswer(resp)
				}
				if t.callCtx.Err() != nil || cerr != nil {
					spent.add(resp.Usage)
					st.PromptTokens, st.CompletionTokens, st.StopReason = spent.PromptTokens, spent.CompletionTokens, resp.StopReason
					st.ErrorCode = t.interruptCode()
					endSpan(t.logAttempt(ref, st.Latency, timing, &model.Error{Code: "canceled"}, false, resp), resp, timing)
					return nil, st, errInterrupted
				}
				if bad != nil {
					spent.add(resp.Usage)
					invalidN++
					st.PromptTokens, st.CompletionTokens, st.StopReason = spent.PromptTokens, spent.CompletionTokens, resp.StopReason
					bad["step"], bad["attempt"], bad["provider"], bad["model"] = step, t.attempts, ref.Provider, ref.Model
					endSpan(t.logAttempt(ref, st.Latency, timing, &model.Error{Code: "output_invalid"}, false, resp), resp, timing)
					if h.Metrics != nil { // the attempt is its own provider's and model's
						h.Metrics.StepFinished(ref.Provider, ref.Model, "output_invalid", st.Latency, resp.Usage)
					}
					failed = append(failed, run.CandidateFailure{Provider: ref.Provider, Model: ref.Model, Code: "output_invalid"})
					st.Failed = failed
					if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomOutputInvalid, bad)}); aerr != nil {
						return nil, st, aerr
					}
					if invalidN >= t.def.Output.MaxAttempts || i == len(refs)-1 || !t.budgetAllows(spent) {
						st.ErrorCode = "output_invalid"
						return nil, st, &outputInvalid{}
					}
					break
				}
				t.structDoc = doc
				resp.Message.Content = string(doc.Bytes) // D130: what is delivered and stored is what was validated
				t.attemptUsage = &model.Usage{PromptTokens: resp.Usage.PromptTokens, CompletionTokens: resp.Usage.CompletionTokens, ReasoningTokens: resp.Usage.ReasoningTokens}
				t.lastPrompt = resp.Usage.PromptTokens
				resp.Usage.PromptTokens += spent.PromptTokens
				resp.Usage.CompletionTokens += spent.CompletionTokens
				resp.Usage.ReasoningTokens += spent.ReasoningTokens
			}
			var runaway *model.Response // D60: an answer the output limit stopped while the window had room
			if err == nil && resp.StopReason == model.StopLength && t.cutIsRunaway(lim, resp.Usage) {
				runaway = resp
				err = model.RunawayError(fmt.Sprintf("the answer reached the output limit of %d tokens (%s) after %d tokens, with %d in the prompt and a window of %d",
					lim.tokens, lim.source, resp.Usage.CompletionTokens, resp.Usage.PromptTokens, lim.window))
			}
			endSpan(t.logAttempt(ref, st.Latency, timing, err, s.blocked != "", resp), resp, timing)
			cut := t.callCtx.Err() != nil // the deadline, a cancel or a stopped worker ended the call (D46)
			if cut && err != nil {
				t.estimateAttempt(s, &st, spent, needs.EstimatedInput+int(t.extraRaw+ci.noteTokens)+ci.tokens) // H6: a call cut short reports no usage, and it is still spent
			}
			var meErr *model.Error
			errors.As(err, &meErr)
			// D209: a refusal of a request that carried images, from a candidate that has not answered one in this claim, is taken to be about the
			// images: it is not the candidate's failure, and is not told to the router
			imageRefusal := err != nil && len(ci.sent) > 0 && !cut && s.blocked == "" && !s.streamed() && !t.imgs().answered[candKey(ref)] && imageFault(meErr)
			if !imageRefusal {
				h.Router.Observe(ref, st.Latency, err != nil && s.blocked == "" && !cut) // (an answer that did not hold never gets here, D131)
			}
			if ferr := s.finish(); ferr != nil {
				t.estimateAttempt(s, &st, spent, needs.EstimatedInput+int(t.extraRaw+ci.noteTokens)+ci.tokens) // fenced while streaming (the conversation was deleted): the call is spent all the same
				return nil, st, ferr
			}
			if s.blocked != "" {
				st.ErrorCode = "guard_blocked"
				return nil, st, &guardBlock{rule: s.blocked, detail: "the output matched a blocked pattern while streaming"}
			}
			if err == nil {
				if probe, probing := t.imgs().probe[candKey(ref)]; probing && len(ci.sent) == 0 {
					delete(t.imgs().probe, candKey(ref))
					if probe.learn { // D215, D219: the same request without the images was answered: it was them (it counts for the process once two runs of the tenant say so)
						learnImageRefusal(t.claim.TenantID, candKey(ref), t.claim.RunID)
					}
					var evs []agui.Event
					for _, it := range probe.items {
						evs = append(evs, agui.Custom(agui.CustomImageRefused, map[string]any{"ref": it.img.Ref, "reason": agui.ImageRefusedByProvider, "provider": ref.Provider, "model": ref.Model, "code": probe.code}))
					}
					if len(evs) > 0 {
						if aerr := h.Store.AppendEvents(t.ctx, t.claim, evs); aerr != nil {
							return nil, st, aerr
						}
					}
				}
				resp.Message.ID = msgID
				st.ErrorCode = "" // an earlier attempt or candidate failed (D45); the step did not
				st.Failed = failed
				st.PromptTokens, st.CompletionTokens, st.StopReason = resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.StopReason
				st.FirstOutput, st.FirstText, st.AfterFirst = timing.FirstOutput, timing.FirstText, timing.AfterFirst // D54: the successful attempt's
				st.CachedTokens, st.CacheCreationTokens, st.Server = resp.Usage.CachedTokens, resp.Usage.CacheCreationTokens, resp.Usage.Server
				prompt := resp.Usage.PromptTokens
				if t.def.Output != nil {
					prompt = t.lastPrompt // the last attempt's own, not the sum of the attempts
				}
				t.lastImages = nil
				if len(ci.sent) > 0 {
					// D206: the images are a term of their own that is not corrected, and a request that carries them says nothing about the text's
					// estimate: the correction is left alone, and what the provider's count leaves over is recorded to calibrate imagePixelsPerToken
					t.imgs().answered[candKey(ref)] = true
					t.lastImages = &imageUsage{tokens: ci.tokens, residual: prompt - int((t.viewRaw+t.extraRaw+ci.noteTokens)*t.corr.Factor()+0.5) - ci.tokens}
				} else {
					t.corr.Observe(t.viewRaw+t.extraRaw+ci.noteTokens, prompt) // D52 (D217: the images note is in the request, so it is in the estimate): PromptTokens is the whole prompt, the cached part included (D54); the reasoning counts where the request carried it (D174)
				}
				if gerr := t.guardOutput(resp); gerr != nil {
					st.ErrorCode = "guard_blocked"
					if errors.Is(gerr, errInterrupted) {
						st.ErrorCode = t.interruptCode()
						if t.ours() && s.started && resp.Message.Content != "" {
							if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.TextMessageEnd(msgID)}); aerr != nil {
								return nil, st, aerr
							}
						}
					}
					return nil, st, gerr
				}
				if kerr := t.keepReasoning(ref, resp); kerr != nil { // D174: what the provider reasoned stays with the message it answered
					return nil, st, kerr
				}
				t.keepItems(ref, resp)
				if o := t.def.Output; o != nil && o.Delivery == agent.DeliverActivity {
					resp.Message.ID, resp.Message.Kind, resp.Message.ActivityType = ActivityMessageID(t.claim.RunID), agui.KindActivity, o.Activity() // D133: the HOST's id, the release's type (a2ui-surface for a surface)
				}
				if resp.Message.Content != "" && !s.started && (t.def.Output == nil || t.def.Output.Delivery == agent.DeliverMessage) { // non-streaming provider or strict mode: emit the text now
					if err := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.TextMessageStart(msgID, agui.RoleAssistant), agui.TextMessageContent(msgID, resp.Message.Content)}); err != nil {
						return nil, st, err
					}
				}
				return resp, st, nil
			}
			// the attempt failed: the text it streamed, if any, is closed so that a client following the stream
			// reads a well formed message, whatever happens next
			if s.started {
				if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.TextMessageEnd(msgID)}); aerr != nil {
					return nil, st, aerr
				}
			}
			if cut {
				st.ErrorCode = t.interruptCode()
				return nil, st, errInterrupted
			}
			if t.stopping() {
				st.ErrorCode = "stopped" // D47: the attempt failed; no retry and no other candidate is started
				owe()
				return nil, st, errStopped
			}
			lastErr = err
			var me *model.Error
			if !errors.As(err, &me) {
				st.ErrorCode = "error"
				failed = append(failed, run.CandidateFailure{Provider: ref.Provider, Model: ref.Model, Code: st.ErrorCode})
				break
			}
			st.ErrorCode = errorCode(me)
			if me.Code == "canceled" {
				return nil, st, err
			}
			if _, probing := t.imgs().probe[candKey(ref)]; probing && len(ci.sent) == 0 {
				// D215: the image-free retry failed as well: the images were not what was refused. They go back to being sent in this claim, and the
				// error is the D56/D183 machinery's, as before
				delete(t.imgs().probe, candKey(ref))
				t.imgs().off[candKey(ref)] = false
			}
			if len(ci.sent) > 0 && !cut && !s.streamed() && !t.imgs().answered[candKey(ref)] && (imageFault(me) || (me.Code == "status" && (me.Status == 500 || me.Status == 501) && (!me.Retryable || attempt >= policy.Attempts))) {
				// D209, the safety net for images: a candidate that has not answered a request with these images in this claim refused one (a 400, a
				// 413, a context-length refusal, or a 500 or 501 that outlasted the retries). It is asked once more without them, told they could not
				// be received, and not asked with them again in this claim, nor, for ten minutes, by any run of this process. The status and the shape
				// of the request decide; the provider's words are not read. It goes before the thinking net (D183): that one sees the next 400.
				// Nothing is learned yet (D215): the process is taught only when the image-free retry works, and never from a refusal that may be about
				// the size of the text (context length) or about an outage (5xx).
				k := candKey(ref)
				t.imgs().off[k] = true
				// ... nor from a request that shows an image of an earlier run again (D340): the same bad picture would come back in the next run, and one
				// member's conversation would turn vision off for the whole tenant.
				t.imgs().probe[k] = imageProbe{items: ci.sent, code: st.ErrorCode, learn: slices.Contains(agui.ImageRefusalCodes, st.ErrorCode) && !carriesEarlier(ci.sent)} // (said refused once the retry shows that they were, D223)
				t.logFailed(step, attempt, ref, st.ErrorCode, me)
				evs := []agui.Event{agui.Custom(agui.CustomModelError, map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model, "attempt": attempt, "code": st.ErrorCode, "outcome": "retry_images_off"})}
				if aerr := h.Store.AppendEvents(t.ctx, t.claim, evs); aerr != nil {
					return nil, st, aerr
				}
				continue
			}
			if refusedItems(items, me) && !s.streamed() {
				// D332: the items are a help, never a condition: a request that had some and was answered 400 is made once more without them, at the same
				// effort. That it had them decides; the provider's words are not read.
				t.dropItems(ref)
				t.logFailed(step, attempt, ref, st.ErrorCode, me)
				if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomModelError, map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model, "attempt": attempt, "code": st.ErrorCode, "outcome": "retry_reasoning_items_off"})}); aerr != nil {
					return nil, st, aerr
				}
				continue
			}
			if thinkingWithTools && !offRetried && me.Code == "status" && me.Status == http.StatusBadRequest {
				// D174, the safety net: a provider that gives its reasoning back refused a thinking request with tools although everything it asked for
				// was sent (its rules may have moved, or a gap went unseen). The same candidate is asked once more with thinking off. The status and
				// the shape of the request decide; the provider's words are not read.
				offRetried, forceOff = true, true
				t.learnedThinks[ref.Provider+"/"+ref.Model] = true // D198: the candidate thinks, whatever the configuration says; the steps after this one do not find out by a 400
				t.logFailed(step, attempt, ref, st.ErrorCode, me)  // the first 400 stays on record, as for any other error
				if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{
					agui.Custom(agui.CustomModelError, map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model, "attempt": attempt, "code": st.ErrorCode, "outcome": "retry_thinking_off"}),
					agui.Custom(agui.CustomReasoningRejected, map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model})}); aerr != nil {
					return nil, st, aerr
				}
				continue
			}
			if me.Code == model.CodeOutputRunaway {
				// D60: what the failure message says, and the tokens the attempt spent, which the step row keeps if the step fails here
				t.runaway = runawayNote{limit: lim, bytes: runaway == nil, attempts: t.attempts}
				if runaway != nil {
					st.PromptTokens, st.CompletionTokens, st.StopReason = runaway.Usage.PromptTokens, runaway.Usage.CompletionTokens, runaway.StopReason
					t.runaway.tokens = runaway.Usage.CompletionTokens
				}
			}
			t.logFailed(step, attempt, ref, st.ErrorCode, me)
			// what happens after this attempt (D45, D56): "retry" the same candidate, the "next_candidate", or "stop" the step
			action, wait := "retry", time.Duration(0)
			switch {
			case !me.Retryable && me.Code != "transport":
				action = "stop"
				if t.ownFault(me, ref, refs[i+1:], refused) {
					action = "next_candidate" // the error is this candidate's own, not the request's (D56)
				}
			case !me.Retryable || s.streamed() || attempt >= policy.Attempts || (me.Code == model.CodeOutputRunaway && attempt >= model.MaxRunawayAttempts):
				action = t.afterRetries(refs[i+1:], refused)
			default:
				var ok bool
				if me.Code == model.CodeOutputRunaway {
					ok = true // the endpoint is well: the retry is not delayed
				} else if wait, ok = policy.Wait(attempt, me.RetryAfter); !ok {
					t.askedWait, t.askedCap = me.RetryAfter, policy.WithDefaults().MaxRetryAfter
					h.Log.Warn("model provider asked to wait longer than this host does", "provider", ref.Provider, "retryAfter", me.RetryAfter)
					action = t.afterRetries(refs[i+1:], refused)
				} else if d := t.rc.Run.DeadlineAt; !d.IsZero() && i < len(refs)-1 && !h.Now().Add(wait).Before(d) {
					action = t.afterRetries(refs[i+1:], refused) // the wait would outlive the run: the next candidate is asked now (with none left, the deadline ends the wait)
				}
			}
			if me.Detail != "" || action != "retry" {
				ev := map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model, "attempt": attempt, "code": st.ErrorCode, "outcome": action}
				if me.Fault != "" {
					ev["fault"] = me.Fault
				}
				if me.Code == model.CodeOutputRunaway {
					ev["limit"] = lim.tokens // D60: numbers only
					if runaway != nil {
						ev["completionTokens"] = runaway.Usage.CompletionTokens
					}
				}
				if aerr := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomModelError, ev)}); aerr != nil {
					return nil, st, aerr
				}
			}
			if action != "retry" {
				failed = append(failed, run.CandidateFailure{Provider: ref.Provider, Model: ref.Model, Code: st.ErrorCode})
				if me.Code == model.CodeContextLength {
					refused = max(refused, t.window(ref), 0)
				}
				if action == "stop" {
					st.Failed = failed
					return nil, st, finalErr(lastErr)
				}
				break
			}
			retryEvent := map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model,
				"attempt": attempt, "of": policy.Attempts, "code": st.ErrorCode, "waitMs": wait.Milliseconds(), "retryAfterMs": me.RetryAfter.Milliseconds()}
			if me.Code == model.CodeOutputRunaway {
				retryEvent["of"] = min(policy.Attempts, model.MaxRunawayAttempts)
				// D60: the same request would give the same loop from a server that decodes greedily
				if _, hasOff := ps.OffFragment(ref.Model); ps.Thinks(effort) && hasOff {
					// D174: temperature and the penalty do nothing in thinking mode; the retry thinks less instead. The event says what the retry is made
					// with: off only where the model has an off entry to send (D192)
					forceOff, effort = true, model.EffortOff
					retryEvent["effort"] = model.EffortOff
				}
				if temp, pres, ok := h.ModelOutput[ref.Provider+"/"+ref.Model].Sampling(t.def.Model.Temperature); ok {
					temperature, presence = &temp, &pres
					saysTemperature, saysPresence := true, true
					if r, ok := p.(model.SamplingReporter); ok { // D335: what is said of the retry is what its request will have
						saysTemperature, saysPresence = r.SendsSampling(model.Request{Model: ref.Model, Effort: effort, Temperature: temperature, PresencePenalty: presence})
					}
					if saysTemperature {
						retryEvent["temperature"] = temp
					}
					if saysPresence {
						retryEvent["presencePenalty"] = pres
					}
				}
			}
			if err := h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomModelRetry, retryEvent)}); err != nil {
				return nil, st, err
			}
			if !t.sleep(wait) {
				if t.callCtx.Err() == nil && t.stopping() {
					st.ErrorCode = "stopped" // D47: the wait ends, the retry is not made
					owe()
					return nil, st, errStopped
				}
				st.ErrorCode = t.interruptCode()
				return nil, st, errInterrupted
			}
		}
		if i < len(refs)-1 {
			h.Log.Warn("model provider failed, trying fallback", "provider", ref.Provider, "code", st.ErrorCode)
		}
	}
	if st.ErrorCode == "" {
		st.ErrorCode = "error"
	}
	st.Failed = failed
	return nil, st, finalErr(lastErr)
}

// window is the context window the HOST's configuration gives a candidate (D52), 0 when it says nothing.
func (t *turn) window(ref agent.ModelRef) int {
	return t.h.ModelContext[ref.Provider+"/"+ref.Model].Window
}

// windowAbove reports whether the configuration says the candidate's window is larger than than (>= 0). A window the
// configuration does not give is 0 and is never above anything.
func (t *turn) windowAbove(ref agent.ModelRef, than int) bool {
	return t.window(ref) > than
}

// afterRetries is what follows a candidate whose attempts are used up (D45): the next candidate that can still be asked,
// or the end of the step. refused is the largest window that refused the request as too big, -1 when none did (D56).
func (t *turn) afterRetries(later []agent.ModelRef, refused int) string {
	for _, r := range later {
		if refused < 0 || t.windowAbove(r, refused) {
			return "next_candidate"
		}
	}
	return "stop"
}

// logFailed puts a failed model call on record. What the provider said can quote the member's content, and a log is a copy nobody can erase from (D50 as changed by H6, design
// 5.4): the line says how much it said and the short names it gave the refusal (D426), never the words. A failure of which neither is known has no line.
func (t *turn) logFailed(step, attempt int, ref agent.ModelRef, code string, me *model.Error) {
	if me.Detail == "" && me.ProviderCode+me.ProviderParam+me.ProviderType == "" {
		return
	}
	t.h.Log.Warn("model call failed", append([]any{"run", t.claim.RunID, "step", step, "attempt", attempt, "provider", ref.Provider, "model", ref.Model, "code", code, "detail_bytes", len(me.Detail)}, providerNames(me)...)...)
}

func providerNames(me *model.Error) []any {
	return []any{"provider_code", me.ProviderCode, "provider_param", me.ProviderParam, "provider_type", me.ProviderType}
}

// ownFault decides what a non-retryable error of a candidate means for the next one (D56, the table in the ADR): true when
// the error belongs to that candidate and a later one can still be asked. A context-length refusal is the candidate's
// own only for a later candidate the configuration says has a larger window; a content-policy refusal and every error of
// the request itself end the step.
func (t *turn) ownFault(me *model.Error, ref agent.ModelRef, later []agent.ModelRef, refused int) bool {
	switch {
	case me.Code == model.CodeContextLength:
		return t.afterRetries(later, max(refused, t.window(ref), 0)) == "next_candidate"
	case me.Fault == model.FaultCandidate:
		return t.afterRetries(later, refused) == "next_candidate"
	}
	return false
}

// errorCode is the step's error code of a provider error.
// logAttempt records one request of the step: how long it took, when its first output came, how it ended (D54).
// It returns how the request ended, for the span of the call (D57).
func (t *turn) logAttempt(ref agent.ModelRef, latency time.Duration, timing model.Timing, err error, blocked bool, resp *model.Response) string {
	outcome := "ok"
	var me *model.Error
	switch {
	case blocked:
		outcome = "guard_blocked"
	case errors.As(err, &me):
		outcome = errorCode(me)
	case err != nil:
		outcome = "error"
	}
	e := map[string]any{"attempt": t.attempts, "provider": ref.Provider, "model": ref.Model, "outcome": outcome, "latencyMs": latency.Milliseconds()}
	addTiming(e, timing.FirstOutput, timing.FirstText, timing.AfterFirst)
	if resp != nil && resp.Usage.CompletionTokens > 0 {
		e["completionTokens"] = resp.Usage.CompletionTokens // D60: what the attempt generated, also when it was a runaway
	}
	t.attemptLog = append(t.attemptLog, e)
	return outcome
}

func addTiming(m map[string]any, first, text, after *time.Duration) {
	if first != nil {
		m["firstOutputMs"] = first.Milliseconds()
	}
	if text != nil {
		m["firstTextMs"] = text.Milliseconds()
	}
	if after != nil {
		m["afterFirstMs"] = after.Milliseconds()
	}
}

// usageEvent is the payload of idp.host/model.usage (D54): the step's tokens and latency as before, and, only where the
// provider or the adapter knew them, the time to first output, what the provider said about reuse and processing, and (when
// the step took more than one request) each request's own timing. An absent field is not known; it is never written as 0.
func (t *turn) usageEvent(step int, st run.Step, u model.Usage) map[string]any {
	m := map[string]any{"step": step, "provider": st.Provider, "model": st.Model,
		"promptTokens": u.PromptTokens, "completionTokens": u.CompletionTokens, "latencyMs": st.Latency.Milliseconds(), "attempts": t.attempts}
	addTiming(m, st.FirstOutput, st.FirstText, st.AfterFirst)
	if u.ReasoningTokens > 0 {
		m["reasoningTokens"] = u.ReasoningTokens
	}
	if u.EffortRequested != "" {
		m["effortRequested"] = u.EffortRequested
		m["effortApplied"] = u.EffortApplied
	}
	if u.CachedTokens != nil {
		m["cachedTokens"] = *u.CachedTokens
	}
	if u.CacheCreationTokens != nil {
		m["cacheCreationTokens"] = *u.CacheCreationTokens
	}
	if s := u.Server; s.Any() {
		sv := map[string]any{}
		if s.PromptN != nil {
			sv["promptN"] = *s.PromptN
		}
		if s.PromptMs != nil {
			sv["promptMs"] = *s.PromptMs
		}
		if s.CacheN != nil {
			sv["cacheN"] = *s.CacheN
		}
		if s.PredictedN != nil {
			sv["predictedN"] = *s.PredictedN
		}
		if s.PredictedMs != nil {
			sv["predictedMs"] = *s.PredictedMs
		}
		m["server"] = sv
	}
	if t.lastImages != nil { // D206: the images' estimate and what the provider's count leaves over, for the calibration of imagePixelsPerToken
		m["imageTokens"], m["imageResidualTokens"] = t.lastImages.tokens, t.lastImages.residual
	}
	if len(t.attemptLog) > 1 {
		m["attemptTimings"] = t.attemptLog
	}
	if len(st.Failed) > 0 { // D56: the candidates that did not answer before this one did
		failed := make([]map[string]any, 0, len(st.Failed))
		for _, f := range st.Failed {
			failed = append(failed, map[string]any{"provider": f.Provider, "model": f.Model, "code": f.Code})
		}
		m["failedCandidates"] = failed
	}
	return m
}

func errorCode(me *model.Error) string {
	switch {
	case me.Code == "status":
		return fmt.Sprintf("status_%d", me.Status)
	case me.Idle:
		return "idle_timeout" // D46
	}
	return me.Code
}

// retryPolicy is the retry policy toward the provider (D45).
func (h *Harness) retryPolicy(provider string) model.RetryPolicy {
	return h.Retry[provider].WithDefaults()
}

// sleep waits for d and reports whether it did: false when the deadline, a cancel or the worker's end came first (D46).
func (t *turn) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-t.callCtx.Done():
		return false
	case <-t.stop:
		return false
	}
}

// classify decides the initial state of each tool call of an assistant message (limits, the caller's own tools, the
// release's allow list, the confirmation policy) without writing anything; the caller stores the records with the message
// (D47). It returns the records, the events of the decisions (denied, confirmation required) and the confirmations the
// owner is asked for.
func (t *turn) classify(step int, msg agui.Message) ([]run.ToolCall, []agui.Event, []map[string]any) {
	h := t.h
	var records []run.ToolCall
	var events []agui.Event
	var interrupts []map[string]any
	now := h.Now()
	internalBefore := false  // D351: a call of this message that comes before is an internal one and was not refused
	toCompare := maxCompared // D424: what saying who wrote the arguments of this message's calls may cost
	for i, call := range msg.ToolCalls {
		args := call.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		canon, err := canonical.Canonical(json.RawMessage(args))
		if err != nil {
			canon = []byte(`{}`)
		}
		digest, _ := canonical.Digest(json.RawMessage(canon))
		tc := run.ToolCall{RunID: t.rc.Run.ID, ID: call.ID, Step: step, MessageID: msg.ID, Tool: call.Function.Name, Arguments: string(canon), ArgumentsSHA256: digest, CreatedAt: now}
		why, refusedBefore := t.mtRefused[call.ID]
		switch {
		case refusedBefore:
			// D237: judged before the step was written, whatever the call would have come to; no confirmation is asked of a call that is refused
			tc.State, tc.Result = run.CallDenied, refusalMemberText
			reason := "member_text_blocked"
			switch why.kind {
			case refusalUnknown:
				tc.Result, reason = "tool not available to this agent", "tool not available to this agent"
			case refusalHeldBack: // D290
				tc.Result, reason = refusalDeliveryUnavailable, "delivery_unavailable"
				t.deliveryEvent("withheld", reason)
			case refusalName: // D262: the shape of the name, not a word of it: its own text and code
				tc.Result, reason = fileNameRefused(why.reason), "file_name_refused"
			}
			events = append(events, agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": reason}))
		case i >= t.def.Limits.MaxToolCallsPerStep:
			tc.State, tc.Result = run.CallDenied, "too many tool calls in one step"
			events = append(events, agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": tc.Result}))
		case t.wrappingUp() && !t.delivers(tc.Tool):
			tc.State, tc.Result = run.CallDenied, "the run is wrapping up; only file delivery is available"
			events = append(events, agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": tc.Result}))
		case t.frontend[tc.Tool]:
			tc.State = run.CallFrontend
		case t.lg != nil && t.lg.withdrawn[tc.Tool]:
			tc.State, tc.Result = run.CallDenied, t.withdrawnText() // D153
			events = append(events, agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": "withdrawn"}))
		case !t.visible[tc.Tool] && !t.hostTool(tc.Tool):
			tc.State, tc.Result = run.CallDenied, "tool not available to this agent"
			events = append(events, agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": tc.Result}))
		case t.marked[tc.Tool] && !t.screened():
			// D51: the gateway lists this tool as external now, but the run was created without screening its context for a
			// tool that sends content out (the catalogue changed since, or was not as the HOST read it): the call is refused,
			// before any confirmation is asked, and the rest of the run goes on
			tc.State, tc.Result = run.CallDenied, "not run: the gateway now marks this tool as one that sends content outside the enterprise, and this run was created without its context being screened for such a tool; start a new run"
			events = append(events, agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": tc.Result, "marked": true}))
		case t.held(tc.Tool, internalBefore):
			tc.State, tc.Result = run.CallDenied, t.internalReadText()
			events = append(events, t.flowRefused(tc, refusedInternalRead))
		case t.waitsForMember(tc.Tool):
			read, origin := t.flow.read != "" || internalBefore, ""
			if t.guarded(tc.Tool) {
				origin = t.addressOrigin(canon) // D355
			}
			if read && unseen(origin) {
				if t.flow.asked >= maxUnseenAddresses { // D356
					tc.State, tc.Result = run.CallDenied, refusalAddressLimit
					events = append(events, t.flowRefused(tc, refusedAddressLimit))
					break
				}
				t.flow.asked++
			}
			tc.State = run.CallPendingConfirmation
			tc.ConfirmationTTL = time.Duration(t.def.Limits.ConfirmationTimeoutSeconds) * time.Second
			tc.ConfirmationExpiresAt = now.Add(tc.ConfirmationTTL) // (what the event shows: the store writes the one that counts, from the database's clock, D267)
			if d := t.rc.Run.DeadlineAt; !d.IsZero() && d.Before(tc.ConfirmationExpiresAt) {
				tc.ConfirmationExpiresAt = d // D35: a decision after the run's deadline could not be used
			}
			required := map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "arguments": json.RawMessage(canon), "expiresAt": tc.ConfirmationExpiresAt.UTC().Format(time.RFC3339)}
			if t.def.Confirmation.For(tc.Tool) != agent.ConfirmConfirm {
				required["requiredBy"] = "host" // D44: the HOST's configuration, not the release
			}
			if t.guarded(tc.Tool) {
				required["internalDataRead"] = read
				if origin != "" {
					required["addressOrigin"] = origin
				}
				if origins := t.argumentOrigins(canon, &toCompare); origins != nil {
					required["argumentOrigins"] = origins // D424
				}
			}
			events = append(events, agui.Custom(agui.CustomConfirmationRequired, required))
			interrupts = append(interrupts, map[string]any{"type": "confirmation", "toolCallId": tc.ID, "tool": tc.Tool, "arguments": json.RawMessage(canon), "expiresAt": tc.ConfirmationExpiresAt.UTC().Format(time.RFC3339)})
		default:
			tc.State = run.CallConfirmed
		}
		if tc.State != run.CallDenied && t.internal(tc.Tool) {
			internalBefore = true
		}
		records = append(records, tc)
	}
	return records, events, interrupts
}

// dispatch executes the automatic calls of a step whose records are stored and decides how the turn rests. It returns
// "" to continue the loop, or the status the run was left in.
func (t *turn) dispatch(records []run.ToolCall, interrupts []map[string]any) (string, error) {
	h := t.h
	frontend, stopped := false, false
	for i := 0; i < len(records); i++ {
		tc := records[i]
		if end := t.groupEnd(records, i); end > i {
			// D53: consecutive calls that only read run at once; their answers are written in the order of the calls
			switch err := t.executeGroup(records[i:end]); {
			case errors.Is(err, errStopped):
				stopped = true // the calls of the group that were not started stay CONFIRMED for the next worker
			case errors.Is(err, errInterrupted):
				return "", t.abandon(records, end-1)
			case err != nil:
				return "", err
			}
			i = end - 1
			continue
		}
		switch tc.State {
		case run.CallDenied:
			// the reason was decided by classify and stored with the record (D47), so a worker that finds the record
			// unanswered answers it the same way
			if err := t.answerDenied(tc, tc.Result); err != nil {
				return "", err
			}
		case run.CallConfirmed:
			if _, err := t.execute(tc); err != nil {
				if errors.Is(err, errStopped) {
					stopped = true // boundary 4 (D47): this call and the ones after it stay CONFIRMED for the next worker
					continue
				}
				if errors.Is(err, errInterrupted) {
					err = t.abandon(records, i)
				}
				return "", err
			}
		case run.CallFrontend:
			frontend = true
			if err := t.sending(tc); err != nil { // D350: its answer comes with a later run; the call goes out with this one
				return "", err
			}
		}
	}
	if len(interrupts) > 0 {
		// calls waiting for the member end the turn as always, also when the worker was told to stop: the stream needs its
		// interrupt, and a CONFIRMED call that was not started runs when the run resumes after the decisions
		if err := h.Store.Finish(t.ctx, t.claim, run.StatusAwaitingInput, "", "", []agui.Event{agui.RunFinished(t.rc.Run.ThreadID, t.rc.Run.ID, agui.OutcomeInterrupt, interrupts)}); err != nil {
			return "", err
		}
		return run.StatusAwaitingInput, nil
	}
	if stopped {
		return "", errStopped
	}
	if frontend {
		return run.StatusCompleted, t.complete()
	}
	if t.waiting {
		// the stream stays open: no RUN_FINISHED until the sub-agents end and this run resumes
		if err := h.Store.Finish(t.ctx, t.claim, run.StatusAwaitingSubagent, "", "", nil); err != nil {
			return "", err
		}
		return run.StatusAwaitingSubagent, nil
	}
	return "", nil
}

// abandon answers the calls of the step that come after the one the deadline or a cancel interrupted (D46): they will not
// run, and the thread must not keep an assistant message whose tool calls nothing answers. A call waiting for the
// member's confirmation is left as it is, as it is when a run is canceled while it waits. It returns errInterrupted.
func (t *turn) abandon(records []run.ToolCall, after int) error {
	if !t.ours() {
		return errInterrupted
	}
	for _, tc := range records[after+1:] {
		var err error
		switch tc.State {
		case run.CallConfirmed:
			err = t.answer(tc, run.CallFailed, "", "not run: "+t.interruptReason()+" before this call started")
		case run.CallDenied:
			err = t.answer(tc, run.CallDenied, "", "not run: the run ended before this call was handled")
		}
		if err != nil {
			return err
		}
	}
	return errInterrupted
}

// externalToolPatterns are the gateways' external-tool patterns by gateway name, for the store to judge a child's release.
// The tools the gateway marks external in this turn's listing count as patterns for the gateway the run uses (D51), so a
// child that may call one is judged as one that may call a tool the operator lists.
func (t *turn) externalToolPatterns() map[string][]string {
	out := map[string][]string{}
	for name, g := range t.h.Gateways {
		if len(g.ExternalTools) > 0 {
			out[name] = append([]string(nil), g.ExternalTools...)
		}
	}
	if gw := t.def.Tools.Gateway; gw != "" {
		for name := range t.marked {
			out[gw] = append(out[gw], escapePattern(name))
		}
	}
	return out
}

// escapePattern makes a tool name a path.Match pattern that matches that name only.
func escapePattern(name string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(name)
}

// screened reports whether what the run was given was screened against the sensitivity ceiling when it was created, for
// a model or a tool outside the enterprise or a sub-agent (D43, D44, D48), or is not the parent's unscreened context (a
// child that has an outward tool is not handed it). Such a run may call a tool that sends content out.
func (t *turn) screened() bool {
	return t.rc.Run.Input.ExternalTools || t.rc.Run.Input.ContextCeiling != ""
}

// callableMarked lists the gateway-marked tools of this turn that the run may call, sorted.
func (t *turn) callableMarked() []string {
	if !t.screened() {
		return nil
	}
	var out []string
	for name := range t.marked {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// hasOutwardTools reports whether the run has a tool that sends content outside the enterprise: its release does by
// what the HOST decided at creation (D44), or the gateway lists one now that the run may call (D51).
func (t *turn) hasOutwardTools() bool {
	if t.rc.Run.Input.ExternalTools {
		return true
	}
	if !t.screened() {
		return false
	}
	for name := range t.external {
		if t.visible[name] {
			return true
		}
	}
	return false
}

// hostRequiresConfirmation reports whether the HOST's configuration makes calls of the tool wait for the member
// whatever the release's confirmation policy says (D44; platform ADR-0003 D8). It applies to gateway tools only: a
// caller's own tool and the HOST's reserved tools are not the gateway's.
func (t *turn) hostRequiresConfirmation(tool string) bool {
	gw := t.h.Gateways[t.def.Tools.Gateway]
	return gw != nil && t.visible[tool] && agent.MatchesTool(gw.ConfirmTools, tool)
}

// hostTool reports whether the HOST itself serves the tool in this turn.
func (t *turn) hostTool(name string) bool {
	if _, ok := t.subagents[name]; ok {
		return true
	}
	return (name == agent.ResourceReadTool && len(t.resources) > 0) || t.knowledgeOn(name)
}

// guardedMessages assembles what the model reads this step: the input-guard preamble when wrapping is
// on, the caller's context and the thread, with tool results and context passed through the
// release's input guard (D27). Findings are reported once per turn, on the run's stream.
func (t *turn) guardedMessages() ([]agui.Message, error) {
	in := t.def.Guards.Input
	var msgs []agui.Message
	var events []agui.Event
	t.imageHints = nil
	// D44: tool results of a run that may call a tool sending content outside the enterprise are always wrapped as
	// untrusted. A release is immutable while the HOST's configuration is not, so the release's "off" is overridden here
	// and not refused when the release is published.
	// D65: so are the results of the knowledge tools, which are document text
	// D422: and those of a run that briefs a sub-agent in structure: its text could imitate the HOST's note that follows it
	if knowledge := t.hasKnowledgeTools() || t.historyHasKnowledge(); in.ToolResults == guard.ModeOff && (t.hasOutwardTools() || knowledge || t.briefed()) {
		in.ToolResults = guard.ModeWrap
		if !t.flagged["raised"] {
			t.flagged["raised"] = true
			why := "the run has tools that send content outside the enterprise"
			if !t.hasOutwardTools() {
				why = "the run has knowledge tools, or the thread holds results of them, which are document text"
				if !knowledge {
					why = "the run gives a sub-agent a structured brief, or the thread holds the result of one, whose text could imitate the HOST's note on it"
				}
			}
			raised := map[string]any{"configured": guard.ModeOff, "applied": guard.ModeWrap, "reason": why}
			if marked := t.callableMarked(); len(marked) > 0 { // D51: say when it is the gateway's marker
				raised["marked"] = marked
			}
			events = append(events, agui.Custom(agui.CustomInputGuardRaised, raised))
		}
	}
	if in.ToolResults != guard.ModeOff || in.Context != guard.ModeOff {
		msgs = append(msgs, agui.Message{ID: "guard", Role: agui.RoleDeveloper, Content: guard.Preamble})
	}
	report := func(key, source, id string, findings []guard.Finding, blocked bool) {
		if len(findings) == 0 || t.flagged[key] {
			return
		}
		t.flagged[key] = true
		outcome := "flagged"
		if blocked {
			outcome = "blocked"
		}
		t.guardMetric("input", outcome)
		events = append(events, agui.Custom(agui.CustomGuardFlagged, map[string]any{"source": source, "id": id, "outcome": outcome, "findings": findings}))
	}
	for i, c := range t.rc.Run.Input.Context {
		if c.Value == "" {
			continue
		}
		value, findings := guard.Apply(in.Context, "context", c.Value)
		report(fmt.Sprintf("ctx:%d", i), "context", c.Description, findings, in.Context == guard.ModeBlock)
		msgs = append(msgs, agui.Message{ID: "ctx", Role: agui.RoleDeveloper, Content: c.Description + "\n" + value})
	}
	if note := t.filesNote(); note != "" {
		msgs = append(msgs, agui.Message{ID: "files", Role: agui.RoleDeveloper, Content: note})
	}
	t.ensureLimits()
	tools := t.modelTools()
	// D52: what is not the thread, estimated; then what the model reads of the thread is decided against the water mark
	base := requestTokens(t.def.Instructions, msgs, tools)
	keep := t.limits.KeepNotes && t.limits.Window > 0
	noteTokens := 0.0
	if keep {
		if n := len(t.notes); n > 0 && t.notes[n-1].step == t.step { // this step's note, of an earlier call of the same step
			t.notes = t.notes[:n-1]
		}
		for _, k := range t.notes {
			noteTokens += msgTokens(k.msg)
		}
		base += noteTokens
	}
	wrapTokens := 0.0
	if in.ToolResults != guard.ModeOff {
		wrapTokens = ctxwin.Tokens(guard.Wrap("tool_result", ""))
	}
	view := t.shape(base, wrapTokens, noteTokens)
	if view.drop {
		t.notes = nil
	}
	nextNote := 0
	// D79: the results of the caller's own tools are untrusted text like any other, in a thread that numbers
	frontendCall := map[string]bool{}
	if t.numbering() {
		for _, m := range t.messages {
			for _, c := range m.ToolCalls {
				if t.frontend[c.Function.Name] {
					frontendCall[c.ID] = true
				}
			}
		}
	}
	for _, s := range answersInPlace(t.messages) { // D406: every call with its answer; a call and its answers have one place, so no note comes between them
		m := s.msg
		for nextNote < len(t.notes) && t.notes[nextNote].after <= s.at { // D59: a note stays where it was written: after the thread as it was then
			msgs = append(msgs, t.notes[nextNote].msg)
			nextNote++
		}
		if s.filler {
			msgs = append(msgs, m) // the HOST's own words: not wrapped as untrusted
			continue
		}
		body := m.Content
		if s, ok := view.results[m.ID]; ok {
			body = s
		}
		if m.Role == agui.RoleTool && frontendCall[m.ToolCallID] {
			m.Content, _ = run.Neutralise(m.Content)
			body, _ = run.Neutralise(body)
		}
		m = view.withShownArguments(m)
		if m.Role == agui.RoleTool && m.Content != "" && in.ToolResults != guard.ModeOff { // an error-only result is the HOST's own text
			// the controls look at the whole result; what is shortened is what is shown inside the wrapper (D52)
			content, findings := guard.ApplyView(in.ToolResults, "tool_result", m.Content, body)
			report("tool:"+m.ID, "tool_result", m.ToolCallID, findings, in.ToolResults == guard.ModeBlock)
			m.Content = content
		} else {
			m.Content = body
		}
		if m.Role == agui.RoleTool && m.Content == "" && m.Error != "" && upstreamError(m.Host) {
			// D168: the words of an error that came from the gateway, the tool's service or a remote agent (D427) are theirs: untrusted, like a result
			wrapped := guard.Wrap("tool_error", m.Error)
			if in.ToolResults != guard.ModeOff { // like a result: the findings are reported, and block mode withholds it
				var findings []guard.Finding
				wrapped, findings = guard.ApplyView(in.ToolResults, "tool_error", m.Error, m.Error)
				report("tool:"+m.ID, "tool_error", m.ToolCallID, findings, in.ToolResults == guard.ModeBlock)
			}
			m.Content, m.Error = "error: "+wrapped, wrapped // both: the wires of Gemini and of a harness worker send the error apart (D427)
		}
		if m.Role == agui.RoleTool && m.Host != nil && m.Host.Advice != "" && (m.Host.AdviceKind == "" || m.Host.Run == t.rc.Run.ID) { // D211: the progress advice is for the run that earned it
			// D157: the HOST's advice is read after the result and outside what is untrusted, so that no result can write it
			if m.Content == "" && m.Error != "" {
				m.Content = "error: " + m.Error
			}
			m.Content += "\n\n" + m.Host.Advice
		}
		msgs = append(msgs, m)
		if ph, ok := imagePlaceholder(m, nil); ok && m.Host.Run != t.rc.Run.ID { // D202: an earlier run's images are a few words in place of the pictures (D342: for a candidate that is shown one again, not of that one)
			t.imageHints = append(t.imageHints, imageHint{at: len(msgs), message: m})
			msgs = append(msgs, ph)
		}
	}
	for ; nextNote < len(t.notes); nextNote++ {
		msgs = append(msgs, t.notes[nextNote].msg)
	}
	t.hint, t.viewRaw = "", requestTokens(t.def.Instructions, msgs, tools)
	t.viewFixed = t.viewRaw * t.corr.Factor()
	if t.limits.Window > 0 && (t.viewFixed >= float64(t.limits.Hint) || t.batch.told) { // D52: the context is filling; say so, where the budget hint is (D58: and keep saying it once the shortening is at its bottom and the estimate has reached the hint)
		t.hint = contextHint(int(t.viewFixed), t.limits.Window)
	}
	if t.step > 0 { // D41: last, so the thread before it stays a stable prefix; not stored
		note := agui.Message{ID: "budget", Role: agui.RoleDeveloper, Content: t.budgetNote()}
		msgs = append(msgs, note)
		if keep { // D59: the note stays in the view at the next steps, where it is
			t.notes = append(t.notes, keptNote{after: len(t.messages), step: t.step, msg: note})
		}
		t.viewRaw += msgTokens(note)
		t.viewFixed = t.viewRaw * t.corr.Factor()
	}
	if t.limits.Window > 0 {
		events = append(events, t.viewEvent(t.step, view, t.viewRaw, t.viewFixed, t.hint != ""))
	}
	if len(events) > 0 {
		if err := t.h.Store.AppendEvents(t.ctx, t.claim, events); err != nil {
			return nil, err
		}
	}
	return agui.WithoutHost(msgs), nil // D169: the HOST's notes on the thread's messages are not the provider's
}

// ensureLimits resolves the thresholds for a turn that was built without them.
func (t *turn) ensureLimits() {
	if t.limits.ToolResultBytes == 0 {
		t.limits = t.h.limitsFor(t.def)
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", (n+512)>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// guardOutput applies the output guard to a completed answer (D28): blocked patterns over the whole
// text, redaction, then the external classifier. It rewrites the message's content in place.
func (t *turn) guardOutput(resp *model.Response) error {
	content := resp.Message.Content
	if content == "" {
		return nil
	}
	if t.def.Output != nil {
		// D130: the patterns see the raw text, every decoded string and the strings joined by a line break, so that an escape cannot hide a
		// word; and a redaction would break the JSON, so a hit blocks and nothing is rewritten
		texts := append([]string{content, strings.Join(t.structDoc.Values, "\n")}, t.structDoc.Strings...)
		for _, x := range texts {
			if rule := t.output.Check(x); rule != "" {
				return &guardBlock{rule: rule, detail: "the answer matched a blocked pattern"}
			}
			if _, n := t.output.Redact(x); n > 0 {
				t.guardMetric("output", "blocked")
				return &guardBlock{rule: "redaction", detail: "the answer holds text the release redacts, which a structured answer cannot be"}
			}
		}
	}
	if rule := t.output.Check(content); rule != "" {
		return &guardBlock{rule: rule, detail: "the answer matched a blocked pattern"}
	}
	if redacted, n := t.output.Redact(content); n > 0 {
		resp.Message.Content = redacted
		t.guardMetric("output", "redacted")
	}
	og := t.def.Guards.Output
	if og.Classifier == "" {
		return nil
	}
	c := t.h.Classifiers[og.Classifier]
	var verdict guard.Verdict
	var err error
	if c == nil {
		err = fmt.Errorf("%w: classifier %s is not configured on this host", guard.ErrClassifier, og.Classifier)
	} else {
		cctx, cancel := context.WithTimeout(t.callCtx, t.h.ToolTimeout)
		verdict, err = c.Classify(cctx, resp.Message.Content)
		cancel()
	}
	if err != nil && t.callCtx.Err() != nil {
		return errInterrupted
	}
	if err != nil {
		t.guardMetric("output", "classifier_error")
		if og.OnError == guard.OnErrorBlock {
			return &guardBlock{rule: "classifier:" + og.Classifier, detail: err.Error()}
		}
		t.h.Log.Warn("output classifier failed, answer released (onError=allow)", "classifier", og.Classifier, "error", err)
		return t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomGuardFlagged, map[string]any{"source": "classifier", "id": og.Classifier, "outcome": "error", "detail": err.Error()})})
	}
	if !verdict.Allow {
		return &guardBlock{rule: "classifier:" + og.Classifier, detail: strings.Join(verdict.Categories, ",")}
	}
	return nil
}

// verifyContext re-checks the run's CMI package before a later step (CMI ADR-0001 D24): a stale
// package is reported (continue), replaced by a fresh resolve (refresh, static credential only) or
// fails the run (fail), as the release's context.onStale says. A CMI that cannot answer is reported
// and the step proceeds; the package it drew on was valid when the run started.
// cmiKey is the HOST's own CMI credential: minted on demand when it is configured that way (D36), the
// static key otherwise, and "" when it cannot be obtained (the caller then skips what needs it).
func (h *Harness) cmiKey(ctx context.Context) string {
	if h.CMIToken == nil {
		return h.CMIKey
	}
	tok, err := h.CMIToken(ctx)
	if err != nil {
		return ""
	}
	return tok
}

func (t *turn) verifyContext() (bool, error) {
	pkgID := t.rc.Run.ContextPackageID
	if pkgID == "" || t.h.CMI == nil || t.contextVerified {
		return false, nil
	}
	key := t.h.cmiKey(t.callCtx)
	if key == "" {
		return false, nil
	}
	v, err := t.h.CMI.Verify(t.callCtx, key, pkgID)
	if err != nil && t.callCtx.Err() != nil {
		return true, errInterrupted
	}
	if err != nil {
		t.contextVerified = true // once per run; the CMI is not asked again
		return false, t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomContextStale, map[string]any{"packageId": pkgID, "verified": false, "reason": sanitize(err)})})
	}
	if !v.Stale {
		return false, nil
	}
	t.contextVerified = true
	mode := t.def.Context.OnStale
	if mode == "" {
		mode = "continue"
	}
	var refreshEvents []agui.Event
	event := map[string]any{"packageId": pkgID, "verified": true, "staleItems": v.StaleItems, "redacted": v.Redacted, "onStale": mode}
	if mode == "fail" {
		if err := t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomContextStale, event)}); err != nil {
			return true, err
		}
		return true, t.h.fail(t.ctx, t.claim, run.FailContext, fmt.Sprintf("the context package %s went stale (%d items)", pkgID, len(v.StaleItems)))
	}
	if mode == "refresh" {
		query := ""
		for i := len(t.rc.Messages) - 1; i >= 0; i-- {
			if m := t.rc.Messages[i]; m.Role == agui.RoleUser && m.Kind != agui.KindInterjection && m.Content != "" { // D405: the question the run was started with
				query = cmiclient.CutBytes(m.Content, 4096)
				break
			}
		}
		if q := t.rc.Run.Input.ContextQuery; q != "" {
			query = q // the question the first retrieval used, as the rewrite made it (D66)
		}
		if query != "" {
			req := cmiclient.Request{Query: query, Purpose: t.def.Context.Purpose, Kinds: t.def.Context.Kinds, Sources: t.def.Context.Sources}
			req.Scope = &struct {
				Kind string `json:"kind"`
				ID   string `json:"id,omitempty"`
			}{Kind: "thread", ID: t.rc.Run.ThreadID}
			pkg, err := t.h.CMI.Resolve(t.callCtx, key, req)
			if err != nil && t.callCtx.Err() != nil {
				return true, errInterrupted
			}
			if err == nil {
				kept := t.rc.Run.Input.Context[:0:0]
				for _, c := range t.rc.Run.Input.Context {
					if !strings.HasPrefix(c.Description, "CMI ") && c.Description != cmiclient.ContextCMIWithheld {
						kept = append(kept, c)
					}
				}
				// D70: the refreshed entries are numbered from the run tree's counter, so that no number means two things (only a run that
				// numbered its first package, or has the tools, numbers: a release without them sees the old text). The numbers the
				// replaced entries had stay with the thread's earlier results; the new ones are not given again.
				items := pkg.Items
				var screen *cmiclient.Screening
				// D44: the refresh applies the screen the run was created under, with the ceiling recorded then
				if ceiling := t.rc.Run.Input.ContextCeiling; ceiling != "" {
					s := cmiclient.Screen(pkg.Items, ceiling)
					screen, items = &s, s.Kept
				}
				first := 0
				if len(t.kTools) > 0 || t.contextNumbered() {
					_, after := cmiclient.ContextFrom(items, 1)
					if count := after - 1; count > 0 {
						f, err := t.h.Store.CiteContext(t.ctx, t.claim, count, func(first int) []run.Source { return cmiclient.KnowledgeSources(items, first) })
						if err != nil {
							return true, err
						}
						first = f
					}
				}
				var entries []agui.Context
				var next int
				if screen != nil {
					entries, next = screen.ContextFrom(first)
					if screen.Withheld > 0 {
						event["refreshedWithheld"] = screen.Withheld
						refreshEvents = append(refreshEvents, screen.Event(t.rc.Run.Input.ContextTrigger, t.rc.Run.Input.ContextVia))
					}
				} else {
					entries, next = cmiclient.ContextFrom(items, first)
				}
				t.rc.Run.Input.Context = append(kept, entries...)
				event["refreshedPackageId"], event["refreshedItems"] = pkg.PackageID, len(pkg.Items)
				if first > 0 {
					event["firstIndex"], event["numbered"] = first, next-first
				}
			} else {
				event["refreshError"] = sanitize(err)
			}
		}
	}
	return false, t.h.Store.AppendEvents(t.ctx, t.claim, append([]agui.Event{agui.Custom(agui.CustomContextStale, event)}, refreshEvents...))
}

// interruptedEvent is the stream's record that a tool call was cut short (D47): resent says whether it was sent to the
// tool again or answered to the model as interrupted, reason why it was cut short: worker_stopped (the worker that
// began it stopped or died; seen by the worker that resumes the run), deadline or canceled (D46).
func (t *turn) interruptedEvent(tc run.ToolCall, resent bool, reason string) agui.Event {
	return agui.Custom(agui.CustomToolInterrupted, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "resent": resent, "reason": reason})
}

// mayResend reports whether a call found EXECUTING by the worker that resumes the run may be sent again (D47). The
// HOST cannot tell a call that was never delivered from one that was done and whose result was lost, so it repeats a call
// only where repeating does no harm: a gateway tool that, as the gateway lists it now, is read-only or idempotent and that
// the operator did not name in neverResendTools; the HOST's own resource__read, which only reads the release. A tool the
// gateway no longer lists (t.repeatable is built from the listing of this turn), or lists without either annotation, is
// not repeated; neither is a remote agent (A2A), whose
// work the HOST cannot see or undo. A local sub-agent call is DELEGATED, never EXECUTING; should one be found EXECUTING anyway, it is not sent again
// (a second child run is not harmless).
func (t *turn) mayResend(tc run.ToolCall) bool {
	if _, ok := t.subagents[tc.Tool]; ok {
		return false // a remote agent's work cannot be seen or undone, and a second child run is not harmless either
	}
	if tc.Tool == agent.ResourceReadTool && t.resources != nil {
		return true
	}
	if strings.HasPrefix(tc.Tool, agent.KnowledgeToolPrefix) {
		return t.knowledgeOn(tc.Tool) // only the HOST serves it, and only when it serves it; never a gateway tool
	}
	if t.knowledgeOn(tc.Tool) {
		return true // it only reads: the CMI is asked again and the package of the call that was lost was never recorded (D65)
	}
	if t.gateway == nil || agent.MatchesTool(t.gateway.NeverResendTools, tc.Tool) {
		return false
	}
	return t.repeatable[tc.Tool]
}

// resumeExecuting handles a call that was EXECUTING when the worker before this one stopped (D47): sent again when
// mayResend says repeating does no harm, otherwise answered to the model as a tool error that says the outcome is
// unknown. Either way the stream gets idp.host/tool.interrupted, so that an operator can see every repetition.
func (t *turn) resumeExecuting(tc run.ToolCall) error {
	resend := t.mayResend(tc)
	ev := t.interruptedEvent(tc, resend, "worker_stopped")
	t.h.Log.Warn("tool call was in progress when the worker stopped", "run", t.claim.RunID, "toolCall", tc.ID, "tool", tc.Tool, "resent", resend)
	if resend {
		if t.stopping() {
			return errStopped
		}
		if m, ok := t.h.Metrics.(interruptionMetrics); ok {
			m.ToolInterrupted(true, "worker_stopped")
		}
		if err := t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{ev}); err != nil {
			return err
		}
		_, err := t.execute(tc)
		return err
	}
	if m, ok := t.h.Metrics.(interruptionMetrics); ok {
		m.ToolInterrupted(false, "worker_stopped")
	}
	if strings.HasPrefix(tc.Tool, agent.KnowledgeToolPrefix) {
		// a knowledge tool only reads: there is nothing to check, it may simply be called again
		return t.answerWith(tc, run.CallFailed, "", "interrupted: the turn that was running this call ended while it was running; this tool only reads, so call it again if you still need it", ev)
	}
	return t.answerWith(tc, run.CallFailed, "", "interrupted: the turn that was running this call ended while it was running (its worker stopped, died or lost the database); the tool may or may not have completed it, "+
		"so its outcome is unknown. Check whether it was done before doing it again", ev)
}

// hasAssistantMessage says whether the thread so far has a message of the model's.
func (t *turn) hasAssistantMessage() bool {
	for _, m := range t.messages {
		if m.Role == agui.RoleAssistant {
			return true
		}
	}
	return false
}
