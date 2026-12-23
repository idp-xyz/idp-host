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

// D331, D336: the same for kind openai-responses; an idle timeout that is not set stays zero, which is every kind's default.
func TestTheResponsesAdapterIsConfiguredFromTheProvider(t *testing.T) {
	p := config.Provider{Name: "gpt", Kind: "openai-responses", BaseURL: "https://api.openai.com/v1", APIKey: "k", MaxStreamBytes: 32 << 20}
	hc, _ := model.NewHTTPClient(time.Second, "")
	s := model.ResponsesSettings(model.ProviderSettings{})
	cfg := responsesConfig(p, hc, s)
	if cfg.MaxStreamBytes != 32<<20 || cfg.Name != "gpt" || cfg.BaseURL != "https://api.openai.com/v1" || cfg.APIKey != "k" || cfg.IdleTimeout != 0 || cfg.HTTP != hc || !cfg.Settings.ThinksFreely || cfg.AllowPlainHTTP {
		t.Errorf("%+v", cfg)
	}
	p.IdleTimeoutSeconds, p.Insecure = 90, true
	if cfg := responsesConfig(p, hc, s); cfg.IdleTimeout != 90*time.Second || !cfg.AllowPlainHTTP {
		t.Errorf("%+v", cfg)
	}
}
