package main

import (
	"idp-host/internal/config"
	"idp-host/internal/harness"
)

// gatewayRules is a configured gateway with everything the operator says of its tools; the caller adds how it is reached. A list that is read and not handed on is a
// control that is silently off, so this is one function with a test.
func gatewayRules(g config.Gateway) *harness.Gateway {
	gw := &harness.Gateway{Name: g.Name, ExternalTools: g.ExternalTools, ConfirmTools: g.ConfirmTools, DataTools: g.DataTools, NeverResendTools: g.NeverResendTools, ParallelCalls: g.ParallelCalls,
		SequentialTools: g.SequentialTools, PublicResultTools: g.PublicResultTools, GuardedTools: g.GuardedTools, AfterInternalTools: g.AfterInternalTools}
	for _, d := range g.Deliveries {
		gw.Deliveries = append(gw.Deliveries, harness.Delivery{Stage: d.Stage, Commit: d.Commit, Discard: d.Discard})
	}
	return gw
}

// publicResultTools are the patterns of the tools whose results are public web content, by gateway, for the API that creates the runs (D348).
func publicResultTools(gateways []config.Gateway) map[string][]string {
	out := map[string][]string{}
	for _, g := range gateways {
		if len(g.PublicResultTools) > 0 {
			out[g.Name] = g.PublicResultTools
		}
	}
	return out
}
