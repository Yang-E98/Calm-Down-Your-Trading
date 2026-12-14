package com.stockmanager.app.ui

import android.app.Application
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import com.stockmanager.app.data.AnalysisExecutorState
import com.stockmanager.app.data.AnalysisReportView
import com.stockmanager.app.data.AnalysisRequestBody
import com.stockmanager.app.data.AnalysisResumeBody
import com.stockmanager.app.data.AnalysisRollbackM4BBody
import com.stockmanager.app.data.AnalysisRollbackM4BResponse
import com.stockmanager.app.data.AnalysisRollbackM5Body
import com.stockmanager.app.data.AnalysisRollbackM5Response
import com.stockmanager.app.data.AnalysisTask
import com.stockmanager.app.data.ApiErrorEnvelope
import com.stockmanager.app.data.ApiFactory
import com.stockmanager.app.data.ApproveLessonBody
import com.stockmanager.app.data.BackendApi
import com.stockmanager.app.data.DegradedState
import com.stockmanager.app.data.Health
import com.stockmanager.app.data.InvalidateThesisBody
import com.stockmanager.app.data.OpendState
import com.stockmanager.app.data.PositionsEnvelope
import com.stockmanager.app.data.RecoveryThesisInput
import com.stockmanager.app.data.ResearchContext
import com.stockmanager.app.data.ResearchForecastWithEval
import com.stockmanager.app.data.ResearchLesson
import com.stockmanager.app.data.ResearchScorecardResponse
import com.stockmanager.app.data.ResearchThesis
import com.stockmanager.app.data.Rule
import com.stockmanager.app.data.Settings
import com.stockmanager.app.data.SettlementRunSummary
import com.stockmanager.app.data.TriggerEventsResponse
import com.stockmanager.app.data.WatchlistDeleteItemResponse
import com.stockmanager.app.data.WatchlistResponse
import com.stockmanager.app.data.WatchlistSyncResponse
import com.stockmanager.app.data.WatchlistUpsertItemBody
import com.stockmanager.app.data.WatchlistUpsertItemResponse
import com.stockmanager.app.ui.screens.RulePrefillDraft
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch

/** 类型化错误：具体文案由 UI 层按当前语言渲染（避免将 HTTP 英文原始状态直接暴露给中文界面，U5/U7）。 */
sealed interface ApiError {
    data object ConnectFailed : ApiError
    data object Timeout : ApiError
    data object Unauthorized : ApiError

    /** 持仓子系统降级（HTTP 503 + error_code）；规则等其他功能不受影响 */
    data class Degraded(val state: DegradedState) : ApiError

    /** 后端结构化业务错误码（如 holdout_gate_blocked / subscription_capacity / duplicate / analysis_busy） */
    data class ActionCode(val httpCode: Int, val errorCode: String, val message: String) : ApiError
    data class Other(val message: String) : ApiError
}

/**
 * 独立分区加载状态（防御 U6）：
 * - loaded=false && loadFailed=true：首次加载失败，UI 必须显示“加载失败”，绝不可伪装成空列表；
 * - loaded=true && loadFailed=true：同连接刷新失败，保留上次快照并显示“旧数据/刷新失败”提示；
 * - 切换连接或 401 鉴权失效时重置为默认值，杜绝跨连接残留（防御 U2）。
 */
data class SectionLoadState<T>(
    val value: T,
    val loaded: Boolean = false,
    val loadFailed: Boolean = false,
)

private fun <R, T> mergeSectionState(
    authOk: Boolean?,
    res: Result<R>,
    emptyDefault: T,
    prev: SectionLoadState<T>,
    transform: (R) -> T,
): SectionLoadState<T> = when {
    authOk == false -> SectionLoadState(value = emptyDefault, loaded = false, loadFailed = true)
    res.isSuccess -> SectionLoadState(value = transform(res.getOrThrow()), loaded = true, loadFailed = false)
    else -> SectionLoadState(value = prev.value, loaded = prev.loaded, loadFailed = true)
}

data class UiState(
    val baseUrl: String = "",
    val authToken: String = "",
    /** S2 / UI2：会话鉴权世代号（切换连接或任意接口触发 401 时单调递增），驱动受保护的表单草稿与弹窗一并重置 */
    val authSessionGen: Long = 1L,
    val loading: Boolean = false,
    val health: Health? = null,
    val opendState: OpendState? = null,
    /** 后端管理 API 鉴权状态（null=未知，true=通过，false=401 Token 无效） */
    val authOk: Boolean? = null,
    /** 真实账户只读持仓与资金（来自 GET /api/v1/research/context） */
    val researchContext: ResearchContext? = null,
    /** 30 秒节流命中（429）时保留同连接上次数据并给出轻提示 */
    val researchRateLimited: Boolean = false,
    /** 模拟账户持仓信封；null = 尚未加载成功或持仓子系统降级（降级详情见 error） */
    val positions: PositionsEnvelope? = null,
    val rules: List<Rule> = emptyList(),
    /** Phase 2 触发通知出站队列（按需加载，不含 note/price） */
    val triggerEventsLoading: Boolean = false,
    val triggerEventsState: SectionLoadState<TriggerEventsResponse?> = SectionLoadState(null),
    /** M1–M4B 分析任务、执行器熔断及研报通知出站队列 */
    val analysisTasks: List<AnalysisTask> = emptyList(),
    val analysisLoaded: Boolean = false,
    val analysisLoadFailed: Boolean = false,
    val analysisOutboxPending: Int = 0,
    val analysisOutboxSending: Int = 0,
    val analysisOutboxBlocked: Int = 0,
    val executorEnabled: Boolean = false,
    val executorState: AnalysisExecutorState? = null,
    val selectedReport: AnalysisReportView? = null,
    val reportLoading: Boolean = false,
    /** M4B 研究论点、不可变预测、Murphy 评分卡与经验治理分区状态 */
    val auditLoading: Boolean = false,
    val scorecardState: SectionLoadState<ResearchScorecardResponse?> = SectionLoadState(null),
    val thesesState: SectionLoadState<List<ResearchThesis>> = SectionLoadState(emptyList()),
    val forecastsState: SectionLoadState<List<ResearchForecastWithEval>> = SectionLoadState(emptyList()),
    val lessonsState: SectionLoadState<List<ResearchLesson>> = SectionLoadState(emptyList()),
    /** U3：研究审计服务端过滤与查询窗口（避免先截最近 100 条再本地过滤导致长周期结算不可达） */
    val thesisFilter: String = "active",
    val forecastFilter: String = "all",
    val forecastSymbolFilter: String = "all",
    val forecastLimit: Int = DEFAULT_FORECAST_WINDOW,
    val knownForecastSymbols: List<String> = emptyList(),
    val lessonFilter: String = "all",
    /** U4：个股 360° 决策卡专用分区状态（与审计页过滤解耦，保留加载中/失败/缓存时间语义） */
    val holdingResearchCode: String? = null,
    val holdingResearchLoading: Boolean = false,
    val holdingResearchUpdatedAt: String? = null,
    val holdingThesesState: SectionLoadState<List<ResearchThesis>> = SectionLoadState(emptyList()),
    val holdingForecastsState: SectionLoadState<List<ResearchForecastWithEval>> = SectionLoadState(emptyList()),
    /** M5 自选股池信号与五维理由（与主 refresh 解耦，支持独立世代隔离与 401 全量清空） */
    val watchlistLoading: Boolean = false,
    val watchlistState: SectionLoadState<WatchlistResponse?> = SectionLoadState(null),
    /** M5 理由页聚焦标的与规则预填草稿（纳入 401 与连接切换统一清空边界，回应 S2 / UI2） */
    val focusedWhyCode: String? = null,
    val rulePrefillDraft: RulePrefillDraft? = null,
    /** 最近一次请求的错误，null 表示正常 */
    val error: ApiError? = null,
) {
    companion object {
        const val DEFAULT_FORECAST_WINDOW = 200
        const val MAX_FORECAST_WINDOW = 500
    }
}

