package integration

// A provider that uses a tool call id twice (ADR-0001 D323-D325), on real PostgreSQL with the real claim: the model calls and the tool executions are
// counted over several reclaims, because the failure was not that the run failed but that it did not.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// serve lets workers claim the run until it is over or was claimed the given number of times; the lease of a turn that left the run RUNNING is made
// to run out, as it would after 30 seconds. It returns how many claims were made.
func (e *env) serve(id string, claims int) int {
	e.t.Helper()
	for n := 1; ; n++ {
		if _, err := e.worker.Once(context.Background()); err != nil {
			e.t.Fatal(err)
		}
		r := e.row(id)
		if run.Terminal(r.Status) || r.Status == run.StatusAwaitingInput || n == claims {
			return n
		}
		e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1 AND status = 'RUNNING'`, id)
	}
}

func (e *env) ask(agentName, thread, key, text string) string {
	e.t.Helper()
	b := runBody(thread, text)
	b["messages"].([]map[string]any)[0]["id"] = "u-" + key
	return e.must(202, "POST", "/v1/agents/"+agentName+"/runs", "carol", b, "Idempotency-Key", key)["runId"].(string)
}

// events are the run's events so far (the stream of a run that is not over does not end).
func (e *env) events(id string) (out []map[string]any) {
	e.t.Helper()
	for _, x := range e.must(200, "GET", "/v1/runs/"+id+"/events", "carol", nil)["events"].([]any) {
		out = append(out, x.(map[string]any)["event"].(map[string]any))
	}
	return out
}

func (e *env) thread(id string) []agui.Message {
	e.t.Helper()
	msgs, err := e.store.ListMessages(context.Background(), e.tenantA, "carol", id)
	if err != nil {
		e.t.Fatal(err)
	}
	return msgs
}

// hostCallID is an id the HOST minted: one short form (37 characters, so at most 40), of Anthropic's alphabet.
var hostCallID = regexp.MustCompile(`^call_[0-9a-f]{32}$`)

// sentIDsMatch checks what was sent to the provider: no call id twice, and after the calls of an assistant message one answer for each.
func sentIDsMatch(t *testing.T, body string) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	called, answered := map[string]bool{}, map[string]bool{}
	for _, m := range req.Messages {
		for _, c := range m.ToolCalls {
			if called[c.ID] {
				t.Errorf("the provider was sent the call id %s twice", c.ID)
			}
			if len(c.ID) > 40 {
				t.Errorf("the provider was sent an id of %d characters: %s", len(c.ID), c.ID)
			}
			called[c.ID] = true
		}
		if m.Role == "tool" {
			if !called[m.ToolCallID] || answered[m.ToolCallID] {
				t.Errorf("an answer to %s, which is no open call", m.ToolCallID)
			}
			answered[m.ToolCallID] = true
		}
	}
	if len(called) != len(answered) {
		t.Errorf("%d calls and %d answers were sent", len(called), len(answered))
	}
}

func sum(id string) fakemodel.Call { return fakemodel.Call{Name: "sum", Args: `{"a":1,"b":2}`, ID: id} }

// checkOnce is what every case below wants of a run: it completed in one claim, one model call a step, each call executed once.
func (e *env) checkOnce(id string, claims, wantModel, wantTools int, model0 int64, tools0 int) {
	e.t.Helper()
	r := e.row(id)
	models, tools := int(e.model.Calls()-model0), len(e.mcp.Calls())-tools0
	e.t.Logf("%d claims, %d model calls, %d tool executions, the run is %s %s", claims, models, tools, r.Status, r.Code)
	if claims != 1 || r.Status != run.StatusCompleted || models != wantModel || tools != wantTools {
		e.t.Errorf("%d claims, %d model calls, %d tool executions, the run is %s %s; want 1, %d, %d, COMPLETED", claims, models, tools, r.Status, r.Code, wantModel, wantTools)
	}
}

func TestAProviderThatRepeatsACallIDInOneRunIsAnsweredOnce(t *testing.T) {
	for name, script := range map[string]struct {
		s             fakemodel.Script
		models, tools int
	}{
		"twice in one answer": {func(m []fakemodel.Message, _ []string) fakemodel.Turn {
			if m[len(m)-1].Role == "user" {
				return fakemodel.Turn{Text: "adding", ToolCalls: []fakemodel.Call{sum("call_0"), sum("call_0")}}
			}
			return fakemodel.Turn{Text: "done"}
		}, 2, 2},
		"again in a later step": {func(m []fakemodel.Message, _ []string) fakemodel.Turn {
			answers := 0
			for _, x := range m {
				if x.Role == "tool" {
					answers++
				}
			}
			if answers < 2 {
				return fakemodel.Turn{Text: "adding", ToolCalls: []fakemodel.Call{sum("call_0")}}
			}
			return fakemodel.Turn{Text: "done"}
		}, 3, 2},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.model.Script = script.s
			e.publish("assistant", definition("edge", []string{"sum"}, nil))
			id := e.ask("assistant", "thr-dup", "1", "please sum")
			e.checkOnce(id, e.serve(id, 14), script.models, script.tools, 0, 0)
			var ids []string
			for _, m := range e.thread("thr-dup") {
				for _, c := range m.ToolCalls {
					ids = append(ids, c.ID)
				}
			}
			if len(ids) != 2 || ids[0] != "call_0" || !hostCallID.MatchString(ids[1]) {
				t.Errorf("the calls are %v: want the provider's own id for the first and one of the HOST's for the second", ids)
			}
			bodies := e.model.Bodies()
			sentIDsMatch(t, bodies[len(bodies)-1])
		})
	}
}

// A later run of the thread uses an id of an earlier one: the turn was stored and the tool ran, and only then the answer had no place.
func TestAProviderThatRepeatsACallIDInALaterRunIsAnsweredOnce(t *testing.T) {
	for _, readOnly := range []bool{false, true} { // (a read-only call that was in progress is sent again by whoever resumes the run)
		t.Run(fmt.Sprintf("read only %v", readOnly), func(t *testing.T) {
			e := newEnv(t)
			if readOnly {
				e.mcp.Tools[0].Annotations = map[string]any{"readOnlyHint": true}
			}
			e.model.Script = func(m []fakemodel.Message, _ []string) fakemodel.Turn {
				if m[len(m)-1].Role == "user" {
					return fakemodel.Turn{Text: "adding", ToolCalls: []fakemodel.Call{sum("call_0")}}
				}
				return fakemodel.Turn{Text: "done"}
			}
			e.publish("assistant", definition("edge", []string{"sum"}, nil))
			first := e.ask("assistant", "thr-again", "1", "please sum")
			e.checkOnce(first, e.serve(first, 3), 2, 1, 0, 0)
			model0, tools0 := e.model.Calls(), len(e.mcp.Calls())
			second := e.ask("assistant", "thr-again", "2", "and again")
			e.checkOnce(second, e.serve(second, 5), 2, 1, model0, tools0)
			bodies := e.model.Bodies()
			sentIDsMatch(t, bodies[len(bodies)-1])
			msgs := e.thread("thr-again")
			if len(msgs) != 8 || msgs[1].ToolCalls[0].ID != "call_0" || msgs[2].ID != "tool_call_0" || !hostCallID.MatchString(msgs[5].ToolCalls[0].ID) || msgs[6].ToolCallID != msgs[5].ToolCalls[0].ID {
				t.Errorf("%d messages: %+v", len(msgs), msgs)
			}
		})
	}
}

// Q5: a call that got another id and waits for the member is confirmed by that id, and runs; the events, the record and the thread say the same one.
func TestARenamedCallThatNeedsAConfirmationIsConfirmedAndRuns(t *testing.T) {
	e := newEnv(t)
	e.model.Script = func(m []fakemodel.Message, _ []string) fakemodel.Turn {
		if m[len(m)-1].Role == "user" {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "echo", Args: `{"text":"hi"}`, ID: "call_0"}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	e.publish("assistant", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	for n := 1; n <= 2; n++ {
		id := e.ask("assistant", "thr-conf", fmt.Sprint(n), fmt.Sprintf("echo %d", n))
		e.serve(id, 3)
		calls := e.must(200, "GET", "/v1/runs/"+id+"/tool-calls", "carol", nil)["toolCalls"].([]any)
		if len(calls) != 1 || calls[0].(map[string]any)["state"] != run.CallPendingConfirmation {
			t.Fatalf("run %d: %v", n, calls)
		}
		callID := calls[0].(map[string]any)["toolCallId"].(string)
		if (n == 1) != (callID == "call_0") || n == 2 && !hostCallID.MatchString(callID) {
			t.Errorf("run %d: the call is %s", n, callID)
		}
		said := 0
		for _, ev := range e.events(id) {
			v, _ := ev["value"].(map[string]any)
			for _, got := range []any{ev["toolCallId"], v["toolCallId"]} {
				if got != nil {
					said++
					if got != callID {
						t.Errorf("run %d: an event says %v, the record %s: %v", n, got, callID, ev)
					}
				}
			}
		}
		if said < 4 {
			t.Errorf("run %d: only %d events name the call", n, said)
		}
		e.must(200, "POST", "/v1/runs/"+id+"/tool-calls/"+callID+"/decide", "carol", map[string]any{"decision": "confirm"})
		if c := e.serve(id, 4); c != 1 || e.row(id).Status != run.StatusCompleted || len(e.mcp.Calls()) != n {
			t.Errorf("run %d after the confirmation: %d claims, %+v, %d executions", n, c, e.row(id), len(e.mcp.Calls()))
		}
	}
}

// A worker stops in the middle of a renamed call: whoever resumes the run finds it by its new id, answers it once and goes on.
func TestAWorkerThatStopsDuringARenamedCallIsResumed(t *testing.T) {
	e := newEnv(t)
	e.model.Script = func(m []fakemodel.Message, _ []string) fakemodel.Turn {
		if m[len(m)-1].Role == "user" {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{sum("call_0")}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	e.publish("assistant", definition("edge", []string{"sum"}, nil))
	first := e.ask("assistant", "thr-stop", "1", "please sum")
	e.serve(first, 1)
	second := e.ask("assistant", "thr-stop", "2", "again")
	e.harness.Store = legacyWrite{e.store} // the message is stored, the records of its calls are not (D47)
	e.serve(second, 1)
	e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, second)
	e.harness.Store = legacyAnswer{e.store} // the call is finished, its tool message is not
	e.serve(second, 1)
	e.harness.Store = e.store
	model0 := e.model.Calls()
	e.serve(second, 2)
	if r := e.row(second); r.Status != run.StatusCompleted || e.model.Calls()-model0 != 1 || len(e.mcp.Calls()) != 2 {
		t.Errorf("%+v, %d model calls after the last stop, %d executions in both runs", r, e.model.Calls()-model0, len(e.mcp.Calls()))
	}
	bodies := e.model.Bodies()
	sentIDsMatch(t, bodies[len(bodies)-1])
}

// stored puts a run in the middle of its first step: the given assistant message is on its thread, its call was recorded and ended as given.
func (e *env) stored(id, thread, callID, state string) {
	e.t.Helper()
	msg, _ := json.Marshal(agui.Message{ID: "msg_" + id, Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: callID, Type: "function", Function: agui.FunctionCall{Name: "sum", Arguments: `{"a":1,"b":2}`}}}})
	e.exec(`UPDATE threads SET message_seq = message_seq + 1 WHERE id = $1`, thread)
	e.exec(`INSERT INTO thread_messages (tenant_id, thread_id, seq, id, run_id, message) SELECT tenant_id, id, message_seq, $2, $3, $4 FROM threads WHERE id = $1`, thread, "msg_"+id, id, msg)
	e.exec(`INSERT INTO tool_calls (tenant_id, run_id, id, step, message_id, tool, arguments, arguments_sha256, state, result, finished_at)
		SELECT tenant_id, id, $2, 1, $3, 'sum', '{"a":1,"b":2}', 'sha256:x', $4::text, CASE WHEN $4::text = 'DONE' THEN '3' END, CASE WHEN $4::text = 'DONE' THEN now() END FROM runs WHERE id = $1`, id, callID, "msg_"+id, state)
	e.exec(`UPDATE runs SET step_count = 1 WHERE id = $1`, id)
}

// A call that was stored before this version with an id of an earlier run: its answer gets a message id of its own, chosen before anything is written,
// and names the call as the provider knows it. In both places that write one: the answer of a call, and the repair of one that was finished.
func TestACallStoredWithAnIDOfAnEarlierRunIsAnsweredUnderAnotherMessageID(t *testing.T) {
	for _, state := range []string{run.CallConfirmed, run.CallDone} {
		t.Run(state, func(t *testing.T) {
			e := newEnv(t)
			e.model.Script = func(m []fakemodel.Message, _ []string) fakemodel.Turn {
				if m[len(m)-1].Role == "user" {
					return fakemodel.Turn{ToolCalls: []fakemodel.Call{sum("call_0")}}
				}
				return fakemodel.Turn{Text: "done"}
			}
			e.publish("assistant", definition("edge", []string{"sum"}, nil))
			first := e.ask("assistant", "thr-old", "1", "please sum")
			e.serve(first, 1)
			second := e.ask("assistant", "thr-old", "2", "again")
			e.stored(second, "thr-old", "call_0", state)
			model0, tools0 := e.model.Calls(), len(e.mcp.Calls())
			want := map[string]int{run.CallConfirmed: 1, run.CallDone: 0}[state]
			e.checkOnce(second, e.serve(second, 4), 1, want, model0, tools0)
			msgs := e.thread("thr-old")
			answer := msgs[len(msgs)-2]
			if answer.Role != agui.RoleTool || answer.ToolCallID != "call_0" || !strings.HasPrefix(answer.ID, "tool_") || answer.ID == "tool_call_0" || answer.Content != "3" {
				t.Errorf("the answer is %+v", answer)
			}
			for _, ev := range e.events(second) {
				if ev["type"] == agui.EventToolCallResult && (ev["messageId"] != answer.ID || ev["toolCallId"] != "call_0") {
					t.Errorf("the event of the answer names another message: %v", ev)
				}
			}
		})
	}
}

// The backstop: a call id that is recorded in the run already, on a message stored without its records. It cannot be recorded, today or after the next
// claim: the run fails at once, and says so; the store's error is still the API's 409.
func TestACallIDThatCannotBeRecordedFailsTheRunAtOnce(t *testing.T) {
	e := newEnv(t)
	e.publish("assistant", definition("edge", []string{"sum"}, nil))
	id := e.ask("assistant", "thr-back", "1", "please sum")
	e.stored(id, "thr-back", "call_0", run.CallConfirmed)
	e.exec(`UPDATE tool_calls SET message_id = 'another', finished_at = now(), state = 'DONE' WHERE run_id = $1`, id)
	if n := e.serve(id, 4); n != 1 {
		t.Errorf("the run was claimed %d times", n)
	}
	if r := e.row(id); r.Status != run.StatusFailed || r.Code != run.FailInternal || e.model.Calls() != 0 || len(e.mcp.Calls()) != 0 {
		t.Errorf("%+v, %d model calls, %d executions", r, e.model.Calls(), len(e.mcp.Calls()))
	}
}

// failsOnce is a store whose first write of an assistant turn fails as a database that is away does.
type failsOnce struct {
	legacyWrite
	failed *bool
}

func (f failsOnce) AppendAssistantTurn(ctx context.Context, c *run.Claim, msg agui.Message, calls []run.ToolCall, ev []agui.Event) error {
	if !*f.failed {
		*f.failed = true
		return errors.New("the database is away")
	}
	return f.Store.AppendAssistantTurn(ctx, c, msg, calls, ev)
}

// Q6: a failure of the moment is not taken for one that stays: the run is left for the next claim and completes.
func TestATransientStoreErrorIsStillRetriedByTheNextClaim(t *testing.T) {
	e := newEnv(t)
	e.publish("assistant", definition("edge", []string{"sum"}, nil))
	id := e.ask("assistant", "thr-away", "1", "please sum")
	failed := false
	e.harness.Store = failsOnce{legacyWrite{e.store}, &failed}
	if n := e.serve(id, 4); n != 2 || !failed || e.row(id).Status != run.StatusCompleted || len(e.mcp.Calls()) != 1 {
		t.Errorf("%d claims, %+v, %d executions", n, e.row(id), len(e.mcp.Calls()))
	}
}
