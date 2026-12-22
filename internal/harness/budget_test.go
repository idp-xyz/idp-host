package harness

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

func TestBudgetIsToldAndNotStored(t *testing.T) {
	e := setup(t)
	m := newMem(def(), user("hello"), run.Input{})
	e.h.Store = m
	if err := e.h.Run(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	var seen string
	for _, msg := range e.model.Last() {
		seen += msg.Content
	}
	if !strings.Contains(seen, "Budget: this is step 1 of 10. 9 steps after this one.") || !strings.Contains(seen, "The run ends at") {
		t.Fatalf("the model was not told the budget:\n%s", seen)
	}
	for _, msg := range m.rc.Messages {
		if strings.Contains(msg.Content, "Budget:") {
			t.Fatalf("the budget note was stored on the thread: %+v", msg)
		}
	}
}

func TestLastStepsOfferOnlyDelivery(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	var offered []string
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		offered = append(offered, strings.Join(tools, ","))
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"w","language":"office","code":"true"}`}}}
	}
	stageRigOn(t, e) // D288: only a gateway with a delivery service offers a tool that delivers
	d := filesDef()
	d.Limits.MaxSteps = 4
	d.Tools.Allow = []string{"sandbox_run", "sandbox_export_file"}
	m := newMem(d, user("keep going"), filesInput())
	m.fileTickets = &run.FileTickets{Read: []string{readTicket}, Write: writeTicket}
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailStepLimit || m.status != run.StatusFailed {
		t.Fatalf("%v %s", err, m.status)
	}
	var notes []string
	for _, req := range e.model.History() {
		note := ""
		for _, msg := range req {
			if strings.HasPrefix(msg.Content, "Budget:") {
				note = msg.Content
			}
		}
		notes = append(notes, note)
	}
	if len(offered) != 4 || !strings.Contains(offered[0], "sandbox_run") || offered[0] == "sandbox_export_file" {
		t.Fatalf("early tools %q", offered)
	}
	if offered[2] != "sandbox_export_file" || offered[3] != "sandbox_export_file" {
		t.Fatalf("wrap-up tools %q", offered)
	}
	if !strings.Contains(notes[0], "step 1 of 4") || strings.Contains(notes[0], "Wrap-up") {
		t.Fatalf("first note %q", notes[0])
	}
	if !strings.Contains(notes[3], "This is the last step.") || !strings.Contains(notes[3], "Wrap-up:") {
		t.Fatalf("last note %q", notes[3])
	}
	runs := 0
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_run" {
			runs++
		}
		if c.Name == "sandbox_export_file" || c.Name == "sandbox_list_files" {
			t.Fatalf("salvage ran without a workspace: %s", c.Name)
		}
	}
	if runs != 2 {
		t.Fatalf("sandbox_run calls %d, want 2", runs)
	}
	denied := false
	for _, msg := range m.rc.Messages {
		if msg.Role == agui.RoleTool && strings.Contains(msg.Error, "only file delivery is available") {
			denied = true
		}
	}
	if !denied {
		t.Fatal("a wrap-up call was not refused")
	}
	if !strings.Contains(runError(m), "the run reached its limit of 4 steps") || strings.Contains(runError(m), "validated") {
		t.Fatalf("failure %q", runError(m))
	}
}

func TestStepLimitDeliversTheValidatedFile(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
		Handle: func(map[string]any) (string, bool) { return "4 files", false },
		Structured: func(map[string]any) any {
			return map[string]any{"files": []map[string]any{
				{"path": "in.xlsx", "size": 100},
				{"path": "out/报价.xlsx", "size": 2000},
				{"path": "notes.txt", "size": 10},
				{"path": "out/broken.xlsx", "size": 3000},
				{"path": "empty.xlsx", "size": 0},
			}}
		},
	})
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name != "sandbox_run" {
			continue
		}
		e.mcp.Tools[i].Handle = func(a map[string]any) (string, bool) {
			code, _ := a["code"].(string)
			if strings.Contains(code, "broken") {
				return "exit code 1\n--- stdout ---\ninvalid", false
			}
			return "exit code 0\n--- stdout ---\nvalid", false
		}
		e.mcp.Tools[i].Structured = func(a map[string]any) any {
			code, _ := a["code"].(string)
			exit := 0
			if strings.Contains(code, "broken") {
				exit = 1
			}
			return map[string]any{"exitCode": exit}
		}
	}
	wsRe := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		for _, msg := range msgs {
			if msg.Role == "tool" {
				if w := wsRe.FindStringSubmatch(msg.Content); w != nil {
					return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_import_file", Args: `{"workspaceId":"` + w[1] + `","source":"attachment:1","path":"in.xlsx"}`}}}
				}
			}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
	}
	stageRigOn(t, e) // D288: only a gateway with a delivery service offers a tool that delivers
	d := filesDef()
	d.Limits.MaxSteps = 2
	d.Tools.Allow = []string{"sandbox_create", "sandbox_import_file", "sandbox_run", "sandbox_list_files", "sandbox_export_file"}
	m := newMem(d, user("rebuild the price list"), filesInput())
	m.fileTickets = &run.FileTickets{Read: []string{readTicket}, Write: writeTicket}
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailStepLimit {
		t.Fatalf("%v", err)
	}
	if runError(m) != "the run reached its limit of 2 steps; 1 file was delivered from the workspace as it stood" {
		t.Fatalf("failure %q", runError(m))
	}
	var exported []string
	var validated []string
	for _, c := range e.mcp.Calls() {
		switch c.Name {
		case "sandbox_export_file":
			if c.Args["target"] != "output" { // D268, D288: a staging tool is given no ticket
				t.Fatalf("the export was given %v, not output", c.Args["target"])
			}
			exported = append(exported, c.Args["path"].(string))
			if c.Args["name"] != "报价.xlsx" {
				t.Fatalf("name %v", c.Args["name"])
			}
		case "sandbox_run":
			code, _ := c.Args["code"].(string)
			if !strings.HasPrefix(code, "officecli validate ") || c.Args["language"] != "office" {
				t.Fatalf("validate call %v", c.Args)
			}
			validated = append(validated, code)
		}
	}
	if strings.Join(exported, ",") != "out/报价.xlsx" {
		t.Fatalf("exported %v", exported)
	}
	assertCommitsCarryTheTicket(t, e, 1)
	if len(validated) != 2 || !strings.Contains(validated[0], "broken.xlsx") || !strings.Contains(validated[1], "报价.xlsx") {
		t.Fatalf("validated %v", validated)
	}
	for _, c := range m.calls {
		if strings.Contains(c.Arguments, "eyJ") || strings.Contains(c.Arguments, writeTicket) {
			t.Fatalf("a ticket was recorded: %s", c.Arguments)
		}
		if c.Tool == "sandbox_export_file" && !strings.Contains(c.Arguments, `"target":"output"`) {
			t.Fatalf("the record lost output: %s", c.Arguments)
		}
	}
	found := false
	for _, ev := range m.events {
		if ev.Type() == agui.EventCustom && ev["name"] == agui.CustomFileDelivered {
			v := ev["value"].(map[string]any)
			if v["name"] != "报价.xlsx" || v["ref"] != "file-out-1" {
				t.Fatalf("%v", v)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("no file.delivered")
	}
}

func TestStepLimitSkipsAFileAlreadyDelivered(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
		Handle: func(map[string]any) (string, bool) { return "1 files", false },
		Structured: func(map[string]any) any {
			return map[string]any{"files": []map[string]any{{"path": "out.xlsx", "size": 20}}}
		},
	})
	wsRe := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		for _, msg := range msgs {
			if msg.Role == "tool" {
				if w := wsRe.FindStringSubmatch(msg.Content); w != nil {
					return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_export_file", Args: `{"workspaceId":"` + w[1] + `","path":"out.xlsx","target":"output","name":"out.xlsx"}`}}}
				}
			}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
	}
	stageRigOn(t, e) // D288: only a gateway with a delivery service offers a tool that delivers
	d := filesDef()
	d.Limits.MaxSteps = 2
	d.Tools.Allow = []string{"sandbox_create", "sandbox_list_files", "sandbox_run", "sandbox_export_file"}
	m := newMem(d, user("send it"), filesInput())
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailStepLimit {
		t.Fatalf("%v", err)
	}
	exports := 0
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_export_file" {
			exports++
		}
		if c.Name == "sandbox_run" {
			t.Fatal("validated a file the model had already delivered")
		}
	}
	if exports != 1 {
		t.Fatalf("exports %d", exports)
	}
	if runError(m) != "the run reached its limit of 2 steps" {
		t.Fatalf("failure %q", runError(m))
	}
}

// D42: at the step limit a PDF that opens is delivered like an office file that validates, and so is Markdown the
// model put under out/. A PDF that does not open, Markdown elsewhere (the model's notes) and the member's own file,
// however the model wrote its path when it imported it, stay where they are.
func TestStepLimitDeliversPDFAndMarkdownToo(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
		Handle: func(map[string]any) (string, bool) { return "7 files", false },
		Structured: func(map[string]any) any {
			return map[string]any{"files": []map[string]any{
				{"path": "in/来件.pdf", "size": 9000},
				{"path": "notes.md", "size": 300},
				{"path": "draft.pdf", "size": 4000},
				{"path": "bad.pdf", "size": 4000},
				{"path": "out/摘要.md", "size": 800},
				{"path": "out/报告.pdf", "size": 5000},
				{"path": "out/data.csv", "size": 50},
			}}
		},
	})
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name != "sandbox_run" {
			continue
		}
		e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "ran", false }
		e.mcp.Tools[i].Structured = func(a map[string]any) any {
			code, _ := a["code"].(string)
			exit := 0
			if strings.Contains(code, "bad.pdf") {
				exit = 1
			}
			return map[string]any{"exitCode": exit}
		}
	}
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name == "sandbox_export_file" { // the fixture's reference is the same for every file
			e.mcp.Tools[i].Structured = func(a map[string]any) any {
				return map[string]any{"deliveredFile": map[string]any{"ref": "file-" + a["name"].(string), "name": a["name"], "mediaType": "application/pdf", "size": 1, "sha256": strings.Repeat("ab", 32)}}
			}
		}
	}
	wsRe := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		for _, msg := range msgs {
			if msg.Role == "tool" {
				if w := wsRe.FindStringSubmatch(msg.Content); w != nil {
					return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_import_file", Args: `{"workspaceId":"` + w[1] + `","source":"attachment:1","path":"./in/来件.pdf"}`}}}
				}
			}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
	}
	stageRigOn(t, e) // D288: only a gateway with a delivery service offers a tool that delivers
	d := filesDef()
	d.Limits.MaxSteps = 2
	d.Tools.Allow = []string{"sandbox_create", "sandbox_import_file", "sandbox_run", "sandbox_list_files", "sandbox_export_file"}
	m := newMem(d, user("summarize the PDF and give me a report"), filesInput())
	m.fileTickets = &run.FileTickets{Read: []string{readTicket}, Write: writeTicket}
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailStepLimit {
		t.Fatalf("%v", err)
	}
	if runError(m) != "the run reached its limit of 2 steps; 3 files were delivered from the workspace as they stood" {
		t.Fatalf("failure %q", runError(m))
	}
	var exported, checks []string
	for _, c := range e.mcp.Calls() {
		switch c.Name {
		case "sandbox_export_file":
			if c.Args["target"] != "output" { // D268, D288: a staging tool is given no ticket
				t.Fatalf("the export was given %v, not output", c.Args["target"])
			}
			exported = append(exported, c.Args["path"].(string)+" as "+c.Args["name"].(string))
		case "sandbox_run":
			if c.Args["language"] != "office" {
				t.Fatalf("check call %v", c.Args)
			}
			checks = append(checks, c.Args["code"].(string))
		}
	}
	assertCommitsCarryTheTicket(t, e, 3)
	// what is under out/ comes first; Markdown is not run through a check
	if got := strings.Join(exported, ", "); got != "out/报告.pdf as 报告.pdf, out/摘要.md as 摘要.md, draft.pdf as draft.pdf" {
		t.Fatalf("exported %s", got)
	}
	if got := strings.Join(checks, "; "); got != "pdftext --check 'out/报告.pdf'; pdftext --check 'bad.pdf'; pdftext --check 'draft.pdf'" {
		t.Fatalf("checks %s", got)
	}
	delivered := 0
	for _, ev := range m.events {
		if ev.Type() == agui.EventCustom && ev["name"] == agui.CustomFileDelivered {
			delivered++
		}
	}
	if delivered != 3 {
		t.Fatalf("%d file.delivered events", delivered)
	}
}

func TestStepLimitWithoutDeliveryDoesNotTouchTheWorkspace(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object"}`,
		Handle: func(map[string]any) (string, bool) { return "1 files", false },
	})
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
	}
	d := filesDef()
	d.Limits.MaxSteps = 1
	m := newMem(d, user("loop"), run.Input{}) // delivery not asked for
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailStepLimit {
		t.Fatalf("%v", err)
	}
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_list_files" || c.Name == "sandbox_export_file" {
			t.Fatalf("salvage ran: %s", c.Name)
		}
	}
}

