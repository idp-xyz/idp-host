package structout

// The validator of this package (ADR-0001 D136). It is the HOST's own, restricted to the keywords structured output and the gateways' result
// schemas use, and it works under a budget: every (schema node, instance node) visit is counted, `anyOf` branches included, the context is looked
// at every 1,024 visits, and a validation that passes its budget ends with ErrBudget. A $ref is resolved once, when the schema is compiled;
// nothing is resolved while validating. The library the HOST used before (jsonschema/v6) could not bound the time a recursive schema takes
// and did not heed a cancel (a 647-byte schema took 6.7 s to refuse a 153-byte answer); no static check could be the guarantee, because its
// bypasses are endless ($ref beside anyOf, $anchor, embedded $id, pointers through arrays, allOf, additionalProperties). The library stays in the
// tests as the oracle the interpreter is compared with.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

type kindMask uint8

const (
	tNull kindMask = 1 << iota
	tBool
	tString
	tNumber
	tInteger
	tArray
	tObject
)

var typeBits = map[string]kindMask{"null": tNull, "boolean": tBool, "string": tString, "number": tNumber, "integer": tInteger, "array": tArray, "object": tObject}

type node struct {
	path               string // where the node is in the schema, for keywordLocation
	never              bool   // the boolean schema false
	types              kindMask
	props              map[string]*node
	propList           []string
	required           []string
	addl               *node // additionalProperties as a schema
	noAddl             bool  // additionalProperties: false
	items              *node
	enum               []string // canonical text of each value
	hasEnum            bool
	konst              string
	hasConst           bool
	anyOf              []*node
	ref                *node
	minItems, maxItems int // -1: none
	minLen, maxLen     int // -1: none
	pattern            *regexp.Regexp
	min, max           float64
	hasMin, hasMax     bool
}

func newNode(path string) *node {
	return &node{path: path, minItems: -1, maxItems: -1, minLen: -1, maxLen: -1}
}

var annotations = map[string]bool{"title": true, "description": true, "$comment": true, "examples": true, "default": true, "format": true, "deprecated": true, "readOnly": true, "writeOnly": true}

// builder turns a parsed schema into nodes. lenient (a gateway's schema) ignores the annotation keywords and accepts a boolean subschema and an
// open object; every keyword it does not know makes the schema unusable (the caller treats it as absent).
type builder struct {
	lenient bool
	defs    map[string]*node
	nodes   int
}

const maxNodes = 8192

var refPtrRE = regexp.MustCompile(`^#/\$defs/([^/~%]+)$`)

func (b *builder) build(v any, path string, depth int, into *node) (*node, error) {
	if depth > 64 {
		return nil, errors.New("the schema nests too deep")
	}
	b.nodes++
	if b.nodes > maxNodes {
		return nil, errors.New("the schema has too many subschemas")
	}
	n := into
	if n == nil {
		n = newNode(path)
	}
	switch t := v.(type) {
	case bool:
		if !b.lenient {
			return nil, errors.New("a boolean subschema is not accepted")
		}
		n.never = !t
		return n, nil
	case *Obj:
		return n, b.fill(t, n, path, depth)
	}
	return nil, errors.New("a subschema must be an object")
}

func asInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := num.Int64()
	if err != nil || i < 0 || i > 1<<31 {
		return 0, false
	}
	return int(i), true
}

