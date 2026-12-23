package openairesponses

// How an answer is read (ADR-0001 D331, D336): the events of V13 and V18, the endings, the errors, the bounds and the times.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
	"idp-host/tests/fixtures/readcount"
)

// serve answers every request with these events, each with its event: line.
func serve(t *testing.T, events ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for _, e := range events {
			var h struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal([]byte(e), &h)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", h.Type, e)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type asked struct {
	resp   *model.Response
	err    error
	me     *model.Error
	deltas string
}

func ask(t *testing.T, url string, cfg Config, req model.Request) asked {
	t.Helper()
	if req.Model == "" {
		req.Model = "gpt-5.5"
	}
	if req.Messages == nil {
		req.Messages = []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hi"}}
	}
	var out asked
	var deltas strings.Builder
	out.resp, out.err = newProvider(t, url, cfg).Complete(context.Background(), req, func(d model.Delta) { deltas.WriteString(d.Text) })
	errors.As(out.err, &out.me)
	out.deltas = deltas.String()
	return out
}

const (
	created    = `{"type":"response.created","response":{"status":"in_progress"}}`
	textDelta  = `{"type":"response.output_text.delta","output_index":%d,"content_index":0,"delta":%q}`
	completed  = `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":93,"output_tokens":71,"input_tokens_details":{"cached_tokens":64,"cache_write_tokens":16},"output_tokens_details":{"reasoning_tokens":50}}}}`
	incomplete = `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":%q},"usage":{"input_tokens":16,"output_tokens":16,"output_tokens_details":{"reasoning_tokens":16}}}}`
	callAdded  = `{"type":"response.output_item.added","output_index":%d,"item":{"type":"function_call","id":"fc_1","call_id":%q,"name":"sum","arguments":"","status":"in_progress"}}`
	argsDelta  = `{"type":"response.function_call_arguments.delta","output_index":%d,"delta":%q}`
	callDone   = `{"type":"response.output_item.done","output_index":%d,"item":{"type":"function_call","id":"fc_1","call_id":%q,"name":"sum","arguments":%q,"status":"completed"}}`
	rsnAdded   = `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[],"content":[],"encrypted_content":"gAAAA-half"}}`
	rsnDone    = `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[],"content":[],"encrypted_content":"gAAAA-half-and-the-rest"}}`
)

func f(format string, a ...any) string { return fmt.Sprintf(format, a...) }

// V13: a think, then a call. The reasoning item is the one that is done, never the half of the one that is added, and goes without its id (V3); the usage is
// V14's, with what was written to the cache.
func TestAThinkThenACall(t *testing.T) {
	a := ask(t, serve(t, created, `{"type":"response.in_progress","response":{"status":"in_progress"}}`, rsnAdded, rsnDone,
		f(callAdded, 1, "call_own"), f(argsDelta, 1, `{"a":`), f(argsDelta, 1, `1}`), `{"type":"response.function_call_arguments.done","output_index":1,"arguments":"{\"a\":1}"}`,
		f(callDone, 1, "call_own", `{"a":1}`), completed).URL, Config{}, model.Request{Effort: "high"})
	if a.err != nil {
		t.Fatal(a.err)
	}
	r := a.resp
	if r.StopReason != model.StopToolCalls || r.Message.Content != "" || len(r.Message.ToolCalls) != 1 || r.Message.ToolCalls[0].ID != "call_own" ||
		r.Message.ToolCalls[0].Function.Name != "sum" || r.Message.ToolCalls[0].Function.Arguments != `{"a":1}` {
		t.Errorf("%+v", r)
	}
	if len(r.ReasoningItems) != 1 || string(r.ReasoningItems[0]) != `{"encrypted_content":"gAAAA-half-and-the-rest","summary":[],"type":"reasoning"}` {
		t.Errorf("items %s", r.ReasoningItems)
	}
	if r.Reasoning != "" || r.Message.State != nil {
		t.Errorf("the encrypted content is neither reasoning text nor provider state: %q %+v", r.Reasoning, r.Message.State)
	}
	u := r.Usage
	if u.PromptTokens != 93 || u.CompletionTokens != 71 || u.ReasoningTokens != 50 || u.CachedTokens == nil || *u.CachedTokens != 64 || u.CacheCreationTokens == nil || *u.CacheCreationTokens != 16 ||
		u.EffortRequested != "high" || u.EffortApplied != "high" {
		t.Errorf("%+v", u)
	}
}

// Several message items are one answer, with a separator between them that is streamed too; the repeats in the done events and in the final response are not
// taken twice.
func TestSeveralMessagesAreJoinedAndNothingIsTakenTwice(t *testing.T) {
	done := `{"type":"response.output_item.done","output_index":%d,"item":{"type":"message","content":[{"type":"output_text","text":%q}]}}`
	a := ask(t, serve(t, created, f(textDelta, 0, "Let me "), f(textDelta, 0, "see."), `{"type":"response.output_text.done","output_index":0,"text":"Let me see."}`, f(done, 0, "Let me see."),
		f(textDelta, 1, "It is 3."), f(done, 1, "It is 3."),
		`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Let me see."}]},{"type":"message","content":[{"type":"output_text","text":"It is 3."}]}]}}`).URL, Config{}, model.Request{})
	if a.err != nil || a.resp.Message.Content != "Let me see.\n\nIt is 3." || a.deltas != a.resp.Message.Content || a.resp.StopReason != model.StopEnd {
		t.Errorf("%v %+v deltas %q", a.err, a.resp, a.deltas)
	}
	// a server that streams no deltas, and one that answers one JSON body: the items say the same
	for name, srv := range map[string]*httptest.Server{
		"no deltas":               serve(t, created, f(done, 0, "whole"), completed),
		"only the final response": serve(t, `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"wh"},{"type":"output_text","text":"ole"}]}]}}`),
		"one JSON body": httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"whole"}]}]}`)
		})),
	} {
		if a := ask(t, srv.URL, Config{}, model.Request{}); a.err != nil || a.resp.Message.Content != "whole" || a.deltas != "whole" {
			t.Errorf("%s: %v %+v %q", name, a.err, a.resp, a.deltas)
		}
		srv.Close()
	}
}

// §4 item 6: every ending.
func TestEveryEnding(t *testing.T) {
	refusal := `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","content":[{"type":"refusal","refusal":"I cannot help with that"}]}}`
	for _, c := range []struct {
		name   string
		events []string
		stop   string // of an answer
		calls  int
		check  func(*model.Error) bool // of an error
	}{
		{"text", []string{f(textDelta, 0, "ok"), completed}, model.StopEnd, 0, nil},
		{"text and a call", []string{f(textDelta, 0, "I will."), f(callAdded, 1, "c1"), f(argsDelta, 1, "{}"), f(callDone, 1, "c1", "{}"), completed}, model.StopToolCalls, 1, nil},
		{"V8: the limit was used up by thinking", []string{rsnAdded, rsnDone, f(incomplete, "max_output_tokens")}, model.StopLength, 0, nil},
		{"the limit in the middle of a call: it is there, with its cut arguments (D55)", []string{f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a":1,"b`), f(incomplete, "max_output_tokens")}, model.StopLength, 1, nil},
		{"another reason: not an end, and none of its calls", []string{f(textDelta, 0, "half"), f(callAdded, 1, "c1"), f(argsDelta, 1, "{}"), f(incomplete, "steered")}, model.StopOther, 0, nil},
		{"content_filter", []string{f(textDelta, 0, "half"), f(incomplete, "content_filter")}, "", 0, func(e *model.Error) bool {
			return e.Code == model.CodeProviderError && e.Fault == model.FaultPolicy && !e.Retryable
		}},
		{"a refusal in the item", []string{refusal, completed}, "", 0, func(e *model.Error) bool { return e.Code == model.CodeProviderError && e.Fault == model.FaultPolicy }},
		{"a refusal in deltas", []string{`{"type":"response.refusal.delta","output_index":0,"delta":"I can"}`, completed}, "", 0, func(e *model.Error) bool { return e.Fault == model.FaultPolicy }},
		{"the stream ends and nothing said the answer had", []string{created, f(textDelta, 0, "half")}, "", 0, func(e *model.Error) bool { return e.Code == "transport" && e.Retryable }},
		{"a call with arguments that are not JSON", []string{f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a"`), completed}, "", 0, func(e *model.Error) bool { return e.Code == "schema" }},
		{"failed: the provider's trouble", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"x"}}}`}, "", 0, func(e *model.Error) bool { return e.Code == model.CodeProviderServer && e.Retryable }},
		{"failed: the rate", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"x"}}}`}, "", 0, func(e *model.Error) bool { return e.Code == model.CodeProviderRateLimit && e.Retryable }},
		{"failed: a policy", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"bio_policy","message":"x"}}}`}, "", 0, func(e *model.Error) bool { return e.Code == model.CodeProviderError && e.Fault == model.FaultPolicy }},
		{"failed: an image (D209 takes a 400 of a request with images)", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"image_parse_error","message":"x"}}}`}, "", 0, func(e *model.Error) bool { return e.Code == "status" && e.Status == 400 && !e.Retryable }},
		{"failed: an image's content is a policy, not the image", []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"image_content_policy_violation","message":"x"}}}`}, "", 0, func(e *model.Error) bool { return e.Fault == model.FaultPolicy }},
		{"an error event, flat", []string{`{"type":"error","code":"server_error","message":"x","param":null,"sequence_number":3}`}, "", 0, func(e *model.Error) bool { return e.Code == model.CodeProviderServer && e.Retryable }},
		{"an error event, nested", []string{`{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"x"}}`}, "", 0, func(e *model.Error) bool { return e.Code == model.CodeContextLength }},
		{"an error event about the encrypted content is a 400", []string{`{"type":"error","error":{"code":"invalid_encrypted_content","message":"x"}}`}, "", 0, func(e *model.Error) bool { return e.Code == "status" && e.Status == 400 }},
		{"an event nobody knows is passed over", []string{`{"type":"response.new_thing","delta":{"a":[1]},"output_index":"x"}`, f(textDelta, 0, "ok"), completed}, model.StopEnd, 0, nil},
	} {
		a := ask(t, serve(t, c.events...).URL, Config{}, model.Request{})
		if c.check != nil {
			if a.me == nil || !c.check(a.me) || a.resp != nil {
				t.Errorf("%s: %v %+v", c.name, a.resp, a.me)
			}
			continue
		}
		if a.err != nil || a.resp.StopReason != c.stop || len(a.resp.Message.ToolCalls) != c.calls {
			t.Errorf("%s: %v %+v", c.name, a.err, a.resp)
		}
	}
	a := ask(t, serve(t, f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a":1,"b`), f(incomplete, "max_output_tokens")).URL, Config{}, model.Request{})
	if a.err != nil || len(a.resp.Message.ToolCalls) != 1 {
		t.Fatalf("%v %+v", a.err, a.resp)
	}
	// the host says which tool was being called when the limit came: the name is known from the event that began the call
	if c := a.resp.Message.ToolCalls[0]; c.ID != "c1" || c.Function.Name != "sum" || c.Function.Arguments != `{"a":1,"b` || a.resp.Usage.CompletionTokens != 16 {
		t.Errorf("%+v %+v", c, a.resp.Usage)
	}
}

