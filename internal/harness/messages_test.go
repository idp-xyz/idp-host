package harness

// The member's messages to a run in progress, as the harness treats them (ADR-0001 D401, D403, D405), and the view of a thread whose calls are not all answered (D406).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/adapters/providers/anthropic"
	"idp-host/adapters/providers/gemini"
	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/cmiclient"
	"idp-host/internal/ctxwin"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

func said(id, text string) agui.Message {
	return agui.Message{ID: id, Role: agui.RoleUser, Kind: agui.KindInterjection, Content: text}
}

// steered is a memStore that records what a run's end asks of it, and may refuse a step.
type steered struct {
	*memStore
	looks, checks, credentials int
	checked                    []string
	startStep                  func(n int) error // before the n-th step (from 1)
}

func (s *steered) MessagesWaiting(ctx context.Context, c *run.Claim) (bool, error) {
	s.looks++
	return s.memStore.MessagesWaiting(ctx, c)
}

func (s *steered) CheckSources(ctx context.Context, c *run.Claim, answer string) error {
	s.checks++
	s.checked = append(s.checked, answer)
	return s.memStore.CheckSources(ctx, c, answer)
}

func (s *steered) Credential(ctx context.Context, c *run.Claim) (string, error) {
	s.credentials++
	return s.memStore.Credential(ctx, c)
}

func (s *steered) StartStep(ctx context.Context, c *run.Claim, maxSteps int, tokens int64, provider, model string, tree ...*run.TreeBudget) (run.StepStart, bool, error) {
	if s.startStep != nil {
		if err := s.startStep(s.rc.Run.StepCount + 1); err != nil {
			return run.StepStart{}, false, err
		}
	}
	return s.memStore.StartStep(ctx, c, maxSteps, tokens, provider, model, tree...)
}

// ends counts how the runs ended, and the messages delivered.
type ends struct {
	countMetrics
	finished  []string
	delivered int
}

func (m *ends) RunFinished(status string) { m.finished = append(m.finished, status) }
func (m *ends) RunMessageDelivered()      { m.delivered++ }

// steering is a run of an agent without tools (tools: true gives it the gateway's) whose model answers "answer <n>", n being the number of the call.
func steering(t *testing.T, tools bool, msgs []agui.Message) (*env, *steered, *ends) {
	t.Helper()
	e := setup(t)
	n := 0
	e.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		n++
		return fakemodel.Turn{Text: fmt.Sprintf("answer %d", n)}
	}
	d := def()
	if !tools {
		d.Tools = agent.ToolPolicy{Allow: []string{}}
	}
	s := &steered{memStore: newMem(d, msgs, run.Input{})}
	m := &ends{}
	e.h.Store, e.h.Metrics = s, m
	return e, s, m
}

// D403: a message that waits when the answer is there: the run looks first and does nothing of its end; the next step is given the message, and the end is counted once.
func TestARunWithItsAnswerLooksBeforeItEnds(t *testing.T) {
	e, s, m := steering(t, false, user("hello"))
	script := e.model.Script
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if s.rc.Run.StepCount == 1 {
			s.waiting = append(s.waiting, said("m1", "and this?"), said("m2", "and that?"))
		}
		return script(msgs, tools)
	}
	if err := e.h.Run(context.Background(), claim); err != nil || s.status != run.StatusCompleted || s.rc.Run.StepCount != 2 {
		t.Fatalf("%v %s, %d steps", err, s.status, s.rc.Run.StepCount)
	}
	if s.looks != 2 || s.checks != 1 {
		t.Errorf("%d looks and %d checks of the citations, want 2 and 1", s.looks, s.checks)
	}
	if !slices.Equal(m.finished, []string{run.StatusCompleted}) || m.delivered != 2 {
		t.Errorf("counted ends %v, %d delivered", m.finished, m.delivered)
	}
	if got := s.checked[0]; got != "answer 1\n\nanswer 2" { // D405
		t.Errorf("the text of the citation check: %q", got)
	}
	last := e.model.Last()
	if note := last[len(last)-1].Content; !strings.Contains(note, "the last 2 user message(s)") {
		t.Errorf("the note: %q", note)
	}
	if n := len(eventNamed(s.memStore, agui.CustomMessageDelivered)); n != 2 {
		t.Errorf("%d events", n)
	}
}

