package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// D174: the sealed column is read in one place, the run loader's. Any other file of the store that names it is a new reader, and has to be
// looked at: ListMessages, A2A, the rewrite of the history, the evaluations and the de-duplication of a run's input must not see it.
func TestOnlyTheRunLoaderReadsTheProviderStateColumn(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if !strings.Contains(line, "provider_state") {
				continue
			}
			trim := strings.TrimSpace(line)
			if strings.HasPrefix(trim, "//") {
				continue
			}
			selects := strings.Contains(strings.ToUpper(line), "SELECT") && !strings.Contains(line, "UPDATE")
			switch {
			case f == "providerstate.go" && strings.Contains(line, "SELECT message, provider_state, state_bytes"): // the run loader
			case f == "providerstate.go" && strings.Contains(line, "UPDATE thread_messages SET provider_state = NULL"): // the operator's purge
			case f == "providerstate.go" && strings.Contains(line, "WHERE tenant_id = $2 AND provider_state IS NOT NULL"): // (its WHERE)
			case f == "threads.go" && strings.Contains(line, "INSERT INTO thread_messages"): // the write
			default:
				t.Errorf("%s:%d names provider_state (select %v): %s", f, i+1, selects, trim)
			}
		}
	}
}
