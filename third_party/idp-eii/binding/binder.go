package binding

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"unicode"
	"unicode/utf8"

	"github.com/idp-xyz/idp-eii/a2ui"
	"github.com/idp-xyz/idp-eii/catalog"
)

// Binder fills the data model of a validated graph. It is safe for concurrent use if its Fetcher is.
type Binder struct {
	spec   Spec
	fetch  Fetcher
	schema []byte // SchemaFor(spec)
}

// New checks spec against the catalog and returns a Binder. The Spec is copied at call time as far as its maps go: a
// later change by the caller does not reach the Binder.
func New(spec Spec, f Fetcher) (*Binder, error) {
	if f == nil {
		return nil, failf(ErrInvalidSpec, "", "", "", "no fetcher")
	}
	if err := spec.validate(); err != nil {
		return nil, err
	}
	b := &Binder{spec: spec, fetch: f}
	b.spec.Sources = map[string]Source{}
	for k, v := range spec.Sources {
		b.spec.Sources[k] = v
	}
	b.spec.Bindings = map[string]Binding{}
	for k, v := range spec.Bindings {
		b.spec.Bindings[k] = v
	}
	b.spec.Alternatives = map[string][]Binding{}
	for k, v := range spec.Alternatives {
		b.spec.Alternatives[k] = append([]Binding(nil), v...)
	}
	b.spec.Inputs = map[string]string{}
	for k, v := range spec.Inputs {
		b.spec.Inputs[k] = v
	}
	schema, err := catalog.SchemaFor(b.spec.DataSpec())
	if err != nil {
		return nil, failf(ErrInvalidSpec, "", "", "", "no schema for the spec: %v", err)
	}
	b.schema = schema
	return b, nil
}

// SnapshotCurrency is the currency the surface snapshot must name for this Binder's data models (the currency argument
// of agui.SurfaceSnapshot): the Spec's Currency when money is bare integers, "" when Spec.MoneyObject is set and every
// value carries its own.
func (b *Binder) SnapshotCurrency() string {
	if b.spec.MoneyObject {
		return ""
	}
	return b.spec.Currency
}

// Request carries what HOST knows besides the graph: the values it pins, the member's values and the model's data
// requests.
type Request struct {
	// Params are the values HOST pins, by source name: the release's session values, for example the legal entity. They
	// never come from the model or the member, nobody else can override them, and they may set every declared parameter,
	// including the session-only ones. A parameter without an entry gets the member's value, then the model's, then the
	// default.
	Params map[string]map[string]any
	// Set are the values the member set with controls of the surface, by data-model path (a key of Spec.Inputs), for
	// example {"/targetPct": 30}. A value applies to the source the path is read from in this graph. The Go types accepted
	// are, for an integer: int, int64, a float64 with an integral value, and a json.Number written as an integer (not
	// "30.0" or "3e1"); for a boolean: bool; for an enumeration: string. A nil value means "not set" and is ignored,
	// whatever its path. Everything else that does not fit is refused with ErrBadParameter before any fetch: a path that
	// is not an input or that the graph does not show, a parameter that Params pins, a value outside the declaration.
	Set map[string]any
	// Model are the data requests of the model, as validate.ParseGraphWith returned them (nil when the model was not
	// given the Spec's schema). Bind checks every one against the Spec before any fetch.
	Model []DataRequest
}

// Where a parameter's value came from (SourceReport.Origins).
const (
	OriginSession = "session" // pinned by HOST (Request.Params)
	OriginMember  = "member"  // set by the member (Request.Set)
	OriginModel   = "model"   // the model's data request
	OriginDefault = "default" // the Spec's default
)

// Result is what a Bind produced. DataModel goes to agui.SurfaceSnapshot (updateDataModel) and nowhere else: see the
// package doc.
type Result struct {
	DataModel a2ui.Object
	Report    Report
}

// Report says what was bound, with no data value and no value of the member in it.
type Report struct {
	Requests []RequestReport // the model's data requests, in the order given
	Sources  []SourceReport  // fetched sources, by name
	Paths    []PathReport    // bound paths, by path
	Bytes    int             // JSON bytes of the data model
}

// SourceReport is one Fetcher call.
type SourceReport struct {
	Name    string
	Params  map[string]any    // the checked parameters, defaults applied, without those the member set
	Origins map[string]string // for each parameter passed: OriginSession, OriginMember, OriginModel or OriginDefault
	Request string            // the id of the model's request that picked this source, or ""
	Rows    int               // rows the source returned
}

