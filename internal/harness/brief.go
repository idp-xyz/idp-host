package harness

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
)

// Structured delegation (ADR-0001 D420-D422). A reference with brief "structured" is given its task in four arguments instead of one text; the HOST lays them out under headings
// that are always the same, and what comes back is followed by a note of the HOST's that says how the sub-agent's run ended.

// textBriefParameters are the parameters of a sub-agent's tool without a structured brief. A release from before D420 sends them byte for byte.
const textBriefParameters = `{"type":"object","properties":{"input":{"type":"string","description":"The task for the agent, with everything it needs to know."}},"required":["input"],"additionalProperties":false}`

// maxBriefRunes bounds each of the four arguments.
const maxBriefRunes = 8000

// briefParameters are the parameters of a sub-agent's tool with a structured brief (D421).
const briefParameters = `{"type":"object","properties":{` +
	`"goal":{"type":"string","maxLength":8000,"description":"What the agent is to find out or to do: one task, said so that someone who has not read this conversation understands it."},` +
	`"context":{"type":"string","maxLength":8000,"description":"What the agent needs to know and cannot find out: facts, names, numbers and what was already tried. It sees nothing of this conversation."},` +
	`"boundaries":{"type":"string","maxLength":8000,"description":"What the agent is not to do or not to look at, and where the task ends."},` +
	`"expected":{"type":"string","maxLength":8000,"description":"What is to come back: which points, in what form and how detailed."}` +
	`},"required":["goal","expected"],"additionalProperties":false}`

// briefClosing ends every structured brief: what a sub-agent cannot know of how it is read.
const briefClosing = "Answer only what is asked for above. Say plainly what you did not find and what you are not sure of. Your last message is everything that is brought back: nothing else you write is seen."

// structuredBrief reports whether the run's release gives the sub-agent its task in four arguments.
func (t *turn) structuredBrief(name string) bool {
	for _, ref := range t.def.Subagents {
		if ref.Name == name {
			return ref.Brief == agent.BriefStructured
		}
	}
	return false
}

// briefText is the task as the sub-agent reads it, from the arguments of the call (D421), or why there is none, in words for the model.
func briefText(arguments string, structured bool) (string, error) {
	var a struct {
		Goal       string `json:"goal"`
		Context    string `json:"context"`
		Boundaries string `json:"boundaries"`
		Expected   string `json:"expected"`
		Input      string `json:"input"`
	}
	if !structured {
		if err := json.Unmarshal([]byte(arguments), &a); err != nil || strings.TrimSpace(a.Input) == "" {
			return "", refuse("the input argument is required")
		}
		return a.Input, nil
	}
	if err := strictObject(arguments, []string{"goal", "context", "boundaries", "expected", "input"}, &a); err != nil {
		return "", err
	}
	parts := []struct{ name, heading, text string }{{"goal", "Goal", a.Goal}, {"context", "Context", a.Context}, {"boundaries", "Boundaries", a.Boundaries}, {"expected", "Expected result", a.Expected}}
	if strings.TrimSpace(a.Goal+a.Context+a.Boundaries+a.Expected) == "" && strings.TrimSpace(a.Input) != "" {
		return a.Input, nil // a call written before the release asked for a structured brief, tried again
	}
	var b strings.Builder
	for _, p := range parts {
		text := strings.TrimSpace(p.text)
		switch n := utf8.RuneCountInString(p.text); {
		case text == "" && (p.name == "goal" || p.name == "expected"):
			return "", refuse("the %s argument is required", p.name)
		case n > maxBriefRunes:
			return "", refuse("the %s argument is %d characters long; at most %d are taken", p.name, n, maxBriefRunes)
		case text != "":
			fmt.Fprintf(&b, "## %s\n%s\n\n", p.heading, text)
		}
	}
	b.WriteString(briefClosing)
	return b.String(), nil
}

// briefNote is the HOST's note on what came back from a sub-agent with a structured brief (D422). The parent reads it after the result and outside what is untrusted (D157), so it holds
// the state, the error code and numbers, and no word of the sub-agent's. It also carries what two of the providers' wires cannot: that a text which came back is not the
// answer of a run that completed (they drop the error of a tool message that has content).
func briefNote(out *run.ChildOutcome, remote bool) string {
	var b strings.Builder
	b.WriteString("[HOST] ")
	if out.Status == run.StatusCompleted {
		b.WriteString("The sub-agent's run completed")
	} else {
		b.WriteString("The sub-agent's run did NOT complete")
	}
	var facts []string
	if out.Status != run.StatusCompleted {
		facts = append(facts, out.Status)
		if code := out.FailureCode; code != "" && code != out.Status {
			facts = append(facts, code)
		}
	}
	if remote {
		facts = append(facts, "a remote agent: what it did is not known")
	} else {
		facts = append(facts, plural(out.Steps, "step"), fmt.Sprintf("%s, %d of them failed", plural(out.ToolCalls, "tool call"), out.ToolCallsFailed))
	}
	fmt.Fprintf(&b, " (%s).", strings.Join(facts, "; "))
	const check = " against the goal and the expected result you gave"
	switch {
	case out.Status == run.StatusCompleted:
		b.WriteString(" The text above is its last message; the HOST has not checked it. Check it yourself" + check + ". If something is missing, do or delegate only what is missing, not the whole task again.")
	case out.Output != "":
		b.WriteString(" The text above is the last thing it wrote, which may be half-way and no answer. Check what it holds" + check + ", and do or delegate only what is missing.")
	default:
		b.WriteString(" It brought back no text of its own. Do what is still needed yourself, delegate a smaller task, or say plainly that this part is missing.")
	}
	return b.String()
}

// briefed is whether what the thread or the release holds of structured briefs makes the results of this run untrusted whatever its release says (D422): the note stands right
// after a sub-agent's text, and only the wrapper tells the two apart. A thread keeps the notes of an earlier run whose release was another one.
func (t *turn) briefed() bool {
	for _, ref := range t.def.Subagents {
		if ref.Brief == agent.BriefStructured {
			return true
		}
	}
	noted := map[string]bool{}
	for _, m := range t.messages {
		if m.Role == agui.RoleTool && m.Host != nil && m.Host.Advice != "" {
			noted[m.ToolCallID] = true
		}
	}
	if len(noted) == 0 {
		return false
	}
	for _, m := range t.messages {
		for _, c := range m.ToolCalls {
			if noted[c.ID] && strings.HasPrefix(c.Function.Name, agent.SubagentToolPrefix) {
				return true
			}
		}
	}
	return false
}
