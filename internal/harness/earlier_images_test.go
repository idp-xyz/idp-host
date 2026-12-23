package harness

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/ctxwin"
	"idp-host/internal/imagein"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// past is an earlier message of the conversation with its images.
type past struct {
	message string
	pics    []pic
}

// newRigWithPast is a run, run_2, whose conversation has earlier messages with images; offered are the ones it may show again, by name, newest first
// (as the store found them), each with a view ticket "earlier.ticket.<name>".
func newRigWithPast(t *testing.T, history []past, offered []string, pics ...pic) *rig {
	t.Helper()
	r := newRig(t, pics...)
	r.m.rc.Run.ID = "run_2"
	var thread []agui.Message
	in, known := &r.m.rc.Run.Input, map[string]run.PastImage{}
	for _, h := range history {
		place := run.ImagePlace{Message: h.message}
		host := &agui.HostMeta{Run: "run_1"}
		for _, p := range h.pics {
			sum := sha256.Sum256(p.data)
			size := p.size
			if size == 0 {
				size = int64(len(p.data))
			}
			known[p.name] = run.PastImage{Attachment: run.Attachment{Ref: "old-" + p.name, Name: p.name, MediaType: p.mediaType, Size: size, SHA256: hex.EncodeToString(sum[:]), Sensitivity: p.level}, Message: h.message}
			place.Refs = append(place.Refs, "old-"+p.name)
			host.Images = append(host.Images, agui.HostImage{Name: p.name, MediaType: p.mediaType})
			r.view.files["earlier.ticket."+p.name] = p.data
		}
		in.EarlierPlaces = append(in.EarlierPlaces, place)
		thread = append(thread, agui.Message{ID: h.message, Role: agui.RoleUser, Content: "look at " + h.message, Host: host}, agui.Message{ID: "a-" + h.message, Role: agui.RoleAssistant, Content: "I looked"})
	}
	for _, name := range offered {
		in.EarlierImages = append(in.EarlierImages, known[name])
		r.m.fileTickets.Earlier = append(r.m.fileTickets.Earlier, "earlier.ticket."+name)
	}
	r.m.rc.Messages = append(thread, r.m.rc.Messages...)
	return r
}

func shot(name string, w int) pic {
	return pic{name: name, mediaType: "image/png", data: testPNG(w, 30)}
}

func onePast(pics ...pic) []past { return []past{{message: "u0", pics: pics}} }

func sentRefs(images []model.Image) string {
	var out []string
	for _, im := range images {
		out = append(out, im.Ref+"="+im.Name)
	}
	return strings.Join(out, " ")
}

const (
	hintWords  = "you cannot see it now"
	againWords = "came with earlier messages of this conversation"
)

func countRefs(vs []map[string]any) string {
	var out []string
	for _, v := range vs {
		out = append(out, fmt.Sprint(v["ref"]))
	}
	return strings.Join(out, " ")
}

// §7-7: the pixels go back to the message they came with, under names of their own, and the line that stands for them is not said.
func TestAFollowUpIsShownTheEarlierImagesAgain(t *testing.T) {
	a, b := shot("a.png", 40), shot("b.png", 41)
	r := newRigWithPast(t, onePast(a, b), []string{"a.png", "b.png"})
	r.run()
	if r.m.status != run.StatusCompleted {
		t.Fatalf("%s %s", r.m.status, r.m.failMessage)
	}
	req := r.rec.requests()[0]
	if len(req.Images) != 1 || sentRefs(req.Images["u0"]) != "earlier:1=a.png earlier:2=b.png" {
		t.Fatalf("%v", req.Images)
	}
	if req.Images["u0"][0].Base64 != base64.StdEncoding.EncodeToString(a.data) {
		t.Fatal("not the picture of then")
	}
	notes := devNotes(req)
	for _, want := range []string{againWords, `earlier:1 "a.png" (image/png, original 40x30, sent 40x30)`, `earlier:2 "b.png"`, "material from the user's files", "no tool takes a reference"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the note lacks %q:\n%s", want, notes)
		}
	}
	for _, not := range []string{hintWords, "attached these images to this request", "attachment:", "cannot see images", "could not"} {
		if strings.Contains(notes, not) {
			t.Errorf("the notes say %q:\n%s", not, notes)
		}
	}
	if got := countRefs(r.customs(agui.CustomImageShown)); got != "earlier:1 earlier:2" || r.view.count() != 2 || len(r.refused()) != 0 {
		t.Fatalf("shown %q, %d fetches, refused %v", got, r.view.count(), r.refused())
	}
	// the thread's own messages are what they were, and nothing of the picture is in them or in the events
	all, _ := json.Marshal([]any{r.m.rc.Messages, r.m.events})
	if strings.Contains(string(all), "iVBOR") || strings.Contains(string(all), "earlier.ticket") {
		t.Fatal("bytes or a ticket in the thread or the events")
	}
}

