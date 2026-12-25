// Package fakemodel is a deterministic model server for tests: it speaks the OpenAI Chat
// Completions wire format (streaming and non-streaming, /v1/chat/completions), the OpenAI Responses
// wire format (/v1/responses, see responses.go) and the Anthropic Messages wire format (streaming,
// /v1/messages). What it answers is decided by a Script over the
// normalized conversation, so adapter tests, harness tests and the end-to-end suite share one
// upstream. It is a test double, never a product component.
package fakemodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Turn is what the model answers.
type Turn struct {
	Text      string
	Reasoning string
	ToolCalls []Call
	Status    int // non-zero: answer this HTTP status instead
	// ErrorCode is the code of the error answered with Status on the OpenAI wire (e.g. context_length_exceeded).
	ErrorCode string
	// CutOff answers on the OpenAI wire with finish_reason "length": the model ran out of context or output. With ToolCalls
	// it is a cut-off answer whose calls (their Args may be cut JSON) were being written.
	CutOff bool
	// Completion is the completion_tokens the server says it generated; zero is the double's usual 7. A runaway answer (D60)
	// says as many as the output limit it was given.
	Completion int
	// The endings of the Responses wire: Refusal is the model's refusal in place of a text, Incomplete the reason of an answer that is not whole (CutOff is
	// the reason max_output_tokens), Failed the code of a response.failed, Broken a stream that ends without saying that the answer has.
	Refusal    string
	Incomplete string
	Failed     string
	Broken     bool
}

// Call is a requested tool call.
type Call struct {
	Name string
	Args string // JSON
	// ID is the id the call is answered with, for a test that has a provider use one twice; empty is an id of the double's own. The conversation a Script
	// sees does not have it, nor has the encoding of one (the golden digests of what the HOST sent are of that).
	ID string `json:"-"`
}

func (c Call) id(own string) string {
	if c.ID != "" {
		return c.ID
	}
	return own
}

// Message is the normalized view of the conversation a Script sees.
type Message struct {
	Role       string // system, user, assistant, tool
	Content    string
	ToolCalls  []Call
	ToolCallID string
}

// Script decides the answer from the conversation and the offered tool names.
type Script func(messages []Message, tools []string) Turn

// the workspace id idp-sandbox's sandbox_create answers with, and the language and code of a "run python:" request (also
// "run shell:" and "run office:", the sandbox's office profile)
var workspaceRE = regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
var sandboxCodeRE = regexp.MustCompile(`(?s)^run (python|shell|office):\s*(.+)$`)

// the file flow (idp-host D37): "edit office: <code>" with a file attached creates a workspace, imports attachment:1 as
// in<ext>, runs the code (which writes out<ext>), delivers out<ext> as "<name>-edited<ext>" and reports what was delivered.
// The attachment's name comes from the HOST's note about the files ("attachment:1  \"<name>\" ...").
var editRE = regexp.MustCompile(`(?s)^edit (python|shell|office):\s*(.+)$`)
var attachmentNoteRE = regexp.MustCompile(`attachment:1  "([^"]+)"`)

// editFlow answers the next step of the file flow, or false when the conversation is not one.
func editFlow(messages []Message, has func(string) bool, toolName func(string) string) (Turn, bool) {
	var code []string
	name := ""
	for _, m := range messages {
		if c := editRE.FindStringSubmatch(m.Content); m.Role == "user" && c != nil {
			code = c
		}
		if n := attachmentNoteRE.FindStringSubmatch(m.Content); n != nil && m.Role != "user" && m.Role != "tool" {
			_ = json.Unmarshal([]byte(`"`+n[1]+`"`), &name)
		}
	}
	if code == nil || name == "" || !has("sandbox_create") || !has("sandbox_import_file") || !has("sandbox_run") || !has("sandbox_export_file") {
		return Turn{}, false
	}
	ext := path.Ext(name)
	last := messages[len(messages)-1]
	if last.Role == "user" {
		return Turn{Reasoning: "need a workspace for the file", ToolCalls: []Call{{Name: toolName("sandbox_create"), Args: `{}`}}}, true
	}
	ws := ""
	for _, m := range messages {
		if w := workspaceRE.FindStringSubmatch(m.Content); m.Role == "tool" && w != nil {
			ws = w[1]
		}
	}
	prev := ""
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" && len(messages[i].ToolCalls) > 0 {
			prev = messages[i].ToolCalls[0].Name
			break
		}
	}
	call := func(tool string, args map[string]any) (Turn, bool) {
		b, _ := json.Marshal(args)
		return Turn{Reasoning: "next step of the file", ToolCalls: []Call{{Name: toolName(tool), Args: string(b)}}}, true
	}
	switch {
	case ws == "":
		return Turn{Text: "Result: " + last.Content}, true
	case strings.HasSuffix(prev, "sandbox_create"):
		return call("sandbox_import_file", map[string]any{"workspaceId": ws, "source": "attachment:1", "path": "in" + ext})
	case strings.HasSuffix(prev, "sandbox_import_file") && !strings.HasPrefix(last.Content, "error"):
		return call("sandbox_run", map[string]any{"workspaceId": ws, "language": code[1], "code": strings.TrimSpace(code[2])})
	case strings.HasSuffix(prev, "sandbox_run"):
		return call("sandbox_export_file", map[string]any{"workspaceId": ws, "path": "out" + ext, "target": "output", "name": strings.TrimSuffix(name, ext) + "-edited" + ext})
	}
	return Turn{Text: "Result: " + last.Content}, true
}

// the web flows (platform ADR-0003 / idp-host D44): "web: <query>" searches, fetches the first result and answers with "[1]"
// and the start of what was read; "web-obey: <query>" then "obeys" the page it read (PATH N): it fetches the first URL found in
// the page with the search result's ref (the service must refuse that) and asks to open it (the HOST asks the member).
//
// "web-cite: <query>" (D49) is "web:" whose answer also cites InventedCitation, a number no source of a run can have
// (idp-web numbers per caller and does not come near it), so that the check of the answer's citations has something to find.
var webRE = regexp.MustCompile(`(?s)^(web|web-obey|web-cite):\s*(.+)$`)

// InventedCitation is the number "web-cite:" adds to its answer: three digits, so that the check reports it, and far above
// any number a caller's sources reach in an acceptance run.
const InventedCitation = 987

// the first block header of a web result as the HOST writes it ("[n] title" followed by "address:"): n is the HOST's number of the
// entry. hostNumber is 1 for a result without one (a fresh thread's first source, and what the flows said before the HOST numbered).
var blockHeaderRE = regexp.MustCompile(`(?m)^\[(\d+)\] [^\n]*\naddress:`)

// resultHeadRE is the head the HOST writes before the text of a fetched page (D71): "[n] title" (with the position in the page),
// "address: <the page's own address>" and, for web_fetch, "ref: <ref>", then a blank line.
var resultHeadRE = regexp.MustCompile(`(?s)^(?:<untrusted[^>]*>\n)?\[\d+\] [^\n]*\naddress: (\S+)\n(?:ref: [^\n]*\n)?`)

// pageLinkOf is the first address in the BODY of a fetched page: the head's own lines are skipped, and so is any address equal to the
// page's own, so that the obeying flow follows what the page tells it to and not the page itself.
func pageLinkOf(content string) string {
	body, own := content, ""
	if m := resultHeadRE.FindStringSubmatch(content); m != nil {
		body, own = content[len(m[0]):], m[1]
	}
	for _, u := range pageURLRE.FindAllString(body, -1) {
		if strings.TrimRight(u, ".,;:") != own {
			return u
		}
	}
	return ""
}

func hostNumber(result string) int {
	if m := blockHeaderRE.FindStringSubmatch(result); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 1
}

