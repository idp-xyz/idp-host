package integration

// The limits on creating runs (ADR-0001 D320-D322) on real PostgreSQL: the count and the insert are one step, one owner has at most its share, and the
// runs under an evaluation are the evaluation's.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

func (e *env) policy(maxConcurrent int) {
	e.t.Helper()
	e.must(200, "PUT", "/api/v1/policy", "alice", map[string]any{"maxConcurrentRuns": maxConcurrent})
}

func (e *env) activeRuns() int {
	e.t.Helper()
	return int(e.must(200, "GET", "/api/v1/usage", "alice", nil)["activeRuns"].(float64))
}

func newRunInput(owner, thread string) postgres.CreateRunInput {
	return postgres.CreateRunInput{ThreadID: thread, AgentRef: "plain", Owner: owner, IdempotencyKey: "k-" + thread,
		Messages: []agui.Message{{ID: "u-" + thread, Role: agui.RoleUser, Content: "hello"}}, Input: run.Input{Tools: []agui.Tool{}, Context: []agui.Context{}}}
}

func storeCode(err error) string {
	var se *postgres.Error
	if errors.As(err, &se) {
		return se.Code
	}
	return fmt.Sprint(err)
}

// atOnce runs the functions at the same moment and fails the test when they have not all returned within the limit: a deadlock, or a lock kept.
func atOnce(t *testing.T, limit time.Duration, fns ...func()) {
	t.Helper()
	start, done := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; fn() }()
	}
	go func() { wg.Wait(); close(done) }()
	close(start)
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("not every creation returned within %s", limit)
	}
}

// Q2: twenty creations at once, each on a thread of its own, against a limit of five: exactly five runs.
func TestTwentyCreationsAtOnceAgainstALimitOfFiveMakeExactlyFiveRuns(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.policy(5)
	var mu sync.Mutex
	created, refused := 0, 0
	var fns []func()
	for i := 0; i < 20; i++ {
		fns = append(fns, func() {
			_, _, err := e.store.CreateRun(context.Background(), e.tenantA, newRunInput(fmt.Sprintf("m%d", i), fmt.Sprintf("thr-c%d", i)))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case storeCode(err) == "QUOTA_EXCEEDED":
				refused++
			default:
				t.Errorf("creation %d: %v", i, err)
			}
		})
	}
	atOnce(t, 60*time.Second, fns...)
	if created != 5 || refused != 15 || e.activeRuns() != 5 {
		t.Errorf("%d runs were created and %d refused, %d are active; want 5, 15 and 5", created, refused, e.activeRuns())
	}
}

// Q1: an owner at its share is refused, in words of its own; another owner still creates; the tenant's limit still holds.
func TestAnOwnerAtItsShareIsRefusedWhileAnotherOwnerStillCreates(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.policy(5)
	e.store.OwnerShare = 30 // of 5 is 1.5: 2
	create := func(who, thread string) (int, string) {
		st, out := e.call("POST", "/v1/agents/plain/runs", who, runBody(thread, "hi"), "Idempotency-Key", thread)
		return st, fmt.Sprint(out)
	}
	for i := 0; i < 2; i++ {
		if st, out := create("carol", fmt.Sprintf("c%d", i)); st != 202 {
			t.Fatalf("carol's run %d: %d %s", i, st, out)
		}
	}
	if st, out := create("carol", "c2"); st != 429 || !strings.Contains(out, "QUOTA_EXCEEDED") || !strings.Contains(out, "the member's limit of 2 concurrent runs is reached") {
		t.Errorf("an owner at its share: %d %s", st, out)
	}
	for _, who := range []string{"alice", "bob"} {
		if st, out := create(who, who+"0"); st != 202 {
			t.Errorf("%s, who has no run: %d %s", who, st, out)
		}
	}
	if st, out := create("alice", "alice1"); st != 202 {
		t.Errorf("alice's second, the tenant's fifth: %d %s", st, out)
	}
	if st, out := create("bob", "bob1"); st != 429 || !strings.Contains(out, "the tenant's limit of 5 concurrent runs is reached") {
		t.Errorf("the tenant is full: %d %s", st, out)
	}
	e.drive() // the runs end and give their places back
	if st, out := create("carol", "c2"); st != 202 {
		t.Errorf("carol after her runs ended: %d %s", st, out)
	}
}

