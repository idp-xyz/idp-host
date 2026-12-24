package harness

// The data-flow rule in a turn (ADR-0001 D347-D356). A page can try to talk the model into carrying what it knows out to the web. So a run that has read internal
// data calls a guarded tool (deployments: the browser's) only when the operator named it as one that stays, and those that take an address ask the member for each.
// The mark is t.flow.read: made at the start of every claim from what is stored, set just before an internal call is sent, and never cleared. Nothing here knows a tool:
// the three lists of the gateway's configuration are names.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
)

// maxUnseenAddresses is how many confirmations a marked run may ask for, for addresses that only the model or an internal result had (D356).
const maxUnseenAddresses = 10

// The reasons of idp.host/tool.denied that belong to the rule (D354); fixed words, part of the contract.
const (
	refusedInternalRead = "internal_data_read"
	refusedAddressLimit = "address_limit"
)

// refusalInternalRead begins what the model reads for a guarded call of a marked run; what it may do instead follows, from the configuration (internalReadText).
const refusalInternalRead = "This run has already read internal data, so this tool can no longer be used in it."

var refusalAddressLimit = fmt.Sprintf("Not asked: since this run read internal data the member was already asked %d times to confirm an address that you put together or that came from internal data, "+
	"and no more are asked for in this run. An address that a page gave you, or that stands in a message of the member's, can still be asked for; otherwise go on with what you have and tell the member.", maxUnseenAddresses)

// dataFlowMetrics is implemented by a Metrics that counts the runs that became marked, by reason, and the calls the rule refused, by reason (D354).
type dataFlowMetrics interface {
	InternalDataRead(reason string)
	InternalDataRefused(reason string)
}

// flowState is what a turn knows for the rule.
type flowState struct {
	gw     *Gateway        // the release's gateway, whose lists apply; nil: none
	read   string          // why the run counts as having read internal data (run.Internal*); "": it has not
	member map[string]bool // the user messages of the thread that a member wrote
	asked  int             // confirmations asked for after the mark, for addresses nobody but the model or an internal result had
}

func (t *turn) publicResult() []string {
	if t.flow.gw == nil {
		return nil
	}
	return t.flow.gw.PublicResultTools
}

// internal reports whether a call of the tool, sent now, reads internal data (D348).
func (t *turn) internal(tool string) bool {
	return run.InternalCall(t.publicResult(), tool, t.frontend[tool])
}

// guarded reports whether the rule holds the tool.
func (t *turn) guarded(tool string) bool {
	return t.flow.gw != nil && agent.MatchesTool(t.flow.gw.GuardedTools, tool)
}

// flowLoad makes the mark again at the start of a claim (D350): what the run was created with, and the calls it has sent. An error ends the turn: a run whose mark is not
// known does nothing (D353).
func (t *turn) flowLoad() error {
	rows, err := t.h.Store.DataFlow(t.ctx, t.claim, t.flow.gw != nil && len(t.flow.gw.GuardedTools) > 0)
	if err != nil {
		return err
	}
	t.flow.member, t.flow.asked = rows.MemberMessages, rows.Asked
	if t.flow.read = t.rc.Run.Input.InternalDataRead(); t.flow.read == "" && slices.ContainsFunc(rows.Sent, func(c run.SentCall) bool {
		return run.InternalCall(t.publicResult(), c.Tool, c.Frontend)
	}) {
		t.flow.read = run.InternalToolCall
	}
	return nil
}

// flowStarted says that the run was created marked, in its first claim.
func (t *turn) flowStarted() error {
	if t.flow.read == "" || t.resumed {
		return nil
	}
	return t.saysInternalRead(map[string]any{"reason": t.flow.read})
}

// sending marks the run for a call that is about to be sent, when it is an internal one (D350): before it is sent and whatever comes of it, since whether a later guarded
// call happens would otherwise tell a page whether something was found.
func (t *turn) sending(tc run.ToolCall) error {
	if t.flow.read != "" || !t.internal(tc.Tool) {
		return nil
	}
	t.flow.read = run.InternalToolCall
	return t.saysInternalRead(map[string]any{"reason": t.flow.read, "toolCallId": tc.ID, "tool": tc.Tool})
}

// saysInternalRead writes that the run is marked, for a run that is offered a guarded tool; for any other the mark changes nothing (it is kept all the same: a later run of
// the thread and a sub-agent start from it).
func (t *turn) saysInternalRead(value map[string]any) error {
	offered := false
	for name := range t.visible {
		offered = offered || t.guarded(name)
	}
	if !offered {
		return nil
	}
	if m, ok := t.h.Metrics.(dataFlowMetrics); ok {
		m.InternalDataRead(t.flow.read)
	}
	return t.h.Store.AppendEvents(t.ctx, t.claim, []agui.Event{agui.Custom(agui.CustomInternalDataRead, value)})
}

// held reports whether the rule refuses a call of the tool (D351): it is guarded, not one of those that stay, and the run is marked, or will be by the time the call would be
// sent: internalBefore says that an earlier call of the same message is an internal one that was not refused.
func (t *turn) held(tool string, internalBefore bool) bool {
	return (t.flow.read != "" || internalBefore) && t.guarded(tool) && !slices.Contains(t.flow.gw.AfterInternalTools, tool)
}

