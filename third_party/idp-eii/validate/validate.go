package validate

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/idp-xyz/idp-eii/a2ui"
	"github.com/idp-xyz/idp-eii/catalog"
	"regexp"
	"unicode/utf8"
)

// Letters, digits and underscore only: the official A2UI v1.0 processor requires component ids to be
// UAX #31 identifiers, so a hyphen would be accepted here and rejected there (ADR-0001 D10).
var idRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

func Validate(raw []byte) ([]a2ui.Object, error) {
	if err := strictJSON(raw); err != nil {
		return nil, err
	}
	var nodes []a2ui.Object
	if err := json.Unmarshal(raw, &nodes); err != nil || len(nodes) < 1 || len(nodes) > 64 {
		return nil, errors.New("component list must have 1..64 nodes")
	}
	index := map[string]a2ui.Object{}
	refs := map[string][]string{}
	parents := map[string]int{}
	for _, n := range nodes {
		id, ok := n["id"].(string)
		kind, k := n["component"].(string)
		props, known := catalog.Rules.Components[kind]
		if !ok || !idRE.MatchString(id) || !k || !known || index[id] != nil || len(n) != len(props)+2 {
			return nil, errors.New("invalid node identity, type or property set")
		}
		index[id] = n
		for name, rule := range props {
			v, exists := n[name]
			if !exists {
				return nil, fmt.Errorf("missing %s", name)
			}
			switch rule {
			case "ids":
				a, ok := v.([]any)
				if !ok || len(a) < 1 || len(a) > 12 {
					return nil, errors.New("invalid children")
				}
				for _, x := range a {
					s, ok := x.(string)
					if !ok || !idRE.MatchString(s) {
						return nil, errors.New("invalid child id")
					}
					refs[id] = append(refs[id], s)
					parents[s]++
				}
			case "text":
				s, ok := v.(string)
				if !ok || len(s) < 1 || utf8.RuneCountInString(s) > 480 { // code points, as the schema's maxLength counts
					return nil, errors.New("invalid text")
				}
			case "filter":
				if v != "all" && v != "loss" {
					return nil, errors.New("invalid filter")
				}
			case "chartMetric":
				if v != "revenue" && v != "cost" && v != "profit" {
					return nil, errors.New("invalid chart metric")
				}
			case "reviewAction":
				if v != "previewReview" {
					return nil, errors.New("unknown review action")
				}
			case "previewAction":
				if v != "previewTarget" {
					return nil, errors.New("unknown action")
				}
			default:
				b, ok := v.(map[string]any)
				if !ok || len(b) != 1 {
					return nil, errors.New("invalid binding")
				}
				p, ok := b["@path"].(string)
				if !ok || catalog.Rules.Paths[p] != rule {
					return nil, errors.New("forbidden or incompatible binding")
				}
			}
		}
	}
	if index["root"] == nil || parents["root"] != 0 {
		return nil, errors.New("invalid root")
	}
	for id := range index {
		if id != "root" && parents[id] != 1 {
			return nil, errors.New("each child must have exactly one parent")
		}
	}
	seen := map[string]bool{}
	var visit func(string, int) error
	visit = func(id string, depth int) error {
		if index[id] == nil || seen[id] || depth > 10 {
			return errors.New("missing child, cycle or depth limit")
		}
		seen[id] = true
		for _, c := range refs[id] {
			if e := visit(c, depth+1); e != nil {
				return e
			}
		}
		return nil
	}
	if err := visit("root", 1); err != nil {
		return nil, err
	}
	if len(seen) != len(nodes) {
		return nil, errors.New("unreachable nodes")
	}
	return nodes, nil
}
