package harness

// D237-D244: the text of a call that is meant for the member is judged BEFORE anything of it is written, whatever state the call ends in, and what
// is written is the checked form of it. The arguments of a call are not streamed while the model writes them (the adapter gathers them), so the
// judgement fits between the end of the step and the first write; from then on the events, the thread and the call records hold the same thing.
//
// What is delivered of the text is the text with the characters that are not shown taken out (Unicode Cf: zero-width, bidirectional controls, the
// soft hyphen, tag characters) and the redactions of the release; nothing else of it is changed, so a full-width comma stays one. It is looked at
// as it is and in NFKC form: NFKC is a form to look at, never a form to deliver. A file name is another matter: the sandbox cleans a name, so the
// name is brought to the form its cleaning leaves, which must be a fixed point, and that form is what is checked and delivered.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"idp-host/internal/agui"
	"idp-host/internal/canonical"
	"idp-host/internal/guard"
)

// placeholderArgs is what is written in place of the arguments of a call that was refused: no word of them, and a digest of this, not of the words.
const placeholderArgs = `{"withheld":"member_text_blocked"}`

// unknownToolName is written in place of the name of a tool that was never offered: the name is the model's to make up, and it can say anything.
const unknownToolName = "unknown_tool"

// parseStrictArgs reads the arguments of a call. Empty or blank is the empty object; otherwise there must be one JSON object, with no key twice at any
// depth (a parser would keep one of them and a reader see the other), and nothing after it but white space. Numbers are kept as they were written.
func parseStrictArgs(raw string) (any, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil {
		return nil, err
	} else if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("the arguments are not an object")
	}
	obj, err := readObject(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the object")
	}
	return obj, nil
}

// readObject reads the members of an object whose opening brace was read.
func readObject(dec *json.Decoder) (map[string]any, error) {
	obj := map[string]any{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("a key that is not a string")
		}
		if _, dup := obj[key]; dup {
			return nil, errors.New("a key twice")
		}
		v, err := readValue(dec)
		if err != nil {
			return nil, err
		}
		obj[key] = v
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, err
	}
	return obj, nil
}

func readValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil // a string, a number (json.Number), true, false or null
	}
	switch d {
	case '{':
		return readObject(dec)
	case '[':
		list := []any{}
		for dec.More() {
			v, err := readValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		if _, err := dec.Token(); err != nil { // the closing bracket
			return nil, err
		}
		return list, nil
	}
	return nil, errors.New("unexpected delimiter")
}

// canonicalOf is the canonical encoding (sorted keys, no HTML escaping, numbers as written) of a value parseStrictArgs made.
func canonicalOf(v any) (string, error) {
	b, err := canonical.Canonical(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// safeName is idp-sandbox's and idp-workspace's SafeName: one path element of printable characters, without the format characters that make a name
// read otherwise than it is, at most 200 bytes; "" when nothing is left.
func safeName(name string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0) && r != 0x2028 && r != 0x2029 && !guard.NotShown(r) && !strings.ContainsRune(`/:*?"<>|`, r) {
			b.WriteRune(r)
		}
	}
	out := strings.TrimLeft(strings.TrimSpace(b.String()), ".")
	if len(out) > 200 {
		ext := path.Ext(out)
		if len(ext) > 20 {
			ext = ""
		}
		cut := 200 - len(ext)
		for cut > 0 && !utf8.RuneStart(out[cut]) { // never half a character
			cut--
		}
		out = out[:cut] + ext
	}
	if out == "." || out == ".." {
		return ""
	}
	return out
}

// finalName is the name a file is delivered under: the characters that are not shown taken out, cleaned as the sandbox cleans a name, in NFKC, a
// full-width solidus or backslash (which NFKC turns into a separator) made a hyphen, and cleaned again. The result must be a fixed point that the
// sandbox's cleaning leaves exactly as it is (the sandbox accepts a name only then, D257), so that what is checked is, byte for byte, what is delivered.
// A name that is not one, or that is empty, is not a name: the call is refused.
func finalName(name string) (string, bool) {
	s1 := safeName(guard.StripInvisible(name))
	a := safeName(separatorsToHyphens(norm.NFKC.String(s1)))
	if a == "" || safeName(a) != a || finalOnce(a) != a {
		return "", false
	}
	return a, true
}

// separatorsToHyphens maps the / and \ that NFKC makes of a full-width solidus or backslash to a hyphen (D264): "收入／支出.xlsx" is "收入-支出.xlsx", a name
// and not a path. (An ASCII separator in a name that was given is refused before this, and is not mapped.)
func separatorsToHyphens(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' {
			return '-'
		}
		return r
	}, s)
}

func finalOnce(x string) string {
	return safeName(separatorsToHyphens(norm.NFKC.String(safeName(guard.StripInvisible(x)))))
}

