package com.stockmanager.app.ui.screens

import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.FilterChip
import androidx.compose.material3.FloatingActionButton
import androidx.compose.material3.Icon
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Tab
import androidx.compose.material3.TabRow
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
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
import com.stockmanager.app.data.Rule
import com.stockmanager.app.data.TriggerEventsResponse
import com.stockmanager.app.data.TriggerOutboxItem
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.SectionLoadState
import com.stockmanager.app.ui.localizeApiError
import com.stockmanager.app.ui.theme.LossRed
import com.stockmanager.app.ui.theme.ProfitGreen

/**
 * 交易计划与触发推送页：
 * 1. 「价格规则」：目标价/止损规则列表（展示实时监控态 monitored vs 额度受限 unmonitored）、状态筛选与新增计划；
 * 2. 「触发推送队列」：最小隐私视图（不含价格与个人理由），查看待发/发送中/阻塞计数并对 BLOCKED 事件一键重新投递。
 */
@Composable
fun RulesScreen(
    connectionKey: String,
    authOk: Boolean? = null,
    rules: List<Rule>,
    triggerEventsLoading: Boolean,
    triggerEventsState: SectionLoadState<TriggerEventsResponse?>,
    prefillDraft: RulePrefillDraft? = null,
    onConsumePrefill: () -> Unit = {},
    onAdd: (code: String, direction: String, price: String, note: String, onDone: (ApiError?) -> Unit) -> Unit,
    onRequeueEvent: (String, (ApiError?) -> Unit) -> Unit,
) {
    var subTab by remember(connectionKey) { mutableIntStateOf(0) }
    var ruleFilter by remember(connectionKey) { mutableStateOf("all") }
    var showDialog by remember(connectionKey) { mutableStateOf(false) }

    if (authOk == false && showDialog) {
        showDialog = false
    }
    if (prefillDraft != null && subTab != 0) {
        subTab = 0
    }

    val blockedCount = triggerEventsState.value?.blocked ?: 0
    val outboxTabLabel = if (blockedCount > 0) {
        "${stringResource(R.string.plans_sub_outbox)} ($blockedCount!)"
    } else {
        stringResource(R.string.plans_sub_outbox)
    }

    Column(Modifier.fillMaxSize()) {
        TabRow(selectedTabIndex = subTab) {
            Tab(
                selected = subTab == 0,
                onClick = { subTab = 0 },
                text = { Text(stringResource(R.string.plans_sub_rules, rules.size)) },
            )
            Tab(
                selected = subTab == 1,
                onClick = { subTab = 1 },
                text = { Text(outboxTabLabel) },
            )
        }

        if (subTab == 0) {
            PriceRulesSubPage(
                rules = rules,
                filter = ruleFilter,
                onFilterChange = { ruleFilter = it },
                onAddClick = { showDialog = true },
            )
        } else {
            TriggerOutboxSubPage(
                connectionKey = connectionKey,
                loading = triggerEventsLoading,
                state = triggerEventsState,
                onRequeue = onRequeueEvent,
            )
        }
    }

    if ((showDialog || prefillDraft != null) && authOk != false) {
        AddRuleDialog(
            sessionKey = connectionKey,
            initialCode = prefillDraft?.code.orEmpty(),
            initialDirection = prefillDraft?.direction ?: "below",
            initialPrice = prefillDraft?.price.orEmpty(),
            initialNote = prefillDraft?.note.orEmpty(),
            onDismiss = {
                showDialog = false
                if (prefillDraft != null) onConsumePrefill()
            },
            onAdd = onAdd,
        )
    }
}

@Composable
private fun PriceRulesSubPage(
    rules: List<Rule>,
    filter: String,
    onFilterChange: (String) -> Unit,
    onAddClick: () -> Unit,
) {
    val activeCnt = rules.count { !it.triggered }
    val trigCnt = rules.count { it.triggered }
    val filtered = when (filter) {
        "active" -> rules.filter { !it.triggered }
        "triggered" -> rules.filter { it.triggered }
        else -> rules
    }

    Box(Modifier.fillMaxSize()) {
        if (rules.isEmpty()) {
            EmptyHint(
                title = stringResource(R.string.rules_empty_title),
                detail = stringResource(R.string.rules_empty_detail),
            )
        } else {
            LazyColumn(
                modifier = Modifier.fillMaxSize(),
                contentPadding = PaddingValues(start = 16.dp, end = 16.dp, top = 12.dp, bottom = 88.dp),
                verticalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                item(key = "filters") {
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .horizontalScroll(rememberScrollState()),
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                    ) {
                        FilterChip(
                            selected = filter == "all",
                            onClick = { onFilterChange("all") },
                            label = { Text(stringResource(R.string.filter_all, rules.size)) },
                        )
                        FilterChip(
                            selected = filter == "active",
                            onClick = { onFilterChange("active") },
                            label = { Text(stringResource(R.string.rule_filter_active, activeCnt)) },
                        )
                        FilterChip(
                            selected = filter == "triggered",
                            onClick = { onFilterChange("triggered") },
                            label = { Text(stringResource(R.string.rule_filter_triggered, trigCnt)) },
                        )
                    }
                }
                items(filtered, key = { it.id.ifEmpty { "${it.code}-${it.direction}-${it.price}" } }) { r ->
                    RuleCard(r)
                }
            }
        }
        FloatingActionButton(
            onClick = onAddClick,
            modifier = Modifier
                .align(Alignment.BottomEnd)
                .padding(24.dp),
        ) {
            Icon(Icons.Filled.Add, contentDescription = stringResource(R.string.add_rule))
        }
    }
}

