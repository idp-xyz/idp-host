package harness

// Structured output (ADR-0001 D127-D135): the attack tests A5-A10, A15, A19-A23 and the delivery of an answer as a message and as an activity.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/internal/structout"
)

type soReply struct {
	delay     time.Duration // the provider answers this long after it was asked, whatever the context says
	after     func()        // run when the answer is ready, before it is returned
	err       error
	text      string
	stop      string
	usage     model.Usage
	toolCalls []agui.ToolCall
	deltas    bool
}

// soProvider is a model provider that answers from a list and remembers what it was asked.
type soProvider struct {
	name    string
	mu      sync.Mutex
	replies []soReply
	reqs    []model.Request
}

func (s *soProvider) Name() string { return s.name }

func (s *soProvider) Complete(_ context.Context, req model.Request, onDelta func(model.Delta)) (*model.Response, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	var r soReply
	if len(s.replies) > 0 {
		r, s.replies = s.replies[0], s.replies[1:]
	}
	s.mu.Unlock()
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	if r.after != nil {
		r.after()
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.deltas {
		for _, c := range strings.SplitAfter(r.text, ",") {
			onDelta(model.Delta{Text: c})
		}
	}
	stop := r.stop
	if stop == "" {
		stop = model.StopEnd
	}
	if len(r.toolCalls) > 0 {
		stop = model.StopToolCalls
	}
	u := r.usage
	if u.PromptTokens == 0 {
		u.PromptTokens, u.CompletionTokens = 10, 7
	}
	u.EffortRequested = req.Effort
	return &model.Response{Message: agui.Message{Role: agui.RoleAssistant, Content: r.text, ToolCalls: r.toolCalls}, StopReason: stop, Usage: u}, nil
}

func (s *soProvider) calls() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.reqs) }

const soPlanSchema = `{"type":"object","properties":{"title":{"type":"string","maxLength":20},"n":{"type":"integer","minimum":1,"maximum":200},"note":{"type":"string"}},"required":["title","n","note"],"additionalProperties":false}`
const soGoodPlan = `{"title":"a","n":5,"note":"x"}`

func structuredDef(delivery string) agent.Definition {
	d := agent.Definition{Instructions: "plan", Model: agent.ModelProfile{Provider: "sp1", Model: "m", Fallbacks: []agent.ModelRef{{Provider: "sp2", Model: "m"}}},
		Output: &agent.Output{Format: "json", Schema: json.RawMessage(soPlanSchema), Delivery: delivery}}
	if delivery == agent.DeliverActivity {
		d.Output.ActivityType = "example/plan"
	}
	return d
}

type sEnv struct {
	h      *Harness
	p1, p2 *soProvider
}

func sSetup(r1, r2 []soReply) *sEnv {
	p1, p2 := &soProvider{name: "sp1", replies: r1}, &soProvider{name: "sp2", replies: r2}
	h := &Harness{Providers: model.NewRegistry(p1, p2), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), DeltaFlush: time.Nanosecond}
	return &sEnv{h: h, p1: p1, p2: p2}
}

func (e *sEnv) run(d agent.Definition, mutate func(*memStore)) *memStore {
	m := newMem(d, user("make a plan"), run.Input{})
	if mutate != nil {
		mutate(m)
	}
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	return m
}

func typesOf(m *memStore) []string { return m.types() }

