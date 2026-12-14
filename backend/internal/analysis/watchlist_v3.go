package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	SchemaVersionV3                    = 3
	BaselinePromptVersionV5            = "daily_baseline/v5"
	MaxBaselineV3InputBytes            = 64 << 10 // 65536 bytes (64 KiB 硬上限，BRIEF-20261209-M5 v4 §6.6)
	MaxWatchlistAnalysisSymbols        = 25
	ProbBasisLLMSubjectiveUncalibrated = "llm_subjective_uncalibrated"

	RatingStrongBuy  = "STRONG_BUY"
	RatingBuy        = "BUY"
	RatingNeutral    = "NEUTRAL"
	RatingSell       = "SELL"
	RatingStrongSell = "STRONG_SELL"
	RatingAbstain    = "ABSTAIN"
)

var validM5Ratings = map[string]bool{
	RatingStrongBuy:  true,
	RatingBuy:        true,
	RatingNeutral:    true,
	RatingSell:       true,
	RatingStrongSell: true,
	RatingAbstain:    true,
}

// BaselineV3CoverageStats 是 §6.6 要求的可机检覆盖与裁剪预算统计。
type BaselineV3CoverageStats struct {
	TotalWatchlist     int      `json:"total_watchlist"`
	SupportedUSCount   int      `json:"supported_us_count"`
	UnsupportedSGCount int      `json:"unsupported_sg_count"`
	LLMIncludedUSCount int      `json:"llm_included_us_count"`
	TruncatedUSCodes   []string `json:"truncated_us_codes"`
	PayloadBytes       int      `json:"payload_bytes"`
}

// BaselineV3MacroSummary 汇总公开宏观与基准行情（0 隐私数据）。
type BaselineV3MacroSummary struct {
	SPYCurPrice  string  `json:"spy_cur_price,omitempty"`
	SPYLatestBar string  `json:"spy_latest_bar_date,omitempty"`
	SPYLatestRaw string  `json:"spy_latest_raw_close,omitempty"`
	QQQChangePct *string `json:"qqq_change_pct,omitempty"`
	VIXClose     *string `json:"vix_close,omitempty"`
	UST10Y       *string `json:"ust_10y,omitempty"`
	Spread10Y2Y  *string `json:"spread_10y_2y,omitempty"`
	HYOAS        *string `json:"hy_oas,omitempty"`
	RealYield10Y *string `json:"real_yield_10y,omitempty"`
}

// BaselineV3SafetySummary 是 Go 端预先算好的单股安全门与核心 TTM 财务摘要（§6.6）。
type BaselineV3SafetySummary struct {
	SafetyStatus        string   `json:"safety_status"`
	SafetyFlags         []string `json:"safety_flags"`
	ReportingCurrency   string   `json:"reporting_currency,omitempty"`
	LatestForm          string   `json:"latest_form,omitempty"`
	LatestPeriodEnd     string   `json:"latest_period_end,omitempty"`
	RevenueTTM          *string  `json:"revenue_ttm,omitempty"`
	RevenueYoYPct       *string  `json:"revenue_yoy_pct,omitempty"`
	OperatingMarginPct  *string  `json:"operating_margin_pct,omitempty"`
	TTMOCF              *string  `json:"ttm_ocf,omitempty"`
	TTMCapEx            *string  `json:"ttm_capex,omitempty"`
	VerifiedSBC         *string  `json:"verified_sbc,omitempty"`
	EconomicFCF         *string  `json:"economic_fcf,omitempty"`
	EconomicFCFYieldPct *string  `json:"economic_fcf_yield_pct,omitempty"`
	SBCPctRevenue       *string  `json:"sbc_pct_revenue,omitempty"`
	NetCash             *string  `json:"net_cash,omitempty"`
	DilutedSharesYoYPct *string  `json:"diluted_shares_yoy_pct,omitempty"`
}

// BaselineV3PriceVolumeFlowSummary 是 Go 端预先算好的完成盘量价与分档资金流摘要（§6.3/§6.4/§6.6）。
type BaselineV3PriceVolumeFlowSummary struct {
	PriceHistoryStatus string  `json:"price_history_status"`
	BarCount           int     `json:"bar_count"`
	LatestBarDate      string  `json:"latest_bar_date,omitempty"`
	LatestRawClose     *string `json:"latest_raw_close,omitempty"`
	CurPrice           *string `json:"cur_price,omitempty"`
	PreMarketChangePct *string `json:"premarket_change_pct,omitempty"`
	Ret1DPct           *string `json:"ret_1d_pct,omitempty"`
	Ret5DPct           *string `json:"ret_5d_pct,omitempty"`
	Ret21DPct          *string `json:"ret_21d_pct,omitempty"`
	Ret63DPct          *string `json:"ret_63d_pct,omitempty"`
	RV20Pct            *string `json:"rv20_pct,omitempty"`
	VolRatio20D        *string `json:"vol_ratio_20d,omitempty"`
	PETTM              *string `json:"pe_ttm,omitempty"`
	FlowState          string  `json:"flow_state"`
	FlowSourceKind     string  `json:"flow_source_kind"`
	FlowTradingDate    string  `json:"flow_trading_date,omitempty"`
	FlowSampledAt      string  `json:"flow_sampled_at,omitempty"`
	FlowIsStale        bool    `json:"flow_is_stale"`
	PanicReboundStatus string  `json:"panic_rebound_status"`
	PostCloseNewShock  bool    `json:"post_close_new_shock"`
}

// BaselineV3EventBrief 是单条去重后的一手 SEC 申报或关键新闻摘要（最多 4 条/股）。
type BaselineV3EventBrief struct {
	Kind      string   `json:"kind"` // sec | earnings | news
	DateOrAt  string   `json:"date_or_at"`
	FormOrSrc string   `json:"form_or_src,omitempty"`
	Items     []string `json:"items,omitempty"`
	Headline  string   `json:"headline"`
}

// BaselineV3SymbolInput 是发给 v3 执行器的单只美股紧凑上下文（零 account_id/股数/成本价/美元金额）。
type BaselineV3SymbolInput struct {
	Code                   string                           `json:"code"`
	Name                   string                           `json:"name,omitempty"`
	InstrumentSubtype      string                           `json:"instrument_subtype"`
	MarketSupportStatus    string                           `json:"market_support_status"`
	IsHeld                 bool                             `json:"is_held"`
	NAVWeightPct           *string                          `json:"nav_weight_pct,omitempty"`
	SafetySummary          BaselineV3SafetySummary          `json:"safety_summary"`
	PriceVolumeFlowSummary BaselineV3PriceVolumeFlowSummary `json:"price_volume_flow_summary"`
	Events                 []BaselineV3EventBrief           `json:"events"`
}

// BaselineV3UnsupportedSymbol 记录由 Go 端确定性处理的不支持行情标的（如 SG.D05, SG.C6L）。
type BaselineV3UnsupportedSymbol struct {
	Code                string `json:"code"`
	Market              string `json:"market"`
	Name                string `json:"name,omitempty"`
	InstrumentSubtype   string `json:"instrument_subtype"`
	MarketSupportStatus string `json:"market_support_status"`
}

// BaselineV3Payload 是 M5 daily_baseline/v5（schema_version=3）的完整输入载荷（硬上限 <= 64 KiB）。
type BaselineV3Payload struct {
	SchemaVersion      int                           `json:"schema_version"`
	TaskID             string                        `json:"task_id"`
	Kind               string                        `json:"kind"`
	Market             string                        `json:"market"`
	Code               string                        `json:"code"`
	TradingDate        string                        `json:"trading_date,omitempty"`
	AsOf               time.Time                     `json:"as_of"`
	Deadline           time.Time                     `json:"deadline"`
	PromptVersion      string                        `json:"prompt_version"`
	UntrustedInputText bool                          `json:"untrusted_external_text"`
	CoverageStats      BaselineV3CoverageStats       `json:"coverage_stats"`
	Macro              BaselineV3MacroSummary        `json:"macro"`
	WatchlistSymbols   []BaselineV3SymbolInput       `json:"watchlist_symbols"`
	UnsupportedSymbols []BaselineV3UnsupportedSymbol `json:"unsupported_symbols,omitempty"`
	HistoricalMemory   *HistoricalMemoryContext      `json:"historical_memory,omitempty"`
}

