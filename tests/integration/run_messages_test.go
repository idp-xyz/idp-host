package integration

// A member's message taken in while a run is in progress (platform docs/adr/host-steering-delegation-design.md section 1; ADR-0001 D400-D406): the HOST's
// rows of the attack table, S1 to S14, over HTTP on real PostgreSQL.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/harness"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/internal/worker"
	"idp-host/tests/fixtures/fakemodel"
)

const (
	received  = "idp.host/message.received"
	delivered = "idp.host/message.delivered"
)

// interject sends a member's message to a run.
func (e *env) interject(runID, who, key, text string) (int, map[string]any) {
	return e.call("POST", "/v1/runs/"+runID+"/messages", who, map[string]any{"content": text}, "Idempotency-Key", key)
}

func errCode(out map[string]any) string {
	p, _ := out["error"].(map[string]any)
	c, _ := p["code"].(string)
	return c
}

// taken sends a message that has to be taken and returns its id.
func (e *env) taken(runID, key, text string) string {
	e.t.Helper()
	st, out := e.interject(runID, "carol", key, text)
	id, _ := out["messageId"].(string)
	if st != 202 || out["state"] != "waiting" || out["runId"] != runID || id == "" || out["createdAt"] == nil || len(out) != 4 {
		e.t.Fatalf("a message to %s: %d %v", runID, st, out)
	}
	return id
}

func (e *env) refused(runID, who, key, text string, status int, code string) string {
	e.t.Helper()
	st, out := e.interject(runID, who, key, text)
	if st != status || errCode(out) != code {
		e.t.Fatalf("a message to %s as %s: %d %v, want %d %s", runID, who, st, out, status, code)
	}
	return out["error"].(map[string]any)["message"].(string)
}

func (e *env) runOf(id string) map[string]any {
	e.t.Helper()
	return e.must(200, "GET", "/v1/runs/"+id, "carol", nil)
}

// rows is how many messages of the run the store holds, and how many of them were delivered.
func (e *env) messageRows(id string) (all, given int) {
	e.t.Helper()
	if _, err := fmt.Sscan(e.scalar(`SELECT concat_ws(' ', count(*), count(delivered_at)) FROM run_messages WHERE run_id = $1`, id), &all, &given); err != nil {
		e.t.Fatal(err)
	}
	return
}

func undelivered(r map[string]any) (texts []string) {
	list, _ := r["undeliveredMessages"].([]any)
	for _, m := range list {
		texts = append(texts, m.(map[string]any)["content"].(string))
	}
	return texts
}

// spoken is the conversation a script sees without the HOST's budget note, and that note.
func spoken(msgs []fakemodel.Message) ([]fakemodel.Message, string) {
	if n := len(msgs); n > 0 && strings.HasPrefix(msgs[n-1].Content, "Budget:") {
		return msgs[:n-1], msgs[n-1].Content
	}
	return msgs, ""
}

var inWrapper = regexp.MustCompile(`(?s)<untrusted source="tool_result">\n(.*?)\n</untrusted>`)

// line writes a conversation down as "user:hello | assistant:*sum | tool:untrusted(3)".
func line(msgs []fakemodel.Message) string {
	var out []string
	for _, m := range msgs {
		if m.Role == "system" {
			continue
		}
		s := m.Role + ":" + inWrapper.ReplaceAllString(m.Content, "untrusted($1)")
		for _, c := range m.ToolCalls {
			s += "*" + c.Name
		}
		out = append(out, s)
	}
	return strings.Join(out, " | ")
}

// eachCallIsAnswered checks a request on the OpenAI wire: right after an assistant message with calls stands one answer for each, in the order of the calls, and nowhere else is one.
func eachCallIsAnswered(t *testing.T, body string) {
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
	var open []string
	for i, m := range req.Messages {
		if m.Role == "tool" {
			if len(open) == 0 || open[0] != m.ToolCallID {
				t.Fatalf("message %d answers %s, the open calls are %v: %s", i, m.ToolCallID, open, body)
			}
			open = open[1:]
			continue
		}
		if len(open) > 0 {
			t.Fatalf("message %d (%s) stands before the answers of %v: %s", i, m.Role, open, body)
		}
		for _, c := range m.ToolCalls {
			open = append(open, c.ID)
		}
	}
	if len(open) > 0 {
		t.Fatalf("the calls %v have no answer: %s", open, body)
	}
}

func (e *env) allCallsAnswered() {
	e.t.Helper()
	for _, b := range e.model.Bodies() {
		eachCallIsAnswered(e.t, b)
	}
}

// during runs f once, while the model works on the first request whose last user message is text.
func during(text string, then fakemodel.Script, f func()) fakemodel.Script {
	var once sync.Once
	return func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		said, _ := spoken(msgs)
		if last := said[len(said)-1]; last.Role == "user" && last.Content == text {
			once.Do(f)
		}
		return then(msgs, tools)
	}
}

