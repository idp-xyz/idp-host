package integration

// The outside calls of a run's creation share one budget (D329), and a creation whose client goes away leaves nothing (D330).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/api"
	"idp-host/internal/cmiclient"
	"idp-host/internal/mcpclient"
	"idp-host/tests/fixtures/fakemodel"
)

// slowly delays every request of an HTTP client by a time a test sets, for as long as the request's context lives.
type slowly struct {
	next  http.RoundTripper
	delay atomic.Int64
	calls atomic.Int32
}

func (s *slowly) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err // the transport sends nothing for a request that is over already
	}
	s.calls.Add(1)
	if d := time.Duration(s.delay.Load()); d > 0 {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	return s.next.RoundTrip(r)
}

// budgetEnv is a host whose every outside call of a creation can be made slow, by the name of the step.
type budgetEnv struct {
	*env
	steps    map[string]*slowly
	rewrite  atomic.Int64
	resolved func() int
	rewrites func() int
	n        int
}

func newBudgetEnv(t *testing.T) *budgetEnv {
	t.Helper()
	e, fc := knowledgeEnv(t, handbookDoc())
	b := &budgetEnv{env: e, steps: map[string]*slowly{}}
	slow := func(step string, c *http.Client) *http.Client {
		next := c.Transport
		if next == nil {
			next = http.DefaultTransport
		}
		b.steps[step] = &slowly{next: next}
		return &http.Client{Timeout: 10 * time.Second, Transport: b.steps[step]}
	}
	g := e.host.Gateways["delegated"]
	x := *g.Exchanger
	x.HTTP = slow("exchange", x.HTTP)
	g.Exchanger = &x
	g.Client = &mcpclient.Client{HTTP: slow("catalogue", g.Client.HTTP), Info: g.Client.Info}
	e.host.Gateways["delegated"] = g
	cx := *e.host.CMIAuth.Exchanger
	cx.HTTP = slow("cmi-exchange", cx.HTTP)
	e.host.CMIAuth = api.GatewayAuth{Exchanger: &cx}
	e.host.CMI = &cmiclient.Client{Endpoint: e.host.CMI.Endpoint, HTTP: slow("resolve", e.host.CMI.HTTP)}
	e.model.Rewrite = func(_ []fakemodel.Message, q string) fakemodel.Turn {
		time.Sleep(time.Duration(b.rewrite.Load()))
		return fakemodel.Turn{Text: "What does the Returns policy say about the second rule?"}
	}
	b.resolved = func() int { return len(fc.RequestsTo("/v1/context/resolve")) }
	b.rewrites = func() int {
		n := 0
		for _, turn := range e.model.History() {
			if len(turn) > 0 && strings.HasPrefix(turn[0].Content, cmiclient.RewriteMarker) {
				n++
			}
		}
		return n
	}
	for name, onError := range map[string]string{"skipping": "", "failing": "fail"} {
		d := definition("delegated", []string{"echo"}, nil)
		d.Context = agent.ContextPolicy{CMI: true, Purpose: "assistant", Rewrite: agent.RewriteModel, OnError: onError}
		e.publish(name, d)
	}
	return b
}

func (b *budgetEnv) slow(step string, d time.Duration) {
	if step == "rewrite" {
		b.rewrite.Store(int64(d))
		return
	}
	b.steps[step].delay.Store(int64(d))
}

// followUp is a request with an earlier turn, so that its question is rewritten.
func (b *budgetEnv) followUp() map[string]any {
	b.n++
	return map[string]any{"threadId": fmt.Sprintf("bud-%d", b.n), "tools": []any{}, "context": []any{}, "messages": []map[string]any{
		{"id": "m1", "role": "user", "content": "what are the return rules"}, {"id": "m2", "role": "assistant", "content": "There are two rules."},
		{"id": "m3", "role": "user", "content": "and the second one?"}}}
}

func (b *budgetEnv) create(name string) (status int, out map[string]any, took time.Duration) {
	b.t.Helper()
	start := time.Now()
	status, out = b.call("POST", "/v1/agents/"+name+"/runs", "carol", b.followUp(), "Idempotency-Key", fmt.Sprintf("bud-%d", b.n))
	return status, out, time.Since(start)
}

// skipReason is why the run has no context ("" when it has one).
func (b *budgetEnv) skipReason(id string) string {
	b.t.Helper()
	b.drive()
	got := b.eventsOf(id, "carol", agui.CustomContextSkipped)
	if len(got) == 0 {
		return ""
	}
	return fmt.Sprint(got[0]["reason"])
}

const budgetReason = "the time the HOST gives the outside calls of a run's creation ran out"

