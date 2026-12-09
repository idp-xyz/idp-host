package fakemodel

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The double's DeepSeek mode (idp-host D174, design 7.6): the rules of the real API, so that a HOST that does not keep and give back the reasoning is
// refused here as it would be there.

func post(t *testing.T, base, path string, body map[string]any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := http.Post(base+path, "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		sb.WriteString(sc.Text() + "\n")
	}
	return resp.StatusCode, sb.String()
}

var oneTool = []any{map[string]any{"type": "function", "function": map[string]any{"name": "sum", "parameters": map[string]any{"type": "object"}}}}

func dsServer(t *testing.T) (*Server, string) {
	s := New()
	s.DeepSeek = true
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts.URL
}

// firstAnswer asks once (thinking on, tools) and returns the assistant message the HOST would keep: its text and the reasoning_content it was sent.
func firstAnswer(t *testing.T, s *Server, url string) map[string]any {
	t.Helper()
	code, _ := post(t, url, "/chat/completions", map[string]any{"model": "deepseek-flash", "stream": true, "tools": oneTool,
		"messages": []any{map[string]any{"role": "user", "content": "hello"}}})
	if code != 200 {
		t.Fatalf("%d", code)
	}
	em := s.EmittedReasoning()
	if len(em) != 1 || !strings.Contains(em[0], "[rsn:r1]") {
		t.Fatalf("emitted %v", em)
	}
	return map[string]any{"role": "assistant", "content": "Echo: hello", "reasoning_content": em[0]}
}

