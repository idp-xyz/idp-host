package integration

// D245-D252: the sealed credentials of a run are cleared when it ends, whichever way it ends, and a run at rest past its deadline is ended by the
// sweeper (a goroutine of its own) in a transaction of its own: whatever the workers are doing, whatever the first two hundred waiting runs are.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/run"
	"idp-host/migrations"
)

var sealedColumns = []string{"credential", "credential_expires_at", "credential_refresh", "credential_ref", "credential_renewing_until", "credential_renew_token",
	"cmi_credential", "cmi_credential_ref", "cmi_renewing_until", "cmi_renew_token", "file_tickets"}

const clearAll = `credential = NULL, credential_expires_at = NULL, credential_refresh = NULL, credential_ref = NULL, credential_renewing_until = NULL, credential_renew_token = NULL,
	cmi_credential = NULL, cmi_credential_ref = NULL, cmi_renewing_until = NULL, cmi_renew_token = NULL, file_tickets = NULL`

const sealAll = `credential = '\x01', credential_expires_at = now() + interval '1 hour', credential_refresh = '\x02', credential_ref = 'ref', credential_renewing_until = now(),
	credential_renew_token = 'tok', cmi_credential = '\x03', cmi_credential_ref = 'cref', cmi_renewing_until = now(), cmi_renew_token = 'ctok', file_tickets = '\x04'`

func (e *env) q(sql string, args ...any) pgx.Row {
	e.t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { conn.Close(context.Background()) })
	return conn.QueryRow(context.Background(), sql, args...)
}

var sweepAgentOnce sync.Map

// newRun creates a run of a plain agent through the API (it is QUEUED); the tests move it into the state they want with SQL.
func (e *env) newRun(name string) string {
	e.t.Helper()
	if _, ok := sweepAgentOnce.LoadOrStore(e.ownerURL, true); !ok {
		e.publish("sweeper", definition("", nil, nil))
	}
	return e.must(202, "POST", "/v1/agents/sweeper/runs", "carol", runBody("thr-"+name, "hi "+name), "Idempotency-Key", "k-"+name)["runId"].(string)
}

func (e *env) setState(id, status, deadline string) {
	e.exec(`UPDATE runs SET status = $2, deadline_at = `+deadline+` WHERE id = $1`, id, status)
}

func (e *env) seal(id string) { e.exec(`UPDATE runs SET `+sealAll+` WHERE id = $1`, id) }

func (e *env) sealedLeft(id string) []string {
	var left []string
	for _, c := range sealedColumns {
		var set bool
		if err := e.q(`SELECT `+c+` IS NOT NULL FROM runs WHERE id = $1`, id).Scan(&set); err != nil {
			e.t.Fatal(err)
		}
		if set {
			left = append(left, c)
		}
	}
	return left
}

type runRow struct {
	Status, Code, LeaseOwner string
	Epoch                    int64
	Started, Wait            *time.Time
	Cancel                   bool
}

func (e *env) row(id string) runRow {
	e.t.Helper()
	var r runRow
	var code, owner *string
	if err := e.q(`SELECT status, failure_code, lease_owner, fencing_epoch, started_at, wait_until, cancel_requested FROM runs WHERE id = $1`, id).Scan(&r.Status, &code, &owner, &r.Epoch, &r.Started, &r.Wait, &r.Cancel); err != nil {
		e.t.Fatal(err)
	}
	if code != nil {
		r.Code = *code
	}
	if owner != nil {
		r.LeaseOwner = *owner
	}
	return r
}

func (e *env) addCall(id, callID, state, expires string) {
	e.exec(`INSERT INTO tool_calls (tenant_id, run_id, id, step, message_id, tool, arguments, arguments_sha256, state, confirmation_expires_at)
		SELECT tenant_id, id, $2, 1, 'm1', 'echo', '{}', 'sha256:x', $3, `+expires+` FROM runs WHERE id = $1`, id, callID, state)
}

