// Package contract is the test a HOST implementation reuses to prove its structured-output path (ADR-0001 D3, D5, D9,
// D10; idp-host H2, H3, H4). The cases are golden files embedded in this package, built from the 69 shared vectors of
// conformance/vectors.json and a few binding cases:
//
//   - a model output that matches catalog.ComponentGraphSchema and passes validate, with the case's data and parameters,
//     must produce exactly the case's ACTIVITY_SNAPSHOT event (byte for byte after JSON canonicalisation);
//   - an output that fails the schema, the validator or the binding must be refused: an error and no event.
//
// A case with Requests set is a model output under binding.SchemaFor(Spec): it may choose a source of the Spec and set the
// parameters declared for it (ADR-0001 D5, D25), and the case says which parameters the Fetcher must receive (Fetch).
//
// A "member/..." case carries values the member set on the surface (Request.Set, by data-model path; ADR-0001 D31): HOST
// passes them on to the binder, which puts them over the model's and refuses the ones the member may not set. Origins
// says where each parameter must come from.
//
// HOST writes one function, Impl, that runs its own path (its handler for the structured output, its fetcher over a
// mock of the MCP tool, its encoder) and calls Run in a test:
//
//	func TestEIIContract(t *testing.T) {
//		contract.Run(t, func(ctx context.Context, c contract.Case) ([]byte, error) {
//			return myHandler(ctx, c.RunID, c.ModelOutput, c.Spec, c.Data, c.Request) // the event JSON, or an error
//		})
//	}
//
// The Spec of every case is binding.ProfitLab("USD"). Data is what the source returns for the case, by source name: the
// HOST test double of the MCP tool serves it. The golden file is part of the contract: change it only with the catalog,
// the Spec or the carrier, and say so in the ADR.
package contract

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/idp-xyz/idp-eii/binding"
)

//go:embed golden.json
var goldenJSON []byte

// Case is one input of the contract and what must come out.
type Case struct {
	Name  string // "vector/V01", "binding/...", "request/...", "member/..."
	Class string // the class of the shared vector, or "binding", "request", "member"
	// ModelOutput is what the model returned: JSON that should match catalog.ComponentGraphSchema, or, when Requests is
	// true, binding.SchemaFor(Spec).
	ModelOutput []byte
	// Requests: the model was given binding.SchemaFor(Spec) and may carry "dataRequests"; the path is validate.ParseGraphWith
	// with that schema and Request.Model comes from the output (surface.Renderer{Requests: true}). False: the static
	// schema, where an output with dataRequests must be refused.
	Requests bool
	// Fetch, when not nil, is what the Fetcher must be called with, by source name: the checked parameters (pinned by
	// HOST over member over model over default). An empty map means no fetch at all (a refused request is refused before any fetch). The
	// contract's own test checks it on the reference path; a HOST test double should assert the same.
	Fetch map[string]map[string]any
	// Origins, when not nil, is the origin of every parameter in Fetch, by source name (binding.SourceReport.Origins). The
	// contract's own test checks it on the reference path; a HOST that reports origins should assert the same.
	Origins map[string]map[string]string
	RunID   string
	Spec    binding.Spec
	// Data is what each source returns for this case.
	Data    map[string][]binding.Row
	Request binding.Request
	// Event is the ACTIVITY_SNAPSHOT that must be produced, as JSON. Nil means the output must be refused.
	Event []byte
	// Stage is where a refused case stops: "graph" (schema or validator) or "bind". Informative: Run only requires a refusal.
	Stage string
}

// Impl runs a HOST path on a case. It returns the event to send to Workspace, or an error when the path refuses.
// On a refusal the returned event must be empty.
type Impl func(ctx context.Context, c Case) (event []byte, err error)

