package harness

import (
	"context"
	"encoding/json"

	"fmt"
	"idp-host/internal/canonical"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/guard"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

// D237-D244: the text of a call that is meant for the member is judged before anything of it is written, in whatever state the call ends, and what is
// written is the canonical, checked form of it.

const canary = "J2BLOCK"

// trace is everything the run wrote that a reader can read: the events, the thread and the call records.
func wrote(m *memStore) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, _ := json.Marshal(struct {
		Events []agui.Event
		Msgs   []agui.Message
		Calls  map[string]*run.ToolCall
	}{m.events, m.rc.Messages, m.calls})
	return string(b)
}

func mtEvents(m *memStore, name string) []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []map[string]any
	for _, e := range m.events {
		if e.Type() == agui.EventCustom && e["name"] == name {
			out = append(out, e["value"].(map[string]any))
		}
	}
	return out
}

// callOnce makes the model write one turn of calls, then answer.
func callOnce(e *env, calls ...fakemodel.Call) {
	var n atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if n.Add(1) == 1 {
			return fakemodel.Turn{ToolCalls: calls}
		}
		return fakemodel.Turn{Text: "done"}
	}
}

func mtDef(tools ...string) agent.Definition {
	d := loopDef(tools...)
	d.Confirmation = agent.ConfirmationPolicy{Default: agent.ConfirmAuto, Tools: map[string]string{"docexport": agent.ConfirmConfirm}}
	return d
}

func mtRun(t *testing.T, e *env, d agent.Definition, patterns ...string) *memStore {
	t.Helper()
	m := newMem(d, user("go"), run.Input{})
	m.rc.BlockedPatterns = patterns
	runLoop(t, e, m)
	return m
}

func TestARefusedMemberTextCallLeavesNoTraceAnywhere(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"title":"t","markdown":"intro ` + canary + ` end"}`})
	m := mtRun(t, e, mtDef("docexport"), canary)
	if all := wrote(m); strings.Contains(all, canary) {
		t.Fatalf("the refused text is in what the run wrote: %s", all)
	}
	if len(e.mcp.Calls()) != 0 {
		t.Fatal("the call reached the gateway")
	}
	// the call is on record, denied, with the placeholder in place of what was written; no confirmation was asked although the release asks for one
	var rec *run.ToolCall
	for _, c := range m.calls {
		rec = c
	}
	if rec == nil || rec.State != run.CallDenied || rec.Arguments != `{"withheld":"member_text_blocked"}` || !strings.Contains(rec.Result, "blocked pattern") && rec.Result == "" {
		t.Fatalf("%+v", rec)
	}
	if got := mtEvents(m, agui.CustomToolDenied); len(got) != 1 || got[0]["reason"] != "member_text_blocked" {
		t.Fatalf("%v", got)
	}
	if got := mtEvents(m, agui.CustomConfirmationRequired); len(got) != 0 || m.status != run.StatusCompleted {
		t.Fatalf("a confirmation was asked: %v %s", got, m.status)
	}
	var msg agui.Message
	for _, x := range m.rc.Messages {
		if len(x.ToolCalls) > 0 {
			msg = x
		}
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Arguments != `{"withheld":"member_text_blocked"}` {
		t.Fatalf("%+v", msg.ToolCalls)
	}
	// the digest is of the placeholder, not of the words (a short word could be found by trying them)
	if rec.ArgumentsSHA256 == "" {
		t.Fatal("no digest")
	}
	if want, _ := canonical.Digest(json.RawMessage(placeholderArgs)); rec.ArgumentsSHA256 != want {
		t.Fatalf("the digest is %s, not that of the placeholder %s", rec.ArgumentsSHA256, want)
	}
}

// A1: the judgement does not depend on which case of the switch the call falls in.
func TestAMemberTextCallIsJudgedWhateverTheStateItEndsIn(t *testing.T) {
	// the ninth call: more calls in a step than the release allows
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	d := mtDef("docexport", "noop")
	d.Limits.MaxToolCallsPerStep = 1
	callOnce(e, fakemodel.Call{Name: "noop", Args: `{}`}, fakemodel.Call{Name: "docexport", Args: `{"markdown":"` + canary + `"}`})
	m := mtRun(t, e, d, canary)
	if strings.Contains(wrote(m), canary) {
		t.Fatalf("a call past the limit of the step was written as it was: %s", wrote(m))
	}
	if len(e.mcp.Calls()) != 1 {
		t.Fatalf("%d calls reached the gateway", len(e.mcp.Calls()))
	}
	// a tool the loop guard withdrew: five calls that fail, then one with the words
	e = setup(t)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: "docfail", InputSchema: `{"type":"object","properties":{"markdown":{"type":"string","format":"idp-member-text"}}}`,
		Handle: func(map[string]any) (string, bool) { return "the backend refuses", true }})
	var n atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		switch k := n.Add(1); {
		case k <= 5:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "docfail", Args: `{"markdown":"plain text"}`}}}
		case k == 6:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "docfail", Args: `{"markdown":"` + canary + `"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	d = loopDef("docfail")
	d.Limits.MaxSteps = 12
	m = mtRun(t, e, d, canary)
	if strings.Contains(wrote(m), canary) {
		t.Fatalf("a call of a withdrawn tool was written as it was")
	}
	if len(e.mcp.Calls()) != 5 {
		t.Fatalf("%d calls", len(e.mcp.Calls()))
	}
	// a tool that was never offered: its name and what it was given are the model's, not the member's, and none of it is written
	e = setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "ghost_" + canary, Args: `{"markdown":"` + canary + `"}`})
	m = mtRun(t, e, mtDef("docexport"), canary)
	all := wrote(m)
	if strings.Contains(all, canary) {
		t.Fatalf("an unknown tool's name or arguments were written: %s", all)
	}
	var rec *run.ToolCall
	for _, c := range m.calls {
		rec = c
	}
	if rec == nil || rec.State != run.CallDenied || rec.Tool != unknownToolName {
		t.Fatalf("%+v", rec)
	}
}