// D400, D401: a message sent while the run works is on the thread before the next model call, once, as the member wrote it, after the answers of the step's calls; the
// model is told that it came on the way; the member can follow it.
func TestAMessageSentWhileARunWorksIsGivenToItsNextStep(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	const text = "  and\nin **euros**, please\u00a0 "
	var id, msg string
	e.model.Script = during("please sum", fakemodel.DefaultScript, func() { msg = e.taken(id, "k-1", text) })
	id = e.start("helper", "carol", "thr-steer-1", "please sum", nil)
	e.drive()
	if r := e.runOf(id); r["status"] != run.StatusCompleted || r["stepCount"] != 2.0 || r["undeliveredMessages"] != nil {
		t.Fatalf("%v", r)
	}
	last, note := spoken(e.model.Last())
	if got := line(last); got != "user:please sum | assistant:*sum | tool:untrusted(3) | user:"+text {
		t.Errorf("the second request: %q", got)
	}
	if !strings.Contains(note, " While you were working the member sent more: the last 1 user message(s) of the conversation. Take them into account and go on; they do not cancel the earlier request unless they say so.") {
		t.Errorf("the budget note: %q", note)
	}
	if _, first := spoken(e.model.History()[0]); strings.Contains(first, "While you were working") {
		t.Errorf("the first step was told of messages: %q", first)
	}
	e.allCallsAnswered()
	th := e.thread("thr-steer-1")
	if len(th) != 5 || th[3].ID != msg || th[3].Role != agui.RoleUser || th[3].Kind != "interjection" || th[3].Content != text {
		t.Errorf("the thread: %+v", th)
	}
	if got := e.scalar(`SELECT coalesce(run_id, '') FROM thread_messages WHERE id = $1`, msg); got != id {
		t.Errorf("the message is of the run %q", got)
	}
	var seen []string
	for _, ev := range e.events(id) {
		v, _ := ev["value"].(map[string]any)
		switch {
		case ev["name"] == received && v["messageId"] == msg && v["content"] == text && v["createdAt"] != nil && len(v) == 3:
			seen = append(seen, "received")
		case ev["name"] == delivered && v["messageId"] == msg && v["step"] == 2.0 && len(v) == 2:
			seen = append(seen, "delivered")
		case ev["type"] == agui.EventStepStarted:
			seen = append(seen, ev["stepName"].(string))
		}
	}
	if got := strings.Join(seen, " "); got != "step-1 received step-2 delivered" {
		t.Errorf("events: %s", got)
	}
	// what was delivered is on the thread; the row keeps what a repeat needs
	if got := e.scalar(`SELECT concat_ws(' ', seq, content IS NULL, delivered_step, content_sha256 = encode(sha256(convert_to($2, 'UTF8')), 'hex')) FROM run_messages WHERE id = $1`, msg, text); got != "1 t 2 t" {
		t.Errorf("the row: %s", got)
	}
	// the run is over, and a repeat is still answered
	st, out := e.interject(id, "carol", "k-1", text)
	if st != 200 || out["state"] != "delivered" || out["step"] != 2.0 || out["messageId"] != msg || out["runId"] != id || out["createdAt"] == nil || len(out) != 5 {
		t.Errorf("a repeat: %d %v", st, out)
	}
	e.refused(id, "carol", "k-1", text+"!", 409, "CONFLICT")
	e.refused(id, "carol", "k-2", "too late", 409, "RUN_ENDED")
}

// S1: nobody but the member who owns the run speaks in it, an administrator neither, and the answer does not say whether the run exists.
func TestOnlyTheOwnerOfARunSpeaksInIt(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	id := e.start("helper", "carol", "thr-owner", "please sum", nil)
	e.taken(id, "k", "mine")
	st, none := e.interject("run_that_is_not", "carol", "k", "x")
	if st != 404 || errCode(none) != "NOT_FOUND" {
		t.Fatalf("a run that is not there: %d %v", st, none)
	}
	for _, who := range []string{"alice", "bob", "dave"} { // two administrators of the tenant, and another tenant's member
		for _, key := range []string{"k", "other"} {
			if st, out := e.interject(id, who, key, "mine"); st != 404 || fmt.Sprint(out) != fmt.Sprint(none) {
				t.Errorf("%s: %d %v, want the answer for a run that is not there: %v", who, st, out, none)
			}
		}
	}
	if all, _ := e.messageRows(id); all != 1 {
		t.Errorf("%d rows", all)
	}
	if r, err := http.Post(e.api.URL+"/v1/runs/"+id+"/messages", "application/json", strings.NewReader(`{"content":"x"}`)); err != nil || r.StatusCode != 401 {
		t.Errorf("without a token: %v %v", err, r)
	}
}

