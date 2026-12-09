package integration

// D174 on real PostgreSQL: the reasoning a provider returned is sealed with a key of the tenant, kept in a column of its own that only the run
// loader reads, given back to the endpoint it came from and to no one else, and removed with the conversation.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/adapters/providers/openai"
	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/api"
	"idp-host/internal/cmiclient"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

type ds struct {
	*env
	srv *fakemodel.Server
	ps  model.ProviderSettings
	url string
}

// rsn is the marker of the reasoning of an answer to a user message.
func rsn(userText string) string { return "RSN[" + userText + "]" }

// perRun calls sum n times after the last user message (one call per step) and then answers; every answer carries a reasoning marked with that message.
func perRun(n int) fakemodel.Script {
	return func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if k := len(msgs); k > 0 && strings.HasPrefix(msgs[k-1].Content, "Budget:") {
			msgs = msgs[:k-1]
		}
		last, results := "", 0
		for _, m := range msgs {
			switch m.Role {
			case "user":
				last, results = m.Content, 0
			case "tool":
				results++
			}
		}
		for _, t := range tools {
			if (t == "sum" || strings.HasSuffix(t, "__sum")) && results < n {
				return fakemodel.Turn{Reasoning: rsn(last), ToolCalls: []fakemodel.Call{{Name: t, Args: `{"a":1,"b":2}`}}}
			}
		}
		return fakemodel.Turn{Reasoning: rsn(last), Text: "Done: " + last}
	}
}

func dsEffortTable() map[string]map[string]any {
	on := func(level string) map[string]any {
		return map[string]any{"thinking": map[string]any{"type": "enabled"}, "reasoning_effort": level}
	}
	return map[string]map[string]any{model.EffortOff: {"thinking": map[string]any{"type": "disabled"}}, model.EffortLow: on("low"), model.EffortMedium: on("high"), model.EffortHigh: on("high")}
}

// newDS adds the provider "ds" (the strict DeepSeek double) to an environment.
func newDS(t *testing.T, e *env, script fakemodel.Script) *ds {
	t.Helper()
	srv := fakemodel.New()
	srv.DeepSeek, srv.Script = true, script
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	d := &ds{env: e, srv: srv, url: hs.URL}
	d.ps = model.ProviderSettings{Models: []model.ModelSettings{{Match: "deepseek-*", Effort: dsEffortTable()}}, RoundTrip: true, ThinksByDefault: true, Endpoint: model.EndpointID("openai", hs.URL)}
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	p, err := openai.New(openai.Config{Name: "ds", BaseURL: hs.URL, HTTP: hc, UsageInStream: true, ReasoningRoundTrip: true, Settings: d.ps})
	if err != nil {
		t.Fatal(err)
	}
	fake, _ := e.harness.Providers.Get("fake")
	e.harness.Providers = model.NewRegistry(fake, p)
	e.harness.ProviderSettings = map[string]model.ProviderSettings{"ds": d.ps}
	e.host.OutputSettings = map[string]model.ProviderSettings{"ds": d.ps}
	e.host.Providers = []string{"fake", "ds"}
	return d
}

func (d *ds) agent(name, effort string, fallbacks ...agent.ModelRef) {
	d.t.Helper()
	def := definition("edge", []string{"sum", "echo"}, nil)
	def.Model = agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: effort, Fallbacks: fallbacks}
	d.publish(name, def)
}

func (d *ds) say(who, agentName, thread, text string) string {
	d.t.Helper()
	r := d.must(202, "POST", "/v1/agents/"+agentName+"/runs", who, runBody(thread, text), "Idempotency-Key", thread+"-"+text)
	d.drive()
	id := r["runId"].(string)
	if got := d.must(200, "GET", "/v1/runs/"+id, who, nil); got["status"] != run.StatusCompleted {
		d.t.Fatalf("%v %v", got["status"], got["failureMessage"])
	}
	return id
}

