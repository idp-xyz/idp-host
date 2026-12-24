package integration

// Where the closing step of a run (ADR-0001 D412) meets the messages a member sends to it (D400-D403), on real PostgreSQL.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// once lets the worker serve n claims.
func (e *env) once(n int) {
	e.t.Helper()
	for range n {
		if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
			e.t.Fatal(ok, err)
		}
	}
}

// slip puts a message into the store as if it had been taken in: the API takes none once the closing step has started, and the store must be right without it.
func (e *env) slip(id, text string) {
	e.t.Helper()
	e.exec(`INSERT INTO run_messages (tenant_id, run_id, seq, id, content, content_sha256, idempotency_key)
		SELECT tenant_id, id, (SELECT count(*) + 1 FROM run_messages WHERE run_id = $1), 'msg_slipped_' || $2, $2, 'x', 'slipped-' || $2 FROM runs WHERE id = $1`, id, text)
}

// lost takes the run from its worker, as another one would.
func (e *env) lost(id string) {
	e.t.Helper()
	e.exec(`UPDATE runs SET fencing_epoch = fencing_epoch + 1, lease_until = now() - interval '1 second' WHERE id = $1`, id)
}

// says is what the thread holds of what members said.
func (e *env) says(thread string) string {
	var out []string
	for _, m := range e.thread(thread) {
		if m.Role == agui.RoleUser {
			out = append(out, m.Content)
		}
	}
	return strings.Join(out, " | ")
}

// D400, D401, D412: a message taken while the sub-agent works is given to the closing step, which answers it; once that step has started no other is to come, so nothing more is taken in.
func TestTheClosingStepIsTheLastThatIsGivenAMessage(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(1500))
	e.model.Script = costing(1000, plans{"lead": {{give("leaf", "one")}}}.script)
	id := e.start("top", "carol", "thr-closing-msg", "lead", nil)
	e.once(1)
	first := e.taken(id, "k1", "and the weather?")
	e.once(1)
	var during, repeat string
	e.model.Script = costing(1000, func(msgs []fakemodel.Message, _ []string) fakemodel.Turn {
		st, out := e.interject(id, "carol", "k2", "one more")
		during = fmt.Sprint(st, " ", errCode(out), " ", out["error"])
		st, out = e.interject(id, "carol", "k1", "and the weather?")
		repeat = fmt.Sprint(st, " ", out["messageId"], " ", out["state"], " ", out["step"])
		return fakemodel.Turn{Text: "It rains, and part one is all there is."}
	})
	e.drive()
	if s := e.did(id); s.Status != run.StatusCompleted || s.Closing != 2 || s.Steps != 2 || s.Last != "It rains, and part one is all there is." {
		t.Errorf("%+v", s)
	}
	if !strings.HasPrefix(during, "409 RUN_ENDING ") || !strings.Contains(during, "token budget") {
		t.Errorf("a message in the closing step: %s", during)
	}
	if repeat != fmt.Sprintf("200 %s delivered 2", first) {
		t.Errorf("the repeat of the one before it: %s", repeat)
	}
	last, note := spoken(e.model.Last())
	if !strings.HasSuffix(line(last), " | user:and the weather?") || !strings.Contains(note, "the last 1 user message(s)") || !strings.Contains(note, "is used up: no tool can be called any more") {
		t.Errorf("%s\n%s", line(last), note)
	}
	if all, given := e.messageRows(id); all != 1 || given != 1 || e.closings(0) != 1 || undelivered(e.runOf(id)) != nil {
		t.Errorf("%d of %d delivered, %d closing steps, %v", given, all, e.closings(0), undelivered(e.runOf(id)))
	}
	e.allCallsAnswered()
}

// D401, D412: a worker dies in the closing step after the messages were given to it. The next one takes the same step: what was delivered is on the thread and is not delivered again,
// what came since is, and a message after the last answer of the run is no answer.
func TestAClosingStepTakenAgainIsGivenWhatCameSince(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(2500))
	p := plans{"lead": {{give("leaf", "one")}}}
	e.model.Script = costing(1000, p.script)
	id := e.start("top", "carol", "thr-again", "lead", nil)
	e.once(2)
	// the second step answers, a message comes meanwhile, and the tree has used its tokens: the third is the closing one, and its worker dies
	n := 0
	e.model.Script = costing(1000, func([]fakemodel.Message, []string) fakemodel.Turn {
		switch n++; n {
		case 1:
			e.taken(id, "k1", "and the weather?")
			return fakemodel.Turn{Text: "the first answer"}
		case 2:
			e.lost(id)
			return fakemodel.Turn{Text: "nobody hears this"}
		}
		return fakemodel.Turn{Text: "the answer to all"}
	})
	if ok, _ := e.worker.Once(context.Background()); !ok {
		t.Fatal("nothing to claim")
	}
	if s := e.did(id); s.Status != run.StatusRunning || s.Closing != 3 || s.Steps != 3 || e.says("thr-again") != "lead | and the weather?" || n != 2 {
		t.Fatalf("setup: %+v, %q, %d calls", s, e.says("thr-again"), n)
	}
	e.refused(id, "carol", "k2", "too late", 409, "RUN_ENDING") // also while no worker has the run
	e.slip(id, "and the time?")
	e.drive()
	if s := e.did(id); s.Status != run.StatusCompleted || s.Last != "the answer to all" || s.Closing != 3 || s.Steps != 3 || n != 3 {
		t.Errorf("%+v, %d calls", s, n)
	}
	if got := e.says("thr-again"); got != "lead | and the weather? | and the time?" {
		t.Errorf("the thread: %s", got)
	}
	if all, given := e.messageRows(id); all != 2 || given != 2 || e.closings(0) != 2 {
		t.Errorf("%d of %d delivered, %d requests without tools", given, all, e.closings(0))
	}
	var steps []any
	for _, v := range e.wrote(id, "carol", delivered) {
		steps = append(steps, v["step"])
	}
	if fmt.Sprint(steps) != "[3 3]" {
		t.Errorf("delivered in the steps %v", steps)
	}
	last, note := spoken(e.model.Last())
	if !strings.HasSuffix(line(last), "assistant:the first answer | user:and the weather? | user:and the time?") || !strings.Contains(note, "the last 2 user message(s)") {
		t.Errorf("%s\n%s", line(last), note)
	}
	e.allCallsAnswered()
}

