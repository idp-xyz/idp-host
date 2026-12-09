package structout

// The cost-model guard (ADR-0001 D144). Three rounds of review found work that the budget did not count; this test is what stops a fourth: for adversarial
// (schema, instance) pairs on BOTH paths it measures the wall time per charged unit and the longest validation, and fails when a loop is left uncharged.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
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
	name1k := strings.Repeat("n", 1024)
	key4k := strings.Repeat("k", 4096)
	var sixteen []string
	for i := 0; i < 16; i++ {
		sixteen = append(sixteen, fmt.Sprintf(`"p%d":{"type":"integer"}`, i))
	}
	var sorted []string
	for i := 0; i < 50; i++ {
		sorted = append(sorted, fmt.Sprintf(`"%s%04d":1`, strings.Repeat("s", 3900), i))
	}
	sevens := strings.Repeat("7", 64)
	arr := func(n int, item string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
	}
	return []shape{
		{"an object of 30,000 keys against type object", `{"type":"object"}`, keysObj(30000), `{"type":"object","properties":{"k0":{"type":"integer"}},"required":["k0"],"additionalProperties":false}`},
		{"an object of 30,000 keys against additionalProperties", `{"type":"object","additionalProperties":{"type":"integer"}}`, keysObj(30000), ""},
		{"20,000 required names", `{"type":"object","required":` + req20k + `}`, all20k, ""},
		{"a required name of 1,024 bytes", `{"type":"object","required":["` + name1k + `"]}`, `{"` + name1k + `":0}`, `{"type":"object","properties":{"` + name1k + `":{"type":"integer"}},"required":["` + name1k + `"],"additionalProperties":false}`},
		{"a declared property of 1,024 bytes", `{"type":"object","properties":{"` + name1k + `":{"type":"integer"}}}`, `{"` + name1k + `":0}`, ""},
		{"16 property names against one key of 4,096 bytes", `{"type":"object","properties":{` + strings.Join(sixteen, ",") + `}}`, `{"` + key4k + `":0}`, ""},
		{"50 keys of 4,000 bytes sharing a 3,900-byte prefix", `{"type":"object","properties":{"x":{"type":"integer"}}}`, `{` + strings.Join(sorted, ",") + `}`, ""},
		{"minimum and maximum of 64 digits and exponent 400 against 120,000 ones", `{"type":"array","items":{"minimum":-` + sevens + `e400,"maximum":` + sevens + `e400}}`, arr(120000, "1"), `{"type":"array","items":{"minimum":-` + sevens + `e400,"maximum":` + sevens + `e400}}`},
		{"minimum and maximum of 64 digits and exponent 400 against one 1", `{"minimum":-` + sevens + `e400,"maximum":` + sevens + `e400}`, `1`, ""},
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

// costRuns and costMaxRuns: a validation is measured at least costRuns times, and, while the least of them does not fit the bounds, up to costMaxRuns
// times. The work is deterministic, so one run that fits proves that the work fits (a pause can only add to it); a loop left uncharged is slow on
// every run, and is still found after all of them.
const (
	costRuns    = 3
	costMaxRuns = 12
)

// leastCost runs one measurement at least min times and, while the least time does not fit, up to max times, and returns the least elapsed time. The
// units charged must be the same on every run.
func leastCost(run func() (time.Duration, int, error), fits func(time.Duration, int) bool, min, max int) (time.Duration, int, error) {
	var least time.Duration
	units := -1
	for i := 0; i < max; i++ {
		if i >= min && fits(least, units) {
			break
		}
		el, u, err := run()
		if err != nil {
			return 0, 0, err
		}
		if units >= 0 && u != units {
			return 0, 0, fmt.Errorf("the validation charged %d units, then %d: it is not deterministic", units, u)
		}
		units = u
		if i == 0 || el < least {
			least = el
		}
	}
	return least, units, nil
}

// costFits is the bounds of the cost model: 300 ms, and 50 ns a unit above a few thousand units.
func costFits(el time.Duration, units int) bool {
	if el > 300*slowdown*time.Millisecond {
		return false
	}
	return units <= 5000 || el/time.Duration(units) <= 50*slowdown*time.Nanosecond
}

// measure validates under the default budget and checks the cost model: the time per charged unit and the longest validation.
func measureCost(t *testing.T, label string, sch *Schema, inst string) {
	t.Helper()
	tree, err := ParseTree(json.RawMessage(inst))
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	var verr error
	el, units, merr := leastCost(func() (time.Duration, int, error) {
		var u int
		d := within(t, 10*slowdown*time.Second, label, func() { _, u, verr = sch.validate(context.Background(), tree, Budget) })
		return d, u, nil
	}, costFits, costRuns, costMaxRuns)
	if merr != nil {
		t.Fatalf("%s: %v", label, merr)
	}
	perUnit := time.Duration(0)
	if units > 0 {
		perUnit = el / time.Duration(units)
	}
	t.Logf("COST %v %d %d %s", el, units, perUnit.Nanoseconds(), label)
	if el > 300*slowdown*time.Millisecond {
		t.Errorf("%s: %v (%d units, %v): longer than 300 ms", label, el, units, verr)
	}
	// below a few thousand units the time is the fixed cost of the call, not the cost of a unit
	if units > 5000 && perUnit > 50*slowdown*time.Nanosecond {
		t.Errorf("%s: %v for %d units is %v a unit (at most 50 ns): work is not charged (%v)", label, el, units, perUnit, verr)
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

// Review 4 (D147): a name or a bound beyond the caps makes the schema absent (gateway) or refused (release); a key beyond 4,096 bytes fails closed on both paths
func TestTheCapsOnNamesBoundsAndInstanceKeys(t *testing.T) {
	long := strings.Repeat("n", 1025)
	ok := strings.Repeat("n", 1024)
	schemas := map[string][2]string{ // the schema, and whether the release rules take it ("y"/"n")
		"a property name of 1,025 bytes": {`{"type":"object","properties":{"` + long + `":{"type":"integer"}},"required":["` + long + `"],"additionalProperties":false}`, "n"},
		"a required name of 1,025 bytes": {`{"type":"object","properties":{"a":{"type":"integer"}},"required":["a","` + long + `"],"additionalProperties":false}`, "n"},
		"65 significant digits":          {`{"type":"object","properties":{"a":{"type":"integer","minimum":` + strings.Repeat("7", 65) + `}},"required":["a"],"additionalProperties":false}`, "n"},
		"64 significant digits":          {`{"type":"object","properties":{"a":{"type":"integer","minimum":` + strings.Repeat("7", 64) + `e400}},"required":["a"],"additionalProperties":false}`, "y"},
		"names of 1,024 bytes":           {`{"type":"object","properties":{"` + ok + `":{"type":"integer"}},"required":["` + ok + `"],"additionalProperties":false}`, "y"},
	}
	for name, c := range schemas {
		_, rerr := Compile(json.RawMessage(c[0]))
		_, gerr := SafeCompile(json.RawMessage(c[0]))
		if (rerr == nil) != (c[1] == "y") || (gerr == nil) != (c[1] == "y") {
			t.Errorf("%s: release err %v, gateway err %v, want accepted=%s", name, rerr, gerr, c[1])
		}
	}
	// (the gateway takes an object that lists no required names, so the property name is judged alone)
	if _, err := SafeCompile(json.RawMessage(`{"type":"object","properties":{"` + long + `":{"type":"integer"}}}`)); err == nil {
		t.Error("a property name of 1,025 bytes alone was accepted on the gateway path")
	}
	// an instance key of 4,097 bytes is refused by both parsers (the gateway then uses the text, the release says output.invalid at stage parse)
	key := `{"` + strings.Repeat("k", 4097) + `":0}`
	if _, err := ParseTree(json.RawMessage(key)); err == nil {
		t.Error("the gateway's parse took a key of 4,097 bytes")
	}
	if _, err := Parse([]byte(key), 1<<20, 32); err == nil || err.(*ParseError).Stage != "parse" {
		t.Errorf("the strict parse: %v", err)
	}
	if _, err := ParseTree(json.RawMessage(`{"` + strings.Repeat("k", 4096) + `":0}`)); err != nil {
		t.Errorf("a key of 4,096 bytes: %v", err)
	}
}

// The charges are pinned to the model (D147). At the caps the byte-proportional charges are second-order for the time test (the caps bound the worst case, and the charges
// overlap: a sort that is charged by its bytes covers the lookups), so each is also pinned by the units it charges for a known input: take one away and its test fails.
func TestTheChargesArePinnedToTheSizeOfWhatTheyRead(t *testing.T) {
	units := func(schema, inst string) int {
		t.Helper()
		sch, err := SafeCompile(json.RawMessage(schema))
		if err != nil {
			t.Fatal(err)
		}
		tree, _ := ParseTree(json.RawMessage(inst))
		_, u, err := sch.validate(context.Background(), tree, Budget)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	name := strings.Repeat("n", 1024)
	// a visit (1) and the required name: 1 + len/64
	if got, want := units(`{"type":"object","required":["`+name+`"]}`, `{"`+name+`":0}`), 1+(1+1024/64); got != want {
		t.Errorf("required: %d units, want %d", got, want)
	}
	// a visit, the pass over the keys (k), the sort (k + k*lg + bytes*lg/16, lg = 2 for one key) and the lookup of the key (1 + len/64)
	key := strings.Repeat("k", 4096)
	if got, want := units(`{"type":"object","properties":{"p":{"type":"integer"}}}`, `{"`+key+`":0}`), 1+1+(1+1*2+4096*2/16)+(1+4096/64); got != want {
		t.Errorf("keys: %d units, want %d", got, want)
	}
	// a visit, the number (1 + its text), and each comparison: 1 + (the bits of both)/64
	bound, _ := new(big.Rat).SetString(strings.Repeat("7", 64) + "e400")
	bb := bound.Num().BitLen() + bound.Denom().BitLen()
	cmp := 1 + (2+bb)/64
	if got, want := units(`{"minimum":-`+strings.Repeat("7", 64)+`e400}`, `1`), 1+2+cmp; got != want {
		t.Errorf("minimum: %d units, want %d", got, want)
	}
	if got, want := units(`{"maximum":`+strings.Repeat("7", 64)+`e400}`, `1`), 1+2+cmp; got != want {
		t.Errorf("maximum: %d units, want %d", got, want)
	}
}

// The cost of a validation is the least time of several runs of it: the work is deterministic, so what a run takes beyond the least is the machine
// (a collector cycle after shapes that make a lot of garbage, a scheduler pause), not the work. The units charged must be the same on every run.
func TestTheCostOfAValidationIsTheLeastOfSeveralRuns(t *testing.T) {
	always := func(time.Duration, int) bool { return true }
	times := []time.Duration{10 * time.Millisecond, 400 * time.Microsecond, 5 * time.Millisecond}
	i := 0
	el, units, err := leastCost(func() (time.Duration, int, error) { d := times[i]; i++; return d, 9301, nil }, always, 3, 12)
	if err != nil || el != 400*time.Microsecond || units != 9301 || i != 3 {
		t.Fatalf("%v %d %v after %d runs", el, units, err, i)
	}
	// a validation whose units differ between runs is not deterministic: that is a failure of its own
	i = 0
	units3 := []int{9301, 9301, 9302}
	if _, _, err := leastCost(func() (time.Duration, int, error) { u := units3[i]; i++; return time.Millisecond, u, nil }, always, 3, 12); err == nil {
		t.Fatal("different unit counts were accepted")
	}
	// a validation that is slow every time is still slow: the least is not forgiven, however many runs are made
	runs := 0
	slow := func() (time.Duration, int, error) { runs++; return 10 * time.Millisecond, 9301, nil }
	if el, u, _ := leastCost(slow, costFits, 3, 12); el != 10*time.Millisecond || costFits(el, u) || runs != 12 {
		t.Fatalf("%v after %d runs", el, runs)
	}
	// one that is slow at first (a pause) and then fits stops as soon as it fits, and passes
	runs = 0
	pause := func() (time.Duration, int, error) {
		runs++
		if runs <= 4 {
			return 10 * time.Millisecond, 9301, nil
		}
		return 100 * time.Microsecond, 9301, nil
	}
	if el, u, _ := leastCost(pause, costFits, 3, 12); !costFits(el, u) || runs != 5 {
		t.Fatalf("%v after %d runs", el, runs)
	}
}
