package openai

// Golden request bodies of the OpenAI-compatible adapter for the thinking effort and the structured answer (ADR-0001 D127, D129). What the
// fragments contain is the operator's word (a model server's own parameter names); what the adapter owns is where they go, which fields a
// fragment may not touch, and the response_format of each structured mode.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
)

// askBody makes one call and returns the raw request body the server saw and the response.
func askBody(t *testing.T, cfg Config, req model.Request, reply string) (string, *model.Response) {
	t.Helper()
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("Content-Type", "application/json")
		if reply == "" {
			reply = `{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
		}
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	hc, _ := model.NewHTTPClient(5*time.Second, "")
	cfg.Name, cfg.BaseURL, cfg.HTTP = "p", srv.URL+"/v1", hc
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if req.Model == "" {
		req.Model = "qwen3"
	}
	req.Messages = []agui.Message{{ID: "u", Role: agui.RoleUser, Content: "hi"}}
	resp, err := p.Complete(context.Background(), req, func(model.Delta) {})
	if err != nil {
		t.Fatal(err)
	}
	return body, resp
}

func frag(js string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		panic(err)
	}
	return m
}

var qwenSettings = model.ProviderSettings{Models: []model.ModelSettings{{Match: "qwen*", Effort: map[string]map[string]any{
	"off": frag(`{"chat_template_kwargs":{"enable_thinking":false}}`), "low": frag(`{"chat_template_kwargs":{"enable_thinking":true}}`)}}}}

func field(t *testing.T, body, key string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	return string(m[key])
}

func TestGoldenEffortFragmentsOfAChatTemplateModel(t *testing.T) {
	for _, c := range []struct{ effort, want, applied string }{
		{"off", `{"enable_thinking":false}`, "off"},
		{"low", `{"enable_thinking":true}`, "low"},
		{"medium", `{"enable_thinking":true}`, "low"}, // no medium listed: the nearest listed level
		{"high", `{"enable_thinking":true}`, "low"},
		{"", ``, ""},
	} {
		body, resp := askBody(t, Config{Settings: qwenSettings}, model.Request{Effort: c.effort}, "")
		if got := field(t, body, "chat_template_kwargs"); got != c.want {
			t.Errorf("effort %q: chat_template_kwargs %q, want %q", c.effort, got, c.want)
		}
		if resp.Usage.EffortApplied != c.applied {
			t.Errorf("effort %q: applied %q, want %q", c.effort, resp.Usage.EffortApplied, c.applied)
		}
	}
	// a model the entry does not match gets nothing, and the answer says none was applied
	body, resp := askBody(t, Config{Settings: qwenSettings}, model.Request{Model: "gpt-x", Effort: "off"}, "")
	if strings.Contains(body, "chat_template_kwargs") || resp.Usage.EffortApplied != "" {
		t.Errorf("an unmatched model was sent a fragment: %s", body)
	}
	// effortFallback none: a level that is not listed sends nothing
	s := model.ProviderSettings{Models: []model.ModelSettings{{Match: "*", EffortFallback: "none", Effort: qwenSettings.Models[0].Effort}}}
	if body, _ := askBody(t, Config{Settings: s}, model.Request{Effort: "high"}, ""); strings.Contains(body, "chat_template_kwargs") {
		t.Errorf("fallback none: %s", body)
	}
}

func TestGoldenEffortOfAThinkingByDefaultModelDropsItsTemperature(t *testing.T) {
	s := model.ProviderSettings{Models: []model.ModelSettings{{Match: "deepseek-*", DropParams: []string{"temperature"}, Effort: map[string]map[string]any{
		"off":  frag(`{"thinking":{"type":"disabled"}}`),
		"high": frag(`{"thinking":{"type":"enabled"},"reasoning_effort":"high"}`)}}}}
	temp := 0.2
	body, _ := askBody(t, Config{Settings: s}, model.Request{Model: "deepseek-chat", Effort: "off", Temperature: &temp}, "")
	if field(t, body, "thinking") != `{"type":"disabled"}` || field(t, body, "temperature") != "" {
		t.Errorf("off: %s", body)
	}
	body, _ = askBody(t, Config{Settings: s}, model.Request{Model: "deepseek-chat", Effort: "high", Temperature: &temp}, "")
	if field(t, body, "reasoning_effort") != `"high"` || field(t, body, "temperature") != "" {
		t.Errorf("high: %s", body)
	}
	// no effort asked: nothing is dropped
	body, _ = askBody(t, Config{Settings: s}, model.Request{Model: "deepseek-chat", Temperature: &temp}, "")
	if field(t, body, "temperature") != "0.2" || strings.Contains(body, "thinking") {
		t.Errorf("none: %s", body)
	}
}

// the old switch keeps working: every model of the provider takes reasoning_effort, off is none (a true off)
func TestGoldenTheOldReasoningEffortSwitchIsTheFourLevelFragment(t *testing.T) {
	for effort, want := range map[string]string{"off": `"none"`, "low": `"low"`, "medium": `"medium"`, "high": `"high"`} {
		body, resp := askBody(t, Config{ReasoningEffort: true}, model.Request{Effort: effort}, "")
		if field(t, body, "reasoning_effort") != want || resp.Usage.EffortApplied != effort {
			t.Errorf("%s: %s %q", effort, body, resp.Usage.EffortApplied)
		}
	}
}

func TestUsageReportsReasoningTokens(t *testing.T) {
	_, resp := askBody(t, Config{}, model.Request{}, `{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens":10,"completion_tokens":50,"completion_tokens_details":{"reasoning_tokens":42}}}`)
	if resp.Usage.CompletionTokens != 50 || resp.Usage.ReasoningTokens != 42 {
		t.Errorf("%+v", resp.Usage)
	}
}

const viewSchema = `{"$id":"https://x.invalid/s","type":"object","properties":{"zeta":{"type":"string","description":"z","maxLength":5},"alpha":{"$ref":"#/$defs/a"}},"required":["zeta","alpha"],"additionalProperties":false,"$defs":{"a":{"type":"integer","minimum":1}}}`

func structuredReq() model.Request {
	return model.Request{Instructions: "be useful", Output: &model.StructuredRequest{Name: "answer", Schema: json.RawMessage(viewSchema)}}
}

func system(t *testing.T, body string) string {
	t.Helper()
	var b struct {
		Messages []struct{ Role, Content string }
	}
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatal(err)
	}
	return b.Messages[0].Content
}

func TestGoldenStructuredModeNoneDescribesTheSchemaInThePromptOnly(t *testing.T) {
	body, _ := askBody(t, Config{}, structuredReq(), "")
	if strings.Contains(body, "response_format") || strings.Contains(body, "json_schema") {
		t.Errorf("a provider that was not configured to constrain got response_format: %s", body)
	}
	sys := system(t, body)
	if !strings.HasPrefix(sys, "be useful") || !strings.Contains(sys, `"maxLength":5`) || !strings.Contains(strings.ToLower(sys), "json") {
		t.Errorf("system: %q", sys)
	}
}

func TestGoldenStructuredModeJSONObjectSaysJSONInThePrompt(t *testing.T) {
	s := model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONObject}}
	body, _ := askBody(t, Config{Settings: s}, structuredReq(), "")
	if field(t, body, "response_format") != `{"type":"json_object"}` {
		t.Errorf("%s", body)
	}
	if sys := system(t, body); !strings.Contains(strings.ToLower(sys), "json") || !strings.Contains(sys, `"zeta"`) {
		t.Errorf("DeepSeek needs the word json in the prompt, and the model the schema: %q", sys)
	}
}

