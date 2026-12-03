package harness

// D148-D155: what a run does about a tool that keeps failing the same way (design 6.4), and the parts of 6.2 and 6.3 that
// belong with it: the refusal a run that cannot deliver reads, and the text for the member that passes the output guard.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"idp-host/internal/agui"
	"idp-host/internal/canonical"
	"idp-host/internal/run"
)

const (
	loopAdviseAt   = 3 // the failure of one key that gets the advice
	loopWithdrawAt = 5 // ... and the one that withdraws the tool
	loopToolCap    = 8 // failures of any key that withdraw it too

	// loopMark begins what the HOST appends to a result. The counters are rebuilt from stored messages, which carry it: it is cut off
	// before the text is classified, so that the advice is never part of what a failure is taken to be.
	loopMark = "\n\n[HOST] "

	// formatMemberText marks a property of a tool's input whose value is text the member will read (design 6.3).
	formatMemberText = "idp-member-text"

	// refusalCannotDeliver is what a run that cannot deliver a file reads when it calls a tool that delivers one (design 6.2).
	refusalCannotDeliver = "这个运行不能交付文件。在回答里写明工作区号和文件路径，交给调用你的一方；不要再调用这个工具。" +
		" (This run cannot deliver files. State the workspace id and the file path in your answer and leave it to the party that called you; do not call this tool again.)"

	refusalMemberText = "the text meant for the member matched a blocked pattern of the output policy, so the call was not made; leave that content out and call again"

	refusalWithdrawn = "这个工具已从本次运行撤下，不再提供；不要再调用。 (This tool was withdrawn from this run after repeated failures; do not call it again, and say in your answer what could not be done.)"
)

// loopGuard counts the failures of the run's tools. It holds no state that the stored thread does not: see turn.loopRebuild.
type loopGuard struct {
	counts    map[string]int  // failures of one key since the tool last succeeded
	total     map[string]int  // failures of any key of one tool since it last succeeded
	withdrawn map[string]bool // the tools the run no longer offers
	seen      map[string]bool // the keys already counted in a step (step id + key)
}

func newLoopGuard() *loopGuard {
	return &loopGuard{counts: map[string]int{}, total: map[string]int{}, withdrawn: map[string]bool{}, seen: map[string]bool{}}
}

const (
	loopIgnored = iota // not a success and not a failure that counts
	loopSuccess
	loopFailure
)

// loopFail is the identity of a failure: the tool, the class of the error and its code.
type loopFail struct{ key, tool, class, code string }

var (
	rpcErrRE   = regexp.MustCompile(`^tool call failed: MCP error (-?\d+)`)
	httpErrRE  = regexp.MustCompile(`^tool call failed: gateway HTTP (\d+)`)
	errCodeRE  = regexp.MustCompile(`(?i)"?errorCode"?\s*[:=]\s*"?([A-Za-z0-9_.\-]+)`)
	quotedRE   = regexp.MustCompile("\"[^\"]*\"|'[^']*'|`[^`]*`")
	uuidRE     = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	pathRE     = regexp.MustCompile(`(?:[a-z][a-z0-9+.-]*://)?[^\s]*[/\\][^\s]*`)
	hexRE      = regexp.MustCompile(`\b(?:0x)?[0-9a-f]{6,}\b`)
	digitsRE   = regexp.MustCompile(`[0-9]+`)
	spacesRE   = regexp.MustCompile(`\s+`)
	hostCodeRE = []struct {
		re   *regexp.Regexp
		code string
	}{
		{regexp.MustCompile(`cannot deliver files|不能交付文件|files cannot be delivered`), "cannot_deliver"},
		{regexp.MustCompile(`matched a blocked pattern`), "member_text_blocked"},
		{regexp.MustCompile(`wrapping up`), "wrap_up"},
		{regexp.MustCompile(`too many tool calls`), "too_many_calls"},
		{regexp.MustCompile(`tool not available`), "not_available"},
		{regexp.MustCompile(`not run: the gateway now marks`), "marked_unscreened"},
		{regexp.MustCompile(`must be attachment:n|there is no attachment`), "bad_attachment"},
	}
)

