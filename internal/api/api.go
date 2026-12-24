// Package api is the HOST's HTTP surface (ADR-0001 D6): the administrative REST API for agents and
// releases, the user REST API for sessions, threads, runs and confirmations, the AG-UI endpoint,
// and the event stream every run exposes. Every request is authenticated with a bearer token;
// tenant isolation is the database's (RLS bound to the principal's tenant).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"idp-host/adapters/identity"
	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/authorization"
	"idp-host/internal/canonical"
	"idp-host/internal/cmiclient"
	"idp-host/internal/credential"
	"idp-host/internal/mcpclient"
	"idp-host/internal/model"
	"idp-host/internal/observability"
	"idp-host/internal/run"
	"idp-host/internal/transport"
)

// MaxBody bounds request bodies.
const MaxBody = 4 << 20

// Verifier authenticates bearer tokens.
type Verifier interface {
	Verify(ctx context.Context, token string) (authorization.Principal, error)
}

// GatewayAuth decides how a run obtains its gateway credential.
type GatewayAuth struct {
	// Exchanger performs the delegation; nil means the gateway is called with a static credential
	// configured on the worker side and the run carries none.
	Exchanger *credential.Exchanger
	// ActorToken sends the HOST's own token as actor_token (Keycloak's delegation profile).
	ActorToken bool
	// Endpoint, Client and StaticBearer let the HOST read the gateway's tool catalogue when a run is created, to see which
	// tools the gateway marks as sending content outside the enterprise (D51). Without a Client the catalogue cannot be
	// read, and a release that has tools of this gateway counts as outward unless the operator's patterns already say so.
	Endpoint     string
	Client       *mcpclient.Client
	StaticBearer string
}

// API serves the HOST.
type API struct {
	Store *postgres.Store
	// Eraser runs thread deletion and subject erasure under the erasure database role (H6); nil: those routes answer 503.
	Eraser    *postgres.Eraser
	Auth      Verifier
	Gateways  map[string]GatewayAuth // by gateway name as the release refers to it
	Providers []string
	// Files decides which attachments a run gets when its release may use an external model (D43).
	Files FilePolicy
	// PublicResultTools are the gateways' patterns of the tools whose results are public web content, by gateway name (D348): a new run on a thread whose earlier runs called
	// any other tool starts as one that has read internal data.
	PublicResultTools map[string][]string
	// CMI resolves context packages for runs whose release asks for them (D32); nil disables.
	CMI     *cmiclient.Client
	CMIAuth GatewayAuth // how the HOST obtains the caller's CMI credential; APIKey when static
	CMIKey  string
	// CMIToken is the HOST's own credential for the CMI, minted and refreshed by itself (D36); set
	// instead of CMIKey, which is a token that stops working when it expires.
	CMIToken func(context.Context) (string, error)
	// Rewriter makes the managed model call that rewrites the first question of a thread with earlier turns (D66); nil: no
	// rewrite is made whatever the release says. The harness implements it.
	Rewriter cmiclient.Rewriter
	// MemberRoles are the roles of the people who use the HOST as themselves (IDP_HOST_MEMBER_ROLES). Only a principal that holds one
	// of them gets a member credential for the CMI kept with its run and the knowledge tools (D68); with none configured nobody does,
	// so that a service account that can read every personal base never reaches it through these tools.
	MemberRoles []string
	// OutputSettings is what the configuration says about each provider's models (D127, D129): the compile and the activation of a release with
	// structured output hold the provider view of its schema against the limits each candidate declares. nil: no provider declares any.
	OutputSettings map[string]model.ProviderSettings
	Log            *slog.Logger
	Metrics        *observability.Metrics
	Version        string

	// StreamPoll is how often the event stream polls the store (default 150 ms).
	StreamPoll time.Duration
	// StreamKeepAlive is the keep-alive comment interval (default 15 s).
	StreamKeepAlive time.Duration
	// CatalogueTimeout bounds each tools/list a run's creation makes (D51); default 8 s.
	CatalogueTimeout time.Duration
	// CreateBudget bounds the outside calls of one run's creation together (D329, IDP_HOST_CREATE_BUDGET); default DefaultCreateBudget.
	CreateBudget time.Duration
	// Surfaces renders a stored surface again for the member who owns it (D313); nil: this host refreshes none. The harness implements it.
	Surfaces run.SurfaceRefresher
	// SurfaceRefreshTimeout bounds one refresh as a whole (default 45 s, D317). Only tests set it.
	SurfaceRefreshTimeout time.Duration

	actorMu    chan struct{}
	actorToken *credential.Token
	quota      *observability.CounterVec

	surfaceRefreshes *observability.CounterVec
	runMessages      *observability.CounterVec // D405
	refreshRate      minuteRate
	refreshing       inProgress
}

func quotaKind(message string) string {
	if strings.Contains(message, "concurrent") {
		return "concurrency"
	}
	return "budget"
}

type ctxKey int

const principalKey ctxKey = 1

func principalOf(r *http.Request) authorization.Principal {
	p, _ := r.Context().Value(principalKey).(authorization.Principal)
	return p
}

// unauthenticated paths: liveness, readiness and version carry no tenant data.
var open = map[string]bool{"/healthz": true, "/readyz": true, "/version": true}

func (a *API) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		tok, err := identity.Bearer(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			transport.WriteProblem(w, transport.Fail(http.StatusUnauthorized, "UNAUTHENTICATED", "bearer token required"))
			return
		}
		p, err := a.Auth.Verify(r.Context(), tok)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			transport.WriteProblem(w, transport.Fail(http.StatusUnauthorized, "UNAUTHENTICATED", "invalid token"))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	})
}

type handler func(r *http.Request, p authorization.Principal) (int, any, error)

func (a *API) role(role string, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalOf(r)
		if role != "" && !p.Has(role) && !(role == authorization.RoleUser && p.Has(authorization.RoleAdmin)) {
			transport.WriteProblem(w, transport.Fail(http.StatusForbidden, "FORBIDDEN", "role "+role+" required"))
			return
		}
		status, body, err := h(r, p)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		if body == nil {
			w.WriteHeader(status)
			return
		}
		transport.WriteJSON(w, status, body)
	}
}