// RequestReport is one accepted data request of the model.
type RequestReport struct {
	ID     string
	Source string
	Bind   []string
}

// PathReport is one bound path.
type PathReport struct {
	Path    string
	Source  string
	Request string // the id of the model's request that picked the source, or ""
	Field   string // the source field, or "" for a rows path
	Kind    string // money, percent, target or rows
	Rows    int    // rows bound, for a rows path
}

// Check does every check of Bind that does not depend on fetched data, and fetches nothing: the graph's declarations
// against the Spec, the model's data requests, the member's values, the parameters of every source Bind would fetch (required ones present;
// type, range, enum, pattern; session-only; precedence) and that the source of an equation's result serves its operands.
// Bind starts with the same code, so Check fails exactly when Bind would fail without calling the Fetcher, with the same
// kind of *Error; after a Check that passed, Bind can only fail for reasons that come from the data (the fetch, a
// missing field, a bad value, a limit on rows or bytes, an equation over values).
//
// HOST calls it to judge a model's answer before any data is fetched (see surface.Renderer.Check).
func (b *Binder) Check(nodes []a2ui.Object, req Request) error {
	_, err := b.prepare(nodes, req)
	return err
}

// plan is what Bind knows before the first fetch.
type plan struct {
	paths  map[string]bool
	picked picks
	order  []string           // paths, sorted
	chosen map[string]Binding // by path: the binding of the source it is read from
	names  []string           // the sources to fetch, sorted
	params map[string]map[string]any
	origin map[string]map[string]string
}

// prepare is the part of Bind that needs no data. Every check that can be made without data belongs here.
func (b *Binder) prepare(nodes []a2ui.Object, req Request) (*plan, error) {
	paths, err := declared(nodes)
	if err != nil {
		return nil, err
	}
	for p := range paths {
		if _, ok := b.spec.Bindings[p]; !ok {
			return nil, fail(ErrUndeclaredPath, "", p, "", "")
		}
	}
	for name := range req.Params {
		if _, ok := b.spec.Sources[name]; !ok {
			return nil, fail(ErrUnknownSource, name, "", "", "parameters for an undeclared source")
		}
	}
	picked, err := b.checkRequests(req.Model, paths)
	if err != nil {
		return nil, err
	}
	pl := &plan{paths: paths, picked: picked, chosen: map[string]Binding{}, params: map[string]map[string]any{}, origin: map[string]map[string]string{}}
	// the source of each path: the one a data request picked, else the Spec's default
	bySource := map[string]bool{}
	for p := range paths {
		src := b.spec.Bindings[p].Source
		if r, ok := picked.byPath[p]; ok {
			src = r.Source
		}
		bd, _ := b.spec.bindingFor(p, src)
		pl.chosen[p] = bd
		pl.order = append(pl.order, p)
		bySource[src] = true
	}
	sort.Strings(pl.order)
	pl.names = sortedKeys(bySource)
	member, err := b.checkSet(req, pl.chosen)
	if err != nil {
		return nil, err
	}
	for _, name := range pl.names {
		params, origins, err := mergeParams(name, b.spec.Sources[name], picked.bySource[name].Params, member[name], req.Params[name])
		if err != nil {
			return nil, err
		}
		pl.params[name], pl.origin[name] = params, origins
	}
	// the source of an equation's result must serve all three of its paths
	for _, e := range b.spec.Equations {
		if !paths[e.Result] {
			continue
		}
		src := pl.chosen[e.Result].Source
		for _, p := range []string{e.Result, e.Plus, e.Minus} {
			if _, ok := b.spec.bindingFor(p, src); !ok {
				return nil, fail(ErrBadRequest, src, p, "", "the chosen source does not serve an operand of an equation")
			}
		}
	}
	return pl, nil
}

