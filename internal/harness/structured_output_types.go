package harness

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/internal/structout"
)

// OutputProcessor is the place H4 plugs in (ADR-0001 D133): it is given the answer of an agent that delivers an activity, after HOST validated it,
// guarded it and wrote it again, and it returns events to be appended after the ACTIVITY_SNAPSHOT. It returns events only: it cannot write a thread
// message, and what the thread keeps of the run is fixed (the validated model output) before it is called, so that what a processor makes of the
// answer (a binding of business data, a rendered surface) never enters the conversation the model reads.
type OutputProcessor interface {
	Process(ctx context.Context, in ProcessInput) ([]agui.Event, error)
}

// ProcessInput is what a processor is given.
type ProcessInput struct {
	ThreadID, RunID string
	ActivityType    string
	Output          json.RawMessage // the validated, re-encoded answer
}

// budgetReader is the part of a store that can say how many tokens a run may still spend (the tenant's day, the run's cap and the ceiling over its tree): the step's
// own check is made before the call, and a structured answer that does not hold is asked again within the step.
type budgetReader interface {
	BudgetLeft(ctx context.Context, c *run.Claim, maxTokensPerRun, maxTokensPerTree int64) (left int64, limited bool, err error)
}

// ActivityMessageID is the id of the activity of a run, and of the thread message that holds its answer: the HOST's, from the run's id.
func ActivityMessageID(runID string) string { return "act_" + runID }

// outputInvalid ends a step whose attempts at a valid structured answer were all used (D131).
type outputInvalid struct{}

func (*outputInvalid) Error() string {
	return "the model's answer did not conform to the output schema"
}

// spentUsage is what the attempts of one step whose answer did not hold used.
type spentUsage struct{ PromptTokens, CompletionTokens, ReasoningTokens int }

func (s *spentUsage) add(u model.Usage) {
	s.PromptTokens += u.PromptTokens
	s.CompletionTokens += u.CompletionTokens
	s.ReasoningTokens += u.ReasoningTokens
}

var answerSchemas sync.Map // schema text -> *structout.Schema

func answerSchema(raw json.RawMessage) (*structout.Schema, error) {
	if v, ok := answerSchemas.Load(string(raw)); ok {
		return v.(*structout.Schema), nil
	}
	sch, err := structout.Compile(raw)
	if err != nil {
		return nil, err
	}
	answerSchemas.Store(string(raw), sch)
	return sch, nil
}

// structuredRequest is what a request of a structured agent carries.
func (t *turn) structuredRequest() *model.StructuredRequest {
	if t.def.Output == nil {
		return nil
	}
	schema, err := t.def.Output.AnswerSchema()
	if err != nil {
		schema = nil // a release that compiled has one; checkAnswer refuses every answer without it
	}
	return &model.StructuredRequest{Name: "answer", Schema: schema}
}

// checkAnswer judges the answer of one attempt (D130, D131): not cut, no tool call, within the size and depth the release allows, one strict
// JSON value, valid against the full schema within the work budget (a surface's answer: EII's check instead, D311). It returns the parsed answer, or the fields of the output.invalid event
// (locations, never a value); an error only when the call context ended while it was validating.
func (t *turn) checkAnswer(resp *model.Response) (*structout.Document, map[string]any, error) {
	o := t.def.Output
	switch {
	case resp.StopReason == model.StopLength:
		return nil, map[string]any{"stage": "truncated"}, nil
	case len(resp.Message.ToolCalls) > 0:
		return nil, map[string]any{"stage": "tool_call"}, nil
	}
	doc, err := structout.Parse([]byte(resp.Message.Content), o.MaxBytes, o.MaxDepth)
	if err != nil {
		stage := "parse"
		var pe *structout.ParseError
		if errors.As(err, &pe) {
			stage = pe.Stage
		}
		return nil, map[string]any{"stage": stage}, nil
	}
	if o.Surface != nil {
		// D311: a surface's schema is the HOST's own (Binder.Schema), and EII's check holds the answer to that schema with its own interpreter and limits
		// (64 KiB, 64 nodes, depth 10). The generic validator's budget is there to bound a schema a release author wrote: it is not run, so that a legal
		// graph is never refused for its cost. What needs no data is judged here (D302), so that a wrong graph is the model's fault.
		if bad := checkSurface(o.Surface, doc); bad != nil {
			return nil, bad, nil
		}
		return doc, nil, nil
	}
	raw, err := o.AnswerSchema()
	if err != nil {
		return nil, map[string]any{"stage": "schema"}, nil
	}
	sch, err := answerSchema(raw)
	if err != nil {
		return nil, map[string]any{"stage": "schema"}, nil
	}
	v, err := sch.Validate(t.callCtx, doc.Tree, structout.Budget)
	switch {
	case errors.Is(err, structout.ErrBudget):
		return nil, map[string]any{"stage": "budget"}, nil // D136: the validation passed its work budget
	case err != nil:
		return nil, nil, err // the call context ended while validating: the step is cut
	case v != nil:
		return nil, map[string]any{"stage": "schema", "instanceLocation": v.InstanceLocation, "keywordLocation": v.KeywordLocation}, nil
	}
	return doc, nil, nil
}

// budgetAllows says whether the run may spend more after the attempts that did not hold: the store's own account of the tenant's day and the
// run's cap, less what those attempts used and the store has not yet recorded (D131). A store that cannot say allows it.
func (t *turn) budgetAllows(spent spentUsage) bool {
	br, ok := t.h.Store.(budgetReader)
	if !ok {
		return true
	}
	left, limited, err := br.BudgetLeft(t.ctx, t.claim, t.def.Limits.MaxTokensPerRun, t.def.Limits.MaxTokensPerTree)
	if err != nil || !limited {
		return err == nil
	}
	return left-int64(spent.PromptTokens+spent.CompletionTokens) > 0
}

// estimateAttempt is streamer.estimate for the attempt that was cut, added to what the attempts before it used (their usage is real, the cut one's is
// an estimate, and the step says so).
func (t *turn) estimateAttempt(s *streamer, st *run.Step, spent spentUsage, prompt int) {
	if spent.PromptTokens+spent.CompletionTokens == 0 {
		s.estimate(st, prompt)
		return
	}
	var e run.Step
	s.estimate(&e, prompt)
	st.PromptTokens, st.CompletionTokens, st.UsageEstimated = spent.PromptTokens+e.PromptTokens, spent.CompletionTokens+e.CompletionTokens, true
}

// metricUsage is the usage the step metric is given for the attempt that held: its own, not the sum of the attempts that did not (those were counted
// with their own providers and models).
func (t *turn) metricUsage(u model.Usage) model.Usage {
	if t.attemptUsage != nil {
		return *t.attemptUsage
	}
	return u
}

// Abort fails a run whose turn panicked (the worker's recover calls it): an internal error, nothing of the panic in the message.
func (h *Harness) Abort(ctx context.Context, c *run.Claim, message string) error {
	h.defaults()
	return h.fail(ctx, c, run.FailInternal, message)
}

// panicError is a panic of one of the harness's own goroutines, turned into the error that ends the turn.
type panicError struct{ what string }

func (e *panicError) Error() string { return "internal error: " + e.what }

func (h *Harness) hook(where string) {
	if h.panicHook != nil {
		h.panicHook(where)
	}
}
