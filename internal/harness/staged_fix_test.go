package harness

// D279-D286: what the review of D268-D278 found (design v2, appendix 2). The file profile of the redactions is tested in internal/guard.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/guard"
	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

// the check of a file runs the file profile of the redactions: a date, an order number and a version string are not a phone number (appendix 2, item 1)
func TestACheckOfAFileUsesThePreciseRedactions(t *testing.T) {
	r := newStageRig(t)
	r.full = "订单号 20261216-0001" + segSep + "2052-12.1.0.17827" + segSep + "2026-12-16 09:30"
	r.run(stageDef(), []string{`\d{17}[\dXx]`}, []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard}, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 1 {
		t.Fatal("a file with an order number, a version and a date was refused")
	}
	r = newStageRig(t)
	r.full = "intro" + segSep + "call 138 0013 8000"
	r.run(stageDef(), nil, []string{guard.RedactPhone}, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 0 || len(r.calls("sandbox_delivery_discard")) != 1 {
		t.Error("a file with a mobile number was delivered")
	}
}

// ---- the cost of a check

func TestACheckThatWouldCostTooMuchIsRefusedBeforeItRunsAndDiscarded(t *testing.T) {
	var many []string
	for i := 0; i < guard.MaxPatterns; i++ {
		many = append(many, fmt.Sprintf(`(?i)word-%d|secret[ _-]?%d`, i, i))
	}
	r := newStageRig(t)
	r.full = strings.Repeat("季度报告 text.\u200b ", 4<<20/24) // about 4 MiB with an invisible character in it: two forms
	d := stageDef()
	d.Guards.Output.Patterns = many
	m := r.run(d, many, nil, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 0 || len(r.calls("sandbox_delivery_discard")) != 1 {
		t.Fatalf("%d commits %d discards", len(r.calls("sandbox_delivery_commit")), len(r.calls("sandbox_delivery_discard")))
	}
	if sig := signalOf(m, "sandbox_export_file"); sig != "host:file_refused:too_large" {
		t.Errorf("%q", sig)
	}
	if got := lastTool(m, "sandbox_export_file"); !strings.HasSuffix(got, fileRefusalText("too_large")) || !strings.Contains(got, "split") {
		t.Errorf("%q", got)
	}
	// the same patterns over a small file are checked, and a plain 4 MiB over twenty patterns is within the bound
	r = newStageRig(t)
	r.full = "a plain report"
	r.run(d, many, nil, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 1 {
		t.Error("a small file was refused for its cost")
	}
	o, full := checkingForm()
	if over, _ := checkCostOver(o, full); over {
		t.Error("the ordinary worst case (4 MiB, 20 patterns) is over the bound")
	}
}

// the worst case that the bound lets through: patterns written to be slow, a text that has an invisible character and a full-width letter in it so that
// all three forms are different. It took about ten seconds on the development machine and about seventeen on a GitHub runner, so the test asserts
// what the requirement is (the check ends well within the check budget: at most half of defaultCheckBudget), not an absolute time
func TestTheWorstCaseThatTheBoundAllowsStaysWithinHalfTheBudget(t *testing.T) {
	if raceOn {
		t.Skip("a timing target is not asserted under the race detector")
	}
	var patterns []string
	for i := 0; i < guard.MaxPatterns; i++ {
		patterns = append(patterns, fmt.Sprintf(`(?i)(?:alpha|beta|gamma|delta)[a-z\x{4e00}-\x{9fff}]{0,8}-%d\d+`, i))
	}
	o, err := guard.NewOutput(patterns, patterns, nil)
	if err != nil {
		t.Fatal(err)
	}
	unit := "季度报告​本季度收入Ｌ增长 alpha beta gamma 12.5% "
	var b strings.Builder
	for b.Len() < 4<<20 {
		b.WriteString(unit)
	}
	full := b.String()
	// the largest text the bound lets through for this many patterns
	for over, _ := checkCostOver(o, full); over && len(full) > 1<<10; over, _ = checkCostOver(o, full) {
		full = full[:len(full)*9/10]
		for len(full) > 0 && full[len(full)-1] >= 0x80 && full[len(full)-1] < 0xC0 { // never half a character
			full = full[:len(full)-1]
		}
	}
	start := time.Now()
	if reason := checkSegments(o, full); reason != "" {
		t.Fatalf("refused: %s", reason)
	}
	d := time.Since(start)
	t.Logf("%d bytes, %d patterns: %v", len(full), 2*guard.MaxPatterns, d)
	if d > defaultCheckBudget/2 {
		t.Errorf("the worst case the bound allows took %v, over half of the check budget (%v)", d, defaultCheckBudget)
	}
}

func BenchmarkCheckFourMiBAgainstSixtyFourPlusSixtyFourPatterns(b *testing.B) {
	var patterns []string
	for i := 0; i < guard.MaxPatterns; i++ {
		patterns = append(patterns, fmt.Sprintf(`(?i)(?:alpha|beta|gamma|delta)[a-z]{0,8}-%d\d+`, i))
	}
	o, err := guard.NewOutput(patterns, patterns, []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard})
	if err != nil {
		b.Fatal(err)
	}
	full := strings.Repeat("季度报告本季度收入增长 alpha beta 12.5% ", 4<<20/40)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		checkSegments(o, full)
	}
}

// the check runs in a goroutine; when it outlasts the budget the call is a check_timeout at once, and the place stays taken until it has really ended
func TestACheckThatOutlastsTheBudgetIsACheckTimeoutAndItsSlotIsHeldUntilItEnds(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	old := runCheck
	runCheck = func(ctx context.Context, o *guard.Output, full string) (string, error) {
		started <- struct{}{}
		<-release
		return "", nil
	}
	defer func() { runCheck = old }()
	r := newStageRig(t)
	r.e.h.CheckBudget = 150 * time.Millisecond
	done := make(chan *memStore, 1)
	go func() { done <- r.run(stageDef(), []string{canary}, nil, exportCall("a.docx")) }()
	var m *memStore
	select {
	case m = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the call waited for a check that does not end")
	}
	<-started
	if sig := signalOf(m, "sandbox_export_file"); sig != "transient:check_timeout" {
		t.Errorf("%q", sig)
	}
	if len(r.calls("sandbox_delivery_commit")) != 0 || len(r.calls("sandbox_delivery_discard")) != 1 {
		t.Errorf("%d commits %d discards", len(r.calls("sandbox_delivery_commit")), len(r.calls("sandbox_delivery_discard")))
	}
	// the slot of the check that is still running is taken: two such checks are all there are places for
	h := r.e.h
	rel1, _ := h.acquireCheck(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if rel2, err := h.acquireCheck(ctx); err == nil {
		rel2()
		t.Error("the slot of a check that has not ended was given away")
	}
	rel1()
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c1, err := h.acquireCheck(context.Background())
		c2, err2 := h.acquireCheck(context.Background())
		if err == nil && err2 == nil {
			c1()
			c2()
			return
		}
	}
}

// ---- the shapes the service may give

func TestAnImageIsCheckedAsAnImageAndNothingElseIs(t *testing.T) {
	for name, c := range map[string]struct {
		file    string
		mutate  func(sd map[string]any)
		refused bool
	}{
		"a png that says image":  {"a.png", func(sd map[string]any) { sd["checked"] = "image"; delete(sd, "forms"); sd["mediaType"] = "image/png" }, false},
		"a jpg that says image":  {"a.jpg", func(sd map[string]any) { sd["checked"] = "image"; delete(sd, "forms"); sd["mediaType"] = "image/jpeg" }, false},
		"a jpeg that says image": {"a.jpeg", func(sd map[string]any) { sd["checked"] = "image"; delete(sd, "forms"); sd["mediaType"] = "image/jpeg" }, false},
		"a png that says text":   {"a.png", func(sd map[string]any) { sd["mediaType"] = "image/png" }, true},
		"a docx that says image": {"a.docx", func(sd map[string]any) { sd["checked"] = "image"; delete(sd, "forms") }, true},
		"a pdf that says image": {"a.pdf", func(sd map[string]any) {
			sd["checked"] = "image"
			delete(sd, "forms")
			sd["mediaType"] = "application/pdf"
		}, true},
		"a docx that says partial": {"a.docx", func(sd map[string]any) { sd["checked"] = "partial" }, false},
	} {
		r := newStageRig(t)
		r.staged = func(_ string, _ map[string]any, sd map[string]any) { c.mutate(sd) }
		m := r.run(stageDef(), []string{canary}, nil, exportCall(c.file))
		committed := len(r.calls("sandbox_delivery_commit")) == 1
		if committed == c.refused {
			t.Errorf("%s: committed %v", name, committed)
		}
		if c.refused && signalOf(m, "sandbox_export_file") != "host:file_refused:stage_malformed" {
			t.Errorf("%s: %q", name, signalOf(m, "sandbox_export_file"))
		}
	}
}

func TestACheckOomIsHandledAndTheTextSaysToSplit(t *testing.T) {
	r := newStageRig(t)
	r.verdct = "check_oom"
	m := r.run(stageDef(), nil, nil, exportCall("a.docx"))
	if sig := signalOf(m, "sandbox_export_file"); sig != "host:file_refused:check_oom" {
		t.Errorf("%q", sig)
	}
	got := lastTool(m, "sandbox_export_file")
	if !strings.Contains(got, "too complex to check") || !strings.Contains(got, "split") {
		t.Errorf("%q", got)
	}
	if _, _, exported := (&turn{messages: m.rc.Messages}).sandboxState(); !exported["out/a.docx"] {
		t.Error("a file that cannot be checked is asked for again")
	}
}

// the shape the service really gives to a file it refuses: not an error result, and a stage that it dropped
func TestARefusalWithAStageAndNoErrorIsAcceptedAndNeedsNoDiscard(t *testing.T) {
	for name, errResult := range map[string]bool{"isError false": false, "isError true": true} {
		r := newStageRig(t)
		r.verdct = "active_content"
		r.staged = func(_ string, _ map[string]any, sd map[string]any) { sd["stage"] = strings.Repeat("d", 32) }
		for i := range r.e.mcp.Tools {
			if r.e.mcp.Tools[i].Name == "sandbox_export_file" {
				inner := r.e.mcp.Tools[i].Handle
				r.e.mcp.Tools[i].Handle = func(a map[string]any) (string, bool) { text, _ := inner(a); return text, errResult }
			}
		}
		m := r.run(stageDef(), nil, nil, exportCall("a.docx"))
		if sig := signalOf(m, "sandbox_export_file"); sig != "host:file_refused:active_content" {
			t.Errorf("%s: %q", name, sig)
		}
		if len(r.calls("sandbox_delivery_discard")) != 0 || len(r.calls("sandbox_delivery_commit")) != 0 {
			t.Errorf("%s: the HOST discards only what it refused itself", name)
		}
	}
	// a refusal's stage and hash must be what they are if they are there
	for name, mutate := range map[string]func(sd map[string]any){
		"a stage that is not hex": func(sd map[string]any) { sd["stage"] = "xyz" },
		"a hash that is not hex":  func(sd map[string]any) { sd["sha256"] = "zz" },
	} {
		r := newStageRig(t)
		r.verdct = "active_content"
		r.staged = func(_ string, _ map[string]any, sd map[string]any) { mutate(sd) }
		m := r.run(stageDef(), nil, nil, exportCall("a.docx"))
		if sig := signalOf(m, "sandbox_export_file"); sig != "host:file_refused:stage_malformed" {
			t.Errorf("%s: %q", name, sig)
		}
	}
}

// ---- the nits

func TestACheckThatIsInterruptedByTheRunsDeadlineDiscardsItsStage(t *testing.T) {
	r := newStageRig(t)
	old := runCheck
	runCheck = func(ctx context.Context, o *guard.Output, full string) (string, error) {
		<-ctx.Done() // the run's deadline passes while the file is being checked
		return "", ctx.Err()
	}
	defer func() { runCheck = old }()
	callOnce(r.e, exportCall("a.docx"))
	m := newMem(stageDef(), user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.Run.DeadlineAt = time.Now().Add(400 * time.Millisecond)
	r.e.h.Store = m
	_ = r.e.h.Run(context.Background(), claim)
	if len(r.calls("sandbox_delivery_commit")) != 0 {
		t.Error("committed")
	}
	if len(r.calls("sandbox_delivery_discard")) != 1 {
		t.Errorf("%d discards: a stage whose check was interrupted is dropped at once, not at its TTL", len(r.calls("sandbox_delivery_discard")))
	}
}

func TestACommitIsNotCutShortByTheRunsContext(t *testing.T) {
	r := newStageRig(t)
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_delivery_commit" {
			r.e.mcp.Tools[i].Delay = 700 * time.Millisecond
		}
	}
	r.e.h.ToolTimeout = 5 * time.Second
	// the run's own deadline passes while the commit is in flight: the file may be out, so the commit ends on its own timeout, and the run reads what came of it
	callOnce(r.e, exportCall("a.docx"))
	m := newMem(stageDef(), user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.Run.DeadlineAt = time.Now().Add(350 * time.Millisecond)
	r.e.h.Store = m
	_ = r.e.h.Run(context.Background(), claim)
	if ev := mtEvents(m, agui.CustomFileDelivered); len(ev) != 1 {
		t.Errorf("the file was delivered and the run was not told: %d events", len(ev))
	}
}

func TestTheGatewaysCodeIsLoggedForARefusedCommitAndAMismatchIsAnError(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedWriter{&buf, &mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := newStageRig(t)
	r.e.h.Log = logger
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_delivery_commit" {
			r.e.mcp.Tools[i].Fail = func(map[string]any) (int, int, string) { return 403, -32003, "tool not granted" }
		}
	}
	r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if !strings.Contains(out, "commit") || !strings.Contains(out, "-32003") || !strings.Contains(out, "403") {
		t.Errorf("the gateway's code is not in the log: %s", out)
	}
	if strings.Contains(out, "tool not granted") && strings.Contains(out, "J2BLOCK") {
		t.Error("a word of the file is in the log")
	}
	buf.Reset()
	r = newStageRig(t)
	r.e.h.Log = logger
	r.commit = func(map[string]any) (map[string]any, bool, string) {
		return map[string]any{"errorCode": "stage_mismatch"}, true, "mismatch"
	}
	r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	mu.Lock()
	out = buf.String()
	mu.Unlock()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "stage_mismatch") {
		t.Errorf("a commit that does not match its stage is not an error in the log: %s", out)
	}
}

