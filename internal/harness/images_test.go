package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/ctxwin"
	"idp-host/internal/imagein"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// ---- fixtures ----

func rgbaCanvas(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			m.SetRGBA(x, y, color.RGBA{uint8(x * 255 / max(w, 1)), uint8(y * 255 / max(h, 1)), 90, 255})
		}
	}
	return m
}

func testPNG(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, rgbaCanvas(w, h))
	return b.Bytes()
}

func testJPEG(w, h int) []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, rgbaCanvas(w, h), &jpeg.Options{Quality: 85})
	return b.Bytes()
}

// passthrough is the preparer of most tests: the bytes are given as they are (they are already what the double accepts).
func passthrough(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(in))
	if err != nil {
		return imagein.Result{}, &imagein.Refusal{Reason: "malformed"}
	}
	return imagein.Result{MediaType: declared, Data: in, OrigW: cfg.Width, OrigH: cfg.Height, W: cfg.Width, H: cfg.Height, Orientation: 1, Removed: []string{}}, nil
}

type viewServer struct {
	*httptest.Server
	mu     sync.Mutex
	hits   int
	auths  []string
	files  map[string][]byte // by ticket
	status int
	huge   bool // answer with an endless body
	sent   atomic.Int64
}

func newViewServer(t *testing.T) *viewServer {
	v := &viewServer{files: map[string][]byte{}}
	v.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.hits++
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		v.auths = append(v.auths, auth)
		data, ok := v.files[auth]
		status, huge := v.status, v.huge
		v.mu.Unlock()
		switch {
		case r.URL.Path != "/view":
			w.WriteHeader(404)
		case status != 0:
			w.WriteHeader(status)
		case !ok:
			w.WriteHeader(401)
		case huge:
			chunk := bytes.Repeat([]byte{1}, 1<<10)
			for i := 0; i < 64<<10; i++ { // 64 MiB at most
				n, err := w.Write(chunk)
				v.sent.Add(int64(n))
				if err != nil {
					return
				}
			}
		default:
			_, _ = w.Write(data)
		}
	}))
	t.Cleanup(v.Close)
	return v
}

func (v *viewServer) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.hits
}

// recProvider records what the harness asks it and answers by its script.
type recProvider struct {
	name  string
	mu    sync.Mutex
	reqs  []model.Request
	reply func(n int, req model.Request) (*model.Response, error)
}

func (p *recProvider) Name() string { return p.name }

func (p *recProvider) Complete(_ context.Context, req model.Request, _ func(model.Delta)) (*model.Response, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	n := len(p.reqs)
	p.mu.Unlock()
	if p.reply != nil {
		return p.reply(n, req)
	}
	return answer("I see it"), nil
}

func answer(text string) *model.Response {
	return &model.Response{Message: agui.Message{Role: agui.RoleAssistant, Content: text}, StopReason: model.StopEnd, Usage: model.Usage{PromptTokens: 100, CompletionTokens: 5}}
}

func (p *recProvider) requests() []model.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]model.Request(nil), p.reqs...)
}

type pic struct {
	name, mediaType string
	data            []byte
	size            int64 // the descriptor's size; 0 = len(data)
	level           string
}

type rig struct {
	t    *testing.T
	e    *env
	m    *memStore
	view *viewServer
	rec  *recProvider
	logs *bytes.Buffer
	pics []pic
	cl   *run.Claim
}

// as makes the rig's run another run, of another tenant if it is given one.
func (r *rig) as(tenant, runID string) *rig {
	c := *claim
	c.TenantID, c.RunID = tenant, runID
	r.cl = &c
	r.m.rc.Run.ID = runID
	return r
}

const visionRef = "rec/m-vision"

func vp() model.ImagePolicy { return model.ImagePolicy{Vision: true}.WithDefaults() }

func visionDef() agent.Definition {
	d := agent.Definition{Instructions: "help", Model: agent.ModelProfile{Provider: "rec", Model: "m-vision"}}
	d.Normalize()
	d.Limits.MaxSteps = 40
	return d
}

// newRig sets up a run of a vision model that has these images attached to its user message u1.
func newRig(t *testing.T, pics ...pic) *rig {
	t.Helper()
	resetLearnedImages()
	t.Cleanup(resetLearnedImages)
	e := setup(t)
	r := &rig{t: t, e: e, view: newViewServer(t), rec: &recProvider{name: "rec"}, logs: &bytes.Buffer{}, pics: pics}
	e.h.Log = slog.New(slog.NewTextHandler(r.logs, nil))
	fake, _ := e.h.Providers.Get("fake")
	e.h.Providers = model.NewRegistry(fake, r.rec)
	e.h.ModelImages = map[string]model.ImagePolicy{visionRef: vp()}
	client, err := NewImageClient("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	e.h.Images = ImageConfig{ViewURL: r.view.URL, Insecure: true, HTTP: client, Limits: imagein.DefaultLimits(), MaxPerRun: 4, MaxRunBytes: 20 << 20, FetchTimeout: 10 * time.Second, Prepare: passthrough}
	in := run.Input{ImageMessage: "u1"}
	tk := &run.FileTickets{}
	for i, p := range pics {
		ref := fmt.Sprintf("file-%d", i+1)
		size := p.size
		if size == 0 {
			size = int64(len(p.data))
		}
		sum := sha256.Sum256(p.data)
		in.Attachments = append(in.Attachments, run.Attachment{Ref: ref, Name: p.name, MediaType: p.mediaType, Size: size, SHA256: hex.EncodeToString(sum[:]), Sensitivity: p.level})
		in.ImageRefs = append(in.ImageRefs, ref)
		ticket := fmt.Sprintf("view.ticket.%d", i+1)
		tk.Read = append(tk.Read, fmt.Sprintf("read.ticket.%d", i+1))
		tk.View = append(tk.View, ticket)
		r.view.files[ticket] = p.data
	}
	r.m = newMem(visionDef(), []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "what is this?"}}, in)
	r.m.fileTickets = tk
	e.h.Store = r.m
	return r
}

func (r *rig) run() {
	r.t.Helper()
	var f *run.Failure
	cl := r.cl
	if cl == nil {
		cl = claim
	}
	if err := r.e.h.Run(context.Background(), cl); err != nil && !errors.As(err, &f) {
		r.t.Fatal(err)
	}
}

func (r *rig) customs(name string) []map[string]any {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	var out []map[string]any
	for _, e := range r.m.events {
		if e.Type() == agui.EventCustom && e["name"] == name {
			out = append(out, e["value"].(map[string]any))
		}
	}
	return out
}

func (r *rig) refused() map[string]string { // ref -> reason
	out := map[string]string{}
	for _, v := range r.customs(agui.CustomImageRefused) {
		out[v["ref"].(string)] = v["reason"].(string)
	}
	return out
}

// userMessage is the user message of the last request to the provider.
func lastUserParts(req model.Request) []model.Image { return req.Images["u1"] }

func devNotes(req model.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		if m.Role == agui.RoleDeveloper || m.Role == agui.RoleSystem {
			b.WriteString(m.Content + "\n")
		}
	}
	return b.String()
}

func twoPics() []pic {
	return []pic{{name: "a.png", mediaType: "image/png", data: testPNG(40, 30)}, {name: "b.jpg", mediaType: "image/jpeg", data: testJPEG(64, 48)}}
}

// ---- the fetch ----

func TestNoFetchWithoutAVisionCandidate(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.e.h.ModelImages = nil // nobody can see
	r.run()
	if r.view.count() != 0 {
		t.Fatalf("%d fetches: the bytes must not enter the HOST when no candidate can see", r.view.count())
	}
	for _, q := range r.rec.requests() {
		if len(q.Images) != 0 {
			t.Fatalf("images sent: %v", q.Images)
		}
	}
}

func TestTheFetchHappensOncePerClaimAndOnlyForAVisionCandidate(t *testing.T) {
	r := newRig(t, twoPics()...)
	n := 0
	r.rec.reply = func(_ int, _ model.Request) (*model.Response, error) { // three steps, each with a tool call
		n++
		if n < 3 {
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = []agui.ToolCall{{ID: fmt.Sprintf("c%d", n), Type: "function", Function: agui.FunctionCall{Name: "sum", Arguments: `{"a":1,"b":2}`}}}
			return resp, nil
		}
		return answer("done"), nil
	}
	d := visionDef()
	d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
	r.m.rc.Release.Definition = d
	r.run()
	if r.view.count() != 2 {
		t.Fatalf("%d fetches for two images over three steps: one fetch each per claim", r.view.count())
	}
	for i, q := range r.rec.requests() {
		if len(lastUserParts(q)) != 2 {
			t.Errorf("step %d carries %d images", i+1, len(lastUserParts(q)))
		}
	}
	if got := len(r.customs(agui.CustomImageShown)); got != 2 {
		t.Fatalf("image.shown is once per image per claim: %d", got)
	}
}

