// Package structout holds the rules of structured output (ADR-0001 D127-D135): the schema a release may declare (a portable, closed subset of
// JSON Schema 2020-12 that no URL can reach), the view of it a provider is sent, and the strict parse of what a model answers.
//
// Nothing here reads a file or opens a connection: the compiler's loader refuses every URL.
package structout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
)

// The limits of a release's schema and, in the release's own output settings, of an answer.
const (
	DefaultMaxBytes = 64 << 10  // an answer, unless the release says otherwise
	MaxMaxBytes     = 256 << 10 // the most a release may allow
	DefaultMaxDepth = 32
	MaxMaxDepth     = 64
	MaxSchemaBytes  = 64 << 10
	MaxSchemaDepth  = 32
	MaxDefs         = 64
	MaxEnum         = 256
	MaxPattern      = 512
	MaxAnyOfProduct = 256
)

const draft2020 = "https://json-schema.org/draft/2020-12/schema"

// SafeCompile compiles a schema that is not the HOST's own (a gateway tool's outputSchema): the annotation keywords are ignored and every other
// keyword the interpreter lacks makes the schema unusable (the caller treats it as absent): $anchor, $dynamicRef, a $ref that is not #/$defs/<name>,
// $id, oneOf, allOf, not, if, patternProperties, prefixItems, contains, dependent*, unevaluated*. A schema that is recursive, or whose anyOf branch
// counts multiply to more than 256 along a path, is refused too. Nothing is read from a file or an address.
func SafeCompile(raw json.RawMessage) (*Schema, error) {
	tree, err := parseOrdered(raw)
	if err != nil {
		return nil, errors.New("the schema is not JSON")
	}
	root, ok := tree.(*Obj)
	if !ok {
		return nil, errors.New("the schema must be an object")
	}
	n, err := compileTree(root, true)
	if err != nil {
		return nil, err
	}
	return &Schema{raw: append(json.RawMessage(nil), raw...), root: n}, nil
}

// ErrBudget is the error of a validation that visited more nodes than its budget allows.
var ErrBudget = errors.New("the validation passed its work budget")

// Schema is a compiled schema (a release's output schema, or a gateway's outputSchema).
type Schema struct {
	raw  json.RawMessage
	root *node
}

// Raw is the schema as it was given (the key order kept).
func (s *Schema) Raw() json.RawMessage { return s.raw }

// Violation is where an instance broke the schema: locations only, never a value or a message that quotes one. A segment of the instance location
// that is not an array index or a property the schema declares is "?": the model chose it.
type Violation struct{ InstanceLocation, KeywordLocation string }

// Validate checks a plain tree (made by Parse, or ParseTree) against the schema within the work budget (visits of a schema node and an instance
// node; zero or less means Budget). It returns the first violation, ErrBudget when the budget is passed, or the context's error.
func (s *Schema) Validate(ctx context.Context, tree any, budget int) (*Violation, error) {
	if budget <= 0 {
		budget = Budget
	}
	r := &run{ctx: ctx, budget: budget}
	ok, err := r.check(s.root, tree, nil, false)
	if err != nil {
		return nil, err
	}
	if ok {
		return nil, nil
	}
	if r.fail == nil {
		r.fail = &Violation{}
	}
	r.fail.InstanceLocation = s.maskLocation(r.fail.InstanceLocation)
	return r.fail, nil
}

// maskLocation replaces every segment that is neither an array index nor a property the schema declares by "?".
func (s *Schema) maskLocation(loc string) string {
	if loc == "" {
		return ""
	}
	declared := map[string]bool{}
	var walk func(n *node, seen map[*node]bool)
	walk = func(n *node, seen map[*node]bool) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		for name, c := range n.props {
			declared[name] = true
			walk(c, seen)
		}
		for _, c := range n.anyOf {
			walk(c, seen)
		}
		walk(n.addl, seen)
		walk(n.items, seen)
		walk(n.ref, seen)
	}
	walk(s.root, map[*node]bool{})
	parts := strings.Split(loc[1:], "/")
	for i, p := range parts {
		un := strings.NewReplacer("~1", "/", "~0", "~").Replace(p)
		if _, err := strconv.Atoi(un); err == nil || declared[un] {
			continue
		}
		parts[i] = "?"
	}
	return "/" + strings.Join(parts, "/")
}

var allowedKeywords = map[string]bool{"type": true, "properties": true, "required": true, "additionalProperties": true, "items": true, "enum": true, "const": true,
	"anyOf": true, "$ref": true, "description": true, "title": true, "minItems": true, "maxItems": true, "minLength": true, "maxLength": true,
	"pattern": true, "minimum": true, "maximum": true}

