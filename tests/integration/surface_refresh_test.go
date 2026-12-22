package integration

// The refresh of a surface's data and the member's own parameter (platform docs/adr/surface-refresh-design.md, second version; ADR-0001 D313
// onward): the HOST's rows of the attack table, F1 to F22, over HTTP on real PostgreSQL.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agui"
	"idp-host/internal/harness"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

// targetAnswer is a graph that shows the margin target, the one path a member may set.
const targetAnswer = `{"components":[{"id":"root","component":"Column","children":["rev","target","gap","table"]},` +
	`{"id":"rev","component":"MoneyMetric","label":"收入","value":{"@path":"/revenueCents"}},{"id":"target","component":"MarginSlider","label":"目标","value":{"@path":"/targetPct"}},` +
	`{"id":"gap","component":"MoneyMetric","label":"差额","value":{"@path":"/gapCents"}},` +
	`{"id":"table","component":"ShipmentTable","label":"运单","rows":{"@path":"/shipments"},"filter":"all"}],"dataRequests":[]}`

// renv is surfaceEnv with a data tool that echoes the target, numbers its answers (gapCents = 900000000 + n) and can be held.
type renv struct {
	*eenv
	n    atomic.Int64
	hold atomic.Pointer[func(target int)] // called while an answer is made
	tool *fakemcp.Tool
}

func refreshEnv(t *testing.T) *renv {
	x := &renv{eenv: surfaceEnv(t)}
	x.tool = &x.mcpDeleg.Tools[len(x.mcpDeleg.Tools)-1]
	x.tool.Structured = func(args map[string]any) any {
		target, _ := args["target"].(float64)
		n := x.n.Add(1)
		if h := x.hold.Load(); h != nil {
			(*h)(int(target))
		}
		return map[string]any{"revenueCents": 918273645, "costCents": 807162534, "profitCents": 111111111, "marginPct": 12.100012, "targetPct": int(target),
			"requiredRevenueCents": 1035000000, "gapCents": 900000000 + n, "shipments": []any{map[string]any{"id": "S-QX7731", "route": "ZZQ-KVW", "revenueCents": 918273645, "costCents": 807162534}}}
	}
	x.answer(targetAnswer)
	x.publish("profit", surfaceRelease("delegated"))
	return x
}

func (x *renv) answer(text string) {
	x.model.Script = func([]fakemodel.Message, []string) fakemodel.Turn { return fakemodel.Turn{Text: text} }
}

func (x *renv) surfaces() *harness.SurfaceRefresher {
	return x.host.Surfaces.(*harness.SurfaceRefresher)
}

func (x *renv) holdWith(f func(target int)) { x.hold.Store(&f) }

// ask sends raw bytes as who and returns the status and the raw body.
func (x *renv) ask(method, who, runID, path, body string) (int, string) {
	req, _ := http.NewRequest(method, x.api.URL+"/v1/runs/"+runID+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+x.tokens[who])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (x *renv) refresh(who, runID, body string) (int, string) {
	return x.ask("POST", who, runID, "/surface/refresh", body)
}

type refreshed struct {
	Snapshot map[string]any `json:"snapshot"`
	Bound    map[string]any `json:"bound"`
	AsOf     string         `json:"asOf"`
}

func (x *renv) refreshOK(runID, body string) refreshed {
	x.t.Helper()
	st, raw := x.refresh("carol", runID, body)
	if st != 200 {
		x.t.Fatalf("refresh %s: %d %s", body, st, raw)
	}
	return parseRefreshed(x.t, raw)
}

func parseRefreshed(t *testing.T, raw string) refreshed {
	t.Helper()
	var out refreshed
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil || out.Snapshot == nil || out.Bound == nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if _, err := time.Parse(time.RFC3339Nano, out.AsOf); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r refreshed) data(key string) string {
	raw, _ := json.Marshal(r.Snapshot)
	var ev struct {
		Content struct {
			Ops []map[string]json.RawMessage `json:"a2ui_operations"`
		} `json:"content"`
	}
	_ = json.Unmarshal(raw, &ev)
	for _, op := range ev.Content.Ops {
		if up := op["updateDataModel"]; up != nil {
			var m struct {
				Value map[string]json.RawMessage `json:"value"`
			}
			_ = json.Unmarshal(up, &m)
			return string(m.Value[key])
		}
	}
	return "no data model in " + string(raw)
}

// arrived waits for a fetch to reach the data tool.
func arrived(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("no fetch reached the data tool")
	}
}

func codeOf(raw string) string {
	var p struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(raw), &p)
	return p.Error.Code
}

// stored is what a refusal must leave alone: the member's set, the data and its time.
func (x *renv) stored(runID string) string {
	return x.scalar(`SELECT (to_jsonb(s) - '{attempt,in_flight_until}'::text[])::text FROM surface_refreshes s WHERE run_id = $1`, runID)
}

// rows counts what a refresh must not make.
func (x *renv) rows() string {
	return x.scalar(`SELECT concat_ws(' ', (SELECT count(*) FROM runs), (SELECT count(*) FROM run_steps), (SELECT count(*) FROM run_events), (SELECT count(*) FROM thread_messages), (SELECT count(*) FROM threads))`)
}

func (x *renv) asked() string { return fmt.Sprint(x.mcpDeleg.Lists(), len(x.mcpDeleg.Calls())) }