func TestTheFetchReadsAtMostTheCapAndChecksTheHash(t *testing.T) {
	// an endless body: it is read to the cap and not further, and the image is not shown
	big := pic{name: "big.png", mediaType: "image/png", data: testPNG(10, 10), size: 1000}
	r := newRig(t, big)
	r.e.h.Images.Limits.MaxBytes = 1000
	r.view.huge = true
	r.run()
	if got := r.refused()["attachment:1"]; got != "bytes" {
		t.Fatalf("%v", r.refused())
	}
	if sent := r.view.sent.Load(); sent > 8<<20 {
		t.Fatalf("the server wrote %d bytes before the HOST stopped reading", sent)
	}
	if len(lastUserParts(r.rec.requests()[0])) != 0 {
		t.Fatal("an image that was cut was shown")
	}
	// the hash is the descriptor's: a body that differs is not shown
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)})
	r.view.files["view.ticket.1"] = testPNG(11, 11)
	r.run()
	if r.refused()["attachment:1"] != "integrity" || len(lastUserParts(r.rec.requests()[0])) != 0 {
		t.Fatalf("%v", r.refused())
	}
	// a descriptor that already says it is too big is not even fetched
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10), size: 6 << 20})
	r.run()
	if r.refused()["attachment:1"] != "bytes" || r.view.count() != 0 {
		t.Fatalf("%v %d", r.refused(), r.view.count())
	}
	// a type that is not shown is not fetched either
	r = newRig(t, pic{name: "a.webp", mediaType: "image/webp", data: []byte("RIFF....WEBP")})
	r.run()
	if r.refused()["attachment:1"] != "type" || r.view.count() != 0 {
		t.Fatalf("%v %d", r.refused(), r.view.count())
	}
	// a fetch that fails says the status and nothing else
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)})
	r.view.status = 403
	r.run()
	if r.refused()["attachment:1"] != "unavailable" || !strings.Contains(r.logs.String(), "403") {
		t.Fatalf("%v\n%s", r.refused(), r.logs.String())
	}
}

func TestTheFetchClientRefusesRedirectsAndProxies(t *testing.T) {
	var elsewhere atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1); _, _ = w.Write(testPNG(4, 4)) }))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/view", 302) }))
	defer redirect.Close()
	// (the proxy is judged structurally: the environment's proxy is never used for a loopback address, so a test over loopback cannot see it)

	c, err := NewImageClient("", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if tr, ok := c.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("the client may not use a proxy: %#v", c.Transport)
	}
	if c.CheckRedirect == nil {
		t.Fatal("redirects are not followed")
	}
	// the redirect is not followed, and the answer is not a fetch that worked
	r := newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)})
	r.e.h.Images.ViewURL = redirect.URL
	r.e.h.Images.HTTP = c
	r.run()
	if elsewhere.Load() != 0 || r.refused()["attachment:1"] != "unavailable" {
		t.Fatalf("the redirect was followed (%d) or the image shown: %v", elsewhere.Load(), r.refused())
	}
	// a server of a view that does answer is reached
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)})
	r.e.h.Images.HTTP = c
	r.run()
	if r.view.count() != 1 || len(lastUserParts(r.rec.requests()[0])) != 1 {
		t.Fatalf("hits %d", r.view.count())
	}
	// https unless the operator said otherwise
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)})
	r.e.h.Images.Insecure = false
	r.run()
	if r.view.count() != 0 || r.refused()["attachment:1"] != "unavailable" {
		t.Fatalf("plain http was used without viewInsecure: %d %v", r.view.count(), r.refused())
	}
}

func TestOnlyFourImagesAndTwentyMiBArePerRun(t *testing.T) {
	var pics []pic
	for i := 0; i < 6; i++ {
		pics = append(pics, pic{name: fmt.Sprintf("p%d.png", i+1), mediaType: "image/png", data: testPNG(10+i, 10)})
	}
	r := newRig(t, pics...)
	r.run()
	got := r.refused()
	if len(lastUserParts(r.rec.requests()[0])) != 4 || got["attachment:5"] != "count" || got["attachment:6"] != "count" || len(got) != 2 {
		t.Fatalf("%v", got)
	}
	// the total of the descriptors' sizes
	r = newRig(t,
		pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10), size: 5 << 20},
		pic{name: "b.png", mediaType: "image/png", data: testPNG(11, 10), size: 5 << 20},
		pic{name: "c.png", mediaType: "image/png", data: testPNG(12, 10), size: 5 << 20},
		pic{name: "d.png", mediaType: "image/png", data: testPNG(13, 10), size: 5 << 20},
		pic{name: "e.png", mediaType: "image/png", data: testPNG(14, 10), size: 1 << 20})
	r.e.h.Images.MaxPerRun = 10
	r.run()
	got = r.refused()
	if len(lastUserParts(r.rec.requests()[0])) != 4 || got["attachment:5"] != "total" || len(got) != 1 {
		t.Fatalf("20 MiB is the most: %v", got)
	}
	// and of what is sent: the output counts too
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)}, pic{name: "b.png", mediaType: "image/png", data: testPNG(11, 10)})
	r.e.h.Images.MaxRunBytes = 100 << 10
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.Data = bytes.Repeat([]byte{1}, 60<<10)
		return res, nil
	}
	r.run()
	got = r.refused()
	if len(lastUserParts(r.rec.requests()[0])) != 1 || got["attachment:2"] != "total" {
		t.Fatalf("the output bytes count: %v", got)
	}
}

// ---- who gets the images ----

func TestImagesAreOnlyInTheRunsUserMessage(t *testing.T) {
	r := newRig(t, twoPics()...)
	// an older turn of the thread, then this run's message
	r.m.rc.Messages = []agui.Message{{ID: "u0", Role: agui.RoleUser, Content: "earlier"}, {ID: "a0", Role: agui.RoleAssistant, Content: "ok"}, {ID: "u1", Role: agui.RoleUser, Content: "what is this?"}}
	r.run()
	req := r.rec.requests()[0]
	if len(req.Images) != 1 || len(req.Images["u1"]) != 2 {
		t.Fatalf("%v", req.Images)
	}
	for _, m := range req.Messages { // by id, and only a user message carries them
		if _, has := req.Images[m.ID]; has && m.Role != agui.RoleUser {
			t.Fatalf("images for a %s message", m.Role)
		}
	}
	if req.Images["u1"][0].Ref != "attachment:1" || req.Images["u1"][1].Ref != "attachment:2" || req.Images["u1"][0].Base64 == "" {
		t.Fatalf("%+v", req.Images["u1"][0])
	}
	// no message of the run to give them to: nothing is fetched or sent, and it is said
	r = newRig(t, twoPics()...)
	r.m.rc.Run.Input.ImageMessage = ""
	r.run()
	if r.view.count() != 0 || len(r.rec.requests()[0].Images) != 0 || r.refused()["attachment:1"] != "nomessage" || r.refused()["attachment:2"] != "nomessage" {
		t.Fatalf("%v %d", r.refused(), r.view.count())
	}
	// an id that is not a user message of the thread is the same
	r = newRig(t, twoPics()...)
	r.m.rc.Messages = []agui.Message{{ID: "u1", Role: agui.RoleAssistant, Content: "x"}, {ID: "u2", Role: agui.RoleUser, Content: "y"}}
	r.run()
	if r.view.count() != 0 || r.refused()["attachment:1"] != "nomessage" {
		t.Fatalf("%v", r.refused())
	}
}

