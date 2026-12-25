package fakemodel

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// answerSchema is the schema a request holds the answer to, on either of OpenAI's wires.
type answerSchema struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
	Strict bool            `json:"strict"`
}

// refusal is what the real API says of a schema in strict mode when a subschema of it has no type, no $ref and no anyOf (asked on 2026-12-25), "" when it takes the schema. The other rules of
// strict mode are not checked.
func (a answerSchema) refusal() string {
	var schema any
	if !a.Strict || json.Unmarshal(a.Schema, &schema) != nil {
		return ""
	}
	at, found := untyped(schema, nil)
	if !found {
		return ""
	}
	return "Invalid schema for response_format '" + a.Name + "': In context=(" + strings.Join(at, ", ") + "), schema must have a 'type' key."
}

// untyped finds the first subschema without a type and says where it is. A definition is a schema of its own: the place is told from there, as the real API does.
func untyped(v any, at []string) ([]string, bool) {
	o, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	if o["type"] == nil && o["$ref"] == nil && o["anyOf"] == nil {
		return at, true
	}
	under := func(keys ...string) []string {
		for i, k := range keys {
			keys[i] = "'" + k + "'"
		}
		return slices.Concat(at, keys)
	}
	props, _ := o["properties"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(props)) {
		if where, found := untyped(props[name], under("properties", name)); found {
			return where, true
		}
	}
	if where, found := untyped(o["items"], under("items")); found {
		return where, true
	}
	list, _ := o["anyOf"].([]any)
	for i, x := range list {
		if where, found := untyped(x, under("anyOf", strconv.Itoa(i))); found {
			return where, true
		}
	}
	defs, _ := o["$defs"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(defs)) {
		if where, found := untyped(defs[name], nil); found {
			return where, true
		}
	}
	return nil, false
}

// refuseSchema answers 400 as the real API does. param was seen on /v1/responses; the one of /v1/chat/completions is taken to be the field's name there.
func (s *Server) refuseSchema(w http.ResponseWriter, param, message string) {
	const code = "invalid_json_schema"
	s.mu.Lock()
	s.strict400s++
	s.mu.Unlock()
	fmt.Fprintf(LogOut, "strict-400 %s\n", code) // one line per refusal, as for the other strict rules: an acceptance asserts there were none
	writeJSON(w, 400, map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error", "param": param, "code": code}})
}
