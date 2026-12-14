// Package research构建无持久化、无订阅、无外发的只读研究上下文。
package research

import (
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"time"
)

// 所有外发字段显式列举，不嵌入provider或protobuf对象。
type Item struct {
	Market                string        `json:"market"`
	Code                  string        `json:"code"`
	Name                  string        `json:"name"`
	Side                  string        `json:"side"`
	Qty                   money.Micros  `json:"qty"`
	CostPrice             *money.Micros `json:"cost_price"`
	CurrentPrice          money.Micros  `json:"current_price"`
	Currency              string        `json:"currency"`
	PLValue               *money.Micros `json:"pl_value"`
	PLRatio               *money.Micros `json:"pl_ratio"`
	MarketValue           *money.Micros `json:"market_value"`
	PortfolioWeight       *money.Micros `json:"portfolio_weight_as_of"`
	USBookWeight          *money.Micros `json:"us_book_weight_as_of"`
	QuoteAsOf             *time.Time    `json:"quote_as_of"`
	QuoteTimeSource       string        `json:"quote_time_source"`
	InstrumentType        string        `json:"instrument_type"`
	InstrumentEvidence    string        `json:"instrument_evidence"`
	InstrumentRetrievedAt *time.Time    `json:"instrument_retrieved_at"`
	Reason                string        `json:"reason,omitempty"`
}

type Funds struct {
	Status         string        `json:"status"`
	Reason         string        `json:"reason,omitempty"`
	Currency       *string       `json:"currency"`
	TotalAssets    *money.Micros `json:"total_assets"`
	Cash           *money.Micros `json:"cash"`
	MarketVal      *money.Micros `json:"market_val"`
	CurrencyBasis  string        `json:"currency_basis"`
	ValuationBasis string        `json:"funds_valuation_basis"`
	CashBasis      string        `json:"cash_basis"`
	CashReason     string        `json:"cash_reason,omitempty"`
	RetrievedAt    *time.Time    `json:"retrieved_at"`
}

type Coverage struct {
	Scope  string `json:"scope"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type WeightBasis struct {
	WeightBasis         string `json:"weight_basis"`
	DenominatorScope    string `json:"denominator_scope"`
	DenominatorCurrency string `json:"denominator_currency"`
	ValuationBasis      string `json:"valuation_basis"`
	Reason              string `json:"reason,omitempty"`
}

type Context struct {
	Status               string      `json:"status"`
	TrdEnv               string      `json:"trd_env"`
	AccType              string      `json:"acc_type"`
	Source               string      `json:"source"`
	Stale                bool        `json:"stale"`
	PriceTimeQuality     string      `json:"price_time_quality"`
	Funds                Funds       `json:"funds"`
	Items                []Item      `json:"items"`
	HoldingsRetrievedAt  *time.Time  `json:"holdings_retrieved_at"`
	HoldingsCoverage     Coverage    `json:"holdings_coverage"`
	ValuationCoverage    string      `json:"valuation_coverage"`
	PortfolioWeightBasis WeightBasis `json:"portfolio_weight_basis"`
	USBookWeightBasis    WeightBasis `json:"us_book_weight_basis"`

	// resolvedAccountID 仅供进程内同账户快照绑定与代际隔离使用，严禁序列化到对外 JSON（0 PII）。
	resolvedAccountID string
}

// ResolvedAccountID 返回本次研究上下文在进程内已验证绑定的实盘账户 ID（不参与 JSON 序列化）。
func (c *Context) ResolvedAccountID() string {
	if c == nil {
		return ""
	}
	return c.resolvedAccountID
}

// Failure只携带代码常量，不能包装上游错误或身份；definitiveIdentity 仅供进程内区分明确身份拒绝与暂时读取故障。
type Failure struct {
	Code               string
	definitiveIdentity bool
}

func (e *Failure) Error() string { return e.Code }

// IsDefinitiveIdentityFailure 报告该失败是否来自明确无合格实盘账户、多账户歧义或响应身份不符（禁止回退历史单快照猜账户）。
func (e *Failure) IsDefinitiveIdentityFailure() bool {
	return e != nil && e.definitiveIdentity
}

func failure(code string) error           { return &Failure{Code: code} }
func definitiveFailure(code string) error { return &Failure{Code: code, definitiveIdentity: true} }
