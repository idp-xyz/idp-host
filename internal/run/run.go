// Package run holds the HOST's run model (ADR-0001 D3): the persisted state machine, its event log,
// its tool calls and the claim a worker holds while it executes a run.
package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
)

// Status of a run.
const (
	StatusQueued        = "QUEUED"
	StatusRunning       = "RUNNING"
	StatusAwaitingInput = "AWAITING_INPUT"
	// StatusAwaitingSubagent: the run delegated to sub-agents and rests until they end (D22). It is
	// not claimable, counts as active, and its event stream stays open (no RUN_FINISHED).
	StatusAwaitingSubagent = "AWAITING_SUBAGENT"
	StatusCompleted        = "COMPLETED"
	StatusFailed           = "FAILED"
	StatusCanceled         = "CANCELED"
)

// PurposeEvaluation marks a run the HOST created to judge an evaluation case of a release (D26). Such
// runs do not count against the tenant's concurrency.
const PurposeEvaluation = "evaluation"

// Terminal reports whether status is final.
func Terminal(status string) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCanceled
}

// Overdue reports whether a run with this deadline is out of time at now (a zero deadline never is).
func Overdue(deadline, now time.Time) bool {
	return !deadline.IsZero() && !now.Before(deadline)
}

// Tool call states.
const (
	CallPendingConfirmation = "PENDING_CONFIRMATION"
	CallConfirmed           = "CONFIRMED"
	CallRejected            = "REJECTED"
	CallExpired             = "EXPIRED"
	CallExecuting           = "EXECUTING"
	CallDone                = "DONE"
	CallFailed              = "FAILED"
	CallFrontend            = "FRONTEND"  // a tool of the caller; the HOST never executes it
	CallDenied              = "DENIED"    // not allowed by the release or not visible at the gateway
	CallDelegated           = "DELEGATED" // a sub-agent run was created for it; answered when that run ends (D22)
)

// Failure codes.
const (
	FailStepLimit     = "STEP_LIMIT"
	FailTimeout       = "RUN_TIMEOUT"
	FailModel         = "MODEL_ERROR"
	FailGateway       = "GATEWAY_ERROR"
	FailCredential    = "CREDENTIAL_EXPIRED"
	FailBudget        = "BUDGET_EXCEEDED"
	FailInternal      = "INTERNAL"
	FailReleaseGone   = "RELEASE_UNAVAILABLE"
	FailGuard         = "GUARD_BLOCKED"  // the output guard refused the model's answer (D28)
	FailOutputInvalid = "OUTPUT_INVALID" // a structured answer did not conform to the release's schema on any attempt (D131)
	FailToolLoop      = "TOOL_LOOP"      // the model went on calling tools the HOST had withdrawn, and its provider could not be told to call none (D165)
	FailContext       = "CONTEXT_STALE"  // the CMI package the run drew on went stale and the release said fail (CMI D24)
	// The failures of a surface (D300, D303): a data tool that may not be used (found before the model is asked), and data that could not be had.
	FailSurfaceSource = "surface.source_unusable"
	FailSurfaceFetch  = "surface.fetch_failed"
)

// Refusal is a store decision against a worker's request (quota, missing release) as opposed to an
// infrastructure failure: the harness reports it to the model as a tool error and continues.
type Refusal struct {
	Code    string
	Message string
}

// Error implements error.
func (r *Refusal) Error() string { return r.Code + ": " + r.Message }

// ErrFenced is returned to a worker whose claim is no longer valid (lease expired and re-claimed,
// run canceled or finished by someone else). The worker stops without writing anything.
var ErrFenced = errors.New("claim is no longer valid")

// ErrMessageExists and ErrCallIDRepeated are what the store's conflicts unwrap to when a message has the id of another of its thread and when a tool call has
// the id of another of its run (D325): conflicts that stay, however often the write is made again. The error itself is the store's, for the API.
var (
	ErrMessageExists  = errors.New("the thread has a message of this id")
	ErrCallIDRepeated = errors.New("the run has a tool call of this id")
)

// ErrStepLimit is returned by StartStep when the release's step limit is reached.
var ErrStepLimit = errors.New("step limit reached")

// Failure is a run-level failure with a stable code (see the Fail* constants).
type Failure struct {
	Code    string
	Message string
}

// Error implements error.
func (f *Failure) Error() string { return f.Code + ": " + f.Message }

