// Package market 在可信 Go 后端侧采集免费、公开的宏观、事件、定量价格结构与时点一致 XBRL 基本面数据
// （M3 BRIEF-20261208-M3 v2 + M4A BRIEF-20261208-M4 v3）。
// 仅发送公开美股代码或日期，绝不携带账户号、数量、成本、盈亏或用户备注；
// 所有外部不可信文本经纯文本清洗与硬截断，并标注 untrusted_external_text=true。
package market

import (
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
)

// 后端受控状态与原因枚举（绝不把上游原始错误正文放入可信控制字段）。
const (
	StatusOK                 = "ok"
	StatusPartial            = "partial"
	StatusUnavailable        = "unavailable"
	StatusWarmingUp          = "warming_up"
	StatusStaleRehabMismatch = "stale_rehab_mismatch"
	StatusQuotaProtected     = "quota_protected"
	StatusQuotaExhausted     = "quota_exhausted"

	ReasonNone                = ""
	ReasonTimeout             = "timeout"
	ReasonBudgetExhausted     = "budget_exhausted"
	ReasonUpstreamError       = "upstream_error"
	ReasonParseError          = "parse_error"
	ReasonOpenDOffline        = "opend_offline"
	ReasonEmptySymbols        = "no_eligible_us_symbols"
	ReasonBlockedDest         = "destination_blocked"
	ReasonSizeLimit           = "response_too_large"
	ReasonQuotaProtected      = "quota_protected"
	ReasonQuotaExhausted      = "quota_exhausted"
	ReasonColdCache           = "cold_cache"
	ReasonRehabMismatch       = "rehab_mismatch"
	ReasonProviderUnavailable = "history_provider_unavailable"
	ReasonCacheUnavailable    = "cache_unavailable"

	ReturnBasisBrokerForwardAdjusted = "broker_forward_adjusted_return"
)

const (
	DefaultMaxSnapshotBytes   = 128 << 10 // 最终 MarketSnapshot UTF-8 字节硬上限 128 KiB
	MaxHoldingsToQuery        = 12        // 按权重排序最多查询前 12 只美股持仓
	MaxWatchlistUSQuery       = 25        // M5 自选池最多查询 25 只美股标的
	MaxWatchlistSyncXBRL      = 6         // M5 自选池单轮最多同步拉取 6 只未缓存 XBRL（其余走暖缓存或 warming_up）
	MaxSECPerSymbol           = 5
	MaxNewsPerSymbol          = 3
	MaxEarningsItems          = 36  // 按 (code,date) 去重后财报总条目硬上限（12 持仓 × 3）
	MaxDailyBarsWindow        = 260 // D1 一致性前复权日线窗口（约 1.03 交易年，覆盖 SMA200/52W/6M）
	MinRemainKLQuota          = 30  // D1 历史 K 线剩余额度保护水位（低于 30 跳过未拉取新标的）
	MinRemainWatchlistKLQuota = 21  // M5 自选池历史日线安全保留底线（remainQuota <= 20 停止拉取新标的并标 quota_exhausted）
	MaxSyncXBRLPerCollect     = 2   // M4A/M5 单次同步请求最多拉取 2 只未缓存标的 companyfacts，保入口预算
	SECWindowDays             = 14
	NewsWindowDays            = 3
	EarningsHorizonDays       = 7
	FREDLookbackDays          = 60
	MaxTitleRunes             = 160
	MaxPublisherRunes         = 60
	WindowTimezone            = "America/New_York"
)

// DefaultBenchmarkCodes 是固定公开美股大盘/资产代理 ETF（走 OpenD 3203，不占订阅额度）。
var DefaultBenchmarkCodes = []string{"US.SPY", "US.QQQ", "US.IWM", "US.TLT", "US.GLD"}

