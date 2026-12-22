package harness

// The refresh of a stored surface (platform docs/adr/surface-refresh-design.md; ADR-0001 D313 onward): the graph a model once wrote is bound to today's
// data again, with the values the member set, for the member who asks and with that member's credential. It is no run: no model, no worker, no thread
// message, no event. The API process calls it; what differs from a run's surface is only who asks (surfaceCaller).

import (
	"context"
	"errors"
	"time"

	"github.com/idp-xyz/idp-eii/binding"

	"idp-host/internal/agent"
	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
	"idp-host/internal/structout"
)

// SurfaceRefresher is the run.SurfaceRefresher over the HOST's gateways.
type SurfaceRefresher struct {
	Gateways map[string]*Gateway
	// One fetch (default 10 s) and the whole binding (default 30 s), as in a run. Only tests set them.
	FetchTimeout, BindTimeout time.Duration
}

var _ run.SurfaceRefresher = (*SurfaceRefresher)(nil)

type storedSurface struct {
	r      *SurfaceRefresher
	def    agent.Definition
	decl   *agent.Surface
	graph  []byte
	inputs []binding.Input
}

// OpenSurface implements run.SurfaceRefresher: the checks are those of the answer of a run (checkSurface).
func (r *SurfaceRefresher) OpenSurface(doc *agent.Document, content string) (run.StoredSurface, error) {
	def := doc.Effective()
	if def.Output == nil || def.Output.Surface == nil {
		return nil, errors.New("the release has no surface")
	}
	s := &storedSurface{r: r, def: def, decl: def.Output.Surface}
	parsed, err := structout.Parse([]byte(content), def.Output.MaxBytes, def.Output.MaxDepth)
	if err != nil {
		return nil, err
	}
	if hasNotShown(parsed.Strings) || hasNotShown(parsed.Values) {
		return nil, errNotShownData
	}
	renderer, err := s.decl.Renderer(noData)
	if err != nil {
		return nil, err
	}
	s.graph = parsed.Bytes
	if s.inputs, err = renderer.Inputs(s.graph, s.request(nil)); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *storedSurface) request(set map[string]any) binding.Request {
	return binding.Request{Params: s.decl.SessionParams(), Set: set}
}

func (s *storedSurface) Gateway() string         { return s.def.Tools.Gateway }
func (s *storedSurface) Inputs() []binding.Input { return s.inputs }

func (s *storedSurface) CheckSet(set map[string]any) map[string]any {
	r, err := s.decl.Renderer(noData)
	if err == nil {
		err = r.Check(s.graph, s.request(set))
	}
	if err == nil {
		return nil
	}
	return surfaceRefusal(err)
}

// memberFetch is the surfaceCaller of a refresh: the credential the member was delegated for this request, in memory only and not renewed.
type memberFetch struct {
	gw      *Gateway
	tools   map[string]dataTool
	bearer  string
	timeout time.Duration
}

func (m *memberFetch) dataToolOf(source string) (dataTool, bool) {
	tool, ok := m.tools[source]
	return tool, ok
}
func (m *memberFetch) dataGateway() *Gateway                { return m.gw }
func (m *memberFetch) fetchTimeout() time.Duration          { return m.timeout }
func (m *memberFetch) gatewayBearer() (string, error)       { return m.bearer, nil }
func (m *memberFetch) refusedBearer(string) (string, error) { return "", refusedCredential() }

func (s *storedSurface) Render(ctx context.Context, tenant, runID string, set map[string]any, bearer string) (*run.RenderedSurface, error) {
	r := s.r
	gw := r.Gateways[s.Gateway()]
	if gw == nil {
		return nil, &run.SurfaceError{Code: run.FailSurfaceSource, Message: surfaceSourceMessage, Class: "no_gateway"}
	}
	if gw.StaticBearer != "" {
		bearer = gw.StaticBearer
	}
	m := &memberFetch{gw: gw, bearer: bearer, timeout: durationOr(r.FetchTimeout, surfaceFetchTimeout)}
	lctx, cancel := context.WithTimeout(ctx, m.timeout)
	listed, err := gw.Client.ListTools(lctx, gw.Endpoint, bearer)
	cancel()
	switch {
	case mcpclient.Unauthorized(err):
		return nil, &run.SurfaceError{Code: run.FailCredential, Message: surfaceFetchMessage, Class: "credential"}
	case err != nil:
		return nil, &run.SurfaceError{Code: run.FailSurfaceFetch, Message: surfaceFetchMessage, Class: "tools_list"}
	}
	var bad *unusable
	if m.tools, bad = usableDataTools(gw, s.def.Confirmation, s.decl, listed); bad != nil {
		return nil, &run.SurfaceError{Code: run.FailSurfaceSource, Message: surfaceSourceMessage, Source: bad.source, Class: bad.class}
	}
	renderer, err := s.decl.Renderer(&surfaceFetcher{t: m})
	if err != nil {
		return nil, &run.SurfaceError{Code: run.FailSurfaceFetch, Message: surfaceFetchMessage, Class: "spec"}
	}
	bctx, cancel := context.WithTimeout(ctx, durationOr(r.BindTimeout, surfaceBindTimeout))
	defer cancel()
	start := time.Now()
	event, report, err := renderSurface(bctx, renderer, surfaceRunID(tenant, runID), s.graph, s.request(set))
	if err != nil {
		var f *run.Failure
		if errors.As(err, &f) { // the gateway listed its tools to the credential and then refused it
			return nil, &run.SurfaceError{Code: f.Code, Message: surfaceFetchMessage, Class: "credential"}
		}
		source, class := surfaceClass(err)
		return nil, &run.SurfaceError{Code: run.FailSurfaceFetch, Message: surfaceFetchMessage, Source: source, Class: class}
	}
	return &run.RenderedSurface{Snapshot: event, Bound: surfaceBound(report, s.inputs, time.Since(start))}, nil
}
