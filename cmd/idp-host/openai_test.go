package main

import (
	"testing"
	"time"

	"idp-host/internal/config"
	"idp-host/internal/model"
)

// What the configuration says of an openai provider reaches the adapter: the stream limit (review of 6804684: main did not pass it) and the round trip.
func TestTheOpenAIAdapterIsConfiguredFromTheProvider(t *testing.T) {
	yes := true
	p := config.Provider{Name: "deepseek", Kind: "openai", BaseURL: "https://api.deepseek.com", MaxStreamBytes: 32 << 20, ReasoningRoundTrip: true, ThinksByDefault: &yes, StateScope: "s"}
	hc, _ := model.NewHTTPClient(time.Second, "")
	cfg := openaiConfig(p, hc, model.ProviderSettings{RoundTrip: true})
	if cfg.MaxStreamBytes != 32<<20 || !cfg.ReasoningRoundTrip || cfg.Name != "deepseek" || cfg.BaseURL != "https://api.deepseek.com" || !cfg.UsageInStream {
		t.Errorf("%+v", cfg)
	}
}