// cutAdvice returns s without what the HOST appended.
func cutAdvice(s string) string {
	if i := strings.Index(s, loopMark); i >= 0 {
		return s[:i]
	}
	return s
}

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

func argsDigest(args string) string {
	canon, err := canonical.Canonical(json.RawMessage(args))
	if err != nil {
		canon = []byte(args)
	}
	return shortHash(string(canon))
}

// loopOutcome says what a call's stored result is to the guard: a success of the tool, a failure with its identity, or nothing. content and
// errText are the fields of the tool message; args is the call's arguments.
func loopOutcome(tool string, openWorld bool, args, content, errText string) (int, loopFail) {
	content, errText = cutAdvice(content), cutAdvice(errText)
	if errText == "" {
		return loopSuccess, loopFail{}
	}
	low := strings.ToLower(errText + "\n" + content)
	var class, code string
	switch {
	case strings.HasPrefix(errText, "interrupted:"), strings.Contains(errText, "before this call"),
		strings.Contains(errText, "the user rejected"), strings.Contains(errText, "the confirmation request expired"),
		strings.Contains(errText, "withdrawn from this run"):
		return loopIgnored, loopFail{}
	case rpcErrRE.MatchString(errText):
		m := rpcErrRE.FindStringSubmatch(errText)
		n, _ := strconv.Atoi(m[1])
		if n == -32029 {
			return loopIgnored, loopFail{}
		}
		class, code = "rpc", m[1]
		if n == -32602 {
			reason := strings.TrimPrefix(errText, m[0])
			code += ":" + shortHash(normalise(reason, args))
		}
	case httpErrRE.MatchString(errText):
		n, _ := strconv.Atoi(httpErrRE.FindStringSubmatch(errText)[1])
		if n == 429 || n >= 500 {
			return loopIgnored, loopFail{}
		}
		class, code = "http", strconv.Itoa(n)
	case strings.HasPrefix(errText, "tool call failed: "):
		if strings.Contains(low, "deadline exceeded") || strings.Contains(low, "timed out") || strings.Contains(low, "timeout") {
			return loopIgnored, loopFail{} // ToolTimeout
		}
		class, code = "transport", shortHash(normalise(strings.TrimPrefix(errText, "tool call failed: "), args))
	case errText == "the tool reported an error":
		if strings.Contains(low, "capacity") || strings.Contains(low, "busy") {
			return loopIgnored, loopFail{} // the sandbox is full or busy: later, not different
		}
		class = "tool"
		if m := errCodeRE.FindStringSubmatch(content); m != nil {
			code = m[1]
		} else {
			code = shortHash(normalise(content, args))
		}
	default:
		class = "host"
		code = ""
		for _, h := range hostCodeRE {
			if h.re.MatchString(errText) {
				code = h.code
				break
			}
		}
		if code == "" {
			code = shortHash(normalise(errText, args))
		}
	}
	key := tool + "\x00" + class + "\x00" + code
	if openWorld {
		key += "\x00" + argsDigest(args) // a set of addresses failing alike must not stop the run
	}
	return loopFailure, loopFail{key: key, tool: tool, class: class, code: code}
}

