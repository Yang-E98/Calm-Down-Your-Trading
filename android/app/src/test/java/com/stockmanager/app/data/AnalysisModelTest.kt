package com.stockmanager.app.data

import com.stockmanager.app.ui.AuditFormatters
import java.io.File
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/** 验证 M1/M2 分析任务、熔断状态与报告详情 JSON 与后端契约一致。 */
class AnalysisModelTest {
    @Test
    fun decodeAnalysisTasksAndExecutorState() {
        val raw = """
            {
              "executor_enabled": true,
              "executor_state": {
                "paused": true,
                "pause_reason": "quota_exhausted",
                "resume_after": "2026-12-08T18:00:00Z",
                "requires_manual_resume": false,
                "daily_day": "2026-12-08",
                "daily_claims_used": 3,
                "daily_claims_limit": 10
              },
              "items": [
                {
                  "id": "f1f49a8b-5582-4255-8096-0af91c35fc73",
                  "kind": "daily_baseline",
                  "market": "US",
                  "code": "US.PORTFOLIO",
                  "status": "completed",
                  "attempt": 1,
                  "max_attempts": 2,
                  "created_at": "2026-12-08T03:58:15Z",
                  "deadline": "2026-12-08T04:28:15Z",
                  "extra_future_field": "ignored"
                }
              ],
              "outbox_pending": 0,
              "outbox_sending": 0,
              "outbox_blocked": 0
            }
        """.trimIndent()
        val parsed = ApiFactory.json.decodeFromString<AnalysisTasksResponse>(raw)
        assertTrue(parsed.executorEnabled)
        assertTrue(parsed.executorState?.paused == true)
        assertEquals("quota_exhausted", parsed.executorState?.pauseReason)
        assertEquals(3, parsed.executorState?.dailyClaimsUsed)
        val items = parsed.items.orEmpty()
        assertEquals(1, items.size)
        assertEquals("daily_baseline", items[0].kind)
        assertEquals("US.PORTFOLIO", items[0].code)
    }

    @Test
    fun decodeAnalysisReportView() {
        val raw = """
            {
              "task": {
                "id": "t1",
                "kind": "daily_baseline",
                "code": "US.PORTFOLIO",
                "status": "completed",
                "attempt": 1,
                "max_attempts": 2
              },
              "report": {
                "summary": "Neutral portfolio summary",
                "detail": "### Overview\nDetails here",
                "stance": "neutral",
                "reasons": ["Reason 1"],
                "sources": [{"name": "research_context", "as_of": "2026-12-08T03:58:15Z"}],
                "data_as_of": "2026-12-08T03:58:15Z",
                "unknowns": ["No live pre-market news"],
                "invalidation": "Material earnings surprise",
                "insufficient_data": false
              }
            }
        """.trimIndent()
        val view = ApiFactory.json.decodeFromString<AnalysisReportView>(raw)
        assertEquals("daily_baseline", view.task.kind)
        assertEquals("neutral", view.report.stance)
        assertFalse(view.report.insufficientData)
        assertEquals(1, view.report.sources.orEmpty().size)
        assertEquals("Material earnings surprise", view.report.invalidation)
    }

    @Test
    fun sanitizeTokenStripsQuotesAndPrefixes() {
        assertEquals("abc123", Settings.sanitizeToken("  \"abc123\" \n"))
        assertEquals("abc123", Settings.sanitizeToken("Bearer abc123"))
        assertEquals("abc123", Settings.sanitizeToken("auth_token: \"abc123\""))
        assertEquals("abc123", Settings.sanitizeToken("  'Bearer abc123'  "))
    }

    @Test
    fun sanitizeBaseUrlAutoCompletesSchemeAndDefaultPort() {
        // 直接从 Tailscale App 复制裸 IP 时自动补齐 http:// 与 :8080
        assertEquals("http://100.64.10.20:8080", Settings.sanitizeBaseUrl("100.64.10.20"))
        assertEquals("http://100.64.10.20:8080", Settings.sanitizeBaseUrl("  http://100.64.10.20/ "))
        assertEquals("http://100.64.10.20:8080", Settings.sanitizeBaseUrl("\"100.64.10.20:8080/healthz\""))
        // 显式自定义端口保持不变
        assertEquals("http://127.0.0.1:18080", Settings.sanitizeBaseUrl("http://127.0.0.1:18080/"))
        assertEquals("https://example.ts.net", Settings.sanitizeBaseUrl("https://example.ts.net/"))
        assertEquals(Settings.DEFAULT_BASE_URL, Settings.sanitizeBaseUrl("   "))
    }

