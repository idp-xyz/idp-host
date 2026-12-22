package binding

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/idp-xyz/idp-eii/catalog"
)

const (
	// MaxSafe is the largest integer that survives a JavaScript number (ADR-0001 D8): money, counts and targets stay within it.
	MaxSafe = int64(9007199254740991)

	DefaultMaxRows  = 200
	DefaultMaxBytes = 128 << 10
	// HardMaxRows and HardMaxBytes cap what a Spec may ask for. A snapshot carries the data model and the tree in one
	// event of at most agui.MaxSnapshotBytes (256 KiB), the tree being at most 64 KiB.
	HardMaxRows  = 1000
	HardMaxBytes = 180 << 10

	// the targetBinding of the catalog: a margin target in whole percent (the slider)
	targetMin, targetMax = 0, 50
	maxPercent           = 1e6
	defaultStringLen     = 64
)

// Source shapes.
const (
	ShapeObject = "object" // exactly one row; scalar paths read its fields, a rows path may read an array in one of them
	ShapeRows   = "rows"   // any number of rows; a rows path reads its columns
)

// Parameter types.
const (
	ParamInt    = "int"
	ParamString = "string"
	ParamBool   = "bool"
)

// Column kinds.
const (
	ColString = "string"
	ColMoney  = "money"
	ColInt    = "int"
)

// Spec is the trusted configuration of the Binder: where each catalog binding path gets its value. It is written by the
// platform, never by the model, and checked against the catalog by New.
type Spec struct {
	// Currency is the ISO 4217 code of every money value this Spec binds. Unless MoneyObject is set it must be in the
	// table of catalog.MinorDigits, and the snapshot names it (ADR-0001 D30).
	Currency string
	// MoneyObject makes a money value of the data model {"currency": ..., "minor": ...} instead of the integer
	// minor units the profit-lab catalog renders (ADR-0001 D8, for the fin-loss catalog).
	MoneyObject bool
	Sources     map[string]Source
	// Bindings maps a data-model path of the catalog (catalog.json "paths") to its source and field: the source the path
	// is read from unless a data request of the model picks another one of Alternatives.
	Bindings map[string]Binding
	// Alternatives lists, by path, the other sources that can serve the path (each with its own field and columns), so
	// that a data request may choose among them. A path with no entry has only its default source. The model picks a
	// source from this declaration and from Sources and nothing else (ADR-0001 D5).
	Alternatives map[string][]Binding
	// Equations are checked over scalar money paths on the source's own fields whenever the result path is bound, even if
	// the graph does not show the operands (result = plus - minus). The three paths must come from one source.
	Equations []Equation
	// Inputs maps a data-model path to the parameter the member sets by editing the control bound to that path: the value
	// arrives in Request.Set under the path, so a client never names a source or a parameter (ADR-0001 D31). The path must
	// be bound by the Spec and be of a type a control of the catalog edits (targetBinding). The parameter must be declared,
	// identically, on every source that can serve the path, because the model picks the source; it must not be
	// SessionOnly, and it must be an integer with both Min and Max, a boolean, or a string with an Enum, so that a
	// member's value cannot carry an identifier or a data value. Its kind and range must be those the catalog type of the
	// path can show: for targetBinding, the only such type today, an integer within 0..50. Two paths that share a source must not name one parameter.
	Inputs map[string]string
	Limits Limits
}

// Limits bound what a source may return and what the data model may weigh. Zero means the default.
type Limits struct {
	MaxRows  int // rows a source may return (DefaultMaxRows, at most HardMaxRows)
	MaxBytes int // JSON bytes of the whole data model (DefaultMaxBytes, at most HardMaxBytes)
}

// Source is a named read, for example an MCP tool of CargoPai. Only the parameters it declares can be passed.
type Source struct {
	Shape  string // ShapeObject or ShapeRows
	Params map[string]Param
}

// Param declares one parameter of a source. A string parameter needs an Enum or a Pattern: free text is not a
// parameter.
//
// Who may set it: HOST (Request.Params) may pin every parameter; the member (Request.Set) may set only those that
// Spec.Inputs gives a path; the model (a data request) only those that are not SessionOnly. HOST wins over the member,
// the member over the model (see Binder.Bind).
type Param struct {
	Type string
	// Required: a value must come from somewhere (HOST, the member or the model, where each may set it) unless Default is
	// set. In the model's schema a required parameter with no default is not nullable.
	Required bool
	// SessionOnly marks a scope parameter, for example the tenant's legal entity: HOST's session sets it, the model can
	// neither set nor see it. A data request that names it is refused, and the schema of the model does not list it.
	SessionOnly bool
	Default     any    // applied when absent; must itself satisfy the declaration
	Min, Max    *int64 // int range, inclusive
	Enum        []string
	Pattern     string // full-match regular expression (Go syntax), strings only
	MaxLen      int    // strings, in bytes; default 64
}