// WatchlistSignalV3 是执行器在 ReportV3 中对单只美股自选标的返回的结构化信号与五维理由。
type WatchlistSignalV3 struct {
	Code                  string              `json:"code"`
	Rating                string              `json:"rating"` // STRONG_BUY | BUY | NEUTRAL | SELL | STRONG_SELL | ABSTAIN
	Forecasts             []HorizonForecastV2 `json:"forecasts"`
	FundamentalRationale  string              `json:"fundamental_rationale"`
	FlowVolumeEvidence    string              `json:"flow_volume_evidence"`
	SafetyAndCrowdingNote string              `json:"safety_and_crowding_note"`
	CounterCase           string              `json:"counter_case"`
	InvalidationCondition string              `json:"invalidation_condition"`
}

// ReportV3 完整保留顶层 v1 Report 全部同名同类型字段（确保回滚至 M4B 4dd9281 后 GET /reports/{id} 仍返回 200 OK），
// 同时携带持仓论点 holding_views[] 与全池关注信号 watchlist_signals[]。
type ReportV3 struct {
	Summary          string              `json:"summary"`
	Detail           string              `json:"detail"`
	Stance           string              `json:"stance"`
	Reasons          []string            `json:"reasons,omitempty"`
	Sources          []Source            `json:"sources"`
	DataAsOf         string              `json:"data_as_of,omitempty"`
	Unknowns         []string            `json:"unknowns,omitempty"`
	Invalidation     string              `json:"invalidation"`
	InsufficientData bool                `json:"insufficient_data"`
	HoldingViews     []HoldingViewV2     `json:"holding_views,omitempty"`
	WatchlistSignals []WatchlistSignalV3 `json:"watchlist_signals"`
}

func (r ReportV3) ToV1() Report {
	return Report{
		Summary:          r.Summary,
		Detail:           r.Detail,
		Stance:           r.Stance,
		Reasons:          r.Reasons,
		Sources:          r.Sources,
		DataAsOf:         r.DataAsOf,
		Unknowns:         r.Unknowns,
		Invalidation:     r.Invalidation,
		InsufficientData: r.InsufficientData,
	}
}

// ValidateReportV3 严格校验 M5 ReportV3 结构与概率边界。
func ValidateReportV3(r ReportV3) error {
	if err := ValidateReport(r.ToV1()); err != nil {
		return err
	}
	// 复用 v2 对 holding_views 的严格校验（v3 允许 holding_views.forecasts.prob_basis 使用 llm_subjective_uncalibrated）
	if len(r.HoldingViews) > 0 {
		copiedViews := make([]HoldingViewV2, len(r.HoldingViews))
		for i, hv := range r.HoldingViews {
			hvCopy := hv
			fcsCopy := make([]HorizonForecastV2, len(hv.Forecasts))
			for j, fc := range hv.Forecasts {
				if fc.ProbBasis == ProbBasisLLMSubjectiveUncalibrated {
					fc.ProbBasis = ProbBasisSubjectiveAdjust
				}
				fcsCopy[j] = fc
			}
			hvCopy.Forecasts = fcsCopy
			copiedViews[i] = hvCopy
		}
		tmpV2 := ReportV2{
			Summary:          r.Summary,
			Detail:           r.Detail,
			Stance:           r.Stance,
			Reasons:          r.Reasons,
			Sources:          r.Sources,
			DataAsOf:         r.DataAsOf,
			Unknowns:         r.Unknowns,
			Invalidation:     r.Invalidation,
			InsufficientData: r.InsufficientData,
			HoldingViews:     copiedViews,
		}
		if err := ValidateReportV2(tmpV2); err != nil {
			return err
		}
	}

	seenSig := make(map[string]bool, len(r.WatchlistSignals))
	for i, ws := range r.WatchlistSignals {
		code, err := ValidateCode(ws.Code)
		if err != nil {
			return fmt.Errorf("watchlist_signals[%d].code 非法: %w", i, err)
		}
		if seenSig[code] {
			return fmt.Errorf("watchlist_signals 存在重复标的 %s", code)
		}
		seenSig[code] = true

		if !validM5Ratings[ws.Rating] {
			return fmt.Errorf("watchlist_signals[%d] (%s): 非法 rating=%q", i, code, ws.Rating)
		}
		if strings.TrimSpace(ws.FundamentalRationale) == "" ||
			strings.TrimSpace(ws.FlowVolumeEvidence) == "" ||
			strings.TrimSpace(ws.SafetyAndCrowdingNote) == "" ||
			strings.TrimSpace(ws.CounterCase) == "" ||
			strings.TrimSpace(ws.InvalidationCondition) == "" {
			return fmt.Errorf("watchlist_signals[%d] (%s): 五维理由与失效条件均不能为空", i, code)
		}

		if len(ws.Forecasts) != len(validHorizons) {
			return fmt.Errorf("watchlist_signals[%d] (%s): 必须完整提供 5/21/63 三个期限预测", i, code)
		}
		seenH := make(map[int]bool, 3)
		for j, fc := range ws.Forecasts {
			if !validHorizons[fc.HorizonTradingDays] {
				return fmt.Errorf("watchlist_signals[%d].forecasts[%d]: horizon_trading_days 必须为 5/21/63", i, j)
			}
			if seenH[fc.HorizonTradingDays] {
				return fmt.Errorf("watchlist_signals[%d] (%s): 重复 horizon=%d", i, code, fc.HorizonTradingDays)
			}
			seenH[fc.HorizonTradingDays] = true
			if err := validateOneM5Forecast(code, fc); err != nil {
				return fmt.Errorf("watchlist_signals[%d].forecasts[%d]: %w", i, j, err)
			}
		}
	}
	return nil
}

func validateOneM5Forecast(code string, fc HorizonForecastV2) error {
	switch fc.ForecastStatus {
	case ForecastInputAbstained:
		if fc.ProbOutperformSPY != nil && strings.TrimSpace(*fc.ProbOutperformSPY) != "" {
			return fmt.Errorf("%s/%dd: abstained_insufficient_data 不得携带 prob_outperform_spy", code, fc.HorizonTradingDays)
		}
		if strings.TrimSpace(fc.AbstainReason) == "" {
			return fmt.Errorf("%s/%dd: abstained_insufficient_data 必须填写 abstain_reason", code, fc.HorizonTradingDays)
		}
		return nil
	case ForecastInputQuantified:
		if fc.ProbOutperformSPY == nil {
			return fmt.Errorf("%s/%dd: quantified 必须填写 prob_outperform_spy", code, fc.HorizonTradingDays)
		}
		if _, ok := parseDiscreteProbabilityRat(strings.TrimSpace(*fc.ProbOutperformSPY)); !ok {
			return fmt.Errorf("%s/%dd: prob_outperform_spy %q 必须落在 0.05..0.95 的 0.05 离散网格上", code, fc.HorizonTradingDays, *fc.ProbOutperformSPY)
		}
		switch fc.ProbBasis {
		case ProbBasisLLMSubjectiveUncalibrated, ProbBasisUnverifiedNeutral, ProbBasisSubjectiveAdjust:
		default:
			return fmt.Errorf("%s/%dd: 非法 prob_basis=%q", code, fc.HorizonTradingDays, fc.ProbBasis)
		}
		hasP10 := fc.P10ExcessPct != nil && strings.TrimSpace(*fc.P10ExcessPct) != ""
		hasP50 := fc.P50ExcessPct != nil && strings.TrimSpace(*fc.P50ExcessPct) != ""
		hasP90 := fc.P90ExcessPct != nil && strings.TrimSpace(*fc.P90ExcessPct) != ""
		if hasP10 || hasP50 || hasP90 {
			if !(hasP10 && hasP50 && hasP90) {
				return fmt.Errorf("%s/%dd: p10/p50/p90 必须同时提供或同时为空", code, fc.HorizonTradingDays)
			}
			r10, ok10 := parseFiniteRat(*fc.P10ExcessPct)
			r50, ok50 := parseFiniteRat(*fc.P50ExcessPct)
			r90, ok90 := parseFiniteRat(*fc.P90ExcessPct)
			if !ok10 || !ok50 || !ok90 || r10.Cmp(r50) > 0 || r50.Cmp(r90) > 0 {
				return fmt.Errorf("%s/%dd: 分位数违反单调性 p10 <= p50 <= p90", code, fc.HorizonTradingDays)
			}
		}
		return nil
	default:
		return fmt.Errorf("%s/%dd: 非法 forecast_status=%q", code, fc.HorizonTradingDays, fc.ForecastStatus)
	}
}