// D403: a message that comes after the look: the end finds it, writes nothing, and the run goes on; what is counted is counted when the run ends.
func TestAMessageAfterTheLookTurnsTheEndBack(t *testing.T) {
	e, s, m := steering(t, false, user("hello"))
	first := true
	s.atFinish = func() {
		if first {
			first = false
			s.waiting = append(s.waiting, said("m1", "wait"))
			if len(m.finished) != 0 {
				t.Error("the end was counted before the run had ended")
			}
		}
	}
	if err := e.h.Run(context.Background(), claim); err != nil || s.status != run.StatusCompleted || s.rc.Run.StepCount != 2 || len(m.finished) != 1 || s.checks != 2 {
		t.Fatalf("%v %s, %d steps, counted %v, %d checks", err, s.status, s.rc.Run.StepCount, m.finished, s.checks)
	}
	if n := strings.Count(strings.Join(s.types(), ","), agui.EventRunFinished); n != 1 {
		t.Errorf("%d ends on the stream", n)
	}
}

// D403: when the run may take no other step for it, a message that waits is left (undelivered) and the run ends as it would have: with tools two steps have to be left, without them one.
func TestARunThatMayNotGoOnEnds(t *testing.T) {
	for name, c := range map[string]struct {
		tools       bool
		steps, want int
	}{"no tools, the last step": {false, 1, 1}, "no tools, one left": {false, 2, 2}, "tools, one left": {true, 2, 1}, "tools, two left": {true, 3, 2}} {
		t.Run(name, func(t *testing.T) {
			e, s, _ := steering(t, c.tools, user("hello"))
			s.rc.Release.Definition.Limits.MaxSteps = c.steps
			script := e.model.Script
			e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
				if s.rc.Run.StepCount == 1 {
					s.waiting = []agui.Message{said("m1", "wait")}
				}
				return script(msgs, tools)
			}
			if err := e.h.Run(context.Background(), claim); err != nil || s.status != run.StatusCompleted || s.rc.Run.StepCount != c.want || len(s.waiting) != 2-c.want {
				t.Fatalf("%v %s %s, %d steps, %d wait", err, s.status, s.failMessage, s.rc.Run.StepCount, len(s.waiting))
			}
		})
	}
	// an answer that is no answer: nothing said, or a call of the caller's own tool
	h := &Harness{Now: time.Now}
	tr := &turn{h: h, rc: &run.Context{Run: run.Run{DeadlineAt: time.Now().Add(time.Minute)}}, def: agent.Definition{Limits: agent.Limits{MaxSteps: 10}}}
	for name, c := range map[string]struct {
		last agui.Message
		end  string
		want bool
	}{"an answer": {agui.Message{Role: agui.RoleAssistant, Content: "yes"}, "", true}, "blank": {agui.Message{Role: agui.RoleAssistant, Content: " \n"}, "", false},
		"a call":                    {agui.Message{Role: agui.RoleAssistant, Content: "pick", ToolCalls: []agui.ToolCall{{ID: "c"}}}, "", false},
		"the words of a dead end":   {agui.Message{Role: agui.RoleTool, ToolCallID: "c"}, "I tried", false},
		"a dead end after a answer": {agui.Message{Role: agui.RoleAssistant, Content: "yes"}, "I tried", false}} {
		if tr.messages, tr.endText = []agui.Message{c.last}, c.end; tr.mayGoOn() != c.want {
			t.Errorf("%s: %v", name, !c.want)
		}
	}
	tr.messages, tr.endText = []agui.Message{{Role: agui.RoleAssistant, Content: "yes"}}, ""
	if tr.rc.Run.DeadlineAt = time.Now().Add(-time.Second); tr.mayGoOn() {
		t.Error("a run past its deadline goes on")
	}
}