// Binding says where one catalog path comes from.
type Binding struct {
	Source string
	// Field is the source field of a scalar path (moneyBinding, percentBinding, targetBinding); for a rows path on an
	// object source, the field that holds the array of rows (empty when the source itself returns rows).
	Field string
	// CurrencyField, if set, names the source field that carries the currency of a money path; it must equal Spec.Currency.
	CurrencyField string
	// Columns are the fields of each row of a rowsBinding path; the data-model row has exactly these keys.
	Columns map[string]Column
	// Unique names a string column whose values must not repeat.
	Unique string
	// RowEquations are checked on every row over money columns.
	RowEquations []Equation
}

// Column is one field of a row.
type Column struct {
	Field         string // the source's name for it; the column's own name when empty
	Kind          string // ColString, ColMoney or ColInt
	MaxLen        int    // strings, in bytes; default 64
	CurrencyField string // money: the row field that carries the currency
}

// Equation says Result = Plus - Minus, over paths (Spec.Equations) or column names (Binding.RowEquations).
type Equation struct{ Result, Plus, Minus string }

var (
	pathPattern     = regexp.MustCompile(`^/[A-Za-z][A-Za-z0-9]{0,63}$`)
	namePattern     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

// the type each catalog rule gives a path
var kindOfRule = map[string]string{"moneyBinding": "money", "percentBinding": "percent", "targetBinding": "target", "rowsBinding": "rows"}

func (s *Spec) maxRows() int {
	if s.Limits.MaxRows > 0 {
		return s.Limits.MaxRows
	}
	return DefaultMaxRows
}
func (s *Spec) maxBytes() int {
	if s.Limits.MaxBytes > 0 {
		return s.Limits.MaxBytes
	}
	return DefaultMaxBytes
}

// validate checks the Spec against the catalog; every problem is ErrInvalidSpec.
func (s *Spec) validate() error {
	bad := func(format string, args ...any) error {
		return failf(ErrInvalidSpec, "", "", "", format, args...)
	}
	if !currencyPattern.MatchString(s.Currency) {
		return bad("currency")
	}
	// bare integers are shown by moving the decimal point, so the digits must be known now, not guessed at display time
	// (the code has passed the pattern, so it is safe in the text)
	if _, ok := catalog.MinorDigits(s.Currency); !ok && !s.MoneyObject {
		return bad("currency %s has no known minor digits", s.Currency)
	}
	if s.Limits.MaxRows < 0 || s.Limits.MaxRows > HardMaxRows || s.Limits.MaxBytes < 0 || s.Limits.MaxBytes > HardMaxBytes {
		return bad("limits")
	}
	for name, src := range s.Sources {
		if !namePattern.MatchString(name) || (src.Shape != ShapeObject && src.Shape != ShapeRows) {
			return bad("source %q", name)
		}
		for pname, p := range src.Params {
			if err := p.validate(); err != nil || !namePattern.MatchString(pname) {
				return bad("parameter %s.%s", name, pname)
			}
		}
	}
	for path, b := range s.Bindings {
		if err := s.checkBinding(path, b); err != nil {
			return err
		}
	}
	for path, alts := range s.Alternatives {
		def, ok := s.Bindings[path]
		if !ok {
			return bad("alternatives for path %q, which has no default binding", path)
		}
		seen := map[string]bool{def.Source: true}
		for _, a := range alts {
			if seen[a.Source] {
				return bad("path %q: source %q is served twice", path, a.Source)
			}
			seen[a.Source] = true
			if err := s.checkBinding(path, a); err != nil {
				return err
			}
		}
	}
	for _, e := range s.Equations {
		for _, p := range []string{e.Result, e.Plus, e.Minus} {
			b, ok := s.Bindings[p]
			if !ok || kindOfRule[catalog.Rules.Paths[p]] != "money" || b.Source != s.Bindings[e.Result].Source {
				return bad("equation operand %q is not a bound money path", p)
			}
		}
	}
	return s.validateInputs()
}

// checkBinding checks one binding of a path (the default or an alternative) against the catalog and the Spec's sources.
func (s *Spec) checkBinding(path string, b Binding) error {
	bad := func(format string, args ...any) error {
		return failf(ErrInvalidSpec, "", "", "", format, args...)
	}
	rule, ok := catalog.Rules.Paths[path]
	kind := kindOfRule[rule]
	if !ok || kind == "" || !pathPattern.MatchString(path) {
		return bad("path %q is not a binding path of the catalog", path)
	}
	src, ok := s.Sources[b.Source]
	if !ok {
		return bad("path %q names an undeclared source", path)
	}
	switch kind {
	case "rows":
		if len(b.Columns) == 0 || (src.Shape == ShapeRows && b.Field != "") || (src.Shape == ShapeObject && !nameKey(b.Field)) {
			return bad("path %q: a rows path needs columns, and a field when its source is an object", path)
		}
		if err := b.validateColumns(); err != nil {
			return bad("path %q: %v", path, err)
		}
	default:
		if src.Shape != ShapeObject || !nameKey(b.Field) || len(b.Columns) != 0 || b.Unique != "" || len(b.RowEquations) != 0 {
			return bad("path %q: a scalar path needs an object source and a field", path)
		}
		if kind != "money" && b.CurrencyField != "" {
			return bad("path %q: currency field on a non-money path", path)
		}
		if b.CurrencyField != "" && !nameKey(b.CurrencyField) {
			return bad("path %q: currency field", path)
		}
	}
	return nil
}

// bindingFor is the binding of path read from source: the default one or an alternative.
func (s *Spec) bindingFor(path, source string) (Binding, bool) {
	if b, ok := s.Bindings[path]; ok && b.Source == source {
		return b, true
	}
	for _, a := range s.Alternatives[path] {
		if a.Source == source {
			return a, true
		}
	}
	return Binding{}, false
}

func nameKey(s string) bool { return s != "" && len(s) <= 64 && !strings.ContainsAny(s, "\x00") }

func (b Binding) validateColumns() error {
	for name, c := range b.Columns {
		if !nameKey(name) || strings.HasPrefix(name, "@") {
			return fmt.Errorf("column name")
		}
		switch c.Kind {
		case ColString, ColMoney, ColInt:
		default:
			return fmt.Errorf("column %s kind", name)
		}
		if c.MaxLen < 0 || c.MaxLen > 4096 || (c.Kind != ColString && c.MaxLen != 0) || (c.Kind != ColMoney && c.CurrencyField != "") {
			return fmt.Errorf("column %s", name)
		}
	}
	if b.Unique != "" && b.Columns[b.Unique].Kind != ColString {
		return fmt.Errorf("unique column")
	}
	for _, e := range b.RowEquations {
		for _, c := range []string{e.Result, e.Plus, e.Minus} {
			if b.Columns[c].Kind != ColMoney {
				return fmt.Errorf("equation operand %q is not a money column", c)
			}
		}
	}
	return nil
}

func (c Column) field(name string) string {
	if c.Field != "" {
		return c.Field
	}
	return name
}

func (p Param) validate() error {
	switch p.Type {
	case ParamInt:
		if len(p.Enum) != 0 || p.Pattern != "" || p.MaxLen != 0 || (p.Min != nil && p.Max != nil && *p.Min > *p.Max) {
			return fmt.Errorf("int parameter")
		}
		if (p.Min != nil && abs64(*p.Min) > MaxSafe) || (p.Max != nil && abs64(*p.Max) > MaxSafe) {
			return fmt.Errorf("int range")
		}
	case ParamString:
		if p.Min != nil || p.Max != nil || p.MaxLen < 0 || p.MaxLen > 256 || (len(p.Enum) == 0) == (p.Pattern == "") {
			return fmt.Errorf("string parameter needs exactly one of enum and pattern")
		}
		if p.Pattern != "" {
			if _, err := regexp.Compile("^(?:" + p.Pattern + ")$"); err != nil {
				return err
			}
		}
	case ParamBool:
		if p.Min != nil || p.Max != nil || len(p.Enum) != 0 || p.Pattern != "" || p.MaxLen != 0 {
			return fmt.Errorf("bool parameter")
		}
	default:
		return fmt.Errorf("parameter type")
	}
	if p.Default != nil {
		if _, err := p.check(p.Default); err != nil {
			return fmt.Errorf("default")
		}
	}
	return nil
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
