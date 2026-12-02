package postgres

import (
	"strings"
	"testing"
)

// The reserved-subject rule, with the vectors shared by the four components.
func TestReservedSubjectVectors(t *testing.T) {
	for name, s := range map[string]string{
		"empty": "", "blank": "  ", "none": "(none)", "marker": "[erased]", "erased prefix": "erased-1", "Erased prefix": "Erased-1", "DELETED prefix": "DELETED-x",
		"NUL": "a\x00b", "newline": "a\nb", "C1 control": "a\u0085b", "DEL": "a\x7fb", "invalid UTF-8": "\xff", "513 runes": strings.Repeat("é", 513),
		"unicode blank": "  ",
	} {
		if reservedSubject(s) == "" {
			t.Errorf("%s (%q) must be refused", name, s)
		}
	}
	for name, s := range map[string]string{
		"512 runes": strings.Repeat("é", 512), "erased": "erased", "inner erased": "alice-erased-1", "ops": "ops", "uuid": "0f9a6c2e-5a3b-4f0e-9a52-2f6f7f0a1c11",
		"None in caps differs": "(NONE)", "Marker in caps differs": "[ERASED]",
	} {
		if why := reservedSubject(s); why != "" {
			t.Errorf("%s (%q) is accepted, got %q", name, s, why)
		}
	}
}
