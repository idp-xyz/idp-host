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
	"math/big"
	"math/bits"
	"reflect"
	"regexp"
	"regexp/syntax"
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
	enumSet            map[string]struct{} // canonical text of each value, made once at compile (a lookup is constant)
	hasEnum            bool
	konst              string
	hasConst           bool
	anyOf              []*node
	ref                *node
	minItems, maxItems int // -1: none
	minLen, maxLen     int // -1: none
	pattern            *regexp.Regexp
	patCost            int // instructions of the RE2 program: validating a string costs patCost x its length units
	minR, maxR         *big.Rat
	minBits, maxBits   int // the size of each bound (numerator and denominator), charged at every comparison
	reqCost            int // the sum over the required names of 1 + len/64, made at compile
	hasMin, hasMax     bool
}

func newNode(path string) *node {
	return &node{path: path, minItems: -1, maxItems: -1, minLen: -1, maxLen: -1}
}

var annotations = map[string]bool{"title": true, "description": true, "$comment": true, "examples": true, "default": true, "format": true, "deprecated": true, "readOnly": true, "writeOnly": true,
	"contentEncoding": true, "contentMediaType": true, "contentSchema": true}

// MaxPatternInstructions bounds the compiled RE2 program of a pattern; MaxLenientEnum and MaxLenientSchemaBytes bound a gateway's schema.
// The structural caps of D147: a property or required name longer than MaxNameBytes, or a minimum or maximum of more than MaxBoundDigits significant digits, makes a
// schema absent (gateway) or refused (release); an object key of an instance longer than MaxKeyBytes fails closed on both paths.
const (
	MaxNameBytes   = 1024
	MaxBoundDigits = 64
	MaxKeyBytes    = 4096
)

const (
	MaxPatternInstructions = 2000
	MaxLenientEnum         = 4096
	MaxLenientSchemaBytes  = 256 << 10
)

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
				if len(name) > MaxNameBytes {
					return fmt.Errorf("a property name is longer than %d bytes", MaxNameBytes)
				}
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
				if len(s) > MaxNameBytes {
					return fmt.Errorf("a required name is longer than %d bytes", MaxNameBytes)
				}
				n.required = append(n.required, s)
				n.reqCost += 1 + len(s)/64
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
			limit := MaxEnum
			if b.lenient {
				limit = MaxLenientEnum
			}
			if !ok || len(list) == 0 || len(list) > limit {
				return fmt.Errorf("enum must have 1 to %d values", limit)
			}
			n.hasEnum, n.enumSet = true, make(map[string]struct{}, len(list))
			for _, x := range list {
				n.enumSet[canonText(x)] = struct{}{}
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
			syn, err := syntax.Parse(s, syntax.Perl)
			if err != nil {
				return errors.New("pattern is not an RE2 expression")
			}
			prog, err := syntax.Compile(syn.Simplify())
			if err != nil || len(prog.Inst) > MaxPatternInstructions {
				return fmt.Errorf("pattern compiles to more than %d RE2 instructions", MaxPatternInstructions)
			}
			n.pattern, n.patCost = re, len(prog.Inst)
		case "minimum", "maximum":
			num, ok := v.(json.Number)
			if !ok {
				return fmt.Errorf("%s must be a number", k)
			}
			f, ok := ratOfText(num.String())
			if !ok || sigDigits(num.String()) > MaxBoundDigits {
				return fmt.Errorf("%s is not a number of at most %d significant digits", k, MaxBoundDigits)
			}
			bits := f.Num().BitLen() + f.Denom().BitLen()
			if k == "minimum" {
				n.minR, n.hasMin, n.minBits = f, true, bits
			} else {
				n.maxR, n.hasMax, n.maxBits = f, true, bits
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
	case json.Number, float64, int, int64:
		if r, ok := numRat(t); ok {
			b.WriteString(ratCanon(r))
		} else {
			fmt.Fprint(b, t)
		}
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

// maxExponent bounds the exponent of a number the validator makes a rational of; a number beyond it is not a number here (it fails closed: on the gateway path
// the text is used). The library the tests compare with takes 1e10000 as a number, and building 10^10000 is what took 10 s to exhaust the budget (D144).
const maxExponent = 400

// ratOfText is the exact value of a JSON number.
func ratOfText(s string) (*big.Rat, bool) {
	if len(s) > 1024 {
		return nil, false
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || e > maxExponent || e < -maxExponent {
			return nil, false
		}
	}
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}

// sigDigits is the number of significant digits of a number's text: the digits of the mantissa without the leading zeros.
func sigDigits(text string) int {
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		text = text[:i]
	}
	n := 0
	started := false
	for _, c := range text {
		if c >= '0' && c <= '9' {
			if c != '0' {
				started = true
			}
			if started {
				n++
			}
		}
	}
	return n
}

// numRat is the exact value of a number of the instance tree.
func numRat(v any) (*big.Rat, bool) {
	switch t := v.(type) {
	case json.Number:
		return ratOfText(t.String())
	case float64:
		r := new(big.Rat)
		if r.SetFloat64(t) == nil {
			return nil, false
		}
		return r, true
	case int:
		return new(big.Rat).SetInt64(int64(t)), true
	case int64:
		return new(big.Rat).SetInt64(t), true
	}
	return nil, false
}

// ratCanon writes a rational so that equal numbers have one text: an integer as its digits, anything else in lowest terms.
func ratCanon(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	return r.RatString()
}

// run is one validation. The budget counts work, charged BEFORE the operation it pays for (ADR-0001 D141): a visit costs 1, a pattern its program size times
// the length of the string, a canonical form its bytes, a length count the string's length. An operation that would pass the budget is not run.
type run struct {
	ctx    context.Context
	budget int
	used   int
	memo   map[uintptr]string
	rats   map[string]*big.Rat // the instance numbers parsed so far, by text
	fail   *Violation
}

// charge pays for n units of work; ErrBudget when they are not there (the operation must not run), the context's error when it has ended. The context is
// looked at at EVERY call (one atomic load): a visit can cost milliseconds, so a count of units says nothing about how long ago it was last looked at (D144).
func (r *run) charge(n int) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if n > r.budget-r.used {
		return ErrBudget
	}
	r.used += n
	return nil
}

