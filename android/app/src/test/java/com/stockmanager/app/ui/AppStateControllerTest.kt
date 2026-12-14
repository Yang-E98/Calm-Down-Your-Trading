package com.stockmanager.app.ui

import com.stockmanager.app.data.AnalysisExecutorState
import com.stockmanager.app.data.AnalysisReport
import com.stockmanager.app.data.AnalysisReportView
import com.stockmanager.app.data.AnalysisRequestBody
import com.stockmanager.app.data.AnalysisResumeBody
import com.stockmanager.app.data.AnalysisResumeResponse
import com.stockmanager.app.data.AnalysisRollbackM4BBody
import com.stockmanager.app.data.AnalysisRollbackM4BResponse
import com.stockmanager.app.data.AnalysisRollbackM5Body
import com.stockmanager.app.data.AnalysisRollbackM5Response
import com.stockmanager.app.data.AnalysisTask
import com.stockmanager.app.data.AnalysisTasksResponse
import com.stockmanager.app.data.ApproveLessonBody
import com.stockmanager.app.data.BackendApi
import com.stockmanager.app.data.CohortScorecard
import com.stockmanager.app.data.EmptyJsonBody
import com.stockmanager.app.data.Health
import com.stockmanager.app.data.InvalidateThesisBody
import com.stockmanager.app.data.InvalidateThesisResponse
import com.stockmanager.app.data.OpendState
import com.stockmanager.app.data.PositionsEnvelope
import com.stockmanager.app.data.RecoveryThesisInput
import com.stockmanager.app.data.ResearchContext
import com.stockmanager.app.data.ResearchForecast
import com.stockmanager.app.data.ResearchForecastWithEval
import com.stockmanager.app.data.ResearchForecastsResponse
import com.stockmanager.app.data.ResearchFunds
import com.stockmanager.app.data.ResearchItem
import com.stockmanager.app.data.ResearchLesson
import com.stockmanager.app.data.ResearchLessonsResponse
import com.stockmanager.app.data.ResearchScorecardResponse
import com.stockmanager.app.data.ResearchThesesResponse
import com.stockmanager.app.data.ResearchThesis
import com.stockmanager.app.data.Rule
import com.stockmanager.app.data.SettleEvaluationsResponse
import com.stockmanager.app.data.SettlementRunSummary
import com.stockmanager.app.data.TriggerEventsResponse
import com.stockmanager.app.data.TriggerOutboxItem
import com.stockmanager.app.data.TriggerRequeueResponse
import com.stockmanager.app.data.WatchlistDeleteItemResponse
import com.stockmanager.app.data.WatchlistItemMeta
import com.stockmanager.app.data.WatchlistResponse
import com.stockmanager.app.data.WatchlistSignalRow
import com.stockmanager.app.data.WatchlistSyncResponse
import com.stockmanager.app.data.WatchlistUpsertItemBody
import com.stockmanager.app.data.WatchlistUpsertItemResponse
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.runBlocking
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.ResponseBody.Companion.toResponseBody
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import retrofit2.HttpException
import retrofit2.Response
import java.util.concurrent.atomic.AtomicInteger

