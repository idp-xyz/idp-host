package integration

// The evaluation itself, from its environment variables to its files, with a scripted model that speaks the Responses API: needs PostgreSQL and no provider.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"idp-host/internal/agent"
	"idp-host/tests/fixtures/doctasks"
	"idp-host/tests/fixtures/fakemodel"
)

const (
	evalErrand = "请查解约通知期："
	evalNote   = "[HOST] The sub-agent's run completed (3 steps; 3 tool calls, 0 of them failed)." // D422, for what the researcher of the script does
)

// evalScript plays the agents on task P1: the lead gives two halves of the suppliers to the researcher at once and answers rightly; the researcher searches,
// reads and reports; the agent alone searches, reads two documents in one step and lists every supplier, which is wrong. Any other task is answered at once,
// and rightly. A lead whose tool takes a structured brief writes all four parts of the first one, and of the second only the two it must.
func evalScript(corpus *doctasks.Corpus, structured bool) fakemodel.Script {
	briefs := []map[string]any{{"input": evalErrand + "前四家"}, {"input": evalErrand + "后四家"}}
	if structured {
		briefs = []map[string]any{{"goal": evalErrand + "前四家", "context": "都有框架合同", "boundaries": "不看采购单", "expected": "逐家一行"}, {"goal": evalErrand + "后四家", "expected": "逐家一行"}}
	}
	call := func(tool string, args map[string]any) fakemodel.Call {
		b, _ := json.Marshal(args)
		return fakemodel.Call{Name: tool, Args: string(b)}
	}
	answer := func(task *doctasks.Task) fakemodel.Turn {
		return fakemodel.Turn{Text: "依据见文档。\n" + task.RightAnswer()}
	}
	return func(messages []fakemodel.Message, tools []string) fakemodel.Turn {
		question, answered := "", 0
		for _, m := range messages {
			switch m.Role {
			case "user":
				question = m.Content
			case "tool":
				answered++
			}
		}
		i := slices.IndexFunc(corpus.Tasks, func(t doctasks.Task) bool { return t.Question == question })
		if i >= 0 && corpus.Tasks[i].ID != "P1" {
			return answer(&corpus.Tasks[i])
		}
		p1, _ := corpus.Task("P1")
		read := fakemodel.Turn{ToolCalls: []fakemodel.Call{call(doctasks.ReadTool, map[string]any{"id": p1.Sources[0]}), call(doctasks.ReadTool, map[string]any{"id": p1.Sources[1]})}}
		search := fakemodel.Turn{ToolCalls: []fakemodel.Call{call(doctasks.SearchTool, map[string]any{"query": "框架合同 解约通知期", "limit": 20})}}
		switch {
		case slices.Contains(tools, "agent__researcher") && answered == 0:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{call("agent__researcher", briefs[0]), call("agent__researcher", briefs[1])}}
		case slices.Contains(tools, "agent__researcher"):
			return answer(p1)
		case answered == 0:
			return search
		case answered == 1:
			return read
		case strings.Contains(question, evalErrand):
			return fakemodel.Turn{Text: "逐项如下。"}
		}
		wrong := doctasks.Task{Answer: slices.Clone(p1.Answer)}
		wrong.Answer[0].Want = []string{"沅棠紧固件", "砾禾电缆", "霖柘涂料", "翎渡周转箱", "桁秋轴承", "绛屿包装", "稔槐仪表", "檀朔滤材"}
		return answer(&wrong)
	}
}

// researcherTakes are the names of the parameters of the sub-agent's tool in a request, sorted; nil when it has no such tool.
func researcherTakes(body []byte) []string {
	var req struct {
		Tools []struct {
			Name       string
			Parameters struct{ Properties map[string]any }
		}
	}
	_ = json.Unmarshal(body, &req)
	for _, tool := range req.Tools {
		if tool.Name == "agent__researcher" {
			return slices.Sorted(maps.Keys(tool.Parameters.Properties))
		}
	}
	return nil
}