func TestGoldenStructuredModeJSONSchemaSendsTheProviderViewInTheReleasesOrder(t *testing.T) {
	view := `{"type":"object","properties":{"zeta":{"type":"string","description":"z"},"alpha":{"type":"integer","minimum":1}},"required":["zeta","alpha"],"additionalProperties":false}`
	for _, strict := range []bool{true, false} {
		s := model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONSchema, Strict: strict, Drop: []string{"maxLength"}, InlineRefs: true}}
		body, _ := askBody(t, Config{Settings: s}, structuredReq(), "")
		var rf struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Name   string          `json:"name"`
				Schema json.RawMessage `json:"schema"`
				Strict *bool           `json:"strict"`
			} `json:"json_schema"`
		}
		if err := json.Unmarshal([]byte(field(t, body, "response_format")), &rf); err != nil {
			t.Fatal(err)
		}
		if rf.Type != "json_schema" || rf.JSONSchema.Name != "answer" || string(rf.JSONSchema.Schema) != view || rf.JSONSchema.Strict == nil || *rf.JSONSchema.Strict != strict {
			t.Errorf("strict=%v: %s", strict, field(t, body, "response_format"))
		}
		if strings.Contains(system(t, body), "maxLength") {
			t.Errorf("a provider that follows the schema is not also given it in the prompt")
		}
	}
}

// a fragment cannot take over the conversation, the tools, the stream or the format of the answer
func TestFragmentsMayNotSetReservedKeys(t *testing.T) {
	for _, k := range []string{"model", "messages", "tools", "tool_choice", "stream", "response_format", "system", "contents", "input"} {
		if err := model.CheckFragment(map[string]any{k: 1}); err == nil {
			t.Errorf("%s accepted", k)
		}
	}
}

// Review 1 nit: the old switch fills in the effort of a model entry that has none (an entry for the structured answer only must not shadow it); review 2:
// off is a true off ("none"): it must never turn thinking on, and an off release may have tools
func TestGoldenTheOldSwitchFillsEntriesWithoutEffortAndMapsOffToNone(t *testing.T) {
	s := model.ProviderSettings{Models: []model.ModelSettings{{Match: "qwen*", Structured: &model.StructuredPolicy{Mode: model.StructuredJSONObject}}}}
	for effort, want := range map[string]string{"off": `"none"`, "low": `"low"`, "medium": `"medium"`, "high": `"high"`} {
		body, resp := askBody(t, Config{ReasoningEffort: true, Settings: s}, model.Request{Model: "qwen3", Effort: effort}, "")
		if field(t, body, "reasoning_effort") != want || resp.Usage.EffortApplied != effort {
			t.Errorf("%s: %s applied %q", effort, body, resp.Usage.EffortApplied)
		}
	}
	// an entry with an effort of its own keeps it
	own := model.ProviderSettings{Models: []model.ModelSettings{{Match: "qwen*", Effort: map[string]map[string]any{"off": frag(`{"x":1}`)}}}}
	body, _ := askBody(t, Config{ReasoningEffort: true, Settings: own}, model.Request{Model: "qwen3", Effort: "off"}, "")
	if field(t, body, "x") != "1" || strings.Contains(body, "reasoning_effort") {
		t.Errorf("%s", body)
	}
}
