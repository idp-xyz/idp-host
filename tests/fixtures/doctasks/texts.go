package doctasks

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The documents' titles. A title names what the document is about (a supplier, a warehouse, a number) and never what is asked of it.
const (
	registerTitle = "仓储设备固定资产台账（2026年9月）"
	fundsTitle    = "项目资金执行通报（2026年9月）"
	travelTitle   = "差旅管理办法"
	assetTitle    = "固定资产管理办法"
	securityTitle = "信息安全管理办法"
	visitorTitle  = "园区访客与车辆管理办法"
)

func contractTitle(s supplier) string {
	return s.name + "供货与服务框架合同（" + s.contract + "）"
}
func inspectionTitle(w warehouse) string { return w.name + "2026年第三季度巡检报告" }
func reportTitle(p project) string       { return p.name + "2026年9月月报" }
func orderTitle(o order) string          { return "采购单 " + o.no }
func invoiceTitle(o order) string        { return "发票登记单 " + o.invoice }
func receiptTitle(o order) string        { return "入库单 " + o.receipt }
func deptTitle(d int) string             { return departments[d] + "职责说明" }
func centerTitle(c center) string        { return "成本中心说明 " + c.code }
func revisionTitle(c center) string      { return "预算修订单 " + c.revision }
func grantTitle(d int) string            { return fmt.Sprintf("审批授权书 SQ-2026-%02d", d+3) }

// draft is a document being written: its parts, and the paragraphs that go between them.
type draft struct {
	title, excerpt string
	parts          []string
	bank           []string
	facts          []Fact
}

// says records a fact and returns its value as the text writes it.
func (d *draft) says(subject, attr string, value any) string {
	v := fmt.Sprint(value)
	d.facts = append(d.facts, Fact{subject, attr, v})
	return v
}

func (d *draft) part(format string, args ...any) {
	d.parts = append(d.parts, fmt.Sprintf(format, args...))
}

var slotRE = regexp.MustCompile(`\{(\d+)-(\d+)\}`)

// finish joins the parts and puts paragraphs of the bank between them, until the document is as long as this one is to be: about 1,000 to 2,000 tokens.
func (g *gen) finish(d *draft) {
	size := 0
	for _, p := range d.parts {
		size += utf8.RuneCountInString(p)
	}
	target := g.between(1450, 2050)
	after := make([][]string, len(d.parts))
	for _, text := range append(shuffled(g, d.bank...), shuffled(g, generalBank...)...) {
		if size >= target {
			break
		}
		text = slotRE.ReplaceAllStringFunc(text, func(s string) string {
			m := slotRE.FindStringSubmatch(s)
			lo, _ := strconv.Atoi(m[1])
			hi, _ := strconv.Atoi(m[2])
			return strconv.Itoa(g.between(lo, hi))
		})
		k := g.r.IntN(len(d.parts))
		after[k] = append(after[k], text)
		size += utf8.RuneCountInString(text)
	}
	var b strings.Builder
	b.WriteString("# " + d.title + "\n\n" + d.excerpt + "\n")
	for i, p := range d.parts {
		b.WriteString("\n" + strings.TrimSpace(p) + "\n")
		for _, a := range after[i] {
			b.WriteString("\n" + a + "\n")
		}
	}
	g.docs = append(g.docs, Doc{Title: d.title, Excerpt: d.excerpt, Text: b.String(), Facts: d.facts})
}

// write writes every document from the data.
func (g *gen) write() {
	for _, s := range g.suppliers {
		g.contract(s)
	}
	for _, w := range g.warehouses {
		g.inspection(w)
	}
	for _, p := range g.projects {
		g.report(p)
	}
	for _, o := range g.orders {
		g.order(o)
		g.invoice(o)
		g.receipt(o)
	}
	for i := range departments {
		g.department(i)
		g.center(i)
		g.revision(i)
		g.grant(i)
	}
	g.register()
	g.funds()
	g.policies()
}

func (g *gen) clerk() string { return clerks[g.r.IntN(len(clerks))] }

func (g *gen) contract(s supplier) {
	d := &draft{title: contractTitle(s), excerpt: "框架合同正文，约定供货与服务范围、下单方式、验收、结算、保密、违约与解除等条款。", bank: tradeBank}
	d.part("甲方：砚泊集团采购中心。乙方：%s有限公司（以下简称“%s”）。合同编号：%s。本合同的归口管理部门为%s，合同履行中的变更、催办和评价都由归口管理部门发起；采购中心只负责价格和条款。",
		s.name, s.name, d.says(s.name, "合同编号", s.contract), d.says(s.name, "归口管理部门", departments[s.dept]))
	d.part("## 一、范围与下单\n\n乙方以供应%s为主，并可承接甲方仓储设备的驻场维保服务。具体品种、规格和交付地点以每张采购单为准，本合同不构成最低采购量的承诺。甲方通过采购平台下单，乙方应在 %d 个工作日内确认；逾期不确认的，视为接受。", s.goods, g.between(1, 3))
	d.part("| 条款 | 约定 |\n|---|---|\n| 年度采购上限 | %s 万元 |\n| 标准交付周期 | 确认订单后 %d 个工作日 |\n| 质量保证期 | %d 个月 |\n| 付款账期 | 对账后 %d 天 |\n| 驻场维保服务费率 | 设备原值的 %d%% |",
		d.says(s.name, "年度采购上限", s.ceiling), s.delivery, s.warranty, s.credit, s.fee)
	d.part("## 二、解除\n\n任何一方可以不说明理由提前解除本合同，解约通知期为 %s 天，自对方签收书面通知之日起算；通知期内已经确认的采购单照常履行。单张采购单的撤销不适用本条，须在发货前 %d 个工作日提出。连续 %d 个月没有下单的，归口管理部门应当复核是否保留本合同。",
		d.says(s.name, "解约通知期", s.notice), g.between(2, 6), g.between(5, 11))
	d.part("## 三、违约责任\n\n提前解除而没有履行通知期的一方，应向对方支付固定违约金 %s 万元。逾期交付的，每逾期一天按该采购单金额的千分之%d 支付逾期费用，累计不超过该采购单金额的 %d%%；因质量问题造成停线的，按实际损失另行协商。",
		d.says(s.name, "固定违约金", s.penalty), g.between(1, 5), g.between(8, 20))
	g.finish(d)
}