// waitsForMember reports whether a call of the tool waits for the member's confirmation: the release or the HOST's configuration says so.
func (t *turn) waitsForMember(tool string) bool {
	return t.def.Confirmation.For(tool) == agent.ConfirmConfirm || t.hostRequiresConfirmation(tool)
}

// internalReadText is what the model reads for a call that is held: why, and which of the tools that stay it has, from the configuration.
func (t *turn) internalReadText() string {
	var ask, use []string
	for _, name := range t.flow.gw.AfterInternalTools {
		switch {
		case !t.visible[name]:
		case t.waitsForMember(name):
			ask = append(ask, name)
		default:
			use = append(use, name)
		}
	}
	text := refusalInternalRead
	if len(ask) > 0 {
		text += " To go to another address, ask with " + strings.Join(ask, " or ") + ": the member will see the address and confirm."
	}
	if len(use) > 0 {
		text += " Still available without asking: " + strings.Join(use, ", ") + "."
	}
	return text
}

// flowRefused is the event of a call the rule refused, which is counted here.
func (t *turn) flowRefused(tc run.ToolCall, reason string) agui.Event {
	if m, ok := t.h.Metrics.(dataFlowMetrics); ok {
		m.InternalDataRefused(reason)
	}
	return agui.Custom(agui.CustomToolDenied, map[string]any{"toolCallId": tc.ID, "tool": tc.Tool, "reason": reason})
}

// heldOutcome is what a held call comes to when it was found just before it was sent.
func (t *turn) heldOutcome(tc run.ToolCall) callOutcome {
	return callOutcome{state: run.CallDenied, errText: t.internalReadText(), signal: "host:" + refusedInternalRead, extra: []agui.Event{t.flowRefused(tc, refusedInternalRead)}}
}

// unseen reports whether an address of this origin is one the member has reason to look at in a marked run (D356).
func unseen(origin string) bool { return origin == run.AddressAgent || origin == run.AddressInternal }

// addressOrigin says who wrote the http(s) addresses among the top-level arguments of a call (D355): of several the weakest, "" when there is none.
func (t *turn) addressOrigin(args []byte) string {
	var object map[string]any
	if json.Unmarshal(args, &object) != nil {
		return ""
	}
	origin := ""
	var h *heard
	for _, v := range object {
		s, ok := v.(string)
		if !ok || !run.IsAddress(s) {
			continue
		}
		if h == nil {
			h = t.heard()
		}
		origin = run.WeakerOrigin(origin, h.origin(s))
	}
	return origin
}

// heard are the texts of the thread and the run by whom they are from, for addressOrigin.
type heard struct {
	member, internal []string
	page             []pageText
	said             []string // what the model said, in the order of the thread
}

// pageText is a public result and how much the model had said before it.
type pageText struct {
	text   string
	before int
}

// pageHas reports whether a page had the address before the model did (D355). A public tool repeats what it is asked (a search names its query), so an address that the
// model had already written, in a message or in a call, is the model's and not the page's. That is looked for as loosely as can be, in a longer address too: in doubt it is
// not a page's.
func (h *heard) pageHas(addr string) bool {
	return slices.ContainsFunc(h.page, func(p pageText) bool {
		return run.HasAddress(p.text, addr) && !slices.ContainsFunc(h.said[:p.before], func(said string) bool { return strings.Contains(said, addr) })
	})
}

func (h *heard) origin(addr string) string {
	has := func(texts []string) bool {
		return slices.ContainsFunc(texts, func(text string) bool { return run.HasAddress(text, addr) })
	}
	switch {
	case has(h.member):
		return run.AddressMember
	case h.pageHas(addr):
		return run.AddressPage
	case has(h.internal):
		return run.AddressInternal
	}
	return run.AddressAgent
}

// heard sorts what the thread holds. A page is the result of a call that succeeded, of a tool whose results are public, in a message the HOST wrote: a tool message of the
// caller's may name any tool, and what a failed call says repeats what it was asked. Anything else a tool returned, and the run's context, is internal. What
// the model said, and a user message no member wrote, is nobody's; the model's words are kept to tell whose an address was first: its messages, and the arguments of its calls as
// it wrote them and as they are read (a provider may write / as \/ and & as \u0026).
func (t *turn) heard() *heard {
	h := &heard{}
	tools := map[string]string{}
	for _, m := range t.messages {
		for _, c := range m.ToolCalls {
			tools[c.ID] = c.Function.Name
			h.said = append(append(h.said, c.Function.Arguments), leafStrings(c.Function.Arguments)...)
		}
		switch m.Role {
		case agui.RoleAssistant:
			h.said = append(h.said, m.Content)
		case agui.RoleUser:
			if t.flow.member[m.ID] {
				h.member = append(h.member, m.Content)
			}
		case agui.RoleTool:
			tool, known := tools[m.ToolCallID]
			switch {
			case !known || m.Host == nil || m.Host.Run == "" || run.InternalCall(t.publicResult(), tool, false):
				h.internal = append(h.internal, m.Content, m.Error)
			case m.Error == "":
				h.page = append(h.page, pageText{m.Content, len(h.said)})
			}
		}
	}
	for _, c := range t.rc.Run.Input.Context {
		h.internal = append(h.internal, c.Description, c.Value)
	}
	return h
}
