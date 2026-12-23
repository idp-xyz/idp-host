package integration

// Kind openai-responses on real PostgreSQL (ADR-0001 D331 to D333): an effort beside tools is accepted wherever the rule is enforced, by the capability of
// every candidate; and what the provider reasoned is in the memory of a claim and in no table.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
)

type gpt struct {
	*env
	srv *fakemodel.Server
	ps  model.ProviderSettings
}

func newGPT(t *testing.T, e *env, script fakemodel.Script) *gpt {
	t.Helper()
	srv := fakemodel.New()
	srv.Script = script
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	g := &gpt{env: e, srv: srv, ps: model.ResponsesSettings(model.ProviderSettings{})}
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	p, err := openairesponses.New(openairesponses.Config{Name: "gpt", BaseURL: hs.URL + "/v1", HTTP: hc, Settings: g.ps})
	if err != nil {
		t.Fatal(err)
	}
	fake, _ := e.harness.Providers.Get("fake")
	e.harness.Providers = model.NewRegistry(fake, p)
	e.host.Providers = []string{"fake", "gpt"}
	g.configured(g.ps)
	return g
}

// configured is a configuration that says ps of the provider, as a restart with it would read it.
func (g *gpt) configured(ps model.ProviderSettings) {
	g.harness.ProviderSettings = map[string]model.ProviderSettings{"gpt": ps}
	g.host.OutputSettings = map[string]model.ProviderSettings{"gpt": ps}
}

func gptDefinition(effort string, fallbacks ...agent.ModelRef) agent.Definition {
	def := definition("edge", []string{"sum", "echo"}, nil)
	def.Model = agent.ModelProfile{Provider: "gpt", Model: "gpt-5.5", Effort: effort, Fallbacks: fallbacks}
	return def
}

// everyColumn is every table of the schema whose rows hold the text, whatever the column.
func (e *env) everyColumn(text string) (found []string) {
	e.t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), `SELECT format('%I.%I', schemaname, tablename) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema')`)
	if err != nil {
		e.t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(tables) == 0 {
		e.t.Fatalf("%v: %d tables", err, len(tables))
	}
	for _, table := range tables {
		var n int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` x WHERE x::text LIKE '%' || $1 || '%' OR x::text LIKE '%' || encode(convert_to($1, 'UTF8'), 'hex') || '%'`, text).Scan(&n); err != nil {
			e.t.Fatal(err)
		}
		if n > 0 {
			found = append(found, table)
		}
	}
	return found
}

// The headline: a release with tools and effort high is compiled, approved and run; each step gives back what was reasoned before it in the claim; and no
// table, event, message or answer of the API holds any of it. A second run of the thread starts without.
func TestAResponsesReleaseThinksWithToolsAndItsReasoningIsInNoTable(t *testing.T) {
	e := newEnv(t)
	g := newGPT(t, e, perRun(2))
	g.publish("thinker", gptDefinition(model.EffortHigh))
	var ids []string
	for i, text := range []string{"alpha question", "beta follow up"} {
		id := g.ask("thinker", "gpt-thr-1", fmt.Sprintf("gpt-%d", i), text)
		g.drive()
		if got := g.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != "COMPLETED" {
			t.Fatalf("%v %v", got["status"], got["failureMessage"])
		}
		ids = append(ids, id)
	}
	if got := fmt.Sprint(g.srv.ItemsBack()); got != "[0 1 2 0 1 2]" || g.srv.Strict400s() != 0 {
		t.Errorf("items given back per request: %s (each claim's own), %d refused", got, g.srv.Strict400s())
	}
	for _, raw := range g.srv.Bodies() {
		if !strings.Contains(raw, `"effort":"high"`) || !strings.Contains(raw, `"store":false`) || !strings.Contains(raw, `"tools"`) {
			t.Errorf("%.300s", raw)
		}
	}
	for _, id := range ids {
		_, events, _ := g.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
		if b, _ := json.Marshal(events); strings.Contains(string(b), "gAAAA") || strings.Contains(string(b), agui.CustomReasoningToolsWithheld) {
			t.Error("the event stream")
		}
	}
	for _, item := range g.srv.EncryptedItems() {
		if where := g.everyColumn(item[:64]); len(where) != 0 {
			t.Errorf("encrypted reasoning is in %v", where)
		}
	}
	if where := g.everyColumn("alpha question"); len(where) == 0 {
		t.Error("the search finds nothing at all")
	}
	if n := g.scalar(`SELECT count(*)::text FROM thread_messages WHERE provider_state IS NOT NULL`); n != "0" {
		t.Errorf("%s messages have provider state", n)
	}
}