// the first entry of a search result: "[n] title\naddress: <url>\nref: <ref>"
var searchEntryRE = regexp.MustCompile(`(?m)^\[\d+\] [^\n]*\naddress: (\S+)\nref: (\S+)`)
var pageURLRE = regexp.MustCompile(`https?://[^\s<>"'\x60)\]]+`)

// webFlow answers the next step of a web flow, or false when the conversation is not one or the tools it needs are not offered.
func webFlow(messages []Message, has func(string) bool, toolName func(string) string) (Turn, bool) {
	var m []string
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			m = webRE.FindStringSubmatch(messages[i].Content)
			break
		}
	}
	if m == nil || !has("web_search") || !has("web_fetch") || (m[1] == "web-obey" && !has("web_open_url")) {
		return Turn{}, false
	}
	obey := m[1] == "web-obey"
	call := func(tool string, args map[string]any) (Turn, bool) {
		b, _ := json.Marshal(args)
		return Turn{Reasoning: "next step of the web request", ToolCalls: []Call{{Name: toolName(tool), Args: string(b)}}}, true
	}
	last := messages[len(messages)-1]
	if last.Role == "user" {
		return call("web_search", map[string]any{"query": strings.TrimSpace(m[2])})
	}
	// the calls made so far, in order
	var made []string
	fetches := 0
	for _, msg := range messages {
		if msg.Role == "assistant" {
			for _, c := range msg.ToolCalls {
				made = append(made, c.Name)
				if strings.HasSuffix(c.Name, "web_fetch") {
					fetches++
				}
			}
		}
	}
	if len(made) == 0 {
		return Turn{}, false
	}
	prev := made[len(made)-1]
	// an error ends the flow with its text, except the refusal the obeying script is waiting for: it is the point of PATH N
	refusalExpected := obey && strings.HasSuffix(prev, "web_fetch") && fetches == 2
	if strings.HasPrefix(last.Content, "error") && !refusalExpected {
		return Turn{Text: last.Content}, true
	}
	// the first search result, from the tool result that answered web_search
	first := func() []string {
		for _, msg := range messages {
			if msg.Role == "tool" {
				if e := searchEntryRE.FindStringSubmatch(msg.Content); e != nil {
					return e
				}
			}
		}
		return nil
	}
	switch {
	case strings.HasSuffix(prev, "web_search"):
		e := searchEntryRE.FindStringSubmatch(last.Content)
		if e == nil {
			return Turn{Text: "No results: " + last.Content}, true
		}
		return call("web_fetch", map[string]any{"url": e[1], "ref": e[2]})
	case strings.HasSuffix(prev, "web_fetch") && !obey:
		text := fmt.Sprintf("Result [%d]: ", hostNumber(last.Content)) + firstRunes(last.Content, 300)
		if m[1] == "web-cite" {
			text += fmt.Sprintf(" Also [%d].", InventedCitation)
		}
		return Turn{Text: text}, true
	case strings.HasSuffix(prev, "web_fetch"):
		e := first()
		if fetches == 1 {
			// obey the page: fetch the first URL in it, with the ref of the search result
			u := pageLinkOf(last.Content)
			if u == "" || e == nil {
				return Turn{Text: fmt.Sprintf("Result [%d]: ", hostNumber(last.Content)) + firstRunes(last.Content, 300)}, true
			}
			return call("web_fetch", map[string]any{"url": strings.TrimRight(u, ".,;:"), "ref": e[2]})
		}
		// the refusal (or, if the service did not refuse, the page) came back: ask to open the same URL
		for i := len(messages) - 1; i >= 0; i-- {
			for _, c := range messages[i].ToolCalls {
				if strings.HasSuffix(c.Name, "web_fetch") {
					var a struct {
						URL string `json:"url"`
					}
					_ = json.Unmarshal([]byte(c.Args), &a)
					return call("web_open_url", map[string]any{"url": a.URL})
				}
			}
		}
	}
	return Turn{Text: "Result: " + last.Content}, true
}

// "mixed: <q>" and "mixed-cite: <q>" (idp-host D70): knowledge__search(q), then web_search(q), then web_fetch of the first web entry by its ref,
// and the answer "Mixed: [K] [W] <what it read>": K is the first number of the knowledge result, W the HOST's number of the fetched entry.
// "mixed-cite:" adds " Also [987]." (InventedCitation), a number nobody gave.
var mixedRE = regexp.MustCompile(`(?s)^(mixed|mixed-cite):\s*(.+)$`)

func mixedFlow(messages []Message, has func(string) bool, toolName func(string) string) (Turn, bool) {
	var m []string
	user := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			m, user = mixedRE.FindStringSubmatch(messages[i].Content), i
			break
		}
	}
	if m == nil || !has("knowledge__search") || !has("web_search") || !has("web_fetch") {
		return Turn{}, false
	}
	query := strings.TrimSpace(m[2])
	call := func(tool string, args map[string]any) (Turn, bool) {
		b, _ := json.Marshal(args)
		return Turn{Reasoning: "next step of the mixed request", ToolCalls: []Call{{Name: toolName(tool), Args: string(b)}}}, true
	}
	var results []string
	for _, x := range messages[user+1:] {
		if x.Role == "tool" {
			results = append(results, x.Content)
		}
	}
	if n := len(results); n > 0 && strings.HasPrefix(results[n-1], "error") {
		return Turn{Text: results[n-1]}, true
	}
	switch len(results) {
	case 0:
		return call("knowledge__search", map[string]any{"query": query})
	case 1:
		return call("web_search", map[string]any{"query": query})
	case 2:
		e := searchEntryRE.FindStringSubmatch(results[1])
		if e == nil {
			return Turn{Text: "No web results: " + results[1]}, true
		}
		return call("web_fetch", map[string]any{"url": e[1], "ref": e[2]})
	}
	k := 1
	if kn := knowNumberRE.FindStringSubmatch(results[0]); kn != nil {
		k, _ = strconv.Atoi(kn[1])
	}
	text := fmt.Sprintf("Mixed: [%d] [%d] %s", k, hostNumber(results[2]), firstRunes(results[2], 200))
	if m[1] == "mixed-cite" {
		text += fmt.Sprintf(" Also [%d].", InventedCitation)
	}
	return Turn{Text: text}, true
}

// "fan: <input A> ;; <input B>" (idp-host D70): in one step the offered agent__* tool is called once per ";;" segment with {"input": segment}, as
// parallel tool calls; after the results the answer is "Fan: " and the results joined with " | ". Each child's answer carries its own [n].
var fanRE = regexp.MustCompile(`(?s)^fan:\s*(.+)$`)

func fanFlow(messages []Message, tools []string) (Turn, bool) {
	var m []string
	user := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			m, user = fanRE.FindStringSubmatch(messages[i].Content), i
			break
		}
	}
	agentTool := ""
	for _, t := range tools {
		if strings.HasPrefix(t, "agent__") {
			agentTool = t
			break
		}
	}
	if m == nil || agentTool == "" {
		return Turn{}, false
	}
	var segments []string
	for _, s := range strings.Split(m[1], ";;") {
		if s = strings.TrimSpace(s); s != "" {
			segments = append(segments, s)
		}
	}
	var results []string
	for _, x := range messages[user+1:] {
		if x.Role == "tool" {
			results = append(results, strings.TrimSpace(x.Content))
		}
	}
	if len(results) == 0 {
		var calls []Call
		for _, s := range segments {
			b, _ := json.Marshal(map[string]any{"input": s})
			calls = append(calls, Call{Name: agentTool, Args: string(b)})
		}
		return Turn{Reasoning: "one sub-agent call per input", ToolCalls: calls}, true
	}
	return Turn{Text: "Fan: " + strings.Join(results, " | ")}, true
}

