package validate

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reject ambiguous key aliases (Go struct decoding is case-insensitive), excessive
// nesting, invalid UTF-8 and trailing documents before typed decoding.
func strictJSON(raw []byte) error {
	if len(raw) > 65536 || !utf8.Valid(raw) {
		return errors.New("invalid JSON bytes")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 32 {
			return errors.New("JSON nesting limit")
		}
		tok, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				if e != nil {
					return e
				}
				s, ok := k.(string)
				if !ok {
					return errors.New("invalid key")
				}
				s = strings.Map(func(r rune) rune { // Match encoding/json's Unicode case-fold equivalence.
					for {
						next := unicode.SimpleFold(r)
						if next <= r {
							return next
						}
						r = next
					}
				}, s)
				if seen[s] {
					return errors.New("ambiguous JSON key")
				}
				seen[s] = true
				if e = walk(depth + 1); e != nil {
					return e
				}
			}
		case '[':
			for d.More() {
				if e := walk(depth + 1); e != nil {
					return e
				}
			}
		default:
			return errors.New("unexpected delimiter")
		}
		_, err = d.Token()
		return err
	}
	if e := walk(0); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

// StrictJSON exposes the bounded parser to authenticated adapters.
func StrictJSON(raw []byte) error { return strictJSON(raw) }