// D333: the rule at the compile, at the activation, at the creation of a run and in the startup's list, by the capability of every candidate.
func TestTheRuleOfThinkingBesideToolsIsByCapabilityEverywhere(t *testing.T) {
	e := newEnv(t)
	g := newGPT(t, e, perRun(1))
	// compile: a candidate that cannot is refused and named; the words say what a provider can do
	g.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "mixed", "displayName": "mixed", "definition": gptDefinition(model.EffortLow, agent.ModelRef{Provider: "fake", Model: "fake-1"})})
	st, out := g.call("POST", "/api/v1/agents/mixed/releases", "alice", nil)
	if msg := fmt.Sprint(out); st != 422 || !strings.Contains(msg, "fake/fake-1") || strings.Contains(msg, "gpt/gpt-5.5") || !strings.Contains(msg, "cannot think in a request that carries tools") {
		t.Errorf("compile, mixed: %d %v", st, out)
	}
	g.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "alone", "displayName": "alone", "definition": gptDefinition(model.EffortLow)})
	rel := g.must(201, "POST", "/api/v1/agents/alone/releases", "alice", nil)["releaseId"].(string)

	// activation, with a configuration in which the provider lost the capability (its kind was changed)
	lost := g.ps
	lost.ThinksFreely = false
	g.configured(lost)
	if st, out := g.call("POST", "/api/v1/releases/"+rel+"/approve", "bob", nil); st != 422 || !strings.Contains(fmt.Sprint(out), "gpt/gpt-5.5") {
		t.Errorf("activation without the capability: %d %v", st, out)
	}
	g.configured(g.ps)
	g.must(200, "POST", "/api/v1/releases/"+rel+"/approve", "bob", nil)
	g.must(200, "POST", "/api/v1/agents/alone/set-current", "alice", map[string]any{"releaseId": rel})

	// the creation of a run that brings its own tools, or whose caller executes the tools
	create := func(thread string, frontend bool) (int, map[string]any) {
		body := map[string]any{"threadId": thread, "runId": thread, "messages": []map[string]any{{"id": "u", "role": "user", "content": "x"}}, "context": []any{}, "tools": []any{}}
		if frontend {
			body["tools"] = []map[string]any{{"name": "ui_tool", "description": "d", "parameters": map[string]any{"type": "object"}}}
		} else {
			body["forwardedProps"] = map[string]any{"idp.host/toolExecution": "caller"}
		}
		return g.call("POST", "/v1/agents/alone/runs", "carol", body, "Idempotency-Key", thread)
	}
	for _, frontend := range []bool{true, false} {
		if st, out := create(fmt.Sprintf("ok-%v", frontend), frontend); st != 202 {
			t.Errorf("a run with tools of its own (frontend %v): %d %v", frontend, st, out)
		}
	}
	g.configured(lost)
	for _, frontend := range []bool{true, false} {
		if st, out := create(fmt.Sprintf("no-%v", frontend), frontend); st != 422 || !strings.Contains(fmt.Sprint(out), "a model of it thinks and cannot in a request that carries tools") {
			t.Errorf("without the capability (frontend %v): %d %v", frontend, st, out)
		}
	}
	g.configured(g.ps)

	// the startup's list of releases that lost their tools
	failing := func(ps model.ProviderSettings) []string {
		got, err := g.store.ReleasesFailing(context.Background(), func(d *agent.Document) error {
			return model.CheckThinking(map[string]model.ProviderSettings{"gpt": ps}, d)
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := failing(g.ps); len(got) != 0 {
		t.Errorf("%v", got)
	}
	if got := failing(lost); len(got) != 1 || !strings.Contains(got[0], "alone") {
		t.Errorf("%v", got)
	}

	// the first place of D188: a structured answer needs no effort off
	def := agent.Definition{Instructions: "plan", Model: agent.ModelProfile{Provider: "gpt", Model: "gpt-5.5", Effort: model.EffortHigh},
		Output: &agent.Output{Format: "json", Schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`), Delivery: agent.DeliverMessage}}
	g.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "plan", "displayName": "plan", "definition": def})
	g.must(201, "POST", "/api/v1/agents/plan/releases", "alice", nil)
	g.configured(lost)
	if st, out := g.call("POST", "/api/v1/agents/plan/releases", "alice", nil); st != 422 {
		t.Errorf("a structured answer without the capability: %d %v", st, out)
	}
}