    @Test
    fun decodeResearchContextRealHoldings() {
        val raw = """
            {
              "status": "complete",
              "trd_env": "REAL",
              "acc_type": "MARGIN",
              "source": "opend_cache",
              "stale": false,
              "price_time_quality": "unknown",
              "funds": {
                "status": "complete",
                "currency": "USD",
                "total_assets": "50000.00",
                "cash": "10000.00",
                "market_val": "40000.00"
              },
              "items": [
                {
                  "market": "US",
                  "code": "US.AAPL",
                  "name": "Apple",
                  "side": "LONG",
                  "qty": "10",
                  "cost_price": "180.00",
                  "current_price": "200.00",
                  "currency": "USD",
                  "pl_value": "200.00",
                  "pl_ratio": "0.111111",
                  "market_value": "2000.00",
                  "portfolio_weight_as_of": "0.04",
                  "us_book_weight_as_of": "0.05"
                }
              ],
              "holdings_retrieved_at": "2026-12-08T03:58:15Z"
            }
        """.trimIndent()
        val ctx = ApiFactory.json.decodeFromString<ResearchContext>(raw)
        assertEquals("REAL", ctx.trdEnv)
        assertEquals("50000.00", ctx.funds.totalAssets)
        assertEquals(1, ctx.items.orEmpty().size)
        assertEquals("0.04", ctx.items.orEmpty()[0].portfolioWeight)
    }

    // 回归 U1（Codex 复审 dd1fcf2）：后端 insufficient_data=true 时输出 "sources":null，必须正常解码。
    @Test
    fun decodeInsufficientDataReportWithNullLists() {
        val raw = """
            {
              "summary": "资料不足",
              "detail": "无公开报价",
              "stance": "neutral",
              "reasons": null,
              "sources": null,
              "unknowns": null,
              "invalidation": "",
              "insufficient_data": true
            }
        """.trimIndent()
        val rep = ApiFactory.json.decodeFromString<AnalysisReport>(raw)
        assertTrue(rep.insufficientData)
        assertTrue(rep.sources.orEmpty().isEmpty())
        assertTrue(rep.reasons.orEmpty().isEmpty())
        assertTrue(rep.unknowns.orEmpty().isEmpty())
    }

