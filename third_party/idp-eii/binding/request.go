package binding

import (
	"sort"

	"github.com/idp-xyz/idp-eii/catalog"
)

// DataRequest is what the model asks for (catalog.DataRequest): a source of the Spec, the model-settable parameters of
// that source, and the catalog paths it should fill from it. See Binder.Bind for the checks and the precedence rule.
type DataRequest = catalog.DataRequest

// MaxDataRequests is the most requests one graph may carry.
const MaxDataRequests = catalog.MaxDataRequests

// DataSpec describes the Spec to the schema generator: for every source, the parameters the model may set (the
// session-only ones are left out, so the model cannot even see them) and the paths it can serve.
func (s *Spec) DataSpec() catalog.DataSpec {
	var ds catalog.DataSpec
	for _, name := range sortedKeys(s.Sources) {
		src := s.Sources[name]
		d := catalog.DataSource{Name: name}
		for _, pname := range sortedKeys(src.Params) {
			p := src.Params[pname]
			if p.SessionOnly {
				continue
			}
			dp := catalog.DataParam{Name: pname, Required: p.Required && p.Default == nil, Min: p.Min, Max: p.Max, Enum: p.Enum, Pattern: p.Pattern}
			switch p.Type {
			case ParamInt:
				dp.Type = catalog.DataInteger
			case ParamBool:
				dp.Type = catalog.DataBoolean
			default:
				dp.Type = catalog.DataString
			}
			d.Params = append(d.Params, dp)
		}
		for path, b := range s.Bindings {
			if _, ok := s.bindingFor(path, name); ok {
				_ = b
				d.Paths = append(d.Paths, path)
			}
		}
		sort.Strings(d.Paths)
		ds.Sources = append(ds.Sources, d)
	}
	return ds
}

// SchemaFor returns the JSON Schema the model is constrained with for this Spec: the component graph plus a
// "dataRequests" list that can name exactly the Spec's sources and their model-settable parameters. It is built on
// catalog.ComponentGraphSchema and stays inside the DeepSeek strict tool-call subset; see catalog.SchemaFor.
// validate.ParseGraphWith checks the model's output against it.
func SchemaFor(spec Spec) ([]byte, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	return catalog.SchemaFor(spec.DataSpec())
}

// Schema is SchemaFor of the Binder's own Spec, generated once by New.
func (b *Binder) Schema() []byte { return b.schema }
