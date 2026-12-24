package integration

// The delegation evaluation (the platform's docs/adr/delegation-eval-design.md): the same sixteen questions about invented documents (tests/fixtures/doctasks)
// answered by one agent alone (single) and by an agent that may delegate to a sub-agent, in one text (multi-text) or in a structured brief (multi-structured,
// D420), on the real HOST with a real model. It is skipped, in CI too, unless the first three are given:
//
//	IDP_EVAL_DELEGATION_URL       base URL of a provider of kind openai-responses (https://api.openai.com/v1)
//	IDP_EVAL_DELEGATION_MODEL     the model of every agent (gpt-5.5)
//	IDP_EVAL_DELEGATION_KEY_FILE  the file that holds the provider's key; the key is in no output of the evaluation
//	IDP_EVAL_OUT                  an absolute directory: results.jsonl (one line a run), transcripts/ and report.md. An evaluation that was interrupted goes
//	                              on where it was: the runs that have a line are not made again
//	IDP_EVAL_PROXY                HTTP proxy for the provider's requests only
//	IDP_EVAL_TASKS, IDP_EVAL_ARMS comma-separated, default all (P1,C1,L1,X1; single,multi-text,multi-structured)
//	IDP_EVAL_REPS                 how often each task is run in each arm (default 2)
//	IDP_EVAL_PARALLEL             runs at the same time (default 2, which is also the most)
//	IDP_EVAL_MAX_TOKENS           no run is started once the lines of the file add up to this many tokens (default 5000000)
//	IDP_EVAL_REPORT=1             TestDelegationEvalReport writes report.md from results.jsonl; it needs IDP_EVAL_OUT and nothing else
//
// It needs PostgreSQL as every test here does, and a -timeout longer than the go tool's ten minutes: no run is started that could pass it. The whole evaluation
// is 96 runs, sixteen tasks in three arms twice, about forty thousand tokens each in the pilot; with what the pilot used it is to stay under five million:
//
//	IDP_EVAL_DELEGATION_URL=https://api.openai.com/v1 IDP_EVAL_DELEGATION_MODEL=gpt-5.5 IDP_EVAL_DELEGATION_KEY_FILE=... IDP_EVAL_OUT=... IDP_EVAL_MAX_TOKENS=4680000 \
//	    go test -count=1 -v -timeout 3h -run '^TestDelegationEval$' ./tests/integration
//
// The report, whose last section has every answer that was wrong beside the right one:
//
//	IDP_EVAL_REPORT=1 IDP_EVAL_OUT=... go test -count=1 -v -run '^TestDelegationEvalReport$' ./tests/integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"idp-host/adapters/identity"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agent"
	"idp-host/internal/agui"
	"idp-host/internal/api"
	"idp-host/internal/authorization"
	"idp-host/internal/ctxwin"
	"idp-host/internal/harness"
	"idp-host/internal/mcpclient"
	"idp-host/internal/model"
	"idp-host/internal/run"
	"idp-host/internal/worker"
	"idp-host/tests/fixtures/doctasks"
	"idp-host/tests/fixtures/fakemcp"
)

const (
	evalProvider   = "gpt"
	evalGateway    = "docs"
	evalResearcher = "researcher"
	evalEffort     = model.EffortMedium // the API's own default, said so that every request has the same
	// The context window the HOST is told: without one it cuts every tool result but the newest six (D40). The model's page gives 1,050,000, and a request of
	// more than 272,000 input tokens is charged at the higher prices of a long context: 272,000 is what the RUNBOOK recommends, and what is measured here is
	// the configuration it recommends.
	evalWindow    = 272_000
	evalWorkers   = 8 // so that sub-agents do run at the same time
	evalSeed      = 7 // of the order of the runs
	evalInfraStop = 3 // so many runs in a row that the provider failed end the evaluation: it is down, or the key or the quota is
)

// The limits of every agent of every arm.
var evalLimits = agent.Limits{MaxSteps: 24, RunTimeoutSeconds: 900, MaxToolCallsPerStep: 12}

