package anthropic

import (
	"context"
	"net/http/httptest"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
)

// D323: the id the server wrote is kept byte for byte.
func TestACallIDIsKeptAsItIs(t *testing.T) {
	id := `toolu:7|x é`
	fake := fakemodel.New()
	fake.Script = func([]fakemodel.Message, []string) fakemodel.Turn {
		return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "parcel__sum", Args: `{}`, ID: id}}}
	}
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()
	resp, err := provider(t, srv).Complete(context.Background(), model.Request{Model: "fake-1", Tools: []model.ToolSpec{sumTool}, Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "x"}}}, nil)
	if err != nil || len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != id {
		t.Errorf("%+v %v", resp, err)
	}
}
