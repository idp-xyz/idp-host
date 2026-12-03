package integration

// Structured output, the thinking effort and the activity event on real PostgreSQL (ADR-0001 D127-D135): the paths S1 (a) to (e) of the design, the
// 422s of a structured agent, the compile check against what a provider declares, the order of the schema's fields through the draft and the sealed
// release, and the deletion of an activity.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/providers/openai"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

const itSchema = `{"type":"object","properties":{"summary":{"type":"string","description":"the z field","maxLength":10},"id":{"type":"integer","minimum":1,"maximum":200}},"required":["summary","id"],"additionalProperties":false}`

func structuredDefinition(delivery, provider string) agent.Definition {
	d := agent.Definition{Instructions: "Plan.", Model: agent.ModelProfile{Provider: provider, Model: "fake-1", Effort: model.EffortLow},
		Output: &agent.Output{Format: "json", Schema: json.RawMessage(itSchema), Delivery: delivery}}
	if delivery == agent.DeliverActivity {
		d.Output.ActivityType = "example/plan"
	}
	return d
}

// structuredEnv adds a provider that is configured the way the design's S1 needs: json_schema strict with a provider view, and an effort fragment.
func structuredEnv(t *testing.T) *eenv {
	x := newEraseEnv(t)
	ms := httptest.NewServer(x.model.Handler())
	t.Cleanup(ms.Close)
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	settings := model.ProviderSettings{
		Models: []model.ModelSettings{{Match: "fake-*", Effort: map[string]map[string]any{
			"off": {"chat_template_kwargs": map[string]any{"enable_thinking": false}}, "low": {"chat_template_kwargs": map[string]any{"enable_thinking": true}}}}},
		Structured: model.StructuredPolicy{Mode: model.StructuredJSONSchema, Strict: true, Drop: []string{"maxLength"}, InlineRefs: true}}
	prov, err := openai.New(openai.Config{Name: "constrained", BaseURL: ms.URL + "/v1", HTTP: hc, UsageInStream: true, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := x.harness.Providers.Get("fake")
	x.harness.Providers = model.NewRegistry(plain, prov)
	x.host.OutputSettings = map[string]model.ProviderSettings{"constrained": settings}
	return x
}

func eventsOfType(evs []map[string]any, typ string) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e["type"] == typ {
			out = append(out, e)
		}
	}
	return out
}

func TestS1StructuredAnswerAsAMessageWithTheMappedRequest(t *testing.T) {
	x := structuredEnv(t)
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{Text: `{"summary":"a","id":5.0}`, Reasoning: "thinking out loud"}
	}
	x.publish("planner", structuredDefinition(agent.DeliverMessage, "constrained"))
	r := x.must(202, "POST", "/v1/agents/planner/runs", "carol", runBody("s1-msg", "plan it"), "Idempotency-Key", "s1-1")
	id := r["runId"].(string)
	x.drive()
	if got := x.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusCompleted {
		t.Fatalf("%v %v %v", got["status"], got["failureCode"], got["failureMessage"])
	}
	types, evs, _ := x.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
	var text string
	for _, e := range eventsOfType(evs, agui.EventTextMessageContent) {
		text += e["delta"].(string)
	}
	if text != `{"summary":"a","id":5}` || len(eventsOfType(evs, agui.EventTextMessageStart)) != 1 {
		t.Errorf("the message is %q (%v)", text, types)
	}
	msgs, _ := x.store.ListMessages(context.Background(), x.tenantA, "carol", "s1-msg")
	if len(msgs) != 2 || msgs[1].Content != `{"summary":"a","id":5}` || msgs[1].Kind != "" {
		t.Errorf("thread %+v", msgs)
	}
	// (d) what the double was sent
	bodies := x.model.Bodies()
	last := bodies[len(bodies)-1]
	want := `"response_format":{"json_schema":{"name":"answer","schema":{"type":"object","properties":{"summary":{"type":"string","description":"the z field"},"id":{"type":"integer","minimum":1,"maximum":200}},"required":["summary","id"],"additionalProperties":false},"strict":true},"type":"json_schema"}`
	if !strings.Contains(last, want) || !strings.Contains(last, `"chat_template_kwargs":{"enable_thinking":true}`) {
		t.Errorf("the request was: %s", last)
	}
	// the usage event says what was asked and what was applied
	for _, e := range eventsOfType(evs, agui.EventCustom) {
		if e["name"] == agui.CustomUsage {
			v := e["value"].(map[string]any)
			if v["effortRequested"] != "low" || v["effortApplied"] != "low" {
				t.Errorf("%v", v)
			}
		}
	}
}

