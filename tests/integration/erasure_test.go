package integration

// H6 (docs/adr/h6-erasure-design.md, ADR-0001 D102 to D107): the tests of the attack table (section 10) for the HOST, written before the
// code. They run the real API, store, eraser and worker against PostgreSQL with a fake CMI (the redaction route), a fake authorization
// server (revocation) and the fake gateway.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/adapters/identity"
	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/authorization"
	"idp-host/internal/cmiclient"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// redactCMI is the CMI's route for the HOST: POST /internal/v1/hosts/redactions.
type redactCMI struct {
	mu       sync.Mutex
	requests []redactRequest
	failing  atomic.Bool
	noTenant atomic.Bool                // answer without the top-level tenant (a malformed answer)
	tenantOf func(bearer string) string // the tenant the CMI takes from a token
}

type redactRequest struct {
	Subject    string `json:"subject"`
	Bearer     string
	PackageIDs []string `json:"packageIds"`
	RunRefs    []string `json:"runRefs"`
}

func (c *redactCMI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.Path != "/internal/v1/hosts/redactions" {
		http.NotFound(w, r)
		return
	}
	if c.failing.Load() {
		http.Error(w, `{"code":"UNAVAILABLE"}`, 503)
		return
	}
	var in redactRequest
	_ = json.NewDecoder(r.Body).Decode(&in)
	in.Bearer = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c.mu.Lock()
	c.requests = append(c.requests, in)
	c.mu.Unlock()
	pk, rr := []map[string]any{}, []map[string]any{}
	for _, id := range in.PackageIDs {
		pk = append(pk, map[string]any{"id": id, "status": "redacted"})
	}
	for _, id := range in.RunRefs {
		rr = append(rr, map[string]any{"ref": id, "status": "erased", "records": 1})
	}
	tenant := ""
	if c.tenantOf != nil {
		tenant = c.tenantOf(in.Bearer)
	}
	w.Header().Set("Content-Type", "application/json")
	body := map[string]any{"tenant": tenant, "packages": pk, "runRefs": rr}
	if c.noTenant.Load() {
		delete(body, "tenant")
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (c *redactCMI) seen() (packages, refs map[string]bool, requests int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	packages, refs = map[string]bool{}, map[string]bool{}
	for _, r := range c.requests {
		for _, p := range r.PackageIDs {
			packages[p] = true
		}
		for _, p := range r.RunRefs {
			refs[p] = true
		}
	}
	return packages, refs, len(c.requests)
}

type eenv struct {
	*env
	er      *postgres.Eraser
	cmi     *redactCMI
	cmiSrv  *httptest.Server
	eraseDB string // the eraser's login URL
	keys    *postgres.ErasureKeys

	tokMu         sync.Mutex
	cmiTokens     map[string]string // the CMI service credential by tenant (the test's stand-in for the HOST's configuration)
	redactTenants sync.Map          // the tenants Eraser.Redact was called for

	revMu      sync.Mutex
	revoked    []string // "kind:token"
	revokeFail atomic.Bool
}

func (x *eenv) openEraser() *postgres.Eraser {
	x.t.Helper()
	er, err := postgres.OpenEraser(context.Background(), x.eraseDB, x.store.Box, x.keys)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(er.Close)
	client := &cmiclient.Client{Endpoint: x.cmiSrv.URL, HTTP: x.cmiSrv.Client()}
	er.Redact = func(ctx context.Context, tenant, subject string, pk, refs []string) error {
		x.tokMu.Lock()
		tok, ok := x.cmiTokens[tenant]
		x.tokMu.Unlock()
		if !ok {
			return errors.New("no CMI service credential for this tenant")
		}
		x.redactTenants.Store(tenant, true)
		return client.Redact(ctx, tok, tenant, subject, pk, refs)
	}
	er.Revoke = func(_ context.Context, kind, token string) error {
		if x.revokeFail.Load() {
			return errors.New("authorization server unreachable")
		}
		x.revMu.Lock()
		x.revoked = append(x.revoked, kind+":"+token)
		x.revMu.Unlock()
		return nil
	}
	er.Settle = 30 * time.Millisecond
	er.Backoff = 20 * time.Millisecond
	return er
}

func newEraseEnv(t *testing.T) *eenv {
	t.Helper()
	e := newEnv(t)
	for name, spec := range map[string]struct {
		tenant string
		roles  []string
	}{
		"erin":  {e.tenantA, []string{authorization.RoleUser}},
		"eve":   {e.tenantA, []string{authorization.RoleEraser}},
		"frank": {e.tenantA, []string{authorization.RoleEraser}},
		"grace": {e.tenantB, []string{authorization.RoleEraser}},
	} {
		tok, err := identity.DevToken([]byte(devSecret), profile, name, spec.tenant, spec.roles, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		e.tokens[name] = tok
	}
	x := &eenv{env: e, cmi: &redactCMI{}, cmiTokens: map[string]string{e.tenantA: "host-service-token"}}
	x.cmi.tenantOf = func(bearer string) string {
		switch { // the tenant a token was issued for
		case bearer == "host-service-token":
			return x.tenantA
		case strings.HasPrefix(bearer, "tok-B"):
			return x.tenantB
		}
		return "unknown"
	}
	x.cmiSrv = httptest.NewServer(x.cmi)
	t.Cleanup(x.cmiSrv.Close)
	if err := postgres.EnsureEraserLogin(context.Background(), e.ownerURL, roleOf(e.ownerURL, "eraser"), "it-eraser-password"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(e.ownerURL)
	u.User = url.UserPassword(roleOf(e.ownerURL, "eraser"), "it-eraser-password")
	x.eraseDB = u.String()
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	var err error
	if x.keys, err = postgres.NewErasureKeys(master); err != nil {
		t.Fatal(err)
	}
	x.er = x.openEraser()
	e.host.Eraser = x.er
	e.publish("assistant", definition("edge", []string{"sum", "echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	return x
}

func (x *eenv) count(sql string, args ...any) int {
	x.t.Helper()
	conn, err := pgx.Connect(context.Background(), x.ownerURL)
	if err != nil {
		x.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var n int
	if err := conn.QueryRow(context.Background(), "SELECT ("+sql+")::int", args...).Scan(&n); err != nil {
		x.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (x *eenv) sweepAll() {
	x.t.Helper()
	for i := 0; i < 8; i++ {
		n, err := x.er.Sweep(context.Background())
		if err != nil {
			x.t.Fatal(err)
		}
		if n == 0 {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func (x *eenv) agentIDs() (agentID, releaseID, digest string) {
	x.t.Helper()
	agentID = x.scalar(`SELECT id::text FROM agents WHERE name = 'assistant'`)
	releaseID = x.scalar(`SELECT current_release_id::text FROM agents WHERE name = 'assistant'`)
	digest = x.scalar(`SELECT digest FROM agent_releases WHERE id = $1`, releaseID)
	return
}

// seed writes a run (and its thread, one message, events, a step, a pending call) as the schema owner, with ids the test controls. package
// ids go into a context.resolved event so that the outbox has something to collect.
func (x *eenv) seed(tenant, thread, runID, owner, parent, status string, depth int, pkg string) {
	x.t.Helper()
	agentID, releaseID, digest := x.agentIDs()
	x.exec(`SELECT set_config('app.tenant_id', $1, false)`, tenant)
	x.exec(`INSERT INTO threads (tenant_id, id, owner, agent_id, message_seq) VALUES ($1, $2, $3, $4, 1) ON CONFLICT DO NOTHING`, tenant, thread, owner, agentID)
	var par any
	if parent != "" {
		par = parent
	}
	lease := "NULL"
	if status == "RUNNING" {
		lease = "now() + interval '30 seconds'"
	}
	x.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, parent_run_id, depth,
		lease_owner, lease_until, fencing_epoch, event_seq, context_package_id, failure_message, trace_id, execution_ref)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'sha-'||$2, '{"context":[{"description":"d","value":"private question"}]}', now() + interval '1 hour', $10, $11,
		CASE WHEN $8 = 'RUNNING' THEN 'w1' END, `+lease+`, 1, 2, $12, 'something about '||$7, 'trace-'||$2, 'exec-'||$2)`,
		tenant, runID, thread, agentID, releaseID, digest, owner, status, "k-"+runID, par, depth, nullable(pkg))
	x.exec(`INSERT INTO thread_messages (tenant_id, thread_id, seq, id, run_id, message) VALUES ($1, $2, (SELECT coalesce(max(seq), 0) + 1 FROM thread_messages WHERE tenant_id = $1 AND thread_id = $2), $3, $4, jsonb_build_object('id', $3::text, 'role', 'user', 'content', 'private question of '||$5::text))`,
		tenant, thread, "m-"+runID, runID, owner)
	x.exec(`INSERT INTO run_events (tenant_id, run_id, seq, type, payload) VALUES ($1, $2, 1, 'RUN_STARTED', jsonb_build_object('type', 'RUN_STARTED', 'runId', $2::text))`, tenant, runID)
	if pkg != "" {
		x.exec(`INSERT INTO run_events (tenant_id, run_id, seq, type, payload) VALUES ($1, $2, 2, 'CUSTOM', jsonb_build_object('type', 'CUSTOM', 'name', 'idp.host/context.resolved', 'value', jsonb_build_object('packageId', $3::text)))`, tenant, runID, pkg)
	}
	x.exec(`INSERT INTO run_steps (tenant_id, run_id, step, provider, model, prompt_tokens, completion_tokens, finished_at) VALUES ($1, $2, 1, 'fake', 'fake-1', 100, 20, now())`, tenant, runID)
	x.exec(`INSERT INTO tool_calls (tenant_id, run_id, id, step, message_id, tool, arguments, arguments_sha256, state, confirmation_expires_at, decided_by)
		VALUES ($1, $2, 'call-'||$2, 1, 'm-'||$2, 'echo', '{"text":"private"}', 'x', $3, now() + interval '5 minutes', $4)`,
		tenant, runID, map[bool]string{true: "PENDING_CONFIRMATION", false: "DONE"}[status == "AWAITING_INPUT"], owner)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func uuid() string { return postgres.NewUUID() }

// ---------------------------------------------------------------------------------------------------------------------------------------

// The roles (section 5.2, S1): the purge runs under its own database role; the service role still cannot delete events or audit rows,
// and cannot mark a row erased or un-erase it.
func TestH6TheServiceRoleCannotDeleteAndTheEraserCan(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-roles", "run-roles", "carol", "", "COMPLETED", 0, "")
	ctx := context.Background()
	for _, q := range []string{`DELETE FROM run_events`, `DELETE FROM audit_events`, `DELETE FROM thread_messages`, `DELETE FROM run_steps`} {
		err := x.store.InTenant(ctx, x.tenantA, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, q); return err })
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the service role ran %q: %v", q, err)
		}
	}
	for _, q := range []string{`UPDATE runs SET erased_at = now()`, `UPDATE threads SET erased_at = now()`} {
		err := x.store.InTenant(ctx, x.tenantA, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, q); return err })
		if err == nil {
			t.Errorf("the service role ran %q", q)
		}
	}
	if x.scalar(`SELECT current_user FROM pg_roles LIMIT 1`) == "" {
		t.Fatal("no connection")
	}
	// the eraser role is not the service role and cannot be a superuser
	var user string
	var super bool
	if err := x.er.Pool.QueryRow(ctx, `SELECT current_user, (SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)`).Scan(&user, &super); err != nil || user != roleOf(x.ownerURL, "eraser") || super {
		t.Fatalf("%v %s %v", err, user, super)
	}
	if err := x.er.DeleteThread(ctx, x.tenantA, "carol", "ta-roles"); err != nil {
		t.Fatal(err)
	}
	if x.count(`SELECT count(*) FROM run_events WHERE run_id = 'run-roles'`) != 0 {
		t.Fatal("the eraser role did not delete the events")
	}
	// the restrictive policy hides the tombstones from the service role, and the service role cannot revive them
	err := x.store.InTenant(ctx, x.tenantA, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE id = 'run-roles'`).Scan(&n); err != nil || n != 0 {
			return fmt.Errorf("the service role sees the tombstoned run: %v %d", err, n)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM threads WHERE id = 'ta-roles'`).Scan(&n); err != nil || n != 0 {
			return fmt.Errorf("the service role sees the tombstoned thread: %v %d", err, n)
		}
		tag, err := tx.Exec(ctx, `UPDATE runs SET erased_at = NULL WHERE id = 'run-roles'`)
		if err != nil || tag.RowsAffected() != 0 {
			return fmt.Errorf("the service role revived a run: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if x.count(`SELECT count(*) FROM runs WHERE id = 'run-roles' AND erased_at IS NOT NULL`) != 1 {
		t.Fatal("the tombstone is gone")
	}
}

func rawStatus(t *testing.T, method, url, token string, body any, headers ...string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, url, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// Section 5.2 and the visibility rows of section 10: another tenant, another member and a thread that does not exist all get the same 404;
// the owner's deletion leaves a tombstone that is invisible to every read and permanent for every create, replay and resume.
func TestH6DeleteThreadLeavesAnInvisiblePermanentTombstone(t *testing.T) {
	x := newEraseEnv(t)
	r := x.must(202, "POST", "/v1/agents/assistant/runs", "carol", runBody("ta-del", "my private question"), "Idempotency-Key", "d1")
	id := r["runId"].(string)
	x.drive()
	before := x.must(200, "GET", "/api/v1/usage", "alice", nil)["tokensLast24h"]
	if before == nil || before.(float64) <= 0 {
		t.Fatalf("the run spent no tokens: %v", before)
	}

	// the same 404 for a stranger in the tenant, another tenant and a thread that is not there
	var bodies []string
	for _, who := range []string{"erin", "dave"} {
		st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-del", x.tokens[who], nil)
		if st != 404 {
			t.Fatalf("%s: %d %s", who, st, b)
		}
		bodies = append(bodies, b)
	}
	st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-nothing", x.tokens["carol"], nil)
	if st != 404 {
		t.Fatalf("%d %s", st, b)
	}
	bodies = append(bodies, b)
	for _, other := range bodies[1:] {
		if other != bodies[0] {
			t.Fatalf("the 404 bodies differ: %q and %q", bodies[0], other)
		}
	}
	if x.count(`SELECT count(*) FROM thread_messages WHERE thread_id = 'ta-del'`) == 0 {
		t.Fatal("a stranger's delete removed content")
	}

	if st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-del", x.tokens["carol"], nil); st != 204 {
		t.Fatalf("%d %s", st, b)
	}
	// content gone, tombstones kept
	if x.count(`SELECT count(*) FROM thread_messages WHERE thread_id = 'ta-del'`) != 0 {
		t.Error("messages are left")
	}
	for _, q := range []string{`SELECT count(*) FROM run_events WHERE run_id = $1`, `SELECT count(*) FROM tool_calls WHERE run_id = $1`, `SELECT count(*) FROM run_sources WHERE run_id = $1`} {
		if n := x.count(q, id); n != 0 {
			t.Errorf("%s: %d rows are left", q, n)
		}
	}
	if x.count(`SELECT count(*) FROM runs WHERE id = $1 AND erased_at IS NOT NULL AND input IS NULL AND idempotency_key IS NULL AND failure_message IS NULL AND trace_id IS NULL AND traceparent IS NULL AND status IN ('COMPLETED','CANCELED','FAILED')`, id) != 1 {
		t.Fatal("the run is not a clean tombstone")
	}
	if x.count(`SELECT count(*) FROM threads WHERE id = 'ta-del' AND erased_at IS NOT NULL AND owner = 'carol'`) != 1 {
		t.Fatal("the thread tombstone keeps its owner for a deletion")
	}
	if x.count(`SELECT count(*) FROM run_steps WHERE run_id = $1`, id) == 0 {
		t.Fatal("run_steps must stay as the usage tombstone")
	}
	if after := x.must(200, "GET", "/api/v1/usage", "alice", nil)["tokensLast24h"]; after != before {
		t.Fatalf("deleting a conversation changed the quota: %v then %v", before, after)
	}

	// idempotent
	if st, _ := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-del", x.tokens["carol"], nil); st != 204 {
		t.Fatalf("the repeated delete: %d", st)
	}
	// every read is a 404
	if st, b := rawStatus(t, "GET", x.api.URL+"/v1/threads/ta-del/runs", x.tokens["carol"], nil); st != 200 || !strings.Contains(b, `"runs":[]`) {
		t.Errorf("the run list of a deleted thread: %d %s", st, b)
	}
	for _, p := range []string{"/v1/threads/ta-del", "/v1/threads/ta-del/messages", "/v1/runs/" + id, "/v1/runs/" + id + "/events", "/v1/runs/" + id + "/tool-calls", "/v1/runs/" + id + "/subruns"} {
		if st, b := rawStatus(t, "GET", x.api.URL+p, x.tokens["carol"], nil); st != 404 {
			t.Errorf("GET %s: %d %s", p, st, b)
		}
	}
	if st, _ := rawStatus(t, "POST", x.api.URL+"/v1/runs/"+id+"/cancel", x.tokens["carol"], nil); st != 404 {
		t.Errorf("cancel: %d", st)
	}
	// A2A tasks/get
	rpc := func(who, method string, params any) map[string]any {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": method, "params": params})
		req, _ := http.NewRequest("POST", x.api.URL+"/a2a/agents/assistant", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+x.tokens[who])
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	if res := rpc("carol", "tasks/get", map[string]any{"id": id}); res["error"] == nil || res["error"].(map[string]any)["code"] != -32001.0 {
		t.Errorf("tasks/get: %v", res)
	}

	// create, replay, resume: 410 for ever, for the owner and for anybody else
	// the owner is told 410; another member gets what a live foreign thread id has always got (403 on a run, 409 on a thread), not a hint that it was deleted
	for who, want := range map[string][2]int{"carol": {410, 410}, "erin": {403, 409}} {
		if st, b := rawStatus(t, "POST", x.api.URL+"/v1/agents/assistant/runs", x.tokens[who], runBody("ta-del", "again"), "Idempotency-Key", "d-new-"+who); st != want[0] {
			t.Errorf("%s: create on the tombstoned thread: %d %s", who, st, b)
		}
		if st, b := rawStatus(t, "POST", x.api.URL+"/v1/threads", x.tokens[who], map[string]any{"threadId": "ta-del"}); st != want[1] {
			t.Errorf("%s: POST /v1/threads with the burnt id: %d %s", who, st, b)
		}
	}
	if st, b := rawStatus(t, "POST", x.api.URL+"/v1/agents/assistant/runs", x.tokens["carol"], runBody("ta-del", "my private question"), "Idempotency-Key", "d1"); st != 410 {
		t.Errorf("replay: %d %s", st, b)
	}
	if st, b := rawStatus(t, "POST", x.api.URL+"/ag-ui/agents/assistant", x.tokens["carol"], runBody("ta-del", "again")); st != 410 {
		t.Errorf("ag-ui: %d %s", st, b)
	}
	if res := rpc("carol", "message/send", map[string]any{"message": map[string]any{"kind": "message", "role": "user", "messageId": "m1", "contextId": "ta-del", "parts": []map[string]any{{"kind": "text", "text": "hi"}}}}); res["error"] == nil {
		t.Errorf("message/send on the burnt context: %v", res)
	}
	// resume of the event stream
	req, _ := http.NewRequest("GET", x.api.URL+"/v1/runs/"+id+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+x.tokens["carol"])
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 410 {
		t.Errorf("resume: %d", resp.StatusCode)
	}
	// ... and the purge changes nothing about it
	x.sweepAll()
	if st, _ := rawStatus(t, "POST", x.api.URL+"/v1/agents/assistant/runs", x.tokens["carol"], runBody("ta-del", "again"), "Idempotency-Key", "d-late"); st != 410 {
		t.Errorf("after the sweep: %d", st)
	}
	// the other member's conversation is untouched
	x.must(202, "POST", "/v1/agents/assistant/runs", "erin", runBody("ta-erin", "hello"), "Idempotency-Key", "e1")
}

// The tree: a child and a grandchild thread go with the root, with their runs' content, and nothing of them stays visible.
func TestH6TheTreeIsErasedWithTheRoot(t *testing.T) {
	x := newEraseEnv(t)
	pk := []string{uuid(), uuid(), uuid()}
	x.seed(x.tenantA, "ta-root", "run-root", "carol", "", "AWAITING_SUBAGENT", 0, pk[0])
	x.seed(x.tenantA, "run-child", "run-child", "carol", "run-root", "AWAITING_SUBAGENT", 1, pk[1])
	x.seed(x.tenantA, "run-grand", "run-grand", "carol", "run-child", "RUNNING", 2, pk[2])
	x.seed(x.tenantA, "ta-other", "run-other", "carol", "", "COMPLETED", 0, uuid()) // another thread of the same member stays
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-root"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"run-root", "run-child", "run-grand"} {
		if x.count(`SELECT count(*) FROM runs WHERE id = $1 AND erased_at IS NOT NULL AND status IN ('COMPLETED','FAILED','CANCELED') AND lease_until IS NULL AND fencing_epoch > 1`, id) != 1 {
			t.Errorf("run %s is not a fenced, terminal tombstone", id)
		}
		if x.count(`SELECT count(*) FROM thread_messages WHERE run_id = $1`, id)+x.count(`SELECT count(*) FROM run_events WHERE run_id = $1`, id)+x.count(`SELECT count(*) FROM tool_calls WHERE run_id = $1`, id) != 0 {
			t.Errorf("run %s still has content", id)
		}
		if x.count(`SELECT count(*) FROM run_steps WHERE run_id = $1`, id) != 1 {
			t.Errorf("run %s lost its usage row", id)
		}
		if st, _ := rawStatus(t, "GET", x.api.URL+"/v1/runs/"+id, x.tokens["carol"], nil); st != 404 {
			t.Errorf("GET run %s: %d", id, st)
		}
	}
	for _, th := range []string{"ta-root", "run-child", "run-grand"} {
		if x.count(`SELECT count(*) FROM threads WHERE id = $1 AND erased_at IS NOT NULL`, th) != 1 {
			t.Errorf("thread %s is not a tombstone", th)
		}
		if st, _ := rawStatus(t, "POST", x.api.URL+"/v1/agents/assistant/runs", x.tokens["carol"], runBody(th, "x"), "Idempotency-Key", "reuse-"+th); st != 410 {
			t.Errorf("reuse of %s: %d", th, st)
		}
	}
	if x.count(`SELECT count(*) FROM thread_messages WHERE thread_id = 'ta-other'`) != 1 || x.count(`SELECT count(*) FROM runs WHERE id = 'run-other' AND erased_at IS NULL`) != 1 {
		t.Fatal("another thread of the member was touched")
	}
	// a child thread is not deletable on its own
	if st, _ := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/run-child", x.tokens["carol"], nil); st != 404 && st != 204 {
		t.Errorf("deleting a child thread: %d", st)
	}
}

// Barrier against the run lifecycle: a run mid-step when the barrier lands. Lease expiry and re-claim, Release, ExpireConfirmations, a
// child ending and a decision all try to requeue or write; all are fenced and the run stays terminal.
func TestH6TheBarrierFencesTheRunLifecycle(t *testing.T) {
	x := newEraseEnv(t)
	ctx := context.Background()
	x.seed(x.tenantA, "ta-bar", "run-bar", "carol", "", "QUEUED", 0, "")
	c, err := x.store.Claim(ctx, "w1", 30*time.Second)
	if err != nil || c == nil || c.RunID != "run-bar" {
		t.Fatalf("%v %+v", err, c)
	}
	// a run waiting for a child, whose child is mid-step too
	x.seed(x.tenantA, "ta-par", "run-par", "erin", "", "AWAITING_SUBAGENT", 0, "")
	x.seed(x.tenantA, "run-kid", "run-kid", "erin", "run-par", "QUEUED", 1, "")
	kid, err := x.store.Claim(ctx, "w2", 30*time.Second)
	if err != nil || kid == nil || kid.RunID != "run-kid" {
		t.Fatalf("%v %+v", err, kid)
	}
	// a run waiting for a confirmation that is about to expire
	x.seed(x.tenantA, "ta-conf", "run-conf", "carol", "", "AWAITING_INPUT", 0, "")

	for _, th := range []struct{ owner, id string }{{"carol", "ta-bar"}, {"erin", "ta-par"}, {"carol", "ta-conf"}} {
		if err := x.er.DeleteThread(ctx, x.tenantA, th.owner, th.id); err != nil {
			t.Fatal(err)
		}
	}
	fenced := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, run.ErrFenced) {
			t.Errorf("%s: want ErrFenced, got %v", what, err)
		}
	}
	fenced("Heartbeat", x.store.Heartbeat(ctx, c, 30*time.Second))
	fenced("Release", x.store.Release(ctx, c))
	fenced("AppendEvents", x.store.AppendEvents(ctx, c, nil))
	_, err = x.store.CancelRequested(ctx, c)
	fenced("CancelRequested", err)
	fenced("Finish", x.store.Finish(ctx, c, run.StatusCompleted, "", "", nil))
	fenced("Finish with a parent", x.store.Finish(ctx, kid, run.StatusCompleted, "", "", nil))
	_, err = x.store.Context(ctx, c)
	fenced("Context", err)
	// the lease runs out and another worker looks for work: nothing
	x.store.Now = func() time.Time { return time.Now().Add(time.Hour) }
	defer func() { x.store.Now = nil }()
	x.exec(`UPDATE runs SET lease_until = now() - interval '1 minute' WHERE id IN ('run-bar', 'run-kid')`)
	if c2, err := x.store.Claim(ctx, "w3", 30*time.Second); err != nil || c2 != nil {
		t.Fatalf("a worker re-claimed an erased run: %v %+v", err, c2)
	}
	n, err := x.store.ExpireConfirmations(ctx)
	if err != nil || n != 0 {
		t.Fatalf("ExpireConfirmations: %d %v", n, err)
	}
	if _, err := x.store.DecideToolCall(ctx, x.tenantA, "carol", "run-conf", "call-run-conf", "confirm"); err == nil {
		t.Fatal("a decision on an erased run was accepted")
	}
	for _, id := range []string{"run-bar", "run-kid", "run-par", "run-conf"} {
		if got := x.scalar(`SELECT status FROM runs WHERE id = $1`, id); got == "QUEUED" || got == "RUNNING" || got == "AWAITING_INPUT" || got == "AWAITING_SUBAGENT" {
			t.Errorf("run %s was put back: %s", id, got)
		}
	}
	if x.count(`SELECT count(*) FROM run_events WHERE run_id IN ('run-bar','run-kid','run-par','run-conf')`) != 0 {
		t.Error("a fenced write left an event behind")
	}
}

// A confirmation racing the barrier: committed before it, the tool still never runs (nothing claims the run); after it, the decision fails.
func TestH6AConfirmationRacingTheBarrier(t *testing.T) {
	x := newEraseEnv(t)
	echoes := func() int {
		n := 0
		for _, c := range x.mcp.Calls() {
			if c.Name == "echo" {
				n++
			}
		}
		return n
	}
	pending := func(thread, key string) (string, string) {
		r := x.must(202, "POST", "/v1/agents/assistant/runs", "carol", runBody(thread, "echo this"), "Idempotency-Key", key)
		x.drive()
		id := r["runId"].(string)
		calls := x.must(200, "GET", "/v1/runs/"+id+"/tool-calls", "carol", nil)["toolCalls"].([]any)
		return id, calls[0].(map[string]any)["toolCallId"].(string)
	}
	x.must(200, "PUT", "/api/v1/policy", "alice", map[string]any{"maxConcurrentRuns": 0, "tokensPerDay": 0, "maxTokensPerRun": 0})
	// 1. the confirmation lands first; the barrier follows before a worker looks at the run
	id1, call1 := pending("ta-race1", "r1")
	x.must(200, "POST", "/v1/runs/"+id1+"/tool-calls/"+call1+"/decide", "carol", map[string]any{"decision": "confirm"})
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-race1"); err != nil {
		t.Fatal(err)
	}
	x.drive()
	if echoes() != 0 {
		t.Fatal("the confirmed tool ran after the barrier")
	}
	// 2. the barrier first; the decision is refused
	id2, call2 := pending("ta-race2", "r2")
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-race2"); err != nil {
		t.Fatal(err)
	}
	if st, _ := rawStatus(t, "POST", x.api.URL+"/v1/runs/"+id2+"/tool-calls/"+call2+"/decide", x.tokens["carol"], map[string]any{"decision": "confirm"}); st != 404 {
		t.Fatalf("a decision after the barrier: %d", st)
	}
	x.drive()
	if echoes() != 0 {
		t.Fatal("a tool ran for an erased run")
	}
	// 3. both at once, many times: whatever the order, nothing is queued or running afterwards and no tool ran
	// (every run is made waiting first: a worker driven while an earlier pair is still racing would legitimately run a confirmation that
	// committed before its barrier)
	type pair struct{ th, id, call string }
	var pairs []pair
	for i := 0; i < 12; i++ {
		th, key := fmt.Sprintf("ta-race-%d", i), fmt.Sprintf("rr-%d", i)
		id, call := pending(th, key)
		pairs = append(pairs, pair{th, id, call})
	}
	var wg sync.WaitGroup
	for _, p := range pairs {
		p := p
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = rawStatus(t, "POST", x.api.URL+"/v1/runs/"+p.id+"/tool-calls/"+p.call+"/decide", x.tokens["carol"], map[string]any{"decision": "confirm"})
		}()
		go func() {
			defer wg.Done()
			if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", p.th); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	x.drive()
	if echoes() != 0 {
		t.Fatal("a tool ran after a delete that raced its confirmation")
	}
	if n := x.count(`SELECT count(*) FROM runs WHERE erased_at IS NOT NULL AND status IN ('QUEUED','RUNNING','AWAITING_INPUT','AWAITING_SUBAGENT')`); n != 0 {
		t.Fatalf("%d erased runs are not terminal", n)
	}
}

// An open stream gets an end event and closes; a resume is a 410.
func TestH6AnOpenStreamEndsWhenTheThreadIsDeleted(t *testing.T) {
	x := newEraseEnv(t)
	r := x.must(202, "POST", "/v1/agents/assistant/runs", "carol", runBody("ta-sse", "hello"), "Idempotency-Key", "s1") // queued, never driven: the stream stays open
	id := r["runId"].(string)
	req, _ := http.NewRequest("GET", x.api.URL+"/v1/runs/"+id+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+x.tokens["carol"])
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err, resp)
	}
	defer resp.Body.Close()
	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	select {
	case l := <-lines:
		if !strings.HasPrefix(l, "id:") && !strings.HasPrefix(l, "data:") {
			t.Fatalf("first line %q", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no first event")
	}
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-sse"); err != nil {
		t.Fatal(err)
	}
	var last string
	deadline := time.After(5 * time.Second)
	for done := false; !done; {
		select {
		case l, ok := <-lines:
			if !ok {
				done = true
				break
			}
			if strings.HasPrefix(l, "data:") {
				last = l
			}
		case <-deadline:
			t.Fatal("the stream is still open after the thread was deleted")
		}
	}
	if !strings.Contains(last, `"RUN_ERROR"`) || !strings.Contains(last, "ERASED") {
		t.Fatalf("the last event is %q", last)
	}
}

// remember: the guard the harness asks before every attempt.
func TestH6TheRememberGuardSeesTheBarrier(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-mem", "run-mem", "carol", "", "COMPLETED", 0, "")
	if erased, err := x.store.RunErased(context.Background(), x.tenantA, "run-mem"); err != nil || erased {
		t.Fatalf("%v %v", err, erased)
	}
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-mem"); err != nil {
		t.Fatal(err)
	}
	if erased, err := x.store.RunErased(context.Background(), x.tenantA, "run-mem"); err != nil || !erased {
		t.Fatalf("%v %v", err, erased)
	}
	if erased, _ := x.store.RunErased(context.Background(), x.tenantB, "run-mem"); erased {
		t.Fatal("another tenant sees the tombstone")
	}
}

// The outbox: package ids and run refs of the whole tree are collected before the purge, survive a restart, are retried while the CMI
// fails, are sent twice (the second time after the settling delay, for a memory write that was in flight) and are scrubbed once delivered.
func TestH6TheOutboxSurvivesARestartAndRetriesTheCMI(t *testing.T) {
	x := newEraseEnv(t)
	ctx := context.Background()
	pk := []string{uuid(), uuid(), uuid()}
	x.seed(x.tenantA, "ta-ob", "run-ob1", "carol", "", "COMPLETED", 0, pk[0])
	x.seed(x.tenantA, "run-ob2", "run-ob2", "carol", "run-ob1", "COMPLETED", 1, pk[1])
	x.exec(`INSERT INTO run_events (tenant_id, run_id, seq, type, payload) VALUES ($1, 'run-ob2', 3, 'CUSTOM', jsonb_build_object('name', 'idp.host/context.package', 'value', jsonb_build_object('packageId', $2::text)))`, x.tenantA, pk[2])
	refreshed := uuid()
	x.exec(`INSERT INTO run_events (tenant_id, run_id, seq, type, payload) VALUES ($1, 'run-ob1', 3, 'CUSTOM', jsonb_build_object('name', 'idp.host/context.stale', 'value', jsonb_build_object('packageId', $2::text, 'refreshedPackageId', $3::text)))`, x.tenantA, pk[0], refreshed)
	x.cmi.failing.Store(true)
	if err := x.er.DeleteThread(ctx, x.tenantA, "carol", "ta-ob"); err != nil {
		t.Fatalf("a failing CMI must not fail the member's delete: %v", err)
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) == 0 {
		t.Fatal("nothing is queued for the CMI")
	}
	_, _ = x.er.Sweep(ctx) // the CMI fails: retried, not lost
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) == 0 || x.count(`SELECT coalesce(max(attempts), 0) FROM cmi_redaction_outbox`) == 0 {
		t.Fatal("the failed attempt was not recorded, or the entry was dropped")
	}
	// a restart: a new process with a new pool finds the entries
	x.er.Close()
	x.er = x.openEraser()
	x.cmi.failing.Store(false)
	time.Sleep(120 * time.Millisecond) // past the backoff and the settling delay
	x.sweepAll()
	packages, refs, n := x.cmi.seen()
	for _, p := range append(pk, refreshed) {
		if !packages[p] {
			t.Errorf("package %s was not redacted", p)
		}
	}
	for _, id := range []string{"run-ob1", "run-ob2"} {
		if !refs["run:"+id] {
			t.Errorf("run:%s was not sent", id)
		}
	}
	if n < 2 {
		t.Errorf("%d requests: the second, settled delivery is missing", n)
	}
	for _, r := range x.cmi.requests {
		if r.Bearer != "host-service-token" {
			t.Errorf("the HOST's own credential was not used: %q", r.Bearer)
		}
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) != 0 {
		t.Error("entries are still pending")
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE cardinality(package_ids) > 0 OR cardinality(run_refs) > 0`) != 0 {
		t.Error("a delivered entry still names ids")
	}
}

// ---- subject erasure ----------------------------------------------------------------------------------------------------------------

func (x *eenv) erase(who, subject, key string) (int, map[string]any) {
	return x.call("POST", "/api/v1/erasures", who, map[string]any{"subject": subject, "reason": "request of the data subject"}, "Idempotency-Key", key)
}

func TestH6ErasureLifecycle(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-l1", "run-l1", "carol", "", "COMPLETED", 0, uuid())

	// roles: only the eraser; the administrator and the member cannot
	for _, who := range []string{"alice", "carol", "bob"} {
		if st, _ := x.erase(who, "carol", "k0"); st != 403 {
			t.Errorf("%s: %d", who, st)
		}
	}
	if st, _ := x.call("POST", "/api/v1/erasures", "eve", map[string]any{"subject": "carol", "reason": "r"}); st != 422 && st != 400 {
		t.Errorf("no Idempotency-Key: %d", st)
	}
	// self-erasure
	if st, _ := x.erase("eve", "eve", "self"); st != 409 {
		t.Errorf("self-erasure: %d", st)
	}
	st, er := x.erase("eve", "carol", "k1")
	if st != 201 || er["status"] != "awaiting_approval" || er["erasureId"] == nil || er["domains"] == nil {
		t.Fatalf("%d %v", st, er)
	}
	id := er["erasureId"].(string)
	if strings.Contains(fmt.Sprint(er), "carol") {
		t.Errorf("the response names the subject: %v", er)
	}
	// idempotent: the same key, another key, the same subject
	for _, key := range []string{"k1", "k2"} {
		if st, again := x.erase("eve", "carol", key); st != 200 || again["erasureId"] != id {
			t.Errorf("repeat with %s: %d %v", key, st, again)
		}
	}
	if st, _ := x.erase("eve", "erin", "k1"); st != 409 {
		t.Errorf("a key used for another subject: %d", st)
	}
	// the subject is an HMAC under a tenant key, the reason a digest
	rec := x.scalar(`SELECT subject_hmac FROM erasures WHERE id = $1`, id)
	if rec == "" || strings.Contains(rec, "carol") || rec != x.keys.SubjectHMAC(x.tenantA, "carol") || rec == x.keys.SubjectHMAC(x.tenantB, "carol") {
		t.Errorf("subject_hmac %q", rec)
	}
	// nothing is erased before the approval
	x.sweepAll()
	if x.count(`SELECT count(*) FROM runs WHERE id = 'run-l1' AND erased_at IS NULL`) != 1 {
		t.Fatal("erased before the approval")
	}
	// four eyes
	if st, _ := x.call("POST", "/api/v1/erasures/"+id+"/approve", "eve", nil); st != 409 && st != 403 {
		t.Errorf("approval by the requester: %d", st)
	}
	if st, _ := x.call("POST", "/api/v1/erasures/"+id+"/approve", "carol", nil); st != 403 {
		t.Errorf("approval by a member: %d", st)
	}
	if st, _ := x.call("POST", "/api/v1/erasures/"+id+"/approve", "grace", nil); st != 404 {
		t.Errorf("approval from another tenant: %d", st)
	}
	if st, _ := x.call("GET", "/api/v1/erasures/"+id, "grace", nil); st != 404 {
		t.Errorf("GET from another tenant: %d", st)
	}
	if st, got := x.call("POST", "/api/v1/erasures/"+id+"/approve", "frank", nil); st != 200 || got["status"] != "pending" {
		t.Fatalf("%d %v", st, got)
	}
	if st, got := x.call("POST", "/api/v1/erasures/"+id+"/approve", "frank", nil); st != 200 || got["status"] == "awaiting_approval" {
		t.Fatalf("the repeated approval: %d %v", st, got)
	}
	x.sweepAll()
	st, got := x.call("GET", "/api/v1/erasures/"+id, "eve", nil)
	if st != 200 || got["status"] != "verified" {
		t.Fatalf("%d %v", st, got)
	}
	if got["approvedBy"] != "frank" || got["requestedBy"] != "eve" {
		t.Errorf("%v", got)
	}
	// a repeat after verification returns the record, not a new erasure
	if st, again := x.erase("frank", "carol", "k9"); st != 200 || again["erasureId"] != id {
		t.Errorf("%d %v", st, again)
	}
	// an erasure when there is nothing to erase still verifies (no 404)
	st, nothing := x.erase("eve", "nobody-at-all", "k3")
	if st != 201 {
		t.Fatalf("%d %v", st, nothing)
	}
	x.call("POST", "/api/v1/erasures/"+nothing["erasureId"].(string)+"/approve", "frank", nil)
	x.sweepAll()
	if _, got := x.call("GET", "/api/v1/erasures/"+nothing["erasureId"].(string), "eve", nil); got["status"] != "verified" {
		t.Errorf("an empty erasure: %v", got)
	}
}

func TestH6TwoConcurrentRequestsMakeOneErasure(t *testing.T) {
	x := newEraseEnv(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	created, ids := 0, map[string]bool{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			who := []string{"eve", "frank"}[i%2]
			st, body := x.call("POST", "/api/v1/erasures", who, map[string]any{"subject": "carol", "reason": "r"}, "Idempotency-Key", fmt.Sprintf("conc-%d", i))
			mu.Lock()
			defer mu.Unlock()
			if st == 201 {
				created++
			} else if st != 200 {
				t.Errorf("%d %v", st, body)
			}
			if id, ok := body["erasureId"].(string); ok {
				ids[id] = true
			}
		}(i)
	}
	wg.Wait()
	if created != 1 || len(ids) != 1 || x.count(`SELECT count(*) FROM erasures`) != 1 {
		t.Fatalf("created %d, %d ids, %d rows", created, len(ids), x.count(`SELECT count(*) FROM erasures`))
	}
}

// leaks scans every table of the schema (as the schema owner, independently of the HOST's own verification) for the needles, leaving out
// what is declared: the accountability records (section 9), the erasure's own records, and the key columns of the tombstones that must
// stay (a run's id and thread, a thread's id, the usage rows' run id).
func (x *eenv) leaks(needles []string) []string {
	x.t.Helper()
	skip := map[string]bool{"agents": true, "agent_releases": true, "skills": true, "skill_releases": true, "tenant_policies": true, "evaluations": true, "audit_events": true,
		"erasures": true, "thread_deletions": true, "cmi_redaction_outbox": true, "schema_migrations": true, "tenants": true}
	keys := map[string][]string{"runs": {"id", "thread_id", "parent_run_id"}, "threads": {"id"}, "run_steps": {"run_id"}}
	rows := x.query(`SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY 1`)
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	var out []string
	for _, tb := range tables {
		if skip[tb] {
			continue
		}
		for _, needle := range needles {
			k := keys[tb]
			if k == nil {
				k = []string{}
			}
			n := x.count(fmt.Sprintf(`SELECT count(*) FROM %s t WHERE strpos((to_jsonb(t) - $1::text[])::text, $2) > 0`, tb), k, needle)
			if n > 0 {
				out = append(out, fmt.Sprintf("%s holds %q (%d rows)", tb, needle, n))
			}
		}
	}
	return out
}

func TestH6ErasureScanFindsNothingExceptTheDeclaredRecords(t *testing.T) {
	x := newEraseEnv(t)
	ctx := context.Background()
	// carol: a conversation tree, a session, a decided tool call, sealed credentials
	sess := x.must(201, "POST", "/v1/sessions", "carol", map[string]any{"title": "carol's private title"})
	x.exec(`INSERT INTO threads (tenant_id, id, owner, session_id) VALUES ($1, 'ta-sess', 'carol', $2)`, x.tenantA, sess["sessionId"])
	x.seed(x.tenantA, "ta-c1", "run-c1", "carol", "", "AWAITING_SUBAGENT", 0, uuid())
	x.seed(x.tenantA, "run-c2", "run-c2", "carol", "run-c1", "COMPLETED", 1, uuid())
	x.seed(x.tenantA, "ta-c3", "run-c3", "carol", "", "COMPLETED", 0, uuid())
	x.exec(`UPDATE tool_calls SET decided_by = 'carol', decided_at = now() WHERE run_id = 'run-c3'`)
	x.exec(`INSERT INTO run_sources (tenant_id, run_id, doc) VALUES ($1, 'run-c3', '{"items":[{"n":1,"title":"a page carol read","url":"http://x"}]}')`, x.tenantA)
	x.exec(`INSERT INTO citation_counters (tenant_id, thread_id, next) VALUES ($1, 'ta-c3', 3)`, x.tenantA)
	x.exec(`INSERT INTO citation_known (tenant_id, thread_id, key, n) VALUES ($1, 'ta-c3', 'web:carol-page', 1)`, x.tenantA)
	sealed, _ := x.store.Box.Seal([]byte("carol-secret-token"))
	x.exec(`UPDATE runs SET credential = $1, credential_refresh = $1, file_tickets = $1, cmi_credential = $1 WHERE id = 'run-c1'`, sealed)
	// erin stays; bob (an administrator) is accountable for a rejection and has a conversation of his own
	x.seed(x.tenantA, "ta-erin", "run-erin", "erin", "", "COMPLETED", 0, uuid())
	x.seed(x.tenantA, "ta-bob", "run-bob", "bob", "", "COMPLETED", 0, uuid())
	x.must(201, "POST", "/api/v1/agents/assistant/releases", "alice", nil)
	rel := x.scalar(`SELECT id::text FROM agent_releases WHERE status = 'CANDIDATE' LIMIT 1`)
	x.must(200, "POST", "/api/v1/releases/"+rel+"/reject", "bob", map[string]any{"reason": "bob thinks the prompt mentions Mallory Q. Person"})

	erasure := func(subject, key string) string {
		_, er := x.erase("eve", subject, key)
		id := er["erasureId"].(string)
		x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
		x.sweepAll()
		got := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil)
		if got["status"] != "verified" {
			t.Fatalf("%s: %v", subject, got)
		}
		return id
	}
	needles := []string{"carol", "ta-c1", "ta-c3", "ta-sess", "run-c1", "run-c2", "run-c3", "run-c2", sess["sessionId"].(string)}
	erasure("carol", "c-1")
	if l := x.leaks(needles); len(l) > 0 {
		t.Fatalf("after the erasure of carol: %s", strings.Join(l, "\n"))
	}
	// the erasure record is the processing record: HMAC, requester, approver, reason digest, domains; no subject
	row := x.scalar(`SELECT to_jsonb(e)::text FROM erasures e LIMIT 1`)
	if strings.Contains(row, "carol") || !strings.Contains(row, "eve") || !strings.Contains(row, "frank") {
		t.Errorf("the erasure record: %s", row)
	}
	// erin's conversation is whole
	if x.count(`SELECT count(*) FROM thread_messages WHERE thread_id = 'ta-erin'`) != 1 || x.count(`SELECT count(*) FROM runs WHERE id = 'run-erin' AND erased_at IS NULL`) != 1 {
		t.Fatal("another member's conversation was touched")
	}
	// the session list and the usage
	if x.count(`SELECT count(*) FROM sessions WHERE owner = 'carol'`) != 0 {
		t.Error("the session titles stay")
	}
	if x.count(`SELECT count(*) FROM run_steps WHERE run_id IN ('run-c1','run-c2','run-c3')`) != 3 {
		t.Error("the usage rows were not kept")
	}
	// the tombstones accept nothing: the owner is no longer known, so the answer is the one for somebody else's thread (never a create)
	if st, _ := rawStatus(t, "POST", x.api.URL+"/v1/agents/assistant/runs", x.tokens["carol"], runBody("ta-c3", "again"), "Idempotency-Key", "late"); st != 403 {
		t.Errorf("after the subject's erasure: %d", st)
	}

	// the accountability records: kept, with the free text scrubbed (section 9)
	erasure("bob", "b-1")
	if x.count(`SELECT count(*) FROM audit_events WHERE subject = 'bob' AND action = 'release.reject'`) != 1 {
		t.Error("the accountability record (who rejected) was removed")
	}
	if x.count(`SELECT count(*) FROM audit_events WHERE detail::text LIKE '%Mallory%'`) != 0 {
		t.Error("the free text of the rejection is still in the audit")
	}
	if x.count(`SELECT count(*) FROM agent_releases WHERE approved_by = 'bob'`) == 0 {
		t.Error("the authorship records must stay")
	}
	if l := x.leaks([]string{"bob", "ta-bob", "run-bob"}); len(l) > 0 {
		t.Fatalf("after the erasure of bob: %s", strings.Join(l, "\n"))
	}
	_ = ctx
}

// The credentials domain: the sealed refresh token is revoked at the authorization server (retried until it is), then cleared.
func TestH6ErasureRevokesTheRefreshTokenAndClearsTheSealedCredentials(t *testing.T) {
	x := newEraseEnv(t)
	x.publish("session-agent", definition("session", []string{"sum"}, nil))
	r := x.must(202, "POST", "/v1/agents/session-agent/runs", "carol", runBody("ta-cred", "please sum"), "Idempotency-Key", "cr1") // not driven: the credentials are still sealed with it
	id := r["runId"].(string)
	if x.count(`SELECT count(*) FROM runs WHERE id = $1 AND credential_refresh IS NOT NULL`, id) != 1 {
		t.Fatal("no sealed refresh token to erase")
	}
	_, er := x.erase("eve", "carol", "cr")
	eid := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+eid+"/approve", "frank", nil)
	x.revokeFail.Store(true)
	x.sweepAll()
	got := x.must(200, "GET", "/api/v1/erasures/"+eid, "eve", nil)
	if got["status"] == "verified" {
		t.Fatal("verified while the refresh token is not revoked")
	}
	if d := got["domains"].(map[string]any)["credentials"]; d == nil || d.(map[string]any)["status"] == "done" {
		t.Fatalf("the credentials domain: %v", got["domains"])
	}
	if x.count(`SELECT count(*) FROM runs WHERE id = $1 AND credential IS NULL AND credential_refresh IS NULL AND cmi_credential IS NULL AND file_tickets IS NULL`, id) != 1 {
		t.Error("the sealed credentials of the run are not cleared")
	}
	x.revokeFail.Store(false)
	time.Sleep(150 * time.Millisecond)
	x.sweepAll()
	got = x.must(200, "GET", "/api/v1/erasures/"+eid, "eve", nil)
	if got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	x.revMu.Lock()
	defer x.revMu.Unlock()
	if len(x.revoked) != 1 || x.revoked[0] != "gateway:session:rt-session" {
		t.Fatalf("revoked at the authorization server: %v", x.revoked)
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE sealed IS NOT NULL`) != 0 {
		t.Error("a sealed token stays in the outbox after it was revoked")
	}
}

func sorted(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var _ = reflect.DeepEqual

// ---- review fixes ---------------------------------------------------------------------------------------------------------------------

// A subject who deleted a conversation before can be erased: the deleted tombstones kept the owner, and the verification found it.
func TestH6ASubjectWhoDeletedAConversationCanBeErased(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-gone", "run-gone", "carol", "", "COMPLETED", 0, uuid())
	x.seed(x.tenantA, "ta-live", "run-live", "carol", "", "COMPLETED", 0, uuid())
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-gone"); err != nil {
		t.Fatal(err)
	}
	_, er := x.erase("eve", "carol", "del-then-erase")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	x.sweepAll()
	if got := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if x.count(`SELECT count(*) FROM threads WHERE owner = 'carol'`)+x.count(`SELECT count(*) FROM runs WHERE owner = 'carol'`) != 0 {
		t.Fatal("a tombstone still names the subject")
	}
	if l := x.leaks([]string{"carol", "ta-live", "run-live"}); len(l) > 0 {
		t.Fatal(strings.Join(l, "\n"))
	}
	// a deletion racing the erasure: whatever the order, the erasure ends verified
	for i := 0; i < 6; i++ {
		th, rn := fmt.Sprintf("ta-race-del-%d", i), fmt.Sprintf("run-race-del-%d", i)
		x.seed(x.tenantA, th, rn, "dora", "", "COMPLETED", 0, uuid())
		_, er := x.erase("eve", "dora", fmt.Sprintf("race-%d", i))
		eid := er["erasureId"].(string)
		x.must(200, "POST", "/api/v1/erasures/"+eid+"/approve", "frank", nil)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = x.er.DeleteThread(context.Background(), x.tenantA, "dora", th) }()
		go func() { defer wg.Done(); _, _ = x.er.Sweep(context.Background()) }()
		wg.Wait()
		x.sweepAll()
		if got := x.must(200, "GET", "/api/v1/erasures/"+eid, "eve", nil); got["status"] != "verified" {
			t.Fatalf("round %d: %v", i, got)
		}
		x.exec(`DELETE FROM erasures WHERE id = $1`, eid) // the next round erases the same subject name again
	}
}

// A model call that ends after its conversation was deleted still counts its tokens (the quota cannot be dodged by deleting).
func TestH6TheTokensOfAFencedStepStillCountForTheQuota(t *testing.T) {
	x := newEraseEnv(t)
	ctx := context.Background()
	x.seed(x.tenantA, "ta-fq", "run-fq", "carol", "", "QUEUED", 0, "")
	x.exec(`DELETE FROM run_steps WHERE run_id = 'run-fq'`)
	c, err := x.store.Claim(ctx, "w1", 30*time.Second)
	if err != nil || c == nil {
		t.Fatal(err, c)
	}
	start, _, err := x.store.StartStep(ctx, c, 10, 0, "fake", "fake-1")
	if err != nil {
		t.Fatal(err)
	}
	before := x.count(`SELECT coalesce(sum(prompt_tokens + completion_tokens), 0) FROM run_steps WHERE run_id = 'run-fq'`)
	if err := x.er.DeleteThread(ctx, x.tenantA, "carol", "ta-fq"); err != nil {
		t.Fatal(err)
	}
	err = x.store.FinishStep(ctx, c, run.Step{Step: start.Step, Provider: "fake", Model: "fake-1", PromptTokens: 30, CompletionTokens: 20, Latency: 800 * time.Millisecond, StopReason: "stop"}, nil)
	if !errors.Is(err, run.ErrFenced) {
		t.Fatalf("the worker must still be told it is fenced: %v", err)
	}
	if got := x.count(`SELECT coalesce(sum(prompt_tokens + completion_tokens), 0) FROM run_steps WHERE run_id = 'run-fq'`); got != before+50 {
		t.Fatalf("usage %d then %d: the tokens of the fenced call were not recorded", before, got)
	}
	if x.count(`SELECT coalesce(max(latency_ms), 0) FROM run_steps WHERE run_id = 'run-fq'`) != 800 {
		t.Error("the timing was not recorded")
	}
	// another worker's, or an already finished step, is not written
	other := *c
	other.WorkerID = "w-other"
	_ = x.store.FinishStep(ctx, &other, run.Step{Step: start.Step, Provider: "fake", Model: "fake-1", PromptTokens: 1000, CompletionTokens: 1000}, nil)
	if got := x.count(`SELECT coalesce(sum(prompt_tokens + completion_tokens), 0) FROM run_steps WHERE run_id = 'run-fq'`); got != before+50 {
		t.Fatalf("a second or foreign write changed the usage: %d", got)
	}
}

// With no CMI there are no packages or memories to redact: the domain is done and no outbox rows are made.
func TestH6AnErasureVerifiesWithoutACMI(t *testing.T) {
	x := newEraseEnv(t)
	x.er.Redact = nil
	x.seed(x.tenantA, "ta-nocmi", "run-nocmi", "carol", "", "COMPLETED", 0, uuid())
	_, er := x.erase("eve", "carol", "nocmi")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	x.sweepAll()
	got := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil)
	if got["status"] != "verified" || got["domains"].(map[string]any)["cmi_redactions"].(map[string]any)["status"] != "done" {
		t.Fatalf("%v", got)
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE kind = 'cmi'`) != 0 {
		t.Error("rows were queued for a CMI that is not there")
	}
	x.seed(x.tenantA, "ta-nocmi2", "run-nocmi2", "erin", "", "COMPLETED", 0, uuid())
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "erin", "ta-nocmi2"); err != nil || x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE kind = 'cmi'`) != 0 {
		t.Fatalf("a deletion without a CMI: %v", err)
	}
}

// Evaluation runs are accountability records (section 9): their threads cannot be deleted as conversations, and a subject erasure keeps the
// evaluation runs together with the runs under them.
func TestH6EvaluationRunsAreNotConversations(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-eval", "run-eval", "bob", "", "COMPLETED", 0, "")
	x.exec(`UPDATE runs SET purpose = 'evaluation' WHERE id = 'run-eval'`)
	x.seed(x.tenantA, "run-evkid", "run-evkid", "bob", "run-eval", "COMPLETED", 1, "")
	x.seed(x.tenantA, "ta-bobs", "run-bobs", "bob", "", "COMPLETED", 0, uuid())
	st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-eval", x.tokens["bob"], nil)
	_, other := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-nothing", x.tokens["bob"], nil)
	if st != 404 || b != other {
		t.Fatalf("deleting an evaluation thread: %d %s (want the 404 of a thread that is not yours: %s)", st, b, other)
	}
	if x.count(`SELECT count(*) FROM runs WHERE id IN ('run-eval', 'run-evkid') AND erased_at IS NULL`) != 2 {
		t.Fatal("an evaluation run was tombstoned")
	}
	_, er := x.erase("eve", "bob", "ev-1")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	x.sweepAll()
	if got := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if x.count(`SELECT count(*) FROM runs WHERE id IN ('run-eval', 'run-evkid') AND erased_at IS NULL`) != 2 || x.count(`SELECT count(*) FROM thread_messages WHERE run_id IN ('run-eval', 'run-evkid')`) != 2 {
		t.Fatal("the evaluation run and its child were not kept together")
	}
	if x.count(`SELECT count(*) FROM runs WHERE id = 'run-bobs' AND erased_at IS NOT NULL`) != 1 {
		t.Fatal("the subject's own conversation was kept")
	}
}

// Every run of the thread is sent as a run ref (a run that wrote facts has refs "run:<id>/fact/<key>", which the CMI matches under "run:<id>").
func TestH6EveryRunOfAThreadIsSentAsARunRef(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-facts", "run-f1", "carol", "", "COMPLETED", 0, "")
	x.seed(x.tenantA, "ta-facts", "run-f2", "carol", "", "COMPLETED", 0, "")
	x.seed(x.tenantA, "run-f3", "run-f3", "carol", "run-f2", "COMPLETED", 1, "")
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-facts"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	x.sweepAll()
	_, refs, _ := x.cmi.seen()
	for _, id := range []string{"run-f1", "run-f2", "run-f3"} {
		if !refs["run:"+id] {
			t.Errorf("run:%s was not sent", id)
		}
	}
	for r := range refs {
		if strings.Contains(r, "/fact/") {
			t.Errorf("a fact-level ref was sent: %s", r)
		}
	}
}

// The CMI service credential is the tenant's: each redaction is made for the tenant of its outbox row; a tenant with no credential is an error
// that is retried, never counted as done.
func TestH6RedactionsUseTheirTenantsCredential(t *testing.T) {
	x := newEraseEnv(t)
	x.cmiTokens[x.tenantB] = "tok-B"
	x.seed(x.tenantA, "ta-ten", "run-ta", "carol", "", "COMPLETED", 0, uuid())
	x.seed(x.tenantB, "tb-ten", "run-tb", "dave", "", "COMPLETED", 0, uuid())
	_ = x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-ten")
	delete(x.cmiTokens, x.tenantB)
	if err := x.er.DeleteThread(context.Background(), x.tenantB, "dave", "tb-ten"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	x.sweepAll()
	_, refsSeen, _ := x.cmi.seen()
	if !refsSeen["run:run-ta"] || refsSeen["run:run-tb"] {
		t.Fatalf("%v", refsSeen)
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE tenant_id = $1 AND done_at IS NULL`, x.tenantB) == 0 || x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE tenant_id = $1 AND done_at IS NULL`, x.tenantA) != 0 {
		t.Fatal("a row of a tenant without a credential was counted as done, or the other tenant's was held back")
	}
	x.tokMu.Lock()
	x.cmiTokens[x.tenantB] = "tok-B"
	x.tokMu.Unlock()
	time.Sleep(150 * time.Millisecond)
	x.sweepAll()
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) != 0 {
		t.Fatal("the tenant's row was not delivered once it had a credential")
	}
	bearers := map[string]bool{}
	x.cmi.mu.Lock()
	for _, r := range x.cmi.requests {
		bearers[r.Bearer] = true
	}
	x.cmi.mu.Unlock()
	if !bearers["host-service-token"] || !bearers["tok-B"] || len(bearers) != 2 {
		t.Fatalf("%v", bearers)
	}
}

// The service login must not be the erasure login, and the erasure login is not a service login either.
func TestH6TheServiceStoreRefusesTheErasureLogin(t *testing.T) {
	x := newEraseEnv(t)
	if s, err := postgres.Open(context.Background(), x.eraseDB, x.store.Box); err == nil {
		s.Close()
		t.Fatal("the service store opened with a member of idp_host_eraser")
	}
	// and the eraser role has no grants it does not use
	for _, tb := range []string{"agents", "skills", "tenant_policies", "tenants"} {
		if _, err := x.er.Pool.Exec(context.Background(), `SELECT 1 FROM `+tb+` LIMIT 1`); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the eraser role can read %s: %v", tb, err)
		}
	}
}

// Another member is told what a live foreign thread id has always told them; the owner of a deleted thread asking again gets 204; a thread
// already erased with its subject is a 204 too.
func TestH6DeleteOfAThreadErasedWithItsSubjectIsA404(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-ae", "run-ae", "carol", "", "COMPLETED", 0, uuid())
	_, er := x.erase("eve", "carol", "ae")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	x.sweepAll()
	// 404 for everybody: a thread erased with its subject says nothing to anyone; 204 only for the owner's own deleted threads
	for _, who := range []string{"carol", "erin"} {
		if st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-ae", x.tokens[who], nil); st != 404 {
			t.Fatalf("%s: %d %s", who, st, b)
		}
	}
	x.seed(x.tenantA, "ta-own", "run-own", "erin", "", "COMPLETED", 0, "")
	for i := 0; i < 2; i++ {
		if st, b := rawStatus(t, "DELETE", x.api.URL+"/v1/threads/ta-own", x.tokens["erin"], nil); st != 204 {
			t.Fatalf("the owner's own deleted thread, try %d: %d %s", i, st, b)
		}
	}
}

var _ = sorted

// The redaction request carries the owner of the deleted thread (one batch per thread, never two owners), and the erased subject for an erasure.
func TestH6TheRedactionRequestCarriesTheSubject(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-s1", "run-s1", "carol", "", "COMPLETED", 0, uuid())
	x.seed(x.tenantA, "ta-s2", "run-s2", "erin", "", "COMPLETED", 0, uuid())
	for _, d := range [][2]string{{"carol", "ta-s1"}, {"erin", "ta-s2"}} {
		if err := x.er.DeleteThread(context.Background(), x.tenantA, d[0], d[1]); err != nil {
			t.Fatal(err)
		}
	}
	x.seed(x.tenantA, "ta-s3", "run-s3", "dora", "", "COMPLETED", 0, uuid())
	_, er := x.erase("eve", "dora", "subj")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	time.Sleep(60 * time.Millisecond)
	x.sweepAll()
	x.cmi.mu.Lock()
	reqs := append([]redactRequest(nil), x.cmi.requests...)
	x.cmi.mu.Unlock()
	owners := map[string]string{"run:run-s1": "carol", "run:run-s2": "erin", "run:run-s3": "dora"}
	seen := map[string]bool{}
	for _, r := range reqs {
		subjects := map[string]bool{}
		for _, ref := range r.RunRefs {
			subjects[owners[ref]] = true
			seen[ref] = true
			if r.Subject != owners[ref] {
				t.Errorf("%s was sent with subject %q, want %q", ref, r.Subject, owners[ref])
			}
		}
		if len(subjects) > 1 {
			t.Errorf("a batch mixes owners: %v", r.RunRefs)
		}
		if len(r.RunRefs) == 0 && r.Subject == "" {
			t.Errorf("a package batch without a subject: %+v", r)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("%v", seen)
	}
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE subject IS NOT NULL`) != 0 {
		t.Error("a delivered row still names the subject")
	}
}

// A default credential used for a tenant that has none of its own is a credential of another tenant: the CMI echoes the token's tenant, which is
// not the row's, so the row is not done (it is retried) and is delivered once the tenant has its own.
func TestH6ARedactionWithAnotherTenantsCredentialIsNotDone(t *testing.T) {
	x := newEraseEnv(t)
	x.cmiTokens[x.tenantB] = x.cmiTokens[x.tenantA] // tenant B falls back to A's credential
	x.seed(x.tenantB, "tb-mis", "run-tbm", "dave", "", "COMPLETED", 0, uuid())
	if err := x.er.DeleteThread(context.Background(), x.tenantB, "dave", "tb-mis"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	x.sweepAll()
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE tenant_id = $1 AND done_at IS NULL`, x.tenantB) == 0 {
		t.Fatal("the redaction was counted as done on another tenant's credential")
	}
	x.tokMu.Lock()
	x.cmiTokens[x.tenantB] = "tok-B-own"
	x.tokMu.Unlock()
	time.Sleep(200 * time.Millisecond)
	x.sweepAll()
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) != 0 {
		t.Fatal("not delivered with the tenant's own credential")
	}
}

// The verification enumerates the tables from the catalogue, not from what the erasure role may see: a table it cannot read fails the
// verification, naming the table.
func TestH6AnUnreadableTableFailsTheVerificationByName(t *testing.T) {
	x := newEraseEnv(t)
	x.exec(`CREATE TABLE h6_new_table (tenant_id uuid, note text)`)
	x.seed(x.tenantA, "ta-ur", "run-ur", "carol", "", "COMPLETED", 0, "")
	_, er := x.erase("eve", "carol", "ur")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	x.sweepAll()
	got := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil)
	v := got["domains"].(map[string]any)["verification"].(map[string]any)
	if got["status"] == "verified" || !strings.Contains(fmt.Sprint(v["error"]), "h6_new_table") {
		t.Fatalf("%v", got)
	}
}

// ---- the real worker ----------------------------------------------------------------------------------------------------------------------

func (x *eenv) stepRow(runID string) (prompt, completion int, estimated, finished bool) {
	x.t.Helper()
	conn, err := pgx.Connect(context.Background(), x.ownerURL)
	if err != nil {
		x.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(), `SELECT prompt_tokens, completion_tokens, usage_estimated, finished_at IS NOT NULL FROM run_steps WHERE run_id = $1 ORDER BY step LIMIT 1`, runID).Scan(&prompt, &completion, &estimated, &finished); err != nil {
		x.t.Fatal(err)
	}
	return
}

// A real worker whose model call is cut because the conversation was deleted records the call's usage (estimated) on its step: deleting
// mid-call cannot refund the budget. The same rule for the owner's cancel.
func TestH6ARealWorkersFencedModelCallStillCountsForTheQuota(t *testing.T) {
	x := newEraseEnv(t)
	x.worker.Lease = 3 * time.Second
	x.model.Script = func(m []fakemodel.Message, tools []string) fakemodel.Turn {
		time.Sleep(3 * time.Second)
		return fakemodel.DefaultScript(m, tools)
	}
	for _, how := range []string{"delete", "cancel"} {
		r := x.must(202, "POST", "/v1/agents/assistant/runs", "carol", runBody("ta-real-"+how, "a question with some length to it, "+how), "Idempotency-Key", "real-"+how)
		id := r["runId"].(string)
		served := make(chan struct{})
		go func() { defer close(served); _, _ = x.worker.Once(context.Background()) }()
		if got := x.waitStatus(id, run.StatusRunning, 3*time.Second); got["status"] != run.StatusRunning {
			t.Fatalf("%s: the run did not start: %v", how, got)
		}
		time.Sleep(400 * time.Millisecond) // inside the model call
		if how == "delete" {
			if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-real-delete"); err != nil {
				t.Fatal(err)
			}
		} else if _, err := x.store.CancelRun(context.Background(), x.tenantA, "carol", id); err != nil {
			t.Fatal(err)
		}
		<-served
		prompt, completion, estimated, finished := x.stepRow(id)
		if prompt+completion == 0 || !estimated || !finished {
			t.Errorf("%s: the step has %d + %d tokens, estimated %v, finished %v", how, prompt, completion, estimated, finished)
		}
	}
}

// An answer without the top-level tenant is malformed: the row is retried and is not done until the CMI names the tenant.
func TestH6AnAnswerWithoutATenantIsNotDone(t *testing.T) {
	x := newEraseEnv(t)
	x.seed(x.tenantA, "ta-nt", "run-nt", "carol", "", "COMPLETED", 0, uuid())
	x.cmi.noTenant.Store(true)
	if err := x.er.DeleteThread(context.Background(), x.tenantA, "carol", "ta-nt"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	x.sweepAll()
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) == 0 || x.count(`SELECT coalesce(max(attempts), 0) FROM cmi_redaction_outbox`) == 0 {
		t.Fatal("an answer without a tenant was counted as done")
	}
	x.cmi.noTenant.Store(false)
	time.Sleep(200 * time.Millisecond)
	x.sweepAll()
	if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE done_at IS NULL`) != 0 {
		t.Fatal("not delivered once the CMI names the tenant")
	}
}

// ---- the sweep, terminal failure, reserved subjects ---------------------------------------------------------------------------------------

// A forced error on one tenant's erasure, deletion or delivery does not stop the worker from serving another tenant's: it logs and goes on.
func TestH6AFailingUnitDoesNotStopTheSweepOfAnotherTenant(t *testing.T) {
	x := newEraseEnv(t)
	x.cmiTokens[x.tenantB] = "tok-B"
	for _, stage := range []string{"erasure", "deletion", "delivery"} {
		x.exec(`DELETE FROM erasures`)
		x.exec(`DELETE FROM thread_deletions`)
		x.exec(`DELETE FROM cmi_redaction_outbox`)
		x.er.Fault = func(s, tenant string) error {
			if s == stage && tenant == x.tenantA {
				return errors.New("forced")
			}
			return nil
		}
		ids := map[string]string{}
		for _, tn := range []struct{ tenant, who, grace string }{{x.tenantA, "carol", "eve"}, {x.tenantB, "dave", "grace"}} {
			th, rn := "t-"+stage+tn.who, "r-"+stage+tn.who
			x.seed(tn.tenant, th, rn, tn.who, "", "COMPLETED", 0, uuid())
			switch stage {
			case "erasure":
				// the two eraser tokens of tenant B: grace requests, and approves with a second one
				_, er := x.erase(tn.grace, tn.who, "k-"+stage+tn.who)
				ids[tn.who] = er["erasureId"].(string)
				if tn.tenant == x.tenantB {
					tok, _ := identity.DevToken([]byte(devSecret), profile, "hank", x.tenantB, []string{authorization.RoleEraser}, time.Hour)
					x.tokens["hank"] = tok
					x.must(200, "POST", "/api/v1/erasures/"+ids[tn.who]+"/approve", "hank", nil)
				} else {
					x.must(200, "POST", "/api/v1/erasures/"+ids[tn.who]+"/approve", "frank", nil)
				}
			default:
				// a deletion row left to the sweep: the thread is tombstoned, the purge not made
				if err := x.er.DeleteThread(context.Background(), tn.tenant, tn.who, th); err != nil {
					t.Fatal(err)
				}
				if stage == "deletion" {
					x.exec(`UPDATE thread_deletions SET status = 'purging', done_at = NULL WHERE thread_id = $1`, th)
				}
			}
		}
		time.Sleep(80 * time.Millisecond)
		for i := 0; i < 4; i++ {
			if _, err := x.er.Sweep(context.Background()); err != nil {
				t.Fatalf("%s: a failing unit must not fail the sweep: %v", stage, err)
			}
			time.Sleep(40 * time.Millisecond)
		}
		switch stage {
		case "erasure":
			if got := x.must(200, "GET", "/api/v1/erasures/"+ids["dave"], "grace", nil); got["status"] != "verified" {
				t.Errorf("%s: tenant B's erasure did not go on: %v", stage, got)
			}
			if got := x.must(200, "GET", "/api/v1/erasures/"+ids["carol"], "eve", nil); got["status"] != "pending" {
				t.Errorf("%s: tenant A's failing erasure should wait, pending: %v", stage, got)
			}
		case "deletion":
			if x.count(`SELECT count(*) FROM thread_deletions WHERE tenant_id = $1 AND status = 'done'`, x.tenantB) != 1 {
				t.Errorf("%s: tenant B's purge did not go on", stage)
			}
		case "delivery":
			if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE tenant_id = $1 AND done_at IS NULL`, x.tenantB) != 0 {
				t.Errorf("%s: tenant B's delivery did not go on", stage)
			}
			if x.count(`SELECT count(*) FROM cmi_redaction_outbox WHERE tenant_id = $1 AND done_at IS NULL`, x.tenantA) == 0 {
				t.Errorf("%s: tenant A's failing delivery was counted as done", stage)
			}
		}
	}
}

// failed is terminal: a new request for the subject makes a new erasure, which verifies.
func TestH6AfterATerminalFailureANewRequestMakesANewErasureThatVerifies(t *testing.T) {
	x := newEraseEnv(t)
	x.er.MaxAttempts = 1                                             // the first failed verification is terminal (the default is 5, see TestH6AFailedVerificationIsRetriedUpToFiveAttempts)
	x.exec(`CREATE TABLE h6_unreadable (tenant_id uuid, note text)`) // makes the verification fail, by name
	x.seed(x.tenantA, "ta-tf", "run-tf", "carol", "", "COMPLETED", 0, "")
	_, first := x.erase("eve", "carol", "tf-1")
	id1 := first["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id1+"/approve", "frank", nil)
	x.sweepAll()
	if got := x.must(200, "GET", "/api/v1/erasures/"+id1, "eve", nil); got["status"] != "failed" {
		t.Fatalf("%v", got)
	}
	x.sweepAll() // failed is terminal: nothing moves it
	if got := x.must(200, "GET", "/api/v1/erasures/"+id1, "eve", nil); got["status"] != "failed" {
		t.Fatalf("a failed erasure moved: %v", got)
	}
	x.exec(`DROP TABLE h6_unreadable`)
	st, second := x.erase("eve", "carol", "tf-2")
	if st != 201 || second["erasureId"] == id1 {
		t.Fatalf("a new request after a terminal failure: %d %v", st, second)
	}
	id2 := second["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id2+"/approve", "frank", nil)
	x.sweepAll()
	if got := x.must(200, "GET", "/api/v1/erasures/"+id2, "eve", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
}

// Subjects that are not subjects are refused before anything is stored.
func TestH6ReservedSubjectsAreRefused(t *testing.T) {
	x := newEraseEnv(t)
	for name, subject := range map[string]string{
		"empty": "", "blank": "   ", "none": "(none)", "erased prefix": "erased-1234", "deleted prefix": "deleted-1234", "upper prefix": "ERASED-x", "marker": "[erased]",
		"control": "ca\x00rol", "newline": "ca\nrol", "long": strings.Repeat("a", 513),
	} {
		if st, b := x.erase("eve", subject, "res-"+name); st != 422 {
			t.Errorf("%s: %d %v", name, st, b)
		}
	}
	if x.count(`SELECT count(*) FROM erasures`) != 0 {
		t.Error("a refused request left a record")
	}
	if st, _ := x.erase("eve", strings.Repeat("a", 512), "res-ok"); st != 201 {
		t.Errorf("a 512-character subject is allowed: %d", st)
	}
}

// A leaky or unreadable verification is a failed attempt, not a terminal failure: the erasure stays pending, with backoff, and fails for good at the
// 5th failed attempt. A table fixed in between lets it verify without a new request.
func TestH6AFailedVerificationIsRetriedUpToFiveAttempts(t *testing.T) {
	x := newEraseEnv(t)
	attempts := func(id string) int { return x.count(`SELECT attempts FROM erasures WHERE id = $1`, id) }
	status := func(id string) string { return x.scalar(`SELECT status FROM erasures WHERE id = $1`, id) }
	start := func(subject, key string) string {
		x.seed(x.tenantA, "ta-"+key, "run-"+key, subject, "", "COMPLETED", 0, "")
		_, er := x.erase("eve", subject, key)
		id := er["erasureId"].(string)
		x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
		return id
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 200; i++ {
			_, _ = x.er.Sweep(context.Background())
			if ok() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("%s never happened", what)
	}

	// fixed after the 2nd failed attempt
	x.exec(`CREATE TABLE h6_grant_mistake (tenant_id uuid, note text)`)
	id := start("carol", "ra1")
	until("2 failed attempts", func() bool { return attempts(id) >= 2 })
	if status(id) != "pending" {
		t.Fatalf("a failed attempt below the maximum is terminal: %s after %d", status(id), attempts(id))
	}
	if d := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil)["domains"].(map[string]any)["verification"].(map[string]any); !strings.Contains(fmt.Sprint(d["error"]), "h6_grant_mistake") {
		t.Errorf("the reasons are not on the erasure: %v", d)
	}
	x.exec(`DROP TABLE h6_grant_mistake`)
	until("verified", func() bool { return status(id) == "verified" })

	// never fixed: terminal at exactly the 5th failed attempt
	x.exec(`CREATE TABLE h6_grant_mistake (tenant_id uuid, note text)`)
	id = start("dora", "ra2")
	until("terminal failure", func() bool { return status(id) == "failed" })
	if attempts(id) != 5 {
		t.Fatalf("failed after %d attempts, want 5", attempts(id))
	}
	time.Sleep(100 * time.Millisecond)
	_, _ = x.er.Sweep(context.Background())
	if attempts(id) != 5 || status(id) != "failed" {
		t.Fatalf("a failed erasure moved: %d %s", attempts(id), status(id))
	}
}