func (a *API) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var se *postgres.Error
	var pb *transport.Problem
	switch {
	case errors.As(err, &pb):
	case errors.As(err, &se):
		status := map[string]int{"NOT_FOUND": 404, "CONFLICT": 409, "FORBIDDEN": 403, "INVALID": 422, "GONE": 410, "QUOTA_EXCEEDED": 429, "EVALUATION_REQUIRED": 409, "UNAVAILABLE": 503,
			"RUN_ENDED": 409, "RUN_ENDING": 409, "MESSAGE_NOT_TAKEN": 409, "MESSAGE_LIMIT": 409}[se.Code] // D400
		if se.Code == "QUOTA_EXCEEDED" && a.quota != nil {
			a.quota.Inc(quotaKind(se.Message))
		}
		if status == 0 {
			status = 500
		}
		pb = transport.Fail(status, se.Code, se.Message)
	default:
		a.Log.Error("request failed", "method", r.Method, "route", routePattern(r), "error", err, "trace", observability.TraceID(r.Context()))
		pb = transport.Fail(http.StatusInternalServerError, "INTERNAL", "internal error")
	}
	transport.WriteProblem(w, pb)
}

func decode(r *http.Request, v any) error {
	if err := readDocument(r, v, (*json.Decoder).DisallowUnknownFields); err != nil {
		return transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "invalid JSON body: "+err.Error())
	}
	return nil
}

// readDocument decodes the JSON document of a request's body and reads the body to its end (D337). A decoder stops where the document does; net/http looks out
// for a client that leaves only once a body was read to its end, so the context of a request that went on from the document alone, the last chunk of its body
// on its way, would outlive its client. What follows the document is passed over, and MaxBody is the bound of the whole body.
func readDocument(r *http.Request, v any, options ...func(*json.Decoder)) error {
	body := http.MaxBytesReader(nil, r.Body, MaxBody)
	dec := json.NewDecoder(body)
	for _, o := range options {
		o(dec)
	}
	if err := dec.Decode(v); err != nil {
		return err
	}
	_, err := io.Copy(io.Discard, body)
	return err
}

