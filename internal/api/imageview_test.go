package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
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

// D339, A7: the images of earlier runs that a new one may show again are judged like its own: the level is the higher of what their run recorded and
// what the new ticket claims; above the ceiling the ticket is not even sealed, and the worker's screening says no as well.
func TestEarlierImagesAreScreenedLikeNewOnes(t *testing.T) {
	p := FilePolicy{Local: map[string]bool{"onprem": true}}
	cloud, local := docWith(agent.ModelProfile{Provider: "cloud"}), docWith(agent.ModelProfile{Provider: "onprem"})
	opts := func(claimed ...string) (run.Options, []string) {
		var o run.Options
		for i, level := range claimed { // the caller's order is not the conversation's
			ref := "file-" + string(rune('a'+i))
			o.EarlierImages = append(o.EarlierImages, run.EarlierImage{Ref: ref, ViewTicket: viewOf(ref, "run_2", level)})
		}
		levels, err := o.PeekEarlierImages("t1", "run_2")
		if err != nil {
			t.Fatal(err)
		}
		return o, levels
	}
	images := func() []run.PastImage {
		return []run.PastImage{{Attachment: run.Attachment{Ref: "file-c", Sensitivity: "internal"}}, {Attachment: run.Attachment{Ref: "file-b", Sensitivity: "confidential"}}, {Attachment: run.Attachment{Ref: "file-a"}},
			{Attachment: run.Attachment{Ref: "file-d"}, Refused: true}}
	}
	o, levels := opts("", "", "restricted", "") // a: nothing said; b: recorded confidential; c: raised since to restricted; d: a provider refused it before
	im := images()
	tk := p.sealEarlier("t1", p.outward(context.Background(), "t1", cloud, nil), o, levels, im, nil)
	if tk == nil || len(tk.Earlier) != 4 || tk.Earlier[0] != "" || tk.Earlier[1] != "" || tk.Earlier[2] != o.EarlierImages[0].ViewTicket || tk.Earlier[3] != "" || len(tk.Read)+len(tk.View) != 0 {
		t.Fatalf("%+v", tk)
	}
	if im[0].Sensitivity != "restricted" || im[1].Sensitivity != "confidential" || im[2].Sensitivity != "" {
		t.Fatalf("the levels that are stored: %+v", im)
	}
	if got := p.ScreenImages(context.Background(), "t1", cloud, run.Input{EarlierImages: im}); got["file-c"] || got["file-b"] || !got["file-a"] {
		t.Fatalf("the worker's screening: %v", got)
	}
	// the control: a run that sends nothing outside gets every ticket, but not the one of an image that will not be sent again
	im = images()
	tk = p.sealEarlier("t1", p.outward(context.Background(), "t1", local, nil), o, levels, im, &run.FileTickets{Read: []string{"r"}})
	if tk.Earlier[0] != o.EarlierImages[2].ViewTicket || tk.Earlier[1] != o.EarlierImages[1].ViewTicket || tk.Earlier[2] != o.EarlierImages[0].ViewTicket || tk.Earlier[3] != "" || tk.Read[0] != "r" {
		t.Fatalf("%+v", tk)
	}
	if got := p.ScreenImages(context.Background(), "t1", local, run.Input{EarlierImages: im}); !got["file-c"] || !got["file-b"] || !got["file-a"] {
		t.Fatalf("%v", got)
	}
	// none found: the tickets are what they were, and a run without any keeps none
	if got := p.sealEarlier("t1", Outward{}, o, levels, nil, nil); got != nil {
		t.Fatalf("%+v", got)
	}
}

// A3: the digest of a request knows the earlier images by reference, whatever their tickets; and one without any has the digest it always had.
func TestTheDigestKnowsEarlierImagesByReferenceOnly(t *testing.T) {
	in := agui.RunAgentInput{Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "and now?"}}}
	digest := func(items ...run.EarlierImage) string {
		o := run.Options{EarlierImages: items}
		if len(items) > 0 {
			in.ForwardedProps, _ = json.Marshal(map[string]any{run.OptEarlierImages: items})
		} else {
			in.ForwardedProps = json.RawMessage(`{}`)
		}
		d, err := rawRequestHash("agent", "release", in, o)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	a1, a2, b := run.EarlierImage{Ref: "a", ViewTicket: "x.y.1"}, run.EarlierImage{Ref: "a", ViewTicket: "x.y.2"}, run.EarlierImage{Ref: "b", ViewTicket: "x.y.1"}
	if digest(a1) != digest(a2) {
		t.Error("a ticket signed afresh makes it another request")
	}
	if digest(a1) == digest(b) || digest(a1) == digest() || digest(a1, b) == digest(a1) {
		t.Error("another image is the same request")
	}
	if got, want := digest(), "sha256:53925db447711c84a0eec7711fb84136a16e3a2545072cc8a897b1db24037bc2"; got != want {
		t.Errorf("the digest of a request without earlier images changed: %s", got)
	}
}