type lockedWriter struct {
	b  *bytes.Buffer
	mu *sync.Mutex
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// after the service's commit was refused by the gateway, nothing stages again in this run: not the model, and not the salvage; and the next turn of the run
// knows it from the thread
func TestAfterTheWithdrawalNothingIsStagedAndTheNextTurnKnowsIt(t *testing.T) {
	r, m := salvageRig(t, func(string) string { return "a plain report" })
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_delivery_commit" {
			r.e.mcp.Tools[i].Fail = func(map[string]any) (int, int, string) { return 403, -32003, "tool not granted" }
		}
	}
	_ = r.e.h.Run(context.Background(), claim)
	if n := len(r.calls("sandbox_export_file")); n != 1 {
		t.Errorf("the salvage staged %d files: after a refused commit it stops", n)
	}
	if n := len(r.calls("sandbox_delivery_commit")); n != 1 {
		t.Errorf("%d commits", n)
	}
	// the next turn: the guard is built from the thread, and the staging tools are withdrawn from it
	tt := &turn{messages: m.rc.Messages, rc: &m.rc, visible: map[string]bool{"sandbox_export_file": true, "document_export": true}}
	tt.stageSvc = map[string]*Delivery{}
	svc := &Delivery{Stage: []string{"sandbox_export_file", "document_export"}, Commit: "sandbox_delivery_commit", Discard: "sandbox_delivery_discard"}
	tt.stageSvc["sandbox_export_file"], tt.stageSvc["document_export"] = svc, svc
	tt.loopRebuild()
	if !tt.lg.isWithdrawn("sandbox_export_file") || !tt.lg.isWithdrawn("document_export") {
		t.Error("a new turn does not know that the service was withdrawn")
	}
}