// ClampWatchlistRating 执行 §6.5 正交强制降级矩阵（Go 服务端硬护栏，返回最终姿态、clamped_from 与 clamp_reason）。
func ClampWatchlistRating(
	proposed string,
	marketSupportStatus string,
	safetyStatus string,
	prob21D *big.Rat,
	postCloseNewShock bool,
	flowState string,
	panicStatus string,
) (finalRating, clampedFrom, clampReason string) {
	proposed = strings.ToUpper(strings.TrimSpace(proposed))
	if !validM5Ratings[proposed] {
		proposed = RatingAbstain
	}

	applyClamp := func(target, reason string) (string, string, string) {
		if target == proposed {
			return target, "", ""
		}
		return target, proposed, reason
	}

	// 1. 最高优先强制 ABSTAIN（不支持市场、覆盖未知、或 21D 概率缺失/弃权）
	if marketSupportStatus != provider.MarketCapabilitySupported {
		return applyClamp(RatingAbstain, "unsupported_market_by_opend")
	}
	if safetyStatus == market.SafetyStatusCoverageUnknown {
		return applyClamp(RatingAbstain, "safety_coverage_unknown")
	}
	if prob21D == nil {
		return applyClamp(RatingAbstain, "prob_21d_abstained_or_missing")
	}
	if proposed == RatingAbstain {
		return RatingAbstain, "", ""
	}

	r062, _ := new(big.Rat).SetString("0.62")
	r056, _ := new(big.Rat).SetString("0.56")
	r044, _ := new(big.Rat).SetString("0.44")
	r038, _ := new(big.Rat).SetString("0.38")

	// 2. safety_status == flag_present：即使非超跌且 p=0.65，严禁 BUY/STRONG_BUY，最高降为 NEUTRAL！
	if safetyStatus == market.SafetyStatusFlagPresent {
		switch proposed {
		case RatingStrongBuy, RatingBuy:
			if prob21D.Cmp(r044) <= 0 {
				return applyClamp(RatingSell, "safety_flag_present_and_low_prob")
			}
			return applyClamp(RatingNeutral, "safety_flag_present_cap_neutral")
		case RatingStrongSell:
			if prob21D.Cmp(r038) <= 0 {
				return RatingStrongSell, "", ""
			}
			if prob21D.Cmp(r044) <= 0 {
				return applyClamp(RatingSell, "prob_above_strong_sell_0.38")
			}
			return applyClamp(RatingNeutral, "prob_above_sell_0.44")
		case RatingSell:
			if prob21D.Cmp(r044) <= 0 {
				return RatingSell, "", ""
			}
			return applyClamp(RatingNeutral, "prob_above_sell_0.44")
		default:
			return RatingNeutral, "", ""
		}
	}

	// 3. safety_status == verified_clear
	hasStrongBuyFlowOrRebound := flowState == market.FlowStateTierDivergenceHypothesis ||
		flowState == market.FlowStateAccumulation ||
		flowState == market.FlowStateProxyAccumulation ||
		panicStatus == market.PanicStatusConfirmedReboundSetup

	switch proposed {
	case RatingStrongBuy:
		if prob21D.Cmp(r062) >= 0 && !postCloseNewShock && hasStrongBuyFlowOrRebound {
			return RatingStrongBuy, "", ""
		}
		if prob21D.Cmp(r056) >= 0 {
			if postCloseNewShock {
				return applyClamp(RatingBuy, "strong_buy_blocked_by_post_close_shock")
			}
			if prob21D.Cmp(r062) < 0 {
				return applyClamp(RatingBuy, "prob_below_strong_buy_0.62")
			}
			return applyClamp(RatingBuy, "strong_buy_missing_accumulation_flow")
		}
		if prob21D.Cmp(r044) > 0 {
			return applyClamp(RatingNeutral, "prob_below_buy_0.56")
		}
		return applyClamp(RatingSell, "prob_at_or_below_sell_0.44")

	case RatingBuy:
		if prob21D.Cmp(r056) >= 0 {
			return RatingBuy, "", ""
		}
		if prob21D.Cmp(r044) > 0 {
			return applyClamp(RatingNeutral, "prob_below_buy_0.56")
		}
		return applyClamp(RatingSell, "prob_at_or_below_sell_0.44")

	case RatingNeutral:
		return RatingNeutral, "", ""

	case RatingSell:
		if prob21D.Cmp(r044) <= 0 {
			return RatingSell, "", ""
		}
		return applyClamp(RatingNeutral, "prob_above_sell_0.44")

	case RatingStrongSell:
		if prob21D.Cmp(r038) <= 0 && flowState == market.FlowStateDistribution {
			return RatingStrongSell, "", ""
		}
		if prob21D.Cmp(r044) <= 0 {
			return applyClamp(RatingSell, "strong_sell_requires_distribution_and_prob_le_0.38")
		}
		return applyClamp(RatingNeutral, "prob_above_sell_0.44")
	}

	return applyClamp(RatingNeutral, "fallback_neutral")
}

