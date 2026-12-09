package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/model"
)

// D165: no tool may be called, the definitions stay (the history holds tool blocks)
func TestGoldenToolChoiceNone(t *testing.T) {
	tools := []model.ToolSpec{{Name: "flaky", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}}
	body, _ := askBody(t, Config{}, model.Request{Tools: tools, ToolChoiceNone: true}, "")
	if !strings.Contains(body, `"tool_choice":"none"`) || !strings.Contains(body, `"name":"flaky"`) {
		t.Errorf("%s", body)
	}
	body, _ = askBody(t, Config{}, model.Request{Tools: tools}, "")
	if !strings.Contains(body, `"tool_choice":"auto"`) {
		t.Errorf("%s", body)
	}
}

// D169: the HOST's notes on a message never reach a provider
func TestTheHostsNoteIsNotInTheRequest(t *testing.T) {
	var got string
	srvBody, _ := askBody(t, Config{}, model.Request{}, "")
	_ = srvBody
	p := &Provider{cfg: Config{MaxTokensField: "max_tokens"}}
	b, _ := json.Marshal(p.body(model.Request{Model: "m", Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hi"},
		{ID: "a", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "x", Arguments: `{}`}}}},
		{ID: "t", Role: agui.RoleTool, ToolCallID: "c1", Content: "r", Host: &agui.HostMeta{Run: "RUNMARK", Signal: "SIGMARK", Advice: "ADVMARK"}}}}, true))
	got = string(b)
	for _, w := range []string{"RUNMARK", "SIGMARK", "ADVMARK", `"host"`} {
		if strings.Contains(got, w) {
			t.Errorf("%s in %s", w, got)
		}
	}
}
