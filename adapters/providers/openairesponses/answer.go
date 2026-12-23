package openairesponses

// The answer as it comes in: its events, and what they add up to.

import (
	"encoding/json"
	"sort"
	"strings"

	"idp-host/internal/agui"
	"idp-host/internal/model"
)

type wireItem struct {
	Type             string          `json:"type"`
	Status           string          `json:"status"`
	CallID           string          `json:"call_id"`
	Name             string          `json:"name"`
	Arguments        string          `json:"arguments"`
	Summary          json.RawMessage `json:"summary"`
	EncryptedContent string          `json:"encrypted_content"`
	Content          []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type wireResponse struct {
	Status            string `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error  json.RawMessage `json:"error"`
	Output []wireItem      `json:"output"`
	Usage  *struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		InputTokensDetails *struct {
			CachedTokens     *int `json:"cached_tokens"`
			CacheWriteTokens *int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
}

// slot is one output item, by its place in the answer.
type slot struct {
	call *agui.ToolCall  // a function call
	item json.RawMessage // a reasoning item that is done
}

// answer adds up the events of one response.
type answer struct {
	onDelta func(model.Delta)
	watch   *model.Stopwatch // nil for an answer that was not streamed
	limit   int

	text    strings.Builder
	last    int           // the output index of the message whose text came last
	slots   map[int]*slot // every item something was taken from: what the done events and the final response repeat of it is passed over
	refused bool
	halfway bool // an item came to its end incomplete
	payload int  // the bytes the model wrote
	final   *wireResponse
	status  string
}

// held is the most one event may hold: the final response has the whole answer in it, and the request's tools.
func (a *answer) held() int { return 4 * a.limit }

func (a *answer) slot(i int) *slot {
	if a.slots == nil {
		a.slots = map[int]*slot{}
	}
	if a.slots[i] == nil {
		a.slots[i] = &slot{}
	}
	return a.slots[i]
}

// say adds text of the message at output index i. The messages of one answer are parted by an empty line, which is streamed like the rest.
func (a *answer) say(i int, text string) {
	if text == "" {
		return
	}
	if a.text.Len() > 0 && i != a.last {
		text = messageBreak + text
	}
	a.last = i
	a.slot(i)
	a.text.WriteString(text)
	a.payload += len(text)
	a.watch.Text()
	if a.onDelta != nil {
		a.onDelta(model.Delta{Text: text})
	}
}

// event takes one event of the stream. repeats says that it is one of those that say again what the request or the earlier events said.
func (a *answer) event(raw []byte) (repeats bool, err error) {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return false, model.DecodeError("a stream event is not JSON")
	}
	decode := func(v any) bool { return json.Unmarshal(raw, v) == nil }
	bad := model.DecodeError("a stream event does not have the shape of its type")
	switch head.Type {
	case "response.output_text.delta", "response.function_call_arguments.delta":
		var e struct {
			OutputIndex int    `json:"output_index"`
			Delta       string `json:"delta"`
		}
		if !decode(&e) {
			return false, bad
		}
		if head.Type == "response.output_text.delta" {
			a.say(e.OutputIndex, e.Delta)
			return false, nil
		}
		s := a.slot(e.OutputIndex)
		if s.call == nil {
			s.call = &agui.ToolCall{Type: "function"}
		}
		s.call.Function.Arguments += e.Delta
		a.payload += len(e.Delta)
		a.watch.Output()
	case "response.output_item.added", "response.output_item.done":
		var e struct {
			OutputIndex int      `json:"output_index"`
			Item        wireItem `json:"item"`
		}
		if !decode(&e) {
			return false, bad
		}
		if head.Type == "response.output_item.done" {
			a.done(e.OutputIndex, e.Item)
			return true, nil
		}
		switch e.Item.Type {
		case "function_call": // D55: a call is built from here on, not from its done event: the limit may stop the answer before that one
			a.done(e.OutputIndex, e.Item)
		case "reasoning":
			a.watch.Output() // the model has begun; its encrypted content is not whole before the done event, and nothing is taken of it
		}
	case "response.refusal.delta", "response.refusal.done":
		a.refused = true
	case "response.completed", "response.incomplete", "response.failed":
		var e struct {
			Response wireResponse `json:"response"`
		}
		if !decode(&e) {
			return false, bad
		}
		return true, a.end(&e.Response, strings.TrimPrefix(head.Type, "response."))
	case "error": // flat ({type: error, code, message}) or with an error object
		var e struct {
			Error json.RawMessage `json:"error"`
		}
		_ = decode(&e)
		if len(e.Error) > 0 && string(e.Error) != "null" {
			raw = e.Error
		}
		return false, classify(raw)
	case "response.created", "response.queued", "response.in_progress", "response.content_part.added", "response.content_part.done", "response.output_text.done", "response.function_call_arguments.done":
		return true, nil
	}
	return false, nil // an event of a type this adapter does not know says nothing it could use: a keepalive, for one
}

// done takes an output item that is whole, or a call that begins. What the deltas said already is not taken again. An item the output limit cut has a done
// event too, with half its arguments and the status incomplete.
func (a *answer) done(i int, it wireItem) {
	a.halfway = a.halfway || it.Status == "incomplete"
	switch it.Type {
	case "message":
		for _, part := range it.Content {
			a.refused = a.refused || part.Type == "refusal"
		}
		if a.slots[i] != nil {
			return
		}
		for _, part := range it.Content {
			if part.Type == "output_text" {
				a.say(i, part.Text)
			}
		}
	case "function_call":
		s := a.slot(i)
		if s.call == nil {
			s.call = &agui.ToolCall{Type: "function"}
		}
		if s.call.Function.Name == "" {
			s.call.ID, s.call.Function.Name = it.CallID, it.Name
			a.payload += len(it.Name)
			a.watch.Output()
		}
		if s.call.Function.Arguments == "" {
			s.call.Function.Arguments = it.Arguments
			a.payload += len(it.Arguments)
		}
	case "reasoning":
		if a.slots[i] != nil || it.EncryptedContent == "" {
			return // an item without its content is of no use: nothing is stored that its id could mean
		}
		summary := it.Summary
		if len(summary) == 0 || string(summary) == "null" {
			summary = json.RawMessage("[]")
		}
		item, err := json.Marshal(map[string]any{"type": "reasoning", "summary": summary, "encrypted_content": it.EncryptedContent})
		if err != nil {
			return
		}
		a.slot(i).item = item
		a.payload += len(it.EncryptedContent)
		a.watch.Output()
	}
}

// end takes the final response: what only it has of the items, the usage and how the answer ended.
func (a *answer) end(final *wireResponse, status string) error {
	if final.Status != "" {
		status = final.Status
	}
	a.final, a.status = final, status
	if status == "failed" || (status != "completed" && len(final.Error) > 0 && string(final.Error) != "null") {
		return classify(final.Error)
	}
	for i, it := range final.Output {
		a.halfway = a.halfway || it.Status == "incomplete"
		if a.slots[i] == nil {
			a.done(i, it)
		}
	}
	return nil
}

// response is the answer the events add up to (D336).
func (a *answer) response(msgID string) (*model.Response, error) {
	reason := ""
	if d := a.final.IncompleteDetails; d != nil && a.status != "completed" {
		reason = d.Reason
	}
	if a.refused || reason == "content_filter" {
		// not "other": that would end the run as completed, with an empty answer or half of one. The provider's policy refused; it is not offered to another (D56)
		return nil, &model.Error{Code: model.CodeProviderError, Fault: model.FaultPolicy, Detail: "the model refused, or the provider's content filter stopped the answer"}
	}
	// an item that is incomplete makes the answer a cut one also where the response gives no reason, or says that it is completed: its call is not one to run
	cut := reason == "max_output_tokens" || (a.halfway && reason == "")
	whole := a.status == "completed" && !cut
	out := &model.Response{Message: agui.Message{ID: msgID, Role: agui.RoleAssistant, Content: a.text.String()}, StopReason: model.StopOther, Usage: a.usage()}
	order := make([]int, 0, len(a.slots))
	for i := range a.slots {
		order = append(order, i)
	}
	sort.Ints(order)
	for _, i := range order {
		s := a.slots[i]
		if s.item != nil {
			out.ReasoningItems = append(out.ReasoningItems, s.item)
		}
		if s.call == nil || (!whole && !cut) {
			continue // an answer that stopped for a reason this adapter does not know may have been writing the call: it is not run
		}
		c := *s.call
		if c.ID == "" {
			c.ID = model.NewID("call") // D323
		}
		if strings.TrimSpace(c.Function.Arguments) == "" {
			c.Function.Arguments = "{}"
		}
		// the cut comes before the arguments are looked at: those of the call the limit stopped are cut, valid JSON or not, and the host drops the call (D55)
		if !cut && (c.Function.Name == "" || !json.Valid([]byte(c.Function.Arguments))) {
			return nil, &model.Error{Code: "schema"}
		}
		out.Message.ToolCalls = append(out.Message.ToolCalls, c)
	}
	switch {
	case cut:
		out.StopReason = model.StopLength
	case whole && len(out.Message.ToolCalls) > 0:
		out.StopReason = model.StopToolCalls
	case whole:
		out.StopReason = model.StopEnd
	}
	return out, nil
}

func (a *answer) usage() model.Usage {
	u := a.final.Usage
	if u == nil {
		return model.Usage{}
	}
	out := model.Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens} // the input is the whole prompt, what came from the cache included (D54)
	if d := u.InputTokensDetails; d != nil {
		out.CachedTokens, out.CacheCreationTokens = d.CachedTokens, d.CacheWriteTokens
	}
	if d := u.OutputTokensDetails; d != nil {
		out.ReasoningTokens = d.ReasoningTokens
	}
	return out
}

// classify is model.ClassifyStreamError for the error of a response that failed or of an error event, with the codes of this API that mean something to the
// HOST. One about an image or about a reasoning item is what the API says with a 400 when it notices before the stream begins, and becomes one: the HOST's
// nets (D209, D332) look for the status.
func classify(raw json.RawMessage) *model.Error {
	var f struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &f)
	e := model.ClassifyStreamError(raw)
	switch code := strings.ToLower(f.Code); {
	case strings.Contains(code, "policy"):
		return &model.Error{Code: model.CodeProviderError, Fault: model.FaultPolicy, Detail: e.Detail}
	case strings.Contains(code, "image") || code == invalidItem:
		return &model.Error{Code: "status", Status: 400, Detail: e.Detail}
	}
	return e
}
