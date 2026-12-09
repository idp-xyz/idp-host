package gemini

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
)

func askWith(t *testing.T, req model.Request) string {
	t.Helper()
	cap := &capture{next: fakemodel.New().Handler()}
	srv := httptest.NewServer(cap)
	defer srv.Close()
	hc, _ := model.NewHTTPClient(10*time.Second, "")
	p, err := New(Config{Name: "fake", BaseURL: srv.URL, HTTP: hc, APIKey: "k", NewMessageID: func() string { return "msg_1" }})
	if err != nil {
		t.Fatal(err)
	}
	req.Model = "fake-1"
	if _, err := p.Complete(context.Background(), req, func(model.Delta) {}); err != nil {
		t.Fatal(err)
	}
	return string(cap.body)
}

// D165: no tool may be called, the definitions stay (the history holds tool blocks)
func TestGoldenToolChoiceNone(t *testing.T) {
	tools := []model.ToolSpec{{Name: "flaky", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}}
	msgs := []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hi"}}
	body := askWith(t, model.Request{Tools: tools, Messages: msgs, ToolChoiceNone: true})
	if !strings.Contains(body, `"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}`) || !strings.Contains(body, `"name":"flaky"`) {
		t.Errorf("%s", body)
	}
	if body := askWith(t, model.Request{Tools: tools, Messages: msgs}); strings.Contains(body, "toolConfig") {
		t.Errorf("tool_choice without the flag: %s", body)
	}
}

// D169: the HOST's notes on a message never reach a provider
func TestTheHostsNoteIsNotInTheRequest(t *testing.T) {
	body := askWith(t, model.Request{Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "hi"},
		{ID: "a", Role: agui.RoleAssistant, ToolCalls: []agui.ToolCall{{ID: "c1", Type: "function", Function: agui.FunctionCall{Name: "x", Arguments: `{}`}}}},
		{ID: "t", Role: agui.RoleTool, ToolCallID: "c1", Content: "r", Host: &agui.HostMeta{Run: "RUNMARK", Signal: "SIGMARK", Advice: "ADVMARK"}}}})
	for _, w := range []string{"RUNMARK", "SIGMARK", "ADVMARK", `"host"`} {
		if strings.Contains(body, w) {
			t.Errorf("%s in %s", w, body)
		}
	}
}
