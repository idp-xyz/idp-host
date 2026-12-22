package agent

// S8 (design docs/adr/host-surface-handler-design.md 2.2): a surface declaration that does not hold is refused when the release is compiled.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/idp-xyz/idp-eii/binding"

	"idp-host/internal/structout"
)

func surfaceDefinition() Definition {
	return Definition{Instructions: "show", Model: ModelProfile{Provider: "p", Model: "m"}, Tools: ToolPolicy{Gateway: "edge"},
		Output: &Output{Format: "json", Delivery: DeliverActivity, Surface: &Surface{Catalog: "https://idp.xyz/eii/catalogs/profit-lab/v2", Spec: "profit-lab", Currency: "CNY",
			Sources: map[string]SurfaceSource{"shipment_profit": {Tool: "fin__shipment_profit"}}, Session: map[string]any{"legalEntity": "SH01"}}}}
}

func TestASurfaceDeclarationCompiles(t *testing.T) {
	d := surfaceDefinition()
	d.Normalize()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if d.Output.Schema != nil || d.Output.ActivityType != "" {
		t.Errorf("the declaration was rewritten: %+v", d.Output)
	}
	if got := d.Output.Activity(); got != ActivitySurface {
		t.Errorf("activity %q", got)
	}
	schema, err := d.Output.AnswerSchema()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := structout.Compile(schema); err != nil {
		t.Fatalf("the generated schema does not pass the host's own limits: %v", err)
	}
	if !strings.Contains(string(schema), `"dataRequests"`) || strings.Contains(string(schema), "legalEntity") {
		t.Errorf("%s", schema)
	}
}

func TestSurfaceDeclarationsThatDoNotHoldAreRefusedAtCompile(t *testing.T) {
	s := func(f func(*Surface)) func(*Definition) { return func(d *Definition) { f(d.Output.Surface) } }
	for name, row := range map[string]struct {
		change func(*Definition)
		says   string
	}{
		"its own activity type": {func(d *Definition) { d.Output.ActivityType = ActivitySurface }, "activityType"},
		"another activity type": {func(d *Definition) { d.Output.ActivityType = "example/plan" }, "activityType"},
		"a schema of its own": {func(d *Definition) {
			d.Output.Schema = json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)
		}, "schema"},
		"a null schema":                      {func(d *Definition) { d.Output.Schema = json.RawMessage(`null`) }, "schema"},
		"delivery message":                   {func(d *Definition) { d.Output.Delivery = DeliverMessage }, "delivery"},
		"no delivery":                        {func(d *Definition) { d.Output.Delivery = "" }, "delivery"},
		"no gateway":                         {func(d *Definition) { d.Tools.Gateway = "" }, "gateway"},
		"an allow list":                      {func(d *Definition) { d.Tools.Allow = []string{"fin__shipment_profit"} }, "no tools"},
		"another catalog":                    {s(func(x *Surface) { x.Catalog = "https://idp.xyz/eii/catalogs/other/v1" }), "catalog"},
		"an unknown spec":                    {s(func(x *Surface) { x.Spec = "payroll" }), "spec"},
		"a lower case currency":              {s(func(x *Surface) { x.Currency = "cny" }), "currency"},
		"a mixed case currency":              {s(func(x *Surface) { x.Currency = "Jpy" }), "currency"},
		"no currency":                        {s(func(x *Surface) { x.Currency = "" }), "currency"},
		"a source missing":                   {s(func(x *Surface) { x.Sources = map[string]SurfaceSource{} }), "sources"},
		"a source too many":                  {s(func(x *Surface) { x.Sources["payroll"] = SurfaceSource{Tool: "fin__payroll"} }), "sources"},
		"a source under another name":        {s(func(x *Surface) { x.Sources = map[string]SurfaceSource{"other": {Tool: "fin__x"}} }), "sources"},
		"no tool":                            {s(func(x *Surface) { x.Sources["shipment_profit"] = SurfaceSource{} }), "tool"},
		"a tool name that is not one":        {s(func(x *Surface) { x.Sources["shipment_profit"] = SurfaceSource{Tool: "a b"} }), "tool"},
		"a session parameter the Spec lacks": {s(func(x *Surface) { x.Session["region"] = "east" }), "session"},
		"a session value off the pattern":    {s(func(x *Surface) { x.Session["legalEntity"] = "has space" }), "session"},
		"a session value of another type":    {s(func(x *Surface) { x.Session["legalEntity"] = json.Number("3") }), "session"},
		"a session value out of range":       {s(func(x *Surface) { x.Session["target"] = json.Number("90") }), "session"},
		"a null session value":               {s(func(x *Surface) { x.Session["legalEntity"] = nil }), "session"},
		"maxBytes over the parser's limit":   {func(d *Definition) { d.Output.MaxBytes = 65537 }, "maxBytes"},
		"maxDepth over the parser's limit":   {func(d *Definition) { d.Output.MaxDepth = 33 }, "maxDepth"},
	} {
		t.Run(name, func(t *testing.T) {
			d := surfaceDefinition()
			row.change(&d)
			d.Normalize()
			err := d.Validate()
			if err == nil || !strings.Contains(err.Error(), row.says) {
				t.Errorf("%v", err)
			}
		})
	}
}

