package fakemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// history is a conversation of the loop: flow after n calls of tool, each answered with an error.
func loopHistory(prompt, tool, args string, n int) []Message {
	msgs := []Message{{Role: "user", Content: prompt}}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs, Message{Role: "assistant", ToolCalls: []Call{{Name: tool, Args: args}}}, Message{Role: "tool", ToolCallID: id, Content: fmt.Sprintf("failure %d", i)})
	}
	return msgs
}

func TestLoopFlowRepeatsWhileOfferedWithTheArgumentsByteForByte(t *testing.T) {
	const args = `{"b":1,  "a":[1.0,"\u0000"], "a":2}`
	for n := 0; n < loopCallLimit; n++ {
		turn := DefaultScript(loopHistory("loop: flaky "+args, "flaky", args, n), []string{"sum", "flaky"})
		if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "flaky" || turn.ToolCalls[0].Args != args || turn.Text != "" {
			t.Fatalf("after %d calls: %+v", n, turn)
		}
	}
	// a gateway prefix on the offered name is kept in the call
	turn := DefaultScript(loopHistory("loop: flaky {}", "x", "{}", 3), []string{"gw__flaky"})
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "gw__flaky" || turn.ToolCalls[0].Args != "{}" {
		t.Fatalf("%+v", turn)
	}
}

func TestLoopFlowEndsWithTheTextOnceTheToolIsNotOffered(t *testing.T) {
	for _, tools := range [][]string{nil, {"sum"}} {
		turn := DefaultScript(loopHistory(`loop: flaky {"n":1}`, "flaky", `{"n":1}`, 5), tools)
		if turn.Text != "Loop ended: flaky is not offered" || len(turn.ToolCalls) != 0 {
			t.Fatalf("%v: %+v", tools, turn)
		}
	}
}

func TestLoopFlowStopsAfterTwelveCalls(t *testing.T) {
	turn := DefaultScript(loopHistory(`loop: flaky {}`, "flaky", `{}`, 12), []string{"flaky"})
	if turn.Text != "Loop stopped after 12 calls" || len(turn.ToolCalls) != 0 {
		t.Fatalf("%+v", turn)
	}
	// the calls of an earlier user message do not count
	earlier := append(loopHistory("hello", "flaky", "{}", 12), Message{Role: "user", Content: "loop: flaky {}"})
	if turn := DefaultScript(earlier, []string{"flaky"}); len(turn.ToolCalls) != 1 {
		t.Fatalf("%+v", turn)
	}
}

// the same over the wire, streamed and not: the tools the request lists decide
func TestLoopFlowOverTheWire(t *testing.T) {
	srv := httptest.NewServer(New().Handler())
	defer srv.Close()
	post := func(stream bool, tools []string, calls int) (text, name, args string) {
		const a = `{"url":"https://x.example/a b"}`
		var msgs []map[string]any
		msgs = append(msgs, map[string]any{"role": "user", "content": "loop: fetch " + a})
		for i := 0; i < calls; i++ {
			id := fmt.Sprintf("c%d", i)
			msgs = append(msgs, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "fetch", "arguments": a}}}},
				map[string]any{"role": "tool", "tool_call_id": id, "content": "boom"})
		}
		var ts []any
		for _, n := range tools {
			ts = append(ts, map[string]any{"type": "function", "function": map[string]any{"name": n, "parameters": map[string]any{"type": "object"}}})
		}
		body, _ := json.Marshal(map[string]any{"model": "m", "stream": stream, "messages": msgs, "tools": ts})
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if !stream {
			var r struct {
				Choices []struct {
					Message struct {
						Content   string
						ToolCalls []struct {
							Function struct{ Name, Arguments string }
						} `json:"tool_calls"`
					}
				}
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatalf("%s", raw)
			}
			m := r.Choices[0].Message
			if len(m.ToolCalls) > 0 {
				return m.Content, m.ToolCalls[0].Function.Name, m.ToolCalls[0].Function.Arguments
			}
			return m.Content, "", ""
		}
		var sb, ab strings.Builder
		for _, line := range strings.Split(string(raw), "\n") {
			d, ok := strings.CutPrefix(line, "data: ")
			if !ok || d == "[DONE]" {
				continue
			}
			var c struct {
				Choices []struct {
					Delta struct {
						Content   string
						ToolCalls []struct {
							Function struct{ Name, Arguments string }
						} `json:"tool_calls"`
					}
				}
			}
			if json.Unmarshal([]byte(d), &c) == nil && len(c.Choices) > 0 {
				sb.WriteString(c.Choices[0].Delta.Content)
				for _, tc := range c.Choices[0].Delta.ToolCalls {
					name += tc.Function.Name
					ab.WriteString(tc.Function.Arguments)
				}
			}
		}
		return sb.String(), name, ab.String()
	}
	for _, stream := range []bool{false, true} {
		if _, name, args := post(stream, []string{"fetch"}, 4); name != "fetch" || args != `{"url":"https://x.example/a b"}` {
			t.Errorf("stream=%v: %q %q", stream, name, args)
		}
		if text, name, _ := post(stream, []string{"sum"}, 4); text != "Loop ended: fetch is not offered" || name != "" {
			t.Errorf("stream=%v: %q %q", stream, text, name)
		}
		if text, name, _ := post(stream, []string{"fetch"}, 12); text != "Loop stopped after 12 calls" || name != "" {
			t.Errorf("stream=%v: %q %q", stream, text, name)
		}
	}
}
