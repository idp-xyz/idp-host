package main

import (
	"strings"
	"testing"
	"time"
)

func TestTheCreateBudgetIsRefusedAtStartWhenItIsNoTimeLimit(t *testing.T) {
	const name = "IDP_HOST_CREATE_BUDGET"
	for v, want := range map[string]time.Duration{"": 20 * time.Second, "12s": 12 * time.Second, "0": 0, "0s": 0, "-5s": 0, "20": 0, "soon": 0} {
		t.Setenv(name, v)
		got, err := positiveDuration(name, 20*time.Second)
		if got != want || (want == 0) != (err != nil) || err != nil && !strings.Contains(err.Error(), name) {
			t.Errorf("%q: %v %v", v, got, err)
		}
	}
}