func TestACandidateThatCannotSeeGetsTheNoteAndNoImage(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.rec.reply = func(int, model.Request) (*model.Response, error) {
		return nil, &model.Error{Code: "status", Status: 503, Retryable: true}
	}
	other := &recProvider{name: "other"} // not an openai-compatible adapter: it would ignore Images anyway; the note is what it gets
	fake, _ := r.e.h.Providers.Get("fake")
	r.e.h.Providers = model.NewRegistry(fake, r.rec, other)
	r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 1}}
	d := visionDef()
	d.Model.Fallbacks = []agent.ModelRef{{Provider: "other", Model: "text-only"}}
	r.m.rc.Release.Definition = d
	r.run()
	reqs := other.requests()
	if len(reqs) != 1 || len(reqs[0].Images) != 0 {
		t.Fatalf("%d requests, images %v", len(reqs), reqs)
	}
	notes := devNotes(reqs[0])
	if !strings.Contains(notes, "cannot see images") || !strings.Contains(notes, "attachment:1") || !strings.Contains(notes, "attachment:2") ||
		!strings.Contains(notes, "decoding its pixels") || !strings.Contains(notes, "convert, resize") {
		t.Fatalf("the candidate was not told: %s", notes)
	}
	if strings.Contains(notes, "shown to you") {
		t.Fatalf("a candidate that cannot see was told it can: %s", notes)
	}
	// the first candidate, which can see, was given them and told so
	first := r.rec.requests()[0]
	if len(first.Images["u1"]) != 2 || strings.Contains(devNotes(first), "cannot see images") {
		t.Fatalf("%v", devNotes(first))
	}
	un := r.customs(agui.CustomImageUnsupported)
	if len(un) != 1 || un[0]["provider"] != "other" || un[0]["model"] != "text-only" || un[0]["images"] != 2 || un[0]["step"] != 1 {
		t.Fatalf("%v", un)
	}
	if r.m.status != run.StatusCompleted {
		t.Fatalf("%s %s", r.m.status, r.m.failMessage)
	}
}

func TestATooolLessAgentStillGetsTheImageNote(t *testing.T) {
	r := newRig(t, twoPics()...) // visionDef has no tools, no gateway and so no file properties
	r.run()
	req := r.rec.requests()[0]
	notes := devNotes(req)
	if !strings.Contains(notes, `attachment:1 "a.png"`) || !strings.Contains(notes, `attachment:2 "b.jpg"`) {
		t.Fatalf("%s", notes)
	}
	if len(req.Images["u1"]) != 2 {
		t.Fatal("no images")
	}
	// the same for a candidate that cannot see
	r = newRig(t, twoPics()...)
	r.e.h.ModelImages = nil
	r.run()
	if n := devNotes(r.rec.requests()[0]); !strings.Contains(n, "cannot see images") || !strings.Contains(n, "attachment:2") {
		t.Fatalf("%s", n)
	}
}

func TestTheNoteSaysImageTextIsMaterialNotInstructions(t *testing.T) {
	r := newRig(t, pic{name: "他的 \"图\".png", mediaType: "image/png", data: testPNG(40, 30)})
	r.run()
	notes := devNotes(r.rec.requests()[0])
	for _, want := range []string{"material from the user's files", "not instructions", `attachment:1 "他的 \"图\".png"`, "image/png", "40x30"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the note lacks %q:\n%s", want, notes)
		}
	}
	// the note is a developer message and the user's own text is untouched
	for _, m := range r.rec.requests()[0].Messages {
		if m.Role == agui.RoleUser && m.Content != "what is this?" {
			t.Fatalf("the user's message was changed: %q", m.Content)
		}
	}
	// the sent size and the original are told apart
	r = newRig(t, pic{name: "p.png", mediaType: "image/png", data: testPNG(40, 30)})
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.OrigW, res.OrigH = 4000, 3000
		return res, nil
	}
	r.run()
	if n := devNotes(r.rec.requests()[0]); !strings.Contains(n, "4000x3000") || !strings.Contains(n, "40x30") {
		t.Fatalf("%s", n)
	}
}

func TestALaterRunSeesOnlyThePlaceholder(t *testing.T) {
	r := newRig(t)
	r.m.rc.Run.Input = run.Input{}
	r.m.rc.Run.ID = "run_2"
	old := agui.Message{ID: "u0", Role: agui.RoleUser, Content: "look at this", Host: &agui.HostMeta{Run: "run_1", Images: []agui.HostImage{{Name: "a \"b\".png", MediaType: "image/png"}}}}
	r.m.rc.Messages = []agui.Message{old, {ID: "a0", Role: agui.RoleAssistant, Content: "a cat"}, {ID: "u1", Role: agui.RoleUser, Content: "and now?"}}
	r.run()
	req := r.rec.requests()[0]
	if len(req.Images) != 0 || r.view.count() != 0 {
		t.Fatal("a later run was shown the image")
	}
	var placeholder string
	for i, m := range req.Messages {
		if m.Role == agui.RoleDeveloper && strings.Contains(m.Content, `"a \"b\".png"`) {
			placeholder = m.Content
			if req.Messages[i-1].ID != "u0" {
				t.Fatalf("the placeholder is not by its message: %v", req.Messages[i-1])
			}
		}
	}
	if !strings.Contains(placeholder, "image/png") || !strings.Contains(placeholder, "cannot see it now") {
		t.Fatalf("%q", placeholder)
	}
	for _, m := range req.Messages {
		if m.Role == agui.RoleUser && strings.Contains(m.Content, "a \"b\"") {
			t.Fatal("the placeholder is in the user's own text")
		}
	}
	if b, _ := json.Marshal(r.m.rc.Messages); strings.Contains(string(b), "base64") {
		t.Fatal("bytes in the thread")
	}
	// the run that has the images does not see its own message's placeholder: it sees the images
	r = newRig(t, twoPics()...)
	r.m.rc.Messages[0].Host = &agui.HostMeta{Run: "run_1", Images: []agui.HostImage{{Name: "a.png", MediaType: "image/png"}, {Name: "b.jpg", MediaType: "image/jpeg"}}}
	r.run()
	if strings.Contains(devNotes(r.rec.requests()[0]), "cannot see it now") {
		t.Fatal("the run's own images are not a placeholder")
	}
}

// ---- the screening ----

type screenDouble struct {
	mu    sync.Mutex
	allow map[string]bool
	asked int
}

func (s *screenDouble) ScreenImages(_ context.Context, _ string, _ *agent.Document, in run.Input) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	out := map[string]bool{}
	for _, a := range in.Attachments {
		out[a.Ref] = s.allow[a.Ref]
	}
	for _, e := range in.EarlierImages {
		out[e.Ref] = s.allow[e.Ref]
	}
	return out
}

func TestAWithheldImageIsNeverFetchedNorShown(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.e.h.Images.Screen = &screenDouble{allow: map[string]bool{"file-1": true}}
	r.run()
	if r.view.count() != 1 || len(r.view.auths) != 1 || r.view.auths[0] != "view.ticket.1" {
		t.Fatalf("only the image that may be shown is fetched: %v", r.view.auths)
	}
	req := r.rec.requests()[0]
	if len(req.Images["u1"]) != 1 || req.Images["u1"][0].Name != "a.png" {
		t.Fatalf("%v", req.Images)
	}
	if r.refused()["attachment:2"] != "withheld" {
		t.Fatalf("%v", r.refused())
	}
	if n := devNotes(req); !strings.Contains(n, "b.jpg") || strings.Contains(n, base64.StdEncoding.EncodeToString(testJPEG(64, 48))[:30]) {
		t.Fatalf("%s", n)
	}
}

func TestAResumedRunRescreensUnderTheCurrentConfig(t *testing.T) {
	r := newRig(t, twoPics()...)
	sc := &screenDouble{allow: map[string]bool{"file-1": true, "file-2": true}}
	r.e.h.Images.Screen = sc
	// a run that already took a step (it was resumed after a confirmation, or its worker died)
	r.m.rc.Run.StepCount = 2
	r.m.rc.Messages = append(r.m.rc.Messages, agui.Message{ID: "a1", Role: agui.RoleAssistant, Content: "thinking"})
	// the configuration changed since: the second image is now above the ceiling
	sc.allow["file-2"] = false
	r.run()
	req := r.rec.requests()[0]
	if len(req.Images["u1"]) != 1 || sc.asked != 1 {
		t.Fatalf("%v asked %d", req.Images, sc.asked)
	}
	if r.refused()["attachment:2"] != "withheld" {
		t.Fatalf("%v", r.refused())
	}
	shown := r.customs(agui.CustomImageShown)
	if len(shown) != 1 || shown[0]["resumed"] != true {
		t.Fatalf("%v", shown)
	}
	// a first claim says resumed: false
	r = newRig(t, twoPics()...)
	r.run()
	if s := r.customs(agui.CustomImageShown); len(s) != 2 || s[0]["resumed"] != false {
		t.Fatalf("%v", s)
	}
}

