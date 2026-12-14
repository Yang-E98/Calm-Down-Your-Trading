package com.stockmanager.app.data

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /healthz */
@Serializable
data class Health(
    val ok: Boolean = false,
    @SerialName("opend_connected") val opendConnected: Boolean = false,
    @SerialName("executor_enabled") val executorEnabled: Boolean = false,
    val time: String = "",
)

/** GET /api/v1/opend/state */
@Serializable
data class OpendState(
    @SerialName("qot_logined") val qotLogined: Boolean = false,
    @SerialName("trd_logined") val trdLogined: Boolean = false,
    @SerialName("server_ver") val serverVer: Int = 0,
    @SerialName("market_hk") val marketHk: Int = 0,
    @SerialName("market_us") val marketUs: Int = 0,
    @SerialName("market_sh") val marketSh: Int = 0,
    val time: Long = 0,
)

/**
 * GET /api/v1/positions —— Phase 1 信封契约（BRIEF-20260827 v5）。
 *
 * canonical JSON：所有金额/数量字段一律**十进制字符串**（如 "180.25"），
 * 绝不用 JSON number——规避 JS/JVM double 的二进制解析歧义。
 * source=snapshot 且 stale=true 表示离线快照（UI 必须显示黄色警示 +
 * retrieved_at）；stale=false 只表示数据来自本次实时调用。
 */
@Serializable
data class PositionsEnvelope(
    // 必填字段一律**不设默认值**：后端保证始终输出，字段缺失=响应损坏，
    // 必须解码失败而不是伪造成空仓/live（review 3fe647d finding 3）
    val items: List<PositionItem>,
    /** live=本次取数时间；snapshot=快照原始取数时间（诚实新鲜度） */
    @SerialName("retrieved_at") val retrievedAt: String,
    val source: String,
    val stale: Boolean,
    @SerialName("account_id") val accountId: String,
    @SerialName("trd_env") val trdEnv: String,
) {
    /**
     * 信封不变量校验（Brief v5）：返回 null=合法，否则返回原因。
     * 与 Web 端 validateEnvelope、后端契约保持一致——结构非法必须显式
     * 报错，绝不当作有效数据展示。
     */
    fun contractViolation(): String? {
        if (source != "live" && source != "snapshot") return "invalid source: $source"
        if (stale != (source == "snapshot")) return "stale contradicts source"
        if (retrievedAt.isEmpty()) return "retrieved_at missing"
        // 账户/环境身份必备（Brief §1/§8：响应与展示都必须携带身份）
        if (accountId.isEmpty()) return "account_id missing"
        if (trdEnv.isEmpty()) return "trd_env missing"
        for (p in items) {
            if (p.code.isEmpty()) return "item.code missing"
            if (p.side != "LONG" && p.side != "SHORT") return "invalid side: ${p.side}"
        }
        return null
    }
}

/**
 * 一条持仓。qty 为负 = 空头（side 冗余给出方向）；券商未提供有效成本时
 * cost_price / pl_value / pl_ratio 为 null——展示层必须显示"未知"而不是 0。
 */
@Serializable
data class PositionItem(
    // 必填字段不设默认值：缺 qty/price 的响应必须解码失败，
    // 绝不伪造 "0"（假数量/假价格比报错危险得多）
    val market: String,
    val code: String,
    val name: String,
    /** LONG / SHORT */
    val side: String,
    val qty: String,
    @SerialName("cost_price") val costPrice: String?,
    @SerialName("current_price") val currentPrice: String,
    /** 盈亏金额；成本未知时 null */
    @SerialName("pl_value") val plValue: String?,
    /** 收益率小数（"0.05"=5%）；成本未知或基数为零时 null */
    @SerialName("pl_ratio") val plRatio: String?,
    val currency: String,
    /** 券商行情观察时间（UTC RFC3339）；未知时 null */
    @SerialName("quote_as_of") val quoteAsOf: String?,
    /** broker / unknown */
    @SerialName("quote_time_source") val quoteTimeSource: String,
)

