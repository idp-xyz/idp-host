package run_test

// The published contract idp.telos.host (idp-contracts/idp.telos.host/<version>) is produced here.
// api/contracts/schema.json is written by hand; these tests prove it describes exactly what the
// agent package seals, what the API serves as a run record and which caller options the API
// accepts. api/contracts/examples.json is generated from Go values (go test ./internal/run -run
// TestContract -update) and checked on every run, so every published example is a document the
// implementation actually produces (releases, runs) or accepts unchanged (run options).

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/idp-xyz/idp-eii/binding"
	"github.com/idp-xyz/idp-eii/surface"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"idp-host/adapters/store/postgres"
	"idp-host/internal/agent"
	"idp-host/internal/canonical"
	"idp-host/internal/run"
)

var update = flag.Bool("update", false, "regenerate api/contracts/examples.json from the Go values")

const (
	contractDir = "../../api/contracts"
	contractID  = "urn:idp:telos:host:1.25.0"
)

type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external reference %q is not loaded", url)
}

type contract struct {
	t    *testing.T
	c    *jsonschema.Compiler
	defs map[string]*jsonschema.Schema
	raw  map[string]any
}

func loadContract(t *testing.T) *contract {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contractDir, "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(noLoader{})
	c.AssertFormat()
	if err := c.AddResource(contractID, doc); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	return &contract{t: t, c: c, defs: map[string]*jsonschema.Schema{}, raw: raw}
}

func (k *contract) schema(def string) *jsonschema.Schema {
	if s := k.defs[def]; s != nil {
		return s
	}
	loc := contractID
	if def != "" {
		loc += "#/$defs/" + def
	}
	s, err := k.c.Compile(loc)
	if err != nil {
		k.t.Fatalf("compile %s: %v", loc, err)
	}
	k.defs[def] = s
	return s
}

var roots = map[string]bool{"AgentRelease": true, "SkillRelease": true, "Envelope": true, "AgentRun": true, "RunOptions": true}

func (k *contract) validate(def string, raw []byte) error {
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if err := k.schema(def).Validate(inst); err != nil {
		return fmt.Errorf("%s: %w", def, err)
	}
	if roots[def] {
		if err := k.schema("").Validate(inst); err != nil {
			return fmt.Errorf("root oneOf rejects a valid %s: %w", def, err)
		}
	}
	return nil
}

func exampleSkill() *agent.SkillDocument {
	return &agent.SkillDocument{SchemaVersion: agent.SkillSchemaVersion, ReleaseID: "c4d5e6f7-5b6d-4c8e-9f01-23456789abcf", TenantID: "1a2b3c4d-0000-4000-8000-000000000001",
		SkillID: "a1b2c3d4-0000-4000-8000-000000000004", SkillName: "customs-declaration", Version: 2, CreatedAt: "2026-11-03T11:00:00Z", CreatedBy: "alice", ApprovedBy: "bob",
		Definition: agent.SkillDefinition{Instructions: "When a shipment crosses a border, prepare the customs declaration with the declaration tool and ask before filing.",
			Tools: []string{"parcel__file_declaration", "parcel__get_tariff"}, Confirmation: map[string]string{"parcel__file_declaration": agent.ConfirmConfirm},
			Resources: []agent.Resource{{Name: "incoterms", MediaType: "text/markdown", Content: "| Term | Risk passes |\n|---|---|\n| EXW | at the seller's premises |\n| DAP | at the named place |"},
				{Name: "tariff-chapters", MediaType: "application/json", Content: `{"01":"Live animals","02":"Meat"}`, OnDemand: true}}}}
}

func exampleDocuments() (full, minimal *agent.Document) {
	temp := 0.2
	skillEnv, _ := agent.SealSkill(exampleSkill())
	skill := exampleSkill()
	skill.Definition.Normalize()
	full = &agent.Document{SchemaVersion: agent.SchemaVersion, ReleaseID: "7f3c1a2e-5b6d-4c8e-9f01-23456789abcd", TenantID: "1a2b3c4d-0000-4000-8000-000000000001",
		AgentID: "9e8d7c6b-0000-4000-8000-000000000002", AgentName: "parcel-assistant", Version: 3, CreatedAt: "2026-11-03T12:00:00Z", CreatedBy: "alice", ApprovedBy: "bob",
		Definition: agent.Definition{Instructions: "You help operators with parcels. Use tools for facts; never invent shipment data.",
			Model: agent.ModelProfile{Provider: "local", Model: "qwen3.8-flash", Temperature: &temp, MaxOutputTokens: 2048, Fallbacks: []agent.ModelRef{{Provider: "cloud", Model: "claude-sonnet-5-5"}},
				Routing: &agent.Routing{Strategy: agent.RouteCost, Candidates: []agent.Candidate{
					{Provider: "local", Model: "qwen3.8-flash", CostPer1kInput: 0, CostPer1kOutput: 0, Capabilities: []string{"tools", "reasoning"}, MaxContextTokens: 131072},
					{Provider: "cloud", Model: "claude-sonnet-5-5", CostPer1kInput: 3, CostPer1kOutput: 15, Capabilities: []string{"tools", "reasoning", "vision", "longContext"}, MaxContextTokens: 1000000}}}},
			Tools:        agent.ToolPolicy{Gateway: "edge", Allow: []string{"parcel__create_shipment", "parcel__file_declaration", "parcel__get_shipment", "parcel__get_tariff"}},
			Confirmation: agent.ConfirmationPolicy{Default: agent.ConfirmAuto, Tools: map[string]string{"parcel__create_shipment": agent.ConfirmConfirm}},
			Limits:       agent.Limits{MaxSteps: 12, MaxToolCallsPerStep: 4, RunTimeoutSeconds: 600, ConfirmationTimeoutSeconds: 1800, MaxTokensPerRun: 200000, MaxSubagentDepth: 2},
			Skills:       []agent.SkillRef{{Name: "customs-declaration", Version: 2}},
			Subagents: []agent.SubagentRef{{Name: "tariff-expert", Version: 4, Description: "Delegate tariff classification questions (HS codes, duty rates) to the tariff expert."},
				{Name: "carrier-desk", Description: "Ask the carrier's own agent about pickup slots and surcharges.", A2A: &agent.A2ARef{CardURL: "https://agents.carrier.example/a2a/agents/desk/.well-known/agent-card.json"}}},
			SkillMerge: agent.SkillMerge{Instructions: agent.MergeAppend, Tools: agent.MergeCeiling, Confirmation: agent.MergeStrictest},
			Guards: agent.Guards{Input: agent.InputGuard{ToolResults: "block", Context: "wrap"},
				Output: agent.OutputGuard{Patterns: []string{`(?i)internal use only`}, Redact: []string{"email", "card"}, Classifier: "moderation", OnError: "block", Strict: true}},
			Context: agent.ContextPolicy{CMI: true, Purpose: "parcel operations assistant", MaxTokens: 3000, MaxItems: 12, Kinds: []string{"memory", "knowledge"}, Sources: []string{"ops-handbook"}, OnError: "skip", OnStale: "refresh", Tools: []string{"knowledge__search", "knowledge__read", "knowledge__find"}, Rewrite: "model"},
			Evaluation: agent.Evaluation{Required: true, Cases: []agent.EvalCase{
				{Name: "greets", Input: "hello", Expect: agent.Expectation{Contains: []string{"parcel"}, NoToolCall: true, MaxSteps: 1}},
				{Name: "looks-up-shipment", Input: "where is shipment 42?", Expect: agent.Expectation{ToolCalled: "parcel__get_shipment", NotContains: []string{"I cannot"}, Matches: `(?i)shipment 42`}}}}},
		Skills: []agent.EmbeddedSkill{{Name: "customs-declaration", Version: 2, Digest: skillEnv.Digest, Definition: skill.Definition}},
		Subagents: []agent.EmbeddedSubagent{{Name: "tariff-expert", AgentID: "5a6b7c8d-0000-4000-8000-000000000005", Version: 4, Digest: "sha256:" + strings.Repeat("7e", 32)},
			{Name: "carrier-desk", A2A: &agent.A2ARef{CardURL: "https://agents.carrier.example/a2a/agents/desk/.well-known/agent-card.json"}}}}
	minimal = &agent.Document{SchemaVersion: agent.SchemaVersion, ReleaseID: "0b1c2d3e-5b6d-4c8e-9f01-23456789abce", TenantID: "1a2b3c4d-0000-4000-8000-000000000001",
		AgentID: "4f5e6d7c-0000-4000-8000-000000000003", AgentName: "faq", Version: 1, CreatedAt: "2026-11-03T12:30:00Z", CreatedBy: "alice",
		Definition: agent.Definition{Instructions: "Answer questions about the handbook.", Model: agent.ModelProfile{Provider: "local", Model: "qwen3.8-flash"}}}
	return full, minimal
}

