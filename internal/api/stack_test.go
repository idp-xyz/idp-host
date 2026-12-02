package api

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"idp-host/adapters/identity"
	"idp-host/internal/authorization"
	"idp-host/internal/observability"
)

// H6 review: the route pattern must reach the span name and the metric label through the REAL handler stack (tracing middleware outside, then
// the metrics, then authenticate, which hands the mux a copy of the request): not a bare mux.
func TestTheRoutePatternReachesTheSpanAndTheMetricThroughTheRealStack(t *testing.T) {
	prof := identity.Profile{Issuer: "i", Audience: "a", TenantClaim: "tenant_id", RolesClaim: "roles"}
	secret := []byte("a-development-secret-of-at-least-32-bytes")
	v, err := identity.NewDevVerifier(prof, secret)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := identity.DevToken(secret, prof, "alice", "11111111-1111-1111-1111-111111111111", []string{authorization.RoleAdmin}, time.Hour)
	m := observability.NewMetrics()
	a := &API{Auth: v, Metrics: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "t"}
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	srv := httptest.NewServer(observability.HTTPMiddleware(tp, "idp-host/test", a.Handler()))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/v1/providers", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err, resp)
	}
	resp.Body.Close()
	req2, _ := http.NewRequest("GET", srv.URL+"/v1/runs/run_SECRET-77", nil) // no token: refused before the mux
	resp2, _ := http.DefaultClient.Do(req2)
	resp2.Body.Close()
	names := []string{}
	for _, s := range exp.GetSpans() {
		names = append(names, s.Name)
	}
	if !contains(names, "GET /api/v1/providers") {
		t.Errorf("span names %v", names)
	}
	for _, n := range names {
		if strings.Contains(n, "SECRET") {
			t.Errorf("a span carries the raw path: %q", n)
		}
	}
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(rec.Body.String(), `route="GET /api/v1/providers"`) {
		t.Errorf("no route label in the metrics:\n%s", rec.Body.String())
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// H6 review: a 500 logs the route pattern, never the raw path (it carries run and thread ids).
func TestAServerErrorLogsTheRoutePatternNotThePath(t *testing.T) {
	var logs bytes.Buffer
	a := &API{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	r := httptest.NewRequest("GET", "/v1/runs/run_SECRET-1234", nil)
	r.Pattern = "GET /v1/runs/{id}"
	a.writeError(httptest.NewRecorder(), r, errors.New("boom"))
	if strings.Contains(logs.String(), "SECRET") || !strings.Contains(logs.String(), "GET /v1/runs/{id}") {
		t.Fatalf("%s", logs.String())
	}
}