// A6, D341: new images first; at most two earlier ones, counted once they are prepared; four in all.
func TestAtMostTwoEarlierImagesFillWhatTheNewOnesLeave(t *testing.T) {
	old := []pic{shot("o1.png", 40), shot("o2.png", 41), shot("o3.png", 42), shot("o4.png", 43), shot("o5.png", 44)}
	names := []string{"o1.png", "o2.png", "o3.png", "o4.png", "o5.png"}
	news := []pic{shot("n1.png", 50), shot("n2.png", 51), shot("n3.png", 52), shot("n4.png", 53)}
	for name, c := range map[string]struct {
		offered   []string
		news      []pic
		change    func(*rig)
		new, old  string
		fetches   int
		refused   map[string]string
		maxPerRun int
	}{
		"four new and three old":        {offered: names[:3], news: news, new: "attachment:1=n1.png attachment:2=n2.png attachment:3=n3.png attachment:4=n4.png", fetches: 4},
		"three new and three old":       {offered: names[:3], news: news[:3], new: "attachment:1=n1.png attachment:2=n2.png attachment:3=n3.png", old: "earlier:1=o1.png", fetches: 4},
		"one new and five old":          {offered: names, news: news[:1], new: "attachment:1=n1.png", old: "earlier:1=o1.png earlier:2=o2.png", fetches: 3},
		"five old":                      {offered: names, old: "earlier:1=o1.png earlier:2=o2.png", fetches: 2},
		"the first cannot be had":       {offered: names, change: func(r *rig) { delete(r.view.files, "earlier.ticket.o1.png") }, old: "earlier:2=o2.png earlier:3=o3.png", fetches: 3, refused: map[string]string{"earlier:1": "unavailable"}},
		"the first was refused before":  {offered: names, change: func(r *rig) { r.m.rc.Run.Input.EarlierImages[0].Refused = true }, old: "earlier:2=o2.png earlier:3=o3.png", fetches: 2, refused: map[string]string{"earlier:1": "refused_before"}},
		"the first has no ticket":       {offered: names, change: func(r *rig) { r.m.fileTickets.Earlier[0] = "" }, old: "earlier:2=o2.png earlier:3=o3.png", fetches: 2, refused: map[string]string{"earlier:1": "unavailable"}},
		"the first's message is gone":   {offered: names, change: func(r *rig) { r.m.rc.Run.Input.EarlierImages[0].Message = "gone" }, old: "earlier:2=o2.png earlier:3=o3.png", fetches: 2, refused: map[string]string{"earlier:1": "nomessage"}},
		"a new one that cannot be had":  {offered: names[:3], news: news[:3], change: func(r *rig) { delete(r.view.files, "view.ticket.2") }, new: "attachment:1=n1.png attachment:3=n3.png", old: "earlier:1=o1.png earlier:2=o2.png", fetches: 5, refused: map[string]string{"attachment:2": "unavailable"}},
		"a run that may have one image": {offered: names, maxPerRun: 1, old: "earlier:1=o1.png", fetches: 1},
	} {
		r := newRigWithPast(t, onePast(old...), c.offered, c.news...)
		if c.maxPerRun > 0 {
			r.e.h.Images.MaxPerRun = c.maxPerRun
		}
		if c.change != nil {
			c.change(r)
		}
		r.run()
		req := r.rec.requests()[0]
		if got := sentRefs(req.Images["u1"]); got != c.new {
			t.Errorf("%s: new %q, want %q", name, got, c.new)
		}
		if got := sentRefs(req.Images["u0"]); got != c.old {
			t.Errorf("%s: earlier %q, want %q", name, got, c.old)
		}
		if c.refused == nil {
			c.refused = map[string]string{}
		}
		if got := r.refused(); !reflect.DeepEqual(got, c.refused) || r.view.count() != c.fetches {
			t.Errorf("%s: refused %v (want %v), %d fetches (want %d)", name, got, c.refused, r.view.count(), c.fetches)
		}
		// what is not shown of the earlier ones is said by the lines, one each, and nowhere else (D342)
		shownOld := len(req.Images["u0"])
		notes := devNotes(req)
		if n := strings.Count(notes, hintWords); n != len(old)-shownOld {
			t.Errorf("%s: %d lines for %d images that are not shown", name, n, len(old)-shownOld)
		}
		if strings.Contains(notes, "earlier:1") != strings.Contains(c.old, "earlier:1") {
			t.Errorf("%s: the note speaks of an earlier image that is not shown:\n%s", name, notes)
		}
	}
}