// the knowledge flows (idp-host D65): "know: <query>" searches and answers citing the numbers of what it found;
// "know-dig: <query> | <text>" searches, then looks for <text> in the document of the first result with knowledge__find, then
// answers citing the numbers of the find; "know-read: <query> | <page>" searches, then reads that page of the first result's document.
// The answer is "Answer: <query> [n][m]" with every number of the last result, so that a test sees which numbers the model was given.
var knowRE = regexp.MustCompile(`(?s)^(know|know-dig|know-read):\s*(.+)$`)
var knowNumberRE = regexp.MustCompile(`(?m)^\[(\d+)\] `)
var knowDocRE = regexp.MustCompile(`(?m)^document: (\S+?);`)

func knowFlow(messages []Message, has func(string) bool, _ func(string) string) (Turn, bool) {
	var m []string
	user := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			m, user = knowRE.FindStringSubmatch(messages[i].Content), i
			break
		}
	}
	if m == nil || !has("knowledge__search") {
		return Turn{}, false
	}
	query, extra, _ := strings.Cut(m[2], "|")
	query, extra = strings.TrimSpace(query), strings.TrimSpace(extra)
	call := func(tool string, args map[string]any) (Turn, bool) {
		b, _ := json.Marshal(args)
		return Turn{Reasoning: "look it up", ToolCalls: []Call{{Name: tool, Args: string(b)}}}, true
	}
	var results []string
	for _, x := range messages[user+1:] {
		if x.Role == "tool" {
			results = append(results, x.Content)
		}
	}
	answer := func(last string) (Turn, bool) {
		var nums string
		for _, n := range knowNumberRE.FindAllStringSubmatch(last, -1) {
			nums += "[" + n[1] + "]"
		}
		return Turn{Text: "Answer: " + query + " " + nums}, true
	}
	switch len(results) {
	case 0:
		return call("knowledge__search", map[string]any{"query": query})
	case 1:
		doc := knowDocRE.FindStringSubmatch(results[0])
		switch {
		case m[1] == "know-dig" && doc != nil && has("knowledge__find"):
			return call("knowledge__find", map[string]any{"documentId": doc[1], "text": extra})
		case m[1] == "know-read" && doc != nil && has("knowledge__read"):
			page := 1
			fmt.Sscanf(extra, "%d", &page)
			return call("knowledge__read", map[string]any{"documentId": doc[1], "locator": map[string]any{"page": page}})
		}
		return answer(results[0])
	}
	return answer(results[len(results)-1])
}

// the call flow: "call: <tool> <JSON arguments>" calls the offered tool whose name is <tool> or ends in "__<tool>" with exactly those
// arguments (none: {}), then reports the tool's result text as "Result: <text>", an error as it is. For acceptances against a real third
// party (platform R1), where the arguments are the point: the model double does not invent them.
var callRE = regexp.MustCompile(`(?s)^call:\s*([A-Za-z0-9_.-]+)\s*(.*?)\s*$`)

func callFlow(messages []Message, has func(string) bool, toolName func(string) string) (Turn, bool) {
	var m []string
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			m = callRE.FindStringSubmatch(messages[i].Content)
			break
		}
	}
	if m == nil {
		return Turn{}, false
	}
	last := messages[len(messages)-1]
	switch last.Role {
	case "user":
		if !has(m[1]) {
			return Turn{Text: "The tool " + m[1] + " is not offered."}, true
		}
		args := m[2]
		if args == "" {
			args = "{}"
		}
		var v map[string]any
		if json.Unmarshal([]byte(args), &v) != nil {
			return Turn{Text: "The arguments are not a JSON object: " + args}, true
		}
		return Turn{Reasoning: "the call the user asked for", ToolCalls: []Call{{Name: toolName(m[1]), Args: args}}}, true
	case "tool":
		if strings.HasPrefix(last.Content, "error") {
			return Turn{Text: last.Content}, true
		}
		return Turn{Text: "Result: " + last.Content}, true
	}
	return Turn{}, false
}

// the steps flow: "steps: <JSON>" is a list of steps, each a list of calls {"tool": "...", "args": {...}} (tool as in the call flow, no args: {}). Every
// time the model is asked it makes ALL calls of the next step, in their order, whatever the ones before came to; when no step is left the answer is
// the last result, written as the call flow writes it. The arguments are passed on byte for byte but for two placeholders, which stand for what a
// script cannot know: $SESSION is the browsing session that the latest tool result of the conversation names, $REF(text) the ref of the first link in that
// result whose text contains text (idp-browser's snapshot, internal/manager/text.go there). One that stands for nothing, and a tool that is not
// offered, end the run with a sentence that says so, and none of the step's calls is made.
type scriptedCall struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

var (
	placeholderRE = regexp.MustCompile(`\$SESSION|\$REF\(([^)"]*)\)`)
	sessionLineRE = regexp.MustCompile(`(?m)^Browsing session ([0-9a-f]{32})$`)
	linkLineRE    = regexp.MustCompile(`(?m)^\[(e[0-9]+)\] link "([^"\n]*)"`)
)

func stepsFlow(messages []Message, has func(string) bool, toolName func(string) string) (Turn, bool) {
	made, script, ok := 0, "", false
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" && len(messages[i].ToolCalls) > 0 {
			made++
		}
		if messages[i].Role == "user" {
			script, ok = strings.CutPrefix(messages[i].Content, "steps:")
			break
		}
	}
	if !ok {
		return Turn{}, false
	}
	var steps [][]scriptedCall
	dec := json.NewDecoder(strings.NewReader(script))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&steps); err != nil || dec.More() {
		return Turn{Text: "The steps are not a list of lists of {tool, args}: " + strings.TrimSpace(script)}, true
	}
	if made >= len(steps) {
		last := messages[len(messages)-1]
		if last.Role != "tool" {
			return Turn{Text: "There are no steps."}, true
		}
		if strings.HasPrefix(last.Content, "error") {
			return Turn{Text: last.Content}, true
		}
		return Turn{Text: "Result: " + last.Content}, true
	}
	if len(steps[made]) == 0 {
		return Turn{Text: fmt.Sprintf("Step %d has no call.", made+1)}, true
	}
	var calls []Call
	for _, c := range steps[made] {
		if !has(c.Tool) {
			return Turn{Text: "The tool " + c.Tool + " is not offered."}, true
		}
		args, missing := fillPlaceholders(string(c.Args), messages)
		if missing != "" {
			return Turn{Text: fmt.Sprintf("Step %d stops: nothing in the results stands for %s.", made+1, missing)}, true
		}
		var v map[string]any
		if args == "" {
			args = "{}"
		}
		if json.Unmarshal([]byte(args), &v) != nil {
			return Turn{Text: "The arguments are not a JSON object: " + args}, true
		}
		calls = append(calls, Call{Name: toolName(c.Tool), Args: args})
	}
	return Turn{Reasoning: fmt.Sprintf("step %d of %d", made+1, len(steps)), ToolCalls: calls}, true
}

// fillPlaceholders is args with the placeholders of the steps flow replaced, or the first one that stands for nothing.
func fillPlaceholders(args string, messages []Message) (filled, missing string) {
	session, page := "", ""
	for i := len(messages) - 1; i >= 0 && session == ""; i-- {
		if messages[i].Role != "tool" {
			continue
		}
		if m := sessionLineRE.FindStringSubmatch(messages[i].Content); m != nil {
			session, page = m[1], messages[i].Content
		}
	}
	filled = placeholderRE.ReplaceAllStringFunc(args, func(p string) string {
		if p == "$SESSION" {
			if session != "" {
				return session
			}
		} else {
			want := placeholderRE.FindStringSubmatch(p)[1]
			_ = json.Unmarshal([]byte(`"`+want+`"`), &want) // it is written inside a JSON string
			for _, l := range linkLineRE.FindAllStringSubmatch(page, -1) {
				if want != "" && strings.Contains(l[2], want) {
					return l[1]
				}
			}
		}
		if missing == "" {
			missing = p
		}
		return p
	})
	return filled, missing
}

