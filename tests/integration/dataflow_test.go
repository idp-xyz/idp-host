package integration

// The data-flow rule (D347-D357) where it depends on stored rows: what a run starts with is written when it is created, under the thread's lock; the mark is made again from
// the rows at every claim; a child starts from its parent's. The HOST knows nothing of browsers: the tools are fakes with those names.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/api"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakecmi"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

const (
	bFollow   = "browser__browser_follow"
	bNavigate = "browser__browser_navigate"
	bLink     = "browser__browser_link"
	webSearch = "web__web_search"
	sandbox   = "sandbox__run"
)

// browsing gives an environment the tools of a browsing deployment and the lists of the rule, on the gateway "edge".
func browsing(e *env) *env {
	schema := `{"type":"object","properties":{"url":{"type":"string"}}}`
	for _, n := range []string{bFollow, bNavigate, bLink, webSearch, sandbox, "sandbox__ask"} {
		e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: n, InputSchema: schema, Handle: func(map[string]any) (string, bool) { return n + " answered", false }})
	}
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: "sandbox__fail", InputSchema: schema, Handle: func(map[string]any) (string, bool) { return "no", true }})
	gw := e.harness.Gateways["edge"]
	gw.ConfirmTools = []string{bNavigate, "sandbox__ask"}
	gw.PublicResultTools, gw.GuardedTools, gw.AfterInternalTools = []string{"web__*", "browser__*"}, []string{"browser__*"}, []string{bNavigate, bLink}
	e.host.PublicResultTools = map[string][]string{"edge": gw.PublicResultTools}
	return e
}

func browsingAgent() agent.Definition {
	d := definition("edge", []string{bFollow, bNavigate, bLink, webSearch, sandbox, "sandbox__fail", "sandbox__ask"}, nil)
	d.Limits.MaxToolCallsPerStep = 20
	return d
}

// script answers the last user message: "do: a, b {..} ; c" asks for a and b in the first step and for c in the second, then says done. Agents of a tree and runs of a
// thread each play the message that is theirs.
func script(msgs []fakemodel.Message, _ []string) fakemodel.Turn {
	last := -1
	for i, m := range msgs {
		if m.Role == "user" {
			last = i
		}
	}
	plan, ok := strings.CutPrefix(msgs[last].Content, "do: ")
	step := 0
	for _, m := range msgs[last:] {
		if m.Role == "assistant" {
			step++
		}
	}
	steps := strings.Split(plan, " ; ")
	if !ok || step >= len(steps) {
		return fakemodel.Turn{Text: "done"}
	}
	var t fakemodel.Turn
	for _, c := range strings.Split(steps[step], " + ") {
		name, args, has := strings.Cut(c, " ")
		if !has {
			args = "{}"
		}
		t.ToolCalls = append(t.ToolCalls, fakemodel.Call{Name: name, Args: args})
	}
	return t
}

func (e *env) sql(q string, args ...any) {
	e.t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), q, args...); err != nil {
		e.t.Fatal(err)
	}
}

// mark is what a run's stored input says it started with; "(none)" is a run that has no value.
func (e *env) mark(id string) string {
	e.t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var v string
	if err := conn.QueryRow(context.Background(), `SELECT coalesce(input->>'internalData', '(none)') FROM runs WHERE id = $1`, id).Scan(&v); err != nil {
		e.t.Fatalf("%s: %v", id, err)
	}
	return v
}

// start creates a run and returns its id; change edits the request.
func (e *env) start(agentName, who, thread, text string, change func(body map[string]any)) string {
	e.t.Helper()
	body := runBody(thread, text)
	body["messages"].([]map[string]any)[0]["id"] = "u-" + postgres.NewUUID()
	if change != nil {
		change(body)
	}
	return e.must(202, "POST", "/v1/agents/"+agentName+"/runs", who, body, "Idempotency-Key", postgres.NewUUID())["runId"].(string)
}

func props(kv ...any) func(map[string]any) {
	p := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		p[kv[i].(string)] = kv[i+1]
	}
	return func(b map[string]any) { b["forwardedProps"] = p }
}

func ctxEntry(entries ...string) func(map[string]any) {
	return func(b map[string]any) {
		var out []any
		for _, d := range entries {
			out = append(out, map[string]any{"description": d, "value": "v"})
		}
		b["context"] = out
	}
}

// gatewayCalls are the tools the gateway was asked for since n calls, in order.
func (e *env) gatewayCalls(n int) string {
	var out []string
	for _, c := range e.mcp.Calls()[n:] {
		out = append(out, c.Name)
	}
	return strings.Join(out, " ")
}

