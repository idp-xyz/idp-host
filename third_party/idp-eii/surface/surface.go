// Package surface is the whole path from a model's structured output to the AG-UI event, in the order HOST must keep
// (ADR-0001 D3, D5, D9, D10): strict parse and schema check, the EII validator, the binder with its Fetcher outside the
// model, and the ACTIVITY_SNAPSHOT encoder. HOST's structured-output handler (H2, H4) can call Render, or can
// implement the same steps itself and prove it with package contract.
//
// HOST judges whether a model's answer is valid before any data is fetched: it calls Check in its answer validation and,
// for the answer it accepted, Render afterwards with the same bytes and the same Request. Check fetches nothing.
//
// The event that Render returns carries business data (the data model). Send it to Workspace only; never to a model.
// Unless the Spec sets MoneyObject, its content also names the Spec's currency and that currency's minor digits
// (ADR-0001 D30).
package surface

import (
	"context"
	"errors"

	"github.com/idp-xyz/idp-eii/a2ui"
	"github.com/idp-xyz/idp-eii/a2ui/agui"
	"github.com/idp-xyz/idp-eii/binding"
	"github.com/idp-xyz/idp-eii/catalog"
	"github.com/idp-xyz/idp-eii/validate"
)

// Stages of a refusal.
const (
	StageGraph  = "graph"  // the output does not match the schema, or the validator refuses the graph
	StageBind   = "bind"   // the binder refuses: parameters, fetch, fields, values, limits
	StageEncode = "encode" // the event cannot be built (for example it exceeds the snapshot limit)
)

// Error says in which stage a model output was refused; errors.Is and errors.As reach the cause (validate.ErrShape,
// a *binding.Error, agui.ErrTooLarge).
type Error struct {
	Stage string
	Err   error
}

func (e *Error) Error() string { return "surface: refused at " + e.Stage + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Renderer renders model outputs against one Spec and one Fetcher.
type Renderer struct {
	Binder *binding.Binder
	// Requests says the model was constrained with Binder.Schema() (binding.SchemaFor of the Spec) and so may choose
	// sources and set their parameters in "dataRequests" (ADR-0001 D5, D25). Render then checks the output against that
	// schema and hands the model's requests to Bind. When false the model got the static catalog.ComponentGraphSchema,
	// has no data requests, and an output that carries them is refused.
	Requests bool
}

// Rendered is the event to send, and what was bound.
type Rendered struct {
	Event  a2ui.Object
	Report binding.Report
}

// Check does everything of Render that needs no data: the strict parse and the schema check, the EII validator and
// binding.Binder.Check. It calls no Fetcher and builds no event. A refusal is the *Error Render would return (stage
// StageGraph or StageBind). After a Check that passed, Render of the same bytes and req can only fail on the data (stage
// StageBind) or in the encoder (StageEncode). req.Model is overwritten as in Render.
func (r *Renderer) Check(modelOutput []byte, req binding.Request) error {
	nodes, req, err := r.parse(modelOutput, req)
	if err != nil {
		return err
	}
	if err := r.Binder.Check(nodes, req); err != nil {
		return &Error{StageBind, err}
	}
	return nil
}

// Inputs lists what the member may set on the surface of modelOutput under req (binding.Binder.Inputs): paths, kinds and
// ranges, never a value. It makes the checks of Check, with the same refusals, and fetches nothing, so a caller that
// needs the list does not have to call Check as well.
func (r *Renderer) Inputs(modelOutput []byte, req binding.Request) ([]binding.Input, error) {
	nodes, req, err := r.parse(modelOutput, req)
	if err != nil {
		return nil, err
	}
	inputs, err := r.Binder.Inputs(nodes, req)
	if err != nil {
		return nil, &Error{StageBind, err}
	}
	return inputs, nil
}

// parse is the part of Render and Check before the binder. On success r.Binder is not nil.
func (r *Renderer) parse(modelOutput []byte, req binding.Request) ([]a2ui.Object, binding.Request, error) {
	var nodes []a2ui.Object
	var err error
	if r != nil && r.Requests && r.Binder != nil {
		var g *validate.Graph
		if g, err = validate.ParseGraphWith(modelOutput, r.Binder.Schema()); err == nil {
			nodes = g.Nodes
			// what the model asked for is the only source of Model; a caller's own value is dropped
			req.Model = g.Requests
		}
	} else {
		req.Model = nil
		nodes, err = validate.ParseGraph(modelOutput)
	}
	if err != nil {
		return nil, req, &Error{StageGraph, err}
	}
	if r == nil || r.Binder == nil {
		return nil, req, &Error{StageBind, errors.New("no binder")}
	}
	return nodes, req, nil
}

// Render turns a model's structured output into the ACTIVITY_SNAPSHOT of run runID. req holds the values HOST pins
// (req.Params) and those the member set (req.Set), both passed on as they are; req.Model is always overwritten by what the model's own output asked for. On any refusal it returns an
// *Error and no event; the caller then sends agui.DeleteSnapshot if it has already sent a snapshot, and ends the run
// with its own error event.
func (r *Renderer) Render(ctx context.Context, runID string, modelOutput []byte, req binding.Request) (*Rendered, error) {
	nodes, req, err := r.parse(modelOutput, req)
	if err != nil {
		return nil, err
	}
	res, err := r.Binder.Bind(ctx, nodes, req)
	if err != nil {
		return nil, &Error{StageBind, err}
	}
	ev, err := agui.SurfaceSnapshot(runID, catalog.Rules.CatalogID, r.Binder.SnapshotCurrency(), res.DataModel, nodes)
	if err != nil {
		return nil, &Error{StageEncode, err}
	}
	return &Rendered{Event: ev, Report: res.Report}, nil
}
