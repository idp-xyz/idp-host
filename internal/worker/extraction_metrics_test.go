package worker

import (
	"strings"
	"testing"
	"time"

	"idp-host/internal/model"
	"idp-host/internal/observability"
)

// D346: the model calls of the fact extraction have three series of their own, and none of those of the runs' model calls.
func TestExtractionCallsAreCounted(t *testing.T) {
	reg := observability.NewMetrics()
	m := NewMetrics(reg)
	m.ExtractionCall("answered", 40*time.Millisecond, model.Usage{PromptTokens: 912, CompletionTokens: 262, ReasoningTokens: 137})
	m.ExtractionCall("answered", 40*time.Millisecond, model.Usage{PromptTokens: 88, CompletionTokens: 38})
	m.ExtractionCall("error", 20*time.Second, model.Usage{})
	var b strings.Builder
	reg.Write(&b)
	out := b.String()
	for _, want := range []string{
		`idp_host_extraction_calls_total{outcome="answered"} 2`, `idp_host_extraction_calls_total{outcome="error"} 1`,
		`idp_host_extraction_tokens_total{kind="prompt"} 1000`, `idp_host_extraction_tokens_total{kind="completion"} 300`, `idp_host_extraction_tokens_total{kind="reasoning"} 137`,
		`idp_host_extraction_seconds_bucket{le="0.025"} 0`, `idp_host_extraction_seconds_bucket{le="0.05"} 2`, `idp_host_extraction_seconds_bucket{le="30"} 3`, "idp_host_extraction_seconds_count 3",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "idp_host_model_") {
			t.Errorf("an extraction is counted as a model call of a run: %s", line)
		}
	}
	// a kind the provider did not report has no series, not a zero one
	reg = observability.NewMetrics()
	NewMetrics(reg).ExtractionCall("error", time.Second, model.Usage{})
	b.Reset()
	reg.Write(&b)
	if strings.Contains(b.String(), "idp_host_extraction_tokens_total{") {
		t.Errorf("tokens nobody reported:\n%s", b.String())
	}
}
