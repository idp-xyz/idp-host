package harness

// Kind openai-responses in the harness (ADR-0001 D331 to D336): a run that thinks keeps its tools, and what the provider reasoned goes back within the claim,
// from memory, as far as it is there. Against the double, which refuses what the real API refuses.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/ctxwin"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

type gptRig struct {
	e   *env
	srv *fakemodel.Server
	log *bytes.Buffer
}

// newGPT puts a provider "gpt" of kind openai-responses into the harness, with the settings the configuration would make of ps.
func newGPT(t *testing.T, script fakemodel.Script, ps model.ProviderSettings) *gptRig {
	t.Helper()
	r := &gptRig{e: setup(t), log: &bytes.Buffer{}}
	r.e.h.ProviderSettings = map[string]model.ProviderSettings{}
	r.srv = r.add(t, "gpt", script, ps)
	r.e.h.Log = slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return r
}

func (r *gptRig) add(t *testing.T, name string, script fakemodel.Script, ps model.ProviderSettings) *fakemodel.Server {
	t.Helper()
	srv := fakemodel.New()
	srv.Script, srv.CallIDPrefix = script, name
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	hc, _ := model.NewHTTPClient(5*time.Second, "")
	settings := model.ResponsesSettings(ps)
	p, err := openairesponses.New(openairesponses.Config{Name: name, BaseURL: hs.URL + "/v1", HTTP: hc, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	r.e.h.Providers = withProvider(t, r.e.h.Providers, p)
	r.e.h.ProviderSettings[name] = settings
	r.e.h.Retry[name] = model.RetryPolicy{Backoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}
	return srv
}

func gptDef(effort string, fallbacks ...agent.ModelRef) agent.Definition {
	d := def()
	d.Model = agent.ModelProfile{Provider: "gpt", Model: "gpt-5.5", Effort: effort, Fallbacks: fallbacks}
	d.Confirmation = agent.ConfirmationPolicy{Default: agent.ConfirmAuto}
	return d
}

func (r *gptRig) run(t *testing.T, d agent.Definition, msgs []agui.Message, edit func(*memStore)) *memStore {
	t.Helper()
	m := newMem(d, msgs, run.Input{})
	if edit != nil {
		edit(m)
	}
	r.e.h.Store = m
	var f *run.Failure
	if err := r.e.h.Run(context.Background(), claim); err != nil && !errorsAs(err, &f) {
		t.Fatal(err)
	}
	return m
}

type gptBody struct {
	Reasoning *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Tools       []any            `json:"tools"`
	Temperature *float64         `json:"temperature"`
	Input       []map[string]any `json:"input"`
	Text        map[string]any   `json:"text"`
	Presence    *float64         `json:"presence_penalty"`
}

func (b gptBody) effort() string {
	if b.Reasoning == nil {
		return ""
	}
	return b.Reasoning.Effort
}

// items is the encrypted contents of a body's reasoning items, each checked to stand right before the message it belongs to and to have no id.
func (b gptBody) items(t *testing.T) []string {
	t.Helper()
	var out []string
	for i, it := range b.Input {
		if it["type"] != "reasoning" {
			continue
		}
		if len(it) != 3 || it["summary"] == nil {
			t.Errorf("a reasoning item has more or less than its type, summary and content: %v", keysOf(it))
		}
		if next := b.Input[i+1]; next["type"] != "function_call" && next["type"] != "reasoning" && next["role"] != "assistant" {
			t.Errorf("a reasoning item stands before %v", next)
		}
		out = append(out, it["encrypted_content"].(string))
	}
	return out
}

func keysOf(m map[string]any) (out []string) {
	for k := range m {
		out = append(out, k)
	}
	return out
}

func gptBodies(t *testing.T, srv *fakemodel.Server) []gptBody {
	t.Helper()
	var out []gptBody
	for _, raw := range srv.Bodies() {
		var b gptBody
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

// noTrace fails when anything encrypted is where a member, an operator or the store could find it.
func (r *gptRig) noTrace(t *testing.T, m *memStore) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, msg := range m.rc.Messages {
		if msg.State != nil {
			t.Errorf("a message carries provider state, which the store would keep: %+v", msg.State)
		}
	}
	events, _ := json.Marshal(m.events)
	msgs, _ := json.Marshal(m.rc.Messages)
	steps, _ := json.Marshal(m.steps)
	for what, text := range map[string]string{"events": string(events), "messages": string(msgs), "steps": string(steps), "log": r.log.String()} {
		if strings.Contains(text, "gAAAA") {
			t.Errorf("encrypted reasoning is in the %s", what)
		}
	}
}

// D332, D333: the headline. With an effort and tools the run goes through its steps; each request gives back, unchanged and in order, every item the double
// made before it; nothing of them is stored or shown.
func TestARunOnAResponsesProviderThinksWithToolsAndGivesItsReasoningBack(t *testing.T) {
	r := newGPT(t, steps(3, ""), model.ProviderSettings{})
	m := r.run(t, gptDef(model.EffortHigh), user("please sum"), nil)
	mustComplete(t, m)
	made := r.srv.EncryptedItems()
	bs := gptBodies(t, r.srv)
	if len(bs) != 4 || len(made) != 4 || r.srv.Strict400s() != 0 {
		t.Fatalf("%d requests, %d items, %d refused", len(bs), len(made), r.srv.Strict400s())
	}
	for i, b := range bs {
		if b.effort() != "high" || len(b.Tools) == 0 {
			t.Errorf("request %d: effort %q, %d tools", i+1, b.effort(), len(b.Tools))
		}
		if got := b.items(t); strings.Join(got, ",") != strings.Join(made[:i], ",") {
			t.Errorf("request %d gives back %d items, want the %d made before it, unchanged", i+1, len(got), i)
		}
	}
	for _, name := range []string{agui.CustomReasoningToolsWithheld, agui.CustomReasoningUnavailable, agui.CustomReasoningRejected, agui.CustomModelError} {
		if got := customEvents(m, name); len(got) != 0 {
			t.Errorf("%s: %v", name, got)
		}
	}
	r.noTrace(t, m)
}

// D333 at run time: without the capability the tools are withheld; a release that also names a candidate that may not think beside tools loses them, and the
// event names that candidate; without an effort only the kind's default thinks, and the tools stay.
func TestTheToolsOfARunFollowTheCapabilityOfEveryCandidate(t *testing.T) {
	chat := agent.ModelRef{Provider: "fake", Model: "fake-1"} // kind openai
	for _, c := range []struct {
		name     string
		d        agent.Definition
		without  bool // the configuration moved: the provider lost the capability
		withheld string
	}{
		{"high", gptDef(model.EffortHigh), false, ""},
		{"no effort", gptDef(""), false, ""},
		{"no effort, a Chat fallback", gptDef("", chat), false, ""},
		{"low, a Chat fallback", gptDef(model.EffortLow, chat), false, "fake/fake-1"},
		{"high, the capability gone", gptDef(model.EffortHigh), true, "gpt/gpt-5.5"},
	} {
		r := newGPT(t, steps(1, ""), model.ProviderSettings{})
		if c.without {
			ps := r.e.h.ProviderSettings["gpt"]
			ps.ThinksFreely = false
			r.e.h.ProviderSettings["gpt"] = ps
		}
		m := r.run(t, c.d, user("please sum"), nil)
		mustComplete(t, m)
		got := customEvents(m, agui.CustomReasoningToolsWithheld)
		if c.withheld == "" && (len(got) != 0 || len(gptBodies(t, r.srv)[0].Tools) == 0) {
			t.Errorf("%s: %v", c.name, got)
		}
		if c.withheld != "" && (len(got) != 1 || got[0]["candidate"] != c.withheld || len(gptBodies(t, r.srv)[0].Tools) != 0) {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// D333 at run time, the second place of D188: a structured answer keeps the effort the release says, and says none where the release does not.
func TestAStructuredRunOnAResponsesProviderKeepsItsEffort(t *testing.T) {
	for effort, want := range map[string]string{"": "", model.EffortHigh: "high", model.EffortOff: "none"} {
		r := newGPT(t, func([]fakemodel.Message, []string) fakemodel.Turn { return fakemodel.Turn{Text: soGoodPlan} }, model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONObject}})
		d := structuredDef(agent.DeliverMessage)
		d.Model = agent.ModelProfile{Provider: "gpt", Model: "gpt-5.5", Effort: effort}
		m := r.run(t, d, user("plan"), nil)
		mustComplete(t, m)
		if b := gptBodies(t, r.srv)[0]; b.effort() != want || b.Text["format"] == nil {
			t.Errorf("effort %q: the request says %q, %v", effort, b.effort(), b.Text)
		}
	}
}

// D332: the items belong to the claim. A worker that takes the run again has none, and its requests are valid all the same.
func TestAfterAResumeThereAreNoItemsAndTheRunGoesOn(t *testing.T) {
	r := newGPT(t, nil, model.ProviderSettings{})
	stopper := make(chan func(), 1)
	script := steps(3, "")
	var asked atomic.Int32
	r.srv.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if asked.Add(1) == 2 {
			(<-stopper)()
		}
		return script(msgs, tools)
	}
	m := newMem(gptDef(model.EffortHigh), user("please sum"), run.Input{})
	r.e.h.Store = m
	stop, cancel, done := runStoppable(r.e.h)
	stopper <- stop
	defer cancel()
	within(t, 5*time.Second, done, "the first worker")
	first := len(gptBodies(t, r.srv))
	secondWorker(t, r.e, m)
	mustComplete(t, m)
	bs := gptBodies(t, r.srv)
	if first != 2 || len(bs) != 4 || r.srv.Strict400s() != 0 {
		t.Fatalf("%d requests of the first worker, %d in all, %d refused", first, len(bs), r.srv.Strict400s())
	}
	for i, want := range []int{0, 1, 0, 1} { // the second worker's first request has none, its second the one of its own first
		if got := bs[i].items(t); len(got) != want {
			t.Errorf("request %d gives back %d items, want %d", i+1, len(got), want)
		}
		if bs[i].effort() != "high" {
			t.Errorf("request %d: effort %q", i+1, bs[i].effort())
		}
	}
	r.noTrace(t, m)
}

// D332: only the provider and the model that made an item get it. A candidate that takes a step over is sent none, and the first one, when it is asked again,
// is sent its own; the steps between are gaps, which nothing refuses.
func TestAnItemGoesOnlyToTheProviderAndTheModelThatMadeIt(t *testing.T) {
	for name, fallback := range map[string]agent.ModelRef{"another provider": {Provider: "gpt2", Model: "gpt-5.5"}, "another model of the same provider": {Provider: "gpt", Model: "gpt-6.1"}} {
		t.Run(name, func(t *testing.T) {
			r := newGPT(t, steps(3, ""), model.ProviderSettings{})
			other := r.add(t, "gpt2", steps(3, ""), model.ProviderSettings{})
			r.srv.StatusFor = func(mdl string, _ bool, n int) int {
				if n == 2 && mdl == "gpt-5.5" {
					return 401 // the second step: the next candidate answers it
				}
				return 0
			}
			m := r.run(t, gptDef(model.EffortHigh, fallback), user("please sum"), nil)
			mustComplete(t, m)
			taken := gptBodies(t, other)
			mine := gptBodies(t, r.srv)
			if fallback.Provider == "gpt" {
				if len(mine) != 5 {
					t.Fatalf("%d requests", len(mine))
				}
				taken, mine = mine[2:3], append(mine[:2:2], mine[3:]...)
			}
			if len(taken) != 1 || len(taken[0].items(t)) != 0 {
				t.Errorf("the candidate that took over was sent items: %d requests", len(taken))
			}
			var counts []int
			for _, b := range mine {
				counts = append(counts, len(b.items(t)))
			}
			if len(counts) != 4 || counts[0] != 0 || counts[1] != 1 || counts[2] != 1 || counts[3] != 2 {
				t.Errorf("the first candidate was given back %v items, want its own only", counts)
			}
			if r.srv.Strict400s()+other.Strict400s() != 0 {
				t.Error("a request was refused")
			}
		})
	}
}

// D332: the caps are in bytes. What is over one is dropped, whole, and the run goes on with what is there.
func TestAnItemOverACapIsDropped(t *testing.T) {
	oldM, oldC := itemsMessageCap, itemsClaimCap
	t.Cleanup(func() { itemsMessageCap, itemsClaimCap = oldM, oldC })
	size := 0
	for _, c := range []struct {
		name       string
		msg, claim func() int
		want       []int
	}{
		{"both fit", func() int { return 1 << 20 }, func() int { return 1 << 20 }, []int{0, 1, 2, 3}},
		{"one is a byte too large", func() int { return size - 1 }, func() int { return 1 << 20 }, []int{0, 0, 0, 0}},
		{"exactly as large as may be", func() int { return size }, func() int { return 1 << 20 }, []int{0, 1, 2, 3}},
		{"two fill the claim", func() int { return size }, func() int { return 2*size + 5 }, []int{0, 1, 2, 2}},
	} {
		itemsMessageCap, itemsClaimCap = c.msg(), c.claim()
		r := newGPT(t, steps(3, ""), model.ProviderSettings{})
		m := r.run(t, gptDef(model.EffortHigh), user("please sum"), nil)
		mustComplete(t, m)
		bs := gptBodies(t, r.srv)
		if len(bs) != len(c.want) {
			t.Fatalf("%s: %d requests", c.name, len(bs))
		}
		for i, b := range bs {
			if got := len(b.items(t)); got != c.want[i] {
				t.Errorf("%s: request %d gives back %d items, want %d", c.name, i+1, got, c.want[i])
			}
		}
		if size == 0 { // of one item as the HOST holds it
			size = len(`{"encrypted_content":"","summary":[],"type":"reasoning"}`) + len(r.srv.EncryptedItems()[0])
		}
		if r.srv.Strict400s() != 0 {
			t.Errorf("%s: refused", c.name)
		}
	}
}

// D332 (R3, V4): a request with items that is answered 400 is made once more without them, at the same effort, and the claim sends that candidate no more. The
// status and the shape of the request decide, not the provider's words; a request without items has no such second chance.
func TestARequestRefusedWithItemsIsMadeOnceMoreWithoutThem(t *testing.T) {
	r := newGPT(t, steps(3, ""), model.ProviderSettings{})
	r.srv.RefuseItems = true
	m := r.run(t, gptDef(model.EffortHigh), user("please sum"), nil)
	mustComplete(t, m)
	bs := gptBodies(t, r.srv)
	want := []int{0, 1, 0, 0, 0} // step 1; step 2 refused, and again without; steps 3 and 4
	if len(bs) != len(want) {
		t.Fatalf("%d requests, want %d", len(bs), len(want))
	}
	for i, b := range bs {
		if len(b.items(t)) != want[i] || b.effort() != "high" || len(b.Tools) == 0 {
			t.Errorf("request %d: %d items, effort %q, %d tools", i+1, len(b.items(t)), b.effort(), len(b.Tools))
		}
	}
	got := customEvents(m, agui.CustomModelError)
	if len(got) != 1 || got[0]["outcome"] != "retry_reasoning_items_off" || got[0]["code"] != "status_400" || got[0]["step"] != 2 {
		t.Errorf("%v", got)
	}
	if len(customEvents(m, agui.CustomReasoningRejected)) != 0 {
		t.Error("the thinking was turned off, or the event says so")
	}
	r.noTrace(t, m)

	// any other 400 of a request with items is treated the same, once; when the items were not the cause the run ends as it would have
	r = newGPT(t, steps(3, ""), model.ProviderSettings{})
	r.srv.StatusFor = func(_ string, _ bool, n int) int {
		if n > 1 {
			return 400
		}
		return 0
	}
	m = r.run(t, gptDef(model.EffortHigh), user("please sum"), nil)
	if bs := gptBodies(t, r.srv); m.status != run.StatusFailed || len(bs) != 3 || len(bs[1].items(t)) != 1 || len(bs[2].items(t)) != 0 {
		t.Errorf("%s after %d requests", m.status, len(bs))
	}
	r = newGPT(t, steps(3, ""), model.ProviderSettings{})
	r.srv.StatusFor = func(string, bool, int) int { return 400 }
	m = r.run(t, gptDef(model.EffortHigh), user("please sum"), nil)
	if n := len(r.srv.Bodies()); m.status != run.StatusFailed || n != 1 {
		t.Errorf("a first request, which has no items: %s after %d requests", m.status, n)
	}
}

// D332: the tenant's switch that turns the replay of reasoning off is honoured here too: nothing is held and nothing goes back. Thinking stays on, so there is
// nothing to say of it.
func TestTheReplaySwitchOfTheTenantHoldsForItems(t *testing.T) {
	r := newGPT(t, steps(2, ""), model.ProviderSettings{})
	m := r.run(t, gptDef(model.EffortHigh), user("please sum"), func(m *memStore) { m.rc.ReasoningReplayOff = true })
	mustComplete(t, m)
	for i, b := range gptBodies(t, r.srv) {
		if len(b.items(t)) != 0 || b.effort() != "high" {
			t.Errorf("request %d: %d items, effort %q", i+1, len(b.items(t)), b.effort())
		}
	}
	if got := customEvents(m, agui.CustomReasoningUnavailable); len(got) != 0 {
		t.Errorf("%v", got)
	}
}

// D332 (V16): an item counts in the window as the tokens the provider said the think took, and is left out where the request would not fit with it.
func TestTheItemsCountInTheWindow(t *testing.T) {
	gpt := agent.ModelRef{Provider: "gpt", Model: "gpt-5.5"}
	item := json.RawMessage(`{"type":"reasoning","summary":[],"encrypted_content":"` + strings.Repeat("A", 2000) + `"}`)
	answer := func(id string, reasoned int) *model.Response {
		return &model.Response{Message: agui.Message{ID: id}, ReasoningItems: []json.RawMessage{item}, Usage: model.Usage{ReasoningTokens: reasoned}}
	}
	tr := &turn{h: &Harness{}, rc: &run.Context{}}
	tr.keepItems(gpt, answer("a1", 49))
	tr.keepItems(gpt, answer("a2", 1000))
	items, tokens := tr.itemsFor(gpt, model.EffortHigh)
	if len(items) != 2 || tokens != 1049 {
		t.Errorf("%d items, %v tokens", len(items), tokens)
	}
	tr.keepItems(gpt, answer("a3", 0)) // the provider did not say: roughly by its length
	if _, tokens := tr.itemsFor(gpt, model.EffortHigh); tokens < 1049+50 || tokens > 1049+300 {
		t.Errorf("%v tokens with one of unknown cost", tokens)
	}
	tr.limits = ctxwin.Limits{Window: 8192}
	tr.viewRaw = 7500
	if items, tokens := tr.itemsFor(gpt, model.EffortHigh); items != nil || tokens != 0 {
		t.Errorf("a request that does not fit with them has %d items", len(items))
	}
	tr.viewRaw = 3000
	if items, _ := tr.itemsFor(gpt, model.EffortHigh); len(items) != 3 {
		t.Errorf("a request that fits has %d items", len(items))
	}
	if items, _ := tr.itemsFor(gpt, model.EffortOff); items != nil {
		t.Error("a request that does not think is given items")
	}
	if items, _ := tr.itemsFor(agent.ModelRef{Provider: "gpt", Model: "other"}, model.EffortHigh); items != nil {
		t.Error("another model is given items")
	}

	// and in a run: the output limit is what the window leaves, so the items of the earlier steps make it smaller
	r := newGPT(t, steps(2, ""), model.ProviderSettings{})
	r.e.h.ModelContext = map[string]ctxwin.Settings{"gpt/gpt-5.5": {Window: 8192}}
	off := newGPT(t, steps(2, ""), model.ProviderSettings{})
	off.e.h.ModelContext = r.e.h.ModelContext
	mustComplete(t, r.run(t, gptDef(model.EffortHigh), user("please sum"), nil))
	mustComplete(t, off.run(t, gptDef(model.EffortHigh), user("please sum"), func(m *memStore) { m.rc.ReasoningReplayOff = true }))
	if with, without := r.srv.LastMaxTokens(), off.srv.LastMaxTokens(); with >= without {
		t.Errorf("the limit of the last request is %d with two items and %d without", with, without)
	}
}

// D335, D60: the retry of a runaway thinks no more, so it can take the temperature; its event claims what is sent and nothing else, and it carries no items.
func TestTheRetryOfARunawaySaysOnlyWhatItSends(t *testing.T) {
	runaway := func(after int) fakemodel.Script {
		var n atomic.Int32
		script := steps(1, "")
		return func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			if int(n.Add(1)) == after+1 {
				return fakemodel.Turn{CutOff: true, Completion: 32768, ToolCalls: []fakemodel.Call{{Name: "sum", Args: `{"a":1,"b":`}}}
			}
			return script(msgs, tools)
		}
	}
	offThinks := model.ProviderSettings{Models: []model.ModelSettings{{Match: "*", Effort: map[string]map[string]any{"off": {"reasoning": map[string]any{"effort": "low"}}}}}}
	for _, c := range []struct {
		name, effort string
		ps           model.ProviderSettings
		sends        string
		temperature  bool
	}{
		{"high", model.EffortHigh, model.ProviderSettings{}, "none", true},
		{"no effort: the default thinks", "", model.ProviderSettings{}, "none", true},
		{"off is sent as low", model.EffortHigh, offThinks, "low", false},
	} {
		r := newGPT(t, runaway(1), c.ps) // in the second step, whose request has an item
		r.e.h.ModelContext = map[string]ctxwin.Settings{"gpt/gpt-5.5": {Window: 1 << 20}}
		m := r.run(t, gptDef(c.effort), user("please sum"), nil)
		mustComplete(t, m)
		bs := gptBodies(t, r.srv)
		evs := customEvents(m, agui.CustomModelRetry)
		if len(bs) != 3 || len(evs) != 1 || len(bs[1].items(t)) != 1 {
			t.Fatalf("%s: %d requests, %v", c.name, len(bs), evs)
		}
		retry := bs[2]
		_, saysT := evs[0]["temperature"]
		_, saysP := evs[0]["presencePenalty"]
		if retry.effort() != c.sends || (retry.Temperature != nil) != c.temperature || saysT != c.temperature || saysP || retry.Presence != nil || len(retry.items(t)) != 0 || evs[0]["effort"] != "off" {
			t.Errorf("%s: the retry says effort %q, temperature %v, %d items; the event says %v", c.name, retry.effort(), retry.Temperature, len(retry.items(t)), evs[0])
		}
		if r.srv.Strict400s() != 0 {
			t.Errorf("%s: refused", c.name)
		}
	}
	// a provider of the other kind is said to send both, as before
	e := setup(t)
	e.model.Script = runaway(0)
	e.h.ModelContext = map[string]ctxwin.Settings{"fake/fake-1": {Window: 1 << 20}}
	m := newMem(def(), user("hello"), run.Input{})
	e.h.Store = m
	if err := e.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if evs := customEvents(m, agui.CustomModelRetry); len(evs) != 1 || evs[0]["temperature"] == nil || evs[0]["presencePenalty"] == nil {
		t.Errorf("%v", evs)
	}
}

// D336: a stream that breaks before the answer is over is a transport error and is tried again; a refusal ends the run and is not offered to the next candidate.
func TestABrokenStreamIsTriedAgainAndARefusalIsNot(t *testing.T) {
	var n atomic.Int32
	r := newGPT(t, func([]fakemodel.Message, []string) fakemodel.Turn {
		if n.Add(1) == 1 {
			return fakemodel.Turn{Broken: true}
		}
		return fakemodel.Turn{Text: "whole"}
	}, model.ProviderSettings{})
	m := r.run(t, gptDef(model.EffortHigh), user("hello"), nil)
	mustComplete(t, m)
	if m.last().Content != "whole" || n.Load() != 2 {
		t.Errorf("%q after %d requests", m.last().Content, n.Load())
	}
	r = newGPT(t, func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{Refusal: "I cannot help with that"}
	}, model.ProviderSettings{})
	other := r.add(t, "gpt2", steps(0, ""), model.ProviderSettings{})
	m = r.run(t, gptDef(model.EffortHigh, agent.ModelRef{Provider: "gpt2", Model: "gpt-5.5"}), user("hello"), nil)
	if m.status != run.StatusFailed || m.failCode != run.FailModel || r.srv.Calls() != 1 || other.Calls() != 0 {
		t.Errorf("%s %s, %d and %d requests", m.status, m.failCode, r.srv.Calls(), other.Calls())
	}
}

// Nothing of this kind reaches a provider of kind openai: its requests are what they were.
func TestAChatCandidateIsSentNoItems(t *testing.T) {
	r := newGPT(t, steps(2, ""), model.ProviderSettings{})
	r.srv.StatusFor = func(_ string, _ bool, n int) int { return map[bool]int{true: 401}[n == 2] }
	chat := fakemodel.New()
	chat.Script, chat.CallIDPrefix = steps(2, ""), "chat"
	hs := httptest.NewServer(chat.Handler())
	t.Cleanup(hs.Close)
	hc, _ := model.NewHTTPClient(5*time.Second, "")
	p, _ := openai.New(openai.Config{Name: "chat", BaseURL: hs.URL + "/v1", HTTP: hc, UsageInStream: true})
	r.e.h.Providers = withProvider(t, r.e.h.Providers, p)
	m := r.run(t, gptDef("", agent.ModelRef{Provider: "chat", Model: "fake-1"}), user("please sum"), nil)
	mustComplete(t, m)
	if len(chat.Bodies()) != 1 || strings.Contains(chat.Bodies()[0], "gAAAA") || strings.Contains(chat.Bodies()[0], "encrypted") {
		t.Errorf("%v", chat.Bodies())
	}
}

// D66 on this kind: the rewrite's temperature and small limit are ones the API takes, because the rewrite asks for no thinking.
func TestTheQuestionRewriteOnAResponsesProvider(t *testing.T) {
	r := newGPT(t, nil, model.ProviderSettings{})
	d := gptDef(model.EffortHigh)
	out := r.e.h.RewriteQuestion(context.Background(), d, followUp())
	if v := eventValue(out.Event); v["outcome"] != "rewritten" || r.srv.Strict400s() != 0 {
		t.Fatalf("%v", v)
	}
	if b := gptBodies(t, r.srv)[0]; b.effort() != "none" || b.Temperature == nil || *b.Temperature != 0 || len(b.items(t)) != 0 {
		t.Errorf("effort %q, temperature %v", b.effort(), b.Temperature)
	}
}

// D55, V21: a call that the output limit cut is not run, whether or not its arguments parse; the run says which tool was being called.
func TestACutCallOnAResponsesProviderIsNotRun(t *testing.T) {
	for _, args := range []string{`{"a":1,"b`, `{"a":1,"b":2}`} {
		r := newGPT(t, func([]fakemodel.Message, []string) fakemodel.Turn {
			return fakemodel.Turn{CutOff: true, ToolCalls: []fakemodel.Call{{Name: "sum", Args: args}}}
		}, model.ProviderSettings{})
		m := r.run(t, gptDef(model.EffortHigh), user("please sum"), nil)
		got := customEvents(m, agui.CustomModelCutOff)
		if m.status != run.StatusFailed || len(r.e.mcp.Calls()) != 0 || len(m.calls) != 0 || len(got) != 1 || fmt.Sprint(got[0]["tools"]) != "[sum]" {
			t.Errorf("%s: %s, %d calls at the gateway, %d recorded, %v", args, m.status, len(r.e.mcp.Calls()), len(m.calls), got)
		}
	}
}

// V20: the item of the longest think that was measured (20,718 tokens, 249,124 characters) is held, and so is one of 400 KB; the claim holds several.
func TestTheItemOfALongThinkIsWithinTheCaps(t *testing.T) {
	gpt := agent.ModelRef{Provider: "gpt", Model: "gpt-5.5"}
	tr := &turn{h: &Harness{}, rc: &run.Context{}}
	for i, size := range []int{249_124, 400 << 10, 400 << 10, 400 << 10} {
		item := json.RawMessage(`{"type":"reasoning","summary":[],"encrypted_content":"` + strings.Repeat("A", size) + `"}`)
		tr.keepItems(gpt, &model.Response{Message: agui.Message{ID: fmt.Sprint(i)}, ReasoningItems: []json.RawMessage{item}, Usage: model.Usage{ReasoningTokens: 20_718}})
	}
	if items, tokens := tr.itemsFor(gpt, model.EffortHigh); len(items) != 4 || tokens != 4*20_718 {
		t.Errorf("%d items, %v tokens", len(items), tokens)
	}
}
