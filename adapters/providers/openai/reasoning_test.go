package openai

// D174: the reasoning a provider wants back, and the DeepSeek stream and usage shapes, on the wire.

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
)

func dsProvider(t *testing.T, url string, roundTrip bool, limit int) *Provider {
	t.Helper()
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	p, err := New(Config{Name: "ds", BaseURL: url, HTTP: hc, UsageInStream: true, ReasoningRoundTrip: roundTrip, MaxStreamBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func history() []agui.Message {
	return []agui.Message{
		{ID: "u1", Role: agui.RoleUser, Content: "hi"},
		{ID: "a1", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "sum", Arguments: "{}"}}}},
		{ID: "t1", Role: agui.RoleTool, ToolCallID: "c1", Content: "3"},
		{ID: "a2", Role: agui.RoleAssistant, Content: "three"},
		{ID: "u2", Role: agui.RoleUser, Content: "again"},
	}
}

func wire(t *testing.T, roundTrip bool, req model.Request) []map[string]any {
	t.Helper()
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		got = body.Messages
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	p := dsProvider(t, srv.URL, roundTrip, 0)
	req.Model = "deepseek-flash"
	if _, err := p.Complete(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReasoningContentIsSentOnEveryEarlierAssistantMessageOfARequestWithTools(t *testing.T) {
	tools := []model.ToolSpec{{Name: "sum"}}
	reasoning := map[string]string{"a1": "thought one", "a2": "thought two"}
	msgs := wire(t, true, model.Request{Messages: history(), Tools: tools, Reasoning: reasoning})
	var asst []map[string]any
	for _, m := range msgs {
		if m["role"] == "assistant" {
			asst = append(asst, m)
		}
	}
	if len(asst) != 2 || asst[0]["reasoning_content"] != "thought one" || asst[1]["reasoning_content"] != "thought two" {
		t.Fatalf("%v", asst)
	}
	// tool_choice none is a request with tools too
	msgs = wire(t, true, model.Request{Messages: history(), Tools: tools, ToolChoiceNone: true, Reasoning: reasoning})
	if n := strings.Count(fmt.Sprint(msgs), "reasoning_content"); n != 2 {
		t.Errorf("tool_choice none: %d", n)
	}
}

func TestReasoningContentIsNeverSentWithoutToolsOrToAProviderThatDidNotDeclareIt(t *testing.T) {
	reasoning := map[string]string{"a1": "thought one", "a2": "thought two"}
	if got := fmt.Sprint(wire(t, true, model.Request{Messages: history(), Reasoning: reasoning})); strings.Contains(got, "reasoning_content") || strings.Contains(got, "thought") {
		t.Errorf("without tools: %s", got)
	}
	if got := fmt.Sprint(wire(t, false, model.Request{Messages: history(), Tools: []model.ToolSpec{{Name: "sum"}}, Reasoning: reasoning})); strings.Contains(got, "reasoning_content") || strings.Contains(got, "thought") {
		t.Errorf("a provider that did not declare it: %s", got)
	}
	// nothing is invented for a message that has none, and no empty string stands in
	got := fmt.Sprint(wire(t, true, model.Request{Messages: history(), Tools: []model.ToolSpec{{Name: "sum"}}, Reasoning: map[string]string{"a1": "", "zz": "x"}}))
	if strings.Contains(got, "reasoning_content") {
		t.Errorf("a placeholder was sent: %s", got)
	}
}

func TestOneOfReasoningContentAndReasoningPerDeltaAndTheUsageOfDeepSeek(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, l := range []string{
			`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}],"usage":null}`,
			`{"choices":[{"index":0,"delta":{"reasoning_content":"think ","reasoning":"think "}}],"usage":null}`,
			`{"choices":[{"index":0,"delta":{"reasoning":"more"}}],"usage":null}`,
			`{"choices":[{"index":0,"delta":{"content":"answer"}}],"usage":null}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`,
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":30,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens_details":{"reasoning_tokens":12}}}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", l)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	p := dsProvider(t, srv.URL, true, 0)
	var seen []string
	resp, err := p.Complete(context.Background(), model.Request{Model: "deepseek-flash", Messages: history()}, func(d model.Delta) {
		if d.Reasoning != "" {
			seen = append(seen, d.Reasoning)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Reasoning != "think more" || strings.Join(seen, "") != "think more" {
		t.Errorf("reasoning %q %q", resp.Reasoning, seen)
	}
	u := resp.Usage
	// no new mapping: cached_tokens is the hit (not added to anything), completion_tokens already holds the reasoning tokens
	if u.PromptTokens != 100 || u.CompletionTokens != 30 || u.CachedTokens == nil || *u.CachedTokens != 60 || u.ReasoningTokens != 12 {
		t.Errorf("%+v", u)
	}
}

// The limit of a stream is counted on what it carries (text, reasoning, calls), not on the lines around it: a long think in small chunks is not
// a runaway of its lines, and a payload over the limit is.
func TestTheStreamLimitCountsPayloadNotSSELines(t *testing.T) {
	serve := func(chunks int, piece string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; i < chunks; i++ {
				fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-0123456789\",\"object\":\"chat.completion.chunk\",\"model\":\"deepseek-flash\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":%q},\"finish_reason\":null}],\"usage\":null}\n\n", piece)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
	}
	const limit = 16 << 10
	// 4000 chunks of 1 byte: the lines are some 250 bytes each, a megabyte in all, far over the limit; the payload is 4000 bytes
	small := serve(4000, "x")
	defer small.Close()
	p := dsProvider(t, small.URL, true, limit)
	if _, err := p.Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil); err != nil {
		t.Fatalf("a long think in small chunks was a runaway: %v", err)
	}
	// 20 chunks of 1 KiB: 20 KiB of payload over the 16 KiB limit
	big := serve(20, strings.Repeat("y", 1024))
	defer big.Close()
	p = dsProvider(t, big.URL, true, limit)
	_, err := p.Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil)
	var me *model.Error
	if !errors.As(err, &me) || me.Code != model.CodeOutputRunaway {
		t.Fatalf("%v", err)
	}
}
