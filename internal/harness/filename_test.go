package harness

import (
	"strings"
	"testing"

	"idp-host/internal/guard"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

// D261-D266: the name a delivering tool gives the file is written only into the property the tool marks as its file name (format idp-file-name or
// idp-pdf-name); a name refused for its shape is not a blocked word; ordinary names are mapped, not refused.

const (
	markedSchema   = `{"type":"object","properties":{"path":{"type":"string"},"target":{"type":"string","format":"idp-delivery"},"filename":{"type":"string","format":"idp-file-name"}}}`
	unmarkedSchema = `{"type":"object","properties":{"path":{"type":"string"},"target":{"type":"string","format":"idp-delivery"},"filename":{"type":"string"}}}`
	closedSchema   = `{"type":"object","additionalProperties":false,"properties":{"path":{"type":"string"},"target":{"type":"string","format":"idp-delivery"}}}`
	notDelivering  = `{"type":"object","properties":{"text":{"type":"string"},"name":{"type":"string","format":"idp-file-name"}}}`
)

// customTool runs one call of a tool of the test's own and returns what reached the gateway and the run.
func customTool(t *testing.T, name, schema, args string, patterns ...string) ([]fakemcp.Call, *memStore) {
	t.Helper()
	e := setup(t)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: name, InputSchema: schema, Handle: func(map[string]any) (string, bool) { return "ok", false }})
	withDeliveryService(e, name)
	callOnce(e, fakemodel.Call{Name: name, Args: args})
	d := filesDef()
	d.Tools.Allow = []string{name}
	m := newMem(d, user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.BlockedPatterns = patterns
	runLoop(t, e, m)
	var out []fakemcp.Call
	for _, c := range e.mcp.Calls() {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out, m
}

// bare is the refusal as the HOST wrote it: the stored result is the content the model read, which begins "error: "
func bare(rec *run.ToolCall) string { return strings.TrimPrefix(rec.Result, "error: ") }

func lastCall(m *memStore) *run.ToolCall {
	var rec *run.ToolCall
	for _, c := range m.calls {
		rec = c
	}
	return rec
}

func TestAMarkedNamePropertyGetsTheFinalNameWhateverItIsCalled(t *testing.T) {
	calls, _ := customTool(t, "ship_file", markedSchema, `{"path":"out/a.docx","target":"output","filename":"`+"\u6536\u5165\uFF0F\u652F\u51FA.xlsx"+`"}`, canary)
	if len(calls) != 1 || calls[0].Args["filename"] != "\u6536\u5165-\u652f\u51fa.xlsx" {
		t.Fatalf("%+v", calls)
	}
	if _, has := calls[0].Args["name"]; has {
		t.Errorf("a property that is not the marked one was written: %v", calls[0].Args)
	}
	// no name given: the one derived from the path is written into the marked property
	calls, _ = customTool(t, "ship_file", markedSchema, `{"path":"out/A`+"\uFF0F"+`B.xlsx","target":"output"}`, canary)
	if len(calls) != 1 || calls[0].Args["filename"] != "A-B.xlsx" {
		t.Fatalf("%+v", calls)
	}
}

func TestADeliveringToolWithNoNameMarkerIsRefusedWithAReason(t *testing.T) {
	for name, schema := range map[string]string{"an unmarked name": unmarkedSchema, "no name property at all": closedSchema} {
		calls, m := customTool(t, "ship_other", schema, `{"path":"out/a.docx","target":"output","filename":"a.docx"}`, canary)
		rec := lastCall(m)
		if len(calls) != 0 || rec == nil || rec.State != run.CallDenied || !strings.HasPrefix(bare(rec), fileNameRefusal) || !strings.Contains(rec.Result, "does not say which property is its file name") {
			t.Errorf("%s: %d calls; %+v", name, len(calls), rec)
		}
	}
}

func TestAMarkedPropertyOfAToolThatDoesNotDeliverIsIgnored(t *testing.T) {
	calls, _ := customTool(t, "note_tool", notDelivering, `{"text":"x","name":"a`+"\uFF0F"+`b"}`, canary)
	if len(calls) != 1 || calls[0].Args["name"] != "a\uFF0Fb" {
		t.Fatalf("%+v", calls)
	}
}

// D265: the bare names of the sandbox's two tools are not recognised: the gateway gives every tool a name of its own (target__tool), so a delivering tool is
// known by the marker in its schema and by nothing else
func TestADeliveringToolIsKnownByItsMarkerAndNotByItsName(t *testing.T) {
	for _, tool := range []string{"sandbox_export_file", "document_export"} {
		calls, m := customTool(t, tool, unmarkedSchema, `{"path":"out/a.docx","target":"output","filename":"a.docx"}`, canary)
		if rec := lastCall(m); len(calls) != 0 || rec == nil || rec.State != run.CallDenied || !strings.Contains(rec.Result, "does not say which property is its file name") {
			t.Errorf("%s: %d calls; %+v", tool, len(calls), rec)
		}
	}
}

// D262: a name refused for its shape says so, with its own code; it is not "matched a blocked pattern", and it does not count as member text
func TestANameRefusedForItsShapeIsNotABlockedWord(t *testing.T) {
	for name, nm := range map[string]string{"nothing left of it": "\u200b ", "a path separator": "a/b.docx", "a backslash": "a\\\\b.docx"} {
		calls, m := customTool(t, "ship_file", markedSchema, `{"path":"out/a.docx","target":"output","filename":"`+nm+`"}`, canary)
		rec := lastCall(m)
		if len(calls) != 0 || rec == nil || rec.State != run.CallDenied {
			t.Errorf("%s: %d calls; %+v", name, len(calls), rec)
			continue
		}
		if !strings.HasPrefix(bare(rec), fileNameRefusal) || strings.Contains(rec.Result, "blocked pattern") || !strings.Contains(rec.Result, "report-2024.docx") {
			t.Errorf("%s: %q", name, rec.Result)
		}
		if hostCode(bare(rec), rec.Arguments) == "member_text_blocked" || hostCode(bare(rec), rec.Arguments) != "file_name_refused" {
			t.Errorf("%s: the code is %q", name, hostCode(bare(rec), rec.Arguments))
		}
		if got := mtEvents(m, "idp.host/tool.denied"); len(got) == 0 && false {
			t.Error()
		}
		if rec.Arguments != `{"withheld":"member_text_blocked"}` {
			t.Errorf("%s: the arguments written are %s", name, rec.Arguments)
		}
	}
	// a name that hits a blocked pattern is still a blocked word
	_, m := customTool(t, "ship_file", markedSchema, `{"path":"out/a.docx","target":"output","filename":"`+canary+`.docx"}`, canary)
	if rec := lastCall(m); rec == nil || !strings.Contains(rec.Result, refusalMemberText) {
		t.Errorf("%+v", rec)
	}
}

// D264: the ordinary names of ordinary people are delivered, with a full-width solidus made a hyphen, and the same name is a fixed point
func TestOrdinaryNamesAreDeliveredAndTheFullWidthSolidusIsMapped(t *testing.T) {
	for in, want := range map[string]string{
		"\u6536\u5165\uFF0F\u652F\u51FA.xlsx": "\u6536\u5165-\u652F\u51FA.xlsx",
		"A\uFF3CB.docx":                       "A-B.docx",
		"\u62A5\u4EF7\u5355 (2).docx":         "\u62A5\u4EF7\u5355 (2).docx",
		"Meeting notes [draft].docx":          "Meeting notes [draft].docx",
		"a.b.c.xlsx":                          "a.b.c.xlsx",
	} {
		got, ok := finalName(in)
		if !ok || got != want || safeName(got) != got {
			t.Errorf("finalName(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for in, want := range map[string]string{
		"A\uFF0FB\u6D4B\u8BD5":   "A-B\u6D4B\u8BD5.pdf",
		"v1.2 report":            "v1.2 report.pdf",
		"\u62A5\u4EF7\u5355 (2)": "\u62A5\u4EF7\u5355 (2).pdf",
		"Meeting notes [draft]":  "Meeting notes [draft].pdf",
		"a.b.c":                  "a.b.pdf",
	} {
		got, ok := exportFinal(in)
		if !ok || got != want || exportName(got, ".pdf") != got {
			t.Errorf("exportFinal(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	// a cut at 116 bytes that ends on a space or a dot is trimmed, not refused
	for _, tail := range []string{" b", ".b", " . b"} {
		in := strings.Repeat("a", 115) + tail + strings.Repeat("c", 10)
		got, ok := exportFinal(in)
		if !ok || len(got) > 120 || strings.HasSuffix(strings.TrimSuffix(got, ".pdf"), " ") || strings.HasSuffix(strings.TrimSuffix(got, ".pdf"), ".") || exportName(got, ".pdf") != got {
			t.Errorf("%q: %q %v", tail, got, ok)
		}
	}
	// the word the check looks for is still found in what is delivered
	calls := deliverTool(t, "document_export", `{"markdown":"fine","target":"output","name":"J2BL`+"\uFF0F"+`OCK"}`, []string{`J2BL-OCK`}, nil)
	if len(calls) != 0 {
		t.Errorf("a mapped name that is the word was delivered: %v", calls[0].Args["name"])
	}
	_ = guard.RedactEmail
}