func (e *env) callState(id, callID string) string {
	var st string
	if err := e.q(`SELECT state FROM tool_calls WHERE run_id = $1 AND id = $2`, id, callID).Scan(&st); err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *env) eventNames(id string) []string {
	e.t.Helper()
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), `SELECT type || coalesce(':' || (payload->>'name'), '') || coalesce(':' || (payload->>'code'), '') || coalesce(':' || (payload->'value'->>'reason'), '') FROM run_events WHERE run_id = $1 ORDER BY seq`, id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func has(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func (e *env) sweep() run.SweepResult {
	e.t.Helper()
	res, err := e.store.Sweep(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func TestARunPastItsDeadlineIsEndedAndPurgedBySweep(t *testing.T) {
	e := newEnv(t)
	for _, st := range []string{"QUEUED", "AWAITING_INPUT", "AWAITING_SUBAGENT", "RUNNING"} {
		id := e.newRun("past-" + strings.ToLower(st))
		e.setState(id, st, `now() - interval '1 minute'`)
		e.exec(`UPDATE runs SET started_at = now() - interval '1 hour', lease_owner = CASE WHEN status = 'RUNNING' THEN 'dead' END, lease_until = CASE WHEN status = 'RUNNING' THEN now() - interval '30 seconds' END WHERE id = $1`, id)
		e.seal(id)
		if st == "AWAITING_INPUT" {
			e.addCall(id, "c1", "PENDING_CONFIRMATION", `now() + interval '1 hour'`)
			e.exec(`UPDATE runs SET wait_until = now() + interval '1 hour' WHERE id = $1`, id)
		}
		before := e.row(id)
		res := e.sweep()
		after := e.row(id)
		if after.Status != run.StatusFailed || after.Code != run.FailTimeout {
			t.Fatalf("%s: %+v", st, after)
		}
		if res.Ended < 1 {
			t.Errorf("%s: %+v", st, res)
		}
		// ended by the sweeper, not by a worker that took it: nobody held it, and it did not start again
		if after.Epoch != before.Epoch+1 || after.LeaseOwner != "" || before.Started == nil || after.Started == nil || !after.Started.Equal(*before.Started) {
			t.Errorf("%s: before %+v after %+v", st, before, after)
		}
		if left := e.sealedLeft(id); len(left) > 0 {
			t.Errorf("%s: sealed columns left: %v", st, left)
		}
		names := e.eventNames(id)
		if !has(names, "CUSTOM:idp.host/run.swept:deadline") || !has(names, "RUN_ERROR:RUN_TIMEOUT") {
			t.Errorf("%s: events %v", st, names)
		}
		if st == "AWAITING_INPUT" && e.callState(id, "c1") != run.CallExpired {
			t.Errorf("the pending call is %s", e.callState(id, "c1"))
		}
		// and nobody can take it again
		if c, err := e.store.Claim(context.Background(), "w2", time.Minute); err != nil || c != nil && c.RunID == id {
			t.Errorf("%s: claimed again: %v %v", st, c, err)
		}
	}
	// a run that a worker holds (a lease that is still good) is not touched, whatever its deadline says: the worker's turn fails it
	id := e.newRun("held")
	e.setState(id, "RUNNING", `now() - interval '1 minute'`)
	e.exec(`UPDATE runs SET lease_owner = 'live', lease_until = now() + interval '1 minute' WHERE id = $1`, id)
	e.seal(id)
	res := e.sweep()
	if got := e.row(id); got.Status != run.StatusRunning || len(e.sealedLeft(id)) != len(sealedColumns) || res.Ended != 0 {
		t.Fatalf("%+v %+v", got, res)
	}
	// a run whose lease was expired when it was listed and was taken before the sweeper's transaction (a worker claimed it): read again under the lock, it is left
	id = e.newRun("claimed-meanwhile")
	e.setState(id, "RUNNING", `now() - interval '1 minute'`)
	e.exec(`UPDATE runs SET lease_owner = 'dead', lease_until = now() - interval '30 seconds' WHERE id = $1`, id)
	e.seal(id)
	e.store.SetTestHook(func(point, runID string) error {
		if point == "sweep:listed" && runID == id {
			e.exec(`UPDATE runs SET lease_owner = 'taken', lease_until = now() + interval '1 minute', fencing_epoch = fencing_epoch + 1 WHERE id = $1`, id)
		}
		return nil
	})
	e.sweep()
	e.store.SetTestHook(nil)
	if got := e.row(id); got.Status != run.StatusRunning || got.LeaseOwner != "taken" || len(e.sealedLeft(id)) != len(sealedColumns) {
		t.Fatalf("a run that a worker took after it was listed was ended: %+v", got)
	}
	// a run within its deadline and with nothing to expire is left as it is
	id = e.newRun("within")
	e.setState(id, "AWAITING_INPUT", `now() + interval '1 hour'`)
	e.addCall(id, "c1", "PENDING_CONFIRMATION", `now() + interval '30 minutes'`)
	e.exec(`UPDATE runs SET wait_until = now() + interval '30 minutes' WHERE id = $1`, id)
	e.seal(id)
	e.sweep()
	if got := e.row(id); got.Status != "AWAITING_INPUT" || len(e.sealedLeft(id)) != len(sealedColumns) {
		t.Fatalf("%+v", got)
	}
}

// 9.4 item 6: a row that has no wait_until (it was waiting before the column existed) is due now, and the run's own transaction judges it.
func TestAWaitingRunWithNoWaitUntilIsJudgedByItsOwnTransaction(t *testing.T) {
	e := newEnv(t)
	// its confirmation has expired, the run is within its time: D35, the call is expired and the run goes on
	a := e.newRun("null-expired")
	e.setState(a, "AWAITING_INPUT", `now() + interval '1 hour'`)
	e.addCall(a, "c1", "PENDING_CONFIRMATION", `now() - interval '1 minute'`)
	e.exec(`UPDATE runs SET wait_until = NULL WHERE id = $1`, a)
	e.seal(a)
	// its confirmation is still open: it stays, and gets its wait_until
	b := e.newRun("null-open")
	e.setState(b, "AWAITING_INPUT", `now() + interval '1 hour'`)
	e.addCall(b, "c1", "PENDING_CONFIRMATION", `now() + interval '20 minutes'`)
	e.exec(`UPDATE runs SET wait_until = NULL WHERE id = $1`, b)
	e.seal(b)
	// past its deadline
	c := e.newRun("null-late")
	e.setState(c, "AWAITING_INPUT", `now() - interval '1 minute'`)
	e.addCall(c, "c1", "PENDING_CONFIRMATION", `now() - interval '2 minutes'`)
	e.exec(`UPDATE runs SET wait_until = NULL WHERE id = $1`, c)
	e.seal(c)
	res := e.sweep()
	if got := e.row(a); got.Status != run.StatusQueued || e.callState(a, "c1") != run.CallExpired || len(e.sealedLeft(a)) != len(sealedColumns) {
		t.Errorf("expired within the time: %+v %s", got, e.callState(a, "c1"))
	}
	if got := e.row(b); got.Status != "AWAITING_INPUT" || got.Wait == nil || time.Until(*got.Wait) < 19*time.Minute || time.Until(*got.Wait) > 21*time.Minute {
		t.Errorf("open: %+v", got)
	}
	if got := e.row(c); got.Status != run.StatusFailed || got.Code != run.FailTimeout || len(e.sealedLeft(c)) != 0 {
		t.Errorf("late: %+v", got)
	}
	if res.Requeued != 1 || res.Repaired != 1 || res.Ended != 1 {
		t.Errorf("%+v", res)
	}
}

func TestUnexpiredRunsDoNotHideAnExpiredOne(t *testing.T) {
	e := newEnv(t)
	template := e.newRun("template")
	late := e.newRun("late-one")
	dead := e.newRun("dead-one")
	e.setState(template, "AWAITING_INPUT", `now() + interval '2 hours'`)
	e.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, wait_until, created_at)
		SELECT tenant_id, 'bulk-' || g, thread_id, agent_id, release_id, release_digest, owner, 'AWAITING_INPUT', 'bulk-k-' || g, 'x', input, now() + interval '2 hours', now() + interval '1 hour', now() - interval '1 day'
		FROM runs, generate_series(1, 230) g WHERE id = $1`, template)
	e.setState(late, "AWAITING_INPUT", `now() + interval '2 hours'`)
	e.addCall(late, "c1", "PENDING_CONFIRMATION", `now() - interval '1 minute'`)
	e.exec(`UPDATE runs SET wait_until = now() - interval '1 minute', created_at = now() WHERE id = $1`, late) // the newest of 232: the old query took the oldest 200
	e.sweep()
	if got := e.row(late); got.Status != run.StatusQueued || e.callState(late, "c1") != run.CallExpired {
		t.Fatalf("%+v", got)
	}
	// the same for a run past its deadline
	e.setState(dead, "QUEUED", `now() - interval '1 minute'`)
	e.exec(`UPDATE runs SET created_at = now() WHERE id = $1`, dead)
	e.sweep()
	if got := e.row(dead); got.Status != run.StatusFailed {
		t.Fatalf("%+v", got)
	}
}

func TestOneBadRunDoesNotStopTheSweep(t *testing.T) {
	e := newEnv(t)
	var ids []string
	for i := 0; i < 4; i++ {
		id := e.newRun(fmt.Sprintf("bad-%d", i))
		e.setState(id, "QUEUED", fmt.Sprintf(`now() - interval '%d minutes'`, 10-i))
		e.seal(id)
		ids = append(ids, id)
	}
	e.store.SetTestHook(func(point, runID string) error {
		if point == "sweep:locked" && runID == ids[0] { // the oldest: the one the sweep meets first
			return errors.New("boom")
		}
		return nil
	})
	defer e.store.SetTestHook(nil)
	res := e.sweep()
	if res.Failed != 1 || len(res.Errors) != 1 || res.Ended != 3 {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(strings.Join(res.Errors, " "), "hi bad") {
		t.Fatal("the error carries the run's content")
	}
	if got := e.row(ids[0]); got.Status != run.StatusQueued {
		t.Fatalf("the failed one is left as it was: %+v", got)
	}
	for _, id := range ids[1:] {
		if got := e.row(id); got.Status != run.StatusFailed || len(e.sealedLeft(id)) != 0 {
			t.Fatalf("%s: %+v", id, got)
		}
	}
	// the next pass takes it
	e.store.SetTestHook(nil)
	if res := e.sweep(); res.Ended != 1 || e.row(ids[0]).Status != run.StatusFailed {
		t.Fatalf("%+v", res)
	}
}

// C5 and 9.4: the parent that waits for its children ends at its own deadline, and what its children are is fixed whichever of them the sweep meets first.
func TestADeadlinePastParentThatWaitsEndsWithItsChildrenInEitherOrder(t *testing.T) {
	for name, parentFirst := range map[string]bool{"the parent is met first": true, "the child is met first": false} {
		e := newEnv(t)
		p := e.newRun("par-" + fmt.Sprint(parentFirst))
		parentDeadline, childDeadline := `now() - interval '5 minutes'`, `now() - interval '1 minute'`
		if !parentFirst {
			parentDeadline, childDeadline = `now() - interval '1 minute'`, `now() - interval '5 minutes'`
		}
		e.setState(p, "AWAITING_SUBAGENT", parentDeadline)
		e.seal(p)
		child := p + "-child"
		e.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, parent_run_id, depth)
			SELECT tenant_id, $2, thread_id, agent_id, release_id, release_digest, owner, 'AWAITING_INPUT', 'child-k', 'x', input, `+childDeadline+`, id, 1 FROM runs WHERE id = $1`, p, child)
		e.exec(`UPDATE runs SET `+sealAll+` WHERE id = $1`, child)
		e.exec(`UPDATE runs SET credential_ref = $2 WHERE id = $1`, child, p)
		e.addCall(child, "c1", "PENDING_CONFIRMATION", `now() + interval '1 hour'`)
		e.exec(`UPDATE runs SET wait_until = now() + interval '1 hour' WHERE id = $1`, child)
		e.sweep()
		e.sweep() // (a second pass: whatever the first left because of the order it met them in)
		pr, cr := e.row(p), e.row(child)
		if pr.Status != run.StatusFailed || pr.Code != run.FailTimeout || len(e.sealedLeft(p)) != 0 {
			t.Errorf("%s: parent %+v %v", name, pr, e.sealedLeft(p))
		}
		if !run.Terminal(cr.Status) || len(e.sealedLeft(child)) != 0 || e.callState(child, "c1") == run.CallPendingConfirmation {
			t.Errorf("%s: child %+v %v", name, cr, e.sealedLeft(child))
		}
	}
	// a child that is not due when its parent ends is ended with it, resting or not
	e := newEnv(t)
	p := e.newRun("par-later-child")
	e.setState(p, "AWAITING_SUBAGENT", `now() - interval '1 minute'`)
	e.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, parent_run_id, depth)
		SELECT tenant_id, 'late-child', thread_id, agent_id, release_id, release_digest, owner, 'QUEUED', 'late-k', 'x', input, now() + interval '3 hours', id, 1 FROM runs WHERE id = $1`, p)
	e.exec(`UPDATE runs SET ` + sealAll + ` WHERE id = 'late-child'`)
	e.sweep()
	if cr := e.row("late-child"); !run.Terminal(cr.Status) || len(e.sealedLeft("late-child")) != 0 {
		t.Fatalf("a child of a parent that ended outlives it: %+v", cr)
	}
}

// the interleavings: the sweeper meets a database that chooses it as the victim of a deadlock, and a Finish that locks what the sweeper holds
func TestTheSweepAndFinishBothCompleteWhenTheirTransactionsCross(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// (1) the database ends a deadlock by choosing the sweeper's transaction: the sweep tries it again and the run is ended
	id := e.newRun("dl-sweep")
	e.setState(id, "QUEUED", `now() - interval '1 minute'`)
	e.seal(id)
	var once sync.Once
	e.store.SetTestHook(func(point, runID string) error {
		if point == "sweep:locked" && runID == id {
			var err error
			once.Do(func() { err = &pgconn.PgError{Code: "40P01", Message: "deadlock detected"} })
			return err
		}
		return nil
	})
	if res := e.sweep(); res.Ended != 1 || res.Failed != 0 {
		t.Fatalf("%+v", res)
	}
	// (2) the same for Finish
	fid := e.newRun("dl-finish")
	e.exec(`UPDATE runs SET status = 'RUNNING', lease_owner = 'w', lease_until = now() + interval '1 minute', fencing_epoch = 7 WHERE id = $1`, fid)
	e.seal(fid)
	var once2 sync.Once
	e.store.SetTestHook(func(point, runID string) error {
		if point == "finish:locked" && runID == fid {
			var err error
			once2.Do(func() { err = &pgconn.PgError{Code: "40P01", Message: "deadlock detected"} })
			return err
		}
		return nil
	})
	claim := &run.Claim{TenantID: e.tenantA, RunID: fid, WorkerID: "w", Epoch: 7}
	if err := e.store.Finish(ctx, claim, run.StatusCompleted, "", "", nil); err != nil {
		t.Fatalf("Finish after a deadlock: %v", err)
	}
	if got := e.row(fid); got.Status != run.StatusCompleted || len(e.sealedLeft(fid)) != 0 {
		t.Fatalf("%+v", got)
	}
	e.store.SetTestHook(nil)

	// (3) a parent that the sweeper holds and a child that finishes: the child's Finish waits for the parent's row, and both complete
	p := e.newRun("dl-parent")
	e.setState(p, "AWAITING_SUBAGENT", `now() - interval '1 minute'`)
	e.seal(p)
	c := p + "-c"
	e.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, parent_run_id, depth, lease_owner, lease_until, fencing_epoch)
		SELECT tenant_id, $2, thread_id, agent_id, release_id, release_digest, owner, 'RUNNING', 'dl-child-k', 'x', input, now() + interval '1 hour', id, 1, 'cw', now() + interval '1 minute', 3 FROM runs WHERE id = $1`, p, c)
	e.exec(`UPDATE runs SET `+sealAll+` WHERE id = $1`, c)
	held, release := make(chan struct{}), make(chan struct{})
	var childLocked atomic.Bool
	e.store.SetTestHook(func(point, runID string) error {
		if point == "sweep:locked" && runID == p {
			close(held)
			<-release
		}
		if point == "finish:locked" && runID == c {
			childLocked.Store(true)
		}
		return nil
	})
	defer e.store.SetTestHook(nil)
	var wg sync.WaitGroup
	var sweepErr, finishErr error
	wg.Add(1)
	go func() { defer wg.Done(); _, sweepErr = e.store.Sweep(ctx) }()
	<-held
	finished := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		finishErr = e.store.Finish(ctx, &run.Claim{TenantID: e.tenantA, RunID: c, WorkerID: "cw", Epoch: 3}, run.StatusCompleted, "", "", nil)
		close(finished)
	}()
	select {
	case <-finished:
		t.Fatal("the child finished while the sweeper held its parent: the order of the locks is not parent first")
	case <-time.After(300 * time.Millisecond):
	}
	if childLocked.Load() {
		t.Fatal("Finish took the child's row before its parent's: it can deadlock with a sweeper that holds the parent and wants the child")
	}
	close(release)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the sweep and the Finish did not both complete")
	}
	// the sweeper did not end the child that a worker holds (it asked it to stop); the child's own Finish may have found the claim lost: either ends well
	if sweepErr != nil {
		t.Fatalf("sweep: %v", sweepErr)
	}
	if finishErr != nil && !errors.Is(finishErr, run.ErrFenced) {
		t.Fatalf("finish: %v", finishErr)
	}
	if pr := e.row(p); pr.Status != run.StatusFailed || len(e.sealedLeft(p)) != 0 {
		t.Fatalf("parent %+v", pr)
	}
	if cr := e.row(c); !run.Terminal(cr.Status) || len(e.sealedLeft(c)) != 0 {
		t.Fatalf("child %+v", cr)
	}
}