type goldenCase struct {
	Name        string                       `json:"name"`
	Class       string                       `json:"class"`
	RunID       string                       `json:"runId"`
	ModelOutput json.RawMessage              `json:"modelOutput"`
	Requests    bool                         `json:"requests,omitempty"`
	Params      map[string]map[string]any    `json:"params,omitempty"`
	Set         map[string]any               `json:"set,omitempty"`
	Fetch       json.RawMessage              `json:"fetch,omitempty"` // {} is "no fetch"
	Origins     map[string]map[string]string `json:"origins,omitempty"`
	Data        map[string][]binding.Row     `json:"data,omitempty"`
	Event       json.RawMessage              `json:"event"`
	Stage       string                       `json:"stage,omitempty"`
}

type goldenFile struct {
	Description string       `json:"description"`
	Cases       []goldenCase `json:"cases"`
}

// StandardData is the rows of the profit-lab source in the cases that do not name their own.
func StandardData() map[string][]binding.Row {
	var d map[string][]binding.Row
	decode([]byte(standardData), &d)
	return d
}

const standardData = `{"shipment_profit":[{"revenueCents":4250000,"costCents":3930000,"profitCents":320000,"marginPct":7.529411764705882,"targetPct":22,"requiredRevenueCents":5038462,"gapCents":788462,"internalNote":"never bound","shipments":[{"id":"S-1042","route":"PVG-LAX","revenueCents":2450000,"costCents":1980000},{"id":"S-1043","route":"PVG-LAX","revenueCents":1800000,"costCents":1950000,"extra":"dropped"}]}]}`

func decode(raw []byte, v any) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		panic("contract: golden file: " + err.Error())
	}
}

// Cases returns the cases of the golden file.
func Cases() []Case {
	var g goldenFile
	decode(goldenJSON, &g)
	out := make([]Case, 0, len(g.Cases))
	for _, c := range g.Cases {
		data := c.Data
		if data == nil {
			data = StandardData()
		}
		k := Case{Name: c.Name, Class: c.Class, ModelOutput: []byte(c.ModelOutput), RunID: c.RunID, Requests: c.Requests, Spec: binding.ProfitLab("USD"), Data: data, Request: binding.Request{Params: c.Params, Set: c.Set}, Origins: c.Origins, Stage: c.Stage}
		if len(c.Fetch) > 0 {
			k.Fetch = map[string]map[string]any{}
			decode(c.Fetch, &k.Fetch)
		}
		if len(c.Event) > 0 && string(c.Event) != "null" {
			k.Event = []byte(c.Event)
		}
		out = append(out, k)
	}
	return out
}

// Run runs every case against impl as a subtest. It fails if a case that must be refused is not, or yields an event;
// if a case that must be accepted is refused; or if the event differs from the golden one.
func Run(t *testing.T, impl Impl) {
	t.Helper()
	cases := Cases()
	if len(cases) == 0 {
		t.Fatal("no contract cases")
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			event, err := impl(context.Background(), c)
			if c.Event == nil {
				if err == nil || len(event) != 0 {
					t.Fatalf("must be refused (at %s); got error=%v, event of %d bytes", c.Stage, err, len(event))
				}
				return
			}
			if err != nil {
				t.Fatalf("must be accepted: %v", err)
			}
			if !SameJSON(event, c.Event) {
				t.Fatalf("event differs\n got  %s\n want %s", event, c.Event)
			}
		})
	}
}

// SameJSON reports whether two JSON documents are equal as values (key order and spacing do not matter; numbers are
// compared as written).
func SameJSON(a, b []byte) bool {
	var x, y any
	da, db := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	da.UseNumber()
	db.UseNumber()
	if da.Decode(&x) != nil || db.Decode(&y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// Summary says how many cases of each kind the golden file holds, for a test to pin.
func Summary() string {
	n, acc := 0, 0
	for _, c := range Cases() {
		n++
		if c.Event != nil {
			acc++
		}
	}
	return fmt.Sprintf("%d cases, %d accepted, %d refused", n, acc, n-acc)
}
