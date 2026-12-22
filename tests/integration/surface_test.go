package integration

// The surface result handler on real PostgreSQL (ADR-0001 D297 onward): what is stored, what a later turn sends a model, the message ids, evaluation
// runs and the refusals of the HTTP API.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

const surfaceTool = "fin__shipment_profit"

var surfaceValues = []string{"918273645", "807162534", "111111111", "12.100012", "S-QX7731", "ZZQ-KVW", "116726355", "1035000000"}

const surfaceAnswer = `{"components":[{"id":"root","component":"Column","children":["rev","cost","profit","margin","required","gap","table"]},` +
	`{"id":"cost","component":"MoneyMetric","label":"成本","value":{"@path":"/costCents"}},{"id":"profit","component":"MoneyMetric","label":"毛利","value":{"@path":"/profitCents"}},` +
	`{"id":"margin","component":"MarginMetric","label":"毛利率","value":{"@path":"/marginPct"}},{"id":"required","component":"MoneyMetric","label":"目标收入","value":{"@path":"/requiredRevenueCents"}},` +
	`{"id":"gap","component":"MoneyMetric","label":"差额","value":{"@path":"/gapCents"}},{"id":"rev","component":"MoneyMetric","label":"收入","value":{"@path":"/revenueCents"}},` +
	`{"id":"table","component":"ShipmentTable","label":"运单","rows":{"@path":"/shipments"},"filter":"all"}],"dataRequests":[]}`

func surfaceRelease(gateway string) agent.Definition {
	return agent.Definition{Instructions: "Show the profit.", Model: agent.ModelProfile{Provider: "fake", Model: "fake-1"}, Tools: agent.ToolPolicy{Gateway: gateway},
		Output: &agent.Output{Format: "json", Delivery: agent.DeliverActivity, Surface: &agent.Surface{Catalog: "https://idp.xyz/eii/catalogs/profit-lab/v2", Spec: "profit-lab",
			Currency: "CNY", Sources: map[string]agent.SurfaceSource{"shipment_profit": {Tool: surfaceTool}}}}}
}

func surfaceEnv(t *testing.T) *eenv {
	x := newEraseEnv(t)
	tool := fakemcp.ShipmentProfit(surfaceTool, map[string]any{"revenueCents": 918273645, "costCents": 807162534, "profitCents": 111111111, "marginPct": 12.100012,
		"targetPct": 22, "requiredRevenueCents": 1035000000, "gapCents": 116726355,
		"shipments": []any{map[string]any{"id": "S-QX7731", "route": "ZZQ-KVW", "revenueCents": 918273645, "costCents": 807162534}}})
	x.mcpDeleg.Tools = append(x.mcpDeleg.Tools, tool)
	x.harness.Gateways["delegated"].DataTools = []string{surfaceTool}
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn { return fakemodel.Turn{Text: surfaceAnswer} }
	return x
}

func valuesIn(s string) []string {
	var out []string
	for _, v := range surfaceValues {
		if strings.Contains(s, v) {
			out = append(out, v)
		}
	}
	return out
}

func surfaceID(tenant, runID string) string {
	sum := sha256.Sum256([]byte(tenant + "\x00" + runID))
	return "eii_" + hex.EncodeToString(sum[:])[:32]
}

func (x *eenv) surfaceRun(agentName, thread, runID, key string) string {
	x.t.Helper()
	b := runBody(thread, "show the profit "+key)
	if runID != "" {
		b["runId"] = runID
	}
	r := x.must(202, "POST", "/v1/agents/"+agentName+"/runs", "carol", b, "Idempotency-Key", key)
	x.drive()
	id := r["runId"].(string)
	if got := x.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusCompleted {
		x.t.Fatalf("%v %v %v", got["status"], got["failureCode"], got["failureMessage"])
	}
	return id
}

func (x *eenv) snapshotsOf(runID string) []map[string]any {
	x.t.Helper()
	_, evs, _ := x.sse("GET", "/v1/runs/"+runID+"/events", "carol", nil)
	return eventsOfType(evs, agui.EventActivitySnapshot)
}

