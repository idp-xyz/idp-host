package harness

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/api"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
)

// D226: whenever the run has attachments the model is told, whether or not a tool can take them.

func docs() []run.Attachment {
	return []run.Attachment{
		{Ref: "f1", Name: "报价单 \"v2\".docx", MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Size: 48213, SHA256: strings.Repeat("3b", 32)},
		{Ref: "f2", Name: "年报.pdf", MediaType: "application/pdf", Size: 2 << 20, SHA256: strings.Repeat("4c", 32)},
	}
}

// attRig is a run of a model (the recorder) with these attachments, no images, and the given tools of the gateway.
func attRig(t *testing.T, atts []run.Attachment, tools ...fakemcp.Tool) *rig {
	t.Helper()
	r := newRig(t)
	in := run.Input{Attachments: atts}
	r.m.rc.Run.Input = in
	r.m.fileTickets = &run.FileTickets{Read: []string{"eyJ.read.ticket1", "eyJ.read.ticket2"}, Write: "eyJ.write.ticket", View: []string{"eyJ.view.ticket1", ""}}
	d := visionDef()
	if len(tools) > 0 {
		r.e.mcp.Tools = append(r.e.mcp.Tools, tools...)
		names := []string{}
		for _, tl := range tools {
			names = append(names, tl.Name)
		}
		d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: names}
	}
	r.m.rc.Release.Definition = d
	return r
}

func fileTool(name string) fakemcp.Tool {
	return fakemcp.Tool{Name: name, InputSchema: `{"type":"object","properties":{"source":{"type":"string","format":"idp-attachment"}}}`, Handle: func(map[string]any) (string, bool) { return "ok", false }}
}

func plainTool(name string) fakemcp.Tool {
	return fakemcp.Tool{Name: name, InputSchema: `{"type":"object","properties":{"a":{"type":"number"}}}`, Handle: func(map[string]any) (string, bool) { return "ok", false }}
}

func TestAToolLessAgentIsToldAboutItsAttachments(t *testing.T) {
	for name, tools := range map[string][]fakemcp.Tool{"no tools at all": nil, "tools, none of which takes a file": {plainTool("sum2")}} {
		r := attRig(t, docs(), tools...)
		r.run()
		notes := devNotes(r.rec.requests()[0])
		for _, want := range []string{
			"The user attached these files to this request:",
			`attachment:1  "报价单 \"v2\".docx"  application/vnd.openxmlformats-officedocument.wordprocessingml.document  47 KB: no tool available to you can open it`,
			`attachment:2  "年报.pdf"  application/pdf  2.0 MB: no tool available to you can open it`,
			"Tell the user plainly which attachments you cannot open here, and do not guess or describe their contents.",
		} {
			if !strings.Contains(notes, want) {
				t.Errorf("%s: the note lacks %q:\n%s", name, want, notes)
			}
		}
		if strings.Contains(notes, "open it with") || strings.Contains(notes, "A tool that takes a file") {
			t.Errorf("%s: it names a tool that does not exist:\n%s", name, notes)
		}
	}
	// no attachments: no note, as before
	r := attRig(t, nil)
	r.run()
	if strings.Contains(devNotes(r.rec.requests()[0]), "attached") {
		t.Fatal("a note about attachments the run does not have")
	}
}

func TestEachAttachmentLineSaysWhichToolsCanOpenIt(t *testing.T) {
	var tools []fakemcp.Tool
	for _, n := range []string{"t_g", "t_a", "t_f", "t_b", "t_e", "t_c", "t_d"} {
		tools = append(tools, fileTool(n))
	}
	tools = append(tools, plainTool("sum2"))
	r := attRig(t, docs(), tools...)
	r.run()
	notes := devNotes(r.rec.requests()[0])
	if strings.Count(notes, ": open it with t_a, t_b, t_c, t_d, t_e\n")+strings.Count(notes, ": open it with t_a, t_b, t_c, t_d, t_e") < 2 {
		t.Fatalf("sorted and at most five:\n%s", notes)
	}
	if strings.Contains(notes, "t_f") || strings.Contains(notes, "t_g") || strings.Contains(notes, "sum2") || strings.Contains(notes, "no tool available") {
		t.Fatalf("%s", notes)
	}
	if !strings.Contains(notes, "A tool that takes a file accepts the reference on the left") {
		t.Fatalf("the usual header is gone:\n%s", notes)
	}
	// a tool the run withdrew is not offered as a way to open it
	r = attRig(t, docs(), fileTool("t_a"), fileTool("t_b"))
	r.run()
	if !strings.Contains(devNotes(r.rec.requests()[0]), ": open it with t_a, t_b") {
		t.Fatalf("%s", devNotes(r.rec.requests()[0]))
	}
}