/**
 * 纯 Kotlin 协程状态协调器（不依赖 Android Framework，供 JVM 单测直接验证
 * U1 任意接口 401 全量失效与鉴权世代隔离、U2 连接世代隔离、U3 服务端过滤顺序保护、U4 持仓卡状态保真及 U6 分区快照保留）。
 */
internal class AppStateController(
    private val scope: CoroutineScope,
    initialUrl: String,
    initialToken: String,
    private val createApi: (String, String) -> BackendApi,
    private val persistConnection: (String, String) -> Pair<String, String>,
) {
    private var api: BackendApi = createApi(initialUrl, initialToken)
    private var connectionGen: Long = 1L
    private var authGen: Long = 1L
    private var reportGen: Long = 0L
    private var auditGen: Long = 0L
    private var thesesGen: Long = 0L
    private var forecastsGen: Long = 0L
    private var lessonsGen: Long = 0L
    private var holdingResearchGen: Long = 0L
    private var triggerGen: Long = 0L
    private var watchlistGen: Long = 0L
    private var refreshJob: Job? = null
    private var reportJob: Job? = null
    private var auditJob: Job? = null
    private var thesesJob: Job? = null
    private var forecastsJob: Job? = null
    private var lessonsJob: Job? = null
    private var holdingResearchJob: Job? = null
    private var triggerJob: Job? = null
    private var watchlistJob: Job? = null

    private val _state = MutableStateFlow(UiState(baseUrl = initialUrl, authToken = initialToken))
    val state: StateFlow<UiState> = _state

    private fun isCurrentSession(expectedConnGen: Long, expectedAuthGen: Long): Boolean =
        expectedConnGen == connectionGen && expectedAuthGen == authGen

    private fun mergeKnownSymbols(
        existing: List<String>,
        holdings: ResearchContext?,
        theses: List<ResearchThesis>,
        forecasts: List<ResearchForecastWithEval>,
    ): List<String> = buildSet {
        addAll(existing)
        holdings?.items.orEmpty().forEach { if (it.code.isNotBlank()) add(it.code) }
        theses.forEach { if (it.code.isNotBlank()) add(it.code) }
        forecasts.forEach { if (it.forecast.code.isNotBlank()) add(it.forecast.code) }
    }.sorted()

    /** 拉取健康状态、持仓、规则与分析任务；任意 401 立即触发统一鉴权失效并中止当前批次，绝不等后续慢接口（U1/U2）。 */
    fun refresh() {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        refreshJob?.cancel()
        refreshJob = scope.launch {
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
                it.copy(loading = true, error = null)
            }
            var firstError: ApiError? = null
            var latestHealth: Health? = null
            fun handleFailureOrAbortOn401(err: Throwable, recordDisplayError: Boolean = true): ApiError? {
                val c = classify(err)
                if (c is ApiError.Unauthorized) {
                    if (isCurrentSession(myConnGen, myAuthGen)) {
                        invalidateAuth(myConnGen, latestHealth = latestHealth)
                    }
                    return null
                }
                if (recordDisplayError) {
                    firstError = firstError ?: c
                }
                return c
            }

            val health = runCatchingExceptCancel { curApi.health() }
                .fold(
                    onSuccess = {
                        latestHealth = it
                        it
                    },
                    onFailure = { err ->
                        handleFailureOrAbortOn401(err) ?: return@launch
                        null
                    },
                )
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch

            // OpenD 未连接时 /opend/state 返回 503，属预期情况，不作为错误展示；但若返回 401 必须立即触发鉴权失效并终止后续请求
            val opend = runCatchingExceptCancel { curApi.opendState() }
                .fold(
                    onSuccess = { it },
                    onFailure = { err ->
                        handleFailureOrAbortOn401(err, recordDisplayError = false) ?: return@launch
                        null
                    },
                )
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch

            val positions = runCatchingExceptCancel {
                val env = curApi.positions()
                env.contractViolation()?.let { reason ->
                    throw IllegalStateException("positions contract violation: $reason")
                }
                env
            }.fold(
                onSuccess = { it },
                onFailure = { err ->
                    handleFailureOrAbortOn401(err) ?: return@launch
                    null
                },
            )
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch

            val rulesRes = runCatchingExceptCancel { curApi.rules() }
            val rules = rulesRes.fold(
                onSuccess = { it },
                onFailure = { err ->
                    handleFailureOrAbortOn401(err) ?: return@launch
                    emptyList()
                },
            )
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch

            val analysisRes = runCatchingExceptCancel { curApi.analysisTasks() }
            val analysisResp = analysisRes.fold(
                onSuccess = { it },
                onFailure = { err ->
                    handleFailureOrAbortOn401(err) ?: return@launch
                    null
                },
            )
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch

            // 真实账户只读研究上下文：仅同连接且 429 时保留已有快照；若返回 401 立即触发全量清空并中止
            var rateLimited = false
            val researchRes = runCatchingExceptCancel { curApi.researchContext() }
            val researchCtx = researchRes.fold(
                onSuccess = { it },
                onFailure = { err ->
                    if (err is retrofit2.HttpException && err.code() == 429) {
                        rateLimited = true
                        _state.value.researchContext
                    } else {
                        handleFailureOrAbortOn401(err) ?: return@launch
                        _state.value.researchContext
                    }
                },
            )

            // 丢弃旧连接或旧鉴权世代的迟到响应（U1/U2）
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch

            val authOk: Boolean? = when {
                rulesRes.isSuccess || analysisRes.isSuccess || researchRes.isSuccess -> true
                else -> _state.value.authOk
            }

            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
                val analysisOk = analysisRes.isSuccess && analysisResp != null
                it.copy(
                    loading = false,
                    health = health,
                    opendState = opend,
                    authOk = authOk,
                    researchContext = researchCtx,
                    researchRateLimited = rateLimited,
                    positions = positions,
                    rules = rules,
                    analysisTasks = when {
                        analysisOk -> analysisResp!!.items.orEmpty()
                        else -> it.analysisTasks // U6：同连接单接口失败保留上次快照，绝不伪造空列表
                    },
                    analysisLoaded = when {
                        analysisOk -> true
                        else -> it.analysisLoaded
                    },
                    analysisLoadFailed = !analysisOk,
                    analysisOutboxPending = when {
                        analysisOk -> analysisResp!!.outboxPending
                        else -> it.analysisOutboxPending
                    },
                    analysisOutboxSending = when {
                        analysisOk -> analysisResp!!.outboxSending
                        else -> it.analysisOutboxSending
                    },
                    analysisOutboxBlocked = when {
                        analysisOk -> analysisResp!!.outboxBlocked
                        else -> it.analysisOutboxBlocked
                    },
                    executorEnabled = when {
                        analysisOk -> analysisResp!!.executorEnabled
                        else -> it.executorEnabled
                    },
                    executorState = when {
                        analysisOk -> analysisResp!!.executorState
                        else -> it.executorState
                    },
                    knownForecastSymbols = mergeKnownSymbols(
                        it.knownForecastSymbols,
                        researchCtx,
                        it.thesesState.value,
                        it.forecastsState.value,
                    ),
                    error = firstError,
                )
            }
        }
    }

    /** 切入计划页或系统状态页时按需加载触发通知队列（不污染主启动 refresh；401 未认证态下禁止自动循环重拉，回应 S3）。 */
    fun ensureTriggerEventsLoaded() {
        val st = _state.value
        if (st.triggerEventsLoading || st.triggerEventsState.loaded || st.authOk == false) {
            return
        }
        refreshTriggerEvents()
    }

    fun refreshTriggerEvents() {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myTriggerGen = ++triggerGen
        val curApi = api
        triggerJob?.cancel()
        triggerJob = scope.launch {
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myTriggerGen != triggerGen) return@update it
                it.copy(triggerEventsLoading = true)
            }
            val res = runCatchingExceptCancel { curApi.triggerEvents() }
            val err = res.exceptionOrNull()?.let { classify(it) }
            if (err is ApiError.Unauthorized) {
                if (isCurrentSession(myConnGen, myAuthGen)) {
                    invalidateAuth(myConnGen)
                }
                return@launch
            }
            if (!isCurrentSession(myConnGen, myAuthGen) || myTriggerGen != triggerGen) return@launch
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myTriggerGen != triggerGen) return@update it
                val nextAuthOk: Boolean? = if (res.isSuccess) true else it.authOk
                it.copy(
                    triggerEventsLoading = false,
                    authOk = nextAuthOk,
                    triggerEventsState = mergeSectionState(nextAuthOk, res, null, it.triggerEventsState) { r -> r },
                    error = err ?: it.error,
                )
            }
        }
    }

    /** 首次切入校准面板时按需触发拉取（401 未认证态下禁止随 authSessionGen 变化自动死循环重拉，回应 S3）。 */
    fun ensureAuditLoaded() {
        val st = _state.value
        val anyLoaded = st.scorecardState.loaded || st.thesesState.loaded ||
            st.forecastsState.loaded || st.lessonsState.loaded
        if (st.auditLoading || anyLoaded || st.authOk == false) {
            return
        }
        refreshAudit()
    }

    /**
     * 拉取 M4B Murphy 评分卡、研究论点、不可变预测及复盘经验：
     * - 校验 connectionGen、authGen 与子分区世代，杜绝跨连接、401 后或乱序响应回填（U1/U2/U3/U4）；
     * - 任一接口返回 401 独立于首个错误触发全量私有状态失效（U1）；
     * - 按当前选定的服务端过滤条件与窗口大小查询后端（U3）；
     * - 四个分区各自独立维护 SectionLoadState，非 401 单接口报错保留上次快照（U6）。
     */
    fun refreshAudit() {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myAuditGen = ++auditGen
        val myThesesGen = ++thesesGen
        val myForecastsGen = ++forecastsGen
        val myLessonsGen = ++lessonsGen
        val curApi = api
        val snapshot = _state.value
        val thesisStatusParam = snapshot.thesisFilter.takeIf { it != "all" }
        val fcStatusParam = snapshot.forecastFilter.takeIf { it != "all" }
        val fcCodeParam = snapshot.forecastSymbolFilter.takeIf { it != "all" }
        val fcLimit = snapshot.forecastLimit
        val lessonStatusParam = snapshot.lessonFilter.takeIf { it != "all" }

        auditJob?.cancel()
        thesesJob?.cancel()
        forecastsJob?.cancel()
        lessonsJob?.cancel()
        auditJob = scope.launch {
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myAuditGen != auditGen) return@update it
                it.copy(auditLoading = true)
            }
            var firstError: ApiError? = null
            fun handleFailureOrAbortOn401(err: Throwable): Boolean {
                val c = classify(err)
                if (c is ApiError.Unauthorized) {
                    if (isCurrentSession(myConnGen, myAuthGen)) {
                        invalidateAuth(myConnGen)
                    }
                    return true
                }
                firstError = firstError ?: c
                return false
            }

            val scRes = runCatchingExceptCancel { curApi.researchScorecard() }
            if (scRes.exceptionOrNull()?.let { handleFailureOrAbortOn401(it) } == true) return@launch
            if (!isCurrentSession(myConnGen, myAuthGen) || myAuditGen != auditGen) return@launch

            val thRes = runCatchingExceptCancel { curApi.researchTheses(status = thesisStatusParam, limit = 100) }
            if (thRes.exceptionOrNull()?.let { handleFailureOrAbortOn401(it) } == true) return@launch
            if (!isCurrentSession(myConnGen, myAuthGen) || myAuditGen != auditGen) return@launch

            val fcRes = runCatchingExceptCancel {
                curApi.researchForecasts(status = fcStatusParam, code = fcCodeParam, limit = fcLimit)
            }
            if (fcRes.exceptionOrNull()?.let { handleFailureOrAbortOn401(it) } == true) return@launch
            if (!isCurrentSession(myConnGen, myAuthGen) || myAuditGen != auditGen) return@launch

            val lsRes = runCatchingExceptCancel { curApi.researchLessons(governanceStatus = lessonStatusParam, limit = 100) }
            if (lsRes.exceptionOrNull()?.let { handleFailureOrAbortOn401(it) } == true) return@launch

            if (!isCurrentSession(myConnGen, myAuthGen) || myAuditGen != auditGen) return@launch

            val anySuccess = scRes.isSuccess || thRes.isSuccess || fcRes.isSuccess || lsRes.isSuccess
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myAuditGen != auditGen) return@update it
                val nextAuthOk: Boolean? = if (anySuccess) true else it.authOk
                val nextTheses = if (myThesesGen == thesesGen) {
                    mergeSectionState(nextAuthOk, thRes, emptyList(), it.thesesState) { r -> r.items.orEmpty() }
                } else {
                    it.thesesState
                }
                val nextForecasts = if (myForecastsGen == forecastsGen) {
                    mergeSectionState(nextAuthOk, fcRes, emptyList(), it.forecastsState) { r -> r.items.orEmpty() }
                } else {
                    it.forecastsState
                }
                val nextLessons = if (myLessonsGen == lessonsGen) {
                    mergeSectionState(nextAuthOk, lsRes, emptyList(), it.lessonsState) { r -> r.items.orEmpty() }
                } else {
                    it.lessonsState
                }
                it.copy(
                    auditLoading = false,
                    authOk = nextAuthOk,
                    scorecardState = mergeSectionState(nextAuthOk, scRes, null, it.scorecardState) { r -> r },
                    thesesState = nextTheses,
                    forecastsState = nextForecasts,
                    lessonsState = nextLessons,
                    knownForecastSymbols = mergeKnownSymbols(
                        it.knownForecastSymbols,
                        it.researchContext,
                        nextTheses.value,
                        nextForecasts.value,
                    ),
                    error = firstError ?: it.error,
                )
            }
        }
    }

    /** U3：论点状态切换直接驱动服务端过滤查询，取消在途旧查询并保护响应顺序。 */
    fun setThesisFilter(status: String) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myGen = ++thesesGen
        val curApi = api
        val statusParam = status.takeIf { it != "all" }
        thesesJob?.cancel()
        _state.update {
            if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
            it.copy(thesisFilter = status, auditLoading = true)
        }
        thesesJob = scope.launch {
            val res = runCatchingExceptCancel { curApi.researchTheses(status = statusParam, limit = 100) }
            val err = res.exceptionOrNull()?.let { classify(it) }
            if (err is ApiError.Unauthorized) {
                if (isCurrentSession(myConnGen, myAuthGen)) {
                    invalidateAuth(myConnGen)
                }
                return@launch
            }
            if (!isCurrentSession(myConnGen, myAuthGen) || myGen != thesesGen) return@launch
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myGen != thesesGen) return@update it
                val nextAuthOk = if (res.isSuccess) true else it.authOk
                val nextTheses = mergeSectionState(nextAuthOk, res, emptyList(), it.thesesState) { r -> r.items.orEmpty() }
                it.copy(
                    auditLoading = false,
                    authOk = nextAuthOk,
                    thesesState = nextTheses,
                    knownForecastSymbols = mergeKnownSymbols(
                        it.knownForecastSymbols,
                        it.researchContext,
                        nextTheses.value,
                        it.forecastsState.value,
                    ),
                    error = err ?: it.error,
                )
            }
        }
    }

    /** U3：预测状态/个股筛选与查询窗口变化直接传后端（WHERE ... ORDER BY created_at DESC LIMIT N），防止本地先截 100 条掩盖长期结算记录。 */
    fun setForecastFilter(
        status: String = _state.value.forecastFilter,
        symbol: String = _state.value.forecastSymbolFilter,
        limit: Int = UiState.DEFAULT_FORECAST_WINDOW,
    ) {
        val boundedLimit = limit.coerceIn(20, UiState.MAX_FORECAST_WINDOW)
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myGen = ++forecastsGen
        val curApi = api
        val statusParam = status.takeIf { it != "all" }
        val codeParam = symbol.takeIf { it != "all" }
        forecastsJob?.cancel()
        _state.update {
            if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
            it.copy(
                forecastFilter = status,
                forecastSymbolFilter = symbol,
                forecastLimit = boundedLimit,
                auditLoading = true,
            )
        }
        forecastsJob = scope.launch {
            val res = runCatchingExceptCancel {
                curApi.researchForecasts(status = statusParam, code = codeParam, limit = boundedLimit)
            }
            val err = res.exceptionOrNull()?.let { classify(it) }
            if (err is ApiError.Unauthorized) {
                if (isCurrentSession(myConnGen, myAuthGen)) {
                    invalidateAuth(myConnGen)
                }
                return@launch
            }
            if (!isCurrentSession(myConnGen, myAuthGen) || myGen != forecastsGen) return@launch
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myGen != forecastsGen) return@update it
                val nextAuthOk = if (res.isSuccess) true else it.authOk
                val nextForecasts = mergeSectionState(nextAuthOk, res, emptyList(), it.forecastsState) { r -> r.items.orEmpty() }
                it.copy(
                    auditLoading = false,
                    authOk = nextAuthOk,
                    forecastsState = nextForecasts,
                    knownForecastSymbols = mergeKnownSymbols(
                        it.knownForecastSymbols,
                        it.researchContext,
                        it.thesesState.value,
                        nextForecasts.value,
                    ),
                    error = err ?: it.error,
                )
            }
        }
    }

    fun expandForecastWindow() {
        val st = _state.value
        setForecastFilter(
            status = st.forecastFilter,
            symbol = st.forecastSymbolFilter,
            limit = UiState.MAX_FORECAST_WINDOW,
        )
    }

    /** U3：经验治理状态切换直接查询后端。 */
    fun setLessonFilter(governanceStatus: String) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myGen = ++lessonsGen
        val curApi = api
        val statusParam = governanceStatus.takeIf { it != "all" }
        lessonsJob?.cancel()
        _state.update {
            if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
            it.copy(lessonFilter = governanceStatus, auditLoading = true)
        }
        lessonsJob = scope.launch {
            val res = runCatchingExceptCancel { curApi.researchLessons(governanceStatus = statusParam, limit = 100) }
            val err = res.exceptionOrNull()?.let { classify(it) }
            if (err is ApiError.Unauthorized) {
                if (isCurrentSession(myConnGen, myAuthGen)) {
                    invalidateAuth(myConnGen)
                }
                return@launch
            }
            if (!isCurrentSession(myConnGen, myAuthGen) || myGen != lessonsGen) return@launch
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myGen != lessonsGen) return@update it
                val nextAuthOk = if (res.isSuccess) true else it.authOk
                it.copy(
                    auditLoading = false,
                    authOk = nextAuthOk,
                    lessonsState = mergeSectionState(nextAuthOk, res, emptyList(), it.lessonsState) { r -> r.items.orEmpty() },
                    error = err ?: it.error,
                )
            }
        }
    }

    /** U4：为个股 360° 决策卡按标的拉取生效论点与预测，完整保留加载中、首次失败、成功为空、缓存刷新失败状态。 */
    fun loadHoldingResearch(code: String) {
        val normalized = code.trim().uppercase()
        if (normalized.isEmpty()) return
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myGen = ++holdingResearchGen
        val curApi = api
        holdingResearchJob?.cancel()
        _state.update {
            if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
            val sameSymbol = it.holdingResearchCode == normalized
            it.copy(
                holdingResearchCode = normalized,
                holdingResearchLoading = true,
                holdingResearchUpdatedAt = if (sameSymbol) it.holdingResearchUpdatedAt else null,
                holdingThesesState = if (sameSymbol) it.holdingThesesState else SectionLoadState(emptyList()),
                holdingForecastsState = if (sameSymbol) it.holdingForecastsState else SectionLoadState(emptyList()),
            )
        }
        holdingResearchJob = scope.launch {
            var firstError: ApiError? = null
            fun handleFailureOrAbortOn401(err: Throwable): Boolean {
                val c = classify(err)
                if (c is ApiError.Unauthorized) {
                    if (isCurrentSession(myConnGen, myAuthGen)) {
                        invalidateAuth(myConnGen)
                    }
                    return true
                }
                firstError = firstError ?: c
                return false
            }

            val thRes = runCatchingExceptCancel { curApi.researchTheses(status = "active", limit = 100) }
            if (thRes.exceptionOrNull()?.let { handleFailureOrAbortOn401(it) } == true) return@launch
            if (!isCurrentSession(myConnGen, myAuthGen) || myGen != holdingResearchGen) return@launch

            val fcRes = runCatchingExceptCancel { curApi.researchForecasts(status = null, code = normalized, limit = 50) }
            if (fcRes.exceptionOrNull()?.let { handleFailureOrAbortOn401(it) } == true) return@launch

            if (!isCurrentSession(myConnGen, myAuthGen) || myGen != holdingResearchGen) return@launch

            val bothOk = thRes.isSuccess && fcRes.isSuccess
            val anyOk = thRes.isSuccess || fcRes.isSuccess
            val nowIso = java.time.Instant.now().toString()
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myGen != holdingResearchGen) return@update it
                val nextAuthOk = if (anyOk) true else it.authOk
                it.copy(
                    holdingResearchLoading = false,
                    authOk = nextAuthOk,
                    holdingResearchUpdatedAt = if (bothOk) nowIso else it.holdingResearchUpdatedAt,
                    holdingThesesState = mergeSectionState(nextAuthOk, thRes, emptyList(), it.holdingThesesState) { r ->
                        r.items.orEmpty().filter { t -> t.code == normalized && t.status == "active" }
                    },
                    holdingForecastsState = mergeSectionState(nextAuthOk, fcRes, emptyList(), it.holdingForecastsState) { r ->
                        r.items.orEmpty().filter { row -> row.forecast.code == normalized }
                    },
                    error = firstError ?: it.error,
                )
            }
        }
    }

    /** 按需拉取单条已完成任务的报告正文：取消旧请求并校验连接+鉴权+报告世代，防止 401 清空后迟到写回（U1/U4）。 */
    fun openReport(taskId: String, onError: (ApiError) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val myReportGen = ++reportGen
        val curApi = api
        reportJob?.cancel()
        _state.update {
            if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
            it.copy(reportLoading = true)
        }
        reportJob = scope.launch {
            runCatchingExceptCancel { curApi.analysisReport(taskId) }.fold(
                onSuccess = { view ->
                    if (!isCurrentSession(myConnGen, myAuthGen) || myReportGen != reportGen) return@launch
                    _state.update {
                        if (!isCurrentSession(myConnGen, myAuthGen) || myReportGen != reportGen) return@update it
                        it.copy(reportLoading = false, selectedReport = view)
                    }
                },
                onFailure = { err ->
                    val classified = classify(err)
                    if (classified is ApiError.Unauthorized) {
                        if (isCurrentSession(myConnGen, myAuthGen)) {
                            invalidateAuth(myConnGen)
                            onError(classified)
                        }
                        return@launch
                    }
                    if (!isCurrentSession(myConnGen, myAuthGen) || myReportGen != reportGen) return@launch
                    _state.update {
                        if (!isCurrentSession(myConnGen, myAuthGen) || myReportGen != reportGen) return@update it
                        it.copy(reportLoading = false)
                    }
                    onError(classified)
                },
            )
        }
    }

    /** 关闭报告并使所有未决加载失效（U4）。 */
    fun closeReport() {
        reportGen++
        reportJob?.cancel()
        reportJob = null
        _state.update { it.copy(selectedReport = null, reportLoading = false) }
    }

    fun addRule(code: String, direction: String, price: String, note: String, onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            val result = runCatchingExceptCancel {
                curApi.addRule(Rule(code = code.trim().uppercase(), direction = direction, price = price.trim(), note = note))
            }
            if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
            result.fold(
                onSuccess = {
                    refresh()
                    onDone(null)
                },
                onFailure = {
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun requeueTriggerEvent(eventId: String, onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.requeueTriggerEvent(eventId)
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refreshTriggerEvents()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun triggerBaseline(onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.requestAnalysis(AnalysisRequestBody(kind = "daily_baseline", deadlineMinutes = 60))
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun triggerDailyReport(code: String, deadlineMinutes: Int = 30, onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.requestAnalysis(
                    AnalysisRequestBody(
                        kind = "daily_report",
                        code = code.trim().uppercase(),
                        deadlineMinutes = deadlineMinutes.coerceIn(2, 1440),
                    ),
                )
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun triggerClosingEval(onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.requestAnalysis(AnalysisRequestBody(kind = "closing_eval", deadlineMinutes = 60))
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    refreshAudit()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun resumeExecutor(onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.resumeExecutor(AnalysisResumeBody(reason = "android_app_resume"))
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun rollbackM4B(reason: String, onDone: (AnalysisRollbackM4BResponse?, ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.rollbackM4B(AnalysisRollbackM4BBody(reason = reason.trim().ifBlank { "android_admin_rollback_prep" }))
            }.fold(
                onSuccess = { resp ->
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    refreshAudit()
                    onDone(resp, null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(null, classified)
                },
            )
        }
    }

    /** M5：触发 v3 daily_baseline（自选股池 6 态信号 + 五维理由 + 全量 US 不可变预测）。 */
    fun triggerBaselineV3(onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.requestAnalysis(
                    AnalysisRequestBody(
                        kind = "daily_baseline",
                        schemaVersion = 3,
                        deadlineMinutes = 60,
                    ),
                )
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    refreshWatchlist()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    /** M5 → M4B 协调回退预备：终止未完成 v3 任务、清空租约、将默认 baseline 退回 v2，保留历史数据。 */
    fun rollbackM5(reason: String, onDone: (AnalysisRollbackM5Response?, ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.rollbackM5(AnalysisRollbackM5Body(reason = reason.trim().ifBlank { "android_admin_rollback_m5_prep" }))
            }.fold(
                onSuccess = { resp ->
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refresh()
                    refreshWatchlist()
                    refreshAudit()
                    onDone(resp, null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(null, classified)
                },
            )
        }
    }

    fun ensureWatchlistLoaded() {
        val cur = _state.value
        if (cur.watchlistLoading || cur.watchlistState.loaded || cur.authOk == false) return
        refreshWatchlist()
    }

    fun setFocusedWhyCode(code: String?) {
        _state.update {
            if (it.authOk == false) it.copy(focusedWhyCode = null)
            else it.copy(focusedWhyCode = code?.trim()?.takeIf { s -> s.isNotEmpty() })
        }
    }

    fun setRulePrefillDraft(draft: RulePrefillDraft?) {
        _state.update {
            if (it.authOk == false) it.copy(rulePrefillDraft = null)
            else it.copy(rulePrefillDraft = draft)
        }
    }

    fun consumeRulePrefillDraft() {
        _state.update { it.copy(rulePrefillDraft = null) }
    }

    fun refreshWatchlist() {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        val myWatchlistGen = ++watchlistGen
        watchlistJob?.cancel()
        watchlistJob = scope.launch {
            _state.update {
                if (!isCurrentSession(myConnGen, myAuthGen) || myWatchlistGen != watchlistGen) return@update it
                it.copy(watchlistLoading = true)
            }
            val res = runCatchingExceptCancel { curApi.watchlist() }
            if (!isCurrentSession(myConnGen, myAuthGen) || myWatchlistGen != watchlistGen) return@launch
            res.exceptionOrNull()?.let { err ->
                val classified = classify(err)
                if (classified is ApiError.Unauthorized) {
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    return@launch
                }
            }
            _state.update { prev ->
                if (!isCurrentSession(myConnGen, myAuthGen) || myWatchlistGen != watchlistGen) return@update prev
                val nextAuth = if (res.isSuccess) true else prev.authOk
                prev.copy(
                    authOk = nextAuth,
                    watchlistLoading = false,
                    watchlistState = mergeSectionState(nextAuth, res, null, prev.watchlistState) { it },
                )
            }
        }
    }

    fun syncWatchlist(onDone: (WatchlistSyncResponse?, ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.syncWatchlist()
            }.fold(
                onSuccess = { resp ->
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refreshWatchlist()
                    onDone(resp, null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(null, classified)
                },
            )
        }
    }

    fun upsertWatchlistItem(
        code: String,
        name: String,
        instrumentSubtype: String = "equity",
        pinned: Boolean = false,
        onDone: (WatchlistUpsertItemResponse?, ApiError?) -> Unit,
    ) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.upsertWatchlistItem(
                    WatchlistUpsertItemBody(
                        code = code.trim().uppercase(),
                        name = name.trim(),
                        instrumentSubtype = instrumentSubtype.trim().ifBlank { "equity" },
                        pinned = pinned,
                    ),
                )
            }.fold(
                onSuccess = { resp ->
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refreshWatchlist()
                    onDone(resp, null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(null, classified)
                },
            )
        }
    }

    fun deleteWatchlistItem(code: String, onDone: (WatchlistDeleteItemResponse?, ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.deleteWatchlistItem(code.trim().uppercase())
            }.fold(
                onSuccess = { resp ->
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refreshWatchlist()
                    onDone(resp, null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(null, classified)
                },
            )
        }
    }

    fun settleDueForecasts(onDone: (SettlementRunSummary?, ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.settleEvaluations()
            }.fold(
                onSuccess = { resp ->
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    _state.update {
                        if (!isCurrentSession(myConnGen, myAuthGen)) return@update it
                        val spec = resp.scorecards?.firstOrNull()?.settlementSpecVersion
                            ?: it.scorecardState.value?.settlementSpecVersion.orEmpty()
                        it.copy(
                            scorecardState = SectionLoadState(
                                value = ResearchScorecardResponse(
                                    settlementSpecVersion = spec,
                                    cohorts = resp.scorecards.orEmpty(),
                                ),
                                loaded = true,
                                loadFailed = false,
                            ),
                        )
                    }
                    refreshAudit()
                    onDone(resp.settlementSummary, null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(null, classified)
                },
            )
        }
    }

    fun invalidateThesis(
        thesisId: String,
        reason: String,
        recovery: RecoveryThesisInput? = null,
        onDone: (ApiError?) -> Unit,
    ) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.invalidateThesis(
                    thesisId,
                    InvalidateThesisBody(reason = reason.trim(), recoveryThesis = recovery),
                )
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refreshAudit()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    fun approveLesson(lessonId: String, note: String, onDone: (ApiError?) -> Unit) {
        val myConnGen = connectionGen
        val myAuthGen = authGen
        val curApi = api
        scope.launch {
            runCatchingExceptCancel {
                curApi.approveLesson(lessonId, ApproveLessonBody(note = note.trim()))
            }.fold(
                onSuccess = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    refreshAudit()
                    onDone(null)
                },
                onFailure = {
                    if (!isCurrentSession(myConnGen, myAuthGen)) return@launch
                    val classified = classify(it)
                    clearPrivateStateIfUnauthorized(myConnGen, classified)
                    onDone(classified)
                },
            )
        }
    }

    private fun clearPrivateStateIfUnauthorized(expectedConnGen: Long, err: ApiError) {
        if (err !is ApiError.Unauthorized) return
        invalidateAuth(expectedConnGen)
    }

    /**
     * U1：统一 401 鉴权失效边界——推进 authGen 及全部子世代、取消所有在途请求、
     * 立即清空全应用私有缓存，阻止此前挂起的慢请求在 401 后重新写回私有数据。
     */
    private fun invalidateAuth(expectedConnGen: Long, latestHealth: Health? = null) {
        if (expectedConnGen != connectionGen) return
        authGen++
        reportGen++
        auditGen++
        thesesGen++
        forecastsGen++
        lessonsGen++
        holdingResearchGen++
        triggerGen++
        watchlistGen++
        refreshJob?.cancel()
        refreshJob = null
        reportJob?.cancel()
        reportJob = null
        auditJob?.cancel()
        auditJob = null
        thesesJob?.cancel()
        thesesJob = null
        forecastsJob?.cancel()
        forecastsJob = null
        lessonsJob?.cancel()
        lessonsJob = null
        holdingResearchJob?.cancel()
        holdingResearchJob = null
        triggerJob?.cancel()
        triggerJob = null
        watchlistJob?.cancel()
        watchlistJob = null

        _state.update {
            if (expectedConnGen != connectionGen) return@update it
            it.copy(
                authSessionGen = authGen,
                loading = false,
                health = latestHealth ?: it.health,
                opendState = null,
                authOk = false,
                researchContext = null,
                researchRateLimited = false,
                positions = null,
                rules = emptyList(),
                triggerEventsLoading = false,
                triggerEventsState = SectionLoadState(null, loaded = false, loadFailed = true),
                analysisTasks = emptyList(),
                analysisLoaded = false,
                analysisLoadFailed = true,
                analysisOutboxPending = 0,
                analysisOutboxSending = 0,
                analysisOutboxBlocked = 0,
                executorEnabled = false,
                executorState = null,
                selectedReport = null,
                reportLoading = false,
                auditLoading = false,
                scorecardState = SectionLoadState(null, loaded = false, loadFailed = true),
                thesesState = SectionLoadState(emptyList(), loaded = false, loadFailed = true),
                forecastsState = SectionLoadState(emptyList(), loaded = false, loadFailed = true),
                lessonsState = SectionLoadState(emptyList(), loaded = false, loadFailed = true),
                knownForecastSymbols = emptyList(),
                holdingResearchCode = null,
                holdingResearchLoading = false,
                holdingResearchUpdatedAt = null,
                holdingThesesState = SectionLoadState(emptyList(), loaded = false, loadFailed = true),
                holdingForecastsState = SectionLoadState(emptyList(), loaded = false, loadFailed = true),
                watchlistLoading = false,
                watchlistState = SectionLoadState(null, loaded = false, loadFailed = true),
                focusedWhyCode = null,
                rulePrefillDraft = null,
                error = ApiError.Unauthorized,
            )
        }
    }

    /**
     * 保存新后端地址与 Token（U1/U2）：
     * 递增连接世代与鉴权世代、取消所有在途旧请求、清空全部上一连接的私有状态，
     * 再以新客户端刷新，杜绝 A 连接的资产残留在失败的 B 连接视图中。
     */
    fun saveConnection(url: String, token: String) {
        val (savedUrl, savedToken) = persistConnection(url, token)
        connectionGen++
        authGen++
        reportGen++
        auditGen++
        thesesGen++
        forecastsGen++
        lessonsGen++
        holdingResearchGen++
        triggerGen++
        watchlistGen++
        refreshJob?.cancel()
        refreshJob = null
        reportJob?.cancel()
        reportJob = null
        auditJob?.cancel()
        auditJob = null
        thesesJob?.cancel()
        thesesJob = null
        forecastsJob?.cancel()
        forecastsJob = null
        lessonsJob?.cancel()
        lessonsJob = null
        holdingResearchJob?.cancel()
        holdingResearchJob = null
        triggerJob?.cancel()
        triggerJob = null
        watchlistJob?.cancel()
        watchlistJob = null
        api = createApi(savedUrl, savedToken)
        _state.value = UiState(
            baseUrl = savedUrl,
            authToken = savedToken,
            authSessionGen = authGen,
        )
        refresh()
    }

    private inline fun <T> runCatchingExceptCancel(block: () -> T): Result<T> = try {
        Result.success(block())
    } catch (ce: CancellationException) {
        throw ce
    } catch (t: Throwable) {
        Result.failure(t)
    }

    private fun classify(t: Throwable): ApiError = when {
        t is java.net.ConnectException -> ApiError.ConnectFailed
        t is java.net.SocketTimeoutException -> ApiError.Timeout
        t is retrofit2.HttpException && t.code() == 401 -> ApiError.Unauthorized
        t is retrofit2.HttpException && t.code() == 429 -> parseActionError(t, fallbackCode = "rate_limited")
        t is retrofit2.HttpException && t.code() == 503 -> parseDegraded(t)
        t is retrofit2.HttpException && t.code() in setOf(400, 404, 409, 413, 422) -> parseActionError(t, fallbackCode = "")
        else -> ApiError.Other(t.message ?: t.javaClass.simpleName)
    }

    private fun parseActionError(t: retrofit2.HttpException, fallbackCode: String): ApiError {
        val body = runCatching { t.response()?.errorBody()?.string() }.getOrNull().orEmpty()
        val env = runCatching {
            ApiFactory.json.decodeFromString<ApiErrorEnvelope>(body)
        }.getOrNull()
        val code = env?.errorCode.orEmpty().ifBlank { fallbackCode }
        val msg = env?.error.orEmpty()
        return if (code.isNotEmpty() || msg.isNotEmpty()) {
            ApiError.ActionCode(t.code(), code, msg)
        } else {
            ApiError.Other(t.message ?: "HTTP ${t.code()}")
        }
    }

    private fun parseDegraded(t: retrofit2.HttpException): ApiError {
        val body = runCatching { t.response()?.errorBody()?.string() }.getOrNull().orEmpty()
        val state = runCatching {
            ApiFactory.json.decodeFromString<DegradedState>(body)
        }.getOrNull()
        if (state != null && state.errorCode in setOf(
                "account_selection_required",
                "account_identity_unavailable",
                "no_position_data",
            )
        ) {
            return ApiError.Degraded(state)
        }
        val env = runCatching {
            ApiFactory.json.decodeFromString<ApiErrorEnvelope>(body)
        }.getOrNull()
        return if (env != null && (env.errorCode.isNotEmpty() || env.error.isNotEmpty())) {
            ApiError.ActionCode(503, env.errorCode, env.error)
        } else {
            ApiError.Other("HTTP 503")
        }
    }
}

class AppViewModel(app: Application) : AndroidViewModel(app) {
    private val settings = Settings(app)
    private val controller = AppStateController(
        scope = viewModelScope,
        initialUrl = settings.baseUrl,
        initialToken = settings.authToken,
        createApi = { url, tok -> ApiFactory.create(url, tok) },
        persistConnection = { url, tok ->
            settings.baseUrl = url
            settings.authToken = tok
            settings.baseUrl to settings.authToken
        },
    )

    val state: StateFlow<UiState> = controller.state

    init {
        refresh()
    }

    fun refresh() = controller.refresh()
    fun ensureTriggerEventsLoaded() = controller.ensureTriggerEventsLoaded()
    fun refreshTriggerEvents() = controller.refreshTriggerEvents()
    fun ensureAuditLoaded() = controller.ensureAuditLoaded()
    fun refreshAudit() = controller.refreshAudit()
    fun setThesisFilter(status: String) = controller.setThesisFilter(status)
    fun setForecastFilter(
        status: String = state.value.forecastFilter,
        symbol: String = state.value.forecastSymbolFilter,
        limit: Int = UiState.DEFAULT_FORECAST_WINDOW,
    ) = controller.setForecastFilter(status, symbol, limit)
    fun expandForecastWindow() = controller.expandForecastWindow()
    fun setLessonFilter(governanceStatus: String) = controller.setLessonFilter(governanceStatus)
    fun loadHoldingResearch(code: String) = controller.loadHoldingResearch(code)
    fun openReport(taskId: String, onError: (ApiError) -> Unit) = controller.openReport(taskId, onError)
    fun closeReport() = controller.closeReport()
    fun addRule(code: String, direction: String, price: String, note: String, onDone: (ApiError?) -> Unit) =
        controller.addRule(code, direction, price, note, onDone)
    fun requeueTriggerEvent(eventId: String, onDone: (ApiError?) -> Unit) =
        controller.requeueTriggerEvent(eventId, onDone)
    fun triggerBaseline(onDone: (ApiError?) -> Unit) = controller.triggerBaseline(onDone)
    fun triggerBaselineV3(onDone: (ApiError?) -> Unit) = controller.triggerBaselineV3(onDone)
    fun triggerDailyReport(code: String, deadlineMinutes: Int = 30, onDone: (ApiError?) -> Unit) =
        controller.triggerDailyReport(code, deadlineMinutes, onDone)
    fun triggerClosingEval(onDone: (ApiError?) -> Unit) = controller.triggerClosingEval(onDone)
    fun resumeExecutor(onDone: (ApiError?) -> Unit) = controller.resumeExecutor(onDone)
    fun rollbackM4B(reason: String, onDone: (AnalysisRollbackM4BResponse?, ApiError?) -> Unit) =
        controller.rollbackM4B(reason, onDone)
    fun rollbackM5(reason: String, onDone: (AnalysisRollbackM5Response?, ApiError?) -> Unit) =
        controller.rollbackM5(reason, onDone)
    fun ensureWatchlistLoaded() = controller.ensureWatchlistLoaded()
    fun refreshWatchlist() = controller.refreshWatchlist()
    fun setFocusedWhyCode(code: String?) = controller.setFocusedWhyCode(code)
    fun setRulePrefillDraft(draft: RulePrefillDraft?) = controller.setRulePrefillDraft(draft)
    fun consumeRulePrefillDraft() = controller.consumeRulePrefillDraft()
    fun syncWatchlist(onDone: (WatchlistSyncResponse?, ApiError?) -> Unit) =
        controller.syncWatchlist(onDone)
    fun upsertWatchlistItem(
        code: String,
        name: String,
        instrumentSubtype: String = "equity",
        pinned: Boolean = false,
        onDone: (WatchlistUpsertItemResponse?, ApiError?) -> Unit,
    ) = controller.upsertWatchlistItem(code, name, instrumentSubtype, pinned, onDone)
    fun deleteWatchlistItem(code: String, onDone: (WatchlistDeleteItemResponse?, ApiError?) -> Unit) =
        controller.deleteWatchlistItem(code, onDone)
    fun settleDueForecasts(onDone: (SettlementRunSummary?, ApiError?) -> Unit) = controller.settleDueForecasts(onDone)
    fun invalidateThesis(
        thesisId: String,
        reason: String,
        recovery: RecoveryThesisInput? = null,
        onDone: (ApiError?) -> Unit,
    ) = controller.invalidateThesis(thesisId, reason, recovery, onDone)
    fun approveLesson(lessonId: String, note: String, onDone: (ApiError?) -> Unit) =
        controller.approveLesson(lessonId, note, onDone)
    fun saveConnection(url: String, token: String) = controller.saveConnection(url, token)
}
