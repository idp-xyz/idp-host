package run

import (
	"context"
	"encoding/json"
	"time"

	"github.com/idp-xyz/idp-eii/binding"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
)

// SurfaceRefreshable says whether the surface of the run is one that may be refreshed at all (ADR-0001 D314): a member's own run, not an evaluation's
// and not a sub-agent's. Whether it can be right now (its release is still the agent's current one, the data tools are usable) is asked at each refresh.
func (r *Run) SurfaceRefreshable() bool { return r.Purpose == "" && r.ParentRunID == "" }

// SurfaceRefresher binds stored surfaces again for the API (D313). The harness implements it with the code that binds the surface of a run.
type SurfaceRefresher interface {
	// OpenSurface checks the stored graph of a run (the content of its activity message) again, under its release. Any error means that the surface can
	// no longer be bound: the bytes, the release or the Spec are not what they were.
	OpenSurface(doc *agent.Document, content string) (StoredSurface, error)
}

// StoredSurface is a stored graph that passed the checks of a surface answer again.
type StoredSurface interface {
	// Gateway is the name of the gateway its data tools are on.
	Gateway() string
	// Inputs are what the member may set: the inputs the graph shows and the release does not pin. Declarations, never a value.
	Inputs() []binding.Input
	// CheckSet says why the member's values cannot be set: a fixed stage and kind, nil when they can. Nothing is fetched.
	CheckSet(set map[string]any) map[string]any
	// Render fetches the data as the holder of bearer and binds it with the member's values. tenant and runID are the original run's, so that the
	// snapshot is the same surface (D308). Every error is a *SurfaceError.
	Render(ctx context.Context, tenant, runID string, set map[string]any, bearer string) (*RenderedSurface, error)
}

// RenderedSurface is a refreshed surface: the ACTIVITY_SNAPSHOT, and the report idp.host/surface.bound would carry.
type RenderedSurface struct {
	Snapshot agui.Event
	Bound    SurfaceBound
}

// SurfaceBound is the value of idp.host/surface.bound, and the bound of a refresh (D307, D314). It has no field that could hold a value of the data, of
// the release's session, of the model or of the member.
type SurfaceBound struct {
	Sources []SurfaceBoundSource `json:"sources"`
	Ms      int64                `json:"ms"`
	// Inputs are what the member may set on the surface, and Refresh says that it can be refreshed: both or neither. An empty list is a surface that can
	// be refreshed and has nothing to set.
	Inputs  []SurfaceInput `json:"inputs,omitzero"`
	Refresh bool           `json:"refresh,omitempty"`
}

// SurfaceBoundSource is one source that was read.
type SurfaceBoundSource struct {
	Source string            `json:"source"`
	Params map[string]string `json:"params"` // where each parameter came from: session | member | model | default
	Rows   int               `json:"rows"`
}

// SurfaceInput declares one value the member may set: the key of set, the kind and the range.
type SurfaceInput struct {
	Path string   `json:"path"`
	Kind string   `json:"kind"` // int | bool | enum
	Min  *int64   `json:"min,omitempty"`
	Max  *int64   `json:"max,omitempty"`
	Enum []string `json:"enum,omitempty"`
}

// SurfaceRefreshRequest is the body of POST /v1/runs/{id}/surface/refresh. A null takes back what the member set before; a path left out keeps it.
type SurfaceRefreshRequest struct {
	Set map[string]any `json:"set,omitempty"`
}

// SurfaceView is what a refresh returns, and what GET /v1/runs/{id}/surface returns of the last one.
type SurfaceView struct {
	Snapshot json.RawMessage `json:"snapshot"` // the ACTIVITY_SNAPSHOT
	Bound    json.RawMessage `json:"bound"`    // a SurfaceBound
	AsOf     time.Time       `json:"asOf"`
}

// SurfaceError is a refresh that could not be made: the member's code and fixed words, and the operator's source and class. Nothing of an upstream and
// no value is in it.
type SurfaceError struct{ Code, Message, Source, Class string }

// Error implements error.
func (e *SurfaceError) Error() string { return e.Code + ": " + e.Class }