// observe takes one result into the counts. stepID is the assistant message of the call: one step counts a key once, so that a parallel group
// of the same call counts once. It returns the action the count calls for ("", advise or withdraw) and the number it counted.
func (g *loopGuard) observe(stepID string, kind int, tool string, f loopFail) (action string, count int) {
	switch kind {
	case loopSuccess:
		prefix := tool + "\x00"
		for k := range g.counts {
			if strings.HasPrefix(k, prefix) {
				delete(g.counts, k)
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
		g.total[tool]++
		n, tot := g.counts[f.key], g.total[tool]
		switch {
		case n >= loopWithdrawAt:
			g.withdrawn[tool] = true
			return "withdraw", n
		case tot >= loopToolCap:
			g.withdrawn[tool] = true
			return "withdraw", tot
		case n >= loopAdviseAt:
			return "advise", n
		}
	}
	return "", 0
}

// loopAdvice is what is appended to the result that reached a threshold.
func loopAdvice(subagent bool, action string, n int) string {
	var b strings.Builder
	b.WriteString(loopMark)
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

// openWorldTool reports whether the gateway lists the tool as open-world, or as one that sends content out.
func (t *turn) openWorldTool(name string) bool { return t.openWorld[name] || t.external[name] }

// loopRebuild builds the guard from the run's stored tool messages: the messages after the last user message, which are this run's. A run
// that was claimed again, or resumed after a confirmation, has the same counts as the worker before it.
func (t *turn) loopRebuild() {
	g := newLoopGuard()
	t.lg = g
	start := 0
	for i, m := range t.messages {
		if m.Role == agui.RoleUser {
			start = i + 1
		}
	}
	type callRef struct{ step, tool, args string }
	calls := map[string]callRef{}
	for _, m := range t.messages[start:] {
		switch m.Role {
		case agui.RoleAssistant:
			for _, c := range m.ToolCalls {
				calls[c.ID] = callRef{m.ID, c.Function.Name, c.Function.Arguments}
			}
		case agui.RoleTool:
			c, ok := calls[m.ToolCallID]
			if !ok || !t.visible[c.tool] {
				continue
			}
			kind, f := loopOutcome(c.tool, t.openWorldTool(c.tool), c.args, m.Content, m.Error)
			g.observe(c.step, kind, c.tool, f)
		}
	}
}

// loopObserve counts the result of a gateway call as it is about to be written, and appends the advice to it when a threshold is reached.
// It returns the event to write with the call's answer.
func (t *turn) loopObserve(tc run.ToolCall, o *callOutcome) []agui.Event {
	if t.lg == nil || !t.visible[tc.Tool] {
		return nil
	}
	errText := o.errText
	if o.ok {
		errText = ""
	}
	kind, f := loopOutcome(tc.Tool, t.openWorldTool(tc.Tool), tc.Arguments, o.result, errText)
	action, n := t.lg.observe(tc.MessageID, kind, tc.Tool, f)
	if action == "" {
		return nil
	}
	advice := loopAdvice(t.subagentRun(), action, n)
	if o.result != "" {
		o.result += advice
	} else {
		o.errText += advice
	}
	return []agui.Event{agui.Custom(agui.CustomToolLoop, map[string]any{"tool": tc.Tool, "class": f.class, "code": f.code, "count": n, "action": action})}
}

// memberTextProperties returns the top-level properties of a tool's input schema that take text for the member.
func memberTextProperties(schema json.RawMessage) []string {
	var s struct {
		Properties map[string]struct {
			Format string `json:"format"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	var out []string
	for name, p := range s.Properties {
		if p.Format == formatMemberText {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// memberTextRefusal checks the properties of a call that are meant for the member against the blocked patterns (D28). A hit refuses the call;
// the text is never changed.
func (t *turn) memberTextRefusal(tc run.ToolCall) string {
	names := t.memberText[tc.Tool]
	if len(names) == 0 {
		return ""
	}
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(tc.Arguments), &args) != nil {
		return ""
	}
	for _, name := range names {
		raw, ok := args[name]
		if !ok {
			continue
		}
		text := string(raw)
		var s string
		if json.Unmarshal(raw, &s) == nil {
			text = s
		}
		if t.output.Check(text) != "" {
			t.guardMetric("member_text", "blocked")
			return refusalMemberText
		}
	}
	return ""
}

// undelivered reports whether a sandbox workspace of this thread may hold a file that was not delivered: a file written, or a command run,
// after the last export. The sandbox is not asked; the stored calls are read.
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
		if m.Role != agui.RoleTool || m.Error != "" {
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

// answerDenied answers a call the policy denied. A denial counts for the loop guard like a failure (design 6.4).
func (t *turn) answerDenied(tc run.ToolCall, reason string) error {
	o := callOutcome{state: run.CallDenied, errText: reason}
	events := t.loopObserve(tc, &o)
	return t.answerWith(tc, run.CallDenied, "", o.errText, events...)
}

func (g *loopGuard) isWithdrawn(tool string) bool { return g != nil && g.withdrawn[tool] }

func (g *loopGuard) withdrawnTools() map[string]bool {
	if g == nil {
		return nil
	}
	return g.withdrawn
}