// The arms. The instructions of all begin with the same text; an arm that may delegate has one more part.
const (
	evalReading = `1. 用 docs_search 找文档，用 docs_read 读全文。搜索结果里的摘录只说明文档是哪一类，不能当作依据：先读到原文，再下结论，不要凭常识或者猜测填写。
2. 互不依赖的搜索和阅读可以放在同一步里一起做，一步里可以读好几篇。`

	evalBase = `你是砚泊集团的资料助理，用公司的文档库回答同事的问题。

` + evalReading + `
3. 问到几个对象，就把每一个的文档都读到，一个也不要漏；合计、比较和核对要逐项做，做完再检查一遍。
4. 查到之后作答：先用几句话写出依据（文档编号和读到的值），最后一行按题目要求的格式写“答案：{…}”，这一行之后不要再写别的。确实查不到的，在前面说明，最后一行仍然要写。`

	evalDelegation = `你还有一个助手 researcher（工具 agent__researcher）。它也能搜索和阅读同一个文档库，但是看不到你的对话，也看不到题目。要不要交给它，由你自己判断：
- 适合交给它的：题目可以拆成几个互不依赖的部分，而且每个部分都要读好几篇文档。几个部分可以在同一步里分别交出去，它们会同时进行。
- 不适合交给它的：一两篇文档就能查到的；后一步要用到前一步结果的连环查找。这些自己做。
- 交出去的任务要写全它需要知道的一切：查哪些对象、哪一类文档、要哪几个值、按什么口径、怎样回报。
- 它交回来的结果要检查：该有的是不是都有，值和口径对不对；缺少的或者可疑的，自己补查。最后的计算和“答案”这一行由你来写。`

	evalResearcherText = `你是砚泊集团的资料研究员，替另一个智能体到公司的文档库里查资料，它只看得到你最后的回报。

` + evalReading + `
3. 任务里列出的对象逐个查，一个也不要漏。
4. 回报时逐项列出：对象、要的值（照原文，带单位）、出处的文档编号。没有查到的写明“没有查到”，不要猜。任务没有要的内容不用写。`

	evalResearcherIs = "资料研究员：能独立搜索和阅读文档库，把一组对象逐个查清，逐项回报值和出处。看不到你的对话，任务要写全。"
)

// evalArm is one way of working.
type evalArm struct {
	name  string
	team  bool   // it may delegate to the researcher
	brief string // how it gives the researcher its task (D420): "" is one text
}

const (
	armSingle     = "single"
	armText       = "multi-text"
	armStructured = "multi-structured"
)

// evalArms are the arms. The two that delegate have the same words and the same researcher, and differ in the brief alone; what the HOST makes of it (the
// parameters of the tool, the headings, its note on what came back: D421, D422) is what is compared.
var evalArms = []evalArm{{name: armSingle}, {name: armText, team: true}, {name: armStructured, team: true, brief: agent.BriefStructured}}

// definition is the release of the arm's agent, the one place where arms differ.
func (a evalArm) definition(mdl string) agent.Definition {
	d := evalDefinition(mdl, evalBase)
	if a.team {
		d.Instructions += "\n\n" + evalDelegation
		d.Subagents = []agent.SubagentRef{{Name: evalResearcher, Description: evalResearcherIs, Brief: a.brief}}
	}
	return d
}

func evalDefinition(mdl, instructions string) agent.Definition {
	return agent.Definition{Instructions: instructions, Model: agent.ModelProfile{Provider: evalProvider, Model: mdl, Effort: evalEffort},
		Tools: agent.ToolPolicy{Gateway: evalGateway, Allow: []string{doctasks.SearchTool, doctasks.ReadTool}}, Confirmation: agent.ConfirmationPolicy{Default: agent.ConfirmAuto}, Limits: evalLimits}
}

