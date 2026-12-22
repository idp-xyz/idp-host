package catalog

import _ "embed"

//go:embed catalog.json
var CatalogJSON []byte

// ComponentGraphSchema is the JSON Schema (2020-12) of a valid component graph {"components": [...]} with its binding
// declarations, generated from catalog.json by tools/json_schema.mjs (node tools/json_schema.mjs --check in CI).
// HOST gives it to the model as the structured-output schema (idp-host D63-10). It only shapes the output: the
// validator stays authoritative (ADR-0001 D10).
//
//go:embed component-graph.schema.json
var ComponentGraphSchema []byte
