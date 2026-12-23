package memfacts

// What the extraction puts on the wire (ADR-0001 D345): the call asks for no thinking, in the words of each of OpenAI's two APIs, and a chat provider that
// is not declared to know an effort is sent exactly what it was sent before.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/model"
)

const (
	wireFacts  = `{"facts":[{"key":"diet","value":"vegetarian","statement":"The user is a vegetarian"}]}`
	wirePrompt = "KNOWN FACTS (key = value):\ndiet = vegan\n\nAt most 5 facts.\n\nUSER MESSAGE:\nI am a vegetarian now"
)

func quoted(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// overTheWire makes one extraction with the provider that build makes for a server that gives the answer, and returns the path and the body the server saw.
func overTheWire(t *testing.T, answer string, build func(url string, hc *http.Client) (model.Provider, error)) (path, body string, facts []Fact, err error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	hc, err := model.NewHTTPClient(10*time.Second, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := build(srv.URL+"/v1", hc)
	if err != nil {
		t.Fatal(err)
	}
	facts, err = (&Extractor{Provider: p, Model: "m"}).Extract(context.Background(), "I am a vegetarian now", []Known{{Key: "diet", Value: "vegan"}})
	return path, body, facts, err
}

func responses(ps model.ProviderSettings) func(string, *http.Client) (model.Provider, error) {
	return func(url string, hc *http.Client) (model.Provider, error) {
		return openairesponses.New(openairesponses.Config{Name: "gpt", BaseURL: url, HTTP: hc, Settings: model.ResponsesSettings(ps)}) // as the configuration does: New adds no defaults
	}
}

func chat(cfg openai.Config) func(string, *http.Client) (model.Provider, error) {
	return func(url string, hc *http.Client) (model.Provider, error) {
		cfg.Name, cfg.BaseURL, cfg.HTTP, cfg.UsageInStream = "local", url, hc, true
		return openai.New(cfg)
	}
}

func responsesAnswer(t *testing.T, status, text string) string {
	t.Helper()
	return `{"status":"` + status + `","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","content":[{"type":"output_text","text":` + quoted(t, text) + `}]}],
		"usage":{"input_tokens":900,"output_tokens":598,"output_tokens_details":{"reasoning_tokens":437}}}`
}

func chatAnswer(t *testing.T, finish, text string) string {
	t.Helper()
	return `{"choices":[{"index":0,"finish_reason":"` + finish + `","message":{"role":"assistant","content":` + quoted(t, text) + `}}],
		"usage":{"prompt_tokens":900,"completion_tokens":598,"completion_tokens_details":{"reasoning_tokens":437}}}`
}

func TestTheExtractionAsksTheResponsesAPINotToThink(t *testing.T) {
	off := func(effort string) model.ProviderSettings {
		return model.ProviderSettings{Models: []model.ModelSettings{{Match: "*", Effort: map[string]map[string]any{model.EffortOff: {"reasoning": map[string]any{"effort": effort}}}}}}
	}
	for _, c := range []struct {
		name        string
		ps          model.ProviderSettings
		effort      string
		temperature any // nil: not sent; a model that thinks takes none (D335)
	}{
		{"the entry of the kind", model.ProviderSettings{}, "none", 0.0},
		{"the operator's, for a model that refuses none", off("minimal"), "minimal", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, raw, facts, err := overTheWire(t, strings.Replace(responsesAnswer(t, "completed", wireFacts), `"incomplete_details":{"reason":"max_output_tokens"},`, "", 1), responses(c.ps))
			if err != nil || len(facts) != 1 || path != "/v1/responses" {
				t.Fatalf("%s %v %v", path, facts, err)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body["reasoning"], map[string]any{"effort": c.effort}) || !reflect.DeepEqual(body["temperature"], c.temperature) || body["max_output_tokens"] != 600.0 {
				t.Errorf("reasoning %v, temperature %v, max_output_tokens %v", body["reasoning"], body["temperature"], body["max_output_tokens"])
			}
			var got []string
			for k := range body {
				got = append(got, k)
			}
			want := []string{"include", "input", "instructions", "max_output_tokens", "model", "reasoning", "store", "stream"} // no tools
			if c.temperature != nil {
				want = append(want, "temperature")
			}
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("sent %v, want %v", got, want)
			}
		})
	}
}

func TestTheExtractionAsksAChatModelNotToThinkOnlyWhereItKnowsHow(t *testing.T) {
	body := func(effort string) string {
		return `{"max_tokens":600,"messages":[{"role":"system","content":` + quoted(t, instructions) + `},{"role":"user","content":` + quoted(t, wirePrompt) + `}],"model":"m",` + effort +
			`"stream":true,"stream_options":{"include_usage":true},"temperature":0}`
	}
	low := map[string]map[string]any{model.EffortLow: {"reasoning_effort": "low"}}
	for _, c := range []struct {
		name string
		cfg  openai.Config
		want string
	}{
		{"nothing said about an effort", openai.Config{}, body("")},                                                                                   // the enterprise's own model: byte for byte what it was before D345
		{"an entry without off", openai.Config{Settings: model.ProviderSettings{Models: []model.ModelSettings{{Match: "*", Effort: low}}}}, body("")}, // off is never the nearest level (D190)
		{"reasoningEffort: true", openai.Config{ReasoningEffort: true}, body(`"reasoning_effort":"none",`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, got, facts, err := overTheWire(t, chatAnswer(t, "stop", wireFacts), chat(c.cfg))
			if err != nil || len(facts) != 1 || path != "/v1/chat/completions" {
				t.Fatalf("%s %v %v", path, facts, err)
			}
			if got != c.want {
				t.Errorf("sent\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

// Both APIs say in their own words that the limit was reached, and how much of the answer was thinking.
func TestAnExtractionTheLimitCutIsKnownFromBothAPIs(t *testing.T) {
	const half = `{"facts":[{"key":"diet","value":"vegetarian","statement":"The us`
	for name, c := range map[string]struct {
		build       func(string, *http.Client) (model.Provider, error)
		half, whole string
	}{
		"responses": {responses(model.ProviderSettings{}), responsesAnswer(t, "incomplete", half), responsesAnswer(t, "incomplete", wireFacts)},
		"chat":      {chat(openai.Config{}), chatAnswer(t, "length", half), chatAnswer(t, "length", wireFacts)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, facts, err := overTheWire(t, c.half, c.build); !errors.Is(err, ErrTruncated) || len(facts) != 0 || !strings.Contains(err.Error(), "598") || !strings.Contains(err.Error(), "437") {
				t.Errorf("cut: %v, %v", facts, err)
			}
			if _, _, facts, err := overTheWire(t, c.whole, c.build); err != nil || len(facts) != 1 {
				t.Errorf("whole: %v, %v", facts, err)
			}
		})
	}
}
