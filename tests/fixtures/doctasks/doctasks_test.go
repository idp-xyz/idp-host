package doctasks

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTheSameSeedGivesTheSameBytes(t *testing.T) {
	a, b := Generate(Seed), Generate(Seed)
	ja, _ := json.Marshal([]any{a.Docs, a.Tasks})
	jb, _ := json.Marshal([]any{b.Docs, b.Tasks})
	if string(ja) != string(jb) || a.Digest() != b.Digest() {
		t.Fatal("two generations of one seed differ")
	}
	if Generate(Seed+1).Digest() == a.Digest() {
		t.Error("another seed gives the same documents")
	}
}

// The shape the design asks for: some sixty documents of about 1,000 to 2,000 tokens (a Chinese character is a little less than one), four tasks of each
// class, which read as many documents as their class says.
func TestTheCorpusHasTheShapeOfTheDesign(t *testing.T) {
	c := Generate(Seed)
	if n := len(c.Docs); n < 55 || n > 70 {
		t.Errorf("%d documents", n)
	}
	seen, total := map[string]bool{}, 0
	for _, d := range c.Docs {
		n := utf8.RuneCountInString(d.Text)
		total += n
		if n < 1300 || n > 2300 {
			t.Errorf("%s: %d characters", d.Title, n)
		}
		if seen[d.ID] || seen[d.Title] {
			t.Errorf("%s %s is there twice", d.ID, d.Title)
		}
		seen[d.ID], seen[d.Title] = true, true
	}
	t.Logf("%d documents, %d characters on average", len(c.Docs), total/len(c.Docs))
	want := map[string][2]int{ClassParallel: {8, 12}, ClassChain: {5, 6}, ClassLookup: {1, 2}, ClassCheck: {9, 12}}
	count := map[string]int{}
	for _, task := range c.Tasks {
		count[task.Class]++
		if n := len(task.Sources); n < want[task.Class][0] || n > want[task.Class][1] {
			t.Errorf("%s has %d documents", task.ID, n)
		}
		if g := task.Grade(rightAnswer(task)); !g.AllRight {
			t.Errorf("%s: its own answer is graded %+v", task.ID, g)
		}
	}
	if !reflect.DeepEqual(count, map[string]int{"P": 4, "C": 4, "L": 4, "X": 4}) {
		t.Errorf("%v", count)
	}
}

// Two documents that say the same of a subject agree, except where the disagreement is what a task asks for, and there they do disagree. A fact is in the
// text of its document.
func TestDocumentsContradictEachOtherOnlyWherePlanted(t *testing.T) {
	for seed := range uint64(20) {
		c := Generate(Seed + seed)
		values := map[string]map[string]bool{}
		for _, d := range c.Docs {
			for _, f := range d.Facts {
				k := f.Subject + "/" + f.Attr
				if values[k] == nil {
					values[k] = map[string]bool{}
				}
				values[k][f.Value] = true
			}
		}
		for k, v := range values {
			if (len(v) > 1) != c.Planted[k] {
				t.Errorf("seed +%d, %s: values %v, planted %v", seed, k, v, c.Planted[k])
			}
		}
		if len(c.Planted) < 9 {
			t.Errorf("seed +%d: planted %v", seed, c.Planted)
		}
	}
	for _, d := range Generate(Seed).Docs {
		for _, f := range d.Facts {
			n, err := strconv.Atoi(f.Value)
			if !strings.Contains(d.Text, f.Value) && (err != nil || !strings.Contains(d.Text, thousands(n))) && !(f.Attr == "合格入库数量") {
				t.Errorf("%s does not say %+v", d.Title, f)
			}
		}
	}
}

