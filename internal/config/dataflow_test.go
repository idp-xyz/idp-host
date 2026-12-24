package config

import (
	"strings"
	"testing"
)

// D347, D353: the three lists of the data-flow rule are read by gateway, and a set of lists that would leave the rule open is refused when the HOST starts.
func TestTheDataFlowListsAreReadAndRefusedWhenTheyLeaveTheRuleOpen(t *testing.T) {
	gw := func(extra string) string {
		return "gateways:\n  - {name: web, endpoint: \"https://gw/mcp\", auth: {mode: static, apiKey: k}" + extra + "}\n"
	}
	f, err := load(t, gw(`, publicResultTools: ["web__*", "browser__*"], guardedTools: ["browser__*"], afterInternalTools: ["browser__browser_open", "browser__browser_link"]`))
	if err != nil {
		t.Fatal(err)
	}
	g := f.Gateways[0]
	if len(g.PublicResultTools) != 2 || g.PublicResultTools[1] != "browser__*" || len(g.GuardedTools) != 1 || len(g.AfterInternalTools) != 2 || g.AfterInternalTools[1] != "browser__browser_link" {
		t.Fatalf("%+v", g)
	}
	for _, fine := range []string{"", `, publicResultTools: ["web__*"]`, `, publicResultTools: ["web__*"], guardedTools: ["browser__*"]`} {
		if _, err := load(t, gw(fine)); err != nil {
			t.Errorf("%q: %v", fine, err)
		}
	}
	for _, c := range []struct{ name, lists, says string }{
		{"guarded tools without the list of public results", `guardedTools: ["browser__*"]`, "publicResultTools"},
		{"guarded tools with an empty list of public results", `publicResultTools: [], guardedTools: ["browser__*"]`, "publicResultTools"},
		{"every tool is public", `publicResultTools: ["*"], guardedTools: ["browser__*"]`, "publicResultTools"},
		{"every tool is public, with nothing guarded yet", `publicResultTools: ["web__*", "*"]`, "publicResultTools"},
		{"every tool is public, written another way", `publicResultTools: ["**"]`, "publicResultTools"},
		{"every tool is public, written a third way", `publicResultTools: ["?*"]`, "publicResultTools"},
		{"a pattern among the tools that stay", `publicResultTools: ["browser__*"], guardedTools: ["browser__*"], afterInternalTools: ["browser__*"]`, "afterInternalTools"},
		{"a pattern of one character", `publicResultTools: ["browser__*"], guardedTools: ["browser__*"], afterInternalTools: ["browser__browser_lin?"]`, "afterInternalTools"},
		{"a class of characters", `publicResultTools: ["browser__*"], guardedTools: ["browser__*"], afterInternalTools: ["browser__browser_[a-z]ink"]`, "afterInternalTools"},
		{"a name that is not guarded", `publicResultTools: ["browser__*"], guardedTools: ["browser__*"], afterInternalTools: ["web__web_fetch"]`, "afterInternalTools"},
		{"tools that stay with nothing guarded", `publicResultTools: ["browser__*"], afterInternalTools: ["browser__browser_link"]`, "afterInternalTools"},
		{"a name twice", `publicResultTools: ["browser__*"], guardedTools: ["browser__*"], afterInternalTools: ["browser__a", "browser__a"]`, "afterInternalTools"},
		{"an empty name", `publicResultTools: ["browser__*"], guardedTools: ["browser__*"], afterInternalTools: [""]`, "afterInternalTools"},
		{"a broken pattern of public results", `publicResultTools: ["web__["]`, "publicResultTools"},
		{"a broken pattern of guarded tools", `publicResultTools: ["web__*"], guardedTools: ["["]`, "guardedTools"},
	} {
		if _, err := load(t, gw(", "+c.lists)); err == nil || !strings.Contains(err.Error(), "gateway web") || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
