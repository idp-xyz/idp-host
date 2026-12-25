package model

import (
	"strings"
	"testing"
)

// D40: a 400 that says the request does not fit the context window is told apart from any other refusal, in the
// wording of the servers behind the OpenAI-compatible adapter; nothing else changes its classification.
func TestClassifyBody(t *testing.T) {
	for _, c := range []struct {
		name      string
		status    int
		body      string
		code      string
		retryable bool
	}{
		{"OpenAI", 400, `{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 131310 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, CodeContextLength, false},
		{"vLLM", 400, `{"object":"error","message":"This model's maximum context length is 32768 tokens. However, you requested 40000 tokens in the messages, Please reduce the length of the messages.","type":"BadRequestError","param":null,"code":400}`, CodeContextLength, false},
		{"llama.cpp", 400, `{"error":{"code":400,"message":"the request exceeds the available context size, try increasing it","type":"exceed_context_size_error","n_prompt_tokens":131310,"n_ctx":131072}}`, CodeContextLength, false},
		// as the model server of the reference host answered on 2026-11-17 (Strata 0.1.27)
		{"Strata", 400, `{"error": {"type": "invalid_request_error", "message": "prompt (1008941 tokens) + max tokens (1) exceeds the context (131072); requests are never truncated"}}`, CodeContextLength, false},
		{"another 400", 400, `{"error":{"message":"Invalid schema for function 'sum'","type":"invalid_request_error","code":"invalid_function_parameters"}}`, "status", false},
		{"a 400 without a body", 400, ``, "status", false},
		{"not a 400", 500, `{"error":{"message":"maximum context length"}}`, "status", true},
		{"rate limit", 429, `{"error":{"code":"rate_limit_exceeded"}}`, "status", true},
	} {
		e := ClassifyBody(c.status, []byte(c.body))
		if e.Code != c.code || e.Status != c.status || e.Retryable != c.retryable {
			t.Errorf("%s: %+v", c.name, e)
		}
	}
}

// D426: of a refusal's body the short names are kept, for the host log: error.code, error.param and error.type (Gemini: error.status), each only when it is a string of the letters, digits
// and _ . [ ] - of a name, at most 80 of them. Never the message, and never a part of a name.
func TestTheNamesOfARefusalAreKeptAndItsWordsAreNot(t *testing.T) {
	long := strings.Repeat("a", 80)
	for name, c := range map[string]struct {
		status           int
		body             string
		code, param, typ string
	}{
		"OpenAI": {400, `{"error":{"message":"Invalid schema for response_format 'answer': SECRET","type":"invalid_request_error","param":"text.format.schema","code":"invalid_json_schema"}}`,
			"invalid_json_schema", "text.format.schema", "invalid_request_error"},
		"an index":            {400, `{"error":{"param":"messages[2].content[0]","code":null}}`, "", "messages[2].content[0]", ""},
		"Anthropic":           {529, `{"type":"error","error":{"type":"overloaded_error","message":"SECRET"},"request_id":"req_1"}`, "", "", "overloaded_error"},
		"Gemini":              {400, `{"error":{"code":400,"message":"SECRET","status":"INVALID_ARGUMENT"}}`, "", "", "INVALID_ARGUMENT"},
		"llama.cpp":           {400, `{"error":{"code":400,"message":"SECRET","type":"invalid_request_error"}}`, "", "", "invalid_request_error"},
		"the context is full": {400, `{"error":{"message":"maximum context length","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, "context_length_exceeded", "messages", "invalid_request_error"},
		"the quota":           {429, `{"error":{"code":"insufficient_quota"}}`, "insufficient_quota", "", ""},
		"80 characters":       {400, `{"error":{"code":"` + long + `"}}`, long, "", ""},
		"81 characters":       {400, `{"error":{"code":"` + long + `a","type":"t"}}`, "", "", "t"},
		"a space":             {400, `{"error":{"code":"my secret","param":"a b","type":"x y"}}`, "", "", ""},
		"other characters":    {400, `{"error":{"code":"a\nb","param":"张三","type":"a=b"}}`, "", "", ""},
		"no strings":          {400, `{"error":{"code":{"a":"b"},"param":["x"],"type":true}}`, "", "", ""},
		"the error is a text": {400, `{"error":"SECRET"}`, "", "", ""},
		"an error of vLLM's":  {400, `{"object":"error","message":"SECRET","type":"BadRequestError","param":null,"code":400}`, "", "", ""},
		"not JSON":            {502, `<html>error.code</html>`, "", "", ""},
		"a body that was cut": {400, `{"error":{"code":"a","message":"SEC`, "", "", ""},
		"no body":             {500, ``, "", "", ""},
	} {
		e := ClassifyBody(c.status, []byte(c.body))
		if e.ProviderCode != c.code || e.ProviderParam != c.param || e.ProviderType != c.typ {
			t.Errorf("%s: code %q param %q type %q", name, e.ProviderCode, e.ProviderParam, e.ProviderType)
		}
		if e.Detail != "" || strings.Contains(e.Error(), "SECRET") || (c.code != "" && strings.Contains(e.Error(), c.code)) {
			t.Errorf("%s: %q, detail %q", name, e.Error(), e.Detail)
		}
	}
}