// exampleSurface is a release whose answer is a surface the HOST binds (1.19.0, D299).
func exampleSurface() *agent.Document {
	return &agent.Document{SchemaVersion: agent.SchemaVersion, ReleaseID: "6d7e8f90-5b6d-4c8e-9f01-23456789abd2", TenantID: "1a2b3c4d-0000-4000-8000-000000000001",
		AgentID: "b7c8d9e0-0000-4000-8000-000000000006", AgentName: "shipment-profit", Version: 1, CreatedAt: "2026-12-22T11:00:00Z", CreatedBy: "alice", ApprovedBy: "bob",
		Definition: agent.Definition{Instructions: "Lay out the profit of the shipments.", Model: agent.ModelProfile{Provider: "local", Model: "qwen3.8-flash", Effort: "off"},
			Tools: agent.ToolPolicy{Gateway: "edge"},
			Output: &agent.Output{Format: "json", Delivery: agent.DeliverActivity, Surface: &agent.Surface{Catalog: "https://idp.xyz/eii/catalogs/profit-lab/v2", Spec: "profit-lab",
				Currency: "CNY", Sources: map[string]agent.SurfaceSource{"shipment_profit": {Tool: "fin__shipment_profit"}}, Session: map[string]any{"legalEntity": "SH01"}}}}}
}

// exampleStructured is a release whose answer is structured output (1.16.0, D128): no tools, a thinking effort, delivered as an activity.
func exampleStructured() *agent.Document {
	return &agent.Document{SchemaVersion: agent.SchemaVersion, ReleaseID: "5c6d7e8f-5b6d-4c8e-9f01-23456789abd1", TenantID: "1a2b3c4d-0000-4000-8000-000000000001",
		AgentID: "6a7b8c9d-0000-4000-8000-000000000006", AgentName: "surface-planner", Version: 1, CreatedAt: "2026-12-03T09:00:00Z", CreatedBy: "alice", ApprovedBy: "bob",
		Definition: agent.Definition{Instructions: "Plan the view the user asked for.", Model: agent.ModelProfile{Provider: "local", Model: "qwen3.8-flash", Effort: agent.EffortLow},
			Output: &agent.Output{Format: "json", Delivery: agent.DeliverActivity, ActivityType: "example/plan", MaxBytes: 32768,
				Schema: json.RawMessage(`{"additionalProperties":false,"properties":{"id":{"type":"integer"},"title":{"description":"the heading","type":"string"}},"required":["id","title"],"type":"object"}`)}}}
}

// exampleLead is a release that delegates with a structured brief, to an agent of the tenant and to a remote one, under a ceiling over the whole tree (1.25.0, D410, D420).
func exampleLead() *agent.Document {
	card := &agent.A2ARef{CardURL: "https://agents.carrier.example/a2a/agents/desk/.well-known/agent-card.json"}
	return &agent.Document{SchemaVersion: agent.SchemaVersion, ReleaseID: "8e9f0a1b-5b6d-4c8e-9f01-23456789abd3", TenantID: "1a2b3c4d-0000-4000-8000-000000000001",
		AgentID: "c8d9e0f1-0000-4000-8000-000000000007", AgentName: "clearance-lead", Version: 1, CreatedAt: "2026-12-24T09:00:00Z", CreatedBy: "alice", ApprovedBy: "bob",
		Definition: agent.Definition{Instructions: "Split a clearance question into parts, delegate them, check what comes back and write the conclusion.",
			Model:  agent.ModelProfile{Provider: "local", Model: "qwen3.8-flash"},
			Limits: agent.Limits{MaxSteps: 12, MaxToolCallsPerStep: 8, RunTimeoutSeconds: 900, ConfirmationTimeoutSeconds: 900, MaxTokensPerRun: 200000, MaxTokensPerTree: 1000000, MaxSubagentDepth: 1},
			Subagents: []agent.SubagentRef{{Name: "tariff-expert", Version: 4, Description: "Delegate tariff classification questions (HS codes, duty rates) to the tariff expert.", Brief: agent.BriefStructured},
				{Name: "carrier-desk", Description: "Ask the carrier's own agent about pickup slots and surcharges.", A2A: card, Brief: agent.BriefStructured}}},
		Subagents: []agent.EmbeddedSubagent{{Name: "tariff-expert", AgentID: "5a6b7c8d-0000-4000-8000-000000000005", Version: 4, Digest: "sha256:" + strings.Repeat("7e", 32)}, {Name: "carrier-desk", A2A: card}}}
}