// BuildBaselineV3Payload 从自选池、脱敏持仓权重、已预热资金流缓存与公开市场快照构建 <= 64 KiB 的 M5 v3 输入载荷（§6.6）。
func (s *Service) BuildBaselineV3Payload(
	ctx context.Context,
	taskID, tradingDate string,
	asOf, deadline time.Time,
	portfolioSnap BaselineSnapshot,
	watchlist []store.WatchlistItem,
	flowCache map[string]store.CapitalFlowCacheRow,
	mkt *market.Snapshot,
) (BaselineV3Payload, []byte, error) {
	nyLoc, err := time.LoadLocation(market.WindowTimezone)
	if err != nil {
		nyLoc = time.FixedZone("EST", -5*3600)
	}

	heldWeights := make(map[string]*string, len(portfolioSnap.Items))
	heldSet := make(map[string]bool, len(portfolioSnap.Items))
	for _, it := range portfolioSnap.Items {
		c := strings.ToUpper(strings.TrimSpace(it.Code))
		heldSet[c] = true
		w := it.PortfolioWeight
		if w == nil {
			w = it.USBookWeight
		}
		if w != nil {
			if wf, err := strconv.ParseFloat(w.String(), 64); err == nil && wf >= 0 {
				// 仅输出脱敏四舍五入百分比（1 位小数），绝不上传股数、成本、盈亏或市值金额（§6.2.1）
				rounded := fmt.Sprintf("%.1f", wf*100.0)
				heldWeights[c] = &rounded
			}
		}
	}

	// 若持仓中的 US.* 不在 watchlist_items 中，临时并入关注列表以确保 holding_views 与自选池全覆盖
	seenCode := make(map[string]bool, len(watchlist)+len(portfolioSnap.Items))
	mergedWatchlist := make([]store.WatchlistItem, 0, len(watchlist)+len(portfolioSnap.Items))
	for _, w := range watchlist {
		if w.RemovedByUser {
			continue
		}
		c := strings.ToUpper(strings.TrimSpace(w.Code))
		if seenCode[c] {
			continue
		}
		seenCode[c] = true
		mergedWatchlist = append(mergedWatchlist, w)
	}
	for _, p := range portfolioSnap.Items {
		c := strings.ToUpper(strings.TrimSpace(p.Code))
		if seenCode[c] {
			continue
		}
		parts := strings.SplitN(c, ".", 2)
		if len(parts) != 2 {
			continue
		}
		seenCode[c] = true
		subtype := "common_equity"
		if p.InstrumentType == "trust_fund" {
			subtype = "etf_or_fund"
		}
		mergedWatchlist = append(mergedWatchlist, store.WatchlistItem{
			Code:                c,
			Market:              parts[0],
			Name:                p.Name,
			SecType:             p.InstrumentType,
			InstrumentSubtype:   subtype,
			MarketSupportStatus: provider.MarketQuoteCapability(parts[0]),
			Source:              store.WatchlistSourceMoomooSync,
		})
	}

	var usCandidates []store.WatchlistItem
	var unsupportedList []BaselineV3UnsupportedSymbol
	for _, w := range mergedWatchlist {
		if w.MarketSupportStatus == provider.MarketCapabilitySupported && w.Market == "US" {
			usCandidates = append(usCandidates, w)
		} else {
			unsupportedList = append(unsupportedList, BaselineV3UnsupportedSymbol{
				Code:                w.Code,
				Market:              w.Market,
				Name:                w.Name,
				InstrumentSubtype:   w.InstrumentSubtype,
				MarketSupportStatus: w.MarketSupportStatus,
			})
		}
	}

	// §6.6 排序优先级：is_held == true -> pinned == true -> code 字典序稳定排列
	sort.Slice(usCandidates, func(i, j int) bool {
		hi, hj := heldSet[usCandidates[i].Code], heldSet[usCandidates[j].Code]
		if hi != hj {
			return hi
		}
		if usCandidates[i].Pinned != usCandidates[j].Pinned {
			return usCandidates[i].Pinned
		}
		return usCandidates[i].Code < usCandidates[j].Code
	})
	sort.Slice(unsupportedList, func(i, j int) bool { return unsupportedList[i].Code < unsupportedList[j].Code })

	var truncatedCodes []string
	if len(usCandidates) > MaxWatchlistAnalysisSymbols {
		for _, extra := range usCandidates[MaxWatchlistAnalysisSymbols:] {
			truncatedCodes = append(truncatedCodes, extra.Code)
		}
		usCandidates = usCandidates[:MaxWatchlistAnalysisSymbols]
	}

	// 整理市场快照索引
	quantByCode := make(map[string]*market.HoldingQuantItem)
	fundByCode := make(map[string]*market.FundamentalItem)
	secByCode := make(map[string][]market.SECFilingItem)
	earnByCode := make(map[string][]market.EarningsItem)
	newsByCode := make(map[string][]market.NewsItem)
	safetyScanByCode := make(map[string]market.SECSafetyScan)

	var macro BaselineV3MacroSummary
	var vixFloat *float64
	spyReady := false
	// F2：最新已完成常规交易日严格从独立 NYSE 交易日历推导（绝不拿缓存自身日期充当新鲜度基准！）
	latestCompletedRTHDate := market.LatestCompletedNYSETradingDate(asOf)

	if mkt != nil {
		macro.VIXClose = mkt.VIX.Close
		if mkt.VIX.Close != nil {
			if vf, err := strconv.ParseFloat(strings.TrimSpace(*mkt.VIX.Close), 64); err == nil {
				vixFloat = &vf
			}
		}
		macro.UST10Y = mkt.Treasury.Y10
		macro.Spread10Y2Y = mkt.Treasury.Spread10Y2Y
		if mkt.MacroCredit != nil {
			if mkt.MacroCredit.HYOAS != nil {
				v := mkt.MacroCredit.HYOAS.Latest
				macro.HYOAS = &v
			}
			if mkt.MacroCredit.RealYield10Y != nil {
				v := mkt.MacroCredit.RealYield10Y.Latest
				macro.RealYield10Y = &v
			}
		}
		for _, b := range mkt.Benchmarks.Items {
			if b.Code == "US.SPY" {
				macro.SPYCurPrice = b.CurPrice
			}
			if b.Code == "US.QQQ" {
				macro.QQQChangePct = b.ChangePct
			}
		}
		if mkt.HoldingsQuant != nil {
			if mkt.HoldingsQuant.SPY != nil {
				spy := mkt.HoldingsQuant.SPY
				macro.SPYLatestBar = spy.LatestBarDate
				if spy.LatestRawClose != nil {
					macro.SPYLatestRaw = *spy.LatestRawClose
				}
				spyReady = spy.PriceHistoryStatus == market.StatusOK &&
					spy.BarCount >= 21 &&
					spy.LatestRawClose != nil &&
					(latestCompletedRTHDate == "" || spy.LatestBarDate == latestCompletedRTHDate)
			}
			for i := range mkt.HoldingsQuant.Items {
				it := &mkt.HoldingsQuant.Items[i]
				quantByCode[it.Code] = it
			}
		}
		if mkt.Fundamentals != nil {
			for i := range mkt.Fundamentals.Items {
				fi := &mkt.Fundamentals.Items[i]
				fundByCode[fi.Code] = fi
			}
		}
		for _, sf := range mkt.SECFilings.Items {
			secByCode[sf.Code] = append(secByCode[sf.Code], sf)
		}
		for k, v := range mkt.SECFilings.SafetyByCode {
			safetyScanByCode[k] = v
		}
		for _, ei := range mkt.EarningsCalendar.Items {
			earnByCode[ei.Code] = append(earnByCode[ei.Code], ei)
		}
		for _, ni := range mkt.News.Items {
			newsByCode[ni.Code] = append(newsByCode[ni.Code], ni)
		}
	}

	// 用与 GET 相同的报价时点与交易时段判定，并先记入内存以避开 SQLite 写锁。
	asOfUTC := asOf.UTC()
	for i := range usCandidates {
		w := &usCandidates[i]
		qi := quantByCode[w.Code]
		if qi != nil {
			snapshot := opend.BenchmarkQuote{
				QuoteAsOf: qi.QuoteAsOf, ChangePct: qi.ChangePct,
				PreMarket: qi.PreMarket, AfterMarket: qi.AfterMarket,
			}
			if at, pct, shocked := market.WatchlistQuoteShock(snapshot, asOfUTC, nyLoc); shocked {
				s.st.ObserveWatchlistPriceShock(w.Code, at, pct)
			}
		}
		if scan, ok := safetyScanByCode[w.Code]; ok && scan.LatestFilingShockAt != nil {
			s.st.ObserveWatchlistFilingShock(w.Code, *scan.LatestFilingShockAt, scan.LatestFilingShockCode)
		}
	}

	// 先合并待写内存高水位到 usCandidates，再发起单次有界批量刷盘与数据库合并读取
	s.st.OverlayWatchlistShocks(usCandidates)
	if s.st.HasPendingWatchlistShocks() && ctx.Err() == nil {
		flushCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		_ = s.st.FlushPendingWatchlistShocks(flushCtx)
		cancel()
	}
	if refreshedItems, rerr := s.st.ListWatchlistItems(ctx, false); rerr == nil {
		shockMap := make(map[string]store.WatchlistItem, len(refreshedItems))
		for _, ri := range refreshedItems {
			shockMap[ri.Code] = ri
		}
		for i := range usCandidates {
			if latestW, ok := shockMap[usCandidates[i].Code]; ok {
				if latestW.LastPriceShockAt != nil && (usCandidates[i].LastPriceShockAt == nil || latestW.LastPriceShockAt.After(*usCandidates[i].LastPriceShockAt)) {
					usCandidates[i].LastPriceShockAt = latestW.LastPriceShockAt
					usCandidates[i].LastPriceShockPct = latestW.LastPriceShockPct
				}
				if latestW.LastFilingShockAt != nil && (usCandidates[i].LastFilingShockAt == nil || latestW.LastFilingShockAt.After(*usCandidates[i].LastFilingShockAt)) {
					usCandidates[i].LastFilingShockAt = latestW.LastFilingShockAt
					usCandidates[i].LastFilingShockCode = latestW.LastFilingShockCode
				}
			}
		}
	}

	symInputs := make([]BaselineV3SymbolInput, 0, len(usCandidates))
	for _, w := range usCandidates {
		qi := quantByCode[w.Code]
		fi := fundByCode[w.Code]
		scan := safetyScanByCode[w.Code]

		qHistStatus := market.StatusUnavailable
		qBarCount := 0
		if qi != nil {
			qHistStatus = qi.PriceHistoryStatus
			qBarCount = qi.BarCount
		}

		safetyStatus, safetyFlags := market.EvaluateSafetyGate(market.SafetyGateInput{
			MarketSupportStatus: w.MarketSupportStatus,
			InstrumentSubtype:   w.InstrumentSubtype,
			QuantHistoryStatus:  qHistStatus,
			QuantBarCount:       qBarCount,
			SPYReady:            spyReady,
			SECScan:             scan,
			Fundamental:         fi,
		})

		var fcPtr *store.CapitalFlowCacheRow
		if fc, ok := flowCache[w.Code]; ok {
			fcCopy := fc
			fcPtr = &fcCopy
		}
		flowRes := market.EvaluateFlowState(w.MarketSupportStatus, latestCompletedRTHDate, qi, fcPtr, nyLoc)
		panicRes := market.EvaluatePanicReboundStatus(market.PanicEvalInput{
			SafetyStatus:      safetyStatus,
			Flow:              flowRes,
			Quant:             qi,
			VIXClose:          vixFloat,
			LastPriceShockAt:  w.LastPriceShockAt,
			LastFilingShockAt: w.LastFilingShockAt,
			NYLoc:             nyLoc,
		})

		safetySum := BaselineV3SafetySummary{
			SafetyStatus: safetyStatus,
			SafetyFlags:  safetyFlags,
		}
		if fi != nil {
			safetySum.ReportingCurrency = fi.ReportingCurrency
			safetySum.LatestForm = fi.LatestForm
			safetySum.LatestPeriodEnd = fi.LatestPeriodEnd
			// F4：TTM 字段只放经对齐核实的 TTM 数值，绝不用单季营收/单季利润率冒充 TTM。
			safetySum.RevenueTTM = fi.TTMRevenue
			safetySum.RevenueYoYPct = fi.RevenueYoYPct
			safetySum.OperatingMarginPct = fi.TTMOperatingMarginPct
			safetySum.TTMOCF = fi.TTMOCF
			safetySum.TTMCapEx = fi.TTMCapEx
			safetySum.VerifiedSBC = fi.TTMSBC
			safetySum.EconomicFCF = fi.TTMEconomicFCF
			safetySum.EconomicFCFYieldPct = fi.EconomicFCFYieldPct
			safetySum.NetCash = fi.NetCash
			safetySum.DilutedSharesYoYPct = fi.DilutedSharesYoYPct
			if safetySum.RevenueTTM != nil && fi.TTMSBC != nil {
				revF, okR := strconv.ParseFloat(*safetySum.RevenueTTM, 64)
				sbcF, okS := strconv.ParseFloat(*fi.TTMSBC, 64)
				if okR == nil && okS == nil && revF > 0 {
					pct := fmt.Sprintf("%.2f", (sbcF/revF)*100.0)
					safetySum.SBCPctRevenue = &pct
				}
			}
		}

		pvf := BaselineV3PriceVolumeFlowSummary{
			PriceHistoryStatus: qHistStatus,
			BarCount:           qBarCount,
			FlowState:          flowRes.FlowState,
			FlowSourceKind:     flowRes.FlowSourceKind,
			FlowTradingDate:    flowRes.FlowTradingDate,
			FlowIsStale:        flowRes.FlowIsStale,
			PanicReboundStatus: panicRes.Status,
			PostCloseNewShock:  panicRes.PostCloseNewShock,
		}
		if flowRes.FlowSampledAt != nil {
			pvf.FlowSampledAt = flowRes.FlowSampledAt.UTC().Format(time.RFC3339)
		}
		if qi != nil {
			pvf.LatestBarDate = qi.LatestBarDate
			pvf.LatestRawClose = qi.LatestRawClose
			pvf.CurPrice = qi.CurPrice
			if qi.PreMarket != nil {
				pvf.PreMarketChangePct = qi.PreMarket.ChangePct
			}
			pvf.Ret1DPct = qi.CompletedBarReturn1DPct
			pvf.Ret5DPct = qi.Ret5DPct
			pvf.Ret21DPct = qi.Ret21DPct
			pvf.Ret63DPct = qi.Ret63DPct
			pvf.RV20Pct = qi.RV20Pct
			pvf.VolRatio20D = qi.CompletedBarVolRatio20D
			pvf.PETTM = qi.PETTM
		}

		events := buildCompactSymbolEvents(secByCode[w.Code], earnByCode[w.Code], newsByCode[w.Code], 4)
		symInputs = append(symInputs, BaselineV3SymbolInput{
			Code:                   w.Code,
			Name:                   w.Name,
			InstrumentSubtype:      w.InstrumentSubtype,
			MarketSupportStatus:    w.MarketSupportStatus,
			IsHeld:                 heldSet[w.Code],
			NAVWeightPct:           heldWeights[w.Code],
			SafetySummary:          safetySum,
			PriceVolumeFlowSummary: pvf,
			Events:                 events,
		})
	}

	histMem, err := s.BuildHistoricalMemoryContext(ctx)
	if err != nil {
		return BaselineV3Payload{}, nil, fmt.Errorf("构建历史记忆失败: %w", err)
	}

	if truncatedCodes == nil {
		truncatedCodes = []string{}
	}

	payload := BaselineV3Payload{
		SchemaVersion:      SchemaVersionV3,
		TaskID:             taskID,
		Kind:               KindDailyBaseline,
		Market:             "US",
		Code:               BaselineCode,
		TradingDate:        tradingDate,
		AsOf:               asOf,
		Deadline:           deadline,
		PromptVersion:      BaselinePromptVersionV5,
		UntrustedInputText: true,
		CoverageStats: BaselineV3CoverageStats{
			TotalWatchlist:     len(usCandidates) + len(truncatedCodes) + len(unsupportedList),
			SupportedUSCount:   len(usCandidates) + len(truncatedCodes),
			UnsupportedSGCount: len(unsupportedList),
			LLMIncludedUSCount: len(symInputs),
			TruncatedUSCodes:   truncatedCodes,
		},
		Macro:              macro,
		WatchlistSymbols:   symInputs,
		UnsupportedSymbols: unsupportedList,
		HistoricalMemory:   histMem,
	}

	raw, err := marshalAndTrimBaselineV3(&payload)
	if err != nil {
		return BaselineV3Payload{}, nil, err
	}
	return payload, raw, nil
}