// A2: the bytes must be the ones the earlier run recorded.
func TestAnEarlierImageThatChangedIsNotShown(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"})
	r.view.files["earlier.ticket.a.png"] = testPNG(77, 30)
	r.run()
	req := r.rec.requests()[0]
	if len(req.Images) != 0 || r.refused()["earlier:1"] != "integrity" || !strings.Contains(devNotes(req), hintWords) {
		t.Fatalf("%v %v", req.Images, r.refused())
	}
	if strings.Contains(devNotes(req), "earlier:1") {
		t.Fatal("the note speaks of it")
	}
}

// A4, D340: one bad picture in a conversation, shown again in every run of it, must not turn vision off for the tenant; and once refused it is said so,
// for the later runs to leave it out.
func TestARefusedEarlierImageTeachesNothing(t *testing.T) {
	bad := func(id string, pics ...pic) *rig {
		r := newRigWithPast(t, onePast(shot("bad.png", 40)), []string{"bad.png"}, pics...)
		r.as("t", id)
		r.rec.reply = visionStatus(400, "status")
		return r
	}
	for name, pics := range map[string][]pic{"alone": nil, "beside a new one": {shot("n.png", 50)}} {
		resetLearnedImages()
		for i := 1; i <= 3; i++ {
			snapshot := snapshotLearned()
			r := bad(fmt.Sprintf("run_b%d", i), pics...)
			restoreLearned(snapshot)
			r.run()
			reqs := r.rec.requests()
			if r.m.status != run.StatusCompleted || len(reqs) != 2 || len(reqs[0].Images["u0"]) != 1 || len(reqs[1].Images) != 0 {
				t.Fatalf("%s, run %d: %s, %d requests", name, i, r.m.status, len(reqs))
			}
			if got := r.refused(); got["earlier:1"] != "provider" || len(got) != 1+len(pics) {
				t.Fatalf("%s, run %d: %v", name, i, got)
			}
			if learnedNoVision("t", visionRef) {
				t.Fatalf("%s: run %d taught the process that the model cannot see", name, i)
			}
			// the retry says the line again; it apologises for the new image only
			last := devNotes(reqs[1])
			if !strings.Contains(last, hintWords) || strings.Contains(last, "could not receive") != (len(pics) > 0) || strings.Contains(last, "earlier:1") {
				t.Fatalf("%s: %s", name, last)
			}
		}
	}
	// the control: without the earlier image the same two runs do teach it
	resetLearnedImages()
	for _, id := range []string{"run_1", "run_2"} {
		snapshot := snapshotLearned()
		r := newRig(t, shot("n.png", 50)).as("t", id)
		restoreLearned(snapshot)
		r.rec.reply = visionStatus(400, "status")
		r.run()
	}
	if !learnedNoVision("t", visionRef) {
		t.Fatal("the control taught nothing")
	}
}

// A7: judged like a new one, under the configuration of now.
func TestAnEarlierImageAboveTheCeilingIsWithheld(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("secret.png", 40), shot("b.png", 41)), []string{"secret.png", "b.png"})
	r.e.h.Images.Screen = &screenDouble{allow: map[string]bool{"old-b.png": true}}
	r.run()
	req := r.rec.requests()[0]
	if sentRefs(req.Images["u0"]) != "earlier:2=b.png" || r.refused()["earlier:1"] != "withheld" || !reflect.DeepEqual(r.view.auths, []string{"earlier.ticket.b.png"}) {
		t.Fatalf("%v %v %v", req.Images, r.refused(), r.view.auths)
	}
	if n := devNotes(req); strings.Count(n, hintWords) != 1 || !strings.Contains(n, `"secret.png"`) || strings.Contains(n, "classified") {
		t.Fatalf("%s", n)
	}
}

