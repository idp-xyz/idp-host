package config

import (
	"strings"
	"testing"
	"time"
)

// D268: the delivery service of a gateway is configured by the operator and checked when the file is loaded.
func TestDeliveriesAreReadAndValidatedAtLoad(t *testing.T) {
	gw := func(deliveries string) string {
		return "gateways:\n  - name: platform\n    endpoint: \"https://gw/mcp\"\n    auth: {mode: static, apiKey: k}\n" + deliveries
	}
	good := `    deliveries:
      - stage: [sandbox__sandbox_export_file, sandbox__document_export]
        commit: sandbox__sandbox_delivery_commit
        discard: sandbox__sandbox_delivery_discard
`
	f, err := load(t, gw(good))
	if err != nil || len(f.Gateways[0].Deliveries) != 1 || f.Gateways[0].Deliveries[0].Commit != "sandbox__sandbox_delivery_commit" || len(f.Gateways[0].Deliveries[0].Stage) != 2 {
		t.Fatalf("%+v %v", f, err)
	}
	if f, err = load(t, gw("")); err != nil || f.Gateways[0].Deliveries != nil {
		t.Fatalf("optional: %v", err)
	}
	for name, bad := range map[string]string{
		"another prefix for the commit tool":  strings.Replace(good, "sandbox__sandbox_delivery_commit", "other__sandbox_delivery_commit", 1),
		"another prefix for the discard tool": strings.Replace(good, "sandbox__sandbox_delivery_discard", "other__sandbox_delivery_discard", 1),
		"another prefix for a stage tool":     strings.Replace(good, "sandbox__document_export", "other__document_export", 1),
		"a name twice":                        strings.Replace(good, "sandbox__document_export", "sandbox__sandbox_export_file", 1),
		"the commit tool is also a stage":     strings.Replace(good, "sandbox__document_export", "sandbox__sandbox_delivery_commit", 1),
		"no stage tool":                       "    deliveries:\n      - stage: []\n        commit: sandbox__c\n        discard: sandbox__d\n",
		"no commit tool":                      strings.Replace(good, "commit: sandbox__sandbox_delivery_commit", "commit: \"\"", 1),
		"no discard tool":                     strings.Replace(good, "discard: sandbox__sandbox_delivery_discard", "discard: \"\"", 1),
		"no prefix":                           strings.ReplaceAll(good, "sandbox__", ""),
		"commit and discard the same":         strings.Replace(good, "sandbox__sandbox_delivery_discard", "sandbox__sandbox_delivery_commit", 1),
	} {
		if _, err := load(t, gw(bad)); err == nil || !strings.Contains(err.Error(), "gateway platform") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := load(t, gw(strings.Replace(good, "commit:", "comit:", 1))); err == nil {
		t.Error("a misspelt key was accepted")
	}
	// a name that two entries both list
	two := good + `      - stage: [sandbox__document_export]
        commit: sandbox__x_commit
        discard: sandbox__x_discard
`
	if _, err := load(t, gw(two)); err == nil {
		t.Error("a tool in two entries was accepted")
	}
}

// D268: one staging call may take 50 seconds, so a HOST that delivers in two stages does not start with a tool timeout under 55.
func TestToolTimeoutOfAGatewayWithDeliveriesIsAtLeast55Seconds(t *testing.T) {
	deliveries := `gateways:
  - name: platform
    endpoint: "https://gw/mcp"
    auth: {mode: static, apiKey: k}
    deliveries:
      - stage: [sandbox__sandbox_export_file]
        commit: sandbox__sandbox_delivery_commit
        discard: sandbox__sandbox_delivery_discard
`
	for _, c := range []struct {
		line string
		ok   bool
		want time.Duration
	}{{"", true, 0}, {"toolTimeoutSeconds: 55\n", true, 55 * time.Second}, {"toolTimeoutSeconds: 120\n", true, 2 * time.Minute}, {"toolTimeoutSeconds: 54\n", false, 0}, {"toolTimeoutSeconds: 30\n", false, 0}, {"toolTimeoutSeconds: -1\n", false, 0}} {
		f, err := load(t, c.line+deliveries)
		if (err == nil) != c.ok || (err == nil && f.ToolTimeout() != c.want) {
			t.Errorf("%q: %v %v", c.line, f, err)
		}
	}
	// without deliveries the timeout is the old one's business: any positive value
	plain := "gateways:\n  - name: web\n    endpoint: \"https://gw/mcp\"\n    auth: {mode: static, apiKey: k}\n"
	if f, err := load(t, "toolTimeoutSeconds: 30\n"+plain); err != nil || f.ToolTimeout() != 30*time.Second {
		t.Errorf("%v", err)
	}
}
