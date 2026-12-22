package binding

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/idp-xyz/idp-eii/a2ui"
	"github.com/idp-xyz/idp-eii/catalog"
)

// Input is one value the member may set on a surface: declarations only, never a current value. HOST and Workspace rely
// on this shape. Today every Input is of kind "int": "bool" and "enum" are for catalog types that do not exist yet (see
// inputTypes).
type Input struct {
	Path string   `json:"path"`           // the key for Request.Set
	Kind string   `json:"kind"`           // "int", "bool" or "enum"
	Min  *int64   `json:"min,omitempty"`  // int, inclusive
	Max  *int64   `json:"max,omitempty"`  // int, inclusive
	Enum []string `json:"enum,omitempty"` // enum
}

// inputTypes are the catalog types a control edits, with the integers each can show: the kind and range of an input's
// parameter are those the catalog type of its path can show. MarginSlider and DynamicForm take their "value" as a
// targetBinding. The other scalar types (moneyBinding, percentBinding) are only displayed, and rows are not one value.
// No catalog type takes a boolean or an enumeration, so a Spec with such an input is refused until one does.
//
// catalog.json gives a type by name only. Its range is the one bindScalar holds the source's value to, so what a member
// may set is never refused for its range after the fetch when the source returns it.
var inputTypes = map[string]struct{ min, max int64 }{"targetBinding": {targetMin, targetMax}}

// Inputs lists what the member may set for this graph and this Request, by path: every path of Spec.Inputs that the
// graph shows and whose parameter Params does not pin. It makes the checks of Check, with the same errors, and fetches
// nothing; the list is empty, not nil, when there is nothing to set.
func (b *Binder) Inputs(nodes []a2ui.Object, req Request) ([]Input, error) {
	pl, err := b.prepare(nodes, req)
	if err != nil {
		return nil, err
	}
	out := []Input{}
	for _, path := range sortedKeys(b.spec.Inputs) {
		if !pl.paths[path] {
			continue
		}
		name, source := b.spec.Inputs[path], pl.chosen[path].Source
		if _, pinned := req.Params[source][name]; pinned {
			continue
		}
		out = append(out, inputOf(path, b.spec.Sources[source].Params[name]))
	}
	return out, nil
}

// inputOf describes an input by the declaration of its parameter, which validateInputs has accepted.
func inputOf(path string, p Param) Input {
	in := Input{Path: path}
	switch p.Type {
	case ParamInt:
		lo, hi := *p.Min, *p.Max // validateInputs: both are set
		in.Kind, in.Min, in.Max = "int", &lo, &hi
	case ParamBool:
		in.Kind = "bool"
	default:
		in.Kind, in.Enum = "enum", append([]string(nil), p.Enum...)
	}
	return in
}

// checkSet checks the member's values and returns them in canonical form by source and parameter. chosen says which
// source each path of the graph is read from. Error texts name a path only when the Spec binds it: any other key is a
// string of the client.
func (b *Binder) checkSet(req Request, chosen map[string]Binding) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	for _, path := range sortedKeys(req.Set) {
		v := req.Set[path]
		if v == nil {
			continue
		}
		name, ok := b.spec.Inputs[path]
		if !ok {
			shown := ""
			if _, bound := b.spec.Bindings[path]; bound {
				shown = path
			}
			return nil, fail(ErrBadParameter, "", shown, "", "not an input of the spec: the member cannot set it")
		}
		bd, ok := chosen[path]
		if !ok {
			return nil, fail(ErrBadParameter, "", path, name, "the member set a path the graph does not show")
		}
		if _, pinned := req.Params[bd.Source][name]; pinned {
			return nil, fail(ErrBadParameter, bd.Source, path, name, "pinned: the member cannot set it")
		}
		c, err := b.spec.Sources[bd.Source].Params[name].checkMember(v)
		if err != nil {
			return nil, fail(ErrBadParameter, bd.Source, path, name, err.Error())
		}
		if out[bd.Source] == nil {
			out[bd.Source] = map[string]any{}
		}
		out[bd.Source][name] = c
	}
	return out, nil
}

// checkMember is check for a member's value, which takes fewer Go types for an integer (see Request.Set).
func (p Param) checkMember(v any) (any, error) {
	if p.Type == ParamInt {
		switch x := v.(type) {
		case int, int64, float64:
		case json.Number:
			n, err := x.Int64() // as written: "30.0" and "3e1" are not integers here
			if err != nil {
				return nil, fmt.Errorf("not written as an integer in range")
			}
			v = n
		default:
			return nil, fmt.Errorf("not an integer in range")
		}
	}
	return p.check(v)
}

// validateInputs checks Spec.Inputs; the sources and bindings have been checked before.
func (s *Spec) validateInputs() error {
	bad := func(format string, args ...any) error {
		return failf(ErrInvalidSpec, "", "", "", format, args...)
	}
	usedBy := map[[2]string]string{} // source and parameter: the input path that sets it
	for _, path := range sortedKeys(s.Inputs) {
		name := s.Inputs[path]
		def, ok := s.Bindings[path]
		if !ok {
			return bad("input %q: the spec does not bind the path", path)
		}
		shows, ok := inputTypes[catalog.Rules.Paths[path]]
		if !ok {
			return bad("input %q: no control of the catalog edits a path of this type", path)
		}
		// the model picks the source, so what the member may set must not depend on the pick
		first, ok := s.Sources[def.Source].Params[name]
		for _, b := range append([]Binding{def}, s.Alternatives[path]...) {
			p, declared := s.Sources[b.Source].Params[name]
			if !ok || !declared {
				return bad("input %q: a source that serves the path does not declare parameter %q", path, name)
			}
			if !reflect.DeepEqual(p, first) {
				return bad("input %q: sources %s and %s declare parameter %q differently", path, def.Source, b.Source, name)
			}
			key := [2]string{b.Source, name}
			if other, dup := usedBy[key]; dup {
				return bad("parameter %s.%s has two input paths, %q and %q", b.Source, name, other, path)
			}
			usedBy[key] = path
		}
		switch {
		case first.SessionOnly:
			return bad("input %q: parameter %q is session-only", path, name)
		case first.Type == ParamInt && (first.Min == nil || first.Max == nil):
			return bad("input %q: integer parameter %q needs both bounds", path, name)
		case first.Type == ParamString && len(first.Enum) == 0:
			return bad("input %q: string parameter %q needs an enumeration", path, name)
		case first.Type != ParamInt || *first.Min < shows.min || *first.Max > shows.max:
			return bad("input %q: parameter %q does not fit the path's catalog type, an integer from %d to %d", path, name, shows.min, shows.max)
		}
	}
	return nil
}
