package harness

// D148-D163: what a run does about a tool that keeps failing the same way (design 6.4), and the parts of 6.2 and 6.3 that belong with it:
// the refusal a run that cannot deliver reads, and the text for the member that passes the output guard.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"idp-host/internal/agui"
	"idp-host/internal/canonical"
	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
)

const (
	// progressAdviseAt: the steps in which one tool succeeded that get the progress advice, once (D211). A constant like the numbers below.
	progressAdviseAt = 15

	loopAdviseAt   = 3  // the failure of one key that gets the advice
	loopWithdrawAt = 5  // ... and the one that withdraws the tool
	loopToolCap    = 8  // failures of any key that withdraw a tool that is not open-world
	loopTypeCap    = 12 // failures of one (class, code), whatever the arguments, that withdraw an open-world tool

	// signalRemote is the signal of a remote (A2A) agent's failure: it says whose words the error holds (upstreamError, D427), and does not count.
	signalRemote = "remote"

	// formatMemberText marks a property of a tool's input whose value is text the member will read (design 6.3).
	formatMemberText = "idp-member-text"

	// refusalCannotDeliver is what a run that cannot deliver a file reads when it calls a tool that delivers one (design 6.2).
	refusalCannotDeliver = "这个运行不能交付文件。在回答里写明工作区号和文件路径，交给调用你的一方；不要再调用这个工具。" +
		" (This run cannot deliver files. State the workspace id and the file path in your answer and leave it to the party that called you; do not call this tool again.)"

	// refusalDeliveryUnavailable is what a call of a delivering tool that the HOST did not offer reads (D290): not "unknown tool", which the model would retry or invent around.
	refusalDeliveryUnavailable = "files cannot be delivered from this run: the delivery service is not available. Tell the member; do not try again."

	refusalMemberText = "the text meant for the member matched a blocked pattern of the output policy, so the call was not made; leave that content out and call again"

	// fileNameRefusal begins what a call reads when the name it gives its file is refused for its shape (D262); a reason and what to do follow.
	fileNameRefusal = "file name not accepted: "

	refusalWithdrawn = "这个工具已从本次运行撤下，不再提供；不要再调用。 (This tool was withdrawn from this run after repeated failures; do not call it again, and say in your answer what could not be done.)"

	// for a sub-agent run: where its file is, since it cannot deliver it
	refusalWithdrawnSub = refusalWithdrawn + " 如果有文件，在回答里写明工作区号和文件路径。 (If there is a file, state the workspace id and the file path in your answer.)"
)

// transientCodes are the structured errorCodes of a tool that say "later, not different": not counted as failures, but bounded as a streak (D164).
// owner_quota and render_timeout are about the member's request and count; the HOST's own tool timeout is transient, a tool's "timeout" is not.
var transientCodes = map[string]bool{"capacity": true, "rate_limited": true, "busy": true}

// errorCodeRE is what a server's errorCode must look like to be taken as a code (D167); anything else is only text, and is hashed.
var errorCodeRE = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

const (
	transientAdviseAt   = 3 // transient outcomes of a tool in a row that get the advice
	transientWithdrawAt = 8 // ... and the ones that withdraw it
	withdrawnDeniedEnd  = 3 // denied calls of withdrawn tools in a row that end a run whose provider cannot be told to call none
)

// loopGuard counts the failures of the run's tools. It holds no state that the stored thread does not: see turn.loopRebuild.
type loopGuard struct {
	counts    map[string]int  // failures of one key since the tool last succeeded
	total     map[string]int  // failures of any key of a tool that is not open-world since it last succeeded
	types     map[string]int  // failures of one (class, code) of an open-world tool, once per step
	withdrawn map[string]bool // the tools the run no longer offers
	seen      map[string]bool // what was already counted in a step (step id + key)
	streak    map[string]int  // transient outcomes of a tool in a row (D164)
	progress  map[string]int  // the steps in which a tool succeeded; never cleared (D211)
	denied    int             // calls of withdrawn tools refused in a row (D165)
}

func newLoopGuard() *loopGuard {
	return &loopGuard{counts: map[string]int{}, total: map[string]int{}, types: map[string]int{}, withdrawn: map[string]bool{}, seen: map[string]bool{}, streak: map[string]int{}, progress: map[string]int{}}
}

