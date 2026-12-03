package structout

import (
	"encoding/json"
	"testing"
)

// A reference without a base ("secret.json") resolves inside the document itself: the compiler asks its loader for nothing, so it cannot read
// a file of the same name. (The release rules refuse it all the same; see the shared vectors.)
func TestARelativeRefWithoutABaseIsTheDocumentItselfAndLoadsNothing(t *testing.T) {
	s := `{"type":"object","properties":{"x":{"$ref":"secret.json"}},"required":["x"],"additionalProperties":false}`
	tree, err := parseOrdered(json.RawMessage(s))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := compileTree(tree)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := Parse([]byte(`{"x":"read-from-disk"}`), 1000, 10)
	if sc.Validate(d.Tree) == nil {
		t.Fatal("the reference was read as something other than the document")
	}
}