// D403: the run has its answer and turned back, and the step does not come: it completes, with nothing delivered. An answer that is there is not taken back.
func TestARunThatTurnedBackStillEndsWithItsAnswer(t *testing.T) {
	var stop chan struct{}
	for name, prepare := range map[string]func(*env, *steered){
		"the time is up": func(e *env, s *steered) {
			var late atomic.Bool
			e.h.Now = func() time.Time {
				if late.Load() {
					return time.Now().Add(time.Hour)
				}
				return time.Now()
			}
			s.atFinish = func() { late.Store(true) }
		},
		"the worker is told to stop": func(_ *env, s *steered) { s.atFinish = func() { close(stop) } },
		"the token budget is used up": func(_ *env, s *steered) {
			s.startStep = func(n int) error {
				if n == 2 {
					return &run.Failure{Code: run.FailBudget, Message: "the run's token cap is reached"}
				}
				return nil
			}
		},
		"the step limit": func(_ *env, s *steered) {
			s.startStep = func(n int) error {
				if n == 2 {
					return run.ErrStepLimit
				}
				return nil
			}
		},
		"the member cancels": func(_ *env, s *steered) {
			s.startStep = func(n int) error { s.rc.Run.CancelRequested = n == 2; return nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, s, m := steering(t, false, user("hello"))
			stop = make(chan struct{})
			prepare(e, s)
			then := s.atFinish
			s.atFinish = func() { // after the look, so that the run turns back at the end itself
				if len(s.waiting) == 0 {
					s.waiting = []agui.Message{said("m1", "wait")}
					if then != nil {
						then()
					}
				}
			}
			if err := e.h.Run(run.WithStop(context.Background(), stop), claim); err != nil {
				t.Fatal(err)
			}
			if s.status != run.StatusCompleted || !slices.Equal(m.finished, []string{run.StatusCompleted}) || len(s.waiting) != 1 || m.delivered != 0 || len(e.model.History()) != 1 {
				t.Fatalf("%s %s, counted %v, %d wait, %d model calls", s.status, s.failCode, m.finished, len(s.waiting), len(e.model.History()))
			}
			if name == "the member cancels" { // the step the store counted is closed on the stream and in the table
				if last := s.steps[len(s.steps)-1]; len(s.steps) != 2 || last.ErrorCode != "canceled" || last.Step != 2 {
					t.Errorf("%+v", s.steps)
				}
				if got := strings.Join(s.types(), ","); strings.Count(got, agui.EventStepStarted) != 2 || strings.Count(got, agui.EventStepFinished) != 2 {
					t.Errorf("%s", got)
				}
			}
		})
	}
}

// Once the step has started, the run ends as any other: the mark is for what lies between the two.
func TestARunThatWentOnCanFail(t *testing.T) {
	e, s, m := steering(t, true, user("hello"))
	n := 0
	e.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		if n++; n == 1 {
			s.waiting = []agui.Message{said("m1", "wait")}
			return fakemodel.Turn{Text: "answer"}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sum", Args: `{"a":1,"b":2}`}}}
	}
	s.startStep = func(n int) error {
		if n == 3 {
			return &run.Failure{Code: run.FailBudget, Message: "the run's token cap is reached"}
		}
		return nil
	}
	_ = e.h.Run(context.Background(), claim)
	if s.status != run.StatusFailed || s.failCode != run.FailBudget || !slices.Equal(m.finished, []string{run.StatusFailed}) {
		t.Fatalf("%s %s %v", s.status, s.failCode, m.finished)
	}
}

