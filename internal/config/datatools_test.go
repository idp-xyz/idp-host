package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The data tools are named one by one (ADR-0001 D300): a pattern would let a release's author widen what the operator allowed.
func TestDataToolsAreExactNamesReadAtLoad(t *testing.T) {
	load := func(list string) (*File, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		body := "providers:\n  - name: p\n    kind: openai\n    baseUrl: http://127.0.0.1:1/v1\ngateways:\n  - name: edge\n    endpoint: http://127.0.0.1:1/mcp\n    auth: {mode: static, apiKey: k}\n    dataTools: " + list + "\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	f, err := load("[fin__shipment_profit, fin__other]")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Gateways[0].DataTools; len(got) != 2 || got[0] != "fin__shipment_profit" {
		t.Errorf("%v", got)
	}
	for _, bad := range []string{`["*"]`, `["fin__*"]`, `["fin__?"]`, `["fin__[ab]"]`, `[""]`, `["a b"]`, `[fin__a, fin__a]`} {
		if _, err := load(bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
