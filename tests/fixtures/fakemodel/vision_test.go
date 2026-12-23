package fakemodel

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// blocks is the known pattern: red, green, blue and yellow quadrants (top left, top right, bottom left, bottom right).
func blocks(w, h int, mod func(*image.RGBA)) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := []color.RGBA{{220, 30, 30, 255}, {30, 200, 30, 255}, {30, 30, 220, 255}, {230, 220, 30, 255}}[(y*2/h)*2+x*2/w]
			m.SetRGBA(x, y, c)
		}
	}
	if mod != nil {
		mod(m)
	}
	return m
}

func pngOf(t *testing.T, m image.Image) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func jpegOf(t *testing.T, m image.Image) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pngChunk inserts a chunk of the given type before IEND.
func pngChunk(t *testing.T, in []byte, typ string, data []byte) []byte {
	i := bytes.LastIndex(in, []byte("IEND")) - 4
	var c bytes.Buffer
	_ = binary.Write(&c, binary.BigEndian, uint32(len(data)))
	c.WriteString(typ)
	c.Write(data)
	_ = binary.Write(&c, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(typ), data...)))
	return append(append(append([]byte(nil), in[:i]...), c.Bytes()...), in[i:]...)
}

func dataURL(mt string, b []byte) string {
	return "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(b)
}

type part = map[string]any

func text(s string) part { return part{"type": "text", "text": s} }
func img(url string) part {
	return part{"type": "image_url", "image_url": map[string]any{"url": url}}
}

func vpost(t *testing.T, s *Server, model string, msgs ...map[string]any) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": model, "messages": msgs, "stream": false})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func vuser(parts ...part) map[string]any { return map[string]any{"role": "user", "content": parts} }

func note(names ...string) map[string]any {
	var b strings.Builder
	for i, n := range names {
		b.WriteString("attachment:" + string(rune('1'+i)) + " " + `"` + n + `"` + " (image/png)\n")
	}
	return map[string]any{"role": "developer", "content": b.String()}
}