/**
 * GET /api/v1/positions 降级时（HTTP 503）的响应体。
 * error_code: account_selection_required / account_identity_unavailable /
 * no_position_data；candidates 供用户在配置中指定 trd.account_id。
 */
@Serializable
data class DegradedState(
    @SerialName("error_code") val errorCode: String = "",
    val message: String = "",
    @SerialName("message_zh") val messageZh: String = "",
    val candidates: List<AccountCandidate> = emptyList(),
)

@Serializable
data class AccountCandidate(
    @SerialName("account_id") val accountId: String = "",
    @SerialName("trd_env") val trdEnv: String = "",
    @SerialName("acc_type") val accType: String = "",
    @SerialName("sim_acc_type") val simAccType: String = "",
    @SerialName("acc_status") val accStatus: String = "",
)

/**
 * GET/POST /api/v1/rules —— 交易计划中的目标价/止损规则。
 * price 是十进制字符串（canonical JSON）；>6 位小数或非法格式后端直接 400。
 */
@Serializable
data class Rule(
    val id: String = "",
    val code: String,
    /** above=向上触发（止盈） below=向下触发（止损） */
    val direction: String,
    val price: String,
    /** 建立计划时写下的理由，触发时原样推送 */
    val note: String = "",
    val status: String = "",
    @SerialName("created_at") val createdAt: String = "",
    val triggered: Boolean = false,
    /** monitored / unmonitored（当 OpenD 订阅额度满时由触发环标记） */
    @SerialName("monitor_state") val monitorState: String? = null,
)

/** GET /api/v1/trigger-events —— 隐私最小化触发通知出站队列（不含 note/price） */
@Serializable
data class TriggerOutboxItem(
    val id: String = "",
    val status: String = "",
    val code: String = "",
    val attempt: Int = 0,
    @SerialName("last_error") val lastError: String? = null,
    @SerialName("block_reason") val blockReason: String? = null,
    @SerialName("created_at") val createdAt: String = "",
)

@Serializable
data class TriggerEventsResponse(
    val pending: Int = 0,
    val sending: Int = 0,
    val blocked: Int = 0,
    val items: List<TriggerOutboxItem>? = null,
)

@Serializable
data class TriggerRequeueResponse(
    val ok: Boolean = false,
)

// ---- M1/M2 AI 研究分析任务与报告（只读消费后端已审核 API） ----

@Serializable
data class AnalysisExecutorState(
    val paused: Boolean = false,
    @SerialName("pause_reason") val pauseReason: String = "",
    @SerialName("paused_at") val pausedAt: String? = null,
    @SerialName("resume_after") val resumeAfter: String? = null,
    @SerialName("requires_manual_resume") val requiresManualResume: Boolean = false,
    @SerialName("last_error") val lastError: String = "",
    @SerialName("daily_day") val dailyDay: String = "",
    @SerialName("daily_claims_used") val dailyClaimsUsed: Int = 0,
    @SerialName("daily_claims_limit") val dailyClaimsLimit: Int = 10,
)

@Serializable
data class AnalysisTask(
    val id: String = "",
    val kind: String = "",
    val market: String = "",
    val code: String = "",
    @SerialName("trading_date") val tradingDate: String = "",
    @SerialName("schema_version") val schemaVersion: Int = 1,
    @SerialName("prompt_version") val promptVersion: String? = null,
    val status: String = "",
    val attempt: Int = 0,
    @SerialName("max_attempts") val maxAttempts: Int = 2,
    @SerialName("created_at") val createdAt: String = "",
    val deadline: String = "",
    @SerialName("completed_at") val completedAt: String? = null,
    @SerialName("last_error") val lastError: String = "",
)

@Serializable
data class AnalysisTasksResponse(
    val items: List<AnalysisTask>? = null,
    @SerialName("outbox_pending") val outboxPending: Int = 0,
    @SerialName("outbox_sending") val outboxSending: Int = 0,
    @SerialName("outbox_blocked") val outboxBlocked: Int = 0,
    @SerialName("executor_enabled") val executorEnabled: Boolean = false,
    @SerialName("executor_state") val executorState: AnalysisExecutorState? = null,
)

