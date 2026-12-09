package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"idp-host/internal/harness"
	"idp-host/internal/imagein"
	"idp-host/internal/model"
	"idp-host/internal/run"
)

// imagesNeverStored (D202): an image shown to a model is in memory for the claim and nowhere else: not the run's input, not the thread, not an
// event, not a tool call, not the sealed tickets once the run ends. The double really decodes what it is given.
func (e *env) imagesNeverStored(t *testing.T) {
	m := image.NewRGBA(image.Rect(0, 0, 48, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 48; x++ {
			m.SetRGBA(x, y, color.RGBA{uint8(x * 5), uint8(y * 7), 200, 255})
		}
	}
	var raw bytes.Buffer
	_ = png.Encode(&raw, m)
	data := raw.Bytes()
	sum := sha256.Sum256(data)
	viewTicket := "eyJhbGciOiJFUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(`{"tenant_id":"`+e.tenantA+`","kind":"view","file":"img-1","run":"run-img-1"}`)) + ".c2ln"
	readTicket := "eyJhbGciOiJFUzI1NiJ9.eyJraW5kIjoicmVhZCJ9.c2lnMQ"
	var viewHits atomic.Int64
	view := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		viewHits.Add(1)
		if r.URL.Path != "/view" || r.Header.Get("Authorization") != "Bearer "+viewTicket {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write(data)
	}))
	defer view.Close()
	client, err := harness.NewImageClient("", 0)
	if err != nil {
		t.Fatal(err)
	}
	e.harness.ModelImages = map[string]model.ImagePolicy{"fake/vision-double": imagePolicy()}
	e.harness.Images = harness.ImageConfig{ViewURL: view.URL, Insecure: true, HTTP: client, Limits: imagein.DefaultLimits(), Prepare: imagein.Prepare}
	defer func() { e.harness.ModelImages, e.harness.Images = nil, harness.ImageConfig{} }()

	def := definition("", nil, nil)
	def.Model.Model = "vision-double"
	e.publish("seer", def)
	body := runBody("thr-img", "what is this?")
	body["runId"] = "run-img-1"
	body["forwardedProps"] = map[string]any{"idp.host/attachments": []any{map[string]any{"ref": "img-1", "name": "photo.png", "mediaType": "image/png", "size": len(data),
		"sha256": hex.EncodeToString(sum[:]), "ticket": readTicket, "viewTicket": viewTicket}}}
	// a view ticket for another run is refused before anything is stored
	other := runBody("thr-img-x", "x")
	other["runId"] = "run-img-other"
	other["forwardedProps"] = body["forwardedProps"]
	e.must(422, "POST", "/v1/agents/seer/runs", "carol", other, "Idempotency-Key", "img-x")
	r := e.must(202, "POST", "/v1/agents/seer/runs", "carol", body, "Idempotency-Key", "img-1")
	id := r["runId"].(string)
	e.drive()
	got := e.must(200, "GET", "/v1/runs/"+id, "carol", nil)
	if got["status"] != run.StatusCompleted {
		t.Fatalf("%v", got)
	}
	msgs, _ := json.Marshal(e.must(200, "GET", "/v1/threads/thr-img/messages", "carol", nil))
	if !strings.Contains(string(msgs), "seen 1: image/png 48x32 sha256:") || !strings.Contains(string(msgs), "meta:none") {
		t.Fatalf("the double did not see the image: %s", msgs)
	}
	if e.model.Strict400s() != 0 {
		t.Fatalf("the double refused the request: %d", e.model.Strict400s())
	}
	conn, err := pgx.Connect(context.Background(), e.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	enc := base64.StdEncoding.EncodeToString(data)
	probes := []string{enc[20:80], "iVBORw0KGgo", viewTicket, "eyJ"}
	for _, q := range []string{
		`SELECT input::text FROM runs WHERE id = $1`,
		`SELECT coalesce(string_agg(message::text, ' '), '') FROM thread_messages WHERE run_id = $1`,
		`SELECT coalesce(string_agg(payload::text, ' '), '') FROM run_events WHERE run_id = $1`,
		`SELECT coalesce(string_agg(arguments::text || coalesce(result, ''), ' '), '') FROM tool_calls WHERE run_id = $1`,
	} {
		var text string
		if err := conn.QueryRow(context.Background(), q, id).Scan(&text); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for _, p := range probes {
			if strings.Contains(text, p) {
				t.Fatalf("%q is in %s", p, q)
			}
		}
	}
	// what is kept: the names and types for the placeholder, the image events without content
	var host string
	if err := conn.QueryRow(context.Background(), `SELECT (message->'host')::text FROM thread_messages WHERE run_id = $1 AND message->>'role' = 'user'`, id).Scan(&host); err != nil || !strings.Contains(host, "photo.png") {
		t.Fatalf("%q %v", host, err)
	}
	_, events, _ := e.sse("GET", "/v1/runs/"+id+"/events", "carol", nil)
	b, _ := json.Marshal(events)
	if !strings.Contains(string(b), "idp.host/image.shown") || strings.Contains(string(b), "removed\":null") {
		t.Fatalf("%s", b)
	}
	var sealed []byte
	if err := conn.QueryRow(context.Background(), `SELECT file_tickets FROM runs WHERE id = $1`, id).Scan(&sealed); err != nil || sealed != nil {
		t.Fatalf("the tickets outlive the run: %v %v", len(sealed), err)
	}
	// the level the ticket claims is screened with the descriptor's: "fake" is outside the enterprise and the ceiling is internal, so the image of
	// a ticket that says confidential is withheld, and is never fetched or shown
	hits := viewHits.Load()
	secret := "eyJhbGciOiJFUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(`{"tenant_id":"`+e.tenantA+`","kind":"view","file":"img-2","run":"run-img-2","sensitivity":"confidential"}`)) + ".c2ln"
	body2 := runBody("thr-img-2", "what is this one?")
	body2["runId"] = "run-img-2"
	body2["forwardedProps"] = map[string]any{"idp.host/attachments": []any{map[string]any{"ref": "img-2", "name": "secret.png", "mediaType": "image/png", "size": len(data),
		"sha256": hex.EncodeToString(sum[:]), "ticket": readTicket, "viewTicket": secret, "sensitivity": "internal"}}}
	r2 := e.must(202, "POST", "/v1/agents/seer/runs", "carol", body2, "Idempotency-Key", "img-3")
	e.drive()
	_, ev2, _ := e.sse("GET", "/v1/runs/"+r2["runId"].(string)+"/events", "carol", nil)
	b2, _ := json.Marshal(ev2)
	if !strings.Contains(string(b2), "idp.host/attachment.withheld") || strings.Contains(string(b2), "idp.host/image.shown") || viewHits.Load() != hits {
		t.Fatalf("the image above the ceiling was fetched or shown (%d fetches): %s", viewHits.Load()-hits, b2)
	}
	// a later run of the thread sees a placeholder and fetches nothing
	next := runBody("thr-img", "and the colour?")
	e.must(202, "POST", "/v1/agents/seer/runs", "carol", next, "Idempotency-Key", "img-2")
	e.drive()
	last := e.model.Bodies()
	if strings.Contains(last[len(last)-1], "image_url") {
		t.Fatal("a later run was sent the image again")
	}
}

func imagePolicy() model.ImagePolicy { return model.ImagePolicy{Vision: true}.WithDefaults() }
