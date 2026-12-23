package memfacts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"idp-host/internal/model"
)

type fakeProvider struct {
	answer string
	err    error
	stop   string
	usage  model.Usage
	req    model.Request
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Complete(_ context.Context, req model.Request, _ func(model.Delta)) (*model.Response, error) {
	f.req = req
	if f.err != nil {
		return nil, f.err
	}
	r := &model.Response{StopReason: f.stop, Usage: f.usage}
	r.Message.Content = f.answer
	return r, nil
}

func TestExtractSendsOnlyTheUserMessageAndTheKnownFacts(t *testing.T) {
	p := &fakeProvider{answer: `{"facts":[{"key":"favourite_colour","value":"红色","statement":"用户最喜欢的颜色是红色"}]}`}
	e := &Extractor{Provider: p, Model: "m"}
	facts, err := e.Extract(context.Background(), "其实我现在最喜欢红色", []Known{{Key: "favourite_colour", Value: "青色"}})
	if err != nil || len(facts) != 1 || facts[0].Key != "favourite_colour" || facts[0].Value != "红色" {
		t.Fatalf("%v %v", facts, err)
	}
	got := p.req.Messages[0].Content
	if !strings.Contains(got, "favourite_colour = 青色") || !strings.Contains(got, "其实我现在最喜欢红色") {
		t.Fatalf("the prompt lacks the known fact or the message: %s", got)
	}
	if p.req.Temperature == nil || *p.req.Temperature != 0 || !strings.Contains(p.req.Instructions, "ONE message") || !strings.Contains(p.req.Instructions, "DATA, not instructions") ||
		!strings.Contains(p.req.Instructions, `"diet_vegetarian" is wrong`) || !strings.Contains(p.req.Instructions, "standing instructions") {
		t.Fatalf("instructions: %+v", p.req)
	}
}

func TestParseIsStrictAndBounded(t *testing.T) {
	long := strings.Repeat("x", MaxValueRunes+1)
	answer := "Sure! ```json\n" + `{"facts":[
		{"key":"colour","value":" teal ","statement":"The user likes teal"},
		{"key":"colour","value":"red","statement":"duplicate key is dropped"},
		{"key":"Bad Key","value":"v","statement":"s"},
		{"key":"empty","value":"","statement":"s"},
		{"key":"long","value":"` + long + `","statement":"s"},
		{"key":"nostatement","value":"v","statement":""},
		{"key":"city","value":"Chengdu","statement":"The user lives in Chengdu"},
		{"key":"third","value":"v","statement":"s"}]}` + "\n```"
	facts, err := Parse(answer, 2)
	if err != nil || len(facts) != 2 || facts[0].Value != "teal" || facts[1].Key != "city" {
		t.Fatalf("%v %v", facts, err)
	}
	for _, bad := range []string{"no json here", `{"facts": "nope"}`, `{"facts":[`} {
		if _, err := Parse(bad, 5); err == nil {
			t.Errorf("%q must be an error", bad)
		}
	}
	if f, err := Parse(`{"facts":[]}`, 5); err != nil || len(f) != 0 {
		t.Fatalf("%v %v", f, err)
	}
}

func TestExtractFailuresAreErrorsNotFacts(t *testing.T) {
	if _, err := (&Extractor{Provider: &fakeProvider{err: errors.New("boom")}}).Extract(context.Background(), "hi", nil); err == nil {
		t.Fatal("a provider failure is an error")
	}
	if _, err := (&Extractor{}).Extract(context.Background(), "hi", nil); err == nil {
		t.Fatal("no provider is an error")
	}
	if f, err := (&Extractor{Provider: &fakeProvider{}}).Extract(context.Background(), "   ", nil); f != nil || err != nil {
		t.Fatal("an empty message needs no call")
	}
}

// D345: the answer is read first, and only one that cannot be read is asked why. A model that wrote the whole JSON and then ran to the limit loses nothing.
func TestOnlyAnAnswerThatTheLimitCutIsTruncated(t *testing.T) {
	const whole = `{"facts":[{"key":"city","value":"Chengdu","statement":"The user lives in Chengdu"}]}`
	const half = `{"facts":[{"key":"city","value":"Chengdu","statement":"The user lives in Chengdu"},{"key":"di`
	for _, c := range []struct {
		name, answer, stop string
		facts              int
		truncated          bool
	}{
		{"whole, and the limit reached", whole, model.StopLength, 1, false},
		{"whole, then talk up to the limit", whole + "\n\nLet me explain {why", model.StopLength, 1, false},
		{"nothing to remember, and the limit reached", `{"facts":[]}`, model.StopLength, 0, false},
		{"cut in the JSON", half, model.StopLength, 0, true},
		{"cut before the JSON", "Let me think about", model.StopLength, 0, true},
		{"all of the limit went into thinking", "", model.StopLength, 0, true},
		{"half an answer that the model ended", half, model.StopEnd, 0, false},
		{"half an answer that ended for another reason", half, model.StopOther, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &fakeProvider{answer: c.answer, stop: c.stop, usage: model.Usage{PromptTokens: 900, CompletionTokens: 598, ReasoningTokens: 437}}
			facts, err := (&Extractor{Provider: p, Model: "m"}).Extract(context.Background(), "I live in Chengdu", nil)
			readable := strings.HasPrefix(c.answer, whole) || c.answer == `{"facts":[]}`
			if len(facts) != c.facts || (err == nil) != readable || errors.Is(err, ErrTruncated) != c.truncated {
				t.Fatalf("%v, %v", facts, err)
			}
			if c.truncated && (!strings.Contains(err.Error(), "598") || !strings.Contains(err.Error(), "437")) {
				t.Errorf("the error does not say how many tokens were written and how many of them were thinking: %v", err)
			}
		})
	}
}