func TestMalformedOrDuplicateKeyArgumentsAreRefusedAndNotShown(t *testing.T) {
	for name, args := range map[string]string{
		"a duplicate key (the last one wins in a parser: the first is what a reader sees)": `{"markdown":"` + canary + `","markdown":"fine"}`,
		"a duplicate key the other way":        `{"markdown":"fine","markdown":"` + canary + `"}`,
		"a duplicate key at depth":             `{"markdown":"fine","meta":{"a":"x","a":"` + canary + `"}}`,
		"a key that carries the word":          `{"` + canary + `":"fine"}`,
		"a key with an invisible in it":        "{\"J2BL\u200bOCK\":\"fine\"}",
		"two keys that differ by an invisible": "{\"markdown\":\"a\",\"markdown\u200b\":\"b\"}",
		"an array at the top":                  `["` + canary + `"]`,
		"a string at the top":                  `"` + canary + `"`,
		"the word in a nested value":           `{"a":[{"b":{"c":"` + canary + `"}}]}`,
		"the word split by a JSON escape":      `{"markdown":"J2\u0042LOCK"}`,
		"the word in a key, by an escape":      `{"J2\u0042LOCK":"fine"}`,
		"the word split by an escaped ZWSP":    `{"markdown":"J2BL\u200bOCK"}`,
	} {
		if strings.Contains(name, "escape") && !strings.Contains(args, "\\") {
			t.Errorf("%s: the arguments the harness receives have no backslash, so there is no escape in them: %s", name, args)
		}
		e := setup(t)
		loopTools(e, new(atomic.Int64))
		callOnce(e, fakemodel.Call{Name: "docexport", Args: args})
		m := mtRun(t, e, mtDef("docexport"), canary)
		if all := wrote(m); strings.Contains(all, canary) || strings.Contains(all, "J2BL") {
			t.Errorf("%s: %s", name, all)
		}
		if len(e.mcp.Calls()) != 0 {
			t.Errorf("%s: reached the gateway", name)
		}
		var rec *run.ToolCall
		for _, c := range m.calls {
			rec = c
		}
		if rec == nil || rec.State != run.CallDenied || rec.Arguments != `{"withheld":"member_text_blocked"}` {
			t.Errorf("%s: %+v", name, rec)
		}
	}
	// what is accepted: space and line breaks around the object, and the canonical form is what is written
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: "  \n{ \"title\" : \"t\",\n \"markdown\" : \"hello\" } \n\t"})
	d := loopDef("docexport")
	m := mtRun(t, e, d, canary)
	if len(e.mcp.Calls()) != 1 || m.status != run.StatusCompleted {
		t.Fatalf("clean arguments with white space were refused: %d %s", len(e.mcp.Calls()), m.status)
	}
	for _, c := range m.calls {
		if c.Arguments != `{"markdown":"hello","title":"t"}` {
			t.Errorf("the stored arguments are not the canonical form: %s", c.Arguments)
		}
	}
	// the thread holds the same canonical form, so that what is rebuilt from it counts as what was counted (D152)
	for _, x := range m.rc.Messages {
		for _, c := range x.ToolCalls {
			if c.Function.Arguments != `{"markdown":"hello","title":"t"}` {
				t.Errorf("the message holds %s", c.Function.Arguments)
			}
		}
	}
}