// Without a share, and where the tenant has no limit, one owner may have every run.
func TestNoShareOrNoTenantLimitIsNoLimitPerOwner(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.policy(4)
	for i := 0; i < 4; i++ {
		e.must(202, "POST", "/v1/agents/plain/runs", "carol", runBody(fmt.Sprintf("s0-%d", i), "hi"), "Idempotency-Key", fmt.Sprint(i))
	}
	e.policy(0)
	e.store.OwnerShare = 1
	for i := 0; i < 12; i++ {
		e.must(202, "POST", "/v1/agents/plain/runs", "carol", runBody(fmt.Sprintf("t0-%d", i), "hi"), "Idempotency-Key", fmt.Sprint(i))
	}
}

// lead publishes an agent "lead" that delegates to "helper", whose own call waits for the member's confirmation: a parent and a child at rest.
func (e *env) lead(ev agent.Evaluation) {
	e.t.Helper()
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		last := msgs[len(msgs)-1]
		if last.Role == "user" && strings.Contains(last.Content, "delegate") {
			for _, t := range tools {
				if strings.HasPrefix(t, agent.SubagentToolPrefix) {
					return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: t, Args: `{"input":"please echo"}`}}}
				}
			}
		}
		return fakemodel.DefaultScript(msgs, tools)
	}
	e.publish("helper", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	def := definition("", nil, nil)
	def.Subagents = []agent.SubagentRef{{Name: "helper", Description: "Delegate echoing."}}
	def.Limits.MaxSubagentDepth = 1
	def.Evaluation = ev
	if !ev.Required {
		e.publish("lead", def)
		return
	}
	e.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "lead", "displayName": "lead", "definition": def})
}

func (e *env) childOf(parent string) (id, status, purpose, owner string) {
	e.t.Helper()
	if err := e.q(`SELECT id, status, coalesce(purpose, ''), owner FROM runs WHERE parent_run_id = $1`, parent).Scan(&id, &status, &purpose, &owner); err != nil {
		e.t.Fatal(err)
	}
	return
}

// A sub-agent run is its parent's owner's: it takes a place of the owner's share, and one that finds none is refused as a delegation is.
func TestASubAgentRunCountsForTheOwnerOfItsParent(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.lead(agent.Evaluation{})
	e.policy(10)
	e.store.OwnerShare = 20 // 2
	parent := e.must(202, "POST", "/v1/agents/lead/runs", "carol", runBody("own-1", "please delegate"), "Idempotency-Key", "1")["runId"].(string)
	e.drive()
	if _, st, _, owner := e.childOf(parent); st != run.StatusAwaitingInput || owner != "carol" || e.activeRuns() != 2 {
		t.Fatalf("setup: the child is %s of %s, %d active", st, owner, e.activeRuns())
	}
	st, out := e.call("POST", "/v1/agents/plain/runs", "carol", runBody("own-2", "hi"), "Idempotency-Key", "2")
	if st != 429 || !strings.Contains(fmt.Sprint(out), "the member's limit of 2 concurrent runs is reached") {
		t.Errorf("a parent and its child are two of carol's runs: %d %v", st, out)
	}
	e.must(202, "POST", "/v1/agents/plain/runs", "alice", runBody("own-3", "hi"), "Idempotency-Key", "3")
	e.must(200, "POST", "/v1/runs/"+parent+"/cancel", "carol", nil)
	e.drive()

	e.store.OwnerShare = 10 // 1: the parent has it
	parent = e.must(202, "POST", "/v1/agents/lead/runs", "carol", runBody("own-4", "please delegate"), "Idempotency-Key", "4")["runId"].(string)
	e.drive()
	msgs := e.must(200, "GET", "/v1/threads/own-4/messages", "carol", nil)["messages"].([]any)
	if got := e.must(200, "GET", "/v1/runs/"+parent, "carol", nil); got["status"] != run.StatusCompleted || !strings.Contains(fmt.Sprint(msgs), "delegation refused: the member's limit of 1 concurrent runs is reached") {
		t.Errorf("%v %v", got["status"], msgs)
	}
}