func (g *gen) inspection(w warehouse) {
	d := &draft{title: inspectionTitle(w), excerpt: "季度例行巡检报告，记录消防、用电、设备、库容和值班情况，以及需要跟进的事项。", bank: warehouseBank}
	closed, power := g.between(3, 9), g.between(1, 6)
	service := g.suppliers[w.service].name
	d.part("巡检由安全主管%s带队，用时 %d 小时，覆盖收货区、货架区、充电区和办公区。报告先列整改情况，再列设备和库容，最后是下季度安排。", g.clerk(), g.between(5, 9))
	status := fmt.Sprintf("截至报告日已关闭 %d 项，未关闭 %s 项", closed, d.says(w.name, "未关闭消防整改", w.open))
	d.part("## 一、整改情况\n\n消防类整改：本季度累计开出 %d 项，%s。用电类整改：开出 %d 项，已经全部关闭。标识类问题当场纠正，不计入整改项。", closed+w.open, status, power)
	d.part("## 二、设备\n\n| 设备 | 实点数量 | 说明 |\n|---|---|---|\n| 叉车 | %s 台 | 含停用待修的车辆 |\n| 手动搬运车 | %d 台 | 轮组磨损 %d 台 |\n| 巷道照明灯 | %d 盏 | 更换 %d 盏 |\n\n本仓的设备维保服务商为%s，驻场工程师每周到场 %d 次。",
		d.says(w.name, "叉车", w.forklifts), g.between(21, 60), g.between(1, 5), g.between(120, 360), g.between(3, 18), d.says(w.name, "设备维保服务商", service), g.between(1, 4))
	d.part("## 三、库容与人员\n\n本季度库容利用率为 %s%%，按有效货位计算，不含越库作业区。旺季临时借用的场地没有算在内。夜间值班人数为 %s 人，分两组轮换；白班人数随到货量调整，在 %d 至 %d 人之间。",
		d.says(w.name, "库容利用率", w.usage), d.says(w.name, "夜间值班人数", w.night), g.between(18, 26), g.between(30, 48))
	g.finish(d)
}

func (g *gen) report(p project) {
	d := &draft{title: reportTitle(p), excerpt: "项目月度报告，说明进度、资金、人员、风险和下月安排。", bank: projectBank}
	lag := "与计划一致，落后 0 天"
	if p.lag > 0 {
		lag = fmt.Sprintf("落后计划 %d 天", p.lag)
	}
	d.says(p.name, "进度落后", p.lag)
	d.part("本项目的责任部门为%s，项目经理%s。本月召开例会 %d 次，形成决议 %d 条，其中 %d 条需要跨部门配合。报告数据截至 9 月 30 日。", d.says(p.name, "责任部门", departments[p.dept]), g.clerk(), g.between(3, 5), g.between(8, 21), g.between(1, 6))
	d.part("## 一、进度\n\n计划共设 %d 个里程碑，已经完成 %d 个。总体进度%s。上月曾经提出的赶工方案已经评审，下月按评审意见执行；单个工作包的偏差不在这里逐项列出。", p.milestones, p.milestones-g.between(2, 4), lag)
	d.part("## 二、资金与人员\n\n| 项目 | 数值 |\n|---|---|\n| 累计支出 | %s 万元 |\n| 下月用款计划 | %s 万元 |\n| 外协人员 | %s 人 |\n| 内部投入工时 | %d 小时 |\n\n累计支出按项目组自己的台账统计，含已经验收未付款的部分。",
		d.says(p.name, "累计支出", p.spent), d.says(p.name, "下月用款计划", p.plan), d.says(p.name, "外协人员", p.staff), g.between(900, 3600))
	d.part("## 三、风险\n\n在册风险 %d 条，本月新增 %d 条、关闭 %d 条。影响最大的一条是上游接口冻结时间不确定，应对办法是先用模拟数据联调，并把冻结日期写进双方的周计划。", p.risks, g.between(1, 3), g.between(0, 2))
	g.finish(d)
}

