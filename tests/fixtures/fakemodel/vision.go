package fakemodel

// The double's vision mode (idp-host D202, design 8.2 as amended by 14.5 and 15.10). The model named VisionModel can see; any other model that
// is sent image parts answers 400 image_input_not_supported, as an API that takes text only does. A request with image parts is held to the
// rules of what the HOST promises to send, and a request that breaks one answers 400 vision_assert:<rule> and counts in Strict400s (a path
// requires it to be 0). The images are really decoded, so what the HOST made is what a model server's decoder would be given. An image of an earlier
// message is taken only when the HOST's note declares it as earlier:N, two at most (D339, D341); it is judged like the others and told apart in the reply.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg" // registered for image.Decode
	_ "image/png"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

// VisionModel is the model name that can see.
const VisionModel = "vision-double"

// MaxRequestBody is the largest request body the double reads: an image of 20 MiB is some 27 MiB in base64.
const MaxRequestBody = 40 << 20

// ImageDirEnv, when set to a directory, makes the double write every image it receives there (for the platform's scan for leaks of image bytes).
const ImageDirEnv = "FAKEMODEL_IMAGE_DIR"

const (
	visionMaxPixels = 2_000_000 // what the HOST's default imageMaxPixels allows
	visionMaxBytes  = 2 << 20   // what the HOST's default maxOutputBytes allows
	tolerance       = 40        // per channel, for the colour blocks
)

type wirePart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// partsOf reads the content of a message: its parts when it is an array, nil otherwise.
func partsOf(content json.RawMessage) []wirePart {
	var parts []wirePart
	if json.Unmarshal(content, &parts) != nil {
		return nil
	}
	return parts
}

