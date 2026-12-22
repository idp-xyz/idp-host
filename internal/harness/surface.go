package harness

// The surface result handler (design docs/adr/host-surface-handler-design.md; ADR-0001 D297-D310). The model writes a component graph; the HOST, in
// trusted code outside the model, reads the business data through the release's data tools with the run's delegated credential, binds it with EII and
// sends one a2ui-surface activity snapshot. The data goes into that event and nowhere else: no model request, no thread message, no memory, no log.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/idp-xyz/idp-eii/binding"
	"github.com/idp-xyz/idp-eii/catalog"
	eiisurface "github.com/idp-xyz/idp-eii/surface"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/guard"
	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
	"idp-host/internal/structout"
)

// The bounds of a surface's data (D303).
const (
	surfaceFetchTimeout = 10 * time.Second
	surfaceBindTimeout  = 30 * time.Second
	// surfaceResponseBytes is the longest answer of a data tool that is read (the client's general bound is 8 MiB).
	surfaceResponseBytes = 1 << 20
	// surfaceDataDepth is the deepest nesting of a data tool's structuredContent.
	surfaceDataDepth = 32
)

// The member-facing words of the two failures: fixed, with nothing of the tool or the upstream in them.
const (
	surfaceSourceMessage = "a data source of this view cannot be used on this host"
	surfaceFetchMessage  = "the data for this view could not be loaded"
)

// surfaceState is what a turn of a surface release holds beside the definition.
type surfaceState struct {
	decl  *agent.Surface
	runID string // the id EII gives the surface: from the tenant and the run, fixed before the model is asked
	// evaluation: the run is the evaluator's, not a member's: the graph is checked and nothing is fetched (D305)
	evaluation bool
	tools      map[string]dataTool // by source
}

type dataTool struct {
	name   string
	schema *structout.Schema // the outputSchema the gateway listed, compiled at the start of the turn
}

// surfaceRunID is the run id EII sees: the first 32 hex digits of SHA-256(tenant, 0x00, run). A caller chooses run ids, so the run id itself is not
// used: two forms of one id must not give one surface, and no chosen id may be refused by EII.
func surfaceRunID(tenant, runID string) string {
	sum := sha256.Sum256([]byte(tenant + "\x00" + runID))
	return hex.EncodeToString(sum[:16])
}

// surfaceDecl is the release's surface declaration, nil for any other release.
func (t *turn) surfaceDecl() *agent.Surface {
	if t.def.Output == nil {
		return nil
	}
	return t.def.Output.Surface
}

// prepareSurface is the branch of prepareTools for a surface release (D301): it verifies the data tools against what the gateway lists now and keeps
// them for the processor. No tool is offered to the model: t.tools and t.visible stay empty.
func (t *turn) prepareSurface(decl *agent.Surface) error {
	h := t.h
	t.surface = &surfaceState{decl: decl, runID: surfaceRunID(t.claim.TenantID, t.claim.RunID), evaluation: t.rc.Run.Purpose == run.PurposeEvaluation, tools: map[string]dataTool{}}
	if t.surface.evaluation {
		return nil // D305: no credential, no list, no call
	}
	name := t.rc.Release.Effective().Tools.Gateway // (noTools cleared t.def.Tools)
	gw := h.Gateways[name]
	if gw == nil {
		return h.fail(t.ctx, t.claim, run.FailGateway, "gateway "+name+" is not configured")
	}
	t.gateway = gw
	tools, err := t.listGatewayTools(gw)
	if err != nil {
		return err
	}
	usable, bad := usableDataTools(gw, t.def.Confirmation, decl, tools)
	if bad != nil {
		h.Log.Warn("a data source of a surface cannot be used", "run", t.claim.RunID, "gateway", name, "source", bad.source, "tool", bad.tool, "class", bad.class)
		return h.fail(t.ctx, t.claim, run.FailSurfaceSource, surfaceSourceMessage)
	}
	t.surface.tools = usable
	return nil
}

