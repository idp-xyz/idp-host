package structout

import (
	"encoding/json"
	"testing"
)

// A reference that is not #/$defs/<name> (a file name, an address) is refused on both paths: nothing is resolved but the schema's own definitions.
func TestAReferenceOutsideTheSchemaIsRefusedOnBothPaths(t *testing.T) {
	s := `{"type":"object","properties":{"x":{"$ref":"secret.json"}},"required":["x"],"additionalProperties":false}`
	if _, err := Compile(json.RawMessage(s)); err == nil {
		t.Error("the release path accepted it")
	}
	if _, err := SafeCompile(json.RawMessage(s)); err == nil {
		t.Error("the gateway path accepted it")
	}
}