// setup identifies what the results of the arm depend on: lines of another one are not comparable.
func (a evalArm) setup(mdl, corpus string) string {
	parts := []any{corpus, evalWindow, a.definition(mdl)}
	if a.team {
		parts = append(parts, evalDefinition(mdl, evalResearcherText))
	}
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

type evalConfig struct {
	url, model, key, out string
	proxy                *url.URL
	tasks                []string
	arms                 []evalArm
	reps, parallel       int
	maxTokens            int64
	margin               time.Duration // no run is started this close to the test's deadline
}

// evalFromEnv reads the configuration, and skips the test when there is none. Its errors say which variable is wrong and not what is in it.
func evalFromEnv(t *testing.T) evalConfig {
	t.Helper()
	keyFile := os.Getenv("IDP_EVAL_DELEGATION_KEY_FILE")
	c := evalConfig{url: os.Getenv("IDP_EVAL_DELEGATION_URL"), model: os.Getenv("IDP_EVAL_DELEGATION_MODEL"), out: os.Getenv("IDP_EVAL_OUT"),
		margin: time.Duration(evalLimits.RunTimeoutSeconds)*time.Second + 2*time.Minute}
	if c.url == "" || c.model == "" || keyFile == "" {
		t.Skip("IDP_EVAL_DELEGATION_URL, IDP_EVAL_DELEGATION_MODEL and IDP_EVAL_DELEGATION_KEY_FILE not set")
	}
	key, err := os.ReadFile(keyFile)
	if c.key = strings.TrimSpace(string(key)); err != nil || c.key == "" {
		t.Fatal("IDP_EVAL_DELEGATION_KEY_FILE cannot be read, or is empty")
	}
	if !filepath.IsAbs(c.out) {
		t.Fatal("IDP_EVAL_OUT must be an absolute directory")
	}
	if p := os.Getenv("IDP_EVAL_PROXY"); p != "" {
		if c.proxy, err = url.Parse(p); err != nil || c.proxy.Host == "" {
			t.Fatal("IDP_EVAL_PROXY is not the URL of a proxy")
		}
	}
	number := func(name string, def int64) int64 {
		v := os.Getenv(name)
		if v == "" {
			return def
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			t.Fatalf("%s must be a positive number", name)
		}
		return n
	}
	c.reps, c.parallel, c.maxTokens = int(number("IDP_EVAL_REPS", 2)), int(min(number("IDP_EVAL_PARALLEL", 2), 2)), number("IDP_EVAL_MAX_TOKENS", 5_000_000)
	for _, task := range doctasks.Generate(doctasks.Seed).Tasks {
		c.tasks = append(c.tasks, task.ID)
	}
	if v := os.Getenv("IDP_EVAL_TASKS"); v != "" {
		all := c.tasks
		c.tasks = strings.Split(v, ",")
		for _, id := range c.tasks {
			if !slices.Contains(all, id) {
				t.Fatalf("IDP_EVAL_TASKS: no task %q", id)
			}
		}
	}
	c.arms = evalArms
	if v := os.Getenv("IDP_EVAL_ARMS"); v != "" {
		c.arms = nil
		for _, name := range strings.Split(v, ",") {
			i := slices.IndexFunc(evalArms, func(a evalArm) bool { return a.name == name })
			if i < 0 {
				t.Fatalf("IDP_EVAL_ARMS: this HOST has no arm %q", name)
			}
			c.arms = append(c.arms, evalArms[i])
		}
	}
	return c
}

// evalResult is one line of results.jsonl. The tokens are those of the whole tree of runs, the input with what came from the cache and the output with the
// reasoning; the seconds are the root's, from its creation to its end.
type evalResult struct {
	Task  string `json:"task"`
	Class string `json:"class"`
	Arm   string `json:"arm"`
	Rep   int    `json:"rep"`
	Model string `json:"model"`
	Setup string `json:"setup"`
	// Infra is why the run says nothing of the arm (the provider or the network failed it, not the agent); such a run is not graded, and is made again.
	Infra    string   `json:"infra,omitempty"`
	AllRight bool     `json:"allRight"`
	Score    float64  `json:"score"`
	Wrong    []string `json:"wrong,omitempty"`
	Answered bool     `json:"answered"`        // it has an answer line that can be read
	Answer   string   `json:"answer"`          // the answer line as written
	Right    string   `json:"right,omitempty"` // the answer line as it should be, where a field is wrong

	InputTokens     int64   `json:"inputTokens"`
	CachedTokens    int64   `json:"cachedTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	ReasoningTokens int64   `json:"reasoningTokens"`
	Seconds         float64 `json:"seconds"`
	RootSteps       int     `json:"rootSteps"`
	ChildSteps      int     `json:"childSteps"`
	Children        int     `json:"children"`

	Status     string    `json:"status"`
	Failure    string    `json:"failure,omitempty"`
	RunID      string    `json:"runId"`
	Transcript string    `json:"transcript"`
	StartedAt  time.Time `json:"startedAt"`
}

func (r *evalResult) tokens() int64 { return r.InputTokens + r.OutputTokens }

type evalItem struct {
	task string
	arm  evalArm
	rep  int
}

func (i evalItem) key() string { return fmt.Sprintf("%s/%s/%d", i.task, i.arm.name, i.rep) }
func (r *evalResult) key() string {
	return fmt.Sprintf("%s/%s/%d", r.Task, r.Arm, r.Rep)
}

// readEvalResults reads results.jsonl; no file is no results. A line that cannot be read (the process died while it wrote it) is counted and passed over.
func readEvalResults(path string) (out []evalResult, unreadable int, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var r evalResult
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Task == "" {
			unreadable++
			continue
		}
		out = append(out, r)
	}
	return out, unreadable, sc.Err()
}

func TestDelegationEval(t *testing.T) { runDelegationEval(t, evalFromEnv(t)) }

type evaluation struct {
	cfg    evalConfig
	e      *env
	db     *pgxpool.Pool
	corpus *doctasks.Corpus

	mu       sync.Mutex
	results  *os.File
	attempts map[string]int // the lines each run has
	spent    int64
	failing  int   // runs in a row that the provider failed
	broken   error // what the evaluation itself could not do
}

// runDelegationEval makes the runs that have no line yet, and says how many it made.
func runDelegationEval(t *testing.T, cfg evalConfig) (made int) {
	t.Helper()
	v := &evaluation{cfg: cfg, corpus: doctasks.Generate(doctasks.Seed), attempts: map[string]int{}}
	path := filepath.Join(cfg.out, "results.jsonl")
	if err := os.MkdirAll(filepath.Join(cfg.out, "transcripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	old, unreadable, err := readEvalResults(path)
	if err != nil {
		t.Fatal(err)
	}
	if unreadable > 0 {
		t.Logf("%d lines of results.jsonl cannot be read and are passed over", unreadable)
	}
	done := map[string]bool{}
	for _, r := range old {
		v.spent += r.tokens()
		v.attempts[r.key()]++
		done[r.key()] = done[r.key()] || r.Infra == ""
		for _, a := range cfg.arms {
			if a.name == r.Arm && a.setup(cfg.model, v.corpus.Digest()) != r.Setup {
				t.Fatalf("results.jsonl holds runs of %s with another model, other documents or other instructions: they cannot be compared; use another IDP_EVAL_OUT", r.Arm)
			}
		}
	}
	// the first repetition of everything comes before the second, so that an evaluation that stops early has covered every task; within one the order is mixed,
	// so that no arm has an hour of the day of its own
	order := rand.New(rand.NewPCG(evalSeed, 0))
	var plan []evalItem
	for rep := 1; rep <= cfg.reps; rep++ {
		var round []evalItem
		for _, task := range cfg.tasks {
			for _, arm := range cfg.arms {
				round = append(round, evalItem{task, arm, rep})
			}
		}
		order.Shuffle(len(round), func(i, j int) { round[i], round[j] = round[j], round[i] })
		plan = append(plan, slices.DeleteFunc(round, func(i evalItem) bool { return done[i.key()] })...)
	}
	t.Logf("%d runs to make, %d tokens of %d spent before", len(plan), v.spent, cfg.maxTokens)
	if len(plan) == 0 || v.spent >= cfg.maxTokens {
		return 0
	}
	if v.results, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
		t.Fatal(err)
	}
	defer v.results.Close()
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 && raw[len(raw)-1] != '\n' { // half a line of a process that died
		_, _ = v.results.WriteString("\n")
	}
	stop := v.start(t)
	defer stop()

	slots := make(chan struct{}, cfg.parallel)
	var wg sync.WaitGroup
	for n, item := range plan {
		slots <- struct{}{} // the runs before this one are over but for parallel-1 of them, and are counted
		if why := v.stopped(t); why != "" {
			t.Logf("stopped: %s; %d runs are left and are made when the evaluation is started again", why, len(plan)-n)
			break
		}
		made++
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			r, err := v.run(item)
			if err == nil {
				err = v.record(r)
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			if err != nil {
				v.broken = errors.Join(v.broken, fmt.Errorf("%s: %w", item.key(), err))
				return
			}
			t.Logf("%s: score %.2f, %d tokens, %.0f s, %d+%d steps, %d children %s%s (%d tokens in all)", item.key(), r.Score, r.tokens(), r.Seconds, r.RootSteps, r.ChildSteps, r.Children, r.Failure, infraNote(r), v.spent)
		}()
	}
	wg.Wait()
	if v.broken != nil {
		t.Error(v.broken)
	}
	return made
}

func infraNote(r *evalResult) string {
	if r.Infra == "" {
		return ""
	}
	return " [not counted, to be made again: " + r.Infra + "]"
}

// stopped says why no other run is started, or "".
func (v *evaluation) stopped(t *testing.T) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch deadline, limited := t.Deadline(); {
	case v.broken != nil:
		return "the evaluation itself failed"
	case v.spent >= v.cfg.maxTokens:
		return fmt.Sprintf("%d tokens are spent, IDP_EVAL_MAX_TOKENS is %d", v.spent, v.cfg.maxTokens)
	case v.failing >= evalInfraStop:
		return fmt.Sprintf("the provider failed %d runs in a row", v.failing)
	case limited && time.Until(deadline) < v.cfg.margin:
		return "another run might not end before the test's deadline (go test -timeout)"
	}
	return ""
}

// start makes the environment: the HOST of the other tests with the real adapter, the documents' gateway, the arms published, and the workers.
func (v *evaluation) start(t *testing.T) (stop func()) {
	t.Helper()
	e := newEnv(t)
	v.e = e
	hc, err := model.NewHTTPClient(2*time.Minute, "") // as main makes it
	if err != nil {
		t.Fatal(err)
	}
	if v.cfg.proxy != nil {
		hc.Transport.(*http.Transport).Proxy = http.ProxyURL(v.cfg.proxy)
	}
	settings := model.ResponsesSettings(model.ProviderSettings{})
	p, err := openairesponses.New(openairesponses.Config{Name: evalProvider, BaseURL: v.cfg.url, APIKey: v.cfg.key, HTTP: hc, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	h := e.harness
	h.Providers = model.NewRegistry(p)
	h.ProviderSettings = map[string]model.ProviderSettings{evalProvider: settings}
	h.ModelContext = map[string]ctxwin.Settings{evalProvider + "/" + v.cfg.model: {Window: evalWindow}}
	// the harness's defaults, set here because eight workers share it and it would fill them in at the first run
	h.CancelPoll, h.DeltaFlush, h.ToolTimeout, h.NewMessageID, h.Now, h.Router = time.Second, 50*time.Millisecond, time.Minute, model.NewMessageID, time.Now, model.NewRouter()
	e.host.Providers, e.host.OutputSettings = []string{evalProvider}, h.ProviderSettings

	docs := &fakemcp.Server{Tools: v.corpus.Tools(), RequireBearer: "docs-key"}
	srv := httptest.NewServer(docs.Handler())
	t.Cleanup(srv.Close)
	client := &mcpclient.Client{HTTP: mcpclient.NewHTTPClient(5*time.Second, nil), Info: mcpclient.ClientInfo{Name: "idp-host", Version: "it"}}
	e.host.Gateways[evalGateway] = api.GatewayAuth{Endpoint: srv.URL + "/mcp", Client: client, StaticBearer: docs.RequireBearer}
	h.Gateways[evalGateway] = &harness.Gateway{Name: evalGateway, Endpoint: srv.URL + "/mcp", Client: client, StaticBearer: docs.RequireBearer, ParallelCalls: harness.DefaultParallelCalls}

	e.publish(evalResearcher, evalDefinition(v.cfg.model, evalResearcherText))
	for _, a := range v.cfg.arms {
		e.publish(a.name, a.definition(v.cfg.model))
	}
	// the environment's tokens last an hour
	if e.tokens["carol"], err = identity.DevToken([]byte(devSecret), profile, "carol", e.tenantA, []string{authorization.RoleUser}, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if v.db, err = pgxpool.New(ctx, e.ownerURL); err != nil {
		cancel()
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range evalWorkers {
		w := &worker.Worker{ID: fmt.Sprintf("eval-worker-%d", i+1), Store: e.store, Harness: h, Concurrency: 1, Lease: 30 * time.Second, Poll: 250 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		wg.Add(1)
		go func() { defer wg.Done(); w.Run(ctx) }()
	}
	return func() { cancel(); wg.Wait(); v.db.Close() }
}

// run makes one run and waits for its end.
func (v *evaluation) run(item evalItem) (*evalResult, error) {
	task, _ := v.corpus.Task(item.task)
	v.mu.Lock()
	attempt := v.attempts[item.key()] + 1
	v.mu.Unlock()
	name := fmt.Sprintf("%s_%s_%d_%d", item.task, item.arm.name, item.rep, attempt)
	st, out := v.e.call("POST", "/v1/agents/"+item.arm.name+"/runs", "carol", runBody("eval-"+name, task.Question), "Idempotency-Key", name)
	id, _ := out["runId"].(string)
	if st != http.StatusAccepted || id == "" {
		return nil, fmt.Errorf("the run was not created: %d %v", st, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(evalLimits.RunTimeoutSeconds)*time.Second+time.Minute)
	defer cancel()
	var tree []evalRun
	for {
		var err error
		if tree, err = v.tree(ctx, id); err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(tree, func(r evalRun) bool { return !run.Terminal(r.Status) }) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("the run did not end a minute after its deadline")
		case <-time.After(500 * time.Millisecond):
		}
	}
	for i := range tree {
		if err := v.details(ctx, &tree[i]); err != nil {
			return nil, err
		}
	}
	root := tree[0]
	r := &evalResult{Task: task.ID, Class: task.Class, Arm: item.arm.name, Rep: item.rep, Model: v.cfg.model, Setup: item.arm.setup(v.cfg.model, v.corpus.Digest()),
		Seconds: root.Finished.Sub(root.Created).Seconds(), RootSteps: len(root.Steps), Children: len(tree) - 1, Status: root.Status, Failure: root.Failure, RunID: id,
		Transcript: "transcripts/" + name + ".json", StartedAt: root.Created}
	for i, x := range tree {
		if i > 0 {
			r.ChildSteps += len(x.Steps)
		}
		for _, s := range x.Steps {
			r.InputTokens, r.CachedTokens = r.InputTokens+s.Input, r.CachedTokens+s.Cached
			r.OutputTokens, r.ReasoningTokens = r.OutputTokens+s.Output, r.ReasoningTokens+s.Reasoning
		}
		if r.Infra == "" { // a child too: the lead would have gone on without what it asked for
			r.Infra = x.infra()
		}
	}
	if r.Infra == "" {
		answer := ""
		if root.Status == run.StatusCompleted {
			answer = root.answer()
		}
		g := task.Grade(answer)
		r.AllRight, r.Score, r.Wrong, r.Answered, r.Answer = g.AllRight, g.Score, g.Wrong, g.Read, g.Line
		if !g.AllRight {
			r.Right = task.RightAnswer()
		}
	}
	// the transcript is there before the line that names it
	b, err := indented(map[string]any{"result": r, "question": task.Question, "want": task.Answer, "runs": tree})
	if err != nil {
		return nil, err
	}
	return r, os.WriteFile(filepath.Join(v.cfg.out, r.Transcript), v.withoutKey(b), 0o644)
}

// record writes the line of a run.
func (v *evaluation) record(r *evalResult) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.attempts[r.key()]++
	v.spent += r.tokens()
	if v.failing++; r.Infra == "" {
		v.failing = 0
	}
	_, err = v.results.Write(append(v.withoutKey(b), '\n'))
	return err
}

// withoutKey is the last net: nothing the HOST stores has the provider's key in it.
func (v *evaluation) withoutKey(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte(v.cfg.key), []byte("[key]"))
}

func indented(x any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	err := enc.Encode(x)
	return b.Bytes(), err
}

// evalRun is one run of a tree, as the transcript has it.
type evalRun struct {
	ID       string         `json:"runId"`
	Parent   string         `json:"parentRunId,omitempty"`
	Agent    string         `json:"agent"`
	Status   string         `json:"status"`
	Failure  string         `json:"failure,omitempty"`
	Message  string         `json:"failureMessage,omitempty"`
	Created  time.Time      `json:"createdAt"`
	Finished time.Time      `json:"finishedAt"`
	Steps    []evalStep     `json:"steps"`
	Messages []agui.Message `json:"messages"`

	thread string
}

type evalStep struct {
	Step      int    `json:"step"`
	Input     int64  `json:"inputTokens"`
	Cached    int64  `json:"cachedTokens"`
	Output    int64  `json:"outputTokens"`
	Reasoning int64  `json:"reasoningTokens"`
	LatencyMs int64  `json:"latencyMs"`
	Stop      string `json:"stopReason,omitempty"`
	Error     string `json:"error,omitempty"`
}

// tree is a run and every run under it, the root first.
func (v *evaluation) tree(ctx context.Context, root string) ([]evalRun, error) {
	rows, err := v.db.Query(ctx, `WITH RECURSIVE tree AS (
			SELECT tenant_id, id, 0 AS level FROM runs WHERE tenant_id = $1 AND id = $2
			UNION ALL SELECT r.tenant_id, r.id, t.level + 1 FROM runs r JOIN tree t ON r.tenant_id = t.tenant_id AND r.parent_run_id = t.id)
		SELECT r.id, coalesce(r.parent_run_id, ''), a.name, r.status, coalesce(r.failure_code, ''), coalesce(r.failure_message, ''), r.created_at, coalesce(r.finished_at, r.created_at), r.thread_id
		FROM tree t JOIN runs r USING (tenant_id, id) JOIN agents a ON a.id = r.agent_id ORDER BY t.level, r.created_at, r.id`, v.e.tenantA, root)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (r evalRun, err error) {
		return r, row.Scan(&r.ID, &r.Parent, &r.Agent, &r.Status, &r.Failure, &r.Message, &r.Created, &r.Finished, &r.thread)
	})
	if err == nil && len(out) == 0 {
		err = errors.New("the run is not in the database")
	}
	return out, err
}

// details reads the steps and the messages of a run. The reasoning tokens have no column of their own: they are in the usage event of the step.
func (v *evaluation) details(ctx context.Context, r *evalRun) error {
	rows, err := v.db.Query(ctx, `SELECT s.step, s.prompt_tokens, coalesce(s.cached_tokens, 0), s.completion_tokens,
			coalesce((SELECT max((e.payload->'value'->>'reasoningTokens')::bigint) FROM run_events e WHERE e.tenant_id = s.tenant_id AND e.run_id = s.run_id
				AND e.payload->>'name' = $3 AND (e.payload->'value'->>'step')::int = s.step), 0),
			s.latency_ms, coalesce(s.stop_reason, ''), coalesce(s.error_code, '')
		FROM run_steps s WHERE s.tenant_id = $1 AND s.run_id = $2 ORDER BY s.step`, v.e.tenantA, r.ID, agui.CustomUsage)
	if err != nil {
		return err
	}
	if r.Steps, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (s evalStep, err error) {
		return s, row.Scan(&s.Step, &s.Input, &s.Cached, &s.Output, &s.Reasoning, &s.LatencyMs, &s.Stop, &s.Error)
	}); err != nil {
		return err
	}
	if rows, err = v.db.Query(ctx, `SELECT message FROM thread_messages WHERE tenant_id = $1 AND thread_id = $2 ORDER BY seq`, v.e.tenantA, r.thread); err != nil {
		return err
	}
	r.Messages, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (m agui.Message, err error) { return m, row.Scan(&m) })
	return err
}

// answer is what the run said last.
func (r *evalRun) answer() string {
	if n := len(r.Messages); n > 0 && r.Messages[n-1].Role == agui.RoleAssistant {
		return r.Messages[n-1].Content
	}
	return ""
}

// infra says what failed the run when it was not the agent's doing, or "": the provider refused the request, was overloaded or could not be reached, or the
// HOST itself failed. A run that took too long, too many steps or more context than there is did so by itself and is graded.
func (r *evalRun) infra() string {
	switch r.Failure {
	case run.FailInternal, run.FailGateway, run.FailCredential, run.FailReleaseGone:
		return r.Failure
	case run.FailModel:
		if len(r.Steps) == 0 {
			return r.Failure
		}
		switch code := r.Steps[len(r.Steps)-1].Error; code {
		case "transport", "idle_timeout", "decode", model.CodeProviderOverloaded, model.CodeProviderRateLimit, model.CodeProviderServer:
			return code
		default:
			if strings.HasPrefix(code, "status_") {
				return code
			}
		}
	}
	return ""
}
