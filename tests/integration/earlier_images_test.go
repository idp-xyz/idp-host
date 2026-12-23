package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/api"
	"idp-host/internal/harness"
	"idp-host/internal/imagein"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// pictures is the Workspace's side of the tests of earlier images: files by id, view tickets that name a file and a run, and who fetched what.
type pictures struct {
	*env
	mu     sync.Mutex
	files  map[string][]byte
	views  map[string]int // file -> fetches
	signed int
	server *httptest.Server
}

func newPictures(t *testing.T) *pictures {
	e := newEnv(t)
	p := &pictures{env: e, files: map[string][]byte{}, views: map[string]int{}}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		var c run.ViewClaims
		if len(parts) == 3 {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			_ = json.Unmarshal(raw, &c)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		data, ok := p.files[c.File]
		if r.URL.Path != "/view" || c.Kind != "view" || !ok {
			w.WriteHeader(404)
			return
		}
		p.views[c.File]++
		_, _ = w.Write(data)
	}))
	t.Cleanup(p.server.Close)
	client, err := harness.NewImageClient("", 0)
	if err != nil {
		t.Fatal(err)
	}
	e.harness.ModelImages = map[string]model.ImagePolicy{"fake/vision-double": imagePolicy(), "fake/vision-claimed": imagePolicy()}
	e.harness.Images = harness.ImageConfig{ViewURL: p.server.URL, Insecure: true, HTTP: client, Limits: imagein.DefaultLimits(), Prepare: imagein.Prepare, Screen: api.FilePolicy{Release: e.store.GetReleaseByDigest}}
	for name, mdl := range map[string]string{"seer": "vision-double", "claimer": "vision-claimed", "reader": "fake-1"} {
		d := definition("", nil, nil)
		d.Model.Model = mdl
		e.publish(name, d)
	}
	return p
}

