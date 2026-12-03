package structout

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The schemas of idp-web's web_search and web_fetch results (idp-web internal/tools/tools.go, ADR D34), as they are listed. They must stay supported (P4).
const idpWebSearch = `{"type":"object","properties":{"citations":{"type":"array","items":{"type":"object","properties":{"n":{"type":"integer","minimum":1,"description":"d"},"title":{"type":"string","description":"d"},"url":{"type":"string","minLength":1,"description":"d"},"ref":{"type":"string","minLength":1,"maxLength":4096,"description":"d"},"published":{"type":"string","description":"d"},"excerpt":{"type":"string","description":"d"}},"required":["n","title","url","ref"],"additionalProperties":false},"description":"d"}},"required":["citations"],"additionalProperties":false}`
const idpWebRead = `{"type":"object","properties":{"citations":{"type":"array","items":{"type":"object","properties":{"n":{"type":"integer","minimum":1},"title":{"type":"string"},"url":{"type":"string","minLength":1},"finalUrl":{"type":"string"},"fetchedAt":{"type":"string"},"rendered":{"type":"boolean"},"sha256":{"type":"string","pattern":"^[0-9a-f]{64}$"},"ref":{"type":"string","minLength":1,"maxLength":4096},"text":{"type":"string"},"start":{"type":"integer","minimum":0},"end":{"type":"integer","minimum":0},"total":{"type":"integer","minimum":0},"nextOffset":{"type":"integer","minimum":0},"truncated":{"type":"boolean"},"notice":{"type":"string","enum":["no_text","offset_past_end"]},"pdf":{"type":"object","properties":{"pages":{"type":"integer","minimum":0},"pagesRead":{"type":"integer","minimum":0},"cut":{"type":"boolean"}},"required":["pages","pagesRead","cut"],"additionalProperties":false}},"required":["n","title","url","fetchedAt","sha256","text","start","end","total","truncated"],"additionalProperties":false}}},"required":["citations"],"additionalProperties":false}`

// oracle is the compiler of jsonschema/v6, used by the tests only: the interpreter of this package must agree with it on everything it supports.
func oracle(t testing.TB, schema string) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schema))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("urn:oracle", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("urn:oracle")
	if err != nil {
		t.Fatalf("%v: %s", err, schema)
	}
	return s
}

func oracleValid(t testing.TB, s *jsonschema.Schema, inst string) bool {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(inst))
	if err != nil {
		t.Fatal(err)
	}
	return s.Validate(v) == nil
}

func validate(t testing.TB, s *Schema, inst string, budget int) (*Violation, error) {
	t.Helper()
	tree, err := ParseTree(json.RawMessage(inst))
	if err != nil {
		t.Fatalf("%v: %s", err, inst)
	}
	return s.Validate(context.Background(), tree, budget)
}

// within runs f and fails the test when it does not return in d: a validation that does not heed its budget is the defect.
func within(t *testing.T, d time.Duration, what string, f func()) time.Duration {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() { defer close(done); f() }()
	select {
	case <-done:
		return time.Since(start)
	case <-time.After(d):
		t.Fatalf("%s: still running after %v", what, d)
		return 0
	}
}

func lvl(n int, node func(i int) string) string {
	var defs []string
	for i := 0; i < n; i++ {
		defs = append(defs, fmt.Sprintf(`"l%d":%s`, i, node(i)))
	}
	return `{"type":"object","properties":{"r":{"$ref":"#/$defs/l0"}},"required":["r"],"additionalProperties":false,"$defs":{` + strings.Join(defs, ",") + `}}`
}

