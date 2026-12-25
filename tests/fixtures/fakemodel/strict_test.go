package fakemodel

// strict: true is held to one rule of the real API's, on both of OpenAI's wires: every subschema says a type, a $ref or an anyOf (idp-host D425, asked of the real API on 2026-12-25).

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStrictRefusesASubschemaWithoutAType(t *testing.T) {
	old := LogOut
	defer func() { LogOut = old }()
	for name, c := range map[string]struct{ props, defs, at string }{ // at: where the refusal says it is, "" for a schema that is taken
		"a const":          {`{"component":{"const":"Card"}}`, `{}`, `('properties', 'component')`},
		"an enum":          {`{"a":{"type":"string"},"b":{"enum":["x"]}}`, `{}`, `('properties', 'b')`},
		"in a definition":  {`{"a":{"$ref":"#/$defs/d"}}`, `{"d":{"type":"object","properties":{"component":{"const":"Card"}}}}`, `('properties', 'component')`},
		"in items":         {`{"a":{"type":"array","items":{"enum":["x"]}}}`, `{}`, `('properties', 'a', 'items')`},
		"in an anyOf":      {`{"a":{"anyOf":[{"type":"null"},{"const":1}]}}`, `{}`, `('properties', 'a', 'anyOf', '1')`},
		"every one a type": {`{"a":{"const":"x","type":"string"},"b":{"anyOf":[{"type":["string","null"]},{"$ref":"#/$defs/d"}]},"type":{"type":"string"}}`, `{"d":{"type":"array","items":{"type":"integer"}}}`, ""},
	} {
		schema := json.RawMessage(`{"type":"object","properties":` + c.props + `,"$defs":` + c.defs + `}`)
		for _, strict := range []any{true, false, nil} {
			var log bytes.Buffer
			LogOut = &log
			s := New()
			srv := httptest.NewServer(s.Handler())
			chat, chatBody := post(t, srv.URL, "/v1/chat/completions", map[string]any{"model": "fake-1", "messages": []any{map[string]any{"role": "user", "content": "hello"}},
				"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "schema": schema, "strict": strict}}})
			srv.Close()
			resp, respText := postResponses(t, s, respBody(func(b map[string]any) {
				b["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": "answer", "schema": schema, "strict": strict}}
			}))
			if strict != true || c.at == "" {
				if chat != 200 || resp != 200 || s.Strict400s() != 0 || s.Calls() != 2 {
					t.Errorf("%s, strict %v: %d %s, %d %s", name, strict, chat, chatBody, resp, respText)
				}
				continue
			}
			for param, got := range map[string]struct {
				status int
				body   string
			}{"response_format": {chat, chatBody}, "text.format.schema": {resp, respText}} {
				var b struct{ Error map[string]any }
				_ = json.Unmarshal([]byte(got.body), &b)
				if got.status != 400 || len(b.Error) != 4 || b.Error["code"] != "invalid_json_schema" || b.Error["param"] != param || b.Error["type"] != "invalid_request_error" ||
					b.Error["message"] != "Invalid schema for response_format 'answer': In context="+c.at+", schema must have a 'type' key." {
					t.Errorf("%s, %s: %d %s", name, param, got.status, got.body)
				}
			}
			// an acceptance that asserts no strict-400 line sees it, and the model was not asked
			if s.Strict400s() != 2 || strings.Count(log.String(), "strict-400 invalid_json_schema\n") != 2 || s.Calls() != 0 {
				t.Errorf("%s: %d refusals, %d calls, log %q", name, s.Strict400s(), s.Calls(), log.String())
			}
		}
	}
}