// Snapshot 是注入 daily_baseline 的结构化外部市场、事件、定量与基本面快照（M3 + M4A）。
type Snapshot struct {
	UntrustedExternalText bool                  `json:"untrusted_external_text"`
	CollectedAt           time.Time             `json:"collected_at"`
	WindowTZ              string                `json:"window_tz"`
	Benchmarks            BenchmarksSection     `json:"benchmarks"`
	Treasury              TreasurySection       `json:"treasury"`
	VIX                   VIXSection            `json:"vix"`
	MacroCredit           *MacroCreditSection   `json:"macro_credit,omitempty"`
	HoldingsQuant         *HoldingsQuantSection `json:"holdings_quant,omitempty"`
	Fundamentals          *FundamentalsSection  `json:"fundamentals,omitempty"`
	SECFilings            SECSection            `json:"sec_filings"`
	EarningsCalendar      EarningsSection       `json:"earnings_calendar"`
	News                  NewsSection           `json:"news"`
}

type BenchmarkItem struct {
	Code            string     `json:"code"`
	CurPrice        string     `json:"cur_price"`
	PrevClose       string     `json:"prev_close,omitempty"`
	ChangePct       *string    `json:"change_pct"`
	Volume          string     `json:"volume"`
	QuoteAsOf       *time.Time `json:"quote_as_of"`
	QuoteTimeSource string     `json:"quote_time_source"` // broker / unknown
}

type BenchmarksSection struct {
	Status      string          `json:"status"`
	Reason      string          `json:"reason,omitempty"`
	Source      string          `json:"source"`
	RetrievedAt time.Time       `json:"retrieved_at"`
	Items       []BenchmarkItem `json:"items"`
}

type TreasurySection struct {
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	Source      string    `json:"source"`
	Unit        string    `json:"unit"` // percent
	RetrievedAt time.Time `json:"retrieved_at"`
	Date        string    `json:"date,omitempty"`
	PrevDate    string    `json:"prev_date,omitempty"`
	Y2          *string   `json:"y2"`
	Y10         *string   `json:"y10"`
	Y30         *string   `json:"y30"`
	PrevY10     *string   `json:"prev_y10"`
	Spread10Y2Y *string   `json:"spread_10y_2y"`
}

type VIXSection struct {
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	Source      string    `json:"source"`
	RetrievedAt time.Time `json:"retrieved_at"`
	Date        string    `json:"date,omitempty"`
	Close       *string   `json:"close"`      // CSV CLOSE 列
	PrevClose   *string   `json:"prev_close"` // 前一交易日 CLOSE 列
	High5D      *string   `json:"high_5d"`    // 近 5 个交易日日内 HIGH 列最大值
	Low5D       *string   `json:"low_5d"`     // 近 5 个交易日日内 LOW 列最小值
}

// FREDSeriesItem 表示单条免 Key FRED 宏观序列最新值与 5 交易日变化（单位：百分点）。
type FREDSeriesItem struct {
	SeriesID    string  `json:"series_id"`
	Date        string  `json:"date"`
	Latest      string  `json:"latest"`
	PrevDate    string  `json:"prev_date,omitempty"`
	Prev        *string `json:"prev,omitempty"`
	Change5DPts *string `json:"change_5d_pts,omitempty"`
}

// MacroCreditSection 是 M4A FRED 高收益债利差（BAMLH0A0HYM2）与 10Y 实际利率（DFII10）快照。
type MacroCreditSection struct {
	Status       string          `json:"status"`
	Reason       string          `json:"reason,omitempty"`
	Source       string          `json:"source"`
	Unit         string          `json:"unit"` // percent
	RetrievedAt  time.Time       `json:"retrieved_at"`
	HYOAS        *FREDSeriesItem `json:"hy_oas"`
	RealYield10Y *FREDSeriesItem `json:"real_yield_10y"`
}