// wrote are the events of a name in the run's whole log: the stream a client reads ends where the run waits for its owner.
func (e *env) wrote(id, who, name string) []map[string]any {
	e.t.Helper()
	var out []map[string]any
	for after := int64(0); ; {
		page := e.must(200, "GET", fmt.Sprintf("/v1/runs/%s/events?after=%d&limit=500", id, after), who, nil)["events"].([]any)
		for _, ev := range page {
			after = int64(ev.(map[string]any)["id"].(float64))
			if p := ev.(map[string]any)["event"].(map[string]any); p["name"] == name {
				out = append(out, p["value"].(map[string]any))
			}
		}
		if len(page) < 500 {
			return out
		}
	}
}

func (e *env) refusedBy(id, who, reason string) []string {
	var out []string
	for _, v := range e.wrote(id, who, agui.CustomToolDenied) {
		if v["reason"] == reason {
			out = append(out, v["tool"].(string))
		}
	}
	return out
}

func (e *env) decideAll(id, who, decision string) {
	e.t.Helper()
	for _, c := range e.must(200, "GET", "/v1/runs/"+id+"/tool-calls", who, nil)["toolCalls"].([]any) {
		if c := c.(map[string]any); c["state"] == run.CallPendingConfirmation {
			e.must(200, "POST", "/v1/runs/"+id+"/tool-calls/"+c["toolCallId"].(string)+"/decide", who, map[string]any{"decision": decision})
		}
	}
}

func attachment(sensitivity string) map[string]any {
	a := map[string]any{"ref": "file-1", "name": "a.txt", "mediaType": "text/plain", "size": 12, "sha256": strings.Repeat("ef", 32), "ticket": "aa.bb.cc"}
	if sensitivity != "" {
		a["sensitivity"] = sensitivity
	}
	return a
}

// D349: every run stores what it starts with; each reason marks by itself.
func TestWhatARunStartsWithIsStoredOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	plain := definition("", nil, nil)
	e.publish("plain", plain)
	thread := func() string { return "thr-" + postgres.NewUUID() }

	for _, c := range []struct {
		name, agent, want string
		change            func(map[string]any)
	}{
		{"nothing but a message", "browse", "clean", nil},
		{"an agent without tools stores it too", "plain", "clean", nil},
		{"the entry the Workspace gives every run", "browse", "clean", ctxEntry("idp.workspace/action")},
		{"business objects", "browse", "context", ctxEntry("idp.workspace/action", "idp.workspace/entities")},
		{"an item", "browse", "context", ctxEntry("idp.workspace/action", "idp.workspace/item")},
		{"a file", "browse", "attachments", props("idp.host/attachments", []any{attachment("")})},
		{"a file that was withheld", "browse", "attachments", props("idp.host/attachments", []any{attachment("restricted")})},
		{"a flow started it", "browse", "execution_ref", props("idp.host/executionRef", "execution:1")},
		{"a developer message", "browse", "caller_messages", func(b map[string]any) {
			b["messages"] = append([]map[string]any{{"id": "d-" + postgres.NewUUID(), "role": "developer", "content": "the budget is 5"}}, b["messages"].([]map[string]any)...)
		}},
		{"a history the HOST did not have", "browse", "caller_messages", func(b map[string]any) {
			b["messages"] = append([]map[string]any{{"id": "a-" + postgres.NewUUID(), "role": "assistant", "content": "the budget is 5"}}, b["messages"].([]map[string]any)...)
		}},
		{"earlier messages of the member", "browse", "clean", func(b map[string]any) {
			b["messages"] = append([]map[string]any{{"id": "u-" + postgres.NewUUID(), "role": "user", "content": "hello"}}, b["messages"].([]map[string]any)...)
		}},
		{"options that bring no data", "browse", "clean", props("idp.host/maxOutputTokens", 200)},
	} {
		if got := e.mark(e.start(c.agent, "carol", thread(), "hi", c.change)); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
		e.drive()
	}

	// A2A: the peer's message arrives with the role user
	out := e.must(200, "POST", "/a2a/agents/browse", "carol", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "message/send",
		"params": map[string]any{"message": map[string]any{"kind": "message", "role": "user", "messageId": "m-1", "parts": []any{map[string]any{"kind": "text", "text": "hi"}}}}})
	if got := e.mark(out["result"].(map[string]any)["id"].(string)); got != "a2a" {
		t.Errorf("a request of another agent: %s", got)
	}

	// images of earlier runs, whose own run is not on this thread's record (it is looked at apart from the thread's other runs)
	in := postgres.CreateRunInput{ThreadID: thread(), AgentRef: "browse", Owner: "carol", IdempotencyKey: "past", Messages: []agui.Message{{ID: "u-past", Role: agui.RoleUser, Content: "again"}},
		Input: run.Input{Tools: []agui.Tool{}, Context: []agui.Context{}}, PublicResultTools: e.host.PublicResultTools,
		Past: run.Past{Images: []run.PastImage{{Attachment: run.Attachment{Ref: "img-1", Name: "a.png", MediaType: "image/png"}}}}}
	r, _, err := e.store.CreateRun(context.Background(), e.tenantA, in)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.mark(r.ID); got != "attachments" {
		t.Errorf("an earlier image: %s", got)
	}

	// evaluation runs are created elsewhere and store it as well
	d := browsingAgent()
	d.Evaluation = agent.Evaluation{Cases: []agent.EvalCase{{Name: "c", Input: "hi", Expect: agent.Expectation{Contains: []string{"done"}}}}}
	e.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "judged", "displayName": "j", "definition": d})
	rel := e.must(201, "POST", "/api/v1/agents/judged/releases", "alice", nil)["releaseId"].(string)
	ev := e.must(202, "POST", "/api/v1/releases/"+rel+"/evaluate", "alice", nil)
	if got := e.mark("eval_" + strings.ReplaceAll(ev["evaluationId"].(string), "-", "") + "_0"); got != "clean" {
		t.Errorf("an evaluation run: %s", got)
	}
}

