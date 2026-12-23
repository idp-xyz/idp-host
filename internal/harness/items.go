package harness

// The reasoning items of a provider that keeps nothing (ADR-0001 D332): OpenAI's Responses API with store false. The model reasons, the provider encrypts what it
// reasoned and hands it out, and a later step that gives it back lets the model go on from there instead of thinking it all again. It is a help and not a
// duty: a request without them is valid (D174's reasoning is the opposite: all of it or none). So they are held in memory, for the claim, and nowhere else.
// Another worker, another candidate, a run that waited for a member: there are none, and the model thinks again.

import (
	"encoding/json"
	"net/http"

	"idp-host/internal/agent"
	"idp-host/internal/model"
)

// The caps of the items held, in bytes: of one message, and of the claim. The item of a think of 20,718 tokens was measured at 249,124 characters, twelve a
// token, so one at the default output limit is some 400 KB. Variables so that tests measure them in kilobytes.
var (
	itemsMessageCap = 1 << 20
	itemsClaimCap   = 4 << 20
)

// itemBytesPerToken is the rough cost of an item whose tokens the provider did not say.
const itemBytesPerToken = 12

// heldItems are the items of one assistant message, and who made them.
type heldItems struct {
	by     string // provider/model: only it is sent them
	items  []json.RawMessage
	tokens float64
}

// keepItems holds what the provider reasoned for the message it answered with. What is over a cap is dropped, whole; the tenant's switch that turns the
// replay of reasoning off holds here too. The items are ciphertext of the provider's: there is nothing in them the input guard could read.
func (t *turn) keepItems(ref agent.ModelRef, resp *model.Response) {
	if len(resp.ReasoningItems) == 0 || t.rc.ReasoningReplayOff || t.itemsOff[candKey(ref)] {
		return
	}
	size := 0
	for _, it := range resp.ReasoningItems {
		size += len(it)
	}
	if size > itemsMessageCap || t.itemBytes+size > itemsClaimCap {
		return
	}
	tokens := float64(resp.Usage.ReasoningTokens) // what the provider counts for them when they come back is what they cost to make: 51 for 49 were measured
	if tokens == 0 {
		tokens = float64(size / itemBytesPerToken)
	}
	if t.items == nil {
		t.items = map[string]heldItems{}
	}
	t.items[resp.Message.ID] = heldItems{by: candKey(ref), items: resp.ReasoningItems, tokens: tokens}
	t.itemBytes += size
}

// itemsFor is the items that go into a request to the candidate, by message id, and their raw estimate: its own, where the request thinks and fits the window
// with them.
func (t *turn) itemsFor(ref agent.ModelRef, effort string) (map[string][]json.RawMessage, float64) {
	if effort == model.EffortOff || t.itemsOff[candKey(ref)] {
		return nil, 0
	}
	var out map[string][]json.RawMessage
	tokens := 0.0
	for id, h := range t.items {
		if h.by != candKey(ref) {
			continue
		}
		if out == nil {
			out = map[string][]json.RawMessage{}
		}
		out[id] = h.items
		tokens += h.tokens
	}
	if out == nil || t.refuseUnfit((t.viewRaw+tokens)*t.corr.Factor()) {
		return nil, 0
	}
	return out, tokens
}

// refusedItems says whether a refusal may be about the items the request had: a 400, whatever it says. One about the size of the request is one too: without
// them it is smaller.
func refusedItems(sent map[string][]json.RawMessage, me *model.Error) bool {
	return len(sent) > 0 && ((me.Code == "status" && me.Status == http.StatusBadRequest) || me.Code == model.CodeContextLength)
}

// dropItems ends the replay toward the candidate for the rest of the claim: a provider that refuses items once would refuse the next ones.
func (t *turn) dropItems(ref agent.ModelRef) {
	if t.itemsOff == nil {
		t.itemsOff = map[string]bool{}
	}
	t.itemsOff[candKey(ref)] = true
	for id, h := range t.items {
		if h.by == candKey(ref) {
			for _, it := range h.items {
				t.itemBytes -= len(it)
			}
			delete(t.items, id)
		}
	}
}
