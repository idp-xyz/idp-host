package cmiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// H6: the HOST's redaction route of the CMI. The body is {packageIds, runRefs}; a result that says failed, and any non-2xx answer, is an
// error the outbox retries.
func TestRedactPostsTheIdsAndReportsFailures(t *testing.T) {
	var got struct {
		PackageIDs []string `json:"packageIds"`
		RunRefs    []string `json:"runRefs"`
	}
	var auth, path string
	answer := `{"results":[{"id":"a","status":"redacted"},{"id":"run:r1","status":"not_found"}]}`
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, HTTP: srv.Client()}
	if err := c.Redact(context.Background(), "tok", []string{"a"}, []string{"run:r1"}); err != nil {
		t.Fatal(err)
	}
	if path != "/internal/v1/hosts/redactions" || auth != "Bearer tok" || len(got.PackageIDs) != 1 || got.PackageIDs[0] != "a" || len(got.RunRefs) != 1 || got.RunRefs[0] != "run:r1" {
		t.Fatalf("%s %s %+v", path, auth, got)
	}
	answer = `{"results":[{"id":"a","status":"failed"}]}`
	if err := c.Redact(context.Background(), "tok", []string{"a"}, nil); err == nil {
		t.Error("a failed result is not an error")
	}
	answer, status = `{}`, 503
	if err := c.Redact(context.Background(), "tok", []string{"a"}, nil); err == nil {
		t.Error("a 503 is not an error")
	}
	if err := c.Redact(context.Background(), "tok", nil, nil); err != nil {
		t.Errorf("nothing to redact is not an error: %v", err)
	}
}

// H6 (design 5.2): the memory write checks before EVERY attempt that the run was not erased meanwhile.
func TestRememberStopsAtTheFirstAttemptAfterTheRunWasErased(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(503)
	}))
	defer srv.Close()
	r := &Remember{Client: &Client{Endpoint: srv.URL, HTTP: srv.Client()}, Source: "idp-host", Sensitivity: "internal", Key: func() (string, error) { return "k", nil }, Attempts: 4, Backoff: time.Millisecond}
	var erased atomic.Bool
	x := Exchange{RunID: "r1", ThreadID: "t1", Agent: "a", Subject: "carol", Message: "q", Answer: "a", At: time.Now(), Skip: func(context.Context) bool { return erased.Load() }}
	// not erased: all four attempts are made
	if outcome, err := r.Write(context.Background(), x, nil); outcome != OutcomeFailed || err == nil || posts.Load() != 4 {
		t.Fatalf("%s %v %d", outcome, err, posts.Load())
	}
	// erased before the first attempt: nothing is sent
	posts.Store(0)
	erased.Store(true)
	if outcome, err := r.Write(context.Background(), x, nil); outcome != OutcomeSkippedErased || err != nil || posts.Load() != 0 {
		t.Fatalf("%s %v %d", outcome, err, posts.Load())
	}
	// erased between two attempts: the retry is not made
	posts.Store(0)
	erased.Store(false)
	x.Skip = func(context.Context) bool { return posts.Load() >= 1 }
	if outcome, err := r.Write(context.Background(), x, nil); outcome != OutcomeSkippedErased || err != nil || posts.Load() != 1 {
		t.Fatalf("%s %v %d", outcome, err, posts.Load())
	}
	_ = errors.New
	_ = strings.Contains
}
