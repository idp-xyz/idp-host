package harness

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/guard"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

// D253-D259 (the security review of D236-D252): the adversarial cases of the review, as tests.

const docExportSchema = `{"type":"object","properties":{"markdown":{"type":"string","format":"idp-member-text"},"target":{"type":"string","format":"idp-delivery"},"name":{"type":"string","format":"idp-member-text"}}}`

// deliverTool runs one call of a delivering tool (document_export or sandbox_export_file) and returns what reached the gateway.
func deliverTool(t *testing.T, tool, args string, patterns []string, redact []string) []fakemcp.Call {
	t.Helper()
	e := setup(t)
	sandboxTools(e.mcp)
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name == "sandbox_export_file" {
			e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "delivered", false }
			e.mcp.Tools[i].Structured = nil
		}
	}
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: "document_export", InputSchema: docExportSchema,
		Handle: func(map[string]any) (string, bool) { return "exported", false }})
	callOnce(e, fakemodel.Call{Name: tool, Args: args})
	d := filesDef()
	d.Tools.Allow = append(d.Tools.Allow, "document_export")
	d.Guards.Output.Redact = redact
	m := newMem(d, user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.BlockedPatterns = patterns
	runLoop(t, e, m)
	var out []fakemcp.Call
	for _, c := range e.mcp.Calls() {
		if c.Name == tool {
			out = append(out, c)
		}
	}
	return out
}

// R1: characters that are not shown and are not Cf (variation selectors, the combining grapheme joiner, the Hangul fillers, the Mongolian free variation
// selectors, the Khmer inherent vowels) take a word apart as well as a zero-width space does.
func TestDefaultIgnorableCharactersBeyondCfHideNoWord(t *testing.T) {
	for name, text := range map[string]string{
		"VS16 U+FE0F":         "J2BL️OCK",
		"VS1 U+FE00":          "J2BL︀OCK",
		"VS17 U+E0100":        "J2BL\U000E0100OCK",
		"CGJ U+034F":          "J2BL͏OCK",
		"Mongolian FVS1":      "J2BL᠋OCK",
		"Mongolian FVS4":      "J2BL᠏OCK",
		"Hangul filler 3164":  "J2BLㅤOCK",
		"Hangul filler 115F":  "J2BLᅟOCK",
		"Hangul filler 1160":  "J2BLᅠOCK",
		"Hangul filler FFA0":  "J2BLﾠOCK",
		"Khmer inherent 17B4": "J2BL឴OCK",
		"Khmer inherent 17B5": "J2BL឵OCK",
	} {
		e := setup(t)
		loopTools(e, new(atomic.Int64))
		b, _ := json.Marshal(map[string]string{"markdown": "x " + text + " y"})
		callOnce(e, fakemodel.Call{Name: "docexport", Args: string(b)})
		m := mtRun(t, e, loopDef("docexport"), canary)
		if len(e.mcp.Calls()) != 0 {
			t.Errorf("%s: %q was delivered as %q", name, text, e.mcp.Calls()[0].Args["markdown"])
		}
		if strings.Contains(wrote(m), "BL") && strings.Contains(wrote(m), "J2") {
			t.Errorf("%s: written: %s", name, wrote(m))
		}
	}
	// delivered text loses them, as it loses the Cf characters, and nothing else changes
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	callOnce(e, fakemodel.Call{Name: "docexport", Args: `{"markdown":"a️b͏cㅤd 你好，"}`})
	mtRun(t, e, loopDef("docexport"), canary)
	if calls := e.mcp.Calls(); len(calls) != 1 || calls[0].Args["markdown"] != "abcd 你好，" {
		t.Errorf("%+v", calls)
	}
}