// G3: the runs under an evaluation are not counted, whatever becomes of the evaluation, and are what they were: no purpose of their own, the approved
// release of the sub-agent, and an evaluation that is judged.
func TestTheSubAgentRunsOfAnEvaluationAreNotCounted(t *testing.T) {
	ev := agent.Evaluation{Required: true, Cases: []agent.EvalCase{{Name: "delegates", Input: "please delegate", Expect: agent.Expectation{Contains: []string{"Result"}}}}}
	start := func(t *testing.T) (e *env, evalID, root, child string) {
		e = newEnv(t)
		e.publish("plain", definition("", nil, nil))
		e.lead(ev)
		e.policy(1)
		e.store.OwnerShare = 100
		rel := e.must(201, "POST", "/api/v1/agents/lead/releases", "alice", nil)
		out := e.must(202, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/evaluate", "alice", nil)
		evalID, root = out["evaluationId"].(string), out["results"].([]any)[0].(map[string]any)["runId"].(string)
		e.drive()
		child, st, purpose, _ := e.childOf(root)
		if st != run.StatusAwaitingInput || purpose != "" {
			t.Fatalf("setup: the child is %q with purpose %q", st, purpose)
		}
		if n := e.activeRuns(); n != 0 {
			t.Errorf("%d active runs while an evaluation and its sub-agent wait; want 0", n)
		}
		return e, evalID, root, child
	}
	creates := func(e *env) { // the only place of the tenant is free, for the evaluator too
		e.t.Helper()
		if st, out := e.call("POST", "/v1/agents/plain/runs", "alice", runBody("after", "hi"), "Idempotency-Key", "after"); st != 202 {
			e.t.Errorf("a member's run beside the evaluation: %d %v", st, out)
		}
	}
	judged := func(e *env, id, want string) {
		e.t.Helper()
		if got := e.must(200, "GET", "/api/v1/evaluations/"+id, "alice", nil); got["status"] != want {
			e.t.Errorf("the evaluation is %v, want %s: %v", got["status"], want, got)
		}
	}
	t.Run("completed", func(t *testing.T) {
		e, id, root, child := start(t)
		creates(e)
		call := e.must(200, "GET", "/v1/runs/"+child+"/tool-calls", "alice", nil)["toolCalls"].([]any)[0].(map[string]any)["toolCallId"].(string)
		e.must(200, "POST", "/v1/runs/"+child+"/tool-calls/"+call+"/decide", "alice", map[string]any{"decision": "confirm"})
		e.drive()
		if r, c := e.row(root), e.row(child); r.Status != run.StatusCompleted || c.Status != run.StatusCompleted {
			t.Errorf("root %+v, child %+v", r, c)
		}
		judged(e, id, "PASSED")
	})
	t.Run("cancelled while the child runs", func(t *testing.T) {
		e, id, root, child := start(t)
		// a worker holds the child: the cancel of the root asks it to stop, so the child is active under a run that has ended
		e.exec(`UPDATE runs SET status = 'RUNNING', lease_owner = 'w', lease_until = now() + interval '1 hour', fencing_epoch = fencing_epoch + 1 WHERE id = $1`, child)
		e.must(200, "POST", "/v1/runs/"+root+"/cancel", "alice", nil)
		if r, c := e.row(root), e.row(child); r.Status != run.StatusCanceled || c.Status != run.StatusRunning || !c.Cancel {
			t.Fatalf("setup: root %+v, child %+v", r, c)
		}
		if n := e.activeRuns(); n != 0 {
			t.Errorf("%d active runs under a cancelled evaluation; want 0", n)
		}
		creates(e)
		judged(e, id, "FAILED")
	})
	t.Run("swept", func(t *testing.T) {
		e, id, root, child := start(t)
		creates(e)
		e.exec(`UPDATE runs SET deadline_at = now() - interval '1 minute' WHERE id = ANY($1)`, []string{root, child})
		e.sweep()
		if r, c := e.row(root), e.row(child); r.Status != run.StatusFailed || r.Code != run.FailTimeout || !run.Terminal(c.Status) {
			t.Errorf("root %+v, child %+v", r, c)
		}
		judged(e, id, "FAILED")
	})
}

// Q3: creations on one thread, on several, and of a parent's children at the same moment all return: no order of locks makes a circle.
func TestCreationsOfEveryKindAtOnceDoNotDeadlock(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.lead(agent.Evaluation{})
	e.policy(1000)
	e.store.OwnerShare = 50
	ctx := context.Background()
	const parents = 6
	for i := 0; i < parents; i++ {
		e.must(202, "POST", "/v1/agents/lead/runs", "carol", runBody(fmt.Sprintf("dl-lead-%d", i), "please delegate"), "Idempotency-Key", fmt.Sprint(i))
	}
	var mu sync.Mutex
	made := 0
	create := func(owner, thread, key string) func() {
		return func() {
			in := newRunInput(owner, thread)
			in.IdempotencyKey, in.Messages[0].ID = key, "u-"+key
			_, _, err := e.store.CreateRun(ctx, e.tenantA, in)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				made++
			} else if storeCode(err) != "CONFLICT" { // (another run of the thread is in progress)
				t.Errorf("%s on %s: %v", key, thread, err)
			}
		}
	}
	var fns []func()
	for i := 0; i < 10; i++ {
		fns = append(fns, create("carol", "dl-same", fmt.Sprintf("same-%d", i)), create(fmt.Sprintf("m%d", i%3), fmt.Sprintf("dl-%d", i), fmt.Sprintf("other-%d", i)))
	}
	for i := 0; i < parents; i++ { // each creates a child in its turn
		fns = append(fns, func() {
			if _, err := e.worker.Once(ctx); err != nil {
				t.Errorf("worker: %v", err)
			}
		})
	}
	atOnce(t, 60*time.Second, fns...)
	if made != 11 {
		t.Errorf("%d runs were created, want 11 (one on the shared thread, ten on their own)", made)
	}
	var children int
	if err := e.q(`SELECT count(*) FROM runs WHERE parent_run_id IS NOT NULL`).Scan(&children); err != nil || children != parents {
		t.Errorf("%d children, want %d (%v)", children, parents, err)
	}
}