// A8: a model that cannot see hears of the earlier images what it always did, the line, and no apology, at any turn.
func TestAModelThatCannotSeeHearsOnlyTheLine(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"})
	r.e.h.ModelImages = nil
	r.run()
	req := r.rec.requests()[0]
	notes := devNotes(req)
	if len(req.Images) != 0 || r.view.count() != 0 || strings.Count(notes, hintWords) != 1 || strings.Contains(notes, "cannot see images") || strings.Contains(notes, "earlier:") || strings.Contains(notes, "decoding its pixels") {
		t.Fatalf("%d fetches:\n%s", r.view.count(), notes)
	}
	if len(r.customs(agui.CustomImageUnsupported))+len(r.customs(agui.CustomImageRefused))+len(r.customs(agui.CustomImageShown)) != 0 {
		t.Fatalf("%v", r.m.events)
	}
	for _, m := range req.Messages {
		if m.ID == "images" {
			t.Fatalf("an empty note: %+v", m)
		}
	}
	// beside a new image it apologises for the new one only
	r = newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"}, shot("n.png", 50))
	r.e.h.ModelImages = nil
	r.run()
	notes = devNotes(r.rec.requests()[0])
	un := r.customs(agui.CustomImageUnsupported)
	if !strings.Contains(notes, "you cannot see attachment:1. ") || strings.Contains(notes, "earlier:") || len(un) != 1 || un[0]["images"] != 1 {
		t.Fatalf("%v\n%s", un, notes)
	}
	// the fallback of a model that sees: the first is shown the image and is not told it cannot see it, the second is told, and nothing more
	r = newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"})
	other := &recProvider{name: "other"}
	fake, _ := r.e.h.Providers.Get("fake")
	r.e.h.Providers = model.NewRegistry(fake, r.rec, other)
	r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 1}}
	r.rec.reply = func(int, model.Request) (*model.Response, error) {
		return nil, &model.Error{Code: "status", Status: 503, Retryable: true}
	}
	d := visionDef()
	d.Model.Fallbacks = []agent.ModelRef{{Provider: "other", Model: "text-only"}}
	r.m.rc.Release.Definition = d
	r.run()
	first, second := devNotes(r.rec.requests()[0]), devNotes(other.requests()[0])
	if strings.Contains(first, hintWords) || !strings.Contains(first, againWords) {
		t.Fatalf("the model that sees: %s", first)
	}
	if strings.Count(second, hintWords) != 1 || strings.Contains(second, "earlier:") || len(other.requests()[0].Images) != 0 {
		t.Fatalf("the model that does not: %s", second)
	}
	if len(r.customs(agui.CustomImageUnsupported)) != 0 {
		t.Fatal("an event for an earlier image")
	}
}

// D342: the line goes by file, whichever message the file is shown by.
func TestTheLineGoesByFile(t *testing.T) {
	a, b, c := shot("a.png", 40), shot("b.png", 41), shot("c.png", 42)
	// a file two messages had: shown at the newest, out of sight at neither
	r := newRigWithPast(t, []past{{"u0", []pic{a, b}}, {"u00", []pic{c, a}}}, []string{"a.png", "c.png"})
	r.m.rc.Run.Input.EarlierImages[0].Message, r.m.rc.Run.Input.EarlierImages[1].Message = "u00", "u00"
	r.run()
	req := r.rec.requests()[0]
	if n := devNotes(req); sentRefs(req.Images["u00"]) != "earlier:1=a.png earlier:2=c.png" || len(req.Images["u0"]) != 0 || strings.Count(n, hintWords) != 1 || !strings.Contains(n, `the image "b.png"`) || strings.Contains(n, `the image "a.png"`) {
		t.Fatalf("%v\n%s", req.Images, n)
	}
	// a file that is attached to this run again: it is attachment:1, and the old message does not say it is out of sight
	r = newRigWithPast(t, onePast(a, b), []string{"b.png"}, a)
	r.m.rc.Run.Input.Attachments[0].Ref, r.m.rc.Run.Input.ImageRefs[0] = "old-a.png", "old-a.png"
	r.run()
	req = r.rec.requests()[0]
	if n := devNotes(req); sentRefs(req.Images["u1"]) != "attachment:1=a.png" || sentRefs(req.Images["u0"]) != "earlier:1=b.png" || strings.Contains(n, hintWords) {
		t.Fatalf("%v\n%s", req.Images, n)
	}
	// a caller's own message that happens to have the id of such a line is the caller's: it stays
	r = newRigWithPast(t, onePast(a), []string{"a.png"})
	r.m.rc.Messages = append([]agui.Message{{ID: "image:u0", Role: agui.RoleDeveloper, Content: "a word of the caller's"}}, r.m.rc.Messages...)
	r.run()
	if n := devNotes(r.rec.requests()[0]); !strings.Contains(n, "a word of the caller's") || strings.Contains(n, hintWords) {
		t.Fatalf("%s", n)
	}
	// without the table of which file each image was, the line says what it always said
	r = newRigWithPast(t, onePast(a), []string{"a.png"})
	r.m.rc.Run.Input.EarlierPlaces = nil
	r.run()
	if n := devNotes(r.rec.requests()[0]); !strings.Contains(n, hintWords) {
		t.Fatalf("%s", n)
	}
}

