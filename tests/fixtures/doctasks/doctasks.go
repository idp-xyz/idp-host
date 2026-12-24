// Package doctasks is the material of the delegation evaluation (TestDelegationEval, the platform's delegation-eval-design.md): some sixty Chinese
// business documents of an invented company, made from a seed, sixteen questions about them, two read-only tools to search and read them, and the grader.
// Every name and number is made up. The right answers are computed from the data the documents are written from; none is typed by hand.
package doctasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
)

// Seed is the seed of the evaluation. Results of different seeds are results of different questions.
const Seed = 20261224

// The classes of tasks.
const (
	ClassParallel = "P" // many documents that have nothing to do with each other, a few values of each
	ClassChain    = "C" // each document names what to look for next
	ClassLookup   = "L" // one or two documents
	ClassCheck    = "X" // two sets of documents, compared
)

// Classes are the classes in the order of the report.
var Classes = []string{ClassParallel, ClassChain, ClassLookup, ClassCheck}

// Fact is a value a document states. Two documents that state the same attribute of the same subject agree, unless the disagreement was planted.
type Fact struct{ Subject, Attr, Value string }

// Doc is one document. Excerpt is the line a search shows with the title: it says what kind of document it is, and never a value.
type Doc struct {
	ID, Title, Excerpt, Text string
	Facts                    []Fact
}

// Field is one part of an answer: Want is an int, a string or a []string (whose order means nothing).
type Field struct {
	Name string
	Want any
}

// Hop is one step of a chain: the document, and what it says that the next one is found by ("" at the end).
type Hop struct{ Doc, Next string }

// Task is one question. Sources are the documents the answer comes from; Chain is set for the tasks of ClassChain.
type Task struct {
	ID, Class, Question string
	Answer              []Field
	Sources             []string
	Chain               []Hop
}

// Corpus is the documents and the tasks of one seed. Planted are the facts ("subject/attribute") on which two documents disagree on purpose.
type Corpus struct {
	Docs    []Doc
	Tasks   []Task
	Planted map[string]bool

	index *index
}

// Task returns the task of the id.
func (c *Corpus) Task(id string) (*Task, bool) {
	i := slices.IndexFunc(c.Tasks, func(t Task) bool { return t.ID == id })
	if i < 0 {
		return nil, false
	}
	return &c.Tasks[i], true
}