// runEnds is the part of the budget notice that depends on the moment a run was made.
var runEnds = regexp.MustCompile(`The run ends at [0-9TZ:.+-]+ \([^)]*\)\.`)

// F1
func TestAfterARefreshTheNextTurnSendsTheModelWhatItWouldHaveSentWithoutIt(t *testing.T) {
	x := refreshEnv(t)
	turn := func(thread, text, key string) string {
		r := x.must(202, "POST", "/v1/agents/profit/runs", "carol", runBody(thread, text), "Idempotency-Key", key)
		x.drive()
		return r["runId"].(string)
	}
	turn("f1-plain", "show", "k1")
	id := turn("f1-refreshed", "show", "k1")
	before := x.rows()
	if got := x.refreshOK(id, `{"set":{"/targetPct":41}}`).data("targetPct"); got != "41" {
		t.Fatalf("the refreshed view shows target %s", got)
	}
	if after := x.rows(); after != before {
		t.Errorf("runs, steps, events, messages, threads: %s before, %s after", before, after)
	}
	turn("f1-plain", "again", "k2")
	turn("f1-refreshed", "again", "k2")
	bodies := x.model.Bodies()
	if len(bodies) != 4 {
		t.Fatalf("%d model requests", len(bodies))
	}
	// the budget notice names the run's deadline to the second and the minutes left: two runs made one after the other may fall on either side of a
	// second, which is the clock's doing and not the refresh's
	if without, with := runEnds.ReplaceAllString(bodies[2], "The run ends at T."), runEnds.ReplaceAllString(bodies[3], "The run ends at T."); without != with {
		t.Errorf("the turn after a refresh differs\nwithout %s\nwith    %s", bodies[2], bodies[3])
	} else if !runEnds.MatchString(bodies[2]) {
		t.Errorf("the budget notice is not where this test looks for the clock: %s", bodies[2])
	}
	if got := valuesIn(bodies[3]); got != nil {
		t.Errorf("data in the model request: %v", got)
	}
}

// F2
func TestOnlyTheRunsOwnerMayRefreshOrReadASurfaceAndEveryoneElseGetsTheSame404(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f2", "", "f2-1")
	x.refreshOK(id, `{}`)
	asked := x.asked()
	for _, bad := range []string{`{"set":{}}`, `{"set":{"/nope":1}}`, `not json`} {
		_, want := x.refresh("carol", "run_that_is_not_there", bad)
		for _, who := range []string{"erin", "alice", "dave"} { // another member, the tenant's administrator, another tenant (an administrator there)
			if st, raw := x.refresh(who, id, bad); st != 404 || raw != want || codeOf(raw) != "NOT_FOUND" {
				t.Errorf("%s refreshing with %s: %d %s, want 404 %s", who, bad, st, raw, want)
			}
		}
	}
	_, want := x.ask("GET", "carol", "run_that_is_not_there", "/surface", "")
	for _, who := range []string{"erin", "alice", "dave"} {
		if st, raw := x.ask("GET", who, id, "/surface", ""); st != 404 || raw != want || codeOf(raw) != "NOT_FOUND" {
			t.Errorf("%s reading: %d %s", who, st, raw)
		}
	}
	if x.asked() != asked {
		t.Errorf("the gateway was asked: %s, then %s", asked, x.asked())
	}
}

// F3, F5: everything the member may not send is refused before anything is fetched, and the stored row does not move.
func TestAValueTheMemberMayNotSetIsRefusedBeforeAnythingIsFetched(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f3", "", "f3-1")
	x.refreshOK(id, `{"set":{"/targetPct":41}}`)
	x.answer(surfaceAnswer)
	hidden := x.surfaceRun("profit", "f3-hidden", "", "f3-2")
	whole := func() string { return x.scalar(`SELECT string_agg(to_jsonb(s)::text, ' ') FROM surface_refreshes s`) }
	before, asked := whole(), x.asked()
	many := make([]string, 0, 100)
	for i := range 100 {
		many = append(many, fmt.Sprintf(`"/p%d":1`, i))
	}
	for name, c := range map[string]struct{ run, body string }{
		"a path that is not an input":       {id, `{"set":{"/requiredRevenueCents":30}}`},
		"a path the spec does not have":     {id, `{"set":{"/legalEntity":"OTHER"}}`},
		"a good value beside a bad path":    {id, `{"set":{"/targetPct":30,"/gapCents":1}}`},
		"null for a path that is no input":  {id, `{"set":{"/gapCents":null}}`},
		"a path the graph does not show":    {hidden, `{"set":{"/targetPct":30}}`},
		"null for a path that is not shown": {hidden, `{"set":{"/targetPct":null}}`},
		"above the range":                   {id, `{"set":{"/targetPct":51}}`},
		"below the range":                   {id, `{"set":{"/targetPct":-1}}`},
		"an integer written as a decimal":   {id, `{"set":{"/targetPct":30.0}}`},
		"an integer written with exponent":  {id, `{"set":{"/targetPct":3e1}}`},
		"a string":                          {id, `{"set":{"/targetPct":"30"}}`},
		"a boolean":                         {id, `{"set":{"/targetPct":true}}`},
		"an object":                         {id, `{"set":{"/targetPct":{"@path":"/gapCents"}}}`},
		"a repeated path":                   {id, `{"set":{"/targetPct":30,"/targetPct":31}}`},
		"a repeated set":                    {id, `{"set":{"/targetPct":30},"set":{}}`},
		"another key beside set":            {id, `{"set":{"/targetPct":30},"params":{}}`},
		"a graph of its own":                {id, `{"set":{},"components":[]}`},
		"set in another case":               {id, `{"SET":{"/targetPct":30}}`},
		"a source or a parameter by name":   {id, `{"set":{"shipment_profit":{"target":30}}}`},
		"too many paths":                    {id, `{"set":{` + strings.Join(many, ",") + `}}`},
		"a body that is too long":           {id, `{"set":{}` + strings.Repeat(" ", 1<<20) + `}`},
		"set is null":                       {id, `{"set":null}`},
		"set is a list":                     {id, `{"set":[]}`},
		"the body is a list":                {id, `[]`},
		"something after the body":          {id, `{"set":{}} {}`},
		"no body":                           {id, ``},
		"a word that must not come back":    {id, `{"set":{"/SECRET-WORD":77}}`},
		"a value that must not come back":   {id, `{"set":{"/targetPct":"SECRET-WORD"}}`},
		"an integer that no int64 can hold": {id, `{"set":{"/targetPct":99999999999999999999}}`},
	} {
		t.Run(name, func(t *testing.T) {
			st, raw := x.refresh("carol", c.run, c.body)
			if st != 422 || codeOf(raw) != "surface.set_invalid" {
				t.Errorf("%d %s", st, raw)
			}
			if strings.Contains(raw, "SECRET-WORD") || strings.Contains(raw, "77") || strings.Contains(raw, "gapCents") {
				t.Errorf("the refusal repeats what was sent: %s", raw)
			}
		})
	}
	if x.asked() != asked {
		t.Errorf("the gateway was asked: %s, then %s", asked, x.asked())
	}
	if whole() != before {
		t.Errorf("the stored rows changed\nfrom %s\nto   %s", before, whole())
	}
}

