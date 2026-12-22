package validate

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/idp-xyz/idp-eii/a2ui"
	"github.com/idp-xyz/idp-eii/catalog"
)

// MaxGraphBytes is the most a model's component list may weigh (the lab stream's limit for one tree).
const MaxGraphBytes = 65536

// ErrShape is a model output that does not match catalog.ComponentGraphSchema.
var ErrShape = errors.New("component graph does not match the schema")

// ParseGraph is the whole check of a model's structured output: strict JSON (no duplicate keys, no invalid Unicode), the
// shape of catalog.ComponentGraphSchema ({"components": [...]}, each node exactly one catalog component with exactly its
// properties, bindings only {"@path": p} of the right type), then Validate (unique ids, existing children, one parent,
// no cycle, root, depth, bytes). It returns the nodes that Validate accepted. Anything else is an error and the output is
// refused: HOST gives the Schema to the model as its structured-output schema (idp-host D63-10) and calls this before
// it uses anything the model returned.
func ParseGraph(raw []byte) ([]a2ui.Object, error) {
	if len(raw) > MaxGraphBytes {
		return nil, ErrShape
	}
	if err := strictJSON(raw); err != nil {
		return nil, err
	}
	if err := CheckShape(raw); err != nil {
		return nil, err
	}
	var g struct {
		Components json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(raw, &g); err != nil || len(g.Components) > MaxGraphBytes {
		return nil, ErrShape
	}
	return Validate(g.Components)
}

// Graph is a model output that ParseGraphWith accepted: the nodes Validate accepted and the data requests that matched
// the schema of the Spec. The requests are still untrusted: binding.Bind checks them against the Spec again.
type Graph struct {
	Nodes    []a2ui.Object
	Requests []catalog.DataRequest
}

// ParseGraphWith is ParseGraph for a model that was given a per-Spec schema (catalog.SchemaFor, binding.SchemaFor): the
// output is {"components": [...], "dataRequests": [...]}. After strict JSON and the shape check against schema it
// checks what the strict subset of the schema cannot say: at most catalog.MaxDataRequests requests, unique request ids,
// one request per source, a path at most once. Then the nodes go through Validate. The data requests carry no data; the
// session's parameters, which win over the model's, are not in the graph at all (binding.Request).
func ParseGraphWith(raw, schema []byte) (*Graph, error) {
	if len(raw) > MaxGraphBytes {
		return nil, ErrShape
	}
	if err := strictJSON(raw); err != nil {
		return nil, err
	}
	if err := CheckShapeWith(raw, schema); err != nil {
		return nil, err
	}
	var g struct {
		Components   json.RawMessage       `json:"components"`
		DataRequests []catalog.DataRequest `json:"dataRequests"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, ErrShape
	}
	if len(g.DataRequests) > catalog.MaxDataRequests {
		return nil, fmt.Errorf("%w: more than %d data requests", ErrShape, catalog.MaxDataRequests)
	}
	ids, sources, paths := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range g.DataRequests {
		if ids[r.ID] || sources[r.Source] {
			return nil, fmt.Errorf("%w: repeated request id or source", ErrShape)
		}
		ids[r.ID], sources[r.Source] = true, true
		if len(r.Bind) == 0 {
			return nil, fmt.Errorf("%w: a request binds no path", ErrShape)
		}
		for _, p := range r.Bind {
			if paths[p] {
				return nil, fmt.Errorf("%w: a path is bound by two requests", ErrShape)
			}
			paths[p] = true
		}
	}
	nodes, err := Validate(g.Components)
	if err != nil {
		return nil, err
	}
	return &Graph{Nodes: nodes, Requests: g.DataRequests}, nil
}

// CheckShape checks raw JSON against catalog.ComponentGraphSchema with an interpreter of the keywords that the
// generator (tools/json_schema.mjs) emits: type, properties, required, additionalProperties, const, enum, items,
// minItems, maxItems, minLength, maxLength, pattern, anyOf, $ref, $defs. A schema with any other keyword is refused,
// so a generator change cannot silently weaken the check. It does not do the graph-level checks of Validate.
func CheckShape(raw []byte) error { return CheckShapeWith(raw, catalog.ComponentGraphSchema) }

// CheckShapeWith is CheckShape against another schema, for example the one catalog.SchemaFor generated for a Spec. The
// compiled schema is cached by its content.
func CheckShapeWith(raw, schemaJSON []byte) error {
	schema, err := loadSchema(schemaJSON)
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ErrShape
	}
	if err := schema.check(v, schema.root, 0); err != nil {
		return fmt.Errorf("%w: %v", ErrShape, err)
	}
	return nil
}

type compiled struct {
	root map[string]any
	defs map[string]any
	res  map[string]*regexp.Regexp
}

var (
	schemaMu    sync.Mutex
	schemaCache = map[[32]byte]*compiled{}
)

var known = map[string]bool{"$schema": true, "$id": true, "title": true, "description": true, "$defs": true, "type": true, "properties": true, "required": true,
	"additionalProperties": true, "const": true, "enum": true, "items": true, "minItems": true, "maxItems": true, "minLength": true, "maxLength": true, "pattern": true, "anyOf": true, "$ref": true,
	"minimum": true, "maximum": true}

func loadSchema(raw []byte) (*compiled, error) {
	key := sha256.Sum256(raw)
	schemaMu.Lock()
	defer schemaMu.Unlock()
	if c, ok := schemaCache[key]; ok {
		return c, nil
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	c := &compiled{root: root, res: map[string]*regexp.Regexp{}}
	c.defs, _ = root["$defs"].(map[string]any)
	var walk func(any) error
	walk = func(s any) error {
		m, ok := s.(map[string]any)
		if !ok {
			return nil
		}
		for k, v := range m {
			if !known[k] {
				return fmt.Errorf("unsupported schema keyword %q", k)
			}
			switch k {
			case "properties", "$defs":
				sub, _ := v.(map[string]any)
				for _, e := range sub {
					if err := walk(e); err != nil {
						return err
					}
				}
			case "items", "additionalProperties":
				if err := walk(v); err != nil {
					return err
				}
			case "anyOf":
				list, _ := v.([]any)
				for _, e := range list {
					if err := walk(e); err != nil {
						return err
					}
				}
			case "pattern":
				re, err := regexp.Compile(v.(string))
				if err != nil {
					return err
				}
				c.res[v.(string)] = re
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	schemaCache[key] = c
	return c, nil
}

func (c *compiled) check(v any, s map[string]any, depth int) error {
	if depth > 40 {
		return errors.New("too deep")
	}
	if ref, ok := s["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/$defs/")
		target, ok := c.defs[name].(map[string]any)
		if !ok || name == ref {
			return fmt.Errorf("unresolved reference %s", ref)
		}
		return c.check(v, target, depth+1)
	}
	if alts, ok := s["anyOf"].([]any); ok {
		for _, a := range alts {
			if c.check(v, a.(map[string]any), depth+1) == nil {
				return nil
			}
		}
		return errors.New("matches none of the alternatives")
	}
	if want, ok := s["const"]; ok && !reflect.DeepEqual(v, want) {
		return errors.New("not the constant")
	}
	if list, ok := s["enum"].([]any); ok {
		found := false
		for _, e := range list {
			found = found || reflect.DeepEqual(v, e)
		}
		if !found {
			return errors.New("not in the enumeration")
		}
	}
	switch s["type"] {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return errors.New("not an object")
		}
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if _, has := m[r.(string)]; !has {
					return fmt.Errorf("missing %s", r)
				}
			}
		}
		for k, e := range m {
			sub, declared := props[k].(map[string]any)
			if !declared {
				if s["additionalProperties"] == false {
					return fmt.Errorf("unexpected property %q", k)
				}
				continue
			}
			if err := c.check(e, sub, depth+1); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			return errors.New("not an array")
		}
		if n, ok := s["minItems"].(float64); ok && float64(len(a)) < n {
			return errors.New("too few items")
		}
		if n, ok := s["maxItems"].(float64); ok && float64(len(a)) > n {
			return errors.New("too many items")
		}
		if items, ok := s["items"].(map[string]any); ok {
			for i, e := range a {
				if err := c.check(e, items, depth+1); err != nil {
					return fmt.Errorf("[%d]: %w", i, err)
				}
			}
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			return errors.New("not a string")
		}
		n := utf8.RuneCountInString(str)
		if m, ok := s["minLength"].(float64); ok && float64(n) < m {
			return errors.New("too short")
		}
		if m, ok := s["maxLength"].(float64); ok && float64(n) > m {
			return errors.New("too long")
		}
		if p, ok := s["pattern"].(string); ok && !c.res[p].MatchString(str) {
			return errors.New("does not match the pattern")
		}
	case "integer":
		f, ok := v.(float64)
		if !ok || f != math.Trunc(f) {
			return errors.New("not an integer")
		}
		return c.checkRange(f, s)
	case "boolean":
		if _, ok := v.(bool); !ok {
			return errors.New("not a boolean")
		}
	case "null":
		if v != nil {
			return errors.New("not null")
		}
	case nil:
	default:
		return fmt.Errorf("unsupported type %v", s["type"])
	}
	return nil
}

func (c *compiled) checkRange(f float64, s map[string]any) error {
	if m, ok := s["minimum"].(float64); ok && f < m {
		return errors.New("below the minimum")
	}
	if m, ok := s["maximum"].(float64); ok && f > m {
		return errors.New("above the maximum")
	}
	return nil
}
