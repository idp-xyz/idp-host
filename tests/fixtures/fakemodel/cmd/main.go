// Command fakemodel serves the deterministic model double on a TCP address, for the compose
// end-to-end topology (the HOST container reaches it through host.docker.internal).
//
//	IDP_FAKEMODEL_LISTEN   default 0.0.0.0:18080
//	FAKEMODEL_DEEPSEEK=1   DeepSeek mode: strict reasoning_content rules, /chat/completions without /v1, models deepseek-flash and deepseek-v4-pro
//	FAKEMODEL_DEEPSEEK_LENIENT=1   with it, the 400s of the strict rules are off
package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"idp-host/tests/fixtures/fakemodel"
)

func main() {
	addr := os.Getenv("IDP_FAKEMODEL_LISTEN")
	if addr == "" {
		addr = "0.0.0.0:18080"
	}
	srv := &http.Server{Addr: addr, Handler: fakemodel.FromEnv(os.Getenv).Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Printf("fakemodel (TEST DOUBLE) listening on %s", addr)
	log.Fatal(srv.ListenAndServe())
}
