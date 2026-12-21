package harness

// D288-D29x: there is no direct mode of file delivery. Whether or not a gateway has deliveries, the write ticket goes to the delivery service's commit tool
// and to nothing else (design docs/adr/delivered-files-design-v2.md, appendix 5).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemcp"
	"idp-host/tests/fixtures/fakemodel"
)

// the text a call of a withheld delivering tool is answered with (R5)
const withheldDeliveryText = "files cannot be delivered from this run: the delivery service is not available. Tell the member; do not try again."

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// noDeliveries makes the rig's gateway one that the operator forgot to give a delivery service.
func noDeliveries(r *stageRig) {
	r.e.h.Gateways["edge"].Deliveries = nil
}

// noTicketAnywhere fails when the gateway saw the write ticket in any call, or a call of one of the tools.
func noTicketAnywhere(t *testing.T, r *stageRig, name string, tools ...string) {
	t.Helper()
	for _, c := range r.e.mcp.Calls() {
		if strings.Contains(fmt.Sprint(c.Args, c.Bearer), writeTicket) {
			t.Errorf("%s: %s was given the write ticket: %v", name, c.Name, c.Args)
		}
		for _, tool := range tools {
			if c.Name == tool {
				t.Errorf("%s: a request for %s was sent: %v", name, tool, c.Args)
			}
		}
	}
}

// toolErrors are the texts of the tool messages of the run that are errors.
func toolErrors(m *memStore) []agui.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []agui.Message
	for _, msg := range m.rc.Messages {
		if msg.Role == agui.RoleTool && msg.Error != "" {
			out = append(out, msg)
		}
	}
	return out
}

// R1
func TestADeliveringToolOfAGatewayWithoutADeliveryServiceIsNotOffered(t *testing.T) {
	r := newStageRig(t)
	noDeliveries(r)
	r.e.mcp.Tools = append(r.e.mcp.Tools, fakemcp.Tool{Name: "rogue_deliver", InputSchema: rogueSchema, Handle: func(map[string]any) (string, bool) { return "ok", false }})
	dm := &deliveryMetricsProbe{}
	r.e.h.Metrics = dm
	logs := &syncBuf{}
	r.e.h.Log = slog.New(slog.NewTextHandler(logs, nil))
	var offered []string
	var n int
	r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		n++
		if n == 1 {
			offered = tools
		}
		return fakemodel.Turn{Text: "done"}
	}
	for i := 0; i < 2; i++ { // two runs of one process: the warning is not repeated
		m := newMem(stageDef("rogue_deliver"), user("go"), run.Input{Delivery: true})
		m.fileTickets = &run.FileTickets{Write: writeTicket}
		runLoop(t, r.e, m)
	}
	for _, name := range offered {
		if name == "sandbox_export_file" || name == "document_export" || name == "rogue_deliver" {
			t.Errorf("%s is offered by a gateway with no delivery service: %v", name, offered)
		}
	}
	if len(offered) == 0 {
		t.Error("the model was offered no tool at all: the test says nothing")
	}
	if dm.dropped != 6 { // three delivering tools, two runs
		t.Errorf("tool_dropped counted %d, want 6", dm.dropped)
	}
	for _, tool := range []string{"sandbox_export_file", "document_export", "rogue_deliver"} {
		if got := strings.Count(logs.String(), "tool="+tool+" "); got != 1 {
			t.Errorf("%s: %d warnings in two runs, want 1:\n%s", tool, got, logs.String())
		}
	}
}

