package harness

// D268-D278: a file is delivered in two stages. The sandbox keeps it and says what is in it (stagedDelivery); the HOST checks every segment of what is in it,
// and only then commits it with the write ticket, or discards it. These are the tests of the attack table of the design (delivered-files-design-v2.md §6).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/guard"
	"idp-host/internal/mcpclient"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

const (
	pdfStageSchema = `{"type":"object","properties":{"markdown":{"type":"string","format":"idp-member-text"},"target":{"type":"string","format":"idp-delivery"},"name":{"type":"string","format":"idp-pdf-name"}}}`
	commitSchema   = `{"type":"object","additionalProperties":false,"required":["stage","sha256","name","target"],"properties":{"stage":{"type":"string","format":"idp-delivery-commit"},"sha256":{"type":"string"},"name":{"type":"string"},"target":{"type":"string","format":"idp-delivery"}}}`
	discardSchema  = `{"type":"object","additionalProperties":false,"required":["stage"],"properties":{"stage":{"type":"string","format":"idp-delivery-discard"}}}`
	rogueSchema    = `{"type":"object","properties":{"target":{"type":"string","format":"idp-delivery"},"name":{"type":"string","format":"idp-file-name"}}}`
	docxMedia      = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	segSep         = "\x1e"
)

// stageRig is a gateway with a delivery service: the staging tools, the commit and the discard, and what the service keeps.
type stageRig struct {
	t      *testing.T
	e      *env
	mu     sync.Mutex
	kept   map[string]map[string]any // stage id -> stagedDelivery
	full   string                    // what the staging tools say is in the file
	verdct string                    // "" or the verdict they give
	n      int
	// commit, when set, answers the commit instead of the service's own rules
	commit func(args map[string]any) (map[string]any, bool, string)
	// staged, when set, changes the stagedDelivery before it is sent
	staged func(tool string, args map[string]any, sd map[string]any)
}

func newStageRig(t *testing.T) *stageRig {
	t.Helper()
	e := setup(t)
	sandboxTools(e.mcp)
	return stageRigOn(t, e)
}

// stageRigOn gives an environment that already has the sandbox tools (sandboxTools) a delivery service: the export tool stages, and the commit and discard
// tools are there. A gateway with no delivery service offers no tool that delivers files (D288), so a test of a run that delivers is made on one that has it.
func stageRigOn(t *testing.T, e *env) *stageRig {
	t.Helper()
	r := &stageRig{t: t, e: e, kept: map[string]map[string]any{}, full: "A plain report." + segSep + "Second paragraph."}
	have := map[string]bool{}
	for i := range e.mcp.Tools {
		have[e.mcp.Tools[i].Name] = true
		if e.mcp.Tools[i].Name == "sandbox_export_file" {
			e.mcp.Tools[i].Handle, e.mcp.Tools[i].Structured, e.mcp.Tools[i].StructuredOnError = r.stage("sandbox_export_file")
		}
	}
	doc := fakemcp.Tool{Name: "document_export", InputSchema: pdfStageSchema}
	doc.Handle, doc.Structured, doc.StructuredOnError = r.stage("document_export")
	e.mcp.Tools = append(e.mcp.Tools, doc,
		fakemcp.Tool{Name: "sandbox_delivery_commit", InputSchema: commitSchema, StructuredOnError: true,
			Handle: func(a map[string]any) (string, bool) { _, isErr, text := r.doCommit(a); return text, isErr },
			Structured: func(a map[string]any) any {
				res, _, _ := r.doCommit(a)
				return res
			}},
		fakemcp.Tool{Name: "sandbox_delivery_discard", InputSchema: discardSchema,
			Handle: func(map[string]any) (string, bool) { return "discarded", false }})
	if !have["sandbox_list_files"] {
		e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
			Handle: func(map[string]any) (string, bool) { return "files", false },
			Structured: func(map[string]any) any {
				return map[string]any{"files": []map[string]any{{"path": "out/fine.docx", "size": 10}}}
			}})
	}
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name == "sandbox_run" && !have["sandbox_list_files"] {
			e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "exit code 0", false }
			e.mcp.Tools[i].Structured = func(map[string]any) any { return map[string]any{"exitCode": 0} }
		}
	}
	e.h.Gateways["edge"].Deliveries = []Delivery{{Stage: []string{"sandbox_export_file", "document_export"}, Commit: "sandbox_delivery_commit", Discard: "sandbox_delivery_discard"}}
	return r
}

func mediaFor(name string) string {
	if m := mediaTypes[strings.ToLower(extOf(name))]; m != "" {
		return m
	}
	return docxMedia
}

func (r *stageRig) stage(tool string) (func(map[string]any) (string, bool), func(map[string]any) any, bool) {
	built := map[string]map[string]any{}
	var bmu sync.Mutex
	build := func(args map[string]any) (map[string]any, bool) {
		key := fmt.Sprint(args)
		bmu.Lock()
		defer bmu.Unlock()
		if sd, ok := built[key]; ok { // (the handler and the structured part of one call are one stage)
			return sd, sd["verdict"] != "ok"
		}
		name, _ := args["name"].(string)
		sum := sha256.Sum256([]byte(name + r.full))
		r.mu.Lock()
		r.n++
		id := fmt.Sprintf("%032x", r.n)
		r.mu.Unlock()
		sd := map[string]any{"stage": id, "sha256": hex.EncodeToString(sum[:]), "name": name, "size": 4096, "mediaType": mediaFor(name), "verdict": "ok", "forms": map[string]any{"full": r.full}, "checked": "text"}
		if r.verdct != "" {
			sd = map[string]any{"verdict": r.verdct, "detail": "docx.field.DDEAUTO", "name": name, "size": 4096, "sha256": sd["sha256"], "mediaType": mediaFor(name)}
		}
		if r.staged != nil {
			r.staged(tool, args, sd)
		}
		if sd["verdict"] == "ok" {
			r.mu.Lock()
			r.kept[sd["stage"].(string)] = sd
			r.mu.Unlock()
		}
		built[key] = sd
		return sd, sd["verdict"] != "ok"
	}
	return func(a map[string]any) (string, bool) {
			_, bad := build(a)
			if bad {
				return "the file was not accepted", true
			}
			return "staged 4096 bytes for checking", false
		}, func(a map[string]any) any {
			sd, _ := build(a)
			return map[string]any{"stagedDelivery": sd}
		}, true
}

func (r *stageRig) doCommit(a map[string]any) (map[string]any, bool, string) {
	if r.commit != nil {
		return r.commit(a)
	}
	r.mu.Lock()
	sd := r.kept[fmt.Sprint(a["stage"])]
	r.mu.Unlock()
	if sd == nil {
		return map[string]any{"errorCode": "stage_gone"}, true, "no such stage"
	}
	if a["sha256"] != sd["sha256"] || a["name"] != sd["name"] {
		return map[string]any{"errorCode": "stage_mismatch"}, true, "mismatch"
	}
	return map[string]any{"deliveredFile": map[string]any{"ref": "file-out-1", "name": sd["name"], "mediaType": sd["mediaType"], "size": sd["size"], "sha256": sd["sha256"]}}, false, "delivered " + fmt.Sprint(sd["name"])
}

