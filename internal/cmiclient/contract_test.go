package cmiclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// contractNode is the part of a JSON Schema the pin looks at.
type contractNode struct {
	Required   []string                `json:"required"`
	Properties map[string]contractNode `json:"properties"`
	Items      *contractNode           `json:"items"`
	Enum       []string                `json:"enum"`
}

// readsWhatIsPromised says which fields of a type the HOST decodes into are not in the contract, or are not required there and not named as optional, in
// the type and in every object inside it.
func readsWhatIsPromised(path string, rt reflect.Type, node contractNode, optional map[string]bool) []string {
	var problems []string
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		at := path + "." + name
		prop, ok := node.Properties[name]
		switch {
		case !ok:
			problems = append(problems, "the HOST reads "+at+", which idp.telos.cmi does not define")
			continue
		case !slices.Contains(node.Required, name) && !optional[at]:
			problems = append(problems, "the HOST relies on "+at+", which idp.telos.cmi does not require")
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice {
			if ft.Kind() == reflect.Slice && prop.Items != nil {
				prop = *prop.Items
			}
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}) {
			problems = append(problems, readsWhatIsPromised(at, ft, prop, optional)...)
		}
	}
	return problems
}

// The check of the pin itself: a field that is not there, one that is not required, and both inside a list.
func TestTheContractCheckLooksInsideTheObjects(t *testing.T) {
	type inner struct {
		Gone  string `json:"gone"`
		Maybe string `json:"maybe"`
		Sure  string `json:"sure"`
	}
	type outer struct {
		List []inner `json:"list"`
		One  *inner  `json:"one"`
	}
	in := contractNode{Required: []string{"sure"}, Properties: map[string]contractNode{"maybe": {}, "sure": {}}}
	node := contractNode{Required: []string{"list", "one"}, Properties: map[string]contractNode{"list": {Items: &in}, "one": in}}
	got := strings.Join(readsWhatIsPromised("X", reflect.TypeOf(outer{}), node, map[string]bool{"X.one.maybe": true}), "; ")
	want := "the HOST reads X.list.gone, which idp.telos.cmi does not define; the HOST relies on X.list.maybe, which idp.telos.cmi does not require; the HOST reads X.one.gone, which idp.telos.cmi does not define"
	if got != want {
		t.Errorf("%s", got)
	}
}

// TestCMIContractPin is the consumer side of idp.telos.cmi (idp-telos-go ADR-0001 T3): the copy in
// tests/contracts/idp.telos.cmi/<version> is byte-identical to the registered one (tools/platform.py
// matrix), every field the HOST reads exists in the contract, the ones it relies on are required,
// and the published examples decode into the HOST's types.
func TestCMIContractPin(t *testing.T) {
	dir := "../../tests/contracts/idp.telos.cmi/1.9.0/"
	var schema struct {
		Defs map[string]contractNode `json:"$defs"`
	}
	raw, err := os.ReadFile(dir + "schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	// read when present: every other field the HOST reads must be one the contract requires, at any depth
	optional := map[string]bool{"ContextItem.title": true, "ContextItem.validUntil": true, "ContextItem.match": true, "ContextItem.locator": true, "ContextItem.hits": true, "ContextItem.hitCount": true,
		"ContextItem.locator.headings": true, "ContextItem.locator.page": true, "ContextItem.locator.slide": true, "ContextItem.locator.sheet": true, "ContextItem.locator.range": true, "ContextItem.locator.table": true}
	for def, v := range map[string]any{"ContextItem": Item{}, "Verification": Verification{}, "HostRedaction": redaction{}} {
		for _, problem := range readsWhatIsPromised(def, reflect.TypeOf(v), schema.Defs[def], optional) {
			t.Error(problem)
		}
	}
	if !slices.Contains(schema.Defs["ContextItem"].Properties["match"].Enum, "exact") {
		t.Error("find's match value exact is not in the contract")
	}
	// Redact takes these results for done and every other for a failure to repeat: they are all the contract has
	hr := schema.Defs["HostRedaction"].Properties
	for list, want := range map[string]string{"packages": "redacted not_found", "runRefs": "erased none"} {
		if items := hr[list].Items; items == nil || strings.Join(items.Properties["status"].Enum, " ") != want {
			t.Errorf("the results of HostRedaction.%s are not %q", list, want)
		}
	}
	var examples struct {
		Examples []struct {
			Definition string          `json:"definition"`
			Value      json.RawMessage `json:"value"`
		} `json:"examples"`
	}
	raw, err = os.ReadFile(dir + "examples.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &examples); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, x := range examples.Examples {
		switch x.Definition {
		case "ContextPackage":
			var p struct {
				Items []Item `json:"items"`
			}
			if err := json.Unmarshal(x.Value, &p); err != nil || len(p.Items) == 0 || p.Items[0].ID == "" || p.Items[0].ObservedAt.IsZero() {
				t.Errorf("a published ContextPackage does not decode into the HOST's items: %v", err)
			}
		case "Verification":
			var v Verification
			if err := json.Unmarshal(x.Value, &v); err != nil || v.PackageID == "" {
				t.Errorf("a published Verification does not decode: %+v %v", v, err)
			}
		case "HostRedaction":
			var out redaction
			var ids struct {
				Packages []struct {
					ID string `json:"id"`
				} `json:"packages"`
				RunRefs []struct {
					Ref string `json:"ref"`
				} `json:"runRefs"`
			}
			if err := json.Unmarshal(x.Value, &out); err != nil || json.Unmarshal(x.Value, &ids) != nil || out.Tenant == "" {
				t.Errorf("a published HostRedaction does not decode: %+v %v", out, err)
				break
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(x.Value) }))
			var packages, refs []string
			for _, p := range ids.Packages {
				packages = append(packages, p.ID)
			}
			for _, r := range ids.RunRefs {
				refs = append(refs, r.Ref)
			}
			if err := (&Client{Endpoint: srv.URL, HTTP: srv.Client()}).Redact(context.Background(), "k", out.Tenant, "", packages, refs); err != nil {
				t.Errorf("a published HostRedaction is not taken for done: %v", err)
			}
			srv.Close()
		default:
			continue
		}
		seen[x.Definition]++
	}
	if seen["ContextPackage"] == 0 || seen["Verification"] == 0 || seen["HostRedaction"] == 0 {
		t.Fatalf("examples missing: %v", seen)
	}
}
