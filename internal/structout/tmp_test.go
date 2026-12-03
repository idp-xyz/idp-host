package structout

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Every use of the canonical form of a container is charged for its bytes, also when it was made before: a leaf const that matches a 60 KB array,
// reached 2^29 times through a $ref+anyOf chain, compares those bytes every time (the first version of the budget let it run for 0.45 s).
func TestAConstThatMatchesIsChargedForItsBytesOnEveryVisit(t *testing.T) {
	arr := "[" + strings.TrimSuffix(strings.Repeat("1,", 30000), ",") + "]"
	sch, err := SafeCompile(json.RawMessage(chainOf(30, `{"const":`+arr+`}`)))
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := ParseTree(json.RawMessage(`{"r":` + arr + `}`))
	var err2 error
	el := within(t, 5*time.Second, "const chain", func() { _, err2 = sch.Validate(context.Background(), tree, Budget) })
	if err2 != ErrBudget || el > 250*time.Millisecond {
		t.Errorf("%v after %v", err2, el)
	}
}