// Context is everything a worker needs to continue a run.
type Context struct {
	Run       Run
	Release   *agent.Document
	Messages  []agui.Message
	RunFrom   int        // the place of the run's first message: a thread has one run at a time, so the run's messages are the last ones (D405)
	ToolCalls []ToolCall // unresolved: pending, confirmed, rejected, expired or delegated but not yet answered
	// LastCalls are the records, in any state, of the tool calls of the thread's last assistant message that has tool
	// calls. Data written before D47 (the message and its calls in two transactions, a call's state and its tool message in
	// two) may lack the records of some of them or the tool messages of finished ones; the harness repairs it from this.
	LastCalls       []ToolCall
	BlockedPatterns []string // the tenant policy's blocked output patterns (D28)
	// ThreadNumbered: the thread of the run's tree has a citation counter that has given numbers (D77): every run of it numbers, neutralises
	// and is checked, whatever its release has.
	ThreadNumbered bool
	// ReasoningBytes is what the thread already holds of provider state (D174), for the per-thread cap; ReasoningNoted says that the thread was told
	// once that its reasoning cannot be given back; ReasoningReplayOff is the tenant policy that turns the replay off. Messages carry State.
	ReasoningBytes     int
	ReasoningNoted     bool
	ReasoningReplayOff bool
}

// Answer is what a tool call came to, as the store writes it (D47): the call's final state, its tool message, the sources the result
// carried and the events, in one transaction.
type Answer struct {
	State   string
	Result  string // the content of the tool message (an error's text when IsError and there is no result)
	IsError bool
	Msg     agui.Message
	Src     *SourceBatch
	Events  []agui.Event
	// Used is how many numbers of the tree's counter the answer took, first .. first+Used-1 (D70). The store moves the counter by
	// exactly this, in the same transaction, so that the numbers a model has read are the numbers the counter has given and a call
	// that is answered once numbers once.
	Used int
}

// CiteFunc makes the answer to a tool call once the tree's counter is held (D70): first is the number the next source of the tree
// gets, tree what the tree already numbered. It runs inside the store's transaction, with the counter's row locked, so it must only
// compute: no call to another service, no wait, and it may be called more than once.
type CiteFunc func(first int, tree *TreeNumbers) (Answer, error)

// TreeNumbers is what the thread's counter already numbered that a later result may share (D70, D71, D73): a web address read again and
// a knowledge passage met again keep their numbers. It is asked key by key, for the keys of the answer being made and no others.
type TreeNumbers struct {
	// Lookup returns the number the thread gave to the source with this key (WebKey, KnowledgeKey).
	Lookup func(key string) (int, bool)
}

// WebKey is the key of a web source in TreeNumbers: idp-web's number for the address and the address.
func WebKey(webN int, url string) string { return "w:" + strconv.Itoa(webN) + ":" + url }

// KnowledgeKey is the key of a knowledge passage: the document, the place in it and a digest of the passage's text. The same place with
// other text is another passage.
func KnowledgeKey(documentID, where, digest string) string {
	return "k:" + documentID + "\x1f" + where + "\x1f" + digest
}

// TreeFrom is a TreeNumbers over a map of known numbers.
func TreeFrom(m map[string]int) *TreeNumbers {
	return &TreeNumbers{Lookup: func(key string) (int, bool) { n, ok := m[key]; return n, ok }}
}

// KnownWeb returns the HOST's number for the address idp-web numbered webN, when the thread has numbered it already.
func (t *TreeNumbers) KnownWeb(webN int, url string) (int, bool) {
	if t == nil || t.Lookup == nil {
		return 0, false
	}
	return t.Lookup(WebKey(webN, url))
}

// KnownKnowledge returns the number of a passage the thread has numbered already (same document, same place, same text). A passage with
// neither a place nor a digest is never known: two of them are not the same passage.
func (t *TreeNumbers) KnownKnowledge(documentID, where, digest string) (int, bool) {
	if t == nil || t.Lookup == nil || where == "" && digest == "" {
		return 0, false
	}
	return t.Lookup(KnowledgeKey(documentID, where, digest))
}

// KnownOf lists what the sources of an answer add to the known numbers of the thread.
func KnownOf(items []Source) map[string]int {
	out := map[string]int{}
	for _, s := range items {
		switch {
		case s.Kind == KindKnowledge && s.DocumentID != "" && (s.Where != "" || s.Digest != ""):
			out[KnowledgeKey(s.DocumentID, s.Where, s.Digest)] = s.N
		case s.Kind != KindKnowledge && s.WebN > 0 && s.URL != "":
			out[WebKey(s.WebN, s.URL)] = s.N
		}
	}
	return out
}

// ErrCMICredentialUnusable: the run has a member credential for the CMI that cannot be used (it cannot be opened, or renewed). The
// knowledge tools are then not offered, and the run goes on without them (D68).
var ErrCMICredentialUnusable = errors.New("the member's credential for the CMI cannot be used")