func TestASurfaceRunOnPostgresKeepsTheDataOutOfTheThread(t *testing.T) {
	x := surfaceEnv(t)
	x.publish("profit", surfaceRelease("delegated"))
	id := x.surfaceRun("profit", "s-thread", "", "s-1")
	acts := x.snapshotsOf(id)
	raw, _ := json.Marshal(acts)
	if len(acts) != 1 || acts[0]["activityType"] != "a2ui-surface" || acts[0]["messageId"] != surfaceID(x.tenantA, id) || len(valuesIn(string(raw))) != len(surfaceValues) {
		t.Fatalf("%s", raw)
	}
	content, _ := acts[0]["content"].(map[string]any)
	if len(content) != 3 || content["currency"] != "CNY" || fmt.Sprint(content["minorDigits"]) != "2" {
		t.Errorf("content %s", raw)
	}
	calls := x.mcpDeleg.Calls()
	if len(calls) != 1 || calls[0].Bearer != "delegated:"+x.tokens["carol"] {
		t.Errorf("the fetch was not made with the member's delegated credential: %+v", calls)
	}
	msgs, _ := x.store.ListMessages(context.Background(), x.tenantA, "carol", "s-thread")
	if len(msgs) != 2 || msgs[1].ID != "act_"+id || msgs[1].Kind != agui.KindActivity || msgs[1].ActivityType != "a2ui-surface" {
		t.Errorf("thread %+v", msgs)
	}
	rest, _ := json.Marshal(x.must(200, "GET", "/v1/threads/s-thread/messages", "carol", nil))
	stored := x.scalar(`SELECT coalesce(string_agg(message::text, ' '), '') FROM thread_messages WHERE thread_id = 's-thread'`)
	if got := valuesIn(string(rest) + stored); got != nil {
		t.Errorf("data in the thread: %v", got)
	}
	if got := valuesIn(x.scalar(`SELECT coalesce(string_agg(payload::text, ' '), '') FROM run_events WHERE run_id = $1 AND type <> 'ACTIVITY_SNAPSHOT'`, id)); got != nil {
		t.Errorf("data in another event: %v", got)
	}
	// S1, a later turn of the same thread
	x.surfaceRun("profit", "s-thread", "", "s-2")
	bodies := x.model.Bodies()
	if len(bodies) != 2 {
		t.Fatalf("%d model requests", len(bodies))
	}
	for i, b := range bodies {
		if got := valuesIn(b); got != nil || strings.Contains(b, surfaceTool) || strings.Contains(b, `"tools"`) {
			t.Errorf("request %d: %v %s", i, got, b)
		}
	}
}

