package fakemodel

// The double's OpenAI Responses wire, POST /v1/responses (idp-host D331 to D336). It is as strict as the real API where that was measured (a temperature
// while thinking, a limit under 16, an effort that does not exist, an encrypted content that was altered, json_object without the word in the input, calls and
// outputs that do not pair), and stricter where the HOST promises something: store is false, include is there, and a top-level key the HOST does not send is
// refused. The events come in the order the real API sends them, each with its event: line; a reasoning item is added with only the beginning of its
// encrypted content, and keepalives of both forms come before it is done.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// responsesKeys are the top-level keys a request of the HOST may have.
var responsesKeys = []string{"model", "instructions", "input", "tools", "tool_choice", "reasoning", "temperature", "max_output_tokens", "text", "stream", "store", "include", "service_tier"}

// responsesReasoning is how many reasoning tokens the double says an answer that thought cost; it is also what an item adds to the input when it comes back.
// The messages count ten tokens each, so the last digit of the input is the number of items that came back: a test that sees only the usage can tell.
const responsesReasoning = 41

type respItem struct {
	Type             string          `json:"type"`
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	CallID           string          `json:"call_id"`
	Name             string          `json:"name"`
	Arguments        string          `json:"arguments"`
	Output           *string         `json:"output"`
	EncryptedContent string          `json:"encrypted_content"`
}

type respRequest struct {
	Model        string     `json:"model"`
	Instructions string     `json:"instructions"`
	Input        []respItem `json:"input"`
	Tools        []struct {
		Type   string `json:"type"`
		Name   string `json:"name"`
		Strict *bool  `json:"strict"`
	} `json:"tools"`
	ToolChoice json.RawMessage `json:"tool_choice"`
	Reasoning  *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Temperature     *float64 `json:"temperature"`
	MaxOutputTokens *int     `json:"max_output_tokens"`
	Text            *struct {
		Format *struct {
			Type string `json:"type"`
			answerSchema
		} `json:"format"`
	} `json:"text"`
	Stream  bool     `json:"stream"`
	Store   *bool    `json:"store"`
	Include []string `json:"include"`
}

func (r *respRequest) effort() string {
	if r.Reasoning == nil || r.Reasoning.Effort == "" {
		return "medium" // V1: the default
	}
	return r.Reasoning.Effort
}

// ItemsBack is how many reasoning items each request on /v1/responses gave back, in order, the refused ones included.
func (s *Server) ItemsBack() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.itemsBack...)
}

// EncryptedItems is every encrypted content the double made on /v1/responses, in order.
func (s *Server) EncryptedItems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.encrypted...)
}

// encryptedContent is a made-up opaque text of about the length the real API has for a think of some fifty tokens, different for every n.
func encryptedContent(n int) string {
	var b []byte
	sum := sha256.Sum256([]byte(fmt.Sprintf("reasoning %d", n)))
	for len(b) < 2200 {
		b = append(b, sum[:]...)
		sum = sha256.Sum256(sum[:])
	}
	return "gAAAA" + base64.RawURLEncoding.EncodeToString(b)
}

func respError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": code, "message": message, "param": nil}})
}

