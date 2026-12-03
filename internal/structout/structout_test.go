package structout

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type vector struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

func vectors(t *testing.T) (good, bad []vector) {
	t.Helper()
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Good, Bad []vector }
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f.Good, f.Bad
}

func TestSharedVectorsGoodCompileAndBadAreRefused(t *testing.T) {
	good, bad := vectors(t)
	for _, v := range good {
		if _, err := Compile(v.Schema); err != nil {
			t.Errorf("good %q refused: %v", v.Name, err)
		}
	}
	for _, v := range bad {
		if _, err := Compile(v.Schema); err == nil {
			t.Errorf("bad %q compiled", v.Name)
		}
	}
}

// the EII component graph schema (idp-eii catalog/component-graph.schema.json at e84603e) and the output of binding.SchemaFor must pass
func TestTheEIISchemasCompileUnderTheRules(t *testing.T) {
	for _, f := range []string{"testdata/eii-component-graph.schema.json", "testdata/eii-binding-schemafor.json"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Compile(raw); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// A1: no $ref, $schema or $id base reads a file or opens a connection
func TestA1NothingIsFetchedOrRead(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(secret, []byte(`{"const":"read-from-disk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); _, _ = w.Write([]byte(`{"type":"string"}`)) }))
	defer srv.Close()
	obj := func(prop string) string {
		return `{"type":"object","properties":{"x":` + prop + `},"required":["x"],"additionalProperties":false}`
	}
	cases := map[string]string{
		"file ref":      obj(`{"$ref":"file://` + secret + `"}`),
		"http ref":      obj(`{"$ref":"` + srv.URL + `/x.json"}`),
		"urn ref":       obj(`{"$ref":"urn:example:thing"}`),
		"file $schema":  `{"$schema":"file://` + secret + `","type":"object"}`,
		"file $id base": `{"$id":"file://` + dir + `/","type":"object","properties":{"x":{"$ref":"secret.json"}},"required":["x"],"additionalProperties":false}`,
		"relative ref":  obj(`{"$ref":"secret.json"}`),
		"http $schema":  `{"$schema":"` + srv.URL + `/meta.json","type":"object"}`,
		"http $id+ref":  `{"$id":"` + srv.URL + `/a/","type":"object","properties":{"x":{"$ref":"b.json"}},"required":["x"],"additionalProperties":false}`,
	}
	for name, s := range cases {
		if _, err := Compile(json.RawMessage(s)); err == nil {
			t.Errorf("release rules: %s compiled", name)
		}
		// a relative reference with no base resolves to the document itself (nothing is loaded), so only the release rules refuse it
		if _, err := SafeCompile(json.RawMessage(s)); err == nil && name != "relative ref" {
			t.Errorf("gateway rules: %s compiled (a file or an address was loaded)", name)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests reached the server", n)
	}
}

// the gateway's schema keeps what the interpreter has: annotations are ignored, definitions are followed, and a keyword it lacks makes the schema absent
func TestSafeCompileAcceptsTheSupportedGatewaySchemas(t *testing.T) {
	for _, s := range []string{`{"type":"object","properties":{"a":{"type":"string","format":"email"}}}`, `{"type":"object","properties":{"a":{"$ref":"#/$defs/x"}},"$defs":{"x":{"type":"string"}}}`} {
		if _, err := SafeCompile(json.RawMessage(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{`{"type":"object","properties":{"a":{"oneOf":[{"type":"string"},{"type":"null"}]}}}`, `{"type":"object","properties":{"a":{"$ref":"#/definitions/x"}},"definitions":{"x":{"type":"string"}}}`} {
		if _, err := SafeCompile(json.RawMessage(s)); err == nil {
			t.Errorf("%s was accepted", s)
		}
	}
}

func defsChain(n, branches int) string {
	// $defs d0 .. d(n-1); each is an anyOf of `branches` objects that point at the next def; no cycle
	var b strings.Builder
	b.WriteString(`{"type":"object","properties":{"r":{"$ref":"#/$defs/d0"}},"required":["r"],"additionalProperties":false,"$defs":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"d%d":`, i)
		if i == n-1 {
			b.WriteString(`{"type":"string"}`)
			continue
		}
		b.WriteString(`{"anyOf":[`)
		for j := 0; j < branches; j++ {
			if j > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"type":"object","properties":{"k":{"$ref":"#/$defs/d%d"}},"required":["k"],"additionalProperties":false}`, i+1)
		}
		b.WriteString(`]}`)
	}
	b.WriteString("}}")
	return b.String()
}

// A2: every limit of the schema has its own refusal
func TestA2EveryLimitHasItsRefusal(t *testing.T) {
	deep := func(n int) string {
		s := `{"type":"string"}`
		for i := 0; i < n; i++ {
			s = `{"type":"object","properties":{"c":` + s + `},"required":["c"],"additionalProperties":false}`
		}
		return s
	}
	var enum []string
	for i := 0; i < MaxEnum+1; i++ {
		enum = append(enum, fmt.Sprint(i))
	}
	var defs []string
	for i := 0; i < MaxDefs+1; i++ {
		defs = append(defs, fmt.Sprintf(`"d%d":{"type":"string"}`, i))
	}
	var props []string
	for i := 0; i < 3000; i++ {
		props = append(props, fmt.Sprintf(`"p%d":{"type":"string","description":"%s"}`, i, strings.Repeat("x", 20)))
	}
	names := func(n int) string {
		var r []string
		for i := 0; i < n; i++ {
			r = append(r, fmt.Sprintf(`"p%d"`, i))
		}
		return strings.Join(r, ",")
	}
	cases := map[string]string{
		"too deep":           deep(MaxSchemaDepth + 1),
		"too many enum":      `{"type":"object","properties":{"a":{"enum":[` + strings.Join(enum, ",") + `]}},"required":["a"],"additionalProperties":false}`,
		"too many defs":      `{"type":"object","properties":{"a":{"$ref":"#/$defs/d0"}},"required":["a"],"additionalProperties":false,"$defs":{` + strings.Join(defs, ",") + `}}`,
		"too many bytes":     `{"type":"object","properties":{` + strings.Join(props, ",") + `},"required":[` + names(3000) + `],"additionalProperties":false}`,
		"anyOf product 343":  defsChain(4, 7),
		"anyOf product 4096": defsChain(7, 4),
	}
	for name, s := range cases {
		if _, err := Compile(json.RawMessage(s)); err == nil {
			t.Errorf("%s compiled", name)
		}
	}
	if _, err := Compile(json.RawMessage(deep(MaxSchemaDepth - 2))); err != nil {
		t.Errorf("a schema within the depth limit: %v", err)
	}
	if _, err := Compile(json.RawMessage(defsChain(4, 6))); err != nil { // 216 <= 256
		t.Errorf("anyOf product 216: %v", err)
	}
}

// A18: the reviewer's 647-byte schema (recursion through anyOf) took 6.7 s to refuse a 153-byte output and did not heed cancellation.
// It is refused when compiled, and the gateway's copy of it is refused too.
func TestA18TheRecursiveAnyOfSchemaIsRefusedOnBothPaths(t *testing.T) {
	var br []string
	for i := 0; i < 3; i++ {
		br = append(br, fmt.Sprintf(`{"type":"object","properties":{"k":{"const":%d},"c":{"$ref":"#/$defs/n"}},"required":["k","c"],"additionalProperties":false}`, i))
	}
	s := `{"type":"object","properties":{"root":{"$ref":"#/$defs/n"}},"required":["root"],"additionalProperties":false,"$defs":{"n":{"anyOf":[{"type":"null"},` + strings.Join(br, ",") + `]}}}`
	if _, err := Compile(json.RawMessage(s)); err == nil {
		t.Error("the release rules compiled it")
	}
	start := time.Now()
	if _, err := SafeCompile(json.RawMessage(s)); err == nil {
		t.Error("the gateway rules compiled it")
	}
	if time.Since(start) > time.Second {
		t.Error("the refusal itself is slow")
	}
	// the same with oneOf and a gateway-style definitions pointer
	g := strings.NewReplacer("anyOf", "oneOf", "$defs", "definitions").Replace(s)
	if _, err := SafeCompile(json.RawMessage(g)); err == nil {
		t.Error("oneOf/definitions variant compiled")
	}
}

func TestSafeCompileRefusesRefCyclesAndProductsButNotFlatSchemas(t *testing.T) {
	if _, err := SafeCompile(json.RawMessage(`{"$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/a"}}}`)); err == nil {
		t.Error("a pure $ref cycle compiled")
	}
	if _, err := SafeCompile(json.RawMessage(defsChain(4, 7))); err == nil {
		t.Error("anyOf product 343 compiled")
	}
	if _, err := SafeCompile(json.RawMessage(defsChain(4, 6))); err != nil {
		t.Errorf("anyOf product 216: %v", err)
	}
}

func compileOne(t *testing.T, s string) *Schema {
	t.Helper()
	c, err := Compile(json.RawMessage(s))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const planSchema = `{"type":"object","properties":{"title":{"type":"string","maxLength":20},"n":{"type":"integer","minimum":1,"maximum":200},"tags":{"type":"array","items":{"type":"string"}}},"required":["title","n","tags"],"additionalProperties":false}`

func TestA3OutputBombs(t *testing.T) {
	long := `{"title":"` + strings.Repeat("a", 100) + `","n":1,"tags":[]}`
	if _, err := Parse([]byte(long), 64, 32); err == nil || err.(*ParseError).Stage != "size" {
		t.Errorf("long output: %v", err)
	}
	nest := func(n int) []byte { return []byte(strings.Repeat(`{"a":`, n) + `1` + strings.Repeat(`}`, n)) }
	if _, err := Parse(nest(65), 1<<20, 64); err == nil || err.(*ParseError).Stage != "parse" {
		t.Errorf("65 levels: %v", err)
	}
	if _, err := Parse(nest(64), 1<<20, 64); err != nil {
		t.Errorf("64 levels: %v", err)
	}
	if _, err := Parse(nest(33), 1<<20, 32); err == nil {
		t.Error("33 levels with maxDepth 32 passed")
	}
	if _, err := Parse([]byte(strings.Repeat("[", 100000)), 1<<20, 32); err == nil {
		t.Error("100000 brackets passed")
	}
}

// A4: the parse leaves nothing that the validator and the consumer could read differently
func TestA4StrictParse(t *testing.T) {
	bad := map[string]string{
		"duplicate key":        `{"title":"evil","title":"ok","n":1,"tags":[]}`,
		"nested duplicate key": `{"title":"a","n":1,"tags":[{"k":1,"k":2}]}`,
		"invalid utf8":         "{\"title\":\"a\xffb\",\"n\":1,\"tags\":[]}",
		"bom":                  "\xef\xbb\xbf" + `{"title":"a","n":1,"tags":[]}`,
		"trailing content":     `{"title":"a","n":1,"tags":[]} {"x":1}`,
		"trailing text":        `{"title":"a","n":1,"tags":[]} thanks`,
		"nan":                  `{"title":"a","n":NaN,"tags":[]}`,
		"infinity":             `{"title":"a","n":Infinity,"tags":[]}`,
		"code fence":           "```json\n" + `{"title":"a","n":1,"tags":[]}` + "\n```",
		"text before":          `Here it is: {"title":"a","n":1,"tags":[]}`,
		"lone surrogate":       `{"title":"\ud800x","n":1,"tags":[]}`,
		"lone low surrogate":   `{"title":"\udc00x","n":1,"tags":[]}`,
		"nul":                  `{"title":"a\u0000b","n":1,"tags":[]}`,
		"nul in a key":         `{"t\u0000":"a","n":1,"tags":[]}`,
		"raw control":          "{\"title\":\"a\tb\",\"n\":1,\"tags\":[]}",
		"number too big":       `{"title":"a","n":9007199254740993,"tags":[]}`,
		"number far too big":   `{"title":"a","n":1e300,"tags":[]}`,
		"empty":                ``,
		"leading zeros":        `{"title":"a","n":01,"tags":[]}`,
		"single quotes":        `{'title':'a'}`,
		"comment":              `{"title":"a",/*x*/"n":1,"tags":[]}`,
		"trailing comma":       `{"title":"a","n":1,"tags":[],}`,
	}
	for name, s := range bad {
		if _, err := Parse([]byte(s), 1<<20, 32); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// A19: what is delivered is what was validated
func TestA19ReencodedBytes(t *testing.T) {
	sch := compileOne(t, planSchema)
	for in, want := range map[string]string{
		`{"title":"a","n":5.0,"tags":[]}`:                 `{"title":"a","n":5,"tags":[]}`,
		`{"title":"a","n":5e0,"tags":[]}`:                 `{"title":"a","n":5,"tags":[]}`,
		`{"title":"a","n":0.5e1,"tags":[]}`:               `{"title":"a","n":5,"tags":[]}`,
		"  {\"title\" : \"a\" ,\"n\":5,\n\"tags\":[ ]}\n": `{"title":"a","n":5,"tags":[]}`,
		`{"title":"é<>&","n":5,"tags":["\n"]}`:            `{"title":"é<>&","n":5,"tags":["\n"]}`,
		`{"n":9007199254740992,"title":"a","tags":[]}`:    `{"n":9007199254740992,"title":"a","tags":[]}`,
	} {
		d, err := Parse([]byte(in), 1<<20, 32)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if string(d.Bytes) != want {
			t.Errorf("%q: re-encoded as %s, want %s", in, d.Bytes, want)
		}
		if v, _ := sch.Validate(context.Background(), d.Tree, 1000000); v != nil && !strings.Contains(in, "9007") {
			t.Errorf("%q: %+v", in, v)
		}
		// what the consumer reads out of the delivered bytes is what the validator saw
		var x struct{ N int }
		if err := json.Unmarshal(d.Bytes, &x); err != nil {
			t.Errorf("the consumer cannot read %s: %v", d.Bytes, err)
		}
	}
	d, err := Parse([]byte(`{"title":"a\nb","n":1,"tags":["x y"]}`), 1<<20, 32)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.Strings, "|") != "title|a\nb|n|tags|x y" && strings.Join(d.Strings, "|") != "a\nb|x y" {
		t.Errorf("decoded strings: %q", d.Strings)
	}
}

func TestValidateReportsLocationsOnly(t *testing.T) {
	sch := compileOne(t, planSchema)
	d, err := Parse([]byte(`{"title":"SECRET-VALUE-1234567890-very-long","n":1,"tags":[]}`), 1<<20, 32)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := sch.Validate(context.Background(), d.Tree, 1000000)
	if v == nil {
		t.Fatal("a title over maxLength passed")
	}
	if v.InstanceLocation != "/title" || !strings.HasSuffix(v.KeywordLocation, "/maxLength") {
		t.Errorf("%+v", v)
	}
	if strings.Contains(fmt.Sprintf("%+v", v), "SECRET") {
		t.Error("an instance value is in the violation")
	}
	d2, _ := Parse([]byte(`{"title":"a","n":1,"tags":[],"extra":1}`), 1<<20, 32)
	if v, _ := sch.Validate(context.Background(), d2.Tree, 1000000); v == nil {
		t.Error("an extra property passed")
	}
}

// the provider view: description is kept, the keywords the provider cannot take are dropped (never a property of that name), refs are
// inlined where the provider cannot follow them, and the order of the fields is kept
func TestProviderView(t *testing.T) {
	s := `{"type":"object","properties":{"zeta":{"type":"string","description":"the z field","maxLength":5},"alpha":{"$ref":"#/$defs/a","description":"the a field"},"minItems":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":3}},"required":["zeta","alpha","minItems"],"additionalProperties":false,"$defs":{"a":{"type":"object","properties":{"x":{"type":"string","minLength":1}},"required":["x"],"additionalProperties":false}}}`
	v, st, err := View(json.RawMessage(s), Transform{Drop: []string{"minItems", "maxItems", "minLength", "maxLength"}, InlineRefs: true})
	if err != nil {
		t.Fatal(err)
	}
	got := string(v)
	want := `{"type":"object","properties":{"zeta":{"type":"string","description":"the z field"},"alpha":{"type":"object","properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false,"description":"the a field"},"minItems":{"type":"array","items":{"type":"string"}}},"required":["zeta","alpha","minItems"],"additionalProperties":false}`
	if got != want {
		t.Errorf("view\n got %s\nwant %s", got, want)
	}
	if strings.Join(st.Dropped, ",") != "maxItems,maxLength,minItems,minLength" {
		t.Errorf("dropped %v", st.Dropped)
	}
	if st.Properties != 4 || st.Depth < 3 {
		t.Errorf("stats %+v", st)
	}
	// nothing to transform: the schema comes back as it was written (order included), compacted
	same, _, err := View(json.RawMessage(s), Transform{})
	if err != nil || !strings.Contains(string(same), `"$defs"`) || strings.Index(string(same), `"zeta"`) > strings.Index(string(same), `"alpha"`) {
		t.Errorf("identity view: %s %v", same, err)
	}
}

func TestViewLimitsNameTheLimit(t *testing.T) {
	_, st, _ := View(json.RawMessage(planSchema), Transform{})
	for name, l := range map[string]ViewLimits{"depth": {MaxDepth: 1}, "properties": {MaxProperties: 2}, "enum": {MaxEnumValues: -1}, "bytes": {MaxBytes: 10}} {
		_ = name
		if l.MaxEnumValues < 0 {
			continue
		}
		err := l.Check(st)
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := (ViewLimits{MaxDepth: 10, MaxProperties: 10, MaxEnumValues: 10, MaxBytes: 10000}).Check(st); err != nil {
		t.Error(err)
	}
	if err := (ViewLimits{}).Check(st); err != nil {
		t.Errorf("no declared limits means no limit: %v", err)
	}
}

func TestSchemaPromptDescribesTheSchemaAndAsksForJSON(t *testing.T) {
	p := SchemaPrompt(json.RawMessage(planSchema))
	if !strings.Contains(strings.ToLower(p), "json") || !strings.Contains(p, `"maxLength"`) || !strings.Contains(p, "title") {
		t.Errorf("%q", p)
	}
}
