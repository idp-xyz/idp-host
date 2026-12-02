package postgres

import (
	"strings"
	"testing"
)

// H6 review: the verification looks for the subject as the JSON text of a row spells it too (quotes and backslashes escaped).
func TestVerificationNeedlesIncludeTheJSONEscapedSubject(t *testing.T) {
	got := strings.Join(verifyNeedles(`o"brien\x`, []string{"run-1"}), "|")
	for _, want := range []string{`o"brien\x`, `o\"brien\\x`, "run-1"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing from %q", want, got)
		}
	}
	if n := verifyNeedles("carol", nil); len(n) != 1 {
		t.Errorf("a plain subject has one spelling: %v", n)
	}
}