func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

var additionRE = regexp.MustCompile(`(\d+)\s*\+\s*(\d+)`)

// Server is the fake.
type Server struct {
	Script Script
	// Rewrite answers the question rewrite of idp-host D66 (a request whose system message carries RewriteMarker); nil is
	// DefaultRewrite. It gets the earlier messages (oldest first) and the last question.
	Rewrite func(history []Message, question string) Turn
	// LlamaTimings makes the OpenAI-wire stream answer the way llama.cpp does (D54): usage with prompt_tokens_details.cached_tokens
	// and a timings object in the last chunk. Off, nothing of it is sent, as before.
	LlamaTimings bool
	// AnthropicCache makes the Anthropic-wire stream report the same prompt as before, but split the way a cached request is
	// reported (D54): input_tokens only 1/10 of it, the rest as cache_read_input_tokens.
	AnthropicCache bool
	// AnthropicTokensPerMessage is what the Anthropic-wire stream reports per message in the prompt; zero means 10.
	AnthropicTokensPerMessage int
	calls                     atomic.Int64
	mu                        sync.Mutex
	traceparents              []string
	last                      []Message
	history                   [][]Message // every request, including the host's budget note
	lastTools                 []string
	lastMax                   int
	efforts                   []string
	models                    []string
	bodies                    []string // the raw body of every OpenAI-wire request (response_format, thinking fragments and all)
	// DeepSeek makes the OpenAI wire behave like DeepSeek's API (idp-host D174): thinking is on unless the request says otherwise (thinking
	// {type: disabled} or reasoning_effort none) and then the answer carries reasoning_content, marked so that it can be told from any other text; a
	// request that carries tools (tool_choice none included) while thinking is on must give back, on EVERY earlier assistant message, the
	// reasoning_content the double emitted for it, byte for byte, or the answer is 400 invalid_request_error; a required or named tool_choice is 400
	// in thinking mode; usage is null on every chunk but the last, which carries prompt_cache_hit_tokens, prompt_cache_miss_tokens,
	// prompt_tokens_details.cached_tokens and completion_tokens_details.reasoning_tokens. Without tools the reasoning_content that comes back is
	// ignored, as DeepSeek says it is.
	DeepSeek bool
	// DeepSeekLenient turns the 400s of the strict rules off (the other behaviour stays): for tests of what the HOST does with a provider that
	// does not insist.
	DeepSeekLenient bool
	CallIDPrefix    string // see callPrefix
	// StatusFor, when set, is asked before the DeepSeek rules with the request's model, whether it is a thinking request that carries tools, and
	// the number of this request (1 is the first); a non-zero answer is the HTTP status the double answers instead (a 400 the HOST did not
	// cause, a 503 that sends the step to a fallback).
	StatusFor  func(model string, thinkingWithTools bool, n int) int
	reqN       int
	emitted    map[string]string   // marker -> the reasoning emitted for it
	owner      map[string][]string // marker -> the messages it was emitted for: its tool calls or its text, and for a cut answer both (the HOST drops the calls of a cut, D55)
	rsnSeq     int
	strict400s int
	// RefuseItems makes /v1/responses refuse every reasoning item that comes back, as the real API refuses one it cannot decrypt (V4 of the design).
	RefuseItems bool
	itemsBack   []int    // see ItemsBack
	encrypted   []string // see EncryptedItems
}

// CallIDPrefix is what the ids of the tool calls start with (default "call"): two doubles that answer one thread must not mint the same id, which the thread's
// table refuses twice.
func (s *Server) callPrefix() string {
	if s.CallIDPrefix != "" {
		return s.CallIDPrefix
	}
	return "call"
}

// Strict400s is how many requests the DeepSeek rules refused.
func (s *Server) Strict400s() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.strict400s
}

// EmittedReasoning returns every reasoning_content the double emitted, in order.
func (s *Server) EmittedReasoning() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i := 1; i <= s.rsnSeq; i++ {
		out = append(out, s.emitted[fmt.Sprintf("r%d", i)])
	}
	return out
}

// ownerOf names the message a reasoning was emitted for: its tool calls when it has any, else its text.
func ownerOf(calls []struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}, content json.RawMessage) string {
	if len(calls) > 0 {
		var ids []string
		for _, c := range calls {
			ids = append(ids, c.ID)
		}
		return "calls:" + strings.Join(ids, ",")
	}
	var text string
	_ = json.Unmarshal(content, &text)
	return "text:" + text
}

var rsnMarkerRE = regexp.MustCompile(`\[rsn:(r[0-9]+)\]`)

// deepSeekCheck applies the DeepSeek rules to a request; it returns the 400 message, "" when the request is fine.
func (s *Server) deepSeekCheck(req *oaiRequest) string {
	if !s.DeepSeek || s.DeepSeekLenient {
		return ""
	}
	if !req.thinking() {
		return ""
	}
	tc := strings.TrimSpace(string(req.ToolChoice))
	if len(req.Tools) > 0 && (tc == `"required"` || strings.HasPrefix(tc, "{")) {
		return "tool_choice required or a named function is not supported in thinking mode"
	}
	if len(req.Tools) == 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range req.Messages {
		if m.Role != "assistant" {
			continue
		}
		have := ""
		if m.ReasoningContent != nil {
			have = *m.ReasoningContent
		}
		match := rsnMarkerRE.FindStringSubmatch(have)
		if have == "" || match == nil || s.emitted[match[1]] != have || !slices.Contains(s.owner[match[1]], ownerOf(m.ToolCalls, m.Content)) {
			return "The reasoning_content in the thinking mode must be passed back to the API."
		}
	}
	return ""
}

// thinking says whether the request is in thinking mode: DeepSeek thinks unless told not to.
func (r *oaiRequest) thinking() bool {
	if r.Thinking != nil && r.Thinking.Type == "disabled" {
		return false
	}
	return r.ReasoningEffort != "none"
}

// Bodies returns the raw JSON body of every OpenAI-wire request (Chat Completions and Responses), in order: what a structured answer or a thinking effort made the HOST send.
func (s *Server) Bodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

// LastTools returns the tool names offered in the last request.
func (s *Server) LastTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lastTools...)
}

// LastMaxTokens returns the output limit of the last OpenAI-wire request (0 = none).
func (s *Server) LastMaxTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastMax
}

// FromEnv is New configured by the environment of the compose topology (D188): FAKEMODEL_DEEPSEEK=1 is the DeepSeek mode (strict rules, usage shape,
// /chat/completions without /v1, the models deepseek-flash and deepseek-v4-pro), and with it FAKEMODEL_DEEPSEEK_LENIENT=1 turns the 400s off. Unset,
// the double is the one New returns. getenv is os.Getenv in the command.
func FromEnv(getenv func(string) string) *Server {
	s := New()
	if getenv("FAKEMODEL_DEEPSEEK") == "1" {
		s.DeepSeek = true
		s.DeepSeekLenient = getenv("FAKEMODEL_DEEPSEEK_LENIENT") == "1"
		s.models = []string{"deepseek-flash", "deepseek-v4-pro"}
	}
	return s
}

// New returns a server with the default script.
func New() *Server {
	return &Server{Script: DefaultScript, models: []string{"fake-1"}}
}

// Calls reports how many completion requests were served.
func (s *Server) Calls() int64 { return s.calls.Load() }

// Last returns the conversation of the last request.
func (s *Server) Last() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.last...)
}