// An error in a JSON body that came with 200 is an error, not an answer that says nothing.
func TestAnErrorInAJSONBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"type":"server_error","code":"server_error","message":"x"}}`)
	}))
	defer srv.Close()
	if a := ask(t, srv.URL, Config{}, model.Request{}); a.me == nil || a.me.Code != model.CodeProviderServer || !a.me.Retryable {
		t.Errorf("%+v %+v", a.resp, a.me)
	}
}

// HTTP errors are classified as everywhere: the status, what it means, and how long the provider asks to wait.
func TestHTTPErrorsAreClassified(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		check  func(*model.Error) bool
	}{
		{429, `{"error":{"code":"rate_limit_exceeded"}}`, func(e *model.Error) bool { return e.Status == 429 && e.Retryable && e.RetryAfter == 7*time.Second }},
		{429, `{"error":{"code":"insufficient_quota"}}`, func(e *model.Error) bool { return !e.Retryable && e.Fault == model.FaultCandidate }},
		{401, `{}`, func(e *model.Error) bool { return e.Fault == model.FaultCandidate }},
		{400, `{"error":{"code":"context_length_exceeded"}}`, func(e *model.Error) bool { return e.Code == model.CodeContextLength }},
		{400, `{"error":{"code":"invalid_encrypted_content"}}`, func(e *model.Error) bool { return e.Code == "status" && e.Status == 400 && !e.Retryable }},
		{500, `secret words`, func(e *model.Error) bool {
			return e.Status == 500 && e.Retryable && !strings.Contains(e.Error()+e.Detail, "secret")
		}},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		if a := ask(t, srv.URL, Config{}, model.Request{}); a.me == nil || !c.check(a.me) {
			t.Errorf("%d %s: %+v", c.status, c.body, a.me)
		}
		srv.Close()
	}
}

// V21: a call the output limit cut, event by event as the API sent it: the call's item does get its done event, with the status incomplete and arguments that
// are half of a JSON value. It is a cut answer, and the call is given to the host as one that was being written (D55), never as one to run.
func TestACallTheLimitCutIsACutCall(t *testing.T) {
	const half = `{"text":"The sea is a vast and restless presence, stretch`
	done := func(status, args string) string {
		return f(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"c1","name":"sum","status":%q,"arguments":%q}}`, status, args)
	}
	begin := []string{created, `{"type":"response.in_progress","response":{"status":"in_progress"}}`, f(callAdded, 0, "c1"), f(argsDelta, 0, `{"text":"The sea is a vast`), f(argsDelta, 0, ` and restless presence, stretch`),
		f(`{"type":"response.function_call_arguments.done","output_index":0,"arguments":%q}`, half)}
	for _, c := range []struct {
		name   string
		events []string
		args   string
	}{
		{"as measured", append(begin[:6:6], done("incomplete", half), f(incomplete, "max_output_tokens")), half},
		// what follows was not seen: were the response's own status or reason lost, the item's status alone keeps the call from being run
		{"the response says completed", append(begin[:6:6], done("incomplete", half), completed), half},
		{"the response says completed, and the arguments happen to be JSON", []string{f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a":1}`), done("incomplete", `{"a":1}`), completed}, `{"a":1}`},
		{"incomplete without a reason", []string{f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a":1}`), done("incomplete", `{"a":1}`), `{"type":"response.incomplete","response":{"status":"incomplete"}}`}, `{"a":1}`},
		{"only the final response says that the item is incomplete", []string{f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a":1}`),
			`{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","call_id":"c1","name":"sum","status":"incomplete","arguments":"{\"a\":1}"}]}}`}, `{"a":1}`},
	} {
		a := ask(t, serve(t, c.events...).URL, Config{}, model.Request{})
		if a.err != nil || a.resp.StopReason != model.StopLength || len(a.resp.Message.ToolCalls) != 1 {
			t.Errorf("%s: %v %+v", c.name, a.err, a.resp)
			continue
		}
		if call := a.resp.Message.ToolCalls[0]; call.ID != "c1" || call.Function.Name != "sum" || call.Function.Arguments != c.args {
			t.Errorf("%s: %+v", c.name, call)
		}
	}
	// the same call when it is whole
	if a := ask(t, serve(t, f(callAdded, 0, "c1"), f(argsDelta, 0, `{"a":1}`), done("completed", `{"a":1}`), completed).URL, Config{}, model.Request{}); a.err != nil || a.resp.StopReason != model.StopToolCalls {
		t.Errorf("%v %+v", a.err, a.resp)
	}
}

// V19: while a model thinks the stream carries keepalives of two forms, a comment line and an event of a type of its own. Neither is part of the answer, an
// output of the model's or an error.
const (
	keepComment = ": keep-alive\n\n"
	keepEvent   = "event: keepalive\ndata: {\"type\":\"keepalive\",\"sequence_number\":7}\n\n"
)

func TestTheKeepalivesOfAThinkSayNothing(t *testing.T) {
	line := func(e string) string { return "event: x\ndata: " + e + "\n\n" }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, line(created)+keepComment+keepEvent+line(rsnAdded)+strings.Repeat(keepComment+keepEvent, 40)+
			": keep-alive\n"+line(rsnDone)+ // right before an event, and in the middle of one
			"event: response.output_text.delta\n: data: {not json\ndata: "+f(textDelta, 1, "ok")+"\n\n"+keepEvent+line(completed))
	}))
	defer srv.Close()
	tick := time.Unix(0, 0)
	w := model.NewStopwatch(func() time.Time { tick = tick.Add(time.Second); return tick })
	a := ask(t, srv.URL, Config{}, model.Request{Watch: w})
	if a.err != nil || a.resp.Message.Content != "ok" || a.resp.StopReason != model.StopEnd || len(a.resp.ReasoningItems) != 1 {
		t.Fatalf("%v %+v", a.err, a.resp)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, line(created)+keepComment+keepEvent+line(completed))
	}))
	defer srv2.Close()
	w = model.NewStopwatch(time.Now)
	if a := ask(t, srv2.URL, Config{}, model.Request{Watch: w}); a.err != nil || w.Timing().FirstOutput != nil {
		t.Errorf("a keepalive is no output of the model's: %v %+v", a.err, w.Timing())
	}
}