func buildCompactSymbolEvents(sec []market.SECFilingItem, earn []market.EarningsItem, news []market.NewsItem, capN int) []BaselineV3EventBrief {
	out := make([]BaselineV3EventBrief, 0, capN)
	for _, s := range sec {
		if len(out) >= capN {
			break
		}
		out = append(out, BaselineV3EventBrief{
			Kind:      "sec",
			DateOrAt:  s.FilingDate,
			FormOrSrc: s.Form,
			Items:     s.Items,
			Headline:  sanitizeUntrustedModelSnippet(s.Description, 100),
		})
	}
	for _, e := range earn {
		if len(out) >= capN {
			break
		}
		out = append(out, BaselineV3EventBrief{
			Kind:      "earnings",
			DateOrAt:  e.Date,
			FormOrSrc: e.TimeOfDay,
			Headline:  "Estimated earnings calendar",
		})
	}
	for _, n := range news {
		if len(out) >= capN {
			break
		}
		out = append(out, BaselineV3EventBrief{
			Kind:      "news",
			DateOrAt:  n.PublishedAt,
			FormOrSrc: sanitizeUntrustedModelSnippet(n.Publisher, 32),
			Headline:  sanitizeUntrustedModelSnippet(n.Title, 110),
		})
	}
	return out
}

