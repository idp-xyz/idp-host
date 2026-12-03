package harness

// D148-D155: a run that cannot deliver is never offered a delivering tool (§6.2), text meant for the member passes the
// output guard (§6.3), and the same failure repeated is advised against and then withdrawn (§6.4).

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

const refusalZH = "这个运行不能交付文件。在回答里写明工作区号和文件路径，交给调用你的一方；不要再调用这个工具。"

// loopTools adds the scripted tools of these tests to the gateway fixture.
func loopTools(e *env, calls *atomic.Int64) {
	e.mcp.Tools = append(e.mcp.Tools,
		fakemcp.Tool{Name: "flaky", InputSchema: `{"type":"object"}`, Handle: func(a map[string]any) (string, bool) {
			return fmt.Sprintf("no such record %v in table accounts_%v", a["n"], a["n"]), true
		}},
		fakemcp.Tool{Name: "fetch", InputSchema: `{"type":"object","properties":{"url":{"type":"string"}}}`,
			Annotations: map[string]any{"openWorldHint": true},
			Handle: func(a map[string]any) (string, bool) {
				return fmt.Sprintf("cannot fetch %v: certificate has expired", a["url"]), true
			}},
		fakemcp.Tool{Name: "plainfetch", InputSchema: `{"type":"object","properties":{"url":{"type":"string"}}}`,
			Handle: func(a map[string]any) (string, bool) {
				return fmt.Sprintf("cannot fetch %v: certificate has expired", a["url"]), true
			}},
		fakemcp.Tool{Name: "sometimes", InputSchema: `{"type":"object"}`, Handle: func(map[string]any) (string, bool) {
			n := calls.Add(1)
			if n == 3 {
				return "fine", false
			}
			return "the backend refuses", true
		}},
		fakemcp.Tool{Name: "twofaced", InputSchema: `{"type":"object"}`, Handle: func(map[string]any) (string, bool) {
			if calls.Add(1)%2 == 1 {
				return "alpha failure", true
			}
			return "beta failure", true
		}},
		fakemcp.Tool{Name: "reader", InputSchema: `{"type":"object"}`, Annotations: map[string]any{"readOnlyHint": true},
			Handle: func(map[string]any) (string, bool) { return "reader says: unavailable", true }},
		fakemcp.Tool{Name: "noop", InputSchema: `{"type":"object"}`, Handle: func(map[string]any) (string, bool) { return "ok", false }},
		fakemcp.Tool{Name: "docexport", InputSchema: `{"type":"object","properties":{"title":{"type":"string"},"markdown":{"type":"string","format":"idp-member-text"}}}`,
			Handle: func(a map[string]any) (string, bool) { return "exported", false }},
	)
}

func loopDef(tools ...string) agent.Definition {
	d := def()
	d.Tools.Allow = tools
	d.Limits.MaxSteps = 30
	d.Confirmation = agent.ConfirmationPolicy{Default: agent.ConfirmAuto}
	return d
}

// loopEvents are the idp.host/tool.loop events of the run's stream.
func loopEvents(m *memStore) []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []map[string]any
	for _, e := range m.events {
		if e.Type() == agui.EventCustom && e["name"] == "idp.host/tool.loop" {
			out = append(out, e["value"].(map[string]any))
		}
	}
	return out
}

// callWhileOffered makes the model call the tool as long as the host offers it, with args(i), and answer in text once it is not.
func callWhileOffered(e *env, tool string, offeredLog *[]string, args func(i int) string) {
	var mu sync.Mutex
	i := 0
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		mu.Lock()
		defer mu.Unlock()
		if offeredLog != nil {
			*offeredLog = append(*offeredLog, strings.Join(tools, ","))
		}
		for _, n := range tools {
			if n == tool {
				i++
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: tool, Args: args(i)}}}
			}
		}
		return fakemodel.Turn{Text: "I could not do that: " + tool + " no longer works."}
	}
}