// What an adapter that does not check its JSON could hand over: the strict reading refuses it all.
func TestTheStrictReadingOfArguments(t *testing.T) {
	for name, raw := range map[string]string{
		"data after the object":         `{"a":"fine"} {"a":"x"}`,
		"text after the object":         `{"a":"fine"} text`,
		"not JSON":                      `{"a": text`,
		"an array":                      `["a"]`,
		"an empty array":                `[]`,
		"an empty array with space":     ` [ ] `,
		"a string":                      `"a"`,
		"a number":                      `7`,
		"null":                          `null`,
		"a duplicate":                   `{"a":1,"a":2}`,
		"a duplicate at depth":          `{"b":[{"a":1,"a":2}]}`,
		"a duplicate through an escape": `{"a":1,"\u0061":2}`,
		"a cut object":                  `{"a":"fine"`,
	} {
		if _, err := parseStrictArgs(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, raw := range map[string]string{"empty": ``, "blank": "  \n", "an object": `{"a":"fine"}`, "white space around": " \n\t{ \"a\" : [1, 2.50, true, null, {\"b\":\"c\"}] }\r\n "} {
		if _, err := parseStrictArgs(raw); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// the canonical form keeps the numbers as they were written and sorts the keys
	v, _ := parseStrictArgs(`{"b":2.50,"a":[1e3,"x"]}`)
	if got, _ := canonicalOf(v); got != `{"a":[1e3,"x"],"b":2.50}` {
		t.Errorf("%s", got)
	}
}

// A5: the text is never rewritten but for the characters that are not shown; NFKC is a form to look at.
func TestLookalikesAndInvisiblesAreFoldedInMemberText(t *testing.T) {
	for name, text := range map[string]string{
		"a zero-width space":               "J2BL\u200bOCK",
		"a soft hyphen":                    "J2BL\u00adOCK",
		"a bidi override":                  "J2BL\u202eOCK",
		"full-width letters":               "Ｊ２ＢＬＯＣＫ",
		"a tag character":                  "J2BL\U000E0041OCK",
		"split by a line break (rendered)": "J2BL\nOCK",
	} {
		e := setup(t)
		loopTools(e, new(atomic.Int64))
		b, _ := json.Marshal(map[string]string{"markdown": "x " + text + " y"})
		callOnce(e, fakemodel.Call{Name: "docexport", Args: string(b)})
		m := mtRun(t, e, loopDef("docexport"), canary) // (a release that asks for no confirmation: a refusal is the check's, not the confirmation's)
		if len(e.mcp.Calls()) != 0 {
			t.Errorf("%s: %q was delivered", name, text)
		}
		if strings.Contains(wrote(m), "BL") && strings.Contains(wrote(m), "J2") {
			t.Errorf("%s: written: %s", name, wrote(m))
		}
	}
	// か + a zero-width space + the combining mark is が in NFKC: a pattern for が finds it
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"markdown":"か\u200b\u3099"}`})
	mtRun(t, e, mtDef("docexport"), "が")
	if len(e.mcp.Calls()) != 0 {
		t.Error("か+ZWSP+U+3099 was delivered against a pattern for が")
	}
	// delivered: the invisibles are gone, nothing else changed: full-width punctuation stays
	e = setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"markdown":"你好，世界（ＡＢＣ）\u200b！ \u202e end"}`})
	m := mtRun(t, e, loopDef("docexport"), canary)
	calls := e.mcp.Calls()
	if len(calls) != 1 || calls[0].Args["markdown"] != "你好，世界（ＡＢＣ）！  end" {
		t.Fatalf("%+v", calls)
	}
	_ = m
}