// S7: the thread belongs to one agent; a later release of it without an output reads the thread, not the run events.
func TestNothingReadsASurfaceSnapshotBackIntoAModel(t *testing.T) {
	x := surfaceEnv(t)
	x.publish("profit", surfaceRelease("delegated"))
	x.surfaceRun("profit", "s7-thread", "", "s7-1")
	plain := agent.Definition{Instructions: "Talk.", Model: agent.ModelProfile{Provider: "fake", Model: "fake-1"}}
	x.must(200, "PATCH", "/api/v1/agents/profit", "alice", map[string]any{"definition": plain})
	rel := x.must(201, "POST", "/api/v1/agents/profit/releases", "alice", nil)
	x.must(200, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/approve", "bob", nil)
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn { return fakemodel.Turn{Text: "fine"} }
	x.surfaceRun("profit", "s7-thread", "", "s7-2")
	bodies := x.model.Bodies()
	last := bodies[len(bodies)-1]
	if !strings.Contains(last, "/revenueCents") {
		t.Fatalf("the later turn did not send the thread: %s", last)
	}
	if got := valuesIn(last); got != nil {
		t.Errorf("data reached the model: %v", got)
	}
}

// D312: the API refuses a release whose currency EII's table does not have.
func TestASurfaceReleaseWithACurrencyOutsideTheTableIsRefusedByTheAPI(t *testing.T) {
	x := surfaceEnv(t)
	def := surfaceRelease("delegated")
	def.Output.Surface.Currency = "HUF"
	st, out := x.call("POST", "/api/v1/agents", "alice", map[string]any{"name": "profit", "displayName": "p", "definition": def})
	if raw, _ := json.Marshal(out); st != 422 || !strings.Contains(string(raw), "output.surface.currency HUF is not supported for this spec") {
		t.Errorf("%d %s", st, raw)
	}
}

// S15
func TestACallerChosenRunIdNeitherCollidesNorBlocksTheSurface(t *testing.T) {
	x := surfaceEnv(t)
	x.publish("profit", surfaceRelease("delegated"))
	const h = "0123456789abcdef0123456789abcdef"
	// a caller cannot take the id a surface event carries
	bad := runBody("s15-thread", "hi")
	bad["messages"] = []map[string]any{{"id": surfaceID(x.tenantA, "run_"+h), "role": "user", "content": "hi"}}
	x.must(422, "POST", "/v1/agents/profit/runs", "carol", bad, "Idempotency-Key", "s15-0")
	seen := map[string]string{}
	for i, runID := range []string{"run_" + h, "ws_" + h, "x.y:z-1"} {
		x.surfaceRun("profit", "s15-thread", runID, "s15-"+string(rune('a'+i)))
		acts := x.snapshotsOf(runID)
		if len(acts) != 1 {
			t.Fatalf("%s: %d snapshots", runID, len(acts))
		}
		sid := acts[0]["messageId"].(string)
		if sid != surfaceID(x.tenantA, runID) {
			t.Errorf("%s: %s", runID, sid)
		}
		if other, dup := seen[sid]; dup {
			t.Errorf("%s and %s share %s", other, runID, sid)
		}
		seen[sid] = runID
	}
}

// S17: an evaluation run is the evaluator's, not a member's: no credential is delegated and nothing is fetched.
func TestAnEvaluationRunOfASurfaceReleaseFetchesNothing(t *testing.T) {
	x := surfaceEnv(t)
	def := surfaceRelease("delegated")
	def.Evaluation = agent.Evaluation{Required: true, Cases: []agent.EvalCase{{Name: "graph", Input: "show", Expect: agent.Expectation{Contains: []string{"/revenueCents"}}}}}
	x.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "profit", "displayName": "p", "definition": def})
	rel := x.must(201, "POST", "/api/v1/agents/profit/releases", "alice", nil)
	ev := x.must(202, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/evaluate", "alice", nil)
	if n := x.count(`SELECT count(*) FROM runs WHERE purpose = 'evaluation' AND credential IS NOT NULL`); n != 0 {
		t.Errorf("%d evaluation runs hold a delegated credential", n)
	}
	x.drive()
	got := x.must(200, "GET", "/api/v1/evaluations/"+ev["evaluationId"].(string), "alice", nil)
	if got["status"] != "PASSED" {
		t.Fatalf("%v", got)
	}
	if x.mcpDeleg.Lists() != 0 || len(x.mcpDeleg.Calls()) != 0 {
		t.Errorf("the gateway was asked: %d lists %d calls", x.mcpDeleg.Lists(), len(x.mcpDeleg.Calls()))
	}
	id := got["results"].([]any)[0].(map[string]any)["runId"].(string)
	_, evs, _ := x.sse("GET", "/v1/runs/"+id+"/events", "alice", nil)
	checked := 0
	for _, e := range eventsOfType(evs, agui.EventCustom) {
		if e["name"] == "idp.host/surface.checked" {
			checked++
		}
	}
	if checked != 1 || len(eventsOfType(evs, agui.EventActivitySnapshot)) != 0 {
		t.Errorf("%d checked, %v", checked, eventsOfType(evs, agui.EventActivitySnapshot))
	}
}

// S11: the refusals of structured output hold for a surface release.
func TestASurfaceAgentRefusesFrontendToolsCallerExecutionA2AAndDelegation(t *testing.T) {
	x := surfaceEnv(t)
	x.publish("profit", surfaceRelease("delegated"))
	b := runBody("s11-thread", "show")
	b["tools"] = []map[string]any{{"name": "t", "description": "d", "parameters": map[string]any{"type": "object"}}}
	x.must(422, "POST", "/v1/agents/profit/runs", "carol", b, "Idempotency-Key", "s11-1")
	b = runBody("s11-thread", "show")
	b["forwardedProps"] = map[string]any{"idp.host/toolExecution": "caller"}
	x.must(422, "POST", "/v1/agents/profit/runs", "carol", b, "Idempotency-Key", "s11-2")
	msg := map[string]any{"kind": "message", "role": "user", "messageId": "a2a-surface", "contextId": "s11-a2a", "parts": []map[string]any{{"kind": "text", "text": "show"}}}
	res := x.must(200, "POST", "/a2a/agents/profit", "carol", map[string]any{"jsonrpc": "2.0", "id": "1", "method": "message/send", "params": map[string]any{"message": msg}})
	if res["error"] == nil {
		t.Errorf("a surface over A2A: %v", res)
	}
	parent := definition("edge", []string{"sum"}, nil)
	parent.Subagents = []agent.SubagentRef{{Name: "profit", Description: "shows"}}
	x.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "parent", "displayName": "p", "definition": parent})
	if st, out := x.call("POST", "/api/v1/agents/parent/releases", "alice", nil); st != 409 {
		t.Errorf("a surface sub-agent: %d %v", st, out)
	}
}