// What a search shows is the title and the excerpt: an excerpt never holds a value of an answer, and a title does not hold one that is not a name the
// question is about.
func TestASearchDoesNotGiveAnAnswerAway(t *testing.T) {
	c := Generate(Seed)
	digits := regexp.MustCompile(`\d`)
	for _, d := range c.Docs {
		if digits.MatchString(d.Excerpt) || strings.Contains(d.Excerpt, "\n") {
			t.Errorf("%s: excerpt %q", d.Title, d.Excerpt)
		}
		for _, task := range c.Tasks {
			for _, f := range task.Answer {
				values, isList := f.Want.([]string)
				if !isList {
					values = []string{fmt.Sprint(f.Want)}
				}
				for _, v := range values {
					if _, isInt := f.Want.(int); !isInt && strings.Contains(d.Excerpt, v) {
						t.Errorf("%s: the excerpt of %s holds %s", task.ID, d.Title, v)
					}
					if _, isInt := f.Want.(int); !isInt && strings.Contains(d.Title, v) && !strings.Contains(task.Question, v) {
						t.Errorf("%s: the title %s holds %s", task.ID, d.Title, v)
					}
				}
			}
		}
	}
	for _, d := range c.Search("成本中心 负责人 预算", maxHits) {
		if text := d.Title + d.Excerpt; slices.ContainsFunc(append(slices.Clone(owners), approvers...), func(p string) bool { return strings.Contains(text, p) }) {
			t.Errorf("%s names a person", d.Title)
		}
	}
}

// Each document of a chain is found by what the one before it says, and by nothing earlier: the question does not have it, and the document does not hold the
// key of an earlier hop, which would let a search skip one.
func TestAChainCannotBeCutShort(t *testing.T) {
	c := Generate(Seed)
	ends := map[string]bool{}
	for _, task := range c.Tasks {
		if task.Class != ClassChain {
			continue
		}
		for i, h := range task.Chain {
			d, _ := c.Read(h.Doc)
			if h.Next != "" && (!strings.Contains(d.Text, h.Next) || strings.Contains(task.Question, h.Next)) {
				t.Errorf("%s hop %d (%s): the key %q is not in it, or already in the question", task.ID, i+1, d.Title, h.Next)
			}
			if i > 0 && !strings.Contains(d.Text, task.Chain[i-1].Next) {
				t.Errorf("%s hop %d (%s) does not hold the key %q that leads to it", task.ID, i+1, d.Title, task.Chain[i-1].Next)
			}
			for k := 0; k+1 < i; k++ {
				if strings.Contains(d.Text, task.Chain[k].Next) {
					t.Errorf("%s hop %d (%s) can be found by the key of hop %d", task.ID, i+1, d.Title, k+1)
				}
			}
		}
		ends[task.Chain[len(task.Chain)-1].Doc] = true
	}
	if len(ends) != 4 {
		t.Errorf("the chains end in %d documents", len(ends))
	}
}

// solver answers the tasks as an agent has to: from the question, with nothing but a search and a read.
type solver struct {
	t     *testing.T
	c     *Corpus
	reads []string
}

// find reads the first document a search returns whose title has all the words.
func (s *solver) find(query string, title ...string) string {
	s.t.Helper()
	for _, d := range s.c.Search(query, defaultHits) {
		if !slices.ContainsFunc(title, func(w string) bool { return !strings.Contains(d.Title, w) }) {
			full, _ := s.c.Read(d.ID)
			s.reads = append(s.reads, d.ID)
			return full.Text
		}
	}
	s.t.Fatalf("the search %q finds no document with %q in its title", query, title)
	return ""
}

// one is the only match of the expression in the text: a value that is there twice could be read wrongly.
func (s *solver) one(text, expr string) string {
	s.t.Helper()
	m := regexp.MustCompile(expr).FindAllStringSubmatch(text, -1)
	if len(m) != 1 {
		s.t.Fatalf("%d matches of %s in %.60q", len(m), expr, text)
	}
	return m[0][1]
}

func (s *solver) num(text, expr string) int {
	s.t.Helper()
	n, err := strconv.Atoi(strings.ReplaceAll(s.one(text, expr), ",", ""))
	if err != nil {
		s.t.Fatal(err)
	}
	return n
}

func listed(question, expr string) []string {
	return strings.Split(regexp.MustCompile(expr).FindStringSubmatch(question)[1], "、")
}