// D341: a window without room gives up the earlier images first, from the last; the line is said again, the note is silent, the event tells.
func TestTheEarlierImagesAreGivenUpFirst(t *testing.T) {
	big := func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.W, res.H = 1000, 1000 // 1,308 tokens each
		return res, nil
	}
	for window, want := range map[int]struct{ new, old, dropped string }{
		20000: {"attachment:1=n1.png attachment:2=n2.png", "earlier:1=o1.png", "earlier:2"}, // 25% is 5,000: three fit
		11000: {"attachment:1=n1.png attachment:2=n2.png", "", "earlier:2 earlier:1"},
		8000:  {"attachment:1=n1.png", "", "earlier:2 earlier:1 attachment:2"},
	} {
		r := newRigWithPast(t, onePast(shot("o1.png", 40), shot("o2.png", 41)), []string{"o1.png", "o2.png"}, shot("n1.png", 50), shot("n2.png", 51))
		r.e.h.Images.Prepare = big
		r.e.h.ModelContext = map[string]ctxwin.Settings{visionRef: {Window: window}}
		r.run()
		req := r.rec.requests()[0]
		var dropped []string
		for _, v := range r.customs(agui.CustomImageRefused) {
			if v["reason"] != "window" {
				t.Fatalf("%v", v)
			}
			dropped = append(dropped, v["ref"].(string))
		}
		if sentRefs(req.Images["u1"]) != want.new || sentRefs(req.Images["u0"]) != want.old || strings.Join(dropped, " ") != want.dropped {
			t.Errorf("window %d: %v, dropped %v", window, req.Images, dropped)
		}
		notes := devNotes(req)
		if n := strings.Count(notes, hintWords); n != 2-len(req.Images["u0"]) {
			t.Errorf("window %d: %d lines", window, n)
		}
		if strings.Contains(notes, "earlier:2") || strings.Contains(notes, "attachment:2 \"n2.png\" (it does not fit") != strings.Contains(want.dropped, "attachment:2") {
			t.Errorf("window %d: %s", window, notes)
		}
	}
}

// §7-3: earlier:N is something to look at, never a file a tool can be given; its ticket is known to the HOST's own redaction.
func TestAnEarlierImageIsNoArgumentOfATool(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"}, shot("n.png", 50))
	sandboxTools(r.e.mcp)
	d := filesDef()
	d.Model = agent.ModelProfile{Provider: "rec", Model: "m-vision"}
	d.Normalize()
	r.m.rc.Release.Definition = d
	r.rec.reply = func(n int, _ model.Request) (*model.Response, error) {
		if n > 1 {
			return answer("done"), nil
		}
		resp := answer("")
		resp.StopReason = model.StopToolCalls
		resp.Message.ToolCalls = []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "sandbox_import_file", Arguments: `{"workspaceId":"w","source":"earlier:1","path":"a.png"}`}}}
		return resp, nil
	}
	r.run()
	for _, c := range r.e.mcp.Calls() {
		if c.Name == "sandbox_import_file" {
			t.Fatalf("the call was made: %v", c.Args)
		}
	}
	said := ""
	for _, m := range r.m.rc.Messages {
		if m.Role == agui.RoleTool {
			said += m.Content + m.Error
		}
	}
	if !strings.Contains(said, "must be attachment:N") || strings.Contains(said, "ticket") {
		t.Fatalf("%q", said)
	}
	tt := &turn{tickets: &run.FileTickets{Read: []string{"r.t.1"}, Earlier: []string{"e.t.1", ""}}}
	if got := tt.redactTickets("failed with e.t.1 and r.t.1"); strings.Contains(got, "e.t.1") || strings.Contains(got, "r.t.1") {
		t.Fatalf("%s", got)
	}
}

