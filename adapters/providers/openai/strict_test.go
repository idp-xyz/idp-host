package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/model"
	"idp-host/tests/fixtures/fakemodel"
)

// D425: a provider in strict mode is sent a type for every const and enum, and one that is not is sent the schema as before. The schema is the one the real API refused on 2026-12-25; the
// double refuses it as the real API did, and the names of that refusal are on the error (D426).
func TestTheSchemaOfASurfaceIsTakenInStrictMode(t *testing.T) {
	const dir = "../../../internal/structout/testdata/"
	refused, err := os.ReadFile(dir + "openai-strict-refused.json")
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := os.ReadFile(dir + "openai-strict-accepted.json")
	if err != nil {
		t.Fatal(err)
	}
	fake := fakemodel.New()
	srv := httptest.NewServer(fake.Handler())
	defer srv.Close()
	ask := func(schema []byte, strict bool, drop ...string) (sent string, err error) {
		hc, _ := model.NewHTTPClient(5*time.Second, "")
		p, nerr := New(Config{Name: "p", BaseURL: srv.URL + "/v1", HTTP: hc,
			Settings: model.ProviderSettings{Structured: model.StructuredPolicy{Mode: model.StructuredJSONSchema, Strict: strict, Drop: drop}}})
		if nerr != nil {
			t.Fatal(nerr)
		}
		_, err = p.Complete(context.Background(), model.Request{Model: "fake-1", Messages: []agui.Message{{ID: "u", Role: agui.RoleUser, Content: "hi"}},
			Output: &model.StructuredRequest{Schema: json.RawMessage(schema)}}, nil)
		var b struct {
			ResponseFormat struct {
				JSONSchema struct {
					Schema json.RawMessage `json:"schema"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		bodies := fake.Bodies()
		_ = json.Unmarshal([]byte(bodies[len(bodies)-1]), &b)
		return string(b.ResponseFormat.JSONSchema.Schema), err
	}
	if sent, err := ask(refused, true); err != nil || sent != string(accepted) {
		t.Errorf("strict: %v, sent %s", err, sent)
	}
	if sent, err := ask(refused, false); err != nil || sent != string(refused) {
		t.Errorf("not strict: %v, sent %s", err, sent)
	}
	// a view that still lacks a type (the operator had the type dropped) is refused, and the error says how
	_, err = ask(refused, true, "type")
	var me *model.Error
	if !errors.As(err, &me) || me.Status != 400 || me.ProviderCode != "invalid_json_schema" || me.ProviderParam != "response_format" || me.ProviderType != "invalid_request_error" || me.Detail != "" {
		t.Errorf("%+v", me)
	}
}
