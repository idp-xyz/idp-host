package api

// The refresh of a surface's data and the member's own parameter (platform docs/adr/surface-refresh-design.md; ADR-0001 D313 onward): synchronous, for
// the run's owner, with the owner's fresh credential, and without a run, a model or a worker. What a member sets goes to the data tool and into the
// one stored row: into no thread message, so no later turn can send it to a model.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"idp-host/adapters/identity"
	"idp-host/adapters/store/postgres"
	"idp-host/internal/authorization"
	"idp-host/internal/run"
	"idp-host/internal/structout"
	"idp-host/internal/transport"
)

// The bounds of a refresh (D317).
const (
	surfaceRefreshTimeout = 45 * time.Second // everything: the delegation, the tool list, the fetches (10 s each, 30 s together) and the write
	surfaceSetBytes       = 4 << 10          // the longest request body
	surfaceSetDepth       = 2                // {"set": {path: scalar}}
	surfacesInFlight      = 2                // of one member, counted in the database
	refreshesPerMinute    = 20               // of one member, counted in this process: N replicas allow N times as many
	refreshesInProgress   = 2                // requests of one member, whatever their surfaces, in this process: N replicas allow N times as many
)

// The codes of the refusals that are not already codes of the API or of a run.
const (
	codeSurfaceUnavailable = "surface.refresh_unavailable"
	codeSurfaceSet         = "surface.set_invalid"
	codeSurfaceSuperseded  = "superseded"
)

// surfaceOutcome is how a refresh ended: a fixed word for the metric, the operator's class, and the answer when it was refused.
type surfaceOutcome struct {
	outcome string // ok | not_found | unavailable | set_invalid | rate_limited | credential | source_unusable | fetch_failed | superseded | gone | error
	source  string
	class   string
	err     error
}

func surfaceUnavailable(class string) *surfaceOutcome {
	return &surfaceOutcome{outcome: "unavailable", class: class, err: transport.Fail(http.StatusConflict, codeSurfaceUnavailable, "this view can no longer be refreshed; ask again for a new one")}
}

func surfaceSetInvalid(class string) *surfaceOutcome {
	return &surfaceOutcome{outcome: "set_invalid", class: class, err: transport.Fail(http.StatusUnprocessableEntity, codeSurfaceSet, "the values cannot be set on this view ("+class+")")}
}

func surfaceTooMany(class string) *surfaceOutcome {
	return &surfaceOutcome{outcome: "rate_limited", class: class, err: transport.Fail(http.StatusTooManyRequests, "QUOTA_EXCEEDED", "too many refreshes; try again shortly")}
}

func surfaceCredential() *surfaceOutcome {
	return &surfaceOutcome{outcome: "credential", class: "credential", err: transport.Fail(http.StatusForbidden, "DELEGATION_REFUSED", "the authorization server refused to delegate the caller to this host")}
}

func surfaceFetchFailed(source, class string) *surfaceOutcome {
	return &surfaceOutcome{outcome: "fetch_failed", source: source, class: class, err: transport.Fail(http.StatusBadGateway, run.FailSurfaceFetch, "the data for this view could not be loaded")}
}

