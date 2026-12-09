// Package anthropic is the model adapter for the Anthropic Messages API (and servers that
// implement it): streaming events, tool_use / tool_result blocks, thinking blocks, usage.
package anthropic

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

// Version is the anthropic-version header sent.
const Version = "2023-06-01"

// DefaultMaxTokens applies when the request sets no output limit (the API requires one).
const DefaultMaxTokens = 4096

// Config of one Anthropic-style provider.
type Config struct {
	Name         string
	BaseURL      string // without /v1
	APIKey       string
	HTTP         *http.Client
	NewMessageID func() string
	// IdleTimeout is how long a response may stay silent between two reads before the request is cancelled and the call
	// fails as a retryable transport error (D46); zero means model.DefaultIdleTimeout.
	IdleTimeout time.Duration
	// MaxStreamBytes bounds the bytes of one streamed answer; zero means model.MaxResponse. Tests inject a small one.
	MaxStreamBytes int
	// AllowPlainHTTP permits http:// to non-loopback hosts (development only).
	AllowPlainHTTP bool
	// Settings is what the operator says about the models' thinking effort (request fragments, D127). A structured answer is asked for in the
	// prompt only (D129): the native modes are not used yet.
	Settings model.ProviderSettings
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
	if cfg.HTTP == nil {
		return nil, errors.New("http client required")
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

// CanForbidTools says the adapter maps model.Request.ToolChoiceNone to the provider (D165).
func (p *Provider) CanForbidTools() bool { return true }

type block map[string]any

type wireMessage struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

func (p *Provider) body(req model.Request) (map[string]any, error) {
	system := req.Instructions
	if req.Output != nil {
		if system != "" {
			system += "\n\n"
		}
		system += structout.SchemaPrompt(req.Output.Schema)
	}
	var msgs []wireMessage
	push := func(role string, b block) {
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, b)
			return
		}
		msgs = append(msgs, wireMessage{Role: role, Content: []block{b}})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case agui.RoleDeveloper, agui.RoleSystem:
			if system != "" {
				system += "\n\n"
			}
			system += m.Content
		case agui.RoleUser:
			push("user", block{"type": "text", "text": m.Content})
		case agui.RoleAssistant:
			if m.Content != "" {
				push("assistant", block{"type": "text", "text": m.Content})
			}
			for _, c := range m.ToolCalls {
				var input any = map[string]any{}
				if c.Function.Arguments != "" {
					if err := json.Unmarshal([]byte(c.Function.Arguments), &input); err != nil {
						return nil, fmt.Errorf("tool call %s: arguments are not JSON", c.ID)
					}
				}
				push("assistant", block{"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": input})
			}
			if m.Content == "" && len(m.ToolCalls) == 0 {
				push("assistant", block{"type": "text", "text": ""})
			}
		case agui.RoleTool:
			b := block{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": m.Content}
			if m.Error != "" {
				b["is_error"] = true
				if m.Content == "" {
					b["content"] = m.Error
				}
			}
			push("user", b)
		}
	}
	if len(msgs) == 0 || msgs[0].Role != "user" {
		return nil, errors.New("the conversation must start with a user message")
	}
	maxTokens := req.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	b := map[string]any{"model": req.Model, "max_tokens": maxTokens, "messages": msgs, "stream": true}
	if system != "" {
		b["system"] = system
	}
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object"}`)
			}
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": params})
		}
		b["tools"] = tools
		if req.ToolChoiceNone {
			b["tool_choice"] = map[string]any{"type": "none"} // D165
		}
	}
	if req.Temperature != nil {
		b["temperature"] = *req.Temperature
	}
	return b, nil
}

type event struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage wireUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Text  string          `json:"text"`
		Input json.RawMessage `json:"input"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *wireUsage       `json:"usage"`
	Error *json.RawMessage `json:"error"`
}

// wireUsage is the usage object of message_start and message_delta. input_tokens is only the part of the prompt AFTER the
// last cache breakpoint, so what the model holds is input_tokens + cache_read_input_tokens + cache_creation_input_tokens
// (the documentation of prompt caching); message_delta may repeat the input fields as running totals (D54).
type wireUsage struct {
	InputTokens              *int `json:"input_tokens"`
	OutputTokens             *int `json:"output_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
}

// usageAcc keeps the three input counts apart until the stream ends.
type usageAcc struct {
	in, read, creation *int
	out                int
}

func (u *usageAcc) apply(w wireUsage) {
	if w.InputTokens != nil {
		u.in = w.InputTokens
	}
	if w.CacheReadInputTokens != nil {
		u.read = w.CacheReadInputTokens
	}
	if w.CacheCreationInputTokens != nil {
		u.creation = w.CacheCreationInputTokens
	}
	if w.OutputTokens != nil {
		u.out = *w.OutputTokens
	}
}

// usage is the call's usage with PromptTokens the WHOLE prompt (D52's correction compares it with the estimate of the whole
// request; the uncached part alone would pull the factor to its floor as soon as the prompt is cached).
func (u *usageAcc) usage() model.Usage {
	n := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	return model.Usage{PromptTokens: n(u.in) + n(u.read) + n(u.creation), CompletionTokens: u.out, CachedTokens: u.read, CacheCreationTokens: u.creation}
}

