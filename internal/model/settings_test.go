package model

import (
	"encoding/json"
	"testing"

	"idp-host/internal/agent"
	"idp-host/internal/structout"
)

// D425: strict is what turns the types of the view on, and the check of a release measures the view the provider is sent. The schema is the one the vendored idp-eii gives a surface.
func TestAStrictProviderIsSentATypeForEveryLiteral(t *testing.T) {
	def := agent.Definition{Model: agent.ModelProfile{Provider: "p", Model: "m"}, Output: &agent.Output{Format: "json", Delivery: agent.DeliverActivity,
		Surface: &agent.Surface{Catalog: "https://idp.xyz/eii/catalogs/profit-lab/v2", Spec: "profit-lab", Currency: "CNY",
			Sources: map[string]agent.SurfaceSource{"shipment_profit": {Tool: "fin__shipment_profit"}}, Session: map[string]any{"legalEntity": "SH01"}}}}
	schema, err := def.Output.AnswerSchema()
	if err != nil {
		t.Fatal(err)
	}
	size := map[bool]int{}
	for _, strict := range []bool{false, true} {
		pol := StructuredPolicy{Mode: StructuredJSONSchema, Strict: strict}
		view, st, err := structout.View(schema, pol.Transform())
		if err != nil {
			t.Fatal(err)
		}
		var tree any
		_ = json.Unmarshal(view, &tree)
		if n := untypedLiterals(tree); (n == 0) != strict {
			t.Errorf("strict %v: %d subschemas have a const or an enum and no type", strict, n)
		}
		size[strict] = len(view)
		views, err := CheckOutput(map[string]ProviderSettings{"p": {Structured: pol}}, def)
		if err != nil || len(views) != 1 || views[0].Bytes != len(view) || st.Bytes != len(view) {
			t.Errorf("strict %v: %v %+v, %d bytes are sent", strict, err, views, len(view))
		}
	}
	// a limit between the two is passed by the view with the types only
	for strict, refused := range map[bool]bool{false: false, true: true} {
		pol := StructuredPolicy{Mode: StructuredJSONSchema, Strict: strict, Limits: structout.ViewLimits{MaxBytes: size[true] - 1}}
		if _, err := CheckOutput(map[string]ProviderSettings{"p": {Structured: pol}}, def); (err != nil) != refused {
			t.Errorf("strict %v: a limit of %d bytes: %v", strict, size[true]-1, err)
		}
	}
}

// untypedLiterals counts the objects with a const or an enum and nothing that says a type (no value of this schema's is an object).
func untypedLiterals(v any) (n int) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			n += untypedLiterals(e)
		}
	case map[string]any:
		_, c := x["const"]
		_, e := x["enum"].([]any)
		if (c || e) && x["type"] == nil && x["$ref"] == nil && x["anyOf"] == nil {
			n++
		}
		for _, e := range x {
			n += untypedLiterals(e)
		}
	}
	return n
}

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
