package run

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func earlierProps(items ...string) json.RawMessage {
	return json.RawMessage(`{"idp.host/earlierImages":[` + strings.Join(items, ",") + `],"app/x":1}`)
}

func earlierItem(ref, ticket string) string {
	return fmt.Sprintf(`{"ref":%q,"viewTicket":%q}`, ref, ticket)
}

// contract 1.23.0 (D339): the images of earlier runs come as a reference and a view ticket each, at most four.
func TestTheEarlierImagesOption(t *testing.T) {
	good := viewFor("file-1", "run_1")
	o, err := ParseOptions(earlierProps(earlierItem("file-1", good), earlierItem("file-2", viewFor("file-2", "run_1"))))
	if err != nil {
		t.Fatalf("the option is refused: %v", err)
	}
	if b, _ := json.Marshal(o); !strings.Contains(string(b), `"idp.host/earlierImages":[{"ref":"file-1","viewTicket":"`+good) {
		t.Fatalf("%s", b)
	}
	five := make([]string, 5)
	for i := range five {
		five[i] = earlierItem(fmt.Sprintf("file-%d", i), good)
	}
	for name, raw := range map[string]json.RawMessage{
		"none":             earlierProps(),
		"five":             earlierProps(five...),
		"null":             json.RawMessage(`{"idp.host/earlierImages":null}`),
		"no ticket":        earlierProps(`{"ref":"file-1"}`),
		"an empty ticket":  earlierProps(`{"ref":"file-1","viewTicket":""}`),
		"not a ticket":     earlierProps(`{"ref":"file-1","viewTicket":"nope"}`),
		"no ref":           earlierProps(`{"viewTicket":"` + good + `"}`),
		"a ref of a shape": earlierProps(earlierItem("file 1", good)),
		"the same twice":   earlierProps(earlierItem("file-1", good), earlierItem("file-1", good)),
		"a digest with it": earlierProps(`{"ref":"file-1","viewTicket":"` + good + `","sha256":"` + strings.Repeat("ab", 32) + `"}`), // the HOST has its own: a caller's is not taken
	} {
		if _, err := ParseOptions(raw); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "eyJ") {
			t.Errorf("%s: the error echoes the ticket: %v", name, err)
		}
	}
}

// A3: neither the option nor its tickets are kept with the run.
func TestTheEarlierImagesAreNotStoredWithTheCallersOptions(t *testing.T) {
	raw := earlierProps(earlierItem("file-1", viewFor("file-1", "run_1")))
	if s := string(WithoutFileOptions(raw)); s != `{"app/x":1}` {
		t.Fatalf("%s", s)
	}
}

func TestTheTicketsOfEarlierImagesAreLookedAtLikeTheOthers(t *testing.T) {
	opts := func(ref, ticket string) Options {
		return Options{EarlierImages: []EarlierImage{{Ref: ref, ViewTicket: ticket}}}
	}
	levels, err := opts("file-1", view(map[string]any{"tenant_id": "t1", "kind": "view", "file": "file-1", "run": "run_1", "sensitivity": "confidential"})).PeekEarlierImages("t1", "run_1")
	if err != nil || !reflect.DeepEqual(levels, []string{"confidential"}) {
		t.Fatalf("%v %v", levels, err)
	}
	for name, c := range map[string]struct{ ticket, tenant, run string }{
		"a read ticket":   {view(map[string]any{"tenant_id": "t1", "kind": "read", "file": "file-1", "run": "run_1"}), "t1", "run_1"},
		"another tenant":  {viewFor("file-1", "run_1"), "t2", "run_1"},
		"the earlier run": {viewFor("file-1", "run_0"), "t1", "run_1"},
		"no run id":       {viewFor("file-1", "run_1"), "t1", ""},
		"another file":    {viewFor("file-2", "run_1"), "t1", "run_1"},
	} {
		_, err := opts("file-1", c.ticket).PeekEarlierImages(c.tenant, c.run)
		if err == nil || !strings.Contains(err.Error(), "idp.host/earlierImages[0].viewTicket") || strings.Contains(err.Error(), "eyJ") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func img(ref, name, sha string) Attachment {
	return Attachment{Ref: ref, Name: name, MediaType: "image/png", Size: 10, SHA256: strings.Repeat(sha, 32)}
}

func refs(p Past) (out []string) {
	for _, i := range p.Images {
		s := i.Ref + "@" + i.Message
		if i.Refused {
			s += "!"
		}
		out = append(out, s)
	}
	return out
}

// D339, D340: what a run may show again is what the conversation's own runs say of the files, whatever the caller sent beside the references.
func TestOnlyTheImagesTheConversationHadAreTaken(t *testing.T) {
	history := []ImageRun{ // newest first
		{ID: "r3", Message: "u3", Images: []Attachment{img("c", "c.png", "cc"), img("a", "a.png", "aa")}, Refused: []string{"d"}},
		{ID: "r2", Message: "", Images: []Attachment{img("e", "e.png", "ee")}},
		{ID: "r1", Message: "u1", Images: []Attachment{img("a", "a.png", "aa"), img("b", "b.png", "bb"), img("d", "d.png", "dd"), img("e", "e.png", "ee")}},
	}
	got := ResolvePast(history, []string{"b", "stranger", "a", "c", "d"}, nil)
	// newest run first, then the order of its message; a file that two messages had goes to the newest; the caller's order does not count
	if want := []string{"c@u3", "a@u3", "b@u1", "d@u1!"}; !reflect.DeepEqual(refs(got), want) {
		t.Fatalf("%v, want %v", refs(got), want)
	}
	if !reflect.DeepEqual(got.Ignored, []string{"stranger"}) {
		t.Fatalf("ignored %v", got.Ignored)
	}
	if got.Images[0].SHA256 != strings.Repeat("cc", 32) || got.Images[0].Name != "c.png" {
		t.Fatalf("what is kept is what the earlier run recorded: %+v", got.Images[0])
	}
	// every message that had one of them says which file each of its images was, in its order, so that the line "you cannot see it now" goes by file
	if want := []ImagePlace{{Message: "u3", Refs: []string{"c", "a"}}, {Message: "u1", Refs: []string{"a", "b", "d", "e"}}}; !reflect.DeepEqual(got.Places, want) {
		t.Fatalf("%+v", got.Places)
	}
	// a file that is attached again to this run is this run's: it is not among the earlier ones, it is not ignored either, and its places are kept
	got = ResolvePast(history, []string{"a", "b"}, []string{"a"})
	if want := []string{"b@u1"}; !reflect.DeepEqual(refs(got), want) || len(got.Ignored) != 0 || len(got.Places) != 2 {
		t.Fatalf("%v %v %+v", refs(got), got.Ignored, got.Places)
	}
	// a run whose images had no message to go to does not hide the older one that had
	if got = ResolvePast(history, []string{"e"}, nil); !reflect.DeepEqual(refs(got), []string{"e@u1"}) {
		t.Fatalf("%v", refs(got))
	}
	// nothing offered that the conversation had: nothing
	if got = ResolvePast(history, []string{"stranger"}, nil); len(got.Images)+len(got.Places) != 0 || len(got.Ignored) != 1 {
		t.Fatalf("%+v", got)
	}
	if got = ResolvePast(nil, []string{"a"}, nil); len(got.Images) != 0 || len(got.Ignored) != 1 {
		t.Fatalf("a new conversation: %+v", got)
	}
}
