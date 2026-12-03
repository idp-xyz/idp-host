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
	loopAdviseAt   = 3  // the failure of one key that gets the advice
	loopWithdrawAt = 5  // ... and the one that withdraws the tool
	loopToolCap    = 8  // failures of any key that withdraw a tool that is not open-world
	loopTypeCap    = 12 // failures of one (class, code), whatever the arguments, that withdraw an open-world tool

	// formatMemberText marks a property of a tool's input whose value is text the member will read (design 6.3).
	formatMemberText = "idp-member-text"

	// refusalCannotDeliver is what a run that cannot deliver a file reads when it calls a tool that delivers one (design 6.2).
	refusalCannotDeliver = "这个运行不能交付文件。在回答里写明工作区号和文件路径，交给调用你的一方；不要再调用这个工具。" +
		" (This run cannot deliver files. State the workspace id and the file path in your answer and leave it to the party that called you; do not call this tool again.)"

	refusalMemberText = "the text meant for the member matched a blocked pattern of the output policy, so the call was not made; leave that content out and call again"

	refusalWithdrawn = "这个工具已从本次运行撤下，不再提供；不要再调用。 (This tool was withdrawn from this run after repeated failures; do not call it again, and say in your answer what could not be done.)"

	// for a sub-agent run: where its file is, since it cannot deliver it
	refusalWithdrawnSub = refusalWithdrawn + " 如果有文件，在回答里写明工作区号和文件路径。 (If there is a file, state the workspace id and the file path in your answer.)"
)

// transientCodes are the structured errorCodes of a tool that say "later, not different": never counted.
var transientCodes = map[string]bool{"capacity": true, "rate_limited": true, "busy": true, "timeout": true}

// loopGuard counts the failures of the run's tools. It holds no state that the stored thread does not: see turn.loopRebuild.
type loopGuard struct {
	counts    map[string]int  // failures of one key since the tool last succeeded
	total     map[string]int  // failures of any key of a tool that is not open-world since it last succeeded
	types     map[string]int  // failures of one (class, code) of an open-world tool, once per step
	withdrawn map[string]bool // the tools the run no longer offers
	seen      map[string]bool // what was already counted in a step (step id + key)
}

func newLoopGuard() *loopGuard {
	return &loopGuard{counts: map[string]int{}, total: map[string]int{}, types: map[string]int{}, withdrawn: map[string]bool{}, seen: map[string]bool{}}
}

const (
	loopIgnored = iota // not a success and not a failure that counts
	loopSuccess
	loopFailure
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
	}
	return shortHash(normalise(text, args))
}

// signalForError is how a call that failed without an answer from the tool is told apart: by the structure of the error and never by its
// words. It returns "ignored" for what is transient, and class:code for what counts. timedOut says the HOST's own tool timeout ended it.
func signalForError(err error, timedOut bool) string {
	var rpc *mcpclient.RPCError
	var he *mcpclient.HTTPError
	switch {
	case errors.As(err, &rpc):
		if rpc.Code == -32029 || rpc.HTTPStatus == 429 || rpc.HTTPStatus >= 500 { // idp-mcp answers its 5xx as JSON-RPC errors that carry the status
			return "ignored"
		}
		return "rpc:" + strconv.Itoa(rpc.Code)
	case errors.As(err, &he):
		if he.Status == 429 || he.Status >= 500 {
			return "ignored"
		}
		return "http:" + strconv.Itoa(he.Status)
	case timedOut || errors.Is(err, context.DeadlineExceeded):
		return "ignored" // ToolTimeout
	}
	return "transport"
}