private class FakeBackendApi(
    var onHealth: suspend () -> Health = { Health(ok = true, opendConnected = true, executorEnabled = true) },
    var onOpend: suspend () -> OpendState = { OpendState(qotLogined = true, trdLogined = true, marketUs = 8) },
    var onPositions: suspend () -> PositionsEnvelope = {
        PositionsEnvelope(emptyList(), "2026-12-08T00:00:00Z", "live", false, "100", "SIMULATE")
    },
    var onResearch: suspend () -> ResearchContext = {
        ResearchContext(
            status = "complete",
            trdEnv = "REAL",
            accType = "MARGIN",
            funds = ResearchFunds(status = "complete", currency = "USD", totalAssets = "50000"),
            items = listOf(ResearchItem(code = "US.AAPL", qty = "10", currentPrice = "200")),
        )
    },
    var onRules: suspend () -> List<Rule> = { emptyList() },
    var onTriggerEvents: suspend () -> TriggerEventsResponse = {
        TriggerEventsResponse(
            pending = 0,
            sending = 0,
            blocked = 1,
            items = listOf(
                TriggerOutboxItem(
                    id = "ev-1",
                    status = "BLOCKED",
                    code = "US.AAPL",
                    attempt = 4,
                    blockReason = "http_403",
                    createdAt = "2026-12-09T01:00:00Z",
                ),
            ),
        )
    },
    var onRequeueEvent: suspend (String) -> TriggerRequeueResponse = { _ ->
        TriggerRequeueResponse(ok = true)
    },
    var onTasks: suspend () -> AnalysisTasksResponse = {
        AnalysisTasksResponse(
            items = listOf(AnalysisTask(id = "t1", kind = "daily_baseline", code = "US.PORTFOLIO", status = "completed")),
            outboxPending = 1,
            outboxBlocked = 2,
            executorEnabled = true,
            executorState = AnalysisExecutorState(dailyClaimsUsed = 1, dailyClaimsLimit = 10),
        )
    },
    var onTaskById: suspend (String) -> AnalysisTask = { id ->
        AnalysisTask(id = id, kind = "daily_baseline", code = "US.PORTFOLIO", status = "completed")
    },
    var onReport: suspend (String) -> AnalysisReportView = { id ->
        AnalysisReportView(
            task = AnalysisTask(id = id, kind = "daily_baseline", code = "US.PORTFOLIO", status = "completed"),
            report = AnalysisReport(summary = "summary-$id", detail = "detail-$id", stance = "neutral"),
        )
    },
    var onRequestAnalysis: suspend (AnalysisRequestBody) -> AnalysisTask = { body ->
        AnalysisTask(id = "new-${body.kind}", kind = body.kind, code = body.code.orEmpty().ifEmpty { "US.PORTFOLIO" })
    },
    var onRollbackM4B: suspend (AnalysisRollbackM4BBody) -> AnalysisRollbackM4BResponse = {
        AnalysisRollbackM4BResponse(ok = true, terminatedM4bOpenJobs = 2, baselineSchemaVersion = 1)
    },
    var onRollbackM5: suspend (AnalysisRollbackM5Body) -> AnalysisRollbackM5Response = {
        AnalysisRollbackM5Response(
            ok = true,
            terminatedM5OpenJobs = 3,
            baselineSchemaVersion = 2,
            rolledBackAt = "2026-12-09T13:30:00Z",
        )
    },
    var onWatchlist: suspend () -> WatchlistResponse = {
        WatchlistResponse(
            asOf = "2026-12-09T13:00:00Z",
            probBasis = "llm_subjective_uncalibrated",
            benchmarkCode = "US.SPY",
            baselineSchemaVersion = 3,
            items = listOf(
                WatchlistSignalRow(
                    code = "US.NVDA",
                    market = "US",
                    name = "NVIDIA",
                    rating = "BUY",
                    isHeld = true,
                    navWeightPct = "15.2",
                    probOutperform21d = "0.62",
                ),
                WatchlistSignalRow(
                    code = "SG.D05",
                    market = "SG",
                    name = "DBS Group",
                    marketSupportStatus = "unsupported_by_opend",
                    rating = "ABSTAIN",
                ),
            ),
        )
    },
    var onSyncWatchlist: suspend () -> WatchlistSyncResponse = {
        WatchlistSyncResponse(ok = true, added = 2, updated = 1, syncedTotal = 10, activeTotal = 18)
    },
    var onUpsertWatchlistItem: suspend (WatchlistUpsertItemBody) -> WatchlistUpsertItemResponse = { body ->
        WatchlistUpsertItemResponse(
            ok = true,
            item = WatchlistItemMeta(
                code = body.code,
                market = body.code.substringBefore('.'),
                name = body.name,
                instrumentSubtype = body.instrumentSubtype,
                marketSupportStatus = if (body.code.startsWith("SG.")) "unsupported_by_opend" else "supported",
            ),
        )
    },
    var onDeleteWatchlistItem: suspend (String) -> WatchlistDeleteItemResponse = { code ->
        WatchlistDeleteItemResponse(ok = true, code = code, removed = true)
    },
    var onScorecard: suspend () -> ResearchScorecardResponse = {
        ResearchScorecardResponse(
            settlementSpecVersion = "us_rth_close_v1",
            cohorts = listOf(CohortScorecard(settlementSpecVersion = "us_rth_close_v1", horizonTradingDays = 21, openCount = 4)),
        )
    },
    var onTheses: suspend () -> ResearchThesesResponse = {
        ResearchThesesResponse(
            items = listOf(
                ResearchThesis(id = "th-1", code = "US.AAPL", thesisSummary = "Core thesis", status = "active"),
            ),
        )
    },
    var onThesesQuery: (suspend (String?, Int) -> ResearchThesesResponse)? = null,
    var onForecasts: suspend () -> ResearchForecastsResponse = {
        ResearchForecastsResponse(
            items = listOf(
                ResearchForecastWithEval(
                    forecast = ResearchForecast(id = "fc-1", code = "US.AAPL", horizonTradingDays = 21, forecastStatus = "open"),
                ),
            ),
        )
    },
    var onForecastsQuery: (suspend (String?, String?, Int) -> ResearchForecastsResponse)? = null,
    var onLessons: suspend () -> ResearchLessonsResponse = {
        ResearchLessonsResponse(
            items = listOf(
                ResearchLesson(id = "ls-1", horizonTradingDays = 21, governanceStatus = "candidate_unvalidated", summary = "Check margin"),
            ),
        )
    },
    var onLessonsQuery: (suspend (String?, Int) -> ResearchLessonsResponse)? = null,
    var onSettle: suspend () -> SettleEvaluationsResponse = {
        SettleEvaluationsResponse(
            settlementSummary = SettlementRunSummary(evaluatedCandidates = 2, settledCount = 1),
            scorecards = listOf(CohortScorecard(settlementSpecVersion = "us_rth_close_v1", horizonTradingDays = 21, settledCount = 1)),
        )
    },
    var onInvalidateThesis: suspend (String, InvalidateThesisBody) -> InvalidateThesisResponse = { id, _ ->
        InvalidateThesisResponse(ok = true, invalidatedThesis = ResearchThesis(id = id, status = "invalidated"))
    },
    var onApproveLesson: suspend (String, ApproveLessonBody) -> ResearchLesson = { id, _ ->
        ResearchLesson(id = id, governanceStatus = "approved_heuristic", approvedByAdmin = true)
    },
) : BackendApi {
    override suspend fun health() = onHealth()
    override suspend fun opendState() = onOpend()
    override suspend fun positions() = onPositions()
    override suspend fun researchContext() = onResearch()
    override suspend fun rules() = onRules()
    override suspend fun addRule(rule: Rule) = rule
    override suspend fun triggerEvents() = onTriggerEvents()
    override suspend fun requeueTriggerEvent(id: String) = onRequeueEvent(id)
    override suspend fun analysisTasks() = onTasks()
    override suspend fun analysisTask(id: String) = onTaskById(id)
    override suspend fun analysisReport(id: String) = onReport(id)
    override suspend fun requestAnalysis(body: AnalysisRequestBody) = onRequestAnalysis(body)
    override suspend fun resumeExecutor(body: AnalysisResumeBody) = AnalysisResumeResponse(ok = true)
    override suspend fun rollbackM4B(body: AnalysisRollbackM4BBody) = onRollbackM4B(body)
    override suspend fun rollbackM5(body: AnalysisRollbackM5Body) = onRollbackM5(body)
    override suspend fun watchlist() = onWatchlist()
    override suspend fun syncWatchlist(body: EmptyJsonBody) = onSyncWatchlist()
    override suspend fun upsertWatchlistItem(body: WatchlistUpsertItemBody) = onUpsertWatchlistItem(body)
    override suspend fun deleteWatchlistItem(code: String) = onDeleteWatchlistItem(code)
    override suspend fun researchScorecard() = onScorecard()
    override suspend fun researchTheses(status: String?, limit: Int) =
        onThesesQuery?.invoke(status, limit) ?: onTheses()
    override suspend fun researchForecasts(status: String?, code: String?, limit: Int) =
        onForecastsQuery?.invoke(status, code, limit) ?: onForecasts()
    override suspend fun researchLessons(governanceStatus: String?, limit: Int) =
        onLessonsQuery?.invoke(governanceStatus, limit) ?: onLessons()
    override suspend fun settleEvaluations(body: EmptyJsonBody) = onSettle()
    override suspend fun invalidateThesis(id: String, body: InvalidateThesisBody) = onInvalidateThesis(id, body)
    override suspend fun approveLesson(id: String, body: ApproveLessonBody) = onApproveLesson(id, body)
}

private fun httpErr(code: Int, jsonBody: String = "{}"): HttpException =
    HttpException(Response.error<Any>(code, jsonBody.toResponseBody("application/json".toMediaType())))

private fun waitUntil(timeoutMs: Long = 2000, cond: () -> Boolean) {
    val deadline = System.currentTimeMillis() + timeoutMs
    while (!cond()) {
        if (System.currentTimeMillis() > deadline) {
            throw AssertionError("condition not met within ${timeoutMs}ms")
        }
        Thread.sleep(10)
    }
}