type stopKey struct{}

// WithStop returns a context that tells the harness the worker was told to stop (D47) when stop is closed. It is not a
// cancellation: the call in progress finishes, nothing new is started and the run is handed over. A context without it
// never stops, so Harness.Run used without a worker behaves as before.
func WithStop(ctx context.Context, stop <-chan struct{}) context.Context {
	return context.WithValue(ctx, stopKey{}, stop)
}

// StopChan is the channel WithStop gave the context, nil (never ready) when there is none.
func StopChan(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(stopKey{}).(<-chan struct{})
	return ch
}

// ChildRunInput creates a sub-agent run under the parent's claim (D22).
type ChildRunInput struct {
	ToolCallID string                 // the parent's DELEGATED tool call
	Agent      agent.EmbeddedSubagent // which agent and which of its releases
	Input      string                 // the user message the child starts with
	Gateway    string                 // the parent's effective gateway; the credential is inherited when the child uses the same one
	// ExternalTools are the gateways' external-tool patterns by gateway name (D44): a child whose release may call one of
	// them is not given the parent's CMI context unless the parent's was screened.
	ExternalTools map[string][]string
	// Traceparent is the trace context of the span of the parent's turn that delegated (D57); the child's turn continues it.
	Traceparent string
	// InternalDataRead: the parent had read internal data when it delegated (D352). The task text may carry it, so the child starts marked.
	InternalDataRead bool
	// MaxTokensPerTree is the ceiling of the parent's own release (D410), which counts where the parent is the root of its tree; 0 = not set.
	MaxTokensPerTree int64
}

// ChildOutcome is what a parent learns of a finished (or still running) child run.
type ChildOutcome struct {
	RunID          string
	Status         string
	FailureCode    string
	FailureMessage string
	Output         string       // the child's last assistant message
	Sources        *SourceBatch // D49: what the child recorded, for the parent to add to its own list
	// What the run did, for the HOST's note to a parent that gave a structured brief (D422): its model steps, its tool calls and those that did not succeed.
	Steps, ToolCalls, ToolCallsFailed int
}

// ChildRunID derives the deterministic id of the child run a tool call delegates to, so a retried
// parent turn replays the child instead of creating a second one.
func ChildRunID(parentRunID, toolCallID string) string {
	sum := sha256.Sum256([]byte(parentRunID + "\x00" + toolCallID))
	return "run_" + hex.EncodeToString(sum[:16])
}

// Input is the part of the request that is not the conversation.
type Input struct {
	Tools          []agui.Tool     `json:"tools"`
	Context        []agui.Context  `json:"context"`
	ForwardedProps json.RawMessage `json:"forwardedProps,omitempty"`
	// Caller options (ADR-0001 D19), taken from forwardedProps["idp.host/..."].
	ToolExecution   string `json:"toolExecution,omitempty"`   // "" = server, or ToolExecutionCaller
	MaxOutputTokens int    `json:"maxOutputTokens,omitempty"` // caps the release's model output limit
	// The member's files for this run, without their tickets (D37), and whether the run may deliver files.
	Attachments []Attachment `json:"attachments,omitempty"`
	Delivery    bool         `json:"delivery,omitempty"`
	// ImageRefs are the refs of the attachments that came with a view ticket (D202); ImageMessage is the id of the run's user message, the last new
	// one the thread took, which the images belong to ("" when there is none). Neither holds a ticket or a byte.
	ImageRefs    []string `json:"imageRefs,omitempty"`
	ImageMessage string   `json:"imageMessage,omitempty"`
	// EarlierImages are images of earlier runs of the conversation that this run may show again: earlier:N is the N-th (D339). EarlierPlaces says which
	// file each image of the earlier messages was, for the messages that had one of them or of this run's own. The HOST found both in the runs of
	// the conversation when it created this one; they are not part of the request nor of the contract, and hold no ticket and no byte.
	EarlierImages []PastImage  `json:"earlierImages,omitempty"`
	EarlierPlaces []ImagePlace `json:"earlierPlaces,omitempty"`
	// What the HOST decided when the run was created about content leaving the enterprise (D44). Not part of the
	// contract: the worker reads it so that a refresh of the context applies the rule the run was created under, even if
	// the configuration changed since.
	// ContextCeiling is the highest sensitivity a CMI context entry may have to reach this run; "" means the run's context
	// was not screened. ContextTrigger says why it was screened (the agui.Screen* constants).
	ContextCeiling string `json:"contextCeiling,omitempty"`
	ContextTrigger string `json:"contextTrigger,omitempty"`
	// ContextVia names the sub-agents and remote agents that made the run outward (D48), for the refresh's event.
	ContextVia []string `json:"contextVia,omitempty"`
	// ExternalTools: the release may call a tool that sends content outside the enterprise.
	ExternalTools bool `json:"externalTools,omitempty"`
	// ContextQuery is the question the first retrieval used when the question rewrite made it (D66); a refresh asks it again.
	ContextQuery string `json:"contextQuery,omitempty"`
	// CitationNext and CitedSources carry from the resolution of the first package to the creation of the run (D70): the number the
	// run tree's counter starts at, and the records of the knowledge items the package numbered. They are not part of the input that is
	// stored or hashed.
	CitationNext  int      `json:"-"`
	CitationFirst int      `json:"-"`
	CitedSources  []Source `json:"-"`
	// ContextNumbered: the first package of the run was numbered (D69-15), even if it had no knowledge item to give a number to, so a
	// refresh of it numbers what it brings in and neutralises it (D70). Stored with the run; not part of the contract.
	ContextNumbered bool `json:"contextNumbered,omitempty"`
	// InternalData says whether the run started as one that has read internal data, and why (D349): InternalNone or one of the Internal* reasons. The store
	// writes it when it creates the run, after the request's digest is taken; it is not part of the contract. Read it with InternalDataRead.
	InternalData string `json:"internalData,omitempty"`
}