// signalForResult is the signal of a result the tool itself reported as an error: its structured errorCode, when it has one.
func signalForResult(res *mcpclient.CallResult) string {
	var s struct {
		ErrorCode string `json:"errorCode"`
	}
	if res != nil && len(res.StructuredContent) > 0 {
		_ = json.Unmarshal(res.StructuredContent, &s)
	}
	code := strings.TrimSpace(s.ErrorCode)
	switch {
	case code == "":
		return "tool"
	case transientCodes[strings.ToLower(code)]:
		return "ignored"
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
	case "rpc":
		if code == "-32602" {
			code += ":" + shortHash(normalise(errText, args)) // told apart by its reason
		}
	case "http":
	case "tool":
		if code == "" {
			code = shortHash(normalise(content, args))
		}
	case "transport":
		code = shortHash(normalise(errText, args))
	case "host":
	default: // "ignored", and a message the HOST did not annotate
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
	switch kind {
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
func loopAdvice(subagent bool, action string, n int) string {
	var b strings.Builder
	b.WriteString("[HOST] ")
	if action == "withdraw" {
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
	action, n := t.lg.observe(tc.MessageID, kind, tc.Tool, f)
	if action == "" {
		return nil
	}
	o.advice = loopAdvice(t.subagentRun(), action, n)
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
	if reason != refusalWithdrawn && reason != refusalWithdrawnSub {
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

// memberTextSchema returns the tool's input schema when some property of it, at any depth, takes text for the member.
func memberTextSchema(schema json.RawMessage) map[string]any {
	if !strings.Contains(string(schema), formatMemberText) {
		return nil
	}
	var s map[string]any
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	return s
}

// memberTexts collects the values of the properties the schema marks as text for the member, in properties and in array items at any depth.
func memberTexts(schema map[string]any, v any, out *[]string) {
	if f, _ := schema["format"].(string); f == formatMemberText {
		if s, ok := v.(string); ok {
			*out = append(*out, s)
		} else if raw, err := json.Marshal(v); err == nil {
			*out = append(*out, string(raw))
		}
		return
	}
	switch x := v.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		for name, sub := range props {
			if val, ok := x[name]; ok {
				if sm, ok := sub.(map[string]any); ok {
					memberTexts(sm, val, out)
				}
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for _, e := range x {
				memberTexts(items, e, out)
			}
		}
	}
}

var (
	htmlCommentRE = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlTagRE     = regexp.MustCompile(`(?s)</?[A-Za-z!][^>]*>`)
	mdLinkRE      = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdLeadRE      = regexp.MustCompile(`(?m)^[ \t]{0,3}(?:#{1,6}|>|[-+*]|[0-9]+\.)[ \t]+`)
	mdMarksRE     = regexp.MustCompile("[*_~`]+")
)

// renderedForms are the forms of a Markdown text that the pattern check looks at besides the text itself: what a renderer shows of it. HTML
// comments and tags are dropped, emphasis, code and link syntax reduced to its text, and the line breaks joined with and without a space (a
// renderer joins a soft break between CJK characters without one). A renderer can always differ from this; see the ADR.
func renderedForms(s string) []string {
	s = htmlCommentRE.ReplaceAllString(s, "")
	s = htmlTagRE.ReplaceAllString(s, "")
	s = mdLinkRE.ReplaceAllString(s, "$1")
	s = mdLeadRE.ReplaceAllString(s, "")
	s = mdMarksRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return []string{strings.ReplaceAll(s, "\n", ""), spacesRE.ReplaceAllString(s, " ")}
}

// memberTextRefusal checks the text of a call that is meant for the member against the blocked patterns (D28), as written and as rendered. A
// hit refuses the call; the text is never changed.
func (t *turn) memberTextRefusal(tc run.ToolCall) string {
	schema := t.memberText[tc.Tool]
	if schema == nil {
		return ""
	}
	var args any
	if json.Unmarshal([]byte(tc.Arguments), &args) != nil {
		return ""
	}
	var texts []string
	memberTexts(schema, args, &texts)
	for _, text := range texts {
		for _, form := range append([]string{text}, renderedForms(text)...) {
			if t.output.Check(form) != "" {
				t.guardMetric("member_text", "blocked")
				return refusalMemberText
			}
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
