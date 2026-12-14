package com.stockmanager.app.ui.screens

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.stockmanager.app.R
import com.stockmanager.app.data.AnalysisExecutorState
import com.stockmanager.app.data.AnalysisRollbackM4BResponse
import com.stockmanager.app.data.AnalysisRollbackM5Response
import com.stockmanager.app.data.Health
import com.stockmanager.app.data.OpendState
import com.stockmanager.app.data.TriggerEventsResponse
import com.stockmanager.app.data.WatchlistDeleteItemResponse
import com.stockmanager.app.data.WatchlistResponse
import com.stockmanager.app.data.WatchlistSyncResponse
import com.stockmanager.app.data.WatchlistUpsertItemResponse
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.SectionLoadState
import com.stockmanager.app.ui.localizeApiError
import com.stockmanager.app.ui.navigation.HubAvailability
import com.stockmanager.app.ui.navigation.HubFeatureRegistry
import com.stockmanager.app.ui.navigation.HubFeatureSpec
import com.stockmanager.app.ui.navigation.HubModuleId
import com.stockmanager.app.ui.qotMarketStateLabel
import com.stockmanager.app.ui.theme.LossRed
import com.stockmanager.app.ui.theme.ProfitGreen

/**
 * 模块化工作台（Hub）：
 * - 默认展示模块导航卡片列表（在线模块可点击进入二级专页，预留扩展槽位默认折叠、按需展开检视）；
 * - 进入任意二级模块后自动接管系统返回手势（BackHandler）并联动顶部返回栏。
 */
@Composable
fun HubScreen(
    connectionKey: String,
    activeModule: HubModuleId?,
    onSelectModule: (HubModuleId?) -> Unit,
    baseUrl: String,
    authToken: String,
    authOk: Boolean?,
    health: Health?,
    opendState: OpendState?,
    triggerEventsState: SectionLoadState<TriggerEventsResponse?>,
    watchlistLoading: Boolean,
    watchlistState: SectionLoadState<WatchlistResponse?>,
    analysisLoaded: Boolean,
    analysisOutboxPending: Int,
    analysisOutboxSending: Int,
    analysisOutboxBlocked: Int,
    executorEnabled: Boolean,
    executorState: AnalysisExecutorState?,
    onSaveConnection: (url: String, token: String) -> Unit,
    onResumeExecutor: ((ApiError?) -> Unit) -> Unit,
    onRollbackM4B: (String, (AnalysisRollbackM4BResponse?, ApiError?) -> Unit) -> Unit,
    onRollbackM5: (String, (AnalysisRollbackM5Response?, ApiError?) -> Unit) -> Unit,
    onSyncWatchlist: ((WatchlistSyncResponse?, ApiError?) -> Unit) -> Unit,
    onUpsertWatchlistItem: (String, String, String, Boolean, (WatchlistUpsertItemResponse?, ApiError?) -> Unit) -> Unit,
    onDeleteWatchlistItem: (String, (WatchlistDeleteItemResponse?, ApiError?) -> Unit) -> Unit,
    reportsModuleContent: @Composable () -> Unit,
    auditModuleContent: @Composable () -> Unit,
) {
    if (activeModule != null) {
        BackHandler { onSelectModule(null) }
    }

    when (activeModule) {
        null -> HubLandingBody(
            baseUrl = baseUrl,
            authToken = authToken,
            health = health,
            opendState = opendState,
            authOk = authOk,
            executorState = executorState,
            onSaveConnection = onSaveConnection,
            onOpenModule = onSelectModule,
        )
        HubModuleId.WATCHLIST_MANAGE -> WatchlistManageModuleBody(
            connectionKey = connectionKey,
            loading = watchlistLoading,
            watchlistState = watchlistState,
            onSyncWatchlist = onSyncWatchlist,
            onUpsertItem = onUpsertWatchlistItem,
            onDeleteItem = onDeleteWatchlistItem,
        )
        HubModuleId.REPORTS -> reportsModuleContent()
        HubModuleId.AUDIT -> auditModuleContent()
        HubModuleId.SYSTEM_MARKET -> SystemMarketModuleBody(
            health = health,
            authOk = authOk,
            opendState = opendState,
            triggerEventsState = triggerEventsState,
            analysisLoaded = analysisLoaded,
            analysisOutboxPending = analysisOutboxPending,
            analysisOutboxSending = analysisOutboxSending,
            analysisOutboxBlocked = analysisOutboxBlocked,
        )
        HubModuleId.CONNECTION_LOCALE -> Column(
            modifier = Modifier
                .fillMaxSize()
                .verticalScroll(rememberScrollState()),
        ) {
            SettingsScreen(
                baseUrl = baseUrl,
                authToken = authToken,
                authOk = authOk,
                health = health,
                opendState = opendState,
                onSave = onSaveConnection,
            )
        }
        HubModuleId.OPS_MAINTENANCE -> OpsMaintenanceModuleBody(
            connectionKey = connectionKey,
            analysisLoaded = analysisLoaded,
            executorEnabled = executorEnabled,
            executorState = executorState,
            onResumeExecutor = onResumeExecutor,
            onRollbackM4B = onRollbackM4B,
            onRollbackM5 = onRollbackM5,
        )
        else -> HubLandingBody(
            baseUrl = baseUrl,
            authToken = authToken,
            health = health,
            opendState = opendState,
            authOk = authOk,
            executorState = executorState,
            onSaveConnection = onSaveConnection,
            onOpenModule = onSelectModule,
        )
    }
}

