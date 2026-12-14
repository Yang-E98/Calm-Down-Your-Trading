package com.stockmanager.app.ui.screens

import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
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
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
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
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.stockmanager.app.R
import com.stockmanager.app.data.AnalysisExecutorState
import com.stockmanager.app.data.AnalysisReportView
import com.stockmanager.app.data.AnalysisTask
import com.stockmanager.app.data.ClosingEvalSummaryV2
import com.stockmanager.app.data.HoldingViewV2
import com.stockmanager.app.data.WatchlistSignalV3
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.localizeApiError

private sealed interface ReportActionFeedback {
    data object BaselineQueued : ReportActionFeedback
    data object BaselineV3Queued : ReportActionFeedback
    data class DailyReportQueued(val code: String) : ReportActionFeedback
    data object ClosingEvalQueued : ReportActionFeedback
    data object ExecutorResumed : ReportActionFeedback
    data class Failed(val error: ApiError) : ReportActionFeedback
}

/**
 * 研报页：展示执行器状态/每日预算、研报推送队列状态、一键触发 daily_baseline (v2/v3) / daily_report / closing_eval、
 * 历史任务列表（含模板版本与交易日），以及结构化报告阅读器（含 M4B ReportV2 与 M5 ReportV3 自选池信号）。
 */
@Composable
fun ReportsScreen(
    connectionKey: String,
    tasks: List<AnalysisTask>,
    analysisLoaded: Boolean,
    analysisLoadFailed: Boolean,
    outboxPending: Int,
    outboxSending: Int,
    outboxBlocked: Int,
    executorEnabled: Boolean,
    executorState: AnalysisExecutorState?,
    selectedReport: AnalysisReportView?,
    reportLoading: Boolean,
    holdingCodes: List<String>,
    onOpenReport: (String, (ApiError) -> Unit) -> Unit,
    onCloseReport: () -> Unit,
    onTriggerBaseline: ((ApiError?) -> Unit) -> Unit,
    onTriggerBaselineV3: (((ApiError?) -> Unit) -> Unit)? = null,
    onTriggerDailyReport: (String, Int, (ApiError?) -> Unit) -> Unit,
    onTriggerClosingEval: ((ApiError?) -> Unit) -> Unit,
    onResumeExecutor: ((ApiError?) -> Unit) -> Unit,
) {
    var actionFeedback by remember(connectionKey) { mutableStateOf<ReportActionFeedback?>(null) }
    var busy by remember(connectionKey) { mutableStateOf(false) }
    var showDailyReportDialog by remember(connectionKey) { mutableStateOf(false) }

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        item(key = "header") {
            ExecutorSummaryCard(
                analysisLoaded = analysisLoaded,
                analysisLoadFailed = analysisLoadFailed,
                outboxPending = outboxPending,
                outboxSending = outboxSending,
                outboxBlocked = outboxBlocked,
                executorEnabled = executorEnabled,
                executorState = executorState,
                busy = busy,
                feedback = actionFeedback,
                onTriggerBaseline = {
                    busy = true
                    actionFeedback = null
                    onTriggerBaseline { err ->
                        busy = false
                        actionFeedback = if (err == null) {
                            ReportActionFeedback.BaselineQueued
                        } else {
                            ReportActionFeedback.Failed(err)
                        }
                    }
                },
                onTriggerBaselineV3 = onTriggerBaselineV3?.let { runV3 ->
                    {
                        busy = true
                        actionFeedback = null
                        runV3 { err ->
                            busy = false
                            actionFeedback = if (err == null) {
                                ReportActionFeedback.BaselineV3Queued
                            } else {
                                ReportActionFeedback.Failed(err)
                            }
                        }
                    }
                },
                onOpenDailyReportDialog = { showDailyReportDialog = true },
                onTriggerClosingEval = {
                    busy = true
                    actionFeedback = null
                    onTriggerClosingEval { err ->
                        busy = false
                        actionFeedback = if (err == null) {
                            ReportActionFeedback.ClosingEvalQueued
                        } else {
                            ReportActionFeedback.Failed(err)
                        }
                    }
                },
                onResumeExecutor = {
                    busy = true
                    actionFeedback = null
                    onResumeExecutor { err ->
                        busy = false
                        actionFeedback = if (err == null) {
                            ReportActionFeedback.ExecutorResumed
                        } else {
                            ReportActionFeedback.Failed(err)
                        }
                    }
                },
            )
        }

        if (reportLoading) {
            item(key = "loading") {
                LinearProgressIndicator(modifier = Modifier.fillMaxWidth())
            }
        }

        if (!analysisLoaded && analysisLoadFailed) {
            item(key = "load-failed") {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(vertical = 32.dp),
                    horizontalAlignment = Alignment.CenterHorizontally,
                ) {
                    Text(stringResource(R.string.reports_load_failed_title), style = MaterialTheme.typography.titleMedium)
                    Spacer(Modifier.height(6.dp))
                    Text(
                        stringResource(R.string.reports_load_failed_detail),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        } else if (tasks.isEmpty() && analysisLoaded) {
            item(key = "empty") {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(vertical = 32.dp),
                    horizontalAlignment = Alignment.CenterHorizontally,
                ) {
                    Text(stringResource(R.string.reports_empty_title), style = MaterialTheme.typography.titleMedium)
                    Spacer(Modifier.height(6.dp))
                    Text(
                        stringResource(R.string.reports_empty_detail),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        } else {
            items(tasks, key = { it.id }) { task ->
                TaskCard(
                    task = task,
                    onClick = {
                        if (task.status == "completed") {
                            actionFeedback = null
                            onOpenReport(task.id) { err ->
                                actionFeedback = ReportActionFeedback.Failed(err)
                            }
                        }
                    },
                )
            }
        }
    }

    if (showDailyReportDialog) {
        RunDailyReportDialog(
            holdingCodes = holdingCodes,
            onDismiss = { showDailyReportDialog = false },
            onSubmit = { symbol, onDone ->
                onTriggerDailyReport(symbol, 30) { err ->
                    if (err == null) {
                        showDailyReportDialog = false
                        actionFeedback = ReportActionFeedback.DailyReportQueued(symbol)
                    }
                    onDone(err)
                }
            },
        )
    }

    if (selectedReport != null) {
        ReportDetailDialog(view = selectedReport, onDismiss = onCloseReport)
    }
}

@Composable
private fun ExecutorSummaryCard(
    analysisLoaded: Boolean,
    analysisLoadFailed: Boolean,
    outboxPending: Int,
    outboxSending: Int,
    outboxBlocked: Int,
    executorEnabled: Boolean,
    executorState: AnalysisExecutorState?,
    busy: Boolean,
    feedback: ReportActionFeedback?,
    onTriggerBaseline: () -> Unit,
    onTriggerBaselineV3: (() -> Unit)?,
    onOpenDailyReportDialog: () -> Unit,
    onTriggerClosingEval: () -> Unit,
    onResumeExecutor: () -> Unit,
) {
    val paused = analysisLoaded && executorState?.paused == true
    val cardColors = if (analysisLoadFailed || outboxBlocked > 0 || (analysisLoaded && (!executorEnabled || paused))) {
        CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.errorContainer)
    } else {
        CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant)
    }
    Card(modifier = Modifier.fillMaxWidth(), colors = cardColors) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = when {
                        !analysisLoaded && analysisLoadFailed -> stringResource(R.string.report_exec_unknown)
                        !analysisLoaded -> stringResource(R.string.report_exec_loading)
                        !executorEnabled -> stringResource(R.string.report_exec_disabled)
                        paused -> stringResource(R.string.report_exec_paused, executorState?.pauseReason.orEmpty())
                        else -> stringResource(R.string.report_exec_ready)
                    },
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                if (analysisLoaded && executorState != null) {
                    Text(
                        text = stringResource(
                            R.string.report_daily_quota,
                            executorState.dailyClaimsUsed,
                            executorState.dailyClaimsLimit,
                        ),
                        style = MaterialTheme.typography.labelMedium,
                    )
                }
            }

            if (analysisLoaded && (outboxPending > 0 || outboxSending > 0 || outboxBlocked > 0)) {
                Text(
                    text = stringResource(
                        R.string.report_outbox_banner,
                        outboxPending,
                        outboxSending,
                        outboxBlocked,
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = if (outboxBlocked > 0) {
                        MaterialTheme.colorScheme.error
                    } else {
                        MaterialTheme.colorScheme.onSurfaceVariant
                    },
                )
            }

            if (analysisLoaded && analysisLoadFailed) {
                Text(
                    text = stringResource(R.string.reports_stale_refresh_failed),
                    style = MaterialTheme.typography.bodySmall,
                )
            }

            if (paused && !executorState?.resumeAfter.isNullOrBlank()) {
                Text(
                    text = stringResource(R.string.report_resume_after, executorState?.resumeAfter.orEmpty()),
                    style = MaterialTheme.typography.bodySmall,
                )
            }

            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .horizontalScroll(rememberScrollState()),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (onTriggerBaselineV3 != null) {
                    Button(
                        onClick = onTriggerBaselineV3,
                        enabled = !busy,
                    ) {
                        Text(stringResource(R.string.m5_btn_run_v3))
                    }
                }
                OutlinedButton(
                    onClick = onTriggerBaseline,
                    enabled = !busy,
                ) {
                    Text(stringResource(R.string.btn_run_baseline))
                }
                OutlinedButton(
                    onClick = onOpenDailyReportDialog,
                    enabled = !busy,
                ) {
                    Text(stringResource(R.string.btn_run_daily_report))
                }
                OutlinedButton(
                    onClick = onTriggerClosingEval,
                    enabled = !busy,
                ) {
                    Text(stringResource(R.string.btn_run_closing_eval))
                }
                if (paused) {
                    OutlinedButton(
                        onClick = onResumeExecutor,
                        enabled = !busy,
                    ) {
                        Text(stringResource(R.string.btn_resume_executor))
                    }
                }
            }

            feedback?.let { fb ->
                val text = when (fb) {
                    ReportActionFeedback.BaselineQueued -> stringResource(R.string.report_baseline_created)
                    ReportActionFeedback.BaselineV3Queued -> stringResource(R.string.m5_v3_queued)
                    is ReportActionFeedback.DailyReportQueued ->
                        stringResource(R.string.report_daily_report_created, fb.code)
                    ReportActionFeedback.ClosingEvalQueued -> stringResource(R.string.report_closing_eval_created)
                    ReportActionFeedback.ExecutorResumed -> stringResource(R.string.report_executor_resumed)
                    is ReportActionFeedback.Failed -> stringResource(R.string.report_action_failed) + localizeApiError(fb.error)
                }
                Text(text = text, style = MaterialTheme.typography.bodySmall)
            }
        }
    }
}

