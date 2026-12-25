package run

// The data-flow rule (ADR-0001 D347-D356): once a run has read internal data, the tools the operator named as guarded (deployments: the browser's) go only to
// addresses the member confirms. This file holds what the store and the harness both judge by: what an internal call is, why a run starts marked, and who
// wrote an address. The HOST knows nothing of browsers: tools are names of the configuration.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"idp-host/internal/agent"
)

// What Input.InternalData stores (D349) and idp.host/internal_data.read gives as its reason (D354). InternalNone is a run that starts without internal data;
// InternalToolCall is said when a run becomes marked on its way and is never stored; InternalUnknown is what a run without a stored value, or with one this version does not
// know, is read as.
const (
	InternalNone        = "clean"
	InternalAttachments = "attachments"     // files of the member, given or withheld, or images of earlier runs
	InternalContext     = "context"         // a context entry other than ContextAction: business data, or an entry of the CMI
	InternalRefresh     = "context_refresh" // a CMI package that a later step may replace by one with entries, which only that worker sees
	InternalExecution   = "execution_ref"   // started by a flow: its "user" message is not the member's
	InternalPeer        = "a2a"             // sent by another agent: the same
	InternalMessages    = "caller_messages" // the request brought messages of roles other than user that the HOST did not have
	InternalThread      = "earlier_run"     // an earlier run of the thread was marked, sent an internal call, or has no stored value
	InternalParent      = "parent_run"      // the run that delegated to it was marked
	InternalToolCall    = "tool_call"
	InternalUnknown     = "not_recorded"
)

// ContextAction is the context entry the Workspace adds to every run: the name of the action, no business data (D349).
const ContextAction = "idp.workspace/action"

// A2AKeyPrefix begins the idempotency key of every run that came in over A2A.
const A2AKeyPrefix = "a2a:"

// storedMarks are the values a run's input may hold.
var storedMarks = []string{InternalAttachments, InternalContext, InternalRefresh, InternalExecution, InternalPeer, InternalMessages, InternalThread, InternalParent}

// InternalDataRead is why the run started as one that has read internal data, "" when it did not. A value that is missing (an older version created the
// run) or unknown counts as marked (D353).
func (in Input) InternalDataRead() string {
	switch {
	case in.InternalData == InternalNone:
		return ""
	case slices.Contains(storedMarks, in.InternalData):
		return in.InternalData
	}
	return InternalUnknown
}

// InternalCall reports whether a call the HOST sends reads internal data (D348): any call of a tool that publicResult, the patterns of the tools whose results
// are public web content, does not match. The HOST's own tools (knowledge__*, agent__*, resource__*) and a tool of the caller are internal whatever
// their names match: the caller chose the name of its own. That a tool sends content out (externalTools, the gateway's marker) says nothing about what
// it returns, so it is not asked here.
func InternalCall(publicResult []string, tool string, frontend bool) bool {
	return frontend || agent.Reserved(tool) || !agent.MatchesTool(publicResult, tool)
}

// SentStates are the states of a call that was sent, whatever came of it (D350). A call that was denied, that the member rejected or whose confirmation
// expired was not. FAILED also holds calls the HOST refused after it had begun with them: they count as sent, in the turn and in every later reading alike.
var SentStates = []string{CallExecuting, CallDone, CallFailed, CallDelegated, CallFrontend}

// SentCall is a tool a run sent a call of.
type SentCall struct {
	Tool     string
	Frontend bool // a tool of the caller
}

// DataFlow is what the stored rows say to a worker that claims a run (D350, D355, D356).
type DataFlow struct {
	Sent []SentCall
	// MemberMessages are the ids of the user messages of the thread that a member wrote: not the task of a sub-agent, nor what another agent or a flow sent.
	MemberMessages map[string]bool
	// Asked is how many confirmations the run asked for, after it was marked, for addresses that only the model or an internal result had.
	Asked int
}

