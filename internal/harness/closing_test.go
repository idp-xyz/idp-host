package harness

// The ceiling over a whole tree of runs, on the harness's side (ADR-0001 D410-D412): the closing step. What the store decides is tested on PostgreSQL
// (tests/integration/tree_budget_test.go).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// spentParent is a run that delegated one part, whose sub-agent ended, and whose tree has used its tokens.
func spentParent(t *testing.T, w *wireRig, turns ...fakemodel.Turn) *memStore {
	t.Helper()
	w.model.Script = w.inOrder(append([]fakemodel.Turn{{ToolCalls: []fakemodel.Call{{Name: "agent__helper", Args: `{"input":"part 1"}`}}}}, turns...)...)
	d := goldenDefinition("")
	d.Limits.MaxTokensPerTree = 5000
	m := newMem(d, user("please delegate"), run.Input{})
	m.rc.Run.DeadlineAt = w.h.Now().Add(1e10)
	m.rc.Release.Subagents = []agent.EmbeddedSubagent{{Name: "helper", AgentID: "a-helper", Version: 1, Digest: "sha256:" + strings.Repeat("ab", 32)}}
	w.h.Store = m
	if err := w.h.Run(context.Background(), claim); err != nil || m.status != run.StatusAwaitingSubagent {
		t.Fatal(err, m.status)
	}
	for id := range m.children {
		m.childEnds(id, run.StatusFailed, "", run.FailBudget)
	}
	m.treeSpent = true
	return m
}

func (w *wireRig) claimAgain(t *testing.T) *run.Failure {
	t.Helper()
	err := w.h.Run(context.Background(), claim)
	var f *run.Failure
	if err != nil && !errors.As(err, &f) {
		t.Fatal(err)
	}
	return f
}

// D412: the closing step on every provider's wire: the definitions stay (the thread has tool blocks), no tool may be called, and the note says why and what to do. A harness worker has no
// such choice in its protocol; its calls are dropped (the next test).
func TestTheClosingStepAsksForAnAnswerWithoutTools(t *testing.T) {
	none := map[string]string{"openai": `"tool_choice":"none"`, "openai-responses": `"tool_choice":"none"`, "anthropic": `"tool_choice":{"type":"none"}`, "gemini": `"functionCallingConfig":{"mode":"NONE"}`}
	for _, kind := range wireKinds {
		t.Run(kind, func(t *testing.T) {
			w := onWire(t, kind)
			m := spentParent(t, w, fakemodel.Turn{Text: "Part 1 is missing."})
			w.claimAgain(t)
			bodies := w.sent()
			if m.status != run.StatusCompleted || m.last().Content != "Part 1 is missing." || len(bodies) != 2 || m.rc.Run.StepCount != 2 {
				t.Fatalf("%s %s, %d requests, %d steps, %+v", m.status, m.failMessage, len(bodies), m.rc.Run.StepCount, m.last())
			}
			closing := bodies[1]
			if !strings.Contains(closing, none[kind]) || strings.Contains(bodies[0], none[kind]) && none[kind] != "" {
				t.Errorf("the tools are not withdrawn in the closing step, and in it only")
			}
			if !strings.Contains(closing, "agent__helper") || !strings.Contains(closing, `"sum"`) {
				t.Errorf("the definitions are gone")
			}
			for _, want := range []string{"Budget: this is step 2 of 12. This is the last step.", closingNote} {
				if raw, _ := json.Marshal(want); !strings.Contains(closing, strings.Trim(string(raw), `"`)) {
					t.Errorf("the closing step does not say %q", want)
				}
			}
			if strings.Contains(bodies[0], "is used up") {
				t.Error("the first step says that the budget is used up")
			}
			for _, max := range m.treeMax {
				if max != 5000 {
					t.Errorf("the store was told a ceiling of %d", max)
				}
			}
		})
	}
}