// textOfParts is the text parts of a content array, joined.
func textOfParts(content json.RawMessage) string {
	var b strings.Builder
	for _, p := range partsOf(content) {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

var dataURLRE = regexp.MustCompile(`data:(image/[A-Za-z0-9.+-]+);base64,([A-Za-z0-9+/=]+)`)
var noteNameRE = regexp.MustCompile(`(?m)^(attachment|earlier):(\d+) "((?:[^"\\]|\\.)*)"`)

// visionMaxEarlier is how many images of earlier messages a request may show again (idp-host D341).
const visionMaxEarlier = 2

func sha12(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:12]
}

// RedactDataURLs replaces every image data URL of a request body with data:<type>;base64,[<bytes> bytes sha256:<12>], so that a log of the body
// holds no image.
func RedactDataURLs(raw []byte) []byte {
	return dataURLRE.ReplaceAllFunc(raw, func(m []byte) []byte {
		sub := dataURLRE.FindSubmatch(m)
		b, err := base64.StdEncoding.DecodeString(string(sub[2]))
		if err != nil {
			b = sub[2]
		}
		return []byte(fmt.Sprintf("data:%s;base64,[%d bytes sha256:%s]", sub[1], len(b), sha12(b)))
	})
}

var imageSeq atomic.Int64

// vision judges the images of a request. It returns the reply the double gives when the request is one with images that held, or the status and
// body of the refusal.
func (s *Server) vision(req *oaiRequest) (reply string, status int, body any) {
	perMessage := map[int]int{} // message -> how many image parts it has
	found, lastUser := 0, -1
	for i, m := range req.Messages {
		if m.Role == "user" {
			lastUser = i
		}
		for _, p := range partsOf(m.Content) {
			if p.Type == "image_url" {
				perMessage[i]++
				found++
			}
		}
	}
	// the names the HOST's note gave the images, to know which fixture one is, and the images of earlier messages it says are shown again
	names, earlier := map[int]string{}, []string{}
	for _, m := range req.Messages {
		if m.Role == "developer" || m.Role == "system" {
			var c string
			if json.Unmarshal(m.Content, &c) == nil {
				for _, n := range noteNameRE.FindAllStringSubmatch(c, -1) {
					idx, _ := strconv.Atoi(n[2])
					var name string
					if json.Unmarshal([]byte(`"`+n[3]+`"`), &name) != nil {
						continue
					}
					if n[1] == "earlier" {
						earlier = append(earlier, name)
					} else {
						names[idx] = name
					}
				}
			}
		}
	}
	if found == 0 && (len(earlier) == 0 || req.Model != VisionModel) {
		return "", 0, nil
	}
	if req.Model != VisionModel {
		return "", 400, map[string]any{"error": map[string]any{"message": "this model does not accept image input", "type": "invalid_request_error", "code": "image_input_not_supported"}}
	}
	fail := func(rule string) (string, int, any) {
		s.mu.Lock()
		s.strict400s++
		s.mu.Unlock()
		fmt.Fprintf(LogOut, "strict-400 vision_assert:%s\n", rule)
		return "", 400, map[string]any{"error": map[string]any{"message": "vision_assert:" + rule, "type": "invalid_request_error", "code": "vision_assert:" + rule}}
	}
	// placement: in the last user message, and in the earlier ones only what the note declares as earlier:N; always after the text of the message
	older := found - perMessage[lastUser]
	for i := range perMessage {
		if req.Messages[i].Role != "user" {
			return fail("parts-placement")
		}
		seenText, after := false, false
		for _, p := range partsOf(req.Messages[i].Content) {
			seenText = seenText || p.Type == "text" && p.Text != ""
		}
		for _, p := range partsOf(req.Messages[i].Content) {
			if seenText && p.Type == "text" && after {
				return fail("parts-placement") // text after an image
			}
			after = after || p.Type == "image_url"
		}
	}
	switch {
	case older > len(earlier) || older > visionMaxEarlier:
		return fail("parts-placement")
	case older < len(earlier):
		return fail("earlier-missing") // the model was told of an image it was not given
	}
	// judge looks at one image as a model server's decoder would, and says what it is, or the rule it breaks
	judge := func(p wirePart) (desc string, img image.Image, rule string) {
		if p.ImageURL == nil {
			return "", nil, "data-url"
		}
		m := dataURLRE.FindStringSubmatch(p.ImageURL.URL)
		if m == nil || m[0] != p.ImageURL.URL {
			return "", nil, "data-url"
		}
		mt := m[1]
		data, err := base64.StdEncoding.DecodeString(m[2])
		if err != nil || (mt != "image/png" && mt != "image/jpeg") {
			return "", nil, "data-url"
		}
		if dir := os.Getenv(ImageDirEnv); dir != "" {
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04d-%s", imageSeq.Add(1), sha12(data))), data, 0o644)
		}
		isPNG := bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
		isJPEG := bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff})
		if (mt == "image/png") != isPNG || (mt == "image/jpeg") != isJPEG {
			return "", nil, "magic"
		}
		img, format, derr := image.Decode(bytes.NewReader(data))
		if derr != nil || (format == "png") != isPNG {
			return "", nil, "decode"
		}
		if isPNG {
			rule = checkPNG(data)
		} else {
			rule = checkJPEG(data)
		}
		b := img.Bounds()
		if rule == "" && (b.Dx()*b.Dy() > visionMaxPixels || len(data) > visionMaxBytes || b.Dx() == 0 || b.Dy() == 0) {
			rule = "size"
		}
		return fmt.Sprintf("%s %dx%d sha256:%s meta:none", mt, b.Dx(), b.Dy(), sha12(data)), img, rule
	}
	named := func(name string) bool { return strings.Contains(strings.ToLower(name), "blocks") }
	var seen, again []string
	patterns := 0 // of the earlier images, which are the pattern: the note lists them newest first, the messages are oldest first, so they are counted
	for i, m := range req.Messages {
		if perMessage[i] == 0 {
			continue
		}
		for _, p := range partsOf(m.Content) {
			if p.Type != "image_url" {
				continue
			}
			desc, img, rule := judge(p)
			if rule != "" {
				return fail(rule)
			}
			if i != lastUser {
				again = append(again, desc)
				if blocksOK(img) {
					patterns++
				}
				continue
			}
			seen = append(seen, desc)
			if named(names[len(seen)]) && !blocksOK(img) {
				return fail("pattern")
			}
		}
	}
	for _, name := range earlier {
		if named(name) {
			patterns--
		}
	}
	if patterns < 0 {
		return fail("pattern")
	}
	// a user message that asks for a flow ("edit ...", "call: ...") gets the scripted flow, the images having been judged all the same, so that a run
	// with images can go on to use tools
	if u := strings.TrimSpace(textOfParts(req.Messages[lastUser].Content)); strings.HasPrefix(u, "edit ") || strings.HasPrefix(u, "call:") {
		return "", 0, nil
	}
	// the double answers with what it saw while the images are the last thing the user said; after a tool result it is the script's again
	for i := lastUser + 1; i < len(req.Messages); i++ {
		if r := req.Messages[i].Role; r == "assistant" || r == "tool" {
			return "", 0, nil
		}
	}
	reply = fmt.Sprintf("seen %d", len(seen))
	if len(seen) > 0 {
		reply += ": " + strings.Join(seen, "; ")
	}
	if len(again) > 0 {
		reply += fmt.Sprintf("; earlier %d: %s", len(again), strings.Join(again, "; "))
	}
	return reply, 0, nil
}

