// Package openairesponses is the model adapter for OpenAI's Responses API (ADR-0001 D331 to D336): POST /responses, streamed. It exists because a model of
// OpenAI's takes a thinking effort together with function tools only there (D326). Every request is whole and self-contained: store is false, nothing refers
// to an earlier response, and the reasoning items of earlier steps come from the HOST's memory, where they are.
package openairesponses

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/observability"
	"idp-host/internal/structout"
)

const (
	minOutputTokens = 16                            // the API refuses a smaller limit
	drainWait       = 2 * time.Second               // how long the end of the body is waited for once the answer is complete
	jsonNote        = "Answer with one JSON value." // json_object: the API wants the word in the input, not in the instructions
	encrypted       = "reasoning.encrypted_content" // what include names
	messageBreak    = "\n\n"                        // between the message items of one answer
	invalidItem     = "invalid_encrypted_content"   // the code of a reasoning item the API cannot read
	perChunk        = 1024                          // the bytes allowed around each chunk that carries something (D198)
)

// Config of one provider of kind openai-responses.
type Config struct {
	Name    string
	BaseURL string // .../v1
	APIKey  string
	HTTP    *http.Client
	// NewMessageID mints assistant message ids (tests inject a deterministic one).
	NewMessageID func() string
	// IdleTimeout is how long a response may stay silent between two reads (D46); zero means model.DefaultIdleTimeout. A model that
	// thinks for minutes does not pass it: the API sends a keepalive every few seconds (D336).
	IdleTimeout time.Duration
	// MaxStreamBytes bounds what the model writes in one answer; zero means model.MaxResponse.
	MaxStreamBytes int
	// Settings are what the configuration makes of the provider's entry: model.ResponsesSettings.
	Settings model.ProviderSettings
	// AllowPlainHTTP permits http:// to non-loopback hosts (development only).
	AllowPlainHTTP bool
}

// Provider implements model.Provider and model.SamplingReporter.
type Provider struct{ cfg Config }

// New validates the configuration and returns the provider.
func New(cfg Config) (*Provider, error) {
	base, err := model.CheckEndpoint(cfg.BaseURL, cfg.AllowPlainHTTP)
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", cfg.Name, err)
	}
	cfg.BaseURL = base
	if cfg.HTTP == nil {
		return nil, errors.New("http client required")
	}
	if cfg.NewMessageID == nil {
		cfg.NewMessageID = model.NewMessageID
	}
	return &Provider{cfg: cfg}, nil
}

// Name implements model.Provider.
func (p *Provider) Name() string { return p.cfg.Name }

func (p *Provider) idle() time.Duration {
	if p.cfg.IdleTimeout > 0 {
		return p.cfg.IdleTimeout
	}
	return model.DefaultIdleTimeout
}

type wirePart struct {
	Type     string  `json:"type"`
	Text     *string `json:"text,omitempty"`
	ImageURL string  `json:"image_url,omitempty"`
}

type wireMessage struct {
	Role    string     `json:"role"`
	Content []wirePart `json:"content"`
}

type wireCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

func said(role, typ, text string) wireMessage {
	return wireMessage{Role: role, Content: []wirePart{{Type: typ, Text: &text}}}
}

// userMessage is a user's text and, after it, the images given for it (D202). An empty text beside images is left out.
func userMessage(text string, images []model.Image) wireMessage {
	m := said("user", "input_text", text)
	for _, im := range images {
		if url, ok := im.DataURL(); ok {
			m.Content = append(m.Content, wirePart{Type: "input_image", ImageURL: url})
		}
	}
	if text == "" && len(m.Content) > 1 {
		m.Content = m.Content[1:]
	}
	return m
}