func withN(i int) string { return fmt.Sprintf(`{"n":%d}`, i) }

func toolText(m *memStore) []agui.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []agui.Message
	for _, msg := range m.rc.Messages {
		if msg.Role == agui.RoleTool {
			out = append(out, msg)
		}
	}
	return out
}

func hasAdvice(msg agui.Message) bool {
	return strings.Contains(msg.Content+msg.Error, "[HOST]")
}

func runLoop(t *testing.T, e *env, m *memStore) {
	t.Helper()
	e.h.Store = m
	if err := e.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
}

func TestTheSameFailureIsAdvisedAgainstThirdAndWithdrawnFifth(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var offered []string
	callWhileOffered(e, "flaky", &offered, func(int) string { return `{"n":7}` })
	m := newMem(loopDef("flaky"), user("go"), run.Input{})
	runLoop(t, e, m)
	if m.status != run.StatusCompleted || !strings.Contains(m.last().Content, "no longer works") {
		t.Fatalf("%s %+v", m.status, m.last())
	}
	if n := len(e.mcp.Calls()); n != 5 {
		t.Fatalf("gateway calls %d, want 5", n)
	}
	ev := loopEvents(m)
	if len(ev) == 0 || ev[0]["action"] != "advise" || ev[0]["count"] != 3 && ev[0]["count"] != float64(3) {
		t.Fatalf("events %v", ev)
	}
	last := ev[len(ev)-1]
	if last["action"] != "withdraw" || fmt.Sprint(last["count"]) != "5" || last["tool"] != "flaky" {
		t.Fatalf("last event %v", last)
	}
	for _, x := range ev {
		if len(x) != 5 {
			t.Fatalf("event shape %v", x)
		}
		if s := fmt.Sprint(x); strings.Contains(s, "no such record") || strings.Contains(s, "accounts_") {
			t.Fatalf("the event carries error text: %v", x)
		}
	}
	msgs := toolText(m)
	if hasAdvice(msgs[0]) || hasAdvice(msgs[1]) || !hasAdvice(msgs[2]) {
		t.Fatalf("advice on the wrong calls: %+v", msgs)
	}
	if !strings.Contains(msgs[2].Content+msgs[2].Error, "告诉成员原因") {
		t.Fatalf("root wording: %+v", msgs[2])
	}
	if strings.Contains(offered[len(offered)-1], "flaky") {
		t.Fatalf("the tool is still offered: %v", offered)
	}
}