// ToolExecutionCaller: the caller executes every tool. The run offers the model only the caller's
// tools, never contacts the MCP gateway, and ends after one model call with either a final answer
// or the proposed calls (an EER agent turn).
const ToolExecutionCaller = "caller"

// Run is one execution of an agent on a thread.
type Run struct {
	TenantID         string    `json:"-"`
	ID               string    `json:"runId"`
	ThreadID         string    `json:"threadId"`
	AgentID          string    `json:"agentId"`
	ReleaseID        string    `json:"releaseId"`
	ReleaseDigest    string    `json:"releaseDigest"`
	Owner            string    `json:"owner"`
	Status           string    `json:"status"`
	IdempotencyKey   string    `json:"-"`
	Input            Input     `json:"-"`
	StepCount        int       `json:"stepCount"`
	EventSeq         int       `json:"-"`
	FencingEpoch     int64     `json:"-"`
	LeaseOwner       string    `json:"-"`
	LeaseUntil       time.Time `json:"-"`
	CancelRequested  bool      `json:"cancelRequested"`
	ClosingStep      int       `json:"-"` // the step in which the run wrote, or is writing, its answer because its tree's ceiling was reached (D412); 0 = none
	FailureCode      string    `json:"failureCode,omitempty"`
	FailureMessage   string    `json:"failureMessage,omitempty"`
	ExecutionRef     string    `json:"executionRef,omitempty"`
	ParentRunID      string    `json:"parentRunId,omitempty"`      // the run that delegated to this one (D22)
	Depth            int       `json:"depth,omitempty"`            // 0 for a caller's run, parent depth + 1 for a sub-agent run
	Purpose          string    `json:"purpose,omitempty"`          // "" (a caller's run) or PurposeEvaluation (D26)
	ContextPackageID string    `json:"contextPackageId,omitempty"` // the CMI package the run's context came from (D32)
	// D49: the web sources the run's tools returned, by number, and the numbers the final answer cites that are not among
	// them. Data about the run for the member to check an answer against; never given to a model.
	Sources             []WebSource       `json:"sources,omitempty"`
	KnowledgeSources    []KnowledgeSource `json:"knowledgeSources,omitempty"` // D75: the knowledge passages the run's tree numbered, in a list of their own
	UnverifiedCitations []int             `json:"unverifiedCitations,omitempty"`
	UnlistedCitations   []int             `json:"unlistedCitations,omitempty"` // cited, given by the tree, but not in either list
	// UndeliveredMessages are the member's messages that came too late for a run that has ended (D404).
	UndeliveredMessages []UndeliveredMessage `json:"undeliveredMessages,omitempty"`
	EvaluationID        string               `json:"-"`
	CredentialExpiresAt time.Time            `json:"-"`
	TraceID             string               `json:"traceId,omitempty"`
	Traceparent         string               `json:"-"` // the W3C traceparent of the request that created the run; the worker's turn continues it (D57)
	DeadlineAt          time.Time            `json:"deadlineAt"`
	CreatedAt           time.Time            `json:"createdAt"`
	StartedAt           time.Time            `json:"startedAt,omitzero"`
	FinishedAt          time.Time            `json:"finishedAt,omitzero"`
}