// input is the conversation as input items. No item has an id: nothing is stored that one could refer to.
func input(req model.Request) []any {
	out := make([]any, 0, len(req.Messages)+1)
	for _, m := range req.Messages {
		switch m.Role {
		case agui.RoleDeveloper, agui.RoleSystem:
			out = append(out, said("developer", "input_text", m.Content))
		case agui.RoleUser:
			out = append(out, userMessage(m.Content, req.Images[m.ID]))
		case agui.RoleAssistant:
			if m.Content == "" && len(m.ToolCalls) == 0 {
				continue // nothing was said, and a reasoning item must be followed by what it was for
			}
			for _, item := range req.ReasoningItems[m.ID] { // D332: the model thought before it spoke or called
				out = append(out, item)
			}
			if m.Content != "" {
				out = append(out, said("assistant", "output_text", m.Content))
			}
			for _, c := range m.ToolCalls {
				args := c.Function.Arguments
				if args == "" {
					args = "{}"
				}
				out = append(out, wireCall{Type: "function_call", CallID: c.ID, Name: c.Function.Name, Arguments: args})
			}
		case agui.RoleTool:
			content := m.Content
			if m.Error != "" && content == "" {
				content = "error: " + m.Error
			}
			out = append(out, wireOutput{Type: "function_call_output", CallID: m.ToolCallID, Output: content})
		}
	}
	return out
}

// build is the request body and the effort level whose fragment it carries ("" when none).
func (p *Provider) build(req model.Request) (map[string]any, string) {
	instructions, items := req.Instructions, input(req)
	b := map[string]any{"model": req.Model, "stream": true}
	if req.Output != nil {
		// D129: the provider is asked to constrain its answer as far as the operator says it can; where it is not, or only to write JSON, the schema is
		// described in the instructions. The HOST validates the answer against the full schema whatever happens here.
		pol := p.cfg.Settings.StructuredFor(req.Model)
		described := true
		switch pol.Mode {
		case model.StructuredJSONSchema:
			if view, _, err := structout.View(req.Output.Schema, pol.Transform()); err == nil {
				name := req.Output.Name
				if name == "" {
					name = "answer"
				}
				b["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": name, "schema": view, "strict": pol.Strict}}
				described = false
			}
		case model.StructuredJSONObject:
			b["text"] = map[string]any{"format": map[string]any{"type": "json_object"}}
			items = append(items, said("developer", "input_text", jsonNote))
		}
		if described {
			if instructions != "" {
				instructions += "\n\n"
			}
			instructions += structout.SchemaPrompt(req.Output.Schema)
		}
	}
	b["input"] = items
	if instructions != "" {
		b["instructions"] = instructions
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object"}`)
			}
			// strict is said, false: the API's own default is true, and the schemas of an MCP server are not written for it
			tools = append(tools, map[string]any{"type": "function", "name": t.Name, "description": t.Description, "parameters": params, "strict": false})
		}
		b["tools"], b["tool_choice"] = tools, "auto"
		if req.ToolChoiceNone {
			b["tool_choice"] = "none" // D165
		}
	}
	if req.MaxOutputTokens > 0 {
		b["max_output_tokens"] = max(req.MaxOutputTokens, minOutputTokens)
	}
	applied := p.cfg.Settings.ApplyEffort(b, req.Model, req.Effort)
	// D335: a model that thinks takes no temperature. What decides is the effort this body ends up with: a fragment may map off to a level that thinks, and
	// a request that says no effort thinks. The presence penalty is never sent: whether the API takes one was not checked.
	if r, _ := b["reasoning"].(map[string]any); req.Temperature != nil && r["effort"] == "none" {
		b["temperature"] = *req.Temperature
	}
	// D334: last, so that nothing above can change it: the API is asked to store nothing, and to give the reasoning in the one form that can come back
	b["store"], b["include"] = false, []string{encrypted}
	return b, applied
}

// SendsSampling implements model.SamplingReporter: the answer is read from the body the request would have.
func (p *Provider) SendsSampling(req model.Request) (temperature, presencePenalty bool) {
	b, _ := p.build(req)
	_, temperature = b["temperature"]
	_, presencePenalty = b["presence_penalty"]
	return temperature, presencePenalty
}