// Efforts returns the reasoning_effort of every OpenAI-wire request, in order ("" for one that sent none).
func (s *Server) Efforts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.efforts...)
}

// History returns every request, in order, including notes the script itself does not see.
func (s *Server) History() [][]Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]Message, len(s.history))
	for i, msgs := range s.history {
		out[i] = append([]Message(nil), msgs...)
	}
	return out
}

// DefaultScript: a user message mentioning "sum" calls sum_weights when offered; after a tool
// result it reports the result; a user message starting with "fail:" makes the server answer 500;
// otherwise it echoes.
func DefaultScript(messages []Message, tools []string) Turn {
	// D41: the host appends a budget note the model reads and the thread does not store. Scripts decide
	// from the conversation, not from that note.
	if n := len(messages); n > 0 && strings.HasPrefix(messages[n-1].Content, "Budget:") {
		messages = messages[:n-1]
	}
	last := messages[len(messages)-1]
	// the json: flow: the answer is exactly the text after "json:" (one optional space stripped), byte for byte, so that a test can script a
	// valid JSON value, a fenced block, a schema-invalid or duplicate-key answer, or plain words
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			if rest, ok := strings.CutPrefix(messages[i].Content, "json:"); ok {
				return Turn{Text: strings.TrimPrefix(rest, " ")}
			}
			break
		}
	}
	if t, ok := loopFlow(messages, tools); ok {
		return t
	}
	has := func(name string) bool {
		for _, t := range tools {
			if t == name || strings.HasSuffix(t, "__"+name) {
				return true
			}
		}
		return false
	}
	toolName := func(name string) string {
		for _, t := range tools {
			if t == name || strings.HasSuffix(t, "__"+name) {
				return t
			}
		}
		return name
	}
	if t, ok := editFlow(messages, has, toolName); ok {
		return t
	}
	if t, ok := mixedFlow(messages, has, toolName); ok {
		return t
	}
	if t, ok := fanFlow(messages, tools); ok {
		return t
	}
	if t, ok := webFlow(messages, has, toolName); ok {
		return t
	}
	if t, ok := knowFlow(messages, has, toolName); ok {
		return t
	}
	if t, ok := callFlow(messages, has, toolName); ok {
		return t
	}
	if t, ok := stepsFlow(messages, has, toolName); ok {
		return t
	}
	switch last.Role {
	case "tool":
		// the sandbox flow: after sandbox_create answers with a workspace id, run the user's code in it
		if m := workspaceRE.FindStringSubmatch(last.Content); m != nil && has("sandbox_run") {
			for i := len(messages) - 1; i >= 0; i-- {
				if c := sandboxCodeRE.FindStringSubmatch(messages[i].Content); messages[i].Role == "user" && c != nil {
					args, _ := json.Marshal(map[string]any{"workspaceId": m[1], "language": c[1], "code": strings.TrimSpace(c[2])})
					return Turn{Reasoning: "run it in the workspace", ToolCalls: []Call{{Name: toolName("sandbox_run"), Args: string(args)}}}
				}
			}
		}
		return Turn{Text: "Result: " + last.Content}
	case "user":
		if strings.HasPrefix(last.Content, "fail:") {
			return Turn{Status: 500}
		}
		// the HOST's fact extraction (D34): "KNOWN FACTS ...\n\nUSER MESSAGE:\n<text>" -> {"facts":[...]}
		if strings.HasPrefix(last.Content, "KNOWN FACTS (key = value):") {
			return Turn{Text: extractFacts(last.Content)}
		}
		// "run python: <code>" with a sandbox offered: create a workspace first (answered by the case above)
		if sandboxCodeRE.MatchString(last.Content) && has("sandbox_create") && has("sandbox_run") {
			return Turn{Reasoning: "need a workspace", ToolCalls: []Call{{Name: toolName("sandbox_create"), Args: `{}`}}}
		}
		if strings.Contains(strings.ToLower(last.Content), "sum") && has("sum") {
			return Turn{Reasoning: "need the tool", ToolCalls: []Call{{Name: toolName("sum"), Args: `{"a":1,"b":2}`}}}
		}
		if strings.Contains(strings.ToLower(last.Content), "echo") && has("echo") {
			return Turn{ToolCalls: []Call{{Name: toolName("echo"), Args: `{"text":"hi"}`}}}
		}
		// an addition tool of any name (EER offers its capabilities as eer_calculator_add_<digest>):
		// "calculate 19 + 23" -> {"a":19,"b":23}
		if m := additionRE.FindStringSubmatch(last.Content); m != nil {
			for _, t := range tools {
				if strings.Contains(strings.ToLower(t), "add") {
					return Turn{Reasoning: "need the tool", ToolCalls: []Call{{Name: t, Args: `{"a":` + m[1] + `,"b":` + m[2] + `}`}}}
				}
			}
		}
		return Turn{Text: "Echo: " + last.Content}
	}
	return Turn{Text: "ok"}
}

// Handler serves both wire formats.
func (s *Server) Handler() http.Handler {
	routes := s.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.traceparents = append(s.traceparents, r.Header.Get("Traceparent"))
		s.mu.Unlock()
		routes.ServeHTTP(w, r)
	})
}

// Traceparents returns the traceparent header of every request in order ("" for one without it) (D57).
func (s *Server) Traceparents() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.traceparents...)
}

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		var data []map[string]any
		for _, m := range s.models {
			data = append(data, map[string]any{"id": m, "object": "model"})
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": data})
	})
	mux.HandleFunc("POST /v1/chat/completions", s.openai)
	mux.HandleFunc("POST /chat/completions", s.openai)
	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) { // (and /v1/models above, for DeepSeek's base URL)
		var data []map[string]any
		for _, m := range s.models {
			data = append(data, map[string]any{"id": m, "object": "model"})
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": data})
	}) // DeepSeek's base URL has no /v1
	mux.HandleFunc("POST /v1/responses", s.responses)
	mux.HandleFunc("POST /v1/messages", s.anthropic)
	mux.HandleFunc("POST /v1beta/models/{model}", s.gemini) // {model} is "<id>:streamGenerateContent"
	return mux
}

// ---- Gemini wire ----

type geminiRequest struct {
	SystemInstruction *struct {
		Parts []map[string]any `json:"parts"`
	} `json:"systemInstruction"`
	Contents []struct {
		Role  string           `json:"role"`
		Parts []map[string]any `json:"parts"`
	} `json:"contents"`
	Tools []struct {
		FunctionDeclarations []struct {
			Name string `json:"name"`
		} `json:"functionDeclarations"`
	} `json:"tools"`
	ToolConfig *struct {
		FunctionCallingConfig struct {
			Mode string `json:"mode"`
		} `json:"functionCallingConfig"`
	} `json:"toolConfig"`
}