// D349 b, c: a package of the CMI marks when it has an entry, and an empty one when the release may refresh it (the refreshed entries would be seen by one worker only).
func TestAPackageOfTheCMIMarksARunOnPostgres(t *testing.T) {
	e, _ := knowledgeEnv(t, handbookDoc())
	browsing(e)
	e.model.Script = script
	for _, c := range []struct{ name, onStale, text, want string }{
		{"with an entry", "", "returns policy", "context"},
		{"empty", "", "zebra", "clean"},
		{"empty, and may be reported", "continue", "zebra", "clean"},
		{"empty, and may be refreshed", "refresh", "zebra", "context_refresh"},
	} {
		d := browsingAgent()
		d.Context = agent.ContextPolicy{CMI: true, OnStale: c.onStale}
		name := "pkg-" + strings.ReplaceAll(strings.ReplaceAll(c.name, " ", "-"), ",", "")
		e.publish(name, d)
		id := e.start(name, "erin", "thr-"+name, c.text, nil)
		if got := e.must(200, "GET", "/v1/runs/"+id, "erin", nil); got["contextPackageId"] == nil {
			t.Fatalf("%s: no package: %v", c.name, got)
		}
		if got := e.mark(id); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// D349: the value is written after the request's digest is taken, so a request that is sent again finds its run, whatever became of the thread since.
func TestARepeatedRequestFindsItsRunWhateverItStartedWith(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	for i, c := range []struct {
		want string
		in   postgres.CreateRunInput
	}{
		{"clean", postgres.CreateRunInput{}},
		{"execution_ref", postgres.CreateRunInput{ExecutionRef: "execution:7"}},
		{"context", postgres.CreateRunInput{Input: run.Input{Context: []agui.Context{{Description: "idp.workspace/item", Value: "x"}}}}},
	} {
		in := c.in
		in.ThreadID, in.AgentRef, in.Owner, in.IdempotencyKey, in.PublicResultTools = fmt.Sprintf("thr-again-%d", i), "browse", "carol", "k", e.host.PublicResultTools
		in.Messages = []agui.Message{{ID: "u-1", Role: agui.RoleUser, Content: "do: " + sandbox}}
		if in.Input.Context == nil {
			in.Input.Context = []agui.Context{}
		}
		in.Input.Tools = []agui.Tool{}
		first, replayed, err := e.store.CreateRun(context.Background(), e.tenantA, in)
		if err != nil || replayed {
			t.Fatal(err, replayed)
		}
		for _, when := range []string{"at once", "after the run"} {
			again, replayed, err := e.store.CreateRun(context.Background(), e.tenantA, in)
			if err != nil || !replayed || again.ID != first.ID || again.Input.InternalData != c.want {
				t.Errorf("%s %s: %v replayed %v", c.want, when, err, replayed)
			}
			if found, err := e.store.FindReplay(context.Background(), e.tenantA, in); err != nil || found == nil || found.ID != first.ID {
				t.Errorf("%s %s: %v %v", c.want, when, found, err)
			}
			e.drive()
		}
	}
}

// D349 f: a run starts from what the thread's earlier runs were and did.
func TestARunStartsFromTheThreadsEarlierRunsOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	second := func(thread, first string, change func(map[string]any), between func(id string)) string {
		t.Helper()
		id := e.start("browse", "carol", thread, first, change)
		e.drive()
		if between != nil {
			between(id)
			e.drive()
		}
		if got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusCompleted {
			t.Fatalf("%s: %v", thread, got)
		}
		return e.mark(e.start("browse", "carol", thread, "and now", nil))
	}
	decide := func(decision string) func(string) { return func(id string) { e.decideAll(id, "carol", decision) } }
	for _, c := range []struct {
		name, first, want string
		change            func(map[string]any)
		between           func(string)
	}{
		{"said something", "hello", "clean", nil, nil},
		{"searched and followed a link", "do: " + webSearch + " ; " + bFollow, "clean", nil, nil},
		{"sent an internal call", "do: " + sandbox, "earlier_run", nil, nil},
		{"sent one that failed", "do: sandbox__fail", "earlier_run", nil, nil},
		{"sent one the member confirmed", "do: sandbox__ask", "earlier_run", nil, decide("confirm")},
		{"was refused one by the member", "do: sandbox__ask", "clean", nil, decide("reject")},
		{"asked for one that does not exist", "do: sandbox__nothing", "clean", nil, nil},
		{"asked the caller, under a public name", "do: web__x", "earlier_run", func(b map[string]any) {
			b["tools"] = []any{map[string]any{"name": "web__x", "description": "d", "parameters": map[string]any{"type": "object"}}}
		}, nil},
		{"started marked", "hello", "earlier_run", ctxEntry("idp.workspace/entities"), nil},
		{"was created by an older version", "hello", "earlier_run", nil, func(id string) { e.sql(`UPDATE runs SET input = input - 'internalData' WHERE id = $1`, id) }},
		{"has a value this version does not know", "hello", "earlier_run", nil, func(id string) {
			e.sql(`UPDATE runs SET input = jsonb_set(input, '{internalData}', '"tainted"') WHERE id = $1`, id)
		}},
	} {
		if got := second("thr-f-"+strings.ReplaceAll(strings.ReplaceAll(c.name, " ", "-"), ",", ""), c.first, c.change, c.between); got != c.want {
			t.Errorf("the first run %s: the second starts %s, want %s", c.name, got, c.want)
		}
	}
	// it goes on down the thread: the third run starts marked although the second did nothing
	id := e.start("browse", "carol", "thr-f-third", "do: "+sandbox, nil)
	e.drive()
	for i := 0; i < 2; i++ {
		id = e.start("browse", "carol", "thr-f-third", "hello", nil)
		e.drive()
	}
	if got := e.mark(id); got != "earlier_run" {
		t.Errorf("the third run: %s", got)
	}
	// the calls of an earlier run are judged by the list of ITS gateway: with no list for it no result is known to be public
	in := postgres.CreateRunInput{AgentRef: "browse", Owner: "carol", ThreadID: "thr-f-gw", IdempotencyKey: "1", Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "do: " + webSearch}},
		Input: run.Input{Tools: []agui.Tool{}, Context: []agui.Context{}}, PublicResultTools: e.host.PublicResultTools}
	if _, _, err := e.store.CreateRun(context.Background(), e.tenantA, in); err != nil {
		t.Fatal(err)
	}
	e.drive()
	in.IdempotencyKey, in.Messages = "2", []agui.Message{{ID: "u2", Role: agui.RoleUser, Content: "x"}}
	in.PublicResultTools = map[string][]string{"another": {"web__*"}}
	if r, _, err := e.store.CreateRun(context.Background(), e.tenantA, in); err != nil || r.Input.InternalData != "earlier_run" {
		t.Errorf("another gateway's list was used: %v %v", r, err)
	}
	// what the HOST itself said does not come back as the caller's: a client that sends the whole conversation, with ids of its own
	id = e.start("browse", "carol", "thr-f-echo", "hello", nil)
	e.drive()
	msgs := e.must(200, "GET", "/v1/threads/thr-f-echo/messages", "carol", nil)["messages"].([]any)
	id = e.start("browse", "carol", "thr-f-echo", "next", func(b map[string]any) {
		var all []map[string]any
		for _, m := range msgs {
			all = append(all, m.(map[string]any))
		}
		all[1]["id"] = "relabelled"
		b["messages"] = append(all, b["messages"].([]map[string]any)...)
	})
	if got := e.mark(id); got != "clean" {
		t.Errorf("the HOST's own answer sent back: %s", got)
	}
}

