package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/run"
)

// viewOf makes a ticket of the shape the Workspace signs (the signature is not read on this side).
func viewOf(ref, runID, level string) string {
	c := map[string]any{"tenant_id": "t1", "sub": "u", "kind": "view", "file": ref, "run": runID}
	if level != "" {
		c["sensitivity"] = level
	}
	b, _ := json.Marshal(c)
	return "eyJhbGciOiJFUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
}

// imageOpts builds options for images of the given levels, each with a view ticket that claims claimed[i] (as the Workspace signs it).
func imageOpts(t *testing.T, levels, claimed []string) run.Options {
	t.Helper()
	var items []any
	for i, level := range levels {
		ref := "file-" + string(rune('a'+i))
		m := map[string]any{"ref": ref, "name": ref + ".png", "mediaType": "image/png", "size": 10, "sha256": strings.Repeat("ab", 32),
			"ticket": "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJib2IifQ.c2ln", "viewTicket": viewOf(ref, "run_1", claimed[i])}
		if level != "" {
			m["sensitivity"] = level
		}
		items = append(items, m)
	}
	raw, _ := json.Marshal(map[string]any{run.OptAttachments: items})
	o, err := run.ParseOptions(raw)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// D202, attack 6: an image withheld from a run that may send content outside the enterprise loses its view ticket with the rest of its entry:
// nothing of it is sealed, and nothing of it is stored.
func TestAWithheldImageLosesItsViewTicketToo(t *testing.T) {
	p := FilePolicy{Local: map[string]bool{"onprem": true}, ExternalTools: map[string][]string{"edge": {"web__*"}},
		Release: tree{"d-ask": node("cloud", "edge", nil, 0), "d-web": node("onprem", "edge", []string{"web__search"}, 0)}.release}
	for name, doc := range map[string]*agent.Document{
		"an external fallback":                     docWith(agent.ModelProfile{Provider: "onprem", Fallbacks: []agent.ModelRef{{Provider: "cloud"}}}),
		"an external routing":                      docWith(agent.ModelProfile{Provider: "onprem", Routing: &agent.Routing{Candidates: []agent.Candidate{{Provider: "onprem"}, {Provider: "cloud"}}}}),
		"external tools":                           docWithTools("onprem", "edge", "web__web_search"),
		"a local sub-agent with an external model": node("onprem", "edge", []string{"echo"}, 0, "ask"),
		"a remote A2A agent":                       docWith(agent.ModelProfile{Provider: "onprem"}, agent.SubagentRef{Name: "partner", A2A: &agent.A2ARef{CardURL: "https://partner.example/card.json"}}),
	} {
		o := imageOpts(t, []string{"internal", "confidential", "restricted"}, []string{"", "", ""})
		kept, withheld, _ := p.screen("t1", p.outward(context.Background(), "t1", doc, nil), o.Attachments)
		if names(kept) != "file-a.png" || names(withheld) != "file-b.png,file-c.png" {
			t.Errorf("%s: kept %s, withheld %s", name, names(kept), names(withheld))
			continue
		}
		o.Attachments = kept
		tk := o.Tickets()
		sealed, _ := json.Marshal(tk)
		stored, _ := json.Marshal(o.StoredAttachments())
		for _, w := range withheld {
			if strings.Contains(string(sealed)+string(stored), w.ViewTicket) || strings.Contains(string(sealed)+string(stored), w.Ticket) && len(tk.Read) != 1 {
				t.Errorf("%s: a withheld image's ticket was kept: %s", name, sealed)
			}
		}
		if len(tk.View) != 1 || tk.View[0] != o.Attachments[0].ViewTicket || len(tk.Read) != 1 {
			t.Errorf("%s: the view tickets must line up with the attachments that are kept: %+v", name, tk)
		}
		if strings.Contains(string(stored), "eyJ") {
			t.Errorf("%s: %s", name, stored)
		}
	}
	// the control: a run that sends nothing outside keeps all three
	o := imageOpts(t, []string{"internal", "confidential", "restricted"}, []string{"", "", ""})
	if kept, withheld, _ := p.screen("t1", p.outward(context.Background(), "t1", docWith(agent.ModelProfile{Provider: "onprem"}), nil), o.Attachments); len(kept) != 3 || len(withheld) != 0 {
		t.Fatalf("%s | %s", names(kept), names(withheld))
	}
}

// D202, 15.7: the level the HOST screens is the higher of the descriptor's and the one the Workspace signed into the ticket.
func TestTheHigherSensitivityOfDescriptorAndTicketIsScreened(t *testing.T) {
	p := FilePolicy{Local: map[string]bool{"onprem": true}}
	cloud := docWith(agent.ModelProfile{Provider: "cloud"})
	// the descriptor says internal, the ticket says confidential: withheld from a run with an external model
	o := imageOpts(t, []string{"internal", "", "public"}, []string{"confidential", "restricted", "internal"})
	claimed, err := o.PeekViewTickets("t1", "run_1")
	if err != nil {
		t.Fatal(err)
	}
	o.RaiseSensitivity(claimed)
	kept, withheld, _ := p.screen("t1", p.outward(context.Background(), "t1", cloud, nil), o.Attachments)
	if names(kept) != "file-c.png" || names(withheld) != "file-a.png,file-b.png" {
		t.Fatalf("kept %s, withheld %s", names(kept), names(withheld))
	}
	// what is stored says the higher level, so the later screening (15.7) starts from it
	stored := o.StoredAttachments()
	if stored[0].Sensitivity != "confidential" || stored[1].Sensitivity != "restricted" || stored[2].Sensitivity != "internal" {
		t.Fatalf("%+v", stored)
	}
	// only the descriptor was looked at before: this is the control that fails without the rule
	plain := imageOpts(t, []string{"internal"}, []string{""})
	if kept, _, _ := p.screen("t1", p.outward(context.Background(), "t1", cloud, nil), plain.Attachments); len(kept) != 1 {
		t.Fatal("an internal image with no claim must stay")
	}
}

// D202, 15.7: a worker that fetches the images screens them again under the configuration of the moment; the model part and the sub-agents are
// the current ones, the tool part is what the run was created with (it cannot read the gateway's catalogue again).
func TestImagesAreRescreenedUnderTheCurrentConfig(t *testing.T) {
	atts := []run.Attachment{{Ref: "a", Sensitivity: "internal"}, {Ref: "b", Sensitivity: "confidential"}}
	doc := docWith(agent.ModelProfile{Provider: "onprem", Fallbacks: []agent.ModelRef{{Provider: "cloud"}}})
	created := run.Input{Attachments: atts}
	// created when "cloud" was the enterprise's own: nothing screened, both kept; now it is not
	was := FilePolicy{Local: map[string]bool{"onprem": true, "cloud": true}}
	if got := was.ScreenImages(context.Background(), "t1", doc, created); !got["a"] || !got["b"] {
		t.Fatalf("%v", got)
	}
	now := FilePolicy{Local: map[string]bool{"onprem": true}}
	if got := now.ScreenImages(context.Background(), "t1", doc, created); !got["a"] || got["b"] {
		t.Fatalf("a run that now has an external candidate must lose the confidential image: %v", got)
	}
	// the ceiling is the current one, and the stricter of it and the one recorded at creation
	loose := FilePolicy{Local: map[string]bool{"onprem": true}, Ceiling: func(string) string { return "restricted" }}
	if got := loose.ScreenImages(context.Background(), "t1", doc, created); !got["b"] {
		t.Fatalf("a ceiling that was raised since lets it through: %v", got)
	}
	recorded := run.Input{Attachments: atts, ContextCeiling: "internal", ContextTrigger: "external-model"}
	if got := loose.ScreenImages(context.Background(), "t1", doc, recorded); got["b"] {
		t.Fatalf("the ceiling the run was created under still holds: %v", got)
	}
	// the tools: what the run recorded at creation (a gateway marker cannot be read again)
	local := docWith(agent.ModelProfile{Provider: "onprem"})
	if got := now.ScreenImages(context.Background(), "t1", local, run.Input{Attachments: atts, ExternalTools: true}); got["b"] {
		t.Fatalf("%v", got)
	}
	if got := now.ScreenImages(context.Background(), "t1", local, created); !got["a"] || !got["b"] {
		t.Fatalf("%v", got)
	}
	// a sub-agent that is external now
	withSub := FilePolicy{Local: map[string]bool{"onprem": true}, Release: tree{"d-ask": node("cloud", "", nil, 0)}.release}
	if got := withSub.ScreenImages(context.Background(), "t1", node("onprem", "", nil, 0, "ask"), created); got["b"] {
		t.Fatalf("%v", got)
	}
}
