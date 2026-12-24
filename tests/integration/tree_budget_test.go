package integration

// The ceiling over a whole tree of runs (ADR-0001 D410-D412) and the two briefs of a sub-agent (D420-D422), on real PostgreSQL.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/run"
	"idp-host/tests/fixtures/fakemodel"
)

// costing makes every answer of a script cost n tokens and a little (the double says ten more for each message it read).
func costing(n int, s fakemodel.Script) fakemodel.Script {
	return func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		t := s(msgs, tools)
		t.Completion = n
		return t
	}
}

// plans is what a run does, by its task (its last user message): the calls of each of its steps, then "done".
type plans map[string][][]fakemodel.Call

func (p plans) script(msgs []fakemodel.Message, _ []string) fakemodel.Turn {
	last := 0
	for i, m := range msgs {
		if m.Role == "user" {
			last = i
		}
	}
	step := 0
	for _, m := range msgs[last:] {
		if m.Role == "assistant" {
			step++
		}
	}
	if plan := p[msgs[last].Content]; step < len(plan) {
		return fakemodel.Turn{ToolCalls: plan[step]}
	}
	return fakemodel.Turn{Text: "done"}
}

func give(to, task string) fakemodel.Call {
	return fakemodel.Call{Name: "agent__" + to, Args: arg(task)}
}
func add(a, b int) fakemodel.Call {
	return fakemodel.Call{Name: "sum", Args: fmt.Sprintf(`{"a":%d,"b":%d}`, a, b)}
}

// arg is the argument of a sub-agent call whose task is task.
func arg(task string) string {
	b, _ := json.Marshal(map[string]string{"input": task})
	return string(b)
}

// tree publishes "leaf" (it may add), "mid" (it delegates to leaf) and "top" (it delegates to mid and to leaf), changed by change.
func (e *env) tree(change func(name string, d *agent.Definition)) {
	e.t.Helper()
	for _, name := range []string{"leaf", "mid", "top"} {
		d := definition("edge", []string{"sum"}, nil)
		switch name {
		case "mid":
			d.Subagents = []agent.SubagentRef{{Name: "leaf", Description: "d"}}
		case "top":
			d.Subagents = []agent.SubagentRef{{Name: "leaf", Description: "d"}, {Name: "mid", Description: "d"}}
		}
		d.Limits.MaxSubagentDepth = map[string]int{"leaf": 0, "mid": 2, "top": 2}[name]
		if change != nil {
			change(name, &d)
		}
		e.publish(name, d)
	}
}

func treeOf(limit int64) func(string, *agent.Definition) {
	return func(name string, d *agent.Definition) {
		if name == "top" {
			d.Limits.MaxTokensPerTree = limit
		}
	}
}

func (e *env) treePolicy(p map[string]any) map[string]any {
	e.t.Helper()
	return e.must(200, "PUT", "/api/v1/policy", "alice", p)
}

// steps is what a run did: its status and failure, its steps, the closing one, and its last message.
type steps struct {
	Status, Code, Message, Last string
	Steps, Closing              int
	Used                        int64
}

func (e *env) did(id string) (s steps) {
	e.t.Helper()
	if err := e.q(`SELECT status, coalesce(failure_code, ''), coalesce(failure_message, ''), step_count, coalesce(closing_step, 0), tokens_used,
		(SELECT coalesce(message->>'content', '') FROM thread_messages m WHERE m.thread_id = r.thread_id ORDER BY seq DESC LIMIT 1) FROM runs r WHERE id = $1`, id).
		Scan(&s.Status, &s.Code, &s.Message, &s.Steps, &s.Closing, &s.Used, &s.Last); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) children(parent string) (ids []string) {
	e.t.Helper()
	kids, err := e.store.ListChildRuns(context.Background(), e.tenantA, "", parent)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, k := range kids {
		ids = append(ids, k.ID)
	}
	return ids
}

// onlyChild is the one sub-agent run of parent.
func (e *env) onlyChild(parent string) string {
	e.t.Helper()
	ids := e.children(parent)
	if len(ids) != 1 {
		e.t.Fatalf("%d sub-agent runs of %+v", len(ids), e.did(parent))
	}
	return ids[0]
}

