package harness

// A surface answer is validated by EII's check, not by the HOST's generic validator (ADR-0001 D311): a legal graph is never refused for what it costs
// to validate, and the generated schema is still enforced.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/idp-xyz/idp-eii/validate"

	"idp-host/internal/run"
	"idp-host/internal/structout"
)

// The limits of a graph in EII's copy (third_party/idp-eii/validate): validate.MaxGraphBytes is exported, these are written in validate.go. The table
// below shows each is the limit: one more is refused.
const (
	graphNodes    = 64
	graphDepth    = 10
	graphChildren = 12
	graphText     = 480 // code points
)

// cardGraph is an answer of nodes components whose chain of cards reaches depth: the root and depth-2 cards under it, each holding the next and leaves.
// The first leaf is the table of shipments, the others are texts. titles and texts are the strings, "x" each.
func cardGraph(nodes, depth int) []map[string]any {
	cards := depth - 1
	all := []map[string]any{}
	children := make([][]any, cards)
	for i := range cards - 1 {
		children[i] = []any{fmt.Sprintf("c%d", i+1)}
	}
	var leaves []map[string]any
	at := cards - 1 // the deepest card takes the first leaf, so that the depth is reached
	for i := range nodes - cards {
		for len(children[at]) >= graphChildren {
			at = (at + 1) % cards
		}
		id := fmt.Sprintf("n%d", i)
		children[at] = append(children[at], id)
		at = (at + 1) % cards
		if i == 0 {
			leaves = append(leaves, map[string]any{"id": id, "component": "ShipmentTable", "label": "x", "rows": map[string]any{"@path": "/shipments"}, "filter": "all"})
			continue
		}
		leaves = append(leaves, map[string]any{"id": id, "component": "Text", "text": "x"})
	}
	for i := range cards {
		id := fmt.Sprintf("c%d", i)
		if i == 0 {
			id = "root"
		}
		all = append(all, map[string]any{"id": id, "component": "Card", "title": "x", "children": children[i]})
	}
	return append(all, leaves...)
}

func graphAnswer(t *testing.T, nodes []map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"components": nodes, "dataRequests": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func textKey(n map[string]any) string {
	for _, k := range []string{"text", "title", "label"} {
		if _, ok := n[k]; ok {
			return k
		}
	}
	return ""
}

// largestGraph is the biggest answer the catalog allows: every node, the full depth, and texts up to their limit until the answer is 64 KiB.
func largestGraph(t *testing.T) string {
	t.Helper()
	nodes := cardGraph(graphNodes, graphDepth)
	room := validate.MaxGraphBytes - len(graphAnswer(t, nodes))
	for _, n := range nodes {
		key := textKey(n)
		add := min(graphText-1, room/len("长"))
		n[key] = n[key].(string) + strings.Repeat("长", add)
		room -= add * len("长")
	}
	for _, n := range nodes { // what is left, under three bytes, in plain letters
		key := textKey(n)
		if s := n[key].(string); utf8.RuneCountInString(s)+room <= graphText {
			n[key] = s + strings.Repeat("y", room)
			break
		}
	}
	return graphAnswer(t, nodes)
}

func TestTheLargestLegalSurfaceGraphIsAcceptedUnderTheDefaultBudget(t *testing.T) {
	if structout.Budget != 5_000_000 {
		t.Fatalf("the default budget is %d", structout.Budget)
	}
	answer := largestGraph(t)
	if len(answer) != validate.MaxGraphBytes {
		t.Fatalf("the graph is %d bytes, want %d", len(answer), validate.MaxGraphBytes)
	}
	e := newSurfaceEnv(t, []soReply{{text: answer}}, nil, nil)
	m := e.run(surfaceDef(), nil)
	if m.status != run.StatusCompleted || len(invalids(m)) != 0 || len(snapshots(m)) != 1 {
		t.Fatalf("%s %s %s %v", m.status, m.failCode, m.failMessage, invalids(m))
	}
}

// EII's check is no weaker than the schema the HOST generates: what breaks the schema, or the limits beyond it, is still output.invalid.
func TestASurfaceAnswerThatBreaksTheGeneratedSchemaIsStillRefused(t *testing.T) {
	change := func(f func(nodes []map[string]any)) string {
		nodes := cardGraph(8, 4)
		f(nodes)
		return graphAnswer(t, nodes)
	}
	last := func(nodes []map[string]any) map[string]any { return nodes[len(nodes)-1] }
	rows := map[string]string{
		"an unknown component":        change(func(n []map[string]any) { last(n)["component"] = "Script" }),
		"an unknown property":         change(func(n []map[string]any) { last(n)["style"] = "bold" }),
		"a value of the wrong type":   change(func(n []map[string]any) { last(n)["text"] = 7 }),
		"a required property missing": change(func(n []map[string]any) { delete(last(n), "text") }),
		"a text over 480 code points": change(func(n []map[string]any) { last(n)["text"] = strings.Repeat("长", graphText+1) }),
		"an empty text":               change(func(n []map[string]any) { last(n)["text"] = "" }),
		"an id off the pattern":       change(func(n []map[string]any) { n[0]["id"] = "ro-ot" }),
		"a 65th node":                 graphAnswer(t, cardGraph(graphNodes+1, graphDepth)),
		"depth 11":                    graphAnswer(t, cardGraph(20, graphDepth+1)),
		"an extra top-level key":      strings.Replace(change(func([]map[string]any) {}), `{"components":`, `{"theme":"dark","components":`, 1),
		"no dataRequests":             strings.Replace(change(func([]map[string]any) {}), `,"dataRequests":[]`, ``, 1),
		"an undeclared parameter": strings.Replace(change(func([]map[string]any) {}), `"dataRequests":[]`,
			`"dataRequests":[{"id":"q1","source":"shipment_profit","params":{"target":null,"limit":null,"order":null,"lossOnly":null,"jobId":null,"region":"x"},"bind":["/shipments"]}]`, 1),
	}
	for name, answer := range rows {
		t.Run(name, func(t *testing.T) {
			e := newSurfaceEnv(t, []soReply{{text: answer}}, []soReply{{text: answer}}, nil)
			m := e.run(surfaceDef(), nil)
			if m.status != run.StatusFailed || m.failCode != "OUTPUT_INVALID" || len(e.mcp.Calls()) != 0 || len(snapshots(m)) != 0 {
				t.Fatalf("%s %s %s, %d fetches", m.status, m.failCode, m.failMessage, len(e.mcp.Calls()))
			}
			inv := invalids(m)
			if len(inv) != 2 {
				t.Fatalf("%v", inv)
			}
			for _, v := range inv {
				if v["stage"] != "graph" && v["stage"] != "bind" {
					t.Errorf("%v", v)
				}
			}
		})
	}
	// the same graphs at the limits hold: the rows above are refused for the one thing they change
	for name, answer := range map[string]string{"the base": change(func([]map[string]any) {}), "64 nodes at depth 10": graphAnswer(t, cardGraph(graphNodes, graphDepth)),
		"480 code points": change(func(n []map[string]any) { last(n)["text"] = strings.Repeat("长", graphText) })} {
		e := newSurfaceEnv(t, []soReply{{text: answer}}, nil, nil)
		if m := e.run(surfaceDef(), nil); m.status != run.StatusCompleted {
			t.Errorf("%s: %s %s %v", name, m.status, m.failMessage, invalids(m))
		}
	}
}