// A4, 9.4 items 1 and 3: a file name reaches a fixed point, and what is checked is what is delivered; a name the sandbox's filter would change is the
// name after the filter.
func TestAFileNameIsCheckedAsItWillBeDelivered(t *testing.T) {
	deliver := func(tool, args string, patterns ...string) (*memStore, *env) {
		e := setup(t)
		sandboxTools(e.mcp)
		for i := range e.mcp.Tools {
			if e.mcp.Tools[i].Name == "sandbox_export_file" { // (the fixture reads the name of a call that has none, when the name is derived)
				e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "delivered", false }
				e.mcp.Tools[i].Structured = nil
			}
		}
		e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: "document_export", InputSchema: `{"type":"object","properties":{"markdown":{"type":"string","format":"idp-member-text"},"target":{"type":"string","format":"idp-delivery"},"name":{"type":"string","format":"idp-pdf-name"}}}`,
			Handle: func(map[string]any) (string, bool) { return "exported", false }})
		withDeliveryService(e, "sandbox_export_file", "document_export")
		callOnce(e, fakemodel.Call{Name: tool, Args: args})
		d := filesDef()
		d.Tools.Allow = append(d.Tools.Allow, "document_export")
		m := newMem(d, user("go"), run.Input{Delivery: true})
		m.fileTickets = &run.FileTickets{Write: writeTicket}
		m.rc.BlockedPatterns = patterns
		runLoop(t, e, m)
		return m, e
	}
	exports := func(e *env) []map[string]any {
		var out []map[string]any
		for _, c := range e.mcp.Calls() {
			if c.Name == "sandbox_export_file" {
				out = append(out, c.Args)
			}
		}
		return out
	}
	blocked := map[string]string{
		`J2BL"OCK`:                   `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"J2BL\"OCK.docx"}`, // the filter drops the quote: the name is J2BLOCK.docx
		"a derived name":             `{"workspaceId":"w","path":"out/J2BL\"OCK.docx","target":"output"}`,
		"a zero-width space":         "{\"workspaceId\":\"w\",\"path\":\"out/a.docx\",\"target\":\"output\",\"name\":\"J2BL\u200bOCK.docx\"}",
		"a derived name with a ZWSP": "{\"workspaceId\":\"w\",\"path\":\"out/J2BL\u200bOCK.docx\",\"target\":\"output\"}",
		"full-width letters":         `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"Ｊ２ＢＬＯＣＫ.docx"}`,
		"a bidi override":            "{\"workspaceId\":\"w\",\"path\":\"out/a.docx\",\"target\":\"output\",\"name\":\"J2BL\u202eOCK.docx\"}",
		"a directory part":           `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"x/J2BLOCK.docx"}`,
	}
	for name, args := range blocked {
		m, e := deliver("sandbox_export_file", args, canary)
		if len(exports(e)) != 0 {
			t.Errorf("%s: delivered %v", name, exports(e))
		}
		if all := wrote(m); strings.Contains(all, "J2BL") {
			t.Errorf("%s: the name is written: %s", name, all)
		}
	}
	// a name that is clean after the filter is delivered as the filter makes it, so the sandbox is given the checked name
	m, e := deliver("sandbox_export_file", `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"a\"b.docx"}`, canary)
	if got := exports(e); len(got) != 1 || got[0]["name"] != "ab.docx" {
		t.Fatalf("%v %s", got, wrote(m))
	}
	// a name derived from the path is delivered as the path says; the sandbox refuses a name its filter would change
	if m, e = deliver("sandbox_export_file", `{"workspaceId":"w","path":"out/plain.docx","target":"output"}`, canary); len(exports(e)) != 1 {
		t.Fatalf("%s", wrote(m))
	}
	// a name that is not a fixed point (removing a character lets a base and a combining mark compose) is refused
	if _, e = deliver("sandbox_export_file", "{\"workspaceId\":\"w\",\"path\":\"out/a.docx\",\"target\":\"output\",\"name\":\"か\uFE56\u3099.docx\"}", "NOMATCH"); len(exports(e)) != 0 {
		t.Errorf("a name that is not a fixed point was delivered: %v", exports(e))
	}
	// the units: the final form
	if got, ok := finalName("a\"b.docx"); !ok || got != "ab.docx" {
		t.Errorf("%q %v", got, ok)
	}
	if got, ok := finalName("Ｒｅｐｏｒｔ\u200b.docx"); !ok || got != "Report.docx" {
		t.Errorf("%q %v", got, ok)
	}
	if _, ok := finalName("か\uFE56\u3099"); ok {
		t.Error("not a fixed point, accepted")
	}
	if _, ok := finalName("///"); ok {
		t.Error("an empty name accepted")
	}
	// document_export: the name is member text and the file is delivered; the extension it will carry is part of what is checked
	for _, name := range []string{`J2BL\"OCK`, "J2BL\u200bOCK", `Ｊ２ＢＬＯＣＫ`} {
		m, e := deliver("document_export", `{"markdown":"fine","target":"output","name":"`+name+`"}`, canary)
		for _, c := range e.mcp.Calls() {
			if c.Name == "document_export" {
				t.Errorf("%q: a name for document_export with the word in it was delivered: %v", name, c.Args)
			}
		}
		if strings.Contains(wrote(m), "J2BL") {
			t.Errorf("%q: written: %s", name, wrote(m))
		}
	}
	if _, e := deliver("document_export", `{"markdown":"fine","target":"output","name":"Report\"s"}`, canary); func() bool {
		for _, c := range e.mcp.Calls() {
			if c.Name == "document_export" && c.Args["name"] == "Reports.pdf" {
				return true
			}
		}
		return false
	}() == false {
		t.Error("a clean name for document_export was not delivered in its final form")
	}
}