// HoldingQuantItem 是单只证券的 3203 估值/结构快照 + 一致性前复权日线派生指标（D1 / R-D1）。
type HoldingQuantItem struct {
	Code               string `json:"code"`
	SnapshotStatus     string `json:"snapshot_status"`      // ok / unavailable
	PriceHistoryStatus string `json:"price_history_status"` // ok / stale_rehab_mismatch / quota_protected / unavailable
	PriceHistoryReason string `json:"price_history_reason,omitempty"`
	ReturnBasis        string `json:"return_basis"` // 固定 broker_forward_adjusted_return

	// 来自 OpenD 3203 的现价、52W 高低点、活跃度、盘前盘后与估值倍数（0 订阅额度、0 历史额度）
	CurPrice            *string                     `json:"cur_price,omitempty"`
	PrevClose           *string                     `json:"prev_close,omitempty"`
	QuoteAsOf           *time.Time                  `json:"-"` // 仅供 D5 内部判定，保留券商报价时点
	ChangePct           *string                     `json:"change_pct,omitempty"`
	High52W             *string                     `json:"high_52w,omitempty"`
	Low52W              *string                     `json:"low_52w,omitempty"`
	DistFrom52WHighPct  *string                     `json:"dist_from_52w_high_pct,omitempty"`
	DistFrom52WLowPct   *string                     `json:"dist_from_52w_low_pct,omitempty"`
	TurnoverRatePct     *string                     `json:"turnover_rate_pct,omitempty"`
	VolumeRatio         *string                     `json:"volume_ratio,omitempty"`
	AmplitudePct        *string                     `json:"amplitude_pct,omitempty"`
	PreMarket           *opend.ExtendedSessionQuote `json:"pre_market,omitempty"`
	AfterMarket         *opend.ExtendedSessionQuote `json:"after_market,omitempty"`
	PETTM               *string                     `json:"pe_ttm,omitempty"`
	PB                  *string                     `json:"pb,omitempty"`
	MarketCap           *string                     `json:"market_cap,omitempty"`
	OutstandingShares   *string                     `json:"outstanding_shares,omitempty"`
	EPS                 *string                     `json:"eps,omitempty"`
	DividendYieldTTMPct *string                     `json:"dividend_yield_ttm_pct,omitempty"`

	// 来自经 3105 rehab_digest + 3 根重叠已收盘 K 线一致性校验后的 RehabType_Forward 日线序列
	BarCount              int     `json:"bar_count"`
	LatestBarDate         string  `json:"latest_bar_date,omitempty"`
	LatestClose           *string `json:"latest_close,omitempty"`
	LatestRawClose        *string `json:"latest_raw_close,omitempty"`
	SMA20                 *string `json:"sma20,omitempty"`
	SMA50                 *string `json:"sma50,omitempty"`
	SMA200                *string `json:"sma200,omitempty"`
	PriceVsSMA20Pct       *string `json:"price_vs_sma20_pct,omitempty"`
	PriceVsSMA50Pct       *string `json:"price_vs_sma50_pct,omitempty"`
	PriceVsSMA200Pct      *string `json:"price_vs_sma200_pct,omitempty"`
	ATR14                 *string `json:"atr14,omitempty"`
	ATR14Pct              *string `json:"atr14_pct,omitempty"`
	RV20Pct               *string `json:"rv20_pct,omitempty"`
	RV60Pct               *string `json:"rv60_pct,omitempty"`
	ExcessRV20VsSPYPct    *string `json:"excess_rv20_vs_spy_pct,omitempty"`
	Ret5DPct              *string `json:"ret_5d_pct,omitempty"`
	Ret21DPct             *string `json:"ret_21d_pct,omitempty"`
	Ret63DPct             *string `json:"ret_63d_pct,omitempty"`
	Ret126DPct            *string `json:"ret_126d_pct,omitempty"`
	ExcessRet5DVsSPYPct   *string `json:"excess_ret_5d_vs_spy_pct,omitempty"`
	ExcessRet21DVsSPYPct  *string `json:"excess_ret_21d_vs_spy_pct,omitempty"`
	ExcessRet63DVsSPYPct  *string `json:"excess_ret_63d_vs_spy_pct,omitempty"`
	ExcessRet126DVsSPYPct *string `json:"excess_ret_126d_vs_spy_pct,omitempty"`
	Overnight5DPct        *string `json:"overnight_5d_pct,omitempty"`
	Intraday5DPct         *string `json:"intraday_5d_pct,omitempty"`

	// M5 已收盘常规时段（RTH_COMPLETED）量价与恐慌锚点（严禁混入未收盘残缺成交量）
	CompletedBarVolRatio20D    *string `json:"completed_bar_vol_ratio_20d,omitempty"`
	CompletedBarReturn1DPct    *string `json:"completed_bar_return_1d_pct,omitempty"`
	CompletedBarOpenGapPct     *string `json:"-"`
	CompletedBarIntradayOCPct  *string `json:"-"`
	PrevBarReturn1DPct         *string `json:"-"`
	PrevBarVolRatio20D         *string `json:"-"`
	CompletedBarCloseAboveOpen *bool   `json:"completed_bar_close_above_open,omitempty"`
	CompletedBarCloseNearHigh  *bool   `json:"completed_bar_close_near_high,omitempty"`
	CompletedTurnover1D        *string `json:"completed_turnover_1d,omitempty"`
	CompletedTurnover5D        *string `json:"completed_turnover_5d,omitempty"`
	MinLowPrior5Bars           *string `json:"min_low_prior_5_bars,omitempty"`
	HadRecentDailyDropShock    bool    `json:"had_recent_daily_drop_shock,omitempty"`
	LatestDailyDropShockDate   string  `json:"latest_daily_drop_shock_date,omitempty"`
}

