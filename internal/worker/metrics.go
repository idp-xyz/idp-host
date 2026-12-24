package worker

import (
	"strconv"
	"time"

	"idp-host/internal/model"
	"idp-host/internal/observability"
)

// Metrics implements harness.Metrics on the Prometheus registry. Labels carry providers, models,
// gateways and outcomes only - never subjects, prompts or arguments (ADR-0001 D12).
type Metrics struct {
	steps       *observability.CounterVec
	modelSec    *observability.HistogramVec
	tokens      *observability.CounterVec
	tools       *observability.CounterVec
	toolSec     *observability.HistogramVec
	runs        *observability.CounterVec
	guards      *observability.CounterVec
	Claims      *observability.CounterVec
	memory      *observability.CounterVec
	extractions *observability.CounterVec // D346
	extractTok  *observability.CounterVec
	extractSec  *observability.HistogramVec
	interrupted *observability.CounterVec // D47
	authNeeded  *observability.CounterVec // D61
	// the events of file delivery (D268)
	delDropped  *observability.CounterVec
	delMismatch *observability.CounterVec
	withheld    *observability.CounterVec
	// the data-flow rule (D354)
	flowRead    *observability.CounterVec
	flowRefused *observability.CounterVec
	messages    *observability.CounterVec // D405
}

// NewMetrics registers the worker's instruments.
func NewMetrics(m *observability.Metrics) *Metrics {
	return &Metrics{
		steps:       m.Counter("idp_host_model_steps_total", "Model calls by provider, model and outcome.", "provider", "model", "outcome"),
		modelSec:    m.Histogram("idp_host_model_seconds", "Model call latency by provider.", observability.DurationBuckets, "provider"),
		tokens:      m.Counter("idp_host_model_tokens_total", "Tokens by provider, model and kind (prompt, completion).", "provider", "model", "kind"),
		tools:       m.Counter("idp_host_tool_calls_total", "Tool calls by gateway and outcome.", "gateway", "outcome"),
		toolSec:     m.Histogram("idp_host_tool_seconds", "Tool call latency by gateway.", observability.DurationBuckets, "gateway"),
		runs:        m.Counter("idp_host_runs_finished_total", "Run turns by resulting status.", "status"),
		guards:      m.Counter("idp_host_guard_events_total", "Content guard decisions by kind (input, output) and outcome.", "kind", "outcome"),
		Claims:      m.Counter("idp_host_claims_total", "Claims by result (served, fenced).", "result"),
		authNeeded:  m.Counter("idp_host_authorization_required_total", "Tool calls that answered that the member has not authorized the third-party service (D61)."),
		interrupted: m.Counter("idp_host_tool_interruptions_total", "Tool calls found cut short (D47) by whether they were sent again (resent) and why (worker_stopped, deadline, canceled).", "resent", "reason"),
		delDropped:  m.Counter("idp_host_delivery_tool_dropped_total", "Delivering tools that were not offered because they are not a staging tool of a delivery service that is ready in the tool list (D268, D288)."),
		delMismatch: m.Counter("idp_host_delivery_mismatch_total", "Commits whose delivered file is not the stage that was committed (D268): an alarm."),
		withheld:    m.Counter("idp_host_file_withheld_total", "Files that were not delivered, by reason (D268).", "reason"),
		flowRead: m.Counter("idp_host_internal_data_read_total", "Runs offered a guarded tool that began to count as having read internal data, by why (D354): at their creation (attachments, context, context_refresh, execution_ref, a2a, "+
			"caller_messages, earlier_run, parent_run, not_recorded) or by a call (tool_call).", "reason"),
		flowRefused: m.Counter("idp_host_internal_data_refused_total", "Tool calls the data-flow rule refused (D354): a guarded tool after internal data (internal_data_read), one more address that only the model or an internal result had (address_limit).", "reason"),
		messages:    m.RunMessages(),
		memory:      m.Counter("idp_host_memory_writes_total", "Memory written to the CMI after completed runs, by outcome: of a record (written, replayed), of a fact (fact_created, fact_updated, fact_unchanged, fact_stale), of the extraction of facts (no_facts, extract_failed, extract_truncated: the output limit cut the model's answer), of either (rejected, failed, auth_failed, no_credential, refused_erasing, skipped_erased).", "outcome"),
		extractions: m.Counter("idp_host_extraction_calls_total", "Model calls of the fact extraction, by whether the provider answered (answered: idp_host_memory_writes_total says what became of the answer) or the call failed (error, a timeout included). They are in no idp_host_model_* series and are not charged to the tenant's token budget.", "outcome"),
		extractTok:  m.Counter("idp_host_extraction_tokens_total", "Tokens of the fact extraction's model calls as the provider reported them, by kind (prompt, completion, reasoning: the part of completion spent thinking). A call that failed or was cut by its deadline reports none.", "kind"),
		extractSec:  m.Histogram("idp_host_extraction_seconds", "Latency of the fact extraction's model calls, failed ones included.", observability.DurationBuckets),
	}
}