// 9.4 item 7 and C3: a confirmation and the sweeper both lock the run's row and read again under the lock, so one of them wins and the other sees it.
func TestAConfirmationRacingTheSweepNeverBoth(t *testing.T) {
	e := newEnv(t)
	mk := func(name, deadline string) (id, owner string) {
		id = e.newRun(name)
		e.setState(id, "AWAITING_INPUT", deadline)
		e.addCall(id, "c1", "PENDING_CONFIRMATION", `now() + interval '1 hour'`)
		e.exec(`UPDATE runs SET wait_until = NULL WHERE id = $1`, id) // due now to the sweeper, which meets a run that is not past its time
		e.seal(id)
		if err := e.q(`SELECT owner FROM runs WHERE id = $1`, id).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		return id, owner
	}
	defer e.store.SetTestHook(nil)

	// the decision has the row first: the sweeper, which reaches the row while the decision holds it, waits; it then finds the run queued and leaves it
	id, owner := mk("race-decide-first", `now() + interval '30 minutes'`)
	sweepDone := make(chan run.SweepResult, 1)
	e.store.SetTestHook(func(point, runID string) error {
		if point == "decide:locked" && runID == id {
			go func() { res, _ := e.store.Sweep(context.Background()); sweepDone <- res }()
			time.Sleep(500 * time.Millisecond) // long enough for the sweeper to reach the row and wait for it
			select {
			case <-sweepDone:
				t.Error("the sweeper did not wait for the row the decision holds")
			default:
			}
		}
		return nil
	})
	if _, err := e.store.DecideToolCall(context.Background(), e.tenantA, owner, id, "c1", postgres.DecisionConfirm); err != nil {
		t.Fatalf("the decision: %v", err)
	}
	res := <-sweepDone
	if got := e.row(id); got.Status != run.StatusQueued || e.callState(id, "c1") != run.CallConfirmed || len(e.sealedLeft(id)) != len(sealedColumns) {
		t.Fatalf("decide first: %+v %s %v (%+v)", got, e.callState(id, "c1"), e.sealedLeft(id), res)
	}

	// the sweeper has the row first, and the run is past its deadline: the decision waits, then finds the run ended, and confirms nothing
	id, owner = mk("race-sweep-first", `now() - interval '1 minute'`)
	held, release := make(chan struct{}), make(chan struct{})
	e.store.SetTestHook(func(point, runID string) error {
		if point == "sweep:locked" && runID == id {
			close(held)
			<-release
		}
		return nil
	})
	go func() { _, _ = e.store.Sweep(context.Background()) }()
	<-held
	decided := make(chan error, 1)
	go func() {
		_, err := e.store.DecideToolCall(context.Background(), e.tenantA, owner, id, "c1", postgres.DecisionConfirm)
		decided <- err
	}()
	select {
	case <-decided:
		t.Fatal("the decision did not wait for the sweeper's lock")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-decided:
		var se *postgres.Error
		if !errors.As(err, &se) || se.Code != "CONFLICT" {
			t.Fatalf("a decision after the run was ended: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the decision never returned")
	}
	if got := e.row(id); got.Status != run.StatusFailed || e.callState(id, "c1") == run.CallConfirmed || len(e.sealedLeft(id)) != 0 {
		t.Fatalf("sweep first: %+v %s", got, e.callState(id, "c1"))
	}
}

// the same race, a hundred times, without a hook, under -race: never a confirmed call on a run that was ended
func TestAHundredConfirmationsRacingTheSweepNeverEndBoth(t *testing.T) {
	e := newEnv(t)
	var owner string
	for i := 0; i < 100; i++ {
		id := e.newRun(fmt.Sprintf("race-%d", i))
		e.setState(id, "AWAITING_INPUT", `now() + interval '1 hour'`)
		e.addCall(id, "c1", "PENDING_CONFIRMATION", `now() + interval '1 hour'`)
		e.exec(`UPDATE runs SET wait_until = NULL WHERE id = $1`, id) // due now to the sweeper, which then finds the confirmation open
		e.seal(id)
		if owner == "" {
			_ = e.q(`SELECT owner FROM runs WHERE id = $1`, id).Scan(&owner)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = e.store.DecideToolCall(context.Background(), e.tenantA, owner, id, "c1", postgres.DecisionConfirm)
		}()
		go func() { defer wg.Done(); _, _ = e.store.Sweep(context.Background()) }()
		wg.Wait()
		got, state := e.row(id), e.callState(id, "c1")
		if state == run.CallConfirmed && got.Status != run.StatusQueued {
			t.Fatalf("%d: the call is confirmed and the run is %s", i, got.Status)
		}
		if got.Status == run.StatusFailed {
			t.Fatalf("%d: a run within its time was failed: %+v", i, got)
		}
		e.exec(`UPDATE runs SET status = 'COMPLETED', `+clearAll+` WHERE id = $1`, id) // (the tenant's limit of runs that are not over is ten)
	}
}

// D245: when a run comes to rest waiting for a decision, the time it is next due is written with the state, so that the sweeper selects it by that.
func TestARunThatComesToRestWaitingHasItsWaitUntil(t *testing.T) {
	e := newEnv(t)
	id := e.newRun("rest-wait")
	e.exec(`UPDATE runs SET status = 'RUNNING', lease_owner = 'w', lease_until = now() + interval '1 minute', fencing_epoch = 5 WHERE id = $1`, id)
	e.addCall(id, "c1", "PENDING_CONFIRMATION", `now() + interval '40 minutes'`)
	e.addCall(id, "c2", "PENDING_CONFIRMATION", `now() + interval '15 minutes'`)
	if err := e.store.Finish(context.Background(), &run.Claim{TenantID: e.tenantA, RunID: id, WorkerID: "w", Epoch: 5}, run.StatusAwaitingInput, "", "", nil); err != nil {
		t.Fatal(err)
	}
	got := e.row(id)
	if got.Wait == nil || time.Until(*got.Wait) < 14*time.Minute || time.Until(*got.Wait) > 16*time.Minute {
		t.Fatalf("%+v", got)
	}
}

func TestNoTerminalPathLeavesASealedColumn(t *testing.T) {
	e := newEnv(t) // (every scratch database has the CHECK: a path that left a column set would fail its statement)
	ctx := context.Background()
	claimed := func(name string, epoch int64) (string, *run.Claim) {
		id := e.newRun(name)
		e.exec(`UPDATE runs SET status = 'RUNNING', lease_owner = 'w', lease_until = now() + interval '1 minute', fencing_epoch = $2 WHERE id = $1`, id, epoch)
		e.seal(id)
		return id, &run.Claim{TenantID: e.tenantA, RunID: id, WorkerID: "w", Epoch: epoch}
	}
	for _, status := range []string{run.StatusCompleted, run.StatusFailed, run.StatusCanceled} {
		id, c := claimed("fin-"+strings.ToLower(status), 4)
		if err := e.store.Finish(ctx, c, status, "X", "x", nil); err != nil {
			t.Fatalf("Finish %s: %v", status, err)
		}
		if left := e.sealedLeft(id); len(left) > 0 {
			t.Errorf("Finish %s left %v", status, left)
		}
	}
	// the owner cancels a run at rest, and the cascade takes its children
	p := e.newRun("cancel-parent")
	e.setState(p, "AWAITING_SUBAGENT", `now() + interval '1 hour'`)
	e.seal(p)
	e.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, parent_run_id, depth)
		SELECT tenant_id, 'cancel-child', thread_id, agent_id, release_id, release_digest, owner, 'QUEUED', 'cc-k', 'x', input, now() + interval '1 hour', id, 1 FROM runs WHERE id = $1`, p)
	e.exec(`UPDATE runs SET ` + sealAll + ` WHERE id = 'cancel-child'`)
	var owner string
	_ = e.q(`SELECT owner FROM runs WHERE id = $1`, p).Scan(&owner)
	if _, err := e.store.CancelRun(ctx, e.tenantA, owner, p); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{p, "cancel-child"} {
		if got := e.row(id); got.Status != run.StatusCanceled || len(e.sealedLeft(id)) != 0 {
			t.Errorf("%s: %+v %v", id, got, e.sealedLeft(id))
		}
	}
	// the sweep, and the run a worker finds past its deadline (the harness fails it through Finish)
	s := e.newRun("sweep-path")
	e.setState(s, "QUEUED", `now() - interval '1 minute'`)
	e.seal(s)
	e.sweep()
	if len(e.sealedLeft(s)) != 0 {
		t.Errorf("sweep left %v", e.sealedLeft(s))
	}
	// each set of columns separately, so that a path that cleared some of them is found
	for _, col := range sealedColumns {
		id, c := claimed("one-"+col, 9)
		e.exec(`UPDATE runs SET `+clearAll+` WHERE id = $1`, id)
		switch col {
		case "credential_expires_at", "credential_renewing_until", "cmi_renewing_until":
			e.exec(`UPDATE runs SET `+col+` = now() WHERE id = $1`, id)
		case "credential_ref", "credential_renew_token", "cmi_credential_ref", "cmi_renew_token":
			e.exec(`UPDATE runs SET `+col+` = 'x' WHERE id = $1`, id)
		default:
			e.exec(`UPDATE runs SET `+col+` = '\x01' WHERE id = $1`, id)
		}
		if err := e.store.Finish(ctx, c, run.StatusCompleted, "", "", nil); err != nil || len(e.sealedLeft(id)) != 0 {
			t.Errorf("a run with only %s: %v %v", col, err, e.sealedLeft(id))
		}
	}
}

func TestTheDatabaseRefusesATerminalRunWithASealedColumn(t *testing.T) {
	e := newEnv(t)
	id := e.newRun("refuse")
	e.seal(id)
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	for _, status := range []string{"COMPLETED", "FAILED", "CANCELED"} {
		_, err := conn.Exec(context.Background(), `UPDATE runs SET status = $2 WHERE id = $1`, id, status)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "23514" {
			t.Errorf("%s: %v", status, err)
		}
	}
	if _, err := conn.Exec(context.Background(), `UPDATE runs SET status = 'FAILED', `+clearAll+` WHERE id = $1`, id); err != nil {
		t.Errorf("a terminal run with the columns cleared in the same statement is refused: %v", err)
	}
}

// 9.4 item 6: migration 21 backfills wait_until and clears what ended runs still held, tenant by tenant, as an owner that is neither a superuser nor
// BYPASSRLS (the policies apply to it).
func TestMigration21BackfillsUnderForcedRowLevelSecurity(t *testing.T) { migration21(t, false) }

// D255: compose applies the migrations as a superuser, which the row-level security does not hold: each statement of the loop must name its tenant, or each
// pass rewrites every tenant's rows. Counted by a trigger: no row of runs is updated more than once.
func TestMigration21AsASuperuserUpdatesEachRowOnce(t *testing.T) { migration21(t, true) }

// oldDatabase is a database with the migrations before the one named, applied by a superuser or by an owner whom the policies hold, and in each of two tenants a run that waits and three that
// have ended, all of which hold sealed columns.
func oldDatabase(t *testing.T, superuser bool, before string) (conn *pgx.Conn, ownerURL string, tenants []string, apply func(name string)) {
	t.Helper()
	base := os.Getenv("IDP_TEST_PG_OWNER_URL")
	if base == "" {
		t.Skip("IDP_TEST_PG_OWNER_URL is not set")
	}
	ctx := context.Background()
	su, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	db := fmt.Sprintf("it_mig%s_%d", before, time.Now().UnixNano())
	if _, err := su.Exec(ctx, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'it_mig_owner') THEN CREATE ROLE it_mig_owner LOGIN CREATEROLE NOBYPASSRLS PASSWORD 'o'; END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := su.Exec(ctx, "CREATE DATABASE "+db+" OWNER it_mig_owner"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer su.Close(context.Background())
		_, _ = su.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
	})
	u, _ := url.Parse(base)
	u.Path = "/" + db
	if !superuser {
		u.User = url.UserPassword("it_mig_owner", "o")
	}
	if conn, err = pgx.Connect(ctx, u.String()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	files, _ := migrations.FS.ReadDir(".")
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	sort.Strings(names)
	apply = func(name string) {
		b, _ := migrations.FS.ReadFile(name)
		if _, err := conn.Exec(ctx, string(b)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if n < before {
			apply(n)
			if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES (left($1, 4)::int, $1)`, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	tenants = []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"}
	for i, tn := range tenants {
		if _, err := conn.Exec(ctx, fmt.Sprintf(`INSERT INTO tenants (id, slug) VALUES ('%s', 'mig-t%d')`, tn, i)); err != nil {
			t.Fatal(err)
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		stmts := []string{
			fmt.Sprintf(`SELECT set_config('app.tenant_id', '%s', true)`, tn),
			fmt.Sprintf(`INSERT INTO agents (id, tenant_id, name, display_name, definition, created_by) VALUES ('aaaaaaaa-0000-4000-8000-00000000000%d', '%s', 'a', 'a', '{}', 'x')`, i+1, tn),
			fmt.Sprintf(`INSERT INTO agent_releases (id, tenant_id, agent_id, version, status, document, digest, created_by) VALUES ('bbbbbbbb-0000-4000-8000-00000000000%d', '%s', 'aaaaaaaa-0000-4000-8000-00000000000%d', 1, 'APPROVED', '{}', 'sha256:x', 'x')`, i+1, tn, i+1),
			fmt.Sprintf(`INSERT INTO threads (tenant_id, id, owner, agent_id) VALUES ('%s', 'thr', 'o', 'aaaaaaaa-0000-4000-8000-00000000000%d')`, tn, i+1),
		}
		for _, st := range []string{"AWAITING_INPUT", "COMPLETED", "FAILED", "CANCELED"} {
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, credential, credential_expires_at, credential_refresh, cmi_credential, file_tickets, credential_ref, credential_renew_token, cmi_renew_token)
				VALUES ('%s', 'run-%s-%d', 'thr', 'aaaaaaaa-0000-4000-8000-00000000000%d', 'bbbbbbbb-0000-4000-8000-00000000000%d', 'sha256:x', 'o', '%s', 'k-%s', 'x', '{}', now() + interval '1 hour', '\x01', now(), '\x02', '\x03', '\x04', 'r', 't', 'c')`,
				tn, strings.ToLower(st), i, i+1, i+1, st, st))
		}
		stmts = append(stmts,
			fmt.Sprintf(`INSERT INTO tool_calls (tenant_id, run_id, id, step, message_id, tool, arguments, arguments_sha256, state, confirmation_expires_at) VALUES ('%s', 'run-awaiting_input-%d', 'c1', 1, 'm', 't', '{}', 'x', 'PENDING_CONFIRMATION', now() + interval '20 minutes')`, tn, i),
			fmt.Sprintf(`INSERT INTO tool_calls (tenant_id, run_id, id, step, message_id, tool, arguments, arguments_sha256, state, confirmation_expires_at) VALUES ('%s', 'run-awaiting_input-%d', 'c2', 1, 'm', 't', '{}', 'x', 'PENDING_CONFIRMATION', now() + interval '10 minutes')`, tn, i))
		for _, q := range stmts {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return conn, u.String(), tenants, apply
}

func migration21(t *testing.T, superuser bool) {
	ctx := context.Background()
	conn, _, tenants, apply := oldDatabase(t, superuser, "0021")
	if superuser {
		for _, q := range []string{`CREATE TABLE upd_count (id text)`,
			`CREATE FUNCTION count_upd() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN INSERT INTO upd_count VALUES (NEW.id); RETURN NEW; END $f$`,
			`CREATE TRIGGER count_upd AFTER UPDATE ON runs FOR EACH ROW EXECUTE FUNCTION count_upd()`} {
			if _, err := conn.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	apply("0021_sweep.sql")
	if superuser {
		var most, rows int
		if err := conn.QueryRow(ctx, `SELECT coalesce(max(n), 0), count(*) FROM (SELECT count(*) n FROM upd_count GROUP BY id) x`).Scan(&most, &rows); err != nil || most != 1 || rows == 0 {
			t.Errorf("a row was updated %d times (%d rows updated): %v", most, rows, err)
		}
	}
	for i, tn := range tenants {
		tx, _ := conn.Begin(ctx)
		_, _ = tx.Exec(ctx, fmt.Sprintf(`SELECT set_config('app.tenant_id', '%s', true)`, tn))
		var wait *time.Time
		var minutes float64
		if err := tx.QueryRow(ctx, `SELECT wait_until, extract(epoch FROM wait_until - now()) / 60 FROM runs WHERE id = $1`, fmt.Sprintf("run-awaiting_input-%d", i)).Scan(&wait, &minutes); err != nil || wait == nil || minutes < 9 || minutes > 11 {
			t.Errorf("tenant %d: wait_until %v (%.1f minutes): %v", i, wait, minutes, err)
		}
		var left int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE tenant_id = $1 AND status IN ('COMPLETED', 'FAILED', 'CANCELED') AND (credential IS NOT NULL OR credential_expires_at IS NOT NULL OR credential_refresh IS NOT NULL OR credential_ref IS NOT NULL OR credential_renew_token IS NOT NULL OR cmi_credential IS NOT NULL OR cmi_renew_token IS NOT NULL OR file_tickets IS NOT NULL)`, tn).Scan(&left); err != nil || left != 0 {
			t.Errorf("tenant %d: %d ended runs still hold a sealed column: %v", i, left, err)
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM runs WHERE tenant_id = $1 AND status = 'AWAITING_INPUT' AND credential IS NOT NULL`, tn).Scan(&waiting); err != nil || waiting != 1 {
			t.Errorf("a run that waits keeps its credential: %d %v", waiting, err)
		}
		_ = tx.Rollback(ctx)
	}
	// and the constraint of migration 25 can be added now, without the clearing that comes before it there
	b, _ := migrations.FS.ReadFile("0025_terminal_purged.sql")
	_, check, _ := strings.Cut(string(b), "ALTER TABLE")
	if _, err := conn.Exec(ctx, "ALTER TABLE"+check); err != nil || !strings.Contains(check, "runs_terminal_purged") {
		t.Errorf("after the backfill the CHECK applies: %v", err)
	}
}

// D429: migration 25 clears what an old program left on runs that have ended, and from then on the database refuses a sealed column there. As an owner whom the policies hold, and as a superuser.
func TestMigration25KeepsTheSealedColumnsOffAnEndedRun(t *testing.T) {
	for _, superuser := range []bool{false, true} {
		t.Run(fmt.Sprintf("superuser %v", superuser), func(t *testing.T) {
			conn, ownerURL, tenants, _ := oldDatabase(t, superuser, "0025")
			ctx := context.Background()
			in := func(i int, q string, args ...any) (rows []string, err error) { // a statement in the tenant's rows
				err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenants[i]); err != nil {
						return err
					}
					r, _ := tx.Query(ctx, q, args...)
					rows, err = pgx.CollectRows(r, pgx.RowTo[string])
					return err
				})
				return rows, err
			}
			must := func(i int, q string, args ...any) []string {
				t.Helper()
				rows, err := in(i, q, args...)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return rows
			}
			held := `SELECT r.id || ' ' || c.key FROM runs r, jsonb_each(to_jsonb(r)) c WHERE r.tenant_id = $1 AND r.status = ANY ($2) AND c.key = ANY ($3) AND c.value <> 'null' ORDER BY 1`
			ended, waits := []string{"COMPLETED", "FAILED", "CANCELED"}, []string{"AWAITING_INPUT"}
			kept, place := make([][]string, 2), make([][]string, 2)
			where := `SELECT id || ctid::text FROM runs WHERE tenant_id = $1 AND (status = 'AWAITING_INPUT' OR id = 'clean') ORDER BY 1`
			for i, tn := range tenants {
				must(i, `UPDATE runs SET `+sealAll+` WHERE tenant_id = $1`, tn)
				// one that holds nothing, and one for each of the columns that holds that alone
				for _, only := range append([]string{"clean"}, sealedColumns...) {
					must(i, `INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at)
						SELECT tenant_id, $2, thread_id, agent_id, release_id, release_digest, owner, 'FAILED', $2, 'x', input, now() FROM runs WHERE tenant_id = $1 AND status = 'COMPLETED'`, tn, only)
					if only != "clean" {
						must(i, `UPDATE runs r SET `+only+` = w.`+only+` FROM runs w WHERE r.tenant_id = $1 AND r.id = $2 AND w.tenant_id = $1 AND w.status = 'AWAITING_INPUT'`, tn, only)
					}
				}
				if n := len(must(i, held, tn, ended, sealedColumns)); n != 4*len(sealedColumns) {
					t.Fatalf("the ended runs hold %d values: this test proves nothing", n)
				}
				kept[i], place[i] = must(i, `SELECT to_jsonb(r)::text FROM runs r WHERE tenant_id = $1 AND status = 'AWAITING_INPUT'`, tn), must(i, where, tn)
			}
			applied, err := postgres.Migrate(ctx, ownerURL)
			if err != nil || len(applied) == 0 || applied[0] != "0025_terminal_purged.sql" {
				t.Fatalf("applied %v: %v", applied, err)
			}
			for i, tn := range tenants {
				if left := must(i, held, tn, ended, sealedColumns); len(left) != 0 {
					t.Errorf("tenant %d: ended runs still hold %v", i, left)
				}
				if got := must(i, `SELECT to_jsonb(r)::text FROM runs r WHERE tenant_id = $1 AND status = 'AWAITING_INPUT'`, tn); !slices.Equal(got, kept[i]) || len(must(i, held, tn, waits, sealedColumns)) != len(sealedColumns) {
					t.Errorf("tenant %d: the run that waits was %v and is %v", i, kept[i], got)
				}
				if got := must(i, where, tn); !slices.Equal(got, place[i]) {
					t.Errorf("tenant %d: a run with nothing to clear was written: %v, before %v", i, got, place[i])
				}
				for _, only := range sealedColumns {
					_, err := in(i, `UPDATE runs r SET `+only+` = w.`+only+` FROM runs w WHERE r.tenant_id = $1 AND r.id = 'clean' AND w.tenant_id = $1 AND w.status = 'AWAITING_INPUT'`, tn)
					var pe *pgconn.PgError
					if !errors.As(err, &pe) || pe.ConstraintName != "runs_terminal_purged" {
						t.Errorf("tenant %d: %s is put back on an ended run: %v", i, only, err)
					}
				}
			}
		})
	}
}

// D259: a run that is ended takes the rows of its active children with it under a lock, after its own: a child that a Finish or a decision holds is waited for.
func TestEndingARunWaitsForTheRowsOfItsChildren(t *testing.T) {
	e := newEnv(t)
	p := e.newRun("lock-parent")
	e.setState(p, "AWAITING_SUBAGENT", `now() - interval '1 minute'`)
	e.exec(`INSERT INTO runs (tenant_id, id, thread_id, agent_id, release_id, release_digest, owner, status, idempotency_key, request_sha256, input, deadline_at, parent_run_id, depth)
		SELECT tenant_id, 'lock-child', thread_id, agent_id, release_id, release_digest, owner, 'QUEUED', 'lock-k', 'x', input, now() + interval '1 hour', id, 1 FROM runs WHERE id = $1`, p)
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
	if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = 'lock-child' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { e.sweep(); close(done) }()
	select {
	case <-done:
		_ = tx.Rollback(ctx)
		t.Fatal("the sweep ended the parent and its child while another transaction held the child's row")
	case <-time.After(400 * time.Millisecond):
	}
	_ = tx.Commit(ctx)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep did not go on once the row was free")
	}
	if got := e.row("lock-child"); !run.Terminal(got.Status) {
		t.Fatalf("%+v", got)
	}
}

// D261: in production the sweeper reads the database's clock, which wrote the leases and the deadlines: the store Open returns has no process clock, and
// a pass reads the time from the database. A test that sets its own clock (Store.Now) is the only way the process clock is used.
func TestTheSweepReadsTheDatabaseClockUnlessATestSetsItsOwn(t *testing.T) {
	e := newEnv(t)
	if e.store.Now != nil {
		t.Fatal("postgres.Open set a process clock: the sweeper would compare the database's lease_until with it")
	}
	var mu sync.Mutex
	var points []string
	e.store.SetTestHook(func(point, runID string) error {
		mu.Lock()
		points = append(points, point)
		mu.Unlock()
		return nil
	})
	defer e.store.SetTestHook(nil)
	id := e.newRun("clock")
	e.setState(id, "QUEUED", `now() - interval '1 minute'`)
	e.sweep()
	mu.Lock()
	n := 0
	for _, p := range points {
		if p == "clock:db" {
			n++
		}
	}
	mu.Unlock()
	if n < 2 { // the selection and the run's own transaction
		t.Fatalf("the database's clock was read %d times: %v", n, points)
	}
	if got := e.row(id); got.Status != run.StatusFailed {
		t.Fatalf("%+v", got)
	}
	// with a clock of the test's own, the database is not asked
	mu.Lock()
	points = nil
	mu.Unlock()
	e.store.Now = func() time.Time { return time.Now() }
	defer func() { e.store.Now = nil }()
	e.sweep()
	mu.Lock()
	defer mu.Unlock()
	for _, p := range points {
		if p == "clock:db" {
			t.Fatal("the database's clock was read though the test set its own")
		}
	}
}

// D263: a confirmation that expires inside the run's time is expired, the model is told so, and the run goes on to its answer (D35).
func TestAnExpiredConfirmationWithinTheRunsTimeEndsInAnAnswerThatSaysSo(t *testing.T) {
	e := newEnv(t)
	e.publish("confirmer", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	r := e.must(202, "POST", "/v1/agents/confirmer/runs", "carol", runBody("thr-exp", "echo more"), "Idempotency-Key", "k-exp")
	id := r["runId"].(string)
	e.drive()
	if got := e.row(id); got.Status != "AWAITING_INPUT" {
		t.Fatalf("%+v", got)
	}
	e.exec(`UPDATE tool_calls SET confirmation_expires_at = now() - interval '1 minute' WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION'`, id)
	e.exec(`UPDATE runs SET wait_until = NULL WHERE id = $1`, id)
	if res := e.sweep(); res.Requeued != 1 {
		t.Fatalf("%+v", res)
	}
	e.drive()
	got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil)
	msgs := e.must(200, "GET", "/v1/threads/thr-exp/messages", "carol", nil)["messages"].([]any)
	if got["status"] != run.StatusCompleted || !strings.Contains(msgs[len(msgs)-1].(map[string]any)["content"].(string), "expired") {
		t.Fatalf("%v %v", got, msgs)
	}
}