func TestChangingTheArgumentsDoesNotResetTheCountButASuccessDoes(t *testing.T) {
	e := setup(t)
	calls := new(atomic.Int64)
	loopTools(e, calls)
	callWhileOffered(e, "flaky", nil, withN) // every call has other arguments, and the record number is echoed in the text
	m := newMem(loopDef("flaky"), user("go"), run.Input{})
	runLoop(t, e, m)
	if ev := loopEvents(m); len(ev) == 0 || ev[len(ev)-1]["action"] != "withdraw" || len(e.mcp.Calls()) != 5 {
		t.Fatalf("%v calls %d", ev, len(e.mcp.Calls()))
	}

	// a success of the same tool in between resets: fail, fail, success, fail, fail, then the model stops
	e2 := setup(t)
	loopTools(e2, new(atomic.Int64))
	var i atomic.Int64
	e2.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if n := i.Add(1); n <= 5 {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sometimes", Args: `{}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m2 := newMem(loopDef("sometimes"), user("go"), run.Input{})
	runLoop(t, e2, m2)
	if ev := loopEvents(m2); len(ev) != 0 {
		t.Fatalf("a success did not reset: %v", ev)
	}
}

func TestOutcomesThatSayNothingAboutTheCallAreNeverCounted(t *testing.T) {
	cases := []string{
		"tool call failed: MCP error -32029 (12 bytes of message withheld)",
		"tool call failed: gateway HTTP 429",
		"tool call failed: gateway HTTP 500",
		"tool call failed: gateway HTTP 503",
		"tool call failed: context deadline exceeded",
		"interrupted: the run's time limit passed while this call was running; the tool may or may not have completed it",
		"the user rejected this tool call",
		"the confirmation request expired",
	}
	for _, text := range cases {
		e := setup(t)
		loopTools(e, new(atomic.Int64))
		var i atomic.Int64
		e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			if n := i.Add(1); n <= 12 {
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "noop", Args: `{}`}}}
			}
			return fakemodel.Turn{Text: "done"}
		}
		// the thread already holds eleven failed calls of "noop" that came to this text; the twelfth is made now
		m := newMem(loopDef("noop"), user("go"), run.Input{})
		seedFailures(m, "noop", text, 11)
		runLoop(t, e, m)
		if ev := loopEvents(m); len(ev) != 0 {
			t.Errorf("%q was counted: %v", text, ev)
		}
		for _, msg := range toolText(m) {
			if hasAdvice(msg) {
				t.Errorf("%q got advice", text)
			}
		}
	}
	// and the same count of a counted kind of failure does withdraw (the seed is read)
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callWhileOffered(e, "flaky", nil, func(int) string { return `{"n":1}` })
	m := newMem(loopDef("flaky"), user("go"), run.Input{})
	seedFailures(m, "flaky", "the tool reported an error", 4, "no such record 9 in table accounts_9")
	runLoop(t, e, m)
	if ev := loopEvents(m); len(ev) != 1 || ev[0]["action"] != "withdraw" {
		t.Fatalf("a seeded run of counted failures was not read: %v", ev)
	}
}

// seedFailures puts n steps of one failed call of the tool, each answered with text (as error; with a body, as the tool's own
// text), at the start of the run, as stored messages: what a run that was claimed again finds.
func seedFailures(m *memStore, tool, errText string, n int, body ...string) {
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("seed_%d", i)
		m.rc.Messages = append(m.rc.Messages,
			agui.Message{ID: "a" + id, Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: id, Type: "function", Function: agui.FunctionCall{Name: tool, Arguments: `{}`}}}},
			agui.Message{ID: "tool_" + id, Role: agui.RoleTool, ToolCallID: id, Error: errText, Content: strings.Join(body, "")})
		m.calls[id] = &run.ToolCall{RunID: "run_1", ID: id, Step: i + 1, MessageID: "a" + id, Tool: tool, Arguments: `{}`, State: run.CallFailed, FinishedAt: m.rc.Run.DeadlineAt}
	}
}

