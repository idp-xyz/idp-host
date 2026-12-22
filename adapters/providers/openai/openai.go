// Package openai is the model adapter for OpenAI-compatible Chat Completions endpoints (OpenAI,
// vLLM, sglang, llama.cpp, Ollama, Qwen/DashScope, DeepSeek, ...): streaming SSE, tool calls,
// usage, and the optional reasoning_content some servers emit.
package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/internal/observability"
	"idp-host/internal/structout"
)

// Config of one OpenAI-compatible provider.
type Config struct {
	Name    string
	BaseURL string // .../v1
	APIKey  string
	HTTP    *http.Client
	// UsageInStream asks for usage in the last streamed chunk (stream_options.include_usage).
	// Servers that reject stream_options need it off.
	UsageInStream bool
	// MaxTokensField is "max_tokens" (default; compatible servers) or "max_completion_tokens".
	MaxTokensField string
	// NewMessageID mints assistant message ids (tests inject a deterministic one).
	NewMessageID func() string
	// IdleTimeout is how long a response may stay silent between two reads before the request is cancelled and the call
	// fails as a retryable transport error (D46); zero means model.DefaultIdleTimeout.
	IdleTimeout time.Duration
	// MaxStreamBytes bounds the bytes of one streamed answer; zero means model.MaxResponse. Tests inject a small one.
	MaxStreamBytes int
	// ReasoningEffort declares that the models of this provider take the reasoning_effort field (D63-2: OpenAI's reasoning models,
	// DeepSeek's none/low/high/max). Without it the field is never sent: a model that does not know it may refuse the request.
	ReasoningEffort bool
	// Settings is what the operator says about the models' thinking effort and structured answers (D127, D129).
	Settings model.ProviderSettings
	// AllowPlainHTTP permits http:// to non-loopback hosts (development only).
	AllowPlainHTTP bool
	// ReasoningRoundTrip declares that the provider wants its reasoning back (DeepSeek: reasoning_content on every earlier assistant message of a
	// request that carries tools, D174). Only then does the adapter send Request.Reasoning; a local llama.cpp or vLLM never gets it, because its chat
	// template may render it into the prompt.
	ReasoningRoundTrip bool
}

// Provider implements model.Provider.
type Provider struct{ cfg Config }

// New validates the configuration and returns the provider.
func New(cfg Config) (*Provider, error) {
	base, err := model.CheckEndpoint(cfg.BaseURL, cfg.AllowPlainHTTP)
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", cfg.Name, err)
	}
	cfg.BaseURL = base
	if cfg.ReasoningEffort {
		// the old switch (D63-2): every model of the provider takes reasoning_effort. It fills in the effort of every entry that has none of its own
		// (an entry that only says how to ask for a structured answer must not shadow it) and is the entry of the models no entry matches. off is a
		// true off ("none"): it must never turn thinking on, and an off release may have tools (D142). An operator whose older reasoning models refuse
		// "none" writes the fragment per model.
		legacy := map[string]map[string]any{}
		for _, level := range []string{model.EffortLow, model.EffortMedium, model.EffortHigh} {
			legacy[level] = map[string]any{"reasoning_effort": level}
		}
		legacy[model.EffortOff] = map[string]any{"reasoning_effort": "none"}
		models := append([]model.ModelSettings(nil), cfg.Settings.Models...)
		for i := range models {
			if len(models[i].Effort) == 0 {
				models[i].Effort = legacy
			}
		}
		cfg.Settings.Models = append(models, model.ModelSettings{Match: "*", Effort: legacy})
	}
	if cfg.HTTP == nil {
		return nil, errors.New("http client required")
	}
	if cfg.MaxTokensField == "" {
		cfg.MaxTokensField = "max_tokens"
	}
	if cfg.MaxTokensField != "max_tokens" && cfg.MaxTokensField != "max_completion_tokens" {
		return nil, errors.New("maxTokensField must be max_tokens or max_completion_tokens")
	}
	if cfg.NewMessageID == nil {
		cfg.NewMessageID = model.NewMessageID
	}
	return &Provider{cfg: cfg}, nil
}

