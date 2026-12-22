package credential

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// One caller's slow mint does not hold another past the end of its own context (D329).
func TestTheWaitForTheServiceTokenEndsWithTheContext(t *testing.T) {
	in, let := make(chan struct{}, 1), make(chan struct{})
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		in <- struct{}{}
		<-let
		_, _ = w.Write([]byte(`{"access_token":"x","expires_in":300}`))
	}))
	defer idp.Close()
	s := &Service{Exchanger: &Exchanger{TokenEndpoint: idp.URL, HTTP: idp.Client()}}
	first := make(chan error, 1)
	go func() { _, err := s.Token(context.Background()); first <- err }()
	<-in
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { _, err := s.Token(ctx); second <- err }()
	select {
	case err := <-second:
		if err == nil {
			t.Error("want the context's error")
		}
		close(let)
	case <-time.After(2 * time.Second):
		t.Error("the wait did not end with the context")
		close(let)
		<-second
	}
	if err := <-first; err != nil {
		t.Error(err)
	}
	if tok, err := s.Token(context.Background()); err != nil || tok != "x" {
		t.Errorf("%q %v", tok, err)
	}
}
