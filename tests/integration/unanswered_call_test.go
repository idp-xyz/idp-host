package integration

import (
	"context"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/run"
)

// A run that is cancelled while a call of it waits for the member's confirmation must not spoil the conversation: the next run of the thread reads an assistant message
// whose call has no answer, which the providers refuse with 400.
func TestTheConversationGoesOnAfterACancelWhileACallWaits(t *testing.T) {
	e := newEnv(t)
	e.publish("confirmer", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	first := e.start("confirmer", "carol", "thr-cancel-1", "echo this", nil)
	e.drive()
	if got := e.must(200, "GET", "/v1/runs/"+first, "carol", nil); got["status"] != run.StatusAwaitingInput {
		t.Fatalf("%v", got)
	}
	e.must(200, "POST", "/v1/runs/"+first+"/cancel", "carol", nil)
	second := e.start("confirmer", "carol", "thr-cancel-1", "hello again", nil)
	e.drive()
	if got := e.must(200, "GET", "/v1/runs/"+second, "carol", nil); got["status"] != run.StatusCompleted {
		t.Fatalf("the run after the cancelled one: %v %v %v", got["status"], got["failureCode"], got["failureMessage"])
	}
	e.goesOn("confirmer", "thr-cancel-1")
}

// goesOn asks once more on a thread whose last run left a call without an answer (ADR-0001 D406), and checks what the provider was sent: the HOST's words in the place of
// the answer, which the thread does not have.
func (e *env) goesOn(agentName, thread string) {
	e.t.Helper()
	id := e.start(agentName, "carol", thread, "and now?", nil)
	e.drive()
	if got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["status"] != run.StatusCompleted {
		e.t.Fatalf("%s: %v %v %v", thread, got["status"], got["failureCode"], got["failureMessage"])
	}
	bodies := e.model.Bodies()
	body := bodies[len(bodies)-1]
	eachCallIsAnswered(e.t, body)
	if n := strings.Count(body, "No result: this call was never answered."); n != 1 {
		e.t.Errorf("%s: the model is told %d times that a call has no answer: %s", thread, n, body)
	}
	for _, m := range e.thread(thread) {
		if strings.Contains(m.Content, "No result: ") {
			e.t.Errorf("%s: the HOST's words were stored: %+v", thread, m)
		}
	}
}

// The same after the run's time ran out while the call waited.
func TestTheConversationGoesOnAfterATimeoutWhileACallWaits(t *testing.T) {
	e := newEnv(t)
	e.publish("confirmer", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	id := e.start("confirmer", "carol", "thr-timeout-1", "echo this", nil)
	e.drive()
	e.exec(`UPDATE runs SET deadline_at = now() - interval '1 second', wait_until = now() - interval '1 second' WHERE id = $1`, id)
	if _, err := e.store.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil); got["failureCode"] != run.FailTimeout {
		t.Fatalf("%v", got)
	}
	e.goesOn("confirmer", "thr-timeout-1")
}

// The same after a run was cancelled while its sub-agent worked.
func TestTheConversationGoesOnAfterACancelWhileASubAgentWorks(t *testing.T) {
	e := newEnv(t)
	e.lead(agent.Evaluation{})
	id := e.start("lead", "carol", "thr-cancel-2", "please delegate", nil)
	e.drive()
	if got := e.row(id).Status; got != run.StatusAwaitingSubagent {
		t.Fatal(got)
	}
	e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil)
	e.drive()
	e.goesOn("lead", "thr-cancel-2")
}