// rat is the exact value of a number of the instance, parsed at most once per validation. The text is charged before it is parsed: its length plus a sixteenth
// of its exponent (building 10^e is the cost); a number beyond maxExponent is not a number.
func (r *run) rat(v any) (*big.Rat, bool, error) {
	jn, isJSON := v.(json.Number)
	if !isJSON {
		if err := r.charge(1); err != nil {
			return nil, false, err
		}
		x, ok := numRat(v)
		return x, ok, nil
	}
	text := jn.String()
	if x, hit := r.rats[text]; hit {
		return x, x != nil, r.charge(1 + len(text)/16)
	}
	e := 0
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		e, _ = strconv.Atoi(strings.TrimPrefix(text[i+1:], "+"))
		if e < 0 {
			e = -e
		}
	}
	if err := r.charge(1 + len(text) + e/16); err != nil {
		return nil, false, err
	}
	x, ok := ratOfText(text)
	if !ok {
		x = nil
	}
	if r.rats == nil {
		r.rats = map[string]*big.Rat{}
	}
	r.rats[text] = x
	return x, ok, nil
}

// sortCost is what listing and sorting the keys of an object costs: the comparisons (k log k) and the bytes they read (a comparison reads up to the common
// prefix), and one pass over the keys to add their lengths up. It is charged before the keys are listed (D147).
func sortCost(t map[string]any) int {
	k := len(t)
	total := 0
	for key := range t {
		total += len(key)
	}
	lg := bits.Len(uint(k)) + 1
	return k + k*lg + total*lg/16
}

