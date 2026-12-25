// Package agui implements the AG-UI protocol objects the HOST speaks with its callers (ADR-0001
// D6): the message model (also the HOST's internal thread message form), RunAgentInput and the
// event vocabulary. Events are plain JSON objects with a "type"; the HOST persists them and derives
// its Server-Sent Events stream from the persisted log.
package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Message roles.
const (
	RoleDeveloper = "developer"
	RoleSystem    = "system"
	RoleAssistant = "assistant"
	RoleUser      = "user"
	RoleTool      = "tool"
)

var idRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// ValidID reports whether s may be used as a message, tool call, thread or run id.
func ValidID(s string) bool { return idRE.MatchString(s) }

// Message is an AG-UI message. Content is text; user and tool messages may arrive as content
// parts, of which only text parts are accepted (they are concatenated).
type Message struct {
	ID         string     `json:"id"`
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"toolCalls,omitempty"`
	ToolCallID string     `json:"toolCallId,omitempty"`
	Error      string     `json:"error,omitempty"`
	// Kind is "activity" for the assistant message that holds the answer of an agent whose answer is delivered as an activity (ADR-0001 D133):
	// its content is the validated JSON text, ActivityType the type the release named, and ID the messageId of the ACTIVITY_SNAPSHOT. It is
	// "interjection" for a user message that was given to a run already in progress (D401). Only the HOST sets them; a message a caller supplies has them cleared.
	Kind         string `json:"kind,omitempty"`
	ActivityType string `json:"activityType,omitempty"`
	// Host is what the HOST knows of a tool message and the model is not told as part of the result (D156): which run wrote it, how the call
	// failed (a structured signal, never read from the text), and the advice the loop guard adds. It is stored with the thread, cleared from
	// every message a caller supplies and left out of what the API lists.
	Host *HostMeta `json:"host,omitempty"`
	// State is the provider's own account of how it produced this assistant message (ADR-0001 D174): the reasoning of a model that must be given
	// back unchanged. It is HOST-internal and never serialised (json:"-"): a message a caller supplies cannot carry it, and the API, A2A, events,
	// the inbox, memory and the CMI never see it. Only the run loader fills it, from its own sealed column.
	State *ProviderState `json:"-"`
}

// ProviderState is the reasoning a provider returned for one assistant message, kept to be sent back to the same endpoint (D174).
type ProviderState struct {
	Kind     string // StateReasoning
	Endpoint string // provider kind and base URL host of the endpoint that produced it (model.EndpointID); the only thing that decides where it may go
	Model    string // recorded for kinds that will need it (signed thinking blocks); it does not decide
	Data     string // the provider's text, byte for byte
}

// StateReasoning is the Kind of OpenAI-compatible reasoning_content.
const StateReasoning = "reasoning_content"

// HostMeta is the HOST's own note on a tool message.
type HostMeta struct {
	Run    string `json:"run,omitempty"`    // the run that wrote the message
	Signal string `json:"signal,omitempty"` // class[:code] of a failure, which says whose words the error holds and whether the loop guard counts it; empty for a call that did not fail so
	Advice string `json:"advice,omitempty"` // read by the model after the (untrusted) result, never inside it
	// AdviceKind is AdviceProgress for the progress check's advice (D211): it is read only in the run that wrote it. The advice of a failure
	// (D157) has none and stays in every later run's view.
	AdviceKind string `json:"adviceKind,omitempty"`
	// Images (on a user message): the images the member attached to the run that wrote it, by name and type only, never bytes (D202). A later
	// run reads a placeholder in their place.
	Images []HostImage `json:"images,omitempty"`
	// Unopenable (on an assistant message): the event idp.host/attachments.unopenable was written in the same transaction as this message (D226), so
	// a worker that takes the run again knows it was.
	Unopenable bool `json:"unopenable,omitempty"`
}

// AdviceProgress is the HostMeta.AdviceKind of the progress check.
const AdviceProgress = "progress"

// AdviceRedacted is the HostMeta.AdviceKind of the note that the release's redactions changed the text of a call (D241); like the progress advice it is read
// only in the run that wrote it.
const AdviceRedacted = "redacted"

// HostImage is what the thread keeps of an image attached to a run.
type HostImage struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
}

// WithoutHost returns the messages as the API shows them: without the HOST's notes.
func WithoutHost(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		m.Host = nil
		m.State = nil // D174: provider state never leaves the HOST with a message
		out[i] = m
	}
	return out
}

// ImageRefusedByProvider is the reason of an image.refused that says a model's server did not take a request with the image, and answered the same one
// without it.
const ImageRefusedByProvider = "provider"

// ImageRefusalCodes are the codes of such a refusal that are about the images (D340): a 400 and a 413 (an adapter gives a refusal of an image that comes
// inside the stream as a 400). A later run of the conversation reads them, and an image refused like that is not sent again. Any other code, a server
// that was down (500, 501) or a request too long for the context, says nothing of the picture; nor does an event without a code, which was written when
// a refusal counted for its own run only.
var ImageRefusalCodes = []string{"status_400", "status_413"}

// KindActivity is the Kind of the thread message of an activity.
const KindActivity = "activity"

// KindInterjection is the Kind of a message its member sent while the run was in progress (D401).
const KindInterjection = "interjection"

// ToolCall is a function call the assistant requested.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names the tool and carries its arguments as a JSON-encoded string.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is a tool definition offered to the agent for a run (a frontend tool when it comes from
// RunAgentInput: the HOST never executes those).
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Context is a piece of caller-provided context for the run.
type Context struct {
	Description string `json:"description"`
	Value       string `json:"value"`
}

// RunAgentInput is the AG-UI run request.
type RunAgentInput struct {
	ThreadID       string          `json:"threadId"`
	RunID          string          `json:"runId"`
	ParentRunID    string          `json:"parentRunId,omitempty"`
	State          json.RawMessage `json:"state,omitempty"`
	Messages       []Message       `json:"messages"`
	Tools          []Tool          `json:"tools"`
	Context        []Context       `json:"context"`
	ForwardedProps json.RawMessage `json:"forwardedProps,omitempty"`
}

type rawMessage struct {
	ID           string          `json:"id"`
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Name         string          `json:"name"`
	ToolCalls    []ToolCall      `json:"toolCalls"`
	ToolCallID   string          `json:"toolCallId"`
	Error        string          `json:"error"`
	Kind         string          `json:"kind"`
	ActivityType string          `json:"activityType"`
	Host         *HostMeta       `json:"host"`
}

// UnmarshalJSON accepts string content or an array of text content parts.
func (m *Message) UnmarshalJSON(b []byte) error {
	var r rawMessage
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	content, err := contentText(r.Content)
	if err != nil {
		return err
	}
	*m = Message{ID: r.ID, Role: r.Role, Content: content, Name: r.Name, ToolCalls: r.ToolCalls, ToolCallID: r.ToolCallID, Error: r.Error, Kind: r.Kind, ActivityType: r.ActivityType, Host: r.Host}
	return nil
}

func contentText(raw json.RawMessage) (string, error) {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if raw[0] == '"' {
		var s string
		return s, json.Unmarshal(raw, &s)
	}
	if raw[0] != '[' {
		return "", errors.New("message content must be a string or an array of content parts")
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("content part type %q is not supported", p.Type)
		}
		sb.WriteString(p.Text)
	}
	return sb.String(), nil
}

// Validate checks a message as received from a caller.
func (m *Message) Validate() error {
	m.Kind, m.ActivityType, m.Host = "", "", nil // only the HOST marks a message as an activity, or writes a note on one

	if !ValidID(m.ID) {
		return errors.New("message id is required")
	}
	switch m.Role {
	case RoleDeveloper, RoleSystem, RoleUser:
		if m.ToolCalls != nil || m.ToolCallID != "" {
			return fmt.Errorf("%s message must not carry tool calls", m.Role)
		}
	case RoleAssistant:
		if m.ToolCallID != "" {
			return errors.New("assistant message must not carry toolCallId")
		}
		for _, c := range m.ToolCalls {
			if err := c.Validate(); err != nil {
				return err
			}
		}
	case RoleTool:
		if !ValidID(m.ToolCallID) {
			return errors.New("tool message needs toolCallId")
		}
	default:
		return fmt.Errorf("unknown message role %q", m.Role)
	}
	if len(m.Content) > 1<<20 {
		return errors.New("message content exceeds 1 MiB")
	}
	return nil
}

// Validate checks a tool call.
func (c *ToolCall) Validate() error {
	if !ValidID(c.ID) || c.Type != "function" || c.Function.Name == "" {
		return errors.New("tool call needs id, type function and a name")
	}
	if c.Function.Arguments != "" && !json.Valid([]byte(c.Function.Arguments)) {
		return errors.New("tool call arguments must be a JSON document")
	}
	return nil
}

// Validate checks the run input: ids, messages, tools and context.
func (in *RunAgentInput) Validate() error {
	if in.ThreadID != "" && !ValidID(in.ThreadID) || in.RunID != "" && !ValidID(in.RunID) {
		return errors.New("threadId and runId must be identifiers")
	}
	seen := map[string]bool{}
	for i := range in.Messages {
		if err := in.Messages[i].Validate(); err != nil {
			return fmt.Errorf("messages[%d]: %w", i, err)
		}
		if seen[in.Messages[i].ID] {
			return fmt.Errorf("messages[%d]: duplicate id", i)
		}
		seen[in.Messages[i].ID] = true
	}
	names := map[string]bool{}
	for i, t := range in.Tools {
		if t.Name == "" || len(t.Name) > 128 || names[t.Name] {
			return fmt.Errorf("tools[%d]: name missing or duplicated", i)
		}
		if len(t.Parameters) > 0 && !json.Valid(t.Parameters) {
			return fmt.Errorf("tools[%d]: parameters must be JSON", i)
		}
		names[t.Name] = true
	}
	for i, c := range in.Context {
		if len(c.Value) > 1<<20 {
			return fmt.Errorf("context[%d]: value exceeds 1 MiB", i)
		}
	}
	return nil
}

// Event types (AG-UI 1.x).
const (
	EventRunStarted         = "RUN_STARTED"
	EventRunFinished        = "RUN_FINISHED"
	EventRunError           = "RUN_ERROR"
	EventStepStarted        = "STEP_STARTED"
	EventStepFinished       = "STEP_FINISHED"
	EventTextMessageStart   = "TEXT_MESSAGE_START"
	EventTextMessageContent = "TEXT_MESSAGE_CONTENT"
	EventTextMessageEnd     = "TEXT_MESSAGE_END"
	EventToolCallStart      = "TOOL_CALL_START"
	EventToolCallArgs       = "TOOL_CALL_ARGS"
	EventToolCallEnd        = "TOOL_CALL_END"
	EventToolCallResult     = "TOOL_CALL_RESULT"
	EventMessagesSnapshot   = "MESSAGES_SNAPSHOT"
	EventActivitySnapshot   = "ACTIVITY_SNAPSHOT"
	EventCustom             = "CUSTOM"
)

// Event is one AG-UI event: a "type" plus its fields.
type Event map[string]any

// Type returns the event type.
func (e Event) Type() string {
	t, _ := e["type"].(string)
	return t
}

func event(t string, fields map[string]any) Event {
	e := Event{"type": t, "timestamp": time.Now().UnixMilli()}
	for k, v := range fields {
		e[k] = v
	}
	return e
}

// RunStarted opens a run.
func RunStarted(threadID, runID string) Event {
	return event(EventRunStarted, map[string]any{"threadId": threadID, "runId": runID})
}

// Outcome of a finished run: success, or an interrupt that the caller must resolve.
const (
	OutcomeSuccess   = "success"
	OutcomeInterrupt = "interrupt"
)

// RunFinished closes a run successfully or with an interrupt (frontend tool calls, confirmation).
func RunFinished(threadID, runID, outcome string, interrupts []map[string]any) Event {
	o := map[string]any{"type": outcome}
	if outcome == OutcomeInterrupt {
		o["interrupts"] = interrupts
	}
	return event(EventRunFinished, map[string]any{"threadId": threadID, "runId": runID, "outcome": o})
}

// RunError closes a run with an error.
func RunError(message, code string) Event {
	return event(EventRunError, map[string]any{"message": message, "code": code})
}

// StepStarted marks a step of the harness loop.
func StepStarted(name string) Event { return event(EventStepStarted, map[string]any{"stepName": name}) }

// StepFinished closes a step.
func StepFinished(name string) Event {
	return event(EventStepFinished, map[string]any{"stepName": name})
}

// TextMessageStart opens an assistant message.
func TextMessageStart(messageID, role string) Event {
	return event(EventTextMessageStart, map[string]any{"messageId": messageID, "role": role})
}

// TextMessageContent appends text.
func TextMessageContent(messageID, delta string) Event {
	return event(EventTextMessageContent, map[string]any{"messageId": messageID, "delta": delta})
}

// TextMessageEnd closes a message.
func TextMessageEnd(messageID string) Event {
	return event(EventTextMessageEnd, map[string]any{"messageId": messageID})
}

// ToolCallStart opens a tool call of a message.
func ToolCallStart(toolCallID, name, parentMessageID string) Event {
	return event(EventToolCallStart, map[string]any{"toolCallId": toolCallID, "toolCallName": name, "parentMessageId": parentMessageID})
}

// ToolCallArgs appends argument text.
func ToolCallArgs(toolCallID, delta string) Event {
	return event(EventToolCallArgs, map[string]any{"toolCallId": toolCallID, "delta": delta})
}

// ToolCallEnd closes a tool call.
func ToolCallEnd(toolCallID string) Event {
	return event(EventToolCallEnd, map[string]any{"toolCallId": toolCallID})
}

// ToolCallResult reports a tool's result as a tool message.
func ToolCallResult(messageID, toolCallID, content string) Event {
	return event(EventToolCallResult, map[string]any{"messageId": messageID, "toolCallId": toolCallID, "content": content, "role": RoleTool})
}

// MessagesSnapshot carries the full thread.
func MessagesSnapshot(messages []Message) Event {
	if messages == nil {
		messages = []Message{}
	}
	return event(EventMessagesSnapshot, map[string]any{"messages": messages})
}

// ActivitySnapshot is the delivery of a structured answer as an activity (ADR-0001 D133): messageId is the HOST's ("act_" and the run), activityType
// the release's, content the JSON the HOST validated and wrote again, replace always true. ACTIVITY_DELTA is not defined.
func ActivitySnapshot(messageID, activityType string, content json.RawMessage) Event {
	return event(EventActivitySnapshot, map[string]any{"messageId": messageID, "activityType": activityType, "content": content, "replace": true})
}

// Custom is an application event (name is namespaced, e.g. idp.host/confirmation.required).
func Custom(name string, value any) Event {
	return event(EventCustom, map[string]any{"name": name, "value": value})
}

// Custom event names the HOST emits.
const (
	// CustomConfirmationRequired: a call waits for the member: {toolCallId, tool, arguments, expiresAt, requiredBy?: host}, and for a guarded tool also internalDataRead,
	// addressOrigin? (D355) and argumentOrigins? (D424): who wrote each string of the arguments, by JSON Pointer; left out when that cannot be said of all of them.
	CustomConfirmationRequired = "idp.host/confirmation.required"
	CustomConfirmationDecided  = "idp.host/confirmation.decided"
	CustomUsage                = "idp.host/model.usage"
	// CustomOutputInvalid: a structured answer did not hold (D131): {step, attempt, provider, model, stage (truncated | tool_call | size | parse |
	// schema | budget | graph | bind), instanceLocation?, keywordLocation?, kind?}. Locations and fixed words only; never the model's text or a value of it.
	// graph and bind are the checks of a surface answer (D302); kind is the binder's kind of failure.
	CustomOutputInvalid = "idp.host/output.invalid"
	// CustomSurfaceBound (D307): a surface was bound: {sources: [{source, params: {name: session | member | model | default}, rows}], ms, inputs?: [{path, kind,
	// min?, max?, enum?}], refresh?: true}. Names, counts and declarations, never a value. refresh and inputs (what the member may set, D314) are there
	// when the surface can be refreshed at POST /v1/runs/{id}/surface/refresh; member is said by a refresh only.
	CustomSurfaceBound = "idp.host/surface.bound"
	// CustomSurfaceChecked (D305): an evaluation run's answer passed the checks of a surface and nothing was fetched: {catalog, spec, sources: []}.
	CustomSurfaceChecked = "idp.host/surface.checked"
	CustomToolDenied     = "idp.host/tool.denied"
	// CustomInternalDataRead: the run counts from now on as one that has read internal data (D354), so the guarded tools of its gateway are held to those
	// that stay: {reason, toolCallId?, tool?}. reason is one of the run.Internal* words; the call is there when it is one that did it. Written when it happens, or at the start
	// of a run that was created so, and only for a run that is offered a guarded tool.
	CustomInternalDataRead = "idp.host/internal_data.read"
	// CustomToolLoop: a tool failed the same way again and again (D152-D154): {tool, class, code, count, action (advise | withdraw)}. It never
	// carries the text of the error.
	CustomToolLoop = "idp.host/tool.loop"
	// CustomToolInterrupted: a tool call was cut short and was either sent again or answered as interrupted (D47).
	// Payload {toolCallId, tool, resent, reason}; reason is worker_stopped, deadline or canceled.
	CustomToolInterrupted = "idp.host/tool.interrupted"
	// CustomMessageReceived: the member said something to the run while it was in progress, and it waits for the next step (D401): {messageId, content,
	// createdAt}. CustomMessageDelivered: a step was given it: {messageId, step}. A message without the second when the run's last event comes was not
	// delivered (D404).
	CustomMessageReceived  = "idp.host/message.received"
	CustomMessageDelivered = "idp.host/message.delivered"
	// sub-agent runs (ADR-0001 D22), emitted on the parent run's stream
	CustomSubagentStarted       = "idp.host/subagent.started"
	CustomSubagentAwaitingInput = "idp.host/subagent.awaiting_input"
	CustomSubagentFinished      = "idp.host/subagent.finished"
	// CMI context (ADR-0001 D32)
	CustomContextResolved = "idp.host/context.resolved"
	CustomContextSkipped  = "idp.host/context.skipped"
	CustomContextStale    = "idp.host/context.stale" // a later step found the package stale (CMI D24)
	// CustomContextPackage: a knowledge tool call made a package (D65): {packageId, digest, tool, query | documentId+locator | documentId+text,
	// itemCount, firstIndex, returned (what the CMI answered before the screen), cut? (items not shown for D40's limit)}; the items given to the model are numbered firstIndex .. firstIndex+itemCount-1 (D67).
	CustomContextPackage = "idp.host/context.package"
	// CustomContextRewrite: the first question of a thread with earlier turns was rewritten (D66): {mode, outcome, original,
	// query, reason?, model?, usage?}. query is what the first retrieval used.
	CustomContextRewrite = "idp.host/context.rewrite"
	// model routing (ADR-0001 D29)
	CustomModelRouted = "idp.host/model.routed"
	// CustomModelRetry: a request to a model failed with an error worth another try and the host waits before it makes
	// it (D45): {step, provider, model, attempt, of, code, waitMs, retryAfterMs}. attempt is the request that failed.
	CustomModelRetry = "idp.host/model.retry"
	// CustomModelError: a request to a model failed with an error the provider reported or a chunk the host could not
	// decode (D50): {step, provider, model, attempt, code, outcome}. It carries no text of the provider's. outcome is what the host did: retry,
	// next_candidate, stop, or one more request without what may have been refused: retry_images_off (D209), retry_thinking_off (D174),
	// retry_reasoning_items_off (D332).
	CustomModelError = "idp.host/model.error"
	// CustomModelCutOff: the model's answer was stopped by the output limit or the context window and carried tool calls;
	// none of them was run and none is stored (D55): {step, finishReason, toolCalls, tools}.
	CustomModelCutOff = "idp.host/model.cutoff"
	// content guards (ADR-0001 D27, D28)
	CustomGuardFlagged = "idp.host/guard.flagged"
	CustomGuardBlocked = "idp.host/guard.blocked"
	// a run delivered a file to its owner (D37): {toolCallId, ref, name, mediaType, size, sha256}
	CustomFileDelivered = "idp.host/file.delivered"
	// CustomFileWithheld says a file was not delivered, and why: {toolCallId, reason}, the reason a fixed word, never the name or a word of the file (contract 1.18.0)
	CustomFileWithheld = "idp.host/file.withheld"
	// CustomAttachmentWithheld: a file the member attached was not given to the run, because it is classified above
	// what may reach an external model and the release may use one (D43).
	CustomAttachmentWithheld = "idp.host/attachment.withheld"
	// CustomImageShown: an image was given to a model that can see it (D202): {ref, mediaType, origWidth, origHeight, width, height, bytes, removed[], resumed}.
	// CustomImageRefused: an image was not shown: {ref, reason[, provider, model, code]}; code is how the provider refused (ImageRefusalCodes). CustomImageUnsupported: a candidate that cannot see was asked
	// while the run has images: {step, provider, model, images}. None of them carries any content of an image. ref is attachment:N, or earlier:N for
	// an image of an earlier run of the conversation that is shown again (D339). CustomImageEarlierIgnored: images the caller offered as earlier ones
	// that no earlier run of the conversation had: {refs, count}, the references as the caller sent them.
	CustomImageShown          = "idp.host/image.shown"
	CustomImageRefused        = "idp.host/image.refused"
	CustomImageUnsupported    = "idp.host/image.unsupported"
	CustomImageEarlierIgnored = "idp.host/image.earlier_ignored"
	// CustomAttachmentsUnopenable: at least one attachment has no tool that can open it and is not shown to the primary model as an image (D226):
	// {refs: [attachment:N, ...], count}. Once per run. It carries no name and no content.
	CustomAttachmentsUnopenable = "idp.host/attachments.unopenable"
	// CustomContextWithheld: CMI context entries classified above the ceiling were not given to the run (D44):
	// {count, byLevel, ceiling, trigger, via?}.
	CustomContextWithheld = "idp.host/context.withheld"
	// CustomInputGuardRaised: the release said toolResults off, but the run has external tools, so tool results are
	// wrapped as untrusted anyway (D44): {configured, applied, reason}.
	CustomInputGuardRaised = "idp.host/guard.raised"

	// CustomContextView: what the model read of the thread at a step when the model's context window is configured (D52):
	// {step, windowTokens, markTokens, estimateTokens, rawEstimateTokens, factor, level, shortened, hint, items | itemsAsBefore}.
	// items are [kind (result|arguments), id (tool message | tool call), bytes, limit, shown].
	CustomContextView = "idp.host/context.view"

	// CustomAuthorizationRequired: a tool of an external service the member has not authorized answered with the marker that says
	// so (D61): {toolCallId, tool, connection}. connection is an id; no address is ever carried. Written with the call's answer.
	CustomAuthorizationRequired = "idp.host/authorization.required"

	// CustomCitationsNumbered: the HOST numbered the sources of a result of an outward tool (D71): {toolCallId, tool, mode (rewritten |
	// indexed | neutralised), numbers: [{n, webN}] (the HOST's number and idp-web's for each source numbered, a source numbered before
	// keeps its number), taken (new numbers), notShown (sources the cut result does not hold), invalid}. It is the audit of the map
	// from idp-web's numbers, which the model never reads, to the HOST's.
	CustomCitationsNumbered = "idp.host/citations.numbered"
	// CustomCitationsUnnumbered: a successful result of an outward tool carried no structured citations, so its text went to the model
	// as it was and has no number (D71): {toolCallId, tool, reason: no_structured_citations}.
	CustomCitationsUnnumbered = "idp.host/citations.unnumbered"
	// CustomRunSources is written once when a run that has sources, or that was dropping entries, completes: the full list
	// of the run's web sources with the counts of what was not recorded (D49). A run that goes on for a message that came at that very
	// moment writes it again (D403): the last one counts.
	CustomRunSources = "idp.host/run.sources"

	// CustomReasoningUnavailable: the thread cannot give a provider its reasoning back (D174), so the requests of it that carry tools are made with
	// thinking off. Written once per thread: {step, provider, model, reason}; reason is a code (no_state, other_endpoint, too_large, thread_cap,
	// guard, replay_off, budget, no_store), never reasoning.
	CustomReasoningUnavailable = "idp.host/reasoning.unavailable"
	// CustomReasoningRejected: a provider that gives its reasoning back answered a thinking request that carried tools with a 400; the same candidate
	// was asked once more with thinking off (D174): {step, provider, model}.
	CustomReasoningRejected = "idp.host/reasoning.rejected"
	// CustomReasoningToolsWithheld: the run's tools were taken away because a candidate of the release thinks and cannot in a request that carries tools
	// (the configuration changed after the release was compiled, D192, D333): {candidate, effort}.
	CustomReasoningToolsWithheld = "idp.host/reasoning.tools_withheld"
)

// Why a run's CMI context is screened against the sensitivity ceiling (D44); both may hold, joined by "+".
const (
	ScreenExternalModel = "external-model"
	ScreenExternalTools = "external-tools"
	// ScreenSubagent: a sub-agent the release can delegate to, or a remote agent, makes the run outward (D48); the
	// events' "via" says which.
	ScreenSubagent = "subagent"
)