// Handler builds the router.
func (a *API) Handler() http.Handler {
	if a.Log == nil {
		a.Log = slog.Default()
	}
	if a.StreamPoll == 0 {
		a.StreamPoll = 150 * time.Millisecond
	}
	if a.StreamKeepAlive == 0 {
		a.StreamKeepAlive = 15 * time.Second
	}
	if a.actorMu == nil {
		a.actorMu = make(chan struct{}, 1)
	}
	if a.Metrics != nil {
		a.quota = a.Metrics.Counter("idp_host_quota_rejections_total", "Run requests refused by tenant governance, by kind.", "kind")
		a.surfaceRefreshes = a.Metrics.Counter("idp_host_surface_refresh_total", "Refreshes of a surface's data (D319), by outcome.", "outcome")
		a.runMessages = a.Metrics.RunMessages()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := a.Store.Pool.Ping(ctx); err != nil {
			transport.WriteProblem(w, transport.Fail(http.StatusServiceUnavailable, "NOT_READY", "database unreachable"))
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		transport.WriteJSON(w, 200, map[string]any{"service": "idp-host", "version": a.Version})
	})

	admin := authorization.RoleAdmin
	mux.Handle("GET /api/v1/providers", a.role(admin, func(*http.Request, authorization.Principal) (int, any, error) {
		return 200, map[string]any{"providers": a.Providers}, nil
	}))
	mux.Handle("POST /api/v1/agents", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Name        string           `json:"name"`
			DisplayName string           `json:"displayName"`
			Definition  agent.Definition `json:"definition"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.CreateAgent(r.Context(), p.Tenant, in.Name, in.DisplayName, in.Definition, p.Subject)
		return http.StatusCreated, out, err
	}))
	mux.Handle("GET /api/v1/agents", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListAgents(r.Context(), p.Tenant)
		return 200, map[string]any{"agents": out}, err
	}))
	mux.Handle("GET /api/v1/agents/{ref}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetAgent(r.Context(), p.Tenant, r.PathValue("ref"))
		return 200, out, err
	}))
	mux.Handle("PATCH /api/v1/agents/{ref}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			DisplayName *string           `json:"displayName"`
			Definition  *agent.Definition `json:"definition"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.UpdateAgent(r.Context(), p.Tenant, r.PathValue("ref"), in.DisplayName, in.Definition, p.Subject)
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/agents/{ref}/releases", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		ag, err := a.Store.GetAgent(r.Context(), p.Tenant, r.PathValue("ref"))
		if err != nil {
			return 0, nil, err
		}
		views, err := model.CheckOutput(a.OutputSettings, ag.Definition) // D129: the provider view of the schema, for every candidate, before the release exists
		if err != nil {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
		}
		out, err := a.Store.CreateRelease(r.Context(), p.Tenant, r.PathValue("ref"), p.Subject, func(d *agent.Document) error { return model.CheckThinking(a.OutputSettings, d) }) // D174
		if err != nil || len(views) == 0 {
			return http.StatusCreated, out, err
		}
		return http.StatusCreated, struct {
			*postgres.Release
			OutputViews []model.CandidateView `json:"outputViews"`
		}{out, views}, nil
	}))
	mux.Handle("GET /api/v1/agents/{ref}/releases", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListReleases(r.Context(), p.Tenant, r.PathValue("ref"))
		return 200, map[string]any{"releases": out}, err
	}))
	mux.Handle("POST /api/v1/agents/{ref}/set-current", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			ReleaseID string `json:"releaseId"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.SetCurrentRelease(r.Context(), p.Tenant, r.PathValue("ref"), in.ReleaseID, p.Subject)
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/releases/{id}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetRelease(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/releases/{id}/envelope", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetEnvelope(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/releases/{id}/approve", a.role(authorization.RoleApprover, func(r *http.Request, p authorization.Principal) (int, any, error) {
		if rel, err := a.Store.GetRelease(r.Context(), p.Tenant, r.PathValue("id")); err == nil {
			var doc agent.Document
			if dec := json.NewDecoder(bytes.NewReader(rel.Document)); dec.Decode(&doc) == nil {
				// activation: the configuration may have changed since the release was compiled
				if doc.Definition.Output != nil {
					if _, err := model.CheckOutput(a.OutputSettings, doc.Definition); err != nil {
						return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
					}
				}
				if err := model.CheckThinking(a.OutputSettings, &doc); err != nil { // D174
					return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
				}
			}
		}
		out, err := a.Store.ApproveRelease(r.Context(), p.Tenant, r.PathValue("id"), p.Subject)
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/releases/{id}/evaluate", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		// ADR-0001 D26: the evaluation runs are ordinary runs of the candidate release, owned by the
		// evaluator; they need the same gateway credential a run of theirs would
		rel, err := a.Store.GetRelease(r.Context(), p.Tenant, r.PathValue("id"))
		if err != nil {
			return 0, nil, err
		}
		var doc agent.Document
		if err := json.Unmarshal(rel.Document, &doc); err != nil {
			return 0, nil, transport.Fail(http.StatusGone, "GONE", "release document is corrupt")
		}
		var cred *credential.Token
		if gw := doc.Effective().Tools.Gateway; needsGatewayCredential(&doc, true) && gw != "" {
			auth, ok := a.Gateways[gw]
			if !ok {
				return 0, nil, transport.Fail(http.StatusConflict, "CONFLICT", "gateway "+gw+" is not configured on this host")
			}
			if auth.Exchanger != nil {
				tok, _ := identity.Bearer(r)
				if cred, err = a.delegate(r.Context(), auth, tok); err != nil {
					return 0, nil, transport.Fail(http.StatusForbidden, "DELEGATION_REFUSED", "the authorization server refused to delegate the caller to this host")
				}
			}
		}
		out, err := a.Store.CreateEvaluation(r.Context(), p.Tenant, rel.ID, p.Subject, cred)
		return http.StatusAccepted, out, err
	}))
	mux.Handle("GET /api/v1/releases/{id}/evaluations", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListEvaluations(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, map[string]any{"evaluations": out}, err
	}))
	mux.Handle("GET /api/v1/evaluations/{id}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetEvaluation(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/releases/{id}/reject", a.role(authorization.RoleApprover, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.RejectRelease(r.Context(), p.Tenant, r.PathValue("id"), p.Subject, in.Reason)
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/skills", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Name        string                `json:"name"`
			DisplayName string                `json:"displayName"`
			Definition  agent.SkillDefinition `json:"definition"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.CreateSkill(r.Context(), p.Tenant, in.Name, in.DisplayName, in.Definition, p.Subject)
		return http.StatusCreated, out, err
	}))
	mux.Handle("GET /api/v1/skills", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListSkills(r.Context(), p.Tenant)
		return 200, map[string]any{"skills": out}, err
	}))
	mux.Handle("GET /api/v1/skills/{ref}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetSkill(r.Context(), p.Tenant, r.PathValue("ref"))
		return 200, out, err
	}))
	mux.Handle("PATCH /api/v1/skills/{ref}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			DisplayName *string                `json:"displayName"`
			Definition  *agent.SkillDefinition `json:"definition"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.UpdateSkill(r.Context(), p.Tenant, r.PathValue("ref"), in.DisplayName, in.Definition, p.Subject)
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/skills/{ref}/releases", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.CreateSkillRelease(r.Context(), p.Tenant, r.PathValue("ref"), p.Subject)
		return http.StatusCreated, out, err
	}))
	mux.Handle("GET /api/v1/skills/{ref}/releases", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListSkillReleases(r.Context(), p.Tenant, r.PathValue("ref"))
		return 200, map[string]any{"releases": out}, err
	}))
	mux.Handle("POST /api/v1/skills/{ref}/set-current", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			ReleaseID string `json:"releaseId"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.SetCurrentSkillRelease(r.Context(), p.Tenant, r.PathValue("ref"), in.ReleaseID, p.Subject)
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/skill-releases/{id}", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetSkillRelease(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/skill-releases/{id}/approve", a.role(authorization.RoleApprover, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ApproveSkillRelease(r.Context(), p.Tenant, r.PathValue("id"), p.Subject)
		return 200, out, err
	}))
	mux.Handle("POST /api/v1/skill-releases/{id}/reject", a.role(authorization.RoleApprover, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.RejectSkillRelease(r.Context(), p.Tenant, r.PathValue("id"), p.Subject, in.Reason)
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/policy", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetPolicy(r.Context(), p.Tenant)
		return 200, out, err
	}))
	mux.Handle("PUT /api/v1/policy", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in postgres.Policy
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.SetPolicy(r.Context(), p.Tenant, in, p.Subject)
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/usage", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetUsage(r.Context(), p.Tenant)
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/audit", a.role(admin, func(r *http.Request, p authorization.Principal) (int, any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListAudit(r.Context(), p.Tenant, limit)
		return 200, map[string]any{"events": out}, err
	}))

	// H6 (design 3): subject erasure. Only the eraser role (which reads nothing else); four eyes; idempotent; the response shape is the CMI's.
	eraser := authorization.RoleEraser
	mux.Handle("POST /api/v1/erasures", a.role(eraser, func(r *http.Request, p authorization.Principal) (int, any, error) {
		if a.Eraser == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "UNAVAILABLE", "erasure is not configured on this host")
		}
		var in struct {
			Subject string `json:"subject"`
			Reason  string `json:"reason"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, created, err := a.Eraser.RequestErasure(r.Context(), p.Tenant, p.Subject, in.Subject, in.Reason, r.Header.Get("Idempotency-Key"))
		if err != nil {
			return 0, nil, err
		}
		if created {
			return http.StatusCreated, out, nil
		}
		return 200, out, nil
	}))
	mux.Handle("POST /api/v1/erasures/{id}/approve", a.role(eraser, func(r *http.Request, p authorization.Principal) (int, any, error) {
		if a.Eraser == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "UNAVAILABLE", "erasure is not configured on this host")
		}
		out, err := a.Eraser.ApproveErasure(r.Context(), p.Tenant, p.Subject, r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("GET /api/v1/erasures/{id}", a.role(eraser, func(r *http.Request, p authorization.Principal) (int, any, error) {
		if a.Eraser == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "UNAVAILABLE", "erasure is not configured on this host")
		}
		out, err := a.Eraser.GetErasure(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}))

	user := authorization.RoleUser
	mux.Handle("POST /v1/sessions", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Title string `json:"title"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.CreateSession(r.Context(), p.Tenant, p.Subject, in.Title)
		return http.StatusCreated, out, err
	}))
	mux.Handle("GET /v1/sessions", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListSessions(r.Context(), p.Tenant, p.Subject)
		return 200, map[string]any{"sessions": out}, err
	}))
	mux.Handle("GET /v1/sessions/{id}", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetSession(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("POST /v1/threads", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			ThreadID  string `json:"threadId"`
			SessionID string `json:"sessionId"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.CreateThread(r.Context(), p.Tenant, p.Subject, in.ThreadID, in.SessionID)
		return http.StatusCreated, out, err
	}))
	mux.Handle("GET /v1/threads/{id}", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetThread(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("GET /v1/threads/{id}/messages", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListMessages(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, map[string]any{"messages": agui.WithoutHost(out)}, err
	}))
	mux.Handle("GET /v1/threads/{id}/runs", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListRuns(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, map[string]any{"runs": out}, err
	}))
	mux.Handle("DELETE /v1/threads/{id}", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		// H6 (design 5.2): the member deletes their own conversation tree, synchronously. Always the caller's own thread (an administrator
		// too): a thread that is not theirs, not there or in another tenant is one and the same 404.
		if a.Eraser == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "UNAVAILABLE", "deletion is not configured on this host")
		}
		if err := a.Eraser.DeleteThread(r.Context(), p.Tenant, p.Subject, r.PathValue("id")); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, nil
	}))
	mux.Handle("POST /v1/agents/{ref}/runs", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in agui.RunAgentInput
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			key = in.RunID
		}
		out, replayed, err := a.createRun(r, p, r.PathValue("ref"), key, in)
		if err != nil {
			return 0, nil, err
		}
		if replayed {
			return 200, out, nil
		}
		return http.StatusAccepted, out, nil
	}))
	mux.Handle("GET /v1/runs/{id}", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetRun(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("GET /v1/runs/{id}/subruns", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListChildRuns(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, map[string]any{"runs": out}, err
	}))
	mux.Handle("GET /v1/runs/{id}/tool-calls", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ToolCalls(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, map[string]any{"toolCalls": out}, err
	}))
	mux.Handle("POST /v1/runs/{id}/tool-calls/{call}/decide", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Decision string `json:"decision"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.DecideToolCall(r.Context(), p.Tenant, p.Subject, r.PathValue("id"), r.PathValue("call"), in.Decision)
		return 200, out, err
	}))
	mux.Handle("POST /v1/runs/{id}/messages", a.role(user, a.addMessage)) // D400
	mux.Handle("POST /v1/runs/{id}/cancel", a.role(user, func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.CancelRun(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"))
		return 200, out, err
	}))
	mux.Handle("GET /v1/runs/{id}/events", a.authOnly(func(w http.ResponseWriter, r *http.Request, p authorization.Principal) {
		if !p.Has(user) && !p.Has(admin) {
			transport.WriteProblem(w, transport.Fail(http.StatusForbidden, "FORBIDDEN", "role "+user+" required"))
			return
		}
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		if id := r.Header.Get("Last-Event-ID"); id != "" {
			if v, err := strconv.ParseInt(id, 10, 64); err == nil {
				after = v
			}
		}
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			a.stream(w, r, p.Tenant, ownerScope(p), r.PathValue("id"), after)
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.Events(r.Context(), p.Tenant, ownerScope(p), r.PathValue("id"), after, limit)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		transport.WriteJSON(w, 200, map[string]any{"events": out})
	}))
	mux.Handle("POST /v1/runs/{id}/surface/refresh", a.role(user, a.refreshSurface))
	mux.Handle("GET /v1/runs/{id}/surface", a.role(user, a.readSurface))
	mux.Handle("POST /ag-ui/agents/{ref}", a.authOnly(func(w http.ResponseWriter, r *http.Request, p authorization.Principal) {
		if !p.Has(user) && !p.Has(admin) {
			transport.WriteProblem(w, transport.Fail(http.StatusForbidden, "FORBIDDEN", "role "+user+" required"))
			return
		}
		var in agui.RunAgentInput
		if err := decode(r, &in); err != nil {
			a.writeError(w, r, err)
			return
		}
		key := in.RunID
		if key == "" {
			key = "agui-" + strings.ReplaceAll(newUUID(), "-", "")
		}
		out, _, err := a.createRun(r, p, r.PathValue("ref"), key, in)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		w.Header().Set("X-Run-Id", out.ID)
		a.stream(w, r, p.Tenant, ownerScope(p), out.ID, 0)
	}))
	a.a2aRoutes(mux)
	var h http.Handler = a.authenticate(observability.RecordRoute(mux))
	if a.Metrics != nil {
		h = observability.HTTPMetrics(a.Metrics, "idp_host", h)
	}
	return h
}

