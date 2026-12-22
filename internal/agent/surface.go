package agent

// A release's surface (design docs/adr/host-surface-handler-design.md 2.2; ADR-0001 D299): the answer is an A2UI component graph that the HOST binds
// to business data outside the model. The release only chooses: a catalog, a Spec the HOST holds, a currency, the tool behind each source and the
// session's parameters. It defines no source, parameter or path of its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"

	"github.com/idp-xyz/idp-eii/binding"
	"github.com/idp-xyz/idp-eii/catalog"
	eiisurface "github.com/idp-xyz/idp-eii/surface"

	"idp-host/internal/structout"
)

// Surface is a release's surface declaration.
type Surface struct {
	Catalog  string                   `json:"catalog"`
	Spec     string                   `json:"spec"`
	Currency string                   `json:"currency"`
	Sources  map[string]SurfaceSource `json:"sources"`
	// Session are parameters the release writes, checked by the Spec's declarations: a filter, not an authorisation (every member of the release
	// gets the same ones; who sees what is the upstream's to decide).
	Session map[string]any `json:"session,omitempty"`
}

// SurfaceSource wires one source of the Spec to a tool of the gateway.
type SurfaceSource struct {
	Tool string `json:"tool"`
}

// The limits of EII's strict parser: a surface answer beyond them could never hold.
const (
	maxSurfaceBytes = 64 << 10
	maxSurfaceDepth = 32
)

// surfaceSpecs are the Specs the HOST holds, by the name a release chooses: trusted code, never configuration of a release.
var surfaceSpecs = map[string]func(currency string) binding.Spec{
	"profit-lab": binding.ProfitLab,
}

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// Renderer makes the EII renderer of the declaration: the Spec of the currency, its data fetched through f.
func (s *Surface) Renderer(f binding.Fetcher) (*eiisurface.Renderer, error) {
	spec, ok := surfaceSpecs[s.Spec]
	if !ok {
		return nil, fmt.Errorf("no such spec")
	}
	b, err := binding.New(spec(s.Currency), f)
	if err != nil {
		return nil, err
	}
	return &eiisurface.Renderer{Binder: b, Requests: true}, nil
}

// SessionParams are the session's parameters by source: each source gets those it declares.
func (s *Surface) SessionParams() map[string]map[string]any {
	out := map[string]map[string]any{}
	spec, ok := surfaceSpecs[s.Spec]
	if !ok {
		return out
	}
	for name, src := range spec(s.Currency).Sources {
		for p, v := range s.Session {
			if _, declared := src.Params[p]; declared {
				if out[name] == nil {
					out[name] = map[string]any{}
				}
				out[name][p] = v
			}
		}
	}
	return out
}

var noFetch = binding.FetcherFunc(func(context.Context, string, map[string]any) ([]binding.Row, error) {
	return nil, errors.New("no data is fetched when a release is compiled")
})

type surfaceSchema struct {
	raw json.RawMessage
	err error
}

var surfaceSchemas sync.Map // spec + "\x00" + currency -> surfaceSchema

// AnswerSchema is the schema an answer must conform to: the release's own, or the one the Spec of its surface gives (Binder.Schema).
func (o *Output) AnswerSchema() (json.RawMessage, error) {
	if o.Surface == nil {
		return o.Schema, nil
	}
	key := o.Surface.Spec + "\x00" + o.Surface.Currency
	if v, ok := surfaceSchemas.Load(key); ok {
		s := v.(surfaceSchema)
		return s.raw, s.err
	}
	r, err := o.Surface.Renderer(noFetch)
	if err != nil {
		return nil, err // not cached: a release chooses the key
	}
	s := surfaceSchema{raw: r.Binder.Schema()}
	surfaceSchemas.Store(key, s)
	return s.raw, nil
}

// Activity is the activity type an answer is delivered as: the release's, or the HOST's own for a surface.
func (o *Output) Activity() string {
	if o.Surface != nil {
		return ActivitySurface
	}
	return o.ActivityType
}

