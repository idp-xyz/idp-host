package harness

// The member's messages to a run in progress (ADR-0001 D401-D406), as a turn sees them: a step is given what waited, a run that has its answer goes on for what still waits, and
// the thread is shown to the model with every tool call answered in its place.

import (
	"context"
	"errors"
	"strings"

	"idp-host/internal/agui"
	"idp-host/internal/run"
)

// messageMetrics is implemented by a Metrics that counts the messages given to runs.
type messageMetrics interface{ RunMessageDelivered() }

// deliver puts the messages a step was given on the turn's thread. The store gives only what a member wrote (D401), so they are the member's for the data-flow rule too; its
// map is nil in a run that no guarded tool is held in, and stays so.
func (t *turn) deliver(start run.StepStart) {
	for _, m := range start.Messages {
		t.messages = append(t.messages, m)
		if t.flow.member != nil {
			t.flow.member[m.ID] = true
		}
		if c, ok := t.h.Metrics.(messageMetrics); ok {
			c.RunMessageDelivered()
		}
		t.h.Log.Info("run message delivered", "run", t.claim.RunID, "message", m.ID, "step", start.Step)
	}
}

// mayGoOn says whether a run that has its answer may take another step for a message that waits (D403): it said something (an ending in the words of an earlier message, and one
// that asks the caller to run a tool, are not answers of this kind), this was not its closing step, which is the last whatever is left (D412), its time is not up, and there are
// steps enough: with tools two, because the model may use the next one for a call, and a run that was answered must not fail at the step limit.
func (t *turn) mayGoOn() bool {
	last := t.messages[len(t.messages)-1]
	if t.closing || t.endText != "" || last.Role != agui.RoleAssistant || len(last.ToolCalls) > 0 || strings.TrimSpace(last.Content) == "" {
		return false
	}
	need := 1
	if len(t.tools) > 0 {
		need = 2
	}
	return t.def.Limits.MaxSteps-t.step >= need && !run.Overdue(t.rc.Run.DeadlineAt, t.h.Now())
}

// complete ends the run with its answer. run.ErrMessagesWaiting says that the run goes on instead: messages of the member wait, and it may take the step they are given to (D403).
func (t *turn) complete() error {
	if !t.mayGoOn() {
		return t.end(t.h.finish)
	}
	// the look comes first: nothing of a run's end is done for a run that does not end. The check that counts is made under the run's lock, by FinishUnlessWaiting
	waiting, err := t.h.Store.MessagesWaiting(t.ctx, t.claim)
	if err == nil && !waiting {
		err = t.end(t.h.Store.FinishUnlessWaiting)
	}
	if waiting || errors.Is(err, run.ErrMessagesWaiting) {
		t.answered = true
		return run.ErrMessagesWaiting
	}
	return err
}

// finish completes a run whatever waits.
func (h *Harness) finish(ctx context.Context, c *run.Claim, events []agui.Event) error {
	return h.Store.Finish(ctx, c, run.StatusCompleted, "", "", events)
}

// overAnswered says whether a run that had its answer and turned back for a message ends here, before the step the message was to be given to (D403): its time is up, or the worker
// was told to stop. It has its answer, so it completes, as it does where refusedAnswered says so; nothing was delivered.
func (t *turn) overAnswered() bool {
	return t.answered && (run.Overdue(t.rc.Run.DeadlineAt, t.h.Now()) || t.stopping())
}

// refusedAnswered is the same for a step that was asked for and refused: by the step limit, by a budget, or by a cancel, which comes too late for an answer that is stored (D46);
// the store counted a step then, and it is closed unused. Once the step has started the run ends as any other.
func (t *turn) refusedAnswered(start run.StepStart, cancelRequested bool, err error) (bool, error) {
	was := t.answered
	t.answered = false
	var f *run.Failure
	if !was || err != nil && !errors.Is(err, run.ErrStepLimit) && !errors.As(err, &f) || err == nil && !cancelRequested {
		return false, nil
	}
	if err == nil {
		st := run.Step{Step: start.Step, Provider: t.def.Model.Provider, Model: t.def.Model.Model, ErrorCode: "canceled"}
		if err := t.h.Store.FinishStep(t.ctx, t.claim, st, []agui.Event{agui.StepFinished(run.StepName(start.Step))}); err != nil {
			return true, err
		}
	}
	return true, t.end(t.h.finish)
}