func (s *solver) contract(name string) string { return s.find(name+" 框架合同", name, "合同") }
func (s *solver) inspection(name string) string {
	return s.find(name+" 第三季度巡检报告", name, "巡检报告")
}
func (s *solver) report(name string) string { return s.find(name+" 9月月报", name, "月报") }

// The steps of a chain, each from the text of the document before.
func (s *solver) contractOfService(inspection string) string {
	return s.contract(s.one(inspection, `设备维保服务商为(\p{Han}+)，`))
}
func (s *solver) center(dept string) string {
	d := s.find(dept+" 职责说明", dept, "职责说明")
	code := s.one(d, `成本中心 (CC-\d+)`)
	return s.find("成本中心说明 "+code, code)
}
func (s *solver) revision(center string) string {
	no := s.one(center, `预算修订单号为 (YS-\d+-\d+)`)
	return s.find("预算修订单 "+no, no)
}

const (
	ownDept    = `归口管理部门为(\p{Han}+)，`
	reportDept = `责任部门为(\p{Han}+)，`
	owner      = `成本中心负责人：(\p{Han}+)。`
	approver   = `本单由(\p{Han}+)批准`
	orderNo    = `对应采购单：(CG-\d+-\d+)`
)

func (s *solver) solve(task Task) map[string]any {
	q := task.Question
	switch task.ID {
	case "P1":
		hit, sum := []string{}, 0
		for _, n := range listed(q, `框架合同：(.+?)。`) {
			if d := s.contract(n); s.num(d, `解约通知期为 (\d+) 天`) <= 30 {
				hit, sum = append(hit, n), sum+s.num(d, `固定违约金 (\d+) 万元`)
			}
		}
		return map[string]any{"供应商": hit, "固定违约金合计万元": sum}
	case "P2":
		hit, sum, best, most := []string{}, 0, "", -1
		for _, n := range listed(q, `巡检报告：(.+?)。`) {
			d := s.inspection(n)
			if open := s.num(d, `未关闭 (\d+) 项`); open > 0 {
				hit, sum = append(hit, n), sum+open
			}
			if u := s.num(d, `本季度库容利用率为 (\d+)%`); u > most {
				best, most = n, u
			}
		}
		return map[string]any{"有未关闭消防整改的仓库": hit, "未关闭消防整改合计": sum, "库容利用率最高的仓库": best}
	case "P3":
		hit, sum := []string{}, 0
		for _, n := range listed(q, `月报：(.+?)。`) {
			if d := s.report(n); s.num(d, `总体进度\D*落后\D*(\d+) 天`) > 10 {
				hit, sum = append(hit, n), sum+s.num(d, `下月用款计划 \| (\d+) 万元`)
			}
		}
		return map[string]any{"落后项目": hit, "下月用款计划合计万元": sum}
	case "P4":
		ceiling, night, staff, most, best := 0, 0, 0, -1, ""
		for _, n := range listed(q, `一、(.+?)这四家`) {
			ceiling += s.num(s.contract(n), `年度采购上限 \| (\d+) 万元`)
		}
		for _, n := range listed(q, `二、(.+?)这四个仓库`) {
			night += s.num(s.inspection(n), `夜间值班人数为 (\d+) 人`)
		}
		for _, n := range listed(q, `三、(.+?)这四个项目`) {
			k := s.num(s.report(n), `外协人员 \| (\d+) 人`)
			staff += k
			if k > most {
				most, best = k, n
			}
		}
		return map[string]any{"年度采购上限合计万元": ceiling, "夜间值班人数合计": night, "外协人员合计": staff, "外协人员最多的项目": best}
	case "C1":
		name := s.one(q, `^(\p{Han}+项目)的责任部门`)
		rev := s.revision(s.center(s.one(s.report(name), reportDept)))
		who := s.one(rev, approver)
		return map[string]any{"批准人": who, "单笔审批限额万元": s.num(s.find("审批授权书 "+who, "授权书"), `单笔审批限额为 (\d+) 万元`)}
	case "C2":
		c := s.center(s.one(s.contractOfService(s.inspection(s.one(q, `^(\p{Han}+仓)的`))), ownDept))
		return map[string]any{"成本中心负责人": s.one(c, owner), "修订后预算万元": s.num(s.revision(c), `修订后预算 \| (\d+) 万元`)}
	case "C3":
		no := s.one(q, `(FP-\d+-\d+)`)
		po := s.one(s.find("发票 "+no, no), orderNo)
		name := s.one(s.find("采购单 "+po, "采购单 "+po), `需求项目：(\p{Han}+)。`)
		rev := s.revision(s.center(s.one(s.report(name), reportDept)))
		return map[string]any{"批准人": s.one(rev, approver), "追加金额万元": s.num(rev, `本次追加 \| (\d+) 万元`)}
	case "C4":
		no := s.one(q, `(RK-\d+-\d+)`)
		place := s.one(s.find("入库单 "+no, no), `收货仓库：(\p{Han}+)。`)
		c := s.center(s.one(s.contractOfService(s.inspection(place)), ownDept))
		return map[string]any{"成本中心负责人": s.one(c, owner), "年初核定预算万元": s.num(c, `年初核定预算 \| (\d+) 万元`)}
	case "L1":
		return map[string]any{"住宿上限元": s.num(s.find("差旅 住宿标准 上限", "差旅"), `二类城市 \| \d+ \| (\d+) \|`)}
	case "L2":
		d := s.find("固定资产 报废 笔记本电脑 更换", "固定资产管理办法")
		return map[string]any{"最低使用年限": s.num(d, `笔记本电脑使用满 (\d+) 年`), "资产委员会审批的原值元": s.num(d, `单件原值达到 ([\d,]+) 元`)}
	case "L3":
		d := s.find("远程接入账号 停用 口令", "信息安全")
		return map[string]any{"停用天数": s.num(d, `连续 (\d+) 天没有使用`), "口令最短位数": s.num(d, `登录口令不少于 (\d+) 位`)}
	case "L4":
		return map[string]any{"预约提前小时数": s.num(s.find("访客 预约 园区", "访客"), `到访前 (\d+) 小时`), "访客网络有效小时数": s.num(s.find("访客无线网络 账号 失效", "信息安全"), `开通后 (\d+) 小时失效`)}
	case "X1":
		bad, qty, over := []string{}, 0, 0
		for _, no := range listed(q, `核对：(.+?)。`) {
			row := `件 \| \d+ 元 \| ([\d,]+) 元`
			inv := s.find("发票 "+no, no)
			po := s.one(inv, orderNo)
			ord := s.find("采购单 "+po, "采购单 "+po)
			more := s.num(inv, row) - s.num(ord, row)
			differs := s.num(inv, `\| (\d+) 件`) != s.num(ord, `\| (\d+) 件`)
			if differs {
				qty++
			}
			if differs || more != 0 {
				bad = append(bad, no)
			}
			over += more
		}
		return map[string]any{"不一致发票": bad, "数量不一致张数": qty, "多开金额合计元": over}
	case "X2":
		bad, missing := []string{}, 0
		for _, no := range listed(q, `核对：(.+?)。`) {
			in := s.find("入库单 "+no, no)
			po := s.one(in, orderNo)
			if d := s.num(s.find("采购单 "+po, "采购单 "+po), `\| (\d+) 件`) - s.num(in, `\d+ 件 \| \d+ 件 \| (\d+) 件`); d > 0 {
				bad, missing = append(bad, no), missing+d
			}
		}
		return map[string]any{"短少入库单": bad, "短少数量合计": missing}
	case "X3":
		reg := s.find("仓储设备 固定资产台账", "台账")
		bad, a, b := []string{}, 0, 0
		for _, n := range listed(q, `叉车台数：(.+?)。`) {
			seen, listed := s.num(s.inspection(n), `叉车 \| (\d+) 台`), s.num(reg, n+` \| (\d+) 台`)
			a, b = a+seen, b+listed
			if seen != listed {
				bad = append(bad, n)
			}
		}
		return map[string]any{"不一致仓库": bad, "巡检实点合计": a, "台账登记合计": b}
	case "X4":
		funds := s.find("项目资金执行通报", "通报")
		bad, worst, gap := []string{}, "", 0
		for _, n := range listed(q, `累计支出：(.+?)。`) {
			d := s.num(s.report(n), `累计支出 \| (\d+) 万元`) - s.num(funds, n+` \| \d+ 万元 \| (\d+) 万元`)
			if d = max(d, -d); d > 0 {
				bad = append(bad, n)
			}
			if d > gap {
				worst, gap = n, d
			}
		}
		return map[string]any{"不一致项目": bad, "相差最大的项目": worst, "最大差额万元": gap}
	}
	s.t.Fatalf("no solution for %s", task.ID)
	return nil
}