// marshalAndTrimBaselineV3 严格执行 §6.6 的 64 KiB 硬上限三级裁剪，并在顶层 coverage_stats 中精确填充 payload_bytes。
func marshalAndTrimBaselineV3(p *BaselineV3Payload) ([]byte, error) {
	encode := func() ([]byte, error) {
		p.CoverageStats.LLMIncludedUSCount = len(p.WatchlistSymbols)
		if p.CoverageStats.TruncatedUSCodes == nil {
			p.CoverageStats.TruncatedUSCodes = []string{}
		}
		// 先用占位宽度测量，再写回精确字节数并二次确认 <= 65536
		p.CoverageStats.PayloadBytes = 65536
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, err
		}
		p.CoverageStats.PayloadBytes = len(b)
		b2, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, err
		}
		if len(b2) != p.CoverageStats.PayloadBytes {
			p.CoverageStats.PayloadBytes = len(b2)
			b2, err = json.MarshalIndent(p, "", "  ")
			if err != nil {
				return nil, err
			}
		}
		return b2, nil
	}

	raw, err := encode()
	if err != nil {
		return nil, err
	}
	if len(raw) <= MaxBaselineV3InputBytes {
		return raw, nil
	}

	// 第 1 步：按非持仓尾部顺序将 events 从 4 条减至 2 条（再减至 0 条）
	for _, capEv := range []int{2, 0} {
		for i := len(p.WatchlistSymbols) - 1; i >= 0 && len(raw) > MaxBaselineV3InputBytes; i-- {
			if p.WatchlistSymbols[i].IsHeld && capEv == 0 {
				continue
			}
			if len(p.WatchlistSymbols[i].Events) > capEv {
				p.WatchlistSymbols[i].Events = p.WatchlistSymbols[i].Events[:capEv]
				raw, err = encode()
				if err != nil {
					return nil, err
				}
			}
		}
		if len(raw) <= MaxBaselineV3InputBytes {
			return raw, nil
		}
	}

	// 第 2 步：若仍超 65536 字节，先压缩历史记忆近期单案笔记，再从尾部移除非持仓标的计入 truncated_us_codes（确定性记 ABSTAIN）
	if p.HistoricalMemory != nil && len(p.HistoricalMemory.RecentEpisodicNotes) > 0 {
		p.HistoricalMemory.RecentEpisodicNotes = []HistoricalLessonBrief{}
		raw, err = encode()
		if err != nil {
			return nil, err
		}
		if len(raw) <= MaxBaselineV3InputBytes {
			return raw, nil
		}
	}

	for len(raw) > MaxBaselineV3InputBytes && len(p.WatchlistSymbols) > 0 {
		dropIdx := -1
		for i := len(p.WatchlistSymbols) - 1; i >= 0; i-- {
			if !p.WatchlistSymbols[i].IsHeld {
				dropIdx = i
				break
			}
		}
		if dropIdx < 0 {
			dropIdx = len(p.WatchlistSymbols) - 1
		}
		dropped := p.WatchlistSymbols[dropIdx]
		p.CoverageStats.TruncatedUSCodes = append(p.CoverageStats.TruncatedUSCodes, dropped.Code)
		p.WatchlistSymbols = append(p.WatchlistSymbols[:dropIdx], p.WatchlistSymbols[dropIdx+1:]...)
		raw, err = encode()
		if err != nil {
			return nil, err
		}
	}

	if len(raw) > MaxBaselineV3InputBytes {
		return nil, fmt.Errorf("baseline v3 载荷经最大程度裁剪后仍超过 64 KiB 硬上限（%d bytes）", len(raw))
	}
	return raw, nil
}

// CreateDailyBaselineV3 创建一条 M5 自选池与持仓统一盘前研判任务（schema_version=3, daily_baseline/v5）。
func (s *Service) CreateDailyBaselineV3(
	ctx context.Context,
	tradingDate string,
	deadlineIn time.Duration,
	portfolioSnap BaselineSnapshot,
	mkt *market.Snapshot,
) (*store.AnalysisJob, error) {
	return s.CreateDailyBaselineV3WithEpoch(ctx, tradingDate, deadlineIn, portfolioSnap, mkt, 0)
}

func (s *Service) CreateDailyBaselineV3WithEpoch(
	ctx context.Context,
	tradingDate string,
	deadlineIn time.Duration,
	portfolioSnap BaselineSnapshot,
	mkt *market.Snapshot,
	expectedEpoch uint64,
) (*store.AnalysisJob, error) {
	s.v3FenceMu.Lock()
	rolledBack := s.v3RolledBack || (expectedEpoch != 0 && expectedEpoch != s.v3Epoch)
	s.v3FenceMu.Unlock()
	if rolledBack {
		return nil, ErrM5RolledBack
	}

	td, err := ValidateTradingDate(tradingDate)
	if err != nil {
		return nil, err
	}
	if deadlineIn <= 0 {
		deadlineIn = DefaultDeadline
	}
	if deadlineIn > MaxDeadline {
		return nil, fmt.Errorf("相对期限不得超过 %s", MaxDeadline)
	}
	if deadlineIn < BaselineLeaseDuration {
		return nil, fmt.Errorf("daily_baseline 相对期限至少 %s（一次完整执行）", BaselineLeaseDuration)
	}
	if err := s.st.EnsureDefaultWatchlistSeed(ctx); err != nil {
		return nil, err
	}
	watchlist, err := s.st.ListWatchlistItems(ctx, false)
	if err != nil {
		return nil, err
	}
	flowCache, err := s.st.ListCapitalFlowCache(ctx)
	if err != nil {
		return nil, err
	}

	id, err := NewUUID()
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	deadline := now.Add(deadlineIn)

	payload, raw, err := s.BuildBaselineV3Payload(ctx, id, td, now, deadline, portfolioSnap, watchlist, flowCache, mkt)
	if err != nil {
		return nil, err
	}
	key, err := InputKey(id)
	if err != nil {
		return nil, err
	}
	digest, size, err := s.files.Write(key, raw, MaxBaselineV3InputBytes)
	if err != nil {
		return nil, err
	}
	job := store.AnalysisJob{
		ID: id, Kind: KindDailyBaseline, Market: "US", Code: BaselineCode,
		TradingDate: td, SchemaVersion: SchemaVersionV3, PromptVersion: BaselinePromptVersionV5,
		MaxAttempts: MaxAttempts, CreatedAt: now, AsOf: now, Deadline: payload.Deadline,
		InputKey: key, InputDigest: digest, InputBytes: size,
	}
	if err := s.checkMetaSize(job); err != nil {
		_ = s.files.Remove(key)
		return nil, err
	}

	// F1 提交围栏：与 PrepareM5Rollback 共享同一互斥锁与 v3Epoch，杜绝在途请求跨过回滚边界入队。
	s.v3FenceMu.Lock()
	if s.v3RolledBack || (expectedEpoch != 0 && expectedEpoch != s.v3Epoch) {
		s.v3FenceMu.Unlock()
		_ = s.files.Remove(key)
		return nil, ErrM5RolledBack
	}
	err = s.st.CreateAnalysisJob(ctx, job)
	s.v3FenceMu.Unlock()
	if err != nil {
		_ = s.files.Remove(key)
		return nil, err
	}
	s.log.Info("analysis: m5 baseline v3 task created",
		"id", id,
		"trading_date", td,
		"us_included", payload.CoverageStats.LLMIncludedUSCount,
		"sg_unsupported", payload.CoverageStats.UnsupportedSGCount,
		"input_bytes", len(raw),
	)
	return s.st.GetAnalysisJob(ctx, id)
}