// Complete implements model.Provider.
func (p *Provider) Complete(ctx context.Context, req model.Request, onDelta func(model.Delta)) (*model.Response, error) {
	body, applied := p.build(req)
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	rctx, cancelReq := context.WithCancel(ctx) // cancelled by the idle watch (D46)
	defer cancelReq()
	hr, err := http.NewRequestWithContext(rctx, http.MethodPost, p.cfg.BaseURL+"/responses", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "text/event-stream, application/json")
	if p.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	observability.InjectIfAllowed(ctx, hr.Header) // only when the harness says this provider may receive it (D57)
	req.Watch.Sent()
	resp, err := p.cfg.HTTP.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &model.Error{Code: "canceled"}
		}
		return nil, &model.Error{Code: "transport", Retryable: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10)) // read to classify it (D40), never kept
		return nil, model.ClassifyHTTP(resp.StatusCode, resp.Header, body, time.Now())
	}
	idle := model.NewIdleWatch(p.idle(), cancelReq)
	defer idle.Stop()
	a := &answer{onDelta: onDelta, limit: model.StreamLimit(p.cfg.MaxStreamBytes)}
	stream := idle.Wrap(resp.Body)
	if mt, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";"); strings.EqualFold(strings.TrimSpace(mt), "application/json") {
		err = a.readJSON(stream) // a server that ignored stream: true; nothing is streamed, so the first output stays absent (D54)
	} else {
		a.watch = req.Watch
		err = a.readStream(stream)
	}
	if errors.Is(err, errCutShort) {
		return nil, idle.StreamError(ctx)
	}
	if err != nil {
		return nil, err
	}
	req.Watch.Done()
	out, err := a.response(p.cfg.NewMessageID())
	if err != nil {
		return nil, err
	}
	out.Usage.EffortRequested, out.Usage.EffortApplied = req.Effort, applied
	// the answer is complete: what is left of the body is read so that the connection can be used again, and is not waited for
	idle.Stop()
	drain := model.NewIdleWatch(drainWait, cancelReq)
	defer drain.Stop()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return out, nil
}

// errCutShort: the body ended, or could not be read further, before the answer did. The caller knows whether the run, the silence or the connection ended it.
var errCutShort = errors.New("the stream ended before the answer did")

// readJSON reads the one response of a server that does not stream.
func (a *answer) readJSON(r io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(r, int64(a.held())+1))
	if err != nil {
		return errCutShort
	}
	if len(raw) > a.held() {
		return model.RunawayError("the response body is longer than the limit") // D60
	}
	var final wireResponse
	if err := json.Unmarshal(raw, &final); err != nil {
		return model.DecodeError("the response body is not JSON")
	}
	return a.end(&final, final.Status)
}

// readStream reads the events until the one that ends the answer.
//
// The bounds are those of D60, D174, D198 and D201, with one difference of this API's: it says everything again. A text comes in deltas, then whole in three
// done events and once more in the final response, which, like the first two events, also repeats the instructions and the tools of the request. So what the
// model wrote is counted once, from the deltas (and an item that came without any), against the limit; the events that repeat are not counted as padding; and
// one event may be longer than the limit, up to four times.
//
// While the model thinks the stream has keepalives, a comment line (": keep-alive") and an event of the type "keepalive": neither says anything of the answer,
// and either, like every byte that is read, starts the idle time again (D336).
func (a *answer) readStream(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), a.held()+64)
	var data []string
	total, event, repeated, carrying := 0, 0, 0, 0 // all the bytes; those of the event being held; those of the events that repeat; the events that carried something
	flush := func() error {
		if len(data) == 0 {
			event = 0
			return nil
		}
		payload := strings.Join(data, "\n")
		size := event
		data, event = nil, 0
		if strings.TrimSpace(payload) == "[DONE]" {
			return nil
		}
		before := a.payload
		repeats, err := a.event([]byte(payload))
		if err != nil {
			return err
		}
		if a.payload > before {
			carrying++
		}
		if repeats {
			repeated += size
		}
		if a.payload > a.limit {
			return model.RunawayError("the answer is longer than the limit")
		}
		return nil
	}
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		total += len(line) + 1
		event += len(line)
		if event > a.held() || total > 16*a.limit {
			return model.RunawayError("the stream is longer than the limit")
		}
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
			if a.final != nil {
				return nil
			}
			if total-a.payload-repeated > a.limit+perChunk*carrying {
				return model.RunawayError("the stream is longer than the limit")
			}
		case strings.HasPrefix(line, "data:"): // an event: line says what the data says itself, and one that begins with a colon is a comment
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		return model.RunawayError("a line of the stream is longer than the limit")
	}
	if sc.Err() == nil {
		if err := flush(); err != nil { // the last event may lack its blank line
			return err
		}
	}
	if a.final == nil {
		return errCutShort // D336: no event said that the answer was over; it is not an answer, whatever it holds
	}
	return nil
}
