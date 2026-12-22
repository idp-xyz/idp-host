package binding

// ProfitLabSource is the one source of ProfitLab: totals and shipments from one read, so that the numbers on a surface
// come from the same snapshot.
const ProfitLabSource = "shipment_profit"

// ProfitLab is the Spec of the current catalog (profit-lab v2: shipments, revenue, cost, profit in minor units of one
// currency, a margin target). It is the reference fixture of the contract tests, and what the lab's FIN adapter and
// HOST's first slice bind with until the fin-loss catalog (ADR-0001 D8) exists.
//
// The source's parameters (the model may set all but legalEntity, ADR-0001 D5; the member may set target, by the path
// /targetPct, D31; HOST's pinned values win over the member's, the member's over the model's):
//
//	target       int 0..50, default 22: the margin target in whole percent
//	limit        int 1..200, optional: show only this many rows, after the order (the totals are those of the rows shown)
//	order        enum, default job_id: job_id | profit_asc (biggest losses first) | profit_desc | revenue_desc | cost_desc
//	lossOnly     bool, default true: only jobs whose profit is below 0
//	jobId        string [A-Za-z0-9_-]{1,64}, optional: drill down to one job
//	legalEntity  string [A-Za-z0-9_-]{1,32}, optional, SESSION-ONLY: the tenant's legal entity; the model neither sees nor sets it
//
// It returns one object
// with the fields revenueCents, costCents, profitCents, marginPct, targetPct, requiredRevenueCents, gapCents and
// shipments (an array of {id, route, revenueCents, costCents}). profitCents = revenueCents - costCents is checked.
func ProfitLab(currency string) Spec {
	lo, hi := int64(targetMin), int64(targetMax)
	one, maxLimit := int64(1), int64(DefaultMaxRows)
	scalar := func(field string) Binding { return Binding{Source: ProfitLabSource, Field: field} }
	return Spec{
		Currency: currency,
		Sources: map[string]Source{ProfitLabSource: {Shape: ShapeObject, Params: map[string]Param{
			"target":      {Type: ParamInt, Min: &lo, Max: &hi, Default: int64(22)},
			"limit":       {Type: ParamInt, Min: &one, Max: &maxLimit},
			"order":       {Type: ParamString, Enum: []string{"job_id", "profit_asc", "profit_desc", "revenue_desc", "cost_desc"}, Default: "job_id"},
			"lossOnly":    {Type: ParamBool, Default: true},
			"jobId":       {Type: ParamString, Pattern: `[A-Za-z0-9_-]{1,64}`},
			"legalEntity": {Type: ParamString, Pattern: `[A-Za-z0-9_-]{1,32}`, SessionOnly: true},
		}}},
		Bindings: map[string]Binding{
			"/revenueCents":         scalar("revenueCents"),
			"/costCents":            scalar("costCents"),
			"/profitCents":          scalar("profitCents"),
			"/requiredRevenueCents": scalar("requiredRevenueCents"),
			"/gapCents":             scalar("gapCents"),
			"/marginPct":            scalar("marginPct"),
			"/targetPct":            scalar("targetPct"),
			"/shipments": {Source: ProfitLabSource, Field: "shipments", Unique: "id", Columns: map[string]Column{
				"id":           {Kind: ColString},
				"route":        {Kind: ColString},
				"revenueCents": {Kind: ColMoney},
				"costCents":    {Kind: ColMoney},
			}},
		},
		Equations: []Equation{{Result: "/profitCents", Plus: "/revenueCents", Minus: "/costCents"}},
		Inputs:    map[string]string{"/targetPct": "target"},
	}
}