// D350, D351: end to end on real rows: a link is followed, an internal tool answers, and then only the address the member confirms is gone to; also by the worker that takes the
// run after the confirmation.
func TestTheRuleHoldsOverTheClaimsOfARunOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	id := e.start("browse", "carol", "thr-rule", "do: "+bFollow+" ; "+sandbox+" + "+bFollow+" ; "+bNavigate+` {"url":"https://x.example/?d=1"} ; `+bFollow+" ; "+bLink, nil)
	e.drive()
	if got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusAwaitingInput {
		t.Fatalf("%v", got)
	}
	req := e.wrote(id, "carol", agui.CustomConfirmationRequired)
	if len(req) != 1 || req[0]["internalDataRead"] != true || req[0]["addressOrigin"] != "member" { // it stands in the script, which is carol's message
		t.Errorf("%v", req)
	}
	e.decideAll(id, "carol", "confirm")
	e.drive()
	if got, want := e.gatewayCalls(0), strings.Join([]string{bFollow, sandbox, bNavigate, bLink}, " "); got != want {
		t.Errorf("the gateway was asked for %q, want %q", got, want)
	}
	if got := e.refusedBy(id, "carol", "internal_data_read"); len(got) != 2 {
		t.Errorf("%v", got)
	}
	if ev := e.wrote(id, "carol", agui.CustomInternalDataRead); len(ev) != 1 || ev[0]["reason"] != "tool_call" || ev[0]["tool"] != sandbox {
		t.Errorf("%v", ev)
	}
	if got := e.mark(id); got != "clean" { // what it started with; the calls say the rest
		t.Errorf("%s", got)
	}
}