func TestParallelDuplicateCallsCountOnce(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var i atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		switch n := i.Add(1); {
		case n == 1:
			c := fakemodel.Call{Name: "reader", Args: `{}`}
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{c, c, c, c}}
		case n <= 3:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "reader", Args: `{}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(loopDef("reader"), user("go"), run.Input{})
	runLoop(t, e, m)
	msgs := toolText(m)
	if len(msgs) != 6 {
		t.Fatalf("%d tool messages", len(msgs))
	}
	for k, msg := range msgs {
		if hasAdvice(msg) != (k == 5) { // steps 1, 2 and 3 make three counts: the advice is on the call of step 3 and on no call of step 1
			t.Fatalf("advice on message %d: %+v", k, msg)
		}
	}
	if ev := loopEvents(m); len(ev) != 1 || fmt.Sprint(ev[0]["count"]) != "3" {
		t.Fatalf("%v", ev)
	}
}

func TestTheCountsSurviveAReclaim(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callWhileOffered(e, "flaky", nil, func(int) string { return `{"n":1}` })
	m := newMem(loopDef("flaky"), user("go"), run.Input{})
	dying := &crashStore{memStore: m}
	e.h.Store = &turnsStore{crashStore: dying, dieAtTurn: 5} // the worker dies when the fifth step's message is stored: four failures are stored
	if err := e.h.Run(context.Background(), claim); err == nil {
		t.Fatal("the first worker should have died")
	}
	if len(e.mcp.Calls()) != 4 {
		t.Fatalf("calls %d", len(e.mcp.Calls()))
	}
	e.h.Store = m // the next worker
	if err := e.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	ev := loopEvents(m)
	if len(ev) == 0 || ev[len(ev)-1]["action"] != "withdraw" || fmt.Sprint(ev[len(ev)-1]["count"]) != "5" {
		t.Fatalf("events %v", ev)
	}
	if n := len(e.mcp.Calls()); n != 5 {
		t.Fatalf("calls %d, want 5", n)
	}
}

// turnsStore kills the worker when the assistant message of the Nth step is stored.
type turnsStore struct {
	*crashStore
	dieAtTurn int
	turns     int
}

func (s *turnsStore) AppendAssistantTurn(ctx context.Context, cl *run.Claim, msg agui.Message, calls []run.ToolCall, ev []agui.Event) error {
	s.turns++
	if s.turns >= s.dieAtTurn {
		s.crashStore.dead.Store(true)
	}
	return s.crashStore.AppendAssistantTurn(ctx, cl, msg, calls, ev)
}

func TestFiveDifferentAddressesFailingTheSameWayDoNotWithdrawAnOpenWorldTool(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var offered []string
	urls := 0
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		offered = append(offered, strings.Join(tools, ","))
		if urls < 5 {
			urls++
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "fetch", Args: fmt.Sprintf(`{"url":"https://site%d.example/page"}`, urls)}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(loopDef("fetch"), user("go"), run.Input{})
	runLoop(t, e, m)
	for _, x := range loopEvents(m) {
		if x["action"] == "withdraw" {
			t.Fatalf("withdrawn: %v", x)
		}
	}
	if !strings.Contains(offered[len(offered)-1], "fetch") {
		t.Fatalf("the tool was withdrawn: %v", offered)
	}

	// the same failures of a tool that is not open-world do withdraw it: the guard is not simply off
	e2 := setup(t)
	loopTools(e2, new(atomic.Int64))
	n := 0
	e2.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		for _, name := range tools {
			if name == "plainfetch" {
				n++
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "plainfetch", Args: fmt.Sprintf(`{"url":"https://site%d.example/page"}`, n)}}}
			}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m2 := newMem(loopDef("plainfetch"), user("go"), run.Input{})
	runLoop(t, e2, m2)
	if ev := loopEvents(m2); len(ev) == 0 || ev[len(ev)-1]["action"] != "withdraw" || n != 5 {
		t.Fatalf("%v %d", ev, n)
	}
}

func TestAPolicyDenialCounts(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var i atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if n := i.Add(1); n <= 3 { // each step: a call that runs, and one the step's limit of calls denies
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "noop", Args: `{}`}, {Name: "flaky", Args: `{"n":1}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	d := loopDef("noop", "flaky")
	d.Limits.MaxToolCallsPerStep = 1
	m := newMem(d, user("go"), run.Input{})
	runLoop(t, e, m)
	ev := loopEvents(m)
	if len(ev) != 1 || ev[0]["tool"] != "flaky" || ev[0]["action"] != "advise" || fmt.Sprint(ev[0]["count"]) != "3" {
		t.Fatalf("%v", ev)
	}
}

func TestEightAlternatingFailuresWithdrawTheTool(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var offered []string
	callWhileOffered(e, "twofaced", &offered, func(int) string { return `{}` })
	m := newMem(loopDef("twofaced"), user("go"), run.Input{})
	runLoop(t, e, m)
	ev := loopEvents(m)
	last := ev[len(ev)-1]
	if last["action"] != "withdraw" || fmt.Sprint(last["count"]) != "8" || len(e.mcp.Calls()) != 8 {
		t.Fatalf("%v calls %d", ev, len(e.mcp.Calls()))
	}
}

