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

// Review 2: Gemini's snake_case aliases and OpenAI's legacy function parameters are reserved too
func TestReservedKeysIncludeGeminisSnakeCaseAndOpenAIsLegacyFunctions(t *testing.T) {
	for _, k := range []string{"generation_config", "system_instruction", "tool_config", "safety_settings", "cached_content", "functions", "function_call", "Function_Call"} {
		if err := CheckFragment(map[string]any{k: 1}); err == nil {
			t.Errorf("%s accepted", k)
		}
	}
	if err := CheckFragment(map[string]any{"generation_config": map[string]any{"thinking_config": map[string]any{"thinking_budget": 0}}}); err == nil {
		t.Error("generation_config itself is reserved: the alias carries the output limit too")
	}
}

// Review 3: the keys are compared at every depth with the case and the underscores removed
func TestReservedKeysAreComparedAtEveryDepthAfterNormalising(t *testing.T) {
	for _, frag := range []map[string]any{
		{"generationConfig": map[string]any{"max_output_tokens": 5}},
		{"generation_config": map[string]any{"maxOutputTokens": 5}},
		{"GenerationConfig": map[string]any{"MAX_OUTPUT_TOKENS": 5}},
		{"generationConfig": map[string]any{"responseMimeType": "application/json"}},
		{"generationConfig": map[string]any{"response_schema": map[string]any{}}},
		{"generationConfig": map[string]any{"responseJsonSchema": map[string]any{}}},
		{"generationConfig": map[string]any{"thinkingConfig": map[string]any{"x": 1}, "response_mime_type": "text/plain"}},
		{"tool_choice": 1}, {"toolchoice": 1}, {"Max_Tokens": 1}, {"maxTokens": 1}, {"stream-options": 1},
	} {
		if err := CheckFragment(frag); err == nil {
			t.Errorf("%v accepted", frag)
		}
	}
	for _, ok := range []map[string]any{
		{"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingBudget": 0}}},
		{"thinking": map[string]any{"type": "disabled"}, "reasoning_effort": "high"},
		{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
	} {
		if err := CheckFragment(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	if !ReservedKey("MaxTokens") || !ReservedKey("max_tokens") || ReservedKey("temperature") {
		t.Error("ReservedKey")
	}
}