func (g *gen) order(o order) {
	s := g.suppliers[o.supplier]
	d := &draft{title: orderTitle(o), excerpt: "采购平台生成的采购单，列明供应商、需求项目、物料、数量、价格和交付要求。", bank: tradeBank}
	d.part("供应商：%s。需求项目：%s。申请人：%s。本单按框架合同的条款执行，单价含税、含运费。需求项目只用于费用归集，与收货地点无关。", s.name, d.says(o.no, "需求项目", g.projects[o.project].name), g.clerk())
	d.part("| 物料 | 采购数量 | 含税单价 | 金额合计 |\n|---|---|---|---|\n| %s | %s 件 | %s 元 | %s 元 |\n\n金额合计等于采购数量乘以含税单价，没有另外的安装费或包装费。",
		s.goods, d.says(o.no, "数量", o.qty), d.says(o.no, "含税单价", o.price), thousands(o.qty*o.price))
	d.says(o.no, "金额", o.qty*o.price)
	d.part("交付要求：确认之后 %d 个工作日内到货，允许分 %d 批送达，每批都要附出厂检验记录。到货前一天由承运人与收货仓库约定月台。", g.between(6, 15), g.between(1, 3))
	g.finish(d)
}

func (g *gen) invoice(o order) {
	s := g.suppliers[o.supplier]
	d := &draft{title: invoiceTitle(o), excerpt: "财务共享中心登记的供应商发票信息，供付款前核对。", bank: tradeBank}
	d.part("对应采购单：%s。销售方：%s有限公司。登记人：%s。发票影像已经归档，本单只摘录核对需要的内容；登记时没有与采购单比对。", d.says(o.invoice, "对应采购单", o.no), s.name, g.clerk())
	d.part("| 货物名称 | 开票数量 | 含税单价 | 价税合计 |\n|---|---|---|---|\n| %s | %s 件 | %s 元 | %s 元 |\n\n税率为 %d%%，价税合计已经包含税额。",
		s.goods, d.says(o.no, "数量", o.billedQty), d.says(o.no, "含税单价", o.billedPrice), thousands(o.billedQty*o.billedPrice), 13)
	d.says(o.no, "金额", o.billedQty*o.billedPrice)
	d.part("处理进度：收票后第 %d 个工作日完成登记，等待三单核对。核对不一致的，退回采购员联系供应商更正，不在本单上直接修改。", g.between(1, 5))
	g.finish(d)
}

func (g *gen) receipt(o order) {
	d := &draft{title: receiptTitle(o), excerpt: "仓库收货与检验记录，列明到货、拒收和合格入库的数量。", bank: append(append([]string{}, warehouseBank...), tradeBank[:3]...)}
	d.part("对应采购单：%s。收货仓库：%s。收货人：%s。车辆到达后 %d 分钟开始卸货，封签完好，随车单据齐全。", d.says(o.receipt, "对应采购单", o.no), d.says(o.receipt, "收货仓库", g.warehouses[o.warehouse].name), g.clerk(), g.between(10, 55))
	d.part("| 物料 | 到货 | 拒收 | 合格入库 |\n|---|---|---|---|\n| %s | %d 件 | %d 件 | %s 件 |\n\n合格入库等于到货减去拒收。拒收的货品放在待处理区，由供应商自行取回，不办理入库。",
		g.suppliers[o.supplier].goods, o.arrived, o.rejected, d.says(o.no, "合格入库数量", o.acceptedIn))
	if o.acceptedIn != o.qty {
		d.facts = append(d.facts, Fact{o.no, "合格入库数量", strconv.Itoa(o.qty)}) // what the order promises: the disagreement that is asked for
	}
	d.part("检验按抽样方案执行，抽样 %d 件，项目为外观、尺寸和标识。仓库只对实物负责，与采购单的差异由采购员跟进，本单不作判断。", g.between(8, 32))
	g.finish(d)
}

func (g *gen) department(i int) {
	name, c := departments[i], g.centers[i]
	d := &draft{title: deptTitle(i), excerpt: "部门职责说明，列出职责范围、岗位设置、费用归集和协作接口。", bank: financeBank}
	d.part("%s由集团直接管理，现有 %d 个小组、%d 个岗位。本说明每年 1 月复核一次，岗位和职责的变化以最新版为准。", name, g.between(3, 7), g.between(24, 88))
	d.part("## 费用归集\n\n部门发生的费用统一归集到成本中心 %s，员工报销、采购申请和项目分摊都填写这个编号。其他部门代为采购的，在申请里注明受益部门，月末由财务调整。", d.says(name, "成本中心", c.code))
	d.part("## 职责与接口\n\n一、编制本领域的年度计划，并按季度检查执行情况；二、管理归口的合同和项目；三、维护本领域的标准，每年至少修订 %d 份。日常协作通过服务台提单，承诺 %d 小时内首次响应。跨部门争议由运营管理会议裁定。", g.between(2, 6), g.between(4, 16))
	g.finish(d)
}