func TestTheOutsideCallsOfACreationShareOneBudget(t *testing.T) {
	b := newBudgetEnv(t)
	const budget, long, margin = 1500 * time.Millisecond, 5 * time.Second, 1500 * time.Millisecond
	within := func(t *testing.T, took time.Duration) {
		t.Helper()
		if took > budget+margin {
			t.Errorf("the creation took %s with a budget of %s", took, budget)
		}
	}
	t.Run("with fast calls and the default budget nothing is skipped", func(t *testing.T) {
		st, out, _ := b.create("skipping")
		if st != 202 {
			t.Fatalf("%d %v", st, out)
		}
		if why := b.skipReason(out["runId"].(string)); why != "" {
			t.Errorf("skipped: %s", why)
		}
	})
	b.host.CreateBudget = budget
	t.Run("a slow token exchange is refused as before", func(t *testing.T) {
		b.slow("exchange", long)
		defer b.slow("exchange", 0)
		st, out, took := b.create("skipping")
		if st != 403 || !strings.Contains(fmt.Sprint(out), "DELEGATION_REFUSED") {
			t.Errorf("%d %v", st, out)
		}
		within(t, took)
	})
	for _, step := range []string{"catalogue", "cmi-exchange", "rewrite", "resolve"} {
		t.Run("a slow "+step, func(t *testing.T) {
			b.slow(step, long)
			defer b.slow(step, 0)
			asked, rewritten := b.steps["resolve"].calls.Load(), b.rewrites()
			st, out, took := b.create("skipping")
			if st != 202 {
				t.Fatalf("%d %v", st, out)
			}
			within(t, took)
			if n := b.steps["resolve"].calls.Load() - asked; step != "resolve" && n != 0 {
				t.Errorf("the CMI was asked after the budget had run out (%d)", n)
			}
			if n := b.rewrites() - rewritten; (step == "catalogue" || step == "cmi-exchange") && n != 0 {
				t.Errorf("the model was called after the budget had run out (%d)", n)
			}
			if why := b.skipReason(out["runId"].(string)); why != budgetReason {
				t.Errorf("reason %q", why)
			}
			st, out, took = b.create("failing")
			if st != 502 || !strings.Contains(fmt.Sprint(out), "CONTEXT_UNAVAILABLE") || !strings.Contains(fmt.Sprint(out), budgetReason) {
				t.Errorf("onError fail: %d %v", st, out)
			}
			within(t, took)
		})
	}
	t.Run("with a credential of the HOST's own, neither the model nor the CMI is asked once the budget is gone", func(t *testing.T) {
		was := b.host.CMIAuth
		b.host.CMIAuth = api.GatewayAuth{} // no exchange that would fail first
		defer func() { b.host.CMIAuth = was }()
		b.slow("catalogue", long)
		defer b.slow("catalogue", 0)
		st, out, took := b.create("skipping")
		if st != 202 {
			t.Fatalf("%d %v", st, out)
		}
		within(t, took)
		id := out["runId"].(string)
		if why := b.skipReason(id); why != budgetReason {
			t.Errorf("reason %q", why)
		}
		if got := b.eventsOf(id, "carol", agui.CustomContextRewrite); len(got) != 0 {
			t.Errorf("a rewrite was begun with no time left: %v", got)
		}
	})
	t.Run("calls that are each within their own limit are cut by the sum", func(t *testing.T) {
		for _, step := range []string{"exchange", "catalogue", "cmi-exchange", "rewrite", "resolve"} {
			b.slow(step, 700*time.Millisecond)
			defer b.slow(step, 0)
		}
		st, out, took := b.create("skipping")
		if st != 202 {
			t.Fatalf("%d %v", st, out)
		}
		within(t, took)
		if why := b.skipReason(out["runId"].(string)); why != budgetReason {
			t.Errorf("reason %q", why)
		}
	})
	t.Run("a CMI that refuses in time is not said to be the budget's", func(t *testing.T) {
		cmi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
		defer cmi.Close()
		was := b.host.CMI
		b.host.CMI = &cmiclient.Client{Endpoint: cmi.URL, HTTP: cmi.Client()}
		defer func() { b.host.CMI = was }()
		_, out, _ := b.create("skipping")
		if why := b.skipReason(out["runId"].(string)); why != "resolve failed" {
			t.Errorf("reason %q", why)
		}
	})
	t.Run("the stream of /ag-ui goes on after the budget", func(t *testing.T) {
		b.host.CreateBudget = 700 * time.Millisecond
		defer func() { b.host.CreateBudget = budget }()
		body := b.followUp()
		time.AfterFunc(1500*time.Millisecond, func() { _, _ = b.worker.Once(context.Background()) })
		types, _, _ := b.sse("POST", "/ag-ui/agents/skipping", "carol", body)
		if len(types) == 0 || types[len(types)-1] != agui.EventRunFinished {
			t.Errorf("%v", types)
		}
	})
}

