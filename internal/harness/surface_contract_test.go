package harness

// EII's contract cases (package contract) against the HOST's surface path (design docs/adr/host-surface-handler-design.md 4; ADR-0001 D310): the
// answer is parsed as the HOST parses it, the data is served by a tool of a fake gateway and fetched by the HOST's own fetcher.
//
// A case with Requests is run as a whole run of the harness (the HOST's schema, check, processor and events). The surface id of a run is the HOST's
// (tenant and run), so it is mapped to the case's before the comparison. A case without Requests is a graph under EII's static schema, which the
// HOST never asks a model for: it is run through the HOST's fetcher and encoder with a renderer that takes no data requests. A "member/" case carries
// values the member set, which no run has: it goes the way of a refresh (SurfaceRefresher), and its origins are read from the report.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/idp-xyz/idp-eii/contract"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/mcpclient"
	"idp-host/internal/run"
	"idp-host/internal/structout"
	"idp-host/tests/fixtures/fakemcp"
)

func TestTheHostsSurfacePathKeepsEIIsContract(t *testing.T) {
	t.Log(contract.Summary())
	members := 0
	contract.Run(t, func(ctx context.Context, c contract.Case) ([]byte, error) {
		rows := c.Data["shipment_profit"]
		tool := fakemcp.ShipmentProfit(surfaceTool, nil)
		tool.OutputSchema = `{"type":"object"}` // what is wrong with the data is the binder's to say in these cases
		tool.Structured = func(map[string]any) any {
			if len(rows) == 1 {
				return rows[0]
			}
			return rows
		}
		fx := &fakemcp.Server{Results: map[string]string{}, Tools: []fakemcp.Tool{tool}}
		xs := httptest.NewServer(fx.Handler())
		defer xs.Close()
		e := newSurfaceEnv(t, nil, nil, nil)
		e.gw.Endpoint = xs.URL + "/mcp"
		e.gw.Client = &mcpclient.Client{HTTP: mcpclient.NewHTTPClient(5*time.Second, nil), Info: mcpclient.ClientInfo{Name: "idp-host", Version: "test"}}
		e.p1.replies = []soReply{{text: string(c.ModelOutput)}}
		d := surfaceDef()
		d.Model.Fallbacks = nil
		d.Output.MaxAttempts = 1
		d.Output.Surface.Currency = c.Spec.Currency
		d.Output.Surface.Session = c.Request.Params["shipment_profit"]

		compiled := d
		compiled.Tools.Gateway = "edge"
		compiled.Normalize()
		if err := compiled.Validate(); err != nil {
			assertFetches(t, c, fx) // a release with such a session is never compiled: nothing runs
			return nil, err
		}
		var event []byte
		var err error
		if c.Class == "member" {
			members++
			event, err = memberSurface(ctx, t, e.h, compiled, c)
		} else if c.Requests {
			m := e.run(d, nil)
			if m.status != run.StatusCompleted {
				err = errors.New(m.failCode)
				if len(snapshots(m)) != 0 {
					t.Errorf("a refused run sent a surface")
				}
			} else if acts := snapshots(m); len(acts) == 1 {
				raw, _ := json.Marshal(acts[0])
				event = []byte(strings.ReplaceAll(string(raw), expectedSurfaceID("t", "run_1"), "eii_"+c.RunID))
			} else {
				err = errors.New("no surface")
			}
		} else {
			event, err = staticSurface(ctx, e.h, d, c)
		}
		assertFetches(t, c, fx)
		return event, err
	})
	if members != 14 {
		t.Errorf("%d member cases went through the refresh", members)
	}
}

// memberSurface is the HOST's path of a refresh: the stored graph is opened under its release, the member's values are checked, then it is rendered.
func memberSurface(ctx context.Context, t *testing.T, h *Harness, d agent.Definition, c contract.Case) ([]byte, error) {
	s, err := (&SurfaceRefresher{Gateways: h.Gateways}).OpenSurface(&agent.Document{Definition: d}, string(c.ModelOutput))
	if err != nil {
		t.Errorf("the graph of a member case does not open: %v", err)
		return nil, err
	}
	if bad := s.CheckSet(c.Request.Set); bad != nil {
		if bad["stage"] != c.Stage || bad["kind"] != "bad_parameter" {
			t.Errorf("refused with %v, the case says %s", bad, c.Stage)
		}
		return nil, errors.New("refused")
	}
	out, err := s.Render(ctx, "t", "run_1", c.Request.Set, "")
	if err != nil {
		return nil, err
	}
	got := map[string]map[string]string{}
	for _, src := range out.Bound.Sources {
		got[src.Source] = src.Params
	}
	if !reflect.DeepEqual(got, c.Origins) {
		t.Errorf("origins %v, want %v", got, c.Origins)
	}
	raw, err := json.Marshal(out.Snapshot)
	return []byte(strings.ReplaceAll(string(raw), expectedSurfaceID("t", "run_1"), "eii_"+c.RunID)), err
}

// staticSurface is the HOST's path for a graph without data requests: parse, the check of the strings, then the HOST's fetcher and encoder.
func staticSurface(ctx context.Context, h *Harness, d agent.Definition, c contract.Case) ([]byte, error) {
	doc, err := structout.Parse(c.ModelOutput, 64<<10, 32)
	if err != nil {
		return nil, err
	}
	if hasNotShown(doc.Strings) || hasNotShown(doc.Values) {
		return nil, errors.New("not shown")
	}
	d.Normalize()
	m := newMem(d, user("q"), run.Input{})
	h.Store = m
	h.defaults()
	tn := &turn{h: h, ctx: ctx, callCtx: ctx, claim: claim, rc: &run.Context{Run: m.rc.Run, Release: &agent.Document{Definition: d}}, def: d}
	if err := tn.prepareSurface(d.Output.Surface); err != nil {
		return nil, err
	}
	r, err := d.Output.Surface.Renderer(&surfaceFetcher{t: tn})
	if err != nil {
		return nil, err
	}
	r.Requests = false
	ev, _, err := renderSurface(ctx, r, c.RunID, doc.Bytes, c.Request)
	if err != nil {
		return nil, err
	}
	return json.Marshal(agui.Event(ev))
}

// assertFetches: the data tool was called with the case's parameters, and not at all where the case says so.
func assertFetches(t *testing.T, c contract.Case, fx *fakemcp.Server) {
	t.Helper()
	if c.Fetch == nil {
		return
	}
	calls := fx.Calls()
	want, ok := c.Fetch["shipment_profit"]
	if !ok {
		if len(calls) != 0 {
			t.Errorf("%d fetches where there must be none", len(calls))
		}
		return
	}
	if len(calls) != 1 {
		t.Errorf("%d fetches", len(calls))
		return
	}
	got, _ := json.Marshal(calls[0].Args)
	exp, _ := json.Marshal(want)
	if !contract.SameJSON(got, exp) {
		t.Errorf("fetched with %s, want %s", got, exp)
	}
}