func (g *gen) center(i int) {
	c := g.centers[i]
	d := &draft{title: centerTitle(c), excerpt: "成本中心说明，登记负责人、预算、费用范围和预算修订情况。", bank: financeBank}
	d.part("编号：%s。成本中心负责人：%s。预算口径为全年，使用部门见各部门的职责说明，这里不重复列出。", c.code, d.says(c.code, "负责人", owners[i]))
	d.part("| 项目 | 内容 |\n|---|---|\n| 年初核定预算 | %s 万元 |\n| 预算控制方式 | 按季度滚动 |\n| 单笔预提上限 | %d 万元 |\n| 会计科目数量 | %d 个 |", d.says(c.code, "年初核定预算", c.budget), g.between(3, 9), g.between(12, 40))
	d.part("## 预算修订\n\n2026 年第一季度、第二季度没有修订。2026 年第三季度的预算修订单号为 %s，修订的原因、金额和批准情况见修订单，本说明不转录。修订生效后，年初核定预算一栏保持不变，以便对照。", d.says(c.code, "第三季度预算修订单", c.revision))
	g.finish(d)
}

func (g *gen) revision(i int) {
	c := g.centers[i]
	d := &draft{title: revisionTitle(c), excerpt: "预算修订单，说明修订原因、金额和批准情况。", bank: financeBank}
	d.part("适用期间：2026 年第三季度。经办人：%s。本单按单号管理，不列成本中心的编号，对应关系以成本中心说明里登记的单号为准。", g.clerk())
	d.part("| 项目 | 金额 |\n|---|---|\n| 修订前预算 | %d 万元 |\n| 本次追加 | %s 万元 |\n| 修订后预算 | %s 万元 |\n\n追加的部分不得用于人员费用，年末没有用完的收回。", c.budget, d.says(c.revision, "追加金额", c.added), d.says(c.revision, "修订后预算", c.budget+c.added))
	d.part("## 审批\n\n本单由%s批准，批准日期为 2026 年 8 月 %d 日。财务复核意见：依据充分，资金来源为集团预备费。批准人的权限见其审批授权书。", d.says(c.revision, "批准人", approvers[i]), g.between(3, 28))
	g.finish(d)
}

func (g *gen) grant(i int) {
	d := &draft{title: grantTitle(i), excerpt: "审批授权书，写明被授权人、授权事项、限额和有效期。", bank: financeBank}
	d.part("被授权人：%s。授权事项：预算修订、费用支出和归口合同的审批。授权自 2026 年 1 月 1 日起生效，至 2026 年 12 月 31 日止，到期自动失效。", approvers[i])
	d.part("## 限额\n\n单笔审批限额为 %s 万元，超过限额的事项报集团总经理办公会。同一事项不得拆分审批；%d 天内对同一收款方的多笔支出合并计算。", d.says(approvers[i], "单笔审批限额", g.centers[i].limit), g.between(10, 40))
	d.part("## 使用要求\n\n被授权人外出超过 %d 个工作日的，应当办理书面转授权，转授权不得再次转授。审批意见必须写明依据；只写“同意”的，财务可以退回。", g.between(3, 8))
	g.finish(d)
}

func (g *gen) register() {
	d := &draft{title: registerTitle, excerpt: "固定资产台账的仓储设备部分，按仓库列出登记数量。", bank: append(append([]string{}, warehouseBank...), financeBank[:4]...)}
	var b strings.Builder
	b.WriteString("| 仓库 | 登记叉车 | 登记货架组 | 登记电子秤 |\n|---|---|---|---|\n")
	for _, i := range g.r.Perm(len(g.warehouses)) {
		w := g.warehouses[i]
		fmt.Fprintf(&b, "| %s | %s 台 | %d 组 | %d 台 |\n", w.name, d.says(w.name, "叉车", w.listed), g.between(40, 160), g.between(4, 15))
	}
	d.part("本台账由资产会计维护，数据来自验收入账和报废审批，没有按现场实点调整。停用待修的设备在报废之前仍然登记。")
	d.part("%s", b.String())
	d.part("台账与现场不一致的，由仓库提出说明，资产会计在 %d 个工作日内核实并调整。未经核实，不得直接修改台账。", g.between(5, 12))
	g.finish(d)
}

func (g *gen) funds() {
	d := &draft{title: fundsTitle, excerpt: "财务部月度通报，按项目列出预算和资金执行情况。", bank: financeBank}
	var b strings.Builder
	b.WriteString("| 项目 | 批复预算 | 账面累计支出 | 在途付款 |\n|---|---|---|---|\n")
	for _, i := range g.r.Perm(len(g.projects)) {
		p := g.projects[i]
		fmt.Fprintf(&b, "| %s | %d 万元 | %s 万元 | %d 万元 |\n", p.name, p.budget, d.says(p.name, "累计支出", p.booked), g.between(2, 19))
	}
	d.part("本通报的数据取自总账，截至 9 月 30 日，口径与项目月报相同：含已经验收未付款的部分。两边不一致的，由项目组与财务部逐笔对账。")
	d.part("%s", b.String())
	d.part("在途付款是已经提交、银行还没有处理的部分，已经计入账面累计支出。下月起，执行率连续两个月低于 %d%% 的项目需要提交说明。", g.between(55, 75))
	g.finish(d)
}