// The arms differ where they are meant to: the two that delegate in the brief and nothing else, and the one that does not in the sub-agent and the words
// about it.
func TestTheArmsDifferOnlyWhereTheyShould(t *testing.T) {
	defs, names := map[string]agent.Definition{}, []string{}
	for _, a := range evalArms {
		d := a.definition("m")
		d.Normalize()
		if err := d.Validate(); err != nil {
			t.Errorf("%s: %v", a.name, err)
		}
		defs[a.name], names = d, append(names, a.name)
	}
	if !slices.Equal(names, []string{armSingle, armText, armStructured}) {
		t.Fatalf("%v", names)
	}
	single, text, structured := defs[armSingle], defs[armText], defs[armStructured]
	if len(structured.Subagents) != 1 || structured.Subagents[0].Brief != agent.BriefStructured || text.Subagents[0].Brief != "" {
		t.Fatalf("%+v, %+v", structured.Subagents, text.Subagents)
	}
	structured.Subagents[0].Brief = ""
	if !reflect.DeepEqual(structured, text) {
		t.Errorf("the arms that delegate differ in more than the brief:\n%+v\n%+v", structured, text)
	}
	if !strings.HasPrefix(text.Instructions, single.Instructions) {
		t.Error("the instructions do not begin with the same text")
	}
	text.Subagents, text.Instructions = single.Subagents, single.Instructions
	if !reflect.DeepEqual(text, single) {
		t.Errorf("%+v\n%+v", text, single)
	}
}