// The HOST knows which tools take a file reference and nothing about which type each takes: that is the skills' to say.
func TestTheNoteNeverInventsATypeToToolMapping(t *testing.T) {
	r := attRig(t, docs(), fileTool("pdf_text"), fileTool("office_edit"))
	r.run()
	var lists []string
	for _, line := range strings.Split(devNotes(r.rec.requests()[0]), "\n") {
		if strings.HasPrefix(line, "attachment:") {
			_, after, _ := strings.Cut(line, ": open it with ")
			lists = append(lists, after)
		}
	}
	if len(lists) != 2 || lists[0] != lists[1] || lists[0] != "office_edit, pdf_text" {
		t.Fatalf("a PDF and a DOCX must get the same list: %q", lists)
	}
}

func TestAShownImageIsNotCalledUnopenable(t *testing.T) {
	// a vision primary and no tool: the line says it is shown, and nothing is unopenable
	r := newRig(t, twoPics()...)
	r.run()
	notes := devNotes(r.rec.requests()[0])
	if strings.Count(notes, "(shown to you as an image)") != 2 || !strings.Contains(notes, "no tool available to you can open it (shown to you as an image)") {
		t.Fatalf("%s", notes)
	}
	if strings.Contains(notes, "Tell the user plainly which attachments you cannot open") {
		t.Fatalf("every attachment is shown: nothing to say they cannot be opened:\n%s", notes)
	}
	if got := r.customs(agui.CustomAttachmentsUnopenable); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	// a fallback that cannot see: not every candidate sees it, so the files line does not say shown (the image note says it per candidate); the primary
	// shows it, so nothing is unopenable
	r = newRig(t, twoPics()...)
	d := visionDef()
	d.Model.Fallbacks = []agent.ModelRef{{Provider: "rec", Model: "m-text"}}
	r.m.rc.Release.Definition = d
	r.run()
	req := r.rec.requests()[0]
	if strings.Contains(devNotes(req), "(shown to you as an image)") {
		t.Fatalf("not every candidate sees it:\n%s", devNotes(req))
	}
	if !strings.Contains(devNotes(req), "no tool available to you can open it") || len(req.Images["u1"]) != 2 {
		t.Fatalf("%s", devNotes(req))
	}
	if got := r.customs(agui.CustomAttachmentsUnopenable); len(got) != 0 {
		t.Fatalf("the primary candidate is shown them: %v", got)
	}
	// an image that was refused (too large) is not shown, so it is not said to be, and it is unopenable
	r = newRig(t, pic{name: "big.png", mediaType: "image/png", data: testPNG(10, 10), size: 6 << 20}, pic{name: "ok.png", mediaType: "image/png", data: testPNG(11, 10)})
	r.run()
	notes = devNotes(r.rec.requests()[0])
	if strings.Count(notes, "(shown to you as an image)") != 1 || !strings.Contains(notes, "Tell the user plainly which attachments you cannot open here") {
		t.Fatalf("%s", notes)
	}
	if got := r.customs(agui.CustomAttachmentsUnopenable); len(got) != 1 || fmt.Sprint(got[0]["refs"]) != "[attachment:1]" {
		t.Fatalf("%v", got)
	}
	// a primary that cannot see: the images are unopenable
	r = newRig(t, twoPics()...)
	r.e.h.ModelImages = nil
	r.run()
	got := r.customs(agui.CustomAttachmentsUnopenable)
	if len(got) != 1 || fmt.Sprint(got[0]["refs"]) != "[attachment:1 attachment:2]" || got[0]["count"] != 2 {
		t.Fatalf("%v", got)
	}
}

