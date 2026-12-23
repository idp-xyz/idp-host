package live

// The entry of kind openai-responses (ADR-0001 D331): a few small requests to the real API. Skipped unless both are given:
//
//	IDP_LIVE_RESPONSES_URL    base URL (https://api.openai.com/v1, or what forwards to it: the HOST's client uses no proxy)
//	IDP_LIVE_RESPONSES_MODEL  a model that thinks (gpt-5.5)
//	IDP_LIVE_RESPONSES_KEY    its key

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agui"
	"idp-host/internal/model"
)

func TestLiveResponses(t *testing.T) {
	base, mdl := os.Getenv("IDP_LIVE_RESPONSES_URL"), os.Getenv("IDP_LIVE_RESPONSES_MODEL")
	if base == "" || mdl == "" {
		t.Skip("IDP_LIVE_RESPONSES_URL and IDP_LIVE_RESPONSES_MODEL not set")
	}
	hc, _ := model.NewHTTPClient(2*time.Minute, "")
	settings := model.ResponsesSettings(model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONObject}})
	p, err := openairesponses.New(openairesponses.Config{Name: "live-responses", BaseURL: base, APIKey: os.Getenv("IDP_LIVE_RESPONSES_KEY"), HTTP: hc, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	temp := 0.0

	// a tool round trip while the model thinks: the temperature is left out, the reasoning goes back, a note of the HOST's is last (V16)
	question := agui.Message{ID: "u1", Role: agui.RoleUser, Content: "A riddle first: which is heavier, a parcel of 12.5 kg or one of 0.75 kg, and by how much together? Work it out, then confirm the sum of the two with the tool, and answer in one short sentence."}
	req := model.Request{Model: mdl, Instructions: "Use the tool for arithmetic.", Effort: model.EffortHigh, Temperature: &temp, MaxOutputTokens: 4000, Tools: []model.ToolSpec{sumTool}, Messages: []agui.Message{question}}
	one, err := p.Complete(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if one.StopReason != model.StopToolCalls || len(one.Message.ToolCalls) != 1 || one.Message.ToolCalls[0].Function.Name != "sum_weights" {
		t.Fatalf("expected a tool call: %+v", one.Message)
	}
	t.Logf("step 1: %d reasoning items, usage %+v", len(one.ReasoningItems), one.Usage)
	if one.Usage.ReasoningTokens > 0 && len(one.ReasoningItems) == 0 {
		t.Error("the model thought and gave no item to give back")
	}
	req.Messages = []agui.Message{question, one.Message, {ID: "t1", Role: agui.RoleTool, ToolCallID: one.Message.ToolCalls[0].ID, Content: `{"total_kg": 13.25}`},
		{ID: "budget", Role: agui.RoleDeveloper, Content: "Budget: 9 of 12 steps remain."}}
	req.ReasoningItems = map[string][]json.RawMessage{one.Message.ID: one.ReasoningItems}
	var deltas strings.Builder
	two, err := p.Complete(ctx, req, func(d model.Delta) { deltas.WriteString(d.Text) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(two.Message.Content, "13.25") || two.StopReason != model.StopEnd || deltas.String() != two.Message.Content {
		t.Fatalf("final answer %q (streamed %q) stop %s", two.Message.Content, deltas.String(), two.StopReason)
	}
	t.Logf("step 2: usage %+v", two.Usage)

	// a JSON object, thinking off, with a temperature
	js, err := p.Complete(ctx, model.Request{Model: mdl, Effort: model.EffortOff, Temperature: &temp, MaxOutputTokens: 200, Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "What is the capital of Japan?"}},
		Output: &model.StructuredRequest{Name: "capital", Schema: json.RawMessage(`{"type":"object","properties":{"capital":{"type":"string"}},"required":["capital"],"additionalProperties":false}`)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Capital string `json:"capital"`
	}
	if json.Unmarshal([]byte(js.Message.Content), &v) != nil || !strings.Contains(v.Capital, "Tokyo") {
		t.Errorf("%q", js.Message.Content)
	}
}