// V19, D336: this kind has the idle timeout of every other. Either form of keepalive is a byte, so it starts the time again: a think that lasts longer than
// the timeout is waited for as long as they come, and a stream that says nothing at all is cut and may be tried again.
func TestTheKeepalivesHoldTheIdleTimeoutOff(t *testing.T) {
	if p := newProvider(t, "http://127.0.0.1:1", Config{}); p.idle() != model.DefaultIdleTimeout {
		t.Errorf("the default is %s, not every kind's %s", p.idle(), model.DefaultIdleTimeout)
	}
	if p := newProvider(t, "http://127.0.0.1:1", Config{IdleTimeout: time.Second}); p.idle() != time.Second {
		t.Errorf("%s", p.idle())
	}
	const idle = 1500 * time.Millisecond
	for name, keep := range map[string]string{"comment": keepComment, "event": keepEvent, "silence": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", created, rsnAdded)
				w.(http.Flusher).Flush()
				for end := time.Now().Add(2 * idle); time.Now().Before(end) && r.Context().Err() == nil; time.Sleep(50 * time.Millisecond) {
					_, _ = io.WriteString(w, keep)
					w.(http.Flusher).Flush()
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: %s\n\n", rsnDone, f(textDelta, 1, "ok"), completed)
			}))
			defer srv.Close()
			a := ask(t, srv.URL, Config{IdleTimeout: idle}, model.Request{})
			if keep != "" && (a.err != nil || a.resp.Message.Content != "ok") {
				t.Errorf("a think of %s with keepalives: %v", 2*idle, a.err)
			}
			if keep == "" && (a.me == nil || a.me.Code != "transport" || !a.me.Idle || !a.me.Retryable) {
				t.Errorf("%+v", a.me)
			}
		})
	}
}