func (g *gen) policies() {
	p := g.policy
	d := &draft{title: travelTitle, excerpt: "规定出差申请、交通、住宿、补助和报销的标准与流程。", bank: adminBank}
	d.part("本办法适用于集团全体员工。出差应当事先在平台提交申请，写明事由、地点和天数；临时出差的，在出发后 %d 小时内补办。", g.between(8, 24))
	d.part("## 住宿标准\n\n每人每晚的上限（元），超出部分自理：\n\n| 城市类别 | 员工级 | 主管级 | 经理级 | 总监级 |\n|---|---|---|---|---|\n| 一类城市 | %d | %d | %d | %d |\n| 二类城市 | %d | %s | %d | %d |\n| 三类城市 | %d | %d | %d | %d |\n\n城市类别见附件。两名同性员工合住的，按级别较高的一人执行。",
		p.hotel[0][0], p.hotel[0][1], p.hotel[0][2], p.hotel[0][3], p.hotel[1][0], d.says("差旅", "二类城市主管级住宿上限", p.hotel[1][1]), p.hotel[1][2], p.hotel[1][3], p.hotel[2][0], p.hotel[2][1], p.hotel[2][2], p.hotel[2][3])
	d.part("## 交通与补助\n\n单程超过 %d 小时的高铁可以乘坐一等座。市内交通凭票报销；伙食补助按自然日计算，每天 %d 元，由接待方提供用餐的扣减。返回后 %d 个工作日内提交报销。", g.between(5, 8), 10*g.between(8, 14), g.between(10, 20))
	g.finish(d)

	d = &draft{title: assetTitle, excerpt: "规定固定资产的购置、领用、盘点、更换和报废。", bank: adminBank}
	d.part("本办法所称固定资产，是使用期限超过一年、单件原值在 %d 元以上的设备。领用人对资产的完好负责，离职前办理移交。", 100*g.between(20, 50))
	d.part("## 更换\n\n笔记本电脑使用满 %s 年可以申请更换；显示器、打印机按损坏情况更换，不设固定年限。提前更换的，须附维修报价，并由信息部门确认没有维修价值。",
		d.says("资产", "笔记本电脑使用年限", p.laptopYears))
	d.part("## 报废\n\n单件原值达到 %s 元的资产，报废由资产委员会审批；低于这个数的，由使用部门负责人审批。报废的存储设备必须先销毁数据，销毁记录保存 %d 个月。盘点每年 %d 次，差异在盘点后两周内处理。",
		thousands(p.scrapValue), g.between(18, 48), g.between(1, 2))
	d.says("资产", "资产委员会审批原值", p.scrapValue)
	g.finish(d)

	d = &draft{title: securityTitle, excerpt: "规定账号、口令、远程接入、无线网络和安全事件的管理要求。", bank: adminBank}
	d.part("本办法适用于集团的全部信息系统和终端。各部门指定一名安全联络人，每季度参加一次培训，培训不少于 %d 学时。", g.between(2, 6))
	d.part("## 账号与口令\n\n登录口令不少于 %s 位，须含字母和数字，不得与最近 %d 次用过的相同。远程接入账号连续 %s 天没有使用的，自动停用；重新启用须由直属主管申请。特权账号每月复核一次。",
		d.says("安全", "口令最短位数", p.passwordLength), g.between(3, 9), d.says("安全", "远程接入停用天数", p.idleDays))
	d.part("## 无线网络与事件\n\n访客无线网络与内部网络隔离，访客账号开通后 %s 小时失效，到期可以由接待人再次申请。发现可疑邮件或设备遗失的，应当在 %d 分钟内报告服务台，不得自行处置。",
		d.says("安全", "访客无线账号有效小时", p.guestWifi), 10*g.between(3, 9))
	g.finish(d)

	d = &draft{title: visitorTitle, excerpt: "规定访客预约、入园登记、车辆停放和施工人员管理。", bank: adminBank}
	d.part("外部访客由接待人预约，预约最晚在到访前 %s 小时提交，写明姓名、单位、人数和事由。没有预约的，由接待人到门岗签字带入，每月不超过 %d 次。", d.says("访客", "预约提前小时", p.visitHours), g.between(2, 5))
	d.part("## 车辆\n\n访客车辆停放在东侧停车场，前两小时免费，之后每小时 %d 元，接待人可以申请减免。装卸车辆走货运门，限速每小时 %d 公里，不得在消防通道停留。", p.parking, 5*g.between(1, 3))
	d.part("## 施工人员\n\n施工人员入园前接受 %d 个课时的安全交底，交底记录由设施管理人员保存。访客使用无线网络的，按信息安全管理办法开通账号，本办法不另作规定。", p.contractorBriefed)
	g.finish(d)
}

