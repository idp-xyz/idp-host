package run

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// view makes a ticket of the shape the Workspace signs (the signature is not checked on this side).
func view(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "eyJhbGciOiJFUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
}

func viewFor(file, runID string) string {
	return view(map[string]any{"tenant_id": "t1", "sub": "u", "kind": "view", "file": file, "run": runID})
}

func imageOptions(t *testing.T, mediaType, viewTicket string) (Options, error) {
	t.Helper()
	m := map[string]any{"ref": "file-1", "name": "a.png", "mediaType": mediaType, "size": 10, "sha256": strings.Repeat("ab", 32), "ticket": testTicket}
	if viewTicket != "" {
		m["viewTicket"] = viewTicket
	}
	b, _ := json.Marshal(map[string]any{OptAttachments: []any{m}})
	return ParseOptions(b)
}

func TestAViewTicketOnlyForImagesAndForThisRun(t *testing.T) {
	good := viewFor("file-1", "run_1")
	// only png and jpeg may carry one
	for _, mt := range []string{"image/png", "image/jpeg"} {
		o, err := imageOptions(t, mt, good)
		if err != nil || o.Attachments[0].ViewTicket != good {
			t.Fatalf("%s: %+v %v", mt, o.Attachments, err)
		}
	}
	for _, mt := range []string{"image/webp", "image/gif", "image/svg+xml", "application/pdf", "text/plain"} {
		if _, err := imageOptions(t, mt, good); err == nil {
			t.Errorf("a view ticket was accepted for %s", mt)
		}
	}
	// it must look like a ticket, and may not be present and empty or null
	for _, bad := range []string{`"nope"`, `""`, `null`, `7`} {
		raw := `{"idp.host/attachments":[{"ref":"r","name":"a.png","mediaType":"image/png","size":1,"sha256":"` + strings.Repeat("ab", 32) + `","ticket":"` + testTicket + `","viewTicket":` + bad + `}]}`
		if _, err := ParseOptions(json.RawMessage(raw)); err == nil {
			t.Errorf("viewTicket %s accepted", bad)
		}
	}
	// the peek: kind view, the caller's tenant, this run, this file
	o, _ := imageOptions(t, "image/png", good)
	if _, err := o.PeekViewTickets("t1", "run_1"); err != nil {
		t.Fatalf("the right ticket was refused: %v", err)
	}
	for name, c := range map[string]struct {
		ticket, tenant, run string
	}{
		"a read ticket":      {view(map[string]any{"tenant_id": "t1", "kind": "read", "file": "file-1", "run": "run_1"}), "t1", "run_1"},
		"a write ticket":     {view(map[string]any{"tenant_id": "t1", "kind": "write", "run": "run_1"}), "t1", "run_1"},
		"another tenant":     {good, "t2", "run_1"},
		"another run":        {good, "t1", "run_2"},
		"no run id":          {good, "t1", ""},
		"another file":       {viewFor("file-2", "run_1"), "t1", "run_1"},
		"no file":            {view(map[string]any{"tenant_id": "t1", "kind": "view", "run": "run_1"}), "t1", "run_1"},
		"not json":           {"eyJhbGciOiJFUzI1NiJ9.bm90IGpzb24.c2ln", "t1", "run_1"},
		"not base64":         {"eyJhbGciOiJFUzI1NiJ9.!!!.c2ln", "t1", "run_1"},
		"a level it invents": {view(map[string]any{"tenant_id": "t1", "kind": "view", "file": "file-1", "run": "run_1", "sensitivity": "secret"}), "t1", "run_1"},
	} {
		o, err := imageOptions(t, "image/png", c.ticket)
		if err != nil {
			continue // refused by the shape already
		}
		_, perr := o.PeekViewTickets(c.tenant, c.run)
		if perr == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(perr.Error(), c.ticket) || strings.Contains(perr.Error(), "eyJ") {
			t.Errorf("%s: the error echoes the ticket: %v", name, perr)
		}
	}
}

func TestTheViewTicketIsNeverStoredInTheInput(t *testing.T) {
	good := viewFor("file-1", "run_1")
	o, err := imageOptions(t, "image/png", good)
	if err != nil {
		t.Fatal(err)
	}
	tk := o.Tickets()
	if tk == nil || len(tk.View) != 1 || tk.View[0] != good || tk.ViewTicket(1) != good || tk.ViewTicket(2) != "" || tk.ViewTicket(0) != "" {
		t.Fatalf("the sealed tickets do not hold the view ticket: %+v", tk)
	}
	if tk.Read[0] != testTicket {
		t.Fatalf("read: %+v", tk)
	}
	// what is stored with the run and what is hashed has neither ticket
	stored, _ := json.Marshal(o.StoredAttachments())
	if strings.Contains(string(stored), "eyJ") || strings.Contains(string(stored), "viewTicket") {
		t.Fatalf("the stored description holds a ticket: %s", stored)
	}
	if o.Attachments[0].ViewTicket != good {
		t.Fatal("the options themselves must keep the ticket until it is sealed")
	}
	// the forwardedProps the run keeps lose the attachments altogether
	raw, _ := json.Marshal(map[string]any{OptAttachments: []any{map[string]any{"ref": "r", "viewTicket": good}}, "app/x": 1})
	if s := string(WithoutFileOptions(raw)); strings.Contains(s, "eyJ") || strings.Contains(s, "viewTicket") || !strings.Contains(s, "app/x") {
		t.Fatalf("%s", s)
	}
	// no view ticket: no list at all
	plain, _ := imageOptions(t, "image/png", "")
	if p := plain.Tickets(); p == nil || p.View != nil {
		t.Fatalf("%+v", p)
	}
	// the sealed form carries it, and a run without any reads none
	sealed, _ := json.Marshal(tk)
	var back FileTickets
	if json.Unmarshal(sealed, &back) != nil || back.ViewTicket(1) != good {
		t.Fatalf("%s", sealed)
	}
}

func TestTheViewTicketsSensitivityRaisesTheDescriptors(t *testing.T) {
	tick := view(map[string]any{"tenant_id": "t1", "kind": "view", "file": "file-1", "run": "run_1", "sensitivity": "confidential"})
	o, _ := imageOptions(t, "image/png", tick)
	claimed, err := o.PeekViewTickets("t1", "run_1")
	if err != nil || claimed[0] != "confidential" {
		t.Fatalf("%v %v", claimed, err)
	}
	for have, want := range map[string]string{"": "confidential", "public": "confidential", "internal": "confidential", "confidential": "confidential", "restricted": "restricted"} {
		o.Attachments[0].Sensitivity = have
		o.RaiseSensitivity(claimed)
		if o.Attachments[0].Sensitivity != want {
			t.Errorf("descriptor %q with a ticket that says confidential: %q, want %q", have, o.Attachments[0].Sensitivity, want)
		}
	}
	// a ticket that claims a lower level never lowers it; one that claims none changes nothing
	o.Attachments[0].Sensitivity = "restricted"
	o.RaiseSensitivity([]string{"public"})
	o.RaiseSensitivity([]string{""})
	if o.Attachments[0].Sensitivity != "restricted" {
		t.Fatal("lowered")
	}
	o.Attachments[0].Sensitivity = ""
	o.RaiseSensitivity([]string{"public"})
	if o.Attachments[0].Sensitivity != "" {
		t.Fatalf("a lower claim must not write a level the descriptor did not have: %q", o.Attachments[0].Sensitivity)
	}
}