// closings is how many of the requests the model got from the n-th on had their tools withdrawn.
func (e *env) closings(n int) (count int) {
	for _, b := range e.model.Bodies()[n:] {
		if strings.Contains(b, `"tool_choice":"none"`) {
			count++
		}
	}
	return count
}

// D411, D412: three sub-agents pass the ceiling at the same moment (no counter makes them wait, so each may be a step over); the one that needs another step fails; the parent, whose
// tree has used its tokens, still writes its answer, in one closing step.
func TestSubAgentsThatPassTheCeilingTogetherLeaveTheParentItsAnswer(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(3000))
	parts := []fakemodel.Call{give("leaf", "part 1"), give("leaf", "part 2"), give("leaf", "part 3")}
	p := plans{"three and more": {parts, {add(1, 2)}}, "three": {parts}}
	var together sync.WaitGroup
	together.Add(3)
	e.model.Script = costing(1000, func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		if last := msgs[len(msgs)-1]; last.Role == "user" && strings.Contains(last.Content, "part") {
			together.Done()
			together.Wait() // every one of them was let into its step before any of them has used a token
			if strings.Contains(last.Content, "part 3") {
				return fakemodel.Turn{Text: "half of part 3", ToolCalls: []fakemodel.Call{{Name: "sum", Args: `{"a":1,"b":2}`}}}
			}
			return fakemodel.Turn{Text: "found " + last.Content}
		}
		return p.script(msgs, tools)
	})
	id := e.start("top", "carol", "thr-together", "three and more", nil)
	if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	var fns []func()
	for i := 0; i < 3; i++ {
		fns = append(fns, func() {
			if _, err := e.worker.Once(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	atOnce(t, 60*time.Second, fns...)
	e.drive()
	kids := e.children(id)
	if len(kids) != 3 {
		t.Fatalf("%d sub-agents", len(kids))
	}
	ended := map[string]int{}
	for _, k := range kids {
		s := e.did(k)
		ended[s.Status+" "+s.Code+" "+s.Message]++
		if s.Steps != 1 || s.Closing != 0 {
			t.Errorf("a sub-agent took %d steps, closing step %d", s.Steps, s.Closing)
		}
	}
	if ended["COMPLETED  "] != 2 || ended["FAILED BUDGET_EXCEEDED the task's token cap is reached"] != 1 {
		t.Errorf("%v", ended)
	}
	// the parent wanted to add in its second step: the model said so, and nothing was added; what the double said besides of the call is empty, so the run has no answer (below: with one)
	if s := e.did(id); s.Status != run.StatusFailed || s.Code != run.FailBudget || s.Steps != 2 || s.Closing != 2 {
		t.Errorf("%+v", s)
	}

	together.Add(3)
	from, calls := len(e.model.Bodies()), len(e.mcp.Calls())
	id = e.start("top", "carol", "thr-together-2", "three", nil)
	if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	atOnce(t, 60*time.Second, fns...)
	e.drive()
	if s := e.did(id); s.Status != run.StatusCompleted || s.Last != "done" || s.Steps != 2 || s.Closing != 2 {
		t.Errorf("%+v", s)
	}
	if n := e.closings(from); n != 1 || len(e.model.Bodies())-from != 5 || len(e.mcp.Calls())-calls != 1 {
		t.Errorf("%d closing steps in %d requests, %d calls of tools", n, len(e.model.Bodies())-from, len(e.mcp.Calls())-calls)
	}
}

// D410: whose ceiling it is: the root's release, the policy where that has none, never a sub-agent's own; and a tree is one tree.
func TestWhoseCeilingATreeHas(t *testing.T) {
	p := plans{"work": {{add(1, 2)}, {add(1, 3)}, {add(1, 4)}}, "lead": {{give("leaf", "work")}}} // the work is four steps, a little over 4000 tokens
	for name, c := range map[string]struct {
		release, leaf, policy int64
		task                  string
		want                  string // the root's end
		leafEnds              string
	}{
		"none":                                 {0, 0, 0, "lead", "COMPLETED/2/0", "COMPLETED/4"},
		"the root's release":                   {2500, 0, 0, "lead", "COMPLETED/2/2", "FAILED/2"},
		"the policy":                           {0, 0, 2500, "lead", "COMPLETED/2/2", "FAILED/2"},
		"the release before a lower policy":    {100000, 0, 2500, "lead", "COMPLETED/2/0", "COMPLETED/4"},
		"the release before a higher policy":   {2500, 0, 100000, "lead", "COMPLETED/2/2", "FAILED/2"},
		"a sub-agent's own is not asked":       {0, 1, 0, "lead", "COMPLETED/2/0", "COMPLETED/4"},
		"nor instead of the root's":            {100000, 1, 0, "lead", "COMPLETED/2/0", "COMPLETED/4"},
		"a run that never delegated":           {2500, 0, 0, "work", "FAILED/3/0", ""},
		"a run that never delegated, a policy": {0, 0, 2500, "work", "FAILED/3/0", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.tree(func(name string, d *agent.Definition) {
				d.Limits.MaxTokensPerTree = map[string]int64{"top": c.release, "leaf": c.leaf}[name]
			})
			e.model.Script = costing(1000, p.script)
			e.treePolicy(map[string]any{"maxTokensPerTree": c.policy})
			e.start("leaf", "carol", "thr-another", "work", nil) // another tree of the tenant, whose tokens are its own
			if c.leaf == 0 && c.policy == 0 {
				e.drive()
			}
			id := e.start("top", "carol", "thr-own", c.task, nil)
			e.drive()
			s := e.did(id)
			if got := fmt.Sprintf("%s/%d/%d", s.Status, s.Steps, s.Closing); got != c.want {
				t.Errorf("the root: %s, want %s (%+v)", got, c.want, s)
			}
			if s.Status == run.StatusFailed && (s.Code != run.FailBudget || s.Message != "the task's token cap is reached") {
				t.Errorf("%+v", s)
			}
			if c.leafEnds == "" {
				return
			}
			l := e.did(e.onlyChild(id))
			if got := fmt.Sprintf("%s/%d", l.Status, l.Steps); got != c.leafEnds || l.Closing != 0 {
				t.Errorf("the sub-agent: %s, want %s (%+v)", got, c.leafEnds, l)
			}
		})
	}
}

// D412: a middle run that has delegated has its own closing step, after its sub-agent failed at the ceiling, and so has the root after it.
func TestEveryRunThatDelegatedHasOneClosingStep(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(3500))
	p := plans{"top": {{give("mid", "mid")}}, "mid": {{give("leaf", "leaf")}, {add(1, 4)}, {add(1, 5)}}, "leaf": {{add(1, 2)}, {add(1, 3)}}}
	id := e.start("top", "carol", "thr-deep", "top", nil)
	e.model.Script = costing(1000, func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		turn := p.script(msgs, tools)
		if len(turn.ToolCalls) > 0 {
			turn.Text = "so far"
		}
		return turn
	})
	e.drive()
	mid := e.onlyChild(id)
	leaf := e.onlyChild(mid)
	if s := e.did(leaf); s.Status != run.StatusFailed || s.Code != run.FailBudget || s.Steps != 2 || s.Closing != 0 {
		t.Errorf("the leaf: %+v", s)
	}
	if s := e.did(mid); s.Status != run.StatusCompleted || s.Last != "so far" || s.Steps != 2 || s.Closing != 2 { // it wanted to go on; what it wrote is its answer
		t.Errorf("the middle: %+v", s)
	}
	if s := e.did(id); s.Status != run.StatusCompleted || s.Last != "done" || s.Steps != 2 || s.Closing != 2 {
		t.Errorf("the root: %+v", s)
	}
	if n := e.closings(0); n != 2 || len(e.mcp.Calls()) != 2 {
		t.Errorf("%d closing steps, %d calls of tools", n, len(e.mcp.Calls()))
	}
}