func TestSalvageKeepsTheWorkspaceThatRan(t *testing.T) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
		Handle: func(map[string]any) (string, bool) { return "1 files", false },
		Structured: func(a map[string]any) any {
			if a["workspaceId"] == "dead" {
				return map[string]any{"files": []any{}}
			}
			return map[string]any{"files": []map[string]any{{"path": "out.xlsx", "size": 10}}}
		},
	})
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name != "sandbox_run" {
			continue
		}
		e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "exit code 0", false }
		e.mcp.Tools[i].Structured = func(map[string]any) any { return map[string]any{"exitCode": 0} }
	}
	wsRe := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		real := ""
		for _, msg := range msgs {
			if msg.Role != "tool" {
				continue
			}
			if w := wsRe.FindStringSubmatch(msg.Content); w != nil {
				real = w[1]
			}
		}
		if len(tools) == 1 && strings.Contains(tools[0], "sandbox_export_file") {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"dead","language":"office","code":"true"}`}}}
		}
		if real == "" {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"` + real + `","language":"office","code":"true"}`}}}
	}
	stageRigOn(t, e) // D288: only a gateway with a delivery service offers a tool that delivers
	d := filesDef()
	d.Limits.MaxSteps = 4
	d.Tools.Allow = []string{"sandbox_create", "sandbox_run", "sandbox_list_files", "sandbox_export_file"}
	m := newMem(d, user("make the workbook"), filesInput())
	m.fileTickets = &run.FileTickets{Write: writeTicket}
	e.h.Store = m
	err := e.h.Run(context.Background(), claim)
	var f *run.Failure
	if !errorsAs(err, &f) || f.Code != run.FailStepLimit || !strings.Contains(runError(m), "1 file was delivered") {
		t.Fatalf("%v %q", err, runError(m))
	}
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_list_files" && (c.Args["workspaceId"] == "dead" || len(c.Args["workspaceId"].(string)) != 32) {
			t.Fatalf("listed the refused call's workspace: %v", c.Args["workspaceId"])
		}
	}
	// D41 salvage (review of 306b629): what it called is on the thread as an assistant message with its tool call and the answer, or not at all; a tool
	// message with no call before it makes the next request of the thread a 400 at an OpenAI-compatible API, and the double refuses it like they do
	seen := map[string]bool{}
	salvaged := 0
	for _, msg := range m.rc.Messages {
		for _, c := range msg.ToolCalls {
			seen[c.ID] = true
			if c.Function.Name == "sandbox_list_files" { // (only the salvage lists the files)
				salvaged++
			}
		}
		if msg.Role == agui.RoleTool && !seen[msg.ToolCallID] {
			t.Errorf("a tool message with no tool call before it: %+v", msg)
		}
	}
	if salvaged == 0 {
		t.Error("the salvage left no call on the thread")
	}
	next := newMem(def(), append(append([]agui.Message(nil), m.rc.Messages...), agui.Message{ID: "u-next", Role: agui.RoleUser, Content: "and now?"}), run.Input{})
	e.h.Store = next
	e.model.Script = fakemodel.DefaultScript
	if err := e.h.Run(context.Background(), claim); err != nil || next.status != run.StatusCompleted {
		t.Errorf("the run after a salvage: %v %s %s", err, next.status, next.failMessage)
	}
}