// D405: what is remembered of a run is the question it was started with and what the member added, and everything the run said; the refresh of a stale package asks the question alone.
func TestWhatARunWithMessagesLeavesBehind(t *testing.T) {
	answer := func(id, text string) agui.Message {
		return agui.Message{ID: id, Role: agui.RoleAssistant, Content: text}
	}
	calls := func(id, text string) agui.Message {
		return agui.Message{ID: id, Role: agui.RoleAssistant, Content: text, ToolCalls: []agui.ToolCall{{ID: "c-" + id}}}
	}
	earlier := []agui.Message{{ID: "u0", Role: agui.RoleUser, Content: "before"}, said("m0", "also before"), answer("a0", "an earlier answer")}
	for name, c := range map[string]struct {
		own               []agui.Message
		question, answers string
	}{
		"without a message":      {[]agui.Message{user("q")[0], answer("a", "yes")}, "q", "yes"},
		"after the first answer": {[]agui.Message{user("q")[0], answer("a", "yes"), said("m", "sure?"), answer("b", "quite")}, "q\n\nsure?", "yes\n\nquite"},
		"while it worked":        {[]agui.Message{user("q")[0], calls("x", "I look."), {ID: "t", Role: agui.RoleTool, ToolCallID: "c-x", Content: "3"}, said("m", "in euros"), said("n", "please"), answer("b", "3 euros")}, "q\n\nin euros\n\nplease", "3 euros"},
		"two questions":          {[]agui.Message{user("p")[0], answer("h", "the caller's history"), {ID: "u2", Role: agui.RoleUser, Content: "q"}, answer("a", "yes")}, "q", "yes"},
	} {
		msgs := append(slices.Clone(earlier), c.own...)
		m := newMem(cmiAgent(), msgs, run.Input{})
		h := &Harness{Remember: rememberer(&cmiclient.Client{})}
		tr := &turn{h: h, rc: &run.Context{Run: m.rc.Run, RunFrom: len(earlier), Release: &agent.Document{AgentName: "support"}}, def: cmiAgent(), messages: msgs}
		if x, ok := tr.exchange(); !ok || x.Message != c.question || x.Answer != c.answers || tr.finalAnswer() != c.answers {
			t.Errorf("%s: %v %q %q, the check reads %q", name, ok, x.Message, x.Answer, tr.finalAnswer())
		}
	}
	// a run that answers a call of the caller's own tool brings no question of its own: what an earlier run said is not its answer
	msgs := append(slices.Clone(earlier), calls("x", ""), agui.Message{ID: "t", Role: agui.RoleTool, ToolCallID: "c-x", Content: "blue"}, answer("a", "blue it is"))
	tr := &turn{h: &Harness{}, rc: &run.Context{RunFrom: len(earlier) + 1}, messages: msgs}
	if got := tr.finalAnswer(); got != "blue it is" {
		t.Errorf("%q", got)
	}
	// ends that are no answer keep the text they had: what was said beside the caller's calls, and the words of a dead end
	tr.messages = append(msgs[:len(msgs)-1:len(msgs)-1], calls("y", "pick one"))
	if got := tr.finalAnswer(); got != "pick one" {
		t.Errorf("%q", got)
	}
	tr.messages, tr.endText = msgs[:len(msgs)-1], "as I said"
	if got := tr.finalAnswer(); got != "as I said" {
		t.Errorf("%q", got)
	}
}

func TestARefreshAsksTheQuestionTheRunWasStartedWith(t *testing.T) {
	d := def()
	d.Context = agent.ContextPolicy{CMI: true, OnStale: "refresh"}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/verify") {
			_, _ = fmt.Fprint(w, `{"packageId":"pkg_1","stale":true,"staleItems":["k1"],"redacted":false}`)
			return
		}
		var in struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		asked = append(asked, in.Query)
		_, _ = fmt.Fprint(w, `{"packageId":"pkg_2","digest":"sha256:`+strings.Repeat("ab", 32)+`","package":{"items":[],"budget":{"usedTokens":0}}}`)
	}))
	defer srv.Close()
	e := setup(t)
	e.h.CMI, e.h.CMIKey = &cmiclient.Client{Endpoint: srv.URL, HTTP: srv.Client()}, "k"
	e.model.Script = twoSums
	m := newMem(d, append(user("please sum"), said("m1", "in euros")), run.Input{})
	m.rc.Run.ContextPackageID = "pkg_1"
	e.h.Store = m
	if err := e.h.Run(context.Background(), claim); err != nil || !slices.Equal(asked, []string{"please sum"}) {
		t.Fatalf("%v: the CMI was asked %q", err, asked)
	}
}

