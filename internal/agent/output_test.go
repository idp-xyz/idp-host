package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

const orderedSchema = `{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"integer","minimum":1}},"required":["zeta","alpha"],"additionalProperties":false}`

func structured() Definition {
	d := sample().Definition
	d.Tools = ToolPolicy{}
	d.Confirmation = ConfirmationPolicy{}
	d.Output = &Output{Format: "json", Schema: json.RawMessage(orderedSchema), Delivery: "message"}
	return d
}

func refuses(t *testing.T, name string, d Definition, want string) {
	t.Helper()
	d.Normalize()
	err := d.Validate()
	if err == nil {
		t.Errorf("%s: accepted", name)
	} else if want != "" && !strings.Contains(err.Error(), want) {
		t.Errorf("%s: refused for another reason: %v", name, err)
	}
}

func TestAStructuredDefinitionIsValidAndGetsItsDefaults(t *testing.T) {
	d := structured()
	d.Normalize()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if o := d.Output; o.MaxBytes != 64<<10 || o.MaxDepth != 32 || o.MaxAttempts != 2 || o.Delivery != "message" {
		t.Errorf("%+v", o)
	}
	act := structured()
	act.Output.Delivery, act.Output.ActivityType = "activity", "idp.example/plan"
	act.Normalize()
	if err := act.Validate(); err == nil || !strings.Contains(err.Error(), "activityType") {
		t.Errorf("idp.* is reserved: %v", err)
	}
	act.Output.ActivityType = "example/plan"
	if err := act.Validate(); err != nil {
		t.Errorf("a plain activity type: %v", err)
	}
	e := structured()
	e.Model.Effort = "low"
	e.Normalize()
	if err := e.Validate(); err != nil {
		t.Errorf("effort on a release without tools: %v", err)
	}
}

// A16 and D132: a structured release has no tools by any path
func TestA16AStructuredReleaseHasNoToolsByAnyPath(t *testing.T) {
	withTools := structured()
	withTools.Tools = ToolPolicy{Gateway: "edge", Allow: []string{"x"}}
	refuses(t, "tools", withTools, "tools")
	know := structured()
	know.Context = ContextPolicy{CMI: true, Tools: []string{KnowledgeSearchTool}}
	refuses(t, "knowledge tools", know, "tools")
	subs := structured()
	subs.Subagents = []SubagentRef{{Name: "helper", Description: "d"}}
	refuses(t, "sub-agents", subs, "sub-agent")
	skills := structured()
	skills.Skills = []SkillRef{{Name: "s"}}
	d := &Document{SchemaVersion: SchemaVersion, ReleaseID: "r", TenantID: "t", AgentID: "a", AgentName: "x", Version: 1, CreatedAt: "2026-12-03T00:00:00Z", CreatedBy: "alice", Definition: skills,
		Skills: []EmbeddedSkill{{Name: "s", Version: 1, Digest: "sha256:" + strings.Repeat("a", 64), Definition: SkillDefinition{Instructions: "i", Tools: []string{"t1"}}}}}
	if _, err := Seal(d); err == nil || !strings.Contains(err.Error(), "structured output") {
		t.Errorf("a skill's tools: %v", err)
	}
	d.Skills[0].Definition = SkillDefinition{Instructions: "i", Tools: []string{}, Resources: []Resource{{Name: "r", MediaType: "text/plain", Content: "c", OnDemand: true}}}
	if _, err := Seal(d); err == nil || !strings.Contains(err.Error(), "structured output") {
		t.Errorf("a skill's on-demand resource: %v", err)
	}
	// effort is for releases without tools, whether or not they are structured
	e := sample().Definition
	e.Model.Effort = "high"
	refuses(t, "effort with tools", e, "effort")
}

func TestOutputRules(t *testing.T) {
	mut := func(f func(o *Output)) Definition { d := structured(); f(d.Output); return d }
	refuses(t, "format", mut(func(o *Output) { o.Format = "xml" }), "format")
	refuses(t, "delivery", mut(func(o *Output) { o.Delivery = "stream" }), "delivery")
	refuses(t, "activity without a type", mut(func(o *Output) { o.Delivery = "activity" }), "activityType")
	refuses(t, "a type on a message", mut(func(o *Output) { o.ActivityType = "example/plan" }), "activityType")
	for _, bad := range []string{"a2ui-surface", "idp.example/plan", "idp", "Upper/case", "has space", "-lead", strings.Repeat("a", 129), "a//b", ""} {
		refuses(t, "activityType "+bad, mut(func(o *Output) { o.Delivery, o.ActivityType = "activity", bad }), "activityType")
	}
	refuses(t, "maxBytes", mut(func(o *Output) { o.MaxBytes = 256<<10 + 1 }), "maxBytes")
	refuses(t, "maxDepth", mut(func(o *Output) { o.MaxDepth = 65 }), "maxDepth")
	refuses(t, "maxAttempts", mut(func(o *Output) { o.MaxAttempts = 3 }), "maxAttempts")
	refuses(t, "schema", mut(func(o *Output) { o.Schema = json.RawMessage(`{"type":"object","properties":{"a":{"oneOf":[]}}}`) }), "schema")
	refuses(t, "empty schema", mut(func(o *Output) { o.Schema = nil }), "schema")
	for _, e := range []string{"none", "Low", "max", "xhigh"} {
		d := structured()
		d.Model.Effort = e
		refuses(t, "effort "+e, d, "effort")
	}
}

// the supplier generates the fields in the order the schema lists them, so the release keeps the schema as it was written
func TestTheSchemaKeepsItsKeyOrderInTheSealedReleaseAndTheDigestCoversIt(t *testing.T) {
	doc := func(schema string) *Document {
		d := sample()
		d.Definition = structured()
		d.Definition.Output.Schema = json.RawMessage(schema)
		return d
	}
	env, err := Seal(doc(orderedSchema))
	if err != nil {
		t.Fatal(err)
	}
	if z, a := strings.Index(string(env.Document), `"zeta"`), strings.Index(string(env.Document), `"alpha"`); z < 0 || a < 0 || z > a {
		t.Fatalf("the order was lost: %s", env.Document)
	}
	opened, err := Open(env)
	if err != nil {
		t.Fatal(err)
	}
	if string(opened.Definition.Output.Schema) != orderedSchema {
		t.Errorf("%s", opened.Definition.Output.Schema)
	}
	swapped := `{"type":"object","properties":{"alpha":{"type":"integer","minimum":1},"zeta":{"type":"string"}},"required":["zeta","alpha"],"additionalProperties":false}`
	other, err := Seal(doc(swapped))
	if err != nil {
		t.Fatal(err)
	}
	if other.Digest == env.Digest {
		t.Error("two schemas that differ in the order of their fields have one digest")
	}
}

// a release without output or effort is byte for byte what it was, so that the digests of existing releases are unchanged
func TestAReleaseWithoutOutputIsUnchanged(t *testing.T) {
	env, err := Seal(sample())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env.Document), `"output"`) || strings.Contains(string(env.Document), `"effort"`) {
		t.Fatal(string(env.Document))
	}
}