func (a *API) refreshSurface(r *http.Request, p authorization.Principal) (int, any, error) {
	limit := a.SurfaceRefreshTimeout
	if limit <= 0 {
		limit = surfaceRefreshTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	view, out := a.surfaceRefresh(ctx, r, p, limit)
	if out.outcome == "error" && ctx.Err() != nil { // the time ran out in a step that has no answer of its own
		out = surfaceFetchFailed("", "timeout")
	}
	if a.surfaceRefreshes != nil {
		a.surfaceRefreshes.Inc(out.outcome)
	}
	attrs := []any{"outcome", out.outcome, "class", out.class, "source", out.source}
	if out.outcome != "not_found" { // an id that is not this member's is whatever the caller wrote
		attrs = append(attrs, "run", r.PathValue("id"))
	}
	a.Log.Info("surface refresh", attrs...)
	if out.err != nil {
		return 0, nil, out.err
	}
	return http.StatusOK, view, nil
}

// surfaceRefresh is the seven steps of the design (2.1), in its order: who asks is settled before anything else is said, and everything that needs no
// data is settled before an attempt is claimed.
func (a *API) surfaceRefresh(ctx context.Context, r *http.Request, p authorization.Principal, limit time.Duration) (*run.SurfaceView, *surfaceOutcome) {
	failed := func(err error) (*run.SurfaceView, *surfaceOutcome) {
		return nil, &surfaceOutcome{outcome: "error", class: "internal", err: err}
	}
	runID := r.PathValue("id")
	// 1. the run's owner, and nobody else: never ownerScope, which lets an administrator through (D315)
	sr, err := a.Store.SurfaceRun(ctx, p.Tenant, p.Subject, runID)
	if se := new(postgres.Error); errors.As(err, &se) && se.Code == "NOT_FOUND" {
		return nil, &surfaceOutcome{outcome: "not_found", class: "not_found", err: err}
	} else if err != nil {
		return failed(err)
	}
	// not a step of the design's: two requests of a member at a time, so that overlapping refreshes of one surface, which are one surface in flight to
	// the database, cannot pile up requests and upstream calls (D317)
	key := p.Tenant + "\x00" + p.Subject
	if !a.refreshing.take(key) {
		return nil, surfaceTooMany("in_progress")
	}
	defer a.refreshing.give(key)
	// 2. a finished surface of a member's own run
	if sr.Run.Status != run.StatusCompleted || !sr.Run.SurfaceRefreshable() || sr.Graph == nil {
		return nil, surfaceUnavailable("run")
	}
	// 3. its release is approved, opens today and is still the agent's (D316)
	if sr.Release == nil || !sr.Current || a.Surfaces == nil {
		return nil, surfaceUnavailable("release")
	}
	// 4. the stored graph is checked again; then what the member sets, with what they set before
	surface, err := a.Surfaces.OpenSurface(sr.Release, *sr.Graph)
	if err != nil {
		return nil, surfaceUnavailable("graph")
	}
	sent, class := decodeSurfaceSet(r)
	if class != "" {
		return nil, surfaceSetInvalid(class)
	}
	inputs := map[string]bool{}
	for _, in := range surface.Inputs() {
		inputs[in.Path] = true
	}
	set := map[string]any{}
	if sr.Last != nil {
		for path, v := range sr.Last.Set {
			set[path] = v
		}
	}
	for path, v := range sent {
		switch {
		case !inputs[path]: // also for a null, which EII takes for "not set" whatever its path is
			return nil, surfaceSetInvalid("not an input")
		case v == nil:
			delete(set, path)
		default:
			set[path] = v
		}
	}
	if bad := surface.CheckSet(set); bad != nil {
		if len(sent) == 0 { // what was accepted before no longer is: the Spec has changed, not the member
			return nil, surfaceUnavailable("stored set")
		}
		class := "stage " + bad["stage"].(string)
		if kind, ok := bad["kind"].(string); ok {
			class += ", kind " + kind
		}
		return nil, surfaceSetInvalid(class)
	}
	// 5. the attempt
	if !a.refreshRate.allow(key, time.Now()) {
		return nil, surfaceTooMany("per_minute")
	}
	attempt, err := a.Store.ClaimSurfaceRefresh(ctx, p.Tenant, p.Subject, runID, limit, surfacesInFlight)
	switch {
	case errors.Is(err, postgres.ErrSurfaceBusy):
		return nil, surfaceTooMany("in_flight")
	case errors.Is(err, postgres.ErrSurfaceGone):
		return nil, surfaceGone()
	case err != nil:
		return failed(err)
	}
	saved := false
	defer func() {
		if saved {
			return
		}
		ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := a.Store.EndSurfaceRefresh(ectx, p.Tenant, runID, attempt); err != nil {
			a.Log.Warn("a surface refresh stays in flight until it runs out", "run", runID, "error", err)
		}
	}()
	// 6. the data, as the member who asks: the credential is delegated now, stays in this request's memory and is written nowhere
	bearer := ""
	auth, ok := a.Gateways[surface.Gateway()]
	if !ok {
		return nil, &surfaceOutcome{outcome: "source_unusable", class: "no_gateway", err: transport.Fail(http.StatusConflict, run.FailSurfaceSource, "a data source of this view cannot be used on this host")}
	}
	if auth.Exchanger != nil {
		tok, _ := identity.Bearer(r)
		cred, err := a.delegate(ctx, auth, tok)
		if err != nil {
			if ctx.Err() != nil {
				return nil, surfaceFetchFailed("", "timeout")
			}
			return nil, surfaceCredential()
		}
		bearer = cred.AccessToken
	}
	rendered, err := surface.Render(ctx, p.Tenant, runID, set, bearer)
	if err != nil {
		var se *run.SurfaceError
		switch {
		case !errors.As(err, &se):
			return failed(err)
		case se.Code == run.FailCredential:
			return nil, surfaceCredential()
		case se.Code == run.FailSurfaceSource:
			return nil, &surfaceOutcome{outcome: "source_unusable", source: se.Source, class: se.Class, err: transport.Fail(http.StatusConflict, se.Code, se.Message)}
		}
		return nil, surfaceFetchFailed(se.Source, se.Class)
	}
	// 7. written only by the newest attempt, and only while the run is still there
	view := &run.SurfaceView{}
	if view.Snapshot, err = json.Marshal(rendered.Snapshot); err != nil {
		return failed(err)
	}
	if view.Bound, err = json.Marshal(rendered.Bound); err != nil {
		return failed(err)
	}
	at, err := a.Store.SaveSurfaceRefresh(ctx, p.Tenant, p.Subject, runID, attempt, postgres.SurfaceRefresh{Set: set, Snapshot: view.Snapshot, Bound: view.Bound})
	switch {
	case errors.Is(err, postgres.ErrSurfaceGone):
		return nil, surfaceGone()
	case errors.Is(err, postgres.ErrSurfaceSuperseded):
		return nil, &surfaceOutcome{outcome: "superseded", class: "superseded", err: transport.Fail(http.StatusConflict, codeSurfaceSuperseded, "a newer refresh of this view was started")}
	case err != nil:
		return failed(err)
	}
	saved = true
	view.AsOf = at.UTC()
	return view, &surfaceOutcome{outcome: "ok", class: "ok"}
}

func surfaceGone() *surfaceOutcome {
	return &surfaceOutcome{outcome: "gone", class: "gone", err: transport.Fail(http.StatusGone, "GONE", "the conversation was deleted")}
}

// decodeSurfaceSet reads the body, {"set": {path: value or null}} with set left out for "as before", and says with a fixed word what is wrong with it.
// structout refuses what a lenient reader would take (a repeated key, text after the value, a deeper value), but writes 30.0 as 30; the numbers are
// therefore read once more as they were written, for EII to hold an integer to its spelling.
func decodeSurfaceSet(r *http.Request) (map[string]any, string) {
	body, err := transport.ReadBounded(r.Body, surfaceSetBytes)
	if err != nil {
		return nil, "body"
	}
	doc, err := structout.Parse(body, surfaceSetBytes, surfaceSetDepth)
	if err != nil {
		return nil, "body"
	}
	top, ok := doc.Tree.(map[string]any)
	if !ok {
		return nil, "body"
	}
	for key, v := range top {
		if _, object := v.(map[string]any); key != "set" || !object {
			return nil, "body"
		}
	}
	var in map[string]map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, "body"
	}
	return in["set"], ""
}

