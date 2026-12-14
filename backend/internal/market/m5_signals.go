package market

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// M5 安全阀三态枚举（BRIEF-20261209-M5 v4 §6.2 / D4）。
const (
	SafetyStatusVerifiedClear   = "verified_clear"
	SafetyStatusFlagPresent     = "flag_present"
	SafetyStatusCoverageUnknown = "coverage_unknown"
)

// M5 常规时段（RTH）资金流与完成盘量价代理枚举（严格对齐 BRIEF-20261209-M5 v4 §6.3 优先级表 1..8）。
const (
	FlowStateUnavailable              = "UNAVAILABLE"
	FlowStateStaleUnconfirmed         = "STALE_UNCONFIRMED"
	FlowStateDistribution             = "DISTRIBUTION"
	FlowStateTierDivergenceHypothesis = "TIER_DIVERGENCE_HYPOTHESIS"
	FlowStateAccumulation             = "ACCUMULATION"
	FlowStateProxyAccumulation        = "PROXY_ACCUMULATION"
	FlowStateDryUpHold                = "DRY_UP_HOLD"
	FlowStateNeutralFlow              = "NEUTRAL_FLOW"

	FlowSourceOpenDRTHSizeTiers = "opend_rth_size_tiers"
	FlowSourceDailyOHLCVProxy   = "daily_ohlcv_proxy"
	FlowSourceNone              = "none"
)

// M5 恐慌后回升状态枚举（严格对齐 BRIEF-20261209-M5 v4 §6.4 优先级表 1..6）。
const (
	PanicStatusUnverifiedCoverage          = "UNVERIFIED_COVERAGE"
	PanicStatusFallingKnifeWarning         = "FALLING_KNIFE_WARNING"
	PanicStatusSafetyGateBlocked           = "SAFETY_GATE_BLOCKED"
	PanicStatusOversoldWaitingPostShockRTH = "OVERSOLD_WAITING_POST_SHOCK_RTH"
	PanicStatusConfirmedReboundSetup       = "CONFIRMED_REBOUND_SETUP"
	PanicStatusOversoldWaitingFlow         = "OVERSOLD_WAITING_FLOW"
	PanicStatusNone                        = "NONE"
)

// PrioritizeWatchlistUSItems 按 BRIEF-20261209-M5 v4 §6.6(1) 统一优先级筛选并裁剪美股关注池：
// 仅保留 market_support_status == supported 的 US.* 标的，按 is_held -> pinned -> code 字典序稳定排列，最多取 25 支。
// PrioritizeWatchlistUSItems 按固定优先级（is_held -> pinned -> code 字典序）合并并筛选最多 25 只受支持美股（回应 F5）：
//   - SG.* 等非 OpenD 覆盖市场一律归入不支持，不进入 US 采集队列；
//   - heldCodes 中未出现在活跃自选列表（含尚未入池或被用户软移除 removed_by_user=1）的持仓美股同样并入优先队列，
//     确保后台预热（CapitalFlowRefresher / PrewarmWatchlistData）与同步 v3 建单共享 100% 一致的标的并集与 25 股上限；
//   - 超出 25 只的受支持美股代码按序返回至 omitted。
func PrioritizeWatchlistUSItems(items []store.WatchlistItem, heldCodes map[string]bool) (included []store.WatchlistItem, omitted []string) {
	var candidates []store.WatchlistItem
	seen := make(map[string]bool, len(items)+len(heldCodes))
	for _, it := range items {
		code := strings.ToUpper(strings.TrimSpace(it.Code))
		if code == "" || seen[code] {
			continue
		}
		if provider.MarketQuoteCapability(it.Market) != provider.MarketCapabilitySupported {
			continue
		}
		if _, ok := ValidateUSTicker(code); !ok {
			continue
		}
		seen[code] = true
		it.Code = code
		candidates = append(candidates, it)
	}
	if len(heldCodes) > 0 {
		extraHeld := make([]string, 0, len(heldCodes))
		for rawCode, isHeld := range heldCodes {
			if !isHeld {
				continue
			}
			code := strings.ToUpper(strings.TrimSpace(rawCode))
			if code == "" || seen[code] || !strings.HasPrefix(code, "US.") {
				continue
			}
			if _, ok := ValidateUSTicker(code); !ok {
				continue
			}
			seen[code] = true
			extraHeld = append(extraHeld, code)
		}
		sort.Strings(extraHeld)
		for _, code := range extraHeld {
			candidates = append(candidates, store.WatchlistItem{
				Code:                code,
				Market:              "US",
				MarketSupportStatus: provider.MarketCapabilitySupported,
			})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		hi := heldCodes[candidates[i].Code]
		hj := heldCodes[candidates[j].Code]
		if hi != hj {
			return hi
		}
		if candidates[i].Pinned != candidates[j].Pinned {
			return candidates[i].Pinned
		}
		return candidates[i].Code < candidates[j].Code
	})
	if len(candidates) <= MaxWatchlistUSQuery {
		return candidates, nil
	}
	included = candidates[:MaxWatchlistUSQuery]
	omitted = make([]string, 0, len(candidates)-MaxWatchlistUSQuery)
	for _, it := range candidates[MaxWatchlistUSQuery:] {
		omitted = append(omitted, it.Code)
	}
	return included, omitted
}

