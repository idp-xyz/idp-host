package fakemodel

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// The compose topology starts the double from its environment: FAKEMODEL_DEEPSEEK=1 is the DeepSeek mode (strict rules, /chat/completions without
// /v1, the DeepSeek model names), FAKEMODEL_DEEPSEEK_LENIENT=1 turns its refusals off; unset, the double is what it was.
func TestTheEnvironmentSetsTheDeepSeekMode(t *testing.T) {
	plain := FromEnv(envOf(nil))
	if plain.DeepSeek || plain.DeepSeekLenient || len(plain.models) != 1 || plain.models[0] != "fake-1" {
		t.Errorf("unset: %+v", plain)
	}
	for _, v := range []string{"0", "", "false", "yes"} {
		if FromEnv(envOf(map[string]string{"FAKEMODEL_DEEPSEEK": v})).DeepSeek {
			t.Errorf("%q turned the mode on", v)
		}
	}
	strict := FromEnv(envOf(map[string]string{"FAKEMODEL_DEEPSEEK": "1"}))
	if !strict.DeepSeek || strict.DeepSeekLenient || strings.Join(strict.models, ",") != "deepseek-flash,deepseek-v4-pro" {
		t.Errorf("%+v", strict)
	}
	lenient := FromEnv(envOf(map[string]string{"FAKEMODEL_DEEPSEEK": "1", "FAKEMODEL_DEEPSEEK_LENIENT": "1"}))
	if !lenient.DeepSeek || !lenient.DeepSeekLenient {
		t.Errorf("%+v", lenient)
	}
	if lone := FromEnv(envOf(map[string]string{"FAKEMODEL_DEEPSEEK_LENIENT": "1"})); lone.DeepSeek || lone.DeepSeekLenient {
		t.Error("lenient without the mode does something")
	}
	// what the switch does on the wire: strict refusal at /chat/completions, none for the plain double
	ts := httptest.NewServer(strict.Handler())
	defer ts.Close()
	missing := map[string]any{"role": "assistant", "content": "x"}
	if code, _ := post(t, ts.URL, "/chat/completions", followUp(missing, nil)); code != 400 {
		t.Errorf("strict: %d", code)
	}
	ts2 := httptest.NewServer(lenient.Handler())
	defer ts2.Close()
	if code, _ := post(t, ts2.URL, "/chat/completions", followUp(missing, nil)); code != 200 {
		t.Errorf("lenient: %d", code)
	}
	ts3 := httptest.NewServer(plain.Handler())
	defer ts3.Close()
	if code, _ := post(t, ts3.URL, "/chat/completions", followUp(missing, nil)); code != 200 {
		t.Errorf("unset: %d", code)
	}
}