// readSurface is GET /v1/runs/{id}/surface: the last refresh, for the owner. It needs no release and no gateway: what was stored stays readable (D318).
func (a *API) readSurface(r *http.Request, p authorization.Principal) (int, any, error) {
	last, err := a.Store.SurfaceRefreshed(r.Context(), p.Tenant, p.Subject, r.PathValue("id"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, &run.SurfaceView{Snapshot: last.Snapshot, Bound: last.Bound, AsOf: last.RefreshedAt.UTC()}, nil
}

// inProgress counts the refresh requests of each member that are being served.
type inProgress struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *inProgress) take(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[key] >= refreshesInProgress {
		return false
	}
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[key]++
	return true
}

func (c *inProgress) give(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[key]--; c.n[key] <= 0 {
		delete(c.n, key)
	}
}

// minuteRate allows each key refreshesPerMinute events in any minute.
type minuteRate struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

func (m *minuteRate) allow(key string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = map[string][]time.Time{}
	}
	since := now.Add(-time.Minute)
	if len(m.seen) > 1000 { // members who have stopped refreshing are forgotten
		for k, at := range m.seen {
			if at[len(at)-1].Before(since) {
				delete(m.seen, k)
			}
		}
	}
	at := m.seen[key]
	for len(at) > 0 && at[0].Before(since) {
		at = at[1:]
	}
	if len(at) >= refreshesPerMinute {
		m.seen[key] = at
		return false
	}
	m.seen[key] = append(at, now)
	return true
}