// Bind reads the binding declarations of nodes, fetches what they need and returns the data model.
//
// nodes must be the output of validate.Validate. Bind defends itself anyway: it accepts only {"@path": p} as a
// declaration, with a p that is a catalog path of the property's type and that the Spec binds.
//
// Everything that needs no data is checked first, before any fetch (see Check); a bad data request refuses the whole
// graph (see checkRequests). A request picks the source of the paths it binds and sets parameters of that source.
//
// Precedence of a parameter's value, for each source: what HOST pins (req.Params) wins over what the member set
// (req.Set), which wins over the model's request, which wins over the Spec's default. A member's value for a pinned
// parameter is refused rather than ignored, and so is a model's for a session-only one, which can only be pinned or
// default. The origin of each value is in Report.Sources[].Origins.
func (b *Binder) Bind(ctx context.Context, nodes []a2ui.Object, req Request) (*Result, error) {
	pl, err := b.prepare(nodes, req)
	if err != nil {
		return nil, err
	}
	paths, picked, chosen, order := pl.paths, pl.picked, pl.chosen, pl.order
	res := &Result{DataModel: a2ui.Object{}}
	rows := map[string][]Row{}
	for _, r := range req.Model {
		res.Report.Requests = append(res.Report.Requests, RequestReport{ID: r.ID, Source: r.Source, Bind: append([]string(nil), r.Bind...)})
	}
	for _, name := range pl.names {
		src := b.spec.Sources[name]
		params, origins := pl.params[name], pl.origin[name]
		got, err := b.fetch.Fetch(ctx, name, cloneParams(params))
		if err != nil {
			e := fail(ErrFetchFailed, name, "", "", "")
			e.Cause = err
			return nil, e
		}
		if len(got) > b.spec.maxRows() {
			return nil, failf(ErrLimitExceeded, name, "", "", "rows")
		}
		if src.Shape == ShapeObject && len(got) != 1 {
			return nil, failf(ErrBadValue, name, "", "", "an object source must return exactly one row")
		}
		rows[name] = got
		res.Report.Sources = append(res.Report.Sources, SourceReport{Name: name, Params: reportParams(params, origins), Origins: origins, Request: picked.bySource[name].ID, Rows: len(got)})
	}
	for _, p := range order {
		bd := chosen[p]
		kind := kindOfRule[catalog.Rules.Paths[p]]
		key := p[1:]
		pr := PathReport{Path: p, Source: bd.Source, Field: bd.Field, Kind: kind, Request: picked.bySource[bd.Source].ID}
		if kind == "rows" {
			in, err := b.rowsOf(p, bd, rows[bd.Source])
			if err != nil {
				return nil, err
			}
			out, err := b.bindRows(p, bd, in)
			if err != nil {
				return nil, err
			}
			res.DataModel[key] = out
			pr.Rows = len(out)
		} else {
			v, err := b.bindScalar(p, bd, kind, rows[bd.Source][0])
			if err != nil {
				return nil, err
			}
			res.DataModel[key] = v
		}
		res.Report.Paths = append(res.Report.Paths, pr)
	}
	// an equation is checked on the source's own fields whenever its result is shown, whether or not its operands are
	for _, e := range b.spec.Equations {
		if !paths[e.Result] {
			continue
		}
		var v [3]int64
		src := chosen[e.Result].Source
		for i, p := range []string{e.Result, e.Plus, e.Minus} {
			bd, _ := b.spec.bindingFor(p, src) // prepare checked that it exists
			n, ok := toInt(rows[src][0][bd.Field])
			if !ok {
				return nil, fail(ErrFieldMissing, bd.Source, p, bd.Field, "operand of an equation")
			}
			v[i] = n
		}
		if v[0] != v[1]-v[2] {
			return nil, failf(ErrInvariant, chosen[e.Result].Source, e.Result, "", "equation over %s and %s", e.Plus, e.Minus)
		}
	}
	raw, err := json.Marshal(res.DataModel)
	if err != nil {
		return nil, failf(ErrBadValue, "", "", "", "data model is not JSON")
	}
	if len(raw) > b.spec.maxBytes() {
		return nil, failf(ErrLimitExceeded, "", "", "", "bytes")
	}
	res.Report.Bytes = len(raw)
	return res, nil
}