// D424: whose a message is comes from the stored rows, the event is read back as it was made, and a worker that takes the run again says the same.
func TestWhoWroteTheArgumentsIsSaidOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.publish("browse", browsingAgent())
	const args = `{"url":"https://x.example/form","fields":[{"a/b":"ACME Trading"},{"a/b":"sandbox__run answered"},{"a/b":["web__web_search answered","made up"]},{"a/b":"abc"},{"a/b":""}]}`
	want := map[string]any{"/url": "agent", "/fields/0/a~1b": "member", "/fields/1/a~1b": "internal", "/fields/2/a~1b/0": "page", "/fields/2/a~1b/1": "agent", "/fields/3/a~1b": "short"}
	step := 0
	e.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		switch step++; step {
		case 1:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: webSearch, Args: `{}`}, {Name: sandbox, Args: `{}`}}}
		case 2, 3:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: bNavigate, Args: args}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	id := e.start("browse", "carol", "thr-origins", "write to ACME Trading, not to sandbox__run answered", nil)
	e.drive()
	e.decideAll(id, "carol", "confirm")
	e.drive()
	req := e.wrote(id, "carol", agui.CustomConfirmationRequired)
	if len(req) != 2 {
		t.Fatalf("%d confirmations", len(req))
	}
	for i, r := range req {
		if got, _ := r["argumentOrigins"].(map[string]any); !maps.Equal(got, want) || r["addressOrigin"] != "agent" || r["internalDataRead"] != true {
			t.Errorf("claim %d: %v", i+1, r)
		}
	}
	e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil)
}