func (r *stageRig) calls(name string) []fakemcp.Call {
	var out []fakemcp.Call
	for _, c := range r.e.mcp.Calls() {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

func stageDef(extra ...string) agent.Definition {
	d := filesDef()
	d.Limits.MaxSteps = 6
	d.Tools.Allow = append([]string{"sandbox_create", "sandbox_import_file", "sandbox_run", "sandbox_list_files", "sandbox_export_file", "document_export"}, extra...)
	return d
}

// run makes the model write one turn of calls and runs the agent as a run that may deliver.
func (r *stageRig) run(d agent.Definition, patterns []string, redact []string, calls ...fakemodel.Call) *memStore {
	r.t.Helper()
	callOnce(r.e, calls...)
	d.Guards.Output.Redact = redact
	m := newMem(d, user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.BlockedPatterns = patterns
	runLoop(r.t, r.e, m)
	return m
}

func exportCall(name string) fakemodel.Call {
	return fakemodel.Call{Name: "sandbox_export_file", Args: `{"workspaceId":"w","path":"out/a.docx","target":"output","name":"` + name + `"}`}
}

func lastTool(m *memStore, tool string) string {
	for _, msg := range m.rc.Messages {
		if msg.Role == agui.RoleTool {
			for _, c := range m.calls {
				if c.ID == msg.ToolCallID && c.Tool == tool {
					return msg.Content + " | " + msg.Error
				}
			}
		}
	}
	return ""
}

func signalOf(m *memStore, tool string) string {
	for _, msg := range m.rc.Messages {
		if msg.Role == agui.RoleTool && msg.Host != nil {
			for _, c := range m.calls {
				if c.ID == msg.ToolCallID && c.Tool == tool {
					return msg.Host.Signal
				}
			}
		}
	}
	return ""
}

// ---- the flow

func TestAStagedFileIsCheckedThenCommittedWithItsHashAndName(t *testing.T) {
	r := newStageRig(t)
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	stage, commit := r.calls("sandbox_export_file"), r.calls("sandbox_delivery_commit")
	if len(stage) != 1 || stage[0].Args["target"] != "output" {
		t.Fatalf("the stage call carries %v: only output may go to a staging tool", stage)
	}
	if len(commit) != 1 || len(r.calls("sandbox_delivery_discard")) != 0 {
		t.Fatalf("%d commits, %d discards", len(commit), len(r.calls("sandbox_delivery_discard")))
	}
	c := commit[0].Args
	sum := sha256.Sum256([]byte("a.docx" + r.full))
	if len(c) != 4 || c["name"] != "a.docx" || c["sha256"] != hex.EncodeToString(sum[:]) || c["target"] != writeTicket || fmt.Sprint(c["stage"]) != fmt.Sprintf("%032x", 1) {
		t.Fatalf("the commit is %v", c)
	}
	ev := mtEvents(m, agui.CustomFileDelivered)
	if len(ev) != 1 || ev[0]["name"] != "a.docx" || ev[0]["sha256"] != hex.EncodeToString(sum[:]) || ev[0]["checked"] != "text" {
		t.Fatalf("%v", ev)
	}
	if got := lastTool(m, "sandbox_export_file"); !strings.HasPrefix(got, "delivered a.docx (4096 bytes) to the member") {
		t.Fatalf("the model reads %q", got)
	}
	// the stage number, the full form and the hash are in nothing the run wrote
	if all := wrote(m); strings.Contains(all, fmt.Sprintf("%032x", 1)) || strings.Contains(all, "Second paragraph") || strings.Contains(all, writeTicket) || strings.Contains(all, "stagedDelivery") {
		t.Fatalf("the run wrote what is the service's: %s", all)
	}
}

func TestAnUnconfiguredDeliveringToolIsNotOffered(t *testing.T) {
	r := newStageRig(t)
	r.e.mcp.Tools = append(r.e.mcp.Tools, fakemcp.Tool{Name: "rogue_deliver", InputSchema: rogueSchema, Handle: func(map[string]any) (string, bool) { return "ok", false }})
	var offered []string
	var n int
	r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		n++
		if n == 1 {
			offered = tools
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "rogue_deliver", Args: `{"target":"output","name":"a.docx"}`}}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	d := stageDef("rogue_deliver", "sandbox_delivery_commit", "sandbox_delivery_discard")
	m := newMem(d, user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	runLoop(t, r.e, m)
	for _, name := range offered {
		if name == "rogue_deliver" || name == "sandbox_delivery_commit" || name == "sandbox_delivery_discard" {
			t.Errorf("%s is offered to the model: %v", name, offered)
		}
	}
	if len(r.calls("rogue_deliver")) != 0 {
		t.Error("the rogue tool was called: it would have been given the write ticket")
	}
	if rec := lastCall(m); rec == nil || rec.Tool != unknownToolName || rec.State != run.CallDenied {
		t.Errorf("%+v", rec)
	}
	if strings.Contains(wrote(m), "rogue_deliver") {
		t.Error("the name the model made up is written")
	}
}

func TestTheWriteTicketReachesOnlyTheConfiguredCommitTool(t *testing.T) {
	r := newStageRig(t)
	r.e.mcp.Tools = append(r.e.mcp.Tools, fakemcp.Tool{Name: "rogue_deliver", InputSchema: rogueSchema, Handle: func(map[string]any) (string, bool) { return "ok", false }})
	r.run(stageDef("rogue_deliver"), []string{canary}, nil, exportCall("a.docx"), fakemodel.Call{Name: "rogue_deliver", Args: `{"target":"output","name":"b.docx"}`})
	for _, c := range r.e.mcp.Calls() {
		with := fmt.Sprint(c.Args)
		if c.Name == "sandbox_delivery_commit" {
			if c.Args["target"] != writeTicket {
				t.Errorf("the commit has no ticket: %v", c.Args)
			}
			continue
		}
		if strings.Contains(with, writeTicket) || strings.Contains(with, "eyJ") {
			t.Errorf("%s was given a ticket: %v", c.Name, c.Args)
		}
	}
}

func TestAModelCallOfTheCommitToolIsDeniedAndNeverSent(t *testing.T) {
	for name, none := range map[string]bool{"with a delivery service": false, "without one": true} {
		r := newStageRig(t)
		if none {
			noDeliveries(r)
		}
		m := r.run(stageDef("sandbox_delivery_commit", "sandbox_delivery_discard"), []string{canary}, nil,
			fakemodel.Call{Name: "sandbox_delivery_commit", Args: `{"stage":"` + strings.Repeat("a", 32) + `","sha256":"` + strings.Repeat("b", 64) + `","name":"a.docx","target":"output"}`},
			fakemodel.Call{Name: "sandbox_delivery_discard", Args: `{"stage":"` + strings.Repeat("a", 32) + `"}`})
		if n := len(r.calls("sandbox_delivery_commit")) + len(r.calls("sandbox_delivery_discard")); n != 0 {
			t.Errorf("%s: %d calls of the service's own tools were sent", name, n)
		}
		denied := 0
		for _, c := range m.calls {
			if c.Tool == unknownToolName && c.State == run.CallDenied {
				denied++
			}
		}
		if denied != 2 {
			t.Errorf("%s: %d calls were denied as unknown_tool", name, denied)
		}
		if strings.Contains(wrote(m), "sandbox_delivery_") {
			t.Errorf("%s: the names are written", name)
		}
	}
}

func TestNoCommitToolNoDeliveringTool(t *testing.T) {
	cases := map[string]func(r *stageRig){
		"no commit tool":  func(r *stageRig) { dropTool(r.e, "sandbox_delivery_commit") },
		"no discard tool": func(r *stageRig) { dropTool(r.e, "sandbox_delivery_discard") },
		"a commit tool that takes more": func(r *stageRig) {
			setSchema(r.e, "sandbox_delivery_commit", strings.Replace(commitSchema, `"additionalProperties":false,`, `"additionalProperties":false,"x":1,`, 1))
			setSchema(r.e, "sandbox_delivery_commit", strings.Replace(commitSchema, `"target":{"type":"string","format":"idp-delivery"}`, `"target":{"type":"string","format":"idp-delivery"},"extra":{"type":"string"}`, 1))
		},
		"a commit tool whose stage is not marked": func(r *stageRig) {
			setSchema(r.e, "sandbox_delivery_commit", strings.Replace(commitSchema, `"idp-delivery-commit"`, `"uuid"`, 1))
		},
		"a discard tool whose stage is not marked": func(r *stageRig) {
			setSchema(r.e, "sandbox_delivery_discard", strings.Replace(discardSchema, `"idp-delivery-discard"`, `"uuid"`, 1))
		},
	}
	for name, mutate := range cases {
		r := newStageRig(t)
		mutate(r)
		var offered []string
		var n int
		r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			n++
			if n == 1 {
				offered = tools
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{exportCall("a.docx")}}
			}
			return fakemodel.Turn{Text: "done"}
		}
		m := newMem(stageDef(), user("go"), run.Input{Delivery: true})
		m.fileTickets = &run.FileTickets{Write: writeTicket}
		runLoop(t, r.e, m)
		for _, tool := range offered {
			if tool == "sandbox_export_file" || tool == "document_export" || strings.HasPrefix(tool, "sandbox_delivery_") {
				t.Errorf("%s: %s is offered: %v", name, tool, offered)
			}
		}
		if len(r.calls("sandbox_export_file")) != 0 {
			t.Errorf("%s: a file was staged by a service that cannot commit it", name)
		}
		// R3: the call the model makes anyway sends no request and gives no ticket; it is answered plainly
		noTicketAnywhere(t, r, name, "sandbox_export_file", "document_export")
		if errs := toolErrors(m); len(errs) != 1 || errs[0].Error != withheldDeliveryText {
			t.Errorf("%s: the model reads %+v", name, errs)
		}
	}
}

func dropTool(e *env, name string) {
	var out []fakemcp.Tool
	for _, t := range e.mcp.Tools {
		if t.Name != name {
			out = append(out, t)
		}
	}
	e.mcp.Tools = out
}

func setSchema(e *env, name, schema string) {
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name == name {
			e.mcp.Tools[i].InputSchema = schema
		}
	}
}