// V20: the item of a think of 20,000 tokens had 249,124 characters, in the one line of its done event and again in the line of the final response. Lines of
// 400 KB and of a megabyte are read, and the item counts once against the bound of the answer.
func TestTheLinesOfALongThinkAreReadAndCountedOnce(t *testing.T) {
	content := "gAAAA" + strings.Repeat("Ab3_-9xZ", 50<<10) // 400 KiB
	item := f(`{"type":"reasoning","id":"rs_1","summary":[],"content":[],"encrypted_content":%q}`, content)
	echo := strings.Repeat("the tools of the request ", (1<<20-len(item))/25)
	final := f(`{"type":"response.completed","response":{"status":"completed","instructions":%q,"output":[%s,{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`, echo, item)
	if len(item) < 400<<10 || len(final) < 1<<20 {
		t.Fatalf("lines of %d and %d bytes", len(item), len(final))
	}
	srv := serve(t, created, rsnAdded, `{"type":"response.output_item.done","output_index":0,"item":`+item+`}`, f(textDelta, 1, "ok"), final)
	for name, limit := range map[string]int{"the default bound": 0, "a bound that holds the item once and not twice": len(content) + 64<<10} {
		a := ask(t, srv.URL, Config{MaxStreamBytes: limit}, model.Request{})
		if a.err != nil || a.resp.Message.Content != "ok" || len(a.resp.ReasoningItems) != 1 || !strings.Contains(string(a.resp.ReasoningItems[0]), content) {
			t.Errorf("%s: %v", name, a.err)
		}
	}
	if a := ask(t, srv.URL, Config{MaxStreamBytes: len(content) - 1}, model.Request{}); a.me == nil || a.me.Code != model.CodeOutputRunaway {
		t.Errorf("an item over the bound: %+v", a.me)
	}
}