type blockState struct {
	kind string
	id   string
	name string
	text strings.Builder
}

// Complete implements model.Provider with a streaming request.
func (p *Provider) Complete(ctx context.Context, req model.Request, onDelta func(model.Delta)) (*model.Response, error) {
	body, err := p.body(req)
	if err != nil {
		return nil, &model.Error{Code: "schema"}
	}
	applied := p.cfg.Settings.ApplyEffort(body, req.Model, req.Effort)
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	rctx, cancelReq := context.WithCancel(ctx) // cancelled by the idle watch (D46)
	defer cancelReq()
	hr, err := http.NewRequestWithContext(rctx, http.MethodPost, p.cfg.BaseURL+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "text/event-stream")
	hr.Header.Set("anthropic-version", Version)
	if p.cfg.APIKey != "" {
		hr.Header.Set("x-api-key", p.cfg.APIKey)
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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10)) // read to classify it (D40, D52), never kept
		return nil, model.ClassifyHTTP(resp.StatusCode, resp.Header, body, time.Now())
	}
	watch := model.NewIdleWatch(p.idle(), cancelReq)
	defer watch.Stop()
	stream := watch.Wrap(resp.Body)
	blocks := map[int]*blockState{}
	var order []int
	var ua usageAcc
	stop := ""
	sc := bufio.NewScanner(stream)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var data []string
	total := 0
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		var ev event
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return model.DecodeError("a stream event is not JSON")
		}
		switch ev.Type {
		case "error": // D50: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}
			var raw json.RawMessage
			if ev.Error != nil {
				raw = *ev.Error
			}
			return model.ClassifyStreamError(raw)
		case "message_start":
			if ev.Message != nil {
				ua.apply(ev.Message.Usage)
			}
		case "content_block_start":
			if ev.ContentBlock == nil {
				return model.DecodeError("content_block_start without a content block")
			}
			st := &blockState{kind: ev.ContentBlock.Type, id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
			st.text.WriteString(ev.ContentBlock.Text)
			if st.kind == "tool_use" && len(ev.ContentBlock.Input) > 0 && string(ev.ContentBlock.Input) != "{}" {
				st.text.Write(ev.ContentBlock.Input)
			}
			blocks[ev.Index] = st
			order = append(order, ev.Index)
			if st.kind == "tool_use" {
				req.Watch.Output() // the model has started a tool call; its name is output
			} else if st.text.Len() > 0 {
				if st.kind == "text" {
					req.Watch.Text()
				} else {
					req.Watch.Output()
				}
			}
		case "content_block_delta":
			st := blocks[ev.Index]
			if st == nil || ev.Delta == nil {
				return model.DecodeError("content_block_delta without its block or delta")
			}
			switch ev.Delta.Type {
			case "text_delta":
				st.text.WriteString(ev.Delta.Text)
				if ev.Delta.Text != "" {
					req.Watch.Text()
				}
				if onDelta != nil && st.kind == "text" {
					onDelta(model.Delta{Text: ev.Delta.Text})
				}
			case "input_json_delta":
				st.text.WriteString(ev.Delta.PartialJSON)
				if ev.Delta.PartialJSON != "" {
					req.Watch.Output()
				}
			case "thinking_delta":
				st.text.WriteString(ev.Delta.Thinking)
				if ev.Delta.Thinking != "" {
					req.Watch.Output()
				}
				if onDelta != nil {
					onDelta(model.Delta{Reasoning: ev.Delta.Thinking})
				}
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				stop = ev.Delta.StopReason
			}
			if ev.Usage != nil {
				ua.apply(*ev.Usage)
			}
		}
		return nil
	}
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		total += len(line)
		if total > model.StreamLimit(p.cfg.MaxStreamBytes) {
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
	msg := agui.Message{ID: p.cfg.NewMessageID(), Role: agui.RoleAssistant}
	var reasoning strings.Builder
	var content strings.Builder
	// the window or the output limit ended the answer (D52): a tool_use it was writing is cut (D55), valid JSON or not
	cut := stop == "max_tokens" || stop == "model_context_window_exceeded"
	for _, idx := range order {
		st := blocks[idx]
		switch st.kind {
		case "text":
			content.WriteString(st.text.String())
		case "thinking":
			reasoning.WriteString(st.text.String())
		case "tool_use":
			args := strings.TrimSpace(st.text.String())
			if args == "" {
				args = "{}"
			}
			if !cut && (st.id == "" || st.name == "" || !json.Valid([]byte(args))) {
				return nil, &model.Error{Code: "schema"}
			}
			msg.ToolCalls = append(msg.ToolCalls, agui.ToolCall{ID: st.id, Type: "function", Function: agui.FunctionCall{Name: st.name, Arguments: args}})
		}
	}
	msg.Content = content.String()
	reason := model.StopOther
	switch {
	case cut: // the window ran out in the middle of the answer (D52)
		reason = model.StopLength
	case len(msg.ToolCalls) > 0:
		reason = model.StopToolCalls
	case stop == "end_turn" || stop == "stop_sequence":
		reason = model.StopEnd
	}
	usage := ua.usage()
	usage.EffortRequested, usage.EffortApplied = req.Effort, applied
	return &model.Response{Message: msg, StopReason: reason, Usage: usage, Reasoning: reasoning.String()}, nil
}