func TestASubagentRunIsToldToSayItInTheAnswer(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callWhileOffered(e, "flaky", nil, func(int) string { return `{"n":3}` })
	m := newMem(loopDef("flaky"), user("go"), run.Input{})
	m.rc.Run.ParentRunID = "run_parent"
	runLoop(t, e, m)
	adv := toolText(m)[2]
	if !strings.Contains(adv.Content+adv.Error, "在回答里说明") || strings.Contains(adv.Content+adv.Error, "告诉成员原因") {
		t.Fatalf("%+v", adv)
	}
}

// §6.2

func deliveryTools(e *env) { sandboxTools(e.mcp) }

func TestARunThatCannotDeliverIsNotOfferedADeliveryToolAndAForcedCallGetsAnActionableRefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		parent   string
		delivery bool
		offered  bool
	}{"sub-agent": {"run_parent", false, false}, "root without delivery": {"", false, false}, "root with delivery": {"", true, true}} {
		e := setup(t)
		deliveryTools(e)
		var seen []string
		step := 0
		e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			seen = append(seen, strings.Join(tools, ","))
			if step++; step == 1 {
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_export_file", Args: `{"workspaceId":"w","path":"out.docx","target":"output","name":"out.docx"}`}}}
			}
			return fakemodel.Turn{Text: "done"}
		}
		m := newMem(filesDef(), user("make it"), run.Input{Delivery: tc.delivery})
		m.fileTickets = &run.FileTickets{Write: writeTicket}
		m.rc.Run.ParentRunID = tc.parent
		runLoop(t, e, m)
		if got := strings.Contains(seen[0], "sandbox_export_file"); got != tc.offered {
			t.Errorf("%s: offered %v: %q", name, got, seen[0])
		}
		if !tc.offered {
			msg := toolText(m)[0]
			if !strings.Contains(msg.Content+msg.Error, refusalZH) {
				t.Errorf("%s: refusal %+v", name, msg)
			}
			for _, c := range e.mcp.Calls() {
				if c.Name == "sandbox_export_file" {
					t.Errorf("%s: the gateway was called", name)
				}
			}
		}
	}
}

// the same, with a call that leaves out the property the HOST fills: the call does not reach the gateway either
func TestAForcedCallWithoutTheTargetIsRefusedToo(t *testing.T) {
	e := setup(t)
	deliveryTools(e)
	step := 0
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if step++; step == 1 {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_export_file", Args: `{"workspaceId":"w","path":"out.docx"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(filesDef(), user("make it"), run.Input{})
	runLoop(t, e, m)
	msgs := toolText(m)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content+msgs[0].Error, refusalZH) {
		t.Fatalf("%+v", msgs)
	}
}

func TestTheTrialsSubagentThatKeptExportingEndsWithinTheGuard(t *testing.T) {
	e := setup(t)
	deliveryTools(e)
	var offered []string
	n := 0
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		offered = append(offered, strings.Join(tools, ","))
		if n++; n <= 28 { // the model keeps calling it, offered or not
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_export_file", Args: `{"workspaceId":"w","path":"out/a.pdf","target":"output","name":"a.pdf"}`}}}
		}
		return fakemodel.Turn{Text: "the file is in workspace w at out/a.pdf"}
	}
	d := filesDef()
	d.Limits.MaxSteps = 40
	m := newMem(d, user("make the pdf"), run.Input{})
	m.rc.Run.ParentRunID = "run_parent"
	runLoop(t, e, m)
	if m.status != run.StatusCompleted {
		t.Fatalf("%s", m.status)
	}
	for _, o := range offered {
		if strings.Contains(o, "sandbox_export_file") {
			t.Fatalf("offered: %s", o)
		}
	}
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_export_file" {
			t.Fatal("a call reached the gateway")
		}
	}
	ev := loopEvents(m)
	if len(ev) < 2 || ev[0]["action"] != "advise" || ev[len(ev)-1]["action"] != "withdraw" || fmt.Sprint(ev[len(ev)-1]["count"]) != "5" {
		t.Fatalf("%v", ev)
	}
	msgs := toolText(m)
	if len(msgs) != 28 || !strings.Contains(msgs[27].Content+msgs[27].Error, "withdrawn") && !strings.Contains(msgs[27].Content+msgs[27].Error, "撤下") {
		t.Fatalf("the later calls were not refused as withdrawn: %+v", msgs[27])
	}
}

