package harness

// Where the closing step of a run (ADR-0001 D412) meets the messages a member sends to it (D401, D403), the view with every call answered (D406) and the note on a sub-agent (D422).
// What the store decides is tested on PostgreSQL (tests/integration/tree_budget_test.go).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/ctxwin"
	"idp-host/internal/guard"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// D401, D412: a message that waits is given to the closing step as to any other, and the model is told both.
func TestTheClosingStepReadsAMessageThatWaits(t *testing.T) {
	for _, kind := range wireKinds {
		t.Run(kind, func(t *testing.T) {
			w := onWire(t, kind)
			m := spentParent(t, w, fakemodel.Turn{Text: "Part 1 is missing, and it is raining."})
			m.waiting = []agui.Message{said("m1", "and the weather?")}
			w.claimAgain(t)
			bodies := w.sent()
			if m.status != run.StatusCompleted || len(bodies) != 2 || len(m.waiting) != 0 || len(eventNamed(m, agui.CustomMessageDelivered)) != 1 {
				t.Fatalf("%s %s, %d requests, %d wait", m.status, m.failMessage, len(bodies), len(m.waiting))
			}
			for _, want := range []string{"and the weather?", "the last 1 user message(s) of the conversation", closingNote} {
				if raw, _ := json.Marshal(want); !strings.Contains(bodies[1], strings.Trim(string(raw), `"`)) {
					t.Errorf("the closing step does not say %q", want)
				}
			}
		})
	}
}

// D403, D412: a run does not go on after its closing step, whatever waits and however many steps are left.
func TestNoMessageTurnsAClosingStepBack(t *testing.T) {
	w := onWire(t, "openai")
	m := spentParent(t, w, fakemodel.Turn{Text: "the answer"}, fakemodel.Turn{Text: "a step too many"})
	script := w.model.Script
	w.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		m.waiting = append(m.waiting, said("m1", "wait"))
		return script(msgs, tools)
	}
	w.claimAgain(t)
	if m.status != run.StatusCompleted || m.last().Content != "the answer" || len(w.sent()) != 2 || m.rc.Run.StepCount != 2 || len(m.waiting) != 1 {
		t.Errorf("%s %s %+v, %d requests, %d steps, %d wait", m.status, m.failMessage, m.last(), len(w.sent()), m.rc.Run.StepCount, len(m.waiting))
	}
	if n := len(m.treeMax); n != 2 { // a run that turned back would find its answer stored and end there, one look at the store later
		t.Errorf("the store was asked for a step %d times", n)
	}
}

// D412: the answer of the closing step was stored by a worker that died before the end: the run ends, with nothing delivered and the model not asked. A cancel comes too late for it, as it
// does for the worker that stored it (D46).
func TestAStoredClosingAnswerEndsTheRunWhateverWaits(t *testing.T) {
	for name, prepare := range map[string]func(*memStore){
		"nothing":   func(*memStore) {},
		"a message": func(m *memStore) { m.waiting = []agui.Message{said("m1", "wait")} },
		"a cancel":  func(m *memStore) { m.rc.Run.CancelRequested = true },
	} {
		w := onWire(t, "openai")
		m := spentParent(t, w, fakemodel.Turn{Text: "the answer"}, fakemodel.Turn{Text: "a step too many"})
		w.claimAgain(t)
		m.status, m.rc.Run.Status = run.StatusRunning, run.StatusRunning
		prepare(m)
		waiting, asked := len(m.waiting), len(w.sent())
		w.claimAgain(t)
		if m.status != run.StatusCompleted || len(w.sent()) != asked || len(m.waiting) != waiting || m.last().Content != "the answer" {
			t.Errorf("%s: %s %s, %d requests more, %d wait, %+v", name, m.status, m.failMessage, len(w.sent())-asked, len(m.waiting), m.last())
		}
	}
}

// D403, D412: the run has its answer, turns back for a message, and finds that its tree has used its tokens. One that never delegated completes with the answer it has, the message
// undelivered: the ceiling does not take an answer back. One that delegated answers the message in its closing step.
func TestARunThatTurnedBackAtTheCeiling(t *testing.T) {
	e, s, m := steering(t, true, user("hello"))
	script := e.model.Script
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		s.waiting, s.treeSpent = []agui.Message{said("m1", "wait")}, true
		return script(msgs, tools)
	}
	if err := e.h.Run(context.Background(), claim); err != nil || s.status != run.StatusCompleted || s.failCode != "" || len(s.waiting) != 1 || m.delivered != 0 || e.model.Calls() != 1 {
		t.Errorf("never delegated: %v, %s %s, %d wait, %d model calls", err, s.status, s.failCode, len(s.waiting), e.model.Calls())
	}

	w := onWire(t, "openai")
	d := spentParent(t, w, fakemodel.Turn{Text: "the first answer"}, fakemodel.Turn{Text: "the second"}, fakemodel.Turn{Text: "a step too many"})
	d.treeSpent = false
	inOrder := w.model.Script
	w.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if !d.treeSpent {
			d.waiting, d.treeSpent = []agui.Message{said("m1", "and the weather?")}, true
		}
		return inOrder(msgs, tools)
	}
	w.claimAgain(t)
	bodies := w.sent()
	if d.status != run.StatusCompleted || d.last().Content != "the second" || len(bodies) != 3 || len(d.waiting) != 0 || d.rc.Run.ClosingStep != 3 {
		t.Fatalf("delegated: %s %s %+v, %d requests, closing step %d", d.status, d.failMessage, d.last(), len(bodies), d.rc.Run.ClosingStep)
	}
	if strings.Contains(bodies[1], `"tool_choice":"none"`) || !strings.Contains(bodies[2], `"tool_choice":"none"`) || !strings.Contains(bodies[2], "and the weather?") {
		t.Error("the step that answers the message is not the closing one")
	}
}