// holdQuotaLock takes the tenant's turn on a connection of its own until the returned function is called.
func (e *env) holdQuotaLock() (release func()) {
	e.t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_lock(hashtextextended('runs/' || $1, 0))`, e.tenantA); err != nil {
		e.t.Fatal(err)
	}
	return func() { conn.Close(context.Background()) }
}

// A turn that does not come is a 503 and not a 500, takes nothing where no limit applies, and is not a refusal of a delegation: the parent's worker
// gives up and the next one delegates.
func TestACreationThatCannotHaveItsTurnIsUnavailable(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.lead(agent.Evaluation{})
	e.store.QuotaLockTimeout = 200 * time.Millisecond
	parent := e.must(202, "POST", "/v1/agents/lead/runs", "carol", runBody("lt-lead", "please delegate"), "Idempotency-Key", "lead")["runId"].(string)
	release := e.holdQuotaLock()
	defer release()
	st, out := e.call("POST", "/v1/agents/plain/runs", "carol", runBody("lt-1", "hi"), "Idempotency-Key", "1")
	if st != 503 || !strings.Contains(fmt.Sprint(out), "UNAVAILABLE") {
		t.Errorf("a creation that waited too long: %d %v", st, out)
	}
	if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if r := e.row(parent); r.Status != run.StatusRunning {
		t.Errorf("the parent whose child could not have its turn: %+v, want it left for the next worker", r)
	}
	release()
	e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, parent)
	e.drive()
	if _, st, _, _ := e.childOf(parent); st != run.StatusAwaitingInput {
		t.Errorf("the child after the next worker: %s", st)
	}
	// no limit applies: the turn is not asked for
	e.policy(0)
	defer e.holdQuotaLock()()
	e.must(202, "POST", "/v1/agents/plain/runs", "carol", runBody("lt-2", "hi"), "Idempotency-Key", "2")
}

// The limit on the wait is the turn's alone: once it is had, a later wait of the transaction (the row of the agent) is as long as it takes.
func TestTheLimitOnTheWaitForATurnDoesNotGovernTheRestOfTheCreation(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	e.must(202, "POST", "/v1/agents/plain/runs", "carol", runBody("lr-1", "hi"), "Idempotency-Key", "1")
	e.drive()
	e.store.QuotaLockTimeout = 200 * time.Millisecond
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agents WHERE name = 'plain' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	let := make(chan struct{})
	time.AfterFunc(800*time.Millisecond, func() { _ = tx.Rollback(ctx); close(let) })
	defer func() { <-let }() // (before the connection is closed)
	in := newRunInput("carol", "lr-1")
	in.IdempotencyKey, in.Messages[0].ID = "2", "u-2"
	start := time.Now()
	if _, _, err := e.store.CreateRun(ctx, e.tenantA, in); err != nil {
		t.Errorf("after %s: %v", time.Since(start), err)
	}
	if d := time.Since(start); d < 500*time.Millisecond {
		t.Errorf("setup: the creation did not wait for the row (%s)", d)
	}
}