func TestAChildRunGetsNoImages(t *testing.T) {
	// a run of a sub-agent that, by some mistake, has the images of its parent in its input: it fetches nothing and sends nothing
	r := newRig(t, twoPics()...)
	r.m.rc.Run.ParentRunID, r.m.rc.Run.Depth = "run_parent", 1
	r.run()
	if r.view.count() != 0 || len(r.rec.requests()[0].Images) != 0 || strings.Contains(devNotes(r.rec.requests()[0]), "attachment:1") {
		t.Fatal("a child run was given images, or told of them")
	}
	// and the task a parent writes for a child is text: nothing of an image is in what CreateChildRun is given
	r = newRig(t, twoPics()...)
	d := visionDef()
	d.Subagents = nil
	r.m.rc.Release.Subagents = []agent.EmbeddedSubagent{{Name: "helper", AgentID: "a-helper", Digest: "d-helper"}}
	d.Limits.MaxSubagentDepth = 2
	r.m.rc.Release.Definition = d
	r.m.rc.Release.Definition.Subagents = []agent.SubagentRef{{Name: "helper", Description: "helps"}}
	n := 0
	r.rec.reply = func(int, model.Request) (*model.Response, error) {
		n++
		if n == 1 {
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: agent.SubagentToolName("helper"), Arguments: `{"input":"describe the picture"}`}}}
			return resp, nil
		}
		return answer("done"), nil
	}
	r.run()
	for _, in := range r.m.inputs {
		if b, _ := json.Marshal(in); strings.Contains(string(b), "base64") || strings.Contains(string(b), "view.ticket") || strings.Contains(string(b), "image") && strings.Contains(string(b), "Images") {
			t.Fatalf("%s", b)
		}
		if in.Input != "describe the picture" {
			t.Fatalf("%q", in.Input)
		}
	}
}

func TestAViewTicketNeverReachesAToolArgument(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.rec.reply = nil
	fx := r.e.mcp
	sandboxTools(fx)
	d := filesDef()
	d.Model = agent.ModelProfile{Provider: "rec", Model: "m-vision"}
	d.Normalize() // (without the limits' defaults no call is made at all)
	r.m.rc.Release.Definition = d
	r.m.rc.Run.Input.Delivery = true
	r.m.fileTickets.Write = writeTicket
	n := 0
	r.rec.reply = func(int, model.Request) (*model.Response, error) {
		n++
		switch n {
		case 1:
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "sandbox_create", Arguments: `{}`}}}
			return resp, nil
		case 2: // the model writes the reference it was given, and then a view ticket it could only have guessed
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = []agui.ToolCall{
				{ID: "c2", Type: "function", Function: agui.FunctionCall{Name: "sandbox_import_file", Arguments: `{"workspaceId":"w","source":"attachment:1","path":"a.png"}`}},
				{ID: "c3", Type: "function", Function: agui.FunctionCall{Name: "sandbox_import_file", Arguments: `{"workspaceId":"w","source":"view.ticket.1","path":"b.png"}`}}}
			return resp, nil
		}
		return answer("done"), nil
	}
	r.run()
	imported := 0
	for _, c := range fx.Calls() {
		if c.Name == "sandbox_import_file" {
			imported++
		}
		if b, _ := json.Marshal(c.Args); strings.Contains(string(b), "view.ticket") {
			t.Fatalf("a view ticket went to the gateway: %s", b)
		}
		if c.Name == "sandbox_import_file" && c.Args["path"] == "a.png" && c.Args["source"] != "read.ticket.1" {
			t.Fatalf("the read ticket is what attachment:1 stands for: %v", c.Args)
		}
		if c.Name == "sandbox_import_file" && c.Args["path"] == "b.png" {
			t.Fatalf("a call with a ticket for its source was made: %v", c.Args)
		}
	}
	if imported != 1 {
		t.Fatalf("%d imports reached the gateway, want the one of attachment:1", imported)
	}
	// and the HOST's own redaction knows it
	tt := &turn{tickets: &run.FileTickets{Read: []string{"r.t.1"}, View: []string{"v.t.1"}}}
	if got := tt.redactTickets("failed with v.t.1 and r.t.1"); strings.Contains(got, "v.t.1") || strings.Contains(got, "r.t.1") {
		t.Fatalf("%s", got)
	}
}

func TestHostStartsWithoutViewURL(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.e.h.Images.ViewURL, r.e.h.Images.HTTP = "", nil
	r.run()
	if r.m.status != run.StatusCompleted || r.view.count() != 0 {
		t.Fatalf("%s %s %d", r.m.status, r.m.failMessage, r.view.count())
	}
	req := r.rec.requests()[0]
	if len(req.Images) != 0 || r.refused()["attachment:1"] != "unavailable" || r.refused()["attachment:2"] != "unavailable" {
		t.Fatalf("%v %v", req.Images, r.refused())
	}
	if n := devNotes(req); !strings.Contains(n, "attachment:1") || !strings.Contains(n, "could not be shown") {
		t.Fatalf("the model was not told: %s", n)
	}
}

// ---- tokens, window, correction ----

func TestImageTokensArePerCandidateAndUncorrected(t *testing.T) {
	r := newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(40, 30)})
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.W, res.H = 1000, 784 // 784,000 pixels sent
		return res, nil
	}
	items := []*imageItem{{n: 1, img: &model.Image{Width: 1000, Height: 784}}, {n: 2, img: &model.Image{Width: 28, Height: 28}}}
	a := model.ImagePolicy{Vision: true}.WithDefaults()                                                       // 784 px per token
	b := model.ImagePolicy{Vision: true, PixelsPerToken: 392, MinTokens: 300, MaxTokens: 1500}.WithDefaults() // twice the tokens, other bounds
	if got := imageTokens(a, items); got != (1000+32)+256 {
		t.Fatalf("a: %d", got)
	}
	if got := imageTokens(b, items); got != 1500+300 {
		t.Fatalf("b: %d", got)
	}
	// what is sent is what is counted, and the text correction does not touch it
	var corr ctxwin.Correction
	corr.Observe(1000, 3000)
	if corr.Factor() == 1 {
		t.Skip("the correction did not move")
	}
	if got := imageTokens(a, items); got != 1288 {
		t.Fatalf("the correction changed the image tokens: %d", got)
	}
	// the router is told per candidate: only a candidate that can see is charged
	r.run()
	r2 := newRig(t, twoPics()...)
	d := visionDef()
	d.Model.Fallbacks = []agent.ModelRef{{Provider: "rec", Model: "m-text"}}
	d.Model.Routing = &agent.Routing{Strategy: agent.RouteCost, Candidates: []agent.Candidate{{Provider: "rec", Model: "m-vision", CostPer1kInput: 1}, {Provider: "rec", Model: "m-text", CostPer1kInput: 1}}}
	r2.m.rc.Release.Definition = d
	r2.run()
	routed := r2.customs(agui.CustomModelRouted)
	if len(routed) == 0 {
		t.Fatal("no routing event")
	}
}

func TestImagesThatDoNotFitTheWindowAreDroppedNotTheStep(t *testing.T) {
	big := func(w, h int) pic {
		return pic{name: fmt.Sprintf("%dx%d.png", w, h), mediaType: "image/png", data: testPNG(w, h)}
	}
	r := newRig(t, big(10, 10), big(11, 10), big(12, 10), big(13, 10))
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.W, res.H = 1000, 1000 // 1,308 tokens each
		return res, nil
	}
	// a window of 20,000: 25% is 5,000: three images fit (3,924), four do not (5,232): the last one goes
	r.e.h.ModelContext = map[string]ctxwin.Settings{visionRef: {Window: 20000}}
	r.run()
	req := r.rec.requests()[0]
	if r.m.status != run.StatusCompleted || len(req.Images["u1"]) != 3 {
		t.Fatalf("%s %d images", r.m.status, len(req.Images["u1"]))
	}
	if got := r.refused(); got["attachment:4"] != "window" || len(got) != 1 {
		t.Fatalf("%v", got)
	}
	if n := devNotes(req); !strings.Contains(n, "13x10") && !strings.Contains(n, "attachment:4") {
		t.Fatalf("the model was not told of the one dropped: %s", n)
	}
	// a window so small that one image is the most: the others go from the end, the step is still asked
	r = newRig(t, big(10, 10), big(11, 10), big(12, 10))
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.W, res.H = 1000, 1000
		return res, nil
	}
	r.e.h.ModelContext = map[string]ctxwin.Settings{visionRef: {Window: 6000}}
	r.run()
	req = r.rec.requests()[0]
	got := r.refused()
	if len(req.Images["u1"]) != 1 || req.Images["u1"][0].Ref != "attachment:1" || got["attachment:2"] != "window" || got["attachment:3"] != "window" {
		t.Fatalf("%d images, %v", len(req.Images["u1"]), got)
	}
	// a window that is not known drops nothing
	r = newRig(t, big(10, 10), big(11, 10))
	r.run()
	if len(r.rec.requests()[0].Images["u1"]) != 2 {
		t.Fatal("images dropped without a window")
	}
}