// checkPNG: 8-bit RGB without alpha or a palette, the chunks IHDR, IDAT and IEND only, nothing after IEND, every pixel opaque.
func checkPNG(b []byte) string {
	p := 8
	first := true
	for p+12 <= len(b) {
		n := int(binary.BigEndian.Uint32(b[p:]))
		typ := string(b[p+4 : p+8])
		if p+12+n > len(b) || n < 0 {
			return "decode"
		}
		if first {
			if typ != "IHDR" || n != 13 || b[p+8+8] != 8 || b[p+8+9] != 2 {
				return "opaque-8bit"
			}
			first = false
		}
		switch typ {
		case "IHDR", "IDAT":
		case "IEND":
			if p+12+n != len(b) {
				return "metadata"
			}
			return ""
		case "tEXt", "zTXt", "iTXt", "eXIf", "tIME", "iCCP":
			return "metadata"
		default:
			return "metadata" // anything the encoder does not write itself
		}
		p += 12 + n
	}
	return "decode"
}

// checkJPEG: baseline (SOF0), 1 or 3 components, no APPn and no COM, nothing after EOI.
func checkJPEG(b []byte) string {
	p := 2
	for p+2 <= len(b) {
		if b[p] != 0xff {
			return "decode"
		}
		m := b[p+1]
		switch {
		case m == 0xd9:
			if p+2 != len(b) {
				return "metadata"
			}
			return ""
		case m >= 0xe0 && m <= 0xef, m == 0xfe:
			return "metadata"
		case m == 0xc0:
			if p+10 > len(b) || b[p+4] != 8 || (b[p+9] != 1 && b[p+9] != 3) {
				return "opaque-8bit"
			}
		case m == 0xc1 || m == 0xc2 || (m >= 0xc3 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc):
			return "opaque-8bit"
		}
		if p+4 > len(b) {
			return "decode"
		}
		n := int(binary.BigEndian.Uint16(b[p+2:]))
		p += 2 + n
		if m == 0xda { // the entropy-coded data of a scan runs to the next marker that is not a stuffed byte or a restart
			for p+1 < len(b) && !(b[p] == 0xff && b[p+1] != 0 && !(b[p+1] >= 0xd0 && b[p+1] <= 0xd7)) {
				p++
			}
		}
	}
	return "decode"
}

// blocksOK checks the red, green, blue, yellow quadrants of the fixture at the middle of each, with a tolerance.
func blocksOK(img image.Image) bool {
	b := img.Bounds()
	want := []color.RGBA{{220, 30, 30, 255}, {30, 200, 30, 255}, {30, 30, 220, 255}, {230, 220, 30, 255}}
	for q, w := range want {
		x := b.Min.X + (q%2)*b.Dx()/2 + b.Dx()/4
		y := b.Min.Y + (q/2)*b.Dy()/2 + b.Dy()/4
		r, g, bl, _ := img.At(x, y).RGBA()
		for _, d := range []int{int(r>>8) - int(w.R), int(g>>8) - int(w.G), int(bl>>8) - int(w.B)} {
			if d < -tolerance || d > tolerance {
				return false
			}
		}
	}
	return true
}