// extractM5FromV3Completion 校验 ReportV3、执行 §6.5 正交强制降级矩阵（Clamping），
// 并为全部美股自选标的（含 truncated_us_codes 弃权项）生成 5/21/63 不可变 research_forecasts，
// 为全部 US.* + SG.* 自选标的生成 watchlist_signal_snapshots（SG.* 绝不进入 research_forecasts）。
func (s *Service) extractM5FromV3Completion(
	_ context.Context,
	job *store.AnalysisJob,
	rep ReportV3,
) (
	theses []store.ResearchThesis,
	forecasts []store.ResearchForecast,
	invalidated map[string]string,
	snapshots []store.WatchlistSignalSnapshot,
	clampedReport ReportV3,
	err error,
) {
	invalidated = make(map[string]string)
	rawInput, err := s.files.Read(job.InputKey, job.InputDigest, MaxInputBytes)
	if err != nil {
		return nil, nil, nil, nil, ReportV3{}, fmt.Errorf("读取 v3 输入载荷失败: %w", err)
	}
	var payload BaselineV3Payload
	if err := json.Unmarshal(rawInput, &payload); err != nil {
		return nil, nil, nil, nil, ReportV3{}, fmt.Errorf("解析 v3 输入载荷失败: %w", err)
	}

	startDate := LatestCompletedNYSETradingDate(job.AsOf)
	if startDate == "" {
		return nil, nil, nil, nil, ReportV3{}, errors.New("无法解析任务起点美股已完成交易日")
	}

	spyReady := payload.Macro.SPYLatestBar == startDate && strings.TrimSpace(payload.Macro.SPYLatestRaw) != ""
	spyRawClose := strings.TrimSpace(payload.Macro.SPYLatestRaw)

	expectedUS := make(map[string]BaselineV3SymbolInput, len(payload.WatchlistSymbols))
	expectedHeldUS := make(map[string]bool)
	for _, sym := range payload.WatchlistSymbols {
		expectedUS[sym.Code] = sym
		if sym.IsHeld {
			expectedHeldUS[sym.Code] = true
		}
	}

	if len(rep.WatchlistSignals) != len(expectedUS) {
		return nil, nil, nil, nil, ReportV3{}, fmt.Errorf("watchlist_signals 数量 (%d) 与载荷 watchlist_symbols 数量 (%d) 不一致（全队列覆盖门禁）",
			len(rep.WatchlistSignals), len(expectedUS))
	}
	for _, ws := range rep.WatchlistSignals {
		if _, ok := expectedUS[ws.Code]; !ok {
			return nil, nil, nil, nil, ReportV3{}, fmt.Errorf("watchlist_signals 含未在输入载荷中的标的 %s", ws.Code)
		}
	}

	// 1. 提取持仓论点 research_theses（若提供 holding_views，要求与持仓美股集合匹配）
	thesisIDByCode := make(map[string]string, len(rep.HoldingViews))
	for _, hv := range rep.HoldingViews {
		if !expectedHeldUS[hv.Code] {
			return nil, nil, nil, nil, ReportV3{}, fmt.Errorf("holding_views 含非持仓标的 %s", hv.Code)
		}
		tID, uerr := NewUUID()
		if uerr != nil {
			return nil, nil, nil, nil, ReportV3{}, uerr
		}
		tStatus := store.ThesisStatusActive
		if hv.ThesisAction == "invalidate" {
			tStatus = store.ThesisStatusInvalidated
			reason := strings.TrimSpace(hv.InvalidationReason)
			if reason == "" {
				reason = hv.InvalidationCondition
			}
			invalidated[hv.Code] = reason
		}
		thesisIDByCode[hv.Code] = tID
		theses = append(theses, store.ResearchThesis{
			ID:                    tID,
			JobID:                 job.ID,
			Market:                "US",
			Code:                  hv.Code,
			ThesisSummary:         sanitizeUntrustedModelSnippet(hv.ThesisSummary, MaxHistoricalSnippetRunes),
			BullCase:              sanitizeUntrustedModelSnippet(hv.BullCase, MaxHistoricalSnippetRunes),
			BearPremortem:         sanitizeUntrustedModelSnippet(hv.BearPremortem, MaxHistoricalSnippetRunes),
			InvalidationCondition: sanitizeUntrustedModelSnippet(hv.InvalidationCondition, MaxHistoricalSnippetRunes),
			Status:                tStatus,
			InvalidationReason:    sanitizeUntrustedModelSnippet(hv.InvalidationReason, MaxHistoricalSnippetRunes),
		})
	}

	// 2. 对每只美股自选标的执行服务端六态 Clamping + 写入 5/21/63 全队列不可变预测 + 快照
	clampedReport = rep
	clampedSignals := make([]WatchlistSignalV3, len(rep.WatchlistSignals))
	for idx, ws := range rep.WatchlistSignals {
		sym := expectedUS[ws.Code]
		pvf := sym.PriceVolumeFlowSummary
		ss := sym.SafetySummary

		stockQuantReady := spyReady &&
			pvf.PriceHistoryStatus == market.StatusOK &&
			pvf.LatestBarDate == startDate &&
			pvf.RV20Pct != nil &&
			pvf.LatestRawClose != nil &&
			ss.SafetyStatus != market.SafetyStatusCoverageUnknown

		var entryRaw string
		if pvf.LatestRawClose != nil {
			entryRaw = strings.TrimSpace(*pvf.LatestRawClose)
		}

		// 解析 21D 主观跑赢概率（若 stockQuantReady=false，服务端强制视作弃权）
		var prob21Rat *big.Rat
		var p5Str, p21Str, p63Str string
		normalizedFCs := make([]HorizonForecastV2, len(ws.Forecasts))

		for j, fc := range ws.Forecasts {
			nfc := fc
			if !stockQuantReady {
				// 服务端硬门禁：缺少对齐日线、SPY 基准或 safety_status==coverage_unknown 时强制弃权！
				nfc.ForecastStatus = ForecastInputAbstained
				nfc.ProbOutperformSPY = nil
				nfc.ProbBasis = ProbBasisInsufficient
				nfc.P10ExcessPct = nil
				nfc.P50ExcessPct = nil
				nfc.P90ExcessPct = nil
				nfc.IntervalAnchor = ""
				if strings.TrimSpace(nfc.AbstainReason) == "" {
					nfc.AbstainReason = "server_enforced_abstain: coverage_unknown_or_unaligned_rth_bars"
				}
			} else if nfc.ForecastStatus == ForecastInputQuantified && nfc.ProbOutperformSPY != nil {
				pClean := strings.TrimSpace(*nfc.ProbOutperformSPY)
				nfc.ProbBasis = ProbBasisLLMSubjectiveUncalibrated
				switch nfc.HorizonTradingDays {
				case 5:
					p5Str = pClean
				case 21:
					p21Str = pClean
					if r, ok := parseFiniteRat(pClean); ok {
						prob21Rat = r
					}
				case 63:
					p63Str = pClean
				}
			}
			normalizedFCs[j] = nfc

			dueDate, derr := AdvanceNYSETradingDays(startDate, nfc.HorizonTradingDays)
			if derr != nil {
				return nil, nil, nil, nil, ReportV3{}, derr
			}
			fID, uerr := NewUUID()
			if uerr != nil {
				return nil, nil, nil, nil, ReportV3{}, uerr
			}
			rf := store.ResearchForecast{
				ID:                    fID,
				JobID:                 job.ID,
				ThesisID:              thesisIDByCode[ws.Code],
				SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
				Market:                "US",
				Code:                  ws.Code,
				HorizonTradingDays:    nfc.HorizonTradingDays,
				StartTradingDate:      startDate,
				DueTradingDate:        dueDate,
				EntryRawClose:         entryRaw,
				SPYEntryRawClose:      spyRawClose,
			}
			if nfc.ForecastStatus == ForecastInputAbstained {
				rf.ForecastStatus = store.ForecastStatusAbstained
				rf.ProbBasis = ProbBasisInsufficient
				rf.AbstainReason = sanitizeUntrustedModelSnippet(nfc.AbstainReason, MaxHistoricalSnippetRunes)
			} else {
				rf.ForecastStatus = store.ForecastStatusOpen
				rf.ProbOutperformSPY = strings.TrimSpace(*nfc.ProbOutperformSPY)
				rf.ProbBasis = ProbBasisLLMSubjectiveUncalibrated
				if nfc.P10ExcessPct != nil {
					rf.P10ExcessPct = strings.TrimSpace(*nfc.P10ExcessPct)
					rf.P50ExcessPct = strings.TrimSpace(*nfc.P50ExcessPct)
					rf.P90ExcessPct = strings.TrimSpace(*nfc.P90ExcessPct)
					rf.IntervalAnchor = nfc.IntervalAnchor
				}
			}
			forecasts = append(forecasts, rf)
		}

		finalRating, clampedFrom, clampReason := ClampWatchlistRating(
			ws.Rating,
			sym.MarketSupportStatus,
			ss.SafetyStatus,
			prob21Rat,
			pvf.PostCloseNewShock,
			pvf.FlowState,
			pvf.PanicReboundStatus,
		)

		wsUpdated := ws
		wsUpdated.Rating = finalRating
		wsUpdated.Forecasts = normalizedFCs
		clampedSignals[idx] = wsUpdated

		var flowSampled *time.Time
		if strings.TrimSpace(pvf.FlowSampledAt) != "" {
			if t, perr := time.Parse(time.RFC3339, pvf.FlowSampledAt); perr == nil {
				tu := t.UTC()
				flowSampled = &tu
			}
		}

		snapshots = append(snapshots, store.WatchlistSignalSnapshot{
			Code:                  ws.Code,
			JobID:                 job.ID,
			AsOf:                  job.AsOf,
			TradingDate:           startDate,
			Market:                "US",
			Name:                  sym.Name,
			InstrumentSubtype:     sym.InstrumentSubtype,
			MarketSupportStatus:   sym.MarketSupportStatus,
			Rating:                finalRating,
			ClampedFrom:           clampedFrom,
			ClampReason:           clampReason,
			ProbOutperform21D:     p21Str,
			ProbOutperform5D:      p5Str,
			ProbOutperform63D:     p63Str,
			ProbBasis:             ProbBasisLLMSubjectiveUncalibrated,
			BenchmarkCode:         "US.SPY",
			SafetyStatus:          ss.SafetyStatus,
			SafetyFlags:           ss.SafetyFlags,
			FlowState:             pvf.FlowState,
			FlowSourceKind:        pvf.FlowSourceKind,
			FlowSampledAt:         flowSampled,
			FlowIsStale:           pvf.FlowIsStale,
			PanicReboundStatus:    pvf.PanicReboundStatus,
			FundamentalRationale:  sanitizeUntrustedModelSnippet(ws.FundamentalRationale, MaxHistoricalSnippetRunes),
			FlowVolumeEvidence:    sanitizeUntrustedModelSnippet(ws.FlowVolumeEvidence, MaxHistoricalSnippetRunes),
			SafetyAndCrowdingNote: sanitizeUntrustedModelSnippet(ws.SafetyAndCrowdingNote, MaxHistoricalSnippetRunes),
			CounterCase:           sanitizeUntrustedModelSnippet(ws.CounterCase, MaxHistoricalSnippetRunes),
			InvalidationCondition: sanitizeUntrustedModelSnippet(ws.InvalidationCondition, MaxHistoricalSnippetRunes),
		})
	}
	clampedReport.WatchlistSignals = clampedSignals

	// 3. 对因 64 KiB 裁剪未送入 LLM 的尾部美股（truncated_us_codes）：同样登记 5/21/63 abstained 预测与快照，防止选择偏差
	for _, truncCode := range payload.CoverageStats.TruncatedUSCodes {
		for _, h := range []int{5, 21, 63} {
			dueDate, derr := AdvanceNYSETradingDays(startDate, h)
			if derr != nil {
				return nil, nil, nil, nil, ReportV3{}, derr
			}
			fID, uerr := NewUUID()
			if uerr != nil {
				return nil, nil, nil, nil, ReportV3{}, uerr
			}
			forecasts = append(forecasts, store.ResearchForecast{
				ID:                    fID,
				JobID:                 job.ID,
				SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
				Market:                "US",
				Code:                  truncCode,
				HorizonTradingDays:    h,
				StartTradingDate:      startDate,
				DueTradingDate:        dueDate,
				SPYEntryRawClose:      spyRawClose,
				ForecastStatus:        store.ForecastStatusAbstained,
				ProbBasis:             ProbBasisInsufficient,
				AbstainReason:         "truncated_input_budget",
			})
		}
		snapshots = append(snapshots, store.WatchlistSignalSnapshot{
			Code:                  truncCode,
			JobID:                 job.ID,
			AsOf:                  job.AsOf,
			TradingDate:           startDate,
			Market:                "US",
			InstrumentSubtype:     "common_equity",
			MarketSupportStatus:   provider.MarketCapabilitySupported,
			Rating:                RatingAbstain,
			ClampReason:           "truncated_input_budget",
			ProbBasis:             ProbBasisInsufficient,
			BenchmarkCode:         "US.SPY",
			SafetyStatus:          market.SafetyStatusCoverageUnknown,
			SafetyFlags:           []string{"truncated_input_budget"},
			FlowState:             market.FlowStateUnavailable,
			FlowSourceKind:        market.FlowSourceNone,
			PanicReboundStatus:    market.PanicStatusUnverifiedCoverage,
			FundamentalRationale:  "因单次任务 64 KiB 上下文预算裁剪未纳入本轮推理，确定性保持观望（ABSTAIN）。",
			FlowVolumeEvidence:    "未纳入本轮推理",
			SafetyAndCrowdingNote: "预算裁剪保护（truncated_input_budget）",
			CounterCase:           "信息未覆盖时盲目交易风险",
			InvalidationCondition: "缩减自选池至 25 只以内后重新生成研判",
		})
	}

	// 4. 对 SG.* 等不支持行情标的：仅写入确定性 ABSTAIN 快照，绝不写入 research_forecasts！
	for _, unsup := range payload.UnsupportedSymbols {
		snapshots = append(snapshots, store.WatchlistSignalSnapshot{
			Code:                  unsup.Code,
			JobID:                 job.ID,
			AsOf:                  job.AsOf,
			TradingDate:           startDate,
			Market:                unsup.Market,
			Name:                  unsup.Name,
			InstrumentSubtype:     unsup.InstrumentSubtype,
			MarketSupportStatus:   unsup.MarketSupportStatus,
			Rating:                RatingAbstain,
			ClampReason:           "unsupported_market_by_opend",
			ProbBasis:             ProbBasisInsufficient,
			BenchmarkCode:         "US.SPY",
			SafetyStatus:          market.SafetyStatusCoverageUnknown,
			SafetyFlags:           []string{"unsupported_market_by_opend"},
			FlowState:             market.FlowStateUnavailable,
			FlowSourceKind:        market.FlowSourceNone,
			PanicReboundStatus:    market.PanicStatusUnverifiedCoverage,
			FundamentalRationale:  "Moomoo OpenD 官方当前不支持新加坡（SG）证券行情与历史 K 线，系统诚实弃权（非账户权限故障）。",
			FlowVolumeEvidence:    "OpenD 无 SG 行情与分档资金流支持（RTH_COMPLETED 不可用）",
			SafetyAndCrowdingNote: "跨市场财务与行情未接入（coverage_unknown -> ABSTAIN）",
			CounterCase:           "缺少可验证一手实时量价与财报数据时给出方向评级属伪精确",
			InvalidationCondition: "请在 Moomoo 客户端手动核对 SGX 公告与盘口",
		})
	}

	return theses, forecasts, invalidated, snapshots, clampedReport, nil
}

