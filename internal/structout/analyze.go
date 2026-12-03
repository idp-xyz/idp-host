package structout

// The static early refusals of a schema (a $ref cycle, an anyOf product above 256) are graphCheck in interp.go, made on the compiled nodes: a
// check on the text of the schema was bypassed by $ref beside anyOf, $anchor, embedded $id, pointers through arrays and allOf (ADR-0001 D136).
// What is left here is the helper the provider view uses.

// literal keywords: their values are data, not schemas, so nothing inside them is a keyword or a reference
func isLiteral(key string) bool {
	switch key {
	case "enum", "const", "default", "examples", "example":
		return true
	}
	return false
}