func TestVisionModeAssertsImageParts(t *testing.T) {
	good := pngOf(t, blocks(16, 16, nil))
	goodJPEG := jpegOf(t, blocks(32, 32, nil))
	opaqueNRGBA := pngOf(t, &image.NRGBA{Pix: bytes.Repeat([]byte{1, 2, 3, 128}, 16), Stride: 16, Rect: image.Rect(0, 0, 4, 4)})
	gray16 := pngOf(t, image.NewGray16(image.Rect(0, 0, 4, 4)))
	jpegCOM := append([]byte{0xff, 0xd8, 0xff, 0xfe, 0x00, 0x06, 'h', 'i', 'y', 'o'}, goodJPEG[2:]...)
	jpegAPP1 := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0x00, 0x08, 'E', 'x', 'i', 'f', 0, 0}, goodJPEG[2:]...)
	big := pngOf(t, blocks(1800, 1200, nil)) // 2,160,000 pixels: above the 2,000,000 the double allows
	wrongBlocks := pngOf(t, blocks(16, 16, func(m *image.RGBA) {
		m.SetRGBA(4, 4, color.RGBA{0, 0, 0, 255})
		m.SetRGBA(3, 3, color.RGBA{0, 0, 0, 255})
		m.Pix = bytes.Repeat([]byte{128, 128, 128, 255}, 256)
	}))
	cases := []struct {
		name, rule string // rule "" = accepted
		msgs       []map[string]any
	}{
		{"a png after the text", "", []map[string]any{vuser(text("what is this?"), img(dataURL("image/png", good)))}},
		{"a jpeg after the text", "", []map[string]any{vuser(text("what is this?"), img(dataURL("image/jpeg", goodJPEG)))}},
		{"two images", "", []map[string]any{vuser(text("both"), img(dataURL("image/png", good)), img(dataURL("image/jpeg", goodJPEG)))}},
		{"an image before the text", "parts-placement", []map[string]any{vuser(img(dataURL("image/png", good)), text("what is this?"))}},
		{"an image of an earlier user message", "parts-placement", []map[string]any{vuser(text("a"), img(dataURL("image/png", good))), {"role": "assistant", "content": "ok"}, vuser(text("b"))}},
		{"an image in an assistant message", "parts-placement", []map[string]any{vuser(text("a")), {"role": "assistant", "content": []part{text("x"), img(dataURL("image/png", good))}}}},
		{"an image in a developer message", "parts-placement", []map[string]any{{"role": "developer", "content": []part{text("x"), img(dataURL("image/png", good))}}, vuser(text("a"))}},
		{"an image in a tool message", "parts-placement", []map[string]any{vuser(text("a")), {"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "t", "arguments": "{}"}}}}, {"role": "tool", "tool_call_id": "c", "content": []part{text("x"), img(dataURL("image/png", good))}}}},
		{"a url that is not a data url", "data-url", []map[string]any{vuser(text("x"), img("https://example.com/a.png"))}},
		{"base64 that is not", "data-url", []map[string]any{vuser(text("x"), img("data:image/png;base64,@@@@"))}},
		{"a type that is not png or jpeg", "data-url", []map[string]any{vuser(text("x"), img(dataURL("image/gif", good)))}},
		{"a type that does not match the magic bytes", "magic", []map[string]any{vuser(text("x"), img(dataURL("image/jpeg", good)))}},
		{"bytes that do not decode", "decode", []map[string]any{vuser(text("x"), img(dataURL("image/png", good[:len(good)-20])))}},
		{"a png with an alpha channel", "opaque-8bit", []map[string]any{vuser(text("x"), img(dataURL("image/png", opaqueNRGBA)))}},
		{"a 16-bit png", "opaque-8bit", []map[string]any{vuser(text("x"), img(dataURL("image/png", gray16)))}},
		{"a png tEXt chunk", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/png", pngChunk(t, good, "tEXt", []byte("Author\x00me")))))}},
		{"a png eXIf chunk", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/png", pngChunk(t, good, "eXIf", []byte("MM\x00*")))))}},
		{"a png iTXt chunk", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/png", pngChunk(t, good, "iTXt", []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00")))))}},
		{"bytes after IEND", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/png", append(append([]byte(nil), good...), []byte("PK\x03\x04zip")...))))}},
		{"a jpeg comment", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/jpeg", jpegCOM)))}},
		{"a jpeg APP1", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/jpeg", jpegAPP1)))}},
		{"bytes after EOI", "metadata", []map[string]any{vuser(text("x"), img(dataURL("image/jpeg", append(append([]byte(nil), goodJPEG...), 0, 1, 2))))}},
		{"above the pixel limit", "size", []map[string]any{vuser(text("x"), img(dataURL("image/png", big)))}},
		{"blocks as they should be", "", []map[string]any{note("blocks.png"), vuser(text("x"), img(dataURL("image/png", good)))}},
		{"blocks that are not", "pattern", []map[string]any{note("blocks.png"), vuser(text("x"), img(dataURL("image/png", wrongBlocks)))}},
		{"an unnamed image is not checked for a pattern", "", []map[string]any{note("photo.png"), vuser(text("x"), img(dataURL("image/png", wrongBlocks)))}},
	}
	for _, c := range cases {
		s := New()
		code, body := vpost(t, s, "vision-double", c.msgs...)
		switch {
		case c.rule == "" && code != 200:
			t.Errorf("%s: %d %s", c.name, code, body)
		case c.rule != "" && (code != 400 || !strings.Contains(body, "vision_assert:"+c.rule)):
			t.Errorf("%s: %d %s (want vision_assert:%s)", c.name, code, body, c.rule)
		case c.rule != "" && s.Strict400s() != 1:
			t.Errorf("%s: Strict400s %d", c.name, s.Strict400s())
		case c.rule == "" && s.Strict400s() != 0:
			t.Errorf("%s: Strict400s %d", c.name, s.Strict400s())
		}
	}
	// the reply says what was seen
	s := New()
	_, body := vpost(t, s, "vision-double", vuser(text("x"), img(dataURL("image/png", good))))
	var r struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal([]byte(body), &r)
	want := "seen 1: image/png 16x16 sha256:" + sha12(good) + " meta:none"
	if len(r.Choices) != 1 || r.Choices[0].Message.Content != want {
		t.Fatalf("%s\nwant %s", body, want)
	}
	// a model that is not the vision double answers like a text-only API; that is not one of its own assertions
	s = New()
	code, body := vpost(t, s, "fake-1", vuser(text("x"), img(dataURL("image/png", good))))
	if code != 400 || !strings.Contains(body, "image_input_not_supported") || s.Strict400s() != 0 {
		t.Fatalf("%d %s %d", code, body, s.Strict400s())
	}
	// requests without images are untouched
	if code, _ := vpost(t, New(), "fake-1", map[string]any{"role": "user", "content": "plain"}); code != 200 {
		t.Fatal(code)
	}
	// the images the double received are written for the platform's leak scan
	dir := t.TempDir()
	t.Setenv("FAKEMODEL_IMAGE_DIR", dir)
	vpost(t, New(), "vision-double", vuser(text("x"), img(dataURL("image/png", good))))
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) != 1 {
		t.Fatalf("%v", files)
	}
	if b, _ := os.ReadFile(files[0]); !bytes.Equal(b, good) {
		t.Fatal("not the received bytes")
	}
}