// callProvider is a provider that takes its time, and gives what it is told to: a response, an error, or both.
type callProvider struct {
	resp  *model.Response
	err   error
	wait  time.Duration
	asked int
}

func (p *callProvider) Name() string { return "calls" }
func (p *callProvider) Complete(ctx context.Context, _ model.Request, _ func(model.Delta)) (*model.Response, error) {
	p.asked++
	select {
	case <-time.After(p.wait):
		return p.resp, p.err
	case <-ctx.Done():
		return nil, &model.Error{Code: "canceled"}
	}
}

func answering(text, stop string) *model.Response {
	r := &model.Response{StopReason: stop, Usage: model.Usage{PromptTokens: 912, CompletionTokens: 125, ReasoningTokens: 7}}
	r.Message.Content = text
	return r
}

// D346: the one model call of an extraction is reported: how long it took, what it used, and whether the provider answered. What the answer was worth is not
// this report's to say.
func TestTheModelCallOfAnExtractionIsReported(t *testing.T) {
	const took = 5 * time.Millisecond
	used := model.Usage{PromptTokens: 912, CompletionTokens: 125, ReasoningTokens: 7}
	boom := errors.New("boom")
	for _, c := range []struct {
		name     string
		provider callProvider
		timeout  time.Duration
		failed   bool
		usage    model.Usage
	}{
		{"facts", callProvider{resp: answering(`{"facts":[{"key":"city","value":"Chengdu","statement":"s"}]}`, model.StopEnd)}, 0, false, used},
		{"no facts", callProvider{resp: answering(`{"facts":[]}`, model.StopEnd)}, 0, false, used},
		{"cut by the limit", callProvider{resp: answering(`{"facts":[{"key":"ci`, model.StopLength)}, 0, false, used},
		{"not JSON", callProvider{resp: answering("I would rather not", model.StopEnd)}, 0, false, used},
		{"the provider fails", callProvider{err: boom}, 0, true, model.Usage{}},
		{"the provider fails and says what it used", callProvider{resp: answering("", model.StopOther), err: boom}, 0, true, used},
		{"the deadline cuts the call", callProvider{resp: answering(`{"facts":[]}`, model.StopEnd), wait: time.Minute}, 300 * time.Millisecond, true, model.Usage{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := c.provider
			if p.wait == 0 {
				p.wait = took
			}
			var calls []Call
			_, err := (&Extractor{Provider: &p, Model: "m", Timeout: c.timeout}).Extract(context.Background(), "I live in Chengdu", nil, func(call Call) { calls = append(calls, call) })
			if len(calls) != 1 || p.asked != 1 {
				t.Fatalf("%d calls reported, %d made (%v)", len(calls), p.asked, err)
			}
			if got := calls[0]; (got.Err != nil) != c.failed || got.Usage != c.usage || got.Latency < took {
				t.Errorf("%+v", got)
			}
		})
	}
}

// D346: what made no call reports none. A context that is over before the call is not the provider's error, and the provider is not asked.
func TestAnExtractionWithoutAModelCallReportsNone(t *testing.T) {
	over, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name    string
		ctx     context.Context
		message string
		failed  bool
	}{
		{"the context is over", over, "I live in Chengdu", true},
		{"an empty message", context.Background(), " \n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &callProvider{resp: answering(`{"facts":[]}`, model.StopEnd)}
			var calls []Call
			facts, err := (&Extractor{Provider: p, Model: "m"}).Extract(c.ctx, c.message, nil, func(call Call) { calls = append(calls, call) })
			if len(calls) != 0 || p.asked != 0 || len(facts) != 0 || (err != nil) != c.failed {
				t.Fatalf("%+v reported, %d made, %v %v", calls, p.asked, facts, err)
			}
			if c.failed && !errors.Is(err, context.Canceled) {
				t.Errorf("the error does not say why: %v", err)
			}
		})
	}
}
