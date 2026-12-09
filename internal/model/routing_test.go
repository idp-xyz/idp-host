package model

import (
	"strings"
	"testing"
	"time"

	"idp-host/internal/agent"
)

func TestRouterOrdersByStrategy(t *testing.T) {
	r := NewRouter()
	plain := agent.ModelProfile{Provider: "a", Model: "m1", Fallbacks: []agent.ModelRef{{Provider: "b", Model: "m2"}}}
	order, ds := r.Order(plain, Needs{Tools: true})
	if len(order) != 2 || order[0].Provider != "a" || ds[0].Reason != "ordered" {
		t.Fatalf("%v %v", order, ds)
	}
	cands := []agent.Candidate{
		{Provider: "a", Model: "m1", CostPer1kInput: 3, CostPer1kOutput: 15, Capabilities: []string{"tools", "reasoning", "vision"}},
		{Provider: "cheap", Model: "small", CostPer1kInput: 0.1, CostPer1kOutput: 0.4, Capabilities: []string{"tools"}, MaxContextTokens: 8000},
		{Provider: "chat", Model: "notools", CostPer1kInput: 0.05, CostPer1kOutput: 0.1, Capabilities: []string{"json"}},
	}
	cost := plain
	cost.Routing = &agent.Routing{Strategy: agent.RouteCost, Candidates: cands}
	order, ds = r.Order(cost, Needs{Tools: true, EstimatedInput: 1000, MaxOutputTokens: 500})
	// the no-tools candidate is dropped; the cheap one wins; the undescribed fallback b costs nothing and comes first
	if order[0].Provider != "b" || order[1].Provider != "cheap" || order[2].Provider != "a" || len(order) != 3 {
		t.Fatalf("%v", order)
	}
	if ds[len(ds)-1].Provider != "chat" || ds[len(ds)-1].Reason != "dropped: no tools capability" {
		t.Fatalf("%v", ds)
	}
	// too large for the small context window
	order, _ = r.Order(cost, Needs{Tools: true, EstimatedInput: 9000, MaxOutputTokens: 500})
	for _, ref := range order {
		if ref.Provider == "cheap" {
			t.Fatal("cheap kept despite its context window")
		}
	}
	// latency: unobserved candidates keep their order; a slow or failing one sinks
	lat := plain
	lat.Routing = &agent.Routing{Strategy: agent.RouteLatency, Candidates: cands[:2]}
	order, _ = r.Order(lat, Needs{})
	if order[0].Provider != "a" {
		t.Fatalf("%v", order)
	}
	for i := 0; i < 3; i++ {
		r.Observe(agent.ModelRef{Provider: "a", Model: "m1"}, 900*time.Millisecond, i == 2)
		r.Observe(agent.ModelRef{Provider: "cheap", Model: "small"}, 100*time.Millisecond, false)
	}
	order, ds = r.Order(lat, Needs{})
	if order[0].Provider != "b" || order[1].Provider != "cheap" || order[2].Provider != "a" || ds[2].Score <= ds[1].Score {
		t.Fatalf("%v %v", order, ds)
	}
	// capability: the most capable first
	capability := plain
	capability.Routing = &agent.Routing{Strategy: agent.RouteCapability, Candidates: cands}
	order, _ = r.Order(capability, Needs{})
	if order[0].Provider != "a" || order[1].Provider != "cheap" {
		t.Fatalf("%v", order)
	}
	if s := r.Stats(); s["a/m1"].Calls != 3 || s["a/m1"].Errors != 1 {
		t.Fatalf("%+v", s["a/m1"])
	}
	if EstimateTokens("abcd", "efgh") != 2 || StrategyName(cost) != "cost" || StrategyName(plain) != "ordered" {
		t.Fatal("helpers")
	}
}

// D203, D206: with images, the strategies that choose put the candidates that can see first, in the strategy's own order within each group;
// ordered keeps the operator's order; nobody is dropped for not seeing; the images are charged to a candidate that sees, and only to it (cost).
func TestImagesPutVisionCandidatesFirstAndAreChargedToThem(t *testing.T) {
	cands := []agent.Candidate{
		{Provider: "p", Model: "text-cheap", CostPer1kInput: 0.1},
		{Provider: "p", Model: "see-dear", CostPer1kInput: 5},
		{Provider: "p", Model: "see-cheap", CostPer1kInput: 1},
	}
	order := func(strategy string, needs Needs) string {
		r := NewRouter()
		refs, _ := r.Order(agent.ModelProfile{Provider: "p", Model: "text-cheap", Routing: &agent.Routing{Strategy: strategy, Candidates: cands}}, needs)
		var out []string
		for _, ref := range refs {
			out = append(out, ref.Model)
		}
		return strings.Join(out, ",")
	}
	see := map[string]bool{"p/see-dear": true, "p/see-cheap": true}
	with := Needs{EstimatedInput: 1000, MaxOutputTokens: 256, Images: true, Vision: see, ImageTokens: map[string]int{"p/see-dear": 2000, "p/see-cheap": 2000}}
	without := Needs{EstimatedInput: 1000, MaxOutputTokens: 256}
	if got := order(agent.RouteCost, without); got != "text-cheap,see-cheap,see-dear" {
		t.Fatalf("the control: %s", got)
	}
	if got := order(agent.RouteCost, with); got != "see-cheap,see-dear,text-cheap" {
		t.Fatalf("cost with images: %s", got)
	}
	if got := order(agent.RouteCapability, with); got != "see-dear,see-cheap,text-cheap" && got != "see-cheap,see-dear,text-cheap" {
		t.Fatalf("capability with images: %s", got)
	}
	if got := order(agent.RouteOrdered, with); got != "text-cheap,see-dear,see-cheap" {
		t.Fatalf("ordered keeps the operator's order: %s", got)
	}
	// the images never drop a candidate: they are dropped from its request when they do not fit (D216); the text alone decides the window check
	small := []agent.Candidate{{Provider: "p", Model: "see", MaxContextTokens: 2500}, {Provider: "p", Model: "text", MaxContextTokens: 2500}}
	r := NewRouter()
	refs, ds := r.Order(agent.ModelProfile{Provider: "p", Model: "text", Routing: &agent.Routing{Strategy: agent.RouteCost, Candidates: small}},
		Needs{EstimatedInput: 1000, MaxOutputTokens: 256, Images: true, Vision: map[string]bool{"p/see": true}, ImageTokens: map[string]int{"p/see": 2000}})
	if len(refs) != 2 || refs[0].Model != "see" {
		t.Fatalf("%v %v", refs, ds)
	}
}