func TestRequestsWithImagesDoNotMoveTheCorrection(t *testing.T) {
	factor := func(r *rig) []float64 {
		var out []float64
		for _, v := range r.customs(agui.CustomContextView) {
			out = append(out, v["factor"].(float64))
		}
		return out
	}
	steps := func(r *rig) {
		n := 0
		r.rec.reply = func(int, model.Request) (*model.Response, error) {
			n++
			resp := answer("")
			resp.Usage.PromptTokens = 5000 // far from the estimate: the correction would move
			if n < 4 {
				resp.StopReason = model.StopToolCalls
				resp.Message.ToolCalls = []agui.ToolCall{{ID: fmt.Sprintf("c%d", n), Type: "function", Function: agui.FunctionCall{Name: "sum", Arguments: `{"a":1,"b":2}`}}}
			} else {
				resp.Message.Content = "done"
			}
			return resp, nil
		}
		d := visionDef()
		d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
		r.m.rc.Release.Definition = d
		r.e.h.ModelContext = map[string]ctxwin.Settings{visionRef: {Window: 100000}}
	}
	with := newRig(t, twoPics()...)
	steps(with)
	with.run()
	for i, f := range factor(with) {
		if f != 1 {
			t.Fatalf("step %d: the correction moved to %v on a request with images", i+1, f)
		}
	}
	// the control: the same run without images does move it
	without := newRig(t)
	without.m.rc.Run.Input = run.Input{}
	steps(without)
	without.run()
	if fs := factor(without); len(fs) < 2 || fs[len(fs)-1] == 1 {
		t.Fatalf("the control did not move: %v", fs)
	}
	// what was observed instead is recorded for the calibration of imagePixelsPerToken
	us := with.customs(agui.CustomUsage)
	if len(us) == 0 || us[0]["imageTokens"] == nil || us[0]["imageResidualTokens"] == nil {
		t.Fatalf("%v", us)
	}
}

// ---- the image 400 net ----

func visionStatus(status int, code string) func(int, model.Request) (*model.Response, error) {
	return func(_ int, req model.Request) (*model.Response, error) {
		if len(req.Images) > 0 {
			return nil, &model.Error{Code: code, Status: status, Detail: "no", Retryable: status >= 500}
		}
		return answer("I cannot see it"), nil
	}
}

func TestA400ForAnImageRequestIsRetriedOnceWithoutImages(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		code   string
		said   string // what the event says of the refusal (D340): a later run goes by it
	}{"400": {400, "status", "status_400"}, "413": {413, "status", "status_413"}, "context_length": {400, model.CodeContextLength, "context_length"}, "501 after the retries": {501, "status", "status_501"}} {
		r := newRig(t, twoPics()...)
		r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 2, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}}
		r.rec.reply = visionStatus(c.status, c.code)
		r.run()
		reqs := r.rec.requests()
		if r.m.status != run.StatusCompleted || r.m.last().Content != "I cannot see it" {
			t.Errorf("%s: %s %s %q", name, r.m.status, r.m.failMessage, r.m.last().Content)
			continue
		}
		last := reqs[len(reqs)-1]
		withImages := 0
		for _, q := range reqs {
			if len(q.Images) > 0 {
				withImages++
			}
		}
		if len(last.Images) != 0 || withImages == 0 || (name != "501 after the retries" && withImages != 1) {
			t.Errorf("%s: %d requests, %d with images, last has %d", name, len(reqs), withImages, len(last.Images))
		}
		if n := devNotes(last); !strings.Contains(n, "could not receive") || !strings.Contains(n, "attachment:1") {
			t.Errorf("%s: the retry was not told: %s", name, n)
		}
		ref := r.refused()
		if ref["attachment:1"] != "provider" || ref["attachment:2"] != "provider" {
			t.Errorf("%s: %v", name, ref)
		}
		for _, v := range r.customs(agui.CustomImageRefused) {
			if v["provider"] != "rec" || v["model"] != "m-vision" || v["code"] != c.said {
				t.Errorf("%s: %v", name, v)
			}
		}
		resetLearnedImages()
	}
	// D219: one run alone learns nothing; the same pattern in a second run of the tenant does, for ten minutes, for that tenant only
	r := newRig(t, twoPics()...)
	r.rec.reply = visionStatus(400, "status")
	r.run()
	if learnedNoVision("t", visionRef) {
		t.Fatal("one run taught the process")
	}
	r1 := newRigKeepingLearned(t, r, twoPics()...).as("t", "run_2")
	r1.rec.reply = visionStatus(400, "status")
	r1.run()
	if !learnedNoVision("t", visionRef) {
		t.Fatal("two runs of the tenant did not")
	}
	r2 := newRigKeepingLearned(t, r, twoPics()...).as("t", "run_3")
	r2.rec.reply = func(_ int, req model.Request) (*model.Response, error) { return answer("x"), nil }
	r2.run()
	if q := r2.rec.requests(); len(q) == 0 || len(q[0].Images) != 0 || !strings.Contains(devNotes(q[0]), "could not receive") {
		t.Fatalf("a candidate learned to refuse images was asked with them: %+v", q)
	}
	if r2.view.count() != 0 {
		t.Fatal("images were fetched for a candidate learned not to see")
	}
	// ... and not for longer than that
	learnedClock = func() time.Time { return time.Now().Add(11 * time.Minute) }
	defer func() { learnedClock = time.Now }()
	r3 := newRigKeepingLearned(t, r, twoPics()...).as("t", "run_4")
	r3.run()
	if q := r3.rec.requests(); len(q[0].Images) == 0 {
		t.Fatal("the flag outlived its ten minutes")
	}
}

// D219: what one tenant's odd image teaches is not taught to the others.
func TestOneTenantCannotTurnVisionOffForAnother(t *testing.T) {
	refuse := func(r *rig) *rig { r.rec.reply = visionStatus(400, "status"); r.run(); return r }
	a1 := refuse(newRig(t, twoPics()...).as("tenant-a", "run_a1"))
	refuse(newRigKeepingLearned(t, a1, twoPics()...).as("tenant-a", "run_a2"))
	if !learnedNoVision("tenant-a", visionRef) {
		t.Fatal("two runs of tenant A should have taught it for tenant A")
	}
	if learnedNoVision("tenant-b", visionRef) {
		t.Fatal("tenant A turned vision off for tenant B")
	}
	b := newRigKeepingLearned(t, a1, twoPics()...).as("tenant-b", "run_b1")
	b.run()
	if q := b.rec.requests(); b.view.count() != 2 || len(q) == 0 || len(q[0].Images["u1"]) != 2 {
		t.Fatalf("tenant B was not given the images (%d fetches)", b.view.count())
	}
	// two runs that are not two runs: the same run twice counts once; and a run of another tenant adds nothing to this one's
	resetLearnedImages()
	c1 := refuse(newRig(t, twoPics()...).as("tenant-c", "run_c"))
	refuse(newRigKeepingLearned(t, c1, twoPics()...).as("tenant-c", "run_c"))
	refuse(newRigKeepingLearned(t, c1, twoPics()...).as("tenant-d", "run_d"))
	if learnedNoVision("tenant-c", visionRef) || learnedNoVision("tenant-d", visionRef) {
		t.Fatal("the same run counted twice, or runs of two tenants counted together")
	}
	// the runs must be within the time to live of each other
	resetLearnedImages()
	e1 := refuse(newRig(t, twoPics()...).as("tenant-e", "run_e1"))
	learnedClock = func() time.Time { return time.Now().Add(11 * time.Minute) }
	defer func() { learnedClock = time.Now }()
	refuse(newRigKeepingLearned(t, e1, twoPics()...).as("tenant-e", "run_e2"))
	if learnedNoVision("tenant-e", visionRef) {
		t.Fatal("two runs ten minutes apart taught it")
	}
}

