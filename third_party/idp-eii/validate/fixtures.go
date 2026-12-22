package validate

import (
	"encoding/json"

	"github.com/idp-xyz/idp-eii/a2ui"
)

func binding(path string) a2ui.Object { return a2ui.Object{"@path": path} }

func Fixture(s string) []a2ui.Object {
	n := func(id, kind string, p a2ui.Object) a2ui.Object { p["id"] = id; p["component"] = kind; return p }
	metric := func(id, label, path string) a2ui.Object {
		return n(id, "MoneyMetric", a2ui.Object{"label": label, "value": binding(path)})
	}
	row := func(id string, ids ...string) a2ui.Object { return n(id, "Row", a2ui.Object{"children": ids}) }
	col := func(id string, ids ...string) a2ui.Object { return n(id, "Column", a2ui.Object{"children": ids}) }
	table := func(filter string) a2ui.Object {
		return n("table", "ShipmentTable", a2ui.Object{"label": "运单明细 · USD", "rows": binding("/shipments"), "filter": filter})
	}
	target := []a2ui.Object{n("target", "Card", a2ui.Object{"title": "利润目标模拟", "children": []string{"slider", "targets", "preview"}}), n("slider", "MarginSlider", a2ui.Object{"label": "目标毛利率", "value": binding("/targetPct")}), row("targets", "required", "gap"), metric("required", "目标收入", "/requiredRevenueCents"), metric("gap", "收入差额", "/gapCents"), n("preview", "PreviewButton", a2ui.Object{"label": "服务端核验方案", "action": "previewTarget"})}
	switch s {
	case "enterprise":
		return []a2ui.Object{col("root", "grid", "detail", "analysis", "review"), n("grid", "DataGrid", a2ui.Object{"label": "运单工作清单", "rows": binding("/shipments"), "filter": "all"}), n("detail", "MasterDetail", a2ui.Object{"label": "选中运单详情", "rows": binding("/shipments")}), n("analysis", "Card", a2ui.Object{"title": "利润决策", "children": []string{"chart", "form", "required", "preview"}}), n("chart", "MetricChart", a2ui.Object{"label": "单票毛利", "rows": binding("/shipments"), "metric": "profit"}), n("form", "DynamicForm", a2ui.Object{"label": "目标毛利率参数", "value": binding("/targetPct")}), metric("required", "目标收入", "/requiredRevenueCents"), n("preview", "PreviewButton", a2ui.Object{"label": "核验目标收入", "action": "previewTarget"}), n("review", "ApprovalPreview", a2ui.Object{"label": "异常复核预览", "rows": binding("/shipments"), "action": "previewReview"})}
	case "loss":
		return []a2ui.Object{col("root", "lossIntro", "table", "profit"), n("lossIntro", "Text", a2ui.Object{"text": "亏损运单 · 仅展示收入低于成本的记录"}), table("loss"), metric("profit", "全部运单净毛利", "/profitCents")}
	case "target":
		return append([]a2ui.Object{col("root", "target", "table"), table("all")}, target...)
	default:
		return append([]a2ui.Object{col("root", "metrics", "analysis", "target"), row("metrics", "revenue", "cost", "margin"), metric("revenue", "总收入", "/revenueCents"), metric("cost", "总成本", "/costCents"), n("margin", "MarginMetric", a2ui.Object{"label": "实际毛利率", "value": binding("/marginPct")}), n("analysis", "Card", a2ui.Object{"title": "运输收入与成本", "children": []string{"chart", "table"}}), n("chart", "RevenueChart", a2ui.Object{"label": "按运单比较", "rows": binding("/shipments")}), table("all")}, target...)
	}
}
func EncodeFixture(s string) ([]a2ui.Object, error) {
	b, e := json.Marshal(Fixture(s))
	if e != nil {
		return nil, e
	}
	return Validate(b)
}