@Composable
private fun HubLandingBody(
    baseUrl: String,
    authToken: String,
    health: Health?,
    opendState: OpendState?,
    authOk: Boolean?,
    executorState: AnalysisExecutorState?,
    onSaveConnection: (url: String, token: String) -> Unit,
    onOpenModule: (HubModuleId) -> Unit,
) {
    var showSlots by remember { mutableStateOf(false) }
    val needsSetup = health?.ok != true || authOk != true

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        if (needsSetup) {
            item(key = "inline-setup") {
                Card(Modifier.fillMaxWidth()) {
                    SettingsScreen(
                        baseUrl = baseUrl,
                        authToken = authToken,
                        authOk = authOk,
                        health = health,
                        opendState = opendState,
                        onSave = onSaveConnection,
                    )
                }
            }
        }

        item(key = "quick-pulse") {
            HubQuickPulseCard(health = health, opendState = opendState, authOk = authOk, executorState = executorState)
        }

        item(key = "online-heading") {
            Text(
                text = stringResource(R.string.hub_section_online),
                style = MaterialTheme.typography.titleSmall,
                fontWeight = FontWeight.SemiBold,
            )
        }

        items(HubFeatureRegistry.onlineModules, key = { it.id.name }) { spec ->
            HubModuleCard(spec = spec, onClick = { onOpenModule(spec.id) })
        }

        item(key = "slots-header") {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = stringResource(R.string.hub_section_slots, HubFeatureRegistry.plannedSlots.size),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                TextButton(onClick = { showSlots = !showSlots }) {
                    Text(stringResource(if (showSlots) R.string.hub_slots_collapse else R.string.hub_slots_expand))
                }
            }
        }

        if (showSlots) {
            item(key = "intro") {
                Card(
                    modifier = Modifier.fillMaxWidth(),
                    colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
                ) {
                    Text(
                        text = stringResource(R.string.hub_intro_banner),
                        style = MaterialTheme.typography.bodySmall,
                        modifier = Modifier.padding(12.dp),
                    )
                }
            }
            items(HubFeatureRegistry.plannedSlots, key = { it.id.name }) { spec ->
                HubModuleCard(spec = spec, onClick = null)
            }
        }
    }
}