// StepFinished implements harness.Metrics.
func (m *Metrics) StepFinished(provider, mdl, outcome string, latency time.Duration, usage model.Usage) {
	m.steps.Inc(provider, mdl, outcome)
	m.modelSec.Observe(latency.Seconds(), provider)
	if usage.PromptTokens > 0 {
		m.tokens.Add(float64(usage.PromptTokens), provider, mdl, "prompt")
	}
	if usage.CompletionTokens > 0 {
		m.tokens.Add(float64(usage.CompletionTokens), provider, mdl, "completion")
	}
}

// ToolCall implements harness.Metrics.
func (m *Metrics) ToolCall(gateway, outcome string, latency time.Duration) {
	m.tools.Inc(gateway, outcome)
	m.toolSec.Observe(latency.Seconds(), gateway)
}

// RunFinished implements harness.Metrics.
func (m *Metrics) RunFinished(status string) { m.runs.Inc(status) }

// Guard implements harness.Metrics.
func (m *Metrics) Guard(kind, outcome string) { m.guards.Inc(kind, outcome) }

// ToolInterrupted implements the harness's interruptionMetrics (D47).
func (m *Metrics) ToolInterrupted(resent bool, reason string) {
	m.interrupted.Inc(strconv.FormatBool(resent), reason)
}

// MemoryWrite counts one remember attempt by outcome (ADR-0001 D33).
func (m *Metrics) MemoryWrite(outcome string) { m.memory.Inc(outcome) }

// ExtractionCall implements the harness's extractionMetrics (D346).
func (m *Metrics) ExtractionCall(outcome string, latency time.Duration, usage model.Usage) {
	m.extractions.Inc(outcome)
	m.extractSec.Observe(latency.Seconds())
	for _, t := range []struct {
		kind string
		n    int
	}{{"prompt", usage.PromptTokens}, {"completion", usage.CompletionTokens}, {"reasoning", usage.ReasoningTokens}} {
		if t.n > 0 {
			m.extractTok.Add(float64(t.n), t.kind)
		}
	}
}

// AuthorizationRequired implements the harness's authorizationMetrics (D61).
func (m *Metrics) AuthorizationRequired() { m.authNeeded.Inc() }

// InternalDataRead and InternalDataRefused implement the harness's dataFlowMetrics (D354).
func (m *Metrics) InternalDataRead(reason string) { m.flowRead.Inc(reason) }

// InternalDataRefused counts a call the rule refused.
func (m *Metrics) InternalDataRefused(reason string) { m.flowRefused.Inc(reason) }

// RunMessageDelivered implements the harness's messageMetrics (D405).
func (m *Metrics) RunMessageDelivered() { m.messages.Inc("delivered") }

// withheldReasons are the reasons of idp.host/file.withheld, the words the HOST wrote; anything else is counted as "other".
var withheldReasons = map[string]bool{"active_content": true, "unreadable": true, "encrypted": true, "not_allowed": true, "too_large": true, "check_oom": true, "check_timeout": true,
	"check_failed": true, "member_text_blocked": true, "stage_gone": true, "busy": true, "capacity": true, "rate_limited": true, "stage_malformed": true, "stage_mismatch": true,
	"no_delivery": true, "delivery_unavailable": true, "commit_refused": true, "commit_failed": true, "delivery_unknown": true}

// DeliveryEvent implements the harness's deliveryMetrics (D268).
func (m *Metrics) DeliveryEvent(kind, detail string) {
	switch kind {
	case "tool_dropped":
		m.delDropped.Inc()
	case "mismatch":
		m.delMismatch.Inc()
	case "withheld":
		if !withheldReasons[detail] {
			detail = "other"
		}
		m.withheld.Inc(detail)
	}
}
