package readcount

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestItCountsWhatTheClientReadsAndNotWhatTheServerWrote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", 100000))
	}))
	defer srv.Close()
	hc := &http.Client{}
	n := Wrap(hc)
	resp, err := hc.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, resp.Body, 1000); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := n.Load(); got != 1000 {
		t.Fatalf("%d", got)
	}
}
