package worker

import (
	"strings"
	"testing"

	"idp-host/internal/observability"
)

// D268: the events of file delivery are counted by name, and a reason is a label that the HOST wrote (never a word of a file).
func TestDeliveryEventsAreCounted(t *testing.T) {
	reg := observability.NewMetrics()
	m := NewMetrics(reg)
	m.DeliveryEvent("tool_dropped", "")
	m.DeliveryEvent("unchecked", "") // no such event any more (D288): counted nowhere
	m.DeliveryEvent("mismatch", "")
	m.DeliveryEvent("withheld", "member_text_blocked")
	m.DeliveryEvent("withheld", "active_content")
	m.DeliveryEvent("withheld", "J2BLOCK secret") // not a reason of the table: counted as other, and the text is not a label
	var b strings.Builder
	reg.Write(&b)
	out := b.String()
	for _, want := range []string{
		"idp_host_delivery_tool_dropped_total 1", "idp_host_delivery_mismatch_total 1",
		`idp_host_file_withheld_total{reason="member_text_blocked"} 1`, `idp_host_file_withheld_total{reason="active_content"} 1`, `idp_host_file_withheld_total{reason="other"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "idp_host_delivery_unchecked_total") {
		t.Error("the counter of unchecked deliveries is back: there is no such delivery (D288)")
	}
	if strings.Contains(out, "J2BLOCK") {
		t.Error("a text that is not a reason became a label")
	}
}