// declared returns the set of binding paths the graph uses, or an error for any declaration that is not exactly
// {"@path": <catalog path of the property's type>}.
func declared(nodes []a2ui.Object) (map[string]bool, error) {
	out := map[string]bool{}
	for _, n := range nodes {
		kind, _ := n["component"].(string)
		props, ok := catalog.Rules.Components[kind]
		if !ok || len(n) != len(props)+2 {
			return nil, fail(ErrInvalidGraph, "", "", "", "unknown component or property set")
		}
		for name, rule := range props {
			if kindOfRule[rule] == "" {
				continue
			}
			d, ok := n[name].(map[string]any)
			if !ok || len(d) != 1 {
				return nil, failf(ErrInvalidGraph, "", "", name, "a binding is exactly {\"@path\": ...}")
			}
			p, ok := d["@path"].(string)
			if !ok {
				return nil, failf(ErrInvalidGraph, "", "", name, "a binding is exactly {\"@path\": ...}")
			}
			if catalog.Rules.Paths[p] != rule {
				return nil, failf(ErrInvalidGraph, "", "", name, "path is not a catalog path of this type")
			}
			out[p] = true
		}
	}
	return out, nil
}

// reportParams is params without the values the member set: a Report names them in Origins only.
func reportParams(params map[string]any, origins map[string]string) map[string]any {
	out := cloneParams(params)
	for name, origin := range origins {
		if origin == OriginMember {
			delete(out, name)
		}
	}
	return out
}

func cloneParams(p map[string]any) map[string]any {
	out := make(map[string]any, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

// checkParams applies the declaration of a source to the given parameters and returns the canonical set.
func checkParams(source string, src Source, given map[string]any) (map[string]any, error) {
	for name := range given {
		if _, ok := src.Params[name]; !ok {
			return nil, fail(ErrBadParameter, source, "", name, "not declared")
		}
	}
	out := map[string]any{}
	for name, decl := range src.Params {
		v, ok := given[name]
		if !ok {
			if decl.Default != nil {
				v, ok = decl.Default, true
			} else if decl.Required {
				return nil, fail(ErrBadParameter, source, "", name, "required")
			}
		}
		if !ok {
			continue
		}
		c, err := decl.check(v)
		if err != nil {
			return nil, fail(ErrBadParameter, source, "", name, err.Error())
		}
		out[name] = c
	}
	return out, nil
}

// check validates one value against the declaration and returns it in canonical form (int64, string, bool).
func (p Param) check(v any) (any, error) {
	switch p.Type {
	case ParamInt:
		n, ok := toInt(v)
		if !ok || (p.Min != nil && n < *p.Min) || (p.Max != nil && n > *p.Max) {
			return nil, fmt.Errorf("not an integer in range")
		}
		return n, nil
	case ParamBool:
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("not a bool")
		}
		return b, nil
	default:
		s, ok := v.(string)
		max := p.MaxLen
		if max == 0 {
			max = defaultStringLen
		}
		if !ok || len(s) > max || !utf8.ValidString(s) || hasControl(s) {
			return nil, fmt.Errorf("not a plain string")
		}
		if len(p.Enum) > 0 {
			for _, e := range p.Enum {
				if s == e {
					return s, nil
				}
			}
			return nil, fmt.Errorf("not in the enumeration")
		}
		if !regexp.MustCompile("^(?:" + p.Pattern + ")$").MatchString(s) {
			return nil, fmt.Errorf("does not match the pattern")
		}
		return s, nil
	}
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return true
		}
	}
	return false
}

func toInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return safe(int64(x))
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return safe(x)
	case uint8:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint:
		return safe64u(uint64(x))
	case uint64:
		return safe64u(x)
	case float64:
		return floatInt(x)
	case float32:
		return floatInt(float64(x))
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return safe(n)
		}
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		return floatInt(f)
	}
	return 0, false
}

func safe(n int64) (int64, bool) {
	if n == math.MinInt64 || abs64(n) > MaxSafe {
		return 0, false
	}
	return n, true
}
func safe64u(n uint64) (int64, bool) {
	if n > uint64(MaxSafe) {
		return 0, false
	}
	return int64(n), true
}

func floatInt(f float64) (int64, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || math.Abs(f) > float64(MaxSafe) {
		return 0, false
	}
	return int64(f), true
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		return float64(x), !math.IsNaN(float64(x)) && !math.IsInf(float64(x), 0)
	case json.Number:
		f, err := x.Float64()
		return f, err == nil && !math.IsInf(f, 0)
	}
	n, ok := toInt(v)
	return float64(n), ok
}