@Composable
private fun HubQuickPulseCard(
    health: Health?,
    opendState: OpendState?,
    authOk: Boolean?,
    executorState: AnalysisExecutorState?,
) {
    val allOk = health?.ok == true && authOk == true && health.opendConnected
    Card(
        modifier = Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
    ) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = stringResource(R.string.conn_status),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = stringResource(if (allOk) R.string.status_ok else R.string.status_down),
                    style = MaterialTheme.typography.labelMedium,
                    color = if (allOk) ProfitGreen else LossRed,
                )
            }
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
            ) {
                PulseCell(
                    label = stringResource(R.string.sys_mkt_us),
                    value = opendState?.let { qotMarketStateLabel(it.marketUs) } ?: "—",
                )
                PulseCell(
                    label = stringResource(R.string.sys_mkt_hk),
                    value = opendState?.let { qotMarketStateLabel(it.marketHk) } ?: "—",
                )
                PulseCell(
                    label = stringResource(R.string.ops_daily_usage),
                    value = executorState?.let { "${it.dailyClaimsUsed}/${it.dailyClaimsLimit}" } ?: "—",
                )
            }
        }
    }
}

@Composable
private fun PulseCell(label: String, value: String) {
    Column {
        Text(
            text = label,
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Text(
            text = value,
            style = MaterialTheme.typography.bodySmall,
            fontWeight = FontWeight.Medium,
        )
    }
}

@Composable
private fun HubModuleCard(spec: HubFeatureSpec, onClick: (() -> Unit)?) {
    val isOnline = spec.availability == HubAvailability.ONLINE
    Card(
        modifier = Modifier
            .fillMaxWidth()
            .then(if (onClick != null) Modifier.clickable(onClick = onClick) else Modifier),
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(14.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(
                imageVector = spec.icon,
                contentDescription = null,
                tint = if (isOnline) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Spacer(Modifier.width(12.dp))
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Text(
                        text = stringResource(spec.titleRes),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    Surface(
                        color = if (isOnline) {
                            MaterialTheme.colorScheme.primaryContainer
                        } else {
                            MaterialTheme.colorScheme.surfaceVariant
                        },
                        shape = MaterialTheme.shapes.extraSmall,
                    ) {
                        Text(
                            text = stringResource(if (isOnline) R.string.hub_badge_online else R.string.hub_badge_slot),
                            style = MaterialTheme.typography.labelSmall,
                            color = if (isOnline) {
                                MaterialTheme.colorScheme.onPrimaryContainer
                            } else {
                                MaterialTheme.colorScheme.onSurfaceVariant
                            },
                            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                        )
                    }
                }
                Text(
                    text = stringResource(spec.subtitleRes),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (onClick != null) {
                Icon(
                    imageVector = Icons.AutoMirrored.Filled.KeyboardArrowRight,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}

@Composable
private fun SystemMarketModuleBody(
    health: Health?,
    authOk: Boolean?,
    opendState: OpendState?,
    triggerEventsState: SectionLoadState<TriggerEventsResponse?>,
    analysisLoaded: Boolean,
    analysisOutboxPending: Int,
    analysisOutboxSending: Int,
    analysisOutboxBlocked: Int,
) {
    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        item(key = "gateway") {
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text(
                        text = stringResource(R.string.sys_card_gateway),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    DiagBoolRow(stringResource(R.string.status_backend), health?.ok == true)
                    DiagBoolRow(stringResource(R.string.status_auth), authOk == true)
                    DiagBoolRow(stringResource(R.string.status_opend), health?.opendConnected == true)
                    DiagBoolRow(stringResource(R.string.status_qot), opendState?.qotLogined == true)
                    DiagBoolRow(stringResource(R.string.status_trd), opendState?.trdLogined == true)
                    DiagBoolRow(stringResource(R.string.sys_executor_configured), health?.executorEnabled == true)
                    HorizontalDivider()
                    DiagTextRow(
                        label = stringResource(R.string.sys_opend_ver),
                        value = opendState?.let { "v${it.serverVer}" } ?: "—",
                    )
                    DiagTextRow(
                        label = stringResource(R.string.sys_backend_time),
                        value = AuditFormatters.formatTimestampShort(health?.time),
                    )
                    DiagTextRow(
                        label = stringResource(R.string.sys_opend_time),
                        value = opendState?.let { AuditFormatters.formatEpochSeconds(it.time) } ?: "—",
                    )
                }
            }
        }

        item(key = "markets") {
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text(
                        text = stringResource(R.string.sys_card_markets),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    if (opendState == null) {
                        Text(
                            text = stringResource(R.string.sys_opend_unavailable),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    } else {
                        DiagTextRow(stringResource(R.string.sys_mkt_us), qotMarketStateLabel(opendState.marketUs))
                        DiagTextRow(stringResource(R.string.sys_mkt_hk), qotMarketStateLabel(opendState.marketHk))
                        DiagTextRow(stringResource(R.string.sys_mkt_sh), qotMarketStateLabel(opendState.marketSh))
                    }
                }
            }
        }

        item(key = "outboxes") {
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text(
                        text = stringResource(R.string.sys_card_outboxes),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    val trig = triggerEventsState.value
                    DiagTextRow(
                        label = stringResource(R.string.sys_outbox_trigger),
                        value = if (trig != null) {
                            stringResource(R.string.sys_outbox_counts, trig.pending, trig.sending, trig.blocked)
                        } else {
                            "—"
                        },
                    )
                    DiagTextRow(
                        label = stringResource(R.string.sys_outbox_analysis),
                        value = if (analysisLoaded) {
                            stringResource(
                                R.string.sys_outbox_counts,
                                analysisOutboxPending,
                                analysisOutboxSending,
                                analysisOutboxBlocked,
                            )
                        } else {
                            "—"
                        },
                    )
                }
            }
        }
    }
}

@Composable
private fun DiagBoolRow(label: String, ok: Boolean) {
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
        Text(label, style = MaterialTheme.typography.bodyMedium)
        Text(
            text = stringResource(if (ok) R.string.status_ok else R.string.status_down),
            style = MaterialTheme.typography.bodyMedium,
            color = if (ok) ProfitGreen else LossRed,
        )
    }
}

@Composable
private fun DiagTextRow(label: String, value: String) {
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
        Text(
            text = label,
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Text(text = value, style = MaterialTheme.typography.bodySmall, fontWeight = FontWeight.Medium)
    }
}

private val watchlistCodeRegex = Regex("""^(US|SG)\.[A-Z0-9._-]{1,15}$""")

@Composable
private fun WatchlistManageModuleBody(
    connectionKey: String,
    loading: Boolean,
    watchlistState: SectionLoadState<WatchlistResponse?>,
    onSyncWatchlist: ((WatchlistSyncResponse?, ApiError?) -> Unit) -> Unit,
    onUpsertItem: (String, String, String, Boolean, (WatchlistUpsertItemResponse?, ApiError?) -> Unit) -> Unit,
    onDeleteItem: (String, (WatchlistDeleteItemResponse?, ApiError?) -> Unit) -> Unit,
) {
    val context = LocalContext.current
    var code by remember(connectionKey) { mutableStateOf("") }
    var name by remember(connectionKey) { mutableStateOf("") }
    var subtype by remember(connectionKey) { mutableStateOf("common_equity") }
    var busy by remember(connectionKey) { mutableStateOf(false) }
    var feedback by remember(connectionKey) { mutableStateOf<String?>(null) }
    var apiError by remember(connectionKey) { mutableStateOf<ApiError?>(null) }
    var codeErr by remember(connectionKey) { mutableStateOf<String?>(null) }

    val items = watchlistState.value?.items.orEmpty()

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        if (loading) {
            item(key = "loading") {
                LinearProgressIndicator(Modifier.fillMaxWidth())
            }
        }

        item(key = "sync-card") {
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Button(
                        enabled = !busy,
                        onClick = {
                            busy = true
                            feedback = null
                            apiError = null
                            onSyncWatchlist { resp, err ->
                                busy = false
                                if (err != null) {
                                    apiError = err
                                } else if (resp != null) {
                                    val baseMsg = context.getString(
                                        R.string.m5_wl_sync_done,
                                        resp.syncedTotal,
                                        resp.added,
                                        resp.updated,
                                        resp.activeTotal,
                                    )
                                    val cov = resp.holdingsCoverage
                                    feedback = if (cov != null && cov.status.isNotEmpty() && cov.status != "complete_for_scope") {
                                        val detail = when {
                                            cov.status == "snapshot_fallback" -> context.getString(R.string.m5_wl_cov_fallback)
                                            cov.reason == "account_selection_required" -> context.getString(R.string.m5_wl_cov_select_acct)
                                            cov.reason == "account_identity_unavailable" -> context.getString(R.string.m5_wl_cov_no_acct)
                                            cov.reason == "research_identity_mismatch" -> context.getString(R.string.m5_wl_cov_id_mismatch)
                                            cov.reason == "opend_disconnected" -> context.getString(R.string.m5_wl_cov_disconnected)
                                            else -> context.getString(R.string.m5_wl_cov_unavailable)
                                        }
                                        context.getString(R.string.m5_wl_sync_done_cov, baseMsg, detail)
                                    } else {
                                        baseMsg
                                    }
                                }
                            }
                        },
                    ) {
                        Text(stringResource(R.string.m5_wl_sync_btn))
                    }

                    HorizontalDivider()

                    Text(
                        text = stringResource(R.string.m5_wl_add_title),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    OutlinedTextField(
                        value = code,
                        onValueChange = {
                            code = it
                            codeErr = null
                        },
                        label = { Text(stringResource(R.string.m5_wl_code_label)) },
                        singleLine = true,
                        modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = name,
                        onValueChange = { name = it },
                        label = { Text(stringResource(R.string.m5_wl_name_label)) },
                        singleLine = true,
                        modifier = Modifier.fillMaxWidth(),
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        FilterChip(
                            selected = subtype == "common_equity",
                            onClick = { subtype = "common_equity" },
                            label = { Text(stringResource(R.string.m5_wl_subtype_equity)) },
                        )
                        FilterChip(
                            selected = subtype == "etf_or_fund",
                            onClick = { subtype = "etf_or_fund" },
                            label = { Text(stringResource(R.string.m5_wl_subtype_etf)) },
                        )
                        FilterChip(
                            selected = subtype == "leveraged_etf",
                            onClick = { subtype = "leveraged_etf" },
                            label = { Text(stringResource(R.string.m5_wl_subtype_lev)) },
                        )
                    }
                    OutlinedButton(
                        enabled = !busy,
                        onClick = {
                            val normalized = code.trim().uppercase()
                            if (!watchlistCodeRegex.matches(normalized)) {
                                codeErr = context.getString(R.string.m5_wl_err_code)
                                return@OutlinedButton
                            }
                            busy = true
                            feedback = null
                            apiError = null
                            onUpsertItem(normalized, name.trim(), subtype, false) { resp, err ->
                                busy = false
                                if (err != null) {
                                    apiError = err
                                } else {
                                    val meta = resp?.item
                                    feedback = context.getString(
                                        R.string.m5_wl_added_ok,
                                        meta?.code ?: normalized,
                                        meta?.marketSupportStatus ?: "supported",
                                    )
                                    code = ""
                                    name = ""
                                }
                            }
                        },
                    ) {
                        Text(stringResource(R.string.m5_wl_btn_add))
                    }

                    codeErr?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error) }
                    feedback?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.primary) }
                    apiError?.let { err ->
                        Text(
                            text = stringResource(R.string.report_action_failed) + localizeApiError(err),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.error,
                        )
                    }
                }
            }
        }

        items(items, key = { it.code }) { row ->
            Card(Modifier.fillMaxWidth()) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(12.dp),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(modifier = Modifier.weight(1f)) {
                        Text(
                            text = if (row.name.isNotBlank()) "${row.code} · ${row.name}" else row.code,
                            style = MaterialTheme.typography.titleSmall,
                            fontWeight = FontWeight.SemiBold,
                        )
                        Text(
                            text = "${row.instrumentSubtype} · ${row.marketSupportStatus} · ${row.source}",
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    TextButton(
                        enabled = !busy,
                        onClick = {
                            busy = true
                            feedback = null
                            apiError = null
                            onDeleteItem(row.code) { _, err ->
                                busy = false
                                if (err != null) {
                                    apiError = err
                                } else {
                                    feedback = context.getString(R.string.m5_wl_removed_ok, row.code)
                                }
                            }
                        },
                    ) {
                        Text(stringResource(R.string.m5_wl_btn_remove), color = MaterialTheme.colorScheme.error)
                    }
                }
            }
        }
    }
}