func TestS1StructuredAnswerAsAnActivityReplaysAndItsThreadMessageIsMarked(t *testing.T) {
	x := structuredEnv(t)
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{Text: `{"summary":"a","id":5}`}
	}
	x.publish("planner", structuredDefinition(agent.DeliverActivity, "constrained"))
	r := x.must(202, "POST", "/v1/agents/planner/runs", "carol", runBody("s1-act", "plan it"), "Idempotency-Key", "s1-2")
	id := r["runId"].(string)
	x.drive()
	for round := 0; round < 2; round++ { // the stream is replayed from the stored events
		types, evs, _ := x.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
		acts := eventsOfType(evs, agui.EventActivitySnapshot)
		if len(acts) != 1 || acts[0]["messageId"] != "act_"+id || acts[0]["activityType"] != "example/plan" || acts[0]["replace"] != true {
			t.Fatalf("round %d: %v %v", round, types, acts)
		}
		// run_events keeps its payload as jsonb, which sorts the keys of the content object: the values are the validated ones, the key order of the
		// event is not the model's (the thread message, a string, keeps it)
		if c, _ := json.Marshal(acts[0]["content"]); string(c) != `{"id":5,"summary":"a"}` {
			t.Errorf("content %s", c)
		}
		if len(eventsOfType(evs, agui.EventTextMessageStart)) != 0 {
			t.Errorf("text events with an activity: %v", types)
		}
	}
	got := x.must(200, "GET", "/v1/threads/s1-act/messages", "carol", nil)
	list := got["messages"].([]any)
	m := list[len(list)-1].(map[string]any)
	if m["kind"] != "activity" || m["activityType"] != "example/plan" || m["id"] != "act_"+id || m["content"] != `{"summary":"a","id":5}` || m["role"] != "assistant" {
		t.Errorf("%v", m)
	}
	// (e) the conversation's deletion removes the activity and the JSON message
	if x.count(`SELECT count(*) FROM run_events WHERE run_id = $1 AND type = 'ACTIVITY_SNAPSHOT'`, id) != 1 {
		t.Fatal("the activity event is not stored")
	}
	if st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/s1-act", x.tokens["carol"], nil); st != 204 {
		t.Fatalf("%d %s", st, b)
	}
	if n := x.count(`SELECT count(*) FROM run_events WHERE run_id = $1`, id) + x.count(`SELECT count(*) FROM thread_messages WHERE run_id = $1`, id); n != 0 {
		t.Errorf("%d rows of the deleted conversation are left", n)
	}
}

func TestS1AnAnswerThatDoesNotHoldEndsAsOutputInvalidWithNoContentEvent(t *testing.T) {
	x := structuredEnv(t)
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{Text: "```json\n{\"summary\":\"SECRET-ANSWER\",\"id\":5}\n```"}
	}
	x.publish("planner", structuredDefinition(agent.DeliverActivity, "constrained"))
	r := x.must(202, "POST", "/v1/agents/planner/runs", "carol", runBody("s1-bad", "plan it"), "Idempotency-Key", "s1-3")
	id := r["runId"].(string)
	x.drive()
	got := x.must(200, "GET", "/v1/runs/"+id, "carol", nil)
	if got["status"] != run.StatusFailed || got["failureCode"] != "OUTPUT_INVALID" {
		t.Fatalf("%v %v", got["status"], got["failureCode"])
	}
	_, evs, _ := x.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
	for _, e := range evs {
		ty, _ := e["type"].(string)
		if strings.HasPrefix(ty, "TEXT_MESSAGE") || strings.HasPrefix(ty, "ACTIVITY") {
			t.Errorf("content event %s", ty)
		}
		if raw, _ := json.Marshal(e); strings.Contains(string(raw), "SECRET-ANSWER") {
			t.Errorf("the model's answer is in an event: %s", raw)
		}
	}
	if n := len(eventsOfType(evs, agui.EventRunError)); n != 1 {
		t.Errorf("%d RUN_ERROR", n)
	}
	var invalid int
	for _, e := range eventsOfType(evs, agui.EventCustom) {
		if e["name"] == agui.CustomOutputInvalid {
			invalid++
		}
	}
	if invalid != 1 { // one candidate: one attempt
		t.Errorf("%d output.invalid", invalid)
	}
}

