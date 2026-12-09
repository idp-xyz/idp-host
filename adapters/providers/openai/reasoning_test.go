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
	"sync/atomic"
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

// The limit of a stream is counted on what it carries (text, reasoning, calls), not on the lines around it: a long think in many small chunks is not a
// runaway because its lines add up to more than the limit, and a payload over the limit is. What is not payload is bounded too, by the limit itself.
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
	// 2000 chunks of 150 bytes: 300 KB of payload and some 500 KB of lines around it, 800 KB in all, over the limit of 600 KB, while each part is under it
	const limit = 600 << 10
	ok := serve(2000, strings.Repeat("x", 150))
	defer ok.Close()
	if _, err := dsProvider(t, ok.URL, true, limit).Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil); err != nil {
		t.Fatalf("a long think in small chunks was a runaway: %v", err)
	}
	// 1000 chunks of 1 KiB: 1 MiB of payload over the limit
	big := serve(1000, strings.Repeat("y", 1024))
	defer big.Close()
	_, err := dsProvider(t, big.URL, true, limit).Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil)
	var me *model.Error
	if !errors.As(err, &me) || me.Code != model.CodeOutputRunaway {
		t.Fatalf("%v", err)
	}
}

// What is not payload is bounded by the limit too (review of 306b629): data lines of one event are held until the blank line, and padding around one
// byte of payload is read as long as the stream goes on. Both end as before, a runaway, and the adapter stops reading.
func TestNonPayloadBytesOfAStreamAreBoundedByTheLimit(t *testing.T) {
	const limit = 64 << 10
	run := func(t *testing.T, handler func(w http.ResponseWriter, sent *int64)) (error, int64) {
		var sent atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			var n int64
			defer func() { sent.Add(n) }()
			handler(w, &n)
		}))
		_, err := dsProvider(t, srv.URL, true, limit).Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil)
		srv.Close() // waits for the handler: what it wrote is known after this
		return err, sent.Load()
	}
	write := func(w http.ResponseWriter, sent *int64, s string) bool {
		n, err := fmt.Fprint(w, s)
		*sent += int64(n)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return err == nil
	}
	check := func(t *testing.T, err error, sent int64) {
		var me *model.Error
		if !errors.As(err, &me) || (me.Code != model.CodeOutputRunaway && me.Code != "decode") {
			t.Errorf("%v", err)
		}
		if sent > 4*limit+(1<<20) {
			t.Errorf("the server wrote %d bytes before the adapter stopped reading: the bound is not the limit", sent)
		}
	}
	t.Run("one event of many data lines", func(t *testing.T) {
		err, sent := run(t, func(w http.ResponseWriter, sent *int64) {
			line := "data: " + strings.Repeat("a", 8<<10) + "\n"
			for i := 0; i < 2000; i++ { // 16 MiB, no blank line
				if !write(w, sent, line) {
					return
				}
			}
		})
		check(t, err, sent)
	})
	t.Run("padding around one byte of payload", func(t *testing.T) {
		err, sent := run(t, func(w http.ResponseWriter, sent *int64) {
			pad := strings.Repeat("p", 24<<10)
			for i := 0; i < 2000; i++ {
				if !write(w, sent, fmt.Sprintf("data: {\"pad\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n", pad)) {
					return
				}
			}
		})
		check(t, err, sent)
	})
	t.Run("comment lines", func(t *testing.T) {
		err, sent := run(t, func(w http.ResponseWriter, sent *int64) {
			for i := 0; i < 2000; i++ {
				if !write(w, sent, ": "+strings.Repeat("k", 8<<10)+"\n") {
					return
				}
			}
		})
		check(t, err, sent)
	})
}

// Review of 6804684: what DeepSeek really sends is a line of some 300 bytes for a token of a few. A think of 100 000 tokens is 30 MB of lines and 300 KB
// of payload, and it is no runaway at the default limit (8 MiB): the allowance for what is not payload goes with the number of chunks that carry payload.
func TestARealisticLongThinkAtTheDefaultLimitIsNotARunaway(t *testing.T) {
	line := func(i int) string {
		return fmt.Sprintf("data: {\"id\":\"3b1c0a52-8d0e-4c1a-9a43-%012d\",\"object\":\"chat.completion.chunk\",\"created\":1765245600,\"model\":\"deepseek-flash\",\"system_fingerprint\":\"fp_8f2c1d9a7b_prod0820_fp8_kvcache\",\"choices\":[{\"index\":0,\"delta\":{\"content\":null,\"reasoning_content\":\"abc\"},\"logprobs\":null,\"finish_reason\":null}],\"usage\":null}\n\n", i)
	}
	if n := len(line(1)); n < 280 || n > 420 {
		t.Fatalf("the chunk is %d bytes", n)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 100000; i++ {
			if _, err := fmt.Fprint(w, line(i)); err != nil {
				return
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	resp, err := dsProvider(t, srv.URL, true, 0).Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil)
	if err != nil {
		t.Fatalf("a long think of 100 000 tokens was a runaway: %v", err)
	}
	if len(resp.Reasoning) != 300000 {
		t.Errorf("%d bytes of reasoning", len(resp.Reasoning))
	}
}

// The operator's stream limit is what the adapter reads: a configuration that sets maxStreamBytes higher lets a longer answer through, and a lower one stops it.
func TestTheConfiguredStreamLimitIsHonoured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 100; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", strings.Repeat("y", 1024))
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	for limit, wantRunaway := range map[int]bool{64 << 10: true, 256 << 10: false} {
		_, err := dsProvider(t, srv.URL, true, limit).Complete(context.Background(), model.Request{Model: "m", Messages: history()}, nil)
		var me *model.Error
		if got := errors.As(err, &me) && me.Code == model.CodeOutputRunaway; got != wantRunaway || (!wantRunaway && err != nil) {
			t.Errorf("limit %d: %v", limit, err)
		}
	}
}
