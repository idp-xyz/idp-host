package canonical

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Canonical encodes v as canonical JSON for digests: object keys sorted, no insignificant
// whitespace, no HTML escaping, numbers kept as written. The value is first re-decoded generically
// so the result does not depend on Go struct field order; producer and verifier therefore agree on
// any JSON document, not only on documents built from the same struct. (Canonical within this
// system; not RFC 8785, which would also normalize number formatting.)
func Canonical(v any) ([]byte, error) {
	raw, ok := v.(json.RawMessage)
	if !ok {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil { // maps encode with sorted keys
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Digest is "sha256:<hex>" of the canonical encoding of v.
func Digest(v any) (string, error) {
	b, err := Canonical(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// CanonicalKeep is Canonical except that the values at the given paths (object keys joined by dots, such as "definition.output.schema") are
// written as they were, compacted, with the order of their keys: a value whose key order means something (the field order of a JSON Schema,
// which a model follows when it generates) is not sorted. Everything else is as Canonical writes it.
func CanonicalKeep(v any, keep ...string) ([]byte, error) {
	raw, ok := v.(json.RawMessage)
	if !ok {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	generic, err := keepDecode(raw, "", keep)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// DigestKeep is "sha256:<hex>" of CanonicalKeep.
func DigestKeep(v any, keep ...string) (string, error) {
	b, err := CanonicalKeep(v, keep...)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func keepDecode(raw json.RawMessage, path string, keep []string) (any, error) {
	for _, k := range keep {
		if k == path {
			var c bytes.Buffer
			if err := json.Compact(&c, raw); err != nil {
				return nil, err
			}
			return json.RawMessage(c.Bytes()), nil
		}
	}
	prefix := false
	for _, k := range keep {
		if strings.HasPrefix(k, path+".") || path == "" {
			prefix = true
		}
	}
	if t := bytes.TrimSpace(raw); prefix && len(t) > 0 && t[0] == '{' {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		out := make(map[string]any, len(m))
		for k, val := range m {
			p := k
			if path != "" {
				p = path + "." + k
			}
			x, err := keepDecode(val, p, keep)
			if err != nil {
				return nil, err
			}
			out[k] = x
		}
		return out, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	return generic, nil
}