// unusable says which source of a surface has no usable data tool, and why (a fixed word).
type unusable struct{ source, tool, class string }

// usableDataTools holds the tool of every source of the declaration to usableDataTool.
func usableDataTools(gw *Gateway, confirm agent.ConfirmationPolicy, decl *agent.Surface, listed []mcpclient.Tool) (map[string]dataTool, *unusable) {
	out := map[string]dataTool{}
	for _, source := range sourceNames(decl) {
		tool := decl.Sources[source].Tool
		schema, why := usableDataTool(gw, confirm, tool, listed)
		if why != "" {
			return nil, &unusable{source, tool, why}
		}
		out[source] = dataTool{name: tool, schema: schema}
	}
	return out, nil
}

// usableDataTool is the whole predicate of a data tool (D300), on the gateway's own listing: it does not reuse the checks of the tools a model is
// offered, which pass trivially for a tool no model sees. It returns the compiled outputSchema, or a fixed word that says which clause failed.
func usableDataTool(gw *Gateway, confirm agent.ConfirmationPolicy, name string, listed []mcpclient.Tool) (*structout.Schema, string) {
	var found []mcpclient.Tool
	for _, tool := range listed {
		if tool.Name == name {
			found = append(found, tool)
		}
	}
	if len(found) != 1 {
		return nil, "not_listed"
	}
	tool := found[0]
	switch {
	case !slices.Contains(gw.DataTools, name):
		return nil, "not_in_data_tools"
	case !tool.Annotations.ReadOnlyHint:
		return nil, "not_read_only"
	case !tool.ClosedWorld: // said to be false, not merely absent: MCP's default of openWorldHint is true
		return nil, "open_world"
	case tool.External || agent.MatchesTool(gw.ExternalTools, name):
		return nil, "external"
	case agent.MatchesTool(gw.ConfirmTools, name) || confirm.For(name) != agent.ConfirmAuto:
		return nil, "needs_confirmation"
	case agent.Reserved(name):
		return nil, "reserved_name"
	case deliveryTool(gw, name):
		return nil, "delivery_tool"
	case hasHostFormat(tool.InputSchema):
		return nil, "file_or_member_text_input"
	case len(bytes.TrimSpace(tool.OutputSchema)) == 0:
		return nil, "no_output_schema"
	}
	schema, err := structout.SafeCompile(tool.OutputSchema)
	if err != nil {
		return nil, "output_schema_unusable" // never taken as "no schema" (D300)
	}
	return schema, ""
}

func deliveryTool(gw *Gateway, name string) bool {
	for _, d := range gw.Deliveries {
		if d.Commit == name || d.Discard == name || slices.Contains(d.Stage, name) {
			return true
		}
	}
	return false
}

// hasHostFormat says whether the input schema names, anywhere, one of the HOST's formats (idp-attachment, idp-delivery..., idp-file-name,
// idp-member-text): a property that takes a file or the member's words. A schema that is not JSON counts as one that does.
func hasHostFormat(schema json.RawMessage) bool {
	if len(schema) == 0 {
		return false
	}
	var v any
	if json.Unmarshal(schema, &v) != nil {
		return true
	}
	var walk func(any) bool
	walk = func(x any) bool {
		switch y := x.(type) {
		case map[string]any:
			if f, ok := y["format"].(string); ok && strings.HasPrefix(f, "idp-") {
				return true
			}
			for _, e := range y {
				if walk(e) {
					return true
				}
			}
		case []any:
			return slices.ContainsFunc(y, walk)
		}
		return false
	}
	return walk(v)
}

func hasNotShown(strs []string) bool {
	return slices.ContainsFunc(strs, func(s string) bool { return strings.ContainsFunc(s, guard.NotShown) })
}

var noData = binding.FetcherFunc(func(context.Context, string, map[string]any) ([]binding.Row, error) {
	return nil, errors.New("nothing is fetched while an answer is checked")
})

