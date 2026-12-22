package catalog

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
)

// MaxDataRequests is the most data requests one graph may carry (ADR-0001 D5, D25). A JSON Schema of the DeepSeek
// strict subset cannot say maxItems, so this is enforced by validate.ParseGraphWith and by binding.Bind.
const MaxDataRequests = 8

// DataRequest is one data request of the model: the source it picked from the Spec, the parameters it set, and the
// catalog paths it wants from that source. It carries no data. It is the only thing about data the model produces.
type DataRequest struct {
	ID     string         `json:"id"`
	Source string         `json:"source"`
	Params map[string]any `json:"params"`
	Bind   []string       `json:"bind"`
}

// Parameter types of a DataParam (JSON Schema type names).
const (
	DataInteger = "integer"
	DataString  = "string"
	DataBoolean = "boolean"
)

// DataParam is one parameter the model may set on a source.
type DataParam struct {
	Name string
	Type string // DataInteger, DataString or DataBoolean
	// Required: the model must give a value (no default and not optional). Otherwise the property is still present
	// (every property is required in the strict subset) but may be null, which means "not set".
	Required bool
	Min, Max *int64   // integers, inclusive
	Enum     []string // strings: exactly one of Enum and Pattern
	Pattern  string   // strings: full match; the generator anchors it
}

// DataSource is a source of the Spec as the model may see it: its name, the parameters the model may set (the
// session-only ones are not listed at all) and the catalog paths it can serve.
type DataSource struct {
	Name   string
	Params []DataParam
	Paths  []string
}

// DataSpec is what SchemaFor needs of a binding.Spec. It lives in this package because binding imports catalog.
// binding.Spec.DataSpec builds it.
type DataSpec struct{ Sources []DataSource }

var nameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// SchemaFor returns the JSON Schema (2020-12) of a graph with data requests for one Spec: the static
// ComponentGraphSchema plus a required top-level "dataRequests" array whose items are one closed object per source
// of the Spec: {id, source: const, params: exactly the model-settable parameters, bind: paths of that source}. A
// source, a parameter or a path the Spec does not declare cannot be written in it.
//
// It stays inside the DeepSeek strict tool-call subset (https://api-docs.deepseek.com/guides/tool_calls/): every
// property of every object is required, additionalProperties is false, and only type, properties, required,
// additionalProperties, items, enum, const, anyOf, pattern, minimum, maximum, $ref and $defs are used. An optional
// parameter is anyOf [its type, null]. What the subset cannot say (the number of requests, string length, unique
// ids and sources, which paths the graph shows) is checked by validate.ParseGraphWith and binding.Bind.
//
// With no source the schema is the static one (the model has nothing to request).
func SchemaFor(ds DataSpec) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(ComponentGraphSchema, &root); err != nil {
		return nil, err
	}
	defs := root["$defs"].(map[string]any)
	var alts []any
	for _, s := range ds.Sources {
		if len(s.Paths) == 0 {
			continue
		}
		def, err := requestDef(s)
		if err != nil {
			return nil, err
		}
		name := "request_" + s.Name
		if _, clash := defs[name]; clash {
			return nil, fmt.Errorf("source %s collides with a schema definition", s.Name)
		}
		defs[name] = def
		alts = append(alts, map[string]any{"$ref": "#/$defs/" + name})
	}
	if len(alts) == 0 {
		return json.MarshalIndent(root, "", "  ")
	}
	if _, clash := defs["dataRequest"]; clash {
		return nil, fmt.Errorf("dataRequest collides with a schema definition")
	}
	defs["dataRequest"] = map[string]any{"anyOf": alts}
	props := root["properties"].(map[string]any)
	props["dataRequests"] = map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/dataRequest"}}
	root["required"] = []any{"components", "dataRequests"}
	root["title"] = "EII component graph with data requests"
	root["description"] = fmt.Sprintf("%v Plus dataRequests: at most %d requests, each naming one source of the Spec, setting its declared parameters and listing the catalog paths it fills; at most one request per source, unique ids, every path shown by the graph (checked by the EII validator and binder, not by this schema). Values never come back to the model.", root["description"], MaxDataRequests)
	return json.MarshalIndent(root, "", "  ")
}

func requestDef(s DataSource) (map[string]any, error) {
	if !nameRE.MatchString(s.Name) {
		return nil, fmt.Errorf("source name %q", s.Name)
	}
	params := map[string]any{}
	var names []any
	for _, p := range s.Params {
		if !nameRE.MatchString(p.Name) {
			return nil, fmt.Errorf("parameter name %q of %s", p.Name, s.Name)
		}
		t, err := paramSchema(p)
		if err != nil {
			return nil, fmt.Errorf("parameter %s.%s: %w", s.Name, p.Name, err)
		}
		if !p.Required {
			t = map[string]any{"anyOf": []any{t, map[string]any{"type": "null"}}}
		}
		params[p.Name] = t
		names = append(names, p.Name)
	}
	sort.Slice(names, func(i, j int) bool { return names[i].(string) < names[j].(string) })
	if names == nil {
		names = []any{}
	}
	paths := make([]any, 0, len(s.Paths))
	for _, p := range s.Paths {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i].(string) < paths[j].(string) })
	props := map[string]any{
		"id":     map[string]any{"$ref": "#/$defs/componentId"},
		"source": map[string]any{"const": s.Name},
		"params": map[string]any{"type": "object", "properties": params, "required": names, "additionalProperties": false},
		"bind":   map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": paths}},
	}
	return map[string]any{"type": "object", "properties": props, "required": []any{"id", "source", "params", "bind"}, "additionalProperties": false}, nil
}

func paramSchema(p DataParam) (map[string]any, error) {
	switch p.Type {
	case DataInteger:
		if len(p.Enum) != 0 || p.Pattern != "" {
			return nil, fmt.Errorf("integer with enum or pattern")
		}
		t := map[string]any{"type": "integer"}
		if p.Min != nil {
			t["minimum"] = *p.Min
		}
		if p.Max != nil {
			t["maximum"] = *p.Max
		}
		return t, nil
	case DataBoolean:
		return map[string]any{"type": "boolean"}, nil
	case DataString:
		if (len(p.Enum) == 0) == (p.Pattern == "") {
			return nil, fmt.Errorf("a string needs exactly one of enum and pattern")
		}
		if p.Pattern != "" {
			if _, err := regexp.Compile("^(?:" + p.Pattern + ")$"); err != nil {
				return nil, err
			}
			return map[string]any{"type": "string", "pattern": "^(?:" + p.Pattern + ")$"}, nil
		}
		enum := make([]any, len(p.Enum))
		for i, e := range p.Enum {
			enum[i] = e
		}
		return map[string]any{"type": "string", "enum": enum}, nil
	}
	return nil, fmt.Errorf("type %q", p.Type)
}
