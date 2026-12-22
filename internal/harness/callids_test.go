package harness

// ADR-0001 D323: what each provider is sent back after one that uses the ids of its tool calls twice, and what the HOST itself makes up.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/providers/anthropic"
	"idp-host/adapters/providers/gemini"
	"idp-host/adapters/providers/openai"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// anthropicID is the pattern Anthropic's API holds a tool_use id to. That no id here is over 40 characters is the HOST's own form (37), not a provider's limit.
var anthropicID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// pairs reads the ids of the calls and of the answers out of a request to any of the providers, in order.
func pairs(t *testing.T, body []byte) (calls, answers []string) {
	t.Helper()
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			id, _ := x["id"].(string)
			if x["type"] == "function" && id != "" || x["type"] == "tool_use" {
				calls = append(calls, id)
			}
			for _, k := range []string{"tool_call_id", "tool_use_id"} {
				if a, ok := x[k].(string); ok {
					answers = append(answers, a)
				}
			}
			for _, k := range []string{"messages", "content", "tool_calls"} {
				walk(x[k])
			}
		}
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	walk(v)
	return calls, answers
}

func TestEveryProviderIsSentIDsThatMatchAfterOneThatRepeatsThem(t *testing.T) {
	fm := fakemodel.New()
	fm.Script = func(m []fakemodel.Message, _ []string) fakemodel.Turn {
		if m[len(m)-1].Role == "user" {
			one := fakemodel.Call{Name: "sum", Args: `{"a":1,"b":2}`, ID: "toolu_0"}
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{one, one}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	var last []byte
	next := fm.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(last))
		next.ServeHTTP(w, r)
	}))
	defer srv.Close()
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	o, err := openai.New(openai.Config{Name: "openai", BaseURL: srv.URL + "/v1", HTTP: hc, UsageInStream: true})
	if err != nil {
		t.Fatal(err)
	}
	a, err := anthropic.New(anthropic.Config{Name: "anthropic", BaseURL: srv.URL, HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	g, err := gemini.New(gemini.Config{Name: "gemini", BaseURL: srv.URL, HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	e := setup(t)
	e.h.Providers = model.NewRegistry(o, a, g)
	// each provider in turn on one thread: what the one before wrote is given to the next (Gemini has no ids: they are all the HOST's)
	thread := []agui.Message{}
	for n, provider := range []string{"gemini", "openai", "anthropic", "openai", "gemini", "anthropic"} {
		d := def()
		d.Model.Provider = provider
		thread = append(thread, agui.Message{ID: "u" + string(rune('0'+n)), Role: agui.RoleUser, Content: "sum"})
		m := newMem(d, thread, run.Input{})
		m.rc.Run.ID = "run_" + string(rune('0'+n))
		e.h.Store = m
		if err := e.h.Run(context.Background(), claim); err != nil || m.status != run.StatusCompleted {
			t.Fatalf("%s: %v %s %s", provider, err, m.status, m.failMessage)
		}
		thread = m.rc.Messages
		if provider == "gemini" {
			continue
		}
		calls, answers := pairs(t, last)
		if len(calls) != 2*(n+1) || strings.Join(calls, ",") != strings.Join(answers, ",") {
			t.Errorf("%s was sent the calls %v and the answers %v", provider, calls, answers)
		}
		seen, own := map[string]bool{}, 0
		for _, id := range calls {
			if seen[id] || len(id) > 40 || !anthropicID.MatchString(id) {
				t.Errorf("%s was sent the id %q (%d characters)", provider, id, len(id))
			}
			seen[id] = true
			if id == "toolu_0" {
				own++
			}
		}
		if own != 1 {
			t.Errorf("%s: the provider's own id is there %d times, want its first use only", provider, own)
		}
	}
	if len(e.mcp.Calls()) != 12 {
		t.Errorf("%d executions, want 12", len(e.mcp.Calls()))
	}
}

func TestOnlyACallIDThatWasUsedIsChanged(t *testing.T) {
	odd := `Call:7|x é` // whatever a provider writes is kept as it is
	turn := &turn{h: &Harness{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, claim: claim, messages: []agui.Message{
		{ID: "tool_mine", Role: agui.RoleUser}, // a caller names its messages as it likes
		{ID: "a", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: "called"}}},
		{ID: "x", Role: agui.RoleTool, ToolCallID: "answered"},
	}}
	in := []agui.ToolCall{{ID: odd}, {ID: "called"}, {ID: "answered"}, {ID: "mine"}, {ID: "new"}, {ID: "new"}, {ID: ""}, {ID: "tool_mine"}}
	out := turn.freshCallIDs(in)
	seen := map[string]bool{}
	for i, c := range out {
		kept := i == 0 || i == 4 || i == 7
		if kept != (c.ID == in[i].ID) || !kept && !regexp.MustCompile(`^call_[0-9a-f]{32}$`).MatchString(c.ID) || seen[c.ID] {
			t.Errorf("%q became %q", in[i].ID, c.ID)
		}
		seen[c.ID] = true
	}
	if in[1].ID != "called" {
		t.Error("the answer of the model was changed in place")
	}
}