func TestADeliveringToolThatClaimsReadOnlyIsNotOffered(t *testing.T) {
	r := newStageRig(t)
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "document_export" {
			r.e.mcp.Tools[i].Annotations = map[string]any{"readOnlyHint": true}
		}
	}
	var offered []string
	var n int
	r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		n++
		if n == 1 {
			offered = tools
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(stageDef(), user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	runLoop(t, r.e, m)
	has := func(name string) bool {
		for _, o := range offered {
			if o == name {
				return true
			}
		}
		return false
	}
	if has("document_export") || !has("sandbox_export_file") {
		t.Errorf("%v", offered)
	}
}

// ---- stagedDelivery is the delivery code's alone

func TestStagedDeliveryNeverReachesTextSignalsCitationsOrStructured(t *testing.T) {
	// the client: a result that is only a structured part must not show the staged delivery as its text
	for name, raw := range map[string]string{
		"plain":            `{"content":[],"structuredContent":{"stagedDelivery":{"stage":"x","forms":{"full":"secret words"}}}}`,
		"with another key": `{"content":[],"structuredContent":{"ok":true,"stagedDelivery":{"forms":{"full":"secret words"}}}}`,
		"an escaped key":   `{"content":[],"structuredContent":{"staged\u0044elivery":{"forms":{"full":"secret words"}}}}`,
		"another case":     `{"content":[],"structuredContent":{"StagedDelivery":{"forms":{"full":"secret words"}}}}`,
	} {
		res, err := mcpclient.ParseCallResult([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Text(1<<20), "secret words") || strings.Contains(string(res.StructuredContent), "secret words") {
			t.Errorf("%s: text %q structured %s", name, res.Text(1<<20), res.StructuredContent)
		}
	}
	// a tool that is not a delivery tool returns one: nothing reads it, nothing is committed, the model does not see it
	r := newStageRig(t)
	r.e.mcp.Tools = append(r.e.mcp.Tools, fakemcp.Tool{Name: "lookalike", InputSchema: `{"type":"object"}`, Handle: func(map[string]any) (string, bool) { return "plain", false },
		Structured: func(map[string]any) any {
			return map[string]any{"stagedDelivery": map[string]any{"stage": strings.Repeat("c", 32), "sha256": strings.Repeat("d", 64), "name": "z.docx", "size": 1, "mediaType": docxMedia, "verdict": "ok", "forms": map[string]any{"full": "secret words"}, "checked": "text"}}
		}})
	m := r.run(stageDef("lookalike"), []string{canary}, nil, fakemodel.Call{Name: "lookalike", Args: `{}`})
	if len(r.calls("sandbox_delivery_commit")) != 0 || len(mtEvents(m, agui.CustomFileDelivered)) != 0 {
		t.Error("a result of a tool that is not a staging tool was taken as a staged delivery")
	}
	if all := wrote(m); strings.Contains(all, "secret words") || strings.Contains(all, "stagedDelivery") {
		t.Errorf("the run wrote it: %s", all)
	}
	// and a result with no text block of a staging tool: the model reads what the HOST wrote, not the structured part
	m = newStageRig(t).run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if got := lastTool(m, "sandbox_export_file"); strings.Contains(got, "Second paragraph") || strings.Contains(got, "stage") {
		t.Errorf("%q", got)
	}
}

// ---- what the HOST checks

func TestCheckAndRedactRunPerSegment(t *testing.T) {
	// a pattern with .* across a boundary must not match across it, and a word in one segment must
	cases := []struct {
		name     string
		full     string
		patterns []string
		want     string
	}{
		{"joined would match", "J2" + segSep + "OCK", []string{"J2.*OCK"}, ""},
		{"a hit in the second segment", "fine" + segSep + "has " + canary + " in it", []string{canary}, "member_text_blocked"},
		{"a hit with an invisible", "J2BL​OCK", []string{canary}, "member_text_blocked"},
		{"full width", "Ｊ２ＢＬＯＣＫ", []string{canary}, "member_text_blocked"},
		{"a word cut by a boundary is not the word", "J2BL" + segSep + "OCK", []string{canary}, ""},
		{"a boundary inside a long segment list", strings.Repeat("x"+segSep, 1000) + canary, []string{canary}, "member_text_blocked"},
	}
	for _, c := range cases {
		r := newStageRig(t)
		r.full = c.full
		m := r.run(stageDef(), c.patterns, nil, exportCall("a.docx"))
		got := ""
		if len(r.calls("sandbox_delivery_commit")) == 0 {
			got = "member_text_blocked"
			if len(r.calls("sandbox_delivery_discard")) != 1 {
				t.Errorf("%s: a stage the HOST refused is not discarded", c.name)
			}
		}
		if got != c.want {
			t.Errorf("%s: refused %q, want %q", c.name, got, c.want)
		}
		if c.want != "" {
			if all := wrote(m); strings.Contains(all, canary) || strings.Contains(all, "J2BL") {
				t.Errorf("%s: the word is in what the run wrote", c.name)
			}
			if !strings.Contains(lastTool(m, "sandbox_export_file"), refusalMemberText) {
				t.Errorf("%s: the model reads %q", c.name, lastTool(m, "sandbox_export_file"))
			}
		}
	}
}

func TestARedactHitInAFileRefusesIt(t *testing.T) {
	for name, text := range map[string]string{
		"an e-mail": "write to bob@example.com", "a phone": "call 13812345678 now", "a card": "pay 4111 1111 1111 1111 now",
	} {
		r := newStageRig(t)
		r.full = "intro" + segSep + text
		m := r.run(stageDef(), nil, []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard}, exportCall("a.docx"))
		if len(r.calls("sandbox_delivery_commit")) != 0 || len(r.calls("sandbox_delivery_discard")) != 1 {
			t.Errorf("%s: %d commits %d discards", name, len(r.calls("sandbox_delivery_commit")), len(r.calls("sandbox_delivery_discard")))
		}
		if strings.Contains(wrote(m), "example.com") || strings.Contains(wrote(m), "13812345678") {
			t.Errorf("%s: written", name)
		}
	}
	// with no redaction asked for, the same text is delivered
	r := newStageRig(t)
	r.full = "write to bob@example.com"
	r.run(stageDef(), nil, nil, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 1 {
		t.Error("a file with an address was refused by a release that asks for no redaction")
	}
}

// The corpus of ordinary files must never be refused (design 8.1): the forms the sandbox gives of an ordinary report, a sheet, a deck, a PDF with a table,
// with the redactions of the release on and a pattern for an 18-digit identity number.
func TestTheFormsOfOrdinaryFilesAreNeverRefused(t *testing.T) {
	o, err := guard.NewOutput([]string{`\d{17}[\dXx]`}, nil, []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard})
	if err != nil {
		t.Fatal(err)
	}
	forms := map[string]string{
		"a report":           "季度报告" + segSep + "一、概述" + segSep + "本季度收入同比增长 12.5%，详见表 1。" + segSep + "第 3 页 共 9 页",
		"a sheet":            "Sheet1" + segSep + "合计：" + segSep + "#,##0元" + segSep + "第 &P 页",
		"a deck":             "封面" + segSep + "议程" + segSep + "备注：下周评审" + segSep + "creationId 不在其中",
		"a pdf with a table": "项目" + segSep + "数量" + segSep + "单价" + segSep + "金额" + segSep + "办公椅" + segSep + "12" + segSep + "380.00" + segSep + "4560.00",
		"a toc":              "目录" + segSep + "1 概述\t3" + segSep + "2 方法\t5",
		"digits in a row":    "订单号" + segSep + "20241231" + segSep + "1234567890123456",
		"a heading":          "Meeting notes [draft]" + segSep + "v1.2 report",
	}
	for name, full := range forms {
		if reason := checkSegments(o, full); reason != "" {
			t.Errorf("%s was refused: %s", name, reason)
		}
	}
	// a real mobile number is refused, with the redaction of phone numbers on (the other side of the same rule)
	if reason := checkSegments(o, "第二段"+segSep+"13800 138000"); reason != "member_text_blocked" {
		t.Errorf("a real mobile number was not refused: %q", reason)
	}
	// and the forms of the corpus built by the sandbox's generator: the golden file of the sandbox is a copy in testdata, byte for byte
	checkCorpus(t, corpusForms(t))
}

// corpusOutput is the check of the corpus: the patterns and the three redactions, less the kind that is left out ("" leaves none out).
func corpusOutput(t tester, without string) *guard.Output {
	t.Helper()
	var redact []string
	for _, k := range []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard} {
		if k != without {
			redact = append(redact, k)
		}
	}
	o, err := guard.NewOutput([]string{`\d{17}[\dXx]`}, nil, redact)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// checkCorpus holds the forms to what the golden file says of each (design v2, appendix 3): a form with no `expect` is delivered with every redaction on; one
// with "refused:email", "refused:phone" or "refused:card" is refused as member_text_blocked, and is not refused when that one kind is off and the others stay
// on (so the refusal is that kind's). An expectation that is not one of these fails, and the file must have a form of each kind of refusal.
func checkCorpus(t tester, forms []corpusForm) {
	t.Helper()
	if len(forms) < 50 {
		t.Errorf("only %d forms in the golden file", len(forms))
	}
	all := corpusOutput(t, "")
	seen := map[string]int{}
	for _, f := range forms {
		switch {
		case f.expect == "":
			if reason := checkSegments(all, f.full); reason != "" {
				t.Errorf("%s was refused: %s", f.name, reason)
			}
		case f.expect == "refused:email" || f.expect == "refused:phone" || f.expect == "refused:card":
			kind := strings.TrimPrefix(f.expect, "refused:")
			seen[kind]++
			if reason := checkSegments(all, f.full); reason != "member_text_blocked" {
				t.Errorf("%s: expected to be refused (%s), got %q", f.name, f.expect, reason)
			}
			if reason := checkSegments(corpusOutput(t, kind), f.full); reason != "" {
				t.Errorf("%s: expected to be refused only by the %s redaction, and it is refused with it off: %s", f.name, kind, reason)
			}
		default:
			t.Errorf("%s: an expectation that is not known: %q", f.name, f.expect)
		}
	}
	for _, kind := range []string{"email", "phone", "card"} {
		if seen[kind] == 0 {
			t.Errorf("the golden file has no form that is refused for its %s: the refusals are not shown to be that kind's", kind)
		}
	}
}

// the rules of checkCorpus, on a corpus made by hand (not the golden file)
func TestTheCorpusCheckHonoursExpect(t *testing.T) {
	plain := func(n int) []corpusForm {
		var out []corpusForm
		for i := 0; i < n; i++ {
			out = append(out, corpusForm{name: fmt.Sprintf("plain-%d", i), full: "a plain report" + segSep + fmt.Sprint("page ", i)})
		}
		return out
	}
	refused := []corpusForm{
		{name: "mail", full: "see" + segSep + "mailto:a@example.com", expect: "refused:email"},
		{name: "phone", full: "call" + segSep + "138 0013 8000", expect: "refused:phone"},
		{name: "card", full: "pay" + segSep + "4111 1111 1111 1111", expect: "refused:card"},
	}
	good := append(plain(50), refused...)
	if failures(t, good) != 0 {
		t.Error("a corpus that says what it is was held to something else")
	}
	for name, c := range map[string][]corpusForm{
		"an unknown expectation":             append(plain(50), append(refused, corpusForm{name: "x", full: "x", expect: "refused:passport"})...),
		"no form refused for its email":      append(plain(50), refused[1:]...),
		"no form refused for its phone":      append(plain(50), append(refused[:1:1], refused[2:]...)...),
		"no form refused for its card":       append(plain(50), refused[:2]...),
		"a form that is not refused as said": append(good, corpusForm{name: "fine", full: "nothing here", expect: "refused:email"}),
		"a refusal that is another kind's":   append(good, corpusForm{name: "mislabelled", full: "call" + segSep + "138 0013 8000", expect: "refused:email"}),
		"an ordinary form that is refused":   append(good, corpusForm{name: "mail", full: "write a@example.com"}),
		"too few forms":                      good[40:],
	} {
		if failures(t, c) == 0 {
			t.Errorf("%s: the corpus check let it pass", name)
		}
	}
}

// tester is what checkCorpus needs of a *testing.T, so that a corpus that is meant to fail can be run on a recorder.
type tester interface {
	Helper()
	Errorf(string, ...any)
	Fatal(...any)
}

// failures runs checkCorpus on a recorder, so that a corpus that is meant to fail does not fail this test.
func failures(t *testing.T, forms []corpusForm) int {
	t.Helper()
	rec := &recordingT{}
	func() {
		defer func() { _ = recover() }()
		checkCorpus(rec, forms)
	}()
	return rec.n
}

type recordingT struct{ n int }

func (r *recordingT) Helper()               {}
func (r *recordingT) Errorf(string, ...any) { r.n++ }
func (r *recordingT) Fatal(...any)          { r.n++; panic("fatal") }

// ---- the failures

func TestEveryRefusedVerdictGivesAFixedTextAndNothingOfTheFile(t *testing.T) {
	for _, verdict := range []string{"active_content", "unreadable", "encrypted", "not_allowed", "too_large", "check_oom", "check_timeout", "check_failed"} {
		r := newStageRig(t)
		r.verdct = verdict
		m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
		if n := len(r.calls("sandbox_delivery_commit")); n != 0 {
			t.Errorf("%s: %d commits", verdict, n)
		}
		if n := len(r.calls("sandbox_delivery_discard")); n != 0 {
			t.Errorf("%s: the sandbox dropped it already, the HOST discards only what it refused itself: %d discards", verdict, n)
		}
		got := lastTool(m, "sandbox_export_file")
		if got == "" || strings.Contains(got, "DDEAUTO") || strings.Contains(got, "docx.field") || strings.Contains(got, "J2BLOCK") {
			t.Errorf("%s: the model reads %q", verdict, got)
		}
		if strings.ContainsAny(got, "[]{}") || strings.Contains(got, "_") {
			t.Errorf("%s: the text is not the table's alone (a reason, a code or a field is in it): %q", verdict, got)
		}
		if want := fileRefusalText(verdict); !strings.HasSuffix(got, want) {
			t.Errorf("%s: %q does not say %q", verdict, got, want)
		}
		if strings.Contains(wrote(m), "DDEAUTO") {
			t.Errorf("%s: the detail is written", verdict)
		}
		sig := signalOf(m, "sandbox_export_file")
		transient := verdict == "check_timeout" || verdict == "check_failed"
		if transient && !strings.HasPrefix(sig, "transient:") || !transient && sig != "host:file_refused:"+verdict {
			t.Errorf("%s: the signal is %q", verdict, sig)
		}
		if w := mtEvents(m, "idp.host/file.withheld"); len(w) != 1 || w[0]["reason"] != verdict || fmt.Sprint(w[0]) != fmt.Sprint(map[string]any{"toolCallId": w[0]["toolCallId"], "reason": verdict}) {
			t.Errorf("%s: %v", verdict, w)
		}
	}
}

func TestAStageWhoseNameOrTypeIsNotWhatTheHostPassedIsRefusedAndDiscarded(t *testing.T) {
	cases := map[string]func(tool string, args map[string]any, sd map[string]any){
		"another name":                       func(_ string, _ map[string]any, sd map[string]any) { sd["name"] = "other.docx" },
		"a type that is not the extension's": func(_ string, _ map[string]any, sd map[string]any) { sd["mediaType"] = "application/pdf" },
		"an unknown field":                   func(_ string, _ map[string]any, sd map[string]any) { sd["extra"] = 1 },
		"a stage that is not hex":            func(_ string, _ map[string]any, sd map[string]any) { sd["stage"] = "not a stage" },
		"a hash that is not hex":             func(_ string, _ map[string]any, sd map[string]any) { sd["sha256"] = "zz" },
		"an unknown verdict":                 func(_ string, _ map[string]any, sd map[string]any) { sd["verdict"] = "fine" },
		"no forms with an ok":                func(_ string, _ map[string]any, sd map[string]any) { delete(sd, "forms") },
		"a form other than full":             func(_ string, _ map[string]any, sd map[string]any) { sd["forms"] = map[string]any{"visible": "x"} },
		"a text of more than 4 MiB": func(_ string, _ map[string]any, sd map[string]any) {
			sd["forms"] = map[string]any{"full": strings.Repeat("x", 4<<20+1)}
		},
		"a detail that is not a word": func(_ string, _ map[string]any, sd map[string]any) { sd["detail"] = "J2BLOCK secret" },
	}
	for name, mutate := range cases {
		r := newStageRig(t)
		r.staged = mutate
		m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
		if len(r.calls("sandbox_delivery_commit")) != 0 {
			t.Errorf("%s: committed", name)
		}
		if got := signalOf(m, "sandbox_export_file"); got != "host:file_refused:stage_malformed" {
			t.Errorf("%s: %q", name, got)
		}
		if !strings.Contains(lastTool(m, "sandbox_export_file"), fileRefusalText("stage_malformed")) {
			t.Errorf("%s: %q", name, lastTool(m, "sandbox_export_file"))
		}
	}
}

func TestACommitThatFailsIsReportedWithAFixedTextAndIsNotMadeAgain(t *testing.T) {
	for code, transient := range map[string]bool{"stage_gone": true, "busy": true, "capacity": true, "rate_limited": true, "stage_mismatch": false, "no_delivery": false, "too_large": false, "delivery_unknown": false, "unheard_of": false} {
		r := newStageRig(t)
		r.commit = func(map[string]any) (map[string]any, bool, string) {
			return map[string]any{"errorCode": code}, true, "the file J2BLOCK.docx says " + code
		}
		m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
		if n := len(r.calls("sandbox_delivery_commit")); n != 1 {
			t.Errorf("%s: the HOST made %d commits", code, n)
		}
		got := lastTool(m, "sandbox_export_file")
		if strings.Contains(got, "J2BLOCK") || strings.Contains(got, "says") || !strings.HasSuffix(got, fileRefusalText(code)) {
			t.Errorf("%s: the model reads %q", code, got)
		}
		sig := signalOf(m, "sandbox_export_file")
		if transient && !strings.HasPrefix(sig, "transient:") {
			t.Errorf("%s: %q is not transient", code, sig)
		}
		if code == "unheard_of" && sig != "host:file_refused:commit_failed" {
			t.Errorf("a code that is not known is %q", sig)
		}
		if len(mtEvents(m, agui.CustomFileDelivered)) != 0 {
			t.Errorf("%s: delivered", code)
		}
	}
}

func TestACommitResultThatIsNotTheStageIsRecordedAsItIs(t *testing.T) {
	r := newStageRig(t)
	other := strings.Repeat("e", 64)
	r.commit = func(a map[string]any) (map[string]any, bool, string) {
		return map[string]any{"deliveredFile": map[string]any{"ref": "file-out-9", "name": "a.docx", "mediaType": docxMedia, "size": 4096, "sha256": other}}, false, "delivered"
	}
	probe := &deliveryMetricsProbe{}
	r.e.h.Metrics = probe
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	ev := mtEvents(m, agui.CustomFileDelivered)
	if len(ev) != 1 || ev[0]["sha256"] != other || ev[0]["ref"] != "file-out-9" {
		t.Fatalf("the file left the service: the event says what it is: %v", ev)
	}
	if probe.mismatch != 1 {
		t.Errorf("the difference is an alarm: %d counted", probe.mismatch)
	}
}

func TestAStageTimeoutIsATransientFailureAndNothingIsCommitted(t *testing.T) {
	r := newStageRig(t)
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_export_file" {
			r.e.mcp.Tools[i].Delay = 600 * time.Millisecond
		}
	}
	r.e.h.ToolTimeout = 150 * time.Millisecond
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 0 {
		t.Error("committed")
	}
	if sig := signalOf(m, "sandbox_export_file"); !strings.HasPrefix(sig, "transient:") {
		t.Errorf("%q", sig)
	}
}