// D267: the deadline of a run and the expiry of a confirmation are written from the database's clock, the one the sweeper judges them by, not from the
// clock of the API or the worker process. The worker's clock here is two hours behind: a confirmation that took its time from it would expire two hours
// too early.
func TestDeadlinesAndConfirmationExpiriesAreWrittenFromTheDatabaseClock(t *testing.T) {
	e := newEnv(t)
	if e.store.Now != nil {
		t.Fatal("the store has a process clock")
	}
	var mu sync.Mutex
	clockReads := 0
	e.store.SetTestHook(func(point, runID string) error {
		if point == "clock:db" {
			mu.Lock()
			clockReads++
			mu.Unlock()
		}
		return nil
	})
	defer e.store.SetTestHook(nil)
	e.publish("clockconf", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	e.harness.Now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	defer func() { e.harness.Now = time.Now }()
	mu.Lock()
	before := clockReads
	mu.Unlock()
	r := e.must(202, "POST", "/v1/agents/clockconf/runs", "carol", runBody("thr-clk", "echo more"), "Idempotency-Key", "k-clk")
	id := r["runId"].(string)
	mu.Lock()
	if clockReads == before {
		t.Error("the run was created with a deadline from the process clock: the database's clock was not read")
	}
	mu.Unlock()
	var dead, dbNow time.Time
	if err := e.q(`SELECT deadline_at, now() FROM runs WHERE id = $1`, id).Scan(&dead, &dbNow); err != nil {
		t.Fatal(err)
	}
	if d := dead.Sub(dbNow); d < 4*time.Minute || d > 6*time.Minute { // the run limit of this agent is 300 s
		t.Errorf("the deadline is %v after the database's now", d)
	}
	e.drive()
	if got := e.row(id); got.Status != "AWAITING_INPUT" {
		t.Fatalf("%+v", got)
	}
	var exp time.Time
	if err := e.q(`SELECT confirmation_expires_at, now() FROM tool_calls WHERE run_id = $1 AND state = 'PENDING_CONFIRMATION'`, id).Scan(&exp, &dbNow); err != nil {
		t.Fatal(err)
	}
	// 900 s of confirmation, cut at the run's deadline (300 s): at the deadline, from the database's clock
	if !exp.Equal(dead) {
		t.Errorf("the confirmation expires at %v, the run's deadline is %v (the process clock was two hours behind)", exp, dead)
	}
}
