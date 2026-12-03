package structout

// Review 2 (ADR-0001 D141): the budget counts WORK, charged before each costly operation; a visit is not the unit that is expensive. The recipes are the
// reviewer's: one regex match over a 250 KiB string, 256 matches behind 260 visits, a canonical form made again at every visit, an enum of 20 000 values.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func bigString(n int) string { return `"` + strings.Repeat("a", n) + `"` }

func validateCtx(ctx context.Context, t testing.TB, s *Schema, inst string, budget int) (*Violation, error) {
	t.Helper()
	tree, err := ParseTree(json.RawMessage(inst))
	if err != nil {
		t.Fatalf("%v", err)
	}
	return s.Validate(ctx, tree, budget)
}

func TestOneRegexMatchOverALongStringIsChargedBeforeItRuns(t *testing.T) {
	sch, err := Compile(json.RawMessage(`{"type":"object","properties":{"s":{"type":"string","pattern":"[^u-z]{1000}x"}},"required":["s"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	inst := `{"s":` + bigString(250<<10) + `}`
	var err2 error
	el := within(t, 5*slowdown*time.Second, "one match", func() { _, err2 = validateCtx(context.Background(), t, sch, inst, Budget) })
	t.Logf("[^u-z]{1000}x over 250 KiB, default budget: %v (%v)", el, err2)
	if err2 != ErrBudget || el > 250*slowdown*time.Millisecond {
		t.Errorf("%v after %v", err2, el)
	}
}

func TestTwoHundredFiftySixMatchesBehindTwoHundredSixtyVisitsAreStopped(t *testing.T) {
	leaf := `{"type":"string","pattern":"[^u-z]{1000}x"}`
	var outer []string
	for i := 0; i < 16; i++ {
		outer = append(outer, `{"anyOf":[`+strings.TrimSuffix(strings.Repeat(leaf+",", 16), ",")+`]}`)
	}
	s := `{"type":"object","properties":{"s":{"anyOf":[` + strings.Join(outer, ",") + `]}},"required":["s"],"additionalProperties":false}`
	sch, err := Compile(json.RawMessage(s))
	if err != nil {
		t.Fatal(err)
	}
	inst := `{"s":` + bigString(250<<10) + `}`
	ctx, cancel := context.WithTimeout(context.Background(), 2*slowdown*time.Second)
	defer cancel()
	var err2 error
	el := within(t, 5*slowdown*time.Second, "256 matches", func() { _, err2 = validateCtx(ctx, t, sch, inst, Budget) })
	t.Logf("16x16 anyOf of matches: %v (%v)", el, err2)
	if el > 250*slowdown*time.Millisecond || (err2 != ErrBudget && err2 != context.DeadlineExceeded) {
		t.Errorf("%v after %v", err2, el)
	}
}

func chainOf(n int, leaf string) string {
	return lvl(n, func(i int) string {
		if i == n-1 {
			return leaf
		}
		return fmt.Sprintf(`{"$ref":"#/$defs/l%d","anyOf":[{"$ref":"#/$defs/l%d"}]}`, i+1, i+1)
	})
}

func TestGatewayChainsWithAPatternOrAConstLeafAreBoundedAndHeedTheContext(t *testing.T) {
	for name, c := range map[string]struct{ schema, inst string }{
		"pattern leaf over 64 KiB":       {chainOf(30, `{"type":"string","pattern":"^a*$"}`), `{"r":` + bigString(64<<10) + `}`},
		"const leaf over a 64 KiB array": {chainOf(30, `{"const":1}`), `{"r":[` + strings.TrimSuffix(strings.Repeat("1,", 30000), ",") + `]}`},
		"enum leaf over a 64 KiB array":  {chainOf(30, `{"enum":[1,2,3]}`), `{"r":[` + strings.TrimSuffix(strings.Repeat("1,", 30000), ",") + `]}`},
	} {
		sch, err := SafeCompile(json.RawMessage(c.schema))
		if err != nil {
			continue // refused is fine too
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*slowdown*time.Second)
		var err2 error
		el := within(t, 5*slowdown*time.Second, name, func() { _, err2 = validateCtx(ctx, t, sch, c.inst, Budget) })
		cancel()
		t.Logf("%s: %v (%v)", name, el, err2)
		if el > 250*slowdown*time.Millisecond {
			t.Errorf("%s: %v (%v)", name, el, err2)
		}
	}
}

func TestACancelledContextStopsAValidationPromptlyMidSequence(t *testing.T) {
	sch, err := SafeCompile(json.RawMessage(`{"type":"array","items":{"type":"string","pattern":"[^u-z]{1000}x"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for i := 0; i < 30; i++ {
		items = append(items, `"`+strings.Repeat("a", 59999)+`x"`) // about 60 M units, a quarter of a second, each: the cancel is seen before the next match, not after all 30
	}
	inst := "[" + strings.Join(items, ",") + "]"
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	var err2 error
	start := time.Now()
	within(t, 5*slowdown*time.Second, "cancel", func() { _, err2 = validateCtx(ctx, t, sch, inst, 1<<40) })
	if el := time.Since(start); err2 != context.Canceled || el > 900*slowdown*time.Millisecond {
		t.Errorf("%v after %v", err2, el)
	}
}

func TestAnExpensivePatternIsRefusedAtCompileOnBothPaths(t *testing.T) {
	big := `{"type":"object","properties":{"s":{"type":"string","pattern":"[a-z]{1000}[a-z]{1000}[a-z]{200}"}},"required":["s"],"additionalProperties":false}`
	if _, err := Compile(json.RawMessage(big)); err == nil {
		t.Error("release path")
	}
	if _, err := SafeCompile(json.RawMessage(big)); err == nil {
		t.Error("gateway path")
	}
	for _, p := range []string{"^[0-9a-f]{64}$", "^[a-z][a-z0-9-]*(\\.[a-z0-9-]+)*$", "^[A-Za-z0-9_.-]{1,128}$"} {
		s := `{"type":"object","properties":{"s":{"type":"string","pattern":"` + strings.ReplaceAll(p, `\`, `\\`) + `"}},"required":["s"],"additionalProperties":false}`
		if _, err := Compile(json.RawMessage(s)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	// a legitimate pattern on a legitimate string validates well within the budget
	sch, _ := SafeCompile(json.RawMessage(idpWebRead))
	page := `{"citations":[{"n":1,"title":"t","url":"u","fetchedAt":"2026","sha256":"` + strings.Repeat("a", 64) + `","text":"x","start":0,"end":1,"total":1,"truncated":false}]}`
	if v, err := validateCtx(context.Background(), t, sch, page, Budget); v != nil || err != nil {
		t.Errorf("%v %v", v, err)
	}
}

func TestGatewayLenientCapsAreEnumValuesAndSchemaBytes(t *testing.T) {
	var vals []string
	for i := 0; i < 4097; i++ {
		vals = append(vals, fmt.Sprint(i))
	}
	if _, err := SafeCompile(json.RawMessage(`{"enum":[` + strings.Join(vals, ",") + `]}`)); err == nil {
		t.Error("4097 enum values accepted")
	}
	if _, err := SafeCompile(json.RawMessage(`{"enum":[` + strings.Join(vals[:4096], ",") + `]}`)); err != nil {
		t.Errorf("4096 enum values: %v", err)
	}
	pad := `{"type":"object","description":"` + strings.Repeat("x", 256<<10) + `"}`
	if _, err := SafeCompile(json.RawMessage(pad)); err == nil {
		t.Error("a schema over 256 KiB accepted")
	}
	// 20,000 values of an enum over 150,000 items took 4.3 s within the budget: the set lookup is constant
	big := `{"type":"array","items":{"enum":[` + strings.Join(vals[:4096], ",") + `]}}`
	sch, err := SafeCompile(json.RawMessage(big))
	if err != nil {
		t.Fatal(err)
	}
	inst := "[" + strings.TrimSuffix(strings.Repeat("4095,", 150000), ",") + "]"
	var err2 error
	el := within(t, 5*slowdown*time.Second, "enum", func() { _, err2 = validateCtx(context.Background(), t, sch, inst, Budget) })
	t.Logf("150,000 items against a 4,096-value enum: %v (%v)", el, err2)
	if el > 250*slowdown*time.Millisecond {
		t.Errorf("%v", el)
	}
}

// the numbers are compared exactly, on both paths (the library compares them as rationals)
func TestNumbersAreComparedExactly(t *testing.T) {
	cases := []struct {
		schema, inst string
		valid        bool
	}{
		{`{"const":9007199254740992}`, `9007199254740993`, false},
		{`{"const":9007199254740992}`, `9007199254740992`, true},
		{`{"enum":[9007199254740992]}`, `9007199254740993`, false},
		{`{"const":0}`, `-0`, true},
		{`{"const":1}`, `1.0`, true},
		{`{"const":1}`, `1e0`, true},
		{`{"type":"number"}`, `1e400`, true},
		{`{"type":"integer"}`, `1e400`, true},
		{`{"type":"integer"}`, `9007199254740993`, true},
		{`{"type":"integer"}`, `9007199254740993.5`, false},
		{`{"minimum":9007199254740993}`, `9007199254740992`, false},
		{`{"maximum":9007199254740992}`, `9007199254740993`, false},
		{`{"minimum":0.1}`, `0.10000000000000000001`, true},
		{`{"maximum":1e400}`, `1e399`, true},
	}
	for _, c := range cases {
		sch, err := SafeCompile(json.RawMessage(c.schema))
		if err != nil {
			t.Fatalf("%s: %v", c.schema, err)
		}
		v, err := validateCtx(context.Background(), t, sch, c.inst, Budget)
		if err != nil || (v == nil) != c.valid {
			t.Errorf("%s against %s: valid=%v err=%v, want valid=%v", c.schema, c.inst, v == nil, err, c.valid)
		}
		or := oracle(t, c.schema)
		if oracleValid(t, or, c.inst) != c.valid {
			t.Errorf("the oracle disagrees with the expectation for %s against %s", c.schema, c.inst)
		}
	}
}

func TestLenientModeTreatsTheContentKeywordsAsAnnotations(t *testing.T) {
	for _, kw := range []string{`"contentEncoding":"base64"`, `"contentMediaType":"application/json"`, `"contentSchema":{"type":"object"}`} {
		if _, err := SafeCompile(json.RawMessage(`{"type":"object","properties":{"a":{"type":"string",` + kw + `}}}`)); err != nil {
			t.Errorf("%s: %v", kw, err)
		}
	}
}

func TestAnAllDigitSegmentIsKeptOnlyUnderAnArray(t *testing.T) {
	sch, err := SafeCompile(json.RawMessage(`{"type":"object","additionalProperties":{"type":"integer"}}`))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := validate(t, sch, `{"123456":"x"}`, 1000)
	if v == nil || v.InstanceLocation != "/?" {
		t.Errorf("%+v", v)
	}
}

// the view's byte budget counts the literals and the numbers as they are written
func TestInlineRefsViewCountsLiteralsAndNumbers(t *testing.T) {
	var vals []string
	for i := 0; i < 256; i++ {
		vals = append(vals, `"`+strings.Repeat(string(rune('a'+i%26)), 190)+`"`)
	}
	enum := `{"enum":[` + strings.Join(vals, ",") + `]}`
	var defs []string
	for i := 0; i < 6; i++ {
		next := enum
		if i < 5 {
			next = fmt.Sprintf(`{"type":"object","properties":{"a":{"$ref":"#/$defs/d%d"},"b":{"$ref":"#/$defs/d%d"},"c":{"$ref":"#/$defs/d%d"}},"required":["a","b","c"],"additionalProperties":false}`, i+1, i+1, i+1)
		}
		defs = append(defs, fmt.Sprintf(`"d%d":%s`, i, next))
	}
	s := `{"type":"object","properties":{"r":{"$ref":"#/$defs/d0"}},"required":["r"],"additionalProperties":false,"$defs":{` + strings.Join(defs, ",") + `}}`
	var err error
	el := within(t, 5*slowdown*time.Second, "view", func() { _, _, err = View(json.RawMessage(s), Transform{InlineRefs: true}) })
	if err == nil || !strings.Contains(err.Error(), "too large") || el > slowdown*time.Second {
		t.Errorf("%v after %v", err, el)
	}
	nums := `{"type":"object","properties":{"a":{"type":"integer","minimum":` + strings.Repeat("9", 300) + `}},"required":["a"],"additionalProperties":false}`
	if _, _, err := View(json.RawMessage(nums), Transform{InlineRefs: true, MaxBytes: 200}); err == nil {
		t.Error("the digits of a number are not counted")
	}
}

// the default budget is calibrated so that the worst case within the rules finishes in a quarter of a second on the machine it was measured on
func TestTheDefaultBudgetBoundsTheWorstCaseToAQuarterSecond(t *testing.T) {
	var branches []string
	for i := 0; i < 15; i++ {
		branches = append(branches, fmt.Sprintf(`{"type":"object","properties":{"k":{"const":%d}},"required":["k"],"additionalProperties":false}`, i))
	}
	branches = append(branches, `{"type":"string","pattern":"^[a-z]+$"}`)
	arr := "[" + strings.TrimSuffix(strings.Repeat("1,", 30000), ",") + "]"
	cases := map[string]struct{ schema, inst string }{
		"exhausting: 30-level $ref+anyOf chain whose leaf matches a 60 KB array": {chainOf(30, `{"const":`+arr+`}`), `{"r":` + arr + `}`},
		"exhausting: 30-level $ref+anyOf chain of small leaves":                  {chainOf(30, `{"type":"string"}`), `{"r":"x"}`},
		"visits: 128,000 small items against 16 branches":                        {`{"type":"array","items":{"anyOf":[` + strings.Join(branches, ",") + `]}}`, "[" + strings.TrimSuffix(strings.Repeat(`"abc",`, 40000), ",") + "]"},
		"visits: 20,000 objects of 4 properties":                                 {`{"type":"array","items":{"type":"object","properties":{"a":{"type":"integer"},"b":{"type":"integer"},"c":{"type":"integer"},"d":{"type":"integer"}},"additionalProperties":false}}`, "[" + strings.TrimSuffix(strings.Repeat(`{"a":1,"b":2,"c":3,"d":4},`, 9000), ",") + "]"},
		"patterns: 250 KiB against a 1,000-instruction pattern":                  {`{"type":"string","pattern":"[^u-z]{1000}x"}`, bigString(250 << 10)},
		"patterns: many short strings":                                           {`{"type":"array","items":{"type":"string","pattern":"^[a-z][a-z0-9-]*(\\.[a-z0-9-]+)*$"}}`, "[" + strings.TrimSuffix(strings.Repeat(`"abc.def-ghi",`, 18000), ",") + "]"},
		"canonical forms: const over nested containers":                          {`{"type":"array","items":{"const":[1,2,3]}}`, "[" + strings.TrimSuffix(strings.Repeat(`[1,2,3],`, 40000), ",") + "]"},
	}
	var worst time.Duration
	for name, c := range cases {
		sch, err := SafeCompile(json.RawMessage(c.schema))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		tree, err := ParseTree(json.RawMessage(c.inst))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = sch.Validate(context.Background(), tree, Budget)
		el := time.Since(start)
		t.Logf("%s: %v (%v)", name, el, err)
		worst = max(worst, el)
	}
	if worst > 250*slowdown*time.Millisecond {
		t.Errorf("the worst case took %v with a budget of %d units", worst, Budget)
	}
}

// the count of the code points of a string is work, and is charged before it is made
func TestALengthCountIsChargedBeforeItIsMade(t *testing.T) {
	sch, err := Compile(json.RawMessage(`{"type":"object","properties":{"s":{"type":"string","minLength":1}},"required":["s"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	inst := `{"s":` + bigString(200000) + `}`
	if _, err := validateCtx(context.Background(), t, sch, inst, 100000); err != ErrBudget {
		t.Errorf("%v", err)
	}
	if v, err := validateCtx(context.Background(), t, sch, inst, 1000000); v != nil || err != nil {
		t.Errorf("%v %v", v, err)
	}
}

// every visit looks at the context: with visits of 3 ms each a 100 ms deadline must stop the run within a few visits, not after 1,024 units
func TestTheContextIsLookedAtEveryVisit(t *testing.T) {
	arr := "[" + strings.TrimSuffix(strings.Repeat("1,", 30000), ",") + "]"
	sch, err := SafeCompile(json.RawMessage(chainOf(30, `{"const":`+arr+`}`)))
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := ParseTree(json.RawMessage(`{"r":` + arr + `}`))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = sch.Validate(ctx, tree, 1<<40)
	if el := time.Since(start); err != context.DeadlineExceeded || el > 300*slowdown*time.Millisecond {
		t.Errorf("%v after %v", err, el)
	}
}