// checkResponses applies the rules to a request; it returns the code and the message of the 400, "" when the request is fine.
func (s *Server) checkResponses(raw []byte, req *respRequest) (code, message string) {
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &keys)
	for k := range keys {
		if !slices.Contains(responsesKeys, k) {
			return "unknown_parameter", "Unknown parameter: '" + k + "' (the HOST does not send it)."
		}
	}
	switch {
	case req.Store == nil || *req.Store:
		return "store_assert", "store must be false in every request of the HOST."
	case !slices.Contains(req.Include, "reasoning.encrypted_content"):
		return "include_assert", "include must name reasoning.encrypted_content in every request of the HOST."
	case !slices.Contains([]string{"none", "low", "medium", "high", "xhigh"}, req.effort()):
		return "unsupported_value", "Unsupported value: '" + req.effort() + "' is not supported with this model."
	case req.Temperature != nil && req.effort() != "none":
		return "unsupported_parameter", "Unsupported parameter: 'temperature' is not supported with this model."
	case req.MaxOutputTokens != nil && *req.MaxOutputTokens < 16:
		return "integer_below_min_value", "Invalid 'max_output_tokens': integer below minimum value."
	}
	for _, t := range req.Tools {
		if t.Type != "function" || t.Name == "" || t.Strict == nil {
			return "invalid_tool", "a function tool is flat: type, name, description, parameters, strict."
		}
	}
	if req.Text != nil && req.Text.Format != nil && req.Text.Format.Type == "json_object" {
		said := false
		for _, it := range req.Input {
			said = said || (it.Role != "" && strings.Contains(strings.ToLower(string(it.Content)), "json"))
		}
		if !said {
			return "json_assert", "Response input messages must contain the word 'json' in some form to use 'text.format' of type 'json_object'."
		}
	}
	called, answered := map[string]bool{}, map[string]bool{}
	for i, it := range req.Input {
		switch it.Type {
		case "function_call":
			if it.CallID == "" || it.Name == "" || called[it.CallID] {
				return "call_assert", "a function_call needs a name and a call_id of its own."
			}
			called[it.CallID] = true
		case "function_call_output":
			if !called[it.CallID] || it.Output == nil {
				return "call_assert", "No tool call found for function call output with call_id " + it.CallID + "."
			}
			answered[it.CallID] = true
		case "reasoning":
			s.mu.Lock()
			known := !s.RefuseItems && slices.Contains(s.encrypted, it.EncryptedContent)
			s.mu.Unlock()
			if !known {
				return "invalid_encrypted_content", "The encrypted content for an item could not be verified."
			}
			next := i + 1
			for next < len(req.Input) && req.Input[next].Type == "reasoning" {
				next++
			}
			if next == len(req.Input) || (req.Input[next].Type != "function_call" && req.Input[next].Role != "assistant") {
				return "item_assert", "Item of type 'reasoning' was provided without its required following item."
			}
		case "", "message":
			if it.Role == "" {
				return "invalid_value", "an input item needs a type or a role."
			}
		default:
			return "invalid_value", "the HOST sends no item of type " + it.Type + "."
		}
	}
	for id := range called {
		if !answered[id] {
			return "call_assert", "No tool output found for function call " + id + "."
		}
	}
	return "", ""
}