// HoldingsQuantSection 是 M4A 核心持仓与 US.SPY 基准的估值及一致性价格波动结构节。
type HoldingsQuantSection struct {
	Status         string             `json:"status"`
	Reason         string             `json:"reason,omitempty"`
	Source         string             `json:"source"`
	ReturnBasis    string             `json:"return_basis"`
	BenchmarkCode  string             `json:"benchmark_code"`
	RetrievedAt    time.Time          `json:"retrieved_at"`
	QueriedCodes   []string           `json:"queried_codes"`
	OmittedCodes   []string           `json:"omitted_codes"`
	FailedCodes    []string           `json:"failed_codes"`
	TruncatedCount int                `json:"truncated_count"`
	SPY            *HoldingQuantItem  `json:"spy,omitempty"`
	Items          []HoldingQuantItem `json:"items"`
}

// FundamentalItem 是单只持仓按 accepted_at <= as_of 时点选值后的 SEC XBRL 基本面比率摘要（D2）。
// 任何缺失标签、跨期起点不兼容或币种不匹配一律保持 nil 并记录在 UnknownReasons，绝不补 0。
type FundamentalItem struct {
	Code                    string   `json:"code"`
	CIK                     string   `json:"cik,omitempty"`
	Status                  string   `json:"status"`     // ok / partial / warming_up / unavailable
	SyncState               string   `json:"sync_state"` // synced / pending_xbrl_lag / xbrl_tags_absent / warming_up / unavailable
	ReportingCurrency       string   `json:"reporting_currency,omitempty"`
	LatestPeriodEnd         string   `json:"latest_period_end,omitempty"`
	LatestForm              string   `json:"latest_form,omitempty"`
	LatestFiledDate         string   `json:"latest_filed_date,omitempty"`
	LatestAccn              string   `json:"latest_accn,omitempty"`
	LatestFilingPendingXBRL bool     `json:"latest_filing_pending_xbrl"`
	PendingForm             string   `json:"pending_form,omitempty"`
	PendingFilingDate       string   `json:"pending_filing_date,omitempty"`
	PendingAccn             string   `json:"pending_accn,omitempty"`
	RevenueLatestQ          *string  `json:"revenue_latest_q,omitempty"`
	RevenueYoYPct           *string  `json:"revenue_yoy_pct,omitempty"`
	RevenuePrevYoYPct       *string  `json:"revenue_prev_yoy_pct,omitempty"`
	RevenueAccelPts         *string  `json:"revenue_accel_pts,omitempty"`
	RevenueQoQPct           *string  `json:"revenue_qoq_pct,omitempty"`
	GrossMarginPct          *string  `json:"gross_margin_pct,omitempty"`
	GrossMarginYoYChangePts *string  `json:"gross_margin_yoy_change_pts,omitempty"`
	OperatingMarginPct      *string  `json:"operating_margin_pct,omitempty"`
	OperatingMarginYoYPts   *string  `json:"operating_margin_yoy_change_pts,omitempty"`
	TTMRevenue              *string  `json:"ttm_revenue,omitempty"`
	TTMOperatingMarginPct   *string  `json:"ttm_operating_margin_pct,omitempty"`
	TTMIncomePeriodEnd      string   `json:"ttm_income_period_end,omitempty"`
	TTMOCF                  *string  `json:"ttm_ocf,omitempty"`
	TTMCapEx                *string  `json:"ttm_capex,omitempty"`
	TTMFCF                  *string  `json:"ttm_fcf,omitempty"`
	TTMSBC                  *string  `json:"ttm_sbc,omitempty"`
	TTMEconomicFCF          *string  `json:"ttm_economic_fcf,omitempty"`
	TTMCashFlowPeriodEnd    string   `json:"ttm_cash_flow_period_end,omitempty"`
	FCFYieldPct             *string  `json:"fcf_yield_pct,omitempty"`
	EconomicFCFYieldPct     *string  `json:"economic_fcf_yield_pct,omitempty"`
	AccrualRatioPct         *string  `json:"accrual_ratio_pct,omitempty"`
	CashAndInvestments      *string  `json:"cash_and_investments,omitempty"`
	TotalDebt               *string  `json:"total_debt,omitempty"`
	NetCash                 *string  `json:"net_cash,omitempty"`
	BalanceSheetPeriodEnd   string   `json:"balance_sheet_period_end,omitempty"`
	DilutedSharesLatest     *string  `json:"diluted_shares_latest,omitempty"`
	DilutedSharesYoYPct     *string  `json:"diluted_shares_yoy_pct,omitempty"`
	UnknownReasons          []string `json:"unknown_reasons,omitempty"`
}

