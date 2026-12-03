package structout

// The cost-model guard (ADR-0001 D144). Three rounds of review found work that the budget did not count; this test is what stops a fourth: for adversarial
// (schema, instance) pairs on BOTH paths it measures the wall time per charged unit and the longest validation, and fails when a loop is left uncharged.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

type shape struct {
	name    string
	leaf    string // the schema of the value (gateway rules)
	value   string // an instance of it
	release string // a release-rules schema of the value, "" when the shape does not exist there
}

func keysObj(n int) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":%d`, i, i)
	}
	b.WriteByte('}')
	return b.String()
}

func nameList(n int) string {
	var s []string
	for i := 0; i < n; i++ {
		s = append(s, fmt.Sprintf(`"k%d"`, i))
	}
	return "[" + strings.Join(s, ",") + "]"
}

func shapes() []shape {
	req20k := nameList(20000)
	all20k := keysObj(20000) // every required name is there: the leaf passes, and the chain goes on through it
	arr := func(n int, item string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
	}
	return []shape{
		{"an object of 30,000 keys against type object", `{"type":"object"}`, keysObj(30000), `{"type":"object","properties":{"k0":{"type":"integer"}},"required":["k0"],"additionalProperties":false}`},
		{"an object of 30,000 keys against additionalProperties", `{"type":"object","additionalProperties":{"type":"integer"}}`, keysObj(30000), ""},
		{"20,000 required names", `{"type":"object","required":` + req20k + `}`, all20k, ""},
		{"a number with a huge exponent against type number", `{"type":"number"}`, `1e10000`, ""},
		{"a number of 400 digits' exponent, valid, against type number", `{"type":"number"}`, `1e400`, ""},
		{"a long number against minimum", `{"minimum":1}`, `1` + strings.Repeat("0", 900) + `.5`, ""},
		{"a number with a huge exponent against minimum", `{"minimum":1}`, `1e10000`, ""},
		{"a number with a huge exponent against const", `{"const":1}`, `1e10000`, ""},
		{"a long string against a pattern", `{"type":"string","pattern":"[^u-z]{1000}x"}`, `"` + strings.Repeat("a", 250000) + `"`, `{"type":"string","pattern":"[^u-z]{1000}x"}`},
		{"a long string against minLength", `{"type":"string","minLength":1}`, `"` + strings.Repeat("a", 250000) + `"`, `{"type":"string","minLength":1}`},
		{"a deep array of arrays", `{"type":"array","items":{"type":"array","items":{"type":"array"}}}`, arr(300, arr(30, arr(30, "1"))), ""},
		{"a wide array against items", `{"type":"array","items":{"type":"integer"}}`, arr(120000, "1"), `{"type":"array","items":{"type":"integer"}}`},
		{"a container against const", `{"const":` + arr(30000, "1") + `}`, arr(30000, "1"), ""},
		{"a container against enum", `{"enum":[` + arr(30000, "1") + `,2,3]}`, arr(30000, "1"), ""},
		{"nested objects of 2,000 keys", `{"type":"object","properties":{"a":{"type":"object"}}}`, `{"a":` + keysObj(2000) + `}`, ""},
	}
}

// measure validates under the default budget and checks the cost model: the time per charged unit and the longest validation.
func measureCost(t *testing.T, label string, sch *Schema, inst string) {
	t.Helper()
	tree, err := ParseTree(json.RawMessage(inst))
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	var units int
	var verr error
	el := within(t, 10*slowdown*time.Second, label, func() { _, units, verr = sch.validate(context.Background(), tree, Budget) })
	perUnit := time.Duration(0)
	if units > 0 {
		perUnit = el / time.Duration(units)
	}
	t.Logf("COST %v %d %d %s", el, units, perUnit.Nanoseconds(), label)
	if el > 300*slowdown*time.Millisecond {
		t.Errorf("%s: %v (%d units, %v): longer than 300 ms", label, el, units, verr)
	}
	// below a few thousand units the time is the fixed cost of the call, not the cost of a unit
	if units > 5000 && perUnit > 100*slowdown*time.Nanosecond {
		t.Errorf("%s: %v for %d units is %v a unit (at most 100 ns): work is not charged (%v)", label, el, units, perUnit, verr)
	}
}