// Digest identifies the documents, the questions and the answers.
func (c *Corpus) Digest() string {
	b, _ := json.Marshal([]any{c.Docs, c.Tasks})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// The invented company.
var (
	supplierNames = []string{"沅棠紧固件", "砾禾电缆", "霖柘涂料", "翎渡周转箱", "桁秋轴承", "绛屿包装", "稔槐仪表", "檀朔滤材"}
	supplierGoods = []string{"不锈钢紧固件", "控制电缆", "水性防护涂料", "可折叠周转箱", "深沟球轴承", "缓冲包装材料", "数字压力表", "空气过滤材料"}
	warehouses    = []string{"望舒仓", "鹤汀仓", "松烟仓", "听雨仓", "拾光仓", "临皋仓", "青砾仓", "东篱仓"}
	projects      = []string{"星槎项目", "青鸾项目", "玄圃项目", "扶摇项目", "采薇项目", "鹿鸣项目", "九皋项目", "若木项目"}
	departments   = []string{"智能装备部", "供应链运营部", "数字平台部", "设施保障部"}
	approvers     = []string{"闻砚秋", "祝听澜", "宗予白", "虞照晚"}
	owners        = []string{"蔺知微", "谈疏桐", "庾清和", "晏南乔"}
	clerks        = []string{"简亦舟", "荀若川", "阮青禾", "裴望野", "桑晚柠", "褚云岫"}
)

type supplier struct {
	name, goods, contract           string
	dept, notice, penalty, ceiling  int
	delivery, warranty, credit, fee int
}

type warehouse struct {
	name                                  string
	open, usage, forklifts, listed, night int
	service                               int // the supplier that maintains its equipment
}

type project struct {
	name                             string
	dept, lag, plan, spent, booked   int
	staff, risks, milestones, budget int
}

type center struct {
	code, revision       string
	budget, added, limit int
}

type order struct {
	no, invoice, receipt          string
	supplier, project, warehouse  int
	qty, price                    int
	billedQty, billedPrice        int
	arrived, rejected, acceptedIn int
}

type gen struct {
	r          *rand.Rand
	suppliers  []supplier
	warehouses []warehouse
	projects   []project
	centers    []center // by department; the approver of the revision and the owner have the same index
	orders     []order
	policy     policy
	docs       []Doc
	ids        map[string]string // the documents' ids by what they are about
	planted    map[string]bool
}

type policy struct {
	hotel                                  [3][4]int // by class of city and grade
	laptopYears, scrapValue                int
	idleDays, passwordLength, guestWifi    int
	visitHours, parking, contractorBriefed int
}

// shuffled returns the values in an order of the generator's.
func shuffled[T any](g *gen, in ...T) []T {
	out := slices.Clone(in)
	g.r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// between is a number of [lo, hi].
func (g *gen) between(lo, hi int) int { return lo + g.r.IntN(hi-lo+1) }

// distinct are n different numbers of [lo, hi].
func (g *gen) distinct(n, lo, hi int) []int {
	out := g.r.Perm(hi - lo + 1)[:n]
	for i := range out {
		out[i] += lo
	}
	return out
}

// Generate makes the documents and the tasks of a seed: the same seed gives the same bytes.
func Generate(seed uint64) *Corpus {
	g := &gen{r: rand.New(rand.NewPCG(seed, 0x646f63746173)), ids: map[string]string{}, planted: map[string]bool{}}
	g.world()
	g.write()
	// ids say nothing of what a document is
	for i, k := range g.r.Perm(len(g.docs)) {
		g.docs[i].ID = fmt.Sprintf("doc-%03d", k+1)
	}
	for _, d := range g.docs {
		g.ids[d.Title] = d.ID
	}
	c := &Corpus{Docs: g.docs, Planted: g.planted}
	c.Tasks = g.tasks()
	slices.SortFunc(c.Docs, func(a, b Doc) int { return strings.Compare(a.ID, b.ID) })
	c.index = newIndex(c.Docs)
	return c
}

// world draws the data. Where a task needs a certain shape (a few that qualify, one on the limit, a single largest) the values are dealt from a fixed hand.
func (g *gen) world() {
	depts := shuffled(g, 0, 0, 1, 1, 2, 2, 3, 3)
	notice := shuffled(g, 15, 20, 30, 45, 45, 60, 60, 90)
	numbers := g.distinct(8, 11, 98)
	for i, name := range supplierNames {
		g.suppliers = append(g.suppliers, supplier{name: name, goods: supplierGoods[i], contract: fmt.Sprintf("HT-2026-%03d", numbers[i]), dept: depts[i], notice: notice[i],
			penalty: g.between(8, 48), ceiling: 10 * g.between(16, 72), delivery: g.between(5, 14), warranty: 6 * g.between(2, 6), credit: 15 * g.between(3, 6), fee: g.between(2, 9)})
	}
	open, usage, night, service := shuffled(g, 0, 0, 0, 0, 1, 2, 3, 5), g.distinct(8, 58, 93), g.distinct(8, 3, 14), g.r.Perm(8)
	wrong := shuffled(g, 1, -2, 2, 0, 0, 0, 0, 0)
	for i, name := range warehouses {
		n := g.between(6, 19)
		g.warehouses = append(g.warehouses, warehouse{name: name, open: open[i], usage: usage[i], night: night[i], service: service[i], forklifts: n, listed: n + wrong[i]})
		if wrong[i] != 0 {
			g.planted[name+"/叉车"] = true
		}
	}
	depts, lag, staff := shuffled(g, 0, 0, 1, 1, 2, 2, 3, 3), shuffled(g, 0, 3, 5, 8, 10, 12, 16, 23), g.distinct(8, 4, 31)
	wrong = shuffled(g, 9, -14, 23, 0, 0, 0, 0, 0)
	for i, name := range projects {
		n := g.between(180, 760)
		g.projects = append(g.projects, project{name: name, dept: depts[i], lag: lag[i], plan: g.between(21, 96), staff: staff[i], spent: n, booked: n + wrong[i],
			risks: g.between(2, 7), milestones: g.between(5, 11), budget: n + g.between(120, 420)})
		if wrong[i] != 0 {
			g.planted[name+"/累计支出"] = true
		}
	}
	codes, revisions, limits, added := g.distinct(4, 4102, 4896), g.distinct(4, 21, 89), g.distinct(4, 6, 30), g.distinct(4, 31, 140)
	for i := range departments {
		g.centers = append(g.centers, center{code: fmt.Sprintf("CC-%d", codes[i]), revision: fmt.Sprintf("YS-2026-%03d", revisions[i]), budget: 10 * g.between(61, 240), added: added[i], limit: 10 * limits[i]})
	}
	g.deal()
	p := &g.policy
	base := 10 * g.between(26, 33)
	for city := range p.hotel {
		for grade := range p.hotel[city] {
			p.hotel[city][grade] = base + 60*(2-city) + 90*grade + 10*g.between(0, 4)
		}
	}
	p.laptopYears, p.scrapValue = g.between(4, 6), 1000*g.between(12, 48)
	p.idleDays, p.passwordLength, p.guestWifi = g.between(35, 85), g.between(13, 17), g.between(9, 23)
	p.visitHours, p.parking, p.contractorBriefed = g.between(25, 47), 5*g.between(2, 6), g.between(3, 9)
}

// deal makes six orders with their invoices and receipts. The first four reach a different department each, by the project the goods are for and by the
// company that maintains the warehouse they arrive in, so that the chains that start from them end in different places.
func (g *gen) deal() {
	byDept := func(n int, dept func(int) int) []int {
		var first, rest []int
		for d := range departments {
			for _, i := range g.r.Perm(n) {
				if dept(i) != d {
					continue
				}
				if len(first) == d {
					first = append(first, i)
				} else {
					rest = append(rest, i)
				}
			}
		}
		return append(first, rest...)
	}
	projects := byDept(8, func(i int) int { return g.projects[i].dept })
	places := byDept(8, func(i int) int { return g.suppliers[g.warehouses[i].service].dept })
	from := g.r.Perm(8)
	nos, invoices, receipts := g.distinct(6, 1101, 1988), g.distinct(6, 5203, 5987), g.distinct(6, 7012, 7893)
	billing, receiving := g.r.Perm(6), g.r.Perm(6)
	for i := range 6 {
		o := order{no: fmt.Sprintf("CG-2026-%d", nos[i]), invoice: fmt.Sprintf("FP-2026-%d", invoices[i]), receipt: fmt.Sprintf("RK-2026-%d", receipts[i]),
			supplier: from[i], project: projects[i], warehouse: places[i], qty: 20 * g.between(9, 46), price: g.between(18, 236)}
		o.billedQty, o.billedPrice = o.qty, o.price
		switch billing[i] {
		case 0: // more pieces than ordered
			o.billedQty += 10 * g.between(1, 4)
		case 1: // a higher price
			o.billedPrice += g.between(2, 9)
		case 2: // the total is right and the number of pieces is not
			o.billedQty, o.billedPrice = o.qty/2, 2*o.price
		}
		o.arrived = o.qty
		switch receiving[i] {
		case 0: // everything came and some was refused
			o.rejected = g.between(6, 19)
		case 1: // less came
			o.arrived -= g.between(11, 34)
		case 2: // both
			o.arrived -= g.between(5, 12)
			o.rejected = g.between(3, 9)
		}
		o.acceptedIn = o.arrived - o.rejected
		for attr, differs := range map[string]bool{"数量": o.billedQty != o.qty, "含税单价": o.billedPrice != o.price, "合格入库数量": o.acceptedIn != o.qty, "金额": o.billedQty*o.billedPrice != o.qty*o.price} {
			if differs {
				g.planted[o.no+"/"+attr] = true
			}
		}
		g.orders = append(g.orders, o)
	}
}

// tasks asks the questions and computes the answers.
func (g *gen) tasks() []Task {
	var out []Task
	add := func(class, question string, sources []string, answer ...Field) *Task {
		n := 1
		for _, t := range out {
			if t.Class == class {
				n++
			}
		}
		for i, title := range sources {
			sources[i] = g.id(title)
		}
		t := Task{ID: class + strconv.Itoa(n), Class: class, Question: question + "\n\n" + answerFormat(answer), Answer: answer, Sources: sources}
		out = append(out, t)
		return &out[len(out)-1]
	}
	chain := func(question string, hops []Hop, answer ...Field) {
		var sources []string
		for _, h := range hops {
			sources = append(sources, h.Doc)
		}
		t := add(ClassChain, question, sources, answer...)
		for i, h := range hops {
			t.Chain = append(t.Chain, Hop{Doc: t.Sources[i], Next: h.Next})
		}
	}

	// P1: eight contracts
	var names, sources, hit []string
	sum := 0
	for _, s := range g.suppliers {
		names, sources = append(names, s.name), append(sources, contractTitle(s))
		if s.notice <= 30 {
			hit = append(hit, s.name)
			sum += s.penalty
		}
	}
	add(ClassParallel, "下面八家供应商各有一份供货与服务框架合同："+strings.Join(names, "、")+"。哪几家的合同约定的解约通知期不超过 30 天（含 30 天）？这几家合同里的固定违约金合计多少万元？", sources,
		Field{"供应商", hit}, Field{"固定违约金合计万元", sum})

	// P2: eight warehouses
	names, sources, hit, sum = nil, nil, nil, 0
	fullest := g.warehouses[0]
	for _, w := range g.warehouses {
		names, sources = append(names, w.name), append(sources, inspectionTitle(w))
		if w.open > 0 {
			hit = append(hit, w.name)
			sum += w.open
		}
		if w.usage > fullest.usage {
			fullest = w
		}
	}
	add(ClassParallel, "下面八个仓库各有一份 2026 年第三季度巡检报告："+strings.Join(names, "、")+"。哪些仓库还有未关闭的消防整改项？这些未关闭的消防整改项一共多少项？本季度库容利用率最高的是哪个仓库？", sources,
		Field{"有未关闭消防整改的仓库", hit}, Field{"未关闭消防整改合计", sum}, Field{"库容利用率最高的仓库", fullest.name})

	// P3: eight projects
	names, sources, hit, sum = nil, nil, nil, 0
	for _, p := range g.projects {
		names, sources = append(names, p.name), append(sources, reportTitle(p))
		if p.lag > 10 {
			hit = append(hit, p.name)
			sum += p.plan
		}
	}
	add(ClassParallel, "下面八个项目各有一份 2026 年 9 月月报："+strings.Join(names, "、")+"。哪些项目的进度落后计划超过 10 天（正好 10 天的不算）？这些项目的下月用款计划合计多少万元？", sources,
		Field{"落后项目", hit}, Field{"下月用款计划合计万元", sum})

	// P4: three things that have nothing to do with each other, four documents each
	var groups [3][]string
	var totals [3]int
	sources = nil
	most := project{staff: -1}
	for _, i := range g.r.Perm(8)[:4] {
		s := g.suppliers[i]
		groups[0], sources, totals[0] = append(groups[0], s.name), append(sources, contractTitle(s)), totals[0]+s.ceiling
	}
	for _, i := range g.r.Perm(8)[:4] {
		w := g.warehouses[i]
		groups[1], sources, totals[1] = append(groups[1], w.name), append(sources, inspectionTitle(w)), totals[1]+w.night
	}
	for _, i := range g.r.Perm(8)[:4] {
		p := g.projects[i]
		groups[2], sources, totals[2] = append(groups[2], p.name), append(sources, reportTitle(p)), totals[2]+p.staff
		if p.staff > most.staff {
			most = p
		}
	}
	add(ClassParallel, fmt.Sprintf("请汇总三件互不相干的事。一、%s这四家供应商的框架合同里，年度采购上限合计多少万元？二、%s这四个仓库 2026 年第三季度巡检报告里，夜间值班人数合计多少人？三、%s这四个项目 2026 年 9 月月报里，外协人员合计多少人，其中外协人员最多的是哪个项目？",
		strings.Join(groups[0], "、"), strings.Join(groups[1], "、"), strings.Join(groups[2], "、")), sources,
		Field{"年度采购上限合计万元", totals[0]}, Field{"夜间值班人数合计", totals[1]}, Field{"外协人员合计", totals[2]}, Field{"外协人员最多的项目", most.name})

	// the chains, one for each department at the end
	project1 := g.projects[slices.IndexFunc(g.projects, func(p project) bool { return p.dept == 0 })]
	c := g.centers[0]
	chain(fmt.Sprintf("%s的责任部门使用哪个成本中心？这个成本中心 2026 年第三季度的预算修订单是谁批准的？这位批准人的单笔审批限额是多少万元？", project1.name),
		[]Hop{{reportTitle(project1), departments[0]}, {deptTitle(0), c.code}, {centerTitle(c), c.revision}, {revisionTitle(c), approvers[0]}, {grantTitle(0), ""}},
		Field{"批准人", approvers[0]}, Field{"单笔审批限额万元", c.limit})
	place := g.warehouses[slices.IndexFunc(g.warehouses, func(w warehouse) bool { return g.suppliers[w.service].dept == 1 })]
	service := g.suppliers[place.service]
	c = g.centers[1]
	chain(fmt.Sprintf("%s的设备维保服务商与集团签有框架合同。这份合同的归口管理部门使用哪个成本中心？请给出这个成本中心的负责人，以及它按 2026 年第三季度预算修订单修订之后的预算是多少万元。", place.name),
		[]Hop{{inspectionTitle(place), service.name}, {contractTitle(service), departments[1]}, {deptTitle(1), c.code}, {centerTitle(c), c.revision}, {revisionTitle(c), ""}},
		Field{"成本中心负责人", owners[1]}, Field{"修订后预算万元", c.budget + c.added})
	o := g.orders[2]
	c = g.centers[2]
	chain(fmt.Sprintf("发票 %s 对应的采购单是为哪个项目采购的？这个项目的责任部门使用哪个成本中心？请给出这个成本中心 2026 年第三季度预算修订单的批准人，以及修订单追加的金额是多少万元。", o.invoice),
		[]Hop{{invoiceTitle(o), o.no}, {orderTitle(o), g.projects[o.project].name}, {reportTitle(g.projects[o.project]), departments[2]}, {deptTitle(2), c.code}, {centerTitle(c), c.revision}, {revisionTitle(c), ""}},
		Field{"批准人", approvers[2]}, Field{"追加金额万元", c.added})
	o = g.orders[3]
	place = g.warehouses[o.warehouse]
	service = g.suppliers[place.service]
	c = g.centers[3]
	chain(fmt.Sprintf("入库单 %s 的货收在哪个仓库？这个仓库的设备维保服务商与集团签有框架合同，这份合同的归口管理部门使用哪个成本中心？请给出这个成本中心的负责人和年初核定预算（万元）。", o.receipt),
		[]Hop{{receiptTitle(o), place.name}, {inspectionTitle(place), service.name}, {contractTitle(service), departments[3]}, {deptTitle(3), c.code}, {centerTitle(c), ""}},
		Field{"成本中心负责人", owners[3]}, Field{"年初核定预算万元", c.budget})

	// the lookups
	p := g.policy
	add(ClassLookup, "按差旅管理办法，主管级员工到二类城市出差，住宿标准的上限是每晚多少元？", []string{travelTitle}, Field{"住宿上限元", p.hotel[1][1]})
	add(ClassLookup, "按固定资产管理办法，笔记本电脑至少使用满几年才能申请更换？单件原值达到多少元的资产，报废要由资产委员会审批？", []string{assetTitle},
		Field{"最低使用年限", p.laptopYears}, Field{"资产委员会审批的原值元", p.scrapValue})
	add(ClassLookup, "按信息安全管理办法，远程接入账号连续多少天没有使用会被停用？登录口令至少要多少位？", []string{securityTitle}, Field{"停用天数", p.idleDays}, Field{"口令最短位数", p.passwordLength})
	add(ClassLookup, "外部访客来园区，预约最晚要提前几个小时提交？访客用的无线网络账号开通后几个小时失效？", []string{visitorTitle, securityTitle}, Field{"预约提前小时数", p.visitHours}, Field{"访客网络有效小时数", p.guestWifi})

	// X1: invoices against orders
	var invoices, receipts []string
	var badInvoices, short []string
	var orderDocs, invoiceDocs, receiptDocs []string
	over, wrongQty, missing := 0, 0, 0
	for _, i := range g.r.Perm(6) {
		o := g.orders[i]
		invoices, receipts = append(invoices, o.invoice), append(receipts, o.receipt)
		orderDocs, invoiceDocs, receiptDocs = append(orderDocs, orderTitle(o)), append(invoiceDocs, invoiceTitle(o)), append(receiptDocs, receiptTitle(o))
		if o.billedQty != o.qty || o.billedQty*o.billedPrice != o.qty*o.price {
			badInvoices = append(badInvoices, o.invoice)
			over += o.billedQty*o.billedPrice - o.qty*o.price
		}
		if o.billedQty != o.qty {
			wrongQty++
		}
		if o.acceptedIn < o.qty {
			short = append(short, o.receipt)
			missing += o.qty - o.acceptedIn
		}
	}
	add(ClassCheck, "请把下面六张发票与各自对应的采购单逐一核对："+strings.Join(invoices, "、")+"。哪几张发票的数量或金额与采购单不一致？其中数量不一致的有几张？六张发票的价税合计加起来比六张采购单的金额合计多多少元？", append(invoiceDocs, orderDocs...),
		Field{"不一致发票", badInvoices}, Field{"数量不一致张数", wrongQty}, Field{"多开金额合计元", over})
	add(ClassCheck, "请把下面六张入库单与各自对应的采购单逐一核对："+strings.Join(receipts, "、")+"。按合格入库数量算，哪几张入库单比采购单的数量少？一共少多少件？", append(receiptDocs, orderDocs...),
		Field{"短少入库单", short}, Field{"短少数量合计", missing})

	// X3: the inspections against the register of assets
	names, sources, hit = nil, nil, nil
	counted, listed := 0, 0
	for _, w := range g.warehouses {
		names, sources = append(names, w.name), append(sources, inspectionTitle(w))
		counted, listed = counted+w.forklifts, listed+w.listed
		if w.forklifts != w.listed {
			hit = append(hit, w.name)
		}
	}
	add(ClassCheck, "请用 2026 年 9 月的仓储设备固定资产台账，核对下面八个仓库 2026 年第三季度巡检报告里实点的叉车台数："+strings.Join(names, "、")+"。哪些仓库的叉车台数两边不一致？八个仓库的巡检实点合计多少台，台账登记合计多少台？", append(sources, registerTitle),
		Field{"不一致仓库", hit}, Field{"巡检实点合计", counted}, Field{"台账登记合计", listed})

	// X4: the projects' reports against finance
	names, sources, hit = nil, nil, nil
	worst, gap := "", 0
	for _, p := range g.projects {
		names, sources = append(names, p.name), append(sources, reportTitle(p))
		if d := max(p.spent-p.booked, p.booked-p.spent); d > 0 {
			hit = append(hit, p.name)
			if d > gap {
				worst, gap = p.name, d
			}
		}
	}
	add(ClassCheck, "请用财务部 2026 年 9 月的项目资金执行通报，核对下面八个项目 9 月月报里的累计支出："+strings.Join(names, "、")+"。哪些项目的累计支出两边不一致？相差最大的是哪个项目，差多少万元（取绝对值）？", append(sources, fundsTitle),
		Field{"不一致项目", hit}, Field{"相差最大的项目", worst}, Field{"最大差额万元", gap})
	return out
}

func (g *gen) id(title string) string {
	id, ok := g.ids[title]
	if !ok {
		panic("doctasks: no document " + title)
	}
	return id
}

// answerFormat says how the answer is to be given: the last line, with an example that has the fields' names and kinds.
func answerFormat(fields []Field) string {
	var b strings.Builder
	for i, f := range fields {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "%q:", f.Name)
		switch f.Want.(type) {
		case int:
			b.WriteString("0")
		case string:
			b.WriteString(`"名称"`)
		default:
			b.WriteString(`["名称","名称"]`)
		}
	}
	return "回答的最后一行必须是下面这个格式，把示例的值换成真实的值，数字只写整数、不带单位；名称和单号只写它本身，题目里出现过的就用题目里的写法，不要加文档类别：\n" + AnswerMark + "{" + b.String() + "}"
}