var types = map[string]bool{"object": true, "array": true, "string": true, "number": true, "integer": true, "boolean": true, "null": true}

// Compile checks a release's output schema against the rules of ADR-0001 D128 and compiles it. The error says which
// rule, never more than the schema itself says.
func Compile(raw json.RawMessage) (*Schema, error) {
	if len(raw) > MaxSchemaBytes {
		return nil, fmt.Errorf("the schema is longer than %d bytes", MaxSchemaBytes)
	}
	tree, err := parseOrdered(raw)
	if err != nil {
		return nil, errors.New("the schema is not JSON (or repeats a key)")
	}
	root, ok := tree.(*Obj)
	if !ok {
		return nil, errors.New("the schema must be an object")
	}
	v := &checker{}
	if err := v.root(root); err != nil {
		return nil, err
	}
	stripped := root.clone()
	stripped.del("$id") // the root's $id is only a base for relative references, and there are none
	n, err := compileTree(stripped, false)
	if err != nil {
		return nil, fmt.Errorf("the schema does not compile: %w", err)
	}
	return &Schema{raw: append(json.RawMessage(nil), raw...), root: n}, nil
}

type checker struct{ defs map[string]bool }

func (c *checker) root(o *Obj) error {
	for _, k := range o.Keys {
		switch k {
		case "$schema":
			if s, _ := o.Vals[k].(string); s != draft2020 {
				return errors.New("$schema must be " + draft2020)
			}
		case "$id":
			if _, ok := o.Vals[k].(string); !ok {
				return errors.New("$id must be a string")
			}
		case "$defs":
			defs, ok := o.Vals[k].(*Obj)
			if !ok {
				return errors.New("$defs must be an object")
			}
			if len(defs.Keys) > MaxDefs {
				return fmt.Errorf("more than %d $defs", MaxDefs)
			}
			c.defs = map[string]bool{}
			for _, name := range defs.Keys {
				c.defs[name] = true
			}
		}
	}
	if !typeIncludes(o, "object") || len(typeList(o)) != 1 {
		return errors.New("the root must be of type object")
	}
	if defs, ok := o.Vals["$defs"].(*Obj); ok {
		for _, name := range defs.Keys {
			if err := c.schema(defs.Vals[name], 2); err != nil {
				return fmt.Errorf("$defs/%s: %w", name, err)
			}
		}
	}
	return c.schemaObj(o, 1, true)
}

func typeList(o *Obj) []string {
	switch t := o.Vals["type"].(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, x := range t {
			s, _ := x.(string)
			out = append(out, s)
		}
		return out
	}
	return nil
}

func typeIncludes(o *Obj, want string) bool {
	for _, t := range typeList(o) {
		if t == want {
			return true
		}
	}
	return false
}

func (c *checker) schema(v any, depth int) error {
	o, ok := v.(*Obj)
	if !ok {
		return errors.New("a subschema must be an object with a type, $ref, anyOf, enum or const (true, false and {} are not accepted)")
	}
	return c.schemaObj(o, depth, false)
}

var refRE = regexp.MustCompile(`^#/\$defs/([^/~%]+)$`)

func nonNegInt(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	i, err := n.Int64()
	return err == nil && i >= 0
}

