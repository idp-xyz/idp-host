package harness

// The ids of tool calls (ADR-0001 D323, D324). A provider makes them up, and nothing keeps it from using one twice, in an answer, in a run or in a
// thread; the HOST keys the records of a run, the answers of a thread and its own tables by them. An id that is new is kept byte for byte.

import (
	"strings"

	"idp-host/internal/agui"
	"idp-host/internal/model"
)

const toolMessagePrefix = "tool_"

// freshCallIDs gives a call whose id was used before (by an earlier call of this answer, a call or an answer of the thread, or a message whose id is the
// one the call's answer would have) an id of the HOST's. It is made before anything of the call is judged, written or shown, so that the message, the
// record, the events, the answer and what is sent back to a provider all have the one id.
func (t *turn) freshCallIDs(calls []agui.ToolCall) []agui.ToolCall {
	if len(calls) == 0 {
		return calls
	}
	used := map[string]bool{"": true}
	for _, m := range t.messages {
		for _, c := range m.ToolCalls {
			used[c.ID] = true
		}
		used[m.ToolCallID] = true
		if id, ok := strings.CutPrefix(m.ID, toolMessagePrefix); ok {
			used[id] = true
		}
	}
	out := make([]agui.ToolCall, len(calls))
	for i, c := range calls {
		if used[c.ID] {
			c.ID = model.NewID("call")
			t.h.Log.Info("the provider used the id of a tool call twice; the call got another", "run", t.claim.RunID, "step", t.step, "toolCall", c.ID)
		}
		used[c.ID] = true
		out[i] = c
	}
	return out
}

// toolMessageID is the id of the message that answers a call: tool_<call id> or, where the thread has a message of that id (the call was stored with an
// id of an earlier run before the HOST looked at them), one of its own. It is chosen before the answer is written, because the event of the answer names it.
// Nothing finds an answer by the form of its id: calls and answers are paired by toolCallId.
func (t *turn) toolMessageID(callID string) string {
	id := toolMessagePrefix + callID
	for _, m := range t.messages {
		if m.ID == id {
			return model.NewID("tool")
		}
	}
	return id
}