@Serializable
data class AnalysisSource(
    val name: String = "",
    @SerialName("as_of") val asOf: String = "",
    val url: String = "",
)

@Serializable
data class AnalysisReport(
    val summary: String = "",
    val detail: String = "",
    val stance: String = "",
    val reasons: List<String>? = null,
    val sources: List<AnalysisSource>? = null,
    @SerialName("data_as_of") val dataAsOf: String = "",
    val unknowns: List<String>? = null,
    val invalidation: String = "",
    @SerialName("insufficient_data") val insufficientData: Boolean = false,
)

@Serializable
data class AnalysisReportView(
    val task: AnalysisTask,
    val report: AnalysisReport,
    @SerialName("report_v2") val reportV2: AnalysisReportV2? = null,
    @SerialName("report_v3") val reportV3: AnalysisReportV3? = null,
)

// ---- M4B ReportV2、Murphy 评分卡与研究记忆（只读/管理消费后端 v8 已审核契约） ----

@Serializable
data class HorizonForecastV2(
    @SerialName("horizon_trading_days") val horizonTradingDays: Int = 0,
    @SerialName("forecast_status") val forecastStatus: String = "",
    @SerialName("prob_outperform_spy") val probOutperformSpy: String? = null,
    @SerialName("prob_basis") val probBasis: String? = null,
    @SerialName("p10_excess_pct") val p10ExcessPct: String? = null,
    @SerialName("p50_excess_pct") val p50ExcessPct: String? = null,
    @SerialName("p90_excess_pct") val p90ExcessPct: String? = null,
    @SerialName("interval_anchor") val intervalAnchor: String? = null,
    @SerialName("abstain_reason") val abstainReason: String? = null,
)

@Serializable
data class HoldingViewV2(
    val code: String = "",
    @SerialName("thesis_summary") val thesisSummary: String = "",
    @SerialName("bull_case") val bullCase: String? = null,
    @SerialName("bear_premortem") val bearPremortem: String = "",
    @SerialName("invalidation_condition") val invalidationCondition: String = "",
    @SerialName("thesis_action") val thesisAction: String? = null,
    @SerialName("invalidation_reason") val invalidationReason: String? = null,
    val forecasts: List<HorizonForecastV2>? = null,
)

@Serializable
data class CandidateLessonV2(
    @SerialName("horizon_trading_days") val horizonTradingDays: Int = 0,
    val summary: String = "",
)

@Serializable
data class ClosingEvalSummaryV2(
    @SerialName("reviewed_forecasts_count") val reviewedForecastsCount: Int = 0,
    @SerialName("key_error_attribution") val keyErrorAttribution: String = "",
    @SerialName("candidate_lessons") val candidateLessons: List<CandidateLessonV2>? = null,
)

@Serializable
data class AnalysisReportV2(
    val summary: String = "",
    val detail: String = "",
    val stance: String = "",
    val reasons: List<String>? = null,
    val sources: List<AnalysisSource>? = null,
    @SerialName("data_as_of") val dataAsOf: String? = null,
    val unknowns: List<String>? = null,
    val invalidation: String = "",
    @SerialName("insufficient_data") val insufficientData: Boolean = false,
    @SerialName("holding_views") val holdingViews: List<HoldingViewV2>? = null,
    @SerialName("eval_summary") val evalSummary: ClosingEvalSummaryV2? = null,
)

@Serializable
data class ProbabilityGroupStat(
    val prob: String = "",
    val count: Int = 0,
    @SerialName("hit_rate") val hitRate: String = "",
    @SerialName("mean_excess_return_vs_spy") val meanExcessReturnVsSpy: String = "",
)

@Serializable
data class CoarseVisualBin(
    @SerialName("range_label") val rangeLabel: String = "",
    val count: Int = 0,
    @SerialName("mean_forecast_prob") val meanForecastProb: String = "",
    @SerialName("empirical_hit_rate") val empiricalHitRate: String = "",
    @SerialName("discretized_visual_summary_only") val discretizedVisualSummaryOnly: Boolean = true,
)

