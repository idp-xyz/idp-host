package harness

// A provider's reasoning, kept and given back (ADR-0001 D174; docs/adr/deepseek-adapter-design.md section 7).
//
// A provider that thinks and declared reasoningRoundTrip (DeepSeek) wants the reasoning of EVERY earlier assistant message back, unchanged, in a
// request that carries tools, and answers 400 when one is missing. The HOST keeps what the provider said on the assistant message it came with
// (agui.Message.State, sealed in the store, never serialised), and builds each request to a candidate from what it kept for that very endpoint. A
// message without such state is a gap, and a request that would be refused for it is made with thinking off instead: the model's explicit off
// fragment, never an empty string or a made-up one.

import (
	"context"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/ctxwin"
	"idp-host/internal/guard"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// Why a request is made with thinking off although the release asks for it. The codes of idp.host/reasoning.unavailable.
const (
	gapNoState       = "no_state"       // an assistant message the provider's reasoning was not kept for (a fallback answered, the caller wrote it, thinking was off)
	gapOtherEndpoint = "other_endpoint" // what was kept belongs to another endpoint
	gapTooLarge      = "too_large"      // one message's reasoning was over the cap and was dropped, not cut
	gapThreadCap     = "thread_cap"     // the thread's reasoning was at its cap
	gapGuard         = "guard"          // the input guard's detectors found an injection in it and the guard blocks
	gapReplayOff     = "replay_off"     // the tenant turned the replay off
	gapBudget        = "budget"         // with the reasoning the request does not fit the window
	gapNoStore       = "no_store"       // the store cannot keep it (no IDP_HOST_CREDENTIAL_KEY)
)

// replay is what one candidate's request is built from.
type replay struct {
	reasoning map[string]string // earlier assistant message id -> the provider's reasoning for it; sent only when off is false
	off       bool              // thinking is turned off for this request
	reason    string            // why (the gap code) when off was decided here
	tokens    float64           // the raw estimate of the reasoning when it is sent
	unusable  bool              // the candidate cannot be asked: thinking must go off and the model has no off fragment
}

// planReplay decides, for the candidate, which reasoning goes into the request and whether thinking is turned off. It sends nothing to a provider that
// did not declare reasoningRoundTrip, and nothing in a request without tools (the provider ignores it there, and it would be paid for).
func (t *turn) planReplay(ref agent.ModelRef, tools []model.ToolSpec) replay {
	ps := t.h.ProviderSettings[ref.Provider]
	if t.learnedThinks == nil {
		t.learnedThinks = map[string]bool{}
	}
	thinks := ps.Thinks(t.def.Model.Effort) || (t.learnedThinks[ref.Provider+"/"+ref.Model] && t.def.Model.Effort != model.EffortOff)
	if !ps.RoundTrip || ps.Endpoint == "" || len(tools) == 0 || !thinks {
		return replay{}
	}
	out := replay{reasoning: map[string]string{}}
	fail := func(reason string) replay {
		if _, ok := ps.OffFragment(ref.Model); !ok {
			return replay{unusable: true}
		}
		return replay{off: true, reason: reason}
	}
	if !t.storeKeeps() {
		return fail(gapNoStore)
	}
	if t.rc.ReasoningReplayOff {
		return fail(gapReplayOff)
	}
	for _, m := range t.messages {
		if m.Role != agui.RoleAssistant {
			continue
		}
		st := m.State
		switch {
		case st == nil || st.Kind != agui.StateReasoning || st.Data == "":
			if why := t.dropped[m.ID]; why != "" {
				return fail(why)
			}
			return fail(gapNoState)
		case st.Endpoint != ps.Endpoint:
			return fail(gapOtherEndpoint)
		}
		out.reasoning[m.ID] = st.Data
		out.tokens += ctxwin.Tokens(st.Data)
	}
	// D52: with the reasoning the request may not fit the window; thinking off without it is tried before the request is refused as unfit
	if t.refuseUnfit((t.viewRaw + out.tokens) * t.corr.Factor()) {
		return fail(gapBudget)
	}
	return out
}

// noteGap says once per thread that its reasoning cannot be given back (idp.host/reasoning.unavailable).
func (t *turn) noteGap(step int, ref agent.ModelRef, reason string) error {
	if t.gapNoted || t.rc.ReasoningNoted {
		return nil
	}
	t.gapNoted = true
	ev := agui.Custom(agui.CustomReasoningUnavailable, map[string]any{"step": step, "provider": ref.Provider, "model": ref.Model, "reason": reason})
	if n, ok := t.h.Store.(interface {
		NoteReasoningGap(ctx context.Context, c *run.Claim, ev agui.Event) (bool, error)
	}); ok {
		_, err := n.NoteReasoningGap(t.ctx, t.claim, ev) // the flag and the event, one transaction: the store writes the event only when it was the first
		return err
	}
	return t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{ev})
}

// keepReasoning attaches what the provider reasoned to the assistant message it answered with, when it may be kept: the candidate's provider declared
// reasoningRoundTrip, the tenant has not turned the replay off, the message is within its cap and the thread within its own, and the input guard's detectors
// do not stop it. What is not kept is a gap, and the reason is remembered for this run.
func (t *turn) keepReasoning(ref agent.ModelRef, resp *model.Response) error {
	ps := t.h.ProviderSettings[ref.Provider]
	data := resp.Reasoning
	if !ps.RoundTrip || ps.Endpoint == "" || data == "" {
		return nil
	}
	drop := func(why string) {
		if t.dropped == nil {
			t.dropped = map[string]string{}
		}
		t.dropped[resp.Message.ID] = why
	}
	switch {
	case !t.storeKeeps():
		drop(gapNoStore)
		return nil
	case t.rc.ReasoningReplayOff:
		drop(gapReplayOff)
		return nil
	case len(data) > reasoningMessageCap:
		drop(gapTooLarge)
		return nil
	case t.rc.ReasoningBytes+t.reasoningAdded+len(data) > reasoningThreadCap:
		drop(gapThreadCap)
		return nil
	}
	// the reasoning is outside the untrusted wrapper when it is read again, and the model takes it for its own thought: an injection that went
	// into it would be laundered. The detectors of the tool-result guard look at it before it is kept (the residual risk is in the ADR).
	if findings := guard.ScanInput(data); len(findings) > 0 {
		blocked := t.def.Guards.Input.ToolResults == guard.ModeBlock
		outcome := "flagged"
		if blocked {
			outcome = "blocked"
		}
		t.guardMetric("input", outcome)
		rules := make([]guard.Finding, len(findings)) // the rule names only: what matched is the reasoning itself, which no event may carry
		for i, f := range findings {
			rules[i] = guard.Finding{Rule: f.Rule}
		}
		if err := t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomGuardFlagged, map[string]any{"source": "reasoning", "id": resp.Message.ID, "outcome": outcome, "findings": rules})}); err != nil {
			return err
		}
		if blocked {
			drop(gapGuard)
			return nil
		}
	}
	t.reasoningAdded += len(data)
	resp.Message.State = &agui.ProviderState{Kind: agui.StateReasoning, Endpoint: ps.Endpoint, Model: ref.Model, Data: data}
	return nil
}

// storeKeeps says whether the store can keep provider state: it needs the credential key. A store that does not say can.
func (t *turn) storeKeeps() bool {
	k, ok := t.h.Store.(interface{ ReasoningStored() bool })
	return !ok || k.ReasoningStored()
}