// rowsOf is the rows of a rows path: the rows of a rows source, or the array in a field of the one row of an object
// source (one fetch gives the totals and the rows from the same snapshot).
func (b *Binder) rowsOf(path string, bd Binding, fetched []Row) ([]Row, error) {
	if b.spec.Sources[bd.Source].Shape == ShapeRows {
		return fetched, nil
	}
	raw, ok := fetched[0][bd.Field]
	if !ok || raw == nil {
		return nil, fail(ErrFieldMissing, bd.Source, path, bd.Field, "")
	}
	var out []Row
	switch x := raw.(type) {
	case []Row:
		out = x
	case []any:
		for _, e := range x {
			r, ok := e.(map[string]any)
			if !ok {
				return nil, fail(ErrBadValue, bd.Source, path, bd.Field, "rows must be objects")
			}
			out = append(out, r)
		}
	default:
		return nil, fail(ErrBadValue, bd.Source, path, bd.Field, "not an array of objects")
	}
	if len(out) > b.spec.maxRows() {
		return nil, fail(ErrLimitExceeded, bd.Source, path, bd.Field, "rows")
	}
	return out, nil
}

func (b *Binder) money(minor int64) any {
	if b.spec.MoneyObject {
		return a2ui.Object{"currency": b.spec.Currency, "minor": minor}
	}
	return minor
}

func (b *Binder) bindScalar(path string, bd Binding, kind string, row Row) (any, error) {
	raw, ok := row[bd.Field]
	if !ok || raw == nil {
		return nil, fail(ErrFieldMissing, bd.Source, path, bd.Field, "")
	}
	switch kind {
	case "money":
		n, ok := toInt(raw)
		if !ok {
			return nil, fail(ErrBadValue, bd.Source, path, bd.Field, "money is an integer in minor units")
		}
		if bd.CurrencyField != "" {
			c, ok := row[bd.CurrencyField]
			if !ok {
				return nil, fail(ErrFieldMissing, bd.Source, path, bd.CurrencyField, "")
			}
			if c != b.spec.Currency {
				return nil, fail(ErrBadValue, bd.Source, path, bd.CurrencyField, "currency differs from the spec's")
			}
		}
		return b.money(n), nil
	case "percent":
		f, ok := toFloat(raw)
		if !ok || math.Abs(f) > maxPercent {
			return nil, fail(ErrBadValue, bd.Source, path, bd.Field, "percent out of range")
		}
		return f, nil
	default: // target
		n, ok := toInt(raw)
		if !ok || n < targetMin || n > targetMax {
			return nil, fail(ErrBadValue, bd.Source, path, bd.Field, "target out of range")
		}
		return n, nil
	}
}