// the reviewer's bypasses of the static analysis (ADR-0001 D136): every one is refused, or validates within its budget on both paths
func TestBypassesOfTheStaticAnalysisAreRefusedOrBounded(t *testing.T) {
	refAnyOf := lvl(25, func(i int) string {
		if i == 24 {
			return `{"type":"string"}`
		}
		return fmt.Sprintf(`{"$ref":"#/$defs/l%d","anyOf":[{"$ref":"#/$defs/l%d"}]}`, i+1, i+1)
	})
	allOfChain := lvl(25, func(i int) string {
		if i == 24 {
			return `{"type":"string"}`
		}
		return fmt.Sprintf(`{"allOf":[{"$ref":"#/$defs/l%d"},{"$ref":"#/$defs/l%d"}]}`, i+1, i+1)
	})
	oneOfChain := strings.ReplaceAll(allOfChain, "allOf", "oneOf")
	cases := map[string]string{
		"$ref beside anyOf on one node": refAnyOf,
		"allOf chain":                   allOfChain,
		"oneOf chain":                   oneOfChain,
		"anchor and oneOf hidden in additionalProperties": `{"type":"object","properties":{"p":{"anyOf":[{"type":"string"}],"additionalProperties":{"$anchor":"n","oneOf":[{"$ref":"#n"},{"$ref":"#n"}]}}},"required":["p"],"additionalProperties":false}`,
		"cycle hidden in additionalProperties":            `{"type":"object","properties":{"p":{"anyOf":[{"type":"string"}],"additionalProperties":{"$ref":"#/$defs/c"}}},"required":["p"],"additionalProperties":false,"$defs":{"c":{"anyOf":[{"type":"null"},{"$ref":"#/$defs/c"}]}}}`,
		"anchor ref cycle":                                `{"type":"object","properties":{"r":{"$ref":"#n"}},"$defs":{"n":{"$anchor":"n","anyOf":[{"type":"null"},{"$ref":"#n"},{"$ref":"#n"}]}}}`,
		"embedded id resource cycle":                      `{"type":"object","properties":{"r":{"$ref":"urn:n"}},"$defs":{"n":{"$id":"urn:n","anyOf":[{"type":"null"},{"$ref":"urn:n"},{"$ref":"urn:n"}]}}}`,
		"pointer through an array":                        `{"type":"object","properties":{"r":{"$ref":"#/$defs/w"}},"$defs":{"w":{"anyOf":[{"$ref":"#/$defs/w/anyOf/0"},{"$ref":"#/$defs/w/anyOf/0"}]}}}`,
	}
	instances := []string{`{"r":5}`, `{"r":"x"}`, `{"r":null}`}
	for name, s := range cases {
		for path, compile := range map[string]func(json.RawMessage) (*Schema, error){"release": Compile, "gateway": SafeCompile} {
			var sch *Schema
			var err error
			within(t, 3*slowdown*time.Second, name+" ("+path+"): compile", func() { sch, err = compile(json.RawMessage(s)) })
			if err != nil {
				continue // refused: the early refusal
			}
			for _, in := range instances {
				var verr error
				el := within(t, 3*slowdown*time.Second, name+" ("+path+"): validate", func() {
					tree, _ := ParseTree(json.RawMessage(in))
					_, verr = sch.Validate(context.Background(), tree, 200000)
				})
				t.Logf("%s (%s) %s: %v (%v)", name, path, in, el, verr)
				if el > slowdown*time.Second {
					t.Errorf("%s (%s): %v", name, path, el)
				}
			}
		}
	}
}

func TestTheReviewers647ByteSchemaIsRefusedOrBoundedOnBothPaths(t *testing.T) {
	var br []string
	for i := 0; i < 3; i++ {
		br = append(br, fmt.Sprintf(`{"type":"object","properties":{"k":{"const":%d},"c":{"$ref":"#/$defs/n"}},"required":["k","c"],"additionalProperties":false}`, i))
	}
	s := `{"type":"object","properties":{"root":{"$ref":"#/$defs/n"}},"required":["root"],"additionalProperties":false,"$defs":{"n":{"anyOf":[{"type":"null"},` + strings.Join(br, ",") + `]}}}`
	for _, compile := range []func(json.RawMessage) (*Schema, error){Compile, SafeCompile} {
		if sch, err := compile(json.RawMessage(s)); err == nil {
			t.Error("the recursive schema compiled")
			_ = sch
		}
	}
}