// a schema that only mentions a format in words is not a commit tool; one that has the format on a property is, wherever it is
func TestAToolIsAServiceToolByItsSchemaAndNotByItsWords(t *testing.T) {
	for name, c := range map[string]struct {
		schema string
		want   bool
	}{
		"a property":               {`{"type":"object","properties":{"stage":{"type":"string","format":"idp-delivery-commit"}}}`, true},
		"a discard property":       {`{"type":"object","properties":{"stage":{"type":"string","format":"idp-delivery-discard"}}}`, true},
		"in the description":       {`{"type":"object","description":"never takes idp-delivery-commit values","properties":{"text":{"type":"string"}}}`, false},
		"in a default":             {`{"type":"object","properties":{"text":{"type":"string","default":"idp-delivery-discard"}}}`, false},
		"in a nested property":     {`{"type":"object","properties":{"a":{"type":"object","properties":{"stage":{"type":"string","format":"idp-delivery-commit"}}}}}`, true},
		"in an array's items":      {`{"type":"object","properties":{"a":{"type":"array","items":{"type":"string","format":"idp-delivery-discard"}}}}`, true},
		"in an anyOf":              {`{"type":"object","properties":{"a":{"anyOf":[{"type":"string","format":"idp-delivery-commit"}]}}}`, true},
		"in a $defs entry":         {`{"$defs":{"s":{"type":"string","format":"idp-delivery-commit"}},"type":"object"}`, true},
		"a schema that is no JSON": {`{"type":"obj idp-delivery-commit`, true},
		"a plain tool":             {`{"type":"object","properties":{"text":{"type":"string"}}}`, false},
	} {
		if got := isDeliveryServiceTool([]byte(c.schema)); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// ---- the wrap-up and the nudge to deliver

func TestAWithheldFileIsNotAskedForAgainAndATransientFailureIsNudged(t *testing.T) {
	call := func(id, tool, args string) agui.Message {
		return agui.Message{ID: "a" + id, Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: id, Type: "function", Function: agui.FunctionCall{Name: tool, Arguments: args}}}}
	}
	result := func(id, content, errText, signal string) agui.Message {
		return agui.Message{ID: "t" + id, Role: agui.RoleTool, ToolCallID: id, Content: content, Error: errText, Host: &agui.HostMeta{Run: "run_1", Signal: signal}}
	}
	// a file was made, and the export of it was refused for what it is: nothing is left undelivered; the export failed for a moment: it is
	base := func(exportSignal string) []agui.Message {
		return []agui.Message{
			call("c1", "sandbox_run", `{"workspaceId":"w","code":"make"}`), result("c1", "exit code 0", "", "ok"),
			call("c2", "sandbox_export_file", `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"a.docx"}`), result("c2", "", "some words", exportSignal),
		}
	}
	for name, c := range map[string]struct {
		signal string
		want   bool
	}{
		"refused for its content": {fileSignal("member_text_blocked"), false},
		"refused as active":       {fileSignal("active_content"), false},
		"too complex":             {fileSignal("check_oom"), false},
		"a check that timed out":  {fileSignal("check_timeout"), true},
		"a stage that was gone":   {fileSignal("stage_gone"), true},
		"a tool's own failure":    {"tool:other", true},
	} {
		tt := &turn{messages: base(c.signal), rc: &run.Context{Run: run.Run{ID: "run_1"}}}
		if got := tt.undelivered(); got != c.want {
			t.Errorf("%s: undelivered %v, want %v", name, got, c.want)
		}
	}
	// and a file written and exported by a stage that did deliver is not left either
	ok := append(base("ok")[:3:3], agui.Message{ID: "tc2", Role: agui.RoleTool, ToolCallID: "c2", Content: "delivered", Host: &agui.HostMeta{Run: "run_1", Signal: "ok"}})
	if (&turn{messages: ok, rc: &run.Context{Run: run.Run{ID: "run_1"}}}).undelivered() {
		t.Error("a delivered file is left")
	}
}

