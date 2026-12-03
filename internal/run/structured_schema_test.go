package run_test

// The schema a gateway lists for a tool's result is data from another system: the compiler must not read a file or open a connection for it
// (the default loader of jsonschema/v6 read file:// references, and the $id of a schema can make a relative one a file), and a schema whose
// validation can run away is treated as absent (ADR-0001 D128).

import (
	"context"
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
		st, why := run.ParseStructured(context.Background(), json.RawMessage(schema), raw)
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
	st, why := run.ParseStructured(context.Background(), json.RawMessage(schema), json.RawMessage(`{"citations":{"k":"x","c":{"k":"x","c":{"k":"x","c":{"k":"x","c":null}}}}}`))
	if st != nil || why != run.ReasonBadSchema {
		t.Fatalf("used (%v), reason %q", st != nil, why)
	}
	if time.Since(start) > time.Second {
		t.Fatal("slow")
	}
	if st, why := run.ParseStructured(context.Background(), json.RawMessage(`{"$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/a"}}}`), json.RawMessage(`{"citations":[]}`)); st != nil || why != run.ReasonBadSchema {
		t.Errorf("a $ref cycle: %v %q", st != nil, why)
	}
}

// Review 2 (D141): the gateway's schema is validated under the call's context, and the work it may cost is bounded
func TestAGatewayStructureIsValidatedUnderTheCallsContextAndBudget(t *testing.T) {
	// a 30-level $ref+anyOf chain with a ^a*$ leaf over 64 KiB ran past 8 s
	var defs []string
	for i := 0; i < 30; i++ {
		d := `{"type":"string","pattern":"^a*$"}`
		if i < 29 {
			d = fmt.Sprintf(`{"$ref":"#/$defs/l%d","anyOf":[{"$ref":"#/$defs/l%d"}]}`, i+1, i+1)
		}
		defs = append(defs, fmt.Sprintf(`"l%d":%s`, i, d))
	}
	schema := `{"type":"object","properties":{"citations":{"$ref":"#/$defs/l0"}},"required":["citations"],"$defs":{` + strings.Join(defs, ",") + `}}`
	structured := `{"citations":"` + strings.Repeat("a", 64<<10) + `"}`
	start := time.Now()
	st, why := run.ParseStructured(context.Background(), json.RawMessage(schema), json.RawMessage(structured))
	if st != nil || (why != run.ReasonBudget && why != run.ReasonBadSchema) || time.Since(start) > time.Second {
		t.Errorf("%v %q after %v", st != nil, why, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, why := run.ParseStructured(ctx, json.RawMessage(idpWebSearchSchema), doc(searchItem(1, "https://x.example/a", nil))); why != run.ReasonCanceled {
		t.Errorf("a cancelled context: %q", why)
	}
}
