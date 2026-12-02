package credential

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// H6 (design 5.3, M10): a subject's refresh token is revoked at the authorization server (RFC 7009), with the client's own credentials.
func TestRevokeSendsTheRefreshTokenToTheRevocationEndpoint(t *testing.T) {
	var path string
	var form map[string]string
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		path = r.URL.Path
		form = map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	e := &Exchanger{TokenEndpoint: srv.URL + "/realms/x/protocol/openid-connect/token", ClientID: "idp-host", ClientSecret: "s", HTTP: srv.Client()}
	if err := e.Revoke(context.Background(), "rt-1"); err != nil {
		t.Fatal(err)
	}
	if path != "/realms/x/protocol/openid-connect/revoke" || form["token"] != "rt-1" || form["token_type_hint"] != "refresh_token" || form["client_id"] != "idp-host" || form["client_secret"] != "s" {
		t.Fatalf("%s %v", path, form)
	}
	e.RevocationEndpoint = srv.URL + "/custom"
	if err := e.Revoke(context.Background(), "rt-2"); err != nil || path != "/custom" {
		t.Fatalf("%v %s", err, path)
	}
	for _, st := range []int{500, 503, 429, 401} {
		status = st
		if err := e.Revoke(context.Background(), "rt-3"); err == nil || strings.Contains(err.Error(), "rt-3") {
			t.Errorf("status %d: %v", st, err)
		}
	}
	if err := (&Exchanger{TokenEndpoint: "http://x/oauth", HTTP: srv.Client()}).Revoke(context.Background(), "t"); err == nil {
		t.Error("no revocation endpoint can be derived, yet there was no error")
	}
	if err := e.Revoke(context.Background(), ""); err != nil {
		t.Errorf("an empty token is nothing to revoke: %v", err)
	}
}
