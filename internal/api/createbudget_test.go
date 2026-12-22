package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/internal/credential"
)

// The wait for the HOST's own actor token ends with the caller's context: a creation that is cancelled or out of time does not stay behind another
// one's slow exchange, and asks for nothing (D329).
func TestTheWaitForTheActorTokenEndsWithTheContext(t *testing.T) {
	var asked atomic.Int32
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"x","expires_in":300}`))
	}))
	defer idp.Close()
	a := &API{actorMu: make(chan struct{}, 1)}
	auth := GatewayAuth{ActorToken: true, Exchanger: &credential.Exchanger{TokenEndpoint: idp.URL, HTTP: idp.Client()}}
	a.actorMu <- struct{}{} // another creation is getting the token
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got := make(chan error, 1)
	go func() {
		_, err := a.delegate(ctx, auth, "subject")
		got <- err
	}()
	select {
	case err := <-got:
		if err == nil || asked.Load() != 0 {
			t.Errorf("err %v, %d requests", err, asked.Load())
		}
	case <-time.After(2 * time.Second):
		t.Error("the wait did not end with the context")
		<-a.actorMu
		<-got
		return
	}
	<-a.actorMu
	if tok, err := a.delegate(context.Background(), auth, "subject"); err != nil || tok.AccessToken != "x" {
		t.Errorf("after the turn is free again: %v %v", tok, err)
	}
}