// exportNameMax and plainExtension are idp-sandbox's (files.ExportName), which document_export applies to the name it is given.
const exportNameMax = 120

var plainExtension = regexp.MustCompile(`^\.[A-Za-z0-9]{1,5}$`)

// exportName is idp-sandbox's files.ExportName, rule for rule (the two must stay the same: the sandbox refuses a name that is not its own result): one path
// element, without control characters, line separators, the characters that are not shown, the replacement character or / : * ? " < > |; the plain
// extension (a dot and one to five letters or digits) cut off and ext put on; at most 120 bytes, never half a character; "document" when nothing is left.
func exportName(name, ext string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20, r == 0x7f, r >= 0x80 && r < 0xa0, r == 0x2028, r == 0x2029, guard.NotShown(r),
			r == utf8.RuneError, strings.ContainsRune(`/:*?"<>|`, r):
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if e := path.Ext(out); plainExtension.MatchString(e) {
		out = strings.TrimSpace(strings.TrimSuffix(out, e))
	}
	out = strings.Trim(strings.TrimLeft(out, "."), " .")
	if out == "" {
		out = "document"
	}
	if room := exportNameMax - len(ext); len(out) > room {
		cut := room
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut]
	}
	return out + ext
}

// exportFinal is the name document_export gives its file, which is also the name HOST passes: what exportName makes of it, taken through NFKC (the
// separators it makes a hyphen) and exportName again until it stops changing, at most three times (a cut at 120 bytes that ends on a space or a dot is
// trimmed by the next pass). It must settle: the sandbox takes the name only if exportName leaves it as it is.
func exportFinal(name string) (string, bool) {
	a := exportName(name, ".pdf")
	for i := 0; i < 3; i++ {
		b := exportName(separatorsToHyphens(norm.NFKC.String(a)), ".pdf")
		if b == a {
			return a, true
		}
		a = b
	}
	return "", false
}

// judgement is what is decided of the arguments of one call.
type judgement struct {
	args     string // what is written, if the call is not refused: the canonical form
	refused  bool
	redacted int // how many things the release's redactions took out
	// nameReason is set when what was refused was the shape of the file name (D262), not a word of it: a fixed text, never a part of the name
	nameReason string
}

// the reasons a file name is refused for its shape: fixed texts, so that none carries any of the name
const (
	reasonNoMarker  = "the tool does not say which property is its file name"
	reasonNotText   = "the file name is not text"
	reasonSeparator = "the file name has a / or a \\ in it (give a name, not a path)"
	reasonUnusable  = "nothing usable is left of the file name once the characters that cannot be in a name are taken out"
)

// fileNameRefused is what the model reads when the name of its file is refused for its shape.
func fileNameRefused(reason string) string {
	return fileNameRefusal + reason + "; choose a plain name such as report-2024.docx"
}

// nameMarker says which property of a delivering tool is the name of the file, and by which rules it is made (D262): "file" is the sandbox's
// SafeName (the extension is the model's), "pdf" is ExportName's (the extension is .pdf).
type nameMarker struct{ prop, kind string }

const (
	formatFileName = "idp-file-name"
	formatPDFName  = "idp-pdf-name"
)

