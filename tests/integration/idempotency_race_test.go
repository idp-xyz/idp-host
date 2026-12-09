package integration

import (
	"fmt"
	"sync"
	"testing"

	"idp-host/internal/agent"
)

// Twenty identical requests at once (the same Idempotency-Key) are one run: every answer is 202 or 200 with the same run id, none is a 5xx and none hangs.
// This is the subtest "concurrent-identical-requests" of TestHostEndToEnd on a thread of its own, so that it can be repeated and run in parallel.
func TestConcurrentIdenticalRequestsAreOneRunAndNoneAFailure(t *testing.T) {
	e := newEnv(t)
	e.publish("assistant", definition("edge", []string{"sum", "echo"}, map[string]string{"echo": agent.ConfirmConfirm}))
	var wg sync.WaitGroup
	type answer struct {
		status int
		id     string
		body   map[string]any
	}
	answers := make(chan answer, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, out := e.call("POST", "/v1/agents/assistant/runs", "carol", runBody("thr-race", "race"), "Idempotency-Key", "race")
			id, _ := out["runId"].(string)
			answers <- answer{st, id, out}
		}()
	}
	wg.Wait()
	close(answers)
	distinct := map[string]bool{}
	for a := range answers {
		if a.status != 202 && a.status != 200 {
			t.Errorf("status %d: %v", a.status, a.body)
			continue
		}
		distinct[a.id] = true
	}
	if len(distinct) != 1 {
		t.Fatalf("%s", fmt.Sprint(distinct))
	}
	e.drive()
}