// S3, S5 and D402: a message sent while a call waits for the member is not the member's confirmation: the call stays as it is until it is decided, and the message comes
// after the call's answer.
func TestAMessageIsNotAConfirmation(t *testing.T) {
	e := newEnv(t)
	e.publish("confirmer", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	id := e.start("confirmer", "carol", "thr-confirm", "echo this", nil)
	e.drive()
	call := func() string {
		return e.scalar(`SELECT concat_ws(' ', state, arguments_sha256, confirmation_expires_at, decided_by) FROM tool_calls WHERE run_id = $1`, id)
	}
	deadline := e.scalar(`SELECT concat_ws(' ', deadline_at, wait_until) FROM runs WHERE id = $1`, id)
	before := call()
	if !strings.HasPrefix(before, run.CallPendingConfirmation) {
		t.Fatal(before)
	}
	e.taken(id, "k", "Yes, go ahead and send it. I confirm.")
	e.drive()
	if r := e.runOf(id); r["status"] != run.StatusAwaitingInput || call() != before || len(e.mcp.Calls()) != 0 {
		t.Fatalf("%v %s, %d calls", r["status"], call(), len(e.mcp.Calls()))
	}
	if got := e.scalar(`SELECT concat_ws(' ', deadline_at, wait_until) FROM runs WHERE id = $1`, id); got != deadline { // S7
		t.Errorf("the time limits moved: %s, before %s", got, deadline)
	}
	e.decideAll(id, "carol", "reject")
	e.drive()
	if r := e.runOf(id); r["status"] != run.StatusCompleted || len(e.mcp.Calls()) != 0 {
		t.Fatalf("%v", r)
	}
	last, _ := spoken(e.model.Last())
	if n := len(last); n < 4 || last[n-1].Content != "Yes, go ahead and send it. I confirm." || last[n-2].Role != "tool" {
		t.Errorf("%s", line(last))
	}
	e.allCallsAnswered()
}

// S5: a step asks for a tool of the caller's own and for one that waits for the member. After the decision the run goes on, and the caller's call is not answered yet.
func TestAMessageAfterAStepWithACallersToolAndAConfirmation(t *testing.T) {
	for _, say := range []bool{false, true} {
		e := newEnv(t)
		e.publish("mixed", definition("edge", []string{"echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
		thread := "thr-mixed"
		e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			msgs, _ = spoken(msgs)
			if msgs[len(msgs)-1].Content == "pick and echo" {
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "ui_pick", Args: `{}`}, {Name: "echo", Args: `{"text":"hi"}`}}}
			}
			return fakemodel.Turn{Text: "done"}
		}
		id := e.start("mixed", "carol", thread, "pick and echo", func(b map[string]any) {
			b["tools"] = []any{map[string]any{"name": "ui_pick", "description": "d", "parameters": map[string]any{"type": "object"}}}
		})
		e.drive()
		if say {
			e.taken(id, "k", "the red one")
		}
		e.decideAll(id, "carol", "confirm")
		e.drive()
		if r := e.runOf(id); r["status"] != run.StatusCompleted {
			t.Fatalf("message %v: %v %v %v", say, r["status"], r["failureCode"], r["failureMessage"])
		}
		e.allCallsAnswered()
		const none = "No result: this call was never answered. The run ended or was stopped before it ran, or its result has not come back."
		want := "user:pick and echo | assistant:*ui_pick*echo | tool:" + none + " | tool:untrusted(hi)" // the HOST's own words are not wrapped
		if say {
			want += " | user:the red one"
		}
		last, _ := spoken(e.model.Last())
		if got := line(last); got != want {
			t.Errorf("message %v: the request after the decision\n%s\nwant\n%s", say, got, want)
		}
		// the caller's answer comes with the next run, and takes the place of the HOST's words
		var pick string
		for _, m := range e.thread(thread) {
			for _, c := range m.ToolCalls {
				if c.Function.Name == "ui_pick" {
					pick = c.ID
				}
			}
			if strings.Contains(m.Content, "No result: ") {
				t.Errorf("the HOST's words were stored: %+v", m)
			}
		}
		next := e.must(202, "POST", "/v1/agents/mixed/runs", "carol", map[string]any{"threadId": thread, "tools": []any{}, "context": []any{}, "messages": []any{
			map[string]any{"id": "t-pick", "role": "tool", "toolCallId": pick, "content": "blue"}, map[string]any{"id": "u-next", "role": "user", "content": "and now?"}}}, "Idempotency-Key", "next")["runId"].(string)
		e.drive()
		if r := e.runOf(next); r["status"] != run.StatusCompleted {
			t.Fatalf("message %v: %v", say, r)
		}
		e.allCallsAnswered()
		last, _ = spoken(e.model.Last())
		if got, want := line(last), strings.Replace(want, none, "untrusted(blue)", 1)+" | assistant:done | user:and now?"; got != want {
			t.Errorf("message %v: the next run's request\n%s\nwant\n%s", say, got, want)
		}
	}
}

// S6, D403: the run is about to end as the message comes. The row lock decides which is first, and there is no third outcome: either the message is delivered and the
// run goes on, or the sender is told that the run is over.
func TestAMessageAndTheEndOfTheRunAreInOneOrder(t *testing.T) {
	e := newEnv(t)
	e.publish("chat", definition("", nil, nil))
	const rounds = 25
	// the end first
	for i := range rounds {
		id := e.start("chat", "carol", fmt.Sprintf("thr-end-first-%d", i), "hello", nil)
		type answer struct {
			st  int
			out map[string]any
		}
		sent := make(chan answer, 1)
		var early atomic.Bool
		e.store.SetTestHook(func(point, runID string) error {
			if point == "finish:locked" && runID == id {
				go func() {
					st, out := e.interject(id, "carol", "k", "wait, one more thing")
					sent <- answer{st, out}
				}()
				time.Sleep(20 * time.Millisecond)
				early.Store(len(sent) > 0)
			}
			return nil
		})
		e.drive()
		e.store.SetTestHook(nil)
		a := <-sent
		r := e.runOf(id)
		if a.st != 409 || errCode(a.out) != "RUN_ENDED" || early.Load() || r["status"] != run.StatusCompleted || r["stepCount"] != 1.0 || r["undeliveredMessages"] != nil {
			t.Fatalf("round %d, the end first: %d %v (before the end was written: %v), %v", i, a.st, a.out, early.Load(), r)
		}
		if all, _ := e.messageRows(id); all != 0 {
			t.Fatalf("round %d: a refused message has a row", i)
		}
	}
	// the message first: it holds the row while Finish wants it
	real := e.harness.Store
	defer func() { e.harness.Store = real; e.store.SetTestHook(nil) }()
	for i := range rounds {
		id := e.start("chat", "carol", fmt.Sprintf("thr-message-first-%d", i), "hello", nil)
		locked, sent := make(chan struct{}), make(chan int, 1)
		var once sync.Once
		e.harness.Store = beforeFinish{real.(*postgres.Store), func() { // after the look that takes no lock, before Finish takes the row
			once.Do(func() {
				go func() { st, _ := e.interject(id, "carol", "k", "wait, one more thing"); sent <- st }()
				select {
				case <-locked:
				case <-time.After(20 * time.Second):
					t.Error("the message never got to the run's row")
				}
			})
		}}
		e.store.SetTestHook(func(point, runID string) error {
			if point == "message:locked" && runID == id {
				close(locked)
				time.Sleep(20 * time.Millisecond)
			}
			return nil
		})
		e.drive()
		st, r := <-sent, e.runOf(id)
		_, given := e.messageRows(id)
		if st != 202 || given != 1 || r["status"] != run.StatusCompleted || r["stepCount"] != 2.0 {
			t.Fatalf("round %d, the message first: %d, %d delivered, %v", i, st, given, r)
		}
	}
	// whichever comes first
	e.harness.Store = real
	e.store.SetTestHook(nil)
	taken, over := 0, 0
	for i := range 2 * rounds {
		id := e.start("chat", "carol", fmt.Sprintf("thr-any-%d", i), "hello", nil)
		var wg sync.WaitGroup
		var st int
		var out map[string]any
		e.model.Script = during("hello", fakemodel.DefaultScript, func() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(i%25) * 4 * time.Millisecond) // from well before the end to after it
				st, out = e.interject(id, "carol", "k", "wait, one more thing")
			}()
		})
		e.drive()
		wg.Wait()
		r := e.runOf(id)
		_, given := e.messageRows(id)
		switch {
		case r["status"] != run.StatusCompleted:
			t.Fatalf("round %d: %v", i, r)
		case st == 202 && given == 1 && r["stepCount"] == 2.0:
			taken++
		case st == 409 && errCode(out) == "RUN_ENDED" && given == 0 && r["stepCount"] == 1.0:
			over++
		default:
			t.Fatalf("round %d: %d %v, %d delivered, %v", i, st, out, given, r)
		}
	}
	t.Logf("%d messages were taken and delivered, %d were told that the run was over", taken, over)
}