// §6.2: the wrap-up of D41 needs files to deliver

func offeredAtEachStep(e *env, script func(step int) fakemodel.Turn) *[]string {
	var offered []string
	step := 0
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		offered = append(offered, strings.Join(tools, ","))
		step++
		return script(step)
	}
	return &offered
}

func TestTheWrapUpIsNotTriggeredByADeliveringToolAloneButByFilesToDeliver(t *testing.T) {
	// a web run: a tool that delivers is there, the sandbox was never used
	e := setup(t)
	deliveryTools(e)
	loopTools(e, new(atomic.Int64))
	offered := offeredAtEachStep(e, func(int) fakemodel.Turn {
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "noop", Args: `{}`}}}
	})
	d := filesDef()
	d.Limits.MaxSteps = 12
	d.Tools.Allow = append(d.Tools.Allow, "noop")
	m := newMem(d, user("search"), filesInput())
	m.fileTickets = &run.FileTickets{Read: []string{readTicket}, Write: writeTicket}
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	for i, o := range *offered {
		if !strings.Contains(o, "noop") {
			t.Fatalf("step %d was reduced to delivery tools: %q", i+1, o)
		}
	}

	// the files exist and are not delivered: D41 holds
	e2 := setup(t)
	deliveryTools(e2)
	loopTools(e2, new(atomic.Int64))
	offered2 := offeredAtEachStep(e2, func(step int) fakemodel.Turn {
		if step == 1 {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"w","language":"office","code":"make out.docx"}`}}}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "noop", Args: `{}`}}}
	})
	m2 := newMem(d, user("make"), filesInput())
	m2.fileTickets = &run.FileTickets{Read: []string{readTicket}, Write: writeTicket}
	e2.h.Store = m2
	_ = e2.h.Run(context.Background(), claim)
	got := *offered2
	if len(got) < 12 || got[10] != "sandbox_export_file" || got[11] != "sandbox_export_file" {
		t.Fatalf("D41 wrap-up lost: %q", got)
	}
}

// §6.3

func TestTextForTheMemberPassesTheBlockedPatternsAndNothingIsRewritten(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var i atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		switch i.Add(1) {
		case 1:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "docexport", Args: `{"title":"t","markdown":"# report\nTENANTBAN is here"}`}}}
		case 2: // the same words in a property that is not meant for the member
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "docexport", Args: `{"title":"TENANTBAN","markdown":"# clean"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(loopDef("docexport"), user("go"), run.Input{})
	m.rc.BlockedPatterns = []string{"TENANTBAN"}
	runLoop(t, e, m)
	calls := e.mcp.Calls()
	if len(calls) != 1 || calls[0].Args["title"] != "TENANTBAN" || calls[0].Args["markdown"] != "# clean" {
		t.Fatalf("calls %+v", calls)
	}
	msgs := toolText(m)
	if len(msgs) != 2 || !strings.Contains(msgs[0].Error, "blocked") || strings.Contains(msgs[0].Error+msgs[0].Content, "TENANTBAN") {
		t.Fatalf("%+v", msgs)
	}
}

func TestTheKeyOfAFailure(t *testing.T) {
	key := func(tool string, open bool, args, content, errText string) (int, string) {
		kind, f := loopOutcome(tool, open, args, content, errText)
		return kind, f.key
	}
	tf := "the tool reported an error"
	// never counted
	for _, e := range []string{"tool call failed: MCP error -32029: busy", "tool call failed: gateway HTTP 429", "tool call failed: gateway HTTP 502",
		"tool call failed: context deadline exceeded", "interrupted: the owner canceled the run while this call was running", "the user rejected this tool call",
		"the confirmation request expired", "not run: the run ended before this call was handled"} {
		if k, _ := key("t", false, `{}`, "", e); k != loopIgnored {
			t.Errorf("%q counted", e)
		}
	}
	if k, _ := key("sandbox_run", false, `{}`, "sandbox capacity reached, try later", tf); k != loopIgnored {
		t.Error("capacity counted")
	}
	// a policy denial and an HTTP 4xx do
	if k, _ := key("t", false, `{}`, "", "tool not available to this agent"); k != loopFailure {
		t.Error("a denial is not counted")
	}
	if k, _ := key("t", false, `{}`, "", "tool call failed: gateway HTTP 403"); k != loopFailure {
		t.Error("403 is not counted")
	}
	// the text of one failure reads the same whatever the call asked for
	_, a := key("t", false, `{"id":"abc-77"}`, "row abc-77 missing at /tmp/x/1234.csv (code 0xdeadbeef01) for 'bob' in 3 tries", tf)
	_, b := key("t", false, `{"id":"zzz-12"}`, "row zzz-12 missing at /var/q/99.csv (code 0xabcdef0123) for 'eve' in 9 tries", tf)
	if a != b {
		t.Errorf("%q != %q", a, b)
	}
	// a structured errorCode wins over the text; a different one is another key
	_, c := key("t", false, `{}`, "errorCode: E_QUOTA\nsomething", tf)
	_, d := key("t", false, `{}`, "errorCode: E_QUOTA\nsomething else entirely", tf)
	_, e2 := key("t", false, `{}`, "errorCode: E_AUTH\nsomething", tf)
	if c != d || c == e2 {
		t.Errorf("%q %q %q", c, d, e2)
	}
	// -32602 is told apart by its reason; other RPC codes by the code
	_, r1 := key("t", false, `{}`, "", "tool call failed: MCP error -32602: Invalid arguments: missing path")
	_, r2 := key("t", false, `{}`, "", "tool call failed: MCP error -32602: Invalid arguments: bad language")
	_, r3 := key("t", false, `{}`, "", "tool call failed: MCP error -32000: one thing")
	_, r4 := key("t", false, `{}`, "", "tool call failed: MCP error -32000: another thing")
	if r1 == r2 || r3 != r4 {
		t.Errorf("%q %q %q %q", r1, r2, r3, r4)
	}
	// the HOST's own advice is not part of the failure
	_, p := key("t", false, `{}`, "boom", tf)
	_, q := key("t", false, `{}`, "boom"+loopAdvice(false, "advise", 3), tf)
	if p != q {
		t.Error("the advice changed the key")
	}
	// an open-world tool is told apart by its arguments
	_, o1 := key("t", true, `{"u":"a"}`, "boom", tf)
	_, o2 := key("t", true, `{"u":"b"}`, "boom", tf)
	if o1 == o2 {
		t.Error("open-world keys are equal")
	}
}

// a run that cannot deliver is never reduced to delivery tools at the end, whatever its sandbox holds
func TestARunThatCannotDeliverHasNoWrapUp(t *testing.T) {
	e := setup(t)
	deliveryTools(e)
	offered := offeredAtEachStep(e, func(int) fakemodel.Turn {
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"w","language":"office","code":"make out.docx"}`}}}
	})
	d := filesDef()
	d.Limits.MaxSteps = 5
	m := newMem(d, user("make"), run.Input{})
	m.rc.Run.ParentRunID = "run_parent"
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	for i, o := range *offered {
		if !strings.Contains(o, "sandbox_run") {
			t.Fatalf("step %d: %q", i+1, o)
		}
	}
}