    @Test
    fun decodeM4BReportV2AndScorecardAndMemoryContracts() {
        val reportV2Raw = """
            {
              "task": {
                "id": "v2-job-1",
                "kind": "daily_baseline",
                "code": "US.PORTFOLIO",
                "schema_version": 2,
                "prompt_version": "daily_baseline/v4",
                "status": "completed",
                "attempt": 1,
                "max_attempts": 2
              },
              "report": {
                "summary": "组合基准摘要",
                "detail": "## 1. 一句话结论\n正文",
                "stance": "neutral",
                "sources": [{"name": "research_context", "as_of": "2026-12-09T06:00:00Z"}],
                "invalidation": "SPX 跌破关键支撑",
                "insufficient_data": false
              },
              "report_v2": {
                "summary": "组合基准摘要",
                "detail": "## 1. 一句话结论\n正文",
                "stance": "neutral",
                "sources": [{"name": "research_context", "as_of": "2026-12-09T06:00:00Z"}],
                "invalidation": "SPX 跌破关键支撑",
                "insufficient_data": false,
                "holding_views": [
                  {
                    "code": "US.AAA",
                    "thesis_summary": "自由现金流稳健增长",
                    "bear_premortem": "云订单增速大幅放缓",
                    "invalidation_condition": "营业利润率跌破 20%",
                    "thesis_action": "maintain",
                    "forecasts": [
                      {
                        "horizon_trading_days": 21,
                        "forecast_status": "quantified",
                        "prob_outperform_spy": "0.55",
                        "prob_basis": "subjective_prior_adjustment",
                        "p10_excess_pct": "-6.5",
                        "p50_excess_pct": "1.2",
                        "p90_excess_pct": "8.9",
                        "interval_anchor": "rv20_parametric_scale_unverified"
                      }
                    ]
                  },
                  {
                    "code": "US.BBB",
                    "thesis_summary": "观察并购进展",
                    "bear_premortem": "并购终止退回现金锚",
                    "invalidation_condition": "8-K 公告终止协议",
                    "forecasts": [
                      {
                        "horizon_trading_days": 21,
                        "forecast_status": "abstained_insufficient_data",
                        "prob_outperform_spy": null,
                        "prob_basis": "insufficient_to_quantify",
                        "abstain_reason": "缺少核心财报指标"
                      }
                    ]
                  }
                ]
              }
            }
        """.trimIndent()
        val view = ApiFactory.json.decodeFromString<AnalysisReportView>(reportV2Raw)
        assertEquals(2, view.task.schemaVersion)
        assertNotNull(view.reportV2)
        val views = view.reportV2!!.holdingViews.orEmpty()
        assertEquals(2, views.size)
        assertEquals("0.55", views[0].forecasts.orEmpty()[0].probOutperformSpy)
        assertNull(views[1].forecasts.orEmpty()[0].probOutperformSpy)
        assertEquals("abstained_insufficient_data", views[1].forecasts.orEmpty()[0].forecastStatus)

        val scorecardRaw = """
            {
              "settlement_spec_version": "us_rth_close_v1",
              "cohorts": [
                {
                  "settlement_spec_version": "us_rth_close_v1",
                  "horizon_trading_days": 5,
                  "window_start_date": "2026-12-01",
                  "window_end_date": "2026-12-08",
                  "open_count": 4,
                  "settled_count": 2,
                  "abstained_count": 2,
                  "voided_count": 0,
                  "quantified_coverage": "0.750000",
                  "n_raw": 2,
                  "n_eff": 1,
                  "bs_ref_fixed": "0.250000",
                  "brier_score": "0.162500",
                  "bss_fixed": "0.350000",
                  "bss_climatology": null,
                  "bss_climatology_reason": "undefined_zero_uncertainty",
                  "murphy_reliability": "0.162500",
                  "murphy_resolution": "0.000000",
                  "murphy_uncertainty": "0.000000",
                  "murphy_identity_exact": true,
                  "mean_excess_return_vs_spy": "2.150000",
                  "coarse_visual_bins": [
                    {
                      "range_label": "0.55-0.65",
                      "count": 2,
                      "mean_forecast_prob": "0.600000",
                      "empirical_hit_rate": "1.000000",
                      "discretized_visual_summary_only": true
                    }
                  ]
                },
                {
                  "settlement_spec_version": "us_rth_close_v1",
                  "horizon_trading_days": 21,
                  "open_count": 4,
                  "settled_count": 0,
                  "abstained_count": 2,
                  "voided_count": 0,
                  "quantified_coverage": "0.666667",
                  "n_raw": 0,
                  "n_eff": 0,
                  "brier_score": null,
                  "bss_fixed": null,
                  "bss_climatology": null,
                  "murphy_reliability": null,
                  "murphy_resolution": null,
                  "murphy_uncertainty": null,
                  "murphy_identity_exact": false,
                  "mean_excess_return_vs_spy": null,
                  "exact_probability_groups": [],
                  "coarse_visual_bins": []
                }
              ]
            }
        """.trimIndent()
        val sc = ApiFactory.json.decodeFromString<ResearchScorecardResponse>(scorecardRaw)
        val cohorts = sc.cohorts.orEmpty()
        assertEquals(2, cohorts.size)
        assertTrue(cohorts[0].murphyIdentityExact)
        assertNull(cohorts[0].bssClimatology)
        assertEquals("undefined_zero_uncertainty", cohorts[0].bssClimatologyReason)
        assertNull(cohorts[1].brierScore)
        assertEquals("0.666667", cohorts[1].quantifiedCoverage)

        val forecastsRaw = """
            {
              "items": [
                {
                  "forecast": {
                    "id": "f1",
                    "code": "US.AAA",
                    "horizon_trading_days": 5,
                    "start_trading_date": "2026-12-01",
                    "due_trading_date": "2026-12-08",
                    "forecast_status": "settled",
                    "prob_outperform_spy": "0.60",
                    "prob_basis": "subjective_prior_adjustment"
                  },
                  "evaluation": {
                    "forecast_id": "f1",
                    "code": "US.AAA",
                    "horizon_trading_days": 5,
                    "start_trading_date": "2026-12-01",
                    "due_trading_date": "2026-12-08",
                    "rehab_cutoff_date": "2026-12-08",
                    "stock_return_pct": "3.500000",
                    "spy_return_pct": "1.500000",
                    "excess_return_vs_spy": "2.000000",
                    "outcome": 1,
                    "prob_outperform_spy": "0.60",
                    "brier_score": "0.160000",
                    "settled_at": "2026-12-08T21:15:00Z"
                  }
                }
              ]
            }
        """.trimIndent()
        val fcResp = ApiFactory.json.decodeFromString<ResearchForecastsResponse>(forecastsRaw)
        assertEquals(1, fcResp.items.orEmpty().size)
        assertEquals(1, fcResp.items.orEmpty()[0].evaluation?.outcome)
    }

