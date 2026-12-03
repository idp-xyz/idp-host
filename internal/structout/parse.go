package structout

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Document is an answer that was parsed once: the tree the schema and the guards read, the bytes that are delivered and stored (the tree
// written again, so that the bytes cannot say anything the tree did not), and every decoded string (keys and values) in order.
type Document struct {
	Tree    any
	Bytes   []byte
	Strings []string
	// Values are the string values alone, in order: a guard also reads them joined by a line break, so that a word cannot be split between two.
	Values []string
}

// ParseError says which stage refused the answer: "size" (too long) or "parse" (not one strict JSON value). Why is a fixed phrase, never
// a part of the answer.
type ParseError struct{ Stage, Why string }

func (e *ParseError) Error() string { return e.Stage + ": " + e.Why }

const maxSafeInt = 1 << 53

type parser struct {
	b        []byte
	i        int
	depth    int
	maxDepth int
	out      bytes.Buffer
	strs     []string
	vals     []string
	why      string
}

// Parse reads an answer strictly (ADR-0001 D130): at most maxBytes, valid UTF-8, no byte order mark, exactly one JSON value and nothing
// after it, no repeated key, no NaN or Infinity, no lone surrogate or U+0000 in a string, containers nested at most maxDepth, a number an
// integer within 2^53 (written as an integer however it was written: 5.0 and 5e0 are 5) or a finite decimal below that. It does not look
// for JSON in text: a code fence or a sentence around the value makes the answer invalid.
func Parse(b []byte, maxBytes, maxDepth int) (*Document, error) {
	if len(b) > maxBytes {
		return nil, &ParseError{"size", "the answer is longer than the limit"}
	}
	if !utf8.Valid(b) {
		return nil, &ParseError{"parse", "the answer is not valid UTF-8"}
	}
	p := &parser{b: b, maxDepth: maxDepth}
	p.ws()
	v, ok := p.value()
	if ok {
		p.ws()
		if p.i != len(p.b) {
			ok, p.why = false, "content after the value"
		}
	}
	if !ok {
		return nil, &ParseError{"parse", p.why}
	}
	return &Document{Tree: v, Bytes: p.out.Bytes(), Strings: p.strs, Values: p.vals}, nil
}

func (p *parser) fail(why string) (any, bool) { p.why = why; return nil, false }

func (p *parser) ws() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *parser) lit(word string, v any) (any, bool) {
	if bytes.HasPrefix(p.b[p.i:], []byte(word)) {
		p.i += len(word)
		p.out.WriteString(word)
		return v, true
	}
	return p.fail("not a JSON value")
}

func (p *parser) value() (any, bool) {
	if p.i >= len(p.b) {
		return p.fail("no value")
	}
	switch c := p.b[p.i]; {
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case c == '"':
		s, ok := p.str()
		if !ok {
			return nil, false
		}
		p.strs = append(p.strs, s)
		p.vals = append(p.vals, s)
		p.out.WriteString(quote(s))
		return s, true
	case c == 't':
		return p.lit("true", true)
	case c == 'f':
		return p.lit("false", false)
	case c == 'n':
		return p.lit("null", nil)
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number()
	}
	return p.fail("not a JSON value")
}

func (p *parser) enter() bool {
	p.depth++
	if p.depth > p.maxDepth {
		p.why = "nested too deep"
		return false
	}
	return true
}

func (p *parser) object() (any, bool) {
	if !p.enter() {
		return nil, false
	}
	p.i++
	p.out.WriteByte('{')
	m := map[string]any{}
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == '}' {
		p.i++
		p.out.WriteByte('}')
		p.depth--
		return m, true
	}
	for first := true; ; first = false {
		p.ws()
		if p.i >= len(p.b) || p.b[p.i] != '"' {
			return p.fail("an object key is not a string")
		}
		k, ok := p.str()
		if !ok {
			return nil, false
		}
		if len(k) > MaxKeyBytes {
			return p.fail("an object key is too long")
		}
		if _, dup := m[k]; dup {
			return p.fail("a key is repeated")
		}
		p.strs = append(p.strs, k)
		if !first {
			p.out.WriteByte(',')
		}
		p.out.WriteString(quote(k))
		p.out.WriteByte(':')
		p.ws()
		if p.i >= len(p.b) || p.b[p.i] != ':' {
			return p.fail("no colon after a key")
		}
		p.i++
		p.ws()
		m[k] = nil
		v, ok := p.value()
		if !ok {
			return nil, false
		}
		m[k] = v
		p.ws()
		if p.i >= len(p.b) {
			return p.fail("the object does not end")
		}
		switch p.b[p.i] {
		case ',':
			p.i++
			continue
		case '}':
			p.i++
			p.out.WriteByte('}')
			p.depth--
			return m, true
		}
		return p.fail("not an object")
	}
}

