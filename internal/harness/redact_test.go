package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"idp-host/internal/cmiclient"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
)

// H6 (design 5.4): what goes to logs and failure messages is a code and a length, never the gateway's or the provider's words.
func TestSanitizeKeepsTheCodeAndDropsTheWords(t *testing.T) {
	err := fmt.Errorf("call: %w", &mcpclient.RPCError{Code: -32602, Message: "customer Mallory Q. Person not found"})
	got := sanitize(err)
	if strings.Contains(got, "Mallory") || !strings.Contains(got, "-32602") {
		t.Fatalf("%q", got)
	}
	if sanitize(&mcpclient.HTTPError{Status: 502}) != "gateway HTTP 502" || sanitize(nil) != "" {
		t.Error("the status-only errors are unchanged")
	}
	if s := sanitize(errors.New(strings.Repeat("x", 500))); len(s) > 200 {
		t.Errorf("%d", len(s))
	}
}

// erasedStore is a store whose runs were erased after they ended (the conversation deleted between Finish and the memory write).
type erasedStore struct {
	*memStore
	asked int
}

func (s *erasedStore) RunErased(context.Context, string, string) (bool, error) {
	s.asked++
	return true, nil
}

// H6 (design 5.2): the harness gives the memory write the guard: a run erased before the write is not remembered.
func TestRememberGuardIsWiredToTheStore(t *testing.T) {
	e := setup(t)
	spy, c := newCMISpy(t, 201)
	e.h.Remember = rememberer(c)
	m := &erasedStore{memStore: newMem(cmiAgent(), user("hello"), run.Input{})}
	m.rc.Release.AgentName = "support"
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	e.h.WaitMemory()
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if m.asked == 0 || len(spy.bodies) != 0 {
		t.Fatalf("asked %d times, %d writes reached the CMI", m.asked, len(spy.bodies))
	}
}

// idp-cmi H6: a 409 "being erased" to the memory write is final, logged at info without content, and not retried.
func TestAMemoryWriteRefusedForAnErasingSubjectIsLoggedAtInfoWithoutContent(t *testing.T) {
	e := setup(t)
	var logs bytes.Buffer
	e.h.Log = slog.New(slog.NewTextHandler(&logs, nil))
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"error":{"code":"CONFLICT","message":"the subject is being erased: no memory is written into their scope"}}`))
	}))
	defer srv.Close()
	e.h.Remember = rememberer(&cmiclient.Client{Endpoint: srv.URL, HTTP: srv.Client()})
	m := newMem(cmiAgent(), user("a private sentence PRIVATE-WORDS"), run.Input{})
	m.rc.Release.AgentName = "support"
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	e.h.WaitMemory()
	line := logs.String()
	if posts.Load() != 1 || !strings.Contains(line, "level=INFO") || !strings.Contains(line, "being erased") || strings.Contains(line, "PRIVATE-WORDS") || strings.Contains(line, "level=WARN msg=\"memory not written\"") {
		t.Fatalf("%d posts: %s", posts.Load(), line)
	}
}