@Composable
internal fun RuleCard(r: Rule) {
    val isStop = r.direction == "below"
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(r.code, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                Text(
                    stringResource(
                        if (isStop) R.string.rule_falls_below else R.string.rule_rises_above,
                        r.price, // canonical 十进制字符串，原样展示
                    ),
                    style = MaterialTheme.typography.titleMedium,
                    color = if (isStop) LossRed else ProfitGreen,
                )
            }
            if (r.note.isNotEmpty()) {
                Text(stringResource(R.string.rule_reason, r.note), style = MaterialTheme.typography.bodyMedium)
            }
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                RuleMonitorBadge(rule = r)
                if (!r.createdAt.isNullOrBlank()) {
                    Text(
                        text = stringResource(
                            R.string.rule_created_at,
                            AuditFormatters.formatTimestampShort(r.createdAt),
                        ),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

@Composable
internal fun RuleMonitorBadge(rule: Rule) {
    val (label, color) = when {
        rule.triggered || rule.monitorState == "triggered" ->
            stringResource(R.string.rule_triggered) to MaterialTheme.colorScheme.primary
        rule.monitorState == "unmonitored" ->
            stringResource(R.string.rule_mon_unmonitored) to MaterialTheme.colorScheme.error
        else ->
            stringResource(R.string.rule_mon_monitored) to ProfitGreen
    }
    Surface(
        color = color.copy(alpha = 0.12f),
        shape = MaterialTheme.shapes.extraSmall,
    ) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelSmall,
            color = color,
            fontWeight = FontWeight.Medium,
            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
        )
    }
}

@Composable
private fun TriggerOutboxSubPage(
    connectionKey: String,
    loading: Boolean,
    state: SectionLoadState<TriggerEventsResponse?>,
    onRequeue: (String, (ApiError?) -> Unit) -> Unit,
) {
    var requeueBusyId by remember(connectionKey) { mutableStateOf<String?>(null) }
    var requeuedOk by remember(connectionKey) { mutableStateOf(false) }
    var actionErr by remember(connectionKey) { mutableStateOf<ApiError?>(null) }

    Column(Modifier.fillMaxSize()) {
        if (loading) {
            LinearProgressIndicator(Modifier.fillMaxWidth())
        }

        if (!state.loaded && state.loadFailed) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(32.dp),
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                Text(stringResource(R.string.audit_load_failed_title), style = MaterialTheme.typography.titleMedium)
                Spacer(Modifier.height(6.dp))
                Text(
                    stringResource(R.string.audit_load_failed_detail),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            return@Column
        }

        val resp = state.value ?: return@Column
        val items = resp.items.orEmpty()

        LazyColumn(
            modifier = Modifier.fillMaxSize(),
            contentPadding = PaddingValues(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item(key = "summary") {
                Card(
                    modifier = Modifier.fillMaxWidth(),
                    colors = CardDefaults.cardColors(
                        containerColor = if (resp.blocked > 0) {
                            MaterialTheme.colorScheme.errorContainer
                        } else {
                            MaterialTheme.colorScheme.surfaceVariant
                        },
                    ),
                ) {
                    Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
                        Text(
                            text = stringResource(
                                R.string.outbox_summary_line,
                                resp.pending,
                                resp.sending,
                                resp.blocked,
                            ),
                            style = MaterialTheme.typography.titleSmall,
                            fontWeight = FontWeight.SemiBold,
                        )
                        Text(
                            text = stringResource(R.string.outbox_privacy_note),
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                        if (requeuedOk) {
                            Text(
                                text = stringResource(R.string.outbox_requeued_ok),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.primary,
                            )
                        }
                        actionErr?.let { err ->
                            Text(
                                text = stringResource(R.string.report_action_failed) + localizeApiError(err),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.error,
                            )
                        }
                    }
                }
            }

            if (items.isEmpty()) {
                item(key = "empty") {
                    EmptyHint(
                        title = stringResource(R.string.outbox_empty_title),
                        detail = stringResource(R.string.outbox_empty_detail),
                    )
                }
            } else {
                items(items, key = { it.id }) { ev ->
                    TriggerOutboxCard(
                        item = ev,
                        busy = requeueBusyId == ev.id,
                        onRequeue = {
                            requeueBusyId = ev.id
                            requeuedOk = false
                            actionErr = null
                            onRequeue(ev.id) { err ->
                                requeueBusyId = null
                                if (err == null) requeuedOk = true else actionErr = err
                            }
                        },
                    )
                }
            }
        }
    }
}

@Composable
private fun TriggerOutboxCard(
    item: TriggerOutboxItem,
    busy: Boolean,
    onRequeue: () -> Unit,
) {
    val isBlocked = item.status == "BLOCKED"
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = item.code,
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = outboxStatusLabel(item.status),
                    style = MaterialTheme.typography.labelMedium,
                    color = if (isBlocked) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary,
                )
            }
            Text(
                text = stringResource(
                    R.string.outbox_item_meta,
                    item.attempt,
                    AuditFormatters.formatTimestampShort(item.createdAt),
                ),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (!item.blockReason.isNullOrBlank()) {
                Text(
                    text = stringResource(R.string.outbox_block_reason, item.blockReason),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }
            if (!item.lastError.isNullOrBlank()) {
                Text(
                    text = item.lastError,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }
            if (isBlocked) {
                Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                    OutlinedButton(onClick = onRequeue, enabled = !busy) {
                        Text(stringResource(R.string.btn_requeue_event))
                    }
                }
            }
        }
    }
}