@Serializable
data class CohortScorecard(
    @SerialName("settlement_spec_version") val settlementSpecVersion: String = "",
    @SerialName("horizon_trading_days") val horizonTradingDays: Int = 0,
    @SerialName("window_start_date") val windowStartDate: String? = null,
    @SerialName("window_end_date") val windowEndDate: String? = null,
    @SerialName("open_count") val openCount: Int = 0,
    @SerialName("settled_count") val settledCount: Int = 0,
    @SerialName("abstained_count") val abstainedCount: Int = 0,
    @SerialName("voided_count") val voidedCount: Int = 0,
    @SerialName("quantified_coverage") val quantifiedCoverage: String? = null,
    @SerialName("n_raw") val nRaw: Int = 0,
    @SerialName("n_eff") val nEff: Int = 0,
    @SerialName("bs_ref_fixed") val bsRefFixed: String = "0.250000",
    @SerialName("brier_score") val brierScore: String? = null,
    @SerialName("bss_fixed") val bssFixed: String? = null,
    @SerialName("bss_climatology") val bssClimatology: String? = null,
    @SerialName("bss_climatology_reason") val bssClimatologyReason: String? = null,
    @SerialName("murphy_reliability") val murphyReliability: String? = null,
    @SerialName("murphy_resolution") val murphyResolution: String? = null,
    @SerialName("murphy_uncertainty") val murphyUncertainty: String? = null,
    @SerialName("murphy_identity_exact") val murphyIdentityExact: Boolean = false,
    @SerialName("mean_excess_return_vs_spy") val meanExcessReturnVsSpy: String? = null,
    @SerialName("excess_return_basis") val excessReturnBasis: String? = null,
    @SerialName("exact_probability_groups") val exactProbabilityGroups: List<ProbabilityGroupStat>? = null,
    @SerialName("coarse_visual_bins") val coarseVisualBins: List<CoarseVisualBin>? = null,
)

@Serializable
data class ResearchScorecardResponse(
    @SerialName("settlement_spec_version") val settlementSpecVersion: String = "",
    val cohorts: List<CohortScorecard>? = null,
)

@Serializable
data class SettlementRunSummary(
    @SerialName("as_of") val asOf: String = "",
    @SerialName("max_completed_trading_date") val maxCompletedTradingDate: String = "",
    @SerialName("evaluated_candidates") val evaluatedCandidates: Int = 0,
    @SerialName("settled_count") val settledCount: Int = 0,
    @SerialName("pending_grace_count") val pendingGraceCount: Int = 0,
    @SerialName("voided_count") val voidedCount: Int = 0,
)

@Serializable
data class SettleEvaluationsResponse(
    @SerialName("settlement_summary") val settlementSummary: SettlementRunSummary = SettlementRunSummary(),
    val scorecards: List<CohortScorecard>? = null,
)

@Serializable
data class ResearchThesis(
    val id: String = "",
    @SerialName("job_id") val jobId: String = "",
    val market: String = "",
    val code: String = "",
    @SerialName("thesis_summary") val thesisSummary: String = "",
    @SerialName("bull_case") val bullCase: String? = null,
    @SerialName("bear_premortem") val bearPremortem: String = "",
    @SerialName("invalidation_condition") val invalidationCondition: String = "",
    val status: String = "",
    @SerialName("invalidated_at") val invalidatedAt: String? = null,
    @SerialName("invalidation_reason") val invalidationReason: String? = null,
    @SerialName("created_at") val createdAt: String = "",
    @SerialName("updated_at") val updatedAt: String = "",
)

@Serializable
data class ResearchThesesResponse(
    val items: List<ResearchThesis>? = null,
)

@Serializable
data class RecoveryThesisInput(
    val code: String,
    @SerialName("thesis_summary") val thesisSummary: String,
    @SerialName("bull_case") val bullCase: String = "",
    @SerialName("bear_premortem") val bearPremortem: String,
    @SerialName("invalidation_condition") val invalidationCondition: String,
)

@Serializable
data class InvalidateThesisBody(
    val reason: String,
    @SerialName("recovery_thesis") val recoveryThesis: RecoveryThesisInput? = null,
)