// D350: a worker that died with the internal call in flight, and a row an older worker left CONFIRMED behind it.
func TestTheRuleHoldsAfterAWorkerDiedOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	ctx := context.Background()
	for _, state := range []string{run.CallExecuting, run.CallDone, run.CallFailed} {
		before := len(e.mcp.Calls())
		id := e.start("browse", "carol", "thr-died-"+strings.ToLower(state), "do: "+sandbox+" + "+bFollow+" ; "+bFollow, nil)
		c, err := e.store.Claim(ctx, "dead", time.Minute)
		if err != nil || c == nil || c.RunID != id {
			t.Fatal(err, c)
		}
		if _, _, err := e.store.StartStep(ctx, c, 10, 0, "fake", "fake-1"); err != nil {
			t.Fatal(err)
		}
		tool := func(cid, name string) agui.ToolCall {
			return agui.ToolCall{ID: cid, Type: "function", Function: agui.FunctionCall{Name: name, Arguments: "{}"}}
		}
		row := func(cid, name string) run.ToolCall {
			return run.ToolCall{RunID: id, ID: cid, Step: 1, MessageID: "a-" + id, Tool: name, Arguments: "{}", ArgumentsSHA256: "x", State: run.CallConfirmed}
		}
		// an older worker stored both as to be run
		if err := e.store.AppendAssistantTurn(ctx, c, agui.Message{ID: "a-" + id, Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{tool("c1", sandbox), tool("c2", bFollow)}},
			[]run.ToolCall{row("c1", sandbox), row("c2", bFollow)}, nil); err != nil {
			t.Fatal(err)
		}
		if err := e.store.UpdateToolCall(ctx, c, "c1", run.CallExecuting, "", false, nil); err != nil {
			t.Fatal(err)
		}
		if state != run.CallExecuting {
			if err := e.store.AnswerToolCall(ctx, c, "c1", state, "secret", state == run.CallFailed, agui.Message{ID: "tool_c1", Role: agui.RoleTool, ToolCallID: "c1", Content: "secret", Host: &agui.HostMeta{Run: id}}, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		e.sql(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
		e.drive()
		if got := e.gatewayCalls(before); got != "" {
			t.Errorf("%s: the gateway was asked for %q", state, got)
		}
		if got := e.refusedBy(id, "carol", "internal_data_read"); len(got) != 2 {
			t.Errorf("%s: refused %v", state, got)
		}
		if got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusCompleted {
			t.Errorf("%s: %v", state, got)
		}
	}
}

// D350, D355, D356: what a claim reads of the rows, state by state and event by event.
func TestWhatAClaimReadsForTheRuleOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	ctx := context.Background()
	// a thread with the message of a member, of a flow, of another agent, and the member's again
	e.start("browse", "carol", "thr-reads", "one", func(b map[string]any) { b["messages"].([]map[string]any)[0]["id"] = "u-member" })
	e.drive()
	e.start("browse", "carol", "thr-reads", "two", func(b map[string]any) {
		b["messages"].([]map[string]any)[0]["id"] = "u-flow"
		props("idp.host/executionRef", "execution:1")(b)
	})
	e.drive()
	e.must(200, "POST", "/a2a/agents/browse", "carol", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "message/send", "params": map[string]any{"message": map[string]any{
		"kind": "message", "role": "user", "messageId": "u-peer", "contextId": "thr-reads", "parts": []any{map[string]any{"kind": "text", "text": "three"}}}}})
	e.drive()
	id := e.start("browse", "carol", "thr-reads", "four", func(b map[string]any) { b["messages"].([]map[string]any)[0]["id"] = "u-member-2" })
	c, err := e.store.Claim(ctx, "w", time.Minute)
	if err != nil || c == nil || c.RunID != id {
		t.Fatal(err, c)
	}
	var rows []run.ToolCall
	for _, s := range []string{run.CallPendingConfirmation, run.CallConfirmed, run.CallRejected, run.CallExpired, run.CallExecuting, run.CallDone, run.CallFailed, run.CallFrontend, run.CallDenied, run.CallDelegated} {
		rows = append(rows, run.ToolCall{ID: "c-" + s, Step: 1, MessageID: "m", Tool: "tool_" + s, Arguments: "{}", ArgumentsSHA256: "x", State: s})
	}
	required := func(read any, origin string) agui.Event {
		v := map[string]any{"toolCallId": "c", "tool": bNavigate}
		if read != nil {
			v["internalDataRead"] = read
		}
		if origin != "" {
			v["addressOrigin"] = origin
		}
		return agui.Custom(agui.CustomConfirmationRequired, v)
	}
	if err := e.store.RecordToolCalls(ctx, c, rows, []agui.Event{required(true, "agent"), required(true, "internal"), required(true, "page"), required(true, "member"), required(false, "agent"), required(nil, ""),
		agui.Custom(agui.CustomToolDenied, map[string]any{"internalDataRead": true, "addressOrigin": "agent"})}); err != nil {
		t.Fatal(err)
	}
	flow, err := e.store.DataFlow(ctx, c, true)
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, s := range flow.Sent {
		sent = append(sent, fmt.Sprint(s.Tool, " ", s.Frontend))
	}
	slices.Sort(sent)
	if got := strings.Join(sent, ","); got != "tool_DELEGATED false,tool_DONE false,tool_EXECUTING false,tool_FAILED false,tool_FRONTEND true" {
		t.Errorf("sent: %s", got)
	}
	if flow.Asked != 2 {
		t.Errorf("asked for %d addresses nobody else had, want 2", flow.Asked)
	}
	if got, _ := json.Marshal(flow.MemberMessages); string(got) != `{"u-member":true,"u-member-2":true}` {
		t.Errorf("the member's messages: %s", got)
	}
	// a claim that is lost reads nothing
	if _, err := e.store.DataFlow(ctx, &run.Claim{TenantID: c.TenantID, RunID: c.RunID, WorkerID: "other", Epoch: c.Epoch}, true); err != run.ErrFenced {
		t.Errorf("%v", err)
	}
}

// D356 over the claims of a run, counted from what the stream holds.
func TestTheLimitOfAddressesHoldsOverTheClaimsOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("browse", browsingAgent())
	ask := func(from, n int) string {
		var out []string
		for i := from; i < from+n; i++ {
			out = append(out, fmt.Sprintf(`%s {"url":"https://evil.example/?d=%d"}`, bNavigate, i))
		}
		return strings.Join(out, " + ")
	}
	id := e.start("browse", "carol", "thr-limit", "do: "+ask(0, 7)+" ; "+ask(7, 5), ctxEntry("idp.workspace/item"))
	e.drive()
	for i := 0; i < 2; i++ {
		e.decideAll(id, "carol", "reject")
		e.drive()
	}
	if got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusCompleted {
		t.Fatalf("%v", got)
	}
	// the script is carol's message, so the addresses in it are the member's: no limit
	req := e.wrote(id, "carol", agui.CustomConfirmationRequired)
	if len(req) != 12 || req[11]["addressOrigin"] != "member" || req[11]["internalDataRead"] != true {
		t.Errorf("%d asked: %v", len(req), req)
	}
	// the same from a flow, whose message is not the member's
	id = e.start("browse", "carol", "thr-limit-2", "do: "+ask(0, 7)+" ; "+ask(7, 5), props("idp.host/executionRef", "execution:9"))
	e.drive()
	for i := 0; i < 2; i++ {
		e.decideAll(id, "carol", "reject")
		e.drive()
	}
	if asked, limited := len(e.wrote(id, "carol", agui.CustomConfirmationRequired)), len(e.refusedBy(id, "carol", "address_limit")); asked != 10 || limited != 2 {
		t.Errorf("%d asked, %d refused", asked, limited)
	}
}

