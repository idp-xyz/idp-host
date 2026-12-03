package structout

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// literal keywords: their values are data, not schemas, so nothing inside them is a keyword or a reference
func isLiteral(key string) bool {
	switch key {
	case "enum", "const", "default", "examples", "example":
		return true
	}
	return false
}

// pointerTarget resolves a "#/a/b" reference inside doc; ok is false for anything else.
func pointerTarget(doc any, ref string) (any, string, bool) {
	if ref == "#" {
		return doc, "#", true
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil, "", false
	}
	cur := doc
	for _, part := range strings.Split(ref[2:], "/") {
		if u, err := url.PathUnescape(part); err == nil {
			part = u
		}
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch c := cur.(type) {
		case *Obj:
			next, ok := c.Vals[part]
			if !ok {
				return nil, "", false
			}
			cur = next
		default:
			return nil, "", false
		}
	}
	return cur, ref, true
}

// analyze is the static check both a release's schema and a gateway's are given before anything is compiled or validated: no $dynamicRef
// or $recursiveRef, no $ref cycle, and no path through the schema whose anyOf (oneOf) branch counts multiply to more than MaxAnyOfProduct.
// The validator tries every branch, so such a schema makes validation take a time that grows with the product, and it does not heed a
// cancel (a 647-byte schema took 6.7 s to refuse a 153-byte answer).
func analyze(doc any) error {
	memo := map[string]int{}
	var cost func(v any, stack map[string]bool) (int, error)
	cost = func(v any, stack map[string]bool) (int, error) {
		switch t := v.(type) {
		case []any:
			m := 1
			for _, x := range t {
				c, err := cost(x, stack)
				if err != nil {
					return 0, err
				}
				m = max(m, c)
			}
			return m, nil
		case *Obj:
			factor := 1
			childMax := 1
			for _, k := range t.Keys {
				val := t.Vals[k]
				switch {
				case k == "$dynamicRef" || k == "$recursiveRef" || k == "$dynamicAnchor":
					return 0, errors.New("dynamic references are not accepted")
				case isLiteral(k):
					continue
				case k == "$ref":
					ref, ok := val.(string)
					if !ok {
						continue
					}
					target, ptr, ok := pointerTarget(doc, ref)
					if !ok {
						continue // not a pointer into this document: the compiler's loader refuses it, or the pointer does not resolve
					}
					if stack[ptr] {
						return 0, errors.New("a $ref cycle")
					}
					c, done := memo[ptr]
					if !done {
						stack[ptr] = true
						var err error
						c, err = cost(target, stack)
						delete(stack, ptr)
						if err != nil {
							return 0, err
						}
						memo[ptr] = c
					}
					childMax = max(childMax, c)
				case k == "anyOf" || k == "oneOf":
					if list, ok := val.([]any); ok {
						factor *= max(len(list), 1)
					}
					fallthrough
				default:
					c, err := cost(val, stack)
					if err != nil {
						return 0, err
					}
					childMax = max(childMax, c)
				}
				if factor > 1<<30 {
					return 0, fmt.Errorf("too many anyOf branches along one path")
				}
			}
			p := factor * childMax
			if p > MaxAnyOfProduct {
				return 0, fmt.Errorf("the anyOf branch counts along one path multiply to more than %d", MaxAnyOfProduct)
			}
			return p, nil
		}
		return 1, nil
	}
	_, err := cost(doc, map[string]bool{})
	return err
}