@Serializable
data class InvalidateThesisResponse(
    val ok: Boolean = false,
    @SerialName("invalidated_thesis") val invalidatedThesis: ResearchThesis? = null,
    @SerialName("recovery_thesis") val recoveryThesis: ResearchThesis? = null,
)

@Serializable
data class ResearchForecast(
    val id: String = "",
    @SerialName("job_id") val jobId: String = "",
    @SerialName("thesis_id") val thesisId: String? = null,
    @SerialName("settlement_spec_version") val settlementSpecVersion: String = "",
    val market: String = "",
    val code: String = "",
    @SerialName("horizon_trading_days") val horizonTradingDays: Int = 0,
    @SerialName("start_trading_date") val startTradingDate: String = "",
    @SerialName("due_trading_date") val dueTradingDate: String = "",
    @SerialName("entry_raw_close") val entryRawClose: String? = null,
    @SerialName("spy_entry_raw_close") val spyEntryRawClose: String? = null,
    @SerialName("forecast_status") val forecastStatus: String = "",
    @SerialName("prob_outperform_spy") val probOutperformSpy: String? = null,
    @SerialName("prob_basis") val probBasis: String? = null,
    @SerialName("p10_excess_pct") val p10ExcessPct: String? = null,
    @SerialName("p50_excess_pct") val p50ExcessPct: String? = null,
    @SerialName("p90_excess_pct") val p90ExcessPct: String? = null,
    @SerialName("interval_anchor") val intervalAnchor: String? = null,
    @SerialName("abstain_reason") val abstainReason: String? = null,
    @SerialName("pending_reason") val pendingReason: String? = null,
    @SerialName("void_reason") val voidReason: String? = null,
    @SerialName("voided_at") val voidedAt: String? = null,
    @SerialName("created_at") val createdAt: String = "",
    @SerialName("updated_at") val updatedAt: String = "",
)

@Serializable
data class ResearchEvaluation(
    @SerialName("forecast_id") val forecastId: String = "",
    @SerialName("settlement_spec_version") val settlementSpecVersion: String = "",
    val market: String = "",
    val code: String = "",
    @SerialName("horizon_trading_days") val horizonTradingDays: Int = 0,
    @SerialName("start_trading_date") val startTradingDate: String = "",
    @SerialName("due_trading_date") val dueTradingDate: String = "",
    @SerialName("raw_start_close") val rawStartClose: String = "",
    @SerialName("raw_end_close") val rawEndClose: String = "",
    @SerialName("derived_adj_start_close") val derivedAdjStartClose: String = "",
    @SerialName("derived_adj_end_close") val derivedAdjEndClose: String = "",
    @SerialName("spy_raw_start_close") val spyRawStartClose: String = "",
    @SerialName("spy_raw_end_close") val spyRawEndClose: String = "",
    @SerialName("spy_derived_adj_start_close") val spyDerivedAdjStartClose: String = "",
    @SerialName("spy_derived_adj_end_close") val spyDerivedAdjEndClose: String = "",
    @SerialName("rehab_cutoff_date") val rehabCutoffDate: String = "",
    @SerialName("stock_return_pct") val stockReturnPct: String = "",
    @SerialName("spy_return_pct") val spyReturnPct: String = "",
    @SerialName("excess_return_vs_spy") val excessReturnVsSpy: String = "",
    val outcome: Int = 0,
    @SerialName("prob_outperform_spy") val probOutperformSpy: String = "",
    @SerialName("brier_score") val brierScore: String = "",
    @SerialName("settled_at") val settledAt: String = "",
)

@Serializable
data class ResearchForecastWithEval(
    val forecast: ResearchForecast = ResearchForecast(),
    val evaluation: ResearchEvaluation? = null,
)

@Serializable
data class ResearchForecastsResponse(
    val items: List<ResearchForecastWithEval>? = null,
)