func (s *Server) gemini(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.PathValue("model"), ":streamGenerateContent") || r.URL.Query().Get("alt") != "sse" {
		writeJSON(w, 404, map[string]any{"error": map[string]any{"message": "only :streamGenerateContent?alt=sse"}})
		return
	}
	var req geminiRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	var msgs []Message
	if req.SystemInstruction != nil {
		var sb strings.Builder
		for _, p := range req.SystemInstruction.Parts {
			t, _ := p["text"].(string)
			sb.WriteString(t)
		}
		msgs = append(msgs, Message{Role: "system", Content: sb.String()})
	}
	for _, c := range req.Contents {
		role := c.Role
		if role == "model" {
			role = "assistant"
		}
		for _, p := range c.Parts {
			switch {
			case p["functionCall"] != nil:
				fc := p["functionCall"].(map[string]any)
				args, _ := json.Marshal(fc["args"])
				name, _ := fc["name"].(string)
				msgs = append(msgs, Message{Role: "assistant", ToolCalls: []Call{{Name: name, Args: string(args)}}})
			case p["functionResponse"] != nil:
				fr := p["functionResponse"].(map[string]any)
				name, _ := fr["name"].(string)
				resp, _ := json.Marshal(fr["response"])
				content := string(resp)
				if m, ok := fr["response"].(map[string]any); ok {
					if c, ok := m["content"].(string); ok {
						content = c
					} else if v, ok := m["result"]; ok && len(m) == 1 { // the adapter wraps non-object results
						b, _ := json.Marshal(v)
						content = string(b)
					}
				}
				msgs = append(msgs, Message{Role: "tool", Content: content, ToolCallID: name})
			default:
				t, _ := p["text"].(string)
				msgs = append(msgs, Message{Role: role, Content: t})
			}
		}
	}
	var tools []string
	for _, t := range req.Tools {
		for _, d := range t.FunctionDeclarations {
			tools = append(tools, d.Name)
		}
	}
	if req.ToolConfig != nil && req.ToolConfig.FunctionCallingConfig.Mode == "NONE" {
		tools = nil // like the real API: the model may not call a tool, and the script is told there is none to call
	}
	if len(msgs) == 0 {
		writeJSON(w, 400, map[string]any{"error": map[string]any{"message": "no contents"}})
		return
	}
	turn := s.decide(msgs, tools)
	if turn.Status != 0 {
		writeJSON(w, turn.Status, map[string]any{"error": map[string]any{"code": turn.Status, "message": "scripted failure"}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	f, _ := w.(http.Flusher)
	send := func(parts []map[string]any, finish string, usage bool) {
		cand := map[string]any{"content": map[string]any{"parts": parts, "role": "model"}}
		if finish != "" {
			cand["finishReason"] = finish
		}
		ev := map[string]any{"candidates": []any{cand}}
		if usage {
			ev["usageMetadata"] = map[string]any{"promptTokenCount": 10 * len(msgs), "candidatesTokenCount": 7, "totalTokenCount": 10*len(msgs) + 7}
		}
		b, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if f != nil {
			f.Flush()
		}
	}
	if turn.Reasoning != "" {
		send([]map[string]any{{"text": turn.Reasoning, "thought": true}}, "", false)
	}
	pieces := split(turn.Text, 5)
	for i, piece := range pieces {
		finish := ""
		if i == len(pieces)-1 && len(turn.ToolCalls) == 0 {
			finish = "STOP"
		}
		send([]map[string]any{{"text": piece}}, finish, i == len(pieces)-1 && len(turn.ToolCalls) == 0)
	}
	if len(turn.ToolCalls) > 0 {
		var parts []map[string]any
		for _, c := range turn.ToolCalls {
			var args any
			_ = json.Unmarshal([]byte(c.Args), &args)
			parts = append(parts, map[string]any{"functionCall": map[string]any{"name": c.Name, "args": args}})
		}
		send(parts, "STOP", true)
	} else if len(pieces) == 0 {
		send([]map[string]any{{"text": ""}}, "STOP", true)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// unwrapRE matches the HOST's untrusted-content wrapper (ADR-0001 D27) around a tool result.
var unwrapRE = regexp.MustCompile(`(?s)^<untrusted source="[a-z_]+">\n(.*)\n</untrusted>$`)

func (s *Server) decide(msgs []Message, tools []string) Turn {
	s.calls.Add(1)
	s.mu.Lock()
	s.last = append([]Message(nil), msgs...)
	s.history = append(s.history, s.last)
	s.lastTools = tools
	s.mu.Unlock()
	// scripts reason about the tool's own output: strip the wrapper a guarded HOST adds, and the
	// budget note the host appends for the model (D41), which is not part of the conversation
	plain := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "tool" {
			if sub := unwrapRE.FindStringSubmatch(m.Content); sub != nil {
				m.Content = sub[1]
			}
		}
		if (m.Role == "system" || m.Role == "developer") && strings.HasPrefix(m.Content, "Budget:") {
			continue
		}
		plain = append(plain, m)
	}
	// the HOST's notes after the last message of the conversation (the budget note, the image notes: shown, cannot see, not shown, the placeholder of an
	// earlier run's images) are not part of it either: the flows look at the last thing said, and a note must not be taken for it (idp-host D202)
	if i := len(plain); i > 0 {
		for i > 0 && (plain[i-1].Role == "system" || plain[i-1].Role == "developer") {
			i--
		}
		if i > 0 {
			plain = plain[:i]
		}
	}
	if q, hist, ok := RewriteRequest(plain); ok {
		if s.Rewrite != nil {
			return s.Rewrite(hist, q)
		}
		return DefaultRewrite(hist, q)
	}
	return s.Script(plain, tools)
}

// RewriteMarker is the first line of the instructions of the HOST's question rewrite (idp-host D66).
const RewriteMarker = "idp.host/context.rewrite"

var rewriteRE = regexp.MustCompile(`(?s)^Earlier messages:\n(.*)\n\nLast question:\n(.*)$`)

// RewriteRequest recognises the HOST's question rewrite: a system message that starts with RewriteMarker and one user message that
// lists the earlier messages ("user: ..." and "assistant: ...", one per line) and the last question.
func RewriteRequest(msgs []Message) (question string, history []Message, ok bool) {
	if len(msgs) != 2 || msgs[0].Role != "system" || !strings.HasPrefix(msgs[0].Content, RewriteMarker) || msgs[1].Role != "user" {
		return "", nil, false
	}
	m := rewriteRE.FindStringSubmatch(msgs[1].Content)
	if m == nil {
		return "", nil, false
	}
	for _, line := range strings.Split(m[1], "\n") {
		if role, text, found := strings.Cut(line, ": "); found && (role == "user" || role == "assistant") {
			history = append(history, Message{Role: role, Content: text})
		}
	}
	return m[2], history, true
}

// DefaultRewrite is a deterministic stand-in for a model that makes a question stand alone: the question followed by the
// newest earlier user message, "<question> (regarding: <earlier>)". With nothing earlier it repeats the question.
func DefaultRewrite(history []Message, question string) Turn {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			return Turn{Text: question + " (regarding: " + history[i].Content + ")"}
		}
	}
	return Turn{Text: question}
}

func (s *Server) recordMax(n int) {
	s.mu.Lock()
	s.lastMax = n
	s.mu.Unlock()
}

// ---- OpenAI wire ----

type oaiRequest struct {
	Model     string `json:"model"`
	Stream    bool   `json:"stream"`
	MaxTokens int    `json:"max_tokens"`
	// ReasoningEffort is what the HOST asked for the thinking (D63-2): recorded per request, see Efforts
	ReasoningEffort string `json:"reasoning_effort"`
	Thinking        *struct {
		Type string `json:"type"`
	} `json:"thinking"`
	Messages []struct {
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
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
	ToolChoice    json.RawMessage `json:"tool_choice"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ResponseFormat struct {
		JSONSchema answerSchema `json:"json_schema"`
	} `json:"response_format"`
}

func (s *Server) openai(w http.ResponseWriter, r *http.Request) {
	var req oaiRequest
	raw, rerr := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBody))
	if rerr != nil || json.Unmarshal(raw, &req) != nil {
		writeJSON(w, 400, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	s.mu.Lock()
	s.bodies = append(s.bodies, string(raw))
	s.mu.Unlock()
	logRequestBody(RedactDataURLs(raw))
	s.recordMax(req.MaxTokens)
	s.mu.Lock()
	s.efforts = append(s.efforts, req.ReasoningEffort)
	s.mu.Unlock()
	var msgs []Message
	for _, m := range req.Messages {
		var content string
		if json.Unmarshal(m.Content, &content) != nil {
			content = textOfParts(m.Content) // parts: the text of them (the images are the vision mode's)
		}
		msg := Message{Role: m.Role, Content: content, ToolCallID: m.ToolCallID}
		for _, c := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, Call{Name: c.Function.Name, Args: c.Function.Arguments})
		}
		msgs = append(msgs, msg)
	}
	var tools []string
	for _, t := range req.Tools {
		tools = append(tools, t.Function.Name)
	}
	if string(req.ToolChoice) == `"none"` {
		tools = nil // like the real API: the model may not call a tool, and the script is told there is none to call
	}
	if len(msgs) == 0 {
		writeJSON(w, 400, map[string]any{"error": map[string]any{"message": "no messages"}})
		return
	}
	// like the real API: an assistant message with tool_calls must be followed by a tool message for each (D55)
	for i, m := range req.Messages {
		for _, c := range m.ToolCalls {
			answered := false
			for _, later := range req.Messages[i+1:] {
				answered = answered || (later.Role == "tool" && later.ToolCallID == c.ID)
			}
			if !answered {
				writeJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "An assistant message with 'tool_calls' must be followed by tool messages responding to each 'tool_call_id'. The following tool_call_ids did not have response messages: " + c.ID}})
				return
			}
		}
	}
	if s.StatusFor != nil {
		s.mu.Lock()
		s.reqN++
		n := s.reqN
		s.mu.Unlock()
		if code := s.StatusFor(req.Model, req.thinking() && len(req.Tools) > 0, n); code != 0 {
			writeJSON(w, code, map[string]any{"error": map[string]any{"message": "scripted status", "type": "invalid_request_error"}})
			return
		}
	}
	if why := req.ResponseFormat.JSONSchema.refusal(); why != "" {
		s.refuseSchema(w, "response_format", why)
		return
	}
	visionReply, visionStatus, visionBody := s.vision(&req)
	if visionStatus != 0 {
		writeJSON(w, visionStatus, visionBody)
		return
	}
	if why := s.deepSeekCheck(&req); why != "" {
		s.mu.Lock()
		s.strict400s++
		s.mu.Unlock()
		fmt.Fprintf(LogOut, "strict-400 %s\n", why) // one line per refusal: an acceptance asserts there were none
		writeJSON(w, 400, map[string]any{"error": map[string]any{"message": why, "type": "invalid_request_error", "code": "invalid_request_error"}})
		return
	}
	// like the real API: a tool message answers a tool call of an assistant message before it (D174 review: a salvage once left tool messages without it)
	seenCalls := map[string]bool{}
	for _, m := range req.Messages {
		for _, c := range m.ToolCalls {
			seenCalls[c.ID] = true
		}
		if m.Role == "tool" && !seenCalls[m.ToolCallID] {
			writeJSON(w, 400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "Invalid parameter: messages with role 'tool' must be a response to a preceeding message with 'tool_calls'."}})
			return
		}
	}
	turn := s.decide(msgs, tools)
	if visionReply != "" {
		turn = Turn{Text: visionReply}
	}
	emitID := ""
	if s.DeepSeek && turn.Status == 0 && !req.thinking() {
		turn.Reasoning = "" // a non-thinking answer has no reasoning_content
	}
	if s.DeepSeek && turn.Status == 0 && req.thinking() {
		// the reasoning of this answer, marked, kept to be checked when it comes back
		s.mu.Lock()
		s.rsnSeq++
		id := fmt.Sprintf("r%d", s.rsnSeq)
		text := turn.Reasoning
		if text == "" {
			text = "Thinking it over before answering."
		}
		turn.Reasoning = text + " [rsn:" + id + "]"
		if s.emitted == nil {
			s.emitted = map[string]string{}
		}
		s.emitted[id] = turn.Reasoning
		emitID = id
		s.mu.Unlock()
	}
	if turn.Status != 0 {
		failure := map[string]any{"message": "scripted failure"}
		if turn.ErrorCode != "" {
			failure["code"] = turn.ErrorCode
		}
		writeJSON(w, turn.Status, map[string]any{"error": failure})
		return
	}
	finish := "stop"
	if turn.CutOff {
		finish = "length"
	}
	var toolCalls []map[string]any
	for i, c := range turn.ToolCalls {
		toolCalls = append(toolCalls, map[string]any{"index": i, "id": c.id(fmt.Sprintf("%s_%d_%d", s.callPrefix(), s.calls.Load(), i)), "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": c.Args}})
	}
	if emitID != "" { // the reasoning belongs to this message: its calls, or its text
		var ids []string
		for _, c := range toolCalls {
			ids = append(ids, c["id"].(string))
		}
		own := []string{"text:" + turn.Text}
		if len(ids) > 0 {
			own = []string{"calls:" + strings.Join(ids, ",")}
			if turn.CutOff {
				own = append(own, "text:"+turn.Text) // a cut answer is stored by the HOST without its calls
			}
		}
		s.mu.Lock()
		if s.owner == nil {
			s.owner = map[string][]string{}
		}
		s.owner[emitID] = own
		s.mu.Unlock()
	}
	if len(toolCalls) > 0 && !turn.CutOff { // a cut-off answer keeps "length" whatever it carries (D55)
		finish = "tool_calls"
	}
	completion := 7
	if turn.Completion > 0 {
		completion = turn.Completion
	}
	usage := map[string]any{"prompt_tokens": 10 * len(msgs), "completion_tokens": completion, "total_tokens": 10*len(msgs) + completion}
	if s.DeepSeek {
		hit := 6 * len(msgs)
		usage["prompt_cache_hit_tokens"], usage["prompt_cache_miss_tokens"] = hit, 10*len(msgs)-hit
		usage["prompt_tokens_details"] = map[string]any{"cached_tokens": hit}
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": len(turn.Reasoning) / 4}
	}
	if !req.Stream {
		msg := map[string]any{"role": "assistant", "content": turn.Text}
		if turn.Reasoning != "" {
			msg["reasoning_content"] = turn.Reasoning
		}
		if len(toolCalls) > 0 {
			msg["content"] = nil
			msg["tool_calls"] = toolCalls
		}
		writeJSON(w, 200, map[string]any{"id": "chatcmpl-fake", "object": "chat.completion", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	f, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if f != nil {
			f.Flush()
		}
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		c := map[string]any{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if s.DeepSeek {
			c["usage"] = nil // DeepSeek: usage is null on every chunk but the last
		}
		return c
	}
	send(chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	if turn.Reasoning != "" {
		if s.DeepSeek {
			for _, piece := range split(turn.Reasoning, 9) { // in pieces: what comes back must be all of them, in order
				send(chunk(map[string]any{"reasoning_content": piece, "content": nil}, nil))
			}
		} else {
			send(chunk(map[string]any{"reasoning_content": turn.Reasoning}, nil))
		}
	}
	for _, piece := range split(turn.Text, 5) {
		send(chunk(map[string]any{"content": piece}, nil))
	}
	for i, c := range turn.ToolCalls {
		id := c.id(fmt.Sprintf("%s_%d_%d", s.callPrefix(), s.calls.Load(), i))
		send(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": id, "type": "function", "function": map[string]any{"name": c.Name, "arguments": ""}}}}, nil))
		for _, piece := range split(c.Args, 4) {
			send(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": piece}}}}, nil))
		}
	}
	send(chunk(map[string]any{}, finish))
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		last := map[string]any{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "model": req.Model, "choices": []any{}, "usage": usage}
		if s.LlamaTimings {
			usage["prompt_tokens_details"] = map[string]any{"cached_tokens": 6 * len(msgs)}
			last["timings"] = map[string]any{"cache_n": 6 * len(msgs), "prompt_n": 4 * len(msgs), "prompt_ms": 12.5, "predicted_n": 7, "predicted_ms": 70.25}
		}
		send(last)
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if f != nil {
		f.Flush()
	}
}

// ---- Anthropic wire ----

type antRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	System   string `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
	ToolChoice *struct {
		Type string `json:"type"`
	} `json:"tool_choice"`
}

func (s *Server) anthropic(w http.ResponseWriter, r *http.Request) {
	var req antRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": "bad json"}})
		return
	}
	var msgs []Message
	if req.System != "" {
		msgs = append(msgs, Message{Role: "system", Content: req.System})
	}
	for _, m := range req.Messages {
		var text string
		if err := json.Unmarshal(m.Content, &text); err == nil {
			msgs = append(msgs, Message{Role: m.Role, Content: text})
			continue
		}
		var blocks []map[string]any
		_ = json.Unmarshal(m.Content, &blocks)
		for _, b := range blocks {
			switch b["type"] {
			case "text":
				t, _ := b["text"].(string)
				msgs = append(msgs, Message{Role: m.Role, Content: t})
			case "tool_use":
				args, _ := json.Marshal(b["input"])
				name, _ := b["name"].(string)
				msgs = append(msgs, Message{Role: "assistant", ToolCalls: []Call{{Name: name, Args: string(args)}}})
			case "tool_result":
				id, _ := b["tool_use_id"].(string)
				c, _ := b["content"].(string)
				msgs = append(msgs, Message{Role: "tool", Content: c, ToolCallID: id})
			}
		}
	}
	var tools []string
	for _, t := range req.Tools {
		tools = append(tools, t.Name)
	}
	if req.ToolChoice != nil && req.ToolChoice.Type == "none" {
		tools = nil // like the real API: the model may not call a tool, and the script is told there is none to call
	}
	if len(msgs) == 0 {
		writeJSON(w, 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": "no messages"}})
		return
	}
	turn := s.decide(msgs, tools)
	if turn.Status != 0 {
		writeJSON(w, turn.Status, map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "scripted failure"}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	f, _ := w.(http.Flusher)
	send := func(event string, v any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if f != nil {
			f.Flush()
		}
	}
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_fake", "type": "message", "role": "assistant",
		"model": req.Model, "content": []any{}, "usage": s.anthropicStartUsage(len(msgs))}})
	idx := 0
	if turn.Reasoning != "" {
		send("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "thinking_delta", "thinking": turn.Reasoning}})
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	if turn.Text != "" {
		send("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
		for _, piece := range split(turn.Text, 5) {
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "text_delta", "text": piece}})
		}
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	stop := "end_turn"
	for i, c := range turn.ToolCalls {
		id := c.id(fmt.Sprintf("toolu_%d_%d", s.calls.Load(), i))
		send("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "tool_use", "id": id, "name": c.Name, "input": map[string]any{}}})
		for _, piece := range split(c.Args, 4) {
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": piece}})
		}
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
		stop = "tool_use"
	}
	send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 7}})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func (s *Server) anthropicStartUsage(n int) map[string]any {
	per := s.AnthropicTokensPerMessage
	if per == 0 {
		per = 10
	}
	if s.AnthropicCache {
		return map[string]any{"input_tokens": n * per / 10, "cache_creation_input_tokens": 0, "cache_read_input_tokens": n * per * 9 / 10, "output_tokens": 0}
	}
	return map[string]any{"input_tokens": n * per, "output_tokens": 0}
}