// D412: nothing new is delegated at the ceiling, though the step that asks for it was let in, and the run goes on; a call whose sub-agent exists keeps it.
func TestADelegationAtTheCeilingIsRefusedOnPostgres(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(3000))
	e.model.Script = costing(1000, plans{"two after another": {{give("leaf", "one")}, {give("leaf", "two"), add(1, 2)}}, "one": nil, "only one": {{give("leaf", "one")}}}.script)
	id := e.start("top", "carol", "thr-refused", "two after another", nil)
	e.drive() // 1000 the root, 1000 the leaf, 1000 the root: at the ceiling when the second is asked for
	if s := e.did(id); s.Status != run.StatusCompleted || s.Steps != 3 || s.Closing != 3 || s.Last != "done" || len(e.children(id)) != 1 {
		t.Errorf("%+v, %d sub-agents", s, len(e.children(id)))
	}
	refused := 0
	for _, m := range e.thread("thr-refused") {
		if m.Error == "delegation refused: the task's token budget is used up; go on with what you have" {
			refused++
		}
	}
	if refused != 1 || len(e.mcp.Calls()) != 1 {
		t.Errorf("%d refusals, %d calls of tools", refused, len(e.mcp.Calls()))
	}
	// one whose first delegation is refused has never delegated: at its next step it fails (the limit is that of one step)
	e.treePolicy(map[string]any{"maxTokensPerTree": 500})
	d := definition("", nil, nil)
	d.Subagents, d.Limits.MaxSubagentDepth = []agent.SubagentRef{{Name: "leaf", Description: "d"}}, 1
	e.publish("first", d)
	id = e.start("first", "carol", "thr-first", "only one", nil)
	e.drive()
	if s := e.did(id); s.Status != run.StatusFailed || s.Code != run.FailBudget || s.Closing != 0 || len(e.children(id)) != 0 {
		t.Errorf("%+v, %d sub-agents", s, len(e.children(id)))
	}
}

