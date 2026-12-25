package harness

import (
	"sync"
	"testing"
)

// D430: the runs of a worker share its harness, and the first ones may start together. Without the race detector this proves nothing (make test has it).
func TestTheDefaultsAreSetOnceForRunsThatStartTogether(t *testing.T) {
	h := &Harness{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			h.defaults()
			if h.Now == nil || h.Router == nil || h.ToolTimeout == 0 {
				t.Error("a run goes on without the defaults")
			}
		})
	}
	wg.Wait()
}