@Serializable
data class ResearchLesson(
    val id: String = "",
    @SerialName("source_job_id") val sourceJobId: String? = null,
    @SerialName("settlement_spec_version") val settlementSpecVersion: String = "",
    @SerialName("horizon_trading_days") val horizonTradingDays: Int = 0,
    val category: String = "",
    @SerialName("governance_status") val governanceStatus: String = "",
    @SerialName("status_label") val statusLabel: String? = null,
    val summary: String = "",
    @SerialName("window_start_date") val windowStartDate: String? = null,
    @SerialName("window_end_date") val windowEndDate: String? = null,
    @SerialName("n_raw") val nRaw: Int = 0,
    @SerialName("n_eff") val nEff: Int = 0,
    @SerialName("in_sample_bss_fixed") val inSampleBssFixed: String? = null,
    @SerialName("holdout_window_start") val holdoutWindowStart: String? = null,
    @SerialName("holdout_window_end") val holdoutWindowEnd: String? = null,
    @SerialName("holdout_n_eff") val holdoutNEff: Int = 0,
    @SerialName("holdout_bss_fixed") val holdoutBssFixed: String? = null,
    @SerialName("approved_by_admin") val approvedByAdmin: Boolean = false,
    @SerialName("approval_note") val approvalNote: String? = null,
    @SerialName("approved_at") val approvedAt: String? = null,
    @SerialName("created_at") val createdAt: String = "",
    @SerialName("updated_at") val updatedAt: String = "",
)

@Serializable
data class ResearchLessonsResponse(
    val items: List<ResearchLesson>? = null,
)

@Serializable
data class ApproveLessonBody(
    val note: String,
)

@Serializable
class EmptyJsonBody

@Serializable
data class ApiErrorEnvelope(
    val error: String = "",
    @SerialName("error_code") val errorCode: String = "",
)

@Serializable
data class AnalysisRequestBody(
    val kind: String,
    val code: String? = null,
    @SerialName("schema_version") val schemaVersion: Int? = null,
    @SerialName("deadline_minutes") val deadlineMinutes: Int = 60,
)

@Serializable
data class AnalysisResumeBody(
    val reason: String,
)

@Serializable
data class AnalysisResumeResponse(
    val ok: Boolean = false,
    @SerialName("executor_state") val executorState: AnalysisExecutorState? = null,
)

@Serializable
data class AnalysisRollbackM4BBody(
    val reason: String,
)

@Serializable
data class AnalysisRollbackM4BResponse(
    val ok: Boolean = false,
    @SerialName("terminated_m4b_open_jobs") val terminatedM4bOpenJobs: Long = 0,
    @SerialName("baseline_schema_version") val baselineSchemaVersion: Int = 1,
)

@Serializable
data class AnalysisRollbackM5Body(
    val reason: String,
)

@Serializable
data class AnalysisRollbackM5Response(
    val ok: Boolean = false,
    @SerialName("terminated_m5_open_jobs") val terminatedM5OpenJobs: Long = 0,
    @SerialName("baseline_schema_version") val baselineSchemaVersion: Int = 2,
    @SerialName("rolled_back_at") val rolledBackAt: String = "",
)

// ---- M5 自选池信号、五维理由与 ReportV3（只读/管理消费后端 v9 已审核契约） ----

@Serializable
data class WatchlistSignalV3(
    val code: String = "",
    val rating: String = "ABSTAIN",
    val forecasts: List<HorizonForecastV2>? = null,
    @SerialName("fundamental_rationale") val fundamentalRationale: String = "",
    @SerialName("flow_volume_evidence") val flowVolumeEvidence: String = "",
    @SerialName("safety_and_crowding_note") val safetyAndCrowdingNote: String = "",
    @SerialName("counter_case") val counterCase: String = "",
    @SerialName("invalidation_condition") val invalidationCondition: String = "",
)

@Serializable
data class AnalysisReportV3(
    val summary: String = "",
    val detail: String = "",
    val stance: String = "",
    val reasons: List<String>? = null,
    val sources: List<AnalysisSource>? = null,
    @SerialName("data_as_of") val dataAsOf: String? = null,
    val unknowns: List<String>? = null,
    val invalidation: String = "",
    @SerialName("insufficient_data") val insufficientData: Boolean = false,
    @SerialName("holding_views") val holdingViews: List<HoldingViewV2>? = null,
    @SerialName("watchlist_signals") val watchlistSignals: List<WatchlistSignalV3>? = null,
)

