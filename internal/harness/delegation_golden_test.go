package harness

// D410, D420, D422: a release that sets neither limits.maxTokensPerTree nor subagents[].brief has the digest it had and sends the requests it sent.
// testdata/delegation_text.golden holds the digests of two documents and the first and the last request body of one conversation on each provider's wire: an
// answer of a sub-agent, one that failed after it had written something, one that was cancelled, a delegation that was refused, and a gateway error that is
// long and old enough to be shortened, and is not (the last request holds what all the others did). It was written by the code before D410 (idp-host 5bd7789) with TestWriteDelegationGolden (IDP_WRITE_GOLDEN=1); nothing in this file depends on
// what came after, so the same file runs against that code.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-host/adapters/providers/anthropic"
	"idp-host/adapters/providers/gemini"
	"idp-host/adapters/providers/harnessworker"
	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

const delegationGolden = "testdata/delegation_text.golden"

// wireKinds are the providers a request can go to, by the kind of the configuration.
var wireKinds = []string{"openai", "openai-responses", "anthropic", "gemini", "harness-worker"}

// wireRig is an env whose provider "fake" is of one kind, and the bodies that provider was sent.
type wireRig struct {
	*env
	mu     sync.Mutex
	bodies []string
}

func (w *wireRig) sent() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.bodies...)
}

// inOrder answers the n-th request with the n-th turn, and every later one with the last: the wires do not agree on what is one assistant message.
func (w *wireRig) inOrder(turns ...fakemodel.Turn) fakemodel.Script {
	return func([]fakemodel.Message, []string) fakemodel.Turn { return turns[min(len(w.sent()), len(turns))-1] }
}

func (w *wireRig) record(r *http.Request) []byte {
	b, _ := io.ReadAll(r.Body)
	w.mu.Lock()
	w.bodies = append(w.bodies, string(b))
	w.mu.Unlock()
	return b
}

func onWire(t *testing.T, kind string) *wireRig {
	t.Helper()
	w := &wireRig{env: setup(t)}
	double := w.model.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw := w.record(r)
		if r.URL.Path == "/v1/turn" {
			w.turn(rw, raw)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		double.ServeHTTP(rw, r)
	}))
	t.Cleanup(srv.Close)
	hc, _ := model.NewHTTPClient(5*time.Second, "")
	var p model.Provider
	var err error
	switch kind {
	case "openai":
		p, err = openai.New(openai.Config{Name: "fake", BaseURL: srv.URL + "/v1", HTTP: hc, UsageInStream: true, ReasoningEffort: true})
	case "openai-responses":
		p, err = openairesponses.New(openairesponses.Config{Name: "fake", BaseURL: srv.URL + "/v1", HTTP: hc, Settings: model.ResponsesSettings(model.ProviderSettings{})})
	case "anthropic":
		p, err = anthropic.New(anthropic.Config{Name: "fake", BaseURL: srv.URL, HTTP: hc})
	case "gemini":
		p, err = gemini.New(gemini.Config{Name: "fake", BaseURL: srv.URL, HTTP: hc})
	case "harness-worker":
		p, err = harnessworker.New(harnessworker.Config{Name: "fake", Endpoint: srv.URL, HTTP: hc})
	}
	if err != nil {
		t.Fatal(err)
	}
	w.h.Providers = model.NewRegistry(p)
	at := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) // the budget note says how long the run has left
	w.h.Now = func() time.Time { return at }
	return w
}

// turn answers a harness worker's request with the double's script, which is of the other wires' doubles.
func (w *wireRig) turn(rw http.ResponseWriter, raw []byte) {
	var req struct {
		Messages []fakemodel.Message `json:"messages"`
		Tools    []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &req)
	var tools []string
	for _, tool := range req.Tools {
		tools = append(tools, tool.Name)
	}
	turn := w.model.Script(req.Messages, tools)
	rw.Header().Set("Content-Type", "text/event-stream")
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(rw, "data: %s\n\n", b)
	}
	stop := "end"
	if turn.Text != "" {
		send(map[string]any{"type": "text", "delta": turn.Text})
	}
	for i, c := range turn.ToolCalls {
		stop = "tool_calls"
		send(map[string]any{"type": "tool_call", "id": fmt.Sprintf("call_%d_%d", len(w.sent()), i), "name": c.Name, "arguments": c.Args})
	}
	send(map[string]any{"type": "done", "stopReason": stop, "usage": map[string]any{"promptTokens": 1, "completionTokens": 1}})
}

// goldenDefinition delegates, and its release says nothing of D410 or D420.
func goldenDefinition(results string) agent.Definition {
	d := def()
	d.Tools.Allow = []string{"sum", "echo", "broken"}
	d.Subagents = []agent.SubagentRef{{Name: "helper", Description: "Delegate arithmetic to the helper."}}
	d.Limits = agent.Limits{MaxSteps: 12, RunTimeoutSeconds: 600, MaxTokensPerRun: 90000, MaxSubagentDepth: 1}
	d.Guards.Input.ToolResults = results
	return d
}

func goldenDigest(t *testing.T, d agent.Definition) string {
	t.Helper()
	env, err := agent.Seal(&agent.Document{SchemaVersion: agent.SchemaVersion, ReleaseID: "rel-1", TenantID: "t1", AgentID: "a1", AgentName: "lead", Version: 1, CreatedAt: "2026-12-24T08:00:00Z", CreatedBy: "alice",
		Definition: d, Subagents: []agent.EmbeddedSubagent{{Name: "helper", AgentID: "a-helper", Version: 1, Digest: "sha256:" + strings.Repeat("ab", 32)}}})
	if err != nil {
		t.Fatal(err)
	}
	return env.Digest
}

