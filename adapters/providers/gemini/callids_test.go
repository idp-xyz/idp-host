package gemini

import (
	"context"
	"net/http/httptest"
	"regexp"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
)

// D323: Gemini has no ids of its own; the HOST's are unique and have its one short form, whichever provider reads the thread next.
func TestTheIDsOfItsCallsAreTheHosts(t *testing.T) {
	fake := fakemodel.New()
	fake.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		c := fakemodel.Call{Name: "parcel__sum", Args: `{"a":1}`}
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{c, c}}
	}
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()
	resp, err := provider(t, srv).Complete(context.Background(), model.Request{Model: "fake-1", Tools: []model.ToolSpec{sumTool}, Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "x"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := resp.Message.ToolCalls
	own := regexp.MustCompile(`^call_[0-9a-f]{32}$`)
	if len(c) != 2 || !own.MatchString(c[0].ID) || !own.MatchString(c[1].ID) || c[0].ID == c[1].ID {
		t.Errorf("%+v", c)
	}
}