func (c *checker) schemaObj(o *Obj, depth int, root bool) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("the schema nests deeper than %d levels", MaxSchemaDepth)
	}
	for _, k := range o.Keys {
		if allowedKeywords[k] || (root && (k == "$schema" || k == "$id" || k == "$defs")) {
			continue
		}
		return fmt.Errorf("keyword %q is not in the portable subset", k)
	}
	_, hasType := o.Vals["type"]
	_, hasRef := o.Vals["$ref"]
	_, hasAny := o.Vals["anyOf"]
	_, hasEnum := o.Vals["enum"]
	_, hasConst := o.Vals["const"]
	if !hasType && !hasRef && !hasAny && !hasEnum && !hasConst {
		return errors.New("a subschema needs one of type, $ref, anyOf, enum or const")
	}
	if hasType {
		tl := typeList(o)
		if len(tl) == 0 {
			return errors.New("type must be a name or a list of names")
		}
		for _, t := range tl {
			if !types[t] {
				return fmt.Errorf("unknown type %q", t)
			}
		}
	}
	if ap, has := o.Vals["additionalProperties"]; has {
		if b, ok := ap.(bool); !ok || b {
			return errors.New("additionalProperties must be false wherever it is written")
		}
	}
	if hasRef {
		for _, k := range o.Keys {
			if k != "$ref" && k != "title" && k != "description" {
				return errors.New("a $ref has no sibling keyword but title and description")
			}
		}
	}
	if typeIncludes(o, "object") {
		if ap, ok := o.Vals["additionalProperties"].(bool); !ok || ap {
			return errors.New("an object must have additionalProperties: false")
		}
		props, _ := o.Vals["properties"].(*Obj)
		if props == nil {
			props = newObj()
		}
		req := map[string]bool{}
		if rl, ok := o.Vals["required"].([]any); ok {
			for _, x := range rl {
				s, _ := x.(string)
				req[s] = true
				if _, ok := props.Vals[s]; !ok {
					return errors.New("required names a property the object does not have")
				}
			}
		}
		for _, p := range props.Keys {
			if !req[p] {
				return errors.New("required must list every property (an optional value is type [T, \"null\"])")
			}
		}
	}
	if props, ok := o.Vals["properties"]; ok {
		po, ok := props.(*Obj)
		if !ok {
			return errors.New("properties must be an object")
		}
		for _, name := range po.Keys {
			if err := c.schema(po.Vals[name], depth+1); err != nil {
				return err
			}
		}
	}
	if it, ok := o.Vals["items"]; ok {
		if err := c.schema(it, depth+1); err != nil {
			return err
		}
	}
	if a, ok := o.Vals["anyOf"]; ok {
		list, ok := a.([]any)
		if !ok || len(list) == 0 {
			return errors.New("anyOf must be a non-empty list")
		}
		for _, b := range list {
			if err := c.schema(b, depth+1); err != nil {
				return err
			}
		}
	}
	if r, ok := o.Vals["$ref"]; ok {
		s, _ := r.(string)
		m := refRE.FindStringSubmatch(s)
		if m == nil {
			return errors.New("$ref must be #/$defs/<name>")
		}
		if !c.defs[m[1]] {
			return errors.New("$ref names a definition that is not there")
		}
	}
	if e, ok := o.Vals["enum"]; ok {
		list, ok := e.([]any)
		if !ok || len(list) == 0 || len(list) > MaxEnum {
			return fmt.Errorf("enum must have 1 to %d values", MaxEnum)
		}
	}
	for _, k := range []string{"minItems", "maxItems", "minLength", "maxLength"} {
		if v, ok := o.Vals[k]; ok && !nonNegInt(v) {
			return fmt.Errorf("%s must be a non-negative integer", k)
		}
	}
	for _, k := range []string{"minimum", "maximum"} {
		if v, ok := o.Vals[k]; ok {
			if _, isNum := v.(json.Number); !isNum {
				return fmt.Errorf("%s must be a number", k)
			}
		}
	}
	for _, k := range []string{"description", "title"} {
		if v, ok := o.Vals[k]; ok {
			if _, isStr := v.(string); !isStr {
				return fmt.Errorf("%s must be a string", k)
			}
		}
	}
	if p, ok := o.Vals["pattern"]; ok {
		s, isStr := p.(string)
		if !isStr || len(s) > MaxPattern {
			return fmt.Errorf("pattern must be a string of at most %d bytes", MaxPattern)
		}
		if _, err := regexp.Compile(s); err != nil {
			return errors.New("pattern is not an RE2 expression")
		}
		if _, err := regexp2.Compile(s, regexp2.ECMAScript); err != nil {
			return errors.New("pattern is not an ECMAScript expression")
		}
	}
	return nil
}

// SchemaPrompt is what a model is told about the schema where the provider cannot be made to follow it (or only to write JSON): the whole
// schema, as the release wrote it, and the shape of the answer.
func SchemaPrompt(raw json.RawMessage) string {
	tree, err := parseOrdered(raw)
	compact := string(raw)
	if err == nil {
		compact = string(encode(tree))
	}
	return strings.Join([]string{
		"Answer with one JSON value that conforms to the JSON Schema below, and nothing else: no text before or after it, no code fence, no comments.",
		"Write every property the schema lists, in the order it lists them; give an optional value as null.",
		"JSON Schema:",
		compact,
	}, "\n")
}

// Budget is the default work budget of one validation: the (schema node, instance node) visits it may make (ADR-0001 D136). The operator sets it
// in the configuration (structured.validationBudget); tests may set it.
var Budget = 200000

// ParseTree reads a JSON document into the plain tree a Schema validates (numbers as json.Number); a duplicated key is an error.
func ParseTree(raw json.RawMessage) (any, error) {
	t, err := parseOrdered(raw)
	if err != nil {
		return nil, err
	}
	return toPlain(t), nil
}