class AppStateControllerTest {

    // 回归 U2（Codex 复审 dd1fcf2）：
    // 1. A 连接成功后切换到 401/失败的 B 连接：必须清空 A 的真实持仓、任务、报告、通知队列计数和执行器状态；
    // 2. 旧连接 A 的迟到慢响应不得回填到 B；
    // 3. 同连接内 429 节流仍保留上次快照并标记 researchRateLimited=true。
    @Test
    fun connectionSwitchClearsPrivateStateAndDropsStaleResponses() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        try {
            val apiA = FakeBackendApi()
            val slowAStarted = CompletableDeferred<Unit>()
            val slowARelease = CompletableDeferred<Unit>()
            val apiB = FakeBackendApi(
                onPositions = { throw httpErr(401) },
                onResearch = { throw httpErr(401) },
                onRules = { throw httpErr(401) },
                onTasks = { throw httpErr(401) },
            )
            var currentApi: BackendApi = apiA
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok-a",
                createApi = { _, _ -> currentApi },
                persistConnection = { u, t -> u to t },
            )

            // 连接 A 首次成功加载并打开报告 + 加载触发队列
            ctrl.refresh()
            ctrl.ensureTriggerEventsLoaded()
            waitUntil {
                !ctrl.state.value.loading &&
                    ctrl.state.value.researchContext != null &&
                    ctrl.state.value.triggerEventsState.loaded
            }
            ctrl.openReport("t1") {}
            waitUntil { ctrl.state.value.selectedReport?.task?.id == "t1" }
            assertEquals("50000", ctrl.state.value.researchContext?.funds?.totalAssets)
            assertEquals(1, ctrl.state.value.analysisTasks.size)
            assertEquals(2, ctrl.state.value.analysisOutboxBlocked)
            assertEquals(1, ctrl.state.value.triggerEventsState.value?.blocked)
            assertTrue(ctrl.state.value.analysisLoaded)
            assertFalse(ctrl.state.value.analysisLoadFailed)
            assertEquals(true, ctrl.state.value.authOk)

            // 同连接内触发 429 节流：应保留已有快照并标记 researchRateLimited
            apiA.onResearch = { throw httpErr(429) }
            ctrl.refresh()
            waitUntil { !ctrl.state.value.loading && ctrl.state.value.researchRateLimited }
            assertEquals("50000", ctrl.state.value.researchContext?.funds?.totalAssets)
            assertTrue(ctrl.state.value.researchRateLimited)

            // 让连接 A 发起一次慢刷新，卡在中途，然后立刻切换到失败的连接 B
            apiA.onResearch = {
                slowAStarted.complete(Unit)
                slowARelease.await()
                ResearchContext(status = "complete", funds = ResearchFunds(totalAssets = "STALE_FROM_A"))
            }
            ctrl.refresh()
            slowAStarted.await()

            currentApi = apiB
            ctrl.saveConnection("http://b:8080", "bad-tok-b")
            slowARelease.complete(Unit)
            waitUntil { !ctrl.state.value.loading && ctrl.state.value.authOk == false }