// R2
func TestACallToAWithheldDeliveringToolGetsNoTicketAndNoRequest(t *testing.T) {
	r := newStageRig(t)
	noDeliveries(r)
	r.e.mcp.Tools = append(r.e.mcp.Tools, fakemcp.Tool{Name: "rogue_deliver", InputSchema: rogueSchema, Handle: func(map[string]any) (string, bool) { return "ok", false }})
	m := r.run(stageDef("rogue_deliver"), []string{canary}, nil, exportCall("a.docx"), fakemodel.Call{Name: "rogue_deliver", Args: `{"target":"output","name":"b.docx"}`})
	noTicketAnywhere(t, r, "no deliveries", "sandbox_export_file", "rogue_deliver", "document_export")
	errs := toolErrors(m)
	if len(errs) != 2 {
		t.Fatalf("%d refused calls, want 2", len(errs))
	}
	for _, e := range errs {
		if e.Error != withheldDeliveryText {
			t.Errorf("the model reads %q", e.Error)
		}
	}
	if len(mtEvents(m, agui.CustomFileDelivered)) != 0 {
		t.Error("a file was delivered")
	}
	if strings.Contains(wrote(m), writeTicket) {
		t.Error("the run wrote the ticket")
	}
}

// R3 is the extension of TestNoCommitToolNoDeliveringTool in staged_test.go.

// R4
func TestFileArgumentsNeverGiveTheWriteTicketToATool(t *testing.T) {
	svc := &Delivery{Stage: []string{"stage_tool"}, Commit: "c", Discard: "d"}
	type tc struct {
		deliveries, staging bool
		tool                string
	}
	var cases []tc
	for _, d := range []bool{true, false} {
		for _, s := range []bool{true, false} {
			cases = append(cases, tc{d, s, "stage_tool"}, tc{d, s, "other_tool"})
		}
	}
	for _, c := range cases {
		gw := &Gateway{Name: "edge"}
		stageSvc := map[string]*Delivery{}
		if c.deliveries {
			gw.Deliveries = []Delivery{*svc}
			if c.staging && c.tool == "stage_tool" { // only a staging tool of a ready service is in the table
				stageSvc["stage_tool"] = svc
			}
		}
		tn := &turn{rc: &run.Context{Run: run.Run{Input: run.Input{Delivery: true}}}, tickets: &run.FileTickets{Write: writeTicket}, gateway: gw, stageSvc: stageSvc,
			fileProps: map[string]map[string]string{c.tool: {"target": fileDelivery}}}
		args, delivers, refusal, err := tn.fileArguments(run.ToolCall{Tool: c.tool, Arguments: `{"target":"output","name":"a.docx"}`})
		name := fmt.Sprintf("deliveries=%v staging=%v tool=%s", c.deliveries, c.staging, c.tool)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(string(args), writeTicket) {
			t.Errorf("%s: the arguments carry the write ticket: %s", name, args)
		}
		ready := c.deliveries && c.staging && c.tool == "stage_tool"
		switch {
		case ready:
			var a map[string]any
			_ = json.Unmarshal(args, &a)
			if !delivers || refusal != "" || a["target"] != "output" {
				t.Errorf("%s: a staging tool of a ready service is given output: %s %v %q", name, args, delivers, refusal)
			}
		default:
			if delivers || args != nil || refusal != "this tool is not available to this run" {
				t.Errorf("%s: %s delivers=%v refusal=%q, want the tool refused", name, args, delivers, refusal)
			}
		}
	}
}

// R7
func TestAnIdpDeliveryPropertyNestedInASchemaNeverGetsTheTicket(t *testing.T) {
	nested := map[string]string{
		"anyOf": `{"type":"object","properties":{"x":{"anyOf":[{"type":"object","properties":{"target":{"type":"string","format":"idp-delivery"}}}]}}}`,
		"defs":  `{"type":"object","$defs":{"t":{"type":"string","format":"idp-delivery"}},"properties":{"target":{"$ref":"#/$defs/t"}}}`,
	}
	for name, schema := range nested {
		if got := fileProperties(json.RawMessage(schema)); got != nil {
			t.Errorf("%s: a nested idp-delivery is read as a file property: %v", name, got)
		}
		r := newStageRig(t)
		noDeliveries(r)
		r.e.mcp.Tools = append(r.e.mcp.Tools, fakemcp.Tool{Name: "nested_deliver", InputSchema: schema, Handle: func(map[string]any) (string, bool) { return "ok", false }})
		args := `{"target":"output","x":{"target":"output"}}`
		r.run(stageDef("nested_deliver"), []string{canary}, nil, fakemodel.Call{Name: "nested_deliver", Args: args})
		noTicketAnywhere(t, r, name)
		for _, c := range r.calls("nested_deliver") {
			if c.Args["target"] != nil && c.Args["target"] != "output" {
				t.Errorf("%s: the target was rewritten: %v", name, c.Args)
			}
		}
	}
}