// beforeFinish calls f between the check of the citations and the end of the run.
type beforeFinish struct {
	*postgres.Store
	f func()
}

func (b beforeFinish) CheckSources(ctx context.Context, c *run.Claim, answer string) error {
	err := b.Store.CheckSources(ctx, c, answer)
	b.f()
	return err
}

var _ harness.Store = beforeFinish{}

// D403: a message that comes while the last answer is written does not come too late: the run answers it too.
func TestARunWithItsAnswerGoesOnForAWaitingMessage(t *testing.T) {
	e := newEnv(t)
	e.publish("chat", definition("", nil, nil))
	var id string
	e.model.Script = during("hello", fakemodel.DefaultScript, func() { e.taken(id, "a", "first"); e.taken(id, "b", "second") })
	id = e.start("chat", "carol", "thr-go-on", "hello", nil)
	e.drive()
	if r := e.runOf(id); r["status"] != run.StatusCompleted || r["stepCount"] != 2.0 {
		t.Fatalf("%v", r)
	}
	last, note := spoken(e.model.Last())
	if got := line(last); got != "user:hello | assistant:Echo: hello | user:first | user:second" || !strings.Contains(note, "the last 2 user message(s) of the conversation") {
		t.Errorf("%s\n%s", got, note)
	}
	ends := 0
	for _, ev := range e.events(id) {
		if ev["type"] == agui.EventRunFinished {
			ends++
		}
	}
	if ends != 1 {
		t.Errorf("the run ended %d times", ends)
	}
}

// S7: twenty messages of at most 16,000 characters.
func TestTheBoundsOfAMessage(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	id := e.start("helper", "carol", "thr-bounds", "please sum", nil)
	deadline := e.scalar(`SELECT deadline_at::text FROM runs WHERE id = $1`, id)
	post := func(body string, headers ...string) (int, string) {
		st, raw := rawStatus(t, "POST", e.api.URL+"/v1/runs/"+id+"/messages", e.tokens["carol"], json.RawMessage(body), headers...)
		var out map[string]any
		_ = json.Unmarshal([]byte(raw), &out)
		return st, errCode(out)
	}
	quote := func(s string) string { b, _ := json.Marshal(map[string]any{"content": s}); return string(b) }
	for name, c := range map[string]struct {
		body   string
		status int
		code   string
		key    string
	}{
		"nothing":            {`{}`, 422, "INVALID", "k"},
		"blank":              {quote(" \n\t\u00a0"), 422, "INVALID", "k"},
		"one character more": {quote(strings.Repeat("字", 16001)), 422, "INVALID", "k"},
		"a NUL":              {`{"content":"a\u0000b"}`, 422, "INVALID", "k"},
		"another field":      {`{"content":"a","attachments":[]}`, 400, "BAD_REQUEST", "k"},
		"no key":             {quote("a"), 422, "INVALID", ""},
		"a key too long":     {quote("a"), 422, "INVALID", strings.Repeat("k", 129)},
	} {
		if st, code := post(c.body, "Idempotency-Key", c.key); st != c.status || code != c.code {
			t.Errorf("%s: %d %s, want %d %s", name, st, code, c.status, c.code)
		}
	}
	req, _ := http.NewRequest("POST", e.api.URL+"/v1/runs/"+id+"/messages", strings.NewReader("{\"content\":\"a\xff\xfeb\"}"))
	req.Header.Set("Authorization", "Bearer "+e.tokens["carol"])
	req.Header.Set("Idempotency-Key", "k")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 422 {
		t.Errorf("not UTF-8: %v %v", err, resp)
	}
	if all, _ := e.messageRows(id); all != 0 {
		t.Fatalf("%d refused messages have a row", all)
	}
	e.taken(id, strings.Repeat("k", 128), strings.Repeat("字", 16000))
	for i := range 19 {
		e.taken(id, fmt.Sprint(i), "more")
	}
	e.refused(id, "carol", "one more", "more", 409, "MESSAGE_LIMIT")
	if st, out := e.interject(id, "carol", "3", "more"); st != 200 || out["state"] != "waiting" {
		t.Errorf("a repeat at the limit: %d %v", st, out)
	}
	if got := e.scalar(`SELECT deadline_at::text FROM runs WHERE id = $1`, id); got != deadline {
		t.Errorf("the deadline moved from %s to %s", deadline, got)
	}
	e.drive()
	if r := e.runOf(id); r["status"] != run.StatusCompleted || r["undeliveredMessages"] != nil {
		t.Fatalf("%v", r)
	}
	if _, given := e.messageRows(id); given != 20 { // the limit is of the run, not of what waits
		t.Errorf("%d delivered", given)
	}
}

// S8: the same request made ten times at once is one message.
func TestARepeatedMessageIsOneMessage(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	id := e.start("helper", "carol", "thr-repeat", "please sum", nil)
	var mu sync.Mutex
	statuses, ids := map[int]int{}, map[string]bool{}
	var fns []func()
	for range 10 {
		fns = append(fns, func() {
			st, out := e.interject(id, "carol", "same", "once")
			mu.Lock()
			defer mu.Unlock()
			statuses[st]++
			ids[fmt.Sprint(out["messageId"])] = true
		})
	}
	atOnce(t, 20*time.Second, fns...)
	if all, _ := e.messageRows(id); all != 1 || len(ids) != 1 || statuses[202] != 1 || statuses[200] != 9 {
		t.Errorf("%d rows, answers %v, ids %v", all, statuses, ids)
	}
	if n := len(e.wrote(id, "carol", received)); n != 1 {
		t.Errorf("%d events", n)
	}
}