// idle is the silence a response may keep (D46).
func (p *Provider) idle() time.Duration {
	if p.cfg.IdleTimeout > 0 {
		return p.cfg.IdleTimeout
	}
	return model.DefaultIdleTimeout
}

// Name implements model.Provider.
func (p *Provider) Name() string { return p.cfg.Name }

type wireMessage struct {
	Role             string         `json:"role"`
	Content          any            `json:"content"` // *string, or the parts of a user message that carries images (D202)
	ReasoningContent *string        `json:"reasoning_content,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type wirePart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *wireImageURL `json:"image_url,omitempty"`
}

type wireImageURL struct {
	URL string `json:"url"`
}

// base64RE: what the HOST encodes an image with; a value that is not that is not put in a data URL.
var base64Safe = func(s string) bool {
	if s == "" || len(s)%4 != 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
		case c == '=' && i >= len(s)-2:
		default:
			return false
		}
	}
	return true
}

// userContent is the content of a user message: its text, and the images given for it (D202) after the text, as image_url parts with data URLs.
// An image of any type but png and jpeg, or whose encoding is not base64, is left out.
func userContent(text string, images []model.Image) any {
	var parts []wirePart
	for _, im := range images {
		if (im.MediaType != "image/png" && im.MediaType != "image/jpeg") || !base64Safe(im.Base64) {
			continue
		}
		parts = append(parts, wirePart{Type: "image_url", ImageURL: &wireImageURL{URL: "data:" + im.MediaType + ";base64," + im.Base64}})
	}
	if len(parts) == 0 {
		return str(text)
	}
	if text != "" {
		parts = append([]wirePart{{Type: "text", Text: text}}, parts...)
	}
	return parts
}

type wireToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

func str(s string) *string { return &s }

func (p *Provider) body(req model.Request, stream bool) map[string]any {
	b, _ := p.build(req, stream)
	return b
}

// build is the request body and the effort level whose fragment it carries ("" when none).
func (p *Provider) build(req model.Request, stream bool) (map[string]any, string) {
	msgs := make([]any, 0, len(req.Messages)+1)
	instructions := req.Instructions
	var responseFormat any
	if req.Output != nil {
		// D129: the provider is asked to constrain its answer as far as the operator says it can; where it is not (or only to write JSON), the
		// schema is described in the prompt. The HOST validates the answer against the full schema whatever happens here.
		pol := p.cfg.Settings.StructuredFor(req.Model)
		switch pol.Mode {
		case model.StructuredJSONSchema:
			if view, _, err := structout.View(req.Output.Schema, pol.Transform()); err == nil {
				name := req.Output.Name
				if name == "" {
					name = "answer"
				}
				responseFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": name, "schema": view, "strict": pol.Strict}}
				break
			}
			fallthrough
		case model.StructuredJSONObject:
			if pol.Mode == model.StructuredJSONObject {
				responseFormat = map[string]any{"type": "json_object"}
			}
			fallthrough
		default:
			if instructions != "" {
				instructions += "\n\n"
			}
			instructions += structout.SchemaPrompt(req.Output.Schema)
		}
	}
	if instructions != "" {
		msgs = append(msgs, wireMessage{Role: "system", Content: str(instructions)})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case agui.RoleDeveloper, agui.RoleSystem:
			msgs = append(msgs, wireMessage{Role: "system", Content: str(m.Content)})
		case agui.RoleUser:
			msgs = append(msgs, wireMessage{Role: "user", Content: userContent(m.Content, req.Images[m.ID])})
		case agui.RoleAssistant:
			w := wireMessage{Role: "assistant"}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				w.Content = str(m.Content)
			}
			// D174: the provider's reasoning goes back on every earlier assistant message of a request that carries tools, to a provider that
			// declared it, and never otherwise (without tools it is ignored: it would only cost); never an empty or a made-up string
			if p.cfg.ReasoningRoundTrip && len(req.Tools) > 0 {
				if r := req.Reasoning[m.ID]; r != "" {
					w.ReasoningContent = str(r)
				}
			}
			for _, c := range m.ToolCalls {
				var tc wireToolCall
				tc.ID, tc.Type = c.ID, "function"
				tc.Function.Name, tc.Function.Arguments = c.Function.Name, c.Function.Arguments
				if tc.Function.Arguments == "" {
					tc.Function.Arguments = "{}"
				}
				w.ToolCalls = append(w.ToolCalls, tc)
			}
			msgs = append(msgs, w)
		case agui.RoleTool:
			content := m.Content
			if m.Error != "" && content == "" {
				content = "error: " + m.Error
			}
			msgs = append(msgs, wireMessage{Role: "tool", Content: str(content), ToolCallID: m.ToolCallID})
		}
	}
	b := map[string]any{"model": req.Model, "messages": msgs, "stream": stream}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object"}`)
			}
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": params}})
		}
		b["tools"] = tools
		b["tool_choice"] = "auto"
		if req.ToolChoiceNone {
			b["tool_choice"] = "none" // D165: the definitions stay for the tool blocks of the history; no tool is called
		}
	}
	if req.Temperature != nil {
		b["temperature"] = *req.Temperature
	}
	if req.PresencePenalty != nil {
		b["presence_penalty"] = *req.PresencePenalty // D60: only the retry of a runaway answer sets it
	}
	if req.MaxOutputTokens > 0 {
		b[p.cfg.MaxTokensField] = req.MaxOutputTokens
	}
	if responseFormat != nil {
		b["response_format"] = responseFormat
	}
	applied := p.cfg.Settings.ApplyEffort(b, req.Model, req.Effort) // D127: the operator's fragment for the model, the effort of the release
	if stream && p.cfg.UsageInStream {
		b["stream_options"] = map[string]any{"include_usage": true}
	}
	return b, applied
}