// validateSurface reports every problem of a surface output (bad appends them).
func (o *Output) validateSurface(bad func(format string, a ...any)) {
	s := o.Surface
	if o.Delivery != DeliverActivity {
		bad("output.delivery must be activity with output.surface")
	}
	if o.ActivityType != "" {
		bad("output.activityType is not written with output.surface (the HOST delivers %s)", ActivitySurface)
	}
	if len(o.Schema) > 0 {
		bad("output.schema is not written with output.surface (the HOST generates it from the spec)")
	}
	if o.MaxBytes > maxSurfaceBytes {
		bad("output.maxBytes must be at most %d with output.surface", maxSurfaceBytes)
	}
	if o.MaxDepth > maxSurfaceDepth {
		bad("output.maxDepth must be at most %d with output.surface", maxSurfaceDepth)
	}
	if s.Catalog != catalog.Rules.CatalogID {
		bad("output.surface.catalog must be %s", catalog.Rules.CatalogID)
	}
	if !currencyRE.MatchString(s.Currency) {
		bad("output.surface.currency must be three upper case letters (ISO 4217)")
		return
	}
	make, ok := surfaceSpecs[s.Spec]
	if !ok {
		bad("output.surface.spec %q is not a spec of this HOST", s.Spec)
		return
	}
	spec := make(s.Currency)
	// D312: bare integers are shown by moving the decimal point, so the currency is one of EII's table. Said here, in the HOST's words, before the
	// checks that build a Binder and would each fail for it.
	if _, ok := catalog.MinorDigits(s.Currency); !ok && !spec.MoneyObject {
		bad("output.surface.currency %s is not supported for this spec", s.Currency)
		return
	}
	names := func() []string {
		var out []string
		for n := range spec.Sources {
			out = append(out, n)
		}
		sort.Strings(out)
		return out
	}()
	exact := len(s.Sources) == len(spec.Sources)
	for _, n := range names {
		src, ok := s.Sources[n]
		exact = exact && ok
		if ok && !toolNameRE.MatchString(src.Tool) {
			bad("output.surface.sources.%s.tool is not a tool name", n)
		}
		if spec.Sources[n].Shape != binding.ShapeObject {
			bad("output.surface.spec %q has a source of rows (%s), which this HOST does not fetch yet", s.Spec, n)
		}
	}
	if !exact {
		bad("output.surface.sources must name exactly the sources of the spec: %v", names)
	}
	validateSession(spec, s.Session, bad)
	schema, err := o.AnswerSchema()
	if err == nil {
		_, err = structout.Compile(schema)
	}
	if err != nil {
		bad("output.surface: the schema of the spec does not pass the HOST's limits: %v", err)
	}
}

// validateSession holds each session value against the parameter's own declaration, with EII's check: a value is one that would be accepted as the
// parameter's default.
func validateSession(spec binding.Spec, session map[string]any, bad func(format string, a ...any)) {
	params := make([]string, 0, len(session))
	for p := range session {
		params = append(params, p)
	}
	sort.Strings(params)
	for _, p := range params {
		declared, holds := false, session[p] != nil
		for name, src := range spec.Sources {
			decl, ok := src.Params[p]
			if !ok {
				continue
			}
			declared, decl.Default = true, session[p]
			probe := spec
			probe.Sources = map[string]binding.Source{}
			for n, other := range spec.Sources {
				probe.Sources[n] = other
			}
			changed := binding.Source{Shape: src.Shape, Params: map[string]binding.Param{}}
			for n, d := range src.Params {
				changed.Params[n] = d
			}
			changed.Params[p] = decl
			probe.Sources[name] = changed
			if _, err := binding.New(probe, noFetch); err != nil {
				holds = false
			}
		}
		switch {
		case !declared:
			bad("output.surface.session.%s: no source of the spec declares it", p)
		case !holds:
			bad("output.surface.session.%s does not satisfy the parameter's declaration", p)
		}
	}
}