private val usSymbolRe = Regex("""^US\.[A-Z0-9._-]{1,15}$""")

@Composable
private fun RunDailyReportDialog(
    holdingCodes: List<String>,
    onDismiss: () -> Unit,
    onSubmit: (String, (ApiError?) -> Unit) -> Unit,
) {
    val usHoldings = remember(holdingCodes) { holdingCodes.filter { it.startsWith("US.") } }
    var symbol by remember { mutableStateOf(usHoldings.firstOrNull().orEmpty()) }
    var invalidErr by remember { mutableStateOf(false) }
    var apiErr by remember { mutableStateOf<ApiError?>(null) }
    var submitting by remember { mutableStateOf(false) }

    AlertDialog(
        onDismissRequest = { if (!submitting) onDismiss() },
        title = { Text(stringResource(R.string.dialog_daily_report_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                if (usHoldings.isNotEmpty()) {
                    Text(
                        text = stringResource(R.string.dialog_daily_report_pick),
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .horizontalScroll(rememberScrollState()),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        usHoldings.forEach { code ->
                            FilterChip(
                                selected = symbol.trim().uppercase() == code,
                                onClick = {
                                    symbol = code
                                    invalidErr = false
                                },
                                label = { Text(code.removePrefix("US.")) },
                            )
                        }
                    }
                }
                OutlinedTextField(
                    value = symbol,
                    onValueChange = {
                        symbol = it
                        invalidErr = false
                    },
                    label = { Text(stringResource(R.string.label_us_symbol)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                if (invalidErr) {
                    Text(
                        text = stringResource(R.string.err_us_symbol_invalid),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }
                apiErr?.let { err ->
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
                    val normalized = symbol.trim().uppercase()
                    if (!usSymbolRe.matches(normalized)) {
                        invalidErr = true
                        return@Button
                    }
                    submitting = true
                    apiErr = null
                    onSubmit(normalized) { err ->
                        submitting = false
                        apiErr = err
                    }
                },
            ) {
                Text(stringResource(if (submitting) R.string.btn_saving else R.string.btn_run_daily_report))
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
private fun TaskCard(task: AnalysisTask, onClick: () -> Unit) {
    val clickable = task.status == "completed"
    Card(
        modifier = Modifier
            .fillMaxWidth()
            .then(if (clickable) Modifier.clickable(onClick = onClick) else Modifier),
    ) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                val verBadge = if (task.schemaVersion >= 2) " · v${task.schemaVersion}" else ""
                Text(
                    text = "${kindLabel(task.kind)} · ${task.code}$verBadge",
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = statusLabel(task.status),
                    style = MaterialTheme.typography.labelMedium,
                    color = when (task.status) {
                        "completed" -> MaterialTheme.colorScheme.primary
                        "failed", "expired" -> MaterialTheme.colorScheme.error
                        else -> MaterialTheme.colorScheme.onSurfaceVariant
                    },
                )
            }
            Text(
                text = stringResource(
                    R.string.report_task_meta,
                    task.attempt,
                    task.maxAttempts,
                    task.createdAt.take(19).replace('T', ' '),
                ),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (!task.promptVersion.isNullOrBlank() || task.tradingDate.isNotBlank()) {
                Text(
                    text = stringResource(
                        R.string.report_task_completed_meta,
                        task.promptVersion?.ifBlank { "—" } ?: "—",
                        task.tradingDate.ifBlank { "—" },
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (task.lastError.isNotBlank()) {
                Text(
                    text = task.lastError,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }
            if (clickable) {
                Text(
                    text = stringResource(R.string.report_tap_to_read),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.primary,
                )
            }
        }
    }
}

@Composable
private fun ReportDetailDialog(view: AnalysisReportView, onDismiss: () -> Unit) {
    val r = view.report
    val r2 = view.reportV2
    AlertDialog(
        onDismissRequest = onDismiss,
        title = {
            Column {
                Text("${kindLabel(view.task.kind)} · ${view.task.code}")
                Text(
                    text = "${stanceLabel(r.stance)} · ${view.task.id.take(8)}",
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        },
        text = {
            SelectionContainer {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .verticalScroll(rememberScrollState()),
                    verticalArrangement = Arrangement.spacedBy(10.dp),
                ) {
                    if (r.insufficientData) {
                        Text(
                            text = stringResource(R.string.report_insufficient),
                            color = MaterialTheme.colorScheme.error,
                            style = MaterialTheme.typography.labelMedium,
                        )
                    }
                    if (r.summary.isNotBlank()) {
                        Text(
                            text = r.summary,
                            style = MaterialTheme.typography.bodyMedium,
                            fontWeight = FontWeight.SemiBold,
                        )
                    }
                    HorizontalDivider()
                    Text(text = r.detail, style = MaterialTheme.typography.bodySmall)

                    val holdingViews = (view.reportV3?.holdingViews ?: r2?.holdingViews).orEmpty()
                    if (holdingViews.isNotEmpty()) {
                        HorizontalDivider()
                        SectionHeading(stringResource(R.string.report_sec_v2_holdings))
                        holdingViews.forEach { hv ->
                            ReportV2HoldingBlock(hv)
                        }
                    }

                    val v3Signals = view.reportV3?.watchlistSignals.orEmpty()
                    if (v3Signals.isNotEmpty()) {
                        HorizontalDivider()
                        SectionHeading(stringResource(R.string.report_sec_v3_signals, v3Signals.size))
                        v3Signals.forEach { sig ->
                            ReportV3SignalBlock(sig)
                        }
                    }

                    r2?.evalSummary?.let { evSum ->
                        HorizontalDivider()
                        SectionHeading(stringResource(R.string.report_sec_v2_eval))
                        ReportV2EvalSummaryBlock(evSum)
                    }

                    val reasons = r.reasons.orEmpty()
                    val sources = r.sources.orEmpty()
                    val unknowns = r.unknowns.orEmpty()
                    if (reasons.isNotEmpty()) {
                        SectionHeading(stringResource(R.string.report_sec_reasons))
                        reasons.forEach { Text("• $it", style = MaterialTheme.typography.bodySmall) }
                    }
                    if (sources.isNotEmpty()) {
                        SectionHeading(stringResource(R.string.report_sec_sources))
                        sources.forEach { s ->
                            val line = if (s.asOf.isNotBlank()) "${s.name} (${s.asOf})" else s.name
                            Text("• $line", style = MaterialTheme.typography.bodySmall)
                        }
                    }
                    if (unknowns.isNotEmpty()) {
                        SectionHeading(stringResource(R.string.report_sec_unknowns))
                        unknowns.forEach { Text("• $it", style = MaterialTheme.typography.bodySmall) }
                    }
                    if (r.invalidation.isNotBlank()) {
                        SectionHeading(stringResource(R.string.report_sec_invalidation))
                        Text(text = r.invalidation, style = MaterialTheme.typography.bodySmall)
                    }
                }
            }
        },
        confirmButton = {
            TextButton(onClick = onDismiss) {
                Text(stringResource(R.string.btn_close))
            }
        },
    )
}

@Composable
private fun ReportV2HoldingBlock(hv: HoldingViewV2) {
    Surface(
        tonalElevation = 1.dp,
        shape = MaterialTheme.shapes.small,
        modifier = Modifier.fillMaxWidth(),
    ) {
        Column(modifier = Modifier.padding(10.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            val actionSuffix = if (!hv.thesisAction.isNullOrBlank()) " · ${thesisActionLabel(hv.thesisAction)}" else ""
            Text(
                text = "${hv.code}$actionSuffix",
                style = MaterialTheme.typography.labelLarge,
                fontWeight = FontWeight.SemiBold,
            )
            Text(text = hv.thesisSummary, style = MaterialTheme.typography.bodySmall)
            if (!hv.bullCase.isNullOrBlank()) {
                Text(
                    text = "${stringResource(R.string.thesis_label_bull)}: ${hv.bullCase}",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            Text(
                text = "${stringResource(R.string.thesis_label_premortem)}: ${hv.bearPremortem}",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            hv.forecasts.orEmpty().sortedBy { it.horizonTradingDays }.forEach { fc ->
                val hTag = stringResource(R.string.horizon_short, fc.horizonTradingDays)
                val desc = if (fc.forecastStatus == "abstained_insufficient_data") {
                    "${forecastStatusLabel(fc.forecastStatus)} (${fc.abstainReason.orEmpty()})"
                } else {
                    "${AuditFormatters.formatUnitRatioPct(fc.probOutperformSpy, maxFractionDigits = 0)} · ${probBasisLabel(fc.probBasis)}"
                }
                Text(
                    text = "• $hTag: $desc",
                    style = MaterialTheme.typography.labelSmall,
                )
            }
        }
    }
}

@Composable
private fun ReportV2EvalSummaryBlock(ev: ClosingEvalSummaryV2) {
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Text(
            text = stringResource(R.string.report_v2_reviewed_count, ev.reviewedForecastsCount),
            style = MaterialTheme.typography.bodySmall,
            fontWeight = FontWeight.Medium,
        )
        if (ev.keyErrorAttribution.isNotBlank()) {
            Text(
                text = stringResource(R.string.report_v2_error_attrib, ev.keyErrorAttribution),
                style = MaterialTheme.typography.bodySmall,
            )
        }
        val lessons = ev.candidateLessons.orEmpty()
        if (lessons.isNotEmpty()) {
            Text(
                text = stringResource(R.string.report_v2_candidate_lessons),
                style = MaterialTheme.typography.labelMedium,
                fontWeight = FontWeight.SemiBold,
            )
            lessons.forEach { cl ->
                Text(
                    text = "• [${stringResource(R.string.horizon_short, cl.horizonTradingDays)}] ${cl.summary}",
                    style = MaterialTheme.typography.bodySmall,
                )
            }
        }
    }
}

@Composable
private fun ReportV3SignalBlock(sig: WatchlistSignalV3) {
    Surface(
        tonalElevation = 1.dp,
        shape = MaterialTheme.shapes.small,
        modifier = Modifier.fillMaxWidth(),
    ) {
        Column(modifier = Modifier.padding(10.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = sig.code,
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                )
                RatingBadge(rating = sig.rating)
            }
            if (sig.fundamentalRationale.isNotBlank()) {
                Text(text = sig.fundamentalRationale, style = MaterialTheme.typography.bodySmall)
            }
            if (sig.flowVolumeEvidence.isNotBlank()) {
                Text(
                    text = sig.flowVolumeEvidence,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (sig.invalidationCondition.isNotBlank()) {
                Text(
                    text = "${stringResource(R.string.report_sec_invalidation)}: ${sig.invalidationCondition}",
                    style = MaterialTheme.typography.labelSmall,
                )
            }
        }
    }
}

@Composable
private fun SectionHeading(text: String) {
    Spacer(Modifier.height(2.dp))
    Text(text = text, style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.SemiBold)
}

@Composable
private fun kindLabel(kind: String): String = when (kind) {
    "daily_baseline" -> stringResource(R.string.kind_daily_baseline)
    "daily_report" -> stringResource(R.string.kind_daily_report)
    "closing_eval" -> stringResource(R.string.kind_closing_eval)
    else -> stringResource(R.string.cov_other)
}

@Composable
private fun statusLabel(status: String): String = when (status) {
    "queued" -> stringResource(R.string.task_st_queued)
    "leased" -> stringResource(R.string.task_st_leased)
    "completed" -> stringResource(R.string.task_st_completed)
    "failed" -> stringResource(R.string.task_st_failed)
    "expired" -> stringResource(R.string.task_st_expired)
    else -> stringResource(R.string.cov_other)
}

@Composable
private fun stanceLabel(stance: String): String = when (stance) {
    "bullish" -> stringResource(R.string.stance_bullish)
    "bearish" -> stringResource(R.string.stance_bearish)
    "neutral" -> stringResource(R.string.stance_neutral)
    else -> stringResource(R.string.cov_other)
}