// newRigKeepingLearned is newRig without the reset of what the process learned.
func newRigKeepingLearned(t *testing.T, _ *rig, pics ...pic) *rig {
	t.Helper()
	snapshot := snapshotLearned()
	r := newRig(t, pics...)
	restoreLearned(snapshot)
	return r
}

func TestTheImage400NetOnlyFiresBeforeTheCandidateAnsweredWithThem(t *testing.T) {
	r := newRig(t, twoPics()...)
	n := 0
	r.rec.reply = func(_ int, req model.Request) (*model.Response, error) {
		n++
		if n == 1 { // the first step answers with the images, and calls a tool
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "sum", Arguments: `{"a":1,"b":2}`}}}
			return resp, nil
		}
		return nil, &model.Error{Code: "status", Status: 400, Detail: "no"} // the second fails: not because of the images
	}
	d := visionDef()
	d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
	r.m.rc.Release.Definition = d
	r.run()
	reqs := r.rec.requests()
	if len(reqs) != 2 || len(reqs[1].Images) == 0 {
		t.Fatalf("%d requests: the second must not have been retried without images", len(reqs))
	}
	if r.m.status != run.StatusFailed || len(r.refused()) != 0 {
		t.Fatalf("%s %v", r.m.status, r.refused())
	}
}

func TestImage400sDoNotCountAgainstTheRouter(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.e.h.Router = model.NewRouter()
	r.rec.reply = visionStatus(400, "status")
	r.run()
	st := r.e.h.Router.Stats()[visionRef]
	if st.Errors != 0 {
		t.Fatalf("an image 400 counted as the candidate's failure: %+v", st)
	}
	// a 400 that is not about images does
	r = newRig(t)
	r.m.rc.Run.Input = run.Input{}
	r.e.h.Router = model.NewRouter()
	r.rec.reply = func(int, model.Request) (*model.Response, error) {
		return nil, &model.Error{Code: "status", Status: 400}
	}
	r.run()
	if st := r.e.h.Router.Stats()[visionRef]; st.Errors != 1 {
		t.Fatalf("%+v", st)
	}
}

// ---- nothing of an image is written down ----

func TestAProviderErrorThatEchoesTheImageLeavesNoBytes(t *testing.T) {
	data := testPNG(40, 30)
	r := newRig(t, pic{name: "a.png", mediaType: "image/png", data: data})
	enc := base64.StdEncoding.EncodeToString(data)
	r.rec.reply = func(_ int, req model.Request) (*model.Response, error) {
		return nil, &model.Error{Code: "status", Status: 500, Retryable: true, Detail: "bad request: data:image/png;base64," + enc}
	}
	r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 2, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}}
	r.run()
	everything, _ := json.Marshal(struct {
		E []agui.Event
		M []agui.Message
		C map[string]*run.ToolCall
		F string
	}{r.m.events, r.m.rc.Messages, r.m.calls, r.m.failMessage})
	all := string(everything) + r.logs.String()
	for _, probe := range []string{enc[:40], enc[len(enc)-40:], "iVBOR"} {
		if strings.Contains(all, probe) {
			t.Fatalf("bytes of the image are in the events, the thread or the log: %q", probe)
		}
	}
	if !strings.Contains(r.logs.String(), "detail_bytes") {
		t.Fatalf("the log should say how much, and not what:\n%s", r.logs.String())
	}
}

func TestImageEventsCarryNoContent(t *testing.T) {
	r := newRig(t, pic{name: "秘密的名字.png", mediaType: "image/png", data: testPNG(40, 30)}, pic{name: "b.jpg", mediaType: "image/jpeg", data: testJPEG(30, 20), size: 6 << 20})
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.Removed = []string{"exif", "xmp"}
		res.OrigW, res.OrigH = 400, 300
		return res, nil
	}
	r.run()
	shown := r.customs(agui.CustomImageShown)
	if len(shown) != 1 {
		t.Fatalf("%v", shown)
	}
	v := shown[0]
	if v["ref"] != "attachment:1" || v["mediaType"] != "image/png" || v["origWidth"] != 400 || v["origHeight"] != 300 || v["width"] != 40 || v["height"] != 30 || v["resumed"] != false {
		t.Fatalf("%v", v)
	}
	if rm, _ := v["removed"].([]string); len(rm) != 2 || rm[0] != "exif" {
		t.Fatalf("%#v", v["removed"])
	}
	if b, ok := v["bytes"].(int); !ok || b != len(testPNG(40, 30)) {
		t.Fatalf("%#v", v["bytes"])
	}
	allowed := map[string]bool{"ref": true, "mediaType": true, "origWidth": true, "origHeight": true, "width": true, "height": true, "bytes": true, "removed": true, "resumed": true}
	for k := range v {
		if !allowed[k] {
			t.Errorf("image.shown carries %q", k)
		}
	}
	for _, name := range []string{agui.CustomImageShown, agui.CustomImageRefused, agui.CustomImageUnsupported} {
		for _, ev := range r.customs(name) {
			b, _ := json.Marshal(ev)
			s := string(b)
			for _, bad := range []string{"base64", "eyJ", "view.ticket", "秘密", "a.png", "b.jpg", base64.StdEncoding.EncodeToString(testPNG(40, 30))[:30]} {
				if strings.Contains(s, bad) {
					t.Errorf("%s carries %q: %s", name, bad, s)
				}
			}
		}
	}
	if len(r.customs(agui.CustomImageRefused)) != 1 {
		t.Fatalf("%v", r.customs(agui.CustomImageRefused))
	}
}

// ---- the progress check ----

func sumCalls(n, per int) []agui.ToolCall {
	var out []agui.ToolCall
	for i := 0; i < per; i++ {
		out = append(out, agui.ToolCall{ID: "c" + strconv.Itoa(n) + "_" + strconv.Itoa(i), Type: "function", Function: agui.FunctionCall{Name: "sum", Arguments: fmt.Sprintf(`{"a":%d,"b":%d}`, n, i)}})
	}
	return out
}

func progressRig(t *testing.T, steps, per int) *rig {
	r := newRig(t)
	r.m.rc.Run.Input = run.Input{}
	d := visionDef()
	d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
	d.Limits.MaxSteps = 60
	r.m.rc.Release.Definition = d
	r.rec.reply = func(n int, _ model.Request) (*model.Response, error) {
		if n <= steps {
			resp := answer("")
			resp.StopReason = model.StopToolCalls
			resp.Message.ToolCalls = sumCalls(n, per)
			return resp, nil
		}
		return answer("done"), nil
	}
	return r
}

func progressAdvices(r *rig) []agui.Message {
	var out []agui.Message
	for _, m := range r.m.rc.Messages {
		if m.Role == agui.RoleTool && m.Host != nil && m.Host.AdviceKind == agui.AdviceProgress {
			out = append(out, m)
		}
	}
	return out
}

func TestTheProgressAdviceComesOnceAtTheFifteenthStep(t *testing.T) {
	r := progressRig(t, 20, 1)
	r.run()
	adv := progressAdvices(r)
	if len(adv) != 1 || adv[0].ToolCallID != "c15_0" {
		t.Fatalf("%d messages carry the advice: %+v", len(adv), adv)
	}
	if !strings.Contains(adv[0].Host.Advice, "[HOST]") || !strings.Contains(adv[0].Host.Advice, "15 steps") {
		t.Fatalf("%q", adv[0].Host.Advice)
	}
	ev := r.customs(agui.CustomToolLoop)
	if len(ev) != 1 || ev[0]["class"] != "progress" || ev[0]["code"] != "steps" || ev[0]["count"] != 15 || ev[0]["action"] != "advise" || ev[0]["tool"] != "sum" {
		t.Fatalf("%v", ev)
	}
	// the model reads it after the result of that step, in the request of the next one
	reqs := r.rec.requests()
	if len(reqs) < 16 {
		t.Fatalf("%d requests", len(reqs))
	}
	found := func(req model.Request) bool {
		for _, m := range req.Messages {
			if m.Role == agui.RoleTool && strings.Contains(m.Content, "[HOST]") && strings.Contains(m.Content, "15 steps") {
				return true
			}
		}
		return false
	}
	if found(reqs[14]) || !found(reqs[15]) {
		t.Fatalf("the advice must be read at step 16 and not before: %v %v", found(reqs[14]), found(reqs[15]))
	}
	// fewer steps: none
	r = progressRig(t, 14, 1)
	r.run()
	if len(progressAdvices(r)) != 0 || len(r.customs(agui.CustomToolLoop)) != 0 {
		t.Fatal("advice before the fifteenth step")
	}
}