// F5: the graph is the HOST's stored one, and is checked again.
func TestAStoredGraphThatWasDamagedIsNotRefreshed(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f5", "", "f5-1")
	x.refreshOK(id, `{}`)
	before, asked := x.stored(id), x.asked()
	for name, content := range map[string]string{
		"a path the spec does not have": `{"components":[{"id":"root","component":"MoneyMetric","label":"x","value":{"@path":"/salaries"}}],"dataRequests":[]}`,
		"not a graph":                   `{"components":[]}`,
		"not JSON":                      `x`,
		"a character that is not shown": strings.Replace(targetAnswer, "收入", "收\u202e入", 1),
	} {
		x.exec(`UPDATE thread_messages SET message = jsonb_set(message, '{content}', to_jsonb($2::text)) WHERE id = 'act_' || $1`, id, content)
		if st, raw := x.refresh("carol", id, `{}`); st != 409 || codeOf(raw) != "surface.refresh_unavailable" {
			t.Errorf("%s: %d %s", name, st, raw)
		}
	}
	x.exec(`UPDATE thread_messages SET message = jsonb_set(message, '{content}', to_jsonb($2::text)) WHERE id = 'act_' || $1`, id, targetAnswer)
	x.exec(`UPDATE thread_messages SET message = message - 'kind' WHERE id = 'act_' || $1`, id)
	if st, raw := x.refresh("carol", id, `{}`); st != 409 {
		t.Errorf("a message that is not an activity: %d %s", st, raw)
	}
	if x.asked() != asked || x.stored(id) != before {
		t.Errorf("fetched (%s, %s) or changed the row", asked, x.asked())
	}
}