// D406, D412: the calls that the closing step dropped are on no thread, so nothing has to be said for them: the thread is in order, and so is the request of the conversation's next run.
func TestDroppedCallsOfAClosingStepNeedNoAnswer(t *testing.T) {
	w := onWire(t, "openai")
	m := spentParent(t, w, fakemodel.Turn{Text: "As far as I know: 41.", ToolCalls: []fakemodel.Call{{Name: "sum", Args: `{"a":1,"b":2}`}}}, fakemodel.Turn{Text: "hello again"})
	w.claimAgain(t)
	view := answersInPlace(m.rc.Messages)
	if len(view) != len(m.rc.Messages) {
		t.Errorf("%d messages are shown for %d", len(view), len(m.rc.Messages))
	}
	for i, p := range view {
		if p.filler || p.at > i {
			t.Errorf("%+v", p)
		}
	}
	next := newMem(m.rc.Release.Definition, append(m.rc.Messages, agui.Message{ID: "u9", Role: agui.RoleUser, Content: "hello?"}), run.Input{})
	next.rc.Run.DeadlineAt = m.rc.Run.DeadlineAt
	w.h.Store = next
	w.claimAgain(t)
	if body := w.sent()[2]; next.status != run.StatusCompleted || strings.Contains(body, noAnswer) || strings.Count(body, `"tool_calls"`) != 1 {
		t.Errorf("%s: %s", next.status, body)
	}
}

// D406, D422: a call of a sub-agent that was never answered gets the HOST's words, bare: they are no result of a sub-agent, which would be wrapped, shortened and followed by a note. The
// results beside it stay what they are, wherever they stand on the thread, and whether the guard is raised is read from the thread, not from the view.
func TestAnUnansweredSubAgentCallIsNoResult(t *testing.T) {
	long := strings.Repeat("half a sentence of a half-way work, ", 100)
	const note = "[HOST] The sub-agent's run did NOT complete"
	call := func(id, tool string) agui.ToolCall {
		return agui.ToolCall{ID: id, Type: "function", Function: agui.FunctionCall{Name: tool, Arguments: `{}`}}
	}
	msgs := []agui.Message{{ID: "u0", Role: agui.RoleUser, Content: "delegate"},
		{ID: "a0", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{call("c1", "agent__helper"), call("c2", "agent__helper")}},
		{ID: "u1", Role: agui.RoleUser, Content: "stop"}, // the run was stopped while the first of the two had not ended; the second's answer came after
		{ID: "t2", Role: agui.RoleTool, ToolCallID: "c2", Content: long, Error: "sub-agent helper failed: STEP_LIMIT: x", Host: &agui.HostMeta{Run: "run_0", Advice: note}}}
	for i := range 3 {
		id := string(rune('x' + i))
		msgs = append(msgs, agui.Message{ID: "a" + id, Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{call(id, "sum")}}, agui.Message{ID: "t" + id, Role: agui.RoleTool, ToolCallID: id, Content: "3"})
	}
	e := setup(t)
	d := goldenDefinition(guard.ModeOff)
	d.Subagents = []agent.SubagentRef{{Name: "helper", Description: "Helps."}}
	m := newMem(d, append(msgs, agui.Message{ID: "u2", Role: agui.RoleUser, Content: "go on"}), run.Input{})
	m.rc.Release.Subagents = []agent.EmbeddedSubagent{{Name: "helper", AgentID: "a-helper", Version: 1, Digest: "sha256:" + strings.Repeat("ab", 32)}}
	e.h.Store = m
	withWindow(e, ctxwin.Settings{ToolResultBytes: 16 << 10, KeepResults: 2, OldBytes: 1200})
	if err := e.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, msg := range e.model.Last() {
		if msg.Role == "tool" {
			read = append(read, msg.Content)
		}
	}
	if len(read) != 5 || read[0] != noAnswer {
		t.Fatalf("%d results, the first is %.200q", len(read), read)
	}
	if !strings.HasPrefix(read[1], `<untrusted source="tool_result">`) || !strings.HasSuffix(read[1], "\n</untrusted>\n\n"+note) || len(read[1]) > 1600 {
		t.Errorf("the sub-agent that failed (%d bytes): %q", len(read[1]), read[1])
	}
	if raised := eventNamed(m, agui.CustomInputGuardRaised); len(raised) != 1 {
		t.Errorf("the raised guard is said %d times", len(raised))
	}
}