var _ = mcpclient.CallResult{}
var _ = fakemcp.Tool{}
var _ = fakemodel.Turn{}

// D280: the stage results that the sandbox really gives (its golden file, copied to internal/run/testdata/stage_results.json and validated against the schema by
// the contract test) are read by the HOST's strict reading and taken through the decisions of a call, and each comes to what the design says it comes to.
func TestTheSandboxsGoldenStageResultsGoThroughTheHostsDecisions(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "run", "testdata", "stage_results.json"))
	if err != nil {
		t.Fatalf("the sandbox's golden file of stage results is not there: %v", err)
	}
	var doc struct {
		Results []struct {
			Name              string `json:"name"`
			IsError           bool   `json:"isError"`
			Text              string `json:"text"`
			StructuredContent struct {
				Staged json.RawMessage `json:"stagedDelivery"`
			} `json:"structuredContent"`
		} `json:"results"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		signal  string
		reason  string // the file.withheld reason, "" for a file that goes on
		handled bool
		commits int
	}{
		"ok_text":         {"", "", false, 1},
		"ok_image":        {"", "", false, 1},
		"refused_content": {"host:file_refused:active_content", "active_content", true, 0},
		"too_large":       {"host:file_refused:too_large", "too_large", true, 0},
		"check_timeout":   {"transient:check_timeout", "check_timeout", false, 0},
	}
	if len(doc.Results) != len(want) {
		t.Fatalf("%d results in the golden file, %d expected", len(doc.Results), len(want))
	}
	for _, res := range doc.Results {
		w, ok := want[res.Name]
		if !ok {
			t.Errorf("a result the test does not know: %s", res.Name)
			continue
		}
		var sd run.StagedDelivery
		if err := json.Unmarshal(res.StructuredContent.Staged, &sd); err != nil {
			t.Fatal(res.Name, err)
		}
		// the strict reading accepts it: it is not a stage_malformed
		if _, err := parseStaged(res.StructuredContent.Staged, sd.Name); err != nil {
			t.Errorf("%s: parseStaged refuses it: %v", res.Name, err)
		}
		// and a call of the staging tool that is given it
		r := newStageRig(t)
		golden := map[string]any{}
		_ = json.Unmarshal(res.StructuredContent.Staged, &golden)
		r.staged = func(_ string, _ map[string]any, out map[string]any) {
			for k := range out {
				delete(out, k)
			}
			for k, v := range golden {
				out[k] = v
			}
		}
		for i := range r.e.mcp.Tools {
			if r.e.mcp.Tools[i].Name == "sandbox_export_file" {
				r.e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return res.Text, res.IsError }
			}
		}
		m := r.run(stageDef(), []string{canary}, []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard}, exportCall(sd.Name))
		if n := len(r.calls("sandbox_delivery_commit")); n != w.commits {
			t.Errorf("%s: %d commits, want %d", res.Name, n, w.commits)
		}
		if n := len(r.calls("sandbox_delivery_discard")); n != 0 {
			t.Errorf("%s: %d discards: the service dropped what it refused, and a file that is committed is not discarded", res.Name, n)
		}
		if got := signalOf(m, "sandbox_export_file"); got != w.signal && !(w.signal == "" && got == "") {
			t.Errorf("%s: signal %q, want %q", res.Name, got, w.signal)
		}
		wh := mtEvents(m, "idp.host/file.withheld")
		if w.reason == "" && len(wh) != 0 || w.reason != "" && (len(wh) != 1 || wh[0]["reason"] != w.reason) {
			t.Errorf("%s: file.withheld %v, want %q", res.Name, wh, w.reason)
		}
		if w.reason == "" {
			if ev := mtEvents(m, agui.CustomFileDelivered); len(ev) != 1 || ev[0]["checked"] != sd.Checked {
				t.Errorf("%s: delivered %v", res.Name, ev)
			}
		}
		// handled: the path of the call is dealt with (a refused file) or it is not (a check that did not finish)
		_, _, exported := (&turn{messages: m.rc.Messages}).sandboxState()
		isHandled := exported["out/a.docx"]
		if w.commits == 1 { // a delivered file is "exported" by the ordinary rule (its tool message has no error)
			isHandled = true
		} else if isHandled != w.handled {
			t.Errorf("%s: the path is handled: %v, want %v", res.Name, isHandled, w.handled)
		}
	}
}
