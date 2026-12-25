package harness

// Tests of D426: the short names a provider gives its refusal (error.code, error.param, error.type) are in the host log, on the line of the failed call, and nowhere else; its message is nowhere.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/memfacts"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// failedLines are the lines of the log that say that a model call failed.
func failedLines(log string) []string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, `msg="model call failed"`) {
			out = append(out, l)
		}
	}
	return out
}

func TestTheNamesOfARefusalAreInTheLogAndNowhereElse(t *testing.T) {
	long := strings.Repeat("a", 81)
	refused := func(body string) (line string, kept string, m *memStore) {
		t.Helper()
		e := setup(t)
		var logs bytes.Buffer
		e.h.Log = slog.New(slog.NewTextHandler(&logs, nil))
		addProvider(t, e, "flaky", 0, func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, body)
			return true
		})
		fast(e, "flaky", 3, 0)
		m = newMem(onlyModel("flaky"), user("hello"), run.Input{})
		e.h.Store = m
		_ = e.h.Run(context.Background(), claim)
		if m.status != run.StatusFailed || m.steps[0].ErrorCode != "status_400" || strings.Contains(logs.String(), "SECRET") {
			t.Fatalf("%s %+v\n%s", m.status, m.steps, logs.String())
		}
		b, err := json.Marshal(struct {
			E []agui.Event
			S []run.Step
			M []agui.Message
			F string
		}{m.events, m.steps, m.rc.Messages, m.failMessage})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(failedLines(logs.String()), "\n"), string(b), m
	}
	_, _, bare := refused(``)
	for name, c := range map[string]struct{ body, line string }{
		"a strict schema that is refused": {`{"error":{"message":"Invalid schema for response_format 'answer': SECRET","type":"invalid_request_error","param":"text.format.schema","code":"invalid_json_schema"}}`,
			"code=status_400 detail_bytes=0 provider_code=invalid_json_schema provider_param=text.format.schema provider_type=invalid_request_error"},
		"one that has a space, one of 81 characters": {`{"error":{"message":"SECRET","code":"the SECRET code","param":"` + long + `","type":"invalid_request_error"}}`,
			`code=status_400 detail_bytes=0 provider_code="" provider_param="" provider_type=invalid_request_error`},
		"no name that can be kept": {`{"error":{"message":"SECRET","code":"the SECRET code","param":"` + long + `"}}`, ""},
		"no body":                  {``, ""},
	} {
		line, kept, m := refused(c.body)
		if c.line == "" && line != "" || c.line != "" && (strings.Count(line, "\n") != 0 || !strings.HasSuffix(line, c.line)) {
			t.Errorf("%s: logged %q", name, line)
		}
		for _, not := range []string{"SECRET", long, "invalid_json_schema", "text.format", "invalid_request_error", "provider_"} {
			if strings.Contains(kept, not) || strings.Contains(m.failMessage, not) {
				t.Errorf("%s: %q is in the events, the steps, the thread or the failure message: %s", name, not, kept)
			}
		}
		if strings.Contains(line, "SECRET") || strings.Contains(line, long) {
			t.Errorf("%s: %s", name, line)
		}
		// what the run says of the refusal is what it says of one without a body
		if a, b := eventNamed(m, agui.CustomModelError), eventNamed(bare, agui.CustomModelError); len(a) != 1 || !sameJSON(a, b) || m.failMessage != bare.failMessage || len(m.events) != len(bare.events) {
			t.Errorf("%s: events %v, without a body %v; %q", name, a, b, m.failMessage)
		}
	}
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// The three nets that ask once more (without the images D209, without the reasoning items D332, with thinking off D174) say what was refused as well.
func TestTheNamesAreOnTheLineOfEveryRefusalThatIsAskedAgain(t *testing.T) {
	images := newRig(t, twoPics()...)
	images.rec.reply = func(_ int, req model.Request) (*model.Response, error) {
		if len(req.Images) > 0 {
			return nil, &model.Error{Code: "status", Status: 400, ProviderCode: "bad_image", ProviderParam: "messages[1]", ProviderType: "t"}
		}
		return answer("I cannot see it"), nil
	}
	images.run()

	items := newGPT(t, steps(1, ""), model.ProviderSettings{})
	items.srv.RefuseItems = true
	mustComplete(t, items.run(t, gptDef(model.EffortHigh), user("please sum"), nil))

	thinking := newDS(t, steps(1, secretReasoning))
	thinking.srv.StatusFor = func(_ string, thinks bool, n int) int {
		if thinks && n == 2 {
			return 400
		}
		return 0
	}
	mustComplete(t, thinking.run(t, thinking.def(model.EffortHigh), user("please sum")))

	for name, c := range map[string]struct{ log, want string }{
		"images":   {images.logs.String(), "code=status_400 detail_bytes=0 provider_code=bad_image provider_param=messages[1] provider_type=t"},
		"items":    {items.log.String(), `code=status_400 detail_bytes=0 provider_code=invalid_encrypted_content provider_param="" provider_type=invalid_request_error`},
		"thinking": {thinking.log.String(), `code=status_400 detail_bytes=0 provider_code="" provider_param="" provider_type=invalid_request_error`},
	} {
		if lines := failedLines(c.log); len(lines) != 1 || !strings.HasSuffix(lines[0], c.want) {
			t.Errorf("%s: %q", name, lines)
		}
	}
}

type refusingFactModel struct{ err error }

func (refusingFactModel) Name() string { return "facts" }
func (m refusingFactModel) Complete(context.Context, model.Request, func(model.Delta)) (*model.Response, error) {
	return nil, m.err
}

// The call that extracts the facts has a line of its own, with the status; one that failed for another reason has no names to give.
func TestTheNamesOfARefusedExtractionAreInItsLine(t *testing.T) {
	for want, err := range map[string]error{
		`error="extraction model: model provider answered HTTP 400" provider_code=unsupported_value provider_param=reasoning.effort provider_type=invalid_request_error`: &model.Error{
			Code: "status", Status: 400, ProviderCode: "unsupported_value", ProviderParam: "reasoning.effort", ProviderType: "invalid_request_error"},
		`error="extraction model: EOF"`: io.EOF,
	} {
		e := setup(t)
		var logs bytes.Buffer
		e.h.Log = slog.New(slog.NewTextHandler(&logs, nil))
		_, c := newCMISpy(t, 201)
		r := factRememberer(c, "facts")
		r.Extractor = &memfacts.Extractor{Provider: refusingFactModel{err}, Model: "m"}
		e.h.Remember = r
		runRemembered(t, e, cmiAgent(), user("hello"), nil)
		if line := strings.TrimSpace(logs.String()); !strings.Contains(line, `msg="facts not learned"`) || !strings.HasSuffix(line, want) {
			t.Errorf("%s", line)
		}
	}
}
