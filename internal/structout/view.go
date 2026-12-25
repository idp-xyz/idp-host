package structout

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Transform is what a provider cannot take of a schema (ADR-0001 D129): the keywords it does not support, and whether it follows a $ref.
type Transform struct {
	Drop       []string
	InlineRefs bool
	// Typed adds the type of the values to every subschema that has a const or an enum and says no type, $ref or anyOf (D425): OpenAI's strict mode refuses one that says none.
	Typed bool
	// MaxBytes bounds the view while it is built (inlining can make it grow exponentially): the provider's declared byte limit, else DefaultViewBytes.
	MaxBytes int
}

// DefaultViewBytes is the bound of a view whose provider declares none.
const DefaultViewBytes = 256 << 10

// ViewStats measure the schema a provider is sent.
type ViewStats struct {
	Depth      int // levels of subschemas, the root being 1
	Properties int // properties of every object, all levels
	EnumValues int // values of every enum
	Bytes      int
	Dropped    []string // the keywords that were removed, sorted
}

// ViewLimits are what a provider declares it can take; zero is no declared limit.
type ViewLimits struct{ MaxDepth, MaxProperties, MaxEnumValues, MaxBytes int }

// Check says which declared limit the view passes.
func (l ViewLimits) Check(st ViewStats) error {
	switch {
	case l.MaxDepth > 0 && st.Depth > l.MaxDepth:
		return fmt.Errorf("depth %d is above the provider's limit of %d", st.Depth, l.MaxDepth)
	case l.MaxProperties > 0 && st.Properties > l.MaxProperties:
		return fmt.Errorf("properties %d are above the provider's limit of %d", st.Properties, l.MaxProperties)
	case l.MaxEnumValues > 0 && st.EnumValues > l.MaxEnumValues:
		return fmt.Errorf("enum values %d are above the provider's limit of %d", st.EnumValues, l.MaxEnumValues)
	case l.MaxBytes > 0 && st.Bytes > l.MaxBytes:
		return fmt.Errorf("bytes %d are above the provider's limit of %d", st.Bytes, l.MaxBytes)
	}
	return nil
}

// View is the schema as a provider is sent it: the root $id removed (it is the HOST's base, not the provider's), the keywords of t.Drop
// removed wherever they are keywords (a property of that name stays), refs inlined when the provider cannot follow them, everything else,
// the descriptions and the order of the fields included, as the release wrote it. The HOST validates against the full schema, always.
func View(raw json.RawMessage, t Transform) (json.RawMessage, ViewStats, error) {
	tree, err := parseOrdered(raw)
	if err != nil {
		return nil, ViewStats{}, errors.New("the schema is not JSON")
	}
	root, ok := tree.(*Obj)
	if !ok {
		return nil, ViewStats{}, errors.New("the schema must be an object")
	}
	root = root.clone()
	root.del("$id")
	var defs *Obj
	if d, ok := root.Vals["$defs"].(*Obj); ok {
		defs = d
	}
	var cur any = root
	if t.InlineRefs {
		var err error
		limit := t.MaxBytes
		if limit <= 0 {
			limit = DefaultViewBytes
		}
		if cur, err = inline(root, defs, 0, &viewBudget{left: limit}); err != nil {
			return nil, ViewStats{}, err
		}
		cur.(*Obj).del("$defs")
	}
	if t.Typed { // before the drop: a const that is not sent still says its type
		addTypes(cur)
	}
	drop := map[string]bool{}
	for _, k := range t.Drop {
		drop[k] = true
	}
	dropped := map[string]bool{}
	cur = dropKeys(cur, drop, dropped)
	out := encode(cur)
	st := ViewStats{Bytes: len(out)}
	st.Depth, st.Properties, st.EnumValues = measure(cur, 1)
	for k := range dropped {
		st.Dropped = append(st.Dropped, k)
	}
	sort.Strings(st.Dropped)
	return out, st, nil
}

// viewBudget counts the bytes of the view as it is built: inlining a definition that is used three times per level makes the view grow as 3^levels, so the
// building stops as soon as it passes the bound (a 2.2 KB schema made a 36 MB view).
type viewBudget struct{ left int }

func (b *viewBudget) spend(n int) error {
	b.left -= n
	if b.left < 0 {
		return errors.New("the provider view is too large")
	}
	return nil
}