// fileNameMarker reads the property of a tool's input schema that carries one of the markers.
func fileNameMarker(schema json.RawMessage) (nameMarker, bool) {
	var s struct {
		Properties map[string]struct {
			Format string `json:"format"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return nameMarker{}, false
	}
	best := nameMarker{}
	for prop, p := range s.Properties {
		kind := ""
		switch p.Format {
		case formatFileName:
			kind = "file"
		case formatPDFName:
			kind = "pdf"
		default:
			continue
		}
		if best.prop == "" || prop < best.prop {
			best = nameMarker{prop, kind}
		}
	}
	return best, best.prop != ""
}

// markerOf is the name marker of a delivering tool. A tool that has none is known by its name only while the sandbox's schemas have none (the
// change of the two tools is deployed in steps: HOST first); any other delivering tool has no name HOST can check, and is refused.
func (t *turn) markerOf(tool string) (nameMarker, bool) {
	if nm, ok := t.nameMarks[tool]; ok {
		return nm, true
	}
	var nm nameMarker
	switch tool {
	case "sandbox_export_file":
		nm = nameMarker{"name", "file"}
	case "document_export":
		nm = nameMarker{"name", "pdf"}
	default:
		return nameMarker{}, false
	}
	if !t.markerWarned[tool] {
		if t.markerWarned == nil {
			t.markerWarned = map[string]bool{}
		}
		t.markerWarned[tool] = true
		t.h.Log.Warn("a delivering tool has no file-name marker in its schema and is handled by its name (transition)", "tool", tool)
	}
	return nm, true
}

// textHit reports whether a text, or a form of it, matches a blocked pattern: the text as it will be delivered, in NFKC form, and rendered (D28, D161).
func (t *turn) textHit(text string) bool {
	for _, base := range []string{text, guard.Fold(text)} {
		for _, form := range append([]string{base}, renderedForms(base)...) {
			if t.output.Check(form) != "" {
				return true
			}
		}
	}
	return false
}

// judge brings the arguments of a call of a tool to the form that is written, or refuses them. A tool that is not for the member (no member text, no
// delivery) is not judged: its arguments are written as the model wrote them, in canonical form when they have one.
func (t *turn) judge(tool, raw string) judgement {
	memberText := t.memberText[tool]
	delivers := t.deliversFiles(tool)
	if !memberText && !delivers {
		return judgement{args: raw}
	}
	v, err := parseStrictArgs(raw)
	if err != nil {
		t.guardMetric("member_text", "blocked")
		return judgement{refused: true}
	}
	obj := v.(map[string]any)
	j := judgement{}
	refuse := func() judgement { t.guardMetric("member_text", "blocked"); return judgement{refused: true} }
	shape := func(reason string) judgement {
		t.guardMetric("file_name", "refused")
		return judgement{refused: true, nameReason: reason}
	}
	var nm nameMarker
	var origName any
	var hasName bool
	if delivers {
		var ok bool
		if nm, ok = t.markerOf(tool); !ok {
			return shape(reasonNoMarker)
		}
		origName, hasName = obj[nm.prop] // before the redaction of the member text changes it: a name that is redacted is refused, not redacted into another
	}
	if memberText {
		out, ok := t.foldValue(obj, &j)
		if !ok {
			return refuse()
		}
		obj = out.(map[string]any)
	}
	if delivers {
		switch verdict, reason := t.foldName(obj, nm, origName, hasName); verdict {
		case nameBlocked:
			return refuse()
		case nameShape:
			return shape(reason)
		}
	}
	args, err := canonicalOf(obj)
	if err != nil {
		return refuse()
	}
	j.args = args
	return j
}

// judgeAsMemberText judges arguments of a call of no known tool: they must read as one object and pass the check as member text would.
func (t *turn) judgeAsMemberText(raw string) judgement {
	v, err := parseStrictArgs(raw)
	if err != nil {
		return judgement{refused: true}
	}
	j := judgement{}
	if _, ok := t.foldValue(v, &j); !ok {
		return judgement{refused: true}
	}
	return j
}

// foldValue takes the characters that are not shown out of every key and string of a value, redacts the strings, and checks what is left. ok is
// false when anything of it hits a blocked pattern, when a key would be redacted, or when two keys become one.
func (t *turn) foldValue(v any, j *judgement) (any, bool) {
	switch x := v.(type) {
	case string:
		s := guard.StripInvisible(x)
		if red, n := t.output.Redact(s); n > 0 {
			s, j.redacted = red, j.redacted+n
		}
		return s, !t.textHit(s)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			f, ok := t.foldValue(e, j)
			if !ok {
				return nil, false
			}
			out[i] = f
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			nk := guard.StripInvisible(k)
			if _, n := t.output.Redact(nk); n > 0 || t.textHit(nk) {
				return nil, false
			}
			if _, dup := out[nk]; dup {
				return nil, false // two keys that differ by what is not shown
			}
			f, ok := t.foldValue(e, j)
			if !ok {
				return nil, false
			}
			out[nk] = f
		}
		return out, true
	}
	return v, true // a number, true, false, null
}

type nameVerdict int

const (
	nameOK      nameVerdict = iota
	nameShape               // refused for its shape: the reason says why
	nameBlocked             // refused for a word of it: a blocked pattern, or a redaction
)

// foldName brings the name a delivering tool will give the file to its final form, checks that, and writes it into the property the tool marks as its
// file name, always (D257, D262): the name the model wrote or, when it wrote none, the one the sandbox derives from the path (its last element). The
// sandbox takes the name only if its own cleaning changes nothing in it, so the name that is checked is, byte for byte, the name that is delivered.
func (t *turn) foldName(obj map[string]any, nm nameMarker, origName any, hasName bool) (nameVerdict, string) {
	source := ""
	if hasName {
		s, isString := origName.(string)
		if !isString {
			return nameShape, reasonNotText
		}
		if strings.ContainsAny(s, `/\\`) {
			return nameShape, reasonSeparator // a path is not a name; the directory part is not taken off to make one
		}
		source = s
	}
	if source == "" {
		if nm.kind == "pdf" {
			return nameOK, "" // no name: the tool refuses the call itself
		}
		p, ok := obj["path"].(string)
		if !ok {
			return nameOK, "" // nothing a member will read as a name: the tool refuses the call itself
		}
		source = path.Base(strings.ReplaceAll(p, "\\", "/")) // the sandbox derives it so
	}
	if _, n := t.output.Redact(guard.StripInvisible(source)); n > 0 {
		return nameBlocked, "" // a name with an address or a number in it is not delivered; it is not redacted into another name
	}
	var final string
	var ok bool
	if nm.kind == "pdf" {
		final, ok = exportFinal(source)
	} else {
		final, ok = finalName(source)
	}
	if !ok {
		return nameShape, reasonUnusable
	}
	if _, n := t.output.Redact(final); n > 0 {
		return nameBlocked, ""
	}
	forms := []string{final}
	if nm.kind == "pdf" {
		forms = append(forms, strings.TrimSuffix(final, ".pdf"))
	}
	for _, f := range forms {
		if t.textHit(f) {
			return nameBlocked, ""
		}
	}
	obj[nm.prop] = final
	return nameOK, ""
}

// deliversFiles reports whether the tool hands a file to the member (it has a property of format idp-delivery).
func (t *turn) deliversFiles(tool string) bool { return t.delivers(tool) }

// precheckCalls judges every call of a step before the step is written (D237): the calls to write, with the placeholder in the place of the
// arguments of a call that is refused and the name of a tool that was never offered. The refused are remembered by id, for classify.
func (t *turn) precheckCalls(calls []agui.ToolCall) []agui.ToolCall {
	out := make([]agui.ToolCall, len(calls))
	for i, c := range calls {
		if !t.knownTool(c.Function.Name) {
			c.Function.Name = unknownToolName
			// the arguments of a tool that does not exist are judged as if they were for the member (the model can have written anything), and are
			// written as they were when nothing in them is refused
			if j := t.judgeAsMemberText(c.Function.Arguments); j.refused {
				c.Function.Arguments = placeholderArgs
			}
			t.markRefused(c.ID, refusal{kind: refusalUnknown})
			out[i] = c
			continue
		}
		raw := c.Function.Arguments
		if strings.TrimSpace(raw) == "" {
			raw = "{}"
		}
		j := t.judge(c.Function.Name, raw)
		switch {
		case j.refused && j.nameReason != "":
			c.Function.Arguments = placeholderArgs
			t.markRefused(c.ID, refusal{kind: refusalName, reason: j.nameReason})
		case j.refused:
			c.Function.Arguments = placeholderArgs
			t.markRefused(c.ID, refusal{kind: refusalText})
		case j.args != raw && (t.memberText[c.Function.Name] || t.deliversFiles(c.Function.Name)):
			c.Function.Arguments = j.args
		}
		if j.redacted > 0 {
			if t.mtRedacted == nil {
				t.mtRedacted = map[string]int{}
			}
			t.mtRedacted[c.ID] = j.redacted
			t.guardMetric("member_text", "redacted")
		}
		out[i] = c
	}
	return out
}

// knownTool reports whether the model was offered a tool of this name; any other name is the model's own invention and is never written.
func (t *turn) knownTool(name string) bool {
	return t.visible[name] || t.hostTool(name) || t.frontend[name]
}

// writtenToolName is the name of a call as it is written anywhere: the name of a tool that was offered, else unknown_tool.
func (t *turn) writtenToolName(name string) string {
	if t.knownTool(name) {
		return name
	}
	return unknownToolName
}

// refusal is why a call was refused before it was written (D237, D262).
type refusal struct {
	kind   int
	reason string // for a file name refused for its shape
}

const (
	refusalText    = iota // the text meant for the member hit a blocked pattern, was malformed, or was redacted in a name
	refusalUnknown        // the tool was never offered
	refusalName           // the shape of the name of the file
)

func (t *turn) markRefused(id string, r refusal) {
	if t.mtRefused == nil {
		t.mtRefused = map[string]refusal{}
	}
	t.mtRefused[id] = r
}

// redactionAdvice is what the model reads after the result of a call whose text the release's redactions changed.
func redactionAdvice(n int) string {
	what := fmt.Sprintf("%d items", n)
	if n == 1 {
		what = "1 item"
	}
	return fmt.Sprintf("[HOST] %s in the text of this call were redacted by the policy before it was used (addresses, numbers); write the text again without them if they were needed.", what)
}

// salvageJudge is the judgement of a call the HOST makes itself (the salvage at the step limit): what is written is what it judges, and a call that
// is refused is not made.
func (t *turn) salvageJudge(tool string, args map[string]any) (string, bool) {
	raw, err := json.Marshal(args)
	if err != nil {
		return "", false
	}
	j := t.judge(tool, string(raw))
	if j.refused {
		return "", false
	}
	return j.args, true
}
