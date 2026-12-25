package harness

// Who wrote the strings of a guarded call that waits for the member (ADR-0001 D424). addressOrigin (D355) says it of the addresses at the top of the arguments; a form has
// a value in every field, and a member who confirms often stops reading them. So the event says of each string where it stands: with the member, on a page, in internal data,
// or nowhere, which is to say the model put it together.

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"idp-host/internal/run"
)

const (
	// maxOrigins is how many strings of one call are spoken of, more than the largest form has.
	maxOrigins = 512
	// maxPointers bounds the bytes of their pointers together: a key is repeated for every string below it.
	maxPointers = 64 << 10
	// maxCompared bounds the work for the calls of one message, in bytes of the thread read (and places looked at more closely).
	maxCompared = 32 << 20
	// minOrigin is the length in characters below which a string stands in too many texts to say anything.
	minOrigin = 4
)

// sought is a string of the arguments and where it was found.
type sought struct {
	text                   string // as spaced writes it
	internal, member, page bool
	said                   int // the first of heard.said that has it
}

// argumentOrigins says who wrote each string of the arguments that is not empty, by its JSON Pointer (RFC 6901). nil is no answer: there are too many strings, or the thread
// is too long to look through (left is what the calls of the message may still cost). An answer is never given for a part of them or from a part of the thread.
func (t *turn) argumentOrigins(args []byte, left *int) map[string]string {
	values, ok := argumentStrings(args)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(values))
	found := map[string]*sought{}
	for at, value := range values {
		if utf8.RuneCountInString(strings.TrimSpace(value)) < minOrigin {
			out[at] = run.ArgumentShort
		} else {
			found[at] = &sought{text: spaced(value), said: math.MaxInt}
		}
	}
	if len(found) > 0 && !t.heard().find(found, left) {
		return nil
	}
	for at, v := range found {
		switch {
		case v.internal: // before anything else: that it stands elsewhere too does not make it less so
			out[at] = run.AddressInternal
		case v.member:
			out[at] = run.AddressMember
		case v.page:
			out[at] = run.AddressPage
		default:
			out[at] = run.AddressAgent
		}
	}
	return out
}

// argumentStrings are the strings of the arguments that are not empty, by JSON Pointer; not ok when they are more than an event should speak of.
func argumentStrings(args []byte) (values map[string]string, ok bool) {
	var document any
	if json.Unmarshal(args, &document) != nil {
		return nil, false
	}
	values = map[string]string{}
	size := 0
	var walk func(v any, path []string) bool
	walk = func(v any, path []string) bool {
		switch x := v.(type) {
		case string:
			if x == "" {
				return true
			}
			at := strings.Join(path, "/")
			values[at] = x
			size += len(at)
			return len(values) <= maxOrigins && size <= maxPointers
		case []any:
			for i, e := range x {
				if !walk(e, append(path, strconv.Itoa(i))) {
					return false
				}
			}
		case map[string]any:
			for k, e := range x {
				if !walk(e, append(path, pointerEscapes.Replace(k))) {
					return false
				}
			}
		}
		return true
	}
	return values, walk(document, []string{""})
}

var pointerEscapes = strings.NewReplacer("~", "~0", "/", "~1")

// find looks for the strings in the texts and marks where they stand; false when that costs more than is left. What an internal tool returned is mostly JSON, in which
// a line break, an ampersand or all Chinese may be written as an escape, so it is read with its escapes too: twice at most, for JSON that a string of JSON holds.
func (h *heard) find(values map[string]*sought, left *int) bool {
	s := newSearch(values, left)
	for _, text := range h.internal {
		for range 3 {
			if *left < 0 {
				return false // reading the escapes of what is left has its cost too
			}
			s.in(text, func(v *sought, whole bool) { v.internal = v.internal || whole })
			read := unescaped(text)
			if read == text {
				break
			}
			text = read
		}
	}
	for _, text := range h.member {
		s.in(text, func(v *sought, whole bool) { v.member = v.member || whole })
	}
	for i, text := range h.said { // inside a longer word too, as pageHas does: in doubt the model said it
		s.in(text, func(v *sought, _ bool) { v.said = min(v.said, i) })
	}
	for _, p := range h.page {
		s.in(p.text, func(v *sought, whole bool) { v.page = v.page || whole && v.said >= p.before })
	}
	return *left >= 0
}