// canonInst writes the canonical text of an instance value, charging for every node and every byte as it goes, so that nothing is built before it is paid for.
func (r *run) canonInst(b *strings.Builder, v any) error {
	if err := r.charge(1); err != nil {
		return err
	}
	switch t := v.(type) {
	case map[string]any:
		k := len(t)
		if err := r.charge(k); err != nil { // the pass that adds the lengths up
			return err
		}
		if err := r.charge(sortCost(t)); err != nil {
			return err
		}
		keys := make([]string, 0, k)
		for key := range t {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := r.charge(len(key)); err != nil {
				return err
			}
			b.WriteString(quote(key))
			b.WriteByte(':')
			if err := r.canonInst(b, t[key]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, x := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := r.canonInst(b, x); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case string:
		if err := r.charge(len(t)); err != nil {
			return err
		}
		b.WriteString(quote(t))
	case json.Number, float64, int, int64:
		x, ok, err := r.rat(t)
		if err != nil {
			return err
		}
		if ok {
			if err := r.charge(1 + (x.Num().BitLen()+x.Denom().BitLen())/16); err != nil { // writing the digits of a big number
				return err
			}
			b.WriteString(ratCanon(x))
		} else {
			fmt.Fprint(b, t)
		}
	case bool:
		fmt.Fprint(b, t)
	case nil:
		b.WriteString("null")
	}
	return nil
}

// canon is the canonical text of an instance value, made at most once per validation for a container and charged for its bytes.
func (r *run) canon(v any) (string, error) {
	var key uintptr
	switch t := v.(type) {
	case map[string]any:
		if len(t) > 0 {
			key = reflect.ValueOf(t).Pointer()
		}
	case []any:
		if len(t) > 0 {
			key = reflect.ValueOf(t).Pointer()
		}
	}
	if key != 0 {
		if s, ok := r.memo[key]; ok {
			// made once, but every use of it (a hash for the enum set, a comparison with the const) reads all of it
			return s, r.charge(len(s))
		}
	}
	var sb strings.Builder
	if err := r.canonInst(&sb, v); err != nil {
		return "", err
	}
	s := sb.String()
	if err := r.charge(len(s)); err != nil {
		return "", err
	}
	if key != 0 {
		if r.memo == nil {
			r.memo = map[uintptr]string{}
		}
		r.memo[key] = s
	}
	return s, nil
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

// check reports whether inst satisfies n; the first failure is recorded in r.fail unless quiet. The instance location written there already has the
// property names the model chose replaced by "?".
func (r *run) check(n *node, inst any, at []string, quiet bool) (bool, error) {
	if err := r.charge(1); err != nil {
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
	var num *big.Rat
	isNum := false
	switch inst.(type) {
	case json.Number, float64, int, int64:
		isNum = true
		if n.types != 0 || n.hasMin || n.hasMax {
			var err error
			if num, _, err = r.rat(inst); err != nil {
				return false, err
			}
		}
	}
	if n.types != 0 && !typeOK(n.types, inst, isNum, num) {
		return bad("type")
	}
	if n.hasEnum || n.hasConst {
		got, err := r.canon(inst)
		if err != nil {
			return false, err
		}
		if n.hasEnum {
			if _, found := n.enumSet[got]; !found {
				return bad("enum")
			}
		}
		if n.hasConst && got != n.konst {
			return bad("const")
		}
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
			if err := r.charge(len(t)); err != nil {
				return false, err
			}
			l := utf8.RuneCountInString(t)
			if n.minLen >= 0 && l < n.minLen {
				return bad("minLength")
			}
			if n.maxLen >= 0 && l > n.maxLen {
				return bad("maxLength")
			}
		}
		if n.pattern != nil {
			if err := r.charge(n.patCost * (len(t) + 1)); err != nil {
				return false, err // the match is not run
			}
			if !n.pattern.MatchString(t) {
				return bad("pattern")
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
		// every loop is paid for before it runs: the required names, the enumeration and the sort of the keys, and each iteration over them (D144)
		if err := r.charge(n.reqCost); err != nil { // each required name is hashed whole
			return false, err
		}
		for _, name := range n.required {
			if _, ok := t[name]; !ok {
				return bad("required")
			}
		}
		if len(n.props) > 0 || n.noAddl || n.addl != nil {
			if err := r.charge(len(t)); err != nil { // the pass that adds the lengths up
				return false, err
			}
			if err := r.charge(sortCost(t)); err != nil {
				return false, err
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if err := r.charge(1 + len(k)/64); err != nil { // the lookup hashes the whole key
					return false, err
				}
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
					ok, err := r.check(n.addl, t[k], append(at, "?"), quiet) // a name the schema does not declare is the model's: never written
					if err != nil || !ok {
						return false, err
					}
				}
			}
		}
	}
	if isNum && num != nil {
		ib := num.Num().BitLen() + num.Denom().BitLen()
		if n.hasMin {
			if err := r.charge(1 + (ib+n.minBits)/64); err != nil { // a comparison reads both numbers
				return false, err
			}
			if num.Cmp(n.minR) < 0 {
				return bad("minimum")
			}
		}
		if n.hasMax {
			if err := r.charge(1 + (ib+n.maxBits)/64); err != nil {
				return false, err
			}
			if num.Cmp(n.maxR) > 0 {
				return bad("maximum")
			}
		}
	}
	return true, nil
}

func typeOK(mask kindMask, v any, isNum bool, num *big.Rat) bool {
	switch v.(type) {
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
	}
	if !isNum || num == nil {
		return false
	}
	if mask&tNumber != 0 {
		return true
	}
	return mask&tInteger != 0 && num.IsInt()
}