// D401: how many messages of the member a step is told of: those after the last thing the model said, and none of an earlier run.
func TestTheNoteCountsTheMessagesTheModelHasNotReadYet(t *testing.T) {
	a, tool := agui.Message{Role: agui.RoleAssistant, Content: "x"}, agui.Message{Role: agui.RoleTool}
	for name, c := range map[string]struct {
		msgs []agui.Message
		want int
	}{
		"none":                    {user("q"), 0},
		"after a step":            {[]agui.Message{user("q")[0], a, tool, tool, said("1", "x"), said("2", "y")}, 2},
		"read by an earlier step": {[]agui.Message{user("q")[0], a, tool, said("1", "x"), a, tool}, 0},
		"before the first step":   {[]agui.Message{user("q")[0], said("1", "x")}, 1},
		"of an earlier run":       {[]agui.Message{user("q")[0], said("1", "x"), {Role: agui.RoleUser, Content: "next"}}, 0},
	} {
		if got := (&turn{messages: c.msgs}).waited(); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}

// D401, D355: a message that is delivered is the member's for the data-flow rule, and a run the rule is not asked for keeps none.
func TestADeliveredMessageIsTheMembers(t *testing.T) {
	e := setup(t)
	tr := &turn{h: e.h, claim: claim}
	tr.h.defaults()
	tr.deliver(run.StepStart{Step: 2, Messages: []agui.Message{said("m1", "x")}})
	if tr.flow.member != nil || len(tr.messages) != 1 {
		t.Fatalf("%v %v", tr.flow.member, tr.messages)
	}
	tr.flow.member = map[string]bool{}
	tr.deliver(run.StepStart{Step: 3, Messages: []agui.Message{said("m2", "x")}})
	if len(tr.flow.member) != 1 || !tr.flow.member["m2"] {
		t.Fatalf("%v", tr.flow.member)
	}
}

// threadOf writes a thread down: "u" a user message, "a1,2" an assistant message with the calls 1 and 2, "a" one without, "t1" an answer to 1.
func threadOf(s string) []agui.Message {
	var out []agui.Message
	for i, w := range strings.Fields(s) {
		m := agui.Message{ID: fmt.Sprintf("%s#%d", w, i), Content: w}
		switch w[0] {
		case 'u':
			m.Role = agui.RoleUser
		case 'a':
			m.Role = agui.RoleAssistant
			if ids := w[1:]; ids != "" {
				for _, id := range strings.Split(ids, ",") {
					m.ToolCalls = append(m.ToolCalls, agui.ToolCall{ID: id})
				}
			}
		case 't':
			m.Role, m.ToolCallID = agui.RoleTool, w[1:]
		}
		out = append(out, m)
	}
	return out
}

// shownAs writes the view down in the same way; an answer in the HOST's words is "?1".
func shownAs(msgs []placed) string {
	var out []string
	for _, p := range msgs {
		if p.filler {
			out = append(out, "?"+p.msg.ToolCallID)
			continue
		}
		out = append(out, p.msg.Content)
	}
	return strings.Join(out, " ")
}

// D406: the threads the HOST can leave behind, and those a caller can make.
func TestEveryCallIsAnsweredInItsPlace(t *testing.T) {
	for name, c := range map[string][2]string{
		"in order":                             {"u a1,2 t1 t2 a u", "u a1,2 t1 t2 a u"},
		"cancelled while a call waited":        {"u a1 u", "u a1 ?1 u"},
		"one of two":                           {"u a1,2 t2 u", "u a1,2 ?1 t2 u"},
		"the caller's answer comes later":      {"u a1,2 t2 a u t1 u", "u a1,2 t1 t2 a u u"},
		"in another order than the calls":      {"u a1,2 t2 t1 a", "u a1,2 t1 t2 a"},
		"answered twice":                       {"u a1 t1 t1 a", "u a1 t1 a"},
		"answered again in a later run":        {"u a1 t1 a u t1 a", "u a1 t1 a u a"},
		"an answer to nothing":                 {"u t9 a", "u a"},
		"an answer before its call":            {"u t1 a1 u", "u a1 ?1 u"},
		"one id for two calls of one step":     {"u a1,1 t1 t1 a", "u a1,1 t1 t1 a"},
		"one id for two calls, one answer":     {"u a1,1 t1 a", "u a1,1 t1 ?1 a"},
		"one id in two steps":                  {"u a1 t1 a1 t1 a", "u a1 t1 a1 t1 a"},
		"one id in two steps, the first open":  {"u a1 a1 t1 a", "u a1 ?1 a1 t1 a"},
		"the last message of the thread waits": {"u a1", "u a1 ?1"},
		"empty":                                {"", ""},
	} {
		if got := shownAs(answersInPlace(threadOf(c[0]))); got != c[1] {
			t.Errorf("%s: %q is shown as %q, want %q", name, c[0], got, c[1])
		}
	}
	got := answersInPlace(threadOf("u a7 u"))[2].msg
	if got.Role != agui.RoleTool || got.ToolCallID != "7" || got.Content != "No result: this call was never answered. The run ended or was stopped before it ran, or its result has not come back." || got.Error != "" {
		t.Errorf("%+v", got)
	}
}

// D406: over random threads. One in order comes out as it is, message by message; any other comes out with every call followed by exactly one answer in the order of the calls, every
// other message where it was, no answer that is not the thread's own for that call, and the HOST's words only where there is none.
func TestTheViewOfAnyThread(t *testing.T) {
	seed := time.Now().UnixNano()
	r := rand.New(rand.NewSource(seed))
	for round := range 20000 {
		var msgs []agui.Message
		next, copies, id := 0, 0, func(p string) string { return fmt.Sprintf("%s%d", p, len(msgs)) }
		for range r.Intn(8) {
			if r.Intn(3) == 0 {
				msgs = append(msgs, agui.Message{ID: id("u"), Role: agui.RoleUser, Kind: []string{"", agui.KindInterjection}[r.Intn(2)]})
				continue
			}
			a := agui.Message{ID: id("a"), Role: agui.RoleAssistant}
			for range r.Intn(4) {
				if next == 0 || r.Intn(8) > 0 { // sometimes an id that was used before
					next++
				}
				a.ToolCalls = append(a.ToolCalls, agui.ToolCall{ID: fmt.Sprint("c", next)})
			}
			msgs = append(msgs, a)
			for _, c := range a.ToolCalls {
				msgs = append(msgs, agui.Message{ID: id("t"), Role: agui.RoleTool, ToolCallID: c.ID})
			}
		}
		view := answersInPlace(msgs)
		head := 0
		for i, p := range view {
			if msgs[i].Role != agui.RoleTool {
				head = i
			}
			if len(view) != len(msgs) || p.filler || p.at != head || fmt.Sprint(p.msg) != fmt.Sprint(msgs[i]) {
				t.Fatalf("seed %d, round %d: a thread in order was changed at %d:\n%+v\n%+v", seed, round, i, msgs, view)
			}
		}
		// break it: answers are lost, doubled, moved, or name another call
		for range 1 + r.Intn(4) {
			if len(msgs) == 0 {
				break
			}
			switch i := r.Intn(len(msgs)); {
			case msgs[i].Role != agui.RoleTool:
			case r.Intn(4) == 0:
				msgs = slices.Delete(msgs, i, i+1)
			case r.Intn(3) == 0:
				again := msgs[i]
				copies++ // the ids of a thread's messages are unique
				again.ID = fmt.Sprintf("%s-again%d", again.ID, copies)
				msgs = slices.Insert(msgs, r.Intn(len(msgs)+1), again)
			case r.Intn(2) == 0:
				m := msgs[i]
				msgs = slices.Delete(msgs, i, i+1)
				msgs = slices.Insert(msgs, r.Intn(len(msgs)+1), m)
			default:
				msgs[i].ToolCallID = fmt.Sprint("c", r.Intn(next+2))
			}
		}
		checkView(t, fmt.Sprintf("seed %d, round %d", seed, round), msgs, answersInPlace(msgs))
	}
}

func checkView(t *testing.T, what string, msgs []agui.Message, view []placed) {
	t.Helper()
	bad := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s: %s\nthread %+v\nview %+v", what, fmt.Sprintf(format, args...), msgs, view)
	}
	place := map[string]int{}
	var others, shownOthers []string
	for i, m := range msgs {
		place[m.ID] = i
		if m.Role != agui.RoleTool {
			others = append(others, m.ID)
		}
	}
	used := map[string]bool{}
	for i := 0; i < len(view); i++ {
		p := view[i]
		if p.msg.Role == agui.RoleTool {
			bad("an answer at %d follows no call", i)
		}
		shownOthers = append(shownOthers, p.msg.ID)
		if p.at != place[p.msg.ID] || p.filler {
			bad("message %d has the place %d", i, p.at)
		}
		at := p.at
		for _, c := range p.msg.ToolCalls {
			if i++; i >= len(view) || view[i].msg.Role != agui.RoleTool || view[i].msg.ToolCallID != c.ID || view[i].at != at {
				bad("the call %s is not answered in its place", c.ID)
			}
			// the answers the thread has for this call: after it, before another message makes a call of that id
			var own []string
			for _, m := range msgs[at+1:] {
				if m.Role == agui.RoleTool && m.ToolCallID == c.ID {
					own = append(own, m.ID)
				}
				if slices.ContainsFunc(m.ToolCalls, func(o agui.ToolCall) bool { return o.ID == c.ID }) {
					break
				}
			}
			own = slices.DeleteFunc(own, func(id string) bool { return used[id] })
			switch {
			case view[i].filler && len(own) > 0:
				bad("the call %s has the answer %v and is shown none", c.ID, own)
			case !view[i].filler && (len(own) == 0 || own[0] != view[i].msg.ID):
				bad("the call %s is shown %s, its answers are %v", c.ID, view[i].msg.ID, own)
			case !view[i].filler:
				used[view[i].msg.ID] = true
			}
		}
	}
	if !slices.Equal(others, shownOthers) {
		bad("the other messages are %v, were %v", shownOthers, others)
	}
}