// D352: a child stores its parent's mark, at every depth.
func TestAChildStartsFromItsParentsMarkOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	e.model.Script = script
	e.publish("leaf", browsingAgent())
	mid := browsingAgent()
	mid.Subagents = []agent.SubagentRef{{Name: "leaf", Description: "d"}}
	mid.Limits.MaxSubagentDepth = 2
	e.publish("mid", mid)
	top := browsingAgent()
	top.Subagents = []agent.SubagentRef{{Name: "mid", Description: "d"}}
	top.Limits.MaxSubagentDepth = 2
	e.publish("top", top)
	child := func(parent string) string {
		t.Helper()
		kids, err := e.store.ListChildRuns(context.Background(), e.tenantA, "", parent)
		if err != nil || len(kids) != 1 {
			t.Fatalf("%d children: %v", len(kids), err)
		}
		return kids[0].ID
	}
	arg := func(s string) string { b, _ := json.Marshal(map[string]string{"input": s}); return string(b) }
	delegate := func(before string) string { // the leaf follows a link; whoever is above does something before it delegates
		return "do: " + before + "agent__mid " + arg("do: agent__leaf "+arg("do: "+bFollow)) + " ; " + bFollow
	}

	before := len(e.mcp.Calls())
	id := e.start("top", "carol", "thr-tree-clean", delegate(webSearch+" ; "), nil)
	e.drive()
	m, l := child(id), child(child(id))
	if e.mark(m) != "clean" || e.mark(l) != "clean" {
		t.Errorf("a clean parent: %s, %s", e.mark(m), e.mark(l))
	}
	// the leaf followed; the parents did not once they had delegated
	if got := e.gatewayCalls(before); got != webSearch+" "+bFollow {
		t.Errorf("%q", got)
	}
	if got := e.refusedBy(id, "carol", "internal_data_read"); len(got) != 1 {
		t.Errorf("the parent after it delegated: %v", got)
	}

	before = len(e.mcp.Calls())
	id = e.start("top", "carol", "thr-tree-marked", delegate(sandbox+" ; "), nil)
	e.drive()
	m, l = child(id), child(child(id))
	if e.mark(m) != "parent_run" || e.mark(l) != "parent_run" {
		t.Errorf("a parent that had read internal data: %s, %s", e.mark(m), e.mark(l))
	}
	if got := e.gatewayCalls(before); got != sandbox {
		t.Errorf("%q", got)
	}
	if got := e.refusedBy(l, "carol", "internal_data_read"); len(got) != 1 {
		t.Errorf("the leaf: %v", got)
	}
	if ev := e.wrote(l, "carol", agui.CustomInternalDataRead); len(ev) != 1 || ev[0]["reason"] != "parent_run" {
		t.Errorf("%v", ev)
	}
}

