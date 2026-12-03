package run_test

// The schema a gateway lists for a tool's result is data from another system: the compiler must not read a file or open a connection for it
// (the default loader of jsonschema/v6 read file:// references, and the $id of a schema can make a relative one a file), and a schema whose
// validation can run away is treated as absent (ADR-0001 D128).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/internal/run"
)

func TestAGatewaySchemaThatReferencesAFileOrAnAddressIsTreatedAsAbsent(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(secret, []byte(`{"const":"read-from-disk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); _, _ = w.Write([]byte(`{"type":"array"}`)) }))
	defer srv.Close()
	for name, schema := range map[string]string{
		"file ref":      `{"type":"object","properties":{"citations":{"$ref":"file://` + secret + `"}}}`,
		"file $id base": `{"$id":"file://` + dir + `/","type":"object","properties":{"citations":{"$ref":"secret.json"}}}`,
		"file $schema":  `{"$schema":"file://` + secret + `","type":"object"}`,
		"http ref":      `{"type":"object","properties":{"citations":{"$ref":"` + srv.URL + `/a.json"}}}`,
	} {
		raw := json.RawMessage(`{"citations":[]}`)
		st, why := run.ParseStructured(json.RawMessage(schema), raw)
		if st != nil || why != run.ReasonBadSchema {
			t.Errorf("%s: used (%v), reason %q", name, st != nil, why)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests reached the server", hits.Load())
	}
}

func TestAGatewaySchemaThatCouldRunAwayIsTreatedAsAbsent(t *testing.T) {
	var br []string
	for i := 0; i < 3; i++ {
		br = append(br, fmt.Sprintf(`{"type":"object","properties":{"k":{"const":%d},"c":{"$ref":"#/$defs/n"}},"required":["k","c"],"additionalProperties":false}`, i))
	}
	schema := `{"type":"object","properties":{"citations":{"$ref":"#/$defs/n"}},"required":["citations"],"$defs":{"n":{"anyOf":[{"type":"null"},` + strings.Join(br, ",") + `]}}}`
	start := time.Now()
	st, why := run.ParseStructured(json.RawMessage(schema), json.RawMessage(`{"citations":{"k":"x","c":{"k":"x","c":{"k":"x","c":{"k":"x","c":null}}}}}`))
	if st != nil || why != run.ReasonBadSchema {
		t.Fatalf("used (%v), reason %q", st != nil, why)
	}
	if time.Since(start) > time.Second {
		t.Fatal("slow")
	}
	if st, why := run.ParseStructured(json.RawMessage(`{"$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/a"}}}`), json.RawMessage(`{"citations":[]}`)); st != nil || why != run.ReasonBadSchema {
		t.Errorf("a $ref cycle: %v %q", st != nil, why)
	}
}