// Who wrote an address that waits for the member (D355), as confirmation.required says it.
const (
	AddressMember   = "member"   // it stands in a message of the member's
	AddressPage     = "page"     // it stands in a result of public web content, and the model had not written it before
	AddressInternal = "internal" // it stands in another tool's result, or in the run's context
	AddressAgent    = "agent"    // nobody had it: the model put it together
)

// ArgumentShort is what a string among the arguments can be besides the Address* words (D424): too short for where it stands to say anything.
const ArgumentShort = "short"

var originRank = map[string]int{AddressAgent: 1, AddressInternal: 2, AddressPage: 3, AddressMember: 4}

// WeakerOrigin is the one of two origins that asks for more care; "" is no address.
func WeakerOrigin(a, b string) string {
	if a == "" || b != "" && originRank[b] < originRank[a] {
		return b
	}
	return a
}

// IsAddress reports whether an argument is an http(s) address: also one with spaces before it, capitals in the scheme or no slashes, which a tool may put right.
func IsAddress(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(low, "http:") || strings.HasPrefix(low, "https:")
}

// HasAddress reports whether text holds addr as a whole address, byte for byte (D355). An address that text continues, one inside another address, and
// one that stands where text was cut are not it: when in doubt the answer is no, which says "the model wrote it", the more careful label.
func HasAddress(text, addr string) bool {
	if addr == "" {
		return false
	}
	part := strings.Contains(text, partOfPage)
	for from := 0; ; {
		i := strings.Index(text[from:], addr)
		if i < 0 {
			return false
		}
		i += from
		before, after := text[:i], text[i+len(addr):]
		// the last words of a part of a page (web_fetch gives one from an offset the model chooses) may be cut in the middle: not so the page's own address in its head
		cut := part && (after == "" || strings.HasPrefix(after, "\n\n")) && !strings.HasSuffix(before, "\naddress: ")
		if opened, ok := addressStarts(before); ok && !cut && addressEnds(after, addr, opened) {
			return true
		}
		from = i + 1
	}
}

// partOfPage is what the head of a page's text says when it is not the whole page (renderRead).
const partOfPage = "; the rest: "

// delimits reports whether a character can be no part of an address and so ends or begins one. An address is ASCII (the tools take no other), so any other
// character does: Chinese is written without spaces around it.
func delimits(r rune) bool {
	return r >= utf8.RuneSelf || unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("\"<>`", r)
}

// addressStarts reports whether an address can begin after before, and whether a round bracket opens right there.
func addressStarts(before string) (opened, ok bool) {
	word := before // what stands before the address with no delimiter between
	if i := strings.LastIndexFunc(before, delimits); i >= 0 {
		_, n := utf8.DecodeRuneInString(before[i:])
		word = before[i+n:]
	}
	if word == "" {
		return false, true
	}
	opened = strings.HasSuffix(word, "(")
	if strings.HasSuffix(word, "](") { // a link in Markdown
		return true, true
	}
	return opened, strings.ContainsRune("([{'*:=,;|", rune(word[len(word)-1])) && !strings.Contains(word, "/") // a label or a bracket, not the first part of another address
}

// addressEnds reports whether addr ends where after begins.
func addressEnds(after, addr string, opened bool) bool {
	for _, shortened := range []string{"…", "⋯", ".."} { // an address shortened for show
		if strings.HasPrefix(after, shortened) {
			return false
		}
	}
	balanced := strings.Count(addr, "(") <= strings.Count(addr, ")")
	if strings.HasPrefix(after, ")") {
		if !balanced {
			return false // the bracket closes one of the address's own
		}
		if opened {
			return true
		}
	}
	after = strings.TrimLeft(after, ".,;:!?)]}'*|")                               // the end of a sentence, a bracket, a quote
	for _, cut := range []string{"\n[truncated", "\n[the passage is cut here]"} { // the HOST's limits (D40): what stood there may have been longer
		if strings.HasPrefix(after, cut) {
			return false
		}
	}
	r, _ := utf8.DecodeRuneInString(after)
	return after == "" || delimits(r)
}