@Composable
private fun outboxStatusLabel(status: String): String = when (status) {
    "PENDING" -> stringResource(R.string.outbox_st_pending)
    "SENDING" -> stringResource(R.string.outbox_st_sending)
    "BLOCKED" -> stringResource(R.string.outbox_st_blocked)
    else -> stringResource(R.string.cov_other)
}

/**
 * 触发价校验（与后端 canonical JSON 契约一致）：仅接受十进制字符串，
 * 最多 6 位小数，必须为正。不经 Double——避免 "0.1" 之类在二进制浮点里
 * 的表示误差，也保证提交的就是用户输入的。
 */
private val priceRe = Regex("""^\d+(\.\d{1,6})?$""")

internal fun isValidPrice(s: String): Boolean =
    priceRe.matches(s) && s.trimStart('0', '.').isNotEmpty()

@Composable
internal fun AddRuleDialog(
    sessionKey: String = "",
    initialCode: String = "",
    initialDirection: String = "below",
    initialPrice: String = "",
    initialNote: String = "",
    onDismiss: () -> Unit,
    onAdd: (String, String, String, String, (ApiError?) -> Unit) -> Unit,
) {
    val context = LocalContext.current
    var code by remember(sessionKey, initialCode, initialNote) { mutableStateOf(initialCode) }
    var direction by remember(sessionKey, initialCode, initialDirection, initialNote) { mutableStateOf(initialDirection) }
    var priceText by remember(sessionKey, initialCode, initialPrice, initialNote) { mutableStateOf(initialPrice) }
    var note by remember(sessionKey, initialCode, initialNote) { mutableStateOf(initialNote) }
    var validationError by remember { mutableStateOf<String?>(null) }
    var apiError by remember { mutableStateOf<ApiError?>(null) }
    var submitting by remember { mutableStateOf(false) }

    AlertDialog(
        onDismissRequest = { if (!submitting) onDismiss() },
        title = { Text(stringResource(R.string.dialog_new_plan)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
                OutlinedTextField(
                    value = code,
                    onValueChange = {
                        code = it
                        validationError = null
                    },
                    label = { Text(stringResource(R.string.label_code)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    FilterChip(
                        selected = direction == "below",
                        onClick = { direction = "below" },
                        label = { Text(stringResource(R.string.chip_stop_loss)) },
                    )
                    FilterChip(
                        selected = direction == "above",
                        onClick = { direction = "above" },
                        label = { Text(stringResource(R.string.chip_take_profit)) },
                    )
                }
                OutlinedTextField(
                    value = priceText,
                    onValueChange = {
                        priceText = it
                        validationError = null
                    },
                    label = { Text(stringResource(R.string.label_trigger_price)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = note,
                    onValueChange = {
                        note = it
                        validationError = null
                    },
                    label = { Text(stringResource(R.string.label_reason)) },
                    modifier = Modifier.fillMaxWidth(),
                )
                validationError?.let { Text(it, color = MaterialTheme.colorScheme.error) }
                apiError?.let { Text(localizeApiError(it), color = MaterialTheme.colorScheme.error) }
            }
        },
        confirmButton = {
            TextButton(
                enabled = !submitting,
                onClick = {
                    val price = priceText.trim()
                    when {
                        code.isBlank() -> validationError = context.getString(R.string.err_code_required)
                        !isValidPrice(price) -> validationError = context.getString(R.string.err_price_invalid)
                        note.isBlank() -> validationError = context.getString(R.string.err_reason_required)
                        else -> {
                            submitting = true
                            validationError = null
                            apiError = null
                            onAdd(code, direction, price, note) { err ->
                                submitting = false
                                if (err == null) onDismiss() else apiError = err
                            }
                        }
                    }
                },
            ) { Text(stringResource(if (submitting) R.string.btn_saving else R.string.btn_save)) }
        },
        dismissButton = {
            TextButton(enabled = !submitting, onClick = onDismiss) {
                Text(stringResource(R.string.btn_cancel))
            }
        },
    )
}
