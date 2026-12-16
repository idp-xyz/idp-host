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
	"strings"
	"unicode"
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
func canonicalOf(v any) string {
	b, err := canonical.Canonical(v)
	if err != nil {
		return placeholderArgs
	}
	return string(b)
}

// safeName is idp-sandbox's and idp-workspace's SafeName: one path element of printable characters, without the format characters that make a name
// read otherwise than it is, at most 200 bytes; "" when nothing is left.
func safeName(name string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0) && r != 0x2028 && r != 0x2029 && !unicode.Is(unicode.Cf, r) && !strings.ContainsRune(`/:*?"<>|`, r) {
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
// cleaned again (NFKC can make a character the cleaning takes out). The result must be a fixed point, so that the sandbox, which cleans it once
// more, changes nothing; one that is not, or that is empty, is not a name (the call is refused). What is checked and what is delivered is this.
func finalName(name string) (string, bool) {
	f := func(x string) string { return safeName(norm.NFKC.String(safeName(guard.StripInvisible(x)))) }
	a := f(name)
	if a == "" || f(a) != a {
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
		if !t.foldName(obj, memberText, &j) {
			return refuse()
		}
	}
	j.args = canonicalOf(obj)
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

// foldName brings the name a delivering tool will give the file to its final form, and checks that: the name the model wrote or, when it wrote none,
// the one the sandbox derives from the path (its own cleaning of the path's last element). The final form is written into the call, so that the sandbox
// is given a name its cleaning leaves alone.
func (t *turn) foldName(obj map[string]any, memberText bool, j *judgement) bool {
	given, hasName := obj["name"].(string)
	source := given
	if !hasName {
		p, ok := obj["path"].(string)
		if !ok {
			return true // nothing a member will read as a name: the tool refuses the call itself
		}
		source = p
	} else if _, isString := obj["name"].(string); !isString {
		return false
	}
	final, ok := finalName(source)
	if !ok {
		return false
	}
	if _, n := t.output.Redact(final); n > 0 {
		return false // a name with an address or a number in it is not delivered; it is not redacted into another name
	}
	forms := []string{final}
	if memberText {
		forms = append(forms, final+".pdf") // document_export gives the file the extension of its format
	}
	for _, f := range forms {
		if t.textHit(f) {
			return false
		}
	}
	if hasName {
		obj["name"] = final
	}
	return true
}

// deliversFiles reports whether the tool hands a file to the member (it has a property of format idp-delivery).
func (t *turn) deliversFiles(tool string) bool { return t.delivers(tool) }

// precheckCalls judges every call of a step before the step is written (D237): the calls to write, with the placeholder in the place of the
// arguments of a call that is refused and the name of a tool that was never offered. The refused are remembered by id, for classify.
func (t *turn) precheckCalls(calls []agui.ToolCall) []agui.ToolCall {
	out := make([]agui.ToolCall, len(calls))
	for i, c := range calls {
		known := t.visible[c.Function.Name] || t.hostTool(c.Function.Name) || t.frontend[c.Function.Name]
		if !known {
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