// checkSurface is the part of a surface answer's validation that needs no data (D302): the model's strings, EII's validator and the binder's check.
// It returns the fields of output.invalid: the fixed stage and the binding's kind, never a word of EII's text (it holds names the model chose).
// The bytes are the HOST's own re-encoding, the same the processor binds.
func checkSurface(decl *agent.Surface, doc *structout.Document) map[string]any {
	if hasNotShown(doc.Strings) || hasNotShown(doc.Values) {
		return map[string]any{"stage": eiisurface.StageGraph}
	}
	r, err := decl.Renderer(noData)
	if err == nil {
		err = r.Check(doc.Bytes, binding.Request{Params: decl.SessionParams()})
	}
	if err == nil {
		return nil
	}
	return surfaceRefusal(err)
}

// surfaceRefusal is what may be said of a refusal of EII's checks: the fixed stage and the binding's kind.
func surfaceRefusal(err error) map[string]any {
	out := map[string]any{"stage": eiisurface.StageGraph}
	var se *eiisurface.Error
	if errors.As(err, &se) {
		out["stage"] = se.Stage
	}
	var be *binding.Error
	if errors.As(err, &be) {
		out["kind"] = bindingKind(be)
	}
	return out
}

// bindingKinds are the fixed words of the binder's kinds of failure.
var bindingKinds = map[error]string{
	binding.ErrInvalidSpec: "invalid_spec", binding.ErrInvalidGraph: "invalid_graph", binding.ErrUndeclaredPath: "undeclared_path",
	binding.ErrUnknownSource: "unknown_source", binding.ErrBadRequest: "bad_request", binding.ErrBadParameter: "bad_parameter",
	binding.ErrFetchFailed: "fetch_failed", binding.ErrFieldMissing: "field_missing", binding.ErrBadValue: "bad_value",
	binding.ErrInvariant: "invariant", binding.ErrLimitExceeded: "limit_exceeded",
}

func bindingKind(e *binding.Error) string {
	if k, ok := bindingKinds[e.Kind]; ok {
		return k
	}
	return "other"
}

// surfaceFailure ends a run whose surface could not be made after the answer was accepted: it is not the model's fault and is not asked again.
type surfaceFailure struct{}

func (surfaceFailure) Error() string { return surfaceFetchMessage }

// surfaceProcessor is the OutputProcessor of a surface release (D133, D304).
type surfaceProcessor struct{ t *turn }

// Process binds the answer and returns the events of the surface. It returns events only: the thread keeps the validated model output, never what
// was bound.
func (p surfaceProcessor) Process(ctx context.Context, in ProcessInput) ([]agui.Event, error) {
	t, s := p.t, p.t.surface
	if s.evaluation {
		return []agui.Event{agui.Custom(agui.CustomSurfaceChecked, map[string]any{"catalog": catalog.Rules.CatalogID, "spec": s.decl.Spec, "sources": sourceNames(s.decl)})}, nil
	}
	r, err := s.decl.Renderer(&surfaceFetcher{t: t})
	if err != nil {
		return nil, t.surfaceFailed("", "spec")
	}
	bound, cancel := context.WithTimeout(ctx, durationOr(t.h.SurfaceBindTimeout, surfaceBindTimeout))
	defer cancel()
	start := t.h.Now()
	req := binding.Request{Params: s.decl.SessionParams()}
	event, report, err := renderSurface(bound, r, s.runID, in.Output, req)
	if err != nil {
		if t.callCtx.Err() != nil {
			return nil, errInterrupted
		}
		return nil, t.surfaceError(err)
	}
	took := t.h.Now().Sub(start)
	var inputs []binding.Input
	if t.rc.Run.SurfaceRefreshable() {
		if inputs, err = r.Inputs(in.Output, req); err != nil { // Render has made the same checks
			return nil, t.surfaceFailed("", "inputs")
		}
	}
	return []agui.Event{event, agui.Custom(agui.CustomSurfaceBound, surfaceBound(report, inputs, took))}, nil
}

