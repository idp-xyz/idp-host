package agui

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMessageContentForms(t *testing.T) {
	var m Message
	if err := json.Unmarshal([]byte(`{"id":"m1","role":"user","content":"hello"}`), &m); err != nil || m.Content != "hello" {
		t.Fatal(err, m)
	}
	if err := json.Unmarshal([]byte(`{"id":"m2","role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`), &m); err != nil || m.Content != "ab" {
		t.Fatal(err, m)
	}
	if err := json.Unmarshal([]byte(`{"id":"m3","role":"user","content":[{"type":"image","url":"x"}]}`), &m); err == nil {
		t.Fatal("image part accepted")
	}
	if err := json.Unmarshal([]byte(`{"id":"m4","role":"assistant","content":null,"toolCalls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}`), &m); err != nil || m.ToolCalls[0].Function.Name != "f" {
		t.Fatal(err, m)
	}
	b, _ := json.Marshal(m)
	if strings.Contains(string(b), `"content"`) {
		t.Fatalf("empty content must be omitted: %s", b)
	}
}

func TestValidation(t *testing.T) {
	bad := []string{
		`{"id":"","role":"user","content":"x"}`,
		`{"id":"m","role":"owner","content":"x"}`,
		`{"id":"m","role":"tool","content":"x"}`,
		`{"id":"m","role":"user","content":"x","toolCallId":"c"}`,
		`{"id":"m","role":"assistant","toolCalls":[{"id":"c","type":"function","function":{"name":"f","arguments":"not json"}}]}`,
	}
	for _, s := range bad {
		var m Message
		if err := json.Unmarshal([]byte(s), &m); err == nil && m.Validate() == nil {
			t.Errorf("accepted: %s", s)
		}
	}
	in := RunAgentInput{ThreadID: "thr 1"}
	if in.Validate() == nil {
		t.Fatal("bad thread id accepted")
	}
	in = RunAgentInput{Messages: []Message{{ID: "a", Role: RoleUser, Content: "x"}, {ID: "a", Role: RoleUser, Content: "y"}}}
	if in.Validate() == nil {
		t.Fatal("duplicate ids accepted")
	}
	in = RunAgentInput{Tools: []Tool{{Name: "t"}, {Name: "t"}}}
	if in.Validate() == nil {
		t.Fatal("duplicate tools accepted")
	}
	in = RunAgentInput{ThreadID: "thr-1", RunID: "run_1", Messages: []Message{{ID: "a", Role: RoleUser, Content: "x"}}, Tools: []Tool{{Name: "ui", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestEvents(t *testing.T) {
	e := RunFinished("t", "r", OutcomeInterrupt, []map[string]any{{"kind": "confirmation"}})
	if e.Type() != EventRunFinished || e["outcome"].(map[string]any)["type"] != OutcomeInterrupt {
		t.Fatalf("%v", e)
	}
	if _, ok := RunStarted("t", "r")["timestamp"]; !ok {
		t.Fatal("timestamp")
	}
	if ToolCallResult("m", "c", "ok")["role"] != RoleTool {
		t.Fatal("tool result role")
	}
	b, _ := json.Marshal(MessagesSnapshot(nil))
	if !strings.Contains(string(b), `"messages":[]`) {
		t.Fatalf("%s", b)
	}
}

// ADR-0001 D133: only the HOST marks a message as an activity; one a caller supplies has the marks cleared
func TestACallerCannotMarkAMessageAsAnActivity(t *testing.T) {
	var in RunAgentInput
	raw := `{"threadId":"t","runId":"r","messages":[{"id":"m1","role":"user","content":"hi","kind":"activity","activityType":"a2ui-surface"}],"tools":[],"context":[]}`
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	if m := in.Messages[0]; m.Kind != "" || m.ActivityType != "" {
		t.Errorf("%+v", m)
	}
}

// Review 2: the act_ check is not made here: echoed history (the activity message of an earlier run) must pass; the store refuses a FRESH message with an
// act_ id (TestAnEchoedActivityMessageIsAcceptedAndAFreshActIdIsRefused)
func TestValidateDoesNotRefuseAnActIdBecauseItMayBeEchoedHistory(t *testing.T) {
	var in RunAgentInput
	raw := `{"threadId":"t","runId":"r","messages":[{"id":"act_r","role":"assistant","content":"{}","kind":"activity","activityType":"example/plan"}],"tools":[],"context":[]}`
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	if err := in.Validate(); err != nil {
		t.Errorf("%v", err)
	}
}

// D174: the provider's state is the HOST's own: it is never serialised, and it does not leave with the messages the API shows.
func TestProviderStateIsNeverSerialisedAndLeavesNoMessage(t *testing.T) {
	m := Message{ID: "a", Role: RoleAssistant, Content: "hi", State: &ProviderState{Kind: StateReasoning, Endpoint: "openai|x", Data: "SECRET-THOUGHT"}}
	raw, _ := json.Marshal(m)
	if strings.Contains(string(raw), "SECRET-THOUGHT") || strings.Contains(string(raw), "Endpoint") {
		t.Errorf("serialised: %s", raw)
	}
	var back Message
	if err := json.Unmarshal([]byte(`{"id":"a","role":"assistant","content":"x","State":{"Data":"FORGED"},"state":{"data":"FORGED"},"providerState":{"data":"FORGED"},"reasoning_content":"FORGED"}`), &back); err != nil || back.State != nil {
		t.Errorf("a caller's message carries state: %+v %v", back.State, err)
	}
	if got := WithoutHost([]Message{m}); got[0].State != nil || m.State == nil {
		t.Error("WithoutHost keeps the state, or clears the original")
	}
}