    @Test
    fun auditFormattersAvoidScientificNotationAndPreserveUnits() {
        assertEquals("50%", AuditFormatters.formatUnitRatioPct("0.50", maxFractionDigits = 0))
        assertEquals("66.7%", AuditFormatters.formatUnitRatioPct("0.666667", maxFractionDigits = 1))
        assertEquals("0%", AuditFormatters.formatUnitRatioPct("0.000000", maxFractionDigits = 1))
        assertEquals("100%", AuditFormatters.formatUnitRatioPct("1.000000", maxFractionDigits = 1))
        assertEquals("—", AuditFormatters.formatUnitRatioPct(null))

        assertEquals("+2.00%", AuditFormatters.formatSignedPctPoints("2.000000"))
        assertEquals("-4.50%", AuditFormatters.formatSignedPctPoints("-4.5"))
        assertEquals("0.00%", AuditFormatters.formatSignedPctPoints("0"))

        assertEquals("0.2025", AuditFormatters.formatScore4("0.202500"))
        assertEquals("+0.3500", AuditFormatters.formatSignedScore4("0.350000"))
        assertEquals("-0.1200", AuditFormatters.formatSignedScore4("-0.12"))

        assertEquals("1.65x", AuditFormatters.computeGrossExposureMultiplier("82500.00", "50000.00"))
        assertNull(AuditFormatters.computeGrossExposureMultiplier("82500.00", "0"))
        assertNull(AuditFormatters.computeGrossExposureMultiplier(null, "50000.00"))
    }

    @Test
    fun decodeTriggerOutboxRuleMonitorStateAndHubRegistryInvariants() {
        val triggerRaw = """
            {
              "pending": 1,
              "sending": 0,
              "blocked": 1,
              "items": [
                {
                  "id": "ev-99",
                  "status": "BLOCKED",
                  "code": "US.MSFT",
                  "attempt": 5,
                  "last_error": "ntfy 403",
                  "block_reason": "http_4xx",
                  "created_at": "2026-12-09T02:00:00Z"
                }
              ]
            }
        """.trimIndent()
        val trig = ApiFactory.json.decodeFromString<TriggerEventsResponse>(triggerRaw)
        assertEquals(1, trig.pending)
        assertEquals(1, trig.blocked)
        assertEquals("BLOCKED", trig.items.orEmpty()[0].status)

        val ruleRaw = """
            {
              "id": "r-1",
              "code": "US.AAPL",
              "direction": "below",
              "price": "180",
              "note": "纪律止损",
              "triggered": false,
              "monitor_state": "unmonitored"
            }
        """.trimIndent()
        val rule = ApiFactory.json.decodeFromString<Rule>(ruleRaw)
        assertEquals("unmonitored", rule.monitorState)

        // 验证 5 主柱 + 模块化 Hub 注册表不变量（防止导航栏膨胀或 ID 冲突）
        assertEquals(
            listOf("SIGNALS", "WHY", "POSITIONS", "PLANS", "HUB"),
            com.stockmanager.app.ui.navigation.PrimaryTab.entries.map { it.name },
        )
        val allSpecs = com.stockmanager.app.ui.navigation.HubFeatureRegistry.all
        assertEquals(allSpecs.size, allSpecs.map { it.id }.toSet().size)
        assertEquals(6, com.stockmanager.app.ui.navigation.HubFeatureRegistry.onlineModules.size)
        assertTrue(com.stockmanager.app.ui.navigation.HubFeatureRegistry.plannedSlots.isNotEmpty())
    }