// D412: the closing step is remembered with the run. A worker that dies in it, wherever, neither makes the next one fail the run nor gives it a second closing step.
func TestAWorkerThatDiesInTheClosingStep(t *testing.T) {
	type death struct {
		inModel, afterStep, atEnd bool
	}
	for name, d := range map[string]death{"before the answer": {inModel: true}, "after the step, before the message": {afterStep: true}, "after the message": {atEnd: true}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.tree(func(name string, d *agent.Definition) {
				treeOf(3000)(name, d)
				if name == "top" {
					d.Limits.MaxSteps = 2 // the closing step is the last one there is
					d.Limits.MaxTokensPerRun = 2500
				}
			})
			p := plans{"lead": {{give("leaf", "one")}}}
			e.model.Script = costing(2000, p.script)
			id := e.start("top", "carol", "thr-died", "lead", nil)
			for i := 0; i < 2; i++ { // the root delegates, the leaf answers
				if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
					t.Fatal(ok, err)
				}
			}
			lost := func() {
				e.exec(`UPDATE runs SET fencing_epoch = fencing_epoch + 1, lease_until = now() - interval '1 second' WHERE id = $1`, id)
			}
			died := false
			e.model.Script = costing(700, func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
				if d.inModel && !died {
					died = true
					lost()
				}
				return p.script(msgs, tools)
			})
			if d.atEnd {
				e.store.SetTestHook(func(point, runID string) error {
					if point == "finish:locked" && runID == id && !died {
						died = true
						return errors.New("the process is gone")
					}
					return nil
				})
				defer e.store.SetTestHook(nil)
			}
			if d.afterStep {
				// the message of the step is refused once: the step has ended, its answer is on no thread
				e.exec(`CREATE FUNCTION no_message() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN RAISE EXCEPTION 'the process is gone'; END $f$`)
				e.exec(`CREATE TRIGGER no_message BEFORE INSERT ON thread_messages FOR EACH ROW WHEN (NEW.message->>'role' = 'assistant') EXECUTE FUNCTION no_message()`)
			}
			if ok, _ := e.worker.Once(context.Background()); !ok {
				t.Fatal("nothing to claim")
			}
			if d.afterStep {
				died = true
				e.exec(`DROP TRIGGER no_message ON thread_messages`)
			}
			s := e.did(id)
			if !died || s.Status != run.StatusRunning || s.Closing != 2 || s.Steps != 2 {
				t.Fatalf("setup: died %v, %+v", died, s)
			}
			asked := len(e.model.Bodies())
			e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
			e.drive()
			s = e.did(id)
			if s.Status != run.StatusCompleted || s.Last != "done" || s.Steps != 2 || s.Closing != 2 {
				t.Errorf("%+v", s)
			}
			want := 1
			if d.atEnd {
				want = 0 // the answer was there
			}
			if got := len(e.model.Bodies()) - asked; got != want || e.closings(asked) != want {
				t.Errorf("the next worker asked %d times, want %d", got, want)
			}
			// what the step used is what every attempt that was recorded used, in the day's sum (the rows of the steps) as in the run's; what a worker without a claim says of
			// its call is not recorded, as for any step
			recorded := int64(1)
			if d.afterStep {
				recorded = 2
			}
			var rows int
			var ofSteps int64
			if err := e.q(`SELECT count(*), sum(prompt_tokens + completion_tokens)::bigint FROM run_steps WHERE run_id = $1`, id).Scan(&rows, &ofSteps); err != nil {
				t.Fatal(err)
			}
			if rows != 2 || ofSteps != s.Used || s.Used < 2000+recorded*700 {
				t.Errorf("%d rows of steps with %d tokens, the run says %d after %d recorded attempts", rows, ofSteps, s.Used, recorded)
			}
			started := 0
			for _, ev := range e.events(id) {
				if ev["type"] == agui.EventStepStarted {
					started++
				}
			}
			if started != 2 {
				t.Errorf("STEP_STARTED was written %d times", started)
			}
		})
	}
}

