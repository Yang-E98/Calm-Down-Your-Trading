// Package provider 定义券商数据源的最小架构边界（BRIEF-20260827 v5 §2 C1）。
//
// 上层（portfolio/server）只依赖本包接口与领域类型，不接触 OpenD 的
// protobuf 细节；internal/opend 是首个（当前唯一的）adapter 实现。
// 好处：Phase 4 引入下单、或未来更换券商时，上层代码与测试不需要重写；
// 单元测试可以用假 provider 注入故障。
//
// 领域类型中的金额/数量一律为 money.Micros 定点微单位；float64 → Micros
// 的转换（全系统唯一舍入点）发生在 adapter 内部，进入本包类型的数值
// 已经是安全的定点值。
package provider

import (
	"context"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
)

// Account 是券商账户身份（资格筛选与账户目录的数据源）。
// 字段值与 store.Account 的字符串约定一致（SIMULATE/REAL、ACTIVE/DISABLED、
// 市场权限 "US"/"HK" 等），由 adapter 从 pb 枚举映射。
type Account struct {
	// AccStatusPresent preserves proto2 presence for strict REAL research selection.
	// Existing simulated-account behavior does not depend on this evidence bit.
	AccStatusPresent bool     `json:"-"`
	AccountID        string   `json:"account_id"`
	TrdEnv           string   `json:"trd_env"`        // SIMULATE / REAL
	AccType          string   `json:"acc_type"`       // CASH / MARGIN / UNKNOWN
	SimAccType       string   `json:"sim_acc_type"`   // STOCK / OPTION / FUTURES / ...（仅模拟账户有意义）
	TrdMarketAuth    []string `json:"trdmarket_auth"` // 可交易市场，如 ["US","HK"]
	AccStatus        string   `json:"acc_status"`     // ACTIVE / DISABLED
}

// Position 是一条券商持仓（已完成定点转换；不含盈亏——盈亏由 portfolio
// 在定点域用 checked 运算计算，不信任券商的 float 盈亏字段）。
//
// 方向编码：空头以负 Qty 表示（券商 positionSide=Short + 正数量 → 取负）。
// 盈亏公式 (现价−成本)×数量 对多空两个方向自然成立；未知方向在 adapter
// 层整批拒绝。
//
// CostPrice 可为 nil：官方 pb 注释明确 costPrice 为可选字段、"没传代表
// 此值无效"——成本未知时诚实置 nil，绝不冒充 0（否则会显示假盈利）。
type Position struct {
	Market       string        `json:"market"` // 如 US
	Code         string        `json:"code"`   // 如 US.AAPL（系统统一格式：市场前缀+代码）
	Name         string        `json:"name"`
	Qty          money.Micros  `json:"qty"`           // 负数 = 空头
	CostPrice    *money.Micros `json:"cost_price"`    // nil = 券商未提供有效成本
	CurrentPrice money.Micros  `json:"current_price"` // 持仓接口自带的市价（无观察时间）
	Currency     string        `json:"currency"`
}

// Quote 是一条基础报价（已完成定点转换与券商时间解析）。
type Quote struct {
	Code            string       `json:"code"` // US.AAPL
	CurPrice        money.Micros `json:"cur_price"`
	QuoteAsOf       *time.Time   `json:"quote_as_of"`       // UTC；无法诚实确定时为 nil
	QuoteTimeSource string       `json:"quote_time_source"` // broker / unknown
	Suspended       bool         `json:"suspended,omitempty"`
}

// Funds 是账户资金概览（Phase 1 仅实现获取；API 展示留待后续）。
type Funds struct {
	Currency    string       `json:"currency"`
	TotalAssets money.Micros `json:"total_assets"`
	Cash        money.Micros `json:"cash"`
	MarketVal   money.Micros `json:"market_val"`
}

// QuoteTimeSourceBroker / Unknown 是 Quote.QuoteTimeSource 的取值。
const (
	QuoteTimeSourceBroker  = "broker"
	QuoteTimeSourceUnknown = "unknown"
)

// EligibleUSSimStock 是 Phase 1 账户资格的**唯一共享判定**（portfolio 与
// opendcheck 共用，杜绝两处漂移）：SIMULATE + ACTIVE + 市场权限含 US +
// 具备美股股票交易能力。
//
// 股票能力精确接受 STOCK 与 STOCK_AND_OPTION 两种模拟账户类型——真实
// OpenD 验收（2026-09-01）证实美股保证金模拟账户的 simAccType 为官方
// v10.10 定义的 StockAndOption(4)。OPTION、FUTURES、空值与一切未知
// 未来取值一律拒绝（fail-closed，绝不宽泛放行）。
func EligibleUSSimStock(trdEnv, accStatus, simAccType string, marketAuth []string) bool {
	if trdEnv != "SIMULATE" || accStatus != "ACTIVE" {
		return false
	}
	if simAccType != "STOCK" && simAccType != "STOCK_AND_OPTION" {
		return false
	}
	for _, m := range marketAuth {
		if m == "US" {
			return true
		}
	}
	return false
}

// AccountProvider 提供账户身份与持仓数据。
type AccountProvider interface {
	// Accounts 返回全部交易账户。返回 nil error 即表示响应完整成功——
	// 调用方可据此整表替换账户目录；任何失败必须返回 error 而不是部分列表。
	Accounts(ctx context.Context) ([]Account, error)
	// Positions 返回指定账户的美股持仓。批次内任一标的定点转换失败时
	// 整批返回 error（不产出部分批次）——部分失败语义见 Brief §2。
	Positions(ctx context.Context, accountID string, trdEnv string) ([]Position, error)
	// Funds 返回账户资金概览。
	Funds(ctx context.Context, accountID string, trdEnv string) (Funds, error)
}

// QuoteProvider 提供行情报价。
type QuoteProvider interface {
	// Subscribe 订阅基础报价（Qot_GetBasicQot 要求先订阅）。幂等。
	Subscribe(ctx context.Context, codes []string) error
	// Unsubscribe 反订阅基础报价。调用方必须遵守「订阅后至少一分钟」持有窗。
	Unsubscribe(ctx context.Context, codes []string) error
	// BasicQuotes 返回一批标的的基础报价。批次内任一标的定点转换失败时
	// 整批返回 error；时间解析失败不算批次失败（诚实降级为 nil/unknown）。
	BasicQuotes(ctx context.Context, codes []string) ([]Quote, error)
}

// Broker 是完整的券商数据面（OpenD adapter 实现本接口）。
type Broker interface {
	AccountProvider
	QuoteProvider
}

// OrderRequest 是下单参数占位类型：字段由 Phase 4 Decision Brief 评审
// 定案后补充，在此之前保持为空，避免未经设计评审就固化下单契约。
type OrderRequest struct{}

// OrderExecutor 是下单执行边界。Phase 1–3 只定义接口、绝不实现——
// 任何自动下单代码路径都违反安全红线（AGENTS.md §9.4）；Phase 4 的实现
// 必须走独立设计评审 + 用户显式批准，且实盘永远要求人工确认。
type OrderExecutor interface {
	PlaceOrder(ctx context.Context, req OrderRequest) error
}