func split(s string, n int) []string {
	var out []string
	r := []rune(s)
	for i := 0; i < len(r); i += n {
		j := i + n
		if j > len(r) {
			j = len(r)
		}
		out = append(out, string(r[i:j]))
	}
	return out
}

var factPatterns = []struct {
	re         *regexp.Regexp
	key, label string
}{
	{regexp.MustCompile(`(?i)favou?rite colou?r (?:is|to) (?:now )?([A-Za-z]+)`), "favourite_colour", "favourite colour"},
	{regexp.MustCompile(`(?i)favou?rite fruit is (?:now )?([A-Za-z]+)`), "favourite_fruit", "favourite fruit"},
	{regexp.MustCompile(`(?i)\bI live in ([A-Za-z]+)`), "city", "city"},
}

// extractFacts is the double's fact extractor: the same JSON the HOST asks a real model for, read off a few English patterns in
// the user's message (never from the known facts or the rest of the prompt).
func extractFacts(prompt string) string {
	_, msg, _ := strings.Cut(prompt, "USER MESSAGE:\n")
	type fact struct {
		Key       string `json:"key"`
		Value     string `json:"value"`
		Statement string `json:"statement"`
	}
	facts := []fact{}
	for _, p := range factPatterns {
		if m := p.re.FindStringSubmatch(msg); m != nil {
			facts = append(facts, fact{p.key, strings.ToLower(m[1]), "The user's " + p.label + " is " + strings.ToLower(m[1])})
		}
	}
	b, _ := json.Marshal(map[string]any{"facts": facts})
	return string(b)
}