func TestTheCostModelHoldsForEveryAdversarialShapeOnBothPaths(t *testing.T) {
	for _, sh := range shapes() {
		// directly
		if sch, err := SafeCompile(json.RawMessage(sh.leaf)); err == nil {
			measureCost(t, "gateway, direct: "+sh.name, sch, sh.value)
		}
		// behind a $ref+anyOf doubling chain (the shape the reviewer used to make a visit repeat 2^29 times)
		if sch, err := SafeCompile(json.RawMessage(chainOf(30, sh.leaf))); err == nil {
			measureCost(t, "gateway, chain: "+sh.name, sch, `{"r":`+sh.value+`}`)
		}
		if sh.release != "" {
			doc := `{"type":"object","properties":{"v":` + sh.release + `},"required":["v"],"additionalProperties":false}`
			if sch, err := Compile(json.RawMessage(doc)); err == nil {
				measureCost(t, "release: "+sh.name, sch, `{"v":`+sh.value+`}`)
			}
		}
	}
}

func TestTheCostModelHoldsForRandomMixesOnBothPaths(t *testing.T) {
	rnd := rand.New(rand.NewSource(11))
	all := shapes()
	for i := 0; i < 40; i++ {
		var props, vals []string
		var names []string
		for j := 0; j < 2+rnd.Intn(2); j++ {
			sh := all[rnd.Intn(len(all))]
			if strings.Contains(sh.name, "pattern") && rnd.Intn(2) == 0 { // keep the mixes from being all patterns
				sh = all[rnd.Intn(5)]
			}
			props = append(props, fmt.Sprintf(`"p%d":%s`, j, sh.leaf))
			vals = append(vals, fmt.Sprintf(`"p%d":%s`, j, sh.value))
			names = append(names, sh.name)
		}
		leaf := `{"type":"object","properties":{` + strings.Join(props, ",") + `}}`
		inst := `{` + strings.Join(vals, ",") + `}`
		label := fmt.Sprintf("mix %d (%s)", i, strings.Join(names, " + "))
		if sch, err := SafeCompile(json.RawMessage(leaf)); err == nil {
			measureCost(t, "gateway, "+label, sch, inst)
		}
		depth := 5 + rnd.Intn(25)
		if sch, err := SafeCompile(json.RawMessage(chainOf(depth, leaf))); err == nil {
			measureCost(t, fmt.Sprintf("gateway, chain %d, %s", depth, label), sch, `{"r":`+inst+`}`)
		}
	}
}

// the release path never sees a number the strict parser rejects
func TestTheStrictParserRejectsAHugeExponentBeforeAnythingIsValidated(t *testing.T) {
	for _, in := range []string{`{"v":1e10000}`, `{"v":1e400}`, `{"v":-1e10000}`, `{"v":1e-10000}`} {
		if _, err := Parse([]byte(in), 1<<20, 32); err == nil {
			t.Errorf("%s was parsed", in)
		}
	}
}

// a number whose exponent is beyond 400 is not a number on the gateway path (the instance fails closed, the text is used); the oracle takes it as a number
func TestAGatewayNumberBeyondExponent400IsNotANumber(t *testing.T) {
	sch, err := SafeCompile(json.RawMessage(`{"type":"object","properties":{"n":{"type":"number"}},"required":["n"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for in, ok := range map[string]bool{`{"n":1e400}`: true, `{"n":1e401}`: false, `{"n":1e10000}`: false, `{"n":-1e401}`: false, `{"n":1e-401}`: false} {
		v, err := validate(t, sch, in, Budget)
		if err != nil || (v == nil) != ok {
			t.Errorf("%s: valid=%v err=%v, want valid=%v", in, v == nil, err, ok)
		}
	}
}