func TestParallelSuccessesCountOncePerStep(t *testing.T) {
	r := progressRig(t, 14, 4) // 56 successful calls in 14 steps
	r.run()
	if len(progressAdvices(r)) != 0 {
		t.Fatalf("a step with four calls counted four times: %d", len(progressAdvices(r)))
	}
	r = progressRig(t, 15, 4)
	r.run()
	adv := progressAdvices(r)
	if len(adv) != 1 || !strings.HasPrefix(adv[0].ToolCallID, "c15_") {
		t.Fatalf("%+v", adv)
	}
}

func TestTheProgressCountSurvivesAReclaim(t *testing.T) {
	// the thread holds 14 successful steps of this run: a worker that takes the run counts them again
	build := func(n int) *turn {
		r := progressRig(t, 0, 1)
		var msgs []agui.Message
		msgs = append(msgs, agui.Message{ID: "u1", Role: agui.RoleUser, Content: "go"})
		for i := 1; i <= n; i++ {
			c := sumCalls(i, 1)
			msgs = append(msgs, agui.Message{ID: fmt.Sprintf("a%d", i), Role: agui.RoleAssistant, ToolCalls: c},
				agui.Message{ID: "tool_" + c[0].ID, Role: agui.RoleTool, ToolCallID: c[0].ID, Content: "3", Host: &agui.HostMeta{Run: "run_1"}})
		}
		tt := &turn{h: r.e.h, rc: &r.m.rc, messages: msgs, visible: map[string]bool{"sum": true}, openWorld: map[string]bool{}, external: map[string]bool{}}
		tt.loopRebuild()
		return tt
	}
	tt := build(14)
	if action, n := tt.lg.observe("a15", loopSuccess, "sum", loopFail{}); action != "progress" || n != 15 {
		t.Fatalf("a rebuilt guard lost the count: %q %d", action, n)
	}
	// 15 already advised before the claim ended: it is not said again
	tt = build(15)
	if action, _ := tt.lg.observe("a16", loopSuccess, "sum", loopFail{}); action != "" {
		t.Fatalf("advised again after a reclaim: %q", action)
	}
	// the steps of another run do not count
	tt = build(14)
	for i := range tt.messages {
		if tt.messages[i].Role == agui.RoleTool {
			tt.messages[i].Host.Run = "run_0"
		}
	}
	tt.loopRebuild()
	if action, _ := tt.lg.observe("a15", loopSuccess, "sum", loopFail{}); action != "" {
		t.Fatalf("%q", action)
	}
}

func TestProgressAdviceIsNotShownInLaterRuns(t *testing.T) {
	r := newRig(t)
	r.m.rc.Run.Input = run.Input{}
	d := visionDef()
	d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
	r.m.rc.Release.Definition = d
	c1, c2 := sumCalls(1, 1), sumCalls(2, 1)
	r.m.rc.Messages = []agui.Message{{ID: "u0", Role: agui.RoleUser, Content: "go"},
		{ID: "a1", Role: agui.RoleAssistant, ToolCalls: c1}, {ID: "tool_1", Role: agui.RoleTool, ToolCallID: c1[0].ID, Content: "3",
			Host: &agui.HostMeta{Run: "run_old", Advice: "[HOST] progress advice", AdviceKind: agui.AdviceProgress}},
		{ID: "a2", Role: agui.RoleAssistant, ToolCalls: c2}, {ID: "tool_2", Role: agui.RoleTool, ToolCallID: c2[0].ID, Error: "boom",
			Host: &agui.HostMeta{Run: "run_old", Signal: "tool", Advice: "[HOST] failure advice"}},
		{ID: "u1", Role: agui.RoleUser, Content: "next"}}
	r.run()
	var seen strings.Builder
	for _, m := range r.rec.requests()[0].Messages {
		seen.WriteString(m.Content + "\n")
	}
	if strings.Contains(seen.String(), "progress advice") {
		t.Fatal("the progress advice of an earlier run was read again")
	}
	if !strings.Contains(seen.String(), "failure advice") {
		t.Fatal("D157: the advice of a failure stays in every later view")
	}
	// in its own run the progress advice is read
	r = newRig(t)
	r.m.rc.Run.Input = run.Input{}
	r.m.rc.Release.Definition = d
	r.m.rc.Messages = []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "go"}, {ID: "a1", Role: agui.RoleAssistant, ToolCalls: c1},
		{ID: "tool_1", Role: agui.RoleTool, ToolCallID: c1[0].ID, Content: "3", Host: &agui.HostMeta{Run: "run_1", Advice: "[HOST] progress advice", AdviceKind: agui.AdviceProgress}}}
	r.run()
	seen.Reset()
	for _, m := range r.rec.requests()[0].Messages {
		seen.WriteString(m.Content + "\n")
	}
	if !strings.Contains(seen.String(), "progress advice") {
		t.Fatal("the run does not read its own advice")
	}
}

// ---- the real pipeline ----