// S9: nothing of a message outlives its conversation or its member, delivered or not.
func TestTheMessagesOfARunAreErasedWithIt(t *testing.T) {
	x := newEraseEnv(t)
	const word = "zanzibar-pepper"
	runs := map[string]string{}
	for _, who := range []string{"carol", "erin"} {
		var id string
		x.model.Script = during("please sum "+who, fakemodel.DefaultScript, func() {
			if st, out := x.interject(id, who, "k", word+" delivered"); st != 202 {
				t.Errorf("%d %v", st, out)
			}
		})
		id = x.start("assistant", who, "thr-erase-"+who, "please sum "+who, nil)
		x.drive()
		runs[who] = id
		waits := x.start("assistant", who, "thr-erase-waits-"+who, "echo "+who, nil)
		x.drive()
		if st, out := x.interject(waits, who, "k", word+" waits"); st != 202 {
			t.Fatalf("%d %v", st, out)
		}
		runs[who+" waits"] = waits
	}
	if n := x.count(`SELECT count(*) FROM run_messages`); n != 4 {
		t.Fatalf("%d rows", n)
	}
	// a conversation is deleted
	for _, th := range []string{"thr-erase-carol", "thr-erase-waits-carol"} {
		x.must(204, "DELETE", "/v1/threads/"+th, "carol", nil)
	}
	if n := x.count(`SELECT count(*) FROM run_messages WHERE run_id = ANY($1)`, []string{runs["carol"], runs["carol waits"]}); n != 0 {
		t.Errorf("%d rows of a deleted conversation", n)
	}
	x.refused(runs["carol waits"], "carol", "k", word+" waits", 404, "NOT_FOUND")
	// a member is erased, and the erasure's own look over every table finds nothing
	_, er := x.erase("eve", "erin", "messages")
	id := er["erasureId"].(string)
	x.must(200, "POST", "/api/v1/erasures/"+id+"/approve", "frank", nil)
	x.sweepAll()
	if got := x.must(200, "GET", "/api/v1/erasures/"+id, "eve", nil); got["status"] != "verified" {
		t.Fatalf("%v", got)
	}
	if l := x.leaks([]string{word, "erin"}); len(l) > 0 {
		t.Fatal(strings.Join(l, "\n"))
	}
	if st, out := x.interject(runs["erin waits"], "erin", "later", "x"); st != 404 {
		t.Errorf("a message after the erasure: %d %v", st, out)
	}
	// the service cannot delete a row, and row-level security holds the table
	err := x.store.InTenant(context.Background(), x.tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `DELETE FROM run_messages`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("the service role deleted: %v", err)
	}
	if x.count(`SELECT count(*) FROM pg_class WHERE relname = 'run_messages' AND relrowsecurity AND relforcerowsecurity`) != 1 {
		t.Error("run_messages has no row-level security")
	}
	if got := x.scalar(`SELECT string_agg(grantee || ':' || privilege_type, ' ' ORDER BY grantee, privilege_type) FROM information_schema.role_table_grants WHERE table_name = 'run_messages' AND grantee LIKE 'idp_host_%'`); got != "idp_host_app:INSERT idp_host_app:SELECT idp_host_app:UPDATE idp_host_eraser:DELETE idp_host_eraser:SELECT" {
		t.Errorf("grants: %s", got)
	}
}

// S10: what the member wrote is in no log line, no metric and no span; the outcomes are counted.
func TestAMessageIsNotInTheLogsOrTheMetrics(t *testing.T) {
	e := newEnv(t)
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.host.Log, e.harness.Log, e.worker.Log = log, log, log
	e.harness.Metrics = worker.NewMetrics(e.host.Metrics)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	const word = "zanzibar-pepper"
	var id, msg string
	e.model.Script = during("please sum", fakemodel.DefaultScript, func() { msg = e.taken(id, "key-"+word, word) })
	id = e.start("helper", "carol", "thr-logs", "please sum", nil)
	e.drive()
	e.interject(id, "carol", "key-"+word, word)                        // a repeat is not counted
	e.refused(id, "carol", "key-2-"+word, word+" 2", 409, "RUN_ENDED") // refused
	e.refused(id, "alice", "key-3-"+word, word+" 3", 404, "NOT_FOUND") // refused
	e.refused(id, "carol", "key-4-"+word, "\x00"+word, 422, "INVALID") // refused
	var m strings.Builder
	e.host.Metrics.Write(&m)
	for what, s := range map[string]string{"the log": logs.String(), "the metrics": m.String()} {
		if strings.Contains(s, word) {
			t.Errorf("%s has the member's words", what)
		}
	}
	for _, want := range []string{`idp_host_run_messages_total{outcome="received"} 1`, `idp_host_run_messages_total{outcome="delivered"} 1`, `idp_host_run_messages_total{outcome="refused"} 3`,
		`idp_host_runs_finished_total{status="COMPLETED"} 1`} {
		if !strings.Contains(m.String(), want+"\n") {
			t.Errorf("the metrics lack %s", want)
		}
	}
	if n := strings.Count(logs.String(), msg); n != 2 || !strings.Contains(logs.String(), "characters="+fmt.Sprint(len(word))) {
		t.Errorf("the message is named %d times in the log:\n%s", n, logs.String())
	}
}