// The answer is complete when the terminal event is read: a server that keeps the connection open does not hold the run.
func TestAConnectionThatStaysOpenAfterTheAnswerIsNotWaitedFor(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", f(textDelta, 0, "ok"), completed)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	if a := ask(t, srv.URL, Config{}, model.Request{}); a.err != nil || a.resp.Message.Content != "ok" {
		t.Errorf("%v %+v", a.err, a.resp)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("waited %s", took)
	}
}

// D60, D198, D201: the bounds. What counts is what the model wrote, once: the done events and the final response repeat it, and the response repeats the tools
// of the request; an answer that does not end is a runaway and is not read to its end.
func TestTheBoundsOfAStream(t *testing.T) {
	const limit = 64 << 10
	word := strings.Repeat("word ", 200)
	var events []string
	whole := ""
	for i := 0; i < 55; i++ { // 55,000 bytes: under the limit, and four times that with its repeats
		events, whole = append(events, f(textDelta, 0, word)), whole+word
	}
	item := f(`{"type":"message","content":[{"type":"output_text","text":%q}]}`, whole)
	echo := f(`"instructions":%q`, strings.Repeat("the tools of the request ", 2000)) // 50,000 bytes, in three events
	events = append(append([]string{`{"type":"response.created","response":{"status":"in_progress",` + echo + `}}`, `{"type":"response.in_progress","response":{"status":"in_progress",` + echo + `}}`}, events...),
		f(`{"type":"response.output_text.done","output_index":0,"text":%q}`, whole), f(`{"type":"response.content_part.done","output_index":0,"part":{"text":%q}}`, whole),
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`, `{"type":"response.completed","response":{"status":"completed",`+echo+`,"output":[`+item+`]}}`)
	if a := ask(t, serve(t, events...).URL, Config{MaxStreamBytes: limit}, model.Request{}); a.err != nil || a.resp.Message.Content != whole {
		t.Errorf("an answer under the limit, with its repeats: %v", a.err)
	}
	endless := func(line string) (int64, *model.Error) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for r.Context().Err() == nil {
				if _, err := io.WriteString(w, line); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}))
		defer srv.Close()
		hc, _ := model.NewHTTPClient(10*time.Second, "")
		read := readcount.Wrap(hc)
		p, err := New(Config{Name: "gpt", BaseURL: srv.URL + "/v1", HTTP: hc, MaxStreamBytes: limit, Settings: settings(model.ProviderSettings{})})
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.Complete(context.Background(), model.Request{Model: "m", Messages: []agui.Message{{ID: "u", Role: agui.RoleUser, Content: "x"}}}, nil)
		var me *model.Error
		errors.As(err, &me)
		return read.Load(), me
	}
	for name, line := range map[string]string{
		"text":                       "event: x\ndata: " + f(textDelta, 0, "again and again ") + "\n\n",
		"arguments":                  "data: " + f(argsDelta, 0, "again and again ") + "\n\n",
		"comments":                   ": keep-alive\n\n",
		"events that carry nothing":  "data: {\"type\":\"response.new_thing\"}\n\n",
		"repeats without an end":     "data: " + f(`{"type":"response.output_text.done","output_index":0,"text":%q}`, word) + "\n\n",
		"one line without its end":   strings.Repeat("a", 1<<10),
		"an event without its blank": "data: x\n",
	} {
		read, me := endless(line)
		if me == nil || me.Code != model.CodeOutputRunaway || !me.Retryable {
			t.Errorf("%s: %+v", name, me)
		}
		if read > 17*limit+(64<<10) {
			t.Errorf("%s: %d bytes were read", name, read)
		}
	}
	// a stream event that is not JSON is a decode error
	if a := ask(t, serve(t, "{not json").URL, Config{}, model.Request{}); a.me == nil || a.me.Code != "decode" {
		t.Errorf("%+v", a.me)
	}
}

// D54: the first output is the first sign of the model's own work, a think that begins included; the first text is the first text.
func TestTheTimesOfAnAnswer(t *testing.T) {
	tick := time.Unix(0, 0)
	watch := func(events ...string) model.Timing {
		w := model.NewStopwatch(func() time.Time { tick = tick.Add(time.Second); return tick })
		if a := ask(t, serve(t, events...).URL, Config{}, model.Request{Watch: w}); a.err != nil {
			t.Fatal(a.err)
		}
		return w.Timing()
	}
	tm := watch(created, rsnAdded, rsnDone, f(textDelta, 1, "ok"), completed)
	if tm.FirstOutput == nil || tm.FirstText == nil || *tm.FirstText <= *tm.FirstOutput || tm.AfterFirst == nil {
		t.Errorf("%+v", tm)
	}
	if tm := watch(created, `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","content":[]}}`, completed); tm.FirstOutput != nil {
		t.Errorf("a message without content is no output: %+v", tm)
	}
}