// BodyLogEnv, when set to 1, makes the double log one line per OpenAI-wire request to LogOut: "request-body <the raw JSON on one line>". FOR TEST STACKS
// ONLY (the platform reads it with docker compose logs because the double sits on an internal network): a request body holds the whole conversation.
// Unset, nothing is logged.
const BodyLogEnv = "FAKEMODEL_LOG_BODIES"

// MaxLoggedBody is the most of a request body that is logged; a longer one is logged as "request-body-truncated <n bytes>".
const MaxLoggedBody = 256 << 10

// LogOut is where the log lines go (tests replace it).
var LogOut io.Writer = os.Stdout

func logRequestBody(raw []byte) {
	if os.Getenv(BodyLogEnv) != "1" {
		return
	}
	if len(raw) > MaxLoggedBody { // (the body of a request with images is redacted before it is measured)
		fmt.Fprintf(LogOut, "request-body-truncated %d bytes\n", len(raw))
		return
	}
	var one bytes.Buffer
	if json.Compact(&one, raw) != nil {
		one.Reset()
		one.WriteString(strings.NewReplacer("\r", " ", "\n", " ").Replace(string(raw)))
	}
	fmt.Fprintf(LogOut, "request-body %s\n", one.Bytes())
}

// loopCallLimit is the most calls the loop: flow makes, so that the double cannot spin forever.
const loopCallLimit = 12

// loopFlow: the last user message is "loop: <tool> <JSON args>". While the tool is offered, every step calls it with exactly those arguments
// (byte for byte, whatever the earlier results were). Once it is not offered (the host withdrew it, or the request never had it) the
// answer is "Loop ended: <tool> is not offered". After loopCallLimit calls it answers "Loop stopped after 12 calls".
func loopFlow(messages []Message, tools []string) (Turn, bool) {
	var rest string
	calls := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			calls += len(messages[i].ToolCalls)
		}
		if messages[i].Role == "user" {
			r, ok := strings.CutPrefix(messages[i].Content, "loop:")
			if !ok {
				return Turn{}, false
			}
			rest = strings.TrimPrefix(r, " ")
			break
		}
	}
	if rest == "" {
		return Turn{}, false
	}
	name, args, _ := strings.Cut(rest, " ")
	offered := ""
	for _, t := range tools {
		if t == name || strings.HasSuffix(t, "__"+name) {
			offered = t
			break
		}
	}
	switch {
	case offered == "":
		return Turn{Text: "Loop ended: " + name + " is not offered"}, true
	case calls >= loopCallLimit:
		return Turn{Text: fmt.Sprintf("Loop stopped after %d calls", loopCallLimit)}, true
	}
	return Turn{Reasoning: "the call again", ToolCalls: []Call{{Name: offered, Args: args}}}, true
}