func TestTheBudgetBoundsTheWorkAndTheContextIsHeeded(t *testing.T) {
	sch, err := Compile(json.RawMessage(`{"type":"object","properties":{"xs":{"type":"array","items":{"type":"string","maxLength":5}}},"required":["xs"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	inst := `{"xs":[` + strings.TrimSuffix(strings.Repeat(`"a",`, 5000), ",") + `]}`
	if _, err := validate(t, sch, inst, 100); err != ErrBudget {
		t.Errorf("budget 100: %v", err)
	}
	if v, err := validate(t, sch, inst, 20000); err != nil || v != nil {
		t.Errorf("budget 20000: %v %v", v, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tree, _ := ParseTree(json.RawMessage(inst))
	if _, err := sch.Validate(ctx, tree, 1<<30); err != context.Canceled {
		t.Errorf("a cancelled context: %v", err)
	}
}

// the worst case the limits allow is far under a second
func TestTheWorstCaseWithinTheLimitsIsFast(t *testing.T) {
	// 216 anyOf paths (6^3) over a wide array of objects, the instance failing at the leaves
	s := defsChain(4, 6)
	sch, err := Compile(json.RawMessage(s))
	if err != nil {
		t.Fatal(err)
	}
	leaf := `{"k":{"k":{"k":5}}}`
	inst := `{"r":` + leaf + `}`
	var d time.Duration
	within(t, 5*slowdown*time.Second, "worst case", func() {
		start := time.Now()
		_, err = validate(t, sch, inst, 200000)
		d = time.Since(start)
	})
	t.Logf("anyOf product 216, depth 3: %v (%v)", d, err)
	if d > slowdown*time.Second {
		t.Errorf("%v", d)
	}
	// a 64 KiB answer of nothing but small objects against a schema with branches: bounded by the budget, not by the size
	big := `{"xs":[` + strings.TrimSuffix(strings.Repeat(`{"a":1},`, 8000), ",") + `]}`
	sch2, _ := Compile(json.RawMessage(`{"type":"object","properties":{"xs":{"type":"array","items":{"anyOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false},{"type":"object","properties":{"a":{"type":"boolean"}},"required":["a"],"additionalProperties":false},{"type":"null"}]}}},"required":["xs"],"additionalProperties":false}`))
	el := within(t, 5*slowdown*time.Second, "wide", func() { _, err = validate(t, sch2, big, 200000) })
	t.Logf("8000 objects against 3 branches: %v (%v)", el, err)
	if el > slowdown*time.Second {
		t.Errorf("%v", el)
	}
}

func TestIdpWebSchemasStaySupportedOnTheGatewayPath(t *testing.T) {
	search, err := SafeCompile(json.RawMessage(idpWebSearch))
	if err != nil {
		t.Fatal(err)
	}
	read, err := SafeCompile(json.RawMessage(idpWebRead))
	if err != nil {
		t.Fatal(err)
	}
	ok := `{"citations":[{"n":1,"title":"t","url":"https://x.example","ref":"r","excerpt":"e"}]}`
	bad := `{"citations":[{"n":0,"title":"t","url":"https://x.example","ref":"r"}]}`
	extra := `{"citations":[{"n":1,"title":"t","url":"u","ref":"r","stray":1}]}`
	for _, c := range []struct {
		inst string
		want bool
	}{{ok, true}, {bad, false}, {extra, false}, {`{}`, false}, {`{"citations":[]}`, true}} {
		if v, err := validate(t, search, c.inst, 200000); err != nil || (v == nil) != c.want {
			t.Errorf("search %s: %v %v", c.inst, v, err)
		}
	}
	page := `{"citations":[{"n":1,"title":"t","url":"u","fetchedAt":"2026","sha256":"` + strings.Repeat("a", 64) + `","text":"x","start":0,"end":1,"total":1,"truncated":false,"pdf":{"pages":1,"pagesRead":1,"cut":false}}]}`
	if v, err := validate(t, read, page, 200000); err != nil || v != nil {
		t.Errorf("read: %v %v", v, err)
	}
	if v, _ := validate(t, read, strings.Replace(page, strings.Repeat("a", 64), "XYZ", 1), 200000); v == nil {
		t.Error("the sha256 pattern is not enforced")
	}
}

func TestGatewaySchemasIgnoreAnnotationsAndRefuseEveryOtherKeywordTheInterpreterLacks(t *testing.T) {
	ann := `{"type":"object","title":"t","description":"d","$comment":"c","examples":[{}],"default":{},"deprecated":true,"readOnly":true,"writeOnly":false,"properties":{"a":{"type":"string","format":"email"}}}`
	if _, err := SafeCompile(json.RawMessage(ann)); err != nil {
		t.Errorf("annotations: %v", err)
	}
	for _, kw := range []string{`"oneOf":[{"type":"string"}]`, `"allOf":[{"type":"string"}]`, `"not":{"type":"string"}`, `"if":{"type":"string"}`, `"patternProperties":{"^a":{}}`,
		`"prefixItems":[{}]`, `"contains":{}`, `"dependentRequired":{"a":["b"]}`, `"dependentSchemas":{}`, `"unevaluatedProperties":false`, `"$anchor":"x"`, `"$dynamicRef":"#x"`,
		`"$ref":"other.json"`, `"$ref":"http://example.invalid/x"`, `"$ref":"#/definitions/x"`, `"$id":"urn:x"`, `"multipleOf":2`, `"uniqueItems":true`, `"propertyNames":{}`, `"minProperties":1`,
		`"exclusiveMinimum":1`, `"$vocabulary":{}`} {
		s := `{"type":"object","properties":{"a":{"type":"string",` + kw + `}}}`
		if kw == `"$ref":"#/definitions/x"` || strings.HasPrefix(kw, `"$ref"`) {
			s = `{"type":"object","properties":{"a":{` + kw + `}}}`
		}
		if _, err := SafeCompile(json.RawMessage(s)); err == nil {
			t.Errorf("%s was accepted", kw)
		}
	}
	// supported and lenient: an object that is open, a type list, a schema for additionalProperties, a boolean subschema
	if _, err := SafeCompile(json.RawMessage(`{"type":["object","null"],"properties":{"a":{"type":["string","null"]}},"additionalProperties":{"type":"integer"}}`)); err != nil {
		t.Errorf("%v", err)
	}
}

// the interpreter agrees with the library on every vector and on generated schemas and instances (the library is the oracle, in tests only)
func TestTheInterpreterAgreesWithTheOracle(t *testing.T) {
	good, _ := vectors(t)
	rnd := rand.New(rand.NewSource(7))
	var schemas []string
	for _, g := range good {
		if _, err := Compile(g.Schema); err != nil { // a vector of the release rules
			t.Fatalf("%s: %v", g.Name, err)
		}
		schemas = append(schemas, string(g.Schema))
	}
	for i := 0; i < 300; i++ {
		schemas = append(schemas, genSchema(rnd, 3, true))
	}
	checked := 0
	for _, s := range schemas {
		sch, err := Compile(json.RawMessage(s))
		if err != nil {
			if sch, err = SafeCompile(json.RawMessage(s)); err != nil { // generated schemas are not always closed: the gateway rules take them
				t.Fatalf("a schema of the supported subset was refused (%v): %s", err, s)
			}
		}
		or := oracle(t, s)
		names := schemaNames(s)
		for j := 0; j < 25; j++ {
			inst := genInstance(rnd, names, 3)
			v, err := validate(t, sch, inst, 1<<20)
			if err != nil {
				t.Fatalf("%v on %s", err, inst)
			}
			if got, want := v == nil, oracleValid(t, or, inst); got != want {
				t.Fatalf("schema %s\ninstance %s\ninterpreter valid=%v, oracle valid=%v (%+v)", s, inst, got, want, v)
			}
			checked++
		}
	}
	t.Logf("%d schema/instance pairs agree", checked)
}

func genSchema(r *rand.Rand, depth int, root bool) string {
	var kw []string
	if root {
		kw = append(kw, `"type":"object"`)
	} else {
		types := []string{"string", "integer", "number", "boolean", "null", "array", "object"}
		switch r.Intn(6) {
		case 0:
			a := r.Intn(len(types))
			kw = append(kw, fmt.Sprintf(`"type":["%s","%s"]`, types[a], types[(a+1+r.Intn(len(types)-1))%len(types)]))
		case 1:
			if depth > 0 {
				return fmt.Sprintf(`{"anyOf":[%s,%s]}`, genSchema(r, depth-1, false), genSchema(r, depth-1, false))
			}
			kw = append(kw, `"type":"string"`)
		case 2:
			return []string{`{"enum":[1,"a",null,true,{"k":[1,2.0]}]}`, `{"const":2}`, `{"const":{"a":[1]}}`, `{"enum":["x","y"]}`, `{"const":9007199254740992}`, `{"enum":[0,1e400,9007199254740993]}`, `{"const":-0.0}`}[r.Intn(7)]
		default:
			kw = append(kw, fmt.Sprintf(`"type":"%s"`, types[r.Intn(len(types))]))
		}
	}
	t := strings.Join(kw, ",")
	if strings.Contains(t, `"string"`) || r.Intn(4) == 0 {
		if r.Intn(2) == 0 {
			t += fmt.Sprintf(`,"minLength":%d`, r.Intn(3))
		}
		if r.Intn(2) == 0 {
			t += fmt.Sprintf(`,"maxLength":%d`, 1+r.Intn(4))
		}
		if r.Intn(4) == 0 {
			t += `,"pattern":"^[a-c]+$"`
		}
	}
	if strings.Contains(t, `"integer"`) || strings.Contains(t, `"number"`) || r.Intn(4) == 0 {
		if r.Intn(2) == 0 {
			t += fmt.Sprintf(`,"minimum":%d`, r.Intn(5)-2)
		}
		if r.Intn(2) == 0 {
			t += fmt.Sprintf(`,"maximum":%d.5`, r.Intn(6))
		}
	}
	if depth > 0 && (strings.Contains(t, `"array"`) || r.Intn(5) == 0) {
		t += `,"items":` + genSchema(r, depth-1, false)
		if r.Intn(2) == 0 {
			t += fmt.Sprintf(`,"minItems":%d`, r.Intn(3))
		}
		if r.Intn(2) == 0 {
			t += fmt.Sprintf(`,"maxItems":%d`, 1+r.Intn(3))
		}
	}
	if depth > 0 && (strings.Contains(t, `"object"`) || r.Intn(5) == 0) {
		var props, req []string
		for _, n := range []string{"a", "b", "c"}[:1+r.Intn(3)] {
			props = append(props, fmt.Sprintf(`"%s":%s`, n, genSchema(r, depth-1, false)))
			if r.Intn(2) == 0 || root {
				req = append(req, `"`+n+`"`)
			}
		}
		t += `,"properties":{` + strings.Join(props, ",") + `},"required":[` + strings.Join(req, ",") + `]`
		switch r.Intn(3) {
		case 0:
			t += `,"additionalProperties":false`
		case 1:
			t += `,"additionalProperties":` + genSchema(r, 0, false)
		}
	}
	return "{" + t + "}"
}

func schemaNames(string) []string { return []string{"a", "b", "c", "x"} }

func genInstance(r *rand.Rand, names []string, depth int) string {
	switch k := r.Intn(9); {
	case k == 0:
		return "null"
	case k == 1:
		return []string{"true", "false"}[r.Intn(2)]
	case k == 2:
		return []string{"0", "1", "2", "-1", "2.5", "5.0", "3.5", "1e1", "0.5", "-0", "9007199254740993", "9007199254740992", "9007199254740993.5", "1e400", "0.10000000000000000001", "123456789012345678901234567890"}[r.Intn(16)]
	case k == 3:
		return []string{`""`, `"a"`, `"abc"`, `"abcd"`, `"héé"`, `"x"`, `"y"`, `"😀😀"`}[r.Intn(8)]
	case k <= 5 && depth > 0:
		var xs []string
		for i := 0; i < r.Intn(4); i++ {
			xs = append(xs, genInstance(r, names, depth-1))
		}
		return "[" + strings.Join(xs, ",") + "]"
	case depth > 0:
		var kv []string
		for _, n := range names {
			if r.Intn(2) == 0 {
				kv = append(kv, fmt.Sprintf(`"%s":%s`, n, genInstance(r, names, depth-1)))
			}
		}
		return "{" + strings.Join(kv, ",") + "}"
	}
	return "1"
}

// Review 1, should-fix 8: the view that inlines references is built under a byte budget and aborted when it passes it
func TestInlineRefsViewIsBuiltUnderAByteBudget(t *testing.T) {
	// a definition reused three times per level, twelve levels: 3^12 copies when inlined
	var defs []string
	for i := 0; i < 12; i++ {
		next := `{"type":"string"}`
		if i < 11 {
			next = fmt.Sprintf(`{"type":"object","properties":{"a":{"$ref":"#/$defs/d%d"},"b":{"$ref":"#/$defs/d%d"},"c":{"$ref":"#/$defs/d%d"}},"required":["a","b","c"],"additionalProperties":false}`, i+1, i+1, i+1)
		}
		defs = append(defs, fmt.Sprintf(`"d%d":%s`, i, next))
	}
	s := `{"type":"object","properties":{"r":{"$ref":"#/$defs/d0"}},"required":["r"],"additionalProperties":false,"$defs":{` + strings.Join(defs, ",") + `}}`
	if _, err := Compile(json.RawMessage(s)); err != nil {
		t.Fatal(err)
	}
	var err error
	el := within(t, 5*slowdown*time.Second, "the view", func() { _, _, err = View(json.RawMessage(s), Transform{InlineRefs: true}) })
	if err == nil || !strings.Contains(err.Error(), "too large") || el > slowdown*time.Second {
		t.Errorf("%v after %v", err, el)
	}
	if _, _, err := View(json.RawMessage(s), Transform{InlineRefs: true, MaxBytes: 1 << 30}); err == nil {
		t.Log("an explicit budget above the default is the caller's own")
	}
	if _, _, err := View(json.RawMessage(planSchema), Transform{InlineRefs: true, MaxBytes: 50}); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("a declared MaxBytes of 50: %v", err)
	}
}

// Review 1, should-fix 9: a segment of the instance location that the model chose is "?", never its text
func TestTheLocationOfAViolationNamesOnlyWhatTheSchemaDeclares(t *testing.T) {
	sch, err := SafeCompile(json.RawMessage(`{"type":"object","properties":{"x":{"type":"object","additionalProperties":{"type":"integer"}},"list":{"type":"array","items":{"type":"integer"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := validate(t, sch, `{"x":{"the member's salary is 123456":"not an integer"}}`, 1000)
	if v == nil || v.InstanceLocation != "/x/?" || strings.Contains(fmt.Sprint(v), "salary") {
		t.Errorf("%+v", v)
	}
	v, _ = validate(t, sch, `{"list":[1,"a"]}`, 1000)
	if v == nil || v.InstanceLocation != "/list/1" {
		t.Errorf("array indexes and declared names stay: %+v", v)
	}
}