// F6
func TestASurfaceIsRefreshedOnlyUnderTheAgentsCurrentReleaseAndAUsableDataTool(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f6", "", "f6-1")
	x.refreshOK(id, `{"set":{"/targetPct":41}}`)
	before := x.stored(id)
	refused := func(name, code string) {
		t.Helper()
		calls := len(x.mcpDeleg.Calls())
		if st, raw := x.refresh("carol", id, `{}`); st != 409 || codeOf(raw) != code {
			t.Errorf("%s: %d %s, want 409 %s", name, st, raw, code)
		}
		if len(x.mcpDeleg.Calls()) != calls || x.stored(id) != before {
			t.Errorf("%s: fetched, or the stored row changed", name)
		}
	}
	first := x.scalar(`SELECT current_release_id::text FROM agents WHERE name = 'profit'`)
	next := surfaceRelease("delegated")
	next.Instructions = "Show the profit, briefly."
	x.must(200, "PATCH", "/api/v1/agents/profit", "alice", map[string]any{"definition": next})
	rel := x.must(201, "POST", "/api/v1/agents/profit/releases", "alice", nil)
	x.must(200, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/approve", "bob", nil)
	refused("the agent's current release moved on", "surface.refresh_unavailable")
	x.must(200, "POST", "/api/v1/agents/profit/set-current", "alice", map[string]any{"releaseId": first})
	envelope := x.scalar(`SELECT envelope FROM agent_releases WHERE id = $1`, first)
	x.exec(`UPDATE agent_releases SET envelope = replace(envelope, 'Show the profit.', 'Show the profit!') WHERE id = $1`, first)
	refused("the release no longer opens", "surface.refresh_unavailable")
	x.exec(`UPDATE agent_releases SET envelope = $2 WHERE id = $1`, first, envelope)
	x.exec(`UPDATE agent_releases SET status = 'SUPERSEDED' WHERE id = $1`, first)
	refused("the release is not approved any more", "surface.refresh_unavailable")
	x.exec(`UPDATE agent_releases SET status = 'APPROVED' WHERE id = $1`, first)
	gw := x.harness.Gateways["delegated"]
	gw.DataTools = nil
	refused("the operator took the tool out of dataTools", "surface.source_unusable")
	gw.DataTools = []string{surfaceTool}
	x.tool.Annotations = map[string]any{"readOnlyHint": false, "openWorldHint": false}
	refused("the tool is not read-only any more", "surface.source_unusable")
	x.tool.Annotations = map[string]any{"readOnlyHint": true, "openWorldHint": false}
	if got := x.refreshOK(id, `{}`).data("targetPct"); got != "41" {
		t.Errorf("after all that was put right: %s", got)
	}
}

// F7
func TestARunThatIsNotAFinishedSurfaceOfTheMemberCannotBeRefreshed(t *testing.T) {
	x := refreshEnv(t)
	x.model.Script = func(m []fakemodel.Message, _ []string) fakemodel.Turn {
		if strings.Contains(m[len(m)-1].Content, "talk") {
			return fakemodel.Turn{Text: "hello"}
		}
		return fakemodel.Turn{Text: targetAnswer}
	}
	good := x.surfaceRun("profit", "f7-good", "", "f7-1")
	child := x.surfaceRun("profit", "f7-child", "", "f7-2")
	x.exec(`UPDATE runs SET parent_run_id = $2, depth = 1 WHERE id = $1`, child, good)
	evaluation := x.surfaceRun("profit", "f7-eval", "", "f7-3")
	x.exec(`UPDATE runs SET purpose = 'evaluation' WHERE id = $1`, evaluation)
	r := x.must(202, "POST", "/v1/agents/assistant/runs", "carol", runBody("f7-plain", "talk"), "Idempotency-Key", "f7-4")
	x.drive()
	plain := r["runId"].(string)
	x.tool.Handle = func(map[string]any) (string, bool) { return "no", true }
	r = x.must(202, "POST", "/v1/agents/profit/runs", "carol", runBody("f7-failed", "show"), "Idempotency-Key", "f7-5")
	x.drive()
	failed := r["runId"].(string)
	x.tool.Handle = func(map[string]any) (string, bool) { return "see the structured result", false }
	if s := x.scalar(`SELECT status FROM runs WHERE id = $1`, failed); s != run.StatusFailed {
		t.Fatalf("the failed run is %s", s)
	}
	r = x.must(202, "POST", "/v1/agents/profit/runs", "carol", runBody("f7-queued", "show"), "Idempotency-Key", "f7-6")
	asked := x.asked()
	for name, id := range map[string]string{"a sub-agent run": child, "an evaluation run": evaluation, "a run without a surface": plain, "a failed run": failed, "a run that is not finished": r["runId"].(string)} {
		if st, raw := x.refresh("carol", id, `{"set":{}}`); st != 409 || codeOf(raw) != "surface.refresh_unavailable" {
			t.Errorf("%s: %d %s", name, st, raw)
		}
	}
	if x.asked() != asked || x.count(`SELECT count(*) FROM surface_refreshes`) != 0 {
		t.Errorf("the gateway was asked (%s, %s), or a row was made", asked, x.asked())
	}
}

// F8
func TestARefreshIsFetchedAsTheMemberWhoAsksAndItsCredentialIsStoredNowhere(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f8", "", "f8-1")
	dump := func() string { return x.scalar(`SELECT string_agg(to_jsonb(r)::text, ' ' ORDER BY id) FROM runs r`) }
	before, calls := dump(), len(x.mcpDeleg.Calls())
	x.holdWith(func(int) { // also while the credential is in use
		if dump() != before {
			t.Error("a run row changed during the refresh")
		}
	})
	x.refreshOK(id, `{}`)
	got := x.mcpDeleg.Calls()[calls:]
	if len(got) != 1 || got[0].Bearer != "delegated:"+x.tokens["carol"] {
		t.Errorf("%d fetches, not as the member who refreshes", len(got))
	}
	if dump() != before {
		t.Error("a run row changed")
	}
	if n := x.count(`SELECT count(*) FROM surface_refreshes s WHERE to_jsonb(s)::text LIKE '%delegated:%'`); n != 0 {
		t.Error("the credential is in the stored refresh")
	}
	if n := x.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'surface_refreshes' AND data_type = 'bytea'`); n != 0 {
		t.Error("the table has a sealed column")
	}
	x.mcpDeleg.RequireBearer = "somebody else"
	if st, raw := x.refresh("carol", id, `{}`); st != 403 || codeOf(raw) != "DELEGATION_REFUSED" {
		t.Errorf("a credential the gateway refuses: %d %s", st, raw)
	}
}

// F9
func TestARefreshAsksNoModelMakesNoRunAndTakesNoPlaceAmongTheActiveRuns(t *testing.T) {
	x := refreshEnv(t)
	x.must(200, "PUT", "/api/v1/policy", "alice", map[string]any{"maxConcurrentRuns": 1, "blockedPatterns": []string{}})
	id := x.surfaceRun("profit", "f9", "", "f9-1")
	before, asked := x.rows(), len(x.model.Bodies())
	x.holdWith(func(int) {
		if u, err := x.store.GetUsage(context.Background(), x.tenantA); err != nil || u.ActiveRuns != 0 {
			t.Errorf("during a refresh: %v %+v", err, u)
		}
		if got := x.rows(); got != before {
			t.Errorf("during a refresh: %s, before %s", got, before)
		}
	})
	x.refreshOK(id, `{"set":{"/targetPct":41}}`)
	x.refreshOK(id, `{}`)
	if len(x.model.Bodies()) != asked || x.rows() != before {
		t.Errorf("%d model requests (were %d), rows %s (were %s)", len(x.model.Bodies()), asked, x.rows(), before)
	}
}

// F10
func TestTheTwentyFirstRefreshOfAMinuteIsRefusedAndASurfaceKeepsOneRow(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f10", "", "f10-1")
	for range 20 {
		x.refreshOK(id, `{}`)
	}
	asked, before := x.asked(), x.stored(id)
	if st, raw := x.refresh("carol", id, `{}`); st != 429 || codeOf(raw) != "QUOTA_EXCEEDED" {
		t.Errorf("the 21st: %d %s", st, raw)
	}
	if x.asked() != asked || x.stored(id) != before || x.count(`SELECT count(*) FROM surface_refreshes`) != 1 {
		t.Errorf("the refused one asked the gateway or wrote")
	}
}

// The cap of the database, which holds across replicas: two other surfaces of the member are in flight in another process.
func TestAThirdSurfaceInFlightOfOneMemberIsRefused(t *testing.T) {
	x := refreshEnv(t)
	ids := []string{x.surfaceRun("profit", "f10-a", "", "a"), x.surfaceRun("profit", "f10-b", "", "b"), x.surfaceRun("profit", "f10-c", "", "c")}
	for _, id := range ids[:2] {
		x.exec(`INSERT INTO surface_refreshes (tenant_id, run_id, owner, attempt, in_flight_until) VALUES ($1, $2, 'carol', 1, now() + interval '45 seconds')`, x.tenantA, id)
	}
	calls := len(x.mcpDeleg.Calls())
	if st, raw := x.refresh("carol", ids[2], `{}`); st != 429 || codeOf(raw) != "QUOTA_EXCEEDED" {
		t.Errorf("the third in flight: %d %s", st, raw)
	}
	if len(x.mcpDeleg.Calls()) != calls {
		t.Error("the third was fetched")
	}
	x.exec(`UPDATE surface_refreshes SET in_flight_until = now() - interval '1 second' WHERE run_id = $1`, ids[0])
	x.refreshOK(ids[2], `{}`)
}

// The cap of the process: requests, not surfaces, so that overlapping refreshes of one surface are held too.
func TestAThirdRefreshRequestOfOneMemberInProgressIsRefusedWhateverItsSurface(t *testing.T) {
	x := refreshEnv(t)
	x.mcpDeleg.RequireBearer = "" // erin's credential works as well
	id, other := x.surfaceRun("profit", "cap-a", "", "a"), x.surfaceRun("profit", "cap-b", "", "b")
	r := x.must(202, "POST", "/v1/agents/profit/runs", "erin", runBody("cap-erin", "show"), "Idempotency-Key", "e")
	x.drive()
	started, release := make(chan struct{}, 2), make(chan struct{})
	x.holdWith(func(target int) {
		if target == 41 {
			started <- struct{}{}
			<-release
		}
	})
	done := make(chan int, 2)
	for range 2 {
		go func() { st, _ := x.refresh("carol", id, `{"set":{"/targetPct":41}}`); done <- st }()
		arrived(t, started)
	}
	asked := x.asked()
	for name, run := range map[string]string{"the same surface": id, "another surface": other} {
		if st, raw := x.refresh("carol", run, `{"set":{"/targetPct":42}}`); st != 429 || codeOf(raw) != "QUOTA_EXCEEDED" {
			t.Errorf("a third request, %s: %d %s", name, st, raw)
		}
	}
	if st, raw := x.refresh("carol", r["runId"].(string), `{}`); st != 404 {
		t.Errorf("a run that is not theirs is still a 404: %d %s", st, raw)
	}
	if x.asked() != asked {
		t.Errorf("the gateway was asked: %s, then %s", asked, x.asked())
	}
	if st, raw := x.refresh("erin", r["runId"].(string), `{}`); st != 200 {
		t.Errorf("another member: %d %s", st, raw)
	}
	close(release)
	if a, b := <-done, <-done; a+b != 200+409 { // the newer one, and the superseded one
		t.Errorf("the two in progress: %d %d", a, b)
	}
	x.refreshOK(other, `{}`)
}

func TestARefreshThatEndsBadlyGivesItsPlaceBack(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "place", "", "p")
	release := make(chan struct{})
	defer close(release)
	ends := func(name, body string, want int) {
		t.Helper()
		for range 3 { // one more than the places there are
			if st, raw := x.refresh("carol", id, body); st != want {
				t.Errorf("%s: %d %s, want %d", name, st, raw, want)
			}
		}
	}
	ends("a refused value", `{"set":{"/targetPct":99}}`, 422)
	x.tool.Handle = func(map[string]any) (string, bool) { return "no", true }
	ends("a failed fetch", `{}`, 502)
	x.tool.Handle = func(map[string]any) (string, bool) { return "see the structured result", false }
	x.host.SurfaceRefreshTimeout = 300 * time.Millisecond
	x.holdWith(func(int) { <-release })
	ends("a timeout", `{}`, 502)
	x.host.SurfaceRefreshTimeout = 0
	x.hold.Store(nil)
	x.exec(`UPDATE runs SET purpose = 'evaluation' WHERE id = $1`, id)
	ends("a run that cannot be refreshed", `{}`, 409)
	x.exec(`UPDATE runs SET purpose = NULL WHERE id = $1`, id)
	x.refreshOK(id, `{}`)
}

// F11
func TestAnEarlierRefreshThatFinishesLaterDoesNotReplaceTheNewerOne(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f11", "", "f11-1")
	started, release := make(chan struct{}, 1), make(chan struct{})
	x.holdWith(func(target int) {
		if target == 41 {
			started <- struct{}{}
			<-release
		}
	})
	type answer struct {
		st  int
		raw string
	}
	first := make(chan answer, 1)
	go func() { st, raw := x.refresh("carol", id, `{"set":{"/targetPct":41}}`); first <- answer{st, raw} }()
	arrived(t, started)
	second := x.refreshOK(id, `{"set":{"/targetPct":42}}`)
	before := x.stored(id)
	close(release)
	if a := <-first; a.st != 409 || codeOf(a.raw) != "superseded" || valuesIn(a.raw) != nil {
		t.Errorf("the earlier one: %d %s", a.st, a.raw)
	}
	if x.stored(id) != before {
		t.Errorf("the row changed: %s", x.stored(id))
	}
	st, raw := x.ask("GET", "carol", id, "/surface", "")
	if got := parseRefreshed(t, raw); st != 200 || got.data("targetPct") != "42" || got.data("gapCents") != second.data("gapCents") || got.AsOf != second.AsOf {
		t.Errorf("%d %s", st, raw)
	}
}

// F12
func TestARefreshThatFinishesAfterTheConversationIsGoneWritesNothing(t *testing.T) {
	for name, gone := range map[string]func(*renv){
		"deleted by the member": func(x *renv) { x.must(204, "DELETE", "/v1/threads/f12", "carol", nil) },
		"erased with the subject": func(x *renv) {
			_, er := x.erase("eve", "carol", "f12")
			x.must(200, "POST", "/api/v1/erasures/"+er["erasureId"].(string)+"/approve", "frank", nil)
			x.sweepAll()
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := refreshEnv(t)
			id := x.surfaceRun("profit", "f12", "", "f12-1")
			x.holdWith(func(int) { gone(x) })
			if st, raw := x.refresh("carol", id, `{}`); st != 410 || codeOf(raw) != "GONE" || valuesIn(raw) != nil {
				t.Errorf("%d %s", st, raw)
			}
			if n := x.count(`SELECT count(*) FROM surface_refreshes`); n != 0 {
				t.Errorf("%d rows", n)
			}
			x.hold.Store(nil)
			calls := len(x.mcpDeleg.Calls())
			if st, _ := x.refresh("carol", id, `{}`); st != 404 || len(x.mcpDeleg.Calls()) != calls {
				t.Errorf("afterwards: %d", st)
			}
		})
	}
}

// F13
func TestDeletionAndErasureRemoveTheRefreshedDataAndTheVerifierLooksForIt(t *testing.T) {
	x := refreshEnv(t)
	a, b := x.surfaceRun("profit", "f13-a", "", "a"), x.surfaceRun("profit", "f13-b", "", "b")
	x.refreshOK(a, `{"set":{"/targetPct":41}}`)
	x.refreshOK(b, `{}`)
	x.must(204, "DELETE", "/v1/threads/f13-a", "carol", nil)
	if got := x.scalar(`SELECT string_agg(run_id, ',') FROM surface_refreshes`); got != b {
		t.Fatalf("after the deletion of one conversation the rows are of %q", got)
	}
	erased := func(key string) map[string]any {
		_, er := x.erase("eve", "carol", key)
		id := er["erasureId"].(string)
		x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
		x.sweepAll()
		return x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil)
	}
	if got := erased("f13-1"); got["status"] != "verified" || x.count(`SELECT count(*) FROM surface_refreshes`) != 0 {
		t.Fatalf("%v, %d rows", got, x.count(`SELECT count(*) FROM surface_refreshes`))
	}
	if l := x.leaks([]string{"carol", b, "S-QX7731"}); len(l) > 0 {
		t.Error(strings.Join(l, "\n"))
	}
	// a row the purge does not reach, on purpose: another member's run, carol's name
	x.exec(`DELETE FROM erasures`)
	x.seed(x.tenantA, "f13-erin", "run-erin", "erin", "", "COMPLETED", 0, "")
	x.exec(`INSERT INTO surface_refreshes (tenant_id, run_id, owner, attempt) VALUES ($1, 'run-erin', 'carol', 1)`, x.tenantA)
	got := erased("f13-2")
	v := got["domains"].(map[string]any)["verification"].(map[string]any)
	if got["status"] == "verified" || !strings.Contains(fmt.Sprint(v["error"]), "surface_refreshes") {
		t.Errorf("a row left behind was not reported: %v", got)
	}
}

func TestTheRolesHaveOnlyWhatTheyNeedOnTheRefreshTable(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "roles", "", "r")
	x.refreshOK(id, `{}`)
	for role, want := range map[string]string{"idp_host_app": "INSERT,SELECT,UPDATE", "idp_host_eraser": "DELETE,SELECT"} {
		if got := x.scalar(`SELECT string_agg(privilege_type, ',' ORDER BY privilege_type) FROM information_schema.role_table_grants WHERE table_name = 'surface_refreshes' AND grantee = $1`, role); got != want {
			t.Errorf("%s has %s, want %s", role, got, want)
		}
	}
	if x.count(`SELECT count(*) FROM pg_class WHERE relname = 'surface_refreshes' AND relrowsecurity AND relforcerowsecurity`) != 1 {
		t.Error("row-level security is not forced")
	}
	for tenant, want := range map[string]int{x.tenantA: 1, x.tenantB: 0} {
		var n int
		if err := x.store.InTenant(context.Background(), tenant, func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT count(*) FROM surface_refreshes`).Scan(&n)
		}); err != nil || n != want {
			t.Errorf("a tenant sees %d rows, want %d (%v)", n, want, err)
		}
	}
}