@Serializable
data class WatchlistSignalRow(
    val code: String = "",
    val market: String = "",
    val name: String = "",
    @SerialName("sec_type") val secType: String = "",
    @SerialName("instrument_subtype") val instrumentSubtype: String = "equity",
    @SerialName("market_support_status") val marketSupportStatus: String = "supported",
    val source: String = "",
    val pinned: Boolean = false,
    @SerialName("is_held") val isHeld: Boolean = false,
    @SerialName("nav_weight_pct") val navWeightPct: String? = null,
    @SerialName("cur_price") val curPrice: String? = null,
    @SerialName("prev_close") val prevClose: String? = null,
    @SerialName("change_pct") val changePct: String? = null,
    @SerialName("premarket_price") val preMarketPrice: String? = null,
    @SerialName("premarket_change_pct") val preMarketChangePct: String? = null,
    @SerialName("last_price_shock_at") val lastPriceShockAt: String? = null,
    @SerialName("last_price_shock_pct") val lastPriceShockPct: String = "",
    @SerialName("last_filing_shock_at") val lastFilingShockAt: String? = null,
    @SerialName("last_filing_shock_code") val lastFilingShockCode: String = "",
    @SerialName("job_id") val jobId: String = "",
    @SerialName("signal_as_of") val signalAsOf: String? = null,
    @SerialName("trading_date") val tradingDate: String = "",
    val rating: String = "ABSTAIN",
    @SerialName("clamped_from") val clampedFrom: String = "",
    @SerialName("clamp_reason") val clampReason: String = "",
    @SerialName("prob_outperform_21d") val probOutperform21d: String? = null,
    @SerialName("prob_outperform_5d") val probOutperform5d: String? = null,
    @SerialName("prob_outperform_63d") val probOutperform63d: String? = null,
    @SerialName("prob_basis") val probBasis: String = "llm_subjective_uncalibrated",
    @SerialName("benchmark_code") val benchmarkCode: String = "US.SPY",
    @SerialName("safety_status") val safetyStatus: String = "coverage_unknown",
    @SerialName("safety_flags") val safetyFlags: List<String> = emptyList(),
    @SerialName("flow_state") val flowState: String = "UNAVAILABLE",
    @SerialName("flow_source_kind") val flowSourceKind: String = "none",
    @SerialName("flow_sampled_at") val flowSampledAt: String? = null,
    @SerialName("flow_is_stale") val flowIsStale: Boolean = false,
    @SerialName("panic_rebound_status") val panicReboundStatus: String = "UNVERIFIED_COVERAGE",
    @SerialName("post_close_new_shock") val postCloseNewShock: Boolean = false,
    @SerialName("fundamental_rationale") val fundamentalRationale: String = "",
    @SerialName("flow_volume_evidence") val flowVolumeEvidence: String = "",
    @SerialName("safety_and_crowding_note") val safetyAndCrowdingNote: String = "",
    @SerialName("counter_case") val counterCase: String = "",
    @SerialName("invalidation_condition") val invalidationCondition: String = "",
)

@Serializable
data class WatchlistResponse(
    @SerialName("as_of") val asOf: String = "",
    @SerialName("prob_basis") val probBasis: String = "llm_subjective_uncalibrated",
    @SerialName("benchmark_code") val benchmarkCode: String = "US.SPY",
    @SerialName("guardrail_notice_zh") val guardrailNoticeZh: String = "",
    @SerialName("guardrail_notice_en") val guardrailNoticeEn: String = "",
    @SerialName("opend_connected") val opendConnected: Boolean = false,
    @SerialName("baseline_schema_version") val baselineSchemaVersion: Int = 1,
    val items: List<WatchlistSignalRow>? = null,
)

@Serializable
data class WatchlistHoldingsCoverage(
    val scope: String = "us_positions_returned_by_opend",
    val status: String = "unavailable",
    val reason: String = "",
)