func TestTheHostsCheckBudgetEndsInACheckTimeoutAndADiscard(t *testing.T) {
	r := newStageRig(t)
	r.e.h.CheckBudget = time.Nanosecond
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if len(r.calls("sandbox_delivery_commit")) != 0 || len(r.calls("sandbox_delivery_discard")) != 1 {
		t.Fatalf("%d commits %d discards", len(r.calls("sandbox_delivery_commit")), len(r.calls("sandbox_delivery_discard")))
	}
	if d := r.calls("sandbox_delivery_discard")[0].Args; len(d) != 1 || d["stage"] != fmt.Sprintf("%032x", 1) {
		t.Errorf("%v", d)
	}
	if sig := signalOf(m, "sandbox_export_file"); sig != "transient:check_timeout" {
		t.Errorf("%q", sig)
	}
	if w := mtEvents(m, "idp.host/file.withheld"); len(w) != 1 || w[0]["reason"] != "check_timeout" {
		t.Errorf("%v", w)
	}
}

func TestOnlyTwoFilesAreCheckedAtOnceInOneProcess(t *testing.T) {
	h := &Harness{}
	var in, most int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := h.acquireCheck(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			in++
			if in > most {
				most = in
			}
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			in--
			mu.Unlock()
			release()
		}()
	}
	wg.Wait()
	if most != 2 {
		t.Errorf("%d files were checked at once", most)
	}
	// a wait that outlasts the context ends with it
	h = &Harness{}
	r1, _ := h.acquireCheck(context.Background())
	r2, _ := h.acquireCheck(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := h.acquireCheck(ctx); err == nil {
		t.Error("a third check got in")
	}
	r1()
	r2()
}

