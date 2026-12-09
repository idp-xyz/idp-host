package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
)

func bodyOf(t *testing.T, req model.Request) map[string]any {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"x"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()
	hc, _ := model.NewHTTPClient(5*time.Second, "")
	p, err := New(Config{Name: "p", BaseURL: srv.URL + "/v1", HTTP: hc})
	if err != nil {
		t.Fatal(err)
	}
	if req.Model == "" {
		req.Model = "vision-double"
	}
	if _, err := p.Complete(context.Background(), req, func(model.Delta) {}); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func wireMessages(t *testing.T, b map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range b["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

// D202: the user message of the run becomes a parts array: its text first, then each image as an image_url part with a data URL. Nothing else
// does: not a developer, system, assistant or tool message, even one that has the id the images were given for.
func TestGoldenImageParts(t *testing.T) {
	imgs := []model.Image{
		{Ref: "attachment:1", Name: "a.png", MediaType: "image/png", Base64: "QUJD", Width: 4, Height: 3},
		{Ref: "attachment:2", Name: "b.jpg", MediaType: "image/jpeg", Base64: "REVGRw==", Width: 8, Height: 6},
	}
	b := bodyOf(t, model.Request{Instructions: "be brief", Images: map[string][]model.Image{"u2": imgs},
		Messages: []agui.Message{
			{ID: "u1", Role: agui.RoleUser, Content: "earlier"},
			{ID: "a1", Role: agui.RoleAssistant, Content: "ok"},
			{ID: "u2", Role: agui.RoleUser, Content: "what is this?"},
			{ID: "note", Role: agui.RoleDeveloper, Content: "note"},
		}})
	want := `[{"role":"system","content":"be brief"},` +
		`{"role":"user","content":"earlier"},` +
		`{"role":"assistant","content":"ok"},` +
		`{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,REVGRw=="}}]},` +
		`{"role":"system","content":"note"}]`
	var wantJSON any
	_ = json.Unmarshal([]byte(want), &wantJSON)
	if !reflect.DeepEqual(b["messages"], wantJSON) {
		got, _ := json.Marshal(b["messages"])
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	// without images the body is what it always was: a string
	b = bodyOf(t, model.Request{Messages: []agui.Message{{ID: "u2", Role: agui.RoleUser, Content: "plain"}}})
	if m := wireMessages(t, b); m[0]["content"] != "plain" {
		t.Fatalf("%v", m[0])
	}
	// images given for the id of a message that is not a user message are not sent
	b = bodyOf(t, model.Request{Images: map[string][]model.Image{"d": imgs, "t": imgs, "a": imgs, "s": imgs},
		Messages: []agui.Message{{ID: "d", Role: agui.RoleDeveloper, Content: "dev"}, {ID: "a", Role: agui.RoleAssistant, Content: "asst"},
			{ID: "t", Role: agui.RoleTool, ToolCallID: "c", Content: "tool"}, {ID: "s", Role: agui.RoleSystem, Content: "sys"}}})
	if raw, _ := json.Marshal(b); strings.Contains(string(raw), "image_url") || strings.Contains(string(raw), "base64") {
		t.Fatalf("an image went into a message that is not the user's: %s", raw)
	}
	// a user message with no text sends the images alone (a server may refuse an empty text part)
	b = bodyOf(t, model.Request{Images: map[string][]model.Image{"u": imgs[:1]}, Messages: []agui.Message{{ID: "u", Role: agui.RoleUser}}})
	var alone any
	_ = json.Unmarshal([]byte(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}}]`), &alone)
	if !reflect.DeepEqual(wireMessages(t, b)[0]["content"], alone) {
		t.Fatalf("%v", wireMessages(t, b)[0]["content"])
	}
	// an image whose type is not one of the two is not sent at all
	b = bodyOf(t, model.Request{Images: map[string][]model.Image{"u": {{MediaType: "image/svg+xml", Base64: "QUJD"}, {MediaType: "image/png", Base64: "a b"}}}, Messages: []agui.Message{{ID: "u", Role: agui.RoleUser, Content: "x"}}})
	if m := wireMessages(t, b); m[0]["content"] != "x" {
		t.Fatalf("%v", m[0])
	}
}
