package agent

import (
	"strings"
	"testing"
)

func lead(edit func(*Definition)) *Document {
	d := sample()
	d.Definition.Subagents = []SubagentRef{{Name: "helper", Description: "Helps."}, {Name: "desk", Description: "A remote one.", A2A: &A2ARef{CardURL: "https://agents.example/card.json"}}}
	d.Subagents = []EmbeddedSubagent{{Name: "helper", AgentID: "a2", Version: 1, Digest: "sha256:" + strings.Repeat("ab", 32)}, {Name: "desk", A2A: &A2ARef{CardURL: "https://agents.example/card.json"}}}
	if edit != nil {
		edit(&d.Definition)
	}
	return d
}

// D420: a definition that says brief "text" and one that says nothing are the same definition, with the digest the release had before the field.
func TestABriefOfTextIsNoField(t *testing.T) {
	digest := func(d *Document) string {
		t.Helper()
		env, err := Seal(d)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(env.Document), `"text"`) {
			t.Errorf("the default is written down: %s", env.Document)
		}
		return env.Digest
	}
	plain := digest(lead(nil))
	if said := digest(lead(func(d *Definition) { d.Subagents[0].Brief, d.Subagents[1].Brief = BriefText, BriefText })); said != plain {
		t.Errorf("two digests for one definition: %s and %s", plain, said)
	}
	if structured := digest(lead(func(d *Definition) { d.Subagents[1].Brief = BriefStructured })); structured == plain {
		t.Error("a structured brief is not in the digest")
	}
}

// D410, D420: what the two fields may hold.
func TestTheNewFieldsAreChecked(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(*Definition)
		ok   bool
	}{
		"no ceiling":        {func(d *Definition) {}, true},
		"a ceiling":         {func(d *Definition) { d.Limits.MaxTokensPerTree = 1 }, true},
		"the highest":       {func(d *Definition) { d.Limits.MaxTokensPerTree = 1_000_000_000 }, true},
		"above the highest": {func(d *Definition) { d.Limits.MaxTokensPerTree = 1_000_000_001 }, false},
		"a negative one":    {func(d *Definition) { d.Limits.MaxTokensPerTree = -1 }, false},
		"structured":        {func(d *Definition) { d.Subagents[0].Brief = BriefStructured }, true},
		"structured remote": {func(d *Definition) { d.Subagents[1].Brief = BriefStructured }, true},
		"another brief":     {func(d *Definition) { d.Subagents[0].Brief = "Structured" }, false},
	} {
		env, err := Seal(lead(c.edit))
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err == nil {
			if _, err := Open(env); err != nil {
				t.Errorf("%s: sealed and not opened: %v", name, err)
			}
		}
	}
}