// A11, A21, A24 and the A2A rule, as the HTTP API answers them
func TestAStructuredAgentRefusesToolsEffortOptionsAndAnActivityOverA2A(t *testing.T) {
	x := structuredEnv(t)
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{Text: `{"summary":"a","id":5}`}
	}
	x.publish("planner", structuredDefinition(agent.DeliverActivity, "constrained"))
	x.publish("messenger", structuredDefinition(agent.DeliverMessage, "constrained"))
	body := func(extra map[string]any) map[string]any {
		b := runBody("s1-422", "plan it")
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	x.must(422, "POST", "/v1/agents/planner/runs", "carol", body(map[string]any{"tools": []map[string]any{{"name": "t", "description": "d", "parameters": map[string]any{"type": "object"}}}}), "Idempotency-Key", "t1")
	x.must(422, "POST", "/v1/agents/planner/runs", "carol", body(map[string]any{"forwardedProps": map[string]any{"idp.host/toolExecution": "caller"}}), "Idempotency-Key", "t2")
	// a member cannot set the effort, by an option or by anything else
	x.must(422, "POST", "/v1/agents/planner/runs", "carol", body(map[string]any{"forwardedProps": map[string]any{"idp.host/effort": "high"}}), "Idempotency-Key", "t3")
	x.must(422, "POST", "/v1/agents/planner/runs", "carol", body(map[string]any{"forwardedProps": map[string]any{"idp.host/reasoningEffort": "high"}}), "Idempotency-Key", "t4")
	x.must(202, "POST", "/v1/agents/planner/runs", "carol", body(map[string]any{"forwardedProps": map[string]any{"effort": "high"}}), "Idempotency-Key", "t5") // the caller's own key: not ours, not read
	x.drive()
	for _, b := range x.model.Bodies() {
		if strings.Contains(b, `"high"`) {
			t.Errorf("a member's effort reached the provider: %s", b)
		}
	}
	// A2A: an activity cannot be carried, a message can
	msg := map[string]any{"kind": "message", "role": "user", "messageId": "a2a-s1", "contextId": "s1-a2a", "parts": []map[string]any{{"kind": "text", "text": "plan"}}}
	res := x.must(200, "POST", "/a2a/agents/planner", "carol", map[string]any{"jsonrpc": "2.0", "id": "1", "method": "message/send", "params": map[string]any{"message": msg}})
	if res["error"] == nil {
		t.Errorf("an activity over A2A: %v", res)
	}
	msg2 := map[string]any{"kind": "message", "role": "user", "messageId": "a2a-s2", "contextId": "s1-a2a2", "parts": []map[string]any{{"kind": "text", "text": "plan"}}}
	res = x.must(200, "POST", "/a2a/agents/messenger", "carol", map[string]any{"jsonrpc": "2.0", "id": "2", "method": "message/send", "params": map[string]any{"message": msg2, "configuration": map[string]any{"blocking": false}}})
	if res["error"] != nil {
		t.Errorf("a message over A2A: %v", res)
	}
	x.drive()
	task := res["result"].(map[string]any)
	got := x.must(200, "POST", "/a2a/agents/messenger", "carol", map[string]any{"jsonrpc": "2.0", "id": "3", "method": "tasks/get", "params": map[string]any{"id": task["id"]}})["result"].(map[string]any)
	if txt := got["artifacts"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"]; txt != `{"summary":"a","id":5}` {
		t.Errorf("%v", txt)
	}
}

func TestTheReleaseKeepsTheSchemasKeyOrderAndTheCompileChecksEachCandidate(t *testing.T) {
	x := structuredEnv(t)
	x.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "ordered", "displayName": "o", "definition": structuredDefinition(agent.DeliverMessage, "constrained")})
	ag := x.must(200, "GET", "/api/v1/agents/ordered", "alice", nil)
	_, rawAgent := rawStatus(t, "GET", x.api.URL+"/api/v1/agents/ordered", x.tokens["alice"], nil)
	raw := []byte(rawAgent)
	_ = ag
	if z, a := strings.Index(string(raw), `"summary":{`), strings.Index(string(raw), `"id":{`); z < 0 || a < 0 || z > a {
		t.Errorf("the draft lost the order: %s", raw)
	}
	rel := x.must(201, "POST", "/api/v1/agents/ordered/releases", "alice", nil)
	_, relRaw := rawStatus(t, "GET", x.api.URL+"/api/v1/releases/"+rel["releaseId"].(string), x.tokens["alice"], nil)
	doc := []byte(relRaw)
	if z, a := strings.Index(string(doc), `"summary":{`), strings.Index(string(doc), `"id":{`); z < 0 || a < 0 || z > a {
		t.Errorf("the release lost the order: %s", doc)
	}
	views, _ := rel["outputViews"].([]any)
	if len(views) != 1 || views[0].(map[string]any)["mode"] != "json_schema" || views[0].(map[string]any)["dropped"].([]any)[0] != "maxLength" {
		t.Errorf("the compile result lists %v", rel["outputViews"])
	}
	// a provider that declares a limit the view passes refuses the release, and says which
	tight := x.host.OutputSettings["constrained"]
	tight.Structured.Limits.MaxProperties = 1
	x.host.OutputSettings = map[string]model.ProviderSettings{"constrained": tight}
	st, out := x.call("POST", "/api/v1/agents/ordered/releases", "alice", nil)
	if st != 422 || !strings.Contains(fmt.Sprint(out), "constrained/fake-1") {
		t.Errorf("%d %v", st, out)
	}
	// activation checks again: the limit was tightened after the release was compiled
	st, out = x.call("POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/approve", "bob", nil)
	if st != 422 {
		t.Errorf("approval: %d %v", st, out)
	}
	// a structured agent cannot be a sub-agent
	x.host.OutputSettings = nil
	x.publish("worker-s", structuredDefinition(agent.DeliverMessage, "fake"))
	parent := definition("edge", []string{"sum"}, nil)
	parent.Subagents = []agent.SubagentRef{{Name: "worker-s", Description: "does the plan"}}
	x.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "parent", "displayName": "p", "definition": parent})
	if st, out := x.call("POST", "/api/v1/agents/parent/releases", "alice", nil); st != 409 {
		t.Errorf("a structured sub-agent: %d %v", st, out)
	}
}