// thousands writes a sum of money the way the documents do: 128,400.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// The paragraphs that fill the documents: plausible, and about nothing that is asked. {a-b} is a number drawn for each use.
// A document takes those of its own kind first, then general ones.
var generalBank = []string{
	"**联系与反馈。**对内容有疑问的，先联系文件末尾登记的经办岗位，工作日 {8-9} 点至 {17-18} 点有人接听。非工作时间的急事可以留言，值班人员在次日上午转交。反馈意见统一登记，处理结果在两周之内回复提出人，不另行公告。",
	"**版本与发放。**电子版在平台发布，纸质版只印 {3-12} 份，分别交档案室和相关岗位。打印件只供参考，以平台上的最新版为准。发现错漏的，由经办岗位出具勘误，勘误与原件一并保存，不直接在原件上涂改。",
	"**附件说明。**附件共 {2-7} 件，包括明细表、现场照片和往来邮件，体量较大，没有放在正文里。需要查阅的，在平台按标题检索并申请权限，权限有效期为 {7-30} 天。附件里的临时估算只反映当时的情况，不作为依据。",
	"**节假日安排。**遇法定节假日，相关时限顺延到节后的第一个工作日。节前 {2-5} 天由各岗位自行清理积压事项，确实办不完的列出清单，注明责任人。节日期间的值班表由综合管理部另行公布，调班须提前一天报备。",
	"**术语。**文中的“工作日”不含周六、周日和法定节假日；“以上”“以内”均包含本数；没有特别说明的时间，都按北京时间计算。同一事项在不同文件里叫法不一的，以平台的术语表为准，术语表每 {3-6} 个月更新一次。",
	"**信息分级。**本文件为内部资料，未经同意不得向外部转发。摘录引用时应当注明出处和日期。含有个人联系方式的页面在对外提供之前须先遮盖；遮盖由提供人完成，由另一人复核，复核记录保存 {6-24} 个月备查。",
	"**数据口径。**统计数字以平台导出的结果为准，四舍五入造成的尾差不作调整。历史数据在系统切换时做过一次迁移，迁移前的记录有 {1-4} 类字段为空，分析时应当剔除。需要原始数据的，向数据管理岗申请。",
	"**后续跟踪。**文中提到的待办由经办岗位录入任务清单，每 {5-10} 个工作日更新一次状态。延期两次的任务自动升级到上一级主管。任务关闭须附证明材料，只写“已完成”的不予关闭，由复核人退回补充。",
}

var tradeBank = []string{
	"**包装与标识。**每个外箱须贴可以扫描的物料标签，标签至少包含物料编码、批次、净重和生产日期，同一托盘上不得混放不同批次。因为标签缺失造成的复点，每个托盘按 {2-6} 个工时计入供方成本，并在当月对账时一并确认。",
	"**运输与风险。**货物在指定月台卸车并签收之前，灭失和损坏的风险由供方承担。途中温度或湿度超出约定范围 {2-8} 小时以上的，供方应当主动申报，不得以外观完好为由要求省略检验；瞒报的，按质量事故处理。",
	"**检验与异议。**外观和件数在卸车时检查，内在质量在收货后 {5-15} 天内检验。异议以书面形式提出，附照片和检测记录。供方在 {2-5} 个工作日内答复处理方案，逾期不答复的，需方可以委托第三方检测，费用由责任方承担。",
	"**对账。**双方每月 {3-9} 日前核对上月的到货与开票情况，对账单由双方指定的联系人签字。对不上的部分单独列出，不影响已经确认部分的付款。连续两个月对账延误的，由财务共享中心约谈供方联系人。",
	"**质量改进。**同一类缺陷在 {30-90} 天内重复出现的，供方须提交原因分析和纠正措施，并在下一批货物上验证。需方每半年组织一次供应商会议，通报合格率、准时率和投诉处理情况，结果作为来年份额分配的参考。",
	"**价格调整。**主要原材料的市场均价波动超过 {6-15}% 并持续 {2-4} 个月的，任何一方可以提出调价，附公开行情和成本构成。协商期间按原价执行，协商不成的，不影响已经确认的订单，双方也不得以此为由停止发货。",
	"**备件与技术资料。**供方保证停产之后 {3-8} 年内继续供应易损件，并在停产前 {4-12} 个月书面告知。图纸、检验规程和安全数据表随首批货物交付，更新的版本在发布后两周内补交，旧版本由需方盖章作废。",
	"**保密与廉洁。**双方对价格、图纸和产量负有保密义务，合作结束后继续有效 {2-5} 年。任何人不得索取或者给予回扣、礼金和有价证券；发现之后，需方可以暂停下单，并把有关情况通报集团审计部，由审计部决定是否移送。",
	"**绿色与合规。**包装材料应当可以回收，木质托盘须有熏蒸标识。供方每年提交一次环保与用工合规的自查表，需方可以抽查，抽查提前 {2-7} 天通知。自查表弄虚作假的，当年评价直接定为不合格，次年不参加份额分配。",
	"**争议处理。**发生争议先由双方联系人协商，{10-30} 天内协商不成的，提交集团所在地有管辖权的机构处理。争议期间，与争议无关的部分继续履行。往来函件以平台站内信为准，口头承诺和即时消息不作为依据。",
}