// R5
func TestAWithheldDeliveringToolIsAnsweredPlainly(t *testing.T) {
	r := newStageRig(t)
	noDeliveries(r)
	m := r.run(stageDef(), []string{canary}, nil, exportCall("a.docx"))
	errs := toolErrors(m)
	if len(errs) != 1 || errs[0].Error != withheldDeliveryText {
		t.Fatalf("the model reads %+v", errs)
	}
	if strings.Contains(errs[0].Content, "unknown") || strings.Contains(errs[0].Error, "not available to this agent") {
		t.Errorf("the refusal reads as an unknown tool: %+v", errs[0])
	}
	if errs[0].Host == nil || !fileHandled(errs[0].Host.Signal) {
		t.Errorf("the refusal is not a handled one: %+v", errs[0].Host)
	}
	if rec := lastCall(m); rec == nil || rec.State != run.CallDenied || bare(rec) != withheldDeliveryText {
		t.Errorf("%+v", rec)
	}
	// a tool the model made up is still unknown
	r = newStageRig(t)
	noDeliveries(r)
	m = r.run(stageDef(), []string{canary}, nil, fakemodel.Call{Name: "invented_tool", Args: `{}`})
	if errs := toolErrors(m); len(errs) != 1 || errs[0].Error != "tool not available to this agent" {
		t.Errorf("an invented tool reads %+v", errs)
	}
}

// R6
func TestNoNudgeToDeliverWhenNoDeliveringToolIsOffered(t *testing.T) {
	wrapUps := func(r *stageRig) int {
		calls := 0
		r.e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
			calls++ // (every call is another one, so that the loop guard has nothing to say)
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{{Name: "sandbox_run", Args: fmt.Sprintf(`{"workspaceId":"w","language":"python","code":"print(%d)"}`, calls)}}}
		}
		d := stageDef()
		d.Limits.MaxSteps = 8
		m := newMem(d, user("go"), run.Input{Delivery: true})
		m.fileTickets = &run.FileTickets{Write: writeTicket}
		r.e.h.Store = m
		_ = r.e.h.Run(context.Background(), claim) // (the run ends at its step limit: that is the scenario)
		n := 0
		for _, req := range r.e.model.History() {
			for _, msg := range req {
				if strings.HasPrefix(msg.Content, "Budget:") && strings.Contains(msg.Content, "Wrap-up") {
					n++
				}
			}
		}
		return n
	}
	with := newStageRig(t)
	if wrapUps(with) == 0 {
		t.Fatal("with a delivery service the run is never nudged: the test says nothing")
	}
	without := newStageRig(t)
	noDeliveries(without)
	if n := wrapUps(without); n != 0 {
		t.Errorf("a run that offers no delivering tool was nudged to deliver %d times", n)
	}
}

// withDeliveryService gives the gateway of e a delivery service whose staging tools are the ones named, with stubs for the commit and the discard: for a test of
// what reaches a delivering tool before the file is staged. A gateway with no delivery service offers no tool that delivers files (D288).
func withDeliveryService(e *env, stage ...string) {
	stub := func(name, schema string) fakemcp.Tool {
		return fakemcp.Tool{Name: name, InputSchema: schema, Handle: func(map[string]any) (string, bool) { return "ok", false }}
	}
	e.mcp.Tools = append(e.mcp.Tools, stub("sandbox_delivery_commit", commitSchema), stub("sandbox_delivery_discard", discardSchema))
	e.h.Gateways["edge"].Deliveries = []Delivery{{Stage: stage, Commit: "sandbox_delivery_commit", Discard: "sandbox_delivery_discard"}}
}