            val st = ctrl.state.value
            assertNull("旧连接真实持仓不得残留", st.researchContext)
            assertNull("旧连接模拟持仓不得残留", st.positions)
            assertNull("旧连接报告不得残留", st.selectedReport)
            assertNull("旧连接触发通知队列不得残留", st.triggerEventsState.value)
            assertEquals(0, st.analysisOutboxBlocked)
            assertTrue("旧连接任务不得残留", st.analysisTasks.isEmpty())
            assertFalse("旧连接 loaded 标记须清零", st.analysisLoaded)
            assertFalse("旧连接 executorEnabled 不得残留", st.executorEnabled)
            assertNull("旧连接 executorState 不得残留", st.executorState)
            assertEquals(ApiError.Unauthorized, st.error)
        } finally {
            scope.cancel()
        }
    }

    // 回归 U6（Codex 复审 5eb5b69）：
    // 同连接下仅 analysisTasks 返回 HTTP 500 时，绝不可将已加载的 tasks 清成 [] 并把
    // executorEnabled 误设为 false；应保留上次快照并标 analysisLoadFailed=true。
    @Test
    fun singleTaskEndpoint500RetainsSnapshotAndMarksLoadFailed() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        try {
            val api = FakeBackendApi()
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )
            ctrl.refresh()
            waitUntil { !ctrl.state.value.loading && ctrl.state.value.analysisLoaded }
            assertEquals(1, ctrl.state.value.analysisTasks.size)
            assertTrue(ctrl.state.value.executorEnabled)
            assertFalse(ctrl.state.value.analysisLoadFailed)

            api.onTasks = { throw httpErr(500) }
            ctrl.refresh()
            waitUntil { !ctrl.state.value.loading && ctrl.state.value.analysisLoadFailed }
            val failedSt = ctrl.state.value
            assertEquals("同连接单接口 500 应保留上次任务快照", 1, failedSt.analysisTasks.size)
            assertTrue("不应伪造 executorEnabled=false", failedSt.executorEnabled)
            assertTrue(failedSt.analysisLoaded)
            assertTrue(failedSt.analysisLoadFailed)
            assertEquals(true, failedSt.authOk)

            api.onTasks = {
                AnalysisTasksResponse(
                    items = listOf(
                        AnalysisTask(id = "t1", kind = "daily_baseline", code = "US.PORTFOLIO", status = "completed"),
                        AnalysisTask(id = "t2", kind = "daily_report", code = "US.AAPL", status = "queued"),
                    ),
                    executorEnabled = true,
                    executorState = AnalysisExecutorState(dailyClaimsUsed = 2, dailyClaimsLimit = 10),
                )
            }
            ctrl.refresh()
            waitUntil { !ctrl.state.value.loading && !ctrl.state.value.analysisLoadFailed }
            assertEquals(2, ctrl.state.value.analysisTasks.size)
            assertFalse(ctrl.state.value.analysisLoadFailed)
        } finally {
            scope.cancel()
        }
    }

    // 回归 U4（Codex 复审 dd1fcf2）：
    @Test
    fun reportOpenCancelsStaleAndCloseSuppressesLateArrival() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        try {
            val gateA = CompletableDeferred<Unit>()
            val gateC = CompletableDeferred<Unit>()
            val api = FakeBackendApi(
                onReport = { id ->
                    when (id) {
                        "A" -> gateA.await()
                        "C" -> gateC.await()
                    }
                    AnalysisReportView(
                        task = AnalysisTask(id = id, kind = "daily_baseline", code = "US.PORTFOLIO", status = "completed"),
                        report = AnalysisReport(summary = "summary-$id", detail = "detail-$id", stance = "neutral"),
                    )
                },
            )
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )

            ctrl.openReport("A") {}
            ctrl.openReport("B") {}
            waitUntil { ctrl.state.value.selectedReport?.task?.id == "B" && !ctrl.state.value.reportLoading }
            gateA.complete(Unit)
            Thread.sleep(60)
            assertEquals("A 晚到绝不可覆盖 B", "B", ctrl.state.value.selectedReport?.task?.id)

            ctrl.openReport("C") {}
            assertTrue(ctrl.state.value.reportLoading)
            ctrl.closeReport()
            assertNull(ctrl.state.value.selectedReport)
            assertFalse(ctrl.state.value.reportLoading)
            gateC.complete(Unit)
            Thread.sleep(60)
            assertNull("关闭后迟到响应不得重开弹窗", ctrl.state.value.selectedReport)
        } finally {
            scope.cancel()
        }
    }

    // M4B 校准面板综合回归：
    @Test
    fun auditSectionsIsolatePartialFailuresHoldoutGateAndConnectionSwitch() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        try {
            val apiA = FakeBackendApi()
            var currentApi: BackendApi = apiA
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok-a",
                createApi = { _, _ -> currentApi },
                persistConnection = { u, t -> u to t },
            )

            ctrl.ensureAuditLoaded()
            waitUntil { !ctrl.state.value.auditLoading && ctrl.state.value.thesesState.loaded }
            assertEquals(1, ctrl.state.value.scorecardState.value?.cohorts.orEmpty().size)
            assertEquals(1, ctrl.state.value.thesesState.value.size)
            assertEquals(1, ctrl.state.value.forecastsState.value.size)
            assertEquals(1, ctrl.state.value.lessonsState.value.size)
            assertFalse(ctrl.state.value.thesesState.loadFailed)

            apiA.onTheses = { throw httpErr(500) }
            ctrl.refreshAudit()
            waitUntil { !ctrl.state.value.auditLoading && ctrl.state.value.thesesState.loadFailed }
            assertEquals("同连接单分区 500 必须保留已加载论点", 1, ctrl.state.value.thesesState.value.size)
            assertTrue(ctrl.state.value.thesesState.loaded)
            assertTrue(ctrl.state.value.thesesState.loadFailed)
            assertFalse("未失败分区不应误标失败", ctrl.state.value.forecastsState.loadFailed)

            apiA.onApproveLesson = { _, _ ->
                throw httpErr(409, """{"error":"holdout_n_eff=2 < 10","error_code":"holdout_gate_blocked"}""")
            }
            val approveErr = CompletableDeferred<ApiError?>()
            ctrl.approveLesson("ls-1", "check") { approveErr.complete(it) }
            val captured = approveErr.await()
            assertTrue("409 holdout_gate_blocked 应映射为 ActionCode", captured is ApiError.ActionCode)
            assertEquals("holdout_gate_blocked", (captured as ApiError.ActionCode).errorCode)

            val slowAuditStarted = CompletableDeferred<Unit>()
            val slowAuditRelease = CompletableDeferred<Unit>()
            apiA.onScorecard = {
                slowAuditStarted.complete(Unit)
                slowAuditRelease.await()
                ResearchScorecardResponse(settlementSpecVersion = "STALE_FROM_A")
            }
            ctrl.refreshAudit()
            slowAuditStarted.await()

            val apiB = FakeBackendApi(
                onPositions = { throw httpErr(401) },
                onResearch = { throw httpErr(401) },
                onRules = { throw httpErr(401) },
                onTasks = { throw httpErr(401) },
            )
            currentApi = apiB
            ctrl.saveConnection("http://b:8080", "bad-tok-b")
            slowAuditRelease.complete(Unit)
            waitUntil { !ctrl.state.value.loading && ctrl.state.value.authOk == false }

            val stB = ctrl.state.value
            assertNull("切换连接后旧评分卡不得残留", stB.scorecardState.value)
            assertFalse(stB.scorecardState.loaded)
            assertTrue("切换连接后旧论点不得残留", stB.thesesState.value.isEmpty())
            assertTrue("切换连接后旧预测不得残留", stB.forecastsState.value.isEmpty())
            assertTrue("切换连接后旧经验不得残留", stB.lessonsState.value.isEmpty())
        } finally {
            scope.cancel()
        }
    }

    // 新增全量能力测试：触发队列重投递、个股日报请求归一化、恢复观察论点提交与 M4B 回滚预备
    @Test
    fun triggerOutboxRequeueDailyReportRecoveryThesisAndRollbackPrep() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        try {
            var lastRequestedBody: AnalysisRequestBody? = null
            var lastInvalidationBody: InvalidateThesisBody? = null
            var requeuedId: String? = null
            val api = FakeBackendApi(
                onRequeueEvent = { id ->
                    requeuedId = id
                    TriggerRequeueResponse(ok = true)
                },
                onRequestAnalysis = { body ->
                    lastRequestedBody = body
                    AnalysisTask(id = "dr-1", kind = body.kind, code = body.code.orEmpty())
                },
                onInvalidateThesis = { id, body ->
                    lastInvalidationBody = body
                    InvalidateThesisResponse(ok = true, invalidatedThesis = ResearchThesis(id = id, status = "invalidated"))
                },
            )
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )

            // 1. 触发通知重新投递
            val reqDone = CompletableDeferred<ApiError?>()
            ctrl.requeueTriggerEvent("ev-1") { reqDone.complete(it) }
            assertNull(reqDone.await())
            assertEquals("ev-1", requeuedId)

            // 2. 个股日报归一化（小写/空格 → US.AAPL）
            val drDone = CompletableDeferred<ApiError?>()
            ctrl.triggerDailyReport("  us.aapl ", 30) { drDone.complete(it) }
            assertNull(drDone.await())
            assertEquals("daily_report", lastRequestedBody?.kind)
            assertEquals("US.AAPL", lastRequestedBody?.code)

            // 3. 论点失效同时登记恢复观察新论点 recovery_thesis
            val invDone = CompletableDeferred<ApiError?>()
            ctrl.invalidateThesis(
                thesisId = "th-1",
                reason = "跌破营业利润率锚点",
                recovery = RecoveryThesisInput(
                    code = "US.AAPL",
                    thesisSummary = "观察下季毛利率修复",
                    bearPremortem = "价格战持续恶化",
                    invalidationCondition = "毛利率连续两季低于 35%",
                ),
            ) { invDone.complete(it) }
            assertNull(invDone.await())
            assertNotNull(lastInvalidationBody?.recoveryThesis)
            assertEquals("观察下季毛利率修复", lastInvalidationBody?.recoveryThesis?.thesisSummary)

            // 4. M4B → M4A 协同回滚预备
            val rbDone = CompletableDeferred<Pair<AnalysisRollbackM4BResponse?, ApiError?>>()
            ctrl.rollbackM4B("drill_test") { resp, err -> rbDone.complete(resp to err) }
            val (rbResp, rbErr) = rbDone.await()
            assertNull(rbErr)
            assertEquals(2L, rbResp?.terminatedM4bOpenJobs)
            assertEquals(1, rbResp?.baselineSchemaVersion)
        } finally {
            scope.cancel()
        }
    }

    // 回归 U1（Codex 复审 f2860c8）：
    // 1. 批量并发刷新中若首个失败为 500 而后续接口返回 401，必须优先触发鉴权失效并立即清空全部私密状态；
    // 2. 401 发生前已发起的慢速 openReport 在 401 之后返回时必须被 authGen 拦截丢弃，绝不可回填私密报告。
    @Test
    fun mixedFailuresAndDelayedReportPurgePrivateStateOn401() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
        try {
            val api = FakeBackendApi()
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )
            ctrl.refresh()
            ctrl.refreshAudit()
            assertEquals(true, ctrl.state.value.authOk)
            assertNotNull(ctrl.state.value.researchContext)
            assertEquals(1, ctrl.state.value.thesesState.value.size)

            // 场景 A：scorecard 先抛 500，随后 theses/forecasts/lessons 抛 401
            api.onScorecard = { throw httpErr(500) }
            api.onTheses = { throw httpErr(401) }
            api.onForecasts = { throw httpErr(401) }
            api.onLessons = { throw httpErr(401) }
            ctrl.refreshAudit()

            assertEquals(false, ctrl.state.value.authOk)
            assertEquals(ApiError.Unauthorized, ctrl.state.value.error)
            assertNull("401 后真实持仓须立即清空", ctrl.state.value.researchContext)
            assertTrue("401 后旧论点须立即清空", ctrl.state.value.thesesState.value.isEmpty())
            assertTrue("401 后旧预测须立即清空", ctrl.state.value.forecastsState.value.isEmpty())

            // 恢复正常后再测场景 B：在途慢报告跨越 401 失效边界
            api.onScorecard = { ResearchScorecardResponse("us_rth_close_v1", emptyList()) }
            api.onTheses = { ResearchThesesResponse(emptyList()) }
            api.onForecasts = { ResearchForecastsResponse(emptyList()) }
            api.onLessons = { ResearchLessonsResponse(emptyList()) }
            ctrl.refresh()
            assertEquals(true, ctrl.state.value.authOk)

            val reportGate = CompletableDeferred<Unit>()
            api.onReport = { id ->
                reportGate.await()
                AnalysisReportView(
                    task = AnalysisTask(id = id, kind = "daily_baseline", code = "US.PORTFOLIO", status = "completed"),
                    report = AnalysisReport(summary = "private-summary", detail = "private-detail"),
                )
            }
            ctrl.openReport("rep-private") {}
            api.onTriggerEvents = { throw httpErr(401) }
            ctrl.refreshTriggerEvents()
            assertEquals(false, ctrl.state.value.authOk)
            assertNull(ctrl.state.value.selectedReport)

            reportGate.complete(Unit)
            assertNull("跨越 401 边界的旧在途报告绝不可回填", ctrl.state.value.selectedReport)
            assertFalse(ctrl.state.value.reportLoading)
        } finally {
            scope.cancel()
        }
    }

    // 回归 U3（Codex 复审 f2860c8）：
    // 1260 条多期限预测下，最新 200 条全为 open 时，切换 status="settled" / symbol="US.AAPL" 必须向服务端透传查询参数，
    // 准确取回较早结算的 21D/63D 记录，并支持窗口扩展到 500 及乱序响应丢弃。
    @Test
    fun serverSideForecastAndAuditFiltersReachDeepHistoryAndDropStaleResponses() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
        try {
            val allRows = buildList {
                // 前 300 条最新记录均为 open
                for (i in 1..300) {
                    add(
                        ResearchForecastWithEval(
                            forecast = ResearchForecast(
                                id = "open-$i",
                                code = if (i % 2 == 0) "US.AAPL" else "US.MSFT",
                                horizonTradingDays = 5,
                                forecastStatus = "open",
                            ),
                        ),
                    )
                }
                // 第 301..1260 条包含历史已结算的 21D / 63D 记录
                for (i in 301..1260) {
                    add(
                        ResearchForecastWithEval(
                            forecast = ResearchForecast(
                                id = "settled-$i",
                                code = if (i % 3 == 0) "US.AAPL" else "US.NVDA",
                                horizonTradingDays = if (i % 2 == 0) 63 else 21,
                                forecastStatus = "settled",
                            ),
                        ),
                    )
                }
            }
            val recordedQueries = mutableListOf<Triple<String?, String?, Int>>()
            var slowGate: CompletableDeferred<Unit>? = null
            val api = FakeBackendApi(
                onForecastsQuery = { status, code, limit ->
                    recordedQueries.add(Triple(status, code, limit))
                    if (status == "open") {
                        slowGate?.await()
                    }
                    val filtered = allRows.filter { row ->
                        (status == null || row.forecast.forecastStatus == status) &&
                            (code == null || row.forecast.code == code)
                    }.take(limit)
                    ResearchForecastsResponse(items = filtered)
                },
            )
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )
            ctrl.refreshAudit()
            assertEquals(200, ctrl.state.value.forecastsState.value.size)
            assertTrue(ctrl.state.value.forecastsState.value.all { it.forecast.forecastStatus == "open" })

            // 先点 open（慢响应挂起），紧接着切到 settled + US.AAPL（快响应先回）
            slowGate = CompletableDeferred()
            ctrl.setForecastFilter(status = "open", symbol = "all")
            ctrl.setForecastFilter(status = "settled", symbol = "US.AAPL")

            val settledAapl = ctrl.state.value.forecastsState.value
            assertEquals("settled", ctrl.state.value.forecastFilter)
            assertEquals("US.AAPL", ctrl.state.value.forecastSymbolFilter)
            assertEquals(200, settledAapl.size)
            assertTrue(settledAapl.all { it.forecast.forecastStatus == "settled" && it.forecast.code == "US.AAPL" })
            assertTrue(settledAapl.any { it.forecast.horizonTradingDays == 63 })

            // 释放旧的 open 慢响应，确认不会覆盖 settled 结果
            slowGate.complete(Unit)
            assertTrue(ctrl.state.value.forecastsState.value.all { it.forecast.forecastStatus == "settled" })

            // 扩展窗口至 500
            ctrl.expandForecastWindow()
            assertEquals(500, ctrl.state.value.forecastLimit)
            assertEquals(Triple("settled", "US.AAPL", 500), recordedQueries.last())
            assertEquals(320, ctrl.state.value.forecastsState.value.size)
        } finally {
            scope.cancel()
        }
    }

    // 回归 U4（Codex 复审 f2860c8）：
    // 个股 360° 详情卡按标的加载研究论点与预测时，严格区分首次失败、成功为空、成功有数据与缓存刷新失败四种状态。
    @Test
    fun holding360ResearchDistinguishesFailedEmptyLoadedAndStale() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
        try {
            var shouldFail = true
            var hasData = false
            val api = FakeBackendApi(
                onThesesQuery = { _, _ ->
                    if (shouldFail) throw httpErr(503)
                    if (!hasData) ResearchThesesResponse(emptyList())
                    else ResearchThesesResponse(
                        listOf(ResearchThesis(id = "th-aapl", code = "US.AAPL", thesisSummary = "Active thesis", status = "active")),
                    )
                },
                onForecastsQuery = { _, code, _ ->
                    assertEquals("US.AAPL", code)
                    if (shouldFail) throw httpErr(503)
                    if (!hasData) ResearchForecastsResponse(emptyList())
                    else ResearchForecastsResponse(
                        listOf(
                            ResearchForecastWithEval(
                                forecast = ResearchForecast(id = "fc-aapl", code = "US.AAPL", horizonTradingDays = 21, forecastStatus = "open"),
                            ),
                        ),
                    )
                },
            )
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )

            // 1. 首次加载失败：loaded=false, loadFailed=true（UI 显示失败重试而非“暂无数据”）
            ctrl.loadHoldingResearch("US.AAPL")
            assertFalse(ctrl.state.value.holdingThesesState.loaded)
            assertTrue(ctrl.state.value.holdingThesesState.loadFailed)
            assertFalse(ctrl.state.value.holdingForecastsState.loaded)
            assertTrue(ctrl.state.value.holdingForecastsState.loadFailed)

            // 2. 重试成功但确无记录：loaded=true, loadFailed=false, value=[]（此时才可显示“暂无生效论点/预测”）
            shouldFail = false
            hasData = false
            ctrl.loadHoldingResearch("US.AAPL")
            assertTrue(ctrl.state.value.holdingThesesState.loaded)
            assertFalse(ctrl.state.value.holdingThesesState.loadFailed)
            assertTrue(ctrl.state.value.holdingThesesState.value.isEmpty())
            assertNotNull(ctrl.state.value.holdingResearchUpdatedAt)

            // 3. 有数据加载成功后再遇网络失败：保留缓存并标记 loadFailed=true（UI 显示缓存时间戳过期告警）
            hasData = true
            ctrl.loadHoldingResearch("US.AAPL")
            assertEquals(1, ctrl.state.value.holdingThesesState.value.size)
            shouldFail = true
            ctrl.loadHoldingResearch("US.AAPL")
            assertTrue(ctrl.state.value.holdingThesesState.loaded)
            assertTrue(ctrl.state.value.holdingThesesState.loadFailed)
            assertEquals(1, ctrl.state.value.holdingThesesState.value.size)
        } finally {
            scope.cancel()
        }
    }

    // 回归 U1 v2（Codex 复审 3bfb395）：
    // 任意接口在批次中途返回 401 时，必须立即清空全部私密状态（绝不等后续挂起慢接口），且后续取消批次绝不能吞掉已观察到的 401。
    @Test
    fun immediate401AbortsBatchBeforeSlowEndpointsAndSurvivesCancellation() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
        try {
            val api = FakeBackendApi()
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )
            ctrl.refresh()
            ctrl.refreshAudit()
            assertNotNull(ctrl.state.value.researchContext)

            // 1. refreshAudit 中 theses 返回 401，而后续 forecasts 永久挂起：必须立即清空，不等 forecasts
            val neverGate = CompletableDeferred<Unit>()
            api.onTheses = { throw httpErr(401) }
            api.onForecasts = { neverGate.await(); ResearchForecastsResponse(emptyList()) }
            ctrl.refreshAudit()
            assertNull("theses 401 后无须等待 forecasts 即须清空真实持仓", ctrl.state.value.researchContext)
            assertEquals(false, ctrl.state.value.authOk)

            // 紧接着再次触发全 500 批次覆盖旧批次，已生效的 401 未授权状态不得被掩盖
            api.onScorecard = { throw httpErr(500) }
            api.onTheses = { throw httpErr(500) }
            api.onForecasts = { throw httpErr(500) }
            api.onLessons = { throw httpErr(500) }
            ctrl.refreshAudit()
            assertNull(ctrl.state.value.researchContext)
            assertEquals(false, ctrl.state.value.authOk)

            // 2. 主 refresh 中 opendState 返回 401，后续 positions 永久挂起：必须立即清空
            api.onScorecard = { ResearchScorecardResponse("us_rth_close_v1", emptyList()) }
            api.onTheses = { ResearchThesesResponse(emptyList()) }
            api.onForecasts = { ResearchForecastsResponse(emptyList()) }
            api.onLessons = { ResearchLessonsResponse(emptyList()) }
            ctrl.refresh()
            assertNotNull(ctrl.state.value.researchContext)

            api.onOpend = { throw httpErr(401) }
            api.onPositions = { neverGate.await(); PositionsEnvelope(emptyList(), "2026-12-09T00:00:00Z", "live", false, "100", "SIMULATE") }
            ctrl.refresh()
            assertNull("opendState 401 后无须等待 positions 即须清空真实持仓", ctrl.state.value.researchContext)
            assertEquals(false, ctrl.state.value.authOk)

            // 3. loadHoldingResearch 中 theses 返回 401，后续 forecasts 永久挂起：必须立即清空
            api.onOpend = { OpendState(qotLogined = true, trdLogined = true, marketUs = 8) }
            api.onPositions = { PositionsEnvelope(emptyList(), "2026-12-09T00:00:00Z", "live", false, "100", "SIMULATE") }
            ctrl.refresh()
            assertNotNull(ctrl.state.value.researchContext)

            api.onTheses = { throw httpErr(401) }
            api.onForecasts = { neverGate.await(); ResearchForecastsResponse(emptyList()) }
            ctrl.loadHoldingResearch("US.AAPL")
            assertNull("持仓研究 401 后无须等待 forecasts 即须清空真实持仓", ctrl.state.value.researchContext)
            assertEquals(false, ctrl.state.value.authOk)
        } finally {
            scope.cancel()
        }
    }

    // M5 回归：自选股池加载、同步、增删、v3 触发、M5→M4B 回滚及 401/切连接全量隔离
    @Test
    fun m5WatchlistPurgeOn401SyncUpsertDeleteAndRollbackM5() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Unconfined)
        try {
            var lastRequestedBody: AnalysisRequestBody? = null
            var lastUpsert: WatchlistUpsertItemBody? = null
            var deletedCode: String? = null
            val api = FakeBackendApi(
                onRequestAnalysis = { body ->
                    lastRequestedBody = body
                    AnalysisTask(id = "v3-job-1", kind = body.kind, schemaVersion = body.schemaVersion ?: 1)
                },
                onUpsertWatchlistItem = { body ->
                    lastUpsert = body
                    WatchlistUpsertItemResponse(
                        ok = true,
                        item = WatchlistItemMeta(code = body.code, market = "SG", marketSupportStatus = "unsupported_by_opend"),
                    )
                },
                onDeleteWatchlistItem = { code ->
                    deletedCode = code
                    WatchlistDeleteItemResponse(ok = true, code = code, removed = true)
                },
            )
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "tok-a",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )

            ctrl.refresh()
            ctrl.ensureWatchlistLoaded()
            assertTrue(ctrl.state.value.watchlistState.loaded)
            assertEquals(2, ctrl.state.value.watchlistState.value?.items?.size)
            assertEquals("15.2", ctrl.state.value.watchlistState.value?.items?.first()?.navWeightPct)

            // v3 触发携带 schemaVersion = 3
            var v3Err: ApiError? = ApiError.Timeout
            ctrl.triggerBaselineV3 { v3Err = it }
            assertNull(v3Err)
            assertEquals("daily_baseline", lastRequestedBody?.kind)
            assertEquals(3, lastRequestedBody?.schemaVersion)

            // 同步与手动添加/移除归一化
            var syncCount = 0
            ctrl.syncWatchlist { resp, _ -> syncCount = resp?.activeTotal ?: 0 }
            assertEquals(18, syncCount)

            ctrl.upsertWatchlistItem(" sg.c6l ", "SIA", "equity", false) { _, _ -> }
            assertEquals("SG.C6L", lastUpsert?.code)

            ctrl.deleteWatchlistItem(" us.nvda ") { _, _ -> }
            assertEquals("US.NVDA", deletedCode)

            // M5 → M4B 协调回滚
            var rbVer = -1
            var rbTerm = -1L
            ctrl.rollbackM5("drill_m5") { resp, err ->
                assertNull(err)
                rbVer = resp?.baselineSchemaVersion ?: -1
                rbTerm = resp?.terminatedM5OpenJobs ?: -1L
            }
            assertEquals(2, rbVer)
            assertEquals(3L, rbTerm)

            // 当 watchlist 返回 401 时必须立即清空全应用私密数据（含 researchContext 与 watchlistState）
            val slowWlGate = CompletableDeferred<Unit>()
            api.onWatchlist = {
                slowWlGate.await()
                WatchlistResponse(asOf = "LATE_STALE")
            }
            ctrl.refreshWatchlist()
            api.onTriggerEvents = { throw httpErr(401) }
            ctrl.refreshTriggerEvents()

            assertEquals(false, ctrl.state.value.authOk)
            assertNull("401 后 watchlist 私密持仓标记须立即清空", ctrl.state.value.watchlistState.value)
            assertNull("401 后真实持仓须立即清空", ctrl.state.value.researchContext)

            // 释放此前挂起的慢 watchlist 请求，确认不会跨越 401 世代写回
            slowWlGate.complete(Unit)
            assertNull(ctrl.state.value.watchlistState.value)
            assertFalse(ctrl.state.value.watchlistLoading)

            // S2 / UI2 回归：在当前连接上已打开规则预填草稿与理由页聚焦标的时，
            // 1) 同连接任意接口返回 401 必须立即清空 rulePrefillDraft 与 focusedWhyCode 并递增 authSessionGen；
            // 2) 切换连接 saveConnection 同样清空草稿并递增 authSessionGen。
            api.onTriggerEvents = { TriggerEventsResponse(pending = 0, sending = 0, blocked = 0, items = emptyList()) }
            api.onWatchlist = { WatchlistResponse(asOf = "2026-12-09T00:00:00Z") }
            ctrl.refresh()
            val genBefore401 = ctrl.state.value.authSessionGen
            ctrl.setFocusedWhyCode("US.NVDA")
            ctrl.setRulePrefillDraft(
                com.stockmanager.app.ui.screens.RulePrefillDraft(
                    code = "US.NVDA",
                    direction = "below",
                    price = "110.00",
                    note = "[M5 BUY] Private invalidation note",
                ),
            )
            assertEquals("US.NVDA", ctrl.state.value.focusedWhyCode)
            assertEquals("[M5 BUY] Private invalidation note", ctrl.state.value.rulePrefillDraft?.note)

            // 同连接（URL/Token 未变）遭遇 401：必须立即清空预填草稿与聚焦状态并推进 authSessionGen
            api.onTriggerEvents = { throw httpErr(401) }
            ctrl.refreshTriggerEvents()
            assertEquals(false, ctrl.state.value.authOk)
            assertTrue("同连接 401 必须递增 authSessionGen 以驱动弹窗与表单重置", ctrl.state.value.authSessionGen > genBefore401)
            assertNull("同连接 401 必须立即清空 rulePrefillDraft", ctrl.state.value.rulePrefillDraft)
            assertNull("同连接 401 必须立即清空 focusedWhyCode", ctrl.state.value.focusedWhyCode)

            // 恢复 200 并再次设置预填草稿，随后 saveConnection 切换连接：同样必须清空并推进 authSessionGen
            api.onTriggerEvents = { TriggerEventsResponse(pending = 0, sending = 0, blocked = 0, items = emptyList()) }
            ctrl.saveConnection("http://a:8080", "tok-b")
            val genOnTokB = ctrl.state.value.authSessionGen
            ctrl.setRulePrefillDraft(
                com.stockmanager.app.ui.screens.RulePrefillDraft(
                    code = "US.AAPL",
                    direction = "below",
                    price = "200.00",
                    note = "[M5 BUY] Tok-B private note",
                ),
            )
            assertNotNull(ctrl.state.value.rulePrefillDraft)
            ctrl.saveConnection("http://b:8080", "tok-c")
            assertTrue(ctrl.state.value.authSessionGen > genOnTokB)
            assertNull("切换连接必须清空 rulePrefillDraft", ctrl.state.value.rulePrefillDraft)
        } finally {
            scope.cancel()
        }
    }

    // 回归 S3（Codex 12-10 复审）：
    // 当 Token 失效（401）将 authOk 置为 false 并递增 authSessionGen 后，
    // MainActivity LaunchedEffect(selectedTab, activeHubModule, connectionKey) 重新执行时调用
    // ensureTriggerEventsLoaded()、ensureAuditLoaded()、ensureWatchlistLoaded() 必须全部静默短路（0 额外请求），
    // 绝不再次 401 -> 递增 authSessionGen 形成无限自动重刷死循环；直至 saveConnection 保存新凭据后才恢复自动按需加载。
    @Test
    fun unauthorized401HaltsAutomaticEnsureLoadsUntilCredentialsUpdated() = runBlocking {
        val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
        try {
            val triggerCalls = AtomicInteger(0)
            val scorecardCalls = AtomicInteger(0)
            val watchlistCalls = AtomicInteger(0)
            var authorized = false
            val api = FakeBackendApi(
                onPositions = { if (!authorized) throw httpErr(401) else PositionsEnvelope(emptyList(), "2026-12-10T00:00:00Z", "live", false, "100", "SIMULATE") },
                onResearch = { if (!authorized) throw httpErr(401) else ResearchContext(status = "complete") },
                onRules = { if (!authorized) throw httpErr(401) else emptyList() },
                onTasks = { if (!authorized) throw httpErr(401) else AnalysisTasksResponse(executorEnabled = true, items = emptyList()) },
                onTriggerEvents = {
                    triggerCalls.incrementAndGet()
                    if (!authorized) throw httpErr(401)
                    TriggerEventsResponse(pending = 0, sending = 0, blocked = 0, items = emptyList())
                },
                onScorecard = {
                    scorecardCalls.incrementAndGet()
                    if (!authorized) throw httpErr(401)
                    ResearchScorecardResponse(cohorts = emptyList())
                },
                onTheses = {
                    if (!authorized) throw httpErr(401)
                    ResearchThesesResponse(items = emptyList())
                },
                onForecasts = {
                    if (!authorized) throw httpErr(401)
                    ResearchForecastsResponse(items = emptyList())
                },
                onLessons = {
                    if (!authorized) throw httpErr(401)
                    ResearchLessonsResponse(items = emptyList())
                },
                onWatchlist = {
                    watchlistCalls.incrementAndGet()
                    if (!authorized) throw httpErr(401)
                    WatchlistResponse(asOf = "2026-12-10T00:00:00Z", items = emptyList())
                },
            )
            val ctrl = AppStateController(
                scope = scope,
                initialUrl = "http://a:8080",
                initialToken = "expired-token",
                createApi = { _, _ -> api },
                persistConnection = { u, t -> u to t },
            )

            // 模拟在计划页首次按需拉取遇到 401 -> authOk = false，authSessionGen 递增
            ctrl.ensureTriggerEventsLoaded()
            waitUntil { ctrl.state.value.authOk == false }
            val genAfterFirst401 = ctrl.state.value.authSessionGen
            assertEquals(1, triggerCalls.get())

            // 模拟 MainActivity LaunchedEffect 因 connectionKey(含 authSessionGen) 变化或切换标签而反复调用三个 ensure*
            repeat(5) {
                ctrl.ensureTriggerEventsLoaded()
                ctrl.ensureAuditLoaded()
                ctrl.ensureWatchlistLoaded()
            }
            Thread.sleep(60)
            assertEquals("401 后 ensureTriggerEventsLoaded 不得循环重发请求", 1, triggerCalls.get())
            assertEquals("401 后 ensureAuditLoaded 不得循环重发请求", 0, scorecardCalls.get())
            assertEquals("401 后 ensureWatchlistLoaded 不得循环重发请求", 0, watchlistCalls.get())
            assertEquals("401 后 authSessionGen 不得自激递增", genAfterFirst401, ctrl.state.value.authSessionGen)

            // 用户通过设置弹窗保存新有效 Token 后，authOk 重置并恢复正常按需加载
            authorized = true
            ctrl.saveConnection("http://a:8080", "valid-token")
            waitUntil { !ctrl.state.value.loading && ctrl.state.value.authOk == true }
            ctrl.ensureTriggerEventsLoaded()
            ctrl.ensureAuditLoaded()
            ctrl.ensureWatchlistLoaded()
            waitUntil {
                ctrl.state.value.triggerEventsState.loaded &&
                    ctrl.state.value.scorecardState.loaded &&
                    ctrl.state.value.watchlistState.loaded
            }
            assertEquals(2, triggerCalls.get())
            assertEquals(1, scorecardCalls.get())
            assertEquals(1, watchlistCalls.get())
        } finally {
            scope.cancel()
        }
    }

    // F6（367dd29 复核回归）：显式标的只接受完整市场代码（如 US.COST），彻底消除普通英文词（cost/low/open）与裸代码歧义。
    @Test
    fun reminderPrefillRejectsBareHomonymsAndAcceptsMarketQualifiedOrUnmodifiedSpotPrice() {
        val cases = listOf(
            Triple("US.COST", "If cost price falls below \$90", ""),
            Triple("US.LOW", "If low price falls below \$90", ""),
            Triple("US.OPEN", "If open price falls below \$90", ""),
            Triple("US.COST", "If US.QQQ price falls below \$90", ""),
            Triple("US.SYN", "When the market closes, the stock price falls below \$90", ""),
            Triple("US.SYN", "If Apple stock price falls below \$90", ""),
            Triple("US.SYN", "若苹果股价跌破 \$90 即失效", ""),
            Triple("US.COST", "If US.COST price falls below \$90", "90"),
            Triple("US.COST", "若 US.COST 股价跌破 \$90 即失效", "90"),
            Triple("US.COST", "Stock price falls below \$90", "90"),
        )
        for ((code, cond, wantPrice) in cases) {
            val draft = com.stockmanager.app.ui.screens.buildRulePrefillFromSignal(
                WatchlistSignalRow(
                    code = code,
                    market = "US",
                    curPrice = "120",
                    rating = "BUY",
                    invalidationCondition = cond,
                )
            )
            assertEquals("$code :: $cond", wantPrice, draft.price)
            assertEquals(code, draft.code)
        }
    }
}