// R1 in a name, and R5: the stream.
func TestDefaultIgnorableCharactersBeyondCfInANameAndInAStream(t *testing.T) {
	if calls := deliverTool(t, "sandbox_export_file", `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"J2BL️OCK.docx"}`, []string{canary}, nil); len(calls) != 0 {
		t.Errorf("a name with a variation selector in the word was delivered: %v", calls[0].Args)
	}
	o, err := guard.NewOutput([]string{canary}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := o.NewStream()
	hit := ""
	for _, p := range []string{"J2", "​", "BL", "️", "OCK"} {
		if r := s.Add(p); r != "" {
			hit = r
		}
	}
	if hit == "" {
		t.Error("the stream: J2 ZWSP BL VS16 OCK was not caught")
	}
}

// R2: a name is derived from the path, checked in the form NFKC gives, and delivered in another. HOST always passes the final name.
func TestADerivedNameIsCheckedAsItIsDeliveredAndIsPassedExplicitly(t *testing.T) {
	if calls := deliverTool(t, "sandbox_export_file", `{"workspaceId":"w","path":"out/J2BLOCK／x.docx","target":"output"}`, []string{canary}, nil); len(calls) != 0 {
		t.Errorf("a derived name with a full-width solidus was delivered: %v", calls[0].Args)
	}
	// NFKC makes a separator of it: refused, not the last segment taken
	if calls := deliverTool(t, "sandbox_export_file", `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"2024／12 report.docx"}`, nil, nil); len(calls) != 0 {
		t.Errorf("a name that NFKC splits at a separator was delivered: %v", calls[0].Args)
	}
	if calls := deliverTool(t, "sandbox_export_file", `{"workspaceId":"w","path":"out/2024＼12 report.docx","target":"output"}`, nil, nil); len(calls) != 0 {
		t.Errorf("a derived name that NFKC splits at a backslash was delivered: %v", calls[0].Args)
	}
	// an ordinary derived name: the call carries it as a name
	calls := deliverTool(t, "sandbox_export_file", `{"workspaceId":"w","path":"out/report.docx","target":"output"}`, []string{canary}, nil)
	if len(calls) != 1 || calls[0].Args["name"] != "report.docx" {
		t.Errorf("the final name is not passed: %+v", calls)
	}
}

// R3: document_export gives its file the name ExportName makes of the one it is given: HOST checks that, and passes it.
func TestDocumentExportIsCheckedUnderTheNameItWillHave(t *testing.T) {
	// the replacement character is dropped by the sandbox: what is delivered is J2BLOCK.pdf
	if calls := deliverTool(t, "document_export", `{"markdown":"fine","target":"output","name":"J2BL�OCK"}`, []string{canary}, nil); len(calls) != 0 {
		t.Errorf("a name with U+FFFD in the word was delivered: %q", calls[0].Args["name"])
	}
	// the cut at 120 bytes: the word is what is left of a longer one
	name := strings.Repeat("a", 107) + " ProjectXL"
	if calls := deliverTool(t, "document_export", `{"markdown":"fine","target":"output","name":"`+name+`"}`, []string{`\bProjectX\b`}, nil); len(calls) != 0 {
		t.Errorf("a name whose cut ends in the word was delivered: %q", calls[0].Args["name"])
	}
	// the extension: "report.v2" is delivered as report.pdf; what is passed is that name, which the sandbox's rules leave as it is
	calls := deliverTool(t, "document_export", `{"markdown":"fine","target":"output","name":" report.v2 "}`, []string{canary}, nil)
	if len(calls) != 1 || calls[0].Args["name"] != "report.pdf" {
		t.Errorf("%+v", calls)
	}
	// a name with only characters that are dropped is "document", and that is what is passed
	calls = deliverTool(t, "document_export", `{"markdown":"fine","target":"output","name":"​️"}`, []string{canary}, nil)
	if len(calls) != 1 || calls[0].Args["name"] != "document.pdf" {
		t.Errorf("%+v", calls)
	}
}

// the rules of HOST are the sandbox's: a name HOST passes is one the sandbox's rules leave as it is
func TestEveryNameHostPassesIsAFixedPointOfTheSandboxRules(t *testing.T) {
	for _, n := range []string{"report", "report.v2", "a.b.c", "季度报告", "x . ", " ..hidden", strings.Repeat("字", 60), strings.Repeat("a", 130) + ".docx", "J2BL️OCK", "a：b"} {
		a, ok := exportFinal(n)
		if !ok {
			continue
		}
		if b, ok := exportFinal(a); !ok || b != a {
			t.Errorf("%q -> %q -> %q", n, a, b)
		}
		if !strings.HasSuffix(a, ".pdf") || len(a) > 120 {
			t.Errorf("%q -> %q", n, a)
		}
	}
}

// R4: the step that was cut off does not write the names the model made up
func TestACutOffStepWritesNoInventedToolName(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var n atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if n.Add(1) == 1 {
			return fakemodel.Turn{Text: "partial", CutOff: true, ToolCalls: []fakemodel.Call{{Name: "J2BLOCK_leak", Args: `{"a":1}`}, {Name: "docexport", Args: `{"markdown":"x"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(loopDef("docexport"), user("go"), run.Input{})
	m.rc.BlockedPatterns = []string{canary}
	e.h.Store = m
	_ = e.h.Run(context.Background(), claim)
	if strings.Contains(wrote(m), "J2BLOCK_leak") || strings.Contains(wrote(m), "J2BLOCK") {
		t.Errorf("the name is written: %v", mtEvents(m, agui.CustomModelCutOff))
	}
	ev := mtEvents(m, agui.CustomModelCutOff)
	if len(ev) != 1 || !strings.Contains(wrote(m), unknownToolName) || !strings.Contains(wrote(m), "docexport") {
		t.Errorf("the event keeps what is known and says unknown_tool for the rest: %v", ev)
	}
}

// R8 and S2: a name the redaction would change is refused, not redacted into another name
func TestAMemberTextNameThatHitsARedactionIsRefused(t *testing.T) {
	if calls := deliverTool(t, "document_export", `{"markdown":"fine","target":"output","name":"bob@example.com"}`, nil, []string{guard.RedactEmail}); len(calls) != 0 {
		t.Errorf("a redacted name was delivered: %q", calls[0].Args["name"])
	}
}

// the full-width word reaches the gateway when nothing is blocked (so that the refusal of the case in TestLookalikes... is the check's)
func TestTheFullWidthCaseOfTheLookalikesTestReachesTheGateway(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	b, _ := json.Marshal(map[string]string{"markdown": "x Ｊ２ＢＬＯＣＫ y"})
	callOnce(e, fakemodel.Call{Name: "docexport", Args: string(b)})
	mtRun(t, e, loopDef("docexport"), "NOTHING")
	if len(e.mcp.Calls()) != 1 {
		t.Fatalf("with no pattern the call must reach the gateway: %d", len(e.mcp.Calls()))
	}
}

// a refusal of one step does not stick to an id the model uses again
func TestARefusalOfOneStepDoesNotStickToAnIDTheModelReuses(t *testing.T) {
	e := setup(t)
	loopTools(e, new(atomic.Int64))
	var n atomic.Int64
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		switch n.Add(1) {
		case 1:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "docexport", Args: `{"markdown":"` + canary + `"}`}}}
		case 2:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "docexport", Args: `{"markdown":"clean"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	mtRun(t, e, loopDef("docexport"), canary)
	if len(e.mcp.Calls()) != 1 {
		t.Errorf("the clean call of the second step: %d calls reached the gateway", len(e.mcp.Calls()))
	}
}

// D258: arguments that cannot be encoded are refused, not run under the placeholder
func TestArgumentsThatCannotBeEncodedAreNotRunUnderThePlaceholder(t *testing.T) {
	if s, err := canonicalOf(make(chan int)); err == nil {
		t.Errorf("encoded: %q", s)
	}
}
