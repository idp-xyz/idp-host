package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/authorization"
	"idp-host/internal/model"
	"idp-host/internal/transport"
)

// addMessage is POST /v1/runs/{id}/messages (D400): the member who owns the run says something to it while it is in progress. An administrator's right to other members' runs does not
// reach here: a message is the owner's word.
func (a *API) addMessage(r *http.Request, p authorization.Principal) (int, any, error) {
	in := postgres.NewRunMessage{RunID: r.PathValue("id"), Owner: p.Subject, IdempotencyKey: r.Header.Get("Idempotency-Key"),
		MaxSteps: func(def agent.Definition) int { return model.StepLimit(a.OutputSettings, &def, false) }} // a run whose caller executes its tools takes no message at all
	content, err := messageContent(r)
	if err != nil {
		a.countMessage("refused")
		return 0, nil, err
	}
	in.Content = content
	out, replayed, err := a.Store.AddRunMessage(r.Context(), p.Tenant, in)
	if se := new(postgres.Error); errors.As(err, &se) {
		a.countMessage("refused")
	}
	if err != nil {
		return 0, nil, err
	}
	if replayed {
		return http.StatusOK, out, nil
	}
	a.countMessage("received")
	a.Log.Info("run message received", "run", out.RunID, "message", out.MessageID, "characters", utf8.RuneCountInString(content)) // never what it says (D405)
	return http.StatusAccepted, out, nil
}

// messageContent reads {"content": "..."} and nothing else. The bytes are looked at before they are decoded: the decoder puts U+FFFD in the place of what is not UTF-8, and the
// member would have said something else.
func messageContent(r *http.Request) (string, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, MaxBody))
	if err != nil {
		return "", transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "invalid body: "+err.Error())
	}
	if !utf8.Valid(raw) {
		return "", transport.Fail(http.StatusUnprocessableEntity, "INVALID", "content must be UTF-8 text without U+0000")
	}
	var in struct {
		Content string `json:"content"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return "", transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "invalid JSON body: "+err.Error())
	}
	return in.Content, nil
}

func (a *API) countMessage(outcome string) {
	if a.runMessages != nil {
		a.runMessages.Inc(outcome)
	}
}
