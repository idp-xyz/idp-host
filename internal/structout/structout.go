// Package structout holds the rules of structured output (ADR-0001 D127-D135): the schema a release may declare (a portable, closed subset of
// JSON Schema 2020-12 that no URL can reach), the view of it a provider is sent, and the strict parse of what a model answers.
//
// Nothing here reads a file or opens a connection: the compiler's loader refuses every URL.
package structout

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/dlclark/regexp2"
	"github.com/santhosh-tekuri/jsonschema/v6"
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

// denyLoader is the compiler's only loader: a $ref, a $schema or an $id base that is not in the document itself is an error.
type denyLoader struct{}

func (denyLoader) Load(string) (any, error) {
	return nil, errors.New("references outside the document are not allowed")
}

func newCompiler() *jsonschema.Compiler {
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(denyLoader{})
	return c
}

const schemaURL = "urn:idp:host:outputSchema"

func compileTree(tree any) (*jsonschema.Schema, error) {
	c := newCompiler()
	if err := c.AddResource(schemaURL, toPlain(tree)); err != nil {
		return nil, err
	}
	return c.Compile(schemaURL)
}

// SafeCompile compiles a schema that is not the HOST's own (a gateway tool's outputSchema) without letting it reach a file or an address,
// and refuses one that is cyclic or whose validation could run away (see analyze). It accepts every keyword.
func SafeCompile(raw json.RawMessage) (*jsonschema.Schema, error) {
	tree, err := parseOrdered(raw)
	if err != nil {
		return nil, errors.New("the schema is not JSON")
	}
	if err := analyze(tree); err != nil {
		return nil, err
	}
	return compileTree(tree)
}

// Schema is a release's output schema, compiled.
type Schema struct {
	raw      json.RawMessage
	compiled *jsonschema.Schema
}

// Raw is the schema as the release holds it (the key order kept).
func (s *Schema) Raw() json.RawMessage { return s.raw }

// Violation is where an instance broke the schema: locations only, never a value or the validator's message (which quotes the value).
type Violation struct{ InstanceLocation, KeywordLocation string }

// Validate checks a tree made by Parse (or any plain JSON tree) against the schema; nil when it is valid.
func (s *Schema) Validate(tree any) *Violation {
	err := s.compiled.Validate(tree)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return &Violation{}
	}
	out := ve.BasicOutput()
	for _, u := range out.Errors {
		if u.Error != nil {
			return &Violation{InstanceLocation: u.InstanceLocation, KeywordLocation: u.KeywordLocation}
		}
	}
	return &Violation{InstanceLocation: out.InstanceLocation, KeywordLocation: out.KeywordLocation}
}

var allowedKeywords = map[string]bool{"type": true, "properties": true, "required": true, "additionalProperties": true, "items": true, "enum": true, "const": true,
	"anyOf": true, "$ref": true, "description": true, "title": true, "minItems": true, "maxItems": true, "minLength": true, "maxLength": true,
	"pattern": true, "minimum": true, "maximum": true}

var types = map[string]bool{"object": true, "array": true, "string": true, "number": true, "integer": true, "boolean": true, "null": true}

// Compile checks a release's output schema against the rules of ADR-0001 D127 (as revised by D128) and compiles it. The error says which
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
	if err := analyze(root); err != nil {
		return nil, err
	}
	stripped := root.clone()
	stripped.del("$id") // the root's $id is only a base for relative references, and there are none
	c, err := compileTree(stripped)
	if err != nil {
		return nil, errors.New("the schema does not compile")
	}
	return &Schema{raw: append(json.RawMessage(nil), raw...), compiled: c}, nil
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