// waited is how many messages of the member the step is the first to read: those that stand after the last thing said by the model or by a run's own request.
func (t *turn) waited() int {
	n := 0
	for i := len(t.messages) - 1; i >= 0; i-- {
		switch m := t.messages[i]; {
		case m.Role == agui.RoleUser && m.Kind == agui.KindInterjection:
			n++
		case m.Role == agui.RoleUser || m.Role == agui.RoleAssistant:
			return n
		}
	}
	return n
}

// opening is the place of the user message that the run answers: the last one that was not sent to a run in progress (D405); -1 when there is none with a text.
func opening(msgs []agui.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if m := msgs[i]; m.Role == agui.RoleUser && m.Kind != agui.KindInterjection && strings.TrimSpace(m.Content) != "" {
			return i
		}
	}
	return -1
}

// finalAnswer is what the run said to the member (D405): its messages without tool calls, which is one unless it went on for a message that waited, and at a run's end that is not one
// of them the words it ends with: those of an earlier message (D174), or what was said beside the calls the caller is to run. It is what the citation check reads and what is remembered.
func (t *turn) finalAnswer() string {
	var said []string
	last := agui.Message{}
	for _, m := range t.messages[min(max(opening(t.messages)+1, t.rc.RunFrom), len(t.messages)):] {
		if m.Role != agui.RoleAssistant {
			continue
		}
		if last = m; len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "" {
			said = append(said, m.Content)
		}
	}
	if t.endText != "" {
		said = append(said, t.endText)
	} else if len(last.ToolCalls) > 0 && last.Content != "" {
		said = append(said, last.Content)
	}
	return strings.Join(said, "\n\n")
}

// question is what the member asked of the run: the message it answers and what they sent while it worked, in order (D405).
func (t *turn) question() string {
	at := opening(t.messages)
	if at < 0 {
		return ""
	}
	asked := []string{t.messages[at].Content}
	for _, m := range t.messages[at+1:] {
		if m.Role == agui.RoleUser && m.Kind == agui.KindInterjection {
			asked = append(asked, m.Content)
		}
	}
	return strings.Join(asked, "\n\n")
}

// noAnswer is what the model reads in the place of an answer that a call does not have (D406).
const noAnswer = "No result: this call was never answered. The run ended or was stopped before it ran, or its result has not come back."

// placed is a message of the thread as the model is given it: at is its place on the thread, and that of its call for an answer.
type placed struct {
	at     int
	msg    agui.Message
	filler bool // the HOST's own words: there is no such message on the thread
}

// answersInPlace is the thread with every tool call answered right after the message that made it (D406): one answer for each call, in the order of the calls. An answer
// that stands elsewhere is moved up, a call without one gets the HOST's words, and a second answer, or one of no call before it, is left out. Providers refuse a conversation that
// is not so, and a run that ended while a call waited left its thread like that for good. The thread itself is not changed: an answer that comes later takes the place of the words.
// A thread that is in order comes out as it is.
func answersInPlace(msgs []agui.Message) []placed {
	type call struct {
		msg int
		id  string
	}
	answers := map[call][]int{} // the places of the answers to a call of a message, in order: a message may have used an id twice
	asked := map[string]int{}   // call id -> the last message before that made a call of it
	for i, m := range msgs {
		if m.Role == agui.RoleAssistant {
			for _, c := range m.ToolCalls {
				asked[c.ID] = i
			}
		}
		if at, ok := asked[m.ToolCallID]; ok && m.Role == agui.RoleTool {
			k := call{at, m.ToolCallID}
			answers[k] = append(answers[k], i)
		}
	}
	out := make([]placed, 0, len(msgs))
	for i, m := range msgs {
		if m.Role == agui.RoleTool {
			continue // it stands with its call, or nowhere: a second answer, or one of no call
		}
		out = append(out, placed{at: i, msg: m})
		if m.Role != agui.RoleAssistant {
			continue
		}
		for _, c := range m.ToolCalls {
			k := call{i, c.ID}
			if len(answers[k]) == 0 {
				out = append(out, placed{at: i, filler: true, msg: agui.Message{ID: "unanswered:" + c.ID, Role: agui.RoleTool, ToolCallID: c.ID, Content: noAnswer}})
				continue
			}
			out = append(out, placed{at: i, msg: msgs[answers[k][0]]})
			answers[k] = answers[k][1:]
		}
	}
	return out
}