// cancelling sends a creation, waits for at, takes the client away and waits for the HOST to be done with the request.
func (b *budgetEnv) cancelling(body map[string]any, key string, chunked bool, at <-chan struct{}) {
	b.t.Helper()
	over := make(chan struct{})
	var once sync.Once
	h := b.api.Config.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		once.Do(func() { close(over) })
	}))
	defer srv.Close()
	raw, _ := json.Marshal(body)
	var rd io.Reader = bytes.NewReader(raw)
	if chunked {
		rd = io.MultiReader(rd) // no known length
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/agents/skipping/runs", rd)
	req.Header.Set("Authorization", "Bearer "+b.tokens["carol"])
	req.Header.Set("Idempotency-Key", key)
	gone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			err = fmt.Errorf("answered %d", resp.StatusCode)
		}
		gone <- err
	}()
	select {
	case <-at:
	case <-time.After(15 * time.Second):
		b.t.Fatal("the creation never got there")
	}
	cancel()
	if err := <-gone; !strings.Contains(err.Error(), "canceled") {
		b.t.Fatalf("setup: %v", err)
	}
	select {
	case <-over:
	case <-time.After(3 * time.Second):
		b.t.Fatal("the HOST went on with a request whose client is gone")
	}
}

func (b *budgetEnv) runsOf(thread string) (n int) {
	b.t.Helper()
	if err := b.q(`SELECT count(*) FROM runs WHERE thread_id = $1`, thread).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func TestACreationWhoseClientLeavesMakesNoRun(t *testing.T) {
	b := newBudgetEnv(t)
	again := func(t *testing.T, body map[string]any, key string) {
		t.Helper()
		thread := body["threadId"].(string)
		if n := b.runsOf(thread); n != 0 {
			t.Errorf("%d runs after the cancellation", n)
		}
		id := b.must(202, "POST", "/v1/agents/skipping/runs", "carol", body, "Idempotency-Key", key)["runId"].(string)
		if why := b.skipReason(id); why != "" {
			t.Errorf("the second request has no context: %s", why)
		}
		if n := b.runsOf(thread); n != 1 {
			t.Errorf("%d runs after the second request", n)
		}
	}
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("while the question is rewritten, chunked %v", chunked), func(t *testing.T) {
			at, let := make(chan struct{}, 10), make(chan struct{})
			was := b.model.Rewrite
			b.model.Rewrite = func(h []fakemodel.Message, q string) fakemodel.Turn { at <- struct{}{}; <-let; return was(h, q) }
			asked, rewritten := b.steps["resolve"].calls.Load(), b.rewrites()
			body := b.followUp()
			b.cancelling(body, "c-rw", chunked, at)
			close(let)
			if n, m := b.steps["resolve"].calls.Load()-asked, b.rewrites()-rewritten; n != 0 || m != 1 {
				t.Errorf("after the client left: %d retrievals, %d model calls (want 0, 1)", n, m)
			}
			b.model.Rewrite = was
			again(t, body, "c-rw")
		})
	}
	t.Run("while the context is resolved", func(t *testing.T) {
		at := make(chan struct{}, 10)
		rt := b.steps["resolve"]
		was := rt.next
		rt.next = roundTrip(func(r *http.Request) (*http.Response, error) {
			at <- struct{}{}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		asked, rewritten := rt.calls.Load(), b.rewrites()
		body := b.followUp()
		b.cancelling(body, "c-res", false, at)
		rt.next = was
		if n, m := rt.calls.Load()-asked, b.rewrites()-rewritten; n != 1 || m != 1 {
			t.Errorf("after the client left: %d retrievals, %d model calls (want 1, 1)", n, m)
		}
		again(t, body, "c-res")
	})
	t.Run("while the creation waits for its turn", func(t *testing.T) {
		b.store.QuotaLockTimeout = 30 * time.Second // the cancellation ends the wait, not its limit
		defer func() { b.store.QuotaLockTimeout = 0 }()
		release := b.holdQuotaLock()
		defer release()
		at := make(chan struct{})
		conn, err := pgx.Connect(context.Background(), b.ownerURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		go func() {
			for i := 0; i < 300; i++ {
				var n int
				if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err == nil && n > 0 {
					close(at)
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
		body := b.followUp()
		b.cancelling(body, "c-lock", false, at)
		release()
		again(t, body, "c-lock")
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