func (d *ds) bodies() []string { return d.srv.Bodies() }

func (d *ds) countState(where string, args ...any) int {
	var n int
	d.t.Helper()
	conn, err := pgx.Connect(context.Background(), d.ownerURL)
	if err != nil {
		d.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM thread_messages WHERE provider_state IS NOT NULL AND `+where, args...).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

// The headline on PostgreSQL, over two runs of one thread: what the first run's loader wrote sealed, the second run's loader opens, and the strict
// double refuses nothing. R1: nowhere a member, a caller or another agent can read is the reasoning, and in the database it is not plaintext.
func TestDeepSeekReasoningIsKeptSealedAndGivenBackAcrossRunsAndNeverShown(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(2))
	d.agent("thinker", model.EffortHigh)
	r1 := d.say("carol", "thinker", "ds-thr-1", "alpha question")
	r2 := d.say("carol", "thinker", "ds-thr-1", "beta follow up")
	if n := d.srv.Strict400s(); n != 0 {
		t.Fatalf("%d requests refused", n)
	}
	bs := d.bodies()
	last := bs[len(bs)-1]
	for _, want := range []string{rsn("alpha question"), rsn("beta follow up")} {
		if !strings.Contains(last, want) {
			t.Errorf("the last request does not give back %s", want)
		}
	}
	if strings.Contains(last, `"type":"disabled"`) {
		t.Error("the second run did not keep thinking")
	}
	// the strict double also checked the bytes: the reasoning that came back is what it emitted
	if n := d.countState(`thread_id = 'ds-thr-1'`); n != 6 {
		t.Errorf("%d messages kept their reasoning", n)
	}
	// R1: the API, the event streams, the run, A2A
	for _, run := range []string{r1, r2} {
		for _, path := range []string{"/v1/runs/" + run, "/v1/runs/" + run + "/events"} {
			_, raw := d.call("GET", path, "carol", nil)
			if b, _ := json.Marshal(raw); strings.Contains(string(b), "RSN[") {
				t.Errorf("the reasoning is in %s", path)
			}
		}
		_, events, _ := d.sse("GET", "/v1/runs/"+run+"/events", "carol", nil)
		if b, _ := json.Marshal(events); strings.Contains(string(b), "RSN[") {
			t.Error("the reasoning is in the event stream")
		}
	}
	_, msgs := d.call("GET", "/v1/threads/ds-thr-1/messages", "carol", nil)
	if b, _ := json.Marshal(msgs); strings.Contains(string(b), "RSN[") || !strings.Contains(string(b), "Done: alpha question") {
		t.Errorf("ListMessages: %s", b)
	}
	// the database: the message row and the sealed column hold no plaintext reasoning, and a tenant key seals it
	if d.scalar(`SELECT count(*)::text FROM thread_messages WHERE message::text LIKE '%RSN[%' OR position('\x52534e5b'::bytea in provider_state) > 0`) != "0" {
		t.Error("plaintext reasoning in the database")
	}
	if d.scalar(`SELECT count(DISTINCT state_endpoint)::text FROM thread_messages WHERE provider_state IS NOT NULL`) != "1" || d.scalar(`SELECT state_endpoint FROM thread_messages WHERE provider_state IS NOT NULL LIMIT 1`) != d.ps.Endpoint {
		t.Error("the endpoint is not recorded beside the state")
	}
	// the thread was never a gap: nothing was said about it
	for _, ev := range []string{r1, r2} {
		_, events, _ := d.sse("GET", "/v1/runs/"+ev+"/events", "carol", nil)
		for _, x := range events {
			if x["name"] == agui.CustomReasoningUnavailable {
				t.Error("a gap was reported")
			}
		}
	}
}

// A2A: a task's history and artifacts carry no reasoning.
func TestDeepSeekReasoningIsNotInA2A(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	m := map[string]any{"kind": "message", "role": "user", "messageId": "a2a-1", "contextId": "ds-a2a", "parts": []map[string]any{{"kind": "text", "text": "alpha question"}}}
	res := d.must(200, "POST", "/a2a/agents/thinker", "carol", map[string]any{"jsonrpc": "2.0", "id": "1", "method": "message/send", "params": map[string]any{"message": m}})
	d.drive()
	task := res["result"].(map[string]any)
	got := d.must(200, "POST", "/a2a/agents/thinker", "carol", map[string]any{"jsonrpc": "2.0", "id": "2", "method": "tasks/get", "params": map[string]any{"id": task["id"]}})
	if b, _ := json.Marshal(got); strings.Contains(string(b), "RSN[") || !strings.Contains(string(b), "Done: alpha question") {
		t.Errorf("%s", b)
	}
}

// R3: two threads never see each other's reasoning, and a sealed value moved to another message does not open (it is a gap, not a 400 and not a leak).
func TestR3TwoThreadsNeverSeeEachOthersReasoningAndASealedValueDoesNotMove(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	d.say("carol", "thinker", "thr-a", "alpha question")
	before := len(d.bodies())
	d.say("carol", "thinker", "thr-b", "beta question")
	for _, b := range d.bodies()[before:] {
		if strings.Contains(b, rsn("alpha question")) {
			t.Fatal("thread B was sent the reasoning of thread A")
		}
	}
	// move A's sealed state onto B's first assistant message: it must not open (the thread and message are bound into it)
	d.exec(`UPDATE thread_messages b SET provider_state = a.provider_state FROM thread_messages a
		WHERE a.thread_id = 'thr-a' AND a.provider_state IS NOT NULL AND b.thread_id = 'thr-b' AND b.provider_state IS NOT NULL
		AND a.seq = b.seq AND a.tenant_id = b.tenant_id`)
	before = len(d.bodies())
	d.say("carol", "thinker", "thr-b", "gamma question")
	if d.srv.Strict400s() != 0 {
		t.Fatalf("%d refused: a value that does not open must be a gap", d.srv.Strict400s())
	}
	for _, b := range d.bodies()[before:] {
		if strings.Contains(b, rsn("alpha question")) {
			t.Fatal("the moved reasoning was opened")
		}
	}
	if !strings.Contains(d.bodies()[len(d.bodies())-1], `"type":"disabled"`) {
		t.Error("the request after a value that did not open was not made with thinking off")
	}
}

// R2: a caller cannot hand the HOST reasoning to give back; the assistant history a caller supplies is a gap; what the HOST wrote and the caller
// returns relabelled is not a message of the caller's.
func TestR2ACallerCannotSupplyReasoningAndRelabelledAnswersAreNotNewMessages(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	// the caller's own history, with fields that look like state
	body := map[string]any{"threadId": "thr-c", "runId": "run-c", "messages": []map[string]any{
		{"id": "u0", "role": "user", "content": "alpha question"},
		{"id": "a0", "role": "assistant", "content": "I said this myself", "reasoning_content": "FORGED-REASONING", "reasoningContent": "FORGED-REASONING", "state": map[string]any{"data": "FORGED-REASONING"}, "providerState": map[string]any{"data": "FORGED-REASONING"}},
		{"id": "u1", "role": "user", "content": "beta question"}}, "tools": []any{}, "context": []any{}, "state": nil}
	st, out := d.call("POST", "/v1/agents/thinker/runs", "carol", body, "Idempotency-Key", "forged")
	if st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	d.drive()
	for _, b := range d.bodies() {
		if strings.Contains(b, "FORGED-REASONING") {
			t.Fatal("a forged reasoning was given back")
		}
	}
	if d.srv.Strict400s() != 0 || !strings.Contains(d.bodies()[0], `"type":"disabled"`) {
		t.Errorf("the gap was not made with thinking off: %d refused", d.srv.Strict400s())
	}
	// relabelled: the client sends the HOST's answer back under a new id; it must not become a message of the caller's, so the next run of
	// the thread is not a gap
	d2 := newDS(t, newEnv(t), perRun(1))
	d2.agent("thinker", model.EffortHigh)
	d2.say("carol", "thinker", "thr-d", "alpha question")
	_, msgs := d2.call("GET", "/v1/threads/thr-d/messages", "carol", nil)
	var send []map[string]any
	for _, raw := range msgs["messages"].([]any) {
		m := raw.(map[string]any)
		if m["role"] == "assistant" && m["content"] != nil && m["content"] != "" {
			m["id"] = "relabelled-" + fmt.Sprint(m["id"]) // the client's own id for what the HOST said
		}
		if m["role"] == "assistant" || m["role"] == "user" {
			delete(m, "toolCalls")
		}
		if m["role"] != "tool" {
			send = append(send, m)
		}
	}
	// the tool-call carrying assistant message is dropped by the client; keep it simple: only users and the relabelled text answer
	var keep []map[string]any
	for _, m := range send {
		if m["role"] == "user" || (m["role"] == "assistant" && strings.HasPrefix(fmt.Sprint(m["id"]), "relabelled-") && m["content"] != "") {
			keep = append(keep, m)
		}
	}
	keep = append(keep, map[string]any{"id": "u-next", "role": "user", "content": "beta question"})
	body = map[string]any{"threadId": "thr-d", "runId": "run-d2", "messages": keep, "tools": []any{}, "context": []any{}}
	if st, out := d2.call("POST", "/v1/agents/thinker/runs", "carol", body, "Idempotency-Key", "relabel"); st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	d2.drive()
	if n := d2.scalar(`SELECT count(*)::text FROM thread_messages WHERE thread_id = 'thr-d' AND message->>'role' = 'assistant' AND run_id IS NULL`); n != "0" {
		t.Errorf("%s assistant messages of the caller's were added for what the HOST had said", n)
	}
	if d2.srv.Strict400s() != 0 || strings.Contains(d2.bodies()[len(d2.bodies())-1], `"type":"disabled"`) {
		t.Errorf("a relabelled answer made the thread a gap")
	}
}

// R6: deleting the conversation and erasing the subject remove the sealed column with the rows.
func TestR6DeletionAndErasureRemoveTheReasoning(t *testing.T) {
	x := newEraseEnv(t)
	d := newDS(t, x.env, perRun(1))
	d.agent("thinker", model.EffortHigh)
	d.say("carol", "thinker", "del-1", "alpha question")
	d.say("carol", "thinker", "era-1", "beta question")
	if d.countState(`thread_id IN ('del-1', 'era-1')`) == 0 {
		t.Fatal("nothing was kept")
	}
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "del-1"); err != nil {
		t.Fatal(err)
	}
	if n := d.countState(`thread_id = 'del-1'`); n != 0 {
		t.Errorf("%d sealed values survive the deletion of the conversation", n)
	}
	if d.countState(`thread_id = 'era-1'`) == 0 {
		t.Fatal("the other conversation lost its state")
	}
	st, er := x.erase("eve", "carol", "k-rsn")
	if st != 201 {
		t.Fatalf("%d %v", st, er)
	}
	x.call("POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "frank", nil)
	x.sweepAll()
	if _, got := x.call("GET", "/api/v1/erasures/"+er["erasureId"].(string), "eve", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if n := d.countState(`true`); n != 0 {
		t.Errorf("%d sealed values survive the erasure of the subject", n)
	}
	if d.scalar(`SELECT count(*)::text FROM thread_messages WHERE thread_id IN ('del-1', 'era-1')`) != "0" {
		t.Error("messages survive")
	}
}

// The operator's purge, by tenant and by endpoint: the sealed state goes, the messages stay, and the thread has a gap from then on.
func TestThePurgeClearsTheSealedReasoningByTenantOrEndpoint(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	d.say("carol", "thinker", "pg-1", "alpha question")
	ctx := context.Background()
	if _, err := postgres.PurgeProviderState(ctx, e.ownerURL, "", ""); err == nil {
		t.Error("a purge that names nothing was accepted")
	}
	for _, bad := range []string{"api.deepseek.com", "openai|api deepseek.com", "nonsense"} {
		if _, err := postgres.PurgeProviderState(ctx, e.ownerURL, "", bad); err == nil {
			t.Errorf("the endpoint %q was accepted", bad)
		}
	}
	if res, err := postgres.PurgeProviderState(ctx, e.ownerURL, "", "openai|https://elsewhere.test"); err != nil || res.Messages != 0 {
		t.Errorf("another endpoint: %+v %v", res, err)
	}
	if res, err := postgres.PurgeProviderState(ctx, e.ownerURL, e.tenantB, ""); err != nil || res.Messages != 0 {
		t.Errorf("another tenant: %+v %v", res, err)
	}
	// the endpoint as the operator has it: the URL of the provider, in any case
	res, err := postgres.PurgeProviderState(ctx, e.ownerURL, e.tenantA, strings.ToUpper(d.url)+"/")
	if err != nil || res.Messages != 2 || res.ByEndpoint[d.ps.Endpoint] != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if d.countState(`true`) != 0 || d.scalar(`SELECT count(*)::text FROM thread_messages WHERE thread_id = 'pg-1'`) != "4" {
		t.Error("the purge removed more than the state, or less")
	}
	d.say("carol", "thinker", "pg-1", "beta question")
	if d.srv.Strict400s() != 0 || !strings.Contains(d.bodies()[len(d.bodies())-2], `"type":"disabled"`) {
		t.Errorf("after the purge the thread is a gap and thinks off: %d", d.srv.Strict400s())
	}
	// everything of every tenant by endpoint alone
	if _, err := postgres.PurgeProviderState(ctx, e.ownerURL, "", d.ps.Endpoint); err != nil {
		t.Error(err)
	}
}

// Review nit 6: the flag that a thread was told of its gap and the event that tells it are one transaction: neither without the other.
func TestTheGapFlagAndItsEventAreWrittenInOneTransaction(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	e.must(202, "POST", "/v1/agents/thinker/runs", "carol", runBody("gap-1", "alpha question"), "Idempotency-Key", "gap-1")
	cl, err := e.store.Claim(context.Background(), "w-gap", time.Minute)
	if err != nil || cl == nil {
		t.Fatalf("%v %v", cl, err)
	}
	ctx := context.Background()
	bad := agui.Custom(agui.CustomReasoningUnavailable, map[string]any{"reason": make(chan int)}) // an event that cannot be written
	if first, err := e.store.NoteReasoningGap(ctx, cl, bad); err == nil || first {
		t.Fatalf("%v %v", first, err)
	}
	if e.scalar(`SELECT reasoning_gap_noted::text FROM threads WHERE id = 'gap-1'`) != "false" {
		t.Error("the flag was set although its event was not written")
	}
	good := agui.Custom(agui.CustomReasoningUnavailable, map[string]any{"reason": "no_state"})
	if first, err := e.store.NoteReasoningGap(ctx, cl, good); err != nil || !first {
		t.Fatalf("%v %v", first, err)
	}
	if first, err := e.store.NoteReasoningGap(ctx, cl, good); err != nil || first {
		t.Fatalf("the second time: %v %v", first, err)
	}
	if n := e.scalar(`SELECT count(*)::text FROM run_events WHERE payload->>'name' = 'idp.host/reasoning.unavailable'`); n != "1" {
		t.Errorf("%s events", n)
	}
}

// Review nit 11: the startup lists the current releases that the configuration no longer lets have their tools.
func TestTheStartupListsTheReleasesThatLostTheirTools(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	d.agent("quiet", model.EffortOff)
	check := func(doc *agent.Document) error {
		return model.CheckThinking(map[string]model.ProviderSettings{"ds": d.ps}, doc)
	}
	if got, err := e.store.ReleasesFailing(context.Background(), check); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	moved := d.ps
	moved.RoundTrip = false
	check = func(doc *agent.Document) error {
		return model.CheckThinking(map[string]model.ProviderSettings{"ds": moved}, doc)
	}
	got, err := e.store.ReleasesFailing(context.Background(), check)
	if err != nil || len(got) != 1 || !strings.Contains(got[0], "thinker") || !strings.Contains(got[0], "ds/deepseek-flash") {
		t.Fatalf("%v %v", got, err)
	}
}

// The tenant's policy reasoningReplay off makes its threads gaps, and says so once per thread, across runs.
func TestTheTenantsPolicyCanTurnTheReplayOffAndTheGapIsSaidOncePerThread(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	d.must(422, "PUT", "/api/v1/policy", "alice", map[string]any{"maxConcurrentRuns": 5, "reasoningReplay": "maybe"})
	d.must(200, "PUT", "/api/v1/policy", "alice", map[string]any{"maxConcurrentRuns": 5, "reasoningReplay": "off"})
	var unavailable int
	for _, text := range []string{"alpha question", "beta question"} {
		id := d.say("carol", "thinker", "pol-1", text)
		_, events, _ := d.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
		for _, ev := range events {
			if ev["name"] == agui.CustomReasoningUnavailable {
				unavailable++
				if v, _ := ev["value"].(map[string]any); v["reason"] != "replay_off" {
					t.Errorf("%v", v)
				}
			}
		}
	}
	if unavailable != 1 {
		t.Errorf("said %d times", unavailable)
	}
	if d.countState(`true`) != 0 {
		t.Error("reasoning was kept although the replay is off")
	}
	if d.srv.Strict400s() != 0 {
		t.Errorf("%d refused", d.srv.Strict400s())
	}
	d.must(200, "PUT", "/api/v1/policy", "alice", map[string]any{"maxConcurrentRuns": 5})
}

// R10 on the API: the release is refused at compile (and at activation) when a candidate thinks and cannot give its reasoning back.
func TestR10AToolsReleaseWithANonRoundTripCandidateIsRefusedAtCompileAndActivation(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	def := definition("edge", []string{"sum"}, nil)
	def.Model = agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: model.EffortHigh, Fallbacks: []agent.ModelRef{{Provider: "fake", Model: "fake-1"}}}
	d.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "mixed", "displayName": "mixed", "definition": def})
	st, out := d.call("POST", "/api/v1/agents/mixed/releases", "alice", nil)
	if st != 422 || !strings.Contains(fmt.Sprint(out), "fake/fake-1") || !strings.Contains(fmt.Sprint(out), "reasoningRoundTrip") {
		t.Fatalf("%d %v", st, out)
	}
	// effort off: nothing thinks, the fallback is admissible; no effort at all: the DeepSeek candidate thinks by default and may have tools,
	// the local one does not think by default
	def.Model.Effort = model.EffortOff
	d.must(200, "PATCH", "/api/v1/agents/mixed", "alice", map[string]any{"definition": def})
	d.must(201, "POST", "/api/v1/agents/mixed/releases", "alice", nil)
	def.Model.Effort = ""
	d.must(200, "PATCH", "/api/v1/agents/mixed", "alice", map[string]any{"definition": def})
	rel := d.must(201, "POST", "/api/v1/agents/mixed/releases", "alice", nil)
	// activation: the configuration moved (the provider no longer gives its reasoning back) after the release was compiled
	moved := d.ps
	moved.RoundTrip = false
	e.host.OutputSettings = map[string]model.ProviderSettings{"ds": moved}
	st, out = d.call("POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/approve", "bob", nil)
	if st != 422 || !strings.Contains(fmt.Sprint(out), "ds/deepseek-flash") {
		t.Errorf("activation: %d %v", st, out)
	}
	// frontend tools are not offered to such an agent at run time either
	e.host.OutputSettings = map[string]model.ProviderSettings{"ds": d.ps}
	d.agent("ok", model.EffortHigh)
	e.host.OutputSettings = map[string]model.ProviderSettings{"ds": moved}
	st, _ = d.call("POST", "/v1/agents/ok/runs", "carol", map[string]any{"threadId": "ft", "runId": "ft", "messages": []map[string]any{{"id": "u", "role": "user", "content": "x"}},
		"tools": []map[string]any{{"name": "ui_tool", "description": "d", "parameters": map[string]any{"type": "object"}}}, "context": []any{}}, "Idempotency-Key", "ft")
	if st != 422 {
		t.Errorf("frontend tools to an agent that thinks where nothing is given back: %d", st)
	}
}

// R7: a context package above the ceiling is withheld from a run on DeepSeek, which is outside the enterprise (external: true is the default).
func TestR7AConfidentialPackageIsWithheldFromARunOnDeepSeek(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	items := `[{"kind":"knowledge","id":"k1","source":"ops-handbook","trust":"authoritative","ref":"h#1","title":"Open","excerpt":"BODY-OPEN","observedAt":"2026-11-01T00:00:00Z","sensitivity":"internal","tokens":3},
	{"kind":"knowledge","id":"k2","source":"ops-handbook","trust":"authoritative","ref":"h#2","title":"Deal","excerpt":"BODY-DEAL","observedAt":"2026-11-01T00:00:00Z","sensitivity":"confidential","tokens":3}]`
	cmi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"packageId":"pkg_ds","digest":"sha256:`+strings.Repeat("ab", 32)+`","package":{"items":`+items+`,"budget":{"usedTokens":6}}}`)
	}))
	defer cmi.Close()
	client := &cmiclient.Client{Endpoint: cmi.URL, HTTP: cmi.Client()}
	e.host.CMI, e.host.CMIKey = client, "cmi-reader-key"
	e.harness.CMI, e.harness.CMIKey = client, "cmi-reader-key"
	e.host.Files = api.FilePolicy{Local: map[string]bool{"fake": true}} // only the local model is the enterprise's own: DeepSeek is not
	def := definition("edge", []string{"sum"}, nil)
	def.Model = agent.ModelProfile{Provider: "ds", Model: "deepseek-flash", Effort: model.EffortHigh}
	def.Context = agent.ContextPolicy{CMI: true}
	d.publish("guarded", def)
	d.say("carol", "guarded", "r7", "what is the deal?")
	var sent string
	for _, b := range d.bodies() {
		sent += b
	}
	if strings.Contains(sent, "BODY-DEAL") || !strings.Contains(sent, "BODY-OPEN") {
		t.Errorf("the confidential entry reached DeepSeek, or the open one did not")
	}
}

// Review nit 7: rows stored by the builds before D191 have the host alone as their endpoint; the purge can still name them.
func TestThePurgeAcceptsTheLegacyHostOnlyEndpoint(t *testing.T) {
	e := newEnv(t)
	d := newDS(t, e, perRun(1))
	d.agent("thinker", model.EffortHigh)
	d.say("carol", "thinker", "lg-1", "alpha question")
	host := strings.TrimPrefix(d.url, "http://")
	d.exec(`UPDATE thread_messages SET state_endpoint = $1 WHERE provider_state IS NOT NULL`, "openai|"+host)
	res, err := postgres.PurgeProviderState(context.Background(), e.ownerURL, "", "OpenAI|"+strings.ToUpper(host))
	if err != nil || res.Messages != 2 || res.ByEndpoint["openai|"+host] != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if d.countState(`true`) != 0 {
		t.Error("state survives")
	}
}