// RollbackM5Summary 是 POST /api/v1/analysis/rollback-m5 的协调回退结果摘要（§6.1.3）。
type RollbackM5Summary struct {
	TerminatedJobs               int64  `json:"terminated_jobs"`
	DefaultBaselineSchemaVersion int    `json:"default_baseline_schema_version"`
	RolledBackAt                 string `json:"rolled_back_at"`
}

// PrepareM5Rollback 原子终止所有未完成 schema_version>=3 任务（标为 failed: terminated_by_rollback_m5，清空租约并递增 version），
// 同时封闭 v3 入队围栏、取消在途 v3 采集并将内存默认 baseline_schema_version 从 3 切回 2（保留升级后全部业务数据）。
func (s *Service) PrepareM5Rollback(ctx context.Context, reason string) (RollbackM5Summary, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "terminated_by_rollback_m5"
	}
	s.v3FenceMu.Lock()
	n, err := s.st.TerminateOpenM5Jobs(ctx, reason)
	if err != nil {
		s.v3FenceMu.Unlock()
		return RollbackM5Summary{}, err
	}
	s.v3Epoch++
	s.v3RolledBack = true
	cancels := make([]context.CancelFunc, 0, len(s.v3Inflight))
	for cid, fn := range s.v3Inflight {
		cancels = append(cancels, fn)
		delete(s.v3Inflight, cid)
	}
	s.v3FenceMu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	_ = s.SetDefaultBaselineSchemaVersion(SchemaVersionV2)
	return RollbackM5Summary{
		TerminatedJobs:               n,
		DefaultBaselineSchemaVersion: s.DefaultBaselineSchemaVersion(),
		RolledBackAt:                 s.now().UTC().Format(time.RFC3339),
	}, nil
}
