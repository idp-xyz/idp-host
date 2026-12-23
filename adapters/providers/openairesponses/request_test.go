package openairesponses

// What the adapter sends (ADR-0001 D331, D332, D334). The set of top-level keys is a data boundary (D44): nothing is asked to be stored and no identifier of a
// member is sent. The facts V1 to V18 are in docs/adr/host-openai-responses-design.md of the platform; each was measured with a real request.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
)

const doneJSON = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"x"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`

// settings is what the configuration makes of an entry of this kind.
func settings(ps model.ProviderSettings) model.ProviderSettings { return model.ResponsesSettings(ps) }

func newProvider(t *testing.T, url string, cfg Config) *Provider {
	t.Helper()
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	cfg.Name, cfg.BaseURL, cfg.HTTP = "gpt", url+"/v1", hc
	if cfg.Settings.Default == nil {
		cfg.Settings = settings(cfg.Settings)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// sent makes one call and returns the body the server saw.
func sent(t *testing.T, cfg Config, req model.Request) map[string]any {
	t.Helper()
	var body []byte
	var path, accept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		path, accept = r.URL.Path, r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, doneJSON)
	}))
	defer srv.Close()
	if req.Model == "" {
		req.Model = "gpt-5.5"
	}
	if req.Messages == nil {
		req.Messages = []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hi"}}
	}
	if _, err := newProvider(t, srv.URL, cfg).Complete(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if path != "/v1/responses" || !strings.Contains(accept, "text/event-stream") {
		t.Errorf("sent to %s, accept %q", path, accept)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func parse(t *testing.T, js string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(js), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func same(t *testing.T, what string, got any, want string) {
	t.Helper()
	if !reflect.DeepEqual(got, parse(t, want)) {
		g, _ := json.Marshal(got)
		t.Errorf("%s\n got %s\nwant %s", what, g, want)
	}
}

func ptr(f float64) *float64 { return &f }

var tool = model.ToolSpec{Name: "sum", Description: "adds", Parameters: json.RawMessage(`{"type":"object","properties":{"a":{"type":"number"}}}`)}

const answerSchema = `{"type":"object","properties":{"zeta":{"type":"string","maxLength":5}},"required":["zeta"],"additionalProperties":false}`

func structured() *model.StructuredRequest {
	return &model.StructuredRequest{Name: "answer", Schema: json.RawMessage(answerSchema)}
}

// D331 (R1): the top-level keys of every request the adapter can make. store false and include are in all of them, and none of the keys that would keep
// something at the provider, continue a stored conversation or tell it who the member is.
func TestGoldenTheTopLevelKeysOfEveryRequest(t *testing.T) {
	always := []string{"include", "input", "model", "store", "stream"}
	jsonObject := model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONObject}}
	jsonSchema := model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONSchema, Strict: true}}
	all := model.ProviderSettings{Models: []model.ModelSettings{{Match: "*", Effort: map[string]map[string]any{
		"high": {"text": map[string]any{"verbosity": "low"}, "service_tier": "flex"}}}}}
	for _, c := range []struct {
		name  string
		cfg   Config
		req   model.Request
		extra []string
	}{
		{"the least", Config{}, model.Request{}, nil},
		{"instructions", Config{}, model.Request{Instructions: "be brief"}, []string{"instructions"}},
		{"tools", Config{}, model.Request{Tools: []model.ToolSpec{tool}}, []string{"tools", "tool_choice"}},
		{"no effort, a temperature", Config{}, model.Request{Temperature: ptr(0.2)}, nil},
		{"effort off, a temperature", Config{}, model.Request{Effort: "off", Temperature: ptr(0.2)}, []string{"reasoning", "temperature"}},
		{"effort low, a temperature and a presence penalty", Config{}, model.Request{Effort: "low", Temperature: ptr(0.2), PresencePenalty: ptr(0.5)}, []string{"reasoning"}},
		{"effort off, a presence penalty", Config{}, model.Request{Effort: "off", PresencePenalty: ptr(0.5)}, []string{"reasoning"}},
		{"a limit", Config{}, model.Request{MaxOutputTokens: 100}, []string{"max_output_tokens"}},
		{"json_object", Config{Settings: jsonObject}, model.Request{Output: structured()}, []string{"instructions", "text"}},
		{"json_schema", Config{Settings: jsonSchema}, model.Request{Output: structured()}, []string{"text"}},
		{"described only", Config{}, model.Request{Output: structured()}, []string{"instructions"}},
		{"everything a fragment may set", Config{Settings: all}, model.Request{Effort: "high", Tools: []model.ToolSpec{tool}, Instructions: "x", MaxOutputTokens: 99, Temperature: ptr(1)},
			[]string{"instructions", "max_output_tokens", "reasoning", "service_tier", "text", "tool_choice", "tools"}},
	} {
		b := sent(t, c.cfg, c.req)
		want := append(append([]string(nil), always...), c.extra...)
		sort.Strings(want)
		if got := keys(b); !slices.Equal(got, want) {
			t.Errorf("%s: keys %v, want %v", c.name, got, want)
		}
		if b["store"] != false || b["stream"] != true {
			t.Errorf("%s: store %v stream %v", c.name, b["store"], b["stream"])
		}
		same(t, c.name+": include", b["include"], `["reasoning.encrypted_content"]`)
		for _, never := range []string{"previous_response_id", "conversation", "background", "user", "safety_identifier", "metadata", "prompt_cache_key", "truncation", "presence_penalty", "top_p"} {
			if _, ok := b[never]; ok {
				t.Errorf("%s: %s is sent", c.name, never)
			}
		}
	}
}

// store is written last (D334): whatever a fragment or dropParams that slipped past the configuration's check says, it stays false. The settings here are
// ones the configuration refuses.
func TestStoreIsFalseWhateverTheSettingsSay(t *testing.T) {
	hostile := model.ProviderSettings{Default: &model.ModelSettings{Match: "*", DropParams: []string{"store", "include"},
		Effort: map[string]map[string]any{"high": {"store": true, "include": []any{}, "reasoning": map[string]any{"effort": "high"}}}}}
	b := sent(t, Config{Settings: hostile}, model.Request{Effort: "high"})
	if b["store"] != false {
		t.Errorf("store %v", b["store"])
	}
	same(t, "include", b["include"], `["reasoning.encrypted_content"]`)
}

// V1: the effort goes as reasoning.effort, with tools or without; off is none; nothing is sent for a release that says nothing.
func TestGoldenTheEffort(t *testing.T) {
	for effort, want := range map[string]string{"off": `{"effort":"none"}`, "low": `{"effort":"low"}`, "medium": `{"effort":"medium"}`, "high": `{"effort":"high"}`} {
		for _, tools := range [][]model.ToolSpec{nil, {tool}} {
			same(t, effort, sent(t, Config{}, model.Request{Effort: effort, Tools: tools})["reasoning"], want)
		}
	}
	if r, ok := sent(t, Config{}, model.Request{Tools: []model.ToolSpec{tool}})["reasoning"]; ok {
		t.Errorf("no effort: %v", r)
	}
}

// V7, D335: a temperature is refused while the model thinks. It goes only when the effort of the final body is none: not when the release says nothing (the
// default thinks), and not when a fragment maps off to a level that thinks.
func TestGoldenATemperatureOnlyWhenTheFinalBodySaysEffortNone(t *testing.T) {
	offThinks := model.ProviderSettings{Models: []model.ModelSettings{{Match: "gpt-*", Effort: map[string]map[string]any{"off": {"reasoning": map[string]any{"effort": "low"}}}}}}
	for _, c := range []struct {
		name   string
		cfg    Config
		effort string
		want   any
	}{
		{"off", Config{}, "off", 0.2}, {"low", Config{}, "low", nil}, {"high", Config{}, "high", nil}, {"not said", Config{}, "", nil},
		{"off that is sent as low", Config{Settings: offThinks}, "off", nil},
	} {
		if got := sent(t, c.cfg, model.Request{Effort: c.effort, Temperature: ptr(0.2)})["temperature"]; got != c.want {
			t.Errorf("%s: temperature %v, want %v", c.name, got, c.want)
		}
	}
	// what the HOST says of a retry is asked of the adapter, which answers from the body it would send
	p := newProvider(t, "http://127.0.0.1:1", Config{})
	for effort, want := range map[string]bool{"off": true, "low": false, "": false} {
		temp, presence := p.SendsSampling(model.Request{Model: "gpt-5.5", Effort: effort, Temperature: ptr(0.7), PresencePenalty: ptr(0.5)})
		if temp != want || presence {
			t.Errorf("effort %q: temperature %v, presence penalty %v", effort, temp, presence)
		}
	}
}

// V8: a limit under 16 is refused by the provider.
func TestGoldenTheOutputLimitIsAtLeastSixteen(t *testing.T) {
	for give, want := range map[int]any{0: nil, 1: 16.0, 15: 16.0, 16: 16.0, 4000: 4000.0} {
		if got := sent(t, Config{}, model.Request{MaxOutputTokens: give})["max_output_tokens"]; got != want {
			t.Errorf("%d: %v, want %v", give, got, want)
		}
	}
}

// V6, V10, V12: the conversation. No item has an id; the calls have ours.
func TestGoldenTheConversationAndTheTools(t *testing.T) {
	call := func(id, name, args string) agui.ToolCall {
		c := agui.ToolCall{ID: id, Type: "function"}
		c.Function.Name, c.Function.Arguments = name, args
		return c
	}
	b := sent(t, Config{}, model.Request{Instructions: "be brief", Tools: []model.ToolSpec{tool, {Name: "now"}}, Messages: []agui.Message{
		{ID: "s", Role: agui.RoleSystem, Content: "sys"},
		{ID: "u1", Role: agui.RoleUser, Content: "add"},
		{ID: "a1", Role: agui.RoleAssistant, Content: "I will.", ToolCalls: []agui.ToolCall{call("c1", "sum", `{"a":1}`), call("c2", "now", "")}},
		{ID: "t1", Role: agui.RoleTool, ToolCallID: "c1", Content: "3"},
		{ID: "t2", Role: agui.RoleTool, ToolCallID: "c2", Error: "timed out"},
		{ID: "a2", Role: agui.RoleAssistant}, // nothing was said: not sent
		{ID: "n", Role: agui.RoleDeveloper, Content: "Budget: 3 steps"},
	}})
	same(t, "instructions", b["instructions"], `"be brief"`)
	same(t, "input", b["input"], `[
		{"role":"developer","content":[{"type":"input_text","text":"sys"}]},
		{"role":"user","content":[{"type":"input_text","text":"add"}]},
		{"role":"assistant","content":[{"type":"output_text","text":"I will."}]},
		{"type":"function_call","call_id":"c1","name":"sum","arguments":"{\"a\":1}"},
		{"type":"function_call","call_id":"c2","name":"now","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"3"},
		{"type":"function_call_output","call_id":"c2","output":"error: timed out"},
		{"role":"developer","content":[{"type":"input_text","text":"Budget: 3 steps"}]}]`)
	same(t, "tools", b["tools"], `[{"type":"function","name":"sum","description":"adds","parameters":{"type":"object","properties":{"a":{"type":"number"}}},"strict":false},
		{"type":"function","name":"now","description":"","parameters":{"type":"object"},"strict":false}]`)
	same(t, "tool_choice", b["tool_choice"], `"auto"`)
	same(t, "tool_choice none", sent(t, Config{}, model.Request{Tools: []model.ToolSpec{tool}, ToolChoiceNone: true})["tool_choice"], `"none"`) // D165
}

// V11: the images of the user's message come after its text, as data URLs, and no detail is said; what is not an image the HOST made is left out.
func TestGoldenTheImages(t *testing.T) {
	imgs := []model.Image{{MediaType: "image/png", Base64: "QUJD"}, {MediaType: "image/svg+xml", Base64: "QUJD"}, {MediaType: "image/jpeg", Base64: "a b"}, {MediaType: "image/jpeg", Base64: "REVGRw=="}}
	b := sent(t, Config{}, model.Request{Images: map[string][]model.Image{"u1": imgs, "n": imgs}, Messages: []agui.Message{
		{ID: "u1", Role: agui.RoleUser, Content: "what is this?"}, {ID: "n", Role: agui.RoleDeveloper, Content: "note"}}})
	same(t, "input", b["input"], `[{"role":"user","content":[{"type":"input_text","text":"what is this?"},
		{"type":"input_image","image_url":"data:image/png;base64,QUJD"},{"type":"input_image","image_url":"data:image/jpeg;base64,REVGRw=="}]},
		{"role":"developer","content":[{"type":"input_text","text":"note"}]}]`)
	b = sent(t, Config{}, model.Request{Images: map[string][]model.Image{"u1": imgs[:1]}, Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser}}})
	same(t, "no text", b["input"], `[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,QUJD"}]}]`)
}

// V9, V17: the three modes of a structured answer. json_object needs the word JSON in the input: the instructions are not looked at.
func TestGoldenTheStructuredModes(t *testing.T) {
	mode := func(p model.StructuredPolicy) map[string]any {
		return sent(t, Config{Settings: model.ProviderSettings{Structured: p}}, model.Request{Instructions: "be useful", Effort: "low", Output: structured()})
	}
	inputText := func(b map[string]any) string { raw, _ := json.Marshal(b["input"]); return string(raw) }
	b := mode(model.StructuredPolicy{})
	if _, ok := b["text"]; ok || !strings.Contains(b["instructions"].(string), `"maxLength":5`) || strings.Contains(inputText(b), "JSON") {
		t.Errorf("none: %v", b)
	}
	b = mode(model.StructuredPolicy{Mode: model.StructuredJSONObject})
	same(t, "json_object", b["text"], `{"format":{"type":"json_object"}}`)
	in := b["input"].([]any)
	last := in[len(in)-1].(map[string]any)
	if last["role"] != "developer" || !strings.Contains(inputText(b), "JSON") || !strings.Contains(b["instructions"].(string), `"zeta"`) {
		t.Errorf("json_object: %v", b)
	}
	b = mode(model.StructuredPolicy{Mode: model.StructuredJSONSchema, Strict: true, Drop: []string{"maxLength"}})
	same(t, "json_schema", b["text"], `{"format":{"type":"json_schema","name":"answer","strict":true,"schema":{"type":"object","properties":{"zeta":{"type":"string"}},"required":["zeta"],"additionalProperties":false}}}`)
	same(t, "json_schema: the instructions stay the release's", b["instructions"], `"be useful"`)
	// a fragment that sets text.verbosity goes beside the format, not in its place
	b = sent(t, Config{Settings: model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONObject},
		Models: []model.ModelSettings{{Match: "*", Effort: map[string]map[string]any{"low": {"text": map[string]any{"verbosity": "low"}}}}}}}, model.Request{Effort: "low", Output: structured()})
	same(t, "verbosity", b["text"], `{"format":{"type":"json_object"},"verbosity":"low"}`)
	same(t, "the effort of a level whose fragment does not say it", b["reasoning"], `{"effort":"low"}`)
}