func (b *builder) fill(o *Obj, n *node, path string, depth int) error {
	for _, k := range o.Keys {
		v := o.Vals[k]
		switch k {
		case "type":
			var names []string
			switch t := v.(type) {
			case string:
				names = []string{t}
			case []any:
				for _, x := range t {
					s, _ := x.(string)
					names = append(names, s)
				}
			}
			if len(names) == 0 {
				return errors.New("type must be a name or a list of names")
			}
			for _, name := range names {
				bit, ok := typeBits[name]
				if !ok {
					return fmt.Errorf("unknown type %q", name)
				}
				n.types |= bit
			}
		case "properties":
			po, ok := v.(*Obj)
			if !ok {
				return errors.New("properties must be an object")
			}
			n.props = map[string]*node{}
			for _, name := range po.Keys {
				c, err := b.build(po.Vals[name], path+"/properties/"+escape(name), depth+1, nil)
				if err != nil {
					return err
				}
				n.props[name] = c
				n.propList = append(n.propList, name)
			}
		case "required":
			list, ok := v.([]any)
			if !ok {
				return errors.New("required must be a list")
			}
			for _, x := range list {
				s, ok := x.(string)
				if !ok {
					return errors.New("required must list names")
				}
				n.required = append(n.required, s)
			}
		case "additionalProperties":
			if bv, ok := v.(bool); ok {
				if !bv {
					n.noAddl = true
				}
				continue
			}
			c, err := b.build(v, path+"/additionalProperties", depth+1, nil)
			if err != nil {
				return err
			}
			n.addl = c
		case "items":
			c, err := b.build(v, path+"/items", depth+1, nil)
			if err != nil {
				return err
			}
			n.items = c
		case "enum":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return errors.New("enum must be a non-empty list")
			}
			n.hasEnum = true
			for _, x := range list {
				n.enum = append(n.enum, canonText(x))
			}
		case "const":
			n.hasConst, n.konst = true, canonText(v)
		case "anyOf":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return errors.New("anyOf must be a non-empty list")
			}
			for i, x := range list {
				c, err := b.build(x, fmt.Sprintf("%s/anyOf/%d", path, i), depth+1, nil)
				if err != nil {
					return err
				}
				n.anyOf = append(n.anyOf, c)
			}
		case "$ref":
			s, _ := v.(string)
			m := refPtrRE.FindStringSubmatch(s)
			if m == nil {
				return errors.New("$ref must be #/$defs/<name>")
			}
			target, ok := b.defs[m[1]]
			if !ok {
				return errors.New("$ref names a definition that is not there")
			}
			n.ref = target
		case "minItems", "maxItems", "minLength", "maxLength":
			i, ok := asInt(v)
			if !ok {
				return fmt.Errorf("%s must be a non-negative integer", k)
			}
			switch k {
			case "minItems":
				n.minItems = i
			case "maxItems":
				n.maxItems = i
			case "minLength":
				n.minLen = i
			default:
				n.maxLen = i
			}
		case "pattern":
			s, ok := v.(string)
			if !ok || len(s) > MaxPattern {
				return errors.New("pattern must be a short string")
			}
			re, err := regexp.Compile(s)
			if err != nil {
				return errors.New("pattern is not an RE2 expression")
			}
			n.pattern = re
		case "minimum", "maximum":
			num, ok := v.(json.Number)
			if !ok {
				return fmt.Errorf("%s must be a number", k)
			}
			f, err := strconv.ParseFloat(num.String(), 64)
			if err != nil || math.IsInf(f, 0) {
				return fmt.Errorf("%s is not a finite number", k)
			}
			if k == "minimum" {
				n.min, n.hasMin = f, true
			} else {
				n.max, n.hasMax = f, true
			}
		case "$defs", "$schema":
			// the root's, read by the caller
		default:
			if b.lenient && annotations[k] {
				continue
			}
			if !b.lenient && (k == "title" || k == "description") {
				continue
			}
			return fmt.Errorf("keyword %q is not supported", k)
		}
	}
	return nil
}

func escape(s string) string { return strings.NewReplacer("~", "~0", "/", "~1").Replace(s) }

// canonText writes a value so that two JSON values that are equal (numbers by value, objects without regard to key order) have one text.
func canonText(v any) string {
	var b strings.Builder
	writeCanon(&b, v)
	return b.String()
}

