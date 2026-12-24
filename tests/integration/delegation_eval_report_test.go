package integration

// The report of the delegation evaluation: tables by class and arm, differences paired by task, and the rules that were written down before a number was
// seen (section 7 of the design), applied mechanically. An interval that holds zero reads "没看出差别", whatever the average says.

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"idp-host/tests/fixtures/doctasks"
)

const (
	noDifference = "没看出差别"
	evalResample = 10_000
	evalMinPairs = 3 // fewer tasks than this have no interval worth the name: a sample of one task is always the same
)

var evalClassNames = map[string]string{doctasks.ClassParallel: "P 并行", doctasks.ClassChain: "C 连环", doctasks.ClassLookup: "L 单查", doctasks.ClassCheck: "X 核对", "": "全部"}

// TestDelegationEvalReport writes report.md beside results.jsonl.
func TestDelegationEvalReport(t *testing.T) {
	if os.Getenv("IDP_EVAL_REPORT") != "1" {
		t.Skip("IDP_EVAL_REPORT is not 1")
	}
	out := os.Getenv("IDP_EVAL_OUT")
	if !filepath.IsAbs(out) {
		t.Fatal("IDP_EVAL_OUT must be an absolute directory")
	}
	results, unreadable, err := readEvalResults(filepath.Join(out, "results.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(out, "report.md")
	if err := os.WriteFile(path, []byte(evalReport(results, unreadable)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d lines", path, len(results))
}

// evalMetric is what is compared, and how a difference is shown: a share in percentage points, for one.
type evalMetric struct {
	name  string
	scale float64
	shown string
	of    func(evalResult) float64
}

var (
	metricRight   = evalMetric{"全对率", 100, "%+.1f", func(r evalResult) float64 { return boolean(r.AllRight) }}
	metricScore   = evalMetric{"得分", 100, "%+.1f", func(r evalResult) float64 { return r.Score }}
	metricTokens  = evalMetric{"token", 1, "%+.0f", func(r evalResult) float64 { return float64(r.tokens()) }}
	metricSeconds = evalMetric{"耗时（秒）", 1, "%+.1f", func(r evalResult) float64 { return r.Seconds }}
	evalMetrics   = []evalMetric{metricRight, metricScore, metricTokens, metricSeconds}
)

func boolean(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func mean(xs []float64) float64 {
	sum := 0.0
	for _, x := range xs {
		sum += x
	}
	return sum / float64(max(len(xs), 1))
}

// comparison is one metric of an arm against another over the tasks both have runs of: a and b are the tasks' averages over their repetitions, in one order.
type comparison struct {
	metric   evalMetric
	a, b     []float64
	low      float64 // the bootstrap interval of the average difference
	high     float64
	interval bool // there are enough tasks for one
}

func (c comparison) diffs() []float64 {
	out := make([]float64, len(c.a))
	for i := range c.a {
		out[i] = c.a[i] - c.b[i]
	}
	return out
}

func (c comparison) diff() float64 { return mean(c.diffs()) }

// ratio is the average of the arm over that of the other.
func (c comparison) ratio() float64 {
	if m := mean(c.b); m > 0 {
		return mean(c.a) / m
	}
	return 0
}

// seen says that the data show a difference: there is an interval and zero is not in it.
func (c comparison) seen() bool { return c.interval && (c.low > 0 || c.high < 0) }

// compare pairs the graded runs of two arms by task, in one class or in all ("").
func compare(results []evalResult, class, arm, other string, m evalMetric) comparison {
	byTask := map[string][2][]float64{}
	for _, r := range results {
		if class != "" && r.Class != class {
			continue
		}
		x := byTask[r.Task]
		switch r.Arm {
		case arm:
			x[0] = append(x[0], m.of(r))
		case other:
			x[1] = append(x[1], m.of(r))
		}
		byTask[r.Task] = x
	}
	c := comparison{metric: m}
	tasks := make([]string, 0, len(byTask))
	for task, x := range byTask {
		if len(x[0]) > 0 && len(x[1]) > 0 {
			tasks = append(tasks, task)
		}
	}
	slices.Sort(tasks) // the resampling depends on the order
	for _, task := range tasks {
		c.a, c.b = append(c.a, mean(byTask[task][0])), append(c.b, mean(byTask[task][1]))
	}
	if c.interval = len(tasks) >= evalMinPairs; c.interval {
		diffs, r := c.diffs(), rand.New(rand.NewPCG(20261224, 95))
		means := make([]float64, evalResample)
		for i := range means {
			for range diffs {
				means[i] += diffs[r.IntN(len(diffs))] / float64(len(diffs))
			}
		}
		slices.Sort(means)
		c.low, c.high = means[evalResample*25/1000], means[evalResample*975/1000-1]
		if slices.Min(diffs) == slices.Max(diffs) { // no rounding of a sum makes a difference out of none
			c.low, c.high = diffs[0], diffs[0]
		}
	}
	return c
}

// graded are the runs that count: not failed by the provider, and one line for each run (the first).
func graded(results []evalResult) (out []evalResult, void, open int) {
	seen, failed := map[string]bool{}, map[string]bool{}
	for _, r := range results {
		switch {
		case r.Infra != "":
			void++
			failed[r.key()] = true
		case !seen[r.key()]:
			seen[r.key()] = true
			out = append(out, r)
		}
	}
	for k := range failed {
		if !seen[k] {
			open++
		}
	}
	return out, void, open
}

func (c comparison) show(x float64) string {
	return fmt.Sprintf(c.metric.shown, c.metric.scale*x)
}

// words is what a comparison may be said to show.
func (c comparison) words() string {
	switch {
	case !c.interval:
		return fmt.Sprintf("只有 %d 题，不给区间，%s", len(c.a), noDifference)
	case !c.seen():
		return noDifference
	case c.low > 0:
		return "更高"
	}
	return "更低"
}

func evalReport(all []evalResult, unreadable int) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("# 单智能体与多智能体对比评测：结果\n")
	results, void, open := graded(all)
	var spent int64
	models, setups := map[string]bool{}, map[string]map[string]bool{}
	for _, r := range all {
		spent += r.tokens()
		models[r.Model] = true
		if setups[r.Arm] == nil {
			setups[r.Arm] = map[string]bool{}
		}
		setups[r.Arm][r.Setup] = true
	}
	line("- 有效运行 %d 次；因提供方或网络原因作废 %d 次，其中 %d 个还没有重跑成功。", len(results), void, open)
	line("- 累计 token（含作废的）：%d。", spent)
	if unreadable > 0 {
		line("- 有 %d 行读不出来，已经跳过。", unreadable)
	}
	if len(all) > 0 {
		names := make([]string, 0, len(models))
		for m := range models {
			names = append(names, m)
		}
		slices.Sort(names)
		line("- 模型：%s。", strings.Join(names, "、"))
	}
	for _, arm := range []string{armSingle, armText, armStructured} {
		if len(setups[arm]) > 1 || len(models) > 1 {
			line("- **注意：文件里混有不同模型、文档或说明的运行，下面的数字不能比较。**")
			break
		}
	}
	if len(results) == 0 {
		line("\n没有可以汇总的结果。")
		return b.String()
	}

	line("\n## 一、各类、各做法\n\n每次运行的平均值。token 是整棵树的：输入含命中缓存的部分，输出含推理的部分。\n")
	line("| 类 | 做法 | 次数 | 全对率 | 得分 | 输入 | 命中缓存 | 输出 | 推理 | token 合计 | 耗时（秒） | 主步数 | 子步数 | 委派率 | 子运行数 |")
	line("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	var arms []string
	for _, arm := range []string{armSingle, armText, armStructured} {
		if slices.ContainsFunc(results, func(r evalResult) bool { return r.Arm == arm }) {
			arms = append(arms, arm)
		}
	}
	classes := append(slices.Clone(doctasks.Classes), "")
	for _, class := range classes {
		for _, arm := range arms {
			var runs []evalResult
			for _, r := range results {
				if r.Arm == arm && (class == "" || r.Class == class) {
					runs = append(runs, r)
				}
			}
			if len(runs) == 0 {
				continue
			}
			avg := func(of func(evalResult) float64) float64 {
				xs := make([]float64, len(runs))
				for i, r := range runs {
					xs[i] = of(r)
				}
				return mean(xs)
			}
			line("| %s | %s | %d | %.1f%% | %.1f%% | %.0f | %.0f | %.0f | %.0f | %.0f | %.1f | %.1f | %.1f | %.0f%% | %.1f |", evalClassNames[class], arm, len(runs), 100*avg(metricRight.of), 100*avg(metricScore.of),
				avg(func(r evalResult) float64 { return float64(r.InputTokens) }), avg(func(r evalResult) float64 { return float64(r.CachedTokens) }),
				avg(func(r evalResult) float64 { return float64(r.OutputTokens) }), avg(func(r evalResult) float64 { return float64(r.ReasoningTokens) }),
				avg(metricTokens.of), avg(metricSeconds.of), avg(func(r evalResult) float64 { return float64(r.RootSteps) }), avg(func(r evalResult) float64 { return float64(r.ChildSteps) }),
				100*avg(func(r evalResult) float64 { return boolean(r.Children > 0) }), avg(func(r evalResult) float64 { return float64(r.Children) }))
		}
	}

	line("\n## 二、差值（按任务配对）\n\n每个任务先对各遍取平均，再相减。区间是按任务重抽样 %d 次的 95%% 区间；每类只有几个任务，区间偏窄，只看得出大的差别。全对率和得分的单位是百分点。", evalResample)
	pairs := 0
	for _, p := range [][2]string{{armText, armSingle}, {armStructured, armSingle}, {armStructured, armText}} {
		if len(compare(results, "", p[0], p[1], metricScore).a) == 0 {
			continue
		}
		pairs++
		line("\n### %s 减 %s\n", p[0], p[1])
		line("| 类 | 指标 | 任务数 | 平均差 | 中位数 | 范围 | 95%% 区间 | 结论 |")
		line("|---|---|---|---|---|---|---|---|")
		for _, class := range classes {
			for _, m := range evalMetrics {
				c := compare(results, class, p[0], p[1], m)
				if len(c.a) == 0 {
					continue
				}
				d := c.diffs()
				slices.Sort(d)
				interval := "—"
				if c.interval {
					interval = c.show(c.low) + " 至 " + c.show(c.high)
				}
				line("| %s | %s | %d | %s | %s | %s 至 %s | %s | %s |", evalClassNames[class], m.name, len(d), c.show(c.diff()), c.show((d[(len(d)-1)/2]+d[len(d)/2])/2), c.show(d[0]), c.show(d[len(d)-1]), interval, c.words())
			}
		}
	}
	if pairs == 0 {
		line("\n没有可以配对的任务：至少要有两种做法跑过同一个任务。")
	}

	line("\n## 三、按事先定好的标准\n")
	line("标准一：某一类推荐多智能体，要全对率至少高 10 个百分点，或者全对率不低而且耗时不超过单智能体的 70%%；并且 token 不超过 4 倍。否则推荐单智能体。所依据的差值区间跨过零的，写“%s”，不推荐多智能体。\n", noDifference)
	judged := false
	for _, arm := range []string{armText, armStructured} {
		for _, class := range doctasks.Classes {
			if v := teamVerdict(results, class, arm); v != "" {
				line("- %s", v)
				judged = true
			}
		}
	}
	if !judged {
		line("- 没有可以配对的任务，不作判断。")
	}
	line("\n标准二：把 structured 改成缺省，要总的得分更高，没有哪一类的得分低 5 个百分点以上，而且 token 不多出 25%% 以上。否则保持可选。\n")
	line("- %s", structuredVerdict(results))

	line("\n## 四、失败与没有按格式回答\n")
	type miss struct{ arm, what string }
	count := map[miss]int{}
	for _, r := range results {
		switch {
		case r.Failure != "":
			count[miss{r.Arm, "失败 " + r.Failure}]++
		case !r.Answered:
			count[miss{r.Arm, "没有可读的答案行"}]++
		}
	}
	keys := make([]miss, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b miss) int { return strings.Compare(a.arm+a.what, b.arm+b.what) })
	for _, k := range keys {
		line("- %s：%s，%d 次", k.arm, k.what, count[k])
	}
	if len(keys) == 0 {
		line("- 没有。")
	}
	b.WriteString(wrongAnswers(results))
	return b.String()
}

// wrongAnswers is the last section: every graded run that is not all right, with the answer it should have given and the one it gave. It is there to be read:
// a grader that does not know a way of writing a right answer shows here (the pilot had one).
func wrongAnswers(results []evalResult) string {
	var b strings.Builder
	b.WriteString("\n## 五、判错的回答\n\n")
	wrong := slices.DeleteFunc(slices.Clone(results), func(r evalResult) bool { return r.AllRight })
	if len(wrong) == 0 {
		fmt.Fprintf(&b, "有效运行 %d 次，全部全对。\n", len(results))
		return b.String()
	}
	fmt.Fprintf(&b, "有效运行 %d 次，其中 %d 次没有全对。\n", len(results), len(wrong))
	arms := []string{armSingle, armText, armStructured}
	slices.SortStableFunc(wrong, func(x, y evalResult) int {
		return cmp.Or(slices.Index(doctasks.Classes, x.Class)-slices.Index(doctasks.Classes, y.Class), strings.Compare(x.Task, y.Task), slices.Index(arms, x.Arm)-slices.Index(arms, y.Arm), x.Rep-y.Rep)
	})
	for _, r := range wrong {
		wrote := strings.Join(strings.Fields(r.Answer), " ") // one line, whatever the model put after it
		switch {
		case wrote == "" && r.Failure != "":
			wrote = "（没有答案行；失败 " + r.Failure + "）"
		case wrote == "":
			wrote = "（没有答案行）"
		case !r.Answered:
			wrote += "（读不出来）"
		}
		fmt.Fprintf(&b, "\n### %s，%s，第 %d 遍：%s\n\n    标准  %s\n    模型  %s\n    记录  %s\n", r.Task, r.Arm, r.Rep, strings.Join(r.Wrong, "、"), r.Right, wrote, r.Transcript)
	}
	return b.String()
}

// evalCeiling is said of a class in which both arms are right every time. It changes no verdict.
const evalCeiling = "两边都到顶，看不出质量差别，只能比时间和 token"

func atCeiling(right comparison) bool {
	return len(right.a) > 0 && min(slices.Min(right.a), slices.Min(right.b)) >= 1
}

// teamVerdict applies the first rule to a class; "" when there is nothing to compare.
func teamVerdict(results []evalResult, class, arm string) string {
	right, tokens, seconds := compare(results, class, arm, armSingle, metricRight), compare(results, class, arm, armSingle, metricTokens), compare(results, class, arm, armSingle, metricSeconds)
	if len(right.a) == 0 {
		return ""
	}
	const eps = 1e-9 // ten points are ten points, whatever the floats add up to
	better, faster := right.diff() >= 0.10-eps, right.diff() >= -eps && seconds.ratio() <= 0.70
	cheap := tokens.ratio() <= 4
	facts := fmt.Sprintf("全对率 %s 个百分点（%s），耗时是单智能体的 %.0f%%（%s），token 是 %.1f 倍", right.show(right.diff()), right.words(), 100*seconds.ratio(), seconds.words(), tokens.ratio())
	verdict := "推荐单智能体"
	switch {
	case cheap && (better && right.seen() || faster && seconds.seen()):
		verdict = "推荐 " + arm
	case cheap && (better || faster) && !right.interval:
		verdict = "推荐单智能体：平均值达到了标准，但是题数太少，" + noDifference
	case cheap && (better || faster):
		verdict = "推荐单智能体：平均值达到了标准，但是区间跨过零，" + noDifference
	case !cheap && (better || faster):
		verdict = "推荐单智能体：token 超过 4 倍"
	}
	if atCeiling(right) {
		facts += "。" + evalCeiling
	}
	return fmt.Sprintf("%s，%s：**%s**。%s。", evalClassNames[class], arm, verdict, facts)
}

// structuredVerdict applies the second rule.
func structuredVerdict(results []evalResult) string {
	score, tokens := compare(results, "", armStructured, armText, metricScore), compare(results, "", armStructured, armText, metricTokens)
	if len(score.a) == 0 {
		return "没有 multi-structured 与 multi-text 可以配对的结果，不作判断。"
	}
	facts := fmt.Sprintf("总得分 %s 个百分点（%s），token 是 multi-text 的 %.2f 倍", score.show(score.diff()), score.words(), tokens.ratio())
	var why, ceiling []string
	if score.diff() <= 0 {
		why = append(why, "总得分没有更高")
	} else if !score.seen() { // it holds zero, or there are too few tasks for one
		why = append(why, "得分的差值"+score.words())
	}
	for _, class := range doctasks.Classes {
		if atCeiling(compare(results, class, armStructured, armText, metricRight)) {
			ceiling = append(ceiling, evalClassNames[class])
		}
		if c := compare(results, class, armStructured, armText, metricScore); len(c.a) == 0 {
			why = append(why, evalClassNames[class]+"没有数据")
		} else if c.diff() <= -0.05+1e-9 {
			why = append(why, fmt.Sprintf("%s的得分低 %.1f 个百分点", evalClassNames[class], -100*c.diff()))
		}
	}
	if tokens.ratio() > 1.25 {
		why = append(why, "token 多出 25% 以上")
	}
	if len(ceiling) > 0 {
		facts += "。" + strings.Join(ceiling, "、") + evalCeiling
	}
	if len(why) == 0 {
		return "**把 structured 改成缺省**。" + facts + "。"
	}
	return "**保持可选，缺省不动**：" + strings.Join(why, "；") + "。" + facts + "。"
}

// evalLines makes the runs of an arm on the four tasks of a class: two repetitions each, right as told, with the tokens and seconds given.
func evalLines(class, arm string, right [4]float64, tokens int64, seconds float64) (out []evalResult) {
	for i, share := range right {
		for rep := 1; rep <= 2; rep++ {
			ok := float64(rep) <= 2*share
			out = append(out, evalResult{Task: fmt.Sprintf("%s%d", class, i+1), Class: class, Arm: arm, Rep: rep, Model: "m", Setup: arm, AllRight: ok, Score: max(boolean(ok), 0.5), Answered: true,
				InputTokens: tokens - 1000 + int64(10*i), OutputTokens: 1000, CachedTokens: 100, ReasoningTokens: 400, Seconds: seconds + float64(i), RootSteps: 3, Status: "COMPLETED"})
			if arm != armSingle {
				out[len(out)-1].Children, out[len(out)-1].ChildSteps = 2, 6
			}
		}
	}
	return out
}

func contains(t *testing.T, report string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(report, w) {
			t.Errorf("the report does not say %q:\n%s", w, report)
		}
	}
}

func verdictOf(t *testing.T, report, begin string) string {
	t.Helper()
	for _, l := range strings.Split(report, "\n") {
		if strings.HasPrefix(l, "- "+begin) {
			return l
		}
	}
	t.Errorf("no verdict begins with %q:\n%s", begin, report)
	return ""
}

// Each way the first rule can come out, on numbers made for it.
func TestTheReportAppliesTheRuleOfDelegation(t *testing.T) {
	all := [4]float64{1, 1, 1, 1}
	none := [4]float64{}
	results := slices.Concat(
		// P: every task goes from wrong to right, at twice the tokens
		evalLines("P", armSingle, none, 20000, 60), evalLines("P", armText, all, 40000, 55),
		// C: as right as before and slower
		evalLines("C", armSingle, all, 20000, 60), evalLines("C", armText, all, 50000, 90),
		// L: one task of four is better: twelve points on average, and nothing to see
		evalLines("L", armSingle, [4]float64{1, 1, 0.5, 1}, 5000, 10), evalLines("L", armText, all, 9000, 14),
		// X: as right, in half the time, but five times the tokens
		evalLines("X", armSingle, all, 20000, 60), evalLines("X", armText, all, 100000, 30))
	r := evalReport(results, 0)
	for begin, want := range map[string]string{"P 并行，multi-text": "**推荐 multi-text**。全对率 +100.0 个百分点（更高）", "C 连环，multi-text": "**推荐单智能体**。全对率 +0.0 个百分点（没看出差别）",
		"L 单查，multi-text": "**推荐单智能体：平均值达到了标准，但是区间跨过零，没看出差别**。全对率 +12.5 个百分点（没看出差别）", "X 核对，multi-text": "**推荐单智能体：token 超过 4 倍**"} {
		if got := verdictOf(t, r, begin); !strings.Contains(got, want) {
			t.Errorf("%s, want %s", got, want)
		}
	}
	contains(t, r, "有效运行 64 次", "| P 并行 | multi-text | 8 | 100.0% | 100.0% | 39015 | 100 | 1000 | 400 | 40015 | 56.5 | 3.0 | 6.0 | 100% | 2.0 |", "| L 单查 | 全对率 | 4 | +12.5 | +0.0 | +0.0 至 +50.0 | +0.0 至 +37.5 | 没看出差别 |",
		"### multi-text 减 single", "没有 multi-structured 与 multi-text 可以配对的结果")
	// where both are right every time the quality says nothing: C and X, and neither P nor L
	for class, want := range map[string]bool{"P 并行": false, "C 连环": true, "L 单查": false, "X 核对": true} {
		if got := verdictOf(t, r, class+"，multi-text"); strings.Contains(got, evalCeiling) != want {
			t.Errorf("%s, at the ceiling: %v", got, want)
		}
	}
	if r != evalReport(results, 0) {
		t.Error("the same results give two reports")
	}
	// the other way in: not less right, and at most seven tenths of the time
	fast := evalReport(slices.Concat(evalLines("X", armSingle, all, 20000, 60), evalLines("X", armText, all, 60000, 38)), 0)
	if got := verdictOf(t, fast, "X 核对"); !strings.Contains(got, "**推荐 multi-text**") {
		t.Error(got)
	}
	worse := evalReport(slices.Concat(evalLines("X", armSingle, all, 20000, 60), evalLines("X", armText, [4]float64{1, 1, 1, 0.5}, 60000, 30)), 0)
	if got := verdictOf(t, worse, "X 核对"); !strings.Contains(got, "**推荐单智能体**") {
		t.Error(got)
	}
}

func TestTheReportAppliesTheRuleOfTheDefault(t *testing.T) {
	half, all := [4]float64{0.5, 0.5, 0.5, 0.5}, [4]float64{1, 1, 1, 1}
	arm := func(name string, right [4]float64, tokens int64) (out []evalResult) {
		for _, class := range doctasks.Classes {
			out = append(out, evalLines(class, name, right, tokens, 50)...)
		}
		return out
	}
	contains(t, evalReport(append(arm(armText, half, 40000), arm(armStructured, all, 44000)...), 0), "**把 structured 改成缺省**。总得分 +25.0 个百分点（更高）", "### multi-structured 减 multi-text")
	contains(t, evalReport(append(arm(armText, half, 40000), arm(armStructured, all, 60000)...), 0), "**保持可选，缺省不动**：token 多出 25% 以上")
	contains(t, evalReport(append(arm(armText, half, 40000), arm(armStructured, half, 40000)...), 0), "**保持可选，缺省不动**：总得分没有更高")
	if r := evalReport(append(arm(armText, half, 40000), arm(armStructured, all, 44000)...), 0); strings.Contains(r, evalCeiling) {
		t.Error("one side alone is at the ceiling")
	}
	contains(t, evalReport(append(arm(armText, all, 40000), arm(armStructured, all, 44000)...), 0), "**保持可选，缺省不动**：总得分没有更高", "P 并行、C 连环、L 单查、X 核对"+evalCeiling)
	// better on the whole, and worse in one class
	mixed := append(arm(armText, half, 40000), arm(armStructured, all, 40000)...)
	for i := range mixed {
		if mixed[i].Arm == armStructured && mixed[i].Class == doctasks.ClassLookup {
			mixed[i].Score = 0.6
		}
	}
	contains(t, evalReport(mixed, 0), "L 单查的得分低 15.0 个百分点")
}

// With the three arms in one file each of the two that delegate is judged against the one that does not, on its own numbers, and the second rule compares the two.
func TestTheReportComparesThreeArms(t *testing.T) {
	all, none := [4]float64{1, 1, 1, 1}, [4]float64{}
	var results []evalResult
	for _, class := range doctasks.Classes {
		results = slices.Concat(results, evalLines(class, armSingle, none, 20000, 60), evalLines(class, armText, none, 40000, 90), evalLines(class, armStructured, all, 44000, 90))
	}
	r := evalReport(results, 0)
	contains(t, r, "### multi-text 减 single", "### multi-structured 减 single", "### multi-structured 减 multi-text", "**把 structured 改成缺省**。总得分 +50.0 个百分点（更高），token 是 multi-text 的 1.10 倍")
	for _, class := range doctasks.Classes {
		if got := verdictOf(t, r, evalClassNames[class]+"，multi-text"); !strings.Contains(got, "**推荐单智能体**。全对率 +0.0") || !strings.Contains(got, "token 是 2.0 倍") {
			t.Error(got)
		}
		if got := verdictOf(t, r, evalClassNames[class]+"，multi-structured"); !strings.Contains(got, "**推荐 multi-structured**。全对率 +100.0") || !strings.Contains(got, "token 是 2.2 倍") {
			t.Error(got)
		}
	}
	if n := strings.Count(r, "，multi-text：**"); n != 4 || strings.Count(r, "，multi-structured：**") != 4 {
		t.Errorf("%d verdicts on multi-text:\n%s", n, r)
	}
}

// The answers that were wrong are at the end, in the order of the tasks, the arms and the repetitions, as they were written.
func TestTheReportListsTheWrongAnswers(t *testing.T) {
	wrong := func(task, arm string, rep int, answer string) evalResult {
		return evalResult{Task: task, Class: task[:1], Arm: arm, Rep: rep, Model: "m", Setup: arm, Wrong: []string{"供应商", "合计"}, Answered: true, Answer: answer, Right: `答案：{"供应商":["甲"],"合计":1}`,
			Status: "COMPLETED", Transcript: "transcripts/" + task + ".json"}
	}
	fine := wrong("P1", armText, 1, "答案：{}")
	fine.AllRight, fine.Wrong = true, nil
	void := wrong("P2", armText, 1, "")
	void.Infra = "status_429"
	silent, failed := wrong("L1", armSingle, 1, ""), wrong("C2", armSingle, 1, "")
	silent.Answered, failed.Answered, failed.Failure = false, false, "RUN_TIMEOUT"
	r := evalReport([]evalResult{wrong("X1", armSingle, 1, "答案：a"), silent, wrong("P1", armStructured, 1, "答案：b"), wrong("P1", armSingle, 2, "答案：```json\n{\"合计\": 2}\n```"), void, failed, fine, wrong("P1", armSingle, 1, "答案：c")}, 0)
	_, r, ok := strings.Cut(r, "\n## 五、判错的回答\n")
	want := `
有效运行 7 次，其中 6 次没有全对。

### P1，single，第 1 遍：供应商、合计

    标准  答案：{"供应商":["甲"],"合计":1}
    模型  答案：c
    记录  transcripts/P1.json

### P1，single，第 2 遍：供应商、合计

    标准  答案：{"供应商":["甲"],"合计":1}
` + "    模型  答案：```json {\"合计\": 2} ```" + `
    记录  transcripts/P1.json

### P1，multi-structured，第 1 遍：供应商、合计
`
	if !ok || !strings.HasPrefix(r, want) {
		t.Errorf("%s\nwant\n%s", r, want)
	}
	contains(t, r, "### C2，single，第 1 遍：供应商、合计\n\n    标准  答案：{\"供应商\":[\"甲\"],\"合计\":1}\n    模型  （没有答案行；失败 RUN_TIMEOUT）\n", "    模型  （没有答案行）\n")
	if at := strings.Index(r, "### C2"); at < strings.Index(r, "### P1") || at > strings.Index(r, "### L1") || strings.Index(r, "### L1") > strings.Index(r, "### X1") || strings.Contains(r, "P2") {
		t.Errorf("the order: %s", r)
	}
	contains(t, evalReport([]evalResult{fine}, 0), "## 五、判错的回答\n\n有效运行 1 次，全部全对。\n")
}

// Files that say little: nothing at all, one arm, one task in each class (the pilot), runs that do not count, and lines of two setups.
func TestTheReportOfLittle(t *testing.T) {
	contains(t, evalReport(nil, 0), "有效运行 0 次", "没有可以汇总的结果")
	one := evalLines("P", armSingle, [4]float64{1, 1, 1, 0}, 20000, 60)
	contains(t, evalReport(one, 2), "有效运行 8 次", "有 2 行读不出来", "| P 并行 | single | 8 | 75.0% |", "没有可以配对的任务：至少要有两种做法", "- 没有可以配对的任务，不作判断。", "没有 multi-structured")
	pilot := append(evalLines("P", armSingle, [4]float64{}, 20000, 60)[:1], evalLines("P", armText, [4]float64{1}, 20000, 20)[:1]...)
	contains(t, evalReport(pilot, 0), "只有 1 题，不给区间，没看出差别", "推荐单智能体：平均值达到了标准，但是题数太少，没看出差别")

	void := one[0]
	void.Infra, void.AllRight, void.InputTokens = "status_429", false, 500
	again := void
	again.Task = "P9"
	failed := one[1]
	failed.Task, failed.Failure, failed.Answered = "P8", "RUN_TIMEOUT", false
	silent := one[1]
	silent.Task, silent.Answered = "P7", false
	contains(t, evalReport(append([]evalResult{void, again, failed, silent}, one...), 0), "有效运行 10 次；因提供方或网络原因作废 2 次，其中 1 个还没有重跑成功", "- single：失败 RUN_TIMEOUT，1 次", "- single：没有可读的答案行，1 次")
	other := one[0]
	other.Setup, other.Task = "another", "P5"
	contains(t, evalReport(append(one, other), 0), "不能比较")
}