func inline(v any, defs *Obj, depth int, b *viewBudget) (any, error) {
	if depth > 64 {
		return nil, errors.New("references nest too deep to inline")
	}
	switch t := v.(type) {
	case *Obj:
		if ref, ok := t.Vals["$ref"].(string); ok && defs != nil && strings.HasPrefix(ref, "#/$defs/") {
			def, ok := defs.Vals[strings.TrimPrefix(ref, "#/$defs/")]
			if !ok {
				return nil, errors.New("a $ref names a definition that is not there")
			}
			target, err := inline(def, defs, depth+1, b)
			if err != nil {
				return nil, err
			}
			merged := target.(*Obj).clone()
			for _, k := range t.Keys {
				if k == "$ref" {
					continue
				}
				x, err := inline(t.Vals[k], defs, depth+1, b)
				if err != nil {
					return nil, err
				}
				merged.set(k, x)
			}
			return merged, nil
		}
		c := newObj()
		for _, k := range t.Keys {
			if err := b.spend(len(k) + 4); err != nil {
				return nil, err
			}
			if isLiteral(k) {
				if err := b.spend(encLen(t.Vals[k])); err != nil {
					return nil, err
				}
				c.set(k, t.Vals[k])
				continue
			}
			x, err := inline(t.Vals[k], defs, depth+1, b)
			if err != nil {
				return nil, err
			}
			c.set(k, x)
		}
		return c, nil
	case string:
		return v, b.spend(len(t) + 2)
	case json.Number:
		return v, b.spend(len(t.String()))
	case bool, nil:
		return v, b.spend(5)
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			y, err := inline(x, defs, depth+1, b)
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	}
	return v, nil
}

// dropKeys removes keywords from schemas; the names of properties and definitions are not keywords.
func dropKeys(v any, drop, dropped map[string]bool) any {
	o, ok := v.(*Obj)
	if !ok {
		return v
	}
	c := newObj()
	for _, k := range o.Keys {
		if drop[k] {
			dropped[k] = true
			continue
		}
		val := o.Vals[k]
		switch k {
		case "properties", "$defs":
			if m, ok := val.(*Obj); ok {
				mc := newObj()
				for _, name := range m.Keys {
					mc.set(name, dropKeys(m.Vals[name], drop, dropped))
				}
				val = mc
			}
		case "items":
			val = dropKeys(val, drop, dropped)
		case "anyOf":
			if list, ok := val.([]any); ok {
				out := make([]any, len(list))
				for i, x := range list {
					out[i] = dropKeys(x, drop, dropped)
				}
				val = out
			}
		}
		c.set(k, val)
	}
	return c
}

// addTypes is Transform.Typed, on the view's own tree.
func addTypes(v any) {
	o, ok := v.(*Obj)
	if !ok {
		return
	}
	for _, k := range []string{"properties", "$defs"} {
		if m, ok := o.Vals[k].(*Obj); ok {
			for _, name := range m.Keys {
				addTypes(m.Vals[name])
			}
		}
	}
	addTypes(o.Vals["items"])
	list, _ := o.Vals["anyOf"].([]any)
	for _, x := range list {
		addTypes(x)
	}
	for _, k := range []string{"type", "$ref", "anyOf"} {
		if _, ok := o.Vals[k]; ok {
			return
		}
	}
	values, _ := o.Vals["enum"].([]any)
	if c, ok := o.Vals["const"]; ok {
		values = []any{c}
	}
	switch types := typesOf(values); len(types) {
	case 0:
	case 1:
		o.set("type", types[0])
	default:
		o.set("type", types)
	}
}

// typesOf is the types of literal values in the order they appear, none when one of them is an object or an array: such a type would need its fields said too.
func typesOf(values []any) []any {
	number := "integer"
	for _, v := range values {
		if n, ok := v.(json.Number); ok && strings.ContainsAny(n.String(), ".eE") {
			number = "number" // which an integer is as well
		}
	}
	var types []any
	for _, v := range values {
		typ := ""
		switch v.(type) {
		case string:
			typ = "string"
		case bool:
			typ = "boolean"
		case nil:
			typ = "null"
		case json.Number:
			typ = number
		default:
			return nil
		}
		if !slices.Contains(types, any(typ)) {
			types = append(types, typ)
		}
	}
	return types
}

func measure(v any, depth int) (maxDepth, props, enums int) {
	o, ok := v.(*Obj)
	if !ok {
		return depth - 1, 0, 0
	}
	maxDepth = depth
	sub := func(x any) {
		d, p, e := measure(x, depth+1)
		maxDepth, props, enums = max(maxDepth, d), props+p, enums+e
	}
	if list, ok := o.Vals["enum"].([]any); ok {
		enums += len(list)
	}
	if m, ok := o.Vals["properties"].(*Obj); ok {
		props += len(m.Keys)
		for _, n := range m.Keys {
			sub(m.Vals[n])
		}
	}
	if m, ok := o.Vals["$defs"].(*Obj); ok {
		for _, n := range m.Keys {
			sub(m.Vals[n])
		}
	}
	if x, ok := o.Vals["items"]; ok {
		sub(x)
	}
	if list, ok := o.Vals["anyOf"].([]any); ok {
		for _, x := range list {
			sub(x)
		}
	}
	return maxDepth, props, enums
}

// encLen is the number of bytes a value takes when it is written (what the view's budget counts for a literal).
func encLen(v any) int {
	switch t := v.(type) {
	case *Obj:
		n := 2
		for _, k := range t.Keys {
			n += len(k) + 4 + encLen(t.Vals[k])
		}
		return n
	case []any:
		n := 2
		for _, x := range t {
			n += encLen(x) + 1
		}
		return n
	case string:
		return len(t) + 2
	case json.Number:
		return len(t.String())
	}
	return 5
}