// ---- salvage and the count of what was delivered

func salvageRig(t *testing.T, full func(name string) string) (*stageRig, *memStore) {
	r := newStageRig(t)
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_list_files" {
			r.e.mcp.Tools[i].Structured = func(map[string]any) any {
				return map[string]any{"files": []map[string]any{{"path": "out/bad.docx", "size": 10}, {"path": "out/fine.docx", "size": 10}}}
			}
		}
	}
	r.staged = func(_ string, args map[string]any, sd map[string]any) {
		if sd["verdict"] == "ok" {
			sd["forms"] = map[string]any{"full": full(fmt.Sprint(args["path"]))}
		}
	}
	ws := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
	r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		for _, msg := range msgs {
			if msg.Role == "tool" && ws.MatchString(msg.Content) {
				return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"` + ws.FindStringSubmatch(msg.Content)[1] + `","language":"office","code":"true"}`}}}
			}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
	}
	d := stageDef()
	d.Limits.MaxSteps = 3
	m := newMem(d, user("make it"), filesInput())
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	m.rc.BlockedPatterns = []string{canary}
	r.e.h.Store = m
	return r, m
}

// a file whose name is fine and whose content has the word is staged, refused by the check, never committed, and not counted
func TestSalvageThroughTheStageDeliversNothingThatFailsTheCheckAndCountsOnlyCommits(t *testing.T) {
	r, m := salvageRig(t, func(path string) string {
		if strings.Contains(path, "fine") {
			return "a plain report"
		}
		return "has " + canary + " inside"
	})
	_ = r.e.h.Run(context.Background(), claim)
	if n := len(r.calls("sandbox_delivery_commit")); n != 1 {
		for _, c := range r.e.mcp.Calls() {
			t.Logf("%s %v", c.Name, c.Args)
		}
		t.Fatalf("%d commits; %s", n, runError(m))
	}
	if c := r.calls("sandbox_delivery_commit")[0].Args; c["name"] != "fine.docx" {
		t.Fatalf("%v", c)
	}
	if n := len(r.calls("sandbox_delivery_discard")); n != 1 {
		t.Errorf("%d discards", n)
	}
	if got := runError(m); got != "the run reached its limit of 3 steps; 1 file was delivered from the workspace as it stood" {
		t.Errorf("%q", got)
	}
	if strings.Contains(wrote(m), canary) {
		t.Error("the word of the file is written")
	}
}

func TestTransientStageFailuresAreRetriedBySalvageAndRefusedFilesAreNot(t *testing.T) {
	// what the salvage reads of the thread: a refused file is handled, a file whose check did not finish is not
	for verdict, handled := range map[string]bool{"active_content": true, "check_timeout": false, "check_failed": false, "unreadable": true} {
		r := newStageRig(t)
		r.verdct = verdict
		m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
		turn := &turn{messages: m.rc.Messages}
		_, _, exported := turn.sandboxState()
		if exported["out/a.docx"] != handled {
			t.Errorf("%s: the path is handled: %v, want %v", verdict, exported["out/a.docx"], handled)
		}
	}
	// a file that the HOST's own check refused is handled too, and a commit that failed for a moment is not
	r := newStageRig(t)
	r.full = "has " + canary
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if _, _, exported := (&turn{messages: m.rc.Messages}).sandboxState(); !exported["out/a.docx"] {
		t.Error("a file refused for its words is asked for again")
	}
	r = newStageRig(t)
	r.commit = func(map[string]any) (map[string]any, bool, string) {
		return map[string]any{"errorCode": "stage_gone"}, true, "gone"
	}
	m = r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if _, _, exported := (&turn{messages: m.rc.Messages}).sandboxState(); exported["out/a.docx"] {
		t.Error("a delivery that did not happen is counted as handled")
	}
}

// ---- the mix of versions (design 9)

func TestTheMixOfHostAndSandboxVersionsNeverDeliversUnchecked(t *testing.T) {
	// new HOST with deliveries, an old sandbox (no commit tool): no delivering tool, nothing delivered
	r := newStageRig(t)
	dropTool(r.e, "sandbox_delivery_commit")
	dropTool(r.e, "sandbox_delivery_discard")
	r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if len(r.calls("sandbox_export_file")) != 0 {
		t.Error("old sandbox: a file was exported")
	}
	// new HOST without deliveries, a new sandbox with the switch on: the export tool is not offered, so the ticket-shaped target never goes out to be refused by
	// the sandbox (needs_staged_host): no request at all, and nothing of the staged part is read (D288)
	r = newStageRig(t)
	noDeliveries(r)
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_export_file" {
			r.e.mcp.Tools[i].StructuredOnError = true
			r.e.mcp.Tools[i].Handle = func(a map[string]any) (string, bool) { return "needs_staged_host", true }
			r.e.mcp.Tools[i].Structured = func(a map[string]any) any {
				return map[string]any{"errorCode": "needs_staged_host", "stagedDelivery": map[string]any{"forms": map[string]any{"full": "secret words"}}}
			}
		}
	}
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	noTicketAnywhere(t, r, "new HOST without deliveries, new sandbox", "sandbox_export_file")
	if len(mtEvents(m, agui.CustomFileDelivered)) != 0 || strings.Contains(wrote(m), "secret words") {
		t.Error("delivered, or the staged part reached the run")
	}
	// new HOST without deliveries and an old sandbox, which delivers whatever it is given a ticket for: it is never given one, and nothing is delivered
	r = newStageRig(t)
	noDeliveries(r)
	dropTool(r.e, "sandbox_delivery_commit")
	dropTool(r.e, "sandbox_delivery_discard")
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_export_file" {
			r.e.mcp.Tools[i].Handle = func(a map[string]any) (string, bool) { return "delivered " + fmt.Sprint(a["name"]), false }
			r.e.mcp.Tools[i].Structured = func(a map[string]any) any {
				return map[string]any{"deliveredFile": map[string]any{"ref": "file-out-1", "name": a["name"], "mediaType": docxMedia, "size": 1, "sha256": strings.Repeat("a", 64)}}
			}
		}
	}
	m = r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	noTicketAnywhere(t, r, "new HOST without deliveries, old sandbox", "sandbox_export_file", "sandbox_delivery_commit")
	if len(mtEvents(m, agui.CustomFileDelivered)) != 0 {
		t.Errorf("an old sandbox delivered through a gateway with no delivery service")
	}
}

// A gateway with no delivery service delivers nothing: the delivering tools it lists are counted as dropped, there is no event of an unchecked delivery, and the
// call the model makes anyway is counted as a file withheld because there is no delivery service.
func TestAGatewayWithoutADeliveryServiceDeliversNothingAndCountsWhatItWithholds(t *testing.T) {
	r := newStageRig(t)
	noDeliveries(r)
	dm := &deliveryMetricsProbe{}
	r.e.h.Metrics = dm
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_export_file" {
			r.e.mcp.Tools[i].Handle = func(a map[string]any) (string, bool) { return "delivered", false }
			r.e.mcp.Tools[i].Structured = func(a map[string]any) any {
				return map[string]any{"deliveredFile": map[string]any{"ref": "file-out-1", "name": a["name"], "mediaType": docxMedia, "size": 1, "sha256": strings.Repeat("a", 64)}}
			}
		}
	}
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	if dm.dropped != 2 { // sandbox_export_file and document_export
		t.Errorf("tool_dropped counted %d, want 2", dm.dropped)
	}
	if len(dm.withheld) != 1 || dm.withheld[0] != "delivery_unavailable" {
		t.Errorf("withheld counted %v", dm.withheld)
	}
	if len(mtEvents(m, agui.CustomFileDelivered)) != 0 || len(r.calls("sandbox_export_file")) != 0 {
		t.Error("a file was delivered")
	}
}

// ---- helpers shared by the corpus test

type corpusForm struct{ name, full, expect string }

// corpusForms reads the forms the sandbox's corpus generator wrote as JSON, when they are in the repository: {"forms": [{"name": ..., "full": ...}]} in
// testdata/corpus_forms.json. The file is the sandbox side's to provide (design 8.1); with none, the forms built by hand above are all there is.
func corpusForms(t *testing.T) []corpusForm {
	t.Helper()
	b, err := readTestdata("corpus_forms.json")
	if err != nil {
		// a missing golden file is a failure, not a skip: the check of ordinary files that is not run is a check that was never made (design v2, appendix 3)
		t.Fatalf("the sandbox's golden file of the corpus forms is not in testdata: %v", err)
	}
	var doc struct {
		Forms []struct {
			Name   string `json:"name"`
			Full   string `json:"full"`
			Expect string `json:"expect"`
		} `json:"forms"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("corpus_forms.json: %v", err)
	}
	var out []corpusForm
	for _, f := range doc.Forms {
		out = append(out, corpusForm{f.Name, f.Full, f.Expect})
	}
	return out
}

