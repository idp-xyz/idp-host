package openai

import (
	"regexp"
	"testing"

	"idp-host/internal/model"
)

// D323: an id the server wrote is kept byte for byte; a call without one gets one of the HOST's own form.
func TestACallIDIsKeptAsItIsAndAMissingOneIsTheHosts(t *testing.T) {
	id := `Call:7|x é`
	_, resp := askBody(t, Config{}, model.Request{}, `{"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
		{"id":"`+id+`","type":"function","function":{"name":"x","arguments":"{}"}},
		{"type":"function","function":{"name":"x","arguments":"{}"}},{"type":"function","function":{"name":"x","arguments":"{}"}}]}}]}`)
	c := resp.Message.ToolCalls
	own := regexp.MustCompile(`^call_[0-9a-f]{32}$`)
	if len(c) != 3 || c[0].ID != id || !own.MatchString(c[1].ID) || !own.MatchString(c[2].ID) || c[1].ID == c[2].ID {
		t.Errorf("%+v", c)
	}
}