func (b *Binder) bindRows(path string, bd Binding, in []Row) ([]any, error) {
	cols := sortedKeys(bd.Columns)
	out := make([]any, 0, len(in))
	seen := map[string]bool{}
	for _, r := range in {
		row := a2ui.Object{}
		minors := map[string]int64{}
		for _, name := range cols {
			c := bd.Columns[name]
			f := c.field(name)
			raw, ok := r[f]
			if !ok || raw == nil {
				return nil, fail(ErrFieldMissing, bd.Source, path, f, "column "+name)
			}
			switch c.Kind {
			case ColString:
				s, ok := raw.(string)
				max := c.MaxLen
				if max == 0 {
					max = defaultStringLen
				}
				if !ok || s == "" || len(s) > max || !utf8.ValidString(s) || hasControl(s) {
					return nil, fail(ErrBadValue, bd.Source, path, f, "column "+name+" is not a plain string")
				}
				if bd.Unique == name {
					if seen[s] {
						return nil, fail(ErrBadValue, bd.Source, path, f, "column "+name+" repeats")
					}
					seen[s] = true
				}
				row[name] = s
			case ColInt:
				n, ok := toInt(raw)
				if !ok {
					return nil, fail(ErrBadValue, bd.Source, path, f, "column "+name+" is not an integer")
				}
				row[name] = n
			default: // money
				n, ok := toInt(raw)
				if !ok {
					return nil, fail(ErrBadValue, bd.Source, path, f, "column "+name+" is not integer minor units")
				}
				if c.CurrencyField != "" {
					cur, ok := r[c.CurrencyField]
					if !ok {
						return nil, fail(ErrFieldMissing, bd.Source, path, c.CurrencyField, "currency of column "+name)
					}
					if cur != b.spec.Currency {
						return nil, fail(ErrBadValue, bd.Source, path, c.CurrencyField, "currency differs from the spec's")
					}
				}
				row[name] = b.money(n)
				minors[name] = n
			}
		}
		for _, e := range bd.RowEquations {
			if minors[e.Result] != minors[e.Plus]-minors[e.Minus] {
				return nil, failf(ErrInvariant, bd.Source, path, e.Result, "row equation over %s and %s", e.Plus, e.Minus)
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// picks is what checkRequests found: the requests by the source they picked and by each path they bind.
type picks struct {
	bySource map[string]DataRequest
	byPath   map[string]DataRequest
}

var idPattern = namePattern

// safeName makes a model-supplied name fit for an error text: names that do not look like names are not repeated.
func safeName(s string) string {
	if namePattern.MatchString(s) {
		return s
	}
	return "?"
}

// checkRequests validates the model's data requests against the Spec, before any fetch. A request is accepted only if
// its id is a name and unique, it names a source of the Spec, it sets only declared, model-settable parameters
// (types, ranges, enums and patterns are checked by mergeParams), it binds at least one path that the graph shows and
// that the source can serve, no path is bound twice, and there is at most one request per source and at most
// MaxDataRequests in all. Error texts never repeat a string the model wrote, only names that match the name pattern.
func (b *Binder) checkRequests(reqs []DataRequest, shown map[string]bool) (picks, error) {
	out := picks{bySource: map[string]DataRequest{}, byPath: map[string]DataRequest{}}
	if len(reqs) > MaxDataRequests {
		return out, fail(ErrBadRequest, "", "", "", "too many data requests")
	}
	ids := map[string]bool{}
	for i, r := range reqs {
		if !idPattern.MatchString(r.ID) || ids[r.ID] {
			return out, failf(ErrBadRequest, "", "", "", "request %d: the id is not a unique name", i+1)
		}
		ids[r.ID] = true
		src, ok := b.spec.Sources[r.Source]
		if !ok {
			return out, fail(ErrUnknownSource, "", "", "request "+r.ID, "the request names a source the spec does not declare")
		}
		if _, dup := out.bySource[r.Source]; dup {
			return out, fail(ErrBadRequest, r.Source, "", "request "+r.ID, "a second request for one source")
		}
		for name, v := range r.Params {
			decl, ok := src.Params[name]
			switch {
			case !ok:
				return out, fail(ErrBadParameter, r.Source, "", "request "+r.ID+" parameter "+safeName(name), "not declared")
			case decl.SessionOnly:
				return out, fail(ErrBadParameter, r.Source, "", name, "session-only: the model cannot set it")
			case v != nil:
				if _, err := decl.check(v); err != nil {
					return out, fail(ErrBadParameter, r.Source, "", name, err.Error())
				}
			}
		}
		if len(r.Bind) == 0 {
			return out, fail(ErrBadRequest, r.Source, "", "request "+r.ID, "binds no path")
		}
		for _, p := range r.Bind {
			if !shown[p] {
				return out, fail(ErrBadRequest, r.Source, "", "request "+r.ID, "binds a path the graph does not show")
			}
			if _, ok := b.spec.bindingFor(p, r.Source); !ok {
				return out, fail(ErrBadRequest, r.Source, p, "request "+r.ID, "the source cannot serve the path")
			}
			if _, dup := out.byPath[p]; dup {
				return out, fail(ErrBadRequest, r.Source, p, "request "+r.ID, "a path bound by two requests")
			}
			out.byPath[p] = r
		}
		out.bySource[r.Source] = r
	}
	return out, nil
}

// mergeParams applies the precedence rule: pinned over member over model over default. It returns the canonical
// parameters and where each value came from. A null (nil) value of the model means "not set"; member is from checkSet.
func mergeParams(source string, src Source, model, member, pinned map[string]any) (map[string]any, map[string]string, error) {
	merged := map[string]any{}
	origins := map[string]string{}
	for name, v := range model {
		if v != nil {
			merged[name], origins[name] = v, OriginModel
		}
	}
	for name, v := range member {
		merged[name], origins[name] = v, OriginMember
	}
	for name, v := range pinned {
		merged[name], origins[name] = v, OriginSession
	}
	params, err := checkParams(source, src, merged)
	if err != nil {
		return nil, nil, err
	}
	for name := range params {
		if _, ok := origins[name]; !ok {
			origins[name] = OriginDefault
		}
	}
	return params, origins, nil
}