func TestTheUnopenableEventIsEmittedOncePerRun(t *testing.T) {
	// three steps, each with a tool call: the event is written once, with the first assistant message
	r := attRig(t, docs(), plainTool("sum"))
	n := 0
	r.rec.reply = func(int, model.Request) (*model.Response, error) {
		n++
		if n < 4 {
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = sumCalls(n, 1)
			return resp, nil
		}
		return answer("done"), nil
	}
	r.run()
	got := r.customs(agui.CustomAttachmentsUnopenable)
	if len(got) != 1 || fmt.Sprint(got[0]["refs"]) != "[attachment:1 attachment:2]" || got[0]["count"] != 2 || len(got[0]) != 2 {
		t.Fatalf("%v", got)
	}
	marked := 0
	for _, m := range r.m.rc.Messages {
		if m.Role == agui.RoleAssistant && m.Host != nil && m.Host.Unopenable && m.Host.Run == "run_1" {
			marked++
		}
	}
	if marked != 1 {
		t.Fatalf("%d assistant messages carry the mark", marked)
	}
	// a worker that takes the run again, when the thread already holds the mark: the event is not written again
	r2 := attRig(t, docs(), plainTool("sum"))
	r2.m.rc.Messages = append(r2.m.rc.Messages, agui.Message{ID: "a0", Role: agui.RoleAssistant, Content: "working", Host: &agui.HostMeta{Run: "run_1", Unopenable: true}})
	r2.m.rc.Run.StepCount = 1
	r2.run()
	if got := r2.customs(agui.CustomAttachmentsUnopenable); len(got) != 0 {
		t.Fatalf("written again after a reclaim: %v", got)
	}
	// the mark of another run does not count
	r3 := attRig(t, docs(), plainTool("sum"))
	r3.m.rc.Messages = append(r3.m.rc.Messages, agui.Message{ID: "a0", Role: agui.RoleAssistant, Content: "earlier", Host: &agui.HostMeta{Run: "run_0", Unopenable: true}})
	r3.run()
	if got := r3.customs(agui.CustomAttachmentsUnopenable); len(got) != 1 {
		t.Fatalf("%v", got)
	}
	// when a tool takes a file there is nothing to say
	r4 := attRig(t, docs(), fileTool("t_a"))
	r4.run()
	if got := r4.customs(agui.CustomAttachmentsUnopenable); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

func TestWithheldAttachmentsStayInTheirOwnNote(t *testing.T) {
	r := attRig(t, docs()[:1])
	secret := run.Attachment{Ref: "f9", Name: "并购方案.xlsx", MediaType: "application/vnd.ms-excel", Size: 1, Sensitivity: "confidential"}
	r.m.rc.Run.Input.Context = []agui.Context{{Description: api.ContextAttachmentsWithheld, Value: "The user attached files that were NOT given to you: \"并购方案.xlsx\" (confidential)"}}
	_ = secret
	r.run()
	notes := devNotes(r.rec.requests()[0])
	if strings.Count(notes, "并购方案.xlsx") != 1 || !strings.Contains(notes, api.ContextAttachmentsWithheld) {
		t.Fatalf("the withheld file is named once, in its own note:\n%s", notes)
	}
	files := notes[strings.Index(notes, "The user attached these files"):]
	if strings.Contains(files, "并购方案") || strings.Count(files, "attachment:") != 1 {
		t.Fatalf("%s", files)
	}
	// only withheld files: the run has no attachments, and says nothing of them but the withheld note
	r = attRig(t, nil)
	r.m.rc.Run.Input.Context = []agui.Context{{Description: api.ContextAttachmentsWithheld, Value: "withheld note"}}
	r.run()
	if n := devNotes(r.rec.requests()[0]); strings.Contains(n, "The user attached these files") || !strings.Contains(n, "withheld note") || len(r.customs(agui.CustomAttachmentsUnopenable)) != 0 {
		t.Fatalf("%s", n)
	}
}

func TestTheFilesNoteCarriesNoTicket(t *testing.T) {
	for name, tools := range map[string][]fakemcp.Tool{"no tool": nil, "a tool": {fileTool("t_a")}} {
		r := attRig(t, docs(), tools...)
		r.m.rc.Run.Input.Delivery = true
		r.run()
		seen := devNotes(r.rec.requests()[0])
		for _, q := range r.rec.requests() {
			for _, m := range q.Messages {
				seen += m.Content
			}
		}
		for _, ev := range r.customs(agui.CustomAttachmentsUnopenable) {
			seen += fmt.Sprint(ev)
		}
		if strings.Contains(seen, "eyJ") || strings.Contains(seen, "ticket") && !strings.Contains(seen, "A tool that takes") {
			t.Errorf("%s: a ticket reached the model or the event:\n%s", name, seen)
		}
	}
	// delivery stays as it was: said only when a tool delivers
	r := attRig(t, docs(), fakemcp.Tool{Name: "t_out", InputSchema: `{"type":"object","properties":{"target":{"type":"string","format":"idp-delivery"}}}`, Handle: func(map[string]any) (string, bool) { return "ok", false }})
	r.m.rc.Run.Input.Delivery = true
	r.run()
	n := devNotes(r.rec.requests()[0])
	if !strings.Contains(n, "To give the user a file, deliver it with target output") || !strings.Contains(n, "no tool available to you can open it") {
		t.Fatalf("%s", n)
	}
	_ = context.Background
}

func TestAWithdrawnToolIsNotOfferedAsAWayToOpenAFile(t *testing.T) {
	tt := &turn{lg: newLoopGuard(), fileProps: map[string]map[string]string{"t_a": {"source": fileAttachment}, "t_b": {"source": fileAttachment}, "t_out": {"target": fileDelivery}}}
	tt.tools = []model.ToolSpec{{Name: "t_b"}, {Name: "t_a"}, {Name: "t_out"}, {Name: "sum"}}
	if got := strings.Join(tt.fileOpeners(), ","); got != "t_a,t_b" {
		t.Fatalf("%s", got)
	}
	tt.lg.withdrawn["t_a"] = true
	if got := strings.Join(tt.fileOpeners(), ","); got != "t_b" {
		t.Fatalf("%s", got)
	}
	tt.lg.withdrawn["t_b"] = true
	if got := tt.fileOpeners(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}