// D312: the currencies a surface can show are those of EII's table (the vendored file, read here as data, not through the package under test).
func TestEveryCurrencyOfEIIsTableCompiles(t *testing.T) {
	raw, err := os.ReadFile("../../third_party/idp-eii/catalog/currencies.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		MinorDigits map[string]int `json:"minorDigits"`
	}
	if err := json.Unmarshal(raw, &table); err != nil || len(table.MinorDigits) == 0 {
		t.Fatalf("%v: %d codes", err, len(table.MinorDigits))
	}
	for code := range table.MinorDigits {
		d := surfaceDefinition()
		d.Output.Surface.Currency = code
		d.Normalize()
		if err := d.Validate(); err != nil {
			t.Errorf("%s: %v", code, err)
		}
	}
}

// D312: a currency outside the table is refused when the release is compiled, in the HOST's words and as the only problem, and leaves nothing in
// the schema cache, whose key a release chooses.
func TestACurrencyOutsideEIIsTableIsRefusedAtCompile(t *testing.T) {
	for _, code := range []string{"HUF", "ZZZ", "XXX"} {
		t.Run(code, func(t *testing.T) {
			d := surfaceDefinition()
			d.Output.Surface.Currency = code
			d.Normalize()
			err := d.Validate()
			if want := "output.surface.currency " + code + " is not supported for this spec"; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%v", err)
			}
			if strings.Contains(err.Error(), "session") || strings.Contains(err.Error(), "schema") {
				t.Errorf("further problems follow from the one: %v", err)
			}
			if _, err := d.Output.AnswerSchema(); err == nil {
				t.Error("a schema for it")
			}
			if _, cached := surfaceSchemas.Load("profit-lab\x00" + code); cached {
				t.Error("the failure is cached")
			}
		})
	}
}

// A release is sealed and opened again: the declaration keeps, and the digest of releases without a surface does not change (schema is omitted only
// when there is none).
func TestASurfaceReleaseIsSealedAndOpened(t *testing.T) {
	doc := &Document{SchemaVersion: SchemaVersion, ReleaseID: "r", TenantID: "t", AgentID: "a", AgentName: "profit", Version: 1, CreatedAt: "2026-12-22T00:00:00Z", CreatedBy: "u",
		Definition: surfaceDefinition()}
	env, err := Seal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env.Document), `"schema":`) || strings.Contains(string(env.Document), `"activityType"`) {
		t.Errorf("%s", env.Document)
	}
	got, err := Open(env)
	if err != nil || got.Definition.Output.Surface == nil || got.Definition.Output.Surface.Sources["shipment_profit"].Tool != "fin__shipment_profit" {
		t.Fatalf("%v", err)
	}
}

// Rows-shaped sources are not supported yet (design 2.3 item 5): a Spec that has one is refused when the release is compiled.
func TestASpecWithARowsSourceIsRefused(t *testing.T) {
	registerRowsSpec(t)
	d := surfaceDefinition()
	d.Output.Surface.Spec, d.Output.Surface.Session = "rows-lab", nil
	d.Output.Surface.Sources = map[string]SurfaceSource{"lines": {Tool: "fin__lines"}}
	d.Normalize()
	if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "rows") {
		t.Errorf("%v", err)
	}
}

// registerRowsSpec adds a Spec with a rows-shaped source for one test.
func registerRowsSpec(t *testing.T) {
	surfaceSpecs["rows-lab"] = func(currency string) binding.Spec {
		return binding.Spec{Currency: currency, Sources: map[string]binding.Source{"lines": {Shape: binding.ShapeRows}},
			Bindings: map[string]binding.Binding{"/shipments": {Source: "lines", Columns: map[string]binding.Column{"id": {Kind: binding.ColString}}}}}
	}
	t.Cleanup(func() { delete(surfaceSpecs, "rows-lab") })
}