// Review 1: an effort other than off keeps tools out of the run as a structured answer does; the HOST's own message ids and a NUL are refused
func TestAnEffortReleaseAndTheHostsOwnIdsAreRefusedByTheAPI(t *testing.T) {
	x := structuredEnv(t)
	think := agent.Definition{Instructions: "Think.", Model: agent.ModelProfile{Provider: "fake", Model: "fake-1", Effort: model.EffortHigh}}
	x.publish("thinker", think)
	body := func(extra map[string]any) map[string]any {
		b := runBody("rv-thread", "think about it")
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	tool := []map[string]any{{"name": "t", "description": "d", "parameters": map[string]any{"type": "object"}}}
	x.must(422, "POST", "/v1/agents/thinker/runs", "carol", body(map[string]any{"tools": tool}), "Idempotency-Key", "r1")
	x.must(422, "POST", "/v1/agents/thinker/runs", "carol", body(map[string]any{"forwardedProps": map[string]any{"idp.host/toolExecution": "caller"}}), "Idempotency-Key", "r2")
	// effort off is an ordinary release: tools stay allowed
	off := definition("edge", []string{"sum"}, nil)
	off.Model.Effort = model.EffortOff
	x.publish("offthinker", off)
	x.must(202, "POST", "/v1/agents/offthinker/runs", "carol", body(map[string]any{"tools": tool, "threadId": "rv-off"}), "Idempotency-Key", "r3")
	// a caller's message cannot take the id the HOST gives an activity
	b := runBody("rv-id", "hi")
	b["messages"] = []map[string]any{{"id": "act_run_x", "role": "user", "content": "hi"}}
	x.must(422, "POST", "/v1/agents/thinker/runs", "carol", b, "Idempotency-Key", "r4")
	// U+0000 in a definition is a 422 naming the field, not a database error
	bad := definition("edge", nil, nil)
	bad.Instructions = "help\x00me"
	st, out := x.call("POST", "/api/v1/agents", "alice", map[string]any{"name": "nul", "displayName": "n", "definition": bad})
	if st != 422 || !strings.Contains(fmt.Sprint(out), "U+0000") || !strings.Contains(fmt.Sprint(out), "instructions") {
		t.Errorf("%d %v", st, out)
	}
}

// Review 2 nit: a client that sends the whole conversation back (the activity message of an earlier run among it) is accepted; a fresh message may not take the HOST's id
func TestAnEchoedActivityMessageIsAcceptedAndAFreshActIdIsRefused(t *testing.T) {
	x := structuredEnv(t)
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{Text: `{"summary":"a","id":5}`}
	}
	x.publish("planner", structuredDefinition(agent.DeliverActivity, "constrained"))
	r := x.must(202, "POST", "/v1/agents/planner/runs", "carol", runBody("echo-thread", "plan it"), "Idempotency-Key", "e1")
	id := r["runId"].(string)
	x.drive()
	again := runBody("echo-thread", "and again")
	again["messages"] = []map[string]any{
		{"id": "u-" + hex.EncodeToString([]byte("plan it")), "role": "user", "content": "plan it"},
		{"id": "act_" + id, "role": "assistant", "content": `{"summary":"a","id":5}`, "kind": "activity", "activityType": "example/plan"},
		{"id": "u-again", "role": "user", "content": "and again"}}
	x.must(202, "POST", "/v1/agents/planner/runs", "carol", again, "Idempotency-Key", "e2")
	x.drive()
	fresh := runBody("echo-thread", "third")
	fresh["messages"] = []map[string]any{{"id": "act_forged", "role": "user", "content": "third"}}
	x.must(422, "POST", "/v1/agents/planner/runs", "carol", fresh, "Idempotency-Key", "e3")
}