func writeCanon(b *strings.Builder, v any) {
	switch t := v.(type) {
	case *Obj:
		keys := append([]string(nil), t.Keys...)
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quote(k))
			b.WriteByte(':')
			writeCanon(b, t.Vals[k])
		}
		b.WriteByte('}')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quote(k))
			b.WriteByte(':')
			writeCanon(b, t[k])
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, x := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanon(b, x)
		}
		b.WriteByte(']')
	case string:
		b.WriteString(quote(t))
	case json.Number:
		if f, err := strconv.ParseFloat(t.String(), 64); err == nil {
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
		} else {
			b.WriteString(t.String())
		}
	case float64:
		b.WriteString(strconv.FormatFloat(t, 'g', -1, 64))
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case bool:
		fmt.Fprint(b, t)
	case nil:
		b.WriteString("null")
	}
}

// graphCheck refuses a schema whose nodes reach themselves (a recursive schema) and one in which the anyOf branch counts multiply, along any
// path, to more than MaxAnyOfProduct. It is an early refusal; the budget is what bounds the work.
func graphCheck(root *node) error {
	const (
		visiting = 1
		done     = 2
	)
	state := map[*node]int{}
	prod := map[*node]int{}
	var walk func(n *node) (int, error)
	walk = func(n *node) (int, error) {
		switch state[n] {
		case visiting:
			return 0, errors.New("the schema is recursive")
		case done:
			return prod[n], nil
		}
		state[n] = visiting
		child := 1
		each := func(c *node) error {
			if c == nil {
				return nil
			}
			p, err := walk(c)
			if err != nil {
				return err
			}
			child = max(child, p)
			return nil
		}
		for _, c := range n.props {
			if err := each(c); err != nil {
				return 0, err
			}
		}
		for _, c := range n.anyOf {
			if err := each(c); err != nil {
				return 0, err
			}
		}
		if err := each(n.addl); err != nil {
			return 0, err
		}
		if err := each(n.items); err != nil {
			return 0, err
		}
		if err := each(n.ref); err != nil {
			return 0, err
		}
		p := child
		if len(n.anyOf) > 0 {
			p *= len(n.anyOf)
		}
		if p > MaxAnyOfProduct {
			return 0, fmt.Errorf("the anyOf branch counts along one path multiply to more than %d", MaxAnyOfProduct)
		}
		state[n], prod[n] = done, p
		return p, nil
	}
	_, err := walk(root)
	return err
}

// compileTree builds and checks the nodes of a parsed schema. root is the root object without $id.
func compileTree(root *Obj, lenient bool) (*node, error) {
	b := &builder{lenient: lenient, defs: map[string]*node{}}
	if sv, ok := root.Vals["$schema"]; ok {
		// only a draft of json-schema.org (the compiler of the library served those from its own copies; nothing here loads anything)
		if str, _ := sv.(string); !strings.HasPrefix(str, "https://json-schema.org/") && !strings.HasPrefix(str, "http://json-schema.org/") {
			return nil, errors.New("$schema must name a draft of json-schema.org")
		}
	}
	if d, ok := root.Vals["$defs"]; ok {
		do, ok := d.(*Obj)
		if !ok {
			return nil, errors.New("$defs must be an object")
		}
		for _, name := range do.Keys {
			b.defs[name] = newNode("/$defs/" + escape(name))
		}
		for _, name := range do.Keys {
			if _, err := b.build(do.Vals[name], "/$defs/"+escape(name), 1, b.defs[name]); err != nil {
				return nil, err
			}
		}
	}
	n, err := b.build(root, "", 0, nil)
	if err != nil {
		return nil, err
	}
	for _, d := range b.defs { // an unreferenced definition is still checked
		if err := graphCheck(d); err != nil {
			return nil, err
		}
	}
	return n, graphCheck(n)
}

// run is one validation.
type run struct {
	ctx    context.Context
	budget int
	visits int
	fail   *Violation
}