func followUp(prev map[string]any, extra map[string]any) map[string]any {
	body := map[string]any{"model": "deepseek-flash", "stream": true, "tools": oneTool,
		"messages": []any{map[string]any{"role": "user", "content": "hello"}, prev, map[string]any{"role": "user", "content": "and then?"}}}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func TestTheStrictModeAcceptsExactlyWhatItEmittedAndRejectsAMissingOrAlteredEntry(t *testing.T) {
	s, url := dsServer(t)
	prev := firstAnswer(t, s, url)
	if code, out := post(t, url, "/chat/completions", followUp(prev, nil)); code != 200 {
		t.Fatalf("the exact reasoning was refused: %d %s", code, out)
	}
	// missing
	missing := map[string]any{"role": "assistant", "content": "Echo: hello"}
	code, out := post(t, url, "/chat/completions", followUp(missing, nil))
	if code != 400 || !strings.Contains(out, "invalid_request_error") {
		t.Errorf("missing: %d %s", code, out)
	}
	// empty is not a stand-in
	if code, _ := post(t, url, "/chat/completions", followUp(map[string]any{"role": "assistant", "content": "x", "reasoning_content": ""}, nil)); code != 400 {
		t.Errorf("empty: %d", code)
	}
	// altered by one byte, truncated, invented
	orig := prev["reasoning_content"].(string)
	for name, v := range map[string]string{"one byte": strings.Replace(orig, "Thinking", "Thinkinh", 1), "truncated": orig[:len(orig)-3], "appended": orig + " ", "invented": "[rsn:r99]"} {
		alt := map[string]any{"role": "assistant", "content": "Echo: hello", "reasoning_content": v}
		if code, _ := post(t, url, "/chat/completions", followUp(alt, nil)); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	// EVERY earlier assistant message: one that is fine does not excuse another that is not
	two := followUp(prev, nil)
	two["messages"] = append(two["messages"].([]any), missing, map[string]any{"role": "user", "content": "more"})
	if code, _ := post(t, url, "/chat/completions", two); code != 400 {
		t.Errorf("a second message without reasoning: %d", code)
	}
	if s.Strict400s() != 7 {
		t.Errorf("%d refusals counted", s.Strict400s())
	}
}

func TestTheStrictRuleOnlyAppliesToThinkingRequestsThatCarryTools(t *testing.T) {
	s, url := dsServer(t)
	missing := map[string]any{"role": "assistant", "content": "Echo: hello"}
	for name, extra := range map[string]map[string]any{
		"thinking disabled":     {"thinking": map[string]any{"type": "disabled"}},
		"reasoning_effort none": {"reasoning_effort": "none"},
		"no tools":              {"tools": nil},
	} {
		body := followUp(missing, extra)
		if extra["tools"] == nil && name == "no tools" {
			delete(body, "tools")
		}
		if code, out := post(t, url, "/chat/completions", body); code != 200 {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	// thinking disabled answers without reasoning; thinking on answers with it, marked
	_, out := post(t, url, "/chat/completions", followUp(missing, map[string]any{"thinking": map[string]any{"type": "disabled"}}))
	if strings.Contains(out, "reasoning_content") {
		t.Errorf("reasoning with thinking off: %s", out)
	}
	// tool_choice none is still a request with tools
	if code, _ := post(t, url, "/chat/completions", followUp(missing, map[string]any{"tool_choice": "none"})); code != 400 {
		t.Errorf("tool_choice none: %d", code)
	}
	// required and a named tool_choice are refused in thinking mode, and fine with thinking off
	for name, tc := range map[string]any{"required": "required", "named": map[string]any{"type": "function", "function": map[string]any{"name": "sum"}}} {
		if code, _ := post(t, url, "/chat/completions", followUp(map[string]any{"role": "assistant", "content": "x", "reasoning_content": s.EmittedReasoning()[0]}, map[string]any{"tool_choice": tc})); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
		if code, _ := post(t, url, "/chat/completions", followUp(missing, map[string]any{"tool_choice": tc, "thinking": map[string]any{"type": "disabled"}})); code != 200 {
			t.Errorf("%s with thinking off: %d", name, code)
		}
	}
}

func TestTheLenientSwitchTurnsTheRefusalsOffAndTheRestStays(t *testing.T) {
	s, url := dsServer(t)
	s.DeepSeekLenient = true
	missing := map[string]any{"role": "assistant", "content": "Echo: hello"}
	code, out := post(t, url, "/chat/completions", followUp(missing, nil))
	if code != 200 || !strings.Contains(out, "reasoning_content") {
		t.Errorf("%d %s", code, out)
	}
	if s.Strict400s() != 0 {
		t.Error("counted")
	}
}

// usage is null on every chunk but the last, which has the DeepSeek fields; /chat/completions needs no /v1.
func TestTheStreamHasDeepSeeksUsageShape(t *testing.T) {
	_, url := dsServer(t)
	body := map[string]any{"model": "deepseek-flash", "stream": true, "stream_options": map[string]any{"include_usage": true}, "messages": []any{map[string]any{"role": "user", "content": "hello"}}}
	code, out := post(t, url, "/chat/completions", body)
	if code != 200 {
		t.Fatal(code)
	}
	var chunks []map[string]any
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "data: "); ok && p != "[DONE]" {
			var c map[string]any
			if err := json.Unmarshal([]byte(p), &c); err != nil {
				t.Fatal(err)
			}
			chunks = append(chunks, c)
		}
	}
	for i, c := range chunks[:len(chunks)-1] {
		if v, present := c["usage"]; !present || v != nil {
			t.Errorf("chunk %d: usage %v", i, v)
		}
	}
	u, _ := chunks[len(chunks)-1]["usage"].(map[string]any)
	for _, k := range []string{"prompt_tokens", "completion_tokens", "prompt_cache_hit_tokens", "prompt_cache_miss_tokens"} {
		if _, ok := u[k]; !ok {
			t.Errorf("last chunk lacks %s: %v", k, u)
		}
	}
	if d, _ := u["prompt_tokens_details"].(map[string]any); d == nil || d["cached_tokens"] != u["prompt_cache_hit_tokens"] {
		t.Errorf("cached_tokens %v", u["prompt_tokens_details"])
	}
	if d, _ := u["completion_tokens_details"].(map[string]any); d == nil || d["reasoning_tokens"] == nil {
		t.Errorf("reasoning_tokens %v", u["completion_tokens_details"])
	}
	if !strings.Contains(out, `"reasoning_content"`) {
		t.Error("no reasoning with thinking on")
	}
}