// Against the double: a tool round trip with an effort, the item given back as it came, and the instructions as the system message.
func TestARoundTripWithTheDouble(t *testing.T) {
	fake := fakemodel.New()
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()
	p := newProvider(t, srv.URL, Config{NewMessageID: func() string { return "a1" }})
	ctx := context.Background()
	user := agui.Message{ID: "u1", Role: agui.RoleUser, Content: "please sum"}
	req := model.Request{Model: "fake-1", Instructions: "be brief", Effort: "low", MaxOutputTokens: 5, Temperature: ptr(0.3), Tools: []model.ToolSpec{tool}, Messages: []agui.Message{user}}
	one, err := p.Complete(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if one.StopReason != model.StopToolCalls || one.Message.ID != "a1" || len(one.ReasoningItems) != 1 {
		t.Fatalf("%+v", one)
	}
	req.Messages = append(req.Messages, one.Message, agui.Message{ID: "t1", Role: agui.RoleTool, ToolCallID: one.Message.ToolCalls[0].ID, Content: "3"})
	req.ReasoningItems = map[string][]json.RawMessage{"a1": one.ReasoningItems}
	two, err := p.Complete(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if two.Message.Content != "Result: 3" || two.StopReason != model.StopEnd || fake.Strict400s() != 0 {
		t.Errorf("%+v", two)
	}
	if got := fake.ItemsBack(); len(got) != 2 || got[1] != 1 {
		t.Errorf("items back %v", got)
	}
	if last := fake.Last(); last[0].Role != "system" || last[0].Content != "be brief" {
		t.Errorf("%+v", last)
	}
}

// The endpoint policy and the key are those of every provider, and a request that was cancelled says so.
func TestTheEndpointTheKeyAndACancel(t *testing.T) {
	hc, _ := model.NewHTTPClient(time.Second, "")
	for _, u := range []string{"http://models.example/v1", "https://u:p@models.example/v1", "https://models.example/v1?x=1"} {
		if _, err := New(Config{Name: "x", BaseURL: u, HTTP: hc}); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, doneJSON)
	}))
	defer srv.Close()
	p := newProvider(t, srv.URL, Config{APIKey: "k"})
	if _, err := p.Complete(context.Background(), model.Request{Model: "m"}, nil); err != nil || auth != "Bearer k" {
		t.Errorf("%v %q", err, auth)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var me *model.Error
	if _, err := p.Complete(ctx, model.Request{Model: "m"}, nil); !errors.As(err, &me) || me.Code != "canceled" {
		t.Errorf("%v", err)
	}
}