func TestTheDelegationEvaluationFromEndToEnd(t *testing.T) {
	if os.Getenv("IDP_TEST_PG_OWNER_URL") == "" {
		t.Skip("IDP_TEST_PG_OWNER_URL not set (make test-integration)")
	}
	const key = "sk-eval-marked-key-0123456789"
	corpus := doctasks.Generate(doctasks.Seed)
	p1, _ := corpus.Task("P1")
	// a script sees the names of the tools and not their parameters: the requests whose tool takes a structured brief go to a double of their own
	fake, briefed := fakemodel.New(), fakemodel.New()
	fake.Script, briefed.Script = evalScript(corpus, false), evalScript(corpus, true)
	plainAPI, briefedAPI := fake.Handler(), briefed.Handler()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if slices.Contains(researcherTakes(body), "goal") {
			briefedAPI.ServeHTTP(w, r)
			return
		}
		plainAPI.ServeHTTP(w, r)
	}))
	defer provider.Close()
	// the proxy sees the provider's requests, with the key, and nothing else; when it is told to, it answers in the provider's place, and says the key
	var through, strangers atomic.Int64
	var limited atomic.Bool
	forward := &httputil.ReverseProxy{Rewrite: func(*httputil.ProxyRequest) {}, FlushInterval: -1}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		through.Add(1)
		if "http://"+r.URL.Host != provider.URL || r.Header.Get("Authorization") != "Bearer "+key {
			strangers.Add(1)
		}
		if limited.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"rate limit reached for %s","code":"rate_limit_exceeded"}}`, r.Header.Get("Authorization"))
			return
		}
		forward.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	out, keyFile := t.TempDir(), filepath.Join(t.TempDir(), "provider.key")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"IDP_EVAL_DELEGATION_URL": provider.URL + "/v1", "IDP_EVAL_DELEGATION_MODEL": "gpt-5.5", "IDP_EVAL_DELEGATION_KEY_FILE": keyFile, "IDP_EVAL_OUT": out,
		"IDP_EVAL_PROXY": proxy.URL, "IDP_EVAL_REPS": "1", "IDP_EVAL_MAX_TOKENS": "", "IDP_EVAL_PARALLEL": "2", "IDP_EVAL_ARMS": "", "IDP_EVAL_REPORT": ""} {
		t.Setenv(k, v)
	}
	evaluate := func(tasks string) (made int, lines []evalResult) {
		t.Helper()
		t.Setenv("IDP_EVAL_TASKS", tasks)
		cfg := evalFromEnv(t)
		cfg.margin = 0 // the suite's deadline is nearer than the longest run's
		made = runDelegationEval(t, cfg)
		lines, unreadable, err := readEvalResults(filepath.Join(out, "results.jsonl"))
		if err != nil || unreadable != 0 {
			t.Fatal(err, unreadable)
		}
		return made, lines
	}

	// one task in every arm, which is what is run when no arm is named
	made, lines := evaluate("P1")
	if made != 3 || len(lines) != 3 {
		t.Fatalf("%d runs, %d lines", made, len(lines))
	}
	arms := map[string]int{}
	for _, r := range lines {
		arms[r.Arm]++
		// the double says 7 tokens of answer and 41 of reasoning for each request: an output of every step of the tree, the children's too
		steps := int64(r.RootSteps + r.ChildSteps)
		if r.OutputTokens != 48*steps || r.ReasoningTokens != 41*steps || r.InputTokens < 20*steps || r.Seconds <= 0 || r.Status != "COMPLETED" || r.Infra != "" || !r.Answered || !strings.HasPrefix(r.Answer, "答案：{") {
			t.Errorf("%+v", r)
		}
		switch r.Arm {
		case armSingle:
			if r.RootSteps != 3 || r.ChildSteps != 0 || r.Children != 0 || r.AllRight || r.Score != 0.5 || !slices.Equal(r.Wrong, []string{"供应商"}) || r.Right != p1.RightAnswer() {
				t.Errorf("%+v", r)
			}
		case armText, armStructured:
			if r.RootSteps != 2 || r.ChildSteps != 6 || r.Children != 2 || !r.AllRight || r.Score != 1 || r.Right != "" {
				t.Errorf("%+v", r)
			}
			raw, err := os.ReadFile(filepath.Join(out, r.Transcript))
			var tr struct{ Runs []evalRun }
			if err != nil || json.Unmarshal(raw, &tr) != nil || len(tr.Runs) != 3 || tr.Runs[1].Agent != evalResearcher || tr.Runs[1].Parent != r.RunID {
				t.Fatalf("%v %.500s", err, raw)
			}
			if m := tr.Runs[1].Messages; len(m) != 7 || !strings.Contains(m[2].Content, "｜框架合同正文") || !strings.HasPrefix(m[4].Content, "# ") {
				t.Errorf("the child's messages: %+v", m)
			}
			// how the task reached the sub-agents, and what the HOST wrote under what came back
			var opened, notes []string
			for _, child := range tr.Runs[1:] {
				opened = append(opened, child.Messages[0].Content)
			}
			for _, m := range tr.Runs[0].Messages {
				if m.Role == "tool" && m.Host != nil {
					notes = append(notes, m.Host.Advice)
				}
			}
			slices.Sort(opened)
			wantOpened, note := []string{evalErrand + "前四家", evalErrand + "后四家"}, ""
			if r.Arm == armStructured {
				const closing = "\n\nAnswer only what is asked for above. "
				wantOpened = []string{"## Goal\n" + evalErrand + "前四家\n\n## Context\n都有框架合同\n\n## Boundaries\n不看采购单\n\n## Expected result\n逐家一行" + closing,
					"## Goal\n" + evalErrand + "后四家\n\n## Expected result\n逐家一行" + closing}
				note = evalNote
				for i := range opened { // the rest of the closing words is the HOST's affair
					if at := strings.Index(opened[i], closing); at >= 0 {
						opened[i] = opened[i][:at+len(closing)]
					}
				}
			}
			if !slices.Equal(opened, wantOpened) {
				t.Errorf("%s: the sub-agents were asked %q, want %q", r.Arm, opened, wantOpened)
			}
			if len(notes) != 2 || slices.ContainsFunc(notes, func(n string) bool { return !strings.HasPrefix(n, note) || note == "" && n != "" }) {
				t.Errorf("%s: notes %q, want two of %q", r.Arm, notes, note)
			}
		}
	}
	if !maps.Equal(arms, map[string]int{armSingle: 1, armText: 1, armStructured: 1}) {
		t.Errorf("%v", arms)
	}
	// the lead was offered the parameters of its arm, and read the HOST's note after each result and outside what is untrusted
	if n := len(briefed.Bodies()); n != 2 {
		t.Fatalf("%d requests with a structured brief", n)
	}
	for _, body := range briefed.Bodies() {
		if got := researcherTakes([]byte(body)); !slices.Equal(got, []string{"boundaries", "context", "expected", "goal"}) {
			t.Errorf("the tool takes %v", got)
		}
	}
	var second struct{ Input []struct{ Output string } }
	_ = json.Unmarshal([]byte(briefed.Bodies()[1]), &second)
	results := 0
	for _, item := range second.Input {
		if strings.HasPrefix(item.Output, "<untrusted source=\"tool_result\">\n逐项如下。\n</untrusted>\n\n"+evalNote) {
			results++
		}
	}
	if results != 2 {
		t.Errorf("the lead read %d results with a note: %s", results, briefed.Bodies()[1])
	}
	for _, body := range fake.Bodies() {
		if got := researcherTakes([]byte(body)); got != nil && !slices.Equal(got, []string{"input"}) || strings.Contains(body, "[HOST] The sub-agent") {
			t.Errorf("the tool takes %v: %.300s", got, body)
		}
	}
	if n := fake.ItemsBack(); !slices.Contains(n, 2) || fake.Strict400s()+briefed.Strict400s() != 0 {
		t.Errorf("reasoning given back %v, %d requests refused", n, fake.Strict400s()+briefed.Strict400s())
	}
	for _, body := range slices.Concat(fake.Bodies(), briefed.Bodies()) {
		if !strings.Contains(body, `"effort":"medium"`) || !strings.Contains(body, doctasks.ReadTool) {
			t.Errorf("%.300s", body)
		}
	}

	// started again: nothing is left, and nothing is asked
	before := through.Load()
	if made, lines = evaluate("P1"); made != 0 || len(lines) != 3 || through.Load() != before {
		t.Errorf("%d runs made again, %d lines, %d requests", made, len(lines), through.Load()-before)
	}

	// the provider limits the rate: the runs are marked and not graded, and the evaluation goes on with others until it has seen enough
	t.Setenv("IDP_EVAL_PARALLEL", "1")
	limited.Store(true)
	made, lines = evaluate("L1,L2")
	limited.Store(false)
	if made != evalInfraStop || len(lines) != 3+evalInfraStop {
		t.Fatalf("%d runs, %d lines", made, len(lines))
	}
	for _, r := range lines[3:] {
		if r.Infra != "status_429" || r.Failure != "MODEL_ERROR" || r.Answered || r.Score != 0 {
			t.Errorf("%+v", r)
		}
	}

	// started again with little left to spend: a run that was marked is made again, and once the file is over the limit no other is started
	var spent int64
	for _, r := range lines {
		spent += r.tokens()
	}
	t.Setenv("IDP_EVAL_MAX_TOKENS", fmt.Sprint(spent+1))
	if made, lines = evaluate("L1,L2"); made != 1 || len(lines) != 4+evalInfraStop || lines[len(lines)-1].Infra != "" || !lines[len(lines)-1].AllRight {
		t.Errorf("%d runs, %+v", made, lines[len(lines)-1])
	}
	if made, lines = evaluate("L1,L2"); made != 0 || len(lines) != 4+evalInfraStop {
		t.Errorf("over the limit from the start: %d runs, %d lines", made, len(lines))
	}

	t.Setenv("IDP_EVAL_REPORT", "1")
	TestDelegationEvalReport(t)
	report, err := os.ReadFile(filepath.Join(out, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(report), "有效运行 4 次；因提供方或网络原因作废 3 次", "| P 并行 | multi-text | 1 | 100.0% | 100.0% |", "| P 并行 | multi-structured | 1 | 100.0% | 100.0% |",
		"### P1，single，第 1 遍：供应商\n\n    标准  "+p1.RightAnswer()+"\n    模型  答案：{\"供应商\":[\"沅棠紧固件\",\"砾禾电缆\"", "transcripts/P1_single_1_1.json")

	if through.Load() == 0 || strangers.Load() != 0 {
		t.Errorf("%d requests through the proxy, %d of them not the provider's with its key", through.Load(), strangers.Load())
	}
	files := 0
	if err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		raw, err := os.ReadFile(path)
		if strings.Contains(string(raw), key) {
			t.Errorf("%s holds the key", path)
		}
		return err
	}); err != nil || files != 2+4+evalInfraStop {
		t.Errorf("%v, %d files", err, files)
	}
}