func (p *parser) array() (any, bool) {
	if !p.enter() {
		return nil, false
	}
	p.i++
	p.out.WriteByte('[')
	list := []any{}
	p.ws()
	if p.i < len(p.b) && p.b[p.i] == ']' {
		p.i++
		p.out.WriteByte(']')
		p.depth--
		return list, true
	}
	for first := true; ; first = false {
		p.ws()
		if !first {
			p.out.WriteByte(',')
		}
		v, ok := p.value()
		if !ok {
			return nil, false
		}
		list = append(list, v)
		p.ws()
		if p.i >= len(p.b) {
			return p.fail("the array does not end")
		}
		switch p.b[p.i] {
		case ',':
			p.i++
			continue
		case ']':
			p.i++
			p.out.WriteByte(']')
			p.depth--
			return list, true
		}
		return p.fail("not an array")
	}
}

func hex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	n, err := strconv.ParseUint(string(b[:4]), 16, 32)
	if err != nil || b[0] == '+' || b[0] == '-' {
		return 0, false
	}
	return rune(n), true
}

// str reads a string (p.i is at the opening quote) and returns it decoded.
func (p *parser) str() (string, bool) {
	p.i++
	var sb []byte
	for p.i < len(p.b) {
		c := p.b[p.i]
		switch {
		case c == '"':
			p.i++
			return string(sb), true
		case c < 0x20:
			p.fail("a control character in a string")
			return "", false
		case c == '\\':
			p.i++
			if p.i >= len(p.b) {
				p.fail("a string does not end")
				return "", false
			}
			e := p.b[p.i]
			p.i++
			switch e {
			case '"', '\\', '/':
				sb = append(sb, e)
			case 'b':
				sb = append(sb, '\b')
			case 'f':
				sb = append(sb, '\f')
			case 'n':
				sb = append(sb, '\n')
			case 'r':
				sb = append(sb, '\r')
			case 't':
				sb = append(sb, '\t')
			case 'u':
				r, ok := hex4(p.b[p.i:])
				if !ok {
					p.fail("a bad \\u escape")
					return "", false
				}
				p.i += 4
				if r >= 0xD800 && r < 0xDC00 {
					if p.i+6 <= len(p.b) && p.b[p.i] == '\\' && p.b[p.i+1] == 'u' {
						if lo, ok := hex4(p.b[p.i+2:]); ok && lo >= 0xDC00 && lo < 0xE000 {
							p.i += 6
							r = 0x10000 + (r-0xD800)<<10 + (lo - 0xDC00)
							sb = utf8.AppendRune(sb, r)
							continue
						}
					}
					p.fail("a lone surrogate")
					return "", false
				}
				if r >= 0xDC00 && r < 0xE000 {
					p.fail("a lone surrogate")
					return "", false
				}
				if r == 0 {
					p.fail("U+0000 in a string")
					return "", false
				}
				sb = utf8.AppendRune(sb, r)
			default:
				p.fail("a bad escape")
				return "", false
			}
		default:
			sb = append(sb, c)
			p.i++
		}
	}
	p.fail("a string does not end")
	return "", false
}

func (p *parser) number() (any, bool) {
	start := p.i
	if p.b[p.i] == '-' {
		p.i++
	}
	digits := func() int {
		n := 0
		for p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '9' {
			p.i++
			n++
		}
		return n
	}
	if p.i < len(p.b) && p.b[p.i] == '0' {
		p.i++
		if p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '9' {
			return p.fail("a number with a leading zero")
		}
	} else if digits() == 0 {
		return p.fail("not a number")
	}
	simple := true
	if p.i < len(p.b) && p.b[p.i] == '.' {
		simple = false
		p.i++
		if digits() == 0 {
			return p.fail("not a number")
		}
	}
	if p.i < len(p.b) && (p.b[p.i] == 'e' || p.b[p.i] == 'E') {
		simple = false
		p.i++
		if p.i < len(p.b) && (p.b[p.i] == '+' || p.b[p.i] == '-') {
			p.i++
		}
		if digits() == 0 {
			return p.fail("not a number")
		}
	}
	text := string(p.b[start:p.i])
	var out string
	if simple {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || n > maxSafeInt || n < -maxSafeInt {
			return p.fail("a number beyond 2^53")
		}
		out = strconv.FormatInt(n, 10)
	} else {
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || math.Abs(f) > maxSafeInt {
			return p.fail("a number beyond 2^53")
		}
		if f == 0 && strings.ContainsAny(strings.SplitN(strings.ToLower(text), "e", 2)[0], "123456789") {
			return p.fail("a number too small to keep") // it would be written as 0
		}
		if f == math.Trunc(f) {
			out = strconv.FormatInt(int64(f), 10)
		} else {
			out = strconv.FormatFloat(f, 'g', -1, 64)
		}
	}
	p.out.WriteString(out)
	return json.Number(out), true
}