func TestTheBodyLogRedactsDataURLs(t *testing.T) {
	raw := pngOf(t, blocks(8, 8, nil))
	u := dataURL("image/png", raw)
	body, _ := json.Marshal(map[string]any{"model": "vision-double", "messages": []any{vuser(text("hi"), img(u), img(dataURL("image/jpeg", []byte("jpegbytes"))))}})
	out := string(RedactDataURLs(body))
	if strings.Contains(out, "base64,iVBOR") || strings.Contains(out, base64.StdEncoding.EncodeToString(raw)[:40]) || strings.Contains(out, "anBlZ2J5dGVz") {
		t.Fatalf("the log holds an image: %s", out)
	}
	if !strings.Contains(out, "data:image/png;base64,["+itoa(len(raw))+" bytes sha256:"+sha12(raw)+"]") || !strings.Contains(out, "data:image/jpeg;base64,[9 bytes sha256:") || !strings.Contains(out, `"text":"hi"`) {
		t.Fatalf("%s", out)
	}
	// and the request body line the double logs is that
	var log bytes.Buffer
	old := LogOut
	LogOut = &log
	defer func() { LogOut = old }()
	t.Setenv(BodyLogEnv, "1")
	vpost(t, New(), "vision-double", vuser(text("x"), img(u)))
	if strings.Contains(log.String(), base64.StdEncoding.EncodeToString(raw)[:40]) || !strings.Contains(log.String(), "bytes sha256:") {
		t.Fatalf("%s", log.String())
	}
	// a large image is not "truncated away": it is redacted first, so the line stays whole
	huge := bytes.Repeat([]byte{7}, 400<<10)
	vpost(t, New(), "vision-double", vuser(text("x"), img(dataURL("image/png", huge))))
	if strings.Contains(log.String(), "request-body-truncated") {
		t.Fatalf("%s", log.String()[len(log.String())-200:])
	}
}

