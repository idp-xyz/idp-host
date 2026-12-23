package fakemodel

// The double's /v1/responses (idp-host D331 to D336): the rules of the real API that were measured with real requests (docs/adr/host-openai-responses-design.md
// sections 1 and 4 of the platform, V1 to V18), and what the HOST promises never to send.

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// respBody is a request the double accepts; edit changes it.
func respBody(edit func(map[string]any)) string {
	b := map[string]any{"model": "fake-1", "stream": true, "store": false, "include": []string{"reasoning.encrypted_content"},
		"input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "hello"}}}}}
	if edit != nil {
		edit(b)
	}
	raw, _ := json.Marshal(b)
	return string(raw)
}

func postResponses(t *testing.T, s *Server, body string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	r, err := http.Post(srv.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	raw, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(raw)
}

// sse reads a stream: the events in order. It checks that every data line is preceded by an event line of the same type (V18).
func sse(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	named := ""
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		switch line := sc.Text(); {
		case strings.HasPrefix(line, "event: "):
			named = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var ev map[string]any
			if err := json.Unmarshal([]byte(line[6:]), &ev); err != nil {
				t.Fatal(err)
			}
			if ev["type"] != named {
				t.Errorf("event line %q before %v", named, ev["type"])
			}
			out = append(out, ev)
		}
	}
	return out
}

func types(evs []map[string]any) string {
	var out []string
	for _, e := range evs {
		if n := len(out); n > 0 && out[n-1] == e["type"] {
			continue
		}
		out = append(out, e["type"].(string))
	}
	return strings.Join(out, " ")
}

var flatTool = map[string]any{"type": "function", "name": "sum", "description": "adds", "parameters": map[string]any{"type": "object"}, "strict": false}

// V13, V18: the order of the events, an encrypted content that is not complete when the item is added, and event lines.
func TestResponsesAnswersInTheOrderOfTheRealAPI(t *testing.T) {
	s := New()
	code, raw := postResponses(t, s, respBody(func(b map[string]any) {
		b["tools"], b["reasoning"] = []any{flatTool}, map[string]any{"effort": "high"}
		b["input"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] = "please sum"
	}))
	if code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	evs := sse(t, raw)
	want := "response.created response.in_progress response.output_item.added keepalive response.output_item.done response.output_item.added response.function_call_arguments.delta response.function_call_arguments.done response.output_item.done response.completed"
	if got := types(evs); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if !strings.Contains(raw, "\n: keep-alive\n\n") || strings.Index(raw, ": keep-alive") < strings.Index(raw, "response.output_item.added") || strings.Index(raw, ": keep-alive") > strings.Index(raw, "response.output_item.done") {
		t.Error("no keepalive comment while it thinks (V19)")
	}
	added, done := evs[2]["item"].(map[string]any), evs[4]["item"].(map[string]any)
	a, _ := added["encrypted_content"].(string)
	d, _ := done["encrypted_content"].(string)
	if added["type"] != "reasoning" || a == "" || len(a) >= len(d) || !strings.HasPrefix(d, a) {
		t.Errorf("the encrypted content of the added item is to be the beginning of the whole: %d of %d", len(a), len(d))
	}
	last := evs[len(evs)-1]["response"].(map[string]any)
	u := last["usage"].(map[string]any)
	if last["status"] != "completed" || u["output_tokens_details"].(map[string]any)["reasoning_tokens"].(float64) == 0 || u["input_tokens"].(float64) == 0 {
		t.Errorf("%v", last)
	}
	if out := last["output"].([]any); len(out) != 2 {
		t.Errorf("the final response holds every item again: %v", out)
	}
}

// What the real API refuses, and what the HOST promises never to send.
func TestResponsesRefusesWhatTheRealAPIRefusesAndWhatTheHOSTMustNotSend(t *testing.T) {
	for _, c := range []struct {
		name, code string
		edit       func(map[string]any)
	}{
		{"V1 minimal", "unsupported_value", func(b map[string]any) { b["reasoning"] = map[string]any{"effort": "minimal"} }},
		{"V7 a temperature with an effort", "unsupported_parameter", func(b map[string]any) { b["temperature"], b["reasoning"] = 0, map[string]any{"effort": "low"} }},
		{"V7 a temperature with the default effort, which thinks", "unsupported_parameter", func(b map[string]any) { b["temperature"] = 0 }},
		{"V8 a limit below 16", "integer_below_min_value", func(b map[string]any) { b["max_output_tokens"] = 15 }},
		{"store left out", "store_assert", func(b map[string]any) { delete(b, "store") }},
		{"store true", "store_assert", func(b map[string]any) { b["store"] = true }},
		{"include left out", "include_assert", func(b map[string]any) { delete(b, "include") }},
		{"a key the HOST does not send", "unknown_parameter", func(b map[string]any) { b["previous_response_id"] = "resp_1" }},
		{"V22 top_p, which the HOST does not send", "unknown_parameter", func(b map[string]any) { b["top_p"] = 0.9 }},
		{"an identifier", "unknown_parameter", func(b map[string]any) { b["safety_identifier"] = "x" }},
		{"a Chat tool", "invalid_tool", func(b map[string]any) {
			b["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "sum"}}}
		}},
		{"V17 json_object without the word in the input", "json_assert", func(b map[string]any) {
			b["instructions"], b["text"] = "Answer in JSON.", map[string]any{"format": map[string]any{"type": "json_object"}}
		}},
		{"a call without its output", "call_assert", func(b map[string]any) {
			b["input"] = append(b["input"].([]any), map[string]any{"type": "function_call", "call_id": "c1", "name": "sum", "arguments": "{}"})
		}},
		{"an output without its call", "call_assert", func(b map[string]any) {
			b["input"] = append(b["input"].([]any), map[string]any{"type": "function_call_output", "call_id": "c1", "output": "3"})
		}},
		{"V4 a reasoning item the double did not make", "invalid_encrypted_content", func(b map[string]any) {
			b["input"] = append(b["input"].([]any), map[string]any{"type": "reasoning", "summary": []any{}, "encrypted_content": "gAAAAmade-up"},
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "x"}}})
		}},
	} {
		s := New()
		code, raw := postResponses(t, s, respBody(c.edit))
		if code != 400 || !strings.Contains(raw, `"`+c.code+`"`) {
			t.Errorf("%s: %d %s", c.name, code, raw)
		}
		if s.Calls() != 0 {
			t.Errorf("%s: a refused request was answered by the script", c.name)
		}
	}
	// and what it accepts
	for name, edit := range map[string]func(map[string]any){
		"plain":                               nil,
		"a temperature with effort none (V7)": func(b map[string]any) { b["temperature"], b["reasoning"] = 0, map[string]any{"effort": "none"} },
		"xhigh":                               func(b map[string]any) { b["reasoning"] = map[string]any{"effort": "xhigh"} },
		"16":                                  func(b map[string]any) { b["max_output_tokens"] = 16 },
		"json in a developer message": func(b map[string]any) {
			b["text"] = map[string]any{"format": map[string]any{"type": "json_object"}}
			b["input"] = append(b["input"].([]any), map[string]any{"role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "one JSON value"}}})
		},
	} {
		if code, raw := postResponses(t, New(), respBody(edit)); code != 200 {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
}

// The item goes back as it was made: byte for byte it is accepted and counted, altered it is refused (V4), before nothing it belongs to it is refused.
func TestResponsesTakesBackTheReasoningItemItMade(t *testing.T) {
	s := New()
	_, raw := postResponses(t, s, respBody(func(b map[string]any) { b["reasoning"] = map[string]any{"effort": "high"} }))
	var item map[string]any
	for _, e := range sse(t, raw) {
		if it, _ := e["item"].(map[string]any); e["type"] == "response.output_item.done" && it["type"] == "reasoning" {
			item = it
		}
	}
	if item == nil {
		t.Fatal("no reasoning item")
	}
	delete(item, "id")
	said := map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Echo: hello"}}}
	with := func(it map[string]any, after ...any) string {
		return respBody(func(b map[string]any) { b["input"] = append(append(b["input"].([]any), it), after...) })
	}
	if code, raw := postResponses(t, s, with(item, said)); code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	if got := s.ItemsBack(); len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Errorf("items back %v", got)
	}
	if code, raw := postResponses(t, s, with(item)); code != 400 || !strings.Contains(raw, "required following item") {
		t.Errorf("an item with nothing after it: %d %s", code, raw)
	}
	altered := map[string]any{"type": "reasoning", "summary": []any{}, "encrypted_content": item["encrypted_content"].(string) + "A"}
	if code, raw := postResponses(t, s, with(altered, said)); code != 400 || !strings.Contains(raw, "invalid_encrypted_content") {
		t.Errorf("altered: %d %s", code, raw)
	}
	s.RefuseItems = true
	if code, raw := postResponses(t, s, with(item, said)); code != 400 || !strings.Contains(raw, "invalid_encrypted_content") {
		t.Errorf("refused on purpose: %d %s", code, raw)
	}
}

// The endings a script can ask for.
func TestResponsesEndingsAreScripted(t *testing.T) {
	for _, c := range []struct {
		name string
		turn Turn
		last string
		want string
	}{
		{"cut", Turn{Text: "half an ans", CutOff: true}, "response.incomplete", `"reason":"max_output_tokens"`},
		{"another reason", Turn{Text: "half", Incomplete: "steered"}, "response.incomplete", `"reason":"steered"`},
		{"refused", Turn{Refusal: "I cannot help with that"}, "response.completed", `"refusal":"I cannot help with that"`},
		{"failed", Turn{Failed: "server_error"}, "response.failed", `"code":"server_error"`},
		{"broken", Turn{Text: "half", Broken: true}, "response.output_text.done", ""},
	} {
		s := New()
		s.Script = func([]Message, []string) Turn { return c.turn }
		_, raw := postResponses(t, s, respBody(nil))
		evs := sse(t, raw)
		if got := evs[len(evs)-1]["type"]; got != c.last {
			t.Errorf("%s: the stream ends with %v, want %s", c.name, got, c.last)
		}
		if !strings.Contains(raw, c.want) {
			t.Errorf("%s: no %s in the stream", c.name, c.want)
		}
	}
}

// V21: a call the limit cuts is done all the same, as an incomplete item with half its arguments, before the response is incomplete.
func TestResponsesCutsACallAsTheRealAPIDoes(t *testing.T) {
	s := New()
	s.Script = func([]Message, []string) Turn {
		return Turn{CutOff: true, ToolCalls: []Call{{Name: "sum", Args: `{"a":1,"b`}}}
	}
	_, raw := postResponses(t, s, respBody(func(b map[string]any) { b["tools"], b["reasoning"] = []any{flatTool}, map[string]any{"effort": "none"} }))
	evs := sse(t, raw)
	want := "response.created response.in_progress response.output_item.added response.function_call_arguments.delta response.function_call_arguments.done response.output_item.done response.incomplete"
	if got := types(evs); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if it := evs[len(evs)-2]["item"].(map[string]any); it["status"] != "incomplete" || it["arguments"] != `{"a":1,"b` {
		t.Errorf("%v", it)
	}
}

// A script sees the same conversation it sees on the Chat wire: the instructions are the system message (the rewrite and the budget note depend on it).
func TestResponsesShowsAScriptTheSameConversation(t *testing.T) {
	s := New()
	var saw []Message
	s.Script = func(m []Message, tools []string) Turn { saw = m; return Turn{Text: "ok"} }
	_, _ = postResponses(t, s, respBody(func(b map[string]any) {
		b["instructions"], b["tools"] = "be brief", []any{flatTool}
		b["input"] = append(b["input"].([]any), map[string]any{"type": "function_call", "call_id": "c1", "name": "sum", "arguments": `{"a":1}`},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "3"},
			map[string]any{"role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "Budget: 3 steps"}}})
	}))
	if len(saw) != 4 || saw[0].Role != "system" || saw[0].Content != "be brief" || saw[1].Role != "user" || saw[2].Role != "assistant" || len(saw[2].ToolCalls) != 1 ||
		saw[2].ToolCalls[0].Name != "sum" || saw[3].Role != "tool" || saw[3].Content != "3" || saw[3].ToolCallID != "c1" {
		t.Errorf("%+v", saw)
	}
	if got := s.LastTools(); len(got) != 1 || got[0] != "sum" {
		t.Errorf("tools %v", got)
	}
}