    @Test
    fun decodeM5WatchlistSignalsReportV3AndRulePrefillContract() {
        val wlRaw = """
            {
              "as_of": "2026-12-09T13:00:00Z",
              "prob_basis": "llm_subjective_uncalibrated",
              "benchmark_code": "US.SPY",
              "guardrail_notice_zh": "未校准主观研究判断",
              "guardrail_notice_en": "Uncalibrated subjective posture",
              "opend_connected": true,
              "baseline_schema_version": 3,
              "items": [
                {
                  "code": "US.SKHX",
                  "market": "US",
                  "name": "2x SK Hynix ETF",
                  "instrument_subtype": "leveraged_etf",
                  "market_support_status": "supported",
                  "is_held": true,
                  "nav_weight_pct": "8.4",
                  "cur_price": "42.50",
                  "change_pct": "-3.20",
                  "premarket_price": "43.10",
                  "premarket_change_pct": "1.41",
                  "rating": "BUY",
                  "clamped_from": "STRONG_BUY",
                  "clamp_reason": "leveraged_or_inverse_etf",
                  "prob_outperform_21d": "0.58",
                  "prob_outperform_5d": "0.55",
                  "prob_outperform_63d": "0.52",
                  "safety_status": "verified_clear",
                  "flow_state": "ACCUMULATION",
                  "flow_source_kind": "opend_rth_size_tiers",
                  "flow_sampled_at": "2026-12-08T21:05:00Z",
                  "trading_date": "2026-12-08",
                  "panic_rebound_status": "CONFIRMED_REBOUND_SETUP",
                  "fundamental_rationale": "HBM3E 需求强劲，已扣减波动率损耗。",
                  "flow_volume_evidence": "2026-12-08 RTH_COMPLETED 超大单净流入。",
                  "safety_and_crowding_note": "leveraged_etf 2x daily reset decay — 禁止评 STRONG_BUY。",
                  "counter_case": "DRAM 周期见顶回落。",
                  "invalidation_condition": "股价跌破 $38.50 即失效"
                },
                {
                  "code": "SG.D05",
                  "market": "SG",
                  "name": "DBS Group",
                  "market_support_status": "unsupported_by_opend",
                  "rating": "ABSTAIN",
                  "safety_status": "coverage_unknown",
                  "panic_rebound_status": "UNSUPPORTED_QUOTE"
                }
              ]
            }
        """.trimIndent()
        val wl = ApiFactory.json.decodeFromString<WatchlistResponse>(wlRaw)
        assertEquals(3, wl.baselineSchemaVersion)
        val rows = wl.items.orEmpty()
        assertEquals(2, rows.size)
        assertEquals("BUY", rows[0].rating)
        assertEquals("STRONG_BUY", rows[0].clampedFrom)
        assertTrue(com.stockmanager.app.ui.screens.matchesSignalFilter(rows[0], "held"))
        assertTrue(com.stockmanager.app.ui.screens.matchesSignalFilter(rows[0], "buy"))
        assertTrue(com.stockmanager.app.ui.screens.matchesSignalFilter(rows[0], "rebound"))
        assertTrue(com.stockmanager.app.ui.screens.matchesSignalFilter(rows[1], "sg"))
        assertTrue(com.stockmanager.app.ui.screens.matchesSignalFilter(rows[1], "risk"))

        val draft = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(rows[0])
        assertEquals("US.SKHX", draft.code)
        assertEquals("below", draft.direction)
        assertEquals("38.50", draft.price)
        assertTrue(draft.note.contains("38.50"))

        // F6 / UI3 回归：21D 期限与 8-K 表单号、百分比或无明确股价条件严禁误提为美元触发价，且严禁回退至 curPrice
        val draftHorizon = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYNTH",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "21D thesis invalid if price falls below $100",
            ),
        )
        assertEquals("below", draftHorizon.direction)
        assertEquals("100", draftHorizon.price)

        val draft8K = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYNTH",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "8-K confirms revenue guidance cut",
            ),
        )
        assertEquals("", draft8K.price)
        assertTrue(draft8K.note.contains("8-K confirms revenue guidance cut"))

        val draftPct = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYNTH",
                market = "US",
                curPrice = "120.00",
                rating = "SELL",
                invalidationCondition = "Operating margin rises above 25% or price > 150 or price < 90",
            ),
        )
        assertEquals("above", draftPct.direction)
        assertEquals("", draftPct.price)

        // Codex 12-10 F6 回归：非股价中文主语（营收跌破100美元）、千分位逗号（$1,000）与省略主语双比较（Price < $90 or > $135）
        val draftRevenueZh = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYNTH",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "营收跌破100美元即失效",
            ),
        )
        assertEquals("", draftRevenueZh.price)

        val draftThousands = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYNTH",
                market = "US",
                curPrice = "1200.00",
                rating = "BUY",
                invalidationCondition = "Price falls below $1,000",
            ),
        )
        assertEquals("below", draftThousands.direction)
        assertEquals("1000", draftThousands.price)

        val draftShortCompound = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYNTH",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "Price < $90 or > $135",
            ),
        )
        assertEquals("", draftShortCompound.price)

        // Codex 12-10 Final F6 回归：收盘条件、复合基本面条件与其他标的条件一律留空价格，不制造错误盘中提醒
        val draftDailyClose = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYN",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "Daily close falls below $90",
            ),
        )
        assertEquals("", draftDailyClose.price)

        val draftZhClose = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYN",
                market = "US",
                curPrice = "42.00",
                rating = "BUY",
                invalidationCondition = "日线收盘跌破 $38.50 支撑位",
            ),
        )
        assertEquals("", draftZhClose.price)

        val draftMultiCond = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYN",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "Stock price falls below $90 and earnings turn negative",
            ),
        )
        assertEquals("", draftMultiCond.price)

        val draftForeignTicker = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYN",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "If QQQ stock price falls below $390",
            ),
        )
        assertEquals("", draftForeignTicker.price)

        val draftSpotSingle = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
            WatchlistSignalRow(
                code = "US.SYN",
                market = "US",
                curPrice = "120.00",
                rating = "BUY",
                invalidationCondition = "Stock price falls below $90",
            ),
        )
        assertEquals("below", draftSpotSingle.direction)
        assertEquals("90", draftSpotSingle.price)

        // Codex f9a5d48 复核回归：收盘从句限定、中英文公司名异标的限定一律留空价格
        for (cond in listOf(
            "When the market closes, the stock price falls below $90",
            "If Apple stock price falls below $90",
            "若苹果股价跌破 $90 即失效",
        )) {
            val d = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
                WatchlistSignalRow(
                    code = "US.SYN",
                    market = "US",
                    curPrice = "120.00",
                    rating = "BUY",
                    invalidationCondition = cond,
                ),
            )
            assertEquals(cond, "", d.price)
        }

        val viewRaw = """
            {
              "task": {"id": "v3-1", "kind": "daily_baseline", "code": "US.PORTFOLIO", "status": "completed", "schema_version": 3},
              "report": {"summary": "s", "detail": "d", "stance": "neutral"},
              "report_v3": {
                "summary": "s",
                "detail": "d",
                "stance": "neutral",
                "watchlist_signals": [
                  {
                    "code": "US.NVDA",
                    "rating": "STRONG_BUY",
                    "fundamental_rationale": "Verified SBC Economic FCF positive",
                    "flow_volume_evidence": "RTH_COMPLETED net inflow",
                    "safety_and_crowding_note": "clear",
                    "counter_case": "Capex digestion",
                    "invalidation_condition": "Close below 120.00"
                  }
                ]
              }
            }
        """.trimIndent()
        val rv = ApiFactory.json.decodeFromString<AnalysisReportView>(viewRaw)
        assertEquals(1, rv.reportV3?.watchlistSignals?.size)
        assertEquals("STRONG_BUY", rv.reportV3?.watchlistSignals?.first()?.rating)
    }

    @Test
    fun englishAndChineseStringResourcesStaySymmetric() {
        val candidates = listOf(
            File("src/main/res"),
            File("app/src/main/res"),
        )
        val resDir = candidates.firstOrNull { File(it, "values/strings.xml").isFile }
            ?: throw AssertionError("cannot locate res/values/strings.xml from ${File(".").absolutePath}")

        fun extractKeysAndPlaceholders(xmlFile: File): Map<String, Set<String>> {
            val text = xmlFile.readText()
            val entryRegex = Regex("""<string\s+name="([^"]+)">([\s\S]*?)</string>""")
            val placeholderRegex = Regex("""%\d+\$[sd]""")
            return entryRegex.findAll(text).associate { m ->
                val name = m.groupValues[1]
                val body = m.groupValues[2]
                name to placeholderRegex.findAll(body).map { it.value }.toSet()
            }
        }

        val en = extractKeysAndPlaceholders(File(resDir, "values/strings.xml"))
        val zh = extractKeysAndPlaceholders(File(resDir, "values-zh/strings.xml"))
        assertEquals("EN 与 ZH strings.xml 键集合必须严格一致", en.keys, zh.keys)
        for ((k, enPh) in en) {
            assertEquals("字符串 $k 的格式化占位符在中英文中必须一致", enPh, zh[k])
        }
    }
}
