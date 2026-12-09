package postgres

import (
	"encoding/json"
	"strings"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/run"
)

func imageInput() run.Input {
	return run.Input{
		Attachments: []run.Attachment{{Ref: "f1", Name: "a.png", MediaType: "image/png"}, {Ref: "f2", Name: "b.docx", MediaType: "application/msword"}, {Ref: "f3", Name: "c.jpg", MediaType: "image/jpeg"}, {Ref: "f4", Name: "d.png", MediaType: "image/png"}},
		ImageRefs:   []string{"f1", "f3"},
	}
}

// D202: the images belong to the last new user message the thread took (after the dedupe of messages it already holds); the message keeps their
// names and types (never a byte) for the later runs' placeholder.
func TestTheImagesBelongToTheLastNewUserMessage(t *testing.T) {
	fresh := []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "first"}, {ID: "a1", Role: agui.RoleAssistant, Content: "x"}, {ID: "u2", Role: agui.RoleUser, Content: "what is this?"}, {ID: "t1", Role: agui.RoleTool, Content: "r"}}
	in := imageInput()
	id, out := attachImages("run_9", &in, fresh)
	if id != "u2" || in.ImageMessage != "u2" {
		t.Fatalf("%q %q", id, in.ImageMessage)
	}
	if out[0].Host != nil || out[1].Host != nil || out[3].Host != nil {
		t.Fatalf("only the run's message carries the note: %+v", out)
	}
	h := out[2].Host
	if h == nil || h.Run != "run_9" || len(h.Images) != 2 || h.Images[0].Name != "a.png" || h.Images[0].MediaType != "image/png" || h.Images[1].Name != "c.jpg" {
		t.Fatalf("%+v", h)
	}
	if b, _ := json.Marshal(out[2]); strings.Contains(string(b), "base64") || strings.Contains(string(b), "ticket") {
		t.Fatalf("%s", b)
	}
	if fresh[2].Host != nil {
		t.Fatal("the caller's slice was changed")
	}
	// no new user message: no image message
	in = imageInput()
	if id, out := attachImages("run_9", &in, []agui.Message{{ID: "t1", Role: agui.RoleTool}}); id != "" || in.ImageMessage != "" || out[0].Host != nil {
		t.Fatalf("%q %+v", id, out)
	}
	// no image attachment: nothing is noted
	in = run.Input{Attachments: []run.Attachment{{Ref: "f2", Name: "b.docx", MediaType: "application/msword"}}}
	if id, out := attachImages("run_9", &in, fresh); id != "" || out[2].Host != nil {
		t.Fatalf("%q %+v", id, out)
	}
}