func (r *run) tick() error {
	r.visits++
	if r.visits > r.budget {
		return ErrBudget
	}
	if r.visits&1023 == 0 {
		if err := r.ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func ptr(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteByte('/')
		b.WriteString(escape(p))
	}
	return b.String()
}

// check reports whether inst satisfies n; the first failure is recorded in r.fail unless quiet.
func (r *run) check(n *node, inst any, at []string, quiet bool) (bool, error) {
	if err := r.tick(); err != nil {
		return false, err
	}
	bad := func(kw string) (bool, error) {
		if !quiet && r.fail == nil {
			r.fail = &Violation{InstanceLocation: ptr(at), KeywordLocation: n.path + "/" + kw}
		}
		return false, nil
	}
	if n.never {
		return bad("false")
	}
	if n.ref != nil {
		if ok, err := r.check(n.ref, inst, at, quiet); !ok || err != nil {
			return ok, err
		}
	}
	if n.types != 0 && !typeOK(n.types, inst) {
		return bad("type")
	}
	if n.hasEnum {
		got, found := canonText(inst), false
		for _, e := range n.enum {
			if e == got {
				found = true
				break
			}
		}
		if !found {
			return bad("enum")
		}
	}
	if n.hasConst && canonText(inst) != n.konst {
		return bad("const")
	}
	if len(n.anyOf) > 0 {
		any := false
		for _, c := range n.anyOf {
			ok, err := r.check(c, inst, at, true)
			if err != nil {
				return false, err
			}
			if ok {
				any = true
				break
			}
		}
		if !any {
			return bad("anyOf")
		}
	}
	switch t := inst.(type) {
	case string:
		if n.minLen >= 0 || n.maxLen >= 0 {
			l := utf8.RuneCountInString(t)
			if n.minLen >= 0 && l < n.minLen {
				return bad("minLength")
			}
			if n.maxLen >= 0 && l > n.maxLen {
				return bad("maxLength")
			}
		}
		if n.pattern != nil && !n.pattern.MatchString(t) {
			return bad("pattern")
		}
	case json.Number, float64, int, int64:
		f, ok := numberOf(t)
		if ok {
			if n.hasMin && f < n.min {
				return bad("minimum")
			}
			if n.hasMax && f > n.max {
				return bad("maximum")
			}
		}
	case []any:
		if n.minItems >= 0 && len(t) < n.minItems {
			return bad("minItems")
		}
		if n.maxItems >= 0 && len(t) > n.maxItems {
			return bad("maxItems")
		}
		if n.items != nil {
			for i, x := range t {
				ok, err := r.check(n.items, x, append(at, strconv.Itoa(i)), quiet)
				if err != nil || !ok {
					return false, err
				}
			}
		}
	case map[string]any:
		for _, name := range n.required {
			if _, ok := t[name]; !ok {
				return bad("required")
			}
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if c, ok := n.props[k]; ok {
				ok, err := r.check(c, t[k], append(at, k), quiet)
				if err != nil || !ok {
					return false, err
				}
				continue
			}
			if n.noAddl {
				return bad("additionalProperties") // at the object: the key is the model's and is not named
			}
			if n.addl != nil {
				ok, err := r.check(n.addl, t[k], append(at, k), quiet)
				if err != nil || !ok {
					return false, err
				}
			}
		}
	}
	return true, nil
}

func numberOf(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return f, err == nil && !math.IsInf(f, 0)
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	}
	return 0, false
}

func typeOK(mask kindMask, v any) bool {
	switch t := v.(type) {
	case nil:
		return mask&tNull != 0
	case bool:
		return mask&tBool != 0
	case string:
		return mask&tString != 0
	case []any:
		return mask&tArray != 0
	case map[string]any:
		return mask&tObject != 0
	default:
		f, ok := numberOf(t)
		if !ok {
			return false
		}
		if mask&tNumber != 0 {
			return true
		}
		return mask&tInteger != 0 && f == math.Trunc(f)
	}
}