// Every task can be solved from the documents, whatever the seed drew: the solver reads exactly the sources, and a chain in the order of its hops.
func TestEveryTaskIsSolvedWithSearchAndRead(t *testing.T) {
	for seed := range uint64(20) {
		c := Generate(Seed + seed)
		for _, task := range c.Tasks {
			s := &solver{t: t, c: c}
			b, _ := json.Marshal(s.solve(task))
			if g := task.Grade("先说明。\n" + AnswerMark + string(b)); !g.AllRight {
				t.Errorf("seed +%d %s: %s, wrong %v, want %+v", seed, task.ID, b, g.Wrong, task.Answer)
			}
			if task.Class == ClassChain {
				if !slices.Equal(s.reads, task.Sources) {
					t.Errorf("seed +%d %s: read %v, the chain is %v", seed, task.ID, s.reads, task.Sources)
				}
				continue
			}
			slices.Sort(s.reads)
			want := slices.Sorted(slices.Values(task.Sources))
			if !slices.Equal(slices.Compact(s.reads), want) {
				t.Errorf("seed +%d %s: read %v, the sources are %v", seed, task.ID, s.reads, want)
			}
		}
	}
}

func TestTheToolsAnswerAndRefuse(t *testing.T) {
	c := Generate(Seed)
	tools := c.Tools()
	for _, tool := range tools {
		if tool.Annotations["readOnlyHint"] != true || tool.Annotations["idempotentHint"] != true || !json.Valid([]byte(tool.InputSchema)) {
			t.Errorf("%+v", tool)
		}
	}
	search, read := tools[0].Handle, tools[1].Handle
	out, bad := search(map[string]any{"query": "望舒仓 巡检报告", "limit": 3.0})
	if lines := strings.Split(strings.TrimSpace(out), "\n"); bad || len(lines) != 3 || !strings.Contains(lines[0], "望舒仓2026年第三季度巡检报告") {
		t.Errorf("%v %s", bad, out)
	}
	if out, bad := read(map[string]any{"id": out[:7]}); bad || !strings.HasPrefix(out, "# 望舒仓") {
		t.Errorf("%v %.80s", bad, out)
	}
	if out, bad := search(map[string]any{"query": "预算 管理 说明", "limit": 500.0}); bad || strings.Count(out, "\n") != maxHits {
		t.Errorf("%v %s", bad, out)
	}
	if _, bad := search(map[string]any{"query": " "}); !bad {
		t.Error("an empty query is answered")
	}
	if _, bad := read(map[string]any{"id": "doc-999"}); !bad {
		t.Error("a document that is not there is read")
	}
	if out, bad := search(map[string]any{"query": "zzz"}); bad || !strings.Contains(out, "没有找到") {
		t.Errorf("%v %s", bad, out)
	}
}