func durationOr(d, otherwise time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return otherwise
}

func sourceNames(decl *agent.Surface) []string {
	out := make([]string, 0, len(decl.Sources))
	for s := range decl.Sources {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

var errNotShownData = errors.New("a string of the surface has a character that is not shown")

// renderSurface renders the answer and holds every string of the event to what a member can see (D306): an identifier that looks different from
// what it is must not be shown at all. The event is EII's, as it built it.
func renderSurface(ctx context.Context, r *eiisurface.Renderer, runID string, output []byte, req binding.Request) (agui.Event, binding.Report, error) {
	out, err := r.Render(ctx, runID, output, req)
	if err != nil {
		return nil, binding.Report{}, err
	}
	raw, err := json.Marshal(out.Event)
	if err != nil {
		return nil, binding.Report{}, err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, binding.Report{}, err
	}
	var strs []string
	var walk func(any)
	walk = func(x any) {
		switch y := x.(type) {
		case string:
			strs = append(strs, y)
		case []any:
			for _, e := range y {
				walk(e)
			}
		case map[string]any:
			for k, e := range y {
				strs = append(strs, k)
				walk(e)
			}
		}
	}
	walk(generic)
	if hasNotShown(strs) {
		return nil, binding.Report{}, errNotShownData
	}
	return agui.Event(out.Event), out.Report, nil
}

// surfaceBound is idp.host/surface.bound, built field by field (D307): the Report holds parameter values (the session's legal entity, the model's
// job id) and request ids the model chose, so it is never marshalled whole. inputs are the declarations of what the member may set (path, kind, range)
// and never a value (D314); nil is a surface that this HOST does not refresh, whose report has neither inputs nor refresh.
func surfaceBound(report binding.Report, inputs []binding.Input, took time.Duration) run.SurfaceBound {
	out := run.SurfaceBound{Sources: []run.SurfaceBoundSource{}, Ms: took.Milliseconds()}
	for _, s := range report.Sources {
		params := map[string]string{}
		for name, origin := range s.Origins {
			params[name] = origin
		}
		out.Sources = append(out.Sources, run.SurfaceBoundSource{Source: s.Name, Params: params, Rows: s.Rows})
	}
	if inputs != nil {
		out.Refresh, out.Inputs = true, []run.SurfaceInput{}
		for _, in := range inputs {
			out.Inputs = append(out.Inputs, run.SurfaceInput{Path: in.Path, Kind: in.Kind, Min: in.Min, Max: in.Max, Enum: in.Enum})
		}
	}
	return out
}

// surfaceFailed writes the operator's line (the source and a fixed word for what happened, never a value or an upstream's text) and returns the
// failure the run ends with.
func (t *turn) surfaceFailed(source, class string) error {
	t.h.Log.Warn("a surface could not be made", "run", t.claim.RunID, "source", source, "class", class)
	return surfaceFailure{}
}

// surfaceError turns a refusal of Render into what ends the run. A credential that cannot be used ends it as for any tool call (D38).
func (t *turn) surfaceError(err error) error {
	var f *run.Failure
	if errors.As(err, &f) {
		return f
	}
	if errors.Is(err, run.ErrFenced) {
		return run.ErrFenced
	}
	return t.surfaceFailed(surfaceClass(err))
}

// surfaceClass is the operator's account of a Render that failed: the source, when there is one, and a fixed word.
func surfaceClass(err error) (source, class string) {
	class = "encode"
	var be *binding.Error
	var fe *fetchError
	switch {
	case errors.Is(err, errNotShownData):
		class = "not_shown"
	case errors.As(err, &be):
		source, class = be.Source, bindingKind(be)
		if errors.As(err, &fe) {
			class = fe.class
		}
	}
	return source, class
}

// fetchError carries a fixed word only: nothing of the upstream's answer travels in an error.
type fetchError struct{ class string }

func (e *fetchError) Error() string { return "data tool: " + e.class }

// surfaceCaller is whoever a surface's data is fetched for: a turn of a run, or a member's refresh (D313). It has the verified data tools and the
// credential; everything else of a fetch is the same for both.
type surfaceCaller interface {
	dataToolOf(source string) (dataTool, bool)
	dataGateway() *Gateway
	fetchTimeout() time.Duration
	gatewayBearer() (string, error)
	refusedBearer(refused string) (string, error) // the bearer to try once more after a 401, or the failure
}

func (t *turn) dataToolOf(source string) (dataTool, bool) {
	tool, ok := t.surface.tools[source]
	return tool, ok
}
func (t *turn) dataGateway() *Gateway { return t.gateway }
func (t *turn) fetchTimeout() time.Duration {
	return durationOr(t.h.SurfaceFetchTimeout, surfaceFetchTimeout)
}

// surfaceFetcher is the binder's Fetcher over the gateway (D303): the caller's own delegated credential, the parameters the binder checked and nothing
// else, the structuredContent only, valid against the schema the gateway listed.
type surfaceFetcher struct {
	t surfaceCaller
	n int
}

func (f *surfaceFetcher) Fetch(ctx context.Context, source string, params map[string]any) ([]binding.Row, error) {
	t, gw := f.t, f.t.dataGateway()
	tool, ok := t.dataToolOf(source)
	if f.n++; !ok || f.n > binding.MaxDataRequests {
		return nil, &fetchError{"not_verified"}
	}
	args, err := json.Marshal(params)
	if err != nil {
		return nil, &fetchError{"arguments"}
	}
	bearer, err := t.gatewayBearer()
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, t.fetchTimeout())
	defer cancel()
	call := func(b string) (*mcpclient.CallResult, error) {
		return gw.Client.CallToolWithin(cctx, gw.Endpoint, b, tool.name, args, surfaceResponseBytes)
	}
	res, err := call(bearer)
	if mcpclient.Unauthorized(err) { // D38: renewed once
		if bearer, err = t.refusedBearer(bearer); err != nil {
			return nil, err
		}
		if res, err = call(bearer); mcpclient.Unauthorized(err) {
			return nil, refusedCredential()
		}
	}
	var rpc *mcpclient.RPCError
	var he *mcpclient.HTTPError
	switch {
	case err != nil && cctx.Err() != nil:
		return nil, &fetchError{"timeout"}
	case errors.As(err, &rpc):
		return nil, &fetchError{"rpc_error"}
	case errors.As(err, &he):
		return nil, &fetchError{"http_error"}
	case err != nil:
		return nil, &fetchError{"transport"}
	case res.IsError:
		return nil, &fetchError{"tool_error"}
	case len(res.StructuredContent) == 0:
		return nil, &fetchError{"no_structure"}
	}
	doc, err := structout.Parse(res.StructuredContent, surfaceResponseBytes, surfaceDataDepth)
	if err != nil {
		return nil, &fetchError{"not_readable"}
	}
	violation, err := tool.schema.Validate(cctx, doc.Tree, structout.Budget)
	switch {
	case errors.Is(err, structout.ErrBudget):
		return nil, &fetchError{"schema_budget"}
	case err != nil:
		return nil, &fetchError{"timeout"}
	case violation != nil:
		return nil, &fetchError{"schema_violation"}
	}
	var row binding.Row
	dec := json.NewDecoder(bytes.NewReader(doc.Bytes))
	dec.UseNumber()
	if err := dec.Decode(&row); err != nil || row == nil {
		return nil, &fetchError{"not_an_object"}
	}
	return []binding.Row{row}, nil
}

// surfaceFailureOf says how a processor's error of a surface ends the run: its code and words.
func surfaceFailureOf(err error) (code, message string, ok bool) {
	var sf surfaceFailure
	if errors.As(err, &sf) {
		return run.FailSurfaceFetch, surfaceFetchMessage, true
	}
	var f *run.Failure
	if errors.As(err, &f) {
		return f.Code, f.Message, true
	}
	return "", "", false
}
