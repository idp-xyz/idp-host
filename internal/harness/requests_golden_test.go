package harness

// D406: what each provider is sent for a thread that is in order, byte for byte, as the code before D406 sent it (testdata/requests.golden). The golden file was written by that
// code (idp-host 5bd7789) with TestWriteRequestsGolden (IDP_WRITE_GOLDEN=1); nothing in this file depends on D400-D406, so the same file runs against the older code.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/providers/anthropic"
	"idp-host/adapters/providers/gemini"
	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agui"
	"idp-host/internal/ctxwin"
	"idp-host/internal/guard"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

const requestsFile = "testdata/requests.golden"

// orderedThread is a conversation of every shape a thread in order has: a step of two calls, one of which failed with the service's own words and one with the HOST's advice, a
// message with text beside its call, a call of the caller's own tool that was answered, the same tool called twice, and two questions in a row (a run that failed before it answered).
func orderedThread() []agui.Message {
	call := func(id, name, args string) agui.ToolCall {
		c := agui.ToolCall{ID: id, Type: "function"}
		c.Function.Name, c.Function.Arguments = name, args
		return c
	}
	return []agui.Message{
		{ID: "u1", Role: agui.RoleUser, Content: "first question"},
		{ID: "a1", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{call("call_a", "sum", `{"a":1,"b":2}`), call("call_b", "echo", `{"text":"x"}`)}},
		{ID: "t1", Role: agui.RoleTool, ToolCallID: "call_a", Content: "3"},
		{ID: "t2", Role: agui.RoleTool, ToolCallID: "call_b", Error: "the service said no", Host: &agui.HostMeta{Run: "run_0", Signal: "tool", Advice: "Try another way."}},
		{ID: "a2", Role: agui.RoleAssistant, Content: "I look once more.", ToolCalls: []agui.ToolCall{call("call_c", "sum", `{"a":3,"b":4}`)}},
		{ID: "t3", Role: agui.RoleTool, ToolCallID: "call_c", Content: strings.Repeat("a long result, line by line\n", 40)},
		{ID: "a3", Role: agui.RoleAssistant, Content: "It is 7."},
		{ID: "u2", Role: agui.RoleUser, Content: "a question whose run failed"},
		{ID: "u3", Role: agui.RoleUser, Content: "show it to me"},
		{ID: "a4", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{call("call_d", "show_map", `{"at":"here"}`)}},
		{ID: "t4", Role: agui.RoleTool, ToolCallID: "call_d", Content: "shown"},
		{ID: "a5", Role: agui.RoleAssistant, Content: "There it is."},
		{ID: "u4", Role: agui.RoleUser, Content: "go on"},
	}
}

// recordedRequests runs the same turn, three steps of calls and an answer, on each provider, with and without the budget notes of earlier steps, and returns every request.
func recordedRequests(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for _, provider := range []string{"openai", "anthropic", "gemini", "responses"} {
		for _, keep := range []bool{false, true} {
			fm := fakemodel.New()
			fm.CallIDPrefix = "new"
			steps := 0
			fm.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
				if steps++; steps > 3 {
					return fakemodel.Turn{Text: "done"}
				}
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sum", Args: fmt.Sprintf(`{"a":%d,"b":2}`, steps)}, {Name: "nowhere", Args: `{}`}, {Name: "sum", Args: `{"a":5,"b":5}`}}}
			}
			next := fm.Handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				fmt.Fprintf(&out, "%s keep=%v %s\n%s\n", provider, keep, r.URL.Path, body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				next.ServeHTTP(w, r)
			}))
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
			settings := model.ResponsesSettings(model.ProviderSettings{})
			rp, err := openairesponses.New(openairesponses.Config{Name: "responses", BaseURL: srv.URL + "/v1", HTTP: hc, Settings: settings})
			if err != nil {
				t.Fatal(err)
			}
			e := setup(t)
			e.h.Providers = model.NewRegistry(o, a, g, rp)
			e.h.ProviderSettings = map[string]model.ProviderSettings{"responses": settings}
			now := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC) // the note of a step says the time; far enough that nothing of the real clock comes near it
			e.h.Now = func() time.Time { return now }
			e.h.ModelContext = map[string]ctxwin.Settings{provider + "/m-1": {Window: 131072, KeepNotes: keep}}
			e.mcp.Tools = []fakemcp.Tool{{Name: "sum", InputSchema: `{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}}}`, Annotations: map[string]any{"readOnlyHint": true},
				Handle: func(args map[string]any) (string, bool) {
					return fmt.Sprint("sum of ", args["a"], " and ", args["b"]), false
				}}}
			d := def()
			d.Model.Provider, d.Model.Model = provider, "m-1"
			d.Tools.Allow = []string{"sum"}
			d.Guards.Input.ToolResults = guard.ModeWrap
			m := newMem(d, orderedThread(), run.Input{Tools: []agui.Tool{{Name: "show_map", Description: "shows a map", Parameters: json.RawMessage(`{"type":"object"}`)}},
				Context: []agui.Context{{Description: "where", Value: "the office"}}})
			m.rc.Run.DeadlineAt = now.Add(10 * time.Minute)
			e.h.Store = m
			if err := e.h.Run(context.Background(), claim); err != nil || m.status != run.StatusCompleted {
				t.Fatalf("%s: %v %s %s", provider, err, m.status, m.failMessage)
			}
			srv.Close()
		}
	}
	return out.String()
}

func TestAThreadInOrderIsSentAsItWas(t *testing.T) {
	want, err := os.ReadFile(requestsFile)
	if err != nil {
		t.Fatal(err)
	}
	got := recordedRequests(t)
	if got == string(want) {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			t.Fatalf("line %d of %s differs:\n got %s\nwant %s", i+1, requestsFile, g[i], w[i])
		}
	}
	t.Fatalf("%d lines, want %d", len(g), len(w))
}

// TestWriteRequestsGolden writes the golden file; it is run on the code before D406 and then never again.
func TestWriteRequestsGolden(t *testing.T) {
	if os.Getenv("IDP_WRITE_GOLDEN") != "1" {
		t.Skip("writes testdata/requests.golden; set IDP_WRITE_GOLDEN=1 on the code whose output is to be kept")
	}
	if err := os.WriteFile(requestsFile, []byte(recordedRequests(t)), 0o644); err != nil {
		t.Fatal(err)
	}
}