var warehouseBank = []string{
	"**通道与堆码。**主通道保持 {3-5} 米净宽，货架区不得临时堆放空托盘。抽查发现个别巷道端头有超高堆码，已经当场整改，并在班前会上重申了堆码层数的要求。班组长每班巡查两次，巡查记录与交接班记录一起保存 {6-18} 个月。",
	"**充电与用电。**充电区加装了温度探头，超过 {45-60} 度自动断电，并向值班手机推送告警。配电箱门锁齐全，线缆没有外露。上次提出的插排混用问题没有再次出现，建议继续每周抽查，并把结果贴在充电区的看板上。",
	"**温湿度。**库内设 {8-24} 个监测点，每 {10-30} 分钟记录一次。梅雨季节除湿机连续运行，个别角落的湿度偏高，已经调整货位，把怕潮的物料移到上层。温湿度曲线按月归档，供质量部门调阅。",
	"**盘点。**本季度完成循环盘点 {2-6} 轮，账实差异主要来自拆零包装的计量单位不统一。已经在系统里锁定计量单位，修改须经主管批准。盘点差异超过标准的货位，在 {3-9} 天内安排复盘，并追溯最近一次出入库记录。",
	"**人员培训。**新到岗的员工完成 {12-32} 学时的安全培训后上岗，特种作业人员证件齐全。本季度组织应急疏散演练一次，全员在 {3-8} 分钟内到达集合点，比上次有所改善；演练中发现广播在冷区听不清，已经加装音箱。",
	"**虫害与清洁。**与外部服务单位约定每月检查 {1-3} 次，粘捕点位图贴在各区入口。雨后在外墙发现两处缝隙，已经封堵。食品类物料与化工类物料分区存放，地面标线重新刷过，清洁用具按颜色区分使用。",
	"**信息系统。**手持终端更换了 {6-20} 台，扫描失败率有所下降。网络中断时改用纸质单据，恢复后 {2-6} 小时内补录。建议下一阶段把月台预约与到货通知打通，减少车辆在门口等待的时间，也方便安排卸货人手。",
	"**车辆与月台。**高峰时段平均等待 {15-50} 分钟，主要原因是上午到货集中。已经试行分时预约，效果需要再观察一个季度。月台防撞胶条老化 {2-9} 处，列入下月的维修计划，维修期间临时关闭相应的月台。",
	"**环保。**废包装按纸、塑、木三类分拣，由有资质的单位清运，每月 {2-5} 次。包装胶带改用窄幅之后，用量明显下降。废旧电池单独存放在防泄漏托盘上，台账与清运联单可以逐一对应，没有发现混放。",
	"**下季度安排。**一是完成货架防撞护角的补装，约 {20-80} 处；二是更新危险源清单；三是与运输部门试行夜间到货，减少白天的拥堵。以上事项由仓库自行跟进，在下一次例会上通报进展，不单独行文。",
}

var projectBank = []string{
	"**本月主要工作。**完成了第 {2-6} 轮方案评审，评审意见 {12-36} 条，已经答复大部分。现场勘查发现两处管线走向与图纸不符，设计单位正在出变更单。测试环境搭建完毕，数据脱敏脚本通过了安全检查。",
	"**沟通与协作。**与上下游团队建立了每日 {10-20} 分钟的站会，问题当天登记、当天指定责任人。遗留问题在共享看板上公开，超过 {3-7} 天没有更新的自动提醒负责人。业务代表参加了两次演示，反馈总体正面。",
	"**质量。**本月执行用例 {180-640} 条，发现的缺陷以界面和提示语为主，严重缺陷已经全部修复。代码评审覆盖了核心模块，评审意见的平均关闭时间为 {1-4} 天。下月计划补充异常场景和并发场景的用例。",
	"**变更管理。**受理变更申请 {2-9} 项，批准其中一部分，其余退回补充影响分析。变更统一在每周三评审，紧急变更可以先口头同意，{1-3} 天内补齐记录。目前没有发生未经评审的变更。",
	"**文档与知识。**需求说明书更新到第 {3-8} 版，接口文档改为由代码自动生成，减少了手工维护的遗漏。运维手册完成初稿，正在请值班人员试用，试用意见在月底前汇总。项目周报改为单页格式，便于管理层快速浏览。",
	"**供应与到货。**关键设备分批到货，本月到场 {3-12} 箱，开箱检查没有发现破损。其中一批备件的合格证缺页，已经要求厂家补寄。机柜的安装顺序调整之后，现场等待时间减少了约 {10-35}%。",
	"**培训与推广。**组织了 {2-5} 场操作培训，参加人数超过预期。培训材料按岗位拆分，每份不超过 {8-20} 页。试点部门提出希望保留旧系统的导出格式，项目组评估后决定保留一个过渡期。",
	"**安全与合规。**完成了等级测评前的自查，整改建议 {5-18} 条，主要是日志保存时间和账号回收流程。个人信息的使用范围重新核对，去掉了两个不必要的字段。第三方组件清单已经更新，没有发现高危漏洞。",
	"**经验与改进。**回顾会上提出，早期对历史数据的质量估计过于乐观，清洗用时比预想多 {4-12} 天，这部分已经在计划里消化。后续项目建议在立项阶段就抽样检查数据，并把数据责任人写进项目章程。",
	"**下月重点。**一是完成联合调试并形成报告；二是准备用户验收的场景清单，约 {20-60} 个；三是确认割接窗口和回退方案。需要管理层协调的只有一件事：明确验收小组的成员和参加时间。",
}

