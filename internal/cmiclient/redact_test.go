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
	answer := `{"tenant":"t1","packages":[{"id":"a","status":"not_found"}],"runRefs":[{"ref":"run:r1","status":"none","records":0}]}`
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, HTTP: srv.Client()}
	if err := c.Redact(context.Background(), "tok", "t1", "", []string{"a"}, []string{"run:r1"}); err != nil {
		t.Fatal(err)
	}
	if path != "/internal/v1/hosts/redactions" || auth != "Bearer tok" || len(got.PackageIDs) != 1 || got.PackageIDs[0] != "a" || len(got.RunRefs) != 1 || got.RunRefs[0] != "run:r1" {
		t.Fatalf("%s %s %+v", path, auth, got)
	}
	for _, bad := range []string{`{"tenant":"t1","packages":[{"id":"a","status":"failed"}],"runRefs":[]}`, `{"results":[{"id":"a","status":"redacted"}]}`, `not json`, `{"tenant":"t1","packages":[],"runRefs":[]}`} {
		answer = bad
		if err := c.Redact(context.Background(), "tok", "t1", "", []string{"a"}, nil); err == nil {
			t.Errorf("%s is not a result to accept", bad)
		}
	}
	answer = `{"tenant":"t1","packages":[{"id":"a","status":"redacted"}],"runRefs":[{"ref":"run:r1","status":"erased","records":2,"erasureId":"e"}]}`
	if err := c.Redact(context.Background(), "tok", "t1", "", []string{"a"}, []string{"run:r1"}); err != nil {
		t.Errorf("erased: %v", err)
	}
	status = 403
	if err := c.Redact(context.Background(), "tok", "t1", "", []string{"a"}, nil); err == nil || !strings.Contains(err.Error(), "cmi-host") {
		t.Errorf("a 403 must say what is missing: %v", err)
	}
	status = 200
	answer, status = `{}`, 503
	if err := c.Redact(context.Background(), "tok", "t1", "", []string{"a"}, nil); err == nil {
		t.Error("a 503 is not an error")
	}
	if err := c.Redact(context.Background(), "tok", "t1", "", nil, nil); err != nil {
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

// idp-cmi H6: while a subject's erasure is pending, running or failed, a memory write into their scope is a 409 that says so; it is final
// (no retry), counted as its own outcome; an ordinary 409 is still the idempotent replay.
func TestRememberTreatsTheErasingSubjects409AsFinal(t *testing.T) {
	var posts atomic.Int32
	body := `{"error":{"code":"CONFLICT","message":"the subject is being erased: no memory is written into their scope"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(409)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	r := &Remember{Client: &Client{Endpoint: srv.URL, HTTP: srv.Client()}, Source: "idp-host", Sensitivity: "internal", Key: func() (string, error) { return "k", nil }, Attempts: 4, Backoff: time.Millisecond}
	x := Exchange{RunID: "r1", ThreadID: "t1", Agent: "a", Subject: "carol", Message: "q", Answer: "a", At: time.Now()}
	if outcome, err := r.Write(context.Background(), x, nil); outcome != OutcomeRefusedErasing || err != nil || posts.Load() != 1 {
		t.Fatalf("%s %v %d posts", outcome, err, posts.Load())
	}
	if o, err := r.postFact(context.Background(), nil, 4, time.Millisecond, time.Second, "k", "key", []byte(`{}`)); o != OutcomeRefusedErasing || err != nil || posts.Load() != 2 {
		t.Fatalf("fact: %s %v %d posts", o, err, posts.Load())
	}
	body = `{"error":{"code":"CONFLICT","message":"idempotency key used"}}`
	if outcome, _ := r.Write(context.Background(), x, nil); outcome != OutcomeReplayed {
		t.Fatalf("an ordinary 409 is a replay: %s", outcome)
	}
}

// The CMI's stable code for the 409 of an erasing subject is SUBJECT_ERASING; the text is only a fallback.
func TestTheErasingSubject409IsRecognisedByCodeThenByText(t *testing.T) {
	for name, body := range map[string]string{
		"code":     `{"error":{"code":"SUBJECT_ERASING","message":"x"}}`,
		"text":     `{"error":{"code":"CONFLICT","message":"the subject is being erased: no memory is written"}}`,
		"code-top": `{"code":"SUBJECT_ERASING"}`,
	} {
		if !subjectBeingErased([]byte(body)) {
			t.Errorf("%s: %s", name, body)
		}
	}
	for _, body := range []string{`{"error":{"code":"CONFLICT","message":"idempotency key reused"}}`, ``, `not json`} {
		if subjectBeingErased([]byte(body)) {
			t.Errorf("%q is an ordinary 409", body)
		}
	}
}

// The request carries the subject when there is one (the CMI unlinks the packages the HOST requested as itself under the member's scope), and the
// response's top-level tenant must be the tenant of the row: a credential of another tenant gets ids back as not_found, which is not "done".
func TestRedactSendsTheSubjectAndChecksTheEchoedTenant(t *testing.T) {
	var got map[string]any
	answer := `{"tenant":"T1","packages":[{"id":"a","status":"redacted"}],"runRefs":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := &Client{Endpoint: srv.URL, HTTP: srv.Client()}
	if err := c.Redact(context.Background(), "tok", "t1", "carol", []string{"a"}, nil); err != nil || got["subject"] != "carol" {
		t.Fatalf("%v %v", err, got)
	}
	if err := c.Redact(context.Background(), "tok", "t1", "", []string{"a"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, has := got["subject"]; has {
		t.Errorf("an empty subject must not be sent: %v", got)
	}
	answer = `{"tenant":"another","packages":[{"id":"a","status":"not_found"}],"runRefs":[]}`
	if err := c.Redact(context.Background(), "tok", "t1", "carol", []string{"a"}, nil); err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Errorf("a tenant mismatch must be an error: %v", err)
	}
	// an answer that does not name the tenant is malformed: not done
	answer = `{"packages":[{"id":"a","status":"redacted"}],"runRefs":[]}`
	if err := c.Redact(context.Background(), "tok", "t1", "carol", []string{"a"}, nil); err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Errorf("an answer without tenant must be an error: %v", err)
	}
}