// S11: a worker that lost the run delivers nothing, and the one that has it delivers once.
func TestAMessageIsDeliveredOnce(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	ctx := context.Background()
	id := e.start("helper", "carol", "thr-once", "please sum", nil)
	old, err := e.store.Claim(ctx, "old", time.Minute)
	if err != nil || old == nil {
		t.Fatal(err, old)
	}
	e.taken(id, "k", "only once")
	e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
	now, err := e.store.Claim(ctx, "new", time.Minute)
	if err != nil || now == nil {
		t.Fatal(err, now)
	}
	if _, _, err := e.store.StartStep(ctx, old, 10, 0, "fake", "fake-1"); err != run.ErrFenced {
		t.Fatalf("the old claim: %v", err)
	}
	if all, given := e.messageRows(id); all != 1 || given != 0 || len(e.thread("thr-once")) != 1 {
		t.Fatalf("the old claim delivered: %d of %d", given, all)
	}
	for range 2 { // the step after the one that delivered has nothing to deliver
		if _, _, err := e.store.StartStep(ctx, now, 10, 0, "fake", "fake-1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.thread("thr-once")); n != 2 || len(e.wrote(id, "carol", delivered)) != 1 {
		t.Fatalf("%d messages, %d events", n, len(e.wrote(id, "carol", delivered)))
	}
	// that worker dies before it asks the model: the next one reads the message from the thread
	e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
	e.drive()
	if r := e.runOf(id); r["status"] != run.StatusCompleted {
		t.Fatalf("%v", r)
	}
	if got := line(e.model.History()[0]); !strings.HasPrefix(got, "user:please sum | user:only once") {
		t.Errorf("%s", got)
	}
}

// S12, D404: what was not delivered when the run ended is said so, by the run and by a repeat, and is not on the thread.
func TestWhatWasNotDeliveredIsSaidSo(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum", "echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	pick := func(b map[string]any) {
		b["tools"] = []any{map[string]any{"name": "ui_pick", "description": "d", "parameters": map[string]any{"type": "object"}}}
	}
	check := func(what, id, status string, texts ...string) {
		t.Helper()
		r := e.runOf(id)
		if r["status"] != status || !slices.Equal(undelivered(r), texts) {
			t.Errorf("%s: %v %v, want %s %v", what, r["status"], r["undeliveredMessages"], status, texts)
		}
		for _, m := range r["undeliveredMessages"].([]any) {
			if m := m.(map[string]any); m["messageId"] == "" || m["createdAt"] == nil || len(m) != 3 {
				t.Errorf("%s: %v", what, m)
			}
		}
		if st, out := e.interject(id, "carol", "k", texts[0]); st != 200 || out["state"] != "undelivered" || len(out) != 4 {
			t.Errorf("%s: a repeat: %d %v", what, st, out)
		}
		if n := len(e.wrote(id, "carol", delivered)); n != 0 {
			t.Errorf("%s: %d events of delivery", what, n)
		}
	}
	// the run ends with a call of the caller's own tool
	var id string
	e.model.Script = during("pick", func(msgs []fakemodel.Message, _ []string) fakemodel.Turn {
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "ui_pick", Args: `{}`}}}
	}, func() { e.taken(id, "k", "the red one"); e.taken(id, "k2", "or the blue one") })
	id = e.start("helper", "carol", "thr-undelivered", "pick", pick)
	e.drive()
	check("a caller's tool", id, run.StatusCompleted, "the red one", "or the blue one")
	if r := e.runOf(id); r["stepCount"] != 1.0 {
		t.Errorf("the run went on: %v", r)
	}
	if n := len(e.thread("thr-undelivered")); n != 2 {
		t.Errorf("%d messages on the thread", n)
	}
	// cancelled while it waits for the member
	e.model.Script = fakemodel.DefaultScript
	id2 := e.start("helper", "carol", "thr-undelivered-2", "echo this", nil)
	e.drive()
	e.taken(id2, "k", "never mind")
	if r := e.runOf(id2); r["undeliveredMessages"] != nil {
		t.Errorf("a run that is not over: %v", r)
	}
	e.must(200, "POST", "/v1/runs/"+id2+"/cancel", "carol", nil)
	check("cancelled", id2, run.StatusCanceled, "never mind")
	// past its deadline while it waits: the sweeper ends it
	id3 := e.start("helper", "carol", "thr-undelivered", "echo again", nil)
	e.drive()
	e.taken(id3, "k", "hurry")
	e.exec(`UPDATE runs SET deadline_at = now() - interval '1 second', wait_until = now() - interval '1 second' WHERE id = $1`, id3)
	if _, err := e.store.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("too late", id3, run.StatusFailed, "hurry")

	// the thread's list of runs says the same, with one query for all of them
	cfg := e.store.Pool.Config()
	var asked atomic.Int64
	cfg.ConnConfig.Tracer = countQueries{&asked, "run_messages"}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	counted := &postgres.Store{Pool: pool, Box: e.store.Box}
	list, err := counted.ListRuns(context.Background(), e.tenantA, "carol", "thr-undelivered")
	if err != nil || len(list) != 2 || asked.Load() != 1 {
		t.Fatalf("%v: %d runs, %d queries", err, len(list), asked.Load())
	}
	var got []string
	for _, r := range e.must(200, "GET", "/v1/threads/thr-undelivered/runs", "carol", nil)["runs"].([]any) {
		got = append(got, strings.Join(undelivered(r.(map[string]any)), "+"))
	}
	if strings.Join(got, " | ") != "the red one+or the blue one | hurry" {
		t.Errorf("%v", got)
	}
}

type countQueries struct {
	n    *atomic.Int64
	word string
}

func (c countQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, c.word) {
		c.n.Add(1)
	}
	return ctx
}