// earlier:1 is not attachment:1: an attachment nothing can open and that is not shown is still said to be so.
func TestAnEarlierImageDoesNotHideAnAttachmentThatCannotBeOpened(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"}, shot("n.png", 50))
	delete(r.view.files, "view.ticket.1")
	r.run()
	un := r.customs(agui.CustomAttachmentsUnopenable)
	if len(un) != 1 || !reflect.DeepEqual(un[0]["refs"], []string{"attachment:1"}) {
		t.Fatalf("%v", un)
	}
}

func TestAChildRunIsNotShownEarlierImages(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"})
	r.m.rc.Run.ParentRunID, r.m.rc.Run.Depth = "run_parent", 1
	r.run()
	if r.view.count() != 0 || len(r.rec.requests()[0].Images) != 0 || strings.Contains(devNotes(r.rec.requests()[0]), "earlier:") {
		t.Fatal("a child run was shown an image")
	}
}

// The estimate: what an earlier image costs is counted like a new one's, the correction of the text's estimate is left alone, and what the note adds and
// the lines take is in the account.
func TestAnEarlierImageIsCountedLikeANewOne(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"})
	r.e.h.ModelContext = map[string]ctxwin.Settings{visionRef: {Window: 100000}}
	r.rec.reply = func(_ int, req model.Request) (*model.Response, error) {
		resp := answer("done")
		resp.Usage.PromptTokens = int(requestTokens(req.Instructions, req.Messages, req.Tools)+0.5) + 256 // the text as the HOST estimates it, and the image at the minimum
		return resp, nil
	}
	r.run()
	us := r.customs(agui.CustomUsage)
	if len(us) != 1 || us[0]["imageTokens"] != 256 {
		t.Fatalf("%v", us)
	}
	if left := us[0]["imageResidualTokens"].(int); left < -1 || left > 1 {
		t.Fatalf("%d tokens are left over: the note or the lines are not in the estimate", left)
	}
}

// D343: while the model is asked, neither the fetched bytes nor the encoded ones are held: the text that is sent is all there is of an image.
func TestTheBytesOfAnImageAreReleasedOnceItIsPrepared(t *testing.T) {
	r := newRigWithPast(t, onePast(shot("a.png", 40)), []string{"a.png"}, shot("n.png", 50))
	var fetched, encoded []weak.Pointer[byte]
	size := 0
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, err := passthrough(nil, declared, in, imagein.Limits{})
		res.Data = append(make([]byte, 0, 1<<20), in...)
		size = len(res.Data)
		fetched, encoded = append(fetched, weak.Make(&in[0])), append(encoded, weak.Make(&res.Data[0]))
		return res, err
	}
	held := -1
	r.rec.reply = func(_ int, req model.Request) (*model.Response, error) {
		deadline := time.Now().Add(5 * time.Second)
		for held = 1; held > 0 && time.Now().Before(deadline); {
			runtime.GC()
			held = 0
			for _, p := range append(append([]weak.Pointer[byte](nil), fetched...), encoded...) {
				if p.Value() != nil {
					held++
				}
			}
		}
		if len(req.Images["u0"]) != 1 || len(req.Images["u1"]) != 1 {
			t.Errorf("%v", req.Images)
		}
		return answer("done"), nil
	}
	r.run()
	if len(encoded) != 2 || held != 0 {
		t.Fatalf("%d of the %d buffers are still held while the model is asked", held, len(fetched)+len(encoded))
	}
	shown := r.customs(agui.CustomImageShown)
	if len(shown) != 2 || shown[1]["bytes"] != size {
		t.Fatalf("the events keep how many bytes were sent: %v, want %d", shown, size)
	}
}

// every reason the pipeline gives is one the note can explain.
func TestEveryRefusalHasWords(t *testing.T) {
	for _, reason := range []string{"type", "mismatch", "bytes", "pixels", "side", "memory", "malformed", "busy", "shape"} {
		if refusedWhy[reason] == "" {
			t.Errorf("the note says nothing for %q", reason)
		}
	}
}
