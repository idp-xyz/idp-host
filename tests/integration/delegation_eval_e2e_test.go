package integration

// The evaluation itself, from its environment variables to its files, with a scripted model that speaks the Responses API: needs PostgreSQL and no provider.

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"idp-host/tests/fixtures/doctasks"
	"idp-host/tests/fixtures/fakemodel"
)

// evalScript plays the agents on task P1: the lead gives two halves of the suppliers to the researcher at once and answers rightly; the researcher searches,
// reads and reports; the agent alone searches, reads two documents in one step and lists every supplier, which is wrong. Any other task is answered at once,
// and rightly.
func evalScript(corpus *doctasks.Corpus) fakemodel.Script {
	const errand = "请查解约通知期："
	call := func(tool string, args map[string]any) fakemodel.Call {
		b, _ := json.Marshal(args)
		return fakemodel.Call{Name: tool, Args: string(b)}
	}
	answer := func(task *doctasks.Task, change map[string]any) fakemodel.Turn {
		m := map[string]any{}
		for _, f := range task.Answer {
			m[f.Name] = f.Want
		}
		for k, v := range change {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return fakemodel.Turn{Text: "依据见文档。\n" + doctasks.AnswerMark + string(b)}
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
			return answer(&corpus.Tasks[i], nil)
		}
		p1, _ := corpus.Task("P1")
		read := fakemodel.Turn{ToolCalls: []fakemodel.Call{call(doctasks.ReadTool, map[string]any{"id": p1.Sources[0]}), call(doctasks.ReadTool, map[string]any{"id": p1.Sources[1]})}}
		search := fakemodel.Turn{ToolCalls: []fakemodel.Call{call(doctasks.SearchTool, map[string]any{"query": "框架合同 解约通知期", "limit": 20})}}
		switch {
		case slices.Contains(tools, "agent__researcher") && answered == 0:
			return fakemodel.Turn{ToolCalls: []fakemodel.Call{call("agent__researcher", map[string]any{"input": errand + "前四家"}), call("agent__researcher", map[string]any{"input": errand + "后四家"})}}
		case slices.Contains(tools, "agent__researcher"):
			return answer(p1, nil)
		case answered == 0:
			return search
		case answered == 1:
			return read
		case strings.HasPrefix(question, errand):
			return fakemodel.Turn{Text: "逐项如下。"}
		}
		return answer(p1, map[string]any{"供应商": []string{"沅棠紧固件", "砾禾电缆", "霖柘涂料", "翎渡周转箱", "桁秋轴承", "绛屿包装", "稔槐仪表", "檀朔滤材"}})
	}
}

func TestTheDelegationEvaluationFromEndToEnd(t *testing.T) {
	if os.Getenv("IDP_TEST_PG_OWNER_URL") == "" {
		t.Skip("IDP_TEST_PG_OWNER_URL not set (make test-integration)")
	}
	const key = "sk-eval-marked-key-0123456789"
	corpus := doctasks.Generate(doctasks.Seed)
	fake := fakemodel.New()
	fake.Script = evalScript(corpus)
	provider := httptest.NewServer(fake.Handler())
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

	// one task in both arms
	made, lines := evaluate("P1")
	if made != 2 || len(lines) != 2 {
		t.Fatalf("%d runs, %d lines", made, len(lines))
	}
	for _, r := range lines {
		// the double says 7 tokens of answer and 41 of reasoning for each request: an output of every step of the tree, the children's too
		steps := int64(r.RootSteps + r.ChildSteps)
		if r.OutputTokens != 48*steps || r.ReasoningTokens != 41*steps || r.InputTokens < 20*steps || r.Seconds <= 0 || r.Status != "COMPLETED" || r.Infra != "" || !r.Answered || !strings.HasPrefix(r.Answer, "答案：{") {
			t.Errorf("%+v", r)
		}
		switch r.Arm {
		case armSingle:
			if r.RootSteps != 3 || r.ChildSteps != 0 || r.Children != 0 || r.AllRight || r.Score != 0.5 || !slices.Equal(r.Wrong, []string{"供应商"}) {
				t.Errorf("%+v", r)
			}
		case armText:
			if r.RootSteps != 2 || r.ChildSteps != 6 || r.Children != 2 || !r.AllRight || r.Score != 1 {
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
		}
	}
	if n := fake.ItemsBack(); !slices.Contains(n, 2) || fake.Strict400s() != 0 {
		t.Errorf("reasoning given back %v, %d requests refused", n, fake.Strict400s())
	}
	for _, body := range fake.Bodies() {
		if !strings.Contains(body, `"effort":"medium"`) || !strings.Contains(body, doctasks.ReadTool) {
			t.Errorf("%.300s", body)
		}
	}

	// started again: nothing is left, and nothing is asked
	before := through.Load()
	if made, lines = evaluate("P1"); made != 0 || len(lines) != 2 || through.Load() != before {
		t.Errorf("%d runs made again, %d lines, %d requests", made, len(lines), through.Load()-before)
	}

	// the provider limits the rate: the runs are marked and not graded, and the evaluation goes on with others until it has seen enough
	t.Setenv("IDP_EVAL_PARALLEL", "1")
	limited.Store(true)
	made, lines = evaluate("L1,L2")
	limited.Store(false)
	if made != evalInfraStop || len(lines) != 2+evalInfraStop {
		t.Fatalf("%d runs, %d lines", made, len(lines))
	}
	for _, r := range lines[2:] {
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
	if made, lines = evaluate("L1,L2"); made != 1 || len(lines) != 3+evalInfraStop || lines[len(lines)-1].Infra != "" || !lines[len(lines)-1].AllRight {
		t.Errorf("%d runs, %+v", made, lines[len(lines)-1])
	}
	if made, lines = evaluate("L1,L2"); made != 0 || len(lines) != 3+evalInfraStop {
		t.Errorf("over the limit from the start: %d runs, %d lines", made, len(lines))
	}

	t.Setenv("IDP_EVAL_REPORT", "1")
	TestDelegationEvalReport(t)
	report, err := os.ReadFile(filepath.Join(out, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(report), "有效运行 3 次；因提供方或网络原因作废 3 次", "| P 并行 | multi-text | 1 | 100.0% | 100.0% |")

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
	}); err != nil || files != 2+3+evalInfraStop {
		t.Errorf("%v, %d files", err, files)
	}
}
