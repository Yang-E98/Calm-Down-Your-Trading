package analysis

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
)

const (
	KindDailyBaseline     = "daily_baseline"
	BaselinePromptVersion = "daily_baseline/v3"
	BaselineCode          = "US.PORTFOLIO"

	// BaselineLeaseDuration 是 M2 盘前组合研判的 5 分钟租约上限（显式登记放宽对
	// 原 Phase 3A 统一 2 分钟约束的扩展，见 BRIEF-20261208 v2 §2-B）。不续租。
	BaselineLeaseDuration = 5 * time.Minute
)

// LeaseForKind 返回受支持任务类型的租约时长；未知 kind 一律显式拒绝。
func LeaseForKind(kind string) (time.Duration, bool) {
	switch kind {
	case KindDailyReport:
		return LeaseDuration, true
	case KindDailyBaseline, KindClosingEval:
		return BaselineLeaseDuration, true
	default:
		return 0, false
	}
}

// AllowedLeases 返回当前允许领取的全部已知 kind → lease 映射表。
func AllowedLeases() map[string]time.Duration {
	return map[string]time.Duration{
		KindDailyReport:   LeaseDuration,
		KindDailyBaseline: BaselineLeaseDuration,
	}
}

// ValidateTradingDate 校验可选的交易日幂等键（YYYY-MM-DD 有效日历日期）。
// 空串表示手动触发（不参与日唯一去重）；非空不得带空白或无效日历（如 2026-02-30）。
func ValidateTradingDate(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if strings.TrimSpace(s) != s || len(s) != 10 {
		return "", fmt.Errorf("trading_date 必须为严格 YYYY-MM-DD 格式: %q", s)
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Format("2006-01-02") != s {
		return "", fmt.Errorf("trading_date 非法日历日期: %q", s)
	}
	return s, nil
}

// ---- 全嵌套独立白名单投影类型（绝不嵌入 research.*，防上游未来加字段静默外泄）----

type BaselineCoverage struct {
	Scope  string `json:"scope"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type BaselineWeightBasis struct {
	WeightBasis         string `json:"weight_basis"`
	DenominatorScope    string `json:"denominator_scope"`
	DenominatorCurrency string `json:"denominator_currency"`
	ValuationBasis      string `json:"valuation_basis"`
	Reason              string `json:"reason,omitempty"`
}

type BaselineFunds struct {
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

type BaselineItem struct {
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

// BaselineSnapshot 是经显式逐字段投影后的白名单组合上下文（严格对齐
// ADR-20260917-research-field-allowlist-v1 + Issue #8 v3；绝不含 account_id）。
type BaselineSnapshot struct {
	Status               string              `json:"status"`
	TrdEnv               string              `json:"trd_env"`
	AccType              string              `json:"acc_type"`
	Source               string              `json:"source"`
	Stale                bool                `json:"stale"`
	PriceTimeQuality     string              `json:"price_time_quality"`
	Funds                BaselineFunds       `json:"funds"`
	Items                []BaselineItem      `json:"items"`
	HoldingsRetrievedAt  *time.Time          `json:"holdings_retrieved_at"`
	HoldingsCoverage     BaselineCoverage    `json:"holdings_coverage"`
	ValuationCoverage    string              `json:"valuation_coverage"`
	PortfolioWeightBasis BaselineWeightBasis `json:"portfolio_weight_basis"`
	USBookWeightBasis    BaselineWeightBasis `json:"us_book_weight_basis"`
}

// BaselinePayload 是写入 daily_baseline 输入文件并返回给执行器的全部内容。
type BaselinePayload struct {
	SchemaVersion    int                      `json:"schema_version"`
	TaskID           string                   `json:"task_id"`
	Kind             string                   `json:"kind"`
	Market           string                   `json:"market"`
	Code             string                   `json:"code"`
	TradingDate      string                   `json:"trading_date,omitempty"`
	AsOf             time.Time                `json:"as_of"`
	Deadline         time.Time                `json:"deadline"`
	PromptVersion    string                   `json:"prompt_version"`
	Portfolio        BaselineSnapshot         `json:"portfolio"`
	MarketContext    *market.Snapshot         `json:"market_context,omitempty"`
	HistoricalMemory *HistoricalMemoryContext `json:"historical_memory,omitempty"`
}

// ProjectBaselineContext 把 research.Context 逐字段拷贝为独立的白名单投影。
// 空仓归一为非 nil 空切片（JSON 输出 [] 而非 null）；所有指针深拷贝；缺失值绝不补零。
func ProjectBaselineContext(src *research.Context) (BaselineSnapshot, error) {
	if src == nil {
		return BaselineSnapshot{}, errors.New("research context is nil")
	}
	items := make([]BaselineItem, 0, len(src.Items))
	for _, it := range src.Items {
		items = append(items, BaselineItem{
			Market:                it.Market,
			Code:                  it.Code,
			Name:                  it.Name,
			Side:                  it.Side,
			Qty:                   it.Qty,
			CostPrice:             cloneMicros(it.CostPrice),
			CurrentPrice:          it.CurrentPrice,
			Currency:              it.Currency,
			PLValue:               cloneMicros(it.PLValue),
			PLRatio:               cloneMicros(it.PLRatio),
			MarketValue:           cloneMicros(it.MarketValue),
			PortfolioWeight:       cloneMicros(it.PortfolioWeight),
			USBookWeight:          cloneMicros(it.USBookWeight),
			QuoteAsOf:             cloneTime(it.QuoteAsOf),
			QuoteTimeSource:       it.QuoteTimeSource,
			InstrumentType:        it.InstrumentType,
			InstrumentEvidence:    it.InstrumentEvidence,
			InstrumentRetrievedAt: cloneTime(it.InstrumentRetrievedAt),
			Reason:                it.Reason,
		})
	}
	return BaselineSnapshot{
		Status:           src.Status,
		TrdEnv:           src.TrdEnv,
		AccType:          src.AccType,
		Source:           src.Source,
		Stale:            src.Stale,
		PriceTimeQuality: src.PriceTimeQuality,
		Funds: BaselineFunds{
			Status:         src.Funds.Status,
			Reason:         src.Funds.Reason,
			Currency:       cloneString(src.Funds.Currency),
			TotalAssets:    cloneMicros(src.Funds.TotalAssets),
			Cash:           cloneMicros(src.Funds.Cash),
			MarketVal:      cloneMicros(src.Funds.MarketVal),
			CurrencyBasis:  src.Funds.CurrencyBasis,
			ValuationBasis: src.Funds.ValuationBasis,
			CashBasis:      src.Funds.CashBasis,
			CashReason:     src.Funds.CashReason,
			RetrievedAt:    cloneTime(src.Funds.RetrievedAt),
		},
		Items:               items,
		HoldingsRetrievedAt: cloneTime(src.HoldingsRetrievedAt),
		HoldingsCoverage: BaselineCoverage{
			Scope:  src.HoldingsCoverage.Scope,
			Status: src.HoldingsCoverage.Status,
			Reason: src.HoldingsCoverage.Reason,
		},
		ValuationCoverage: src.ValuationCoverage,
		PortfolioWeightBasis: BaselineWeightBasis{
			WeightBasis:         src.PortfolioWeightBasis.WeightBasis,
			DenominatorScope:    src.PortfolioWeightBasis.DenominatorScope,
			DenominatorCurrency: src.PortfolioWeightBasis.DenominatorCurrency,
			ValuationBasis:      src.PortfolioWeightBasis.ValuationBasis,
			Reason:              src.PortfolioWeightBasis.Reason,
		},
		USBookWeightBasis: BaselineWeightBasis{
			WeightBasis:         src.USBookWeightBasis.WeightBasis,
			DenominatorScope:    src.USBookWeightBasis.DenominatorScope,
			DenominatorCurrency: src.USBookWeightBasis.DenominatorCurrency,
			ValuationBasis:      src.USBookWeightBasis.ValuationBasis,
			Reason:              src.USBookWeightBasis.Reason,
		},
	}, nil
}

func cloneMicros(p *money.Micros) *money.Micros {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTime(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneString(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