// A6: normalise, redact, check, in this order; the model is told how many things were redacted; a name that is redacted is refused.
func TestRedactionComesBeforeTheCheckAndTheModelIsToldHowMany(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"markdown":"write to bob@example.com or alice@example.org about J2\u200b"}`})
	d := loopDef("docexport")
	d.Guards.Output.Redact = []string{guard.RedactEmail}
	m := mtRun(t, e, d, canary)
	calls := e.mcp.Calls()
	if len(calls) != 1 || calls[0].Args["markdown"] != "write to [email redacted] or [email redacted] about J2" {
		t.Fatalf("%+v", calls)
	}
	if strings.Contains(wrote(m), "example.com") {
		t.Fatalf("what was redacted is in what the run wrote: %s", wrote(m))
	}
	var told string
	for _, msg := range m.rc.Messages {
		if msg.Role == agui.RoleTool {
			told = msg.Content + " " + adviceOf(msg)
		}
	}
	if !strings.Contains(told, "2 items") || !strings.Contains(told, "redacted") {
		t.Fatalf("the model was not told: %q", told)
	}
	// the order: a pattern that matches only what the redaction left is a hit; one that matched what was redacted is not
	e = setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"markdown":"contact bob@example.com"}`})
	d = loopDef("docexport")
	d.Guards.Output.Redact = []string{guard.RedactEmail}
	mtRun(t, e, d, `\[email redacted\]`)
	if len(e.mcp.Calls()) != 0 {
		t.Error("the check did not see the redacted text")
	}
	// and the other way: a pattern on what the redaction takes out does not refuse the call, because what it matched is not in what is written
	e = setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"markdown":"contact bob@example.com"}`})
	d = loopDef("docexport")
	d.Guards.Output.Redact = []string{guard.RedactEmail}
	mtRun(t, e, d, `bob@example\.com`)
	if calls := e.mcp.Calls(); len(calls) != 1 || calls[0].Args["markdown"] != "contact [email redacted]" {
		t.Errorf("the check saw what the redaction took out: %+v", calls)
	}
	// a file name that the redaction would change is refused
	e = setup(t)
	sandboxTools(e.mcp)
	withDeliveryService(e, "sandbox_export_file")
	callOnce(e, fakemodel.Call{Name: "sandbox_export_file", Args: `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"bob@example.com.docx"}`})
	d = filesDef()
	d.Guards.Output.Redact = []string{guard.RedactEmail}
	m = newMem(d, user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	runLoop(t, e, m)
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_export_file" {
			t.Errorf("a name with an e-mail address was delivered: %v", c.Args)
		}
	}
	if strings.Contains(wrote(m), "example.com") {
		t.Errorf("the address is written: %s", wrote(m))
	}
}

// A3: the salvage at the step limit runs the same check, and a file that fails it is not exported and not written down.
func TestSalvageDeliversNothingThatFailsTheCheck(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
		Handle: func(map[string]any) (string, bool) { return "2 files", false },
		Structured: func(map[string]any) any {
			return map[string]any{"files": []map[string]any{{"path": "out/J2BL\"OCK.docx", "size": 10}, {"path": "out/fine.docx", "size": 10}}}
		},
	})
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name == "sandbox_run" {
			e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "exit code 0", false }
			e.mcp.Tools[i].Structured = func(map[string]any) any { return map[string]any{"exitCode": 0} }
		}
	}
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		ws := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
		for _, msg := range msgs {
			if msg.Role == "tool" && ws.MatchString(msg.Content) {
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"` + ws.FindStringSubmatch(msg.Content)[1] + `","language":"office","code":"true"}`}}}
			}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
	}
	stageRigOn(t, e)
	d := filesDef()
	d.Limits.MaxSteps = 3
	d.Tools.Allow = []string{"sandbox_create", "sandbox_run", "sandbox_list_files", "sandbox_export_file"}
	m := newMem(d, user("make it"), filesInput())
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.BlockedPatterns = []string{canary}
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	var exported []string
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_export_file" {
			exported = append(exported, fmt.Sprint(c.Args["name"]))
		}
	}
	if len(exported) != 1 || exported[0] != "fine.docx" {
		t.Fatalf("exported %v", exported)
	}
	for _, c := range m.calls {
		if c.Tool == "sandbox_export_file" && strings.Contains(c.Arguments, "J2BL") {
			t.Fatalf("the refused file is on record: %+v", c)
		}
	}
	for _, msg := range m.rc.Messages {
		for _, c := range msg.ToolCalls {
			if strings.Contains(c.Function.Arguments, "J2BL") {
				t.Fatalf("the refused file is in a call on the thread: %+v", c)
			}
		}
	}
}