func TestTheRequestBodyLimitIsFortyMiB(t *testing.T) {
	b := bytes.Repeat([]byte{1}, 12<<20) // 16 MiB of base64: above the old 8 MiB limit
	s := New()
	code, body := vpost(t, s, "fake-1", vuser(text("x"), img(dataURL("image/png", b))))
	if code != 400 || !strings.Contains(body, "image_input_not_supported") {
		t.Fatalf("%d %.200s", code, body)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// A run with images can go on to use tools: a user message that starts with "edit " or "call:" gets the scripted flow, with the image
// assertions and the redacted log still applied; the plain message gets "seen".
func TestAMessageThatAsksForAFlowGetsTheFlowAndNotSeen(t *testing.T) {
	good := pngOf(t, blocks(16, 16, nil))
	ask := func(s *Server, txt string, tools bool, data []byte) (int, string) {
		body := map[string]any{"model": "vision-double", "stream": false, "messages": []map[string]any{vuser(text(txt), img(dataURL("image/png", data)))}}
		if tools {
			body["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "echo"}}}
		}
		b, _ := json.Marshal(body)
		srv := httptest.NewServer(s.Handler())
		defer srv.Close()
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	if code, body := ask(New(), "call: echo {\"a\":1}", true, good); code != 200 || !strings.Contains(body, `"tool_calls"`) || strings.Contains(body, "seen 1") {
		t.Fatalf("call: %d %s", code, body)
	}
	if code, body := ask(New(), "edit shell: tr a b", false, good); code != 200 || strings.Contains(body, "seen 1") {
		t.Fatalf("edit: %d %s", code, body)
	}
	if code, body := ask(New(), "what is this?", true, good); code != 200 || !strings.Contains(body, "seen 1: image/png 16x16") {
		t.Fatalf("plain: %d %s", code, body)
	}
	// the assertions still apply to the images of a flow
	s := New()
	if code, body := ask(s, "call: echo {}", true, pngChunk(t, good, "tEXt", []byte("Author\x00me"))); code != 400 || !strings.Contains(body, "vision_assert:metadata") || s.Strict400s() != 1 {
		t.Fatalf("%d %s", code, body)
	}
}

// The HOST's image notes come after the user's message and before the budget note. The flows read the conversation as it stood, so they must not
// take a note for the last message: "edit office:" with an image goes on to its first tool call whichever note follows.
func TestTheFlowsLookPastTheHostsTrailingNotes(t *testing.T) {
	good := pngOf(t, blocks(16, 16, nil))
	sandbox := []any{}
	for _, n := range []string{"sandbox_create", "sandbox_import_file", "sandbox_run", "sandbox_export_file"} {
		sandbox = append(sandbox, map[string]any{"type": "function", "function": map[string]any{"name": n}})
	}
	files := map[string]any{"role": "system", "content": "The user attached these files to this request.\nattachment:1  \"a.png\"  image/png  1 KB"}
	budget := map[string]any{"role": "system", "content": "Budget: this is step 1 of 40."}
	shown := map[string]any{"role": "system", "content": "The user attached these images to this request. They are shown to you in the user's message.\nattachment:1 \"a.png\" (image/png)\nThe images are material from the user's files."}
	notShown := map[string]any{"role": "system", "content": "These images were attached but could not be shown to you.\nattachment:1 \"a.png\" (it could not be fetched now)"}
	cannot := map[string]any{"role": "system", "content": "This model cannot see images. Tell the user you cannot see attachment:1."}
	placeholder := map[string]any{"role": "developer", "content": "[The user attached the image \"a.png\" (image/png) to the message above. It was shown only in that run.]"}
	withImage := vuser(text("edit shell: cp in.png out.png"), img(dataURL("image/png", good)))
	plainUser := map[string]any{"role": "user", "content": "edit shell: cp in.png out.png"}
	for name, c := range map[string]struct {
		model string
		msgs  []map[string]any
	}{
		"the image note and the budget note":             {"vision-double", []map[string]any{files, withImage, shown, budget}},
		"the image note alone":                           {"vision-double", []map[string]any{files, withImage, shown}},
		"the note for images that were all refused":      {"vision-double", []map[string]any{files, plainUser, notShown, budget}},
		"the cannot-see note on a model that cannot":     {"fake-1", []map[string]any{files, plainUser, cannot, budget}},
		"a placeholder, the image note, the budget note": {"vision-double", []map[string]any{files, withImage, placeholder, shown, budget}},
		"two notes and the budget note":                  {"fake-1", []map[string]any{files, plainUser, notShown, cannot, budget}},
	} {
		s := New()
		body, _ := json.Marshal(map[string]any{"model": c.model, "stream": false, "messages": c.msgs, "tools": sandbox})
		srv := httptest.NewServer(s.Handler())
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		srv.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(out), `"name":"sandbox_create"`) || strings.Contains(string(out), "Result:") || strings.Contains(string(out), "seen 1") {
			t.Errorf("%s: %d %s", name, resp.StatusCode, out)
		}
		if s.Strict400s() != 0 {
			t.Errorf("%s: the image assertions refused it", name)
		}
	}
	// the control: the image assertions still run on such a request
	s := New()
	bad := vuser(text("edit shell: x"), img(dataURL("image/png", pngChunk(t, good, "tEXt", []byte("Author\x00me")))))
	body, _ := json.Marshal(map[string]any{"model": "vision-double", "messages": []map[string]any{files, bad, shown, budget}, "tools": sandbox})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(out), "vision_assert:metadata") || s.Strict400s() != 1 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
}

// The images of earlier messages (idp-host D339): only those the HOST's note declares as earlier:N, at most two, each after the text of the user's
// message it came with; every image is judged, and what was seen of them is said apart.
func TestTheDoubleTakesAnEarlierImageOnlyWhenTheNoteDeclaresIt(t *testing.T) {
	good, other := pngOf(t, blocks(16, 16, nil)), pngOf(t, blocks(32, 16, nil))
	old := func(parts ...part) map[string]any { return vuser(append([]part{text("a")}, parts...)...) }
	said := map[string]any{"role": "assistant", "content": "ok"}
	declares := func(names ...string) map[string]any {
		var b strings.Builder
		b.WriteString("These images came with earlier messages of this conversation.\n")
		for i, n := range names {
			b.WriteString("earlier:" + itoa(i+1) + ` "` + n + `" (image/png, original 16x16, sent 16x16)` + "\n")
		}
		return map[string]any{"role": "system", "content": b.String()}
	}
	one, two := img(dataURL("image/png", good)), img(dataURL("image/png", other))
	wrong := img(dataURL("image/png", pngOf(t, blocks(16, 16, func(m *image.RGBA) { m.Pix = bytes.Repeat([]byte{128, 128, 128, 255}, 256) }))))
	for name, c := range map[string]struct {
		rule string
		msgs []map[string]any
	}{
		"one declared":                         {"", []map[string]any{old(one), said, vuser(text("b")), declares("a.png")}},
		"two declared, in two messages":        {"", []map[string]any{old(one), said, old(two), said, vuser(text("b")), declares("b.png", "a.png")}},
		"two declared, in one message":         {"", []map[string]any{old(one, two), said, vuser(text("b")), declares("a.png", "b.png")}},
		"an earlier one beside a new one":      {"", []map[string]any{old(one), said, vuser(text("b"), two), note("n.png"), declares("a.png")}},
		"not declared":                         {"parts-placement", []map[string]any{old(one), said, vuser(text("b")), note("a.png")}},
		"one more than declared":               {"parts-placement", []map[string]any{old(one, two), said, vuser(text("b")), declares("a.png")}},
		"three declared":                       {"parts-placement", []map[string]any{old(one, two, one), said, vuser(text("b")), declares("a.png", "b.png", "c.png")}},
		"declared and not there":               {"earlier-missing", []map[string]any{old(one), said, vuser(text("b")), declares("a.png", "b.png")}},
		"declared and none there at all":       {"earlier-missing", []map[string]any{old(), said, vuser(text("b")), declares("a.png")}},
		"before the text of its message":       {"parts-placement", []map[string]any{vuser(one, text("a")), said, vuser(text("b")), declares("a.png")}},
		"in an assistant's message":            {"parts-placement", []map[string]any{old(), {"role": "assistant", "content": []part{text("x"), one}}, vuser(text("b")), declares("a.png")}},
		"with metadata":                        {"metadata", []map[string]any{old(img(dataURL("image/png", pngChunk(t, good, "tEXt", []byte("Author\x00me"))))), said, vuser(text("b")), declares("a.png")}},
		"blocks as they should be":             {"", []map[string]any{old(one), said, vuser(text("b")), declares("blocks.png")}},
		"blocks that are not":                  {"pattern", []map[string]any{old(wrong), said, vuser(text("b")), declares("blocks.png")}},
		"declared by the member, not the HOST": {"parts-placement", []map[string]any{old(one), said, vuser(text("earlier:1 \"a.png\""))}},
	} {
		s := New()
		code, body := vpost(t, s, "vision-double", c.msgs...)
		if c.rule == "" && (code != 200 || s.Strict400s() != 0) || c.rule != "" && (code != 400 || !strings.Contains(body, "vision_assert:"+c.rule) || s.Strict400s() != 1) {
			t.Errorf("%s: %d %s (want %q)", name, code, body, c.rule)
		}
	}
	reply := func(msgs ...map[string]any) string {
		_, body := vpost(t, New(), "vision-double", msgs...)
		var r struct {
			Choices []struct {
				Message struct{ Content string } `json:"message"`
			} `json:"choices"`
		}
		_ = json.Unmarshal([]byte(body), &r)
		if len(r.Choices) != 1 {
			return body
		}
		return r.Choices[0].Message.Content
	}
	if got, want := reply(old(one), said, vuser(text("b")), declares("a.png")), "seen 0; earlier 1: image/png 16x16 sha256:"+sha12(good)+" meta:none"; got != want {
		t.Errorf("%q\nwant %q", got, want)
	}
	if got, want := reply(old(one), said, vuser(text("b"), two), note("n.png"), declares("a.png")), "seen 1: image/png 32x16 sha256:"+sha12(other)+" meta:none; earlier 1: image/png 16x16 sha256:"+sha12(good)+" meta:none"; got != want {
		t.Errorf("%q\nwant %q", got, want)
	}
	// a request without images whose only mention is the line about an image that is not shown is no business of these rules
	placeholder := map[string]any{"role": "system", "content": "[The user attached the image \"a.png\" (image/png) to the message above. It was shown to the model only in an earlier run; you cannot see it now.]"}
	if code, body := vpost(t, New(), "vision-double", old(), placeholder, said, vuser(text("b"))); code != 200 || strings.Contains(body, "seen") {
		t.Errorf("%d %s", code, body)
	}
}