const (
	loopIgnored = iota // not a success and not a failure that counts
	loopSuccess
	loopFailure
	loopTransient // a failure that is not the model's to fix (the gateway is down, the pool is full): not counted as one, bounded as a streak
	loopRefused   // a call of a tool that was withdrawn
)

// loopFail is the identity of a failure: the tool, the class of the error and its code.
type loopFail struct {
	key, tool, class, code string
	open                   bool
}

var (
	quotedRE = regexp.MustCompile("\"[^\"]*\"|`[^`]*`") // apostrophes are not quotes
	uuidRE   = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	pathRE   = regexp.MustCompile(`(?:[a-z][a-z0-9+.-]*://)?[^\s]*[/\\][^\s]*`)
	hexRE    = regexp.MustCompile(`\b(?:0x)?[0-9a-f]{6,}\b`)
	digitsRE = regexp.MustCompile(`[0-9]+`)
	spacesRE = regexp.MustCompile(`\s+`)
)

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:6])
}

// leafStrings collects the string values of a JSON arguments text, at any depth.
func leafStrings(args string) []string {
	var v any
	if json.Unmarshal([]byte(args), &v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			if len(strings.TrimSpace(x)) >= 2 {
				out = append(out, x)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// normalise is the text of an error as the same failure reads whatever the call asked for: the values the call carried and that the error
// echoes are removed, then (lower-cased) quoted strings, UUIDs, paths, hexadecimal strings and digits.
func normalise(text, args string) string {
	low := strings.ToLower(text)
	for _, v := range leafStrings(args) {
		low = strings.ReplaceAll(low, strings.ToLower(v), "")
	}
	low = quotedRE.ReplaceAllString(low, "")
	low = uuidRE.ReplaceAllString(low, "")
	low = pathRE.ReplaceAllString(low, "")
	low = hexRE.ReplaceAllString(low, "")
	low = digitsRE.ReplaceAllString(low, "")
	return strings.TrimSpace(spacesRE.ReplaceAllString(low, " "))
}

// canonArgs is a call's arguments as classify records them: empty or invalid ones are {}.
func canonArgs(args string) string {
	if strings.TrimSpace(args) == "" {
		return "{}"
	}
	canon, err := canonical.Canonical(json.RawMessage(args))
	if err != nil {
		return "{}"
	}
	return string(canon)
}

func argsDigest(args string) string { return shortHash(canonArgs(args)) }

// hostCode is the code of a refusal the HOST itself wrote: its fixed refusals have fixed codes, any other is the hash of its text with the
// numbers and names that vary taken out.
func hostCode(text, args string) string {
	switch text {
	case refusalCannotDeliver:
		return "cannot_deliver"
	case refusalMemberText:
		return "member_text_blocked"
	case refusalDeliveryUnavailable:
		return strings.TrimPrefix(fileSignal("delivery_unavailable"), "host:") // a handled refusal: the file is not asked for again, and the run is not nudged to deliver
	}
	if strings.HasPrefix(text, fileNameRefusal) {
		return "file_name_refused" // its own code: a name's shape is not a blocked word, and does not count as one (D262)
	}
	if strings.HasPrefix(text, refusalInternalRead) { // D354: whatever tools it goes on to name
		return refusedInternalRead
	}
	if text == refusalAddressLimit {
		return refusedAddressLimit
	}
	return shortHash(normalise(text, args))
}

// signalForError is how a call that failed without an answer from the tool is told apart: by the structure of the error and never by its
// words. What is transient (the gateway's 5xx and 429, -32029, the HOST's own tool timeout, a connection that did not hold) is "transient:<why>";
// the rest is class:code. timedOut says the HOST's own tool timeout ended the call.
func signalForError(err error, timedOut bool) string {
	var rpc *mcpclient.RPCError
	var he *mcpclient.HTTPError
	switch {
	case errors.As(err, &rpc):
		if rpc.Code == -32029 || rpc.HTTPStatus == 429 || rpc.HTTPStatus >= 500 { // idp-mcp answers its 5xx as JSON-RPC errors that carry the status
			return "transient:rpc"
		}
		return "rpc:" + strconv.Itoa(rpc.Code)
	case errors.As(err, &he):
		if he.Status == 429 || he.Status >= 500 {
			return "transient:http"
		}
		return "http:" + strconv.Itoa(he.Status)
	case timedOut || errors.Is(err, context.DeadlineExceeded):
		return "transient:timeout" // ToolTimeout
	}
	return "transient:transport" // unreachable, a reset or short answer: the same as a 5xx
}

// signalForResult is the signal of a result the tool itself reported as an error: its structured errorCode, when it has one and it is a code.
func signalForResult(res *mcpclient.CallResult) string {
	var s struct {
		ErrorCode string `json:"errorCode"`
	}
	if res != nil && len(res.StructuredContent) > 0 {
		_ = json.Unmarshal(res.StructuredContent, &s)
	}
	code := strings.ToLower(strings.TrimSpace(s.ErrorCode))
	switch {
	case !errorCodeRE.MatchString(code):
		return "tool" // no code, or not one: the text is hashed (D167)
	case transientCodes[code]:
		return "transient:" + code
	}
	return "tool:" + code
}

// loopOutcome says what a call's stored result is to the guard: a success of the tool, a failure with its identity, or nothing. content and
// errText are the fields of the tool message and signal the HOST's note on it; args is the call's arguments. Only the signal decides whether a
// failure counts; the text of a tool or of its upstream is only ever hashed.
func loopOutcome(tool string, openWorld bool, args, content, errText, signal string) (int, loopFail) {
	if errText == "" {
		return loopSuccess, loopFail{}
	}
	class, code, _ := strings.Cut(signal, ":")
	switch class {
	case "transient":
		return loopTransient, loopFail{tool: tool, class: "transient", code: code}
	case "withdrawn":
		return loopRefused, loopFail{tool: tool}
	case "rpc":
		if code == "-32602" {
			code += ":" + shortHash(normalise(errText, args)) // told apart by its reason
		}
	case "http":
	case "tool":
		if code == "" {
			code = shortHash(normalise(content, args))
		}
	case "host":
	default: // "ignored", a remote agent's, and a message the HOST did not annotate
		return loopIgnored, loopFail{}
	}
	key := tool + "\x00" + class + "\x00" + code
	if openWorld {
		key += "\x00" + argsDigest(args) // a set of addresses failing alike must not stop the run
	}
	return loopFailure, loopFail{key: key, tool: tool, class: class, code: code, open: openWorld}
}

// observe takes one result into the counts. stepID is the assistant message of the call: one step counts a key once, so that a parallel group
// of the same call counts once. It returns the action the count calls for ("", advise or withdraw) and the number it counted.
func (g *loopGuard) observe(stepID string, kind int, tool string, f loopFail) (action string, count int) {
	if kind == loopSuccess || kind == loopFailure || kind == loopTransient {
		g.denied = 0
	}
	if kind == loopSuccess || kind == loopFailure {
		delete(g.streak, tool) // any other outcome of the tool ends a transient streak
	}
	switch kind {
	case loopRefused:
		g.denied++
		return "", 0
	case loopTransient:
		if g.withdrawn[tool] {
			return "", 0
		}
		sk := stepID + "\x03" + tool // a parallel group of the same tool counts once
		if g.seen[sk] {
			return "", 0
		}
		g.seen[sk] = true
		g.streak[tool]++
		switch n := g.streak[tool]; {
		case n >= transientWithdrawAt:
			g.withdrawn[tool] = true
			return "withdraw", n
		case n == transientAdviseAt:
			return "advise", n
		}
		return "", 0
	case loopSuccess:
		prefix := tool + "\x00"
		for _, m := range []map[string]int{g.counts, g.types} {
			for k := range m {
				if strings.HasPrefix(k, prefix) {
					delete(m, k)
				}
			}
		}
		delete(g.total, tool)
		sk := stepID + "\x04" + tool // D211: a step counts once, as a parallel group of failures does (D152)
		if g.seen[sk] {
			return "", 0
		}
		g.seen[sk] = true
		g.progress[tool]++
		if g.progress[tool] == progressAdviseAt { // (==, so once; a rebuilt guard counts the same steps and does not say it again)
			return "progress", g.progress[tool]
		}
		return "", 0
	case loopFailure:
		if g.withdrawn[tool] {
			return "", 0
		}
		sk := stepID + "\x01" + f.key
		if g.seen[sk] {
			return "", 0
		}
		g.seen[sk] = true
		g.counts[f.key]++
		n := g.counts[f.key]
		wide := 0 // what the cap that is not about one key counted
		capAt := loopToolCap
		if f.open {
			tk := tool + "\x00" + f.class + "\x00" + f.code // one (class, code), whatever the arguments, once a step
			if tsk := stepID + "\x02" + tk; !g.seen[tsk] {
				g.seen[tsk] = true
				g.types[tk]++
			}
			wide, capAt = g.types[tk], loopTypeCap
		} else {
			g.total[tool]++
			wide = g.total[tool]
		}
		switch {
		case n >= loopWithdrawAt:
			g.withdrawn[tool] = true
			return "withdraw", n
		case wide >= capAt:
			g.withdrawn[tool] = true
			return "withdraw", wide
		case n >= loopAdviseAt:
			return "advise", n
		}
	}
	return "", 0
}

// loopAdvice is what the model reads, outside the untrusted result, when a threshold is reached.
func loopAdvice(subagent bool, action string, n int, class string) string {
	var b strings.Builder
	b.WriteString("[HOST] ")
	if class == "transient" {
		if action == "withdraw" {
			fmt.Fprintf(&b, "这个工具连续 %d 次暂时不可用，已从本次运行撤下，不再提供。(This tool was unavailable %d times in a row and is withdrawn for the rest of this run.) ", n, n)
		} else {
			fmt.Fprintf(&b, "这个工具暂时不可用，稍后再试或换个办法。(This tool is temporarily unavailable, %d times in a row: try later, or another way.) ", n)
		}
	} else if action == "withdraw" {
		fmt.Fprintf(&b, "这个工具已失败 %d 次，已从本次运行撤下，不再提供。(This tool has failed %d times and is withdrawn for the rest of this run.) ", n, n)
	} else {
		fmt.Fprintf(&b, "这个调用已用同样的方式失败 %d 次。不要再换参数重试。(This call has failed the same way %d times; do not retry it with other arguments.) ", n, n)
	}
	if subagent {
		b.WriteString("在回答里说明原因和没能完成的部分，交给调用你的一方。(State the reason, and what was not done, in your answer for the party that called you.)")
	} else {
		b.WriteString("告诉成员原因，或者改用别的办法。(Tell the member why, or use another approach.)")
	}
	return b.String()
}

// progressAdvice is what the model reads, after the result and outside what is untrusted, when one tool has succeeded in 15 steps of a run (D211).
func progressAdvice(subagent bool, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[HOST] 这个工具在本次运行里已经成功用了 %d 步。如果离目标没有更近，就停下来，", n)
	if subagent {
		b.WriteString("在回答里说明没能做到的部分，交给调用你的一方。")
	} else {
		b.WriteString("告诉成员你没能做到什么。")
	}
	fmt.Fprintf(&b, " (You have used this tool successfully in %d steps of this run. If this is not converging, stop and ", n)
	if subagent {
		b.WriteString("state in your answer what you could not do, for the party that called you.)")
	} else {
		b.WriteString("tell the member what you could not do.)")
	}
	return b.String()
}

func (t *turn) subagentRun() bool { return t.rc.Run.ParentRunID != "" }

// withdrawnText is what a call of a withdrawn tool is refused with.
func (t *turn) withdrawnText() string {
	if t.subagentRun() {
		return refusalWithdrawnSub
	}
	return refusalWithdrawn
}

// openWorldTool reports whether the gateway lists the tool as open-world, or as one that sends content out.
func (t *turn) openWorldTool(name string) bool { return t.openWorld[name] || t.external[name] }

// loopRebuild builds the guard from the tool messages this run wrote (the HOST stamps its run on every tool message it stores). A run that
// was claimed again, or resumed after a confirmation, has the same counts as the worker before it; a run that continues a thread with no new
// user message does not inherit the failures of the run before it.
func (t *turn) loopRebuild() {
	g := newLoopGuard()
	t.lg = g
	type callRef struct{ step, tool, args string }
	calls := map[string]callRef{}
	for _, m := range t.messages {
		switch m.Role {
		case agui.RoleAssistant:
			for _, c := range m.ToolCalls {
				calls[c.ID] = callRef{m.ID, c.Function.Name, canonArgs(c.Function.Arguments)}
			}
		case agui.RoleTool:
			c, ok := calls[m.ToolCallID]
			if !ok || !t.visible[c.tool] || m.Host == nil || m.Host.Run != t.rc.Run.ID {
				continue
			}
			kind, f := loopOutcome(c.tool, t.openWorldTool(c.tool), c.args, m.Content, m.Error, m.Host.Signal)
			g.observe(c.step, kind, c.tool, f)
			if m.Host.Signal == fileRefusedPrefix+"commit_refused" && t.stageSvc[c.tool] != nil {
				t.withdrawService(t.stageSvc[c.tool]) // D268: a gateway that refused the commit is not asked again by the next turn of the run
			}
		}
	}
}

// loopObserve counts the result of a gateway call as it is about to be written, and puts the advice on the outcome when a threshold is
// reached. It returns the event to write with the call's answer.
func (t *turn) loopObserve(tc run.ToolCall, o *callOutcome) []agui.Event {
	if t.lg == nil || !t.visible[tc.Tool] {
		return nil
	}
	errText := o.errText
	if o.ok {
		errText = ""
	}
	kind, f := loopOutcome(tc.Tool, t.openWorldTool(tc.Tool), canonArgs(tc.Arguments), o.result, errText, o.signal)
	if t.lg.isWithdrawn(tc.Tool) && kind != loopRefused {
		kind = loopIgnored
	}
	action, n := t.lg.observe(tc.MessageID, kind, tc.Tool, f)
	if action == "" {
		return nil
	}
	if action == "progress" {
		o.advice, o.adviceKind = progressAdvice(t.subagentRun(), n), agui.AdviceProgress
		return []agui.Event{agui.Custom(agui.CustomToolLoop, map[string]any{"tool": tc.Tool, "class": "progress", "code": "steps", "count": n, "action": "advise"})}
	}
	o.advice = loopAdvice(t.subagentRun(), action, n, f.class)
	return []agui.Event{agui.Custom(agui.CustomToolLoop, map[string]any{"tool": tc.Tool, "class": f.class, "code": f.code, "count": n, "action": action})}
}

// hostRefusal is the outcome of a call the HOST refused before it was made.
func (t *turn) hostRefusal(tc run.ToolCall, text string) callOutcome {
	return callOutcome{state: run.CallFailed, errText: text, signal: "host:" + hostCode(text, tc.Arguments)}
}

// answerDenied answers a call the policy denied. A denial counts for the loop guard like a failure (design 6.4), but the refusal of a call of a
// withdrawn tool does not.
func (t *turn) answerDenied(tc run.ToolCall, reason string) error {
	o := callOutcome{state: run.CallDenied, errText: reason}
	if reason == refusalWithdrawn || reason == refusalWithdrawnSub {
		o.signal = "withdrawn"
	} else {
		o.signal = "host:" + hostCode(reason, tc.Arguments)
	}
	events := t.loopObserve(tc, &o)
	return t.answerNote(tc, o.state, "", o.errText, hostNote{signal: o.signal, advice: o.advice}, nil, events...)
}

func (g *loopGuard) isWithdrawn(tool string) bool { return g != nil && g.withdrawn[tool] }

func (g *loopGuard) withdrawnTools() map[string]bool {
	if g == nil {
		return nil
	}
	return g.withdrawn
}

// ---- text meant for the member (design 6.3)

// memberTextTool reports whether the tool's input schema names the format anywhere, at any depth and under any keyword. Then every string of
// a call of it is checked (D170): the schema is not walked, so $ref, anyOf, oneOf, allOf, additionalProperties and prefixItems cannot hide one.
func memberTextTool(schema json.RawMessage) bool {
	return strings.Contains(string(schema), formatMemberText)
}

// allStrings collects every string value of a JSON value, at any depth.
func allStrings(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case []any:
		for _, e := range x {
			allStrings(e, out)
		}
	case map[string]any:
		for _, e := range x {
			allStrings(e, out)
		}
	}
}

// mdTags are the tags md2pdf drops and keeps the text of; a tag of another name is text to it. Tags are only taken within one line.
const mdTags = `a|abbr|b|big|blockquote|br|caption|center|cite|code|dd|del|details|div|dl|dt|em|font|h[1-6]|hr|i|img|ins|kbd|li|mark|ol|p|pre|q|s|samp|small|span|strike|strong|sub|summary|sup|table|tbody|td|tfoot|th|thead|tr|tt|u|ul|var`

var (
	htmlCommentRE  = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlKnownRE    = regexp.MustCompile(`(?i)</?(?:` + mdTags + `)\b[^>\n]*>`)
	htmlAnyRE      = regexp.MustCompile(`</?[A-Za-z!][^>\n]*>`)
	htmlAnyMultiRE = regexp.MustCompile(`(?s)</?[A-Za-z!][^>]*>`)
	mdLinkRE       = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdLeadRE       = regexp.MustCompile(`^(?:[ \t]*(?:>|[-+*][ \t]+|[0-9]+[.)][ \t]+|#{1,6}[ \t]+))+`)
	mdMarksRE      = regexp.MustCompile("[*_~`]+")
)

// renderedForms are the forms of a Markdown text that the pattern check looks at besides the text itself: what a renderer shows of it. Comments
// are dropped; tags are dropped in three ways (md2pdf's own tag names within a line, any tag within a line, any tag over lines), because what a
// renderer takes for a tag is the thing we cannot know; emphasis, code and link syntax are reduced to their text; every line is stripped of its
// container markers (quotes, lists, headings, repeatedly, with or without a space) and of the spaces at its ends; and the lines are joined with
// and without a space (a renderer joins a soft break between CJK characters without one). A renderer can always differ from this; see the ADR.
func renderedForms(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = htmlCommentRE.ReplaceAllString(s, "")
	var out []string
	for _, drop := range []func(string) string{
		func(x string) string { return htmlKnownRE.ReplaceAllString(x, "") },
		func(x string) string { return htmlAnyRE.ReplaceAllString(x, "") },
		func(x string) string { return htmlAnyMultiRE.ReplaceAllString(x, "") },
	} {
		x := mdLinkRE.ReplaceAllString(drop(s), "$1")
		lines := strings.Split(x, "\n")
		for i, l := range lines {
			l = mdLeadRE.ReplaceAllString(l, "")
			lines[i] = strings.TrimSpace(mdMarksRE.ReplaceAllString(l, ""))
		}
		out = append(out, strings.Join(lines, ""), strings.Join(lines, " "))
	}
	return out
}

// memberTextRefusal checks the text of a call that is meant for the member against the blocked patterns (D28), as written and as rendered. A
// hit refuses the call; the text is never changed. When the tool's schema names the format anywhere, every string of the call is checked.
func (t *turn) memberTextRefusal(tc run.ToolCall) string {
	if !t.memberText[tc.Tool] {
		return ""
	}
	var args any
	if json.Unmarshal([]byte(tc.Arguments), &args) != nil {
		return ""
	}
	var texts []string
	allStrings(args, &texts)
	for _, text := range texts {
		if t.textHit(text) { // as written, in NFKC form and rendered (D28, D161, D236)
			t.guardMetric("member_text", "blocked")
			return refusalMemberText
		}
	}
	return ""
}

// ---- delivery (design 6.2)

// undelivered reports whether a sandbox workspace of this run may hold a file that was not delivered: a file written, or a command run, after
// the last export, by the calls this run made. The sandbox is not asked; the stored calls are read.
func (t *turn) undelivered() bool {
	kind := map[string]string{}
	paths := map[string]string{}
	written := map[string]bool{}
	ran := false
	for _, m := range t.messages {
		for _, c := range m.ToolCalls {
			base := toolBase(c.Function.Name)
			if !strings.HasPrefix(base, "sandbox_") {
				continue
			}
			var args struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal([]byte(c.Function.Arguments), &args)
			kind[c.ID], paths[c.ID] = base, workspacePath(args.Path)
		}
		if m.Role == agui.RoleTool && m.Error != "" && m.Host != nil && m.Host.Run == t.rc.Run.ID && fileHandled(m.Host.Signal) && kind[m.ToolCallID] == "sandbox_export_file" {
			delete(written, paths[m.ToolCallID]) // D268: a file refused for what it is was dealt with: the run is not nudged to deliver it again
			ran = false
			continue
		}
		if m.Role != agui.RoleTool || m.Error != "" || m.Host == nil || m.Host.Run != t.rc.Run.ID {
			continue
		}
		switch kind[m.ToolCallID] {
		case "sandbox_write_file":
			written[paths[m.ToolCallID]] = true
		case "sandbox_run":
			ran = true
		case "sandbox_export_file":
			delete(written, paths[m.ToolCallID])
			ran = false // what a command made before the export was exported or left behind as the run chose
		}
	}
	return ran || len(written) > 0
}

// mayOffer reports whether the run may be offered the tool: a tool that delivers a file is offered to a run that can deliver one only.
func (t *turn) mayOffer(name string) bool {
	return t.rc.Run.Input.Delivery || !t.delivers(name)
}

// upstreamError reports whether the words of a stored error came from the gateway, the tool's service (D168) or a remote agent (D427): the signal says where.
func upstreamError(h *agui.HostMeta) bool {
	if h == nil {
		return false
	}
	class, _, _ := strings.Cut(h.Signal, ":")
	return class == "rpc" || class == "http" || class == "transient" || class == signalRemote
}

// allWithdrawn reports whether every tool the run is offered has been withdrawn.
func (t *turn) allWithdrawn() bool {
	if len(t.tools) == 0 || t.lg == nil {
		return false
	}
	for _, tool := range t.tools {
		if !t.lg.isWithdrawn(tool.Name) {
			return false
		}
	}
	return true
}

// forbidAll reports whether this step tells the provider that no tool may be called (D165): all the definitions stay, because the thread holds
// tool blocks, and none is offered to call. The closing step of a run whose tree has used its tokens is one (D412).
func (t *turn) forbidAll() bool { return t.closing || !t.wrappingUp() && t.allWithdrawn() }

// loopDeadEnd reports whether the run is stuck on withdrawn tools: every tool is withdrawn and the model went on calling them (D165). It does
// not matter whether the provider was told to call none: an adapter can send it and a server can ignore it (D171).
func (t *turn) loopDeadEnd() bool {
	return t.lg != nil && t.lg.denied >= withdrawnDeniedEnd && t.forbidAll()
}

// endToolLoop ends such a run: with the last thing the model said in it, when it said something, and otherwise as failed (TOOL_LOOP).
func (t *turn) endToolLoop() error {
	if text := t.lastRunText(); text != "" {
		// D174: no new assistant message is written. The words are the model's own, in the message that said them, and they were shown when that
		// message was streamed; a copy would be a message the provider's reasoning was not kept for, and the thread would have a gap for nothing.
		t.endText = text // what the citation check reads as the answer
		return t.complete()
	}
	return t.h.fail(t.ctx, t.claim, run.FailToolLoop, "the model kept calling tools that were withdrawn from the run")
}

// lastRunText is the last text the model said in this run (D173): a plain assistant message whose tool calls this run answered (the HOST
// stamps its run on the tool messages). The messages of an earlier run that this one continues, and the JSON of an activity, are not it.
func (t *turn) lastRunText() string {
	mine := map[string]bool{}
	for _, m := range t.messages {
		if m.Role == agui.RoleTool && m.Host != nil && m.Host.Run == t.rc.Run.ID {
			mine[m.ToolCallID] = true
		}
	}
	for i := len(t.messages) - 1; i >= 0; i-- {
		m := t.messages[i]
		if m.Role != agui.RoleAssistant || m.Kind == agui.KindActivity || strings.TrimSpace(m.Content) == "" {
			continue
		}
		for _, c := range m.ToolCalls {
			if mine[c.ID] {
				return m.Content
			}
		}
	}
	return ""
}