// picture keeps a file of w x 32 pixels, each width another picture.
func (p *pictures) picture(id string, w int) {
	m := image.NewRGBA(image.Rect(0, 0, w, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < w; x++ {
			m.SetRGBA(x, y, color.RGBA{uint8(x * 5), uint8(y * 7), uint8(w), 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, m)
	p.mu.Lock()
	p.files[id] = b.Bytes()
	p.mu.Unlock()
}

func (p *pictures) fetches(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.views[id]
}

// view signs a ticket as the Workspace does: another one each time.
func (p *pictures) view(file, runID, level string) string {
	p.signed++
	c, _ := json.Marshal(map[string]any{"tenant_id": p.tenantA, "kind": "view", "file": file, "run": runID, "sensitivity": level})
	return "eyJhbGciOiJFUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(c) + fmt.Sprintf(".c2ln%d", p.signed)
}

// ask is the body of a run with new images and earlier ones ("file" or "file@level", the level its ticket claims).
func (p *pictures) ask(thread, runID, text string, files, earlier []string) map[string]any {
	body := runBody(thread, text)
	body["runId"] = runID
	props := map[string]any{}
	var atts, old []any
	for _, f := range files {
		sum := sha256.Sum256(p.files[f])
		atts = append(atts, map[string]any{"ref": f, "name": f + ".png", "mediaType": "image/png", "size": len(p.files[f]), "sha256": hex.EncodeToString(sum[:]),
			"ticket": "eyJhbGciOiJFUzI1NiJ9.eyJraW5kIjoicmVhZCJ9.c2lnMQ", "viewTicket": p.view(f, runID, "")})
	}
	for _, f := range earlier {
		f, level, _ := strings.Cut(f, "@")
		old = append(old, map[string]any{"ref": f, "viewTicket": p.view(f, runID, level)})
	}
	if len(atts) > 0 {
		props["idp.host/attachments"] = atts
	}
	if len(old) > 0 {
		props["idp.host/earlierImages"] = old
	}
	body["forwardedProps"] = props
	return body
}

// outcome is what one run made: its answer, its image events, and the messages of its last request to the model.
type outcome struct {
	id, answer string
	shown      []string
	refused    map[string]string
	ignored    []any
	messages   []map[string]any
	requests   int
}

// images are the image parts of a message of the request, by the first characters of the digest of what they hold.
func (o outcome) images(i int) (out []string) {
	parts, _ := o.messages[i]["content"].([]any)
	for _, x := range parts {
		u, _ := x.(map[string]any)["image_url"].(map[string]any)
		if u != nil {
			_, data, _ := strings.Cut(u["url"].(string), ";base64,")
			raw, _ := base64.StdEncoding.DecodeString(data)
			sum := sha256.Sum256(raw)
			out = append(out, hex.EncodeToString(sum[:])[:12])
		}
	}
	return out
}

func (o outcome) users() (out []int) {
	for i, m := range o.messages {
		if m["role"] == "user" {
			out = append(out, i)
		}
	}
	return out
}

func (o outcome) text() string { b, _ := json.Marshal(o.messages); return string(b) }

func (p *pictures) run(agentName, who string, body map[string]any) outcome {
	p.t.Helper()
	before := len(p.model.Bodies())
	r := p.must(202, "POST", "/v1/agents/"+agentName+"/runs", who, body, "Idempotency-Key", body["runId"].(string))
	out := outcome{id: r["runId"].(string), refused: map[string]string{}}
	p.drive()
	if got := p.must(200, "GET", "/v1/runs/"+out.id, who, nil); got["status"] != run.StatusCompleted {
		p.t.Fatalf("%v", got)
	}
	_, events, _ := p.sse("GET", "/v1/runs/"+out.id+"/events", who, nil)
	for _, ev := range events {
		if ev["type"] == "TEXT_MESSAGE_CONTENT" {
			out.answer += ev["delta"].(string)
		}
		v, _ := ev["value"].(map[string]any)
		switch ev["name"] {
		case "idp.host/image.shown":
			out.shown = append(out.shown, v["ref"].(string))
		case "idp.host/image.refused":
			out.refused[v["ref"].(string)] = v["reason"].(string)
		case "idp.host/image.earlier_ignored":
			out.ignored, _ = v["refs"].([]any)
		}
	}
	bodies := p.model.Bodies()
	out.requests = len(bodies) - before
	var req struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &req); err != nil {
		p.t.Fatal(err)
	}
	out.messages = req.Messages
	return out
}

const outOfSight = "you cannot see it now"

// D339-D342 on the real store: what a follow-up is shown again is what the conversation's own runs had, and nothing of a ticket is kept.
func TestAFollowUpSeesTheImagesOfTheConversation(t *testing.T) {
	p := newPictures(t)
	p.picture("img-a", 48)
	p.picture("img-b", 64)
	p.picture("img-z", 80)
	first := p.run("seer", "carol", p.ask("thr-1", "run-1", "what is this?", []string{"img-a", "img-b"}, nil))
	was := first.images(first.users()[0])
	if len(was) != 2 || !strings.HasPrefix(first.answer, "seen 2: ") {
		t.Fatalf("%q", first.answer)
	}

	// the follow-up: whatever the order it is asked in, and a reference the conversation never had is ignored and said (A1)
	body := p.ask("thr-1", "run-2", "and the colour?", nil, []string{"img-z", "img-b", "img-a"})
	second := p.run("seer", "carol", body)
	users := second.users()
	if len(users) != 2 || !reflect.DeepEqual(second.images(users[0]), was) || len(second.images(users[1])) != 0 {
		t.Fatalf("the images are not where they were: %v and %v, were %v", second.images(users[0]), second.images(users[len(users)-1]), was)
	}
	if !reflect.DeepEqual(second.shown, []string{"earlier:1", "earlier:2"}) || len(second.refused) != 0 || !reflect.DeepEqual(second.ignored, []any{"img-z"}) {
		t.Fatalf("shown %v, refused %v, ignored %v", second.shown, second.refused, second.ignored)
	}
	if !strings.HasPrefix(second.answer, "seen 0; earlier 2: ") || strings.Contains(second.text(), outOfSight) || p.model.Strict400s() != 0 {
		t.Fatalf("%q", second.answer)
	}
	if p.fetches("img-a") != 2 || p.fetches("img-b") != 2 || p.fetches("img-z") != 0 {
		t.Fatalf("%v", p.views)
	}

	// A3: no ticket in what is stored with the run, its thread or its events; the sealed ones go with the end of the run
	if stored := p.scalar(`SELECT input::text FROM runs WHERE id = $1`, "run-2"); strings.Contains(stored, "eyJ") || strings.Contains(stored, "icket") || !strings.Contains(stored, `"earlierImages"`) || strings.Contains(stored, "img-z") {
		t.Fatalf("%s", stored)
	}
	for _, q := range []string{`SELECT coalesce(string_agg(payload::text, ' '), '') FROM run_events WHERE run_id = $1`, `SELECT coalesce(string_agg(message::text, ' '), '') FROM thread_messages WHERE run_id = $1`} {
		if text := p.scalar(q, "run-2"); strings.Contains(text, "eyJ") || strings.Contains(text, "iVBOR") {
			t.Fatalf("%s: %s", q, text)
		}
	}
	if n := p.scalar(`SELECT count(*)::text FROM runs WHERE file_tickets IS NOT NULL`); n != "0" {
		t.Fatalf("%s runs keep their tickets", n)
	}
	// ... and the digest: the same request with tickets signed afresh is a replay, another image makes it another request
	again := p.ask("thr-1", "run-2", "and the colour?", nil, []string{"img-z", "img-b", "img-a"})
	if got := p.must(200, "POST", "/v1/agents/seer/runs", "carol", again, "Idempotency-Key", "run-2"); got["runId"] != "run-2" {
		t.Fatalf("%v", got)
	}
	p.must(409, "POST", "/v1/agents/seer/runs", "carol", p.ask("thr-1", "run-2", "and the colour?", nil, []string{"img-b", "img-a"}), "Idempotency-Key", "run-2")

	// a third image: it comes first, the newest of the earlier ones keep their places, and the run after that takes the newest run first
	p.picture("img-c", 96)
	third := p.run("seer", "carol", p.ask("thr-1", "run-3", "and this one?", []string{"img-c"}, []string{"img-a", "img-b"}))
	if u := third.users(); len(third.images(u[2])) != 1 || !reflect.DeepEqual(third.images(u[0]), was) || !reflect.DeepEqual(third.shown, []string{"attachment:1", "earlier:1", "earlier:2"}) {
		t.Fatalf("%v", third.shown)
	}
	fourth := p.run("seer", "carol", p.ask("thr-1", "run-4", "compare them", nil, []string{"img-a", "img-b", "img-c"}))
	if u := fourth.users(); len(fourth.images(u[2])) != 1 || !reflect.DeepEqual(fourth.images(u[0]), was[:1]) || strings.Count(fourth.text(), outOfSight) != 1 || !strings.Contains(fourth.text(), `the image \"img-b.png\"`) {
		t.Fatalf("%v %v %v", fourth.images(u[0]), fourth.images(u[2]), fourth.shown)
	}

	// a later run that offers none sees the lines, as before 1.23.0
	fifth := p.run("seer", "carol", p.ask("thr-1", "run-5", "thanks", nil, nil))
	if strings.Contains(fifth.text(), "image_url") || strings.Count(fifth.text(), outOfSight) != 3 {
		t.Fatalf("%s", fifth.text())
	}

	// a file that is attached again is the new run's, once; the message it came with first does not say it is out of sight
	sixth := p.run("seer", "carol", p.ask("thr-1", "run-5b", "this one again", []string{"img-a"}, []string{"img-b", "img-a"}))
	u := sixth.users()
	if !reflect.DeepEqual(sixth.shown, []string{"attachment:1", "earlier:1"}) || !reflect.DeepEqual(sixth.images(u[len(u)-1]), was[:1]) || !reflect.DeepEqual(sixth.images(u[0]), was[1:]) || len(sixth.ignored) != 0 ||
		strings.Count(sixth.text(), outOfSight) != 1 || !strings.Contains(sixth.text(), `the image \"img-c.png\"`) {
		t.Fatalf("shown %v, %v", sixth.shown, sixth.ignored)
	}

	// the images of one conversation are nothing to another, not even the same member's; nor to another member's
	other := p.run("seer", "carol", p.ask("thr-2", "run-6", "do you know this?", nil, []string{"img-a"}))
	if len(other.shown) != 0 || !reflect.DeepEqual(other.ignored, []any{"img-a"}) || strings.Contains(other.text(), "image_url") {
		t.Fatalf("%v %v", other.shown, other.ignored)
	}
	theirs := p.run("seer", "bob", p.ask("thr-3", "run-7", "do you know this?", nil, []string{"img-a"}))
	if len(theirs.shown) != 0 || !reflect.DeepEqual(theirs.ignored, []any{"img-a"}) {
		t.Fatalf("%v %v", theirs.shown, theirs.ignored)
	}
	p.must(403, "POST", "/v1/agents/seer/runs", "bob", p.ask("thr-1", "run-8", "and in mine?", nil, []string{"img-a"}), "Idempotency-Key", "run-8")

	// A8: a model that cannot see, in a conversation with an image: the note at the run that has it, the line alone afterwards
	r1 := p.run("reader", "carol", p.ask("thr-4", "run-9", "what is this?", []string{"img-a"}, nil))
	r2 := p.run("reader", "carol", p.ask("thr-4", "run-10", "and now?", nil, []string{"img-a"}))
	if !strings.Contains(r1.text(), "cannot see images") || strings.Contains(r2.text(), "cannot see images") || strings.Count(r2.text(), outOfSight) != 1 || len(r2.shown)+len(r2.refused) != 0 {
		t.Fatalf("%s", r2.text())
	}

	// what the request itself may not be
	bad := func(change func(props map[string]any)) map[string]any {
		b := p.ask("thr-1", "run-11", "x", nil, []string{"img-a"})
		change(b["forwardedProps"].(map[string]any))
		return b
	}
	for name, b := range map[string]map[string]any{
		"a ticket for another run": bad(func(m map[string]any) {
			m["idp.host/earlierImages"] = []any{map[string]any{"ref": "img-a", "viewTicket": p.view("img-a", "run-2", "")}}
		}),
		"tools the caller executes": bad(func(m map[string]any) { m["idp.host/toolExecution"] = "caller" }),
	} {
		p.must(422, "POST", "/v1/agents/seer/runs", "carol", b, "Idempotency-Key", "run-11")
		_ = name
	}
}

// A2, A7: the bytes are the ones of then, and the level is the one of now.
func TestAnEarlierImageThatChangedOrIsNowAboveTheCeiling(t *testing.T) {
	p := newPictures(t)
	p.picture("img-a", 48)
	p.picture("img-b", 64)
	p.run("seer", "carol", p.ask("thr-1", "run-1", "what is this?", []string{"img-a", "img-b"}, nil))
	p.picture("img-a", 50)
	got := p.run("seer", "carol", p.ask("thr-1", "run-2", "and now?", nil, []string{"img-a", "img-b"}))
	if !reflect.DeepEqual(got.shown, []string{"earlier:2"}) || got.refused["earlier:1"] != "integrity" || strings.Count(got.text(), outOfSight) != 1 {
		t.Fatalf("%v %v", got.shown, got.refused)
	}
	// the provider "fake" is outside the enterprise and the ceiling is internal
	before := p.fetches("img-b")
	got = p.run("seer", "carol", p.ask("thr-1", "run-3", "and now?", nil, []string{"img-b@confidential"}))
	if len(got.shown) != 0 || got.refused["earlier:1"] != "withheld" || p.fetches("img-b") != before || strings.Contains(got.text(), "image_url") {
		t.Fatalf("%v %v, %d fetches", got.shown, got.refused, p.fetches("img-b")-before)
	}
	// the level is kept with the run, for the screening at each claim
	if level := p.scalar(`SELECT input->'earlierImages'->0->>'sensitivity' FROM runs WHERE id = 'run-3'`); level != "confidential" {
		t.Fatalf("%q", level)
	}
}

// A4, D340: an image a provider refused is not sent again by any later run of the conversation, whether it was refused as attachment:N or as earlier:N;
// the refusals are read from the events of the runs.
func TestAnImageAProviderRefusedIsNotSentAgain(t *testing.T) {
	p := newPictures(t)
	p.picture("img-a", 48)
	p.picture("img-b", 64)
	// the model that is said to see and does not
	one := p.run("claimer", "carol", p.ask("thr-1", "run-1", "what is this?", []string{"img-a"}, nil))
	if one.refused["attachment:1"] != "provider" || one.requests != 2 {
		t.Fatalf("%v in %d requests", one.refused, one.requests)
	}
	for _, id := range []string{"run-2", "run-3"} {
		two := p.run("claimer", "carol", p.ask("thr-1", id, "and now, "+id, nil, []string{"img-a"}))
		if two.requests != 1 || len(two.shown) != 0 || two.refused["earlier:1"] != "refused_before" || p.fetches("img-a") != 1 || strings.Contains(two.text(), "image_url") {
			t.Fatalf("%s: shown %v, refused %v, %d requests, %d fetches", id, two.shown, two.refused, two.requests, p.fetches("img-a"))
		}
	}
	// seen at first, refused when it was shown again: the event names earlier:1, which is another file in every run
	p.run("seer", "carol", p.ask("thr-2", "run-4", "what are these?", []string{"img-a", "img-b"}, nil))
	n := 0
	p.model.StatusFor = func(string, bool, int) int {
		if n++; n == 1 {
			return 400
		}
		return 0
	}
	five := p.run("seer", "carol", p.ask("thr-2", "run-5", "and now?", nil, []string{"img-b"}))
	p.model.StatusFor = nil
	if five.refused["earlier:1"] != "provider" || five.requests != 2 {
		t.Fatalf("%v in %d requests", five.refused, five.requests)
	}
	six := p.run("seer", "carol", p.ask("thr-2", "run-6", "once more", nil, []string{"img-a", "img-b"}))
	if !reflect.DeepEqual(six.shown, []string{"earlier:1"}) || !reflect.DeepEqual(six.refused, map[string]string{"earlier:2": "refused_before"}) || strings.Count(six.text(), outOfSight) != 1 || !strings.Contains(six.text(), `the image \"img-b.png\"`) {
		t.Fatalf("shown %v, refused %v", six.shown, six.refused)
	}
}

// failing is the provider "fake" with a script of failures in front of it.
type failing struct {
	model.Provider
	fail func(req model.Request) error
}

func (f *failing) Complete(ctx context.Context, req model.Request, onDelta func(model.Delta)) (*model.Response, error) {
	if f.fail != nil {
		if err := f.fail(req); err != nil {
			return nil, err
		}
	}
	return f.Provider.Complete(ctx, req, onDelta)
}

// D340: only a refusal that is about the images keeps one out of the later runs: a 400 or a 413 for a request that carried it, where the same request
// without the images was then answered. A provider that was down, slow or busy, and a request that was too long, said nothing of the picture; and an
// event of before, which does not say what the refusal was, was written when it counted for one run only.
func TestOnlyARefusalThatIsAboutTheImageKeepsItOut(t *testing.T) {
	status := func(n int) *model.Error {
		return &model.Error{Code: "status", Status: n, Retryable: n == 429 || n >= 500}
	}
	withImages := func(err *model.Error) func(model.Request) error {
		return func(req model.Request) error {
			if len(req.Images) > 0 {
				return err
			}
			return nil
		}
	}
	for name, c := range map[string]struct {
		fail func(model.Request) error
		code string // what the first run's image.refused says of the refusal; "" = the run has no such event
		old  bool   // ... taken away again: an event of before
		out  bool   // the image stays out of the next run
	}{
		"a 400":              {fail: withImages(status(400)), code: "status_400", out: true},
		"a 413":              {fail: withImages(status(413)), code: "status_413", out: true},
		"a 400, told of old": {fail: withImages(status(400)), code: "status_400", old: true},
		"a 500":              {fail: withImages(status(500)), code: "status_500"},
		"a 501":              {fail: withImages(status(501)), code: "status_501"},
		"the context length": {fail: withImages(&model.Error{Code: model.CodeContextLength, Status: 400}), code: "context_length"},
		"a 503":              {fail: withImages(status(503))},
		"a rate limit":       {fail: withImages(status(429))},
		"a timeout":          {fail: withImages(&model.Error{Code: "transport", Retryable: true, Idle: true})},
		"a 400, and the retry without the images failed too": {fail: func(req model.Request) error {
			switch {
			case len(req.Images) > 0:
				return status(400)
			case req.Model == "vision-double":
				return status(503)
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPictures(t)
			fake, _ := p.harness.Providers.Get("fake")
			provider := &failing{Provider: fake, fail: c.fail}
			p.harness.Providers = model.NewRegistry(provider)
			p.harness.Retry = map[string]model.RetryPolicy{"fake": {Attempts: 1}}
			d := definition("", nil, nil)
			d.Model.Model = "vision-double"
			d.Model.Fallbacks = []agent.ModelRef{{Provider: "fake", Model: "fake-1"}} // who answers when the first is down
			p.publish("both", d)
			p.picture("img-a", 48)

			first := p.run("both", "carol", p.ask("thr-1", "run-1", "what is this?", []string{"img-a"}, nil))
			if (first.refused["attachment:1"] == "provider") != (c.code != "") {
				t.Fatalf("the first run: %v", first.refused)
			}
			const said = `SELECT coalesce(string_agg(payload->'value'->>'code', ' '), '') FROM run_events WHERE run_id = 'run-1' AND payload->>'name' = 'idp.host/image.refused'`
			if got := p.scalar(said); got != c.code {
				t.Errorf("the event says %q of the refusal, want %q", got, c.code)
			}
			if c.old {
				p.exec(`UPDATE run_events SET payload = payload #- '{value,code}' WHERE run_id = 'run-1' AND payload->>'name' = 'idp.host/image.refused'`)
				if got := p.scalar(said); got != "" {
					t.Fatalf("%q", got)
				}
			}

			provider.fail = nil // the provider is well again
			second := p.run("both", "carol", p.ask("thr-1", "run-2", "and the colour?", nil, []string{"img-a"}))
			shown, refused := []string{"earlier:1"}, map[string]string{}
			if c.out {
				shown, refused = nil, map[string]string{"earlier:1": "refused_before"}
			}
			if !reflect.DeepEqual(second.shown, shown) || !reflect.DeepEqual(second.refused, refused) || strings.Contains(second.text(), "image_url") == c.out {
				t.Errorf("the next run: shown %v, refused %v; want %v, %v", second.shown, second.refused, shown, refused)
			}
		})
	}
}