var financeBank = []string{
	"**单据要求。**报销和付款单据应当附合同、验收记录和发票影像，影像须清晰可辨。单据不全的退回经办人，{2-5} 个工作日内补齐；超过期限的，转入下个月处理。电子单据与纸质单据具有同等效力，不要求重复打印。",
	"**月末关账。**每月最后 {2-4} 个工作日停止提交跨部门分摊，次月第 {3-6} 个工作日完成关账。关账之后发现的差错在下月调整，不倒改历史期间。各部门的预提费用应当附测算依据，次月冲回，不得长期挂账。",
	"**费用分析。**差旅、会议和办公用品三类费用按月分析，同比变动超过 {10-25}% 的，由费用发生部门说明原因。分析报告只列结论和措施，明细留在系统里备查。连续两个季度没有改善的，列入运营管理会议的议题。",
	"**内部协作。**需要其他部门配合的事项，应当写明目标、时间和联系人，对方在 {1-3} 个工作日内确认。未经确认的事项不视为承诺。确因工作量无法承接的，应当说明理由，并建议可行的时间或者替代的做法。",
	"**档案。**纸质档案保存 {8-15} 年，电子档案同步备份，备份介质异地存放。借阅档案须登记，借期不超过 {5-15} 天。机构调整时，档案随职责一并移交，移交清单由双方负责人签字，并抄送档案室。",
	"**检查与考核。**内控检查每年 {1-3} 次，重点是审批是否越权、附件是否齐全、时间顺序是否合理。检查发现的问题按严重程度分级，一般问题在 {15-45} 天内整改，重要问题由分管领导约谈，整改结果纳入年度考核。",
	"**系统操作。**业务数据在平台中录入，录入人与复核人不得为同一人。批量导入之前先在测试环境验证，导入后抽查不少于 {20-60} 条。系统升级期间改用备用表格，恢复之后当天补录，并由复核人逐条核对。",
	"**人员与交接。**关键岗位实行 {2-4} 年轮岗，离岗前完成交接，交接内容包括未完成事项、常用联系人和系统权限。交接期一般为 {5-12} 个工作日。权限在离岗当天收回，由信息部门确认后回执，回执与交接单一起归档。",
	"**风险提示。**近期出现冒充供应商更改收款账户的邮件，收到此类请求时，应当通过原先登记的电话回拨核实，核实记录附在付款单后。首次向新账户付款的，先支付 {1-5} 元验证，确认到账之后再支付余款。",
	"**改进建议。**鼓励员工对流程提出建议，每季度评选 {3-8} 条，采纳的给予通报表扬。上一期采纳的建议包括合并两张重复的表单、把审批提醒改为每天一次，以及在平台首页增加常见问题的入口，反响较好。",
	"**会议与纪要。**月度例会不超过 {60-120} 分钟，议题提前两天征集，没有材料的议题不上会。纪要在会后 {1-3} 个工作日内发出，写明决定、责任人和完成时间；对纪要有异议的，在一周之内书面提出，逾期视为认可。",
}

var adminBank = []string{
	"**解释与修订。**本办法由集团综合管理部负责解释，每 {1-3} 年评估一次，必要时修订。修订稿公开征求意见不少于 {7-20} 天，意见采纳情况在内网公布。与上级规定不一致的，以上级规定为准，并在一个月之内完成修订。",
	"**例外事项。**确有特殊情况不能按本办法执行的，应当事先书面申请，写明理由、期限和补救措施，由部门负责人和综合管理部共同批准。例外的有效期不超过 {30-90} 天，到期没有续办的自动终止，不得事后补批。",
	"**监督检查。**综合管理部每年抽查 {2-6} 次，抽查比例不低于当期业务的 {3-12}%。检查结果通报到部门，同一问题重复出现的，扣减部门当年的评价分数。员工可以通过热线或邮箱反映问题，反映人的信息严格保密。",
	"**违规处理。**违反本办法的，视情节给予提醒、通报或者纪律处分；造成损失的，应当赔偿。主动报告并及时纠正的，可以从轻处理。处理决定作出之前，应当听取当事人的说明；当事人不服的，在 {5-15} 天内申请复核。",
	"**培训与宣传。**新员工在入职 {10-30} 天内完成制度培训，考试合格后开通相应权限。每年组织一次专题宣传，材料以图示和案例为主，篇幅不超过 {2-6} 页。部门可以结合自己的业务编写细则，细则不得降低本办法的要求。",
	"**记录保存。**与本办法有关的申请、审批和检查记录统一存放在平台，保存 {3-8} 年，保存期满由综合管理部组织销毁。记录可以导出，导出须注明用途；涉及个人信息的，导出前应当脱敏，用完之后及时删除。",
	"**办理时限。**平台上的申请一般在 {1-4} 个工作日内办结，需要多个部门会签的不超过 {5-10} 个工作日。超过时限没有处理的，系统自动提醒上一级主管。急件可以电话催办，但是不能省略必要的审批环节。",
	"**费用与预算。**执行本办法发生的费用列入各部门的年度预算，超出预算的部分先调整后执行。集中采购的物品由综合管理部统一结算，按人数分摊，分摊表每季度公布一次，部门有异议的在 {5-12} 天内提出。",
	"**常见问题。**服务台整理了问答 {20-60} 条，按主题分类，每月更新。提问之前请先搜索；没有找到答案的，可以在线留言，工作时间内 {1-6} 小时答复。答复与本办法不一致的，以本办法为准，并请把差异反馈给服务台。",
	"**附则。**本办法自发布之日起施行，原有的同名办法同时废止。各子公司参照执行，可以制定更严格的标准，报集团备案，备案在 {5-15} 个工作日内完成。附件包括申请表、检查表和流程图，均可以在平台下载。",
}