// FundamentalsSection 是 M4A SEC EDGAR XBRL 时点一致基本面比率节（D2）。
type FundamentalsSection struct {
	Status          string            `json:"status"`
	Reason          string            `json:"reason,omitempty"`
	Source          string            `json:"source"`
	AsOf            time.Time         `json:"as_of"`
	RetrievedAt     time.Time         `json:"retrieved_at"`
	QueriedCodes    []string          `json:"queried_codes"`
	OmittedCodes    []string          `json:"omitted_codes"`
	FailedCodes     []string          `json:"failed_codes"`
	WarmingUpCodes  []string          `json:"warming_up_codes,omitempty"`
	PendingLagCodes []string          `json:"pending_lag_codes,omitempty"`
	TruncatedCount  int               `json:"truncated_count"`
	Items           []FundamentalItem `json:"items"`
}

type SECFilingItem struct {
	Code               string   `json:"code"`
	Form               string   `json:"form"`
	FilingDate         string   `json:"filing_date"`
	ReportDate         string   `json:"report_date,omitempty"`
	AcceptanceDateTime string   `json:"acceptance_datetime,omitempty"`
	AccessionNumber    string   `json:"accession_number,omitempty"`
	Items              []string `json:"items,omitempty"`
	Description        string   `json:"description"`
}