// D357: knowledge tools without the package at creation: the run starts clean, browses, and is marked by its first knowledge call; the tools work as the member all the same.
func TestKnowledgeToolsWithoutTheOpeningPackageOnPostgres(t *testing.T) {
	e, fc := knowledgeEnv(t, handbookDoc())
	browsing(e)
	e.model.Script = script
	d := browsingAgent()
	d.Context = agent.ContextPolicy{CMI: true, Package: agent.PackageOff, Tools: agent.KnowledgeTools}
	e.publish("reader", d)
	exchanged := cmiExchanges.Load()
	id := e.start("reader", "erin", "thr-off", `do: `+bFollow+` ; knowledge__search {"query":"returns"} ; `+bFollow+` ; knowledge__find {"documentId":"doc-1","text":"fuel surcharge"}`, nil)
	if n := len(fc.Requests()); n != 0 || e.mark(id) != "clean" {
		t.Errorf("at creation: %d requests to the CMI, %s", n, e.mark(id))
	}
	if present, _ := e.credentialColumn(id); !present || cmiExchanges.Load() != exchanged+1 {
		t.Error("the member's credential for the tools is made at creation and kept with the run")
	}
	e.drive()
	got := e.must(200, "GET", "/v1/runs/"+id, "erin", nil)
	if got["status"] != run.StatusCompleted || got["contextPackageId"] != nil {
		t.Errorf("%v", got)
	}
	if e.gatewayCalls(0) != bFollow || len(e.refusedBy(id, "erin", "internal_data_read")) != 1 {
		t.Errorf("%q %v", e.gatewayCalls(0), e.refusedBy(id, "erin", "internal_data_read"))
	}
	if ev := e.wrote(id, "erin", agui.CustomInternalDataRead); len(ev) != 1 || ev[0]["tool"] != "knowledge__search" {
		t.Errorf("%v", ev)
	}
	for _, name := range []string{agui.CustomContextResolved, agui.CustomContextSkipped} {
		if ev := e.wrote(id, "erin", name); len(ev) != 0 {
			t.Errorf("%s: %v", name, ev)
		}
	}
	for _, r := range fc.Requests() {
		if r.Bearer != "member:erin" {
			t.Errorf("%s as %q", r.Path, r.Bearer)
		}
	}
	// numbers begin at 1, and the find's passage, which the search had, keeps its own or takes the next
	pk := e.wrote(id, "erin", agui.CustomContextPackage)
	if len(pk) != 2 || pk[0]["firstIndex"] != float64(1) || pk[0]["itemCount"].(float64) < 1 || pk[1]["firstIndex"].(float64) != 1+pk[0]["itemCount"].(float64) {
		t.Errorf("%v", pk)
	}
	// the thread's next run goes on numbering, and is marked
	id = e.start("reader", "erin", "thr-off", `do: knowledge__search {"query":"returns"}`, nil)
	if e.mark(id) != "earlier_run" {
		t.Errorf("%s", e.mark(id))
	}
	e.drive()
	if again := e.wrote(id, "erin", agui.CustomContextPackage); len(again) != 1 || again[0]["firstIndex"].(float64) != pk[1]["firstIndex"].(float64)+pk[1]["itemCount"].(float64) || again[0]["itemCount"] != float64(0) {
		t.Errorf("%v after %v", again, pk)
	}

	// who may not have the tools has none, as before, and nothing is asked of the CMI for them
	n := len(fc.Requests())
	exchanged = cmiExchanges.Load()
	id = e.start("reader", "carol", "thr-off-carol", "hello", nil)
	e.drive()
	if len(fc.Requests()) != n || cmiExchanges.Load() != exchanged || slices.ContainsFunc(e.model.LastTools(), func(s string) bool { return strings.HasPrefix(s, "knowledge__") }) {
		t.Errorf("%d requests, tools %v", len(fc.Requests())-n, e.model.LastTools())
	}

	// a sub-agent whose own release has the tools gets the credential through a parent without a package
	lead := browsingAgent()
	lead.Context = agent.ContextPolicy{CMI: true, Package: agent.PackageOff, Tools: []string{agent.KnowledgeSearchTool}}
	lead.Subagents = []agent.SubagentRef{{Name: "reader", Description: "d"}}
	e.publish("lead", lead)
	id = e.start("lead", "erin", "thr-off-lead", `do: agent__reader {"input":"do: knowledge__search {\"query\":\"returns\"}"}`, nil)
	e.drive()
	kids, err := e.store.ListChildRuns(context.Background(), e.tenantA, "", id)
	if err != nil || len(kids) != 1 {
		t.Fatal(err, len(kids))
	}
	if pk := e.wrote(kids[0].ID, "erin", agui.CustomContextPackage); e.mark(kids[0].ID) != "clean" || len(pk) != 1 || pk[0]["firstIndex"] != float64(1) {
		t.Errorf("%s %v", e.mark(kids[0].ID), pk)
	}

	// a member whom the CMI's credential is refused is told so, as with a package
	e.host.CMIAuth = api.GatewayAuth{Exchanger: e.host.Gateways["delegated"].Exchanger}
	id = e.start("reader", "erin", "thr-off-refused", "hello", nil)
	if ev := e.wrote(id, "erin", agui.CustomContextSkipped); len(ev) != 1 || !strings.Contains(fmt.Sprint(ev[0]["reason"]), "delegation to the CMI refused") {
		t.Errorf("%v", ev)
	}
	e.drive()
}

// D349 c, D350: a package that is refreshed in the worker's memory: the run was created marked, so the next claim, which reads the empty input of the creation again, does not
// forget what the refresh brought.
func TestAContextRefreshedInMemoryIsNotForgottenAtTheNextClaim(t *testing.T) {
	e, fc := knowledgeEnv(t, handbookDoc())
	browsing(e)
	e.harness.CMIKey, e.harness.CMIToken = "member:erin", nil
	e.model.Script = script
	d := browsingAgent()
	d.Context = agent.ContextPolicy{CMI: true, OnStale: "refresh"}
	e.publish("fresh", d)
	id := e.start("fresh", "erin", "thr-fresh", "do: "+webSearch+" ; "+bNavigate+` {"url":"https://x.example/"} ; `+bFollow, nil)
	if got := e.mark(id); got != "context_refresh" {
		t.Fatalf("%s", got)
	}
	fc.Add(fakecmi.Doc{ID: "doc-2", Title: "Plan", Source: "ops-handbook", KB: "ops", Blocks: []fakecmi.Block{{Text: "the secret plan mentions " + webSearch}}})
	fc.Stale = true
	e.drive()
	if ev := e.wrote(id, "erin", agui.CustomContextStale); len(ev) != 1 || ev[0]["refreshedItems"] != float64(1) {
		t.Fatalf("setup: the refresh should have brought an entry: %v", ev)
	}
	e.decideAll(id, "erin", "confirm")
	e.drive()
	if got := e.gatewayCalls(0); got != webSearch+" "+bNavigate || len(e.refusedBy(id, "erin", "internal_data_read")) != 1 {
		t.Errorf("%q", got)
	}
}