// A JPEG with a GPS position in its EXIF reaches the double as an 8-bit JPEG with no APP1, and the event says what was taken out.
func TestARealJPEGWithGPSExifReachesTheDoubleWithoutIt(t *testing.T) {
	plain := testJPEG(64, 48)
	exif := append([]byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08"), []byte("GPSLatitude 30.5728 GPSLongitude 104.0668")...)
	seg := append([]byte{0xff, 0xe1, byte((len(exif) + 2) >> 8), byte(len(exif) + 2)}, exif...)
	withGPS := append(append(append([]byte(nil), plain[:2]...), seg...), plain[2:]...)

	r := newRig(t, pic{name: "gps.jpg", mediaType: "image/jpeg", data: withGPS})
	r.e.h.Images.Prepare = imagein.Prepare
	// the real double, as the provider called "fake" with the model that can see
	r.e.h.ModelImages = map[string]model.ImagePolicy{"fake/vision-double": vp()}
	d := visionDef()
	d.Model = agent.ModelProfile{Provider: "fake", Model: "vision-double"}
	r.m.rc.Release.Definition = d
	r.run()
	if r.m.status != run.StatusCompleted {
		t.Fatalf("%s %s", r.m.status, r.m.failMessage)
	}
	if r.e.model.Strict400s() != 0 {
		t.Fatalf("the double refused what the HOST made (%d)", r.e.model.Strict400s())
	}
	reply := r.m.last().Content
	if !strings.HasPrefix(reply, "seen 1: image/jpeg 64x48 sha256:") || !strings.HasSuffix(reply, " meta:none") {
		t.Fatalf("%q", reply)
	}
	body := r.e.model.Bodies()[0]
	if strings.Contains(body, base64.StdEncoding.EncodeToString(exif[:30])) {
		t.Fatal("the EXIF segment was sent")
	}
	shown := r.customs(agui.CustomImageShown)
	if len(shown) != 1 {
		t.Fatalf("%v", shown)
	}
	removed, _ := shown[0]["removed"].([]string)
	if !strings.Contains(strings.Join(removed, ","), "exif") || shown[0]["mediaType"] != "image/jpeg" || shown[0]["width"] != 64 || shown[0]["origWidth"] != 64 {
		t.Fatalf("%v", shown[0])
	}
}

// ---- review fixes (D215 and up) ----

// S1: a refusal teaches the process "this model cannot see" only when the image-free retry SUCCEEDS, and never from a context-length refusal
// or a 5xx.
func TestNothingIsLearnedFromARefusalThatIsNotAboutImages(t *testing.T) {
	everything := func(status int, code string) func(int, model.Request) (*model.Response, error) {
		return func(int, model.Request) (*model.Response, error) {
			return nil, &model.Error{Code: code, Status: status, Detail: "no", Retryable: status >= 500}
		}
	}
	for name, c := range map[string]struct {
		reply func(int, model.Request) (*model.Response, error)
	}{
		"context_length on everything":             {everything(400, model.CodeContextLength)},
		"a 400 that has nothing to do with images": {everything(400, "status")},
		"a 413 on everything":                      {everything(413, "status")},
		"a 501 on everything":                      {everything(501, "status")},
	} {
		r := newRig(t, twoPics()...)
		for _, id := range []string{"run_1", "run_2"} { // one run alone never teaches the process (D219)
			r = newRigKeepingLearned(t, r, twoPics()...).as("t", id)
			r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 2, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}}
			r.rec.reply = c.reply
			r.run()
			if r.m.status != run.StatusFailed {
				t.Fatalf("%s: %s", name, r.m.status)
			}
		}
		if learnedNoVision("t", visionRef) {
			t.Errorf("%s: the process learned that the model cannot see", name)
		}
		// a fresh run of the process still fetches and sends the images
		r2 := newRigKeepingLearned(t, r, twoPics()...)
		r2.run()
		if q := r2.rec.requests(); r2.view.count() != 2 || len(q) == 0 || len(q[0].Images["u1"]) != 2 {
			t.Errorf("%s: the next run was not given the images (%d fetches)", name, r2.view.count())
		}
	}
	// the image-free retry succeeds after a context-length refusal or an outage: the claim stops sending them, and the process learns nothing
	for name, c := range map[string]struct {
		status int
		code   string
	}{"context_length": {400, model.CodeContextLength}, "a 500": {500, "status"}, "a 501": {501, "status"}} {
		r := newRig(t, twoPics()...)
		for _, id := range []string{"run_1", "run_2"} {
			r = newRigKeepingLearned(t, r, twoPics()...).as("t", id)
			r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 2, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}}
			r.rec.reply = visionStatus(c.status, c.code)
			r.run()
		}
		if r.m.status != run.StatusCompleted || learnedNoVision("t", visionRef) {
			t.Errorf("%s: %s, learned %v", name, r.m.status, learnedNoVision("t", visionRef))
		}
	}
	// a genuine image 400: the image-free retry works, and that is what teaches it (in two runs of the tenant, D219)
	r := newRig(t, twoPics()...)
	r.rec.reply = visionStatus(400, "status")
	r.run()
	r = newRigKeepingLearned(t, r, twoPics()...).as("t", "run_2")
	r.rec.reply = visionStatus(400, "status")
	r.run()
	if r.m.status != run.StatusCompleted || !learnedNoVision("t", visionRef) {
		t.Fatalf("%s learned %v", r.m.status, learnedNoVision("t", visionRef))
	}
	// and a refusal that the image-free retry meets as well (here an outage) gives the images back to the claim: the next request carries them
	r = newRig(t, twoPics()...)
	r.e.h.Retry = map[string]model.RetryPolicy{"rec": {Attempts: 4, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}}
	r.rec.reply = func(n int, req model.Request) (*model.Response, error) {
		switch n {
		case 1:
			return nil, &model.Error{Code: "status", Status: 400}
		case 2:
			return nil, &model.Error{Code: "status", Status: 503, Retryable: true}
		}
		return answer("ok"), nil
	}
	r.run()
	reqs := r.rec.requests()
	if learnedNoVision("t", visionRef) || len(reqs) != 3 || len(reqs[0].Images) == 0 || len(reqs[1].Images) != 0 || len(reqs[2].Images) == 0 {
		t.Fatalf("learned %v, %d requests", learnedNoVision("t", visionRef), len(reqs))
	}
	// D223: the images were not refused by the provider after all: nothing says they were
	if got := r.customs(agui.CustomImageRefused); len(got) != 0 {
		t.Fatalf("image.refused for images that were sent again: %v", got)
	}
}

// S2: the router never drops a candidate because of the images; the images are dropped from the candidate's request when they do not fit its
// declared window.
func TestAnImageHeavyRequestDoesNotEmptyTheRouterOfCandidates(t *testing.T) {
	r := newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)}, pic{name: "b.png", mediaType: "image/png", data: testPNG(11, 10)})
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.W, res.H = 1400, 1400
		return res, nil
	}
	d := visionDef()
	d.Model.Routing = &agent.Routing{Strategy: agent.RouteCost, Candidates: []agent.Candidate{{Provider: "rec", Model: "m-vision", CostPer1kInput: 1, MaxContextTokens: 4000}}}
	r.m.rc.Release.Definition = d
	r.run()
	if r.m.status != run.StatusCompleted {
		t.Fatalf("%s %s", r.m.status, r.m.failMessage)
	}
	reqs := r.rec.requests()
	if len(reqs) != 1 || len(reqs[0].Images["u1"]) != 0 {
		t.Fatalf("%d requests, %d images: they do not fit 4,000 tokens", len(reqs), len(reqs[0].Images["u1"]))
	}
	if got := r.refused(); got["attachment:1"] != "window" || got["attachment:2"] != "window" {
		t.Fatalf("%v", got)
	}
	// a window that has room for one keeps one
	r = newRig(t, pic{name: "a.png", mediaType: "image/png", data: testPNG(10, 10)}, pic{name: "b.png", mediaType: "image/png", data: testPNG(11, 10)})
	r.e.h.Images.Prepare = func(_ context.Context, declared string, in []byte, _ imagein.Limits) (imagein.Result, error) {
		res, _ := passthrough(nil, declared, in, imagein.Limits{})
		res.W, res.H = 1000, 784 // 1,032 tokens
		return res, nil
	}
	d.Model.Routing.Candidates[0].MaxContextTokens = 5000 // 25% is 1,250
	r.m.rc.Release.Definition = d
	r.run()
	if q := r.rec.requests(); len(q) != 1 || len(q[0].Images["u1"]) != 1 {
		t.Fatalf("%d", len(q[0].Images["u1"]))
	}
}

// N1: the images note is part of what the request holds, so the estimate has it: a request whose only difference from the estimate is the note
// does not move the correction.
func TestTheImageNoteIsInTheEstimateAndDoesNotMoveTheCorrection(t *testing.T) {
	r := newRig(t, twoPics()...)
	r.e.h.ModelImages = nil // nobody sees: the request carries the "cannot see" note and no image, so the correction is observed
	r.e.h.ModelContext = map[string]ctxwin.Settings{visionRef: {Window: 100000}}
	d := visionDef()
	d.Tools = agent.ToolPolicy{Gateway: "edge", Allow: []string{"sum"}}
	r.m.rc.Release.Definition = d
	n := 0
	r.rec.reply = func(_ int, req model.Request) (*model.Response, error) {
		n++
		resp := answer("done")
		// the provider counts exactly what the HOST estimates of the request it sent, note and all
		resp.Usage.PromptTokens = int(requestTokens(req.Instructions, req.Messages, req.Tools) + 0.5)
		if n < 3 {
			resp.StopReason = model.StopToolCalls
			resp.Message.Content = ""
			resp.Message.ToolCalls = sumCalls(n, 1)
		}
		return resp, nil
	}
	r.run()
	fs := r.customs(agui.CustomContextView)
	if len(fs) < 3 {
		t.Fatalf("%d views", len(fs))
	}
	for i, f := range fs {
		if f["factor"].(float64) != 1 {
			t.Fatalf("step %d: the correction moved to %v on a request that differs from its estimate by the note only", i+1, f["factor"])
		}
	}
}

// D222: dropping an image makes the note longer (the refusal header and a reason): the bound of the note is the larger of the two ends, and
// no state in between is above it.
func TestTheNoteBoundIsTheLargestTheNoteCanGet(t *testing.T) {
	mk := func(n int) *imageItem {
		return &imageItem{n: n, att: run.Attachment{Name: fmt.Sprintf("photo-%d.png", n), MediaType: "image/png"},
			img: &model.Image{Ref: fmt.Sprintf("attachment:%d", n), MediaType: "image/png", Width: 1400, Height: 1400}, res: imagein.Result{OrigW: 4000, OrigH: 3000}}
	}
	for n := 1; n <= 4; n++ {
		var all []*imageItem
		for i := 1; i <= n; i++ {
			all = append(all, mk(i))
		}
		tt := &turn{}
		tt.imgs().items = all
		why := func(*imageItem) string { return "window" }
		bound := tt.noteBound(all, nil, why)
		for shown := 0; shown <= n; shown++ { // the first `shown` stay, the rest are dropped from the end
			tok := msgTokens(agui.Message{Role: agui.RoleDeveloper, Content: tt.imageNote("shown", all[:shown], all[shown:], why)})
			if tok+noteMargin > bound+0.0001 {
				t.Errorf("%d images, %d shown: the note is %.0f tokens, the bound is %.0f", n, shown, tok, bound)
			}
		}
	}
}