func exampleRuns(releaseID, digest string) []run.Run {
	at := time.Date(2026, 11, 3, 13, 0, 0, 0, time.UTC)
	return []run.Run{
		{ID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1B", ThreadID: "thr-ops-42", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "carol",
			Status: run.StatusCompleted, StepCount: 2, TraceID: "4bf92f3577b34da6a3ce929d0e0e4736", ContextPackageID: "pkg_01JD7Q3Z8M8T0G3C6N4V9S2B00",
			DeadlineAt: at.Add(10 * time.Minute), CreatedAt: at, StartedAt: at.Add(time.Second), FinishedAt: at.Add(9 * time.Second)},
		{ID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1C", ThreadID: "thr-ops-42", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "carol",
			Status: run.StatusAwaitingInput, StepCount: 1, DeadlineAt: at.Add(20 * time.Minute), CreatedAt: at.Add(10 * time.Minute), StartedAt: at.Add(10*time.Minute + time.Second)},
		{ID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1E", ThreadID: "thr-ops-44", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "carol",
			Status: run.StatusAwaitingSubagent, StepCount: 1, DeadlineAt: at.Add(30 * time.Minute), CreatedAt: at.Add(20 * time.Minute), StartedAt: at.Add(20*time.Minute + time.Second)},
		{ID: run.ChildRunID("run_01JD7Q3Z8M8T0G3C6N4V9S2A1E", "call_tariff_1"), ThreadID: run.ChildRunID("run_01JD7Q3Z8M8T0G3C6N4V9S2A1E", "call_tariff_1"), AgentID: "5a6b7c8d-0000-4000-8000-000000000005",
			ReleaseID: "e1f2a3b4-5b6d-4c8e-9f01-23456789abd0", ReleaseDigest: "sha256:" + strings.Repeat("7e", 32), Owner: "carol", Status: run.StatusRunning, StepCount: 1,
			ParentRunID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1E", Depth: 1, DeadlineAt: at.Add(30 * time.Minute), CreatedAt: at.Add(20*time.Minute + 2*time.Second), StartedAt: at.Add(20*time.Minute + 3*time.Second)},
		{ID: "eval_7f3c1a2e5b6d4c8e9f0123456789abcd_0", ThreadID: "eval_7f3c1a2e5b6d4c8e9f0123456789abcd_0", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "alice",
			Status: run.StatusCompleted, StepCount: 1, Purpose: run.PurposeEvaluation, DeadlineAt: at.Add(40 * time.Minute), CreatedAt: at.Add(30 * time.Minute), StartedAt: at.Add(30*time.Minute + time.Second), FinishedAt: at.Add(30*time.Minute + 4*time.Second)},
		// 1.11.0 (D49), 1.13.0 (D70): a run that read a document of the knowledge base, searched and read the web; the numbers are the HOST's,
		// one list for both kinds, in the order they were given (idp-web's own numbers, 7 and 9, are only in webN). [2] was cited, [3] was only
		// found by the search, and the answer also wrote [8], which the tree never gave.
		{ID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1F", ThreadID: "thr-ops-45", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "carol",
			Status: run.StatusCompleted, StepCount: 4, DeadlineAt: at.Add(50 * time.Minute), CreatedAt: at.Add(40 * time.Minute), StartedAt: at.Add(40*time.Minute + time.Second), FinishedAt: at.Add(40*time.Minute + 20*time.Second),
			Sources: []run.WebSource{
				{N: 2, Title: "Port of Rotterdam: customs clearance times", URL: "https://www.portofrotterdam.example/en/customs", FetchedAt: "2026-11-03T13:41:07Z", WebN: 7,
					SHA256: "5d41402abc4b2a76b9719d911017c592a1b2c3d4e5f60718293a4b5c6d7e8f90", Cited: true},
				{N: 3, Title: "Duty rates, chapter 84", URL: "https://tariff.example/hs/84", WebN: 9},
				{N: 4, Title: "报关单填写规范", URL: "https://customs.example.cn/guide?id=5", FetchedAt: "2026-11-03T13:41:30Z", WebN: 12, SHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}},
			KnowledgeSources: []run.KnowledgeSource{{N: 1, Title: "Customs handbook", DocumentID: "doc-handbook-12", Where: "page 3; Clearance > Times", Source: "ops-handbook", Cited: true,
				Locator: &run.Locator{Headings: []string{"Clearance", "Times [2]"}, Page: 3}},
				{N: 5, Title: "Rate sheet", DocumentID: "doc-rates-3", Where: "sheet Q3 A12:F40", Source: "ops-handbook", Locator: &run.Locator{Sheet: "Q3", Range: "A12:F40"}}},
			UnlistedCitations:   []int{5},
			UnverifiedCitations: []int{8}},
		// 1.25.0 (D404): the member cancelled the run while a call waited for them; what they had written to it meanwhile was given to no step
		{ID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1G", ThreadID: "thr-ops-46", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "carol",
			Status: run.StatusCanceled, StepCount: 2, CancelRequested: true, DeadlineAt: at.Add(60 * time.Minute), CreatedAt: at.Add(50 * time.Minute), StartedAt: at.Add(50*time.Minute + time.Second), FinishedAt: at.Add(53 * time.Minute),
			UndeliveredMessages: []run.UndeliveredMessage{{MessageID: exampleMessage, Content: "只要 9 月的，单位用欧元", CreatedAt: at.Add(52 * time.Minute)}}},
		{ID: "run_01JD7Q3Z8M8T0G3C6N4V9S2A1D", ThreadID: "thr-ops-43", AgentID: "9e8d7c6b-0000-4000-8000-000000000002", ReleaseID: releaseID, ReleaseDigest: digest, Owner: "carol",
			Status: run.StatusFailed, StepCount: 12, CancelRequested: false, FailureCode: run.FailStepLimit, FailureMessage: "the run reached its limit of 12 steps",
			ExecutionRef: "eer:execution:0192f3a1", DeadlineAt: at.Add(30 * time.Minute), CreatedAt: at.Add(20 * time.Minute), StartedAt: at.Add(20*time.Minute + time.Second), FinishedAt: at.Add(25 * time.Minute)},
	}
}

// exampleOptions: what EER sends for one agent turn, and a caller that only pins a release.
func exampleOptions(digest string) []run.Options {
	return []run.Options{
		{ExecutionRef: "execution:shipment-7f3a", ToolExecution: run.ToolExecutionCaller, ReleaseDigest: digest, MaxOutputTokens: 1024},
		{ReleaseDigest: digest},
		// a Workspace member's request with a file to edit and a file to deliver (D37)
		{Attachments: []run.Attachment{{Ref: "6f1c2a9e-8d4b-4c3a-9e21-0b7d5f3a8c41", Name: "报价单.docx", MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			Size: 48213, SHA256: strings.Repeat("3b", 32), Ticket: exampleTicket}}, Delivery: &run.Delivery{Ticket: exampleTicket}},
		// 1.9.0: files with the level their owner system gave them (D43)
		{Attachments: []run.Attachment{
			{Ref: "0c9d4e7a-51b2-4f6e-8a3d-2e6b9c1f7d05", Name: "并购方案.xlsx", MediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
				Size: 91822, SHA256: strings.Repeat("7c", 32), Sensitivity: "confidential", Ticket: exampleTicket},
			{Ref: "a41f6b20-7e9c-4d18-b5a3-9f2c8e6d1b77", Name: "公开年报.pdf", MediaType: "application/pdf", Size: 204811, SHA256: strings.Repeat("9d", 32),
				Sensitivity: "public", Ticket: exampleTicket}}},
		// 1.17.0: an image with the view ticket the HOST uses to show it to a model that can see (D202)
		{Attachments: []run.Attachment{{Ref: "e17b3c58-2a40-4d9f-b6c1-7a05d8f2c394", Name: "现场照片.png", MediaType: "image/png", Size: 214011, SHA256: strings.Repeat("5e", 32),
			Ticket: exampleTicket, ViewTicket: exampleTicket}}},
		// 1.23.0: a follow-up without a file of its own; two images of earlier runs may be shown to the model again (D339)
		{Delivery: &run.Delivery{Ticket: exampleTicket}, EarlierImages: []run.EarlierImage{{Ref: "e17b3c58-2a40-4d9f-b6c1-7a05d8f2c394", ViewTicket: exampleTicket},
			{Ref: "5c0f7a91-6b3d-4e28-8f14-d92b06ce7a55", ViewTicket: exampleTicket}}},
	}
}

// exampleMessage has the shape of the id the HOST gives a member's message.
const exampleMessage = "msg_3f1c9a5e7b2d4068a1c3e5f70918b2d4"

// exampleTicket has the shape of a ticket (the HOST does not read it).
const exampleTicket = "eyJhbGciOiJFUzI1NiIsImtpZCI6IndzLTEifQ.eyJhdWQiOiJpZHAtd29ya3NwYWNlLWZpbGVzIn0.c2lnbmF0dXJl"

// exampleSurfaceView is what a refresh with the member's target returns (1.21.0): the snapshot is EII's own rendering of the example data.
func exampleSurfaceView(t *testing.T) run.SurfaceView {
	t.Helper()
	row := binding.Row{"revenueCents": 4250000, "costCents": 3930000, "profitCents": 320000, "marginPct": 7.5, "targetPct": 41, "requiredRevenueCents": 6661017, "gapCents": 2411017, "shipments": []any{}}
	b, err := binding.New(binding.ProfitLab("CNY"), &binding.MemoryFetcher{Data: map[string][]binding.Row{"shipment_profit": {row}}})
	if err != nil {
		t.Fatal(err)
	}
	graph := `{"components":[{"id":"root","component":"Column","children":["target","gap"]},{"id":"target","component":"MarginSlider","label":"目标毛利率","value":{"@path":"/targetPct"}},` +
		`{"id":"gap","component":"MoneyMetric","label":"差额","value":{"@path":"/gapCents"}}],"dataRequests":[]}`
	out, err := (&surface.Renderer{Binder: b, Requests: true}).Render(context.Background(), "0123456789abcdef0123456789abcdef", []byte(graph), binding.Request{Set: map[string]any{"/targetPct": 41}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(out.Event)
	if err != nil {
		t.Fatal(err)
	}
	lo, hi := int64(0), int64(50)
	bound, _ := json.Marshal(run.SurfaceBound{Sources: []run.SurfaceBoundSource{{Source: "shipment_profit", Params: map[string]string{"target": "member", "order": "default", "lossOnly": "default"}, Rows: 1}},
		Ms: 84, Inputs: []run.SurfaceInput{{Path: "/targetPct", Kind: "int", Min: &lo, Max: &hi}}, Refresh: true})
	return run.SurfaceView{Snapshot: snapshot, Bound: bound, AsOf: time.Date(2026, 12, 22, 9, 30, 0, 0, time.UTC)}
}

type example struct {
	Definition string          `json:"definition"`
	Value      json.RawMessage `json:"value"`
}

type examplesFile struct {
	Description string    `json:"description"`
	GeneratedBy string    `json:"generatedBy"`
	Examples    []example `json:"examples"`
}

func buildExamples(t *testing.T) []byte {
	t.Helper()
	full, minimal := exampleDocuments()
	var out []example
	add := func(def string, v any) {
		raw, err := canonical.Canonical(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, example{Definition: def, Value: raw})
	}
	fullEnv, err := agent.Seal(full)
	if err != nil {
		t.Fatal(err)
	}
	minEnv, err := agent.Seal(minimal)
	if err != nil {
		t.Fatal(err)
	}
	add("AgentRelease", json.RawMessage(fullEnv.Document))
	add("AgentRelease", json.RawMessage(minEnv.Document))
	structEnv, err := agent.Seal(exampleStructured())
	if err != nil {
		t.Fatal(err)
	}
	add("AgentRelease", json.RawMessage(structEnv.Document))
	surfaceEnv, err := agent.Seal(exampleSurface())
	if err != nil {
		t.Fatal(err)
	}
	add("AgentRelease", json.RawMessage(surfaceEnv.Document))
	leadEnv, err := agent.Seal(exampleLead())
	if err != nil {
		t.Fatal(err)
	}
	add("AgentRelease", json.RawMessage(leadEnv.Document))
	skillEnv, err := agent.SealSkill(exampleSkill())
	if err != nil {
		t.Fatal(err)
	}
	add("SkillRelease", json.RawMessage(skillEnv.Document))
	add("Envelope", fullEnv)
	add("Envelope", skillEnv)
	for _, r := range exampleRuns(full.ReleaseID, fullEnv.Digest) {
		add("AgentRun", r)
	}
	for _, o := range exampleOptions(fullEnv.Digest) {
		add("RunOptions", o)
	}
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	add("Erasure", postgres.Erasure{ID: "0f9a6c2e-5a3b-4f0e-9a52-2f6f7f0a1c11", Status: "pending", RequestedBy: "eraser-1", ApprovedBy: "eraser-2", ReasonDigest: strings.Repeat("ab", 32), Attempts: 1, CreatedAt: at, UpdatedAt: at,
		Domains: map[string]postgres.Domain{"conversations": {Status: "done", Rows: 14, At: at}, "credentials": {Status: "pending"}}})
	for _, set := range []map[string]any{nil, {"/targetPct": 41}, {"/targetPct": nil}} { // 1.21.0: as before, a value of the member's, and taking it back (D314)
		add("SurfaceRefreshRequest", run.SurfaceRefreshRequest{Set: set})
	}
	add("SurfaceView", exampleSurfaceView(t))
	add("ContextPolicy", agent.ContextPolicy{CMI: true, Package: agent.PackageOff, Purpose: "parcel operations assistant", MaxItems: 12, Tools: agent.KnowledgeTools}) // 1.24.0 (D357)
	for _, m := range []run.RunMessage{{State: run.MessageWaiting}, {State: run.MessageDelivered, Step: 3}, {State: run.MessageUndelivered}} {                         // 1.25.0 (D400): taken in; a repeat after it was delivered; a repeat after the run ended
		m.MessageID, m.RunID, m.CreatedAt = exampleMessage, "run_01JD7Q3Z8M8T0G3C6N4V9S2A1G", time.Date(2026, 11, 3, 13, 52, 0, 0, time.UTC)
		add("RunMessage", m)
	}
	fullText := "季度报告\x1e一、概述\x1e本季度收入同比增长 12.5%。"
	add("StagedDelivery", run.StagedDelivery{Stage: strings.Repeat("a1", 16), SHA256: strings.Repeat("3b", 32), Name: "季度报告.docx", Size: 48213, Verdict: "ok",
		MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Forms: &run.StagedForms{Full: &fullText}, Checked: "text"})
	add("StagedDelivery", run.StagedDelivery{Stage: strings.Repeat("c4", 16), SHA256: strings.Repeat("5d", 32), Name: "photo.png", Size: 90210, Verdict: "ok", MediaType: "image/png", Checked: "image"})
	add("StagedDelivery", run.StagedDelivery{Size: 48213, Verdict: "active_content", Detail: "docx.field.DDEAUTO", Name: "季度报告.docx", SHA256: strings.Repeat("3b", 32), MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"})
	add("StagedDelivery", run.StagedDelivery{Stage: strings.Repeat("e5", 16), Size: 48213, Verdict: "unreadable", Detail: "zip.overlap", Name: "report.docx", SHA256: strings.Repeat("7a", 32), MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"})
	b, err := json.MarshalIndent(examplesFile{
		Description: "idp.telos.host 1.25.0 的示例：每一个都是 idp-host 实际产出或原样接受的文档（AgentRelease 经 agent.Seal 密封，AgentRun 是 API 返回的运行记录，RunOptions 经 run.ParseOptions 解析后原样往返）。",
		GeneratedBy: "go test ./internal/run -run TestContract -update",
		Examples:    out,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func TestContractExamplesAreGeneratedAndValid(t *testing.T) {
	want := buildExamples(t)
	path := filepath.Join(contractDir, "examples.json")
	if *update {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, want) {
		t.Fatalf("%s is out of date; run: go test ./internal/run -run TestContract -update", path)
	}
	var f examplesFile
	if err := json.Unmarshal(have, &f); err != nil {
		t.Fatal(err)
	}
	k := loadContract(t)
	seen := map[string]int{}
	for i, x := range f.Examples {
		seen[x.Definition]++
		if err := k.validate(x.Definition, x.Value); err != nil {
			t.Errorf("example %d (%s): %v", i, x.Definition, err)
		}
		switch x.Definition {
		case "AgentRelease":
			digest, _ := canonical.Digest(x.Value)
			if _, err := agent.Open(&agent.Envelope{Digest: digest, Document: x.Value}); err != nil {
				t.Errorf("example %d: the implementation rejects the published AgentRelease: %v", i, err)
			}
		case "SkillRelease":
			digest, _ := canonical.Digest(x.Value)
			if _, err := agent.OpenSkill(&agent.Envelope{Digest: digest, Document: x.Value}); err != nil {
				t.Errorf("example %d: the implementation rejects the published SkillRelease: %v", i, err)
			}
		case "Envelope":
			var env agent.Envelope
			if err := json.Unmarshal(x.Value, &env); err != nil {
				t.Fatal(err)
			}
			if _, err := agent.Open(&env); err != nil {
				if _, err2 := agent.OpenSkill(&env); err2 != nil {
					t.Errorf("example %d: the implementation rejects the published Envelope: %v / %v", i, err, err2)
				}
			}
		case "AgentRun":
			var r run.Run
			dec := json.NewDecoder(bytes.NewReader(x.Value))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&r); err != nil {
				t.Errorf("example %d: not a run record: %v", i, err)
				continue
			}
			back, _ := canonical.Canonical(r)
			if want, _ := canonical.Canonical(x.Value); !bytes.Equal(back, want) {
				t.Errorf("example %d: run record does not round-trip:\n%s\n%s", i, want, back)
			}
		case "RunOptions":
			o, err := run.ParseOptions(x.Value)
			if err != nil {
				t.Errorf("example %d: the API rejects the published RunOptions: %v", i, err)
				continue
			}
			back, _ := canonical.Canonical(o)
			if want, _ := canonical.Canonical(x.Value); !bytes.Equal(back, want) {
				t.Errorf("example %d: run options do not round-trip:\n%s\n%s", i, want, back)
			}
		}
	}
	for def := range roots {
		if seen[def] == 0 {
			t.Errorf("no example for %s", def)
		}
	}
}

// TestContractFieldsMatchGo: every definition is closed, its properties are exactly the struct's
// JSON fields and required is exactly the fields without omitempty/omitzero.
func TestContractFieldsMatchGo(t *testing.T) {
	k := loadContract(t)
	defs := k.raw["$defs"].(map[string]any)
	strs := func(v any) []string {
		var out []string
		list, _ := v.([]any) // a definition with no required fields has no required (SourceLocator)
		for _, x := range list {
			out = append(out, x.(string))
		}
		sort.Strings(out)
		return out
	}
	props := func(def string) []string {
		var out []string
		for name := range defs[def].(map[string]any)["properties"].(map[string]any) {
			out = append(out, name)
		}
		sort.Strings(out)
		return out
	}
	closed := map[string]any{"AgentRelease": agent.Document{}, "Definition": agent.Definition{}, "ModelProfile": agent.ModelProfile{}, "ModelRef": agent.ModelRef{},
		"ToolPolicy": agent.ToolPolicy{}, "ConfirmationPolicy": agent.ConfirmationPolicy{}, "Limits": agent.Limits{}, "Envelope": agent.Envelope{}, "AgentRun": run.Run{},
		"SkillRef": agent.SkillRef{}, "SkillDefinition": agent.SkillDefinition{}, "EmbeddedSkill": agent.EmbeddedSkill{}, "SkillRelease": agent.SkillDocument{},
		"RunOptions": run.Options{}, "SubagentRef": agent.SubagentRef{}, "EmbeddedSubagent": agent.EmbeddedSubagent{}, "SkillMerge": agent.SkillMerge{}, "Resource": agent.Resource{},
		"Guards": agent.Guards{}, "InputGuard": agent.InputGuard{}, "OutputGuard": agent.OutputGuard{}, "Evaluation": agent.Evaluation{}, "EvalCase": agent.EvalCase{}, "Expectation": agent.Expectation{},
		"Routing": agent.Routing{}, "Output": agent.Output{}, "Candidate": agent.Candidate{}, "A2ARef": agent.A2ARef{}, "ContextPolicy": agent.ContextPolicy{},
		"FileAttachment": run.Attachment{}, "FileDelivery": run.Delivery{}, "EarlierImage": run.EarlierImage{}, "RunSource": run.WebSource{}, "KnowledgeSource": run.KnowledgeSource{}, "SourceLocator": run.Locator{}, "Erasure": postgres.Erasure{}, "ErasureDomain": postgres.Domain{}, "StagedDelivery": run.StagedDelivery{},
		"Surface": agent.Surface{}, "SurfaceSource": agent.SurfaceSource{},
		"SurfaceBound": run.SurfaceBound{}, "SurfaceBoundSource": run.SurfaceBoundSource{}, "SurfaceInput": run.SurfaceInput{}, "SurfaceRefreshRequest": run.SurfaceRefreshRequest{}, "SurfaceView": run.SurfaceView{},
		"RunMessage": run.RunMessage{}, "UndeliveredMessage": run.UndeliveredMessage{}}
	for def, zero := range closed {
		d, ok := defs[def].(map[string]any)
		if !ok {
			t.Errorf("definition %s missing", def)
			continue
		}
		if d["additionalProperties"] != false {
			t.Errorf("%s: additionalProperties must be false", def)
		}
		var fields, required []string
		rt := reflect.TypeOf(zero)
		for i := 0; i < rt.NumField(); i++ {
			tag := rt.Field(i).Tag.Get("json")
			name, opts, _ := strings.Cut(tag, ",")
			if name == "-" {
				continue
			}
			fields = append(fields, name)
			if !strings.Contains(opts, "omitempty") && !strings.Contains(opts, "omitzero") {
				required = append(required, name)
			}
		}
		sort.Strings(fields)
		sort.Strings(required)
		if got := props(def); !reflect.DeepEqual(got, fields) {
			t.Errorf("%s: schema properties %v, Go fields %v", def, got, fields)
		}
		if got := strs(d["required"]); !reflect.DeepEqual(got, required) {
			t.Errorf("%s: schema required %v, Go non-omitempty fields %v", def, got, required)
		}
		for _, key := range []string{"title", "description", "x-idp-telos-owner"} {
			if s, _ := d[key].(string); s == "" {
				t.Errorf("%s: %s missing", def, key)
			}
		}
	}
	if len(defs) != len(closed) {
		t.Errorf("schema has %d definitions, the registry lists %d", len(defs), len(closed))
	}
}

func set(m map[string]any, path string, v any) {
	keys := strings.Split(path, ".")
	var cur any = m
	for i, key := range keys {
		last := i == len(keys)-1
		switch node := cur.(type) {
		case map[string]any:
			if last {
				node[key] = v
				return
			}
			cur = node[key]
		case []any:
			var idx int
			fmt.Sscanf(key, "%d", &idx)
			if last {
				node[idx] = v
				return
			}
			cur = node[idx]
		}
	}
}

// TestContractRejectsWhatOpenRejects: documents the implementation refuses are refused by the schema
// too, where the rule is expressible.
func TestContractRejectsWhatOpenRejects(t *testing.T) {
	k := loadContract(t)
	full, _ := exampleDocuments()
	env, err := agent.Seal(full)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		path  string
		value any
	}{
		"wrong schemaVersion":           {"schemaVersion", "idp.host.agent/v2"},
		"version zero":                  {"version", 0},
		"bad agent name":                {"agentName", "Parcel Assistant"},
		"empty instructions":            {"definition.instructions", ""},
		"bad provider":                  {"definition.model.provider", "Local Provider"},
		"temperature out of range":      {"definition.model.temperature", 3},
		"fallback without model":        {"definition.model.fallbacks.0", map[string]any{"provider": "x"}},
		"bad tool name":                 {"definition.tools.allow.0", "bad name"},
		"bad confirmation default":      {"definition.confirmation.default", "ask"},
		"bad confirmation override":     {"definition.confirmation.tools", map[string]any{"x": "maybe"}},
		"steps out of range":            {"definition.limits.maxSteps", 1000},
		"unknown top-level field":       {"extra", true},
		"unknown definition field":      {"definition.extra", true},
		"another package":               {"definition.context", map[string]any{"cmi": true, "package": "none", "tools": []any{"knowledge__find"}}},
		"no package, no tools":          {"definition.context", map[string]any{"cmi": true, "package": "off"}},
		"no package, but onStale":       {"definition.context", map[string]any{"cmi": true, "package": "off", "tools": []any{"knowledge__find"}, "onStale": "refresh"}},
		"no package, but its budget":    {"definition.context", map[string]any{"cmi": true, "package": "off", "tools": []any{"knowledge__find"}, "maxTokens": 100}},
		"skill digest malformed":        {"skills.0.digest", "sha256:zz"},
		"skill bad tool":                {"skills.0.definition.tools.0", "bad name"},
		"skill ref bad name":            {"definition.skills.0.name", "Customs"},
		"subagent digest malformed":     {"subagents.0.digest", "sha256:zz"},
		"subagent ref no text":          {"definition.subagents.0.description", ""},
		"subagent ref bad name":         {"definition.subagents.0.name", "Tariff Expert"},
		"merge rule unknown":            {"definition.skillMerge.tools", "mix"},
		"depth out of range":            {"definition.limits.maxSubagentDepth", 9},
		"tree ceiling out of range":     {"definition.limits.maxTokensPerTree", 1_000_000_001},
		"tree ceiling negative":         {"definition.limits.maxTokensPerTree", -1},
		"brief of another kind":         {"definition.subagents.0.brief", "yaml"},
		"resource bad media type":       {"skills.0.definition.resources.0.mediaType", "image/png"},
		"resource empty content":        {"skills.0.definition.resources.0.content", ""},
		"resource bad name":             {"skills.0.definition.resources.0.name", "has space"},
		"reserved allow entry":          {"definition.tools.allow.0", "agent__tariff-expert"},
		"reserved skill tool":           {"skills.0.definition.tools.0", "resource__read"},
		"reserved skill knowledge tool": {"skills.0.definition.tools.0", "knowledge__read"},
		"guard input mode unknown":      {"definition.guards.input.toolResults", "sanitize"},
		"guard redact unknown":          {"definition.guards.output.redact.0", "ssn"},
		"guard onError unknown":         {"definition.guards.output.onError", "retry"},
		"guard pattern empty":           {"definition.guards.output.patterns.0", ""},
		"eval case bad name":            {"definition.evaluation.cases.0.name", "has space"},
		"eval case empty input":         {"definition.evaluation.cases.0.input", ""},
		"eval max steps too high":       {"definition.evaluation.cases.0.expect.maxSteps", 1000},
		"eval tool not a name":          {"definition.evaluation.cases.1.expect.toolCalled", "bad name"},
		"unknown evaluation field":      {"definition.evaluation.extra", true},
		"routing strategy unknown":      {"definition.model.routing.strategy", "random"},
		"routing no candidates":         {"definition.model.routing.candidates", []any{}},
		"candidate bad capability":      {"definition.model.routing.candidates.0.capabilities.0", "telepathy"},
		"candidate negative price":      {"definition.model.routing.candidates.1.costPer1kInput", -1},
		"a2a card not a url":            {"definition.subagents.1.a2a.cardUrl", "carrier-desk"},
		"context onError unknown":       {"definition.context.onError", "retry"},
		"context onStale unknown":       {"definition.context.onStale", "ignore"},
		"context kind unknown":          {"definition.context.kinds.0", "secrets"},
		"context budget too high":       {"definition.context.maxTokens", 64000},
		"context source not a name":     {"definition.context.sources.0", "Ops Handbook"},
		"unknown context field":         {"definition.context.ttl", 30},
		"context tool unknown":          {"definition.context.tools.0", "knowledge__delete"},
		"context tool repeated":         {"definition.context.tools", []any{"knowledge__find", "knowledge__find"}},
		"context tool too many":         {"definition.context.tools", []any{"knowledge__search", "knowledge__read", "knowledge__find", "knowledge__find"}},
		"context rewrite unknown":       {"definition.context.rewrite", "history"},
		"reserved knowledge tool":       {"definition.tools.allow.0", "knowledge__search"},
		"a2a embedded not a url":        {"subagents.1.a2a.cardUrl", "nope"},
	}
	// cross-reference rules only the implementation can check (a schema cannot relate two arrays)
	implOnly := map[string]struct {
		path  string
		value any
	}{
		"context tools without cmi":   {"definition.context", map[string]any{"tools": []any{"knowledge__find"}}},
		"context rewrite without cmi": {"definition.context", map[string]any{"rewrite": "model"}},
		"skill name mismatch":         {"skills.0.name", "other-skill"},
		"embedded skill missing":      {"skills", []any{}},
		"skill version mismatch":      {"skills.0.version", 3},
		"subagent name mismatch":      {"subagents.0.name", "other-agent"},
		"subagent missing":            {"subagents", []any{}},
		"subagent is itself":          {"subagents.0.agentId", "9e8d7c6b-0000-4000-8000-000000000002"},
		"skill tool over ceiling":     {"skills.0.definition.tools.0", "parcel__pay_duty"},
		"guard bad regex":             {"definition.guards.output.patterns.0", "("},
		"guard onError no classifier": {"definition.guards.output", map[string]any{"onError": "block"}},
		"eval duplicate case":         {"definition.evaluation.cases.1.name", "greets"},
		"eval empty expectation":      {"definition.evaluation.cases.0.expect", map[string]any{}},
		"eval contradiction":          {"definition.evaluation.cases.1.expect", map[string]any{"toolCalled": "x", "noToolCall": true}},
		"eval required no cases":      {"definition.evaluation", map[string]any{"required": true, "cases": []any{}}},
		"candidate duplicated":        {"definition.model.routing.candidates.1", map[string]any{"provider": "local", "model": "qwen3.8-flash"}},
		"a2a ref pinned version":      {"definition.subagents.1.version", 2},
		"a2a embedded with digest":    {"subagents.1.digest", "sha256:" + strings.Repeat("ab", 32)},
		"local embedded as remote":    {"subagents.0.a2a", map[string]any{"cardUrl": "https://x.example/card.json"}},
	}
	for name, c := range implOnly {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(env.Document))
		dec.UseNumber()
		_ = dec.Decode(&m)
		set(m, c.path, c.value)
		raw, _ := canonical.Canonical(m)
		digest, _ := canonical.Digest(json.RawMessage(raw))
		if _, err := agent.Open(&agent.Envelope{Digest: digest, Document: raw}); err == nil {
			t.Errorf("%s: the implementation accepts it", name)
		}
	}
	for name, c := range cases {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(env.Document))
		dec.UseNumber()
		_ = dec.Decode(&m)
		set(m, c.path, c.value)
		raw, _ := canonical.Canonical(m)
		if err := k.validate("AgentRelease", raw); err == nil {
			t.Errorf("%s: schema accepts it", name)
		}
		digest, _ := canonical.Digest(json.RawMessage(raw))
		if _, err := agent.Open(&agent.Envelope{Digest: digest, Document: raw}); err == nil {
			t.Errorf("%s: the implementation accepts it", name)
		}
	}
	runCases := map[string]struct {
		path  string
		value any
	}{
		"unknown status":    {"status", "DONE"},
		"bad run id":        {"runId", "run 1"},
		"bad digest":        {"releaseDigest", "sha256:zz"},
		"negative steps":    {"stepCount", -1},
		"bad trace id":      {"traceId", "xyz"},
		"unknown run field": {"arguments", "x"},
		"empty owner":       {"owner", ""},
		"bad deadline":      {"deadlineAt", "tomorrow"},
		"negative depth":    {"depth", -1},
		"bad parent id":     {"parentRunId", "run 1"},
		"unknown purpose":   {"purpose", "test"},
	}
	r := exampleRuns(full.ReleaseID, env.Digest)[0]
	for name, c := range runCases {
		b, _ := json.Marshal(r)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		set(m, c.path, c.value)
		raw, _ := canonical.Canonical(m)
		if err := k.validate("AgentRun", raw); err == nil {
			t.Errorf("run %s: schema accepts it", name)
		}
	}
	// every option value the API refuses (422) is refused by the schema too
	optionCases := map[string]struct {
		key   string
		value any
	}{
		"unknown option":            {"idp.host/unknown", 1},
		"tool execution both":       {run.OptToolExecution, "both"},
		"tool execution null":       {run.OptToolExecution, nil},
		"digest malformed":          {run.OptReleaseDigest, "sha256:zz"},
		"digest uppercase":          {run.OptReleaseDigest, "sha256:" + strings.Repeat("AB", 32)},
		"max tokens zero":           {run.OptMaxOutputTokens, 0},
		"max tokens over the cap":   {run.OptMaxOutputTokens, 1<<20 + 1},
		"max tokens as text":        {run.OptMaxOutputTokens, "512"},
		"execution ref empty":       {run.OptExecutionRef, ""},
		"execution ref with space":  {run.OptExecutionRef, "has space"},
		"execution ref too long":    {run.OptExecutionRef, strings.Repeat("x", 257)},
		"execution ref not visible": {run.OptExecutionRef, "tab\there"},
		"attachments empty":         {run.OptAttachments, []any{}},
		"attachment without ticket": {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32)}}},
		"attachment name with path": {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "../a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket}}},
		"attachment name two lines": {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "a\nb.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket}}},
		"attachment extra field":    {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket, "path": "/x"}}},
		"eleven attachments":        {run.OptAttachments, elevenAttachments()},
		"attachment unknown level":  {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket, "sensitivity": "secret"}}},
		"attachment empty level":    {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket, "sensitivity": ""}}},
		"attachment level a number": {run.OptAttachments, []any{map[string]any{"ref": "f1", "name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket, "sensitivity": 2}}},
		"delivery without ticket":   {run.OptDelivery, map[string]any{}},
		"delivery ticket malformed": {run.OptDelivery, map[string]any{"ticket": "a.b"}},
	}
	opts := exampleOptions(env.Digest)[0]
	for name, c := range optionCases {
		b, _ := json.Marshal(opts)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		m[c.key] = c.value
		raw, _ := canonical.Canonical(m)
		if err := k.validate("RunOptions", raw); err == nil {
			t.Errorf("options %s: schema accepts it", name)
		}
		if _, err := run.ParseOptions(raw); err == nil {
			t.Errorf("options %s: the API accepts it", name)
		}
	}
	// the schema describes only the idp.host/ keys: the API ignores the caller's other keys
	if _, err := run.ParseOptions(json.RawMessage(`{"app/theme":"dark","idp.host/toolExecution":"server"}`)); err != nil {
		t.Errorf("the API rejects a caller's own forwardedProps key: %v", err)
	}
}

// D400, D404: the shapes of a run message are closed: a step belongs to one that was delivered, and a message that was not delivered is said with its text.
func TestContractRejectsRunMessagesTheHostWouldNotAnswer(t *testing.T) {
	k := loadContract(t)
	at := "2026-11-03T13:52:00Z"
	message := func(change map[string]any) []byte {
		m := map[string]any{"messageId": exampleMessage, "runId": "run_1", "state": "waiting", "createdAt": at}
		for key, v := range change {
			if m[key] = v; v == nil {
				delete(m, key)
			}
		}
		raw, _ := json.Marshal(m)
		return raw
	}
	if err := k.validate("RunMessage", message(nil)); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]map[string]any{"another state": {"state": "read"}, "delivered to no step": {"state": "delivered"}, "a step of one that waits": {"step": 2}, "a step of one not delivered": {"state": "undelivered", "step": 2},
		"step 0": {"state": "delivered", "step": 0}, "the text": {"content": "x"}, "no state": {"state": nil}, "an id that is not the HOST's": {"messageId": "m-1"}} {
		if err := k.validate("RunMessage", message(change)); err == nil {
			t.Errorf("%s: the schema accepts it", name)
		}
	}
	undelivered := func(list ...any) []byte {
		raw, _ := json.Marshal(map[string]any{"runId": "run_1", "threadId": "thr_1", "agentId": "a", "releaseId": "r", "releaseDigest": "sha256:" + strings.Repeat("a", 64), "owner": "o",
			"status": "FAILED", "stepCount": 1, "cancelRequested": false, "deadlineAt": at, "createdAt": at, "undeliveredMessages": append([]any{}, list...)})
		return raw
	}
	good := map[string]any{"messageId": exampleMessage, "content": "x", "createdAt": at}
	if err := k.validate("AgentRun", undelivered(good)); err != nil {
		t.Fatal(err)
	}
	many := make([]any, run.MaxMessages+1)
	for i := range many {
		many[i] = good
	}
	for name, raw := range map[string][]byte{"an empty list": undelivered(), "more than a run takes": undelivered(many...), "no text": undelivered(map[string]any{"messageId": exampleMessage, "createdAt": at}),
		"a blank text": undelivered(map[string]any{"messageId": exampleMessage, "content": "", "createdAt": at}), "a text that is too long": undelivered(map[string]any{"messageId": exampleMessage, "content": strings.Repeat("字", run.MaxMessageCharacters+1), "createdAt": at}),
		"a state": undelivered(map[string]any{"messageId": exampleMessage, "content": "x", "createdAt": at, "state": "undelivered"})} {
		if err := k.validate("AgentRun", raw); err == nil {
			t.Errorf("%s: the schema accepts it", name)
		}
	}
	if err := k.validate("AgentRun", undelivered(map[string]any{"messageId": exampleMessage, "content": strings.Repeat("字", run.MaxMessageCharacters), "createdAt": at})); err != nil {
		t.Errorf("the longest text: %v", err)
	}
}

func elevenAttachments() []any {
	var out []any
	for i := 0; i < 11; i++ {
		out = append(out, map[string]any{"ref": fmt.Sprintf("f%d", i), "name": "a.txt", "mediaType": "text/plain", "size": 1, "sha256": strings.Repeat("0a", 32), "ticket": exampleTicket})
	}
	return out
}

func with2(m map[string]any, key string, v any) map[string]any { m[key] = v; return m }

// D49: the shape of the new fields is closed and bounded as the implementation validates what it records: a run that carries
// a source the HOST would never have recorded is not a valid AgentRun.
func TestContractRejectsRunSourcesTheHostWouldNotRecord(t *testing.T) {
	k := loadContract(t)
	good := func() map[string]any {
		return map[string]any{"n": 1, "title": "t", "url": "https://a.example/x", "cited": false}
	}
	base := func(srcs ...map[string]any) []byte {
		list := make([]any, len(srcs))
		for i, s := range srcs {
			list[i] = s
		}
		raw, _ := json.Marshal(map[string]any{"runId": "run_1", "threadId": "thr_1", "agentId": "a", "releaseId": "r", "releaseDigest": "sha256:" + strings.Repeat("a", 64), "owner": "o",
			"status": "COMPLETED", "stepCount": 1, "cancelRequested": false, "deadlineAt": "2026-11-03T13:10:00Z", "createdAt": "2026-11-03T13:00:00Z", "sources": list})
		return raw
	}
	if err := k.validate("AgentRun", base(good())); err != nil {
		t.Fatalf("a valid source is refused: %v", err)
	}
	if err := k.validate("AgentRun", base(with2(good(), "webN", 7), good())); err != nil {
		t.Fatalf("webN: %v", err)
	}
	with := func(key string, v any) map[string]any { m := good(); m[key] = v; return m }
	cases := map[string][]map[string]any{
		"n zero":                              {with("n", 0)},
		"n a string":                          {with("n", "1")},
		"url ftp":                             {with("url", "ftp://a.example/x")},
		"url javascript":                      {with("url", "javascript:alert(1)")},
		"url with a space":                    {with("url", "https://a.example/a b")},
		"sha256 upper case":                   {with("sha256", strings.Repeat("A", 64))},
		"sha256 short":                        {with("sha256", "abc")},
		"fetchedAt not a time":                {with("fetchedAt", "yesterday")},
		"title too long":                      {with("title", strings.Repeat("x", 301))},
		"cited missing":                       {{"n": 1, "title": "t", "url": "https://a.example/x"}},
		"web without an address":              {{"n": 1, "title": "t", "cited": false}},
		"kind is not a field of a web source": {with("kind", "web")},
		"a knowledge source in the web list":  {{"n": 1, "title": "t", "documentId": "d1", "cited": false}},
		"unknown field (excerpt)":             {with("excerpt", "page text")},
	}
	for name, srcs := range cases {
		if err := k.validate("AgentRun", base(srcs...)); err == nil {
			t.Errorf("%s: the schema accepts it", name)
		}
	}
	var many []map[string]any
	for i := 1; i <= 101; i++ {
		many = append(many, with("n", i))
	}
	if err := k.validate("AgentRun", base(many...)); err == nil {
		t.Error("101 sources: the schema accepts them")
	}
	for name, v := range map[string]any{"zero": []int{0}, "repeated": []int{3, 3}, "text": []string{"x"}} {
		raw, _ := json.Marshal(map[string]any{"runId": "run_1", "threadId": "thr_1", "agentId": "a", "releaseId": "r", "releaseDigest": "sha256:" + strings.Repeat("a", 64), "owner": "o",
			"status": "COMPLETED", "stepCount": 1, "cancelRequested": false, "deadlineAt": "2026-11-03T13:10:00Z", "createdAt": "2026-11-03T13:00:00Z", "unverifiedCitations": v})
		if err := k.validate("AgentRun", raw); err == nil {
			t.Errorf("unverifiedCitations %s: the schema accepts it", name)
		}
	}
}

// D75: the knowledge sources are a list of their own, closed and bounded as the HOST records them; and an AgentRun whose every value is as
// long as the HOST can write it is valid against the contract (the cuts of what is recorded fit the schema's lengths).
func TestContractAcceptsKnowledgeSourcesAndTheLongestValuesTheHostRecords(t *testing.T) {
	k := loadContract(t)
	runWith := func(extra map[string]any) []byte {
		m := map[string]any{"runId": "run_1", "threadId": "thr_1", "agentId": "a", "releaseId": "r", "releaseDigest": "sha256:" + strings.Repeat("a", 64), "owner": "o",
			"status": "COMPLETED", "stepCount": 1, "cancelRequested": false, "deadlineAt": "2026-11-03T13:10:00Z", "createdAt": "2026-11-03T13:00:00Z"}
		for key, v := range extra {
			m[key] = v
		}
		raw, _ := json.Marshal(m)
		return raw
	}
	title := strings.Repeat("题", run.MaxSourceText)
	ks := run.Source{N: 999999, Kind: run.KindKnowledge, Title: cmiclientOneLine(strings.Repeat("题", 500), run.MaxSourceText), DocumentID: strings.Repeat("d", 128), Where: cmiclientOneLine(strings.Repeat("x", 3000), 1000), Origin: strings.Repeat("s", 64)}
	ws := run.Source{N: 999999, Kind: run.KindWeb, Title: title, URL: "https://a.example/" + strings.Repeat("p", 2048-len("https://a.example/")), WebN: 999999, FetchedAt: "2026-11-03T13:41:07Z", SHA256: strings.Repeat("f", 64)}
	web, know := run.SplitSources([]run.Source{ws, ks})
	if err := k.validate("AgentRun", runWith(map[string]any{"sources": web, "knowledgeSources": know, "unverifiedCitations": []int{999}, "unlistedCitations": []int{1, 2}})); err != nil {
		t.Fatalf("the longest values the HOST records: %v", err)
	}
	var manyK []run.KnowledgeSource
	for i := 1; i <= 101; i++ {
		manyK = append(manyK, run.KnowledgeSource{N: i, Title: "t", DocumentID: "d"})
	}
	for name, extra := range map[string]map[string]any{
		"101 knowledge sources":                 {"knowledgeSources": manyK},
		"a knowledge source without a document": {"knowledgeSources": []map[string]any{{"n": 1, "title": "t", "cited": false}}},
		"a document id of 129":                  {"knowledgeSources": []run.KnowledgeSource{{N: 1, Title: "t", DocumentID: strings.Repeat("d", 129)}}},
		"a where of 1001":                       {"knowledgeSources": []run.KnowledgeSource{{N: 1, Title: "t", DocumentID: "d", Where: strings.Repeat("w", 1001)}}},
		"a knowledge field is unknown":          {"knowledgeSources": []map[string]any{{"n": 1, "title": "t", "documentId": "d", "cited": false, "url": "https://a.example/"}}},
		"unlisted twice":                        {"unlistedCitations": []int{3, 3}},
	} {
		if err := k.validate("AgentRun", runWith(extra)); err == nil {
			t.Errorf("%s: the schema accepts it", name)
		}
	}
}

// D101 (1.14.0): the locator is CMI's, bounded as CMI bounds a read request's; the event and the representation carry it; a 1.13.0-shaped run
// (no locator) is still valid.
func TestContractAcceptsAKnowledgeSourceLocatorAndRefusesWhatCMIWouldNot(t *testing.T) {
	k := loadContract(t)
	runWith := func(ks any) []byte {
		raw, _ := json.Marshal(map[string]any{"runId": "run_1", "threadId": "thr_1", "agentId": "a", "releaseId": "r", "releaseDigest": "sha256:" + strings.Repeat("a", 64), "owner": "o",
			"status": "COMPLETED", "stepCount": 1, "cancelRequested": false, "deadlineAt": "2026-11-03T13:10:00Z", "createdAt": "2026-11-03T13:00:00Z", "knowledgeSources": ks})
		return raw
	}
	set := SourceSetForTest()
	_, know := run.SplitSources(set.Items)
	if know[0].Locator == nil || know[0].Locator.Headings[1] != "Times [2]" {
		t.Fatalf("the representation carries the locator: %+v", know)
	}
	ev, _ := json.Marshal(set.Event()["knowledgeSources"])
	var fromEvent []json.RawMessage
	if err := json.Unmarshal(ev, &fromEvent); err != nil || len(fromEvent) != 2 || !strings.Contains(string(fromEvent[0]), `"locator"`) {
		t.Fatalf("the event carries the locator: %s", ev)
	}
	for i, e := range fromEvent {
		if err := k.validate("KnowledgeSource", e); err != nil {
			t.Errorf("event entry %d: %v", i, err)
		}
	}
	if err := k.validate("AgentRun", runWith(know)); err != nil {
		t.Errorf("the representation: %v", err)
	}
	// a 1.13.0 run: no locator
	if err := k.validate("AgentRun", runWith([]map[string]any{{"n": 1, "title": "t", "documentId": "d", "where": "page 3", "cited": true}})); err != nil {
		t.Errorf("a 1.13.0-shaped run: %v", err)
	}
	long := strings.Repeat("h", 501)
	many := make([]string, 17)
	for i := range many {
		many[i] = "h"
	}
	for name, loc := range map[string]map[string]any{
		"a range that is not a range": {"range": "A1-B2"},
		"page 0":                      {"page": 0},
		"page past 2^30":              {"page": 1<<30 + 1},
		"17 headings":                 {"headings": many},
		"a heading of 501":            {"headings": []string{long}},
		"an empty heading":            {"headings": []string{""}},
		"a sheet of 501":              {"sheet": long},
		"a table of 501":              {"table": long},
		"an unknown field":            {"page": 1, "label": "x"},
	} {
		ks := []map[string]any{{"n": 1, "title": "t", "documentId": "d", "cited": false, "locator": loc}}
		if err := k.validate("AgentRun", runWith(ks)); err == nil {
			t.Errorf("%s: the schema accepts it", name)
		}
	}
	max := map[string]any{"headings": func() []string {
		h := make([]string, 16)
		for i := range h {
			h[i] = strings.Repeat("h", 500)
		}
		return h
	}(), "page": 1 << 30, "slide": 1 << 30, "sheet": strings.Repeat("s", 500), "range": "AAA999:ZZZ999", "table": strings.Repeat("t", 500)}
	if err := k.validate("AgentRun", runWith([]map[string]any{{"n": 1, "title": "t", "documentId": "d", "cited": false, "locator": max}})); err != nil {
		t.Errorf("the largest locator CMI accepts: %v", err)
	}
}

func SourceSetForTest() *run.SourceSet {
	return &run.SourceSet{Items: []run.Source{
		{N: 1, Kind: run.KindKnowledge, Title: "Customs handbook", DocumentID: "doc-handbook-12", Where: "page 3; Clearance > Times", Origin: "ops-handbook", Locator: &run.Locator{Headings: []string{"Clearance", "Times [2]"}, Page: 3}},
		{N: 5, Kind: run.KindKnowledge, Title: "Rate sheet", DocumentID: "doc-rates-3", Where: "sheet Q3 A12:F40", Locator: &run.Locator{Sheet: "Q3", Range: "A12:F40"}}}}
}

// D101: merging the same passage again keeps the first locator and fills a missing one.
func TestMergingAKnowledgeSourceKeepsTheFirstLocator(t *testing.T) {
	var s run.SourceSet
	a := run.Source{N: 1, Kind: run.KindKnowledge, Title: "t", DocumentID: "d", Where: "page 3"}
	s.Merge(&run.SourceBatch{Items: []run.Source{a}})
	b := a
	b.Locator = &run.Locator{Page: 3}
	s.Merge(&run.SourceBatch{Items: []run.Source{b}})
	c := a
	c.Locator = &run.Locator{Page: 4}
	s.Merge(&run.SourceBatch{Items: []run.Source{c}})
	if len(s.Items) != 1 || s.Items[0].Locator == nil || s.Items[0].Locator.Page != 3 || s.Conflicts != 0 {
		t.Errorf("%+v", s)
	}
}

// D268: the rules of a StagedDelivery that the schema can say: what an ok verdict must have, what a refused one must not, and nothing unknown.
func TestContractStagedDeliveryRules(t *testing.T) {
	k := loadContract(t)
	ok := func() map[string]any {
		return map[string]any{"stage": strings.Repeat("a", 32), "sha256": strings.Repeat("b", 64), "name": "a.docx", "size": 10, "mediaType": "application/octet-stream",
			"verdict": "ok", "forms": map[string]any{"full": "x\u001ey"}, "checked": "text"}
	}
	check := func(name string, mutate func(m map[string]any), valid bool) {
		m := ok()
		mutate(m)
		raw, _ := json.Marshal(m)
		err := k.validate("StagedDelivery", raw)
		if (err == nil) != valid {
			t.Errorf("%s: valid=%v, want %v: %v", name, err == nil, valid, err)
		}
	}
	check("an ok one", func(m map[string]any) {}, true)
	check("an ok image", func(m map[string]any) { delete(m, "forms"); m["checked"] = "image" }, true)
	check("a partial text", func(m map[string]any) { m["checked"] = "partial" }, true)
	for _, key := range []string{"stage", "sha256", "name", "mediaType", "checked", "forms", "verdict", "size"} {
		check("an ok one without "+key, func(m map[string]any) { delete(m, key) }, false)
	}
	check("an image with forms", func(m map[string]any) { m["checked"] = "image" }, false)
	check("an unknown field", func(m map[string]any) { m["extra"] = 1 }, false)
	check("an unknown form", func(m map[string]any) { m["forms"] = map[string]any{"full": "x", "visible": "x"} }, false)
	check("forms without full", func(m map[string]any) { m["forms"] = map[string]any{} }, false)
	check("a stage that is not 32 hex", func(m map[string]any) { m["stage"] = "xyz" }, false)
	check("a hash that is not 64 hex", func(m map[string]any) { m["sha256"] = "ab" }, false)
	check("an unknown verdict", func(m map[string]any) { m["verdict"] = "fine" }, false)
	check("a detail that is not a word", func(m map[string]any) { m["detail"] = "has a space" }, false)
	check("a refused one with forms", func(m map[string]any) { m["verdict"] = "unreadable" }, false)
	check("a refused one that carries its stage", func(m map[string]any) { delete(m, "forms"); delete(m, "checked"); m["verdict"] = "unreadable" }, true)
	check("a refused one with an empty hash", func(m map[string]any) {
		delete(m, "forms")
		delete(m, "checked")
		m["verdict"] = "unreadable"
		m["sha256"] = ""
	}, false)
	check("an ok one with an empty hash", func(m map[string]any) { m["sha256"] = "" }, false)
	check("a refused one", func(m map[string]any) {
		for _, key := range []string{"stage", "forms", "checked"} {
			delete(m, key)
		}
		m["verdict"] = "unreadable"
		m["detail"] = "zip.overlap"
	}, true)
}

// D268: the formats of tool inputs that 1.18.0 registers, and the rule of the boundary, are in the published description.
func TestContractRegistersTheNewFormatsAndTheBoundaryRule(t *testing.T) {
	k := loadContract(t)
	desc, _ := k.raw["description"].(string)
	for _, want := range []string{"idp-delivery-commit", "idp-delivery-discard", "idp-file-name", "idp-pdf-name", "U+001E", "逐段检查", "idp.host/file.withheld", "stagedDelivery", "deliveries", "toolTimeoutSeconds"} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description of the contract does not mention %s", want)
		}
	}
	defs, _ := k.raw["$defs"].(map[string]any)
	sd, _ := defs["StagedDelivery"].(map[string]any)
	if d, _ := sd["description"].(string); !strings.Contains(d, "U+001E") || !strings.Contains(d, "逐段检查") {
		t.Error("StagedDelivery does not state the boundary rule")
	}
	// the version of the contract is one place in the schema, and the registry in idp-contracts follows it
	if id, _ := k.raw["$id"].(string); id != contractID {
		t.Errorf("$id %q", id)
	}
}