// chatShape is the request as the Chat wire would have it, so that the scripts, the vision mode and the rest of the double read one shape.
func (r *respRequest) chatShape() (*oaiRequest, []Message) {
	out := &oaiRequest{Model: r.Model, ReasoningEffort: r.effort()}
	var msgs []Message
	add := func(m Message, content any) {
		raw, _ := json.Marshal(content)
		out.Messages = append(out.Messages, struct {
			Role             string          `json:"role"`
			Content          json.RawMessage `json:"content"`
			ReasoningContent *string         `json:"reasoning_content"`
			ToolCallID       string          `json:"tool_call_id"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}{Role: m.Role, Content: raw, ToolCallID: m.ToolCallID})
		msgs = append(msgs, m)
	}
	if r.Instructions != "" {
		add(Message{Role: "system", Content: r.Instructions}, r.Instructions)
	}
	for _, it := range r.Input {
		switch it.Type {
		case "reasoning":
		case "function_call":
			call := Call{Name: it.Name, Args: it.Arguments}
			// the calls of one answer are one assistant message, with its text when it has one
			if n := len(msgs); n > 0 && msgs[n-1].Role == "assistant" {
				msgs[n-1].ToolCalls = append(msgs[n-1].ToolCalls, call)
				continue
			}
			add(Message{Role: "assistant", ToolCalls: []Call{call}}, "")
		case "function_call_output":
			add(Message{Role: "tool", Content: *it.Output, ToolCallID: it.CallID}, *it.Output)
		default:
			var parts []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL string `json:"image_url"`
			}
			_ = json.Unmarshal(it.Content, &parts)
			text, chat, images := "", []any{}, false
			for _, p := range parts {
				if p.Type == "input_image" {
					images = true
					chat = append(chat, map[string]any{"type": "image_url", "image_url": map[string]any{"url": p.ImageURL}})
					continue
				}
				text += p.Text
				chat = append(chat, map[string]any{"type": "text", "text": p.Text})
			}
			if images {
				add(Message{Role: it.Role, Content: text}, chat)
			} else {
				add(Message{Role: it.Role, Content: text}, text)
			}
		}
	}
	return out, msgs
}

func (s *Server) responses(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBody))
	var req respRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		respError(w, 400, "invalid_json", "bad json")
		return
	}
	logRequestBody(RedactDataURLs(raw))
	back := 0
	for _, it := range req.Input {
		if it.Type == "reasoning" {
			back++
		}
	}
	limit := 0
	if req.MaxOutputTokens != nil {
		limit = *req.MaxOutputTokens
	}
	effort := ""
	if req.Reasoning != nil {
		effort = req.Reasoning.Effort
	}
	s.recordMax(limit)
	s.mu.Lock()
	s.bodies, s.efforts, s.itemsBack = append(s.bodies, string(raw)), append(s.efforts, effort), append(s.itemsBack, back)
	s.reqN++
	n := s.reqN
	s.mu.Unlock()
	thinks := req.effort() != "none"
	if s.StatusFor != nil {
		if code := s.StatusFor(req.Model, thinks && len(req.Tools) > 0, n); code != 0 {
			respError(w, code, "scripted", "scripted status")
			return
		}
	}
	if code, message := s.checkResponses(raw, &req); code != "" {
		s.mu.Lock()
		s.strict400s++
		s.mu.Unlock()
		fmt.Fprintf(LogOut, "strict-400 %s\n", code)
		respError(w, 400, code, message)
		return
	}
	if req.Text != nil && req.Text.Format != nil {
		if why := req.Text.Format.refusal(); why != "" {
			s.refuseSchema(w, "text.format.schema", why)
			return
		}
	}
	chat, msgs := req.chatShape()
	if len(msgs) == 0 {
		respError(w, 400, "invalid_value", "no input")
		return
	}
	visionReply, visionStatus, visionBody := s.vision(chat)
	if visionStatus != 0 {
		writeJSON(w, visionStatus, visionBody)
		return
	}
	var tools []string
	for _, t := range req.Tools {
		tools = append(tools, t.Name)
	}
	if string(req.ToolChoice) == `"none"` {
		tools = nil
	}
	turn := s.decide(msgs, tools)
	if visionReply != "" {
		turn = Turn{Text: visionReply}
	}
	if turn.Status != 0 {
		respError(w, turn.Status, turn.ErrorCode, "scripted failure")
		return
	}
	s.answerResponses(w, &req, turn, thinks, 10*len(msgs)+back*responsesReasoning)
}

// answerResponses writes the turn as the events of a stream, or as the one response of a request that asked for no stream.
func (s *Server) answerResponses(w http.ResponseWriter, req *respRequest, turn Turn, thinks bool, input int) {
	call := s.calls.Load()
	f, _ := w.(http.Flusher)
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(200)
	}
	seq := 0
	send := func(typ string, ev map[string]any) {
		if !req.Stream {
			return
		}
		ev["type"], ev["sequence_number"] = typ, seq
		seq++
		b, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
		if f != nil {
			f.Flush()
		}
	}
	id := fmt.Sprintf("resp_fake_%d", call)
	response := func(status string) map[string]any { // like the real one, it repeats the instructions and the tools of the request
		return map[string]any{"id": id, "object": "response", "model": req.Model, "status": status, "store": false, "instructions": req.Instructions, "tools": req.Tools,
			"error": nil, "incomplete_details": nil, "output": []any{}, "usage": nil}
	}
	send("response.created", map[string]any{"response": response("in_progress")})
	send("response.in_progress", map[string]any{"response": response("in_progress")})
	output := []any{}
	reasoning := 0
	if thinks {
		reasoning = responsesReasoning
		s.mu.Lock()
		whole := encryptedContent(len(s.encrypted) + 1)
		s.encrypted = append(s.encrypted, whole)
		s.mu.Unlock()
		item := func(enc string) map[string]any {
			return map[string]any{"type": "reasoning", "id": fmt.Sprintf("rs_fake_%d", call), "summary": []any{}, "content": []any{}, "encrypted_content": enc}
		}
		send("response.output_item.added", map[string]any{"output_index": 0, "item": item(whole[:len(whole)/2])})
		if req.Stream { // V19: the two forms of a keepalive while it thinks
			_, _ = io.WriteString(w, ": keep-alive\n\n")
		}
		send("keepalive", map[string]any{})
		send("response.output_item.done", map[string]any{"output_index": 0, "item": item(whole)})
		output = append(output, item(whole))
	}
	if turn.Text != "" || turn.Refusal != "" {
		idx, mid := len(output), fmt.Sprintf("msg_fake_%d", call)
		part := map[string]any{"type": "output_text", "text": turn.Text, "annotations": []any{}}
		if turn.Refusal != "" {
			part = map[string]any{"type": "refusal", "refusal": turn.Refusal}
		}
		at := func(ev map[string]any) map[string]any {
			ev["output_index"], ev["content_index"], ev["item_id"] = idx, 0, mid
			return ev
		}
		send("response.output_item.added", map[string]any{"output_index": idx, "item": map[string]any{"type": "message", "id": mid, "role": "assistant", "status": "in_progress", "content": []any{}}})
		if turn.Refusal != "" {
			send("response.content_part.added", at(map[string]any{"part": map[string]any{"type": "refusal", "refusal": ""}}))
			for _, piece := range split(turn.Refusal, 5) {
				send("response.refusal.delta", at(map[string]any{"delta": piece}))
			}
			send("response.refusal.done", at(map[string]any{"refusal": turn.Refusal}))
		} else {
			send("response.content_part.added", at(map[string]any{"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}))
			for _, piece := range split(turn.Text, 5) {
				send("response.output_text.delta", at(map[string]any{"delta": piece, "logprobs": []any{}}))
			}
			send("response.output_text.done", at(map[string]any{"text": turn.Text}))
		}
		if turn.Broken {
			return // the connection ends and nothing said the answer had
		}
		send("response.content_part.done", at(map[string]any{"part": part}))
		done := map[string]any{"type": "message", "id": mid, "role": "assistant", "status": "completed", "content": []any{part}}
		send("response.output_item.done", map[string]any{"output_index": idx, "item": done})
		output = append(output, done)
	}
	for i, c := range turn.ToolCalls {
		idx, fid := len(output), fmt.Sprintf("fc_fake_%d_%d", call, i)
		item := func(status, args string) map[string]any {
			return map[string]any{"type": "function_call", "id": fid, "call_id": c.id(fmt.Sprintf("%s_%d_%d", s.callPrefix(), call, i)), "name": c.Name, "status": status, "arguments": args}
		}
		send("response.output_item.added", map[string]any{"output_index": idx, "item": item("in_progress", "")})
		for _, piece := range split(c.Args, 4) {
			send("response.function_call_arguments.delta", map[string]any{"output_index": idx, "item_id": fid, "delta": piece})
		}
		status := "completed"
		if turn.CutOff && i == len(turn.ToolCalls)-1 {
			status = "incomplete" // V21: the limit came while this call was written: its item is done all the same, with half its arguments
		}
		send("response.function_call_arguments.done", map[string]any{"output_index": idx, "item_id": fid, "arguments": c.Args})
		send("response.output_item.done", map[string]any{"output_index": idx, "item": item(status, c.Args)})
		output = append(output, item(status, c.Args))
	}
	if turn.Broken {
		return
	}
	completion := 7
	if turn.Completion > 0 {
		completion = turn.Completion
	}
	final := response("completed")
	final["output"] = output
	final["usage"] = map[string]any{"input_tokens": input, "output_tokens": completion + reasoning, "total_tokens": input + completion + reasoning,
		"input_tokens_details": map[string]any{"cached_tokens": 0, "cache_write_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": reasoning}}
	typ := "response.completed"
	switch {
	case turn.Failed != "":
		typ, final["status"], final["error"] = "response.failed", "failed", map[string]any{"code": turn.Failed, "message": "scripted failure"}
	case turn.CutOff:
		typ, final["status"], final["incomplete_details"] = "response.incomplete", "incomplete", map[string]any{"reason": "max_output_tokens"}
	case turn.Incomplete != "":
		typ, final["status"], final["incomplete_details"] = "response.incomplete", "incomplete", map[string]any{"reason": turn.Incomplete}
	}
	if !req.Stream {
		writeJSON(w, 200, final)
		return
	}
	send(typ, map[string]any{"response": final})
}
