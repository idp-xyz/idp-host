package config

import (
	"strings"
	"testing"
)

func TestTheOwnersShareIsAPercentageAndTheEnvironmentWins(t *testing.T) {
	for _, c := range []struct {
		yaml, env string
		want      int
		refused   string
	}{
		{"providers: []\n", "", 0, ""},
		{"runs: {ownerShare: 60}\n", "", 60, ""},
		{"runs: {ownerShare: 60}\n", "25", 25, ""},
		{"runs: {ownerShare: 60}\n", "0", 0, ""},
		{"providers: []\n", "100", 100, ""},
		{"providers: []\n", "101", 0, "within [0, 100]"},
		{"providers: []\n", "-1", 0, "within [0, 100]"},
		{"providers: []\n", "60%", 0, "whole number"},
		{"runs: {ownerShare: 101}\n", "", 0, "within [0, 100]"},
		{"runs: {ownerShare: -5}\n", "", 0, "within [0, 100]"},
		{"runs: {ownerShareExempt: [x]}\n", "", 0, "not found"}, // there is no list of exemptions
	} {
		f, err := load(t, c.yaml)
		got := 0
		if err == nil {
			got, err = f.OwnerRunShare(c.env)
		}
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%q with %q: %v, want %q", c.yaml, c.env, err, c.refused)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q with %q: %d %v, want %d", c.yaml, c.env, got, err, c.want)
		}
	}
}