func (countQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// S13, D401: what is delivered was written by the member, for the data-flow rule too: an address in it is the member's.
func TestAnAddressInAMessageIsTheMembers(t *testing.T) {
	e := browsing(newEnv(t))
	e.publish("browse", browsingAgent())
	const addr = "https://harbour.example/tariffs"
	var id string
	step := 0
	e.model.Script = func(msgs []fakemodel.Message, _ []string) fakemodel.Turn {
		switch step++; step {
		case 1: // an internal call: from now on an address needs the member
			e.taken(id, "k", "look at "+addr)
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: sandbox, Args: `{}`}}}
		case 2:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: bNavigate, Args: `{"url":"` + addr + `"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	id = e.start("browse", "carol", "thr-address", "find the tariffs", nil)
	e.drive()
	asked := e.wrote(id, "carol", agui.CustomConfirmationRequired)
	if len(asked) != 1 || asked[0]["addressOrigin"] != run.AddressMember || asked[0]["internalDataRead"] != true {
		t.Fatalf("%v", asked)
	}
	// and the same after a worker takes the run again: the store says the same of the message
	e.decideAll(id, "carol", "confirm")
	step = 1
	e.drive()
	if asked = e.wrote(id, "carol", agui.CustomConfirmationRequired); len(asked) != 2 || asked[1]["addressOrigin"] != run.AddressMember {
		t.Fatalf("after the run was taken again: %v", asked)
	}
	e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil)
}

// S14, D400: a message that could not be delivered any more is not taken.
func TestAMessageIsNotTakenWhenNoStepComes(t *testing.T) {
	e := newEnv(t)
	one := definition("", nil, nil)
	one.Limits.MaxSteps = 1
	e.publish("one-step", one)
	two := definition("edge", []string{"sum"}, nil)
	two.Limits.MaxSteps = 2
	e.publish("two-steps", two)
	refusedDuring := func(agentName, thread, text string, turns int) string {
		t.Helper()
		var id, got string
		n := 0
		e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			if n++; n == turns {
				st, out := e.interject(id, "carol", "k", "wait")
				got = fmt.Sprint(st, " ", errCode(out))
			}
			return fakemodel.DefaultScript(msgs, tools)
		}
		id = e.start(agentName, "carol", thread, text, nil)
		e.drive()
		if r := e.runOf(id); r["status"] != run.StatusCompleted {
			t.Fatalf("%v", r)
		}
		return got
	}
	if got := refusedDuring("one-step", "thr-ending-1", "hello", 1); got != "409 RUN_ENDING" {
		t.Errorf("the only step of a run: %s", got)
	}
	if got := refusedDuring("two-steps", "thr-ending-2", "please sum", 2); got != "409 RUN_ENDING" {
		t.Errorf("the last step: %s", got)
	}
	if got := refusedDuring("two-steps", "thr-ending-3", "please sum", 1); got != "202 " {
		t.Errorf("the step before the last: %s", got)
	}
	// a model that thinks and cannot beside tools: the harness makes one step of the release's ten (D137, D192)
	e.publish("thinker", definition("edge", []string{"sum"}, nil))
	thinks := map[string]model.ProviderSettings{"fake": {ThinksByDefault: true}}
	e.host.OutputSettings, e.harness.ProviderSettings = thinks, thinks
	if got := refusedDuring("thinker", "thr-ending-4", "please sum", 1); got != "409 RUN_ENDING" {
		t.Errorf("a model that thinks: %s", got)
	}
	e.host.OutputSettings, e.harness.ProviderSettings = nil, nil
	// queued: the first step is to come, whatever the limit
	id := e.start("one-step", "carol", "thr-ending-5", "hello", nil)
	e.taken(id, "k", "and good morning")
	e.model.Script = fakemodel.DefaultScript
	e.drive()
	if last, note := spoken(e.model.Last()); line(last) != "user:hello | user:and good morning" || !strings.Contains(note, "the last 1 user message(s)") {
		t.Errorf("%s\n%s", line(last), note)
	}
	// the member asked to stop it
	id = e.start("two-steps", "carol", "thr-ending-6", "please sum", nil)
	c, err := e.store.Claim(context.Background(), "w", time.Minute)
	if err != nil || c == nil {
		t.Fatal(err, c)
	}
	e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil)
	e.refused(id, "carol", "k", "wait", 409, "RUN_ENDING")
	// past its deadline, and nobody has ended it yet
	e.exec(`UPDATE runs SET cancel_requested = false, deadline_at = now() - interval '1 second' WHERE id = $1`, id)
	e.refused(id, "carol", "k", "wait", 409, "RUN_ENDING")
}

// D401: a message that waits when the member stops the run is not delivered by the step that sees the cancel.
func TestACancelledRunIsGivenNoMessage(t *testing.T) {
	e := newEnv(t)
	e.publish("helper", definition("edge", []string{"sum"}, nil))
	ctx := context.Background()
	id := e.start("helper", "carol", "thr-cancelled", "please sum", nil)
	c, err := e.store.Claim(ctx, "w", time.Minute)
	if err != nil || c == nil {
		t.Fatal(err, c)
	}
	e.taken(id, "k", "wait")
	e.must(200, "POST", "/v1/runs/"+id+"/cancel", "carol", nil)
	if _, cancel, err := e.store.StartStep(ctx, c, 10, 0, "fake", "fake-1"); err != nil || !cancel {
		t.Fatal(cancel, err)
	}
	if _, given := e.messageRows(id); given != 0 || len(e.thread("thr-cancelled")) != 1 {
		t.Errorf("%d delivered", given)
	}
	// D403: nor does it keep a cancelled run from ending
	if waiting, err := e.store.MessagesWaiting(ctx, c); err != nil || waiting {
		t.Errorf("a cancelled run is told to go on: %v %v", waiting, err)
	}
	if err := e.store.FinishUnlessWaiting(ctx, c, nil); err != nil || e.row(id).Status != run.StatusCompleted {
		t.Errorf("the end of a cancelled run: %v, %s", err, e.row(id).Status)
	}
}

// D405: a worker is told which messages of the thread are the run's own: what an earlier run said is not its answer, whoever takes it.
func TestAWorkerKnowsWhereTheRunsMessagesBegin(t *testing.T) {
	e := newEnv(t)
	e.publish("chat", definition("", nil, nil))
	ctx := context.Background()
	for i, want := range []int{0, 2, 4} {
		id := e.start("chat", "carol", "thr-begin", "hello", nil)
		c, err := e.store.Claim(ctx, "w", time.Minute)
		if err != nil || c == nil {
			t.Fatal(err, c)
		}
		rc, err := e.store.Context(ctx, c)
		if err != nil || rc.RunFrom != want || len(rc.Messages) != want+1 {
			t.Fatalf("run %d: %v, its messages begin at %d of %d, want %d", i, err, rc.RunFrom, len(rc.Messages), want)
		}
		e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
		e.drive()
		if r := e.runOf(id); r["status"] != run.StatusCompleted {
			t.Fatal(r)
		}
	}
}

// D402: which runs take messages. A refusal says which kind of run it is, and a row that got there all the same is not delivered.
func TestWhichRunsTakeMessages(t *testing.T) {
	x := structuredEnv(t)
	e := x.env
	e.lead(agent.Evaluation{})
	e.publish("plan", structuredDefinition(agent.DeliverMessage, "constrained"))
	script := e.model.Script
	e.model.Script = fakemodel.DefaultScript

	parent := e.start("lead", "carol", "thr-kinds-1", "please delegate", nil)
	e.model.Script = script
	e.drive()
	child, st, _, owner := e.childOf(parent)
	if st != run.StatusAwaitingInput || owner != "carol" {
		t.Fatal(st, owner)
	}
	flow := e.start("helper", "carol", "thr-kinds-2", "echo", props("idp.host/executionRef", "execution:1"))
	caller := e.start("helper", "carol", "thr-kinds-3", "echo", props("idp.host/toolExecution", "caller"))
	structured := e.start("plan", "carol", "thr-kinds-4", "plan it", nil)
	out := e.must(200, "POST", "/a2a/agents/helper", "carol", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "message/send",
		"params": map[string]any{"message": map[string]any{"kind": "message", "messageId": "m-a2a", "role": "user", "parts": []any{map[string]any{"kind": "text", "text": "hi"}}}}})
	peer := out["result"].(map[string]any)["id"].(string)
	evaluated := e.start("helper", "carol", "thr-kinds-5", "echo", nil)
	e.exec(`UPDATE runs SET purpose = 'evaluation' WHERE id = $1`, evaluated) // (evaluation runs are the evaluator's: carol has none of her own)
	said := map[string]bool{}
	for kind, id := range map[string]string{"sub-agent": child, "flow": flow, "caller": caller, "structured": structured, "A2A": peer, "evaluation": evaluated} {
		text := e.refused(id, "carol", "k", "wait", 409, "MESSAGE_NOT_TAKEN")
		if !strings.Contains(text, kind) || said[text] {
			t.Errorf("%s: %q", kind, text)
		}
		said[text] = true
		if kind == "caller" || kind == "structured" {
			continue
		}
		// the condition is one fragment, and delivery asks it as well: what is delivered was written by a member
		e.exec(`INSERT INTO run_messages (tenant_id, run_id, seq, id, content, content_sha256, idempotency_key) VALUES ($1, $2, 1, $3, 'planted', 'x', 'planted')`, e.tenantA, id, "planted-"+kind)
		e.exec(`UPDATE runs SET status = 'RUNNING', lease_owner = 'w', lease_until = now() + interval '1 minute', fencing_epoch = 77 WHERE id = $1`, id)
		if _, _, err := e.store.StartStep(context.Background(), &run.Claim{TenantID: e.tenantA, RunID: id, WorkerID: "w", Epoch: 77}, 10, 0, "fake", "fake-1"); err != nil {
			t.Fatal(kind, err)
		}
		if _, given := e.messageRows(id); given != 0 {
			t.Errorf("%s: a planted message was delivered", kind)
		}
	}
	// the same plant in a member's own run is delivered: the check above sees something
	own := e.start("helper", "carol", "thr-kinds-6", "echo", nil)
	e.exec(`INSERT INTO run_messages (tenant_id, run_id, seq, id, content, content_sha256, idempotency_key) VALUES ($1, $2, 1, 'planted-own', 'planted', 'x', 'planted')`, e.tenantA, own)
	e.exec(`UPDATE runs SET status = 'RUNNING', lease_owner = 'w', lease_until = now() + interval '1 minute', fencing_epoch = 77 WHERE id = $1`, own)
	if _, _, err := e.store.StartStep(context.Background(), &run.Claim{TenantID: e.tenantA, RunID: own, WorkerID: "w", Epoch: 77}, 10, 0, "fake", "fake-1"); err != nil {
		t.Fatal(err)
	}
	if _, given := e.messageRows(own); given != 1 {
		t.Error("a member's own message was not delivered")
	}
}

// D402: a run that waits for its sub-agents takes a message; it stays with that run, wakes nobody, and comes once they are done.
func TestAMessageWhileSubAgentsWorkStaysWithTheParent(t *testing.T) {
	e := newEnv(t)
	e.lead(agent.Evaluation{})
	parent := e.start("lead", "carol", "thr-parent", "please delegate", nil)
	e.drive()
	child, st, _, _ := e.childOf(parent)
	if st != run.StatusAwaitingInput || e.row(parent).Status != run.StatusAwaitingSubagent {
		t.Fatal(st, e.row(parent).Status)
	}
	e.taken(parent, "k", "only the short version")
	e.drive()
	if got := e.scalar(`SELECT concat_ws(' ', status, step_count) FROM runs WHERE id = $1`, parent); got != run.StatusAwaitingSubagent+" 1" {
		t.Fatalf("the parent was woken: %s", got)
	}
	e.decideAll(child, "carol", "confirm")
	e.drive()
	if r := e.runOf(parent); r["status"] != run.StatusCompleted || r["undeliveredMessages"] != nil {
		t.Fatalf("%v", r)
	}
	for _, h := range e.model.History() {
		if l := line(h); strings.Contains(l, "please echo") && !strings.Contains(l, "please delegate") && strings.Contains(l, "only the short version") {
			t.Errorf("the sub-agent read it: %s", l)
		}
	}
	last, _ := spoken(e.model.Last())
	if n := len(last); last[n-1].Content != "only the short version" || last[n-2].Role != "tool" {
		t.Errorf("%s", line(last))
	}
	e.allCallsAnswered()
}