// D412, D171: a model that calls tools all the same gets none of them run, and there is no other step: what it said is the answer, and saying nothing fails the run.
func TestTheCallsOfAClosingStepAreDropped(t *testing.T) {
	calls := []fakemodel.Call{{Name: "sum", Args: `{"a":1,"b":2}`}, {Name: "agent__helper", Args: `{"input":"part 1 again"}`}}
	for _, kind := range wireKinds {
		t.Run(kind, func(t *testing.T) {
			w := onWire(t, kind)
			m := spentParent(t, w, fakemodel.Turn{Text: "As far as I know: 41.", ToolCalls: calls}, fakemodel.Turn{Text: "a step too many"})
			before := len(m.calls)
			w.claimAgain(t)
			if m.status != run.StatusCompleted || m.last().Content != "As far as I know: 41." || len(m.last().ToolCalls) != 0 {
				t.Fatalf("%s %s %+v", m.status, m.failMessage, m.last())
			}
			if len(w.sent()) != 2 || len(m.calls) != before || len(w.mcp.Calls()) != 0 || len(m.children) != 1 {
				t.Errorf("%d requests, %d calls recorded, %d sent to the gateway, %d sub-agents", len(w.sent()), len(m.calls)-before, len(w.mcp.Calls()), len(m.children))
			}
			if types := strings.Join(m.types(), " "); strings.Count(types, agui.EventToolCallStart) != 1 {
				t.Errorf("the dropped calls were streamed: %s", types)
			}
		})
	}
	w := onWire(t, "openai")
	m := spentParent(t, w, fakemodel.Turn{ToolCalls: calls}, fakemodel.Turn{Text: "a step too many"})
	if f := w.claimAgain(t); f == nil || f.Code != run.FailBudget || f.Message != run.TreeSpentMessage || m.status != run.StatusFailed || len(w.sent()) != 2 {
		t.Errorf("%v, %s, %d requests", f, m.status, len(w.sent()))
	}
	if last := m.last(); last.Role != agui.RoleTool {
		t.Errorf("an empty assistant message was stored: %+v", last)
	}
}

// D412: a run whose tree has used its tokens and that never delegated fails as at any other budget, and a delegation is not what a refused one was.
func TestARunThatNeverDelegatedHasNoClosingStep(t *testing.T) {
	e := setup(t)
	m := newMem(goldenDefinition(""), user("hello"), run.Input{})
	m.treeSpent = true
	e.h.Store = m
	var f *run.Failure
	if err := e.h.Run(context.Background(), claim); !errors.As(err, &f) || f.Code != run.FailBudget || f.Message != "the task's token cap is reached" || e.model.Calls() != 0 {
		t.Errorf("%v, %d model calls", err, e.model.Calls())
	}
}

// D412: a worker that takes a run whose closing step was made ends it with the answer that is on the thread, and one that takes a run whose closing step was cut asks once more, as the
// same step.
func TestAClosingStepIsTakenAgainNotASecondTime(t *testing.T) {
	w := onWire(t, "openai")
	m := spentParent(t, w, fakemodel.Turn{Text: "the answer"})
	m.fenceAt = m.appends + 5 // the first worker dies after the model call
	if err := w.h.Run(context.Background(), claim); !errors.Is(err, run.ErrFenced) || m.rc.Run.ClosingStep != 2 {
		t.Fatalf("%v, closing step %d", err, m.rc.Run.ClosingStep)
	}
	m.fenced, m.fenceAt = false, 0
	stored := m.last().Role == agui.RoleAssistant
	asked := len(w.sent())
	w.claimAgain(t)
	if m.status != run.StatusCompleted || m.last().Content != "the answer" || m.rc.Run.StepCount != 2 {
		t.Fatalf("%s %+v, %d steps", m.status, m.last(), m.rc.Run.StepCount)
	}
	if again := len(w.sent()) - asked; stored && again != 0 || !stored && again != 1 {
		t.Errorf("the answer was stored: %v, and the model was asked %d times more", stored, again)
	}
	// and with the answer stored, only the end missing
	m.status, m.rc.Run.Status = run.StatusRunning, run.StatusRunning
	asked = len(w.sent())
	w.claimAgain(t)
	if m.status != run.StatusCompleted || len(w.sent()) != asked || m.rc.Run.StepCount != 2 {
		t.Errorf("%s, %d requests more, %d steps", m.status, len(w.sent())-asked, m.rc.Run.StepCount)
	}
}

// D412: a closing step is no wrap-up, though the run's last steps would be kept for the delivery of its files (D41): then the delivering tool would be offered.
func TestAClosingStepIsNoWrapUp(t *testing.T) {
	tn := &turn{lg: newLoopGuard(), step: 9, fileProps: map[string]map[string]string{"t_out": {"target": fileDelivery}}, tools: []model.ToolSpec{{Name: "t_out"}}}
	tn.def.Limits.MaxSteps = 10
	tn.rc = &run.Context{Run: run.Run{ID: "run_1", Input: run.Input{Delivery: true}}}
	tn.messages = []agui.Message{
		{ID: "a1", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "sandbox_run", Arguments: "{}"}}}},
		{ID: "tool_c1", Role: agui.RoleTool, ToolCallID: "c1", Content: "ok", Host: &agui.HostMeta{Run: "run_1"}}}
	if !tn.wrappingUp() || tn.forbidAll() {
		t.Fatal("the fixture is not a wrap-up")
	}
	if tn.closing = true; tn.wrappingUp() || !tn.forbidAll() {
		t.Errorf("wrapping up %v, tools forbidden %v", tn.wrappingUp(), tn.forbidAll())
	}
}