// rightAnswer is the answer line of a task as it should be.
func rightAnswer(task Task) string {
	m := map[string]any{}
	for _, f := range task.Answer {
		m[f.Name] = f.Want
	}
	b, _ := json.Marshal(m)
	return AnswerMark + string(b)
}

func TestTheGrader(t *testing.T) {
	task := Task{Answer: []Field{{"供应商", []string{"沅棠紧固件", "桁秋轴承"}}, {"合计元", 128400}, {"批准人", "闻砚秋"}}}
	for _, c := range []struct {
		what, answer string
		read         bool
		score        float64
	}{
		{"as asked", `查过了。` + "\n" + `答案：{"供应商":["沅棠紧固件","桁秋轴承"],"合计元":128400,"批准人":"闻砚秋"}`, true, 1},
		{"another order, a name twice", `答案：{"批准人":"闻砚秋","合计元":128400,"供应商":["桁秋轴承","沅棠紧固件","桁秋轴承"]}`, true, 1},
		{"full-width marks and digits", `答案:｛“供应商”：［“沅棠紧固件”，“桁秋轴承”］，“合计元”：１２８４００，“批准人”：“闻砚秋”｝`, true, 1},
		{"a fence, on several lines", "答案：\n```json\n{\n \"供应商\": [\"沅棠紧固件\", \"桁秋轴承\"],\n \"合计元\": 128400,\n \"批准人\": \"闻砚秋\"\n}\n```\n", true, 1},
		{"bold, thousands, unit, legal form, remark", `**答案**：{"供应商":["沅棠紧固件有限公司"," 桁秋轴承 "],"合计元":"128,400 元","批准人":"闻砚秋（集团）"}`, true, 1},
		{"a bare number with thousands", `答案：{"供应商":["沅棠紧固件","桁秋轴承"],"合计元":128,400,"批准人":"闻砚秋"}`, true, 1},
		{"a list as one text", `答案：{"供应商":"沅棠紧固件、桁秋轴承","合计元":128400.0,"批准人":"闻砚秋"}`, true, 1},
		{"the last answer line counts", "答案：{\"供应商\":[],\"合计元\":0,\"批准人\":\"\"}\n更正。\n答案：{\"供应商\":[\"沅棠紧固件\",\"桁秋轴承\"],\"合计元\":128400,\"批准人\":\"闻砚秋\"}", true, 1},
		{"everything listed", `答案：{"供应商":["沅棠紧固件","砾禾电缆","霖柘涂料","翎渡周转箱","桁秋轴承","绛屿包装"],"合计元":128400,"批准人":"闻砚秋"}`, true, 2. / 3},
		{"one name missing", `答案：{"供应商":["沅棠紧固件"],"合计元":128400,"批准人":"闻砚秋"}`, true, 2. / 3},
		{"a number near by, and in another unit", `答案：{"供应商":["沅棠紧固件","桁秋轴承"],"合计元":128401,"批准人":"闻砚秋"}`, true, 2. / 3},
		{"two numbers in one text", `答案：{"供应商":["沅棠紧固件","桁秋轴承"],"合计元":"128400 或 130000","批准人":"闻砚秋"}`, true, 2. / 3},
		{"two people in one text", `答案：{"供应商":["沅棠紧固件","桁秋轴承"],"合计元":128400,"批准人":"闻砚秋、祝听澜"}`, true, 2. / 3},
		{"a field is missing", `答案：{"供应商":["沅棠紧固件","桁秋轴承"],"合计元":128400}`, true, 2. / 3},
		{"wrong kinds", `答案：{"供应商":3,"合计元":["128400"],"批准人":null}`, true, 0},
		{"no answer line", `供应商是沅棠紧固件和桁秋轴承，合计 128400 元，批准人闻砚秋。`, false, 0},
		{"not JSON", `答案：沅棠紧固件、桁秋轴承，128400，闻砚秋`, false, 0},
		{"cut off", `答案：{"供应商":["沅棠紧固件","桁秋`, false, 0},
		{"nothing", ``, false, 0},
	} {
		g := task.Grade(c.answer)
		if g.Read != c.read || g.Score != c.score || g.AllRight != (c.score == 1) {
			t.Errorf("%s: %+v, want read %v and %.2f", c.what, g, c.read, c.score)
		}
	}
}