func runError(m *memStore) string {
	ev := m.events[len(m.events)-1]
	return ev["message"].(string)
}

func errorsAs(err error, f **run.Failure) bool {
	if err == nil {
		return false
	}
	ff, ok := err.(*run.Failure)
	if !ok {
		return false
	}
	*f = ff
	return true
}

// Review of 6804684: the ids of a salvage are the run's own. Two salvages on one thread (two runs that ended at the step limit with a file in the
// workspace) used `salvage_1` twice, and the table's UNIQUE (thread, id) made the second run abort with the thread left with a call nobody answered.
// D323: nor may a run that is claimed again while it salvages use the ids of its first claim.
func TestTwoSalvagesOnOneThreadAndThenAPlainRunAllSucceed(t *testing.T) {
	t.Run("of two runs", func(t *testing.T) { twoSalvages(t, "run_1", "run_2") })
	t.Run("of two claims of one run", func(t *testing.T) { twoSalvages(t, "run_1", "run_1") })
}

func twoSalvages(t *testing.T, runs ...string) {
	e := setup(t)
	sandboxTools(e.mcp)
	e.mcp.Tools = append(e.mcp.Tools, fakemcp.Tool{
		Name: "sandbox_list_files", InputSchema: `{"type":"object","properties":{"workspaceId":{"type":"string"}}}`,
		Handle: func(map[string]any) (string, bool) { return "1 files", false },
		Structured: func(map[string]any) any {
			return map[string]any{"files": []map[string]any{{"path": "out.xlsx", "size": 10}}}
		},
	})
	for i := range e.mcp.Tools {
		if e.mcp.Tools[i].Name == "sandbox_run" {
			e.mcp.Tools[i].Handle = func(map[string]any) (string, bool) { return "exit code 0", false }
			e.mcp.Tools[i].Structured = func(map[string]any) any { return map[string]any{"exitCode": 0} }
		}
	}
	wsRe := regexp.MustCompile(`workspace ([0-9a-f]{32}) created`)
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if len(tools) == 1 && strings.Contains(tools[0], "sandbox_export_file") {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"dead","language":"office","code":"true"}`}}}
		}
		if len(tools) == 0 {
			return fakemodel.Turn{Text: "ok"}
		}
		real := ""
		for _, msg := range msgs {
			if w := wsRe.FindStringSubmatch(msg.Content); msg.Role == "tool" && w != nil {
				real = w[1]
			}
		}
		if real == "" {
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_create", Args: `{}`}}}
		}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: `{"workspaceId":"` + real + `","language":"office","code":"true"}`}}}
	}
	stageRigOn(t, e) // D288: only a gateway with a delivery service offers a tool that delivers
	d := filesDef()
	d.Limits.MaxSteps = 4
	d.Tools.Allow = []string{"sandbox_create", "sandbox_run", "sandbox_list_files", "sandbox_export_file"}
	thread := []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "make the workbook"}}
	for n := 1; n <= 2; n++ {
		m := newMem(d, thread, filesInput())
		m.rc.Run.ID = runs[n-1]
		m.fileTickets = &run.FileTickets{Write: writeTicket}
		e.h.Store = m
		err := e.h.Run(context.Background(), claim)
		var f *run.Failure
		// (the second run finds the file delivered by the first on the thread: it lists the workspace again, and delivers nothing more)
		if !errorsAs(err, &f) || f.Code != run.FailStepLimit || (n == 1 && !strings.Contains(m.failMessage, "1 file was delivered")) {
			t.Fatalf("salvage run %d: %v %q (status %s)", n, err, m.failMessage, m.status)
		}
		thread = append(append([]agui.Message(nil), m.rc.Messages...), agui.Message{ID: fmt.Sprintf("u%d", n+1), Role: agui.RoleUser, Content: "again"})
	}
	// a third run on the thread, plain: the thread holds no call nobody answered
	e.model.Script = fakemodel.DefaultScript
	d3 := def()
	d3.Tools = agent.ToolPolicy{Allow: []string{}}
	m3 := newMem(d3, thread, run.Input{})
	m3.rc.Run.ID = "run_3"
	e.h.Store = m3
	if err := e.h.Run(context.Background(), claim); err != nil || m3.status != run.StatusCompleted {
		t.Fatalf("the run after two salvages: %v %s %s", err, m3.status, m3.failMessage)
	}
}

// assertCommitsCarryTheTicket checks that the files were committed: n commits, each with the run's write ticket, and no other call of the run has it.
func assertCommitsCarryTheTicket(t *testing.T, e *env, n int) {
	t.Helper()
	commits := 0
	for _, c := range e.mcp.Calls() {
		if c.Name == "sandbox_delivery_commit" {
			commits++
			if c.Args["target"] != writeTicket {
				t.Fatalf("a commit without the write ticket: %v", c.Args)
			}
		} else if strings.Contains(fmt.Sprint(c.Args), writeTicket) {
			t.Fatalf("%s was given the write ticket: %v", c.Name, c.Args)
		}
	}
	if commits != n {
		t.Fatalf("%d commits, want %d", commits, n)
	}
}