// D406, D59: the notes of earlier steps that are kept stand before whole groups: none comes between a call and its answer, whatever the thread, and the model is sent each once.
func TestAKeptNoteDoesNotStandBetweenACallAndItsAnswer(t *testing.T) {
	e := setup(t)
	d := def()
	d.Normalize()
	msgs := threadOf("u a1,2 t2 a3 t3 t1 a4 t4 u")
	for after := 0; after <= len(msgs); after++ {
		m := newMem(d, msgs, run.Input{})
		e.h.Store = m
		e.h.defaults()
		tr := &turn{h: e.h, ctx: context.Background(), claim: claim, rc: &m.rc, def: d, messages: slices.Clone(msgs), limits: ctxwin.Settings{Window: 131072, KeepNotes: true}.Resolve(ctxwin.Settings{}), step: 5}
		if _, err := tr.guardedMessages(); err != nil { // the first view of a run is a batch, which drops the notes
			t.Fatal(err)
		}
		tr.step, tr.notes = 6, []keptNote{{after: after, step: 1, msg: agui.Message{ID: "note", Role: agui.RoleDeveloper, Content: "NOTE"}}}
		got, err := tr.guardedMessages()
		if err != nil {
			t.Fatal(err)
		}
		notes, open := 0, 0
		for i, g := range got {
			switch {
			case g.Role == agui.RoleTool:
				open--
			case open != 0:
				t.Errorf("a note after %d messages: %s stands before the answers at %d", after, g.Role, i)
			default:
				open = len(g.ToolCalls)
			}
			if g.Content == "NOTE" {
				notes++
			}
		}
		if notes != 1 || open != 0 {
			t.Errorf("a note after %d messages: there %d times", after, notes)
		}
	}
}