// Event is one persisted AG-UI event of a run.
type Event struct {
	ID      int64      `json:"id"`
	RunID   string     `json:"runId"`
	Seq     int        `json:"seq"`
	Type    string     `json:"type"`
	Payload agui.Event `json:"event"`
	At      time.Time  `json:"at"`
}

// ToolCall is a tool call the model requested in a run.
type ToolCall struct {
	RunID                 string    `json:"runId"`
	ID                    string    `json:"toolCallId"`
	Step                  int       `json:"step"`
	MessageID             string    `json:"messageId"`
	Tool                  string    `json:"tool"`
	Arguments             string    `json:"arguments"`
	ArgumentsSHA256       string    `json:"argumentsSha256"`
	State                 string    `json:"state"`
	ChildRunID            string    `json:"childRunId,omitempty"` // the sub-agent run of a DELEGATED call
	ConfirmationExpiresAt time.Time `json:"confirmationExpiresAt,omitzero"`
	// ConfirmationTTL is how long the confirmation of a call that waits for one lasts; the store writes the expiry from the database's clock, cut at the
	// run's deadline (D267), and the time the harness computed from its own clock is only what the event shows
	ConfirmationTTL time.Duration `json:"-"`
	DecidedBy       string        `json:"decidedBy,omitempty"`
	DecidedAt       time.Time     `json:"decidedAt,omitzero"`
	Result          string        `json:"result,omitempty"`
	IsError         bool          `json:"isError"`
	CreatedAt       time.Time     `json:"createdAt"`
	FinishedAt      time.Time     `json:"finishedAt,omitzero"`
}

// Step is the accounting of one model call.
type Step struct {
	Step             int           `json:"step"`
	Provider         string        `json:"provider"`
	Model            string        `json:"model"`
	PromptTokens     int           `json:"promptTokens"`
	CompletionTokens int           `json:"completionTokens"`
	Latency          time.Duration `json:"-"`
	StopReason       string        `json:"stopReason,omitempty"`
	ErrorCode        string        `json:"errorCode,omitempty"`
	// UsageEstimated: the call was cut short and reported no usage; the tokens are an estimate (H6, D110)
	UsageEstimated bool `json:"-"`
	// D54: what is known of the successful attempt's timing and of the provider's account of reuse; nil is "not known".
	FirstOutput         *time.Duration       `json:"-"` // request sent to the first output of any kind
	FirstText           *time.Duration       `json:"-"` // request sent to the first text fragment
	AfterFirst          *time.Duration       `json:"-"` // first output to the end of the stream
	CachedTokens        *int                 `json:"cachedTokens,omitempty"`
	CacheCreationTokens *int                 `json:"cacheCreationTokens,omitempty"`
	Server              *model.ServerTimings `json:"server,omitempty"`
	// Failed are the candidates that failed before the one that answered (or all of them, when none did), in the order
	// they were asked (D56). Codes only, never the provider's words.
	Failed []CandidateFailure `json:"failedCandidates,omitempty"`
}

// CandidateFailure is one candidate that did not answer a step: who, and the error code of its last attempt.
type CandidateFailure struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Code     string `json:"code"`
}

// StepName is the AG-UI step name of step n.
func StepName(n int) string { return "step-" + itoa(n) }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// Claim is a worker's lease on a run. Every write made under it is checked against the run's
// epoch and lease (fencing).
type Claim struct {
	TenantID string
	RunID    string
	WorkerID string
	Epoch    int64
}

// TreeBudget is what StartStep is told and says of the ceiling over a run's whole tree (D410 to D412).
type TreeBudget struct {
	Max int64 // limits.maxTokensPerTree of the run's own release, which counts where the run is the root of its tree; 0 = not set
	// Closing is set when the step is the run's closing step (D412): the ceiling is reached, the run has delegated, and it writes its answer without tools.
	Closing bool
	// Answered is set when the closing step was made by a worker that died before it ended the run: its answer is the last message of the thread, and no step
	// was started.
	Answered bool
}

// The words of a tree whose ceiling is reached (D412): how a run ends that has never delegated, and what a new delegation is refused with.
const (
	TreeSpentMessage = "the task's token cap is reached"
	TreeSpentRefusal = "the task's token budget is used up; go on with what you have"
)

// SweepResult is what one pass of the sweeper did (D245): the runs it ended (past their deadline, at rest), the runs it queued again because a
// confirmation expired inside the run's time, the runs it could not deal with (an error in the run's own transaction: it goes on to the next), and the
// runs it left because a worker holds them.
type SweepResult struct {
	Ended    int
	Requeued int
	Repaired int // a waiting run whose wait_until was not set (a run from before the column), set from its pending calls
	Skipped  int
	Failed   int
	Errors   []string // one line per run that failed, without any content of the run
}
