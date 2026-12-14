package com.stockmanager.app

import android.os.Bundle
import androidx.activity.compose.setContent
import androidx.appcompat.app.AppCompatActivity
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.viewmodel.compose.viewModel
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AppViewModel
import com.stockmanager.app.ui.localizeApiError
import com.stockmanager.app.ui.navigation.HubFeatureRegistry
import com.stockmanager.app.ui.navigation.HubModuleId
import com.stockmanager.app.ui.navigation.PrimaryTab
import com.stockmanager.app.ui.screens.HubScreen
import com.stockmanager.app.ui.screens.PositionsScreen
import com.stockmanager.app.ui.screens.RationaleScreen
import com.stockmanager.app.ui.screens.ReportsScreen
import com.stockmanager.app.ui.screens.ResearchAuditScreen
import com.stockmanager.app.ui.screens.RulesScreen
import com.stockmanager.app.ui.screens.SignalsScreen
import com.stockmanager.app.ui.theme.StockManagerTheme

// AppCompatActivity（而非 ComponentActivity）：per-app 语言切换 API 的要求
class MainActivity : AppCompatActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContent {
            StockManagerTheme {
                AppRoot()
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun AppRoot(vm: AppViewModel = viewModel()) {
    val state by vm.state.collectAsState()
    var selectedTab by remember { mutableStateOf(PrimaryTab.SIGNALS) }
    var activeHubModule by remember { mutableStateOf<HubModuleId?>(null) }
    // S2 / UI2：将 authSessionGen 纳入会话键——同连接发生 401 或切换连接时一并清空私有表单草稿与弹窗
    val connectionKey = "${state.baseUrl}|${state.authToken}|${state.authSessionGen}"

    // 按需加载二级领域数据，不污染启动首屏主刷新路径
    LaunchedEffect(selectedTab, activeHubModule, connectionKey) {
        when (selectedTab) {
            PrimaryTab.SIGNALS, PrimaryTab.WHY -> vm.ensureWatchlistLoaded()
            PrimaryTab.PLANS -> vm.ensureTriggerEventsLoaded()
            PrimaryTab.HUB -> {
                when (activeHubModule) {
                    HubModuleId.WATCHLIST_MANAGE -> vm.ensureWatchlistLoaded()
                    HubModuleId.AUDIT -> vm.ensureAuditLoaded()
                    HubModuleId.SYSTEM_MARKET -> vm.ensureTriggerEventsLoaded()
                    else -> Unit
                }
            }
            else -> Unit
        }
    }

    val topTitleRes = if (selectedTab == PrimaryTab.HUB && activeHubModule != null) {
        HubFeatureRegistry.all.firstOrNull { it.id == activeHubModule }?.titleRes ?: selectedTab.titleRes
    } else {
        selectedTab.titleRes
    }

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text(stringResource(topTitleRes)) },
                navigationIcon = {
                    if (selectedTab == PrimaryTab.HUB && activeHubModule != null) {
                        IconButton(onClick = { activeHubModule = null }) {
                            Icon(
                                imageVector = Icons.AutoMirrored.Filled.ArrowBack,
                                contentDescription = stringResource(R.string.btn_back),
                            )
                        }
                    }
                },
                actions = {
                    val inConnPage = selectedTab == PrimaryTab.HUB &&
                        activeHubModule == HubModuleId.CONNECTION_LOCALE
                    if (!inConnPage) {
                        IconButton(
                            onClick = {
                                selectedTab = PrimaryTab.HUB
                                activeHubModule = HubModuleId.CONNECTION_LOCALE
                            },
                        ) {
                            Icon(
                                imageVector = Icons.Filled.Settings,
                                contentDescription = stringResource(R.string.hub_mod_conn_title),
                            )
                        }
                    }
                },
            )
        },
        bottomBar = {
            NavigationBar {
                PrimaryTab.entries.forEach { tab ->
                    val title = stringResource(tab.titleRes)
                    NavigationBarItem(
                        selected = selectedTab == tab,
                        onClick = {
                            if (selectedTab == tab && tab == PrimaryTab.HUB) {
                                activeHubModule = null
                            }
                            selectedTab = tab
                        },
                        icon = { Icon(tab.icon, contentDescription = title) },
                        label = {
                            Text(
                                text = title,
                                maxLines = 1,
                                softWrap = false,
                                overflow = TextOverflow.Ellipsis,
                            )
                        },
                    )
                }
            }
        },
    ) { padding ->
        val isSectionRefreshing = state.loading ||
            ((selectedTab == PrimaryTab.SIGNALS || selectedTab == PrimaryTab.WHY) && state.watchlistLoading) ||
            (selectedTab == PrimaryTab.PLANS && state.triggerEventsLoading) ||
            (selectedTab == PrimaryTab.HUB && activeHubModule == HubModuleId.WATCHLIST_MANAGE && state.watchlistLoading) ||
            (selectedTab == PrimaryTab.HUB && activeHubModule == HubModuleId.AUDIT && state.auditLoading)
        PullToRefreshBox(
            isRefreshing = isSectionRefreshing,
            onRefresh = {
                vm.refresh()
                when (selectedTab) {
                    PrimaryTab.SIGNALS, PrimaryTab.WHY -> vm.refreshWatchlist()
                    PrimaryTab.PLANS -> vm.refreshTriggerEvents()
                    PrimaryTab.HUB -> {
                        when (activeHubModule) {
                            HubModuleId.WATCHLIST_MANAGE -> vm.refreshWatchlist()
                            HubModuleId.AUDIT -> vm.refreshAudit()
                            HubModuleId.SYSTEM_MARKET -> vm.refreshTriggerEvents()
                            else -> Unit
                        }
                    }
                    else -> Unit
                }
            },
            modifier = Modifier.padding(padding),
        ) {
            Column {
                state.error?.let { err ->
                    val needsConfig = err is ApiError.ConnectFailed || err is ApiError.Unauthorized
                    val onConnectionPage = selectedTab == PrimaryTab.HUB &&
                        activeHubModule == HubModuleId.CONNECTION_LOCALE
                    Card(
                        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.errorContainer),
                        modifier = Modifier
                            .fillMaxWidth()
                            .padding(horizontal = 16.dp, vertical = 6.dp),
                    ) {
                        Row(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(horizontal = 12.dp, vertical = 8.dp),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Column(modifier = Modifier.weight(1f)) {
                                Text(
                                    text = if (err is ApiError.ConnectFailed) {
                                        stringResource(R.string.err_connect_with_url, state.baseUrl)
                                    } else {
                                        localizeApiError(err)
                                    },
                                    color = MaterialTheme.colorScheme.onErrorContainer,
                                    style = MaterialTheme.typography.bodySmall,
                                )
                            }
                            if (needsConfig && !onConnectionPage) {
                                TextButton(
                                    onClick = {
                                        selectedTab = PrimaryTab.HUB
                                        activeHubModule = HubModuleId.CONNECTION_LOCALE
                                    },
                                ) {
                                    Text(stringResource(R.string.btn_go_configure))
                                }
                            }
                        }
                    }
                }
                val usHoldingSymbols = remember(state.researchContext) {
                    state.researchContext?.items.orEmpty().map { it.code }.distinct()
                }
                when (selectedTab) {
                    PrimaryTab.SIGNALS -> SignalsScreen(
                        connectionKey = connectionKey,
                        loading = state.watchlistLoading,
                        watchlistState = state.watchlistState,
                        onTriggerBaselineV3 = vm::triggerBaselineV3,
                        onSelectSymbolForWhy = { code ->
                            vm.setFocusedWhyCode(code)
                            selectedTab = PrimaryTab.WHY
                        },
                    )
                    PrimaryTab.WHY -> RationaleScreen(
                        loading = state.watchlistLoading,
                        watchlistState = state.watchlistState,
                        focusedCode = state.focusedWhyCode,
                        onClearFocus = { vm.setFocusedWhyCode(null) },
                        onPrefillRule = { draft ->
                            vm.setRulePrefillDraft(draft)
                            selectedTab = PrimaryTab.PLANS
                        },
                    )
                    PrimaryTab.POSITIONS -> PositionsScreen(
                        connectionKey = connectionKey,
                        researchContext = state.researchContext,
                        researchRateLimited = state.researchRateLimited,
                        paperEnv = state.positions,
                        opendState = state.opendState,
                        rules = state.rules,
                        holdingResearchCode = state.holdingResearchCode,
                        holdingResearchLoading = state.holdingResearchLoading,
                        holdingResearchUpdatedAt = state.holdingResearchUpdatedAt,
                        thesesState = state.holdingThesesState,
                        forecastsState = state.holdingForecastsState,
                        onLoadHoldingResearch = vm::loadHoldingResearch,
                        onAddRule = vm::addRule,
                        onTriggerDailyReport = vm::triggerDailyReport,
                    )
                    PrimaryTab.PLANS -> RulesScreen(
                        connectionKey = connectionKey,
                        authOk = state.authOk,
                        rules = state.rules,
                        triggerEventsLoading = state.triggerEventsLoading,
                        triggerEventsState = state.triggerEventsState,
                        prefillDraft = state.rulePrefillDraft,
                        onConsumePrefill = vm::consumeRulePrefillDraft,
                        onAdd = vm::addRule,
                        onRequeueEvent = vm::requeueTriggerEvent,
                    )
                    PrimaryTab.HUB -> HubScreen(
                        connectionKey = connectionKey,
                        activeModule = activeHubModule,
                        onSelectModule = { activeHubModule = it },
                        baseUrl = state.baseUrl,
                        authToken = state.authToken,
                        authOk = state.authOk,
                        health = state.health,
                        opendState = state.opendState,
                        triggerEventsState = state.triggerEventsState,
                        watchlistLoading = state.watchlistLoading,
                        watchlistState = state.watchlistState,
                        analysisLoaded = state.analysisLoaded,
                        analysisOutboxPending = state.analysisOutboxPending,
                        analysisOutboxSending = state.analysisOutboxSending,
                        analysisOutboxBlocked = state.analysisOutboxBlocked,
                        executorEnabled = state.executorEnabled,
                        executorState = state.executorState,
                        onSaveConnection = vm::saveConnection,
                        onResumeExecutor = vm::resumeExecutor,
                        onRollbackM4B = vm::rollbackM4B,
                        onRollbackM5 = vm::rollbackM5,
                        onSyncWatchlist = vm::syncWatchlist,
                        onUpsertWatchlistItem = vm::upsertWatchlistItem,
                        onDeleteWatchlistItem = vm::deleteWatchlistItem,
                        reportsModuleContent = {
                            ReportsScreen(
                                connectionKey = connectionKey,
                                tasks = state.analysisTasks,
                                analysisLoaded = state.analysisLoaded,
                                analysisLoadFailed = state.analysisLoadFailed,
                                outboxPending = state.analysisOutboxPending,
                                outboxSending = state.analysisOutboxSending,
                                outboxBlocked = state.analysisOutboxBlocked,
                                executorEnabled = state.executorEnabled,
                                executorState = state.executorState,
                                selectedReport = state.selectedReport,
                                reportLoading = state.reportLoading,
                                holdingCodes = usHoldingSymbols,
                                onOpenReport = vm::openReport,
                                onCloseReport = vm::closeReport,
                                onTriggerBaseline = vm::triggerBaseline,
                                onTriggerBaselineV3 = vm::triggerBaselineV3,
                                onTriggerDailyReport = vm::triggerDailyReport,
                                onTriggerClosingEval = vm::triggerClosingEval,
                                onResumeExecutor = vm::resumeExecutor,
                            )
                        },
                        auditModuleContent = {
                            ResearchAuditScreen(
                                connectionKey = connectionKey,
                                auditLoading = state.auditLoading,
                                scorecardState = state.scorecardState,
                                thesesState = state.thesesState,
                                forecastsState = state.forecastsState,
                                lessonsState = state.lessonsState,
                                thesisFilter = state.thesisFilter,
                                forecastFilter = state.forecastFilter,
                                forecastSymbolFilter = state.forecastSymbolFilter,
                                forecastLimit = state.forecastLimit,
                                knownForecastSymbols = state.knownForecastSymbols,
                                lessonFilter = state.lessonFilter,
                                onThesisFilterChange = vm::setThesisFilter,
                                onForecastFilterChange = { status, sym ->
                                    vm.setForecastFilter(status = status, symbol = sym)
                                },
                                onExpandForecastWindow = vm::expandForecastWindow,
                                onLessonFilterChange = vm::setLessonFilter,
                                onSettleDue = vm::settleDueForecasts,
                                onTriggerClosingEval = vm::triggerClosingEval,
                                onInvalidateThesis = vm::invalidateThesis,
                                onApproveLesson = vm::approveLesson,
                            )
                        },
                    )
                }
            }
        }
    }
}