func (a *API) authOnly(h func(http.ResponseWriter, *http.Request, authorization.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h(w, r, principalOf(r)) }
}

// ownerScope: users see their own objects, administrators every object of the tenant.
func ownerScope(p authorization.Principal) string {
	if p.Has(authorization.RoleAdmin) {
		return ""
	}
	return p.Subject
}

// needsGatewayCredential says whether a run of the release is given the caller's gateway credential: it has tools, or it is a surface release, whose
// data tools the HOST calls for the member (D301). An evaluation run of a surface release is the evaluator's and fetches nothing (D305).
func needsGatewayCredential(doc *agent.Document, evaluation bool) bool {
	if len(doc.Effective().Tools.Allow) > 0 {
		return true
	}
	o := doc.Definition.Output
	return !evaluation && o != nil && o.Surface != nil
}

// createRun validates the request, obtains the gateway credential the run needs and queues it.
func (a *API) createRun(r *http.Request, p authorization.Principal, ref, key string, in agui.RunAgentInput) (*run.Run, bool, error) {
	if err := in.Validate(); err != nil {
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
	}
	if len(in.Messages) == 0 {
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "messages are required")
	}
	opts, err := run.ParseOptions(in.ForwardedProps)
	if err != nil {
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
	}
	ag, err := a.Store.GetAgent(r.Context(), p.Tenant, ref)
	if err != nil {
		return nil, false, err
	}
	releaseID := ""
	if opts.ReleaseDigest != "" {
		if releaseID, err = a.Store.ReleaseIDByDigest(r.Context(), p.Tenant, ag.ID, opts.ReleaseDigest); err != nil {
			return nil, false, err
		}
	} else if ag.CurrentReleaseID != nil {
		releaseID = *ag.CurrentReleaseID
	} else {
		return nil, false, transport.Fail(http.StatusConflict, "CONFLICT", "agent has no published release")
	}
	// D202: the view tickets of the images are looked at before anything else is paid for: kind view, this tenant, this run, this file. The level
	// each claims is raised into the descriptor after the request's digest is taken (the digest is of the request as it was sent).
	viewLevels, err := opts.PeekViewTickets(p.Tenant, in.RunID)
	if err != nil {
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
	}
	earlierLevels, err := opts.PeekEarlierImages(p.Tenant, in.RunID) // D339: the same for the images of earlier runs
	if err != nil {
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
	}
	// An idempotent replay is answered, and a request the thread would refuse is refused, before anything is exchanged, listed,
	// rewritten or retrieved (D69): the digest is of the request as the caller sent it, which the gateway's catalogue and the CMI do not
	// change.
	rawHash, err := rawRequestHash(ag.ID, releaseID, in, opts)
	if err != nil {
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
	}
	if replay, err := a.Store.FindReplayRaw(r.Context(), p.Tenant, in.ThreadID, p.Subject, key, rawHash); err != nil {
		return nil, false, err
	} else if replay != nil {
		return replay, true, nil
	}
	if err := a.Store.Preflight(r.Context(), p.Tenant, in.ThreadID, p.Subject, ag.ID, key); err != nil {
		return nil, false, err
	}
	env, err := a.Store.GetEnvelope(r.Context(), p.Tenant, releaseID)
	if err != nil {
		return nil, false, err
	}
	doc, err := agent.Open(env)
	if err != nil {
		return nil, false, transport.Fail(http.StatusGone, "GONE", "release is corrupt")
	}
	if doc.Definition.NoTools() || model.ThinkingBlocksTools(a.OutputSettings, doc.Definition.Model) != "" {
		// D132, D137, D174, D333: an agent whose answer is structured output, or that has a candidate that thinks and cannot in a request that carries
		// tools, gets no tool by any path
		const why = "(its answer is structured output, or a model of it thinks and cannot in a request that carries tools)"
		switch {
		case len(in.Tools) > 0:
			return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "this agent takes no frontend tools "+why)
		case opts.ToolExecution == run.ToolExecutionCaller:
			return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "this agent has no tools for "+run.OptToolExecution+" caller to execute "+why)
		}
	}
	if o := doc.Definition.Output; o != nil && isA2A(r.Context()) && o.Delivery == agent.DeliverActivity { // D134
		return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "this agent delivers its answer as an activity, which A2A cannot carry")
	}
	// D329: every call to another system from here on shares one budget; the store is read and written under the request's own context
	r = r.WithContext(a.withCreateBudget(r.Context()))
	octx, done := outside(r.Context())
	defer done()
	var cred *credential.Token
	// With caller-executed tools the run never reaches the gateway, so it needs no credential.
	if gw := doc.Effective().Tools.Gateway; opts.ToolExecution == "" && needsGatewayCredential(doc, false) && gw != "" {
		auth, ok := a.Gateways[gw]
		if !ok {
			return nil, false, transport.Fail(http.StatusConflict, "CONFLICT", "gateway "+gw+" is not configured on this host")
		}
		if auth.Exchanger != nil {
			tok, _ := identity.Bearer(r)
			if cred, err = a.delegate(octx, auth, tok); err != nil {
				a.Log.Warn("token exchange failed", "gateway", gw, "subject", p.Subject, "error", err)
				return nil, false, transport.Fail(http.StatusForbidden, "DELEGATION_REFUSED", "the authorization server refused to delegate the caller to this host")
			}
		}
	}
	// D43: a file classified above the tenant's ceiling does not go to a run whose release may use an external model.
	// Its ticket is dropped here, before anything is stored: the run cannot fetch it, and the model is told only its name.
	var withheld []run.Attachment
	ceiling := ""
	files := a.Files
	if files.Release == nil && a.Store != nil {
		files.Release = a.Store.GetReleaseByDigest
	}
	// D51: which tools the gateway marks external is known only from its tools/list, so it is read here, with the caller's own
	// credential, when the release has tools of a gateway the run reaches; a run whose tools the caller executes has none
	var look Catalogue
	if opts.ToolExecution == "" {
		look = a.catalogue(octx, doc.Effective().Tools.Gateway, cred)
	}
	outw := files.outward(r.Context(), p.Tenant, doc, look)
	opts.RaiseSensitivity(viewLevels) // D202: the level that is screened and stored is the higher of the descriptor's and the ticket's
	opts.Attachments, withheld, ceiling = files.screen(p.Tenant, outw, opts.Attachments)
	// D44: the same trigger (a model outside the enterprise, or a tool that sends content out) screens the CMI context
	// entries; the ceiling is recorded in the run's input so that a refresh applies the rule the run was created under.
	trigger := outw.Trigger
	tickets := opts.Tickets()
	if tickets != nil || len(opts.EarlierImages) > 0 {
		// D37: a member's files go to the sandbox through tool calls the HOST executes, with tickets it keeps sealed
		if opts.ToolExecution != "" {
			return nil, false, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "file attachments, earlier images and delivery need tools executed by the HOST (toolExecution server)")
		}
		if a.Store.Box == nil {
			return nil, false, transport.Fail(http.StatusConflict, "CONFLICT", "this host keeps no file tickets (IDP_HOST_CREDENTIAL_KEY is not set)")
		}
	}
	input := run.Input{Tools: in.Tools, Context: in.Context, ForwardedProps: run.WithoutFileOptions(in.ForwardedProps), ToolExecution: opts.ToolExecution, MaxOutputTokens: opts.MaxOutputTokens,
		Delivery: opts.Delivery != nil, ExternalTools: outw.Tools}
	if trigger != "" {
		input.ContextCeiling, input.ContextTrigger, input.ContextVia = ceiling, trigger, outw.Via
	}
	viewed := viewedRefs(opts.Attachments)
	for _, at := range opts.StoredAttachments() { // neither ticket is stored with the run (D37, D202)
		input.Attachments = append(input.Attachments, at)
		if _, ok := viewed[at.Ref]; ok {
			input.ImageRefs = append(input.ImageRefs, at.Ref)
		}
	}
	if input.Tools == nil {
		input.Tools = []agui.Tool{}
	}
	if input.Context == nil {
		input.Context = []agui.Context{}
	}
	if len(withheld) > 0 {
		input.Context = append(input.Context, agui.Context{Description: ContextAttachmentsWithheld, Value: withheldNote(withheld, ceiling)})
	}
	// D68: who may have the knowledge tools: a member (a principal with one of MemberRoles), not an A2A peer, a run whose tools the HOST executes
	pol := doc.Definition.Context
	subTools := files.subagentsHaveKnowledgeTools(r.Context(), p.Tenant, doc)
	knowledge := pol.HasKnowledgeTools() || subTools
	keepCred := knowledge && opts.ToolExecution == "" && a.isMember(p) && !isA2A(r.Context())
	if keepCred && a.CMIAuth.Exchanger != nil && a.Store.Box == nil {
		return nil, false, transport.Fail(http.StatusConflict, "CONFLICT", "this host keeps no member credential for the knowledge tools (IDP_HOST_CREDENTIAL_KEY is not set)")
	}
	// an idempotent replay returns the stored run before anything is paid for: no rewrite, no retrieval, no exchange (D66)
	if replay, err := a.Store.FindReplay(r.Context(), p.Tenant, postgres.CreateRunInput{ThreadID: in.ThreadID, AgentRef: ag.ID, Owner: p.Subject, IdempotencyKey: key, Messages: in.Messages,
		Input: input, ReleaseID: releaseID, ExecutionRef: opts.ExecutionRef, EarlierRefs: opts.EarlierRefs()}); err != nil {
		return nil, false, err
	} else if replay != nil {
		return replay, true, nil
	}
	// D339: which of the earlier images the conversation really had, read here and not in the creation's transaction, which holds the tenant's turn
	var past run.Past
	if len(opts.EarlierImages) > 0 {
		history, err := a.Store.ThreadImages(r.Context(), p.Tenant, p.Subject, in.ThreadID, opts.EarlierRefs())
		if err != nil {
			return nil, false, err
		}
		var attached []string // a file attached to this run is this run's, the withheld ones too: what was decided of it stands
		for _, at := range slices.Concat(input.Attachments, withheld) {
			attached = append(attached, at.Ref)
		}
		past = run.ResolvePast(history, opts.EarlierRefs(), attached)
		tickets = files.sealEarlier(p.Tenant, outw, opts, earlierLevels, past.Images, tickets)
	}
	// the member's CMI credential: one exchange serves the first retrieval and, kept, the tools (D68); a failed exchange is the
	// retrieval's reason to skip, and the run then has no credential
	var cmiCred *credential.Token
	var credErr error
	if a.CMI != nil && a.CMIAuth.Exchanger != nil && (pol.ResolvesPackage() || keepCred) {
		tok, _ := identity.Bearer(r)
		cmiCred, credErr = a.delegate(octx, a.CMIAuth, tok)
	}
	// D32: context from the CMI, resolved for the caller before the run is queued
	packageID, extra, rewrote, err := a.resolveContext(r, p, doc, in, &input, cmiCred, credErr, keepCred && cmiCred != nil && credErr == nil)
	if err != nil {
		return nil, false, err
	}
	if !keepCred || credErr != nil {
		cmiCred = nil
	}
	if len(withheld) > 0 {
		a.Log.Info("attachments withheld from a run that may send content outside the enterprise", "tenant", p.Tenant, "agent", ag.ID, "files", len(withheld), "ceiling", ceiling, "external", outw.Models, "trigger", trigger, "via", outw.Via)
		extra = append(extra, withheldEvents(withheld, ceiling, outw)...)
	}
	if n := len(past.Ignored); n > 0 {
		a.Log.Warn("earlier images offered that the conversation never had", "tenant", p.Tenant, "agent", ag.ID, "count", n)
		extra = append(extra, agui.Custom(agui.CustomImageEarlierIgnored, map[string]any{"refs": past.Ignored, "count": n}))
	}
	out, replayed, err := a.Store.CreateRun(r.Context(), p.Tenant, postgres.CreateRunInput{ThreadID: in.ThreadID, RunID: in.RunID, AgentRef: ag.ID, Owner: p.Subject,
		IdempotencyKey: key, Messages: in.Messages, Input: input, Credential: cred, FileTickets: tickets, TraceID: observability.TraceID(r.Context()), Traceparent: observability.Traceparent(r.Context()),
		FilesWithheld: len(withheld) > 0, PublicResultTools: a.PublicResultTools,
		ReleaseID: releaseID, ExecutionRef: opts.ExecutionRef, ContextPackageID: packageID, Extra: extra, CMICredential: cmiCred, RewriteUsage: rewrote, RawHash: rawHash, CitationNext: input.CitationNext, CitationFirst: input.CitationFirst, Sources: input.CitedSources,
		EarlierRefs: opts.EarlierRefs(), Past: past})
	return out, replayed, err
}

