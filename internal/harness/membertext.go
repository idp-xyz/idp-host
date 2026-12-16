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

// finalName is the name a file is delivered under: the characters that are not shown taken out, cleaned as the sandbox cleans a name, in NFKC, and
// cleaned again (NFKC can make a character the cleaning takes out). The result must be a fixed point that the sandbox's cleaning leaves exactly as it is
// (the sandbox accepts a name only then, D257), so that what is checked is, byte for byte, what is delivered. A name that is not one, that is empty, or
// that NFKC splits at a / or a \ (a full-width solidus: the name would silently become its last segment) is not a name: the call is refused.
func finalName(name string) (string, bool) {
	s1 := safeName(guard.StripInvisible(name))
	n := norm.NFKC.String(s1)
	if strings.ContainsAny(n, `/\`) {
		return "", false
	}
	a := safeName(n)
	if a == "" || safeName(a) != a || finalOnce(a) != a {
		return "", false
	}
	return a, true
}

func finalOnce(x string) string { return safeName(norm.NFKC.String(safeName(guard.StripInvisible(x)))) }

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

// exportFinal is the name document_export gives its file, which is also the name HOST passes: what exportName makes of it, in NFKC, made again; it must
// be a fixed point (the sandbox takes the name only if exportName leaves it as it is), and NFKC must not make a separator of any of it.
func exportFinal(name string) (string, bool) {
	n := norm.NFKC.String(exportName(name, ".pdf"))
	if strings.ContainsAny(n, `/\`) {
		return "", false
	}
	a := exportName(n, ".pdf")
	if exportName(a, ".pdf") != a {
		return "", false
	}
	return a, true
}

// judgement is what is decided of the arguments of one call.
type judgement struct {
	args     string // what is written, if the call is not refused: the canonical form
	refused  bool
	redacted int // how many things the release's redactions took out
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
	origName, hasName := obj["name"] // before the redaction of the member text changes it: a name that is redacted is refused, not redacted into another
	j := judgement{}
	refuse := func() judgement { t.guardMetric("member_text", "blocked"); return judgement{refused: true} }
	if memberText {
		out, ok := t.foldValue(obj, &j)
		if !ok {
			return refuse()
		}
		obj = out.(map[string]any)
	}
	if delivers {
		if !t.foldName(obj, origName, hasName, memberText, &j) {
			return refuse()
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

// foldName brings the name a delivering tool will give the file to its final form, checks that, and writes it into the call as `name`, always (D257):
// the name the model wrote or, when it wrote none, the one the sandbox derives from the path (its last element). The sandbox takes the name only if its own
// cleaning changes nothing in it, so the name that is checked is, byte for byte, the name that is delivered. For a tool whose name is member text
// (document_export) the final form is the one the sandbox's ExportName makes: the extension .pdf, at most 120 bytes.
func (t *turn) foldName(obj map[string]any, origName any, hasName, memberText bool, j *judgement) bool {
	source := ""
	if hasName {
		s, isString := origName.(string)
		if !isString {
			return false
		}
		source = s
	}
	if source == "" {
		if memberText {
			return true // no name: the tool refuses the call itself
		}
		p, ok := obj["path"].(string)
		if !ok {
			return true // nothing a member will read as a name: the tool refuses the call itself
		}
		source = p
	}
	if _, n := t.output.Redact(guard.StripInvisible(source)); n > 0 {
		return false // a name with an address or a number in it is not delivered; it is not redacted into another name
	}
	var final string
	var ok bool
	if memberText {
		final, ok = exportFinal(source)
	} else {
		final, ok = finalName(source)
	}
	if !ok {
		return false
	}
	if _, n := t.output.Redact(final); n > 0 {
		return false
	}
	forms := []string{final}
	if memberText {
		forms = append(forms, strings.TrimSuffix(final, ".pdf"))
	}
	for _, f := range forms {
		if t.textHit(f) {
			return false
		}
	}
	obj["name"] = final
	return true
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
			t.markRefused(c.ID, false)
			out[i] = c
			continue
		}
		raw := c.Function.Arguments
		if strings.TrimSpace(raw) == "" {
			raw = "{}"
		}
		j := t.judge(c.Function.Name, raw)
		switch {
		case j.refused:
			c.Function.Arguments = placeholderArgs
			t.markRefused(c.ID, true)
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

func (t *turn) markRefused(id string, memberTextHit bool) {
	if t.mtRefused == nil {
		t.mtRefused = map[string]bool{}
	}
	t.mtRefused[id] = memberTextHit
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