func hasType(m *memStore, prefix string) bool {
	for _, t := range m.types() {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

func invalids(m *memStore) []map[string]any { return eventsNamed(m, agui.CustomOutputInvalid) }

func TestAStructuredAnswerIsDeliveredAsOneMessageOfTheReencodedBytes(t *testing.T) {
	e := sSetup([]soReply{{text: `{"title":"a","n":5.0,"note":"x"}`, deltas: true}}, nil)
	m := e.run(structuredDef(agent.DeliverMessage), nil)
	if m.status != run.StatusCompleted {
		t.Fatalf("%s %s %s", m.status, m.failCode, m.failMessage)
	}
	const want = `{"title":"a","n":5,"note":"x"}`
	var contents []string
	for _, ev := range m.events {
		if ev.Type() == agui.EventTextMessageContent {
			contents = append(contents, ev["delta"].(string))
		}
	}
	if len(contents) != 1 || contents[0] != want {
		t.Errorf("the text events carried %q, want one event with %s (nothing of the stream)", contents, want)
	}
	if got := m.last(); got.Content != want || got.Kind != "" || got.Role != agui.RoleAssistant {
		t.Errorf("stored %+v", got)
	}
	ts := strings.Join(typesOf(m), ",")
	if !strings.Contains(ts, "TEXT_MESSAGE_START,TEXT_MESSAGE_CONTENT,TEXT_MESSAGE_END") || hasType(m, "ACTIVITY") {
		t.Errorf("%s", ts)
	}
	if got := e.p1.reqs[0].Output; got == nil || string(got.Schema) != soPlanSchema {
		t.Errorf("the provider was not handed the schema: %+v", got)
	}
}

func TestAStructuredAnswerDeliveredAsAnActivity(t *testing.T) {
	e := sSetup([]soReply{{text: `{"title":"a","n":5,"note":"x"}`, deltas: true}}, nil)
	m := e.run(structuredDef(agent.DeliverActivity), nil)
	if m.status != run.StatusCompleted {
		t.Fatalf("%s %s", m.status, m.failMessage)
	}
	var act []agui.Event
	for _, ev := range m.events {
		if ev.Type() == agui.EventActivitySnapshot {
			act = append(act, ev)
		}
	}
	if len(act) != 1 {
		t.Fatalf("%d activity events: %v", len(act), typesOf(m))
	}
	raw, _ := json.Marshal(act[0])
	var got struct {
		Type, MessageID, ActivityType string
		Content                       json.RawMessage
		Replace                       bool
	}
	if err := json.Unmarshal([]byte(strings.NewReplacer(`"messageId"`, `"messageID"`, `"activityType"`, `"activityType"`).Replace(string(raw))), &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != "ACTIVITY_SNAPSHOT" || got.MessageID != "act_run_1" || got.ActivityType != "example/plan" || string(got.Content) != soGoodPlan || !got.Replace {
		t.Errorf("%s", raw)
	}
	if hasType(m, "TEXT_MESSAGE") {
		t.Errorf("text events with an activity: %v", typesOf(m))
	}
	msg := m.last()
	if msg.Kind != agui.KindActivity || msg.ActivityType != "example/plan" || msg.ID != "act_run_1" || msg.Content != soGoodPlan || msg.Role != agui.RoleAssistant {
		t.Errorf("thread message %+v", msg)
	}
	if ts := typesOf(m); ts[len(ts)-1] != "RUN_FINISHED" {
		t.Errorf("%v", ts)
	}
}

// A9: the activity type and the id are the release's and the HOST's; a field of the model's own with the same name does nothing
func TestA9TheModelCannotNameTheActivityOrItsId(t *testing.T) {
	d := structuredDef(agent.DeliverActivity)
	d.Output.Schema = json.RawMessage(`{"type":"object","properties":{"activityType":{"type":"string"},"messageId":{"type":"string"}},"required":["activityType","messageId"],"additionalProperties":false}`)
	e := sSetup([]soReply{{text: `{"activityType":"a2ui-surface","messageId":"act_other"}`}}, nil)
	m := e.run(d, nil)
	for _, ev := range m.events {
		if ev.Type() == agui.EventActivitySnapshot && (ev["activityType"] != "example/plan" || ev["messageId"] != "act_run_1") {
			t.Errorf("%v", ev)
		}
	}
	if m.last().ActivityType != "example/plan" || m.last().ID != "act_run_1" {
		t.Errorf("%+v", m.last())
	}
}

// A5, A6, A15, A22: an answer that does not hold is never sent, in whole or in part; the event says where and nothing of what; the router is not told
func TestA5A6A15A22AnAnswerThatDoesNotHoldIsNeverSentAndEndsAsOutputInvalid(t *testing.T) {
	secret := "SECRET-VALUE-9876"
	fence := "```json\n" + `{"title":"a","n":5,"note":"` + secret + `"}` + "\n```"
	e := sSetup([]soReply{{text: fence, deltas: true}}, []soReply{{text: `{"title":"` + secret + strings.Repeat("x", 30) + `","n":5,"note":"y"}`, deltas: true}})
	m := e.run(structuredDef(agent.DeliverMessage), nil)
	if m.status != run.StatusFailed || m.failCode != "OUTPUT_INVALID" {
		t.Fatalf("%s %s %s", m.status, m.failCode, m.failMessage)
	}
	if hasType(m, "TEXT_MESSAGE") || hasType(m, "ACTIVITY") {
		t.Errorf("content was sent: %v", typesOf(m))
	}
	inv := invalids(m)
	if len(inv) != 2 {
		t.Fatalf("%d output.invalid events", len(inv))
	}
	v0, v1 := inv[0], inv[1]
	if v0["stage"] != "parse" || v0["provider"] != "sp1" || v1["stage"] != "schema" || v1["provider"] != "sp2" || v1["instanceLocation"] != "/title" || !strings.HasSuffix(v1["keywordLocation"].(string), "/maxLength") {
		t.Errorf("%v %v", v0, v1)
	}
	for _, ev := range m.events {
		if raw, _ := json.Marshal(ev); strings.Contains(string(raw), secret) {
			t.Errorf("the model's text is in an event: %s", raw)
		}
	}
	if msgs := m.rc.Messages; len(msgs) != 1 {
		t.Errorf("the thread was written: %+v", msgs)
	}
	for _, name := range []string{"sp1/m", "sp2/m"} {
		if st := e.h.Router.Stats()[name]; st.Calls != 0 {
			t.Errorf("the router was told about %s: %+v", name, st)
		}
	}
}

// A20: the usage of every attempt is the step's
func TestA20TheStepRecordsTheSumOfTheAttemptsAndAFallbackThatHoldsCompletes(t *testing.T) {
	e := sSetup([]soReply{{text: "not json", usage: model.Usage{PromptTokens: 100, CompletionTokens: 40, ReasoningTokens: 10}}}, []soReply{{text: soGoodPlan, usage: model.Usage{PromptTokens: 120, CompletionTokens: 30, ReasoningTokens: 5}}})
	m := e.run(structuredDef(agent.DeliverMessage), nil)
	if m.status != run.StatusCompleted || len(m.steps) != 1 {
		t.Fatalf("%s %s", m.status, m.failMessage)
	}
	if st := m.steps[0]; st.PromptTokens != 220 || st.CompletionTokens != 70 || st.Provider != "sp2" {
		t.Errorf("%+v", st)
	}
	u := eventsNamed(m, agui.CustomUsage)
	if len(u) != 1 || u[0]["promptTokens"] != 220.0 || u[0]["completionTokens"] != 70.0 || u[0]["reasoningTokens"] != 15.0 {
		t.Errorf("%v", u)
	}
	if st := e.h.Router.Stats()["sp2/m"]; st.Calls != 1 {
		t.Errorf("the candidate that answered is observed: %+v", st)
	}
	if st := e.h.Router.Stats()["sp1/m"]; st.Calls != 0 {
		t.Errorf("the one that did not hold is not: %+v", st)
	}
	// both fail: the step still records both
	e2 := sSetup([]soReply{{text: "x", usage: model.Usage{PromptTokens: 100, CompletionTokens: 40}}}, []soReply{{text: "y", usage: model.Usage{PromptTokens: 120, CompletionTokens: 30}}})
	m2 := e2.run(structuredDef(agent.DeliverMessage), nil)
	if len(m2.steps) != 1 || m2.steps[0].PromptTokens != 220 || m2.steps[0].CompletionTokens != 70 {
		t.Errorf("%+v", m2.steps)
	}
}

type budgetStore struct {
	*memStore
	left int64
}

func (b *budgetStore) BudgetLeft(context.Context, *run.Claim, int64, int64) (int64, bool, error) {
	return b.left, true, nil
}

func TestA20MaxAttemptsAndTheRemainingBudgetBoundTheAttempts(t *testing.T) {
	d := structuredDef(agent.DeliverMessage)
	d.Output.MaxAttempts = 1
	e := sSetup([]soReply{{text: "x"}}, []soReply{{text: soGoodPlan}})
	m := e.run(d, nil)
	if m.failCode != "OUTPUT_INVALID" || e.p2.calls() != 0 {
		t.Errorf("maxAttempts 1: %s, the second candidate was asked %d times", m.failCode, e.p2.calls())
	}
	// the first attempt spent what was left: the second candidate is not tried
	e2 := sSetup([]soReply{{text: "x", usage: model.Usage{PromptTokens: 90, CompletionTokens: 20}}}, []soReply{{text: soGoodPlan}})
	m2 := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	e2.h.Store = &budgetStore{m2, 100}
	_ = e2.h.Run(context.Background(), claim)
	if m2.failCode != "OUTPUT_INVALID" || e2.p2.calls() != 0 {
		t.Errorf("budget: %s, the second candidate was asked %d times", m2.failCode, e2.p2.calls())
	}
	// room left: it is tried
	e3 := sSetup([]soReply{{text: "x", usage: model.Usage{PromptTokens: 90, CompletionTokens: 20}}}, []soReply{{text: soGoodPlan}})
	m3 := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	e3.h.Store = &budgetStore{m3, 100000}
	_ = e3.h.Run(context.Background(), claim)
	if m3.status != run.StatusCompleted {
		t.Errorf("%s", m3.failCode)
	}
}

// A7: the forbidden word written with escapes is still the forbidden word; the words of different strings are checked joined too
func TestA7AnEscapedForbiddenWordIsBlocked(t *testing.T) {
	for name, text := range map[string]string{
		"escape":        `{"title":"a","n":5,"note":"the forbidden word"}`,
		"across values": `{"title":"alpha","n":5,"note":"beta"}`,
	} {
		d := structuredDef(agent.DeliverMessage)
		d.Guards.Output.Patterns = []string{`forbidden`}
		if name == "across values" {
			d.Guards.Output.Patterns = []string{`alpha\nbeta`}
		}
		e := sSetup([]soReply{{text: text}}, []soReply{{text: soGoodPlan}})
		m := e.run(d, nil)
		if m.status != run.StatusFailed || m.failCode != run.FailGuard || hasType(m, "TEXT_MESSAGE") || e.p2.calls() != 0 {
			t.Errorf("%s: %s %s, events %v", name, m.status, m.failCode, typesOf(m))
		}
	}
}

// A8: a redaction would break the JSON: it blocks instead
func TestA8ARedactionPatternBlocksAndDoesNotRewrite(t *testing.T) {
	d := structuredDef(agent.DeliverMessage)
	d.Guards.Output.Redact = []string{"email"}
	e := sSetup([]soReply{{text: `{"title":"a","n":5,"note":"mail me at bob@example.com"}`}}, nil)
	m := e.run(d, nil)
	if m.failCode != run.FailGuard || hasType(m, "TEXT_MESSAGE") {
		t.Errorf("%s %v", m.failCode, typesOf(m))
	}
	for _, msg := range m.rc.Messages {
		if strings.Contains(msg.Content, "REDACTED") || strings.Contains(msg.Content, "bob@") {
			t.Errorf("stored %q", msg.Content)
		}
	}
}

// A19: U+0000 is refused at once, and the run does not go round again
func TestA19ANulInAStringEndsTheRunAfterTheCandidates(t *testing.T) {
	e := sSetup([]soReply{{text: `{"title":"a\u0000b","n":5,"note":"x"}`}, {text: soGoodPlan}}, []soReply{{text: `{"title":"a\u0000b","n":5,"note":"x"}`}})
	m := e.run(structuredDef(agent.DeliverMessage), nil)
	if m.failCode != "OUTPUT_INVALID" || e.p1.calls() != 1 || e.p2.calls() != 1 {
		t.Errorf("%s: %d and %d calls", m.failCode, e.p1.calls(), e.p2.calls())
	}
}

// A3 through the harness: the release's limits are the limits of the answer
func TestTheReleasesMaxBytesAndMaxDepthBoundTheAnswer(t *testing.T) {
	d := structuredDef(agent.DeliverMessage)
	d.Output.MaxBytes = 20
	e := sSetup([]soReply{{text: soGoodPlan}}, []soReply{{text: soGoodPlan}})
	m := e.run(d, nil)
	inv := invalids(m)
	if m.failCode != "OUTPUT_INVALID" || len(inv) != 2 || inv[0]["stage"] != "size" {
		t.Errorf("%s %v", m.failCode, inv)
	}
	d2 := structuredDef(agent.DeliverMessage)
	d2.Output.MaxDepth = 1
	d2.Output.Schema = json.RawMessage(`{"type":"object","properties":{"a":{"type":"object","properties":{},"required":[],"additionalProperties":false}},"required":["a"],"additionalProperties":false}`)
	e2 := sSetup([]soReply{{text: `{"a":{}}`}}, []soReply{{text: `{"a":{}}`}})
	if m2 := e2.run(d2, nil); invalids(m2)[0]["stage"] != "parse" {
		t.Errorf("depth: %v", invalids(m2))
	}
}

// A21: no tool by any path
func TestA21ToolCallsAndTruncationAreInvalidAndNoToolIsOffered(t *testing.T) {
	call := agui.ToolCall{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "danger", Arguments: "{}"}}
	e := sSetup([]soReply{{text: soGoodPlan, toolCalls: []agui.ToolCall{call}}}, []soReply{{text: soGoodPlan[:10], stop: model.StopLength}})
	m := e.run(structuredDef(agent.DeliverMessage), func(m *memStore) {
		m.rc.Run.Input.Tools = []agui.Tool{{Name: "frontend_tool", Description: "x"}}
	})
	inv := invalids(m)
	if m.failCode != "OUTPUT_INVALID" || len(inv) != 2 || inv[0]["stage"] != "tool_call" || inv[1]["stage"] != "truncated" {
		t.Fatalf("%s %v", m.failCode, inv)
	}
	for _, p := range []*soProvider{e.p1, e.p2} {
		for _, r := range p.reqs {
			if len(r.Tools) != 0 {
				t.Errorf("tools were offered: %v", r.Tools)
			}
		}
	}
	if e.p2.calls() != 1 {
		t.Errorf("a cut answer was retried as a runaway: %d calls", e.p2.calls())
	}
}

// A23: no memory
func TestA23AStructuredAgentIsNotRemembered(t *testing.T) {
	spy, c := newCMISpy(t, 201)
	e := sSetup([]soReply{{text: soGoodPlan}}, nil)
	e.h.Remember = rememberer(c)
	d := structuredDef(agent.DeliverMessage)
	d.Context = agent.ContextPolicy{CMI: true}
	m := e.run(d, nil)
	e.h.WaitMemory()
	if m.status != run.StatusCompleted || len(spy.bodies) != 0 {
		t.Errorf("%s: %d memory writes", m.status, len(spy.bodies))
	}
}

type recProcessor struct {
	in  ProcessInput
	out []agui.Event
}

func (p *recProcessor) Process(_ context.Context, in ProcessInput) ([]agui.Event, error) {
	p.in = in
	return p.out, nil
}

// the processor of H4 returns events; what the thread keeps is the validated answer whatever it returns
func TestTheProcessorGetsTheValidatedAnswerAndItsEventsComeAfterTheActivity(t *testing.T) {
	e := sSetup([]soReply{{text: `{"title":"a","n":5.0,"note":"x"}`}}, nil)
	p := &recProcessor{out: []agui.Event{agui.Custom("idp.test/bound", map[string]any{"revenue": 123456})}}
	e.h.Processor = p
	m := e.run(structuredDef(agent.DeliverActivity), nil)
	if string(p.in.Output) != soGoodPlan || p.in.RunID != "run_1" || p.in.ThreadID != "thr_1" || p.in.ActivityType != "example/plan" {
		t.Errorf("%+v", p.in)
	}
	ts := strings.Join(typesOf(m), ",")
	if !strings.Contains(ts, "ACTIVITY_SNAPSHOT,CUSTOM:idp.test/bound") {
		t.Errorf("%s", ts)
	}
	for _, msg := range m.rc.Messages {
		if strings.Contains(msg.Content, "123456") {
			t.Errorf("a processor's data is in the thread: %q", msg.Content)
		}
	}
	if m.last().Content != soGoodPlan {
		t.Errorf("%q", m.last().Content)
	}
}

// D127: the effort is the release's; usage says what was asked and what was applied, and the thinking tokens
func TestTheReleasesEffortIsRequestedAndReportedInUsage(t *testing.T) {
	e := sSetup([]soReply{{text: soGoodPlan, usage: model.Usage{PromptTokens: 10, CompletionTokens: 50, ReasoningTokens: 40, EffortApplied: "low"}}}, nil)
	d := structuredDef(agent.DeliverMessage)
	d.Model.Effort = model.EffortLow
	m := e.run(d, nil)
	if e.p1.reqs[0].Effort != model.EffortLow {
		t.Errorf("effort %q", e.p1.reqs[0].Effort)
	}
	v := eventsNamed(m, agui.CustomUsage)[0]
	if v["effortRequested"] != "low" || v["effortApplied"] != "low" || v["reasoningTokens"] != 40.0 {
		t.Errorf("%v", v)
	}
}

// D132 as a second line: a definition that reached the harness with tools (the API and the compile refuse it) is run without any
func TestAStructuredAgentIsRunWithoutToolsEvenIfItsDefinitionHasThem(t *testing.T) {
	d := structuredDef(agent.DeliverMessage)
	d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
	d.Context = agent.ContextPolicy{CMI: true, Tools: []string{agent.KnowledgeSearchTool}}
	e := sSetup([]soReply{{text: soGoodPlan}}, nil)
	m := e.run(d, nil)
	if m.status != run.StatusCompleted {
		t.Fatalf("%s %s", m.status, m.failMessage)
	}
	if len(e.p1.reqs[0].Tools) != 0 {
		t.Errorf("tools offered: %v", e.p1.reqs[0].Tools)
	}
}

// soSpyStore records every FinishStep, also those the fence refuses: what a worker that lost its claim still records of a call that was spent.
type soSpyStore struct {
	*memStore
	mu2      sync.Mutex
	finished []run.Step
}

func (s *soSpyStore) FinishStep(ctx context.Context, c *run.Claim, st run.Step, ev []agui.Event) error {
	s.mu2.Lock()
	s.finished = append(s.finished, st)
	s.mu2.Unlock()
	return s.memStore.FinishStep(ctx, c, st, ev)
}

func (s *soSpyStore) last() run.Step {
	s.mu2.Lock()
	defer s.mu2.Unlock()
	if len(s.finished) == 0 {
		return run.Step{}
	}
	return s.finished[len(s.finished)-1]
}

func (s *soSpyStore) maxTokens() (p, c int, estimated bool) {
	s.mu2.Lock()
	defer s.mu2.Unlock()
	for _, st := range s.finished {
		p, c, estimated = max(p, st.PromptTokens), max(c, st.CompletionTokens), estimated || st.UsageEstimated
	}
	return
}

// Review 1, must-fix 3: the structured outcome does not depend on the call context being alive. A provider that answers (valid or not) after the
// run's deadline made the guard dereference a missing answer and brought the process down; now nothing is sent and the step records the usage.
func TestAnAnswerThatArrivesAfterTheDeadlineIsNeverSentAndNeverCrashes(t *testing.T) {
	for name, text := range map[string]string{"valid": soGoodPlan, "invalid": "not json"} {
		for _, delivery := range []string{agent.DeliverMessage, agent.DeliverActivity} {
			e := sSetup([]soReply{{text: text, delay: 150 * time.Millisecond, usage: model.Usage{PromptTokens: 100, CompletionTokens: 40}}}, []soReply{{text: soGoodPlan}})
			m := newMem(structuredDef(delivery), user("plan"), run.Input{})
			m.rc.Run.DeadlineAt = time.Now().Add(40 * time.Millisecond)
			sp := &soSpyStore{memStore: m}
			e.h.Store = sp
			_ = e.h.Run(context.Background(), claim)
			if hasType(m, "TEXT_MESSAGE") || hasType(m, "ACTIVITY") {
				t.Errorf("%s/%s: content was sent: %v", name, delivery, typesOf(m))
			}
			if len(m.rc.Messages) != 1 {
				t.Errorf("%s/%s: the thread was written: %+v", name, delivery, m.rc.Messages)
			}
			if m.status != run.StatusFailed || m.failCode != run.FailTimeout {
				t.Errorf("%s/%s: %s %s", name, delivery, m.status, m.failCode)
			}
			if p, c, _ := sp.maxTokens(); p != 100 || c != 40 {
				t.Errorf("%s/%s: the step recorded %d/%d tokens, the call used 100/40", name, delivery, p, c)
			}
			if e.p2.calls() != 0 {
				t.Errorf("%s/%s: another candidate was asked after the deadline", name, delivery)
			}
		}
	}
}

// Review 1, should-fix 5: a fence (the conversation deleted) after a call that was spent records its real usage
func TestAFenceAfterAnInvalidAnswerStillRecordsTheRealUsage(t *testing.T) {
	m := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	e := sSetup([]soReply{{text: "not json", usage: model.Usage{PromptTokens: 100, CompletionTokens: 40}, after: func() { m.mu.Lock(); m.fenced = true; m.mu.Unlock() }}}, []soReply{{text: soGoodPlan}})
	sp := &soSpyStore{memStore: m}
	e.h.Store = sp
	_ = e.h.Run(context.Background(), claim)
	if p, c, _ := sp.maxTokens(); p != 100 || c != 40 {
		t.Errorf("recorded %d/%d, the call used 100/40", p, c)
	}
	// and a valid answer whose emission is fenced
	m2 := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	e2 := sSetup([]soReply{{text: soGoodPlan, usage: model.Usage{PromptTokens: 100, CompletionTokens: 40}, after: func() { m2.mu.Lock(); m2.fenceAt = m2.appends + 1; m2.mu.Unlock() }}}, nil)
	sp2 := &soSpyStore{memStore: m2}
	e2.h.Store = sp2
	_ = e2.h.Run(context.Background(), claim)
	if p, c, _ := sp2.maxTokens(); p != 100 || c != 40 {
		t.Errorf("a fenced emission recorded %d/%d, the call used 100/40", p, c)
	}
}

// Review 1, should-fix 6: A is invalid, B is cut by the deadline: the step is A plus B's estimate, and says it is an estimate
func TestACutSecondCandidateIsEstimatedAndAddedToTheFirstAttempt(t *testing.T) {
	e := sSetup([]soReply{{text: "not json", usage: model.Usage{PromptTokens: 100, CompletionTokens: 40}}}, nil)
	e.h.Providers = model.NewRegistry(e.p1, &soBlocking{name: "sp2"})
	m := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	m.rc.Run.DeadlineAt = time.Now().Add(150 * time.Millisecond)
	sp := &soSpyStore{memStore: m}
	e.h.Store = sp
	_ = e.h.Run(context.Background(), claim)
	st := sp.last()
	if !st.UsageEstimated || st.PromptTokens <= 100 || st.CompletionTokens < 40 {
		t.Errorf("the step is %d/%d (estimated %v): A's 100/40 and an estimate of B's are both owed", st.PromptTokens, st.CompletionTokens, st.UsageEstimated)
	}
}

// soBlocking is a provider that answers nothing until its context ends.
type soBlocking struct{ name string }

func (b *soBlocking) Name() string { return b.name }
func (b *soBlocking) Complete(ctx context.Context, _ model.Request, _ func(model.Delta)) (*model.Response, error) {
	<-ctx.Done()
	return nil, &model.Error{Code: "canceled"}
}

// Review 1 nit: when an attempt did not hold and a later one failed another way, the run is OUTPUT_INVALID, and the usage of the first is owed
func TestAnInvalidAnswerThenAnotherFailureEndsAsOutputInvalid(t *testing.T) {
	e := sSetup([]soReply{{text: "not json", usage: model.Usage{PromptTokens: 100, CompletionTokens: 40}}}, []soReply{{err: &model.Error{Code: "status", Status: 400}}})
	m := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	sp := &soSpyStore{memStore: m}
	e.h.Store = sp
	_ = e.h.Run(context.Background(), claim)
	if m.failCode != "OUTPUT_INVALID" {
		t.Errorf("%s %s", m.failCode, m.failMessage)
	}
	if p, c, _ := sp.maxTokens(); p != 100 || c != 40 {
		t.Errorf("recorded %d/%d", p, c)
	}
}

// Review 1 nit: a cancel after an activity answer closes no text message that was never opened
func TestACancelAfterAnActivityAnswerEmitsNoTextMessageEnd(t *testing.T) {
	m := newMem(structuredDef(agent.DeliverActivity), user("plan"), run.Input{})
	e := sSetup([]soReply{{text: soGoodPlan, after: func() { m.mu.Lock(); m.rc.Run.CancelRequested = true; m.mu.Unlock() }}}, nil)
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	if hasType(m, "TEXT_MESSAGE") {
		t.Errorf("%v", typesOf(m))
	}
}

// Review 1 nit: the H4 processor works under the run's deadline and cancel
func TestTheProcessorIsCalledWithTheRunsContext(t *testing.T) {
	e := sSetup([]soReply{{text: soGoodPlan}}, nil)
	var got context.Context
	e.h.Processor = soCtxProcessor(func(ctx context.Context) { got = ctx })
	m := newMem(structuredDef(agent.DeliverActivity), user("plan"), run.Input{})
	m.rc.Run.DeadlineAt = time.Now().Add(time.Minute)
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	if got == nil {
		t.Fatal("not called")
	}
	if _, ok := got.Deadline(); !ok && got.Done() == nil {
		t.Error("the processor's context is bounded by nothing")
	}
	if got.Err() == nil {
		t.Error("its context outlived the run: it is not the run's")
	}
}

type soCtxProcessor func(ctx context.Context)

func (f soCtxProcessor) Process(ctx context.Context, _ ProcessInput) ([]agui.Event, error) {
	f(ctx)
	return nil, nil
}

// Review 1, should-fix 7: a release with an effort has no tools either, so a frontend tool is not offered
func TestAnEffortReleaseIsOfferedNoFrontendTool(t *testing.T) {
	d := agent.Definition{Instructions: "think", Model: agent.ModelProfile{Provider: "sp1", Model: "m", Effort: model.EffortHigh}}
	e := sSetup([]soReply{{text: "done"}}, nil)
	m := newMem(d, user("hi"), run.Input{})
	m.rc.Run.Input.Tools = []agui.Tool{{Name: "frontend_tool", Description: "x"}}
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	if len(e.p1.reqs) != 1 || len(e.p1.reqs[0].Tools) != 0 {
		t.Errorf("%+v", e.p1.reqs)
	}
}

// D136: an answer whose validation passes the work budget is one that does not hold, at stage budget, whatever the schema
func TestAValidationThatPassesTheBudgetIsAnInvalidAnswerAtStageBudget(t *testing.T) {
	old := structout.Budget
	structout.Budget = 3
	defer func() { structout.Budget = old }()
	e := sSetup([]soReply{{text: soGoodPlan}}, []soReply{{text: soGoodPlan}})
	m := e.run(structuredDef(agent.DeliverMessage), nil)
	inv := invalids(m)
	if m.failCode != "OUTPUT_INVALID" || len(inv) != 2 || inv[0]["stage"] != "budget" {
		t.Errorf("%s %v", m.failCode, inv)
	}
}

// Review 2, should-fix 4: the harness's own goroutines do not take the process down
func panicAt(where string) func(string) {
	return func(w string) {
		if w == where {
			panic("boom at " + where)
		}
	}
}

func TestAPanicInAParallelToolCallFailsTheRunAndNotTheProcess(t *testing.T) {
	for _, where := range []string{"invoke", "commit"} {
		e, m := pSetup(t, rd("a", 0), rd("b", 0))
		e.h.panicHook = panicAt(where)
		e.h.Store = m
		_ = e.h.Run(context.Background(), claim)
		if m.status != run.StatusFailed || m.failCode != run.FailInternal {
			t.Errorf("%s: %s %s", where, m.status, m.failCode)
		}
	}
}

func TestAPanicInTheWatcherOrTheMemoryWriterIsLoggedAndTheRunGoesOn(t *testing.T) {
	for _, where := range []string{"watcher", "memory"} {
		e := setup(t)
		logs := &soSyncBuf{}
		e.h.Log = slog.New(slog.NewTextHandler(logs, nil))
		e.h.panicHook = panicAt(where)
		spy, c := newCMISpy(t, 201)
		_ = spy
		e.h.Remember = rememberer(c)
		m := runRemembered(t, e, cmiAgent(), user("hello"), nil)
		if m.status != run.StatusCompleted || !strings.Contains(logs.String(), "boom at "+where) {
			t.Errorf("%s: %s, log %q", where, m.status, logs.String())
		}
	}
}

// and the open step row of a call that was in progress is finished with the usage known, estimated
func TestAPanicInTheTurnFinishesTheOpenStepWithAnEstimate(t *testing.T) {
	e := sSetup([]soReply{{text: soGoodPlan}}, nil)
	e.h.panicHook = panicAt("model-call")
	m := newMem(structuredDef(agent.DeliverMessage), user("plan"), run.Input{})
	sp := &soSpyStore{memStore: m}
	e.h.Store = sp
	_ = e.h.Run(context.Background(), claim)
	if m.status != run.StatusFailed || m.failCode != run.FailInternal {
		t.Fatalf("%s %s", m.status, m.failCode)
	}
	if p, _, est := sp.maxTokens(); p <= 0 || !est {
		t.Errorf("the step was recorded with %d prompt tokens (estimated %v)", p, est)
	}
}

// soSyncBuf is a log buffer that the harness's goroutines and the test may use at once.
type soSyncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *soSyncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *soSyncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type soPanicProcessor struct{}

func (soPanicProcessor) Process(context.Context, ProcessInput) ([]agui.Event, error) {
	panic("boom in the processor")
}

// Review 3, should-fix: a panic after the model call returned (here in the H4 processor, before the step is finished) keeps the usage the call really had
func TestAPanicAfterTheCallReturnedKeepsTheStepsRealUsage(t *testing.T) {
	e := sSetup([]soReply{{text: soGoodPlan, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500}}}, nil)
	e.h.Processor = soPanicProcessor{}
	m := newMem(structuredDef(agent.DeliverActivity), user("plan"), run.Input{})
	sp := &soSpyStore{memStore: m}
	e.h.Store = sp
	_ = e.h.Run(context.Background(), claim)
	if m.status != run.StatusFailed || m.failCode != run.FailInternal {
		t.Fatalf("%s %s", m.status, m.failCode)
	}
	if p, c, est := sp.maxTokens(); p != 1000 || c != 500 || est {
		t.Errorf("the step row has %d/%d (estimated %v), the call used 1000/500", p, c, est)
	}
}