// catalogue returns the lookup of the gateways' catalogues for one run creation (D51). Each gateway is asked at most once
// per creation, whatever the number of releases that use it. The caller's delegated credential (cred) is the run's own
// gateway's; any other gateway can be asked only with a static credential, since a sub-agent run is handed no credential
// for another gateway either. Any failure, a refusal of the credential included, is returned as an error: the caller then
// counts the release as outward. The credential is not renewed here: a renewal that rotates the refresh token would
// invalidate the one the run stores.
func (a *API) catalogue(ctx context.Context, runGateway string, cred *credential.Token) Catalogue {
	type answer struct {
		tools map[string]bool
		err   error
	}
	asked := map[string]answer{}
	timeout := a.CatalogueTimeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	return func(gateway string) (map[string]bool, error) {
		if got, ok := asked[gateway]; ok {
			return got.tools, got.err
		}
		tools, err := a.listGateway(ctx, gateway, runGateway, cred, timeout)
		asked[gateway] = answer{tools, err}
		return tools, err
	}
}

func (a *API) listGateway(ctx context.Context, gateway, runGateway string, cred *credential.Token, timeout time.Duration) (map[string]bool, error) {
	auth, ok := a.Gateways[gateway]
	if !ok || auth.Client == nil || auth.Endpoint == "" {
		return nil, errors.New("the HOST cannot read this gateway's catalogue")
	}
	bearer := auth.StaticBearer
	if bearer == "" && gateway == runGateway && cred != nil {
		bearer = cred.AccessToken
	}
	if bearer == "" {
		return nil, errors.New("no credential for this gateway")
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	listed, err := auth.Client.ListTools(lctx, auth.Endpoint, bearer)
	if err != nil {
		a.Log.Warn("a gateway's tool catalogue could not be read at run creation; its tools count as sending content out", "gateway", gateway, "error", err)
		return nil, err
	}
	out := make(map[string]bool, len(listed))
	for _, t := range listed {
		out[t.Name] = t.External
	}
	return out, nil
}

// resolveContext asks the CMI for a package when the release wants one (D32) and appends its items
// to the run's context. The caller's own context comes first; CMI items follow it. A CMI failure
// skips the context (recorded on the run's stream) or refuses the run, as the release decides. cred is the member's
// credential the caller's token was exchanged for (credErr why it was not); the HOST's own credential serves only when the CMI is not
// reached by delegation. numbered says whether the run (or a sub-agent of it) has the knowledge tools: only then are the first
// package's knowledge items numbered (D67), and a release without them sees the text it saw before KB8. It returns the usage of the
// question rewrite, when one was made, for the run to be charged for (D66). A release that says package off (D357) gets no package.
func (a *API) resolveContext(r *http.Request, p authorization.Principal, doc *agent.Document, in agui.RunAgentInput, input *run.Input, cred *credential.Token, credErr error, numbered bool) (string, []agui.Event, *postgres.RewriteUsage, error) {
	pol := doc.Definition.Context
	if !pol.CMI {
		return "", nil, nil, nil
	}
	octx, done := outside(r.Context()) // D329: what is left of the creation's budget, for the calls to other systems
	defer done()
	var events []agui.Event // what the stream records of this resolve: the rewrite, then the package (or why there is none)
	var usage *postgres.RewriteUsage
	skip := func(reason string, err error) (string, []agui.Event, *postgres.RewriteUsage, error) {
		if budgetSpent(r.Context(), octx) {
			reason = budgetReason // whatever step it was that did not come to its end
		}
		if pol.OnError == "fail" {
			return "", nil, nil, transport.Fail(http.StatusBadGateway, "CONTEXT_UNAVAILABLE", "the context infrastructure is unavailable: "+reason)
		}
		a.Log.Warn("CMI context skipped", "reason", reason, "error", err)
		return "", append(events, agui.Custom(agui.CustomContextSkipped, map[string]any{"reason": reason})), usage, nil
	}
	if a.CMI == nil {
		return skip("no CMI configured on this host", nil)
	}
	if !pol.ResolvesPackage() { // D357: the knowledge tools ask the CMI when the model calls them; a member's credential that was refused for them is said here, as it is with a package
		if credErr != nil {
			return skip("delegation to the CMI refused", credErr)
		}
		return "", nil, nil, nil
	}
	query := ""
	for i := len(in.Messages) - 1; i >= 0; i-- {
		if in.Messages[i].Role == agui.RoleUser && in.Messages[i].Content != "" {
			query = in.Messages[i].Content
			break
		}
	}
	if query == "" {
		return skip("no user message to resolve context for", nil)
	}
	query = cmiclient.CutBytes(query, 4096)
	bearer := a.CMIKey
	if a.CMIToken != nil {
		tok, err := a.CMIToken(octx)
		if err != nil {
			return skip("the HOST's own CMI credential could not be obtained", err)
		}
		bearer = tok
	}
	if a.CMIAuth.Exchanger != nil {
		if credErr != nil || cred == nil {
			return skip("delegation to the CMI refused", credErr)
		}
		bearer = cred.AccessToken
	}
	if budgetSpent(r.Context(), octx) { // the steps before took it all: neither the model nor the CMI is asked
		return skip(budgetReason, octx.Err())
	}
	// D66: the question of a thread that has earlier turns is rewritten before the first retrieval, when the release lets the
	// HOST. The managed model call falls back to the original question; the event says what the query was and why. The tenant's
	// budget and the owner's share are asked first: a caller who could not create the run is not charged a model call.
	if pol.RewritesQuestion() && a.Rewriter != nil {
		if pi, ok := cmiclient.PriorTurns(a.rewriteHistory(r.Context(), p, in)); ok {
			if err := a.Store.CheckQuota(r.Context(), p.Tenant, p.Subject); err != nil {
				return "", nil, nil, err
			}
			if policy, err := a.Store.GetPolicy(r.Context(), p.Tenant); err != nil {
				// the tenant's patterns cannot be read: no rewrite, the raw message is the query (fail closed)
				a.Log.Warn("the tenant's policy could not be read; the question is not rewritten", "error", err)
			} else {
				pi.BlockedPatterns = policy.BlockedPatterns // D28
				out := a.Rewriter.RewriteQuestion(octx, doc.Effective(), pi)
				if out.Query != query {
					input.ContextQuery = out.Query // a refresh asks the same question again
				}
				query = out.Query
				events = append(events, out.Event)
				if u := out.Usage; u != nil {
					usage = &postgres.RewriteUsage{Provider: u.Provider, Model: u.Model, PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, LatencyMs: u.LatencyMs}
				}
			}
		}
	}
	req := cmiclient.Request{Query: query, Purpose: pol.Purpose, Kinds: pol.Kinds, Sources: pol.Sources}
	if in.ThreadID != "" {
		req.Scope = &struct {
			Kind string `json:"kind"`
			ID   string `json:"id,omitempty"`
		}{Kind: "thread", ID: in.ThreadID}
	}
	if pol.MaxTokens > 0 || pol.MaxItems > 0 {
		req.Budget = &struct {
			MaxTokens int `json:"maxTokens,omitempty"`
			MaxItems  int `json:"maxItems,omitempty"`
		}{MaxTokens: pol.MaxTokens, MaxItems: pol.MaxItems}
	}
	pkg, err := a.CMI.Resolve(octx, bearer, req)
	if err != nil {
		return skip("resolve failed", err)
	}
	// D44: a run that may send content outside the enterprise is not given entries above the ceiling (or without a valid
	// level); the model is told how many. "items" stays what the CMI returned; "appended" is how many entries ended up at
	// the tail of the context, which the store needs to compare a replayed request without them.
	// D67: with the knowledge tools in reach, the knowledge items are numbered from 1 and the tools of the run go on from where this
	// stops; without them nothing is numbered
	first := 0
	if numbered {
		// D70: the numbers go on from the thread's counter: the model reads the whole thread, and a follow-up run must not give a number
		// that an earlier run of it already did
		first = 1
		if in.ThreadID != "" {
			n, err := a.Store.CitationNext(r.Context(), p.Tenant, in.ThreadID)
			if err != nil {
				return skip("the thread's citation counter could not be read", err)
			}
			first = n
		}
		input.CitationFirst, input.ContextNumbered = first, true
	}
	entries, next := cmiclient.ContextFrom(pkg.Items, first)
	var withheld *cmiclient.Screening
	if input.ContextCeiling != "" {
		s := cmiclient.Screen(pkg.Items, input.ContextCeiling)
		entries, next = s.ContextFrom(first)
		withheld = &s
	}
	input.Context = append(input.Context, entries...)
	if numbered { // D70: the run tree's counter starts after the numbers this package gave
		input.CitationNext = next
		if withheld != nil {
			input.CitedSources = cmiclient.KnowledgeSources(withheld.Kept, first)
		} else {
			input.CitedSources = cmiclient.KnowledgeSources(pkg.Items, first)
		}
	}
	resolved := map[string]any{"packageId": pkg.PackageID, "digest": pkg.Digest, "items": len(pkg.Items), "appended": len(entries), "tokens": pkg.Tokens, "query": query}
	if numbered {
		resolved["firstIndex"], resolved["numbered"] = first, next-first
	}
	events = append(events, agui.Custom(agui.CustomContextResolved, resolved))
	if withheld != nil && withheld.Withheld > 0 {
		a.Log.Info("CMI context entries withheld from a run that may send content outside the enterprise", "tenant", p.Tenant, "count", withheld.Withheld, "ceiling", input.ContextCeiling, "trigger", input.ContextTrigger, "via", input.ContextVia)
		events = append(events, withheld.Event(input.ContextTrigger, input.ContextVia))
	}
	return pkg.PackageID, events, usage, nil
}

// rewriteHistory is the conversation the question rewrite reads (D66): what the thread already holds, then the messages of this
// request that are not on it. A client that sends the whole conversation each time and one that sends only the new message (an A2A
// follow-up on a contextId) get the same earlier turns.
func (a *API) rewriteHistory(ctx context.Context, p authorization.Principal, in agui.RunAgentInput) []agui.Message {
	stored, err := a.Store.ThreadMessages(ctx, p.Tenant, p.Subject, in.ThreadID)
	if errors.Is(err, postgres.ErrThreadNotOwned) {
		return nil // never the request's messages as the history of a thread that is not the caller's
	}
	if err != nil || len(stored) == 0 {
		return in.Messages
	}
	known := map[string]bool{}
	for _, m := range stored {
		known[m.ID] = true
	}
	out := append([]agui.Message(nil), stored...)
	for _, m := range in.Messages {
		if !known[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

// isMember reports whether the principal is one of the people who use the HOST as themselves (MemberRoles). With no member roles
// configured nobody is.
func (a *API) isMember(p authorization.Principal) bool {
	for _, r := range a.MemberRoles {
		if p.Has(r) {
			return true
		}
	}
	return false
}

type a2aKey struct{}

// withA2A marks the context of a request that came in through the A2A endpoint: the caller is a peer agent, not a member.
func withA2A(ctx context.Context) context.Context { return context.WithValue(ctx, a2aKey{}, true) }

func isA2A(ctx context.Context) bool { v, _ := ctx.Value(a2aKey{}).(bool); return v }

// delegate exchanges the caller's token; the HOST's own actor token is cached until it is close to expiry. The wait for another caller that is getting
// it ends with ctx.
func (a *API) delegate(ctx context.Context, auth GatewayAuth, subjectToken string) (*credential.Token, error) {
	actor := ""
	if auth.ActorToken {
		select {
		case a.actorMu <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if a.actorToken == nil || time.Until(a.actorToken.ExpiresAt) < 30*time.Second {
			tok, err := auth.Exchanger.ClientCredentials(ctx)
			if err != nil {
				<-a.actorMu
				return nil, err
			}
			a.actorToken = tok
		}
		actor = a.actorToken.AccessToken
		<-a.actorMu
	}
	return auth.Exchanger.Exchange(ctx, subjectToken, actor)
}

// stream serves a run's events as Server-Sent Events from the persisted log, until a RUN_FINISHED
// or RUN_ERROR is delivered or the client leaves.
func (a *API) stream(w http.ResponseWriter, r *http.Request, tenant, owner, runID string, after int64) {
	// authorization before the stream opens
	if _, err := a.Store.GetRun(r.Context(), tenant, owner, runID); err != nil {
		var se *postgres.Error
		if errors.As(err, &se) && se.Code == "NOT_FOUND" {
			err = a.Store.RunTombstone(r.Context(), tenant, owner, runID) // H6: a resume of a deleted conversation is a 410
		}
		a.writeError(w, r, err)
		return
	}
	sse := transport.NewSSEWriter(w)
	if sse == nil {
		transport.WriteProblem(w, transport.Fail(http.StatusInternalServerError, "INTERNAL", "streaming unsupported"))
		return
	}
	ctx := r.Context()
	keep := time.NewTicker(a.StreamKeepAlive)
	defer keep.Stop()
	poll := time.NewTicker(a.StreamPoll)
	defer poll.Stop()
	for {
		events, err := a.Store.Events(ctx, tenant, owner, runID, after, 500)
		if err != nil {
			var se *postgres.Error
			if errors.As(err, &se) && se.Code == "NOT_FOUND" && ctx.Err() == nil {
				// H6: the conversation was deleted while the stream was open: an end event, then the stream closes
				b, _ := json.Marshal(agui.RunError("the conversation was deleted", "ERASED"))
				_ = sse.Send("", "", b)
				return
			}
			_ = sse.Send("", "error", []byte(`{"error":"stream aborted"}`))
			return
		}
		for _, e := range events {
			b, _ := json.Marshal(e.Payload)
			if err := sse.Send(strconv.FormatInt(e.ID, 10), "", b); err != nil {
				return
			}
			after = e.ID
			if e.Type == agui.EventRunFinished || e.Type == agui.EventRunError {
				return
			}
		}
		if len(events) == 500 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		case <-keep.C:
			if err := sse.Comment("keep-alive"); err != nil {
				return
			}
		}
	}
}

func newUUID() string { return postgres.NewUUID() }

// rawRequestHash is the digest of the request as the caller sent it (D69): the messages, tools, context, options and the release the
// run is for, without the tickets of attachments (they are signed afresh for each request). What the HOST derives from the gateway's
// catalogue and the CMI is not in it.
func rawRequestHash(agentID, releaseID string, in agui.RunAgentInput, opts run.Options) (string, error) {
	atts := opts.StoredAttachments() // without either ticket: they are signed afresh for each request (D37, D202)
	src := map[string]any{"agent": agentID, "release": releaseID, "messages": in.Messages, "tools": in.Tools, "context": in.Context,
		"props": run.WithoutFileOptions(in.ForwardedProps), "attachments": atts, "delivery": opts.Delivery != nil, "toolExecution": opts.ToolExecution,
		"maxOutputTokens": opts.MaxOutputTokens, "executionRef": opts.ExecutionRef}
	if refs := opts.EarlierRefs(); len(refs) > 0 { // D339: the references only, and only when there are some: the digests of the requests without them are what they were
		src["earlierImages"] = refs
	}
	return canonical.Digest(src)
}

// routePattern is the route template of a request for logs (H6: the raw path carries run and thread ids); a request no route matched has none.
func routePattern(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return "(unmatched)"
}

// viewedRefs are the refs of the attachments that came with a view ticket.
func viewedRefs(atts []run.Attachment) map[string]struct{} {
	out := map[string]struct{}{}
	for _, a := range atts {
		if a.ViewTicket != "" {
			out[a.Ref] = struct{}{}
		}
	}
	return out
}