// D332: the items come before the text and the calls of the message they belong to, as they were given, and only for a message that is sent.
func TestGoldenTheReasoningItemsComeBeforeTheirMessage(t *testing.T) {
	c := agui.ToolCall{ID: "c1", Type: "function"}
	c.Function.Name, c.Function.Arguments = "sum", "{}"
	item := json.RawMessage(`{"type":"reasoning","summary":[],"encrypted_content":"gAAAA1"}`)
	b := sent(t, Config{}, model.Request{Effort: "low", ReasoningItems: map[string][]json.RawMessage{"a1": {item}, "a2": {item}, "u1": {item}}, Messages: []agui.Message{
		{ID: "u1", Role: agui.RoleUser, Content: "add"}, {ID: "a1", Role: agui.RoleAssistant, Content: "I will.", ToolCalls: []agui.ToolCall{c}},
		{ID: "t1", Role: agui.RoleTool, ToolCallID: "c1", Content: "3"}, {ID: "a2", Role: agui.RoleAssistant}}})
	same(t, "input", b["input"], `[{"role":"user","content":[{"type":"input_text","text":"add"}]},
		{"type":"reasoning","summary":[],"encrypted_content":"gAAAA1"},
		{"role":"assistant","content":[{"type":"output_text","text":"I will."}]},
		{"type":"function_call","call_id":"c1","name":"sum","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"3"}]`)
}