// search looks for many strings in one pass over a text, so that what it costs is the length of the thread and not that times the number of strings.
type search struct {
	starts *[1 << 16][]*sought // by start
	left   *int
}

func newSearch(values map[string]*sought, left *int) search {
	s := search{starts: new([1 << 16][]*sought), left: left}
	for _, v := range values {
		at := start(v.text)
		s.starts[at] = append(s.starts[at], v)
	}
	return s
}

// start is made of the first three bytes: one Chinese character. No string that is sought has fewer (the shortest is two characters with a space between them).
func start(text string) uint16 {
	return uint16((uint32(text[0])<<16 | uint32(text[1])<<8 | uint32(text[2])) * 2654435761 >> 16)
}

// in calls found for every place of the text where one of the strings stands, and says whether it is a whole word there. It stops when nothing is left.
func (s search) in(text string, found func(v *sought, whole bool)) {
	if *s.left -= len(text); *s.left < 0 {
		return
	}
	text = spaced(text)
	for i := range len(text) - 2 {
		for _, v := range s.starts[start(text[i:])] {
			if *s.left -= 1 + len(v.text)/64; *s.left < 0 {
				return
			}
			if strings.HasPrefix(text[i:], v.text) {
				found(v, !continues(text[:i], v.text) && !continues(v.text, text[i+len(v.text):]))
			}
		}
	}
}

// spaced is a text with every run of white space as one space and none at its ends. It is never taken out: "12 34" is not 1234.
func spaced(text string) string { return strings.Join(strings.Fields(text), " ") }

// continues reports whether b goes on with the number or the word that a ends with. Digits next to letters do not, nor does anything next to a character of the third kind.
func continues(a, b string) bool {
	last, _ := utf8.DecodeLastRuneInString(a)
	next, _ := utf8.DecodeRuneInString(b)
	k := kind(last)
	return k != 0 && k == kind(next)
}

// kind is 1 for a digit, 2 for a letter of a script that has a space between words, and 0 for all else: punctuation, and Chinese, Japanese, Korean, Thai and the like,
// where a word is found inside a sentence and no character tells where it ends (unicode.IsLetter alone would be true for those).
func kind(r rune) int {
	switch {
	case unicode.IsDigit(r):
		return 1
	case unicode.IsLetter(r) && unicode.In(r, unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Armenian, unicode.Georgian, unicode.Hebrew, unicode.Arabic):
		return 2
	}
	return 0
}

// unescaped is a text with the escapes of JSON strings read. The text need not be JSON as a whole: a result may be cut, or have JSON among words.
func unescaped(text string) string {
	var b strings.Builder
	for {
		i := strings.IndexByte(text, '\\')
		if i < 0 || i == len(text)-1 {
			b.WriteString(text)
			return b.String()
		}
		b.WriteString(text[:i])
		text = text[i:]
		if r, ok := escapedUnit(text); ok {
			text = text[6:]
			if low, ok := escapedUnit(text); ok && utf16.DecodeRune(r, low) != unicode.ReplacementChar { // a character in two halves
				r, text = utf16.DecodeRune(r, low), text[6:]
			}
			b.WriteRune(r)
			continue
		}
		if c := text[1]; strings.IndexByte("bfnrt", c) >= 0 {
			b.WriteByte(' ') // white space of whatever kind
		} else {
			b.WriteByte(c)
		}
		text = text[2:]
	}
}

// escapedUnit is the \uXXXX that the text begins with.
func escapedUnit(text string) (rune, bool) {
	if len(text) < 6 || text[:2] != `\u` {
		return 0, false
	}
	n, err := strconv.ParseUint(text[2:6], 16, 16)
	return rune(n), err == nil
}