@Serializable
data class WatchlistSyncResponse(
    val ok: Boolean = false,
    val added: Int = 0,
    val updated: Int = 0,
    @SerialName("synced_total") val syncedTotal: Int = 0,
    @SerialName("active_total") val activeTotal: Int = 0,
    @SerialName("holdings_coverage_status") val holdingsCoverageStatus: String = "",
    @SerialName("holdings_coverage") val holdingsCoverage: WatchlistHoldingsCoverage? = null,
)

@Serializable
data class WatchlistItemMeta(
    val code: String = "",
    val market: String = "",
    val name: String = "",
    @SerialName("instrument_subtype") val instrumentSubtype: String = "equity",
    @SerialName("market_support_status") val marketSupportStatus: String = "supported",
    val pinned: Boolean = false,
)

@Serializable
data class WatchlistUpsertItemBody(
    val code: String,
    val name: String = "",
    @SerialName("instrument_subtype") val instrumentSubtype: String = "equity",
    val pinned: Boolean = false,
)

@Serializable
data class WatchlistUpsertItemResponse(
    val ok: Boolean = false,
    val item: WatchlistItemMeta? = null,
)

@Serializable
data class WatchlistDeleteItemResponse(
    val ok: Boolean = false,
    val code: String = "",
    val removed: Boolean = false,
)

// ---- GET /api/v1/research/context —— 真实账户只读研究上下文（Issue #8） ----

@Serializable
data class ResearchCoverage(
    val scope: String = "",
    val status: String = "",
    val reason: String = "",
)

@Serializable
data class ResearchFunds(
    val status: String = "",
    val reason: String = "",
    val currency: String? = null,
    @SerialName("total_assets") val totalAssets: String? = null,
    val cash: String? = null,
    @SerialName("market_val") val marketVal: String? = null,
    @SerialName("currency_basis") val currencyBasis: String = "",
    @SerialName("funds_valuation_basis") val valuationBasis: String = "",
    @SerialName("cash_basis") val cashBasis: String = "",
    @SerialName("cash_reason") val cashReason: String = "",
    @SerialName("retrieved_at") val retrievedAt: String? = null,
)

@Serializable
data class ResearchItem(
    val market: String = "",
    val code: String = "",
    val name: String = "",
    val side: String = "",
    val qty: String = "",
    @SerialName("cost_price") val costPrice: String? = null,
    @SerialName("current_price") val currentPrice: String = "",
    val currency: String = "",
    @SerialName("pl_value") val plValue: String? = null,
    @SerialName("pl_ratio") val plRatio: String? = null,
    @SerialName("market_value") val marketValue: String? = null,
    @SerialName("portfolio_weight_as_of") val portfolioWeight: String? = null,
    @SerialName("us_book_weight_as_of") val usBookWeight: String? = null,
    @SerialName("quote_as_of") val quoteAsOf: String? = null,
    @SerialName("quote_time_source") val quoteTimeSource: String = "",
    @SerialName("instrument_type") val instrumentType: String = "",
)

@Serializable
data class ResearchWeightBasis(
    @SerialName("weight_basis") val weightBasis: String = "",
    @SerialName("denominator_scope") val denominatorScope: String = "",
    @SerialName("denominator_currency") val denominatorCurrency: String = "",
    @SerialName("valuation_basis") val valuationBasis: String = "",
    val reason: String = "",
)

@Serializable
data class ResearchContext(
    val status: String = "",
    @SerialName("trd_env") val trdEnv: String = "",
    @SerialName("acc_type") val accType: String = "",
    val source: String = "",
    val stale: Boolean = false,
    @SerialName("price_time_quality") val priceTimeQuality: String = "",
    val funds: ResearchFunds = ResearchFunds(),
    val items: List<ResearchItem>? = null,
    @SerialName("holdings_retrieved_at") val holdingsRetrievedAt: String? = null,
    @SerialName("holdings_coverage") val holdingsCoverage: ResearchCoverage = ResearchCoverage(),
    @SerialName("valuation_coverage") val valuationCoverage: String = "",
    @SerialName("portfolio_weight_basis") val portfolioWeightBasis: ResearchWeightBasis = ResearchWeightBasis(),
    @SerialName("us_book_weight_basis") val usBookWeightBasis: ResearchWeightBasis = ResearchWeightBasis(),
)