@Composable
private fun OpsMaintenanceModuleBody(
    connectionKey: String,
    analysisLoaded: Boolean,
    executorEnabled: Boolean,
    executorState: AnalysisExecutorState?,
    onResumeExecutor: ((ApiError?) -> Unit) -> Unit,
    onRollbackM4B: (String, (AnalysisRollbackM4BResponse?, ApiError?) -> Unit) -> Unit,
    onRollbackM5: (String, (AnalysisRollbackM5Response?, ApiError?) -> Unit) -> Unit,
) {
    val context = LocalContext.current
    var busy by remember(connectionKey) { mutableStateOf(false) }
    var statusText by remember(connectionKey) { mutableStateOf<String?>(null) }
    var apiError by remember(connectionKey) { mutableStateOf<ApiError?>(null) }
    var showRollbackDialog by remember(connectionKey) { mutableStateOf(false) }
    var showRollbackM5Dialog by remember(connectionKey) { mutableStateOf(false) }

    val resSuccessResume = stringResource(R.string.report_executor_resumed)

    Column(
        modifier = Modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp),
    ) {
        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    text = stringResource(R.string.ops_card_breaker),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                DiagBoolRow(stringResource(R.string.sys_executor_configured), executorEnabled)
                if (analysisLoaded && executorState != null) {
                    DiagTextRow(stringResource(R.string.ops_daily_day), executorState.dailyDay.ifBlank { "—" })
                    DiagTextRow(
                        stringResource(R.string.ops_daily_usage),
                        "${executorState.dailyClaimsUsed} / ${executorState.dailyClaimsLimit}",
                    )
                    DiagBoolRow(stringResource(R.string.ops_failures), !executorState.paused)
                    if (executorState.paused) {
                        Text(
                            text = stringResource(R.string.report_exec_paused, executorState.pauseReason),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.error,
                        )
                        if (!executorState.resumeAfter.isNullOrBlank()) {
                            Text(
                                text = stringResource(R.string.report_resume_after, executorState.resumeAfter),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                    if (executorState.lastError.isNotBlank()) {
                        Text(
                            text = stringResource(R.string.ops_last_error, executorState.lastError),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.error,
                        )
                    }
                    if (executorState.paused || executorState.requiresManualResume) {
                        Button(
                            enabled = !busy,
                            onClick = {
                                busy = true
                                statusText = null
                                apiError = null
                                onResumeExecutor { err ->
                                    busy = false
                                    if (err == null) statusText = resSuccessResume else apiError = err
                                }
                            },
                        ) {
                            Text(stringResource(R.string.btn_resume_executor))
                        }
                    }
                } else {
                    Text(
                        text = stringResource(R.string.report_exec_loading),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }

        Card(
            modifier = Modifier.fillMaxWidth(),
            colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
        ) {
            Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    text = stringResource(R.string.ops_card_rollback_m5),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = stringResource(R.string.ops_rollback_m5_desc),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedButton(
                    enabled = !busy,
                    onClick = { showRollbackM5Dialog = true },
                ) {
                    Text(stringResource(R.string.btn_prepare_rollback_m5))
                }
            }
        }

        Card(
            modifier = Modifier.fillMaxWidth(),
            colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
        ) {
            Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    text = stringResource(R.string.ops_card_rollback),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = stringResource(R.string.ops_rollback_desc),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedButton(
                    enabled = !busy,
                    onClick = { showRollbackDialog = true },
                ) {
                    Text(stringResource(R.string.btn_prepare_rollback))
                }
            }
        }

        statusText?.let { msg ->
            Text(text = msg, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.primary)
        }
        apiError?.let { err ->
            Text(
                text = stringResource(R.string.report_action_failed) + localizeApiError(err),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
            )
        }
    }

    if (showRollbackM5Dialog) {
        RollbackM5ConfirmDialog(
            onDismiss = { showRollbackM5Dialog = false },
            onConfirm = { reason, onDone ->
                onRollbackM5(reason) { resp, err ->
                    onDone(resp, err)
                }
            },
            onCompleted = { resp ->
                showRollbackM5Dialog = false
                apiError = null
                statusText = context.getString(
                    R.string.ops_rollback_m5_done,
                    resp.terminatedM5OpenJobs.toInt(),
                    resp.baselineSchemaVersion,
                )
            },
        )
    }

    if (showRollbackDialog) {
        RollbackConfirmDialog(
            onDismiss = { showRollbackDialog = false },
            onConfirm = { reason, onDone ->
                onRollbackM4B(reason) { resp, err ->
                    onDone(resp, err)
                }
            },
            onCompleted = { resp ->
                showRollbackDialog = false
                apiError = null
                statusText = context.getString(
                    R.string.ops_rollback_done,
                    resp.terminatedM4bOpenJobs.toInt(),
                    resp.baselineSchemaVersion,
                )
            },
        )
    }
}

@Composable
private fun RollbackM5ConfirmDialog(
    onDismiss: () -> Unit,
    onConfirm: (String, (AnalysisRollbackM5Response?, ApiError?) -> Unit) -> Unit,
    onCompleted: (AnalysisRollbackM5Response) -> Unit,
) {
    var reason by remember { mutableStateOf("") }
    var submitting by remember { mutableStateOf(false) }
    var errState by remember { mutableStateOf<ApiError?>(null) }

    AlertDialog(
        onDismissRequest = { if (!submitting) onDismiss() },
        title = { Text(stringResource(R.string.dialog_rollback_m5_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(
                    text = stringResource(R.string.ops_rollback_m5_desc),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = reason,
                    onValueChange = { reason = it },
                    label = { Text(stringResource(R.string.label_rollback_reason)) },
                    modifier = Modifier.fillMaxWidth(),
                )
                errState?.let { err ->
                    Text(
                        text = localizeApiError(err),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }
            }
        },
        confirmButton = {
            Button(
                enabled = !submitting,
                onClick = {
                    submitting = true
                    errState = null
                    onConfirm(reason) { resp, err ->
                        submitting = false
                        if (err != null) {
                            errState = err
                        } else if (resp != null) {
                            onCompleted(resp)
                        }
                    }
                },
            ) {
                Text(stringResource(if (submitting) R.string.btn_saving else R.string.btn_prepare_rollback_m5))
            }
        },
        dismissButton = {
            TextButton(enabled = !submitting, onClick = onDismiss) {
                Text(stringResource(R.string.btn_cancel))
            }
        },
    )
}

@Composable
private fun RollbackConfirmDialog(
    onDismiss: () -> Unit,
    onConfirm: (String, (AnalysisRollbackM4BResponse?, ApiError?) -> Unit) -> Unit,
    onCompleted: (AnalysisRollbackM4BResponse) -> Unit,
) {
    var reason by remember { mutableStateOf("") }
    var submitting by remember { mutableStateOf(false) }
    var errState by remember { mutableStateOf<ApiError?>(null) }

    AlertDialog(
        onDismissRequest = { if (!submitting) onDismiss() },
        title = { Text(stringResource(R.string.dialog_rollback_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(
                    text = stringResource(R.string.ops_rollback_desc),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = reason,
                    onValueChange = { reason = it },
                    label = { Text(stringResource(R.string.label_rollback_reason)) },
                    modifier = Modifier.fillMaxWidth(),
                )
                errState?.let { err ->
                    Text(
                        text = localizeApiError(err),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }
            }
        },
        confirmButton = {
            Button(
                enabled = !submitting,
                onClick = {
                    submitting = true
                    errState = null
                    onConfirm(reason) { resp, err ->
                        submitting = false
                        if (err != null) {
                            errState = err
                        } else if (resp != null) {
                            onCompleted(resp)
                        }
                    }
                },
            ) {
                Text(stringResource(if (submitting) R.string.btn_saving else R.string.btn_prepare_rollback))
            }
        },
        dismissButton = {
            TextButton(enabled = !submitting, onClick = onDismiss) {
                Text(stringResource(R.string.btn_cancel))
            }
        },
    )
}