// F19, F21, and the contract of the answer
func TestARefreshReturnsTheSameSurfaceAndSaysWhatTheMemberSetWithoutItsValue(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "f19", "", "f19-1")
	original := x.snapshotsOf(id)[0]
	if st, raw := x.ask("GET", "carol", id, "/surface", ""); st != 404 || codeOf(raw) != "NOT_FOUND" {
		t.Errorf("never refreshed: %d %s", st, raw)
	}
	got := x.refreshOK(id, `{"set":{"/targetPct":41}}`)
	if got.Snapshot["messageId"] != original["messageId"] || got.Snapshot["messageId"] != surfaceID(x.tenantA, id) || got.Snapshot["type"] != agui.EventActivitySnapshot || got.Snapshot["activityType"] != "a2ui-surface" || got.Snapshot["replace"] != true {
		t.Errorf("%v is not the surface %v", got.Snapshot["messageId"], original["messageId"])
	}
	if got.data("targetPct") != "41" || got.data("gapCents") != "900000002" {
		t.Errorf("target %s, gap %s", got.data("targetPct"), got.data("gapCents"))
	}
	bound := func(b map[string]any) string {
		c := map[string]any{}
		for k, v := range b {
			c[k] = v
		}
		if _, ok := c["ms"].(float64); !ok {
			t.Errorf("no ms in %v", b)
		}
		delete(c, "ms")
		raw, _ := json.Marshal(c)
		return string(raw)
	}
	const inputs = `"inputs":[{"kind":"int","max":50,"min":0,"path":"/targetPct"}],"refresh":true`
	if b := bound(got.Bound); b != `{`+inputs+`,"sources":[{"params":{"lossOnly":"default","order":"default","target":"member"},"rows":1,"source":"shipment_profit"}]}` {
		t.Errorf("bound %s", b)
	}
	_, evs, _ := x.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
	for _, e := range eventsOfType(evs, agui.EventCustom) {
		if e["name"] == agui.CustomSurfaceBound {
			if b := bound(e["value"].(map[string]any)); b != `{`+inputs+`,"sources":[{"params":{"lossOnly":"default","order":"default","target":"default"},"rows":1,"source":"shipment_profit"}]}` {
				t.Errorf("the run's bound %s", b)
			}
		}
	}
	st, raw := x.ask("GET", "carol", id, "/surface", "")
	read := parseRefreshed(t, raw)
	if a, b := fmt.Sprint(read), fmt.Sprint(got); st != 200 || a != b {
		t.Errorf("the stored one differs\n%s\n%s", a, b)
	}
}