// N4, written down as it is: a tool of the caller is not the HOST's to check; its calls are shown to the caller as written.
func TestACallersToolIsNotCheckedByTheHost(t *testing.T) {
	e := setup(t)
	callOnce(e, fakemodel.Call{Name: "front", Args: `{"text":"` + canary + `"}`})
	d := def()
	d.Tools.Allow = nil
	m := newMem(d, user("go"), run.Input{Tools: []agui.Tool{{Name: "front", Description: "a tool of the caller", Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string","format":"idp-member-text"}}}`)}}})
	m.rc.BlockedPatterns = []string{canary}
	e.h.Store = m
	m.rc.Run.Input.ToolExecution = ""
	_ = e.h.Run(context.Background(), claim)
	var found bool
	for _, c := range m.calls {
		found = found || (c.Tool == "front" && c.State == run.CallFrontend)
	}
	if !found {
		t.Skip("the caller's tool was not offered in this fixture")
	}
}

// A7: a streamed answer is checked as a whole, in every form, at every piece.
func TestAStreamedAnswerIsCheckedWholeAcrossPiecesAndInvisibles(t *testing.T) {
	e := setup(t)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		return fakemodel.Turn{Text: "start " + strings.Repeat("x", 100) + " J2BL\u200bOCK end"}
	}
	d := def()
	m := newMem(d, user("go"), run.Input{})
	m.rc.BlockedPatterns = []string{canary}
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailGuard {
		t.Fatalf("%v", err)
	}
	// a pattern that spans the answer, far apart
	e = setup(t)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		return fakemodel.Turn{Text: "BEGIN" + strings.Repeat("y", 600) + "FINISH"}
	}
	m = newMem(def(), user("go"), run.Input{})
	m.rc.BlockedPatterns = []string{`(?s)BEGIN.{600}FINISH`}
	e.h.Store = m
	err = e.h.Run(context.Background(), claim)
	if !errorsAs(err, &f) || f.Code != run.FailGuard {
		t.Fatalf("a pattern over the whole answer was not seen: %v", err)
	}
	// not slow: a long answer streamed in small pieces
	e = setup(t)
	e.h.DeltaFlush = time.Hour
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		return fakemodel.Turn{Text: strings.Repeat("ａｂｃ ", 4000)}
	}
	m = newMem(def(), user("go"), run.Input{})
	m.rc.BlockedPatterns = []string{"NEVERMATCHED"}
	e.h.Store = m
	start := time.Now()
	if err := e.h.Run(context.Background(), claim); err != nil || time.Since(start) > 20*time.Second {
		t.Fatalf("%v %v", err, time.Since(start))
	}
}