var randomIDRE = regexp.MustCompile(`(msg|call|run)_[0-9a-f]{16,}`)

// delegationTranscript is the digests and, for one kind of provider, the bodies of a conversation that delegates.
func delegationTranscript(t *testing.T, kind, results string) string {
	t.Helper()
	w := onWire(t, kind)
	w.mcp.Tools = append(w.mcp.Tools, fakemcp.Tool{Name: "broken", InputSchema: `{"type":"object"}`,
		Handle: func(map[string]any) (string, bool) {
			return "first line\n" + strings.Repeat("a line of a long error\n", 60), true
		}})
	ask := func(n int) fakemodel.Call {
		return fakemodel.Call{Name: "agent__helper", Args: fmt.Sprintf(`{"input":"part %d"}`, n)}
	}
	sum := fakemodel.Call{Name: "sum", Args: `{"a":1,"b":2}`}
	w.model.Script = w.inOrder(
		fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "broken", Args: `{}`}}},
		fakemodel.Turn{Text: "I ask the helper.", ToolCalls: []fakemodel.Call{ask(1), ask(2), ask(3)}},
		fakemodel.Turn{ToolCalls: []fakemodel.Call{ask(4)}},
		fakemodel.Turn{ToolCalls: []fakemodel.Call{sum}}, fakemodel.Turn{ToolCalls: []fakemodel.Call{sum}}, fakemodel.Turn{ToolCalls: []fakemodel.Call{sum}},
		fakemodel.Turn{Text: "done"})
	d := goldenDefinition(results)
	m := newMem(d, user("please delegate"), run.Input{})
	m.rc.Run.DeadlineAt = w.h.Now().Add(10 * time.Minute)
	m.rc.Release = &agent.Document{Definition: d, Subagents: []agent.EmbeddedSubagent{{Name: "helper", AgentID: "a-helper", Version: 1, Digest: "sha256:" + strings.Repeat("ab", 32)}}}
	m.rc.Release.Definition.Normalize()
	w.h.Store = m
	if err := w.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if m.status != run.StatusAwaitingSubagent || len(m.children) != 3 {
		t.Fatalf("%s, %d children", m.status, len(m.children))
	}
	for id, in := range m.inputs {
		switch in.Input {
		case "part 1":
			m.childEnds(id, run.StatusCompleted, "42", "")
		case "part 2":
			m.childEnds(id, run.StatusFailed, "I look first", run.FailStepLimit)
			m.children[id].FailureMessage = "the run reached its limit of 5 steps"
		case "part 3":
			m.childEnds(id, run.StatusCanceled, "I look first", "CANCELED")
		}
	}
	m.refuse = &run.Refusal{Code: "QUOTA_EXCEEDED", Message: "the tenant's limit of 1 concurrent runs is reached"}
	if err := w.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if m.status != run.StatusCompleted || m.last().Role != agui.RoleAssistant {
		t.Fatalf("%s %s %+v", m.status, m.failMessage, m.last())
	}
	bodies := w.sent()
	if len(bodies) != 7 || strings.Count(bodies[6], "a line of a long error") != 60 {
		t.Fatalf("%d requests", len(bodies))
	}
	ids := map[string]string{}
	var sb strings.Builder
	fmt.Fprintf(&sb, "DIGEST toolResults=%q %s\n", results, goldenDigest(t, goldenDefinition(results)))
	for _, n := range []int{1, 7} {
		b := randomIDRE.ReplaceAllStringFunc(bodies[n-1], func(id string) string {
			if _, ok := ids[id]; !ok {
				ids[id] = fmt.Sprintf("id#%d", len(ids)+1)
			}
			return ids[id]
		})
		fmt.Fprintf(&sb, "%s toolResults=%q request %d: %s\n", kind, results, n, b)
	}
	return sb.String()
}

func delegationTranscripts(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	for _, results := range []string{"", "off"} {
		for _, kind := range wireKinds {
			sb.WriteString(delegationTranscript(t, kind, results))
		}
	}
	return sb.String()
}

// TestWriteDelegationGolden writes the golden file; it is run on the code before D410 and then never again.
func TestWriteDelegationGolden(t *testing.T) {
	if os.Getenv("IDP_WRITE_GOLDEN") != "1" {
		t.Skip("writes testdata/delegation_text.golden; set IDP_WRITE_GOLDEN=1 on the code whose output is to be kept")
	}
	if err := os.WriteFile(delegationGolden, []byte(delegationTranscripts(t)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// D410, D420, D422: without the new fields nothing a model reads changes, on any wire, and the digest of a release does not either.
func TestAReleaseWithoutTheNewFieldsIsByteForByteWhatItWas(t *testing.T) {
	b, err := os.ReadFile(delegationGolden)
	if err != nil {
		t.Fatal(err)
	}
	want, got := strings.Split(string(b), "\n"), strings.Split(delegationTranscripts(t), "\n")
	if len(want) != len(got) {
		t.Fatalf("%d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if want[i] != got[i] {
			n := 0
			for n < len(want[i]) && n < len(got[i]) && want[i][n] == got[i][n] {
				n++
			}
			from := max(0, n-60)
			t.Errorf("line %d (%s...) differs at byte %d:\n was %q\n is  %q", i+1, want[i][:min(60, len(want[i]))], n, want[i][from:min(len(want[i]), n+80)], got[i][from:min(len(got[i]), n+80)])
		}
	}
}