// D401, D412: with the answer of the closing step stored, the next worker ends the run and does nothing else: a message that waits is undelivered, a cancel comes too late (D46).
func TestAStoredClosingAnswerIsTheEndOnPostgres(t *testing.T) {
	for name, meanwhile := range map[string]func(e *env, id string){
		"a message": func(e *env, id string) { e.slip(id, "wait") },
		"a cancel":  func(e *env, id string) { e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.tree(treeOf(1500))
			e.model.Script = costing(1000, plans{"lead": {{give("leaf", "one")}}}.script)
			id := e.start("top", "carol", "thr-stored", "lead", nil)
			e.once(2)
			died := false
			e.store.SetTestHook(func(point, runID string) error {
				if point == "finish:locked" && runID == id && !died {
					died = true
					return errors.New("the process is gone")
				}
				return nil
			})
			defer e.store.SetTestHook(nil)
			_, _ = e.worker.Once(context.Background())
			if s := e.did(id); !died || s.Status != run.StatusRunning || s.Closing != 2 || s.Last != "done" {
				t.Fatalf("setup: died %v, %+v", died, s)
			}
			meanwhile(e, id)
			asked := len(e.model.Bodies())
			e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
			e.drive()
			s := e.did(id)
			if s.Status != run.StatusCompleted || s.Last != "done" || s.Steps != 2 || len(e.model.Bodies()) != asked || e.says("thr-stored") != "lead" {
				t.Errorf("%+v, %d requests more, %q", s, len(e.model.Bodies())-asked, e.says("thr-stored"))
			}
			if got := undelivered(e.runOf(id)); name == "a message" && fmt.Sprint(got) != "[wait]" {
				t.Errorf("undelivered: %v", got)
			}
		})
	}
}

// D403, D410, D412: a run that never delegated has its answer and turned back for a message when the tokens are used up. The ceiling does not take the answer back.
func TestTheCeilingDoesNotTakeAnAnswerBack(t *testing.T) {
	e := newEnv(t)
	d := definition("", nil, nil)
	d.Limits.MaxTokensPerTree = 500
	e.publish("alone", d)
	var id string
	e.model.Script = costing(1000, func([]fakemodel.Message, []string) fakemodel.Turn {
		e.taken(id, "k", "and this?")
		return fakemodel.Turn{Text: "the answer"}
	})
	id = e.start("alone", "carol", "thr-alone", "hello", nil)
	e.drive()
	if s := e.did(id); s.Status != run.StatusCompleted || s.Code != "" || s.Last != "the answer" || s.Steps != 1 || s.Closing != 0 {
		t.Errorf("%+v", s)
	}
	if got := undelivered(e.runOf(id)); fmt.Sprint(got) != "[and this?]" {
		t.Errorf("undelivered: %v", got)
	}
}

// D401, D412: neither the start of a closing step nor a second start of it gives a message to a run that is being cancelled.
func TestACancelledClosingStepIsGivenNoMessage(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(1500))
	e.model.Script = costing(1000, plans{"lead": {{give("leaf", "one")}}}.script)
	id := e.start("top", "carol", "thr-cancel-closing", "lead", nil)
	e.once(2)
	ctx := context.Background()
	c, err := e.store.Claim(ctx, "w", time.Minute)
	if err != nil || c == nil || c.RunID != id {
		t.Fatal(err, c)
	}
	e.taken(id, "k", "wait")
	e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil)
	for range 2 {
		start, cancel, err := e.store.StartStep(ctx, c, 10, 0, "fake", "fake-1", 1500)
		if err != nil || !cancel || start.Step != 2 || !start.Closing || start.Answered || len(start.Messages) != 0 {
			t.Errorf("%+v %v %v", start, cancel, err)
		}
	}
	if _, given := e.messageRows(id); given != 0 || e.says("thr-cancel-closing") != "lead" {
		t.Errorf("%d delivered", given)
	}
}