// D280: the real results of the sandbox's staging tools (its golden file, tests/corpus/stage_results.json in idp-sandbox, copied to testdata/stage_results.json)
// are validated against the published schema. The test fails when the file is not there: a check that is not run is a check that was never made.
func TestTheStagedDeliveriesTheSandboxReallyGivesAreValidAgainstTheSchema(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "stage_results.json"))
	if err != nil {
		t.Fatalf("the sandbox's golden file of stage results is not in testdata: %v", err)
	}
	staged, err := stagedDeliveriesIn(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(staged) < 4 {
		t.Errorf("%d stage results: a text that passes, an image that passes, a file refused for its content and one that is too large are the least", len(staged))
	}
	k := loadContract(t)
	verdicts := map[string]bool{}
	for i, raw := range staged {
		if err := k.validate("StagedDelivery", raw); err != nil {
			t.Errorf("stage result %d: %v", i, err)
		}
		var sd run.StagedDelivery
		_ = json.Unmarshal(raw, &sd)
		verdicts[sd.Verdict] = true
	}
	if !verdicts["ok"] || len(verdicts) < 2 {
		t.Errorf("verdicts in the file: %v", verdicts)
	}
}

// stagedDeliveriesIn takes the staged deliveries out of a golden file, whatever the sandbox wrapped them in: a list or an object with a list, whose entries are
// the stagedDelivery itself, or hold one under "stagedDelivery", or are a whole tool result with it in "structuredContent".
func stagedDeliveriesIn(b []byte) ([]json.RawMessage, error) {
	var top any
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, err
	}
	var out []json.RawMessage
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e, depth+1)
			}
		case map[string]any:
			if sd, ok := x["stagedDelivery"]; ok {
				raw, _ := json.Marshal(sd)
				out = append(out, raw)
				return
			}
			if _, ok := x["verdict"]; ok {
				raw, _ := json.Marshal(x)
				out = append(out, raw)
				return
			}
			for _, e := range x {
				walk(e, depth+1)
			}
		}
	}
	walk(top, 0)
	return out, nil
}