// A model copies what it was shown: the title of a document in place of the name or the number it is about. The first two lines are what gpt-5.5 answered to
// X1 in the pilot, one in each arm; both were right.
func TestTheGraderKnowsANameInATitle(t *testing.T) {
	c := Generate(Seed)
	const rest = `,"数量不一致张数":2,"多开金额合计元":3030}`
	for _, x := range []struct {
		what, task, answer string
		wrong              string // the field that is not right, "" when all are
	}{
		{"pilot, single", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5544","发票登记单 FP-2026-5779","发票登记单 FP-2026-5333"],"数量不一致张数":2,"多开金额合计元":3030}`, ""},
		{"pilot, multi-text", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5544","发票登记单 FP-2026-5779","发票登记单 FP-2026-5333"],"数量不一致张数":2,"多开金额合计元":3030}`, ""},
		{"bare numbers", "X1", `答案：{"不一致发票":["FP-2026-5333","FP-2026-5544","FP-2026-5779"]` + rest, ""},
		{"book marks, a document's id, small letters, the hyphens of a typesetter", "X1", `答案：{"不一致发票":["《发票登记单 FP-2026-5544》","doc-004 fp-2026-5779","FP\u20112026\u20115333"]` + rest, ""},
		{"one text", "X1", `答案：{"不一致发票":"发票登记单 FP-2026-5544、发票登记单 FP-2026-5779、发票登记单 FP-2026-5333"` + rest, ""},
		{"one too many", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5544","发票登记单 FP-2026-5779","发票登记单 FP-2026-5333","发票登记单 FP-2026-5786"]` + rest, "不一致发票"},
		{"one too few", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5544","发票登记单 FP-2026-5779"]` + rest, "不一致发票"},
		{"all six", "X1", `答案：{"不一致发票":["FP-2026-5544","FP-2026-5779","FP-2026-5786","FP-2026-5525","FP-2026-5330","FP-2026-5333"]` + rest, "不一致发票"},
		{"two numbers in one item", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5544、FP-2026-5786","FP-2026-5779","FP-2026-5333"]` + rest, "不一致发票"},
		{"two numbers, the second cut short", "X1", `答案：{"不一致发票":["FP-2026-5544/5786","FP-2026-5779","FP-2026-5333"]` + rest, "不一致发票"},
		{"two numbers in words, the second cut short", "X1", `答案：{"不一致发票":["FP-2026-5544和5786","FP-2026-5779","FP-2026-5333"]` + rest, "不一致发票"},
		{"the order's number beside the invoice's", "X1", `答案：{"不一致发票":["FP-2026-5544 CG-2026-1411","FP-2026-5779","FP-2026-5333"]` + rest, "不一致发票"},
		{"one digit off", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5545","发票登记单 FP-2026-5779","发票登记单 FP-2026-5333"]` + rest, "不一致发票"},
		{"one digit more", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-55441","发票登记单 FP-2026-5779","发票登记单 FP-2026-5333"]` + rest, "不一致发票"},
		{"an item without a number", "X1", `答案：{"不一致发票":["发票登记单 FP-2026-5544","发票登记单 FP-2026-5779","发票登记单 FP-2026-5333","发票登记单"]` + rest, "不一致发票"},
		{"numbers without what kind they are", "X1", `答案：{"不一致发票":["5544","5779","5333"]` + rest, "不一致发票"},

		{"contracts", "P1", `答案：{"供应商":["霖柘涂料供货与服务框架合同（HT-2026-031）","《桁秋轴承供货与服务框架合同》","绛屿包装有限公司"],"固定违约金合计万元":53}`, ""},
		{"quotation marks inside a text", "P1", `答案：{"供应商":["“霖柘涂料”","桁秋轴承","绛屿包装 框架合同"],"固定违约金合计万元":53}`, ""},
		{"two suppliers in one item", "P1", `答案：{"供应商":["霖柘涂料（砾禾电缆）","桁秋轴承","绛屿包装"],"固定违约金合计万元":53}`, "供应商"},
		{"half a name", "P1", `答案：{"供应商":["霖柘","桁秋轴承","绛屿包装"],"固定违约金合计万元":53}`, "供应商"},
		{"inspections, in a list and alone", "P2", `答案：{"有未关闭消防整改的仓库":["望舒仓2026年第三季度巡检报告","松烟仓 2026 年第三季度巡检报告","《拾光仓2026年第三季度巡检报告》","临皋仓（5 项）"],"未关闭消防整改合计":11,"库容利用率最高的仓库":"拾光仓2026年第三季度巡检报告"}`, ""},
		{"two warehouses for the one", "P2", `答案：{"有未关闭消防整改的仓库":["望舒仓","松烟仓","拾光仓","临皋仓"],"未关闭消防整改合计":11,"库容利用率最高的仓库":"拾光仓或望舒仓"}`, "库容利用率最高的仓库"},
		{"a name turned round", "P2", `答案：{"有未关闭消防整改的仓库":["望舒仓","松烟仓","拾光仓","临皋仓"],"未关闭消防整改合计":11,"库容利用率最高的仓库":"除拾光仓以外"}`, "库容利用率最高的仓库"},
		{"reports", "X4", `答案：{"不一致项目":["星槎项目2026年9月月报","玄圃项目 2026 年 9 月月报","《扶摇项目2026年9月月报》"],"相差最大的项目":"《玄圃项目2026年9月月报》","最大差额万元":23}`, ""},
		{"another project's report", "X4", `答案：{"不一致项目":["星槎项目","玄圃项目","扶摇项目"],"相差最大的项目":"扶摇项目2026年9月月报","最大差额万元":23}`, "相差最大的项目"},
		{"two people", "C1", `答案：{"批准人":"闻砚秋（经办人简亦舟）","单笔审批限额万元":70}`, "批准人"},
	} {
		task, _ := c.Task(x.task)
		g := task.Grade("依据见文档。\n" + x.answer)
		var want []string
		if x.wrong != "" {
			want = []string{x.wrong}
		}
		if !g.Read || !slices.Equal(g.Wrong, want) {
			t.Errorf("%s: %+v, want wrong %v", x.what, g, want)
		}
	}
	// a name that is a part of another one is not taken for it, nor for a second name
	names := []string{"望舒仓", "新望舒仓"}
	for item, want := range map[string]string{"新望舒仓巡检报告": "新望舒仓", "望舒仓巡检报告": "望舒仓", "望舒仓、新望舒仓": "", "旧望舒仓": "", "望舒仓二号": "", "巡检报告": ""} {
		if got, ok := only(item, names); got != want || ok != (want != "") {
			t.Errorf("%s: %q %v, want %q", item, got, ok, want)
		}
	}
	for _, names := range kinds {
		for i, a := range names {
			for k, b := range names {
				if i != k && strings.Contains(a, b) {
					t.Errorf("%s is a part of %s", b, a)
				}
			}
		}
	}
}

// An answer that names everything the question names gets nothing for its list, in every task that asks for one.
func TestListingEverythingIsNotAnAnswer(t *testing.T) {
	c := Generate(Seed)
	all := slices.Concat(supplierNames, warehouses, projects)
	n := 0
	for _, task := range c.Tasks {
		m := map[string]any{}
		for _, f := range task.Answer {
			m[f.Name] = f.Want
			if _, ok := f.Want.([]string); ok {
				names := all
				if no := regexp.MustCompile(`(?:FP|RK)-\d+-\d+`).FindAllString(task.Question, -1); no != nil {
					names = no
				} else {
					names = slices.DeleteFunc(slices.Clone(all), func(s string) bool { return !strings.Contains(task.Question, s) })
				}
				m[f.Name] = names
				n++
			}
		}
		b, _ := json.Marshal(m)
		_, list := task.Answer[0].Want.([]string) // a list is the first field of every task that has one
		if g := task.Grade(AnswerMark + string(b)); g.AllRight == list || list && !slices.Equal(g.Wrong, []string{task.Answer[0].Name}) {
			t.Errorf("%s: %+v", task.ID, g)
		}
	}
	if n != 7 {
		t.Errorf("%d lists", n)
	}
}
