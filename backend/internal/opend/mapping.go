package opend

// pb 枚举 → 领域字符串的纯映射函数，与网络层解耦以便单元测试。
// float64 → money.Micros 的转换（全系统唯一舍入点，见 money.FromFloat64）
// 也集中在本文件：任一字段拒绝转换即返回错误，调用方必须放弃整个批次
// （BRIEF v5 部分失败语义：不发布、不覆盖部分新快照）。

import (
	"fmt"
	"strings"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/trdcommon"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// ---- 代码格式：系统统一 "US.AAPL"（市场前缀 + 点 + 券商代码）----

func joinCode(market, code string) string { return market + "." + code }

func splitCode(full string) (market, code string, err error) {
	i := strings.IndexByte(full, '.')
	if i <= 0 || i == len(full)-1 {
		return "", "", fmt.Errorf("opend: 代码格式应为 <市场>.<代码>（如 US.AAPL），got %q", full)
	}
	return full[:i], full[i+1:], nil
}

// ---- 枚举映射 ----

func trdEnvString(v int32) string {
	switch trdcommon.TrdEnv(v) {
	case trdcommon.TrdEnv_TrdEnv_Simulate:
		return "SIMULATE"
	case trdcommon.TrdEnv_TrdEnv_Real:
		return "REAL"
	default:
		return fmt.Sprintf("ENV_%d", v)
	}
}

func trdEnvEnum(s string) (int32, error) {
	switch s {
	case "SIMULATE":
		return int32(trdcommon.TrdEnv_TrdEnv_Simulate), nil
	case "REAL":
		return int32(trdcommon.TrdEnv_TrdEnv_Real), nil
	default:
		return 0, fmt.Errorf("opend: 未知交易环境 %q", s)
	}
}

func accTypeString(v int32) string {
	switch trdcommon.TrdAccType(v) {
	case trdcommon.TrdAccType_TrdAccType_Cash:
		return "CASH"
	case trdcommon.TrdAccType_TrdAccType_Margin:
		return "MARGIN"
	default:
		return "UNKNOWN"
	}
}

// simAccTypeStockAndOption：官方 Futu API v10.10 定义的
// SimAccType_StockAndOption。本仓库锁定的 ftapi4go 生成代码
// （FTAPIProtoFiles_9.0.5008）枚举只到 3，没有此常量；真实 OpenD 验收
// （2026-09-01，Win11 + OpenD v10.10）证实美股保证金模拟账户在线路上
// 返回 4，故按官方文档显式映射。
// https://openapi.futunn.com/futu-api-doc/en/trade/get-acc-list.html
const simAccTypeStockAndOption int32 = 4

func simAccTypeString(v int32) string {
	switch v {
	case int32(trdcommon.SimAccType_SimAccType_Stock):
		return "STOCK"
	case int32(trdcommon.SimAccType_SimAccType_Option):
		return "OPTION"
	case int32(trdcommon.SimAccType_SimAccType_Futures):
		return "FUTURES"
	case simAccTypeStockAndOption:
		return "STOCK_AND_OPTION"
	default:
		return ""
	}
}

func accStatusString(v int32) string {
	switch trdcommon.TrdAccStatus(v) {
	case trdcommon.TrdAccStatus_TrdAccStatus_Active:
		return "ACTIVE"
	case trdcommon.TrdAccStatus_TrdAccStatus_Disabled:
		return "DISABLED"
	default:
		return fmt.Sprintf("STATUS_%d", v)
	}
}

func trdMarketString(v int32) string {
	switch trdcommon.TrdMarket(v) {
	case trdcommon.TrdMarket_TrdMarket_HK:
		return "HK"
	case trdcommon.TrdMarket_TrdMarket_US:
		return "US"
	case trdcommon.TrdMarket_TrdMarket_CN:
		return "CN"
	case trdcommon.TrdMarket_TrdMarket_SG:
		return "SG"
	default:
		// 保留原始证据，不静默丢弃未知市场
		return fmt.Sprintf("MARKET_%d", v)
	}
}

func trdSecMarketString(v int32) (string, error) {
	switch trdcommon.TrdSecMarket(v) {
	case trdcommon.TrdSecMarket_TrdSecMarket_US:
		return "US", nil
	case trdcommon.TrdSecMarket_TrdSecMarket_HK:
		return "HK", nil
	case trdcommon.TrdSecMarket_TrdSecMarket_SG:
		return "SG", nil
	default:
		return "", fmt.Errorf("opend: 未知证券市场枚举 %d", v)
	}
}

func currencyString(v int32) string {
	if name, ok := map[trdcommon.Currency]string{
		trdcommon.Currency_Currency_HKD: "HKD",
		trdcommon.Currency_Currency_USD: "USD",
		trdcommon.Currency_Currency_CNH: "CNH",
		trdcommon.Currency_Currency_JPY: "JPY",
		trdcommon.Currency_Currency_SGD: "SGD",
		trdcommon.Currency_Currency_AUD: "AUD",
		trdcommon.Currency_Currency_CAD: "CAD",
		trdcommon.Currency_Currency_MYR: "MYR",
	}[trdcommon.Currency(v)]; ok {
		return name
	}
	return "UNKNOWN"
}

// qotMarketEnum 系统市场前缀 → 行情市场枚举。
// 注意：SG 枚举映射仅用于自选列表解码与标识归一；行情/K线/资金流调用方必须先检查
// provider.MarketQuoteCapability(market) == supported，严禁向 OpenD 发送不受支持的 SG 行情请求。
func qotMarketEnum(market string) (int32, error) {
	switch market {
	case "US":
		return int32(qotcommon.QotMarket_QotMarket_US_Security), nil
	case "HK":
		return int32(qotcommon.QotMarket_QotMarket_HK_Security), nil
	case "SG":
		return int32(qotcommon.QotMarket_QotMarket_SG_Security), nil
	default:
		return 0, fmt.Errorf("opend: 不支持的行情市场 %q", market)
	}
}

func qotMarketString(v int32) (string, error) {
	switch qotcommon.QotMarket(v) {
	case qotcommon.QotMarket_QotMarket_US_Security:
		return "US", nil
	case qotcommon.QotMarket_QotMarket_HK_Security:
		return "HK", nil
	case qotcommon.QotMarket_QotMarket_SG_Security:
		return "SG", nil
	default:
		return "", fmt.Errorf("opend: 未知行情市场枚举 %d", v)
	}
}

// ---- pb → 领域类型 ----

func accountFromPB(a *trdcommon.TrdAcc) provider.Account {
	auth := make([]string, 0, len(a.GetTrdMarketAuthList()))
	for _, m := range a.GetTrdMarketAuthList() {
		auth = append(auth, trdMarketString(m))
	}
	return provider.Account{
		AccStatusPresent: a != nil && a.AccStatus != nil,
		AccountID:        fmt.Sprintf("%d", a.GetAccID()),
		TrdEnv:           trdEnvString(a.GetTrdEnv()),
		AccType:          accTypeString(a.GetAccType()),
		SimAccType:       simAccTypeString(a.GetSimAccType()),
		TrdMarketAuth:    auth,
		AccStatus:        accStatusString(a.GetAccStatus()),
	}
}

// positionFromPB 转换一条持仓。任一数值拒绝转换（NaN/Inf/超范围）或持仓
// 方向未知即返回错误——调用方必须放弃整个批次。
//
// 方向语义（pb positionSide 为必填字段）：Long → 正数量；Short → 负数量
// （盈亏公式对两个方向自然成立）；Unknown/其他 → 拒绝（方向不明无法算账）。
// 成本语义（pb costPrice 为可选字段，官方注释"没传代表此值无效"）：
// 缺失 → nil（诚实的未知），绝不当 0 处理。
func positionFromPB(p *trdcommon.Position) (provider.Position, error) {
	market, err := trdSecMarketString(p.GetSecMarket())
	if err != nil {
		return provider.Position{}, fmt.Errorf("持仓 %s: %w", p.GetCode(), err)
	}
	qty, err := money.FromFloat64(p.GetQty())
	if err != nil {
		return provider.Position{}, fmt.Errorf("持仓 %s qty=%v: %w", p.GetCode(), p.GetQty(), err)
	}
	switch trdcommon.PositionSide(p.GetPositionSide()) {
	case trdcommon.PositionSide_PositionSide_Long:
		// 多头：数量保持为正
	case trdcommon.PositionSide_PositionSide_Short:
		qty = -qty // 空头：负数量编码方向
	default:
		return provider.Position{}, fmt.Errorf("持仓 %s: 未知持仓方向 %d（拒绝按多头冒算）",
			p.GetCode(), p.GetPositionSide())
	}
	var cost *money.Micros
	if p.CostPrice != nil {
		c, err := money.FromFloat64(p.GetCostPrice())
		if err != nil {
			return provider.Position{}, fmt.Errorf("持仓 %s cost=%v: %w", p.GetCode(), p.GetCostPrice(), err)
		}
		cost = &c
	}
	cur, err := money.FromFloat64(p.GetPrice())
	if err != nil {
		return provider.Position{}, fmt.Errorf("持仓 %s price=%v: %w", p.GetCode(), p.GetPrice(), err)
	}
	return provider.Position{
		Market:       market,
		Code:         joinCode(market, p.GetCode()),
		Name:         p.GetName(),
		Qty:          qty,
		CostPrice:    cost,
		CurrentPrice: cur,
		Currency:     currencyString(p.GetCurrency()),
	}, nil
}

// quoteFromPB 转换一条基础报价。价格拒绝转换即返回错误（批次失败）；
// 时间解析失败不算批次失败——诚实降级为 nil/unknown（Brief 时间契约）。
func quoteFromPB(q *qotcommon.BasicQot) (provider.Quote, error) {
	sec := q.GetSecurity()
	market, err := qotMarketString(sec.GetMarket())
	if err != nil {
		return provider.Quote{}, fmt.Errorf("报价 %s: %w", sec.GetCode(), err)
	}
	price, err := money.FromFloat64(q.GetCurPrice())
	if err != nil {
		return provider.Quote{}, fmt.Errorf("报价 %s curPrice=%v: %w", sec.GetCode(), q.GetCurPrice(), err)
	}
	asOf, src := provider.ParseQuoteTime(q.GetUpdateTimestamp(), q.GetUpdateTime(), market)
	return provider.Quote{
		Code:            joinCode(market, sec.GetCode()),
		CurPrice:        price,
		QuoteAsOf:       asOf,
		QuoteTimeSource: src,
		Suspended:       q.GetIsSuspended(),
	}, nil
}

// MarketStateName 把 GetGlobalState 的市场状态枚举映射为稳定字符串。
// 未知值保留 STATE_<n>，不猜测盘前/盘后。
func MarketStateName(v int32) string {
	if name, ok := qotcommon.QotMarketState_name[v]; ok {
		return name
	}
	return fmt.Sprintf("STATE_%d", v)
}
