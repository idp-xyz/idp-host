package structout

// The view for a provider in strict mode (D425): OpenAI refuses a subschema that says no type, a const or an enum included.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// untyped lists the places of a view that say neither a type nor a $ref nor an anyOf.
func untyped(t *testing.T, view []byte) []string {
	t.Helper()
	tree, err := parseOrdered(view)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(v any, at string)
	walk = func(v any, at string) {
		o, ok := v.(*Obj)
		if !ok {
			t.Fatalf("%s is no object", at)
		}
		_, typ := o.Vals["type"]
		_, ref := o.Vals["$ref"]
		_, any_ := o.Vals["anyOf"]
		if !typ && !ref && !any_ {
			out = append(out, at)
		}
		for _, k := range []string{"properties", "$defs"} {
			if m, ok := o.Vals[k].(*Obj); ok {
				for _, n := range m.Keys {
					walk(m.Vals[n], at+"/"+k+"/"+n)
				}
			}
		}
		if x, ok := o.Vals["items"]; ok {
			walk(x, at+"/items")
		}
		list, _ := o.Vals["anyOf"].([]any)
		for _, x := range list {
			walk(x, at+"/anyOf")
		}
	}
	walk(tree, "#")
	return out
}

// The two files are what OpenAI was sent on 2026-12-25 with strict: true: the schema of a surface, which it answered 400 (a subschema "must have a 'type' key"), and the same with
// the types added, which it answered 200.
func TestTheStrictViewIsTheOneOpenAITook(t *testing.T) {
	refused, err := os.ReadFile("testdata/openai-strict-refused.json")
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := os.ReadFile("testdata/openai-strict-accepted.json")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(untyped(t, refused)); n != 16 {
		t.Fatalf("the refused schema has %d places without a type: this test proves nothing", n)
	}
	plain, st, err := View(refused, Transform{})
	if err != nil || string(plain) != string(refused) || st.Bytes != len(refused) {
		t.Errorf("without the switch the view is not what it was: %v, %d bytes", err, st.Bytes)
	}
	view, st, err := View(refused, Transform{Typed: true})
	if err != nil || string(view) != string(accepted) {
		t.Errorf("%v\n got %s\nwant %s", err, view, accepted)
	}
	// the limits are held against what is sent, the types included
	if st.Bytes != len(accepted) || (ViewLimits{MaxBytes: len(refused)}).Check(st) == nil || (ViewLimits{MaxBytes: len(accepted)}).Check(st) != nil {
		t.Errorf("%d bytes are measured, %d are sent", st.Bytes, len(accepted))
	}
	for _, tr := range []Transform{{Typed: true}, {Typed: true, InlineRefs: true}, {Typed: true, Drop: []string{"const", "enum"}}} {
		if view, _, err = View(refused, tr); err != nil || len(untyped(t, view)) > 0 {
			t.Errorf("%+v: %v, no type at %v", tr, err, untyped(t, view))
		}
	}
}

func TestATypeIsTheOneOfTheValues(t *testing.T) {
	for in, want := range map[string]string{
		`{"const":"a"}`:                          `{"const":"a","type":"string"}`,
		`{"const":true}`:                         `{"const":true,"type":"boolean"}`,
		`{"const":null}`:                         `{"const":null,"type":"null"}`,
		`{"const":-3}`:                           `{"const":-3,"type":"integer"}`,
		`{"const":0.5}`:                          `{"const":0.5,"type":"number"}`,
		`{"const":1e3}`:                          `{"const":1e3,"type":"number"}`,
		`{"enum":["a","b"],"title":"t"}`:         `{"enum":["a","b"],"title":"t","type":"string"}`,
		`{"enum":["a",null,"b",1]}`:              `{"enum":["a",null,"b",1],"type":["string","null","integer"]}`,
		`{"enum":[1,2.5]}`:                       `{"enum":[1,2.5],"type":"number"}`,
		`{"enum":[1,"a",2.5,false]}`:             `{"enum":[1,"a",2.5,false],"type":["number","string","boolean"]}`,
		`{"const":"a","enum":["a",1]}`:           `{"const":"a","enum":["a",1],"type":"string"}`,
		`{"const":{"type":"x"}}`:                 `{"const":{"type":"x"}}`,
		`{"const":[1]}`:                          `{"const":[1]}`,
		`{"enum":["a",{"const":"b"}]}`:           `{"enum":["a",{"const":"b"}]}`,
		`{"type":["string"],"const":"a"}`:        `{"type":["string"],"const":"a"}`,
		`{"anyOf":[{"const":1}],"enum":[1]}`:     `{"anyOf":[{"const":1,"type":"integer"}],"enum":[1]}`,
		`{"$ref":"#/$defs/d"}`:                   `{"$ref":"#/$defs/d"}`,
		`{"$ref":"#/$defs/d","const":"a"}`:       `{"$ref":"#/$defs/d","const":"a"}`,
		`{"type":"array","items":{"const":"a"}}`: `{"type":"array","items":{"const":"a","type":"string"}}`,
		// a property may have the name of a keyword: it is a name there
		`{"type":"object","properties":{"const":{"type":"string"},"enum":{"const":"a"},"type":{"enum":[true]}}}`: `{"type":"object","properties":{"const":{"type":"string"},"enum":{"const":"a","type":"string"},"type":{"enum":[true],"type":"boolean"}}}`,
	} {
		wrap := func(s string) string {
			return `{"type":"object","properties":{"p":` + s + `},"$defs":{"d":` + s + `}}`
		}
		if got, _, err := View(json.RawMessage(wrap(in)), Transform{Typed: true}); err != nil || string(got) != wrap(want) {
			t.Errorf("%s: %v\n got %s\nwant %s", in, err, got, wrap(want))
		}
		if got, _, err := View(json.RawMessage(wrap(in)), Transform{}); err != nil || string(got) != wrap(in) {
			t.Errorf("%s: without the switch: %v %s", in, err, got)
		}
	}
	// an inlined definition has its type, and one that is referred to keeps the reference alone
	s := `{"type":"object","properties":{"p":{"$ref":"#/$defs/d","title":"t"}},"$defs":{"d":{"const":"a"}}}`
	if got, _, _ := View(json.RawMessage(s), Transform{Typed: true, InlineRefs: true}); string(got) != `{"type":"object","properties":{"p":{"const":"a","title":"t","type":"string"}}}` {
		t.Errorf("inlined: %s", got)
	}
	if got, _, _ := View(json.RawMessage(s), Transform{Typed: true}); !strings.Contains(string(got), `{"$ref":"#/$defs/d","title":"t"}`) {
		t.Errorf("a reference: %s", got)
	}
}