// wire writes a request to any of the four providers down in order: "call:x" and "answer:x" by the id, or by the tool's name for Gemini, which has no ids, and "text" for anything said.
func wire(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct{ Messages, Input, Contents []map[string]any }
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	var out []string
	item := func(m map[string]any) {
		call, _ := m["functionCall"].(map[string]any)
		answer, _ := m["functionResponse"].(map[string]any)
		switch {
		case m["type"] == "tool_use":
			out = append(out, fmt.Sprint("call:", m["id"]))
		case m["type"] == "tool_result":
			out = append(out, fmt.Sprint("answer:", m["tool_use_id"]))
		case m["type"] == "function_call":
			out = append(out, fmt.Sprint("call:", m["call_id"]))
		case m["type"] == "function_call_output":
			out = append(out, fmt.Sprint("answer:", m["call_id"]))
		case call != nil:
			out = append(out, fmt.Sprint("call:", call["name"]))
		case answer != nil:
			out = append(out, fmt.Sprint("answer:", answer["name"]))
		default:
			out = append(out, "text")
		}
	}
	for _, m := range slices.Concat(req.Messages, req.Input, req.Contents) {
		calls, _ := m["tool_calls"].([]any)
		parts, _ := m["parts"].([]any)
		blocks, _ := m["content"].([]any)
		switch {
		case m["role"] == "tool":
			out = append(out, fmt.Sprint("answer:", m["tool_call_id"]))
		case len(calls) > 0:
			for _, c := range calls {
				out = append(out, fmt.Sprint("call:", c.(map[string]any)["id"]))
			}
		case m["type"] == "function_call" || m["type"] == "function_call_output":
			item(m)
		case len(parts)+len(blocks) > 0:
			for _, b := range append(parts, blocks...) {
				item(b.(map[string]any))
			}
		default:
			out = append(out, "text")
		}
	}
	return out
}