type secHistoryFilingRow struct {
	form                      string
	filingDate                string
	reportDate                string
	acceptedAt                string
	accn                      string
	items                     []string
	affectedPeriod            string
	verifiedRestatement       bool
	verifiedUnqualifiedAnnual bool
}

func parseAcceptedAtUTC(acceptedAt string) (time.Time, bool) {
	s := strings.TrimSpace(acceptedAt)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func filingTimestampUTC(filingDate, acceptedAt string, nyLoc *time.Location) time.Time {
	if t, ok := parseAcceptedAtUTC(acceptedAt); ok {
		return t
	}
	return RTHCloseUTC(filingDate, nyLoc)
}

// isFilingStrictlyAfter 严格校验解除申报接受时间晚于红旗申报（回应 F3 / Brief AC4.4）：
//   - 解除红旗必须要求候选申报与红旗申报双方均携带经核实的 SEC acceptedAt 时间戳，且满足 tCand.After(tBase)；
//   - 任一方缺失 acceptedAt 或时间戳无法解析时一律返回 false，绝不凭仅有自然日粒度的 filingDate 自动解除红旗。
func isFilingStrictlyAfter(cand, base secHistoryFilingRow) bool {
	tCand, okC := parseAcceptedAtUTC(cand.acceptedAt)
	tBase, okB := parseAcceptedAtUTC(base.acceptedAt)
	if !okC || !okB {
		return false
	}
	return tCand.After(tBase)
}

// isValid12b25Cure 核验 Form 12b-25（NT 10-Q/10-K/20-F/40-F）是否已被对应同一报告期的正式周期报告客观解除（回应 F3）：
// 必须同时具备严格更晚的接受时间与精确相等的 reportDate；缺失报告期、其他财季报告或后续年度 10-K 绝不自动解除未补交的季度 NT 10-Q 红旗。
func isValid12b25Cure(cand, nt secHistoryFilingRow) bool {
	if !isFilingStrictlyAfter(cand, nt) {
		return false
	}
	ntRep := strings.TrimSpace(nt.reportDate)
	candRep := strings.TrimSpace(cand.reportDate)
	_, okNT := parseStrictISODate(ntRep)
	_, okCand := parseStrictISODate(candRep)
	if !okNT || !okCand || candRep != ntRep {
		return false
	}
	switch nt.form {
	case "NT 10-Q", "NT 10-Q/A":
		return cand.form == "10-Q"
	case "NT 10-K", "NT 10-K/A":
		return cand.form == "10-K"
	case "NT 20-F", "NT 20-F/A":
		return cand.form == "20-F"
	case "NT 40-F", "NT 40-F/A":
		return cand.form == "40-F"
	default:
		return false
	}
}

// isValidItem402Cure 核验 Form 8-K Item 4.02（既往报表不可依赖）是否已具备经核实的重述范围或审计意见证据（回应 F3）：
// 生产 SEC submissions.json 元数据不提供重述范围或审计意见正文（verifiedRestatement / verifiedUnqualifiedAnnual 恒为 false），
// 因此生产采集路径对历史 Item 4.02 一律保持 fail-closed（flag_present：硬拦截积极评级压回 <= NEUTRAL），仅当显式提供经核实重述证据时才可解除。
func isValidItem402Cure(cand, flagRow secHistoryFilingRow) bool {
	if !isFilingStrictlyAfter(cand, flagRow) {
		return false
	}
	affRep := strings.TrimSpace(flagRow.affectedPeriod)
	candRep := strings.TrimSpace(cand.reportDate)
	affPeriod, okAff := parseStrictISODate(affRep)
	candPeriod, okCand := parseStrictISODate(candRep)
	if !okAff || !okCand {
		return false
	}
	switch cand.form {
	case "10-K/A", "10-Q/A", "20-F/A", "40-F/A":
		return cand.verifiedRestatement && candRep == affRep
	case "10-K", "20-F", "40-F":
		return cand.verifiedUnqualifiedAnnual && !candPeriod.Before(affPeriod)
	default:
		return false
	}
}

// buildSECSafetyScan 对完整 <= asOf 历史申报扫描周期报表覆盖与 12b-25 / Item 4.02 客观解除状态（严禁 30 天自动过期）。
func buildSECSafetyScan(code string, rows []secHistoryFilingRow, recentCutoff time.Time, nyLoc *time.Location) SECSafetyScan {
	scan := SECSafetyScan{
		Code:      code,
		QueriedOK: true,
		HasCIK:    true,
	}
	hasDomesticPeriodic := false
	hasFPIPeriodic := false
	has6K := false

	for _, r := range rows {
		switch r.form {
		case "10-K", "10-K/A", "10-Q", "10-Q/A":
			hasDomesticPeriodic = true
		case "20-F", "20-F/A", "40-F", "40-F/A":
			hasFPIPeriodic = true
		case "6-K", "6-K/A":
			has6K = true
		}
	}
	scan.HasPeriodicFiling = hasDomesticPeriodic || hasFPIPeriodic
	scan.IsFPI = !hasDomesticPeriodic && (hasFPIPeriodic || has6K)

	var maxShock time.Time
	var maxShockCode string
	recordShock := func(ts time.Time, codeTag string) {
		if ts.IsZero() {
			return
		}
		if maxShock.IsZero() || ts.After(maxShock) {
			maxShock = ts
			maxShockCode = codeTag
		}
	}

	for idx, r := range rows {
		fDateParsed, okDate := parseStrictISODate(strings.TrimSpace(r.filingDate))
		isRecent := okDate && !fDateParsed.Before(recentCutoff)

		isNT10Q := r.form == "NT 10-Q" || r.form == "NT 10-Q/A"
		isNT10K := r.form == "NT 10-K" || r.form == "NT 10-K/A"
		isNT20F := r.form == "NT 20-F" || r.form == "NT 20-F/A"
		isNT40F := r.form == "NT 40-F" || r.form == "NT 40-F/A"
		if isNT10Q || isNT10K || isNT20F || isNT40F {
			resolved := false
			for j, cand := range rows {
				if j == idx {
					continue
				}
				if isValid12b25Cure(cand, r) {
					resolved = true
					break
				}
			}
			if !resolved {
				scan.Unresolved12b25 = true
				scan.FlagDetails = append(scan.FlagDetails, SafetyFlagDetail{
					FlagCode:       "delayed_periodic_filing_12b25",
					Form:           r.form,
					Accn:           r.accn,
					FilingDate:     r.filingDate,
					AcceptedAt:     r.acceptedAt,
					AffectedPeriod: r.reportDate,
					ResolutionRule: "strictly_later_matching_period_periodic_filing",
				})
				if isRecent {
					recordShock(filingTimestampUTC(r.filingDate, r.acceptedAt, nyLoc), "delayed_periodic_filing_12b25")
				}
			}
		}

		if r.form == "8-K" || r.form == "8-K/A" {
			has402 := false
			hasMaterialShockItem := false
			shockTag := ""
			for _, it := range r.items {
				switch it {
				case "4.02":
					has402 = true
				case "1.03", "2.04", "2.06", "3.01", "4.01":
					hasMaterialShockItem = true
					shockTag = "8k_item_" + it
				}
			}
			if has402 {
				resolved402 := false
				for j, cand := range rows {
					if j == idx {
						continue
					}
					if isValidItem402Cure(cand, r) {
						resolved402 = true
						break
					}
				}
				if !resolved402 {
					scan.UnresolvedItem402 = true
					aff := r.affectedPeriod
					if aff == "" {
						aff = r.reportDate
					}
					scan.FlagDetails = append(scan.FlagDetails, SafetyFlagDetail{
						FlagCode:       "financial_non_reliance_402",
						Form:           r.form,
						Accn:           r.accn,
						FilingDate:     r.filingDate,
						AcceptedAt:     r.acceptedAt,
						AffectedPeriod: aff,
						ResolutionRule: "strictly_later_verified_restatement_or_unqualified_annual_audit",
					})
					if isRecent {
						recordShock(filingTimestampUTC(r.filingDate, r.acceptedAt, nyLoc), "financial_non_reliance_402")
					}
				}
			} else if hasMaterialShockItem && isRecent {
				recordShock(filingTimestampUTC(r.filingDate, r.acceptedAt, nyLoc), shockTag)
			}
		}
	}

	if !maxShock.IsZero() {
		t := maxShock.UTC()
		scan.LatestFilingShockAt = &t
		scan.LatestFilingShockCode = maxShockCode
	}
	return scan
}

// RTHCloseUTC 返回指定美股交易日（YYYY-MM-DD）的常规盘收盘 UTC 时刻：
// NYSE 法定半日市为 13:00 America/New_York，常规交易日为 16:00 America/New_York；周末与法定休市日返回 zero。
func RTHCloseUTC(barDate string, nyLoc *time.Location) time.Time {
	closeAt, ok := NYSERegularCloseTime(strings.TrimSpace(barDate), nyLoc)
	if !ok {
		return time.Time{}
	}
	return closeAt.UTC()
}

func parseOptFloat(s *string) (float64, bool) {
	if s == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(*s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// SafetyGateInput 汇总单只自选标的的三态安全门判定输入（BRIEF-20261209-M5 v4 §6.2）。
type SafetyGateInput struct {
	MarketSupportStatus string
	InstrumentSubtype   string
	QuantHistoryStatus  string
	QuantBarCount       int
	SPYReady            bool
	SECScan             SECSafetyScan
	Fundamental         *FundamentalItem
}

// EvaluateSafetyGate 执行正交三态安全门分类（严格对齐 BRIEF-20261209-M5 v4 §6.2 与 contract-checks.json）：
//   - flag_present：命中 delayed_periodic_filing_12b25、financial_non_reliance_402、severe_cash_burn_leverage
//     （TTM Economic FCF < 0 [必须基于经验证 SBC，含显式有证据 0 值，缺失/未映射绝不填 0] && net_cash < 0 && operating_margin_ttm < 0）、
//     或 leveraged_or_inverse_etf（如 US.SKHX）；
//   - coverage_unknown：未命中 flag_present，但市场不支持、缺少 CIK 或 10-K/10-Q/20-F/40-F 周期报表、缺少 7 项对齐 TTM/时点核心 XBRL 事实任一
//     （严禁用单季利润率替代缺失的 TTM 经营利润率，回应 F4）、非杠杆基金无企业财报、或已完成前复权日线 < 21 根 / SPY 基准缺失；
//   - verified_clear：仅当全部核验齐全且零红旗时成立。
func EvaluateSafetyGate(in SafetyGateInput) (status string, flags []string) {
	var redFlags []string
	addFlag := func(dst *[]string, code string) {
		for _, c := range *dst {
			if c == code {
				return
			}
		}
		*dst = append(*dst, code)
	}

	if in.SECScan.Unresolved12b25 {
		addFlag(&redFlags, "delayed_periodic_filing_12b25")
	}
	if in.SECScan.UnresolvedItem402 {
		addFlag(&redFlags, "financial_non_reliance_402")
	}
	if in.InstrumentSubtype == "leveraged_etf" {
		addFlag(&redFlags, "leveraged_or_inverse_etf")
	}

	if fn := in.Fundamental; fn != nil {
		econFCF, hasEconFCF := parseOptFloat(fn.TTMEconomicFCF)
		_, hasVerifiedSBC := parseOptFloat(fn.TTMSBC)
		netCashVal, hasNetCash := parseOptFloat(fn.NetCash)
		// F4：严格只接收同一报告期末对齐的过去十二个月（TTM）经营利润率、TTM Economic FCF 与净现金！
		ttmOpMargin, hasTTMOpMargin := parseOptFloat(fn.TTMOperatingMarginPct)
		if hasAlignedSafetyPeriods(fn) &&
			hasEconFCF && hasVerifiedSBC && hasNetCash && hasTTMOpMargin &&
			econFCF < 0 && netCashVal < 0 && ttmOpMargin < 0 {
			addFlag(&redFlags, "severe_cash_burn_leverage")
		}
	}

	if len(redFlags) > 0 {
		return SafetyStatusFlagPresent, redFlags
	}

	var unknown []string
	if in.MarketSupportStatus != provider.MarketCapabilitySupported {
		addFlag(&unknown, "unsupported_market_by_opend")
	}
	if in.InstrumentSubtype == "etf_or_fund" || in.InstrumentSubtype == "other" {
		addFlag(&unknown, "non_operating_fund_coverage_unmodeled")
	}
	if in.QuantHistoryStatus == StatusQuotaProtected || in.QuantHistoryStatus == StatusQuotaExhausted {
		addFlag(&unknown, "price_history_quota_exhausted")
	} else if in.QuantHistoryStatus != StatusOK || in.QuantBarCount < 21 || !in.SPYReady {
		addFlag(&unknown, "insufficient_rth_bars_or_spy_benchmark")
	}

	if !in.SECScan.QueriedOK || !in.SECScan.HasCIK {
		addFlag(&unknown, "sec_cik_or_submissions_unavailable")
	} else if !in.SECScan.HasPeriodicFiling {
		addFlag(&unknown, "no_sec_periodic_filing_10k_10q_20f_40f")
	}

	fn := in.Fundamental
	if fn == nil || fn.Status == StatusUnavailable || fn.Status == StatusWarmingUp || fn.LatestFilingPendingXBRL {
		addFlag(&unknown, "xbrl_fundamentals_unavailable_or_pending")
	} else {
		// F4：七项核心事实均须具备同一报告期末对齐的 TTM 流量与资产负债表时点存量，跨期混拼一律归入 coverage_unknown -> ABSTAIN。
		if fn.TTMRevenue == nil {
			addFlag(&unknown, "missing_verified_ttm_revenue")
		}
		if fn.TTMOperatingMarginPct == nil {
			addFlag(&unknown, "missing_verified_ttm_operating_margin")
		}
		if fn.TTMOCF == nil {
			addFlag(&unknown, "missing_verified_ocf")
		}
		if fn.TTMCapEx == nil {
			addFlag(&unknown, "missing_verified_capex")
		}
		if fn.TTMSBC == nil || fn.TTMEconomicFCF == nil {
			addFlag(&unknown, "missing_verified_sbc")
		}
		if fn.CashAndInvestments == nil {
			addFlag(&unknown, "missing_verified_cash")
		}
		if fn.TotalDebt == nil || fn.NetCash == nil {
			addFlag(&unknown, "missing_verified_total_debt")
		}
		if !hasAlignedSafetyPeriods(fn) {
			addFlag(&unknown, "mismatched_fundamental_periods")
		}
	}

	if len(unknown) > 0 {
		return SafetyStatusCoverageUnknown, unknown
	}
	return SafetyStatusVerifiedClear, []string{}
}

// hasAlignedSafetyPeriods 校验 TTM 经营利润率、TTM Economic FCF 与资产负债表净现金是否来自完全相同的最新报告期末（回应 F4）：
// 若任一报告期末元数据已填写（ComputeFundamentalMetrics 恒填写 LatestPeriodEnd 与各支柱期末），则三者必须非空且与 LatestPeriodEnd 严格一致。
func hasAlignedSafetyPeriods(fn *FundamentalItem) bool {
	if fn == nil {
		return false
	}
	incEnd := strings.TrimSpace(fn.TTMIncomePeriodEnd)
	cfEnd := strings.TrimSpace(fn.TTMCashFlowPeriodEnd)
	bsEnd := strings.TrimSpace(fn.BalanceSheetPeriodEnd)
	latestEnd := strings.TrimSpace(fn.LatestPeriodEnd)
	if incEnd == "" && cfEnd == "" && bsEnd == "" && latestEnd == "" {
		return true
	}
	if incEnd == "" || cfEnd == "" || bsEnd == "" {
		return false
	}
	if incEnd != cfEnd || incEnd != bsEnd {
		return false
	}
	if latestEnd != "" && incEnd != latestEnd {
		return false
	}
	return true
}

// hasCalendarAligned5DFlow 强制要求五日分档资金流具备恰好 5 条日度明细，且日期、逐日成交额合计与逐日主力净额合计全部核验通过（回应 F2 及旧版 v9 零明细回归）。
func hasCalendarAligned5DFlow(tradingDate string, mainNet5D, rthTurnover5D float64, days []store.CapitalFlowCacheDay) bool {
	if len(days) != 5 {
		return false
	}
	expected, ok := TrailingNYSETradingDates(strings.TrimSpace(tradingDate), 5)
	if !ok || rthTurnover5D <= 0 || math.IsNaN(rthTurnover5D) || math.IsInf(rthTurnover5D, 0) ||
		math.IsNaN(mainNet5D) || math.IsInf(mainNet5D, 0) {
		return false
	}
	var sumTurn, sumMain float64
	for i := 0; i < 5; i++ {
		if strings.TrimSpace(days[i].Date) != expected[i] {
			return false
		}
		if days[i].RTHTurnover <= 0 || math.IsNaN(days[i].RTHTurnover) || math.IsInf(days[i].RTHTurnover, 0) ||
			math.IsNaN(days[i].MainInFlow) || math.IsInf(days[i].MainInFlow, 0) {
			return false
		}
		sumTurn += days[i].RTHTurnover
		sumMain += days[i].MainInFlow
	}
	tolTurn := math.Max(1.0, math.Abs(rthTurnover5D)*1e-6)
	tolMain := math.Max(1.0, math.Abs(mainNet5D)*1e-6)
	return math.Abs(sumTurn-rthTurnover5D) <= tolTurn && math.Abs(sumMain-mainNet5D) <= tolMain
}

// IsValidCompletedFlowStatus 判断缓存行的状态字段是否代表已落库的有效完成盘分档数据（统一供判定器与冷启动看板复用，回应 F2/P3）。
func IsValidCompletedFlowStatus(status string) bool {
	return status == "ok" || status == "live" || status == "cached"
}

// FlowEvalResult 是 EvaluateFlowState 的确定性输出（严格对齐 §6.3）。
type FlowEvalResult struct {
	FlowState       string     `json:"flow_state"`
	FlowSourceKind  string     `json:"flow_source_kind"` // opend_rth_size_tiers | daily_ohlcv_proxy | none
	FlowTradingDate string     `json:"flow_trading_date,omitempty"`
	FlowSampledAt   *time.Time `json:"flow_sampled_at,omitempty"`
	FlowIsStale     bool       `json:"flow_is_stale"`
}

// EvaluateFlowState 按严格优先级 1..8 判定完成盘（RTH_COMPLETED）分档资金流或量价代理状态（BRIEF-20261209-M5 v4 §6.3 / F2）。
func EvaluateFlowState(
	marketSupportStatus string,
	latestCompletedRTHDate string,
	quant *HoldingQuantItem,
	flowCache *store.CapitalFlowCacheRow,
	nyLoc *time.Location,
) FlowEvalResult {
	// 优先级 1（前置）：不支持市场
	if marketSupportStatus != provider.MarketCapabilitySupported {
		return FlowEvalResult{FlowState: FlowStateUnavailable, FlowSourceKind: FlowSourceNone}
	}

	hasValid21DBars := quant != nil && quant.PriceHistoryStatus == StatusOK && quant.BarCount >= 21 && quant.LatestBarDate != ""
	var (
		volRatio20D, hasVolRatio = 0.0, false
		retCCPct, hasRetCC       = 0.0, false
		openGapPct, hasOpenGap   = 0.0, false
		intraOCPct, hasIntraOC   = 0.0, false
		turn1D, hasTurn1D        = 0.0, false
		turn5D, hasTurn5D        = 0.0, false
	)
	if hasValid21DBars {
		volRatio20D, hasVolRatio = parseOptFloat(quant.CompletedBarVolRatio20D)
		retCCPct, hasRetCC = parseOptFloat(quant.CompletedBarReturn1DPct)
		openGapPct, hasOpenGap = parseOptFloat(quant.CompletedBarOpenGapPct)
		intraOCPct, hasIntraOC = parseOptFloat(quant.CompletedBarIntradayOCPct)
		turn1D, hasTurn1D = parseOptFloat(quant.CompletedTurnover1D)
		turn5D, hasTurn5D = parseOptFloat(quant.CompletedTurnover5D)
	}
	dailyRetCC := retCCPct / 100.0
	openGap := openGapPct / 100.0
	intraRetOC := intraOCPct / 100.0

	targetDate := strings.TrimSpace(latestCompletedRTHDate)

	// F2：仅当 SessionType 严格等于 "RTH_COMPLETED" 且状态有效时才视为已完成分档缓存；RTH_LIVE / INCOMPLETE 一律拒绝！
	hasTierCache := flowCache != nil &&
		flowCache.SessionType == "RTH_COMPLETED" &&
		IsValidCompletedFlowStatus(flowCache.FlowStatus) &&
		strings.TrimSpace(flowCache.TradingDate) != "" &&
		!flowCache.SampledAt.IsZero()

	var sampledPtr *time.Time
	if flowCache != nil && !flowCache.SampledAt.IsZero() {
		t := flowCache.SampledAt.UTC()
		sampledPtr = &t
	}

	if hasTierCache {
		checkDate := targetDate
		if checkDate == "" {
			checkDate = flowCache.TradingDate
		}
		tClose := RTHCloseUTC(checkDate, nyLoc)
		tierStale := tClose.IsZero() ||
			(targetDate != "" && flowCache.TradingDate != targetDate) ||
			flowCache.SampledAt.UTC().Before(tClose) ||
			(hasValid21DBars && quant.LatestBarDate != checkDate)
		if tierStale {
			// 优先级 2：STALE_UNCONFIRMED
			return FlowEvalResult{
				FlowState:       FlowStateStaleUnconfirmed,
				FlowSourceKind:  FlowSourceOpenDRTHSizeTiers,
				FlowTradingDate: flowCache.TradingDate,
				FlowSampledAt:   sampledPtr,
				FlowIsStale:     true,
			}
		}

		effTurn1D := flowCache.RTHTurnover1D
		if effTurn1D <= 0 && hasTurn1D {
			effTurn1D = turn1D
		}
		effTurn5D := flowCache.RTHTurnover5D
		if effTurn5D <= 0 && hasTurn5D {
			effTurn5D = turn5D
		}
		hasVerified5D := effTurn5D > 0 && hasCalendarAligned5DFlow(checkDate, flowCache.MainNet5D, effTurn5D, flowCache.Days)
		if effTurn1D > 0 {
			mainRatio1D := flowCache.MainNet1D / effTurn1D
			mainRatio5D := 0.0
			if hasVerified5D {
				mainRatio5D = flowCache.MainNet5D / effTurn5D
			}
			// 优先级 3（分档源）：DISTRIBUTION
			if mainRatio1D <= -0.05 || (mainRatio1D < 0 && hasVerified5D && mainRatio5D <= -0.05) {
				return FlowEvalResult{
					FlowState:       FlowStateDistribution,
					FlowSourceKind:  FlowSourceOpenDRTHSizeTiers,
					FlowTradingDate: flowCache.TradingDate,
					FlowSampledAt:   sampledPtr,
				}
			}
			// 优先级 4：TIER_DIVERGENCE_HYPOTHESIS（大单净买 >= +3% 且小单净卖 < 0）
			if mainRatio1D >= 0.03 && flowCache.SmallNet1D < 0 {
				return FlowEvalResult{
					FlowState:       FlowStateTierDivergenceHypothesis,
					FlowSourceKind:  FlowSourceOpenDRTHSizeTiers,
					FlowTradingDate: flowCache.TradingDate,
					FlowSampledAt:   sampledPtr,
				}
			}
			// 优先级 5：ACCUMULATION（大单净买 >= +2% 且具备真实 5 日净流入 > 0）
			if mainRatio1D >= 0.02 && hasVerified5D && mainRatio5D > 0 {
				return FlowEvalResult{
					FlowState:       FlowStateAccumulation,
					FlowSourceKind:  FlowSourceOpenDRTHSizeTiers,
					FlowTradingDate: flowCache.TradingDate,
					FlowSampledAt:   sampledPtr,
				}
			}
			// 优先级 7（非过期分档源）：DRY_UP_HOLD
			if hasRetCC && hasVolRatio && math.Abs(dailyRetCC) <= 0.015 && volRatio20D <= 0.75 {
				return FlowEvalResult{
					FlowState:       FlowStateDryUpHold,
					FlowSourceKind:  FlowSourceOpenDRTHSizeTiers,
					FlowTradingDate: flowCache.TradingDate,
					FlowSampledAt:   sampledPtr,
				}
			}
			// 优先级 8：NEUTRAL_FLOW
			return FlowEvalResult{
				FlowState:       FlowStateNeutralFlow,
				FlowSourceKind:  FlowSourceOpenDRTHSizeTiers,
				FlowTradingDate: flowCache.TradingDate,
				FlowSampledAt:   sampledPtr,
			}
		}
	}

	// 量价代理路径（daily_ohlcv_proxy）：先检查完成盘日线是否齐全及是否严格对齐交易日历已完成日
	if !hasValid21DBars || !hasVolRatio || !hasRetCC {
		// 优先级 1：冷缓存且无有效完成盘 21 日量价数据
		return FlowEvalResult{FlowState: FlowStateUnavailable, FlowSourceKind: FlowSourceNone}
	}
	barCloseUTC := RTHCloseUTC(quant.LatestBarDate, nyLoc)
	var barClosePtr *time.Time
	if !barCloseUTC.IsZero() {
		barClosePtr = &barCloseUTC
	}
	if barCloseUTC.IsZero() || (targetDate != "" && quant.LatestBarDate != targetDate) {
		// 优先级 2：日线缓存未对齐交易日历最新完成盘（如 16:05 ET 仍停留在昨日日线）-> STALE_UNCONFIRMED
		return FlowEvalResult{
			FlowState:       FlowStateStaleUnconfirmed,
			FlowSourceKind:  FlowSourceDailyOHLCVProxy,
			FlowTradingDate: quant.LatestBarDate,
			FlowSampledAt:   barClosePtr,
			FlowIsStale:     true,
		}
	}

	// 优先级 3（代理源）：DISTRIBUTION
	if dailyRetCC <= -0.015 && volRatio20D >= 1.25 {
		return FlowEvalResult{
			FlowState:       FlowStateDistribution,
			FlowSourceKind:  FlowSourceDailyOHLCVProxy,
			FlowTradingDate: quant.LatestBarDate,
			FlowSampledAt:   barClosePtr,
		}
	}
	// 优先级 6（仅代理源）：PROXY_ACCUMULATION
	gapReclaimed := hasOpenGap && hasIntraOC && openGap <= -0.020 && intraRetOC >= 0.015 && volRatio20D >= 1.25
	if (dailyRetCC >= 0.010 && volRatio20D >= 1.30) || gapReclaimed {
		return FlowEvalResult{
			FlowState:       FlowStateProxyAccumulation,
			FlowSourceKind:  FlowSourceDailyOHLCVProxy,
			FlowTradingDate: quant.LatestBarDate,
			FlowSampledAt:   barClosePtr,
		}
	}
	// 优先级 7：DRY_UP_HOLD
	if math.Abs(dailyRetCC) <= 0.015 && volRatio20D <= 0.75 {
		return FlowEvalResult{
			FlowState:       FlowStateDryUpHold,
			FlowSourceKind:  FlowSourceDailyOHLCVProxy,
			FlowTradingDate: quant.LatestBarDate,
			FlowSampledAt:   barClosePtr,
		}
	}
	// 优先级 8：NEUTRAL_FLOW
	return FlowEvalResult{
		FlowState:       FlowStateNeutralFlow,
		FlowSourceKind:  FlowSourceDailyOHLCVProxy,
		FlowTradingDate: quant.LatestBarDate,
		FlowSampledAt:   barClosePtr,
	}
}

// PanicEvalInput 汇总单只自选标的的恐慌后回升判定输入（严格对齐 BRIEF-20261209-M5 v4 §6.4）。
type PanicEvalInput struct {
	SafetyStatus      string
	Flow              FlowEvalResult
	Quant             *HoldingQuantItem
	VIXClose          *float64
	LastPriceShockAt  *time.Time
	LastFilingShockAt *time.Time
	NYLoc             *time.Location
}

// PanicEvalDetails 同时返回最终状态与中间布尔不变量（供服务端六态 Clamping 复用 post_close_new_shock）。
type PanicEvalDetails struct {
	Status                          string `json:"status"`
	PostCloseNewShock               bool   `json:"post_close_new_shock"`
	OversoldShock                   bool   `json:"oversold_shock"`
	CompletedSessionReboundEvidence bool   `json:"completed_session_rebound_evidence"`
}

// EvaluatePanicReboundStatus 按严格优先级 1..6 判定恐慌与回升状态（BRIEF-20261209-M5 v4 §6.4 / D4 / D5）。
func EvaluatePanicReboundStatus(in PanicEvalInput) PanicEvalDetails {
	var latestShockAt *time.Time
	considerShock := func(ts *time.Time) {
		if ts == nil || ts.IsZero() {
			return
		}
		u := ts.UTC()
		if latestShockAt == nil || u.After(*latestShockAt) {
			latestShockAt = &u
		}
	}
	considerShock(in.LastPriceShockAt)
	considerShock(in.LastFilingShockAt)

	// d = completed_evidence_date：同日完整日线与流向证据均已就绪时，t_completed_evidence = t_rth_close(d)，否则为 nil。
	var tCompletedEvidence *time.Time
	hasQuantOK := in.Quant != nil && in.Quant.PriceHistoryStatus == StatusOK && in.Quant.BarCount >= 21 && in.Quant.LatestBarDate != ""
	if hasQuantOK && in.Flow.FlowSourceKind != FlowSourceNone && !in.Flow.FlowIsStale && in.Flow.FlowState != FlowStateUnavailable && in.Flow.FlowState != FlowStateStaleUnconfirmed {
		evidenceDate := in.Quant.LatestBarDate
		if in.Flow.FlowTradingDate == "" || in.Flow.FlowTradingDate == evidenceDate {
			tc := RTHCloseUTC(evidenceDate, in.NYLoc)
			if !tc.IsZero() {
				tCompletedEvidence = &tc
			}
		}
	}

	isStale := in.Flow.FlowIsStale || in.Flow.FlowState == FlowStateStaleUnconfirmed

	postCloseNewShock := latestShockAt != nil &&
		(tCompletedEvidence == nil || !tCompletedEvidence.After(*latestShockAt) || isStale)

	priceShockUnresolved := in.LastPriceShockAt != nil && !in.LastPriceShockAt.IsZero() &&
		(tCompletedEvidence == nil || !tCompletedEvidence.After(in.LastPriceShockAt.UTC()) || isStale)

	ret5D, hasRet5D := 0.0, false
	if in.Quant != nil {
		if v, ok := parseOptFloat(in.Quant.Ret5DPct); ok {
			ret5D = v / 100.0
			hasRet5D = true
		}
	}
	vixHigh := in.VIXClose != nil && !math.IsNaN(*in.VIXClose) && *in.VIXClose >= 28.0
	oversoldShock := (hasRet5D && ret5D <= -0.080) || vixHigh || priceShockUnresolved

	reboundFlow := in.Flow.FlowState == FlowStateTierDivergenceHypothesis ||
		in.Flow.FlowState == FlowStateAccumulation ||
		in.Flow.FlowState == FlowStateProxyAccumulation

	dryUpStabilize := false
	if hasQuantOK {
		prevRetPct, okPR := parseOptFloat(in.Quant.PrevBarReturn1DPct)
		prevVolR, okPV := parseOptFloat(in.Quant.PrevBarVolRatio20D)
		curVolR, okCV := parseOptFloat(in.Quant.CompletedBarVolRatio20D)
		curRetPct, okCR := parseOptFloat(in.Quant.CompletedBarReturn1DPct)
		if okPR && okPV && okCV && okCR {
			if (prevRetPct/100.0) <= -0.030 && prevVolR >= 1.30 && curVolR <= 0.75 && math.Abs(curRetPct/100.0) <= 0.010 {
				dryUpStabilize = true
			}
		}
	}

	completedReboundEvidence := !postCloseNewShock &&
		in.Flow.FlowState != FlowStateStaleUnconfirmed &&
		tCompletedEvidence != nil &&
		(reboundFlow || dryUpStabilize)

	out := PanicEvalDetails{
		PostCloseNewShock:               postCloseNewShock,
		OversoldShock:                   oversoldShock,
		CompletedSessionReboundEvidence: completedReboundEvidence,
	}

	// 优先级 1：UNVERIFIED_COVERAGE
	if in.SafetyStatus == SafetyStatusCoverageUnknown {
		out.Status = PanicStatusUnverifiedCoverage
		return out
	}
	// 优先级 2：FALLING_KNIFE_WARNING
	if in.SafetyStatus == SafetyStatusFlagPresent && oversoldShock {
		out.Status = PanicStatusFallingKnifeWarning
		return out
	}
	// 优先级 3：SAFETY_GATE_BLOCKED（非超跌但存在未解除红旗，堵死 D4 非超跌红旗穿透漏洞）
	if in.SafetyStatus == SafetyStatusFlagPresent && !oversoldShock {
		out.Status = PanicStatusSafetyGateBlocked
		return out
	}
	// 优先级 4：OVERSOLD_WAITING_POST_SHOCK_RTH
	if in.SafetyStatus == SafetyStatusVerifiedClear && oversoldShock && postCloseNewShock {
		out.Status = PanicStatusOversoldWaitingPostShockRTH
		return out
	}
	// 优先级 5：CONFIRMED_REBOUND_SETUP
	if in.SafetyStatus == SafetyStatusVerifiedClear && oversoldShock && !postCloseNewShock && completedReboundEvidence {
		out.Status = PanicStatusConfirmedReboundSetup
		return out
	}
	// 优先级 6：OVERSOLD_WAITING_FLOW / NONE
	if in.SafetyStatus == SafetyStatusVerifiedClear && oversoldShock {
		out.Status = PanicStatusOversoldWaitingFlow
		return out
	}
	out.Status = PanicStatusNone
	return out
}

// WatchlistQuoteShock 让 GET 和 v3 按同一采样时间和 NYSE 时段判定价格冲击。
// 盘前数据可在当日收盘前被观测；盘后数据只在当日收盘后接纳。
func WatchlistQuoteShock(q opend.BenchmarkQuote, observedAt time.Time, nyLoc *time.Location) (time.Time, string, bool) {
	if nyLoc == nil {
		nyLoc = NYLocation()
	}
	sampledAt := observedAt
	hasQuoteTime := q.QuoteAsOf != nil && !q.QuoteAsOf.IsZero()
	if hasQuoteTime {
		sampledAt = *q.QuoteAsOf
	}
	sampledNY := sampledAt.In(nyLoc)
	observedNY := observedAt.In(nyLoc)
	date := observedNY.Format("2006-01-02")
	closeAt, tradingDay := NYSERegularCloseTime(date, nyLoc)
	if !tradingDay || sampledNY.Format("2006-01-02") != date {
		return time.Time{}, "", false
	}
	if !observedNY.Before(closeAt) {
		// 盘后字段无独立时间戳。没有可信快照时点时不以任务时间重记旧数据。
		if hasQuoteTime && !sampledNY.Before(closeAt) && q.AfterMarket != nil {
			return watchlistShockFromPct(sampledAt, q.AfterMarket.ChangePct)
		}
		return time.Time{}, "", false
	}
	if !sampledNY.Before(closeAt) {
		return time.Time{}, "", false
	}
	if q.PreMarket != nil {
		if at, pct, ok := watchlistShockFromPct(sampledAt, q.PreMarket.ChangePct); ok {
			return at, pct, true
		}
	}
	openAt := time.Date(sampledNY.Year(), sampledNY.Month(), sampledNY.Day(), 9, 30, 0, 0, nyLoc)
	if !sampledNY.Before(openAt) && !observedNY.Before(openAt) {
		return watchlistShockFromPct(sampledAt, q.ChangePct)
	}
	return time.Time{}, "", false
}

func watchlistShockFromPct(at time.Time, rawPct *string) (time.Time, string, bool) {
	if rawPct != nil {
		value, err := strconv.ParseFloat(strings.TrimSpace(*rawPct), 64)
		if err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && value <= -2.5 {
			return at.UTC(), fmt.Sprintf("%.4f", value/100), true
		}
	}
	return time.Time{}, "", false
}