// SafetyFlagDetail 记录未解除 SEC 红旗的结构化溯源信息（回应 F3 / §6.2(2)）。
type SafetyFlagDetail struct {
	FlagCode       string `json:"flag_code"`
	Form           string `json:"form"`
	Accn           string `json:"accn,omitempty"`
	FilingDate     string `json:"filing_date,omitempty"`
	AcceptedAt     string `json:"accepted_at,omitempty"`
	AffectedPeriod string `json:"affected_period,omitempty"`
	ResolutionRule string `json:"resolution_rule"`
}

// SECSafetyScan 保存从完整 submissions 历史扫描得到的周期报表存在性、未解除 12b-25 / 4.02 状态与负面公告冲击时点（无 30 天自动过期）。
type SECSafetyScan struct {
	Code                  string             `json:"code"`
	QueriedOK             bool               `json:"queried_ok"`
	HasCIK                bool               `json:"has_cik"`
	HasPeriodicFiling     bool               `json:"has_periodic_filing"` // 10-K/10-Q/20-F/40-F
	IsFPI                 bool               `json:"is_fpi"`
	Unresolved12b25       bool               `json:"unresolved_12b25"`
	UnresolvedItem402     bool               `json:"unresolved_item_402"`
	FlagDetails           []SafetyFlagDetail `json:"flag_details,omitempty"`
	LatestFilingShockAt   *time.Time         `json:"latest_filing_shock_at,omitempty"`
	LatestFilingShockCode string             `json:"latest_filing_shock_code,omitempty"`
}

type SECSection struct {
	Status         string                   `json:"status"`
	Reason         string                   `json:"reason,omitempty"`
	Source         string                   `json:"source"`
	RetrievedAt    time.Time                `json:"retrieved_at"`
	WindowDays     int                      `json:"window_days"`
	WindowTZ       string                   `json:"window_tz"`
	QueriedCodes   []string                 `json:"queried_codes"`
	OmittedCodes   []string                 `json:"omitted_codes"`
	FailedCodes    []string                 `json:"failed_codes"`
	TruncatedCount int                      `json:"truncated_count"`
	Items          []SECFilingItem          `json:"items"`
	SafetyByCode   map[string]SECSafetyScan `json:"-"`
}

type EarningsItem struct {
	Code           string  `json:"code"`
	Date           string  `json:"date"`
	DateCertainty  string  `json:"date_certainty"`  // 固定 estimated_unconfirmed
	SourceProvider string  `json:"source_provider"` // 固定 nasdaq_zacks_calendar
	TimeOfDay      string  `json:"time_of_day"`     // BMO / AMC / unknown
	EPSForecast    *string `json:"eps_forecast"`    // 预计值；未知为 null
}

type EarningsSection struct {
	Status         string         `json:"status"`
	Reason         string         `json:"reason,omitempty"`
	Source         string         `json:"source"`
	SourceProvider string         `json:"source_provider"`
	RetrievedAt    time.Time      `json:"retrieved_at"`
	WindowDays     int            `json:"window_days"`
	WindowTZ       string         `json:"window_tz"`
	QueriedDates   []string       `json:"queried_dates"`
	FailedDates    []string       `json:"failed_dates"`
	OmittedCodes   []string       `json:"omitted_codes"`
	TruncatedCount int            `json:"truncated_count"`
	Items          []EarningsItem `json:"items"`
}

type NewsItem struct {
	Code        string `json:"code"`
	Title       string `json:"title"`
	PublishedAt string `json:"published_at"`
	Publisher   string `json:"publisher"`
}

type NewsSection struct {
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	Source         string     `json:"source"`
	RetrievedAt    time.Time  `json:"retrieved_at"`
	WindowDays     int        `json:"window_days"`
	WindowTZ       string     `json:"window_tz"`
	QueriedCodes   []string   `json:"queried_codes"`
	OmittedCodes   []string   `json:"omitted_codes"`
	FailedCodes    []string   `json:"failed_codes"`
	TruncatedCount int        `json:"truncated_count"`
	Items          []NewsItem `json:"items"`
}