// S5, D406: on the wire of every provider each call of a thread that was left in disorder is followed by its one answer, in the order of the calls.
func TestEveryProviderIsSentAnAnswerForEveryCall(t *testing.T) {
	call := func(id, name string) agui.ToolCall {
		c := agui.ToolCall{ID: id, Type: "function"}
		c.Function.Name, c.Function.Arguments = name, "{}"
		return c
	}
	thread := []agui.Message{
		{ID: "u1", Role: agui.RoleUser, Content: "pick and echo"},
		{ID: "a1", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{call("c1", "ui_pick"), call("c2", "echo")}},
		{ID: "t2", Role: agui.RoleTool, ToolCallID: "c2", Content: "hi"},
		{ID: "m1", Role: agui.RoleUser, Kind: agui.KindInterjection, Content: "the red one"},
		{ID: "a2", Role: agui.RoleAssistant, Content: "done"},
		{ID: "t1", Role: agui.RoleTool, ToolCallID: "c1", Content: "blue"},
		{ID: "u2", Role: agui.RoleUser, Content: "echo this"},
		{ID: "a3", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{call("c3", "echo")}}, // cancelled while it waited
		{ID: "u3", Role: agui.RoleUser, Content: "hello again"},
	}
	fm := fakemodel.New()
	fm.Script = func([]fakemodel.Message, []string) fakemodel.Turn { return fakemodel.Turn{Text: "hello"} }
	next := fm.Handler()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	}))
	defer srv.Close()
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	o, err := openai.New(openai.Config{Name: "openai", BaseURL: srv.URL + "/v1", HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	a, err := anthropic.New(anthropic.Config{Name: "anthropic", BaseURL: srv.URL, HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	g, err := gemini.New(gemini.Config{Name: "gemini", BaseURL: srv.URL, HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	r, err := openairesponses.New(openairesponses.Config{Name: "responses", BaseURL: srv.URL + "/v1", HTTP: hc, Settings: model.ResponsesSettings(model.ProviderSettings{})})
	if err != nil {
		t.Fatal(err)
	}
	e := setup(t)
	e.h.Providers = model.NewRegistry(o, a, g, r)
	for _, provider := range []string{"openai", "anthropic", "gemini", "responses"} {
		d := def()
		d.Model.Provider = provider
		m := newMem(d, slices.Clone(thread), run.Input{})
		e.h.Store = m
		if err := e.h.Run(context.Background(), claim); err != nil || m.status != run.StatusCompleted {
			t.Fatalf("%s: %v %s %s", provider, err, m.status, m.failMessage)
		}
		want := "call:c1 call:c2 answer:c1 answer:c2 text text text call:c3 answer:c3 text"
		if provider == "gemini" {
			want = "call:ui_pick call:echo answer:ui_pick answer:echo text text text call:echo answer:echo text"
		}
		if got := strings.Join(wire(t, body), " "); !strings.Contains(got, want) || strings.Count(got, "call:") != 3 || strings.Count(got, "answer:") != 3 {
			t.Errorf("%s was sent %s", provider, got)
		}
		if n := bytes.Count(body, []byte("No result: this call was never answered.")); n != 1 || !bytes.Contains(body, []byte("blue")) {
			t.Errorf("%s: %d calls without an answer: %s", provider, n, body)
		}
		if len(m.rc.Messages) != len(thread)+1 {
			t.Errorf("%s: the thread was changed: %+v", provider, m.rc.Messages)
		}
	}
}