type chunk struct {
	Choices []struct {
		Index        int     `json:"index"`
		FinishReason *string `json:"finish_reason"`
		Delta        struct {
			Role             string         `json:"role"`
			Content          *string        `json:"content"`
			ReasoningContent *string        `json:"reasoning_content"`
			Reasoning        *string        `json:"reasoning"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"delta"`
		Message *struct {
			Role             string         `json:"role"`
			Content          *string        `json:"content"`
			ReasoningContent *string        `json:"reasoning_content"`
			Reasoning        *string        `json:"reasoning"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens *int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens *int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	// Timings is llama.cpp's own account of the call (D54): sent in the last chunk of a stream (and of a plain answer)
	// without any request option, in every chunk with timings_per_token. Other servers do not send it.
	Timings *struct {
		PromptN     *int     `json:"prompt_n"`
		PromptMs    *float64 `json:"prompt_ms"`
		CacheN      *int     `json:"cache_n"`
		PredictedN  *int     `json:"predicted_n"`
		PredictedMs *float64 `json:"predicted_ms"`
	} `json:"timings"`
	Error *json.RawMessage `json:"error"`
}

type accumulator struct {
	content   strings.Builder
	reasoning strings.Builder
	calls     map[int]*agui.ToolCall
	order     []int
	finish    string
	usage     model.Usage
	sawUsage  bool
	payload   int              // bytes of text, reasoning and tool calls received: what the stream limit counts (D174), not the lines around them
	watch     *model.Stopwatch // nil for a non-streamed answer: its first output is not known (D54)
}

// firstReasoning is the reasoning of a delta: reasoning_content, or reasoning when there is none (a server that sends both says the same twice).
func firstReasoning(content, reasoning *string) string {
	if content != nil && *content != "" {
		return *content
	}
	if reasoning != nil {
		return *reasoning
	}
	return ""
}

func (a *accumulator) apply(c *chunk, onDelta func(model.Delta)) {
	if c.Usage != nil {
		// prompt_tokens is the whole prompt, cached part included: cached_tokens is a share of it (OpenAI's documentation;
		// llama.cpp's usage_json_oaicompat), so nothing is added back (D54)
		cached, creation, srv := a.usage.CachedTokens, a.usage.CacheCreationTokens, a.usage.Server
		a.usage = model.Usage{PromptTokens: c.Usage.PromptTokens, CompletionTokens: c.Usage.CompletionTokens, CachedTokens: cached, CacheCreationTokens: creation, Server: srv}
		if d := c.Usage.CompletionTokensDetails; d != nil && d.ReasoningTokens != nil {
			a.usage.ReasoningTokens = *d.ReasoningTokens
		}
		if d := c.Usage.PromptTokensDetails; d != nil && d.CachedTokens != nil {
			n := *d.CachedTokens
			a.usage.CachedTokens = &n
		}
		a.sawUsage = true
	}
	if t := c.Timings; t != nil {
		st := &model.ServerTimings{PromptN: t.PromptN, PromptMs: t.PromptMs, CacheN: t.CacheN, PredictedN: t.PredictedN, PredictedMs: t.PredictedMs}
		if st.Any() {
			a.usage.Server = st
		}
	}
	for _, ch := range c.Choices {
		if ch.Index != 0 {
			continue
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			a.finish = *ch.FinishReason
		}
		if ch.Message != nil { // non-streaming shape
			if ch.Message.Content != nil {
				a.content.WriteString(*ch.Message.Content)
			}
			if r := firstReasoning(ch.Message.ReasoningContent, ch.Message.Reasoning); r != "" {
				a.reasoning.WriteString(r)
				a.payload += len(r)
			}
			for i, tc := range ch.Message.ToolCalls {
				idx := i
				a.call(idx, tc)
			}
			continue
		}
		d := ch.Delta
		if d.Content != nil && *d.Content != "" {
			a.content.WriteString(*d.Content)
			a.payload += len(*d.Content)
			a.watch.Text()
			if onDelta != nil {
				onDelta(model.Delta{Text: *d.Content})
			}
		}
		if r := firstReasoning(d.ReasoningContent, d.Reasoning); r != "" { // D174: one of the two spellings per delta, never both
			a.reasoning.WriteString(r)
			a.payload += len(r)
			a.watch.Output()
			if onDelta != nil {
				onDelta(model.Delta{Reasoning: r})
			}
		}
		for i, tc := range d.ToolCalls {
			idx := i
			if tc.Index != nil {
				idx = *tc.Index
			}
			if tc.ID != "" || tc.Function.Name != "" || tc.Function.Arguments != "" {
				a.watch.Output() // a tool call is output: its name and arguments are written by the model
			}
			a.call(idx, tc)
		}
	}
}

func (a *accumulator) call(idx int, tc wireToolCall) {
	if a.calls == nil {
		a.calls = map[int]*agui.ToolCall{}
	}
	cur := a.calls[idx]
	if cur == nil {
		cur = &agui.ToolCall{Type: "function"}
		a.calls[idx] = cur
		a.order = append(a.order, idx)
	}
	a.payload += len(tc.Function.Name) + len(tc.Function.Arguments)
	if tc.ID != "" {
		cur.ID = tc.ID
	}
	if tc.Function.Name != "" {
		cur.Function.Name += tc.Function.Name
	}
	cur.Function.Arguments += tc.Function.Arguments
}

func (a *accumulator) response(msgID string) (*model.Response, error) {
	msg := agui.Message{ID: msgID, Role: agui.RoleAssistant, Content: a.content.String()}
	sort.Ints(a.order)
	cut := a.finish == "length"
	for _, idx := range a.order {
		c := *a.calls[idx]
		if c.ID == "" {
			c.ID = model.NewID("call") // D323: unique, and of the one short form every id the HOST makes has
		}
		if strings.TrimSpace(c.Function.Arguments) == "" {
			c.Function.Arguments = "{}"
		}
		// an answer stopped by the output limit may have been writing this call: its arguments are cut, valid JSON or
		// not, and the host drops the call (D55); a finished answer with unusable arguments is a schema error
		if !cut && (c.Function.Name == "" || !json.Valid([]byte(c.Function.Arguments))) {
			return nil, &model.Error{Code: "schema"}
		}
		msg.ToolCalls = append(msg.ToolCalls, c)
	}
	stop := model.StopOther
	switch {
	case cut: // D55: whatever it carries, an answer the limit stopped is not complete
		stop = model.StopLength
	case len(msg.ToolCalls) > 0:
		stop = model.StopToolCalls
	case a.finish == "stop" || a.finish == "end_turn":
		stop = model.StopEnd
	}
	return &model.Response{Message: msg, StopReason: stop, Usage: a.usage, Reasoning: a.reasoning.String()}, nil
}

// Complete implements model.Provider with a streaming request.
func (p *Provider) Complete(ctx context.Context, req model.Request, onDelta func(model.Delta)) (*model.Response, error) {
	reqBody, applied := p.build(req, true)
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	rctx, cancelReq := context.WithCancel(ctx) // cancelled by the idle watch (D46)
	defer cancelReq()
	hr, err := http.NewRequestWithContext(rctx, http.MethodPost, p.cfg.BaseURL+"/chat/completions", bytes.NewReader(raw))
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
	watch := model.NewIdleWatch(p.idle(), cancelReq)
	defer watch.Stop()
	stream := watch.Wrap(resp.Body)
	acc := &accumulator{}
	mt := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if mt == "application/json" { // a server that ignored stream: true
		limit := model.StreamLimit(p.cfg.MaxStreamBytes)
		raw, err := io.ReadAll(io.LimitReader(stream, int64(limit)+1))
		if err != nil {
			return nil, watch.StreamError(ctx)
		}
		if len(raw) > limit {
			return nil, model.RunawayError("the response body is longer than the limit") // D60
		}
		var c chunk
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, model.DecodeError("the response body is not JSON")
		}
		if c.Error != nil {
			return nil, model.ClassifyStreamError(*c.Error)
		}
		acc.apply(&c, onDelta) // acc has no watch here: nothing was streamed, so the first output stays absent (D54)
		return stamped(acc.response(p.cfg.NewMessageID()))(req.Effort, applied)
	}
	acc.watch = req.Watch
	sc := bufio.NewScanner(stream)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var data []string
	total, event, carrying := 0, 0, 0 // all the bytes read; the bytes of the event being held until its blank line; the chunks that carried payload
	limit := model.StreamLimit(p.cfg.MaxStreamBytes)
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data, event = nil, 0
		if strings.TrimSpace(payload) == "[DONE]" {
			return nil
		}
		var c chunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			return model.DecodeError("a stream chunk is not JSON")
		}
		if c.Error != nil {
			return model.ClassifyStreamError(*c.Error) // D50: the provider's own error, inside a stream that began with 200
		}
		before := acc.payload
		acc.apply(&c, onDelta)
		if acc.payload > before {
			carrying++
		}
		if acc.payload > limit { // D174: the payload (text, reasoning, calls) is what runs away; a long think is not a runaway of the lines around it
			return model.RunawayError("the answer is longer than the limit") // D60
		}
		return nil
	}
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		total += len(line)
		// What is not payload is bounded too (D194, D198). The bytes one event holds until its blank line are bounded by the limit: that is the memory.
		// The bytes around the payload are bounded by an allowance that grows with the chunks that carry payload, 1 KiB each (a chunk of a real provider
		// is 300 bytes around a token of a few), and by the limit itself for what carries none (keep-alives, comments, padding): a long think of
		// many small chunks is no runaway, and 512 KiB of padding around one byte is.
		if line != "" {
			event += len(line)
		}
		// And all the lines together are bounded by 16 times the limit (D201): in an endless stream every chunk carries payload, the allowance above grows
		// with them, and only the payload bound would stop it, after a hundred times the limit of lines (a thousand with padding). 16 times is 128 MiB at the
		// default: 100 000 chunks of a real provider are 30 MB, a think of 65 536 tokens 20 MB.
		if event > limit || total-acc.payload > limit+1024*carrying || total > 16*limit {
			return nil, model.RunawayError("the stream is longer than the limit") // D60: an answer that does not end, not an unreadable chunk
		}
		switch {
		case line == "":
			if err := flush(); err != nil {
				return nil, err
			}
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := sc.Err(); err != nil {
		return nil, watch.StreamError(ctx)
	}
	req.Watch.Done()
	return stamped(acc.response(p.cfg.NewMessageID()))(req.Effort, applied)
}

// stamped records on a finished call which effort was asked and which level's fragment was sent.
func stamped(resp *model.Response, err error) func(requested, applied string) (*model.Response, error) {
	return func(requested, applied string) (*model.Response, error) {
		if resp != nil {
			resp.Usage.EffortRequested, resp.Usage.EffortApplied = requested, applied
		}
		return resp, err
	}
}