func TestTheStagedDeliveriesAreFoundWhateverTheyAreWrappedIn(t *testing.T) {
	for name, doc := range map[string]string{
		"a list of them":       `[{"verdict":"ok","size":1},{"verdict":"unreadable","size":2}]`,
		"named results":        `{"results":[{"name":"a","stagedDelivery":{"verdict":"ok","size":1}},{"name":"b","stagedDelivery":{"verdict":"too_large","size":2}}]}`,
		"whole tool results":   `[{"isError":false,"structuredContent":{"stagedDelivery":{"verdict":"ok","size":1}}},{"isError":true,"structuredContent":{"stagedDelivery":{"verdict":"too_large","size":2}}}]`,
		"an object of results": `{"text":{"verdict":"ok","size":1},"big":{"verdict":"too_large","size":2}}`,
	} {
		got, err := stagedDeliveriesIn([]byte(doc))
		if err != nil || len(got) != 2 {
			t.Errorf("%s: %d %v", name, len(got), err)
		}
	}
}

// D299: the contract refuses the surface declarations the compiler refuses for their shape.
func TestContractSurfaceRules(t *testing.T) {
	k := loadContract(t)
	const surface = `"surface":{"catalog":"c","spec":"profit-lab","currency":"CNY","sources":{"shipment_profit":{"tool":"fin__x"}}}`
	if err := k.validate("Output", []byte(`{"format":"json","delivery":"activity",`+surface+`}`)); err != nil {
		t.Error(err)
	}
	for name, doc := range map[string]string{
		"a schema beside a surface":    `{"format":"json","delivery":"activity","schema":{"type":"object"},` + surface + `}`,
		"an activity type of its own":  `{"format":"json","delivery":"activity","activityType":"example/x",` + surface + `}`,
		"delivery message":             `{"format":"json","delivery":"message",` + surface + `}`,
		"no delivery":                  `{"format":"json",` + surface + `}`,
		"maxBytes over the limit":      `{"format":"json","delivery":"activity","maxBytes":70000,` + surface + `}`,
		"neither a schema nor surface": `{"format":"json"}`,
		"a surface without sources":    `{"format":"json","delivery":"activity","surface":{"catalog":"c","spec":"s","currency":"CNY"}}`,
		"a source without a tool":      `{"format":"json","delivery":"activity","surface":{"catalog":"c","spec":"s","currency":"CNY","sources":{"a":{}}}}`,
	} {
		if k.validate("Output", []byte(doc)) == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}