// D412: the tenant's day is over for a closing step too, the first time and when it is taken again.
func TestTheDailyBudgetIsOverForAClosingStepToo(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(1500))
	e.model.Script = costing(1000, plans{"lead": {{give("leaf", "one")}}}.script)
	id := e.start("top", "carol", "thr-day", "lead", nil)
	for i := 0; i < 2; i++ {
		if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	e.treePolicy(map[string]any{"tokensPerDay": 1500})
	e.drive()
	if s := e.did(id); s.Status != run.StatusFailed || s.Code != run.FailBudget || s.Message != "the tenant's daily token budget is exhausted" || s.Closing != 0 {
		t.Errorf("%+v", s)
	}
	// a worker died in the closing step, and the day ended before the next one took it
	e.treePolicy(map[string]any{})
	id = e.start("top", "carol", "thr-day-2", "lead", nil)
	for i := 0; i < 2; i++ {
		if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	ctx := context.Background()
	c, err := e.store.Claim(ctx, "dead", time.Minute)
	if err != nil || c == nil || c.RunID != id {
		t.Fatal(err, c)
	}
	tree := &run.TreeBudget{Max: 1500}
	if start, _, err := e.store.StartStep(ctx, c, 10, 0, "fake", "fake-1", tree); err != nil || start.Step != 2 || !tree.Closing || tree.Answered {
		t.Fatalf("%+v %v %+v", start, err, tree)
	}
	e.exec(`UPDATE runs SET lease_until = now() - interval '1 second' WHERE id = $1`, id)
	e.treePolicy(map[string]any{"tokensPerDay": 1500})
	e.drive()
	if s := e.did(id); s.Status != run.StatusFailed || s.Message != "the tenant's daily token budget is exhausted" || s.Closing != 2 || s.Steps != 2 {
		t.Errorf("%+v", s)
	}
}

// D410: the tree under an evaluation has the ceiling of the release that is judged, and its closing answer is what is judged.
func TestTheTreeOfAnEvaluationHasItsCeiling(t *testing.T) {
	e := newEnv(t)
	e.tree(nil)
	e.model.Script = costing(1000, plans{"lead": {{give("leaf", "work")}}, "work": {{add(1, 2)}, {add(1, 3)}}}.script)
	d := definition("", nil, nil)
	d.Subagents, d.Limits.MaxSubagentDepth, d.Limits.MaxTokensPerTree = []agent.SubagentRef{{Name: "leaf", Description: "d"}}, 1, 2500
	d.Evaluation = agent.Evaluation{Required: true, Cases: []agent.EvalCase{{Name: "delegates", Input: "lead", Expect: agent.Expectation{Contains: []string{"done"}}}}}
	e.must(201, "POST", "/api/v1/agents", "alice", map[string]any{"name": "judged", "displayName": "judged", "definition": d})
	rel := e.must(201, "POST", "/api/v1/agents/judged/releases", "alice", nil)
	out := e.must(202, "POST", "/api/v1/releases/"+rel["releaseId"].(string)+"/evaluate", "alice", nil)
	root := out["results"].([]any)[0].(map[string]any)["runId"].(string)
	e.drive()
	if l := e.did(e.onlyChild(root)); l.Status != run.StatusFailed || l.Code != run.FailBudget || l.Steps != 2 {
		t.Errorf("the sub-agent: %+v", l)
	}
	if s := e.did(root); s.Status != run.StatusCompleted || s.Closing != 2 || s.Last != "done" {
		t.Errorf("the root: %+v", s)
	}
	if got := e.must(200, "GET", "/api/v1/evaluations/"+out["evaluationId"].(string), "alice", nil); got["status"] != "PASSED" {
		t.Errorf("%v", got)
	}
}

// D411: a root run without any ceiling is not asked about. The release it is read from says something that cannot be read as a number, so the statement would fail; it does as soon as
// there is a ceiling (the positive control).
func TestARootRunWithoutACeilingCostsNoQuery(t *testing.T) {
	e := newEnv(t)
	e.publish("plain", definition("", nil, nil))
	id := e.start("plain", "carol", "thr-plain", "hi", nil)
	ctx := context.Background()
	c, err := e.store.Claim(ctx, "w", time.Minute)
	if err != nil || c == nil || c.RunID != id {
		t.Fatal(err, c)
	}
	e.exec(`ALTER TABLE agent_releases DISABLE TRIGGER USER`)
	e.exec(`UPDATE agent_releases SET document = '{"definition":{"limits":{"maxTokensPerTree":"no number"}}}'`)
	ask := func() (errs []error) {
		_, _, err := e.store.StartStep(ctx, c, 100, 0, "fake", "fake-1", &run.TreeBudget{})
		errs = append(errs, err)
		_, _, err = e.store.BudgetLeft(ctx, c, 0, 0)
		errs = append(errs, err)
		_, err = e.store.TreeSpent(ctx, c, 0)
		return append(errs, err)
	}
	for i, err := range ask() {
		if err != nil {
			t.Errorf("without a ceiling, %d: %v", i, err)
		}
	}
	e.treePolicy(map[string]any{"maxTokensPerTree": 100000})
	for i, err := range ask() {
		if err == nil || !strings.Contains(err.Error(), "no number") {
			t.Errorf("setup: with a ceiling the statement is not made (%d): %v", i, err)
		}
	}
}

// D410, D131: what a structured answer may still ask for again counts the tree, from the root's ceiling, for a run anywhere in it.
func TestWhatIsLeftOfATree(t *testing.T) {
	e := newEnv(t)
	e.tree(treeOf(10000))
	e.model.Script = costing(1000, plans{"lead": {{give("leaf", "one")}}}.script)
	id := e.start("top", "carol", "thr-left", "lead", nil)
	if ok, err := e.worker.Once(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	ctx := context.Background()
	c, err := e.store.Claim(ctx, "w", time.Minute)
	if err != nil || c == nil || c.RunID != e.onlyChild(id) {
		t.Fatal(err, c)
	}
	used := e.did(id).Used
	left := func(run, tree int64) string {
		n, limited, err := e.store.BudgetLeft(ctx, c, run, tree)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(n, limited)
	}
	if got := left(0, 0); got != fmt.Sprint(10000-used, true) {
		t.Errorf("%s left, the root used %d of 10000", got, used)
	}
	if got := left(500, 7); got != "500 true" { // the run's own cap is less; the ceiling of the sub-agent's own release is not asked
		t.Errorf("%s left", got)
	}
	e.treePolicy(map[string]any{"tokensPerDay": used + 20})
	if got := left(500, 0); got != "20 true" {
		t.Errorf("%s left", got)
	}
}

// D410, section 4 of the design: the policy says it, refuses what is no ceiling, and a PUT without it sets it to 0, as every field of it.
func TestThePolicyHasATreeCeiling(t *testing.T) {
	e := newEnv(t)
	if got := e.must(200, "GET", "/api/v1/policy", "alice", nil); got["maxTokensPerTree"] != 0.0 {
		t.Errorf("the default: %v", got)
	}
	if got := e.treePolicy(map[string]any{"maxConcurrentRuns": 3, "maxTokensPerTree": 70000}); got["maxTokensPerTree"] != 70000.0 {
		t.Errorf("%v", got)
	}
	e.must(422, "PUT", "/api/v1/policy", "alice", map[string]any{"maxTokensPerTree": -1})
	if got := e.must(200, "GET", "/api/v1/policy", "alice", nil); got["maxTokensPerTree"] != 70000.0 || got["maxConcurrentRuns"] != 3.0 {
		t.Errorf("%v", got)
	}
	e.treePolicy(map[string]any{"maxConcurrentRuns": 3})
	if got := e.must(200, "GET", "/api/v1/policy", "alice", nil); got["maxTokensPerTree"] != 0.0 || got["maxConcurrentRuns"] != 3.0 {
		t.Errorf("a PUT without the field: %v", got)
	}
}

// D421, D422: a structured brief through the store and back: the child's thread starts with the laid-out text, its mark is its parent's (D352), and the parent reads the numbers of the
// run, its partial text and the way it ended.
func TestAStructuredBriefOnPostgres(t *testing.T) {
	e := browsing(newEnv(t))
	leaf := browsingAgent()
	leaf.Limits.MaxSteps = 2
	e.publish("leaf", leaf)
	for _, brief := range []string{agent.BriefText, agent.BriefStructured} {
		d := browsingAgent()
		d.Subagents, d.Limits.MaxSubagentDepth = []agent.SubagentRef{{Name: "leaf", Description: "d", Brief: brief}}, 1
		e.publish("lead-"+brief, d)
	}
	e.model.Script = func(msgs []fakemodel.Message, tools []string) fakemodel.Turn {
		for _, m := range msgs {
			if m.Role == "user" && strings.Contains(m.Content, "look at it") && !strings.HasPrefix(m.Content, "do: ") { // the sub-agent: it never comes to an end
				return fakemodel.Turn{Text: "half of it", ToolCalls: []fakemodel.Call{{Name: webSearch, Args: `{}`}, {Name: "no_such_tool", Args: `{}`}}}
			}
		}
		return script(msgs, tools)
	}
	for brief, args := range map[string]string{agent.BriefText: arg("look at it"), agent.BriefStructured: `{"goal":"look at it","expected":"what it says"}`} {
		for before, mark := range map[string]string{webSearch: "clean", sandbox: "parent_run"} {
			id := e.start("lead-"+brief, "carol", "thr-"+brief+"-"+mark, "do: "+before+" ; agent__leaf "+args, nil)
			e.drive()
			kid := e.onlyChild(id)
			if got := e.mark(kid); got != mark {
				t.Errorf("%s after %s: the sub-agent starts %s", brief, before, got)
			}
			if s := e.did(kid); s.Status != run.StatusFailed || s.Code != run.FailStepLimit {
				t.Fatalf("setup: %+v", s)
			}
			first := e.thread(kid)[0].Content
			var result agui.Message
			for _, m := range e.thread("thr-" + brief + "-" + mark) {
				if m.Role == agui.RoleTool {
					result = m
				}
			}
			advice := ""
			if result.Host != nil {
				advice = result.Host.Advice
			}
			if s := e.did(id); s.Status != run.StatusCompleted {
				t.Errorf("%s: %+v", brief, s)
			}
			if brief == agent.BriefText {
				if first != "look at it" || result.Content != "" || advice != "" || !strings.HasPrefix(result.Error, "sub-agent leaf failed: STEP_LIMIT: ") {
					t.Errorf("a brief of text: the task %q, the result %+v, the note %q", first, result, advice)
				}
				continue
			}
			if first != "## Goal\nlook at it\n\n## Expected result\nwhat it says\n\nAnswer only what is asked for above. Say plainly what you did not find and what you are not sure of. Your last message is everything that is brought back: nothing else you write is seen." {
				t.Errorf("the task %q", first)
			}
			if result.Content != "half of it" || !strings.HasPrefix(result.Error, "sub-agent leaf failed: STEP_LIMIT: ") || !strings.HasPrefix(advice, "[HOST] The sub-agent's run did NOT complete (FAILED; STEP_LIMIT; 2 steps; 4 tool calls, 2 of them failed).") {
				t.Errorf("the result %+v, the note %q", result, advice)
			}
		}
	}
}