// 2.2: a plain refresh keeps what the member set, and null takes it back.
func TestAPlainRefreshKeepsWhatTheMemberSetAndNullTakesItBack(t *testing.T) {
	x := refreshEnv(t)
	id := x.surfaceRun("profit", "keep", "", "keep")
	for i, c := range []struct{ body, target, origin string }{
		{`{}`, "22", "default"}, {`{"set":{"/targetPct":41}}`, "41", "member"}, {`{}`, "41", "member"}, {`{"set":{}}`, "41", "member"}, {`{"set":{"/targetPct":0}}`, "0", "member"},
		{`{"set":{"/targetPct":null}}`, "22", "default"}, {`{}`, "22", "default"},
	} {
		got := x.refreshOK(id, c.body)
		params := got.Bound["sources"].([]any)[0].(map[string]any)["params"].(map[string]any)
		if got.data("targetPct") != c.target || params["target"] != c.origin {
			t.Errorf("step %d %s: target %s from %v", i, c.body, got.data("targetPct"), params["target"])
		}
	}
}

// F20
func TestAPinnedParameterIsNotAnInputAndARunOfTheOldShapeStillRefreshes(t *testing.T) {
	x := refreshEnv(t)
	def := surfaceRelease("delegated")
	def.Output.Surface.Session = map[string]any{"target": 30}
	x.publish("pinned", def)
	id := x.surfaceRun("pinned", "f20", "", "f20-1")
	calls := len(x.mcpDeleg.Calls())
	for _, body := range []string{`{"set":{"/targetPct":41}}`, `{"set":{"/targetPct":null}}`} {
		if st, raw := x.refresh("carol", id, body); st != 422 || codeOf(raw) != "surface.set_invalid" {
			t.Errorf("a pinned parameter, %s: %d %s", body, st, raw)
		}
	}
	if len(x.mcpDeleg.Calls()) != calls {
		t.Error("fetched")
	}
	got := x.refreshOK(id, `{}`)
	if in, ok := got.Bound["inputs"].([]any); !ok || len(in) != 0 || got.data("targetPct") != "30" {
		t.Errorf("%v, target %s", got.Bound, got.data("targetPct"))
	}
	old := x.surfaceRun("profit", "f20-old", "", "f20-2")
	x.exec(`UPDATE run_events SET payload = payload #- '{value,inputs}' #- '{value,refresh}' WHERE run_id = $1`, old)
	if got := x.refreshOK(old, `{"set":{"/targetPct":41}}`).data("targetPct"); got != "41" {
		t.Errorf("a run without the new fields: target %s", got)
	}
}

