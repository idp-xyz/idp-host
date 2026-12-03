package anthropic

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
)

// D126, D129: the operator's effort fragment is merged into the request (what it contains is the operator's word), the parameters that go with it
// are dropped, and a structured answer is asked for in the prompt only: the native modes are not used yet.
func TestGoldenEffortFragmentAndStructuredPrompt(t *testing.T) {
	fake := fakemodel.New()
	cap := &capture{next: fake.Handler()}
	srv := httptest.NewServer(cap)
	defer srv.Close()
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	var frag map[string]any
	_ = json.Unmarshal([]byte(`{"thinking":{"type":"enabled","budget_tokens":1024}}`), &frag)
	settings := model.ProviderSettings{Models: []model.ModelSettings{{Match: "fake-*", DropParams: []string{"temperature"}, Effort: map[string]map[string]any{"low": frag}}},
		Structured: model.StructuredPolicy{Mode: model.StructuredJSONSchema}} // the native mode is not implemented: this adapter ignores it
	p, err := New(Config{Name: "fake", BaseURL: srv.URL, HTTP: hc, APIKey: "k", Settings: settings, NewMessageID: func() string { return "msg_1" }})
	if err != nil {
		t.Fatal(err)
	}
	temp := 0.3
	resp, err := p.Complete(context.Background(), model.Request{Model: "fake-1", Instructions: "be brief", Effort: model.EffortLow, Temperature: &temp, MaxOutputTokens: 2000,
		Output:   &model.StructuredRequest{Name: "answer", Schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`)},
		Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hello"}}}, func(model.Delta) {})
	if err != nil {
		t.Fatal(err)
	}
	body := string(cap.body)
	if !strings.Contains(body, `"thinking":{"budget_tokens":1024,"type":"enabled"}`) {
		t.Errorf("the fragment is not in the request: %s", body)
	}
	if strings.Contains(body, "response_format") || strings.Contains(body, "responseJsonSchema") || strings.Contains(body, "output_config") {
		t.Errorf("a native structured mode was used: %s", body)
	}
	if !strings.Contains(body, "be brief") || !strings.Contains(body, `JSON Schema`) {
		t.Errorf("the schema is not described in the prompt: %s", body)
	}
	if resp.Usage.EffortRequested != "low" || resp.Usage.EffortApplied != "low" {
		t.Errorf("%+v", resp.Usage)
	}
	if "temperature" == "temperature" && strings.Contains(body, "temperature") {
		t.Errorf("temperature was sent with the fragment: %s", body)
	}
	cap.body = nil
	if _, err := p.Complete(context.Background(), model.Request{Model: "other", Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hello"}}, Effort: model.EffortLow}, func(model.Delta) {}); err == nil {
		if strings.Contains(string(cap.body), `"thinking":{"budget_tokens":1024,"type":"enabled"}`) {
			t.Errorf("a model the entry does not match got the fragment")
		}
	}
}
