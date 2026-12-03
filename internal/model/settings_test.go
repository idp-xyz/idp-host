package model

import "testing"

// Review 1 nit: the reserved keys are matched without regard to case, and the parameters a server owns are reserved too
func TestReservedKeysAreCaseInsensitiveAndComplete(t *testing.T) {
	for _, k := range []string{"Model", "MESSAGES", "Tools", "tool_choice", "Stream", "response_format", "max_tokens", "Max_Completion_Tokens", "stream_options", "n", "N", "grammar", "json_schema", "guided_json", "guided_regex", "guided_grammar", "system", "contents", "input"} {
		if err := CheckFragment(map[string]any{k: 1}); err == nil {
			t.Errorf("%s accepted", k)
		}
	}
	if err := CheckFragment(map[string]any{"generationConfig": map[string]any{"maxOutputTokens": 5}}); err == nil {
		t.Error("generationConfig.maxOutputTokens accepted")
	}
	if err := CheckFragment(map[string]any{"GenerationConfig": map[string]any{"MaxOutputTokens": 5}}); err == nil {
		t.Error("generationConfig.maxOutputTokens accepted in another case")
	}
	if err := CheckFragment(map[string]any{"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingBudget": 0}}}); err != nil {
		t.Errorf("a thinking budget is the point of a fragment: %v", err)
	}
	if !ReservedKey("MAX_TOKENS") || ReservedKey("temperature") {
		t.Error("ReservedKey")
	}
}