// F22
func TestADataToolThatNeverAnswersEndsTheRefreshAndHoldsNobodyElse(t *testing.T) {
	x := refreshEnv(t)
	slow, quick := x.surfaceRun("profit", "f22-slow", "", "s"), x.surfaceRun("profit", "f22-quick", "", "q")
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	x.holdWith(func(target int) {
		if target == 41 {
			started <- struct{}{}
			<-release
		}
	})
	defer close(release)
	for name, bound := range map[string]func(){
		"the whole request": func() { x.host.SurfaceRefreshTimeout = 700 * time.Millisecond },
		"one fetch":         func() { x.host.SurfaceRefreshTimeout = 0; x.surfaces().FetchTimeout = 700 * time.Millisecond },
		"the binding":       func() { x.surfaces().FetchTimeout = 0; x.surfaces().BindTimeout = 700 * time.Millisecond },
	} {
		x.host.SurfaceRefreshTimeout, x.surfaces().FetchTimeout, x.surfaces().BindTimeout = 0, 0, 0
		bound()
		done := make(chan string, 1)
		go func() {
			st, raw := x.refresh("carol", slow, `{"set":{"/targetPct":41}}`)
			done <- fmt.Sprint(st, " ", codeOf(raw))
		}()
		arrived(t, started)
		x.must(200, "GET", "/v1/runs/"+quick, "carol", nil) // while it hangs
		if got := <-done; got != "502 surface.fetch_failed" {
			t.Errorf("%s: %s", name, got)
		}
		if n := x.count(`SELECT count(*) FROM surface_refreshes WHERE in_flight_until IS NOT NULL OR refreshed_at IS NOT NULL`); n != 0 {
			t.Errorf("%s: the failed refresh is still in flight, or stored", name)
		}
	}
	x.host.SurfaceRefreshTimeout, x.surfaces().FetchTimeout, x.surfaces().BindTimeout = 0, 0, 0
	x.refreshOK(quick, `{}`)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestARefreshIsCountedAndLoggedWithoutAnyValueAndLeavesNoAuditRecord(t *testing.T) {
	x := refreshEnv(t)
	logs := &syncBuffer{}
	x.host.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	id := x.surfaceRun("profit", "obs", "obs-run", "obs")
	audited := x.count(`SELECT count(*) FROM audit_events`)
	x.refreshOK(id, `{"set":{"/targetPct":41}}`)
	x.refresh("carol", id, `{"set":{"/targetPct":"SECRET-WORD"}}`)
	x.tool.Handle = func(map[string]any) (string, bool) { return "UPSTREAM-WORDS S-QX7731", true }
	st, raw := x.refresh("carol", id, `{"set":{"/targetPct":43}}`)
	if st != 502 || codeOf(raw) != "surface.fetch_failed" || strings.Contains(raw, "UPSTREAM") {
		t.Errorf("%d %s", st, raw)
	}
	x.refresh("erin", id, `{}`)
	var lines []string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "surface refresh") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 4 || !strings.Contains(lines[0], "outcome=ok") || !strings.Contains(lines[0], "run=obs-run") || !strings.Contains(lines[2], "class=tool_error") {
		t.Errorf("log lines:\n%s", strings.Join(lines, "\n"))
	}
	var m strings.Builder
	x.host.Metrics.Write(&m)
	var counts []string
	for _, l := range strings.Split(m.String(), "\n") {
		if strings.HasPrefix(l, "idp_host_surface_refresh_total{") {
			counts = append(counts, strings.TrimPrefix(l, "idp_host_surface_refresh_total"))
		}
	}
	sort.Strings(counts)
	if want := []string{`{outcome="fetch_failed"} 1`, `{outcome="not_found"} 1`, `{outcome="ok"} 1`, `{outcome="set_invalid"} 1`}; !slices.Equal(counts, want) {
		t.Errorf("metrics %q", counts)
	}
	if n := x.count(`SELECT count(*) FROM audit_events`); n != audited { // the audit is kept after an erasure (D107)
		t.Errorf("%d audit records, %d before", n, audited)
	}
	if all := strings.Join(lines, " "); strings.Contains(all, "carol") || strings.Contains(all, "erin") || strings.Contains(all, x.tenantA) {
		t.Errorf("a log line names the member or the tenant: %s", all)
	}
	for what, s := range map[string]string{"log": logs.String(), "metrics": strings.Join(counts, " ")} {
		if got := valuesIn(s); got != nil || strings.Contains(s, "41") || strings.Contains(s, "43") || strings.Contains(s, "SECRET-WORD") || strings.Contains(s, "UPSTREAM") || strings.Contains(s, "delegated:") {
			t.Errorf("a value in the %s: %s", what, s)
		}
	}
}
