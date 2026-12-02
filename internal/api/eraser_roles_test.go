package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/identity"
	"idp-host/internal/authorization"
)

// H6 (design 3, 10): the eraser role erases and reads nothing else. A token that holds only host-eraser gets 403 on every route of the router
// except the open ones and the erasure routes, so that a new route without a role check fails here. The route list is read from the router's
// source, as TestOpenAPIMatchesRouter does.
func TestAnEraserOnlyTokenIsRefusedOnEveryRouteExceptTheErasureOnes(t *testing.T) {
	re := regexp.MustCompile(`mux\.Handle(?:Func)?\("([A-Z]+) (/[^"]*)"`)
	var routes [][2]string
	for _, file := range []string{"api.go", "a2a.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			routes = append(routes, [2]string{m[1], m[2]})
		}
	}
	if len(routes) < 40 {
		t.Fatalf("only %d routes found", len(routes))
	}
	prof := identity.Profile{Issuer: "i", Audience: "a", TenantClaim: "tenant_id", RolesClaim: "roles"}
	secret := []byte("a-development-secret-of-at-least-32-bytes")
	v, err := identity.NewDevVerifier(prof, secret)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := identity.DevToken(secret, prof, "eve", "11111111-1111-1111-1111-111111111111", []string{authorization.RoleEraser}, time.Hour)
	a := &API{Auth: v, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "t"} // no store: a refused request never reaches it
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	open := map[string]bool{"/healthz": true, "/readyz": true, "/version": true}
	checked := 0
	for _, r := range routes {
		method, pattern := r[0], r[1]
		path := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(pattern, "x")
		if open[pattern] || strings.HasPrefix(pattern, "/api/v1/erasures") {
			continue
		}
		var body io.Reader
		if method != "GET" && method != "DELETE" {
			body = strings.NewReader(`{}`)
		}
		req, _ := http.NewRequest(method, srv.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("%s %s: an eraser-only token got %d, want 403", method, pattern, resp.StatusCode)
		}
		checked++
	}
	if checked < 35 {
		t.Fatalf("only %d routes were checked", checked)
	}
}
