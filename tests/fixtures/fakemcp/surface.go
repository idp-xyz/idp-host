package fakemcp

// ShipmentProfitSchema is the outputSchema of ShipmentProfit: the fields binding.ProfitLab reads.
const ShipmentProfitSchema = `{"type":"object","properties":{
"revenueCents":{"type":"integer"},"costCents":{"type":"integer"},"profitCents":{"type":"integer"},"marginPct":{"type":"number"},"targetPct":{"type":"integer"},
"requiredRevenueCents":{"type":"integer"},"gapCents":{"type":"integer"},"internalNote":{"type":"string"},
"shipments":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"route":{"type":"string"},"revenueCents":{"type":"integer"},"costCents":{"type":"integer"},"extra":{"type":"string"}},"required":["id","route","revenueCents","costCents"]}}},
"required":["revenueCents","costCents","profitCents","marginPct","targetPct","requiredRevenueCents","gapCents","shipments"]}`

// ShipmentProfit is a read-only data tool that returns data (ProfitLab-shaped) as structuredContent; its text content holds nothing of it.
func ShipmentProfit(name string, data map[string]any) Tool {
	return Tool{Name: name, Description: "Profit of the shipments", InputSchema: `{"type":"object","properties":{"target":{"type":"integer"},"limit":{"type":"integer"},"order":{"type":"string"},"lossOnly":{"type":"boolean"},"jobId":{"type":"string"},"legalEntity":{"type":"string"}}}`,
		OutputSchema: ShipmentProfitSchema, Annotations: map[string]any{"readOnlyHint": true, "openWorldHint": false},
		Handle:     func(map[string]any) (string, bool) { return "see the structured result", false },
		Structured: func(map[string]any) any { return data }}
}