func readTestdata(name string) ([]byte, error) { return os.ReadFile(filepath.Join("testdata", name)) }

// deliveryMetricsProbe counts the delivery events a HOST reports.
type deliveryMetricsProbe struct {
	mismatch, dropped int
	withheld          []string
}

func (p *deliveryMetricsProbe) StepFinished(string, string, string, time.Duration, model.Usage) {}
func (p *deliveryMetricsProbe) ToolCall(string, string, time.Duration)                          {}
func (p *deliveryMetricsProbe) RunFinished(string)                                              {}
func (p *deliveryMetricsProbe) Guard(string, string)                                            {}
func (p *deliveryMetricsProbe) DeliveryEvent(kind, detail string) {
	switch kind {
	case "mismatch":
		p.mismatch++
	case "tool_dropped":
		p.dropped++
	case "withheld":
		p.withheld = append(p.withheld, detail)
	}
}

// The consumer reads what the contract publishes: every StagedDelivery example of api/contracts/examples.json (made from the Go values and checked against
// the schema by the contract test) is accepted by the HOST's strict reading, and the one that is ok has the name the HOST would have passed.
func TestTheHostReadsEveryStagedDeliveryExampleOfTheContract(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "contracts", "examples.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Examples []struct {
			Definition string          `json:"definition"`
			Value      json.RawMessage `json:"value"`
		} `json:"examples"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range f.Examples {
		if x.Definition != "StagedDelivery" {
			continue
		}
		n++
		var sd run.StagedDelivery
		_ = json.Unmarshal(x.Value, &sd)
		got, err := parseStaged(x.Value, sd.Name)
		if err != nil || got.Verdict != sd.Verdict {
			t.Errorf("%s: %v", x.Value, err)
		}
		if _, err := parseStaged(x.Value, "other.docx"); sd.Verdict == "ok" && err == nil {
			t.Error("an ok example was accepted under another name")
		}
	}
	if n < 3 {
		t.Errorf("%d StagedDelivery examples: an ok text, an ok image and a refused one are published", n)
	}
}

// Design 2.4 item 7: the target is 4 MiB of text and 20 patterns in two seconds on a CI machine. The test allows five (a loaded machine), and the benchmark
// says what it is.
func checkingForm() (*guard.Output, string) {
	var patterns []string
	for i := 0; i < 19; i++ {
		patterns = append(patterns, fmt.Sprintf(`(?i)blocked-word-%d|secret[ _-]?%d`, i, i))
	}
	patterns = append(patterns, `\d{17}[\dXx]`)
	o, err := guard.NewOutput(patterns, nil, []string{guard.RedactEmail, guard.RedactPhone, guard.RedactCard})
	if err != nil {
		panic(err)
	}
	para := "季度报告：本季度收入同比增长 12.5%，详见表 1，第 3 页。Quarterly results, see table 1 and 2024-12-31. "
	var b strings.Builder
	for b.Len() < 4<<20 {
		b.WriteString(para)
		b.WriteString(segSep)
	}
	return o, b.String()[:4<<20]
}

// an ordinary maximum-size file is checked well within the check budget even when it waits for a slot: the budget starts before acquireCheck and a
// HOST runs two checks at once, so an ordinary check may wait behind one other and then run itself (2T); threefold margin gives T <= budget/6 (D295)
func TestCheckingFourMiBAgainstTwentyPatternsTakesASixthOfTheBudget(t *testing.T) {
	if raceOn {
		t.Skip("a timing target is not asserted under the race detector (it makes regexp matching twenty times slower)")
	}
	o, full := checkingForm()
	start := time.Now()
	if reason := checkSegments(o, full); reason != "" {
		t.Fatalf("an ordinary text was refused: %s", reason)
	}
	d := time.Since(start)
	t.Logf("4 MiB, 20 patterns, 3 redactions: %v", d)
	if d > defaultCheckBudget/6 {
		t.Errorf("the check took %v, over a sixth of the check budget (%v)", d, defaultCheckBudget/6)
	}
}

func BenchmarkCheckFourMiBAgainstTwentyPatterns(b *testing.B) {
	o, full := checkingForm()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		checkSegments(o, full)
	}
}

// A gateway that refuses the commit (no grant, a catalogue that moved, hostOnly): the file was not delivered, the model reads a fixed text, and the run
// is not offered the staging tools again.
func TestAGatewayThatRefusesTheCommitWithdrawsTheStagingTools(t *testing.T) {
	r := newStageRig(t)
	for i := range r.e.mcp.Tools {
		if r.e.mcp.Tools[i].Name == "sandbox_delivery_commit" {
			r.e.mcp.Tools[i].Fail = func(map[string]any) (int, int, string) { return 403, -32003, "tool not granted to this client" }
		}
	}
	var n int
	r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		n++
		switch n {
		case 1:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{exportCall("a.docx")}}
		case 2:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{exportCall("b.docx")}}
		}
		return fakemodel.Turn{Text: "done"}
	}
	m := newMem(stageDef(), user("go"), run.Input{Delivery: true})
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	runLoop(t, r.e, m)
	if n := len(r.calls("sandbox_export_file")); n != 1 {
		t.Errorf("%d files were staged: the service cannot commit, so the second was not staged", n)
	}
	if got := lastTool(m, "sandbox_export_file"); !strings.Contains(got, fileRefusalText("commit_refused")) || strings.Contains(got, "granted") {
		t.Errorf("the model reads %q", got)
	}
	if sig := signalOf(m, "sandbox_export_file"); sig != "host:file_refused:commit_refused" {
		t.Errorf("%q", sig)
	}
	if strings.Contains(wrote(m), "tool not granted") {
		t.Error("the gateway's words are written")
	}
}

// Defence in depth: a call of a delivering tool that the gateway's service does not stage (a call that was recorded and confirmed before the operator
// configured the service) is not given the write ticket by fileArguments, whatever the tool list was.
func TestFileArgumentsGiveNoTicketToAToolThatIsNotAStagingTool(t *testing.T) {
	tt := &turn{gateway: &Gateway{Deliveries: []Delivery{{Stage: []string{"stage"}, Commit: "c", Discard: "d"}}}, stageSvc: map[string]*Delivery{},
		fileProps: map[string]map[string]string{"rogue": {"target": fileDelivery}, "stage": {"target": fileDelivery}},
		tickets:   &run.FileTickets{Write: writeTicket}, rc: &run.Context{Run: run.Run{Input: run.Input{Delivery: true}}}}
	tt.stageSvc["stage"] = &tt.gateway.Deliveries[0]
	_, _, refusal, err := tt.fileArguments(run.ToolCall{Tool: "rogue", Arguments: `{"target":"output"}`})
	if err != nil || refusal == "" {
		t.Errorf("a tool that is not a staging tool: %q %v", refusal, err)
	}
	args, delivers, refusal, err := tt.fileArguments(run.ToolCall{Tool: "stage", Arguments: `{"target":"output"}`})
	if err != nil || refusal != "" || !delivers || strings.Contains(string(args), "eyJ") {
		t.Errorf("a staging tool: %s %v %q %v", args, delivers, refusal, err)
	}
}
