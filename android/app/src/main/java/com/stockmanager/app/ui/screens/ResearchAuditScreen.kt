package com.stockmanager.app.ui.screens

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
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.Checkbox
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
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
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.stockmanager.app.R
import com.stockmanager.app.data.CohortScorecard
import com.stockmanager.app.data.RecoveryThesisInput
import com.stockmanager.app.data.ResearchEvaluation
import com.stockmanager.app.data.ResearchForecastWithEval
import com.stockmanager.app.data.ResearchLesson
import com.stockmanager.app.data.ResearchScorecardResponse
import com.stockmanager.app.data.ResearchThesis
import com.stockmanager.app.data.SettlementRunSummary
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.SectionLoadState
import com.stockmanager.app.ui.UiState
import com.stockmanager.app.ui.localizeApiError

private sealed interface AuditFeedback {
    data class SettleDone(val summary: SettlementRunSummary) : AuditFeedback
    data object ClosingEvalQueued : AuditFeedback
    data object ThesisInvalidated : AuditFeedback
    data object LessonApproved : AuditFeedback
    data class Failed(val error: ApiError) : AuditFeedback
}

/**
 * M4B 研究校准面板：
 * 1. Murphy (1973) 精确分组 Brier 三分解成绩单（5D / 21D / 63D，含 N_eff 非重叠独立簇与诚实弃权覆盖率）；
 * 2. 持仓核心论点、多头催化、空头事前验尸与硬失效锚点（服务端状态过滤 + 可选登记 recovery_thesis）；
 * 3. 不可变概率预测登记（U3：服务端 status + code 过滤与明确查询窗口，杜绝本地截断掩盖长周期结算记录）；
 * 4. 错因复盘经验三级服务端状态筛选与样本外留出集（holdout N_eff >= 10）人工晋升门禁。
 */
@Composable
fun ResearchAuditScreen(
    connectionKey: String,
    auditLoading: Boolean,
    scorecardState: SectionLoadState<ResearchScorecardResponse?>,
    thesesState: SectionLoadState<List<ResearchThesis>>,
    forecastsState: SectionLoadState<List<ResearchForecastWithEval>>,
    lessonsState: SectionLoadState<List<ResearchLesson>>,
    thesisFilter: String,
    forecastFilter: String,
    forecastSymbolFilter: String,
    forecastLimit: Int,
    knownForecastSymbols: List<String>,
    lessonFilter: String,
    onThesisFilterChange: (String) -> Unit,
    onForecastFilterChange: (String, String) -> Unit,
    onExpandForecastWindow: () -> Unit,
    onLessonFilterChange: (String) -> Unit,
    onSettleDue: ((SettlementRunSummary?, ApiError?) -> Unit) -> Unit,
    onTriggerClosingEval: ((ApiError?) -> Unit) -> Unit,
    onInvalidateThesis: (String, String, RecoveryThesisInput?, (ApiError?) -> Unit) -> Unit,
    onApproveLesson: (String, String, (ApiError?) -> Unit) -> Unit,
) {
    var subTab by remember(connectionKey) { mutableIntStateOf(0) }
    var busy by remember(connectionKey) { mutableStateOf(false) }
    var feedback by remember(connectionKey) { mutableStateOf<AuditFeedback?>(null) }

    var invalidatingThesis by remember(connectionKey) { mutableStateOf<ResearchThesis?>(null) }
    var approvingLesson by remember(connectionKey) { mutableStateOf<ResearchLesson?>(null) }

    val subTitles = listOf(
        stringResource(R.string.audit_sub_scorecard),
        stringResource(R.string.audit_sub_theses),
        stringResource(R.string.audit_sub_forecasts),
        stringResource(R.string.audit_sub_lessons),
    )

    Column(modifier = Modifier.fillMaxSize()) {
        AuditControlHeader(
            busy = busy,
            feedback = feedback,
            onSettleDue = {
                busy = true
                feedback = null
                onSettleDue { sum, err ->
                    busy = false
                    feedback = if (err != null) {
                        AuditFeedback.Failed(err)
                    } else if (sum != null) {
                        AuditFeedback.SettleDone(sum)
                    } else {
                        null
                    }
                }
            },
            onTriggerClosingEval = {
                busy = true
                feedback = null
                onTriggerClosingEval { err ->
                    busy = false
                    feedback = if (err != null) AuditFeedback.Failed(err) else AuditFeedback.ClosingEvalQueued
                }
            },
        )

        TabRow(selectedTabIndex = subTab) {
            subTitles.forEachIndexed { idx, label ->
                Tab(
                    selected = subTab == idx,
                    onClick = { subTab = idx },
                    text = { Text(label) },
                )
            }
        }

        if (auditLoading) {
            LinearProgressIndicator(modifier = Modifier.fillMaxWidth())
        }

        when (subTab) {
            0 -> ScorecardSection(state = scorecardState)
            1 -> ThesesSection(
                state = thesesState,
                filter = thesisFilter,
                onFilterChange = onThesisFilterChange,
                onRequestInvalidate = { invalidatingThesis = it },
            )
            2 -> ForecastsSection(
                state = forecastsState,
                filter = forecastFilter,
                symbolFilter = forecastSymbolFilter,
                forecastLimit = forecastLimit,
                knownSymbols = knownForecastSymbols,
                onFilterChange = { nextStatus -> onForecastFilterChange(nextStatus, forecastSymbolFilter) },
                onSymbolFilterChange = { nextSym -> onForecastFilterChange(forecastFilter, nextSym) },
                onExpandWindow = onExpandForecastWindow,
            )
            else -> LessonsSection(
                state = lessonsState,
                filter = lessonFilter,
                onFilterChange = onLessonFilterChange,
                onRequestApprove = { approvingLesson = it },
            )
        }
    }

    invalidatingThesis?.let { target ->
        InvalidateThesisDialog(
            thesis = target,
            onDismiss = { invalidatingThesis = null },
            onConfirm = { reason, recovery, onDone ->
                onInvalidateThesis(target.id, reason, recovery) { err ->
                    if (err == null) {
                        invalidatingThesis = null
                        feedback = AuditFeedback.ThesisInvalidated
                    }
                    onDone(err)
                }
            },
        )
    }

    approvingLesson?.let { target ->
        ApproveLessonDialog(
            lesson = target,
            onDismiss = { approvingLesson = null },
            onConfirm = { note, onDone ->
                onApproveLesson(target.id, note) { err ->
                    if (err == null) {
                        approvingLesson = null
                        feedback = AuditFeedback.LessonApproved
                    }
                    onDone(err)
                }
            },
        )
    }
}

@Composable
private fun AuditControlHeader(
    busy: Boolean,
    feedback: AuditFeedback?,
    onSettleDue: () -> Unit,
    onTriggerClosingEval: () -> Unit,
) {
    Surface(tonalElevation = 1.dp, modifier = Modifier.fillMaxWidth()) {
        Column(
            modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Button(onClick = onSettleDue, enabled = !busy) {
                    Text(stringResource(R.string.btn_settle_due))
                }
                OutlinedButton(onClick = onTriggerClosingEval, enabled = !busy) {
                    Text(stringResource(R.string.btn_run_closing_eval))
                }
            }
            feedback?.let { fb ->
                val isErr = fb is AuditFeedback.Failed
                val msg = when (fb) {
                    is AuditFeedback.SettleDone -> stringResource(
                        R.string.audit_settle_done,
                        fb.summary.evaluatedCandidates,
                        fb.summary.settledCount,
                        fb.summary.pendingGraceCount,
                        fb.summary.voidedCount,
                    )
                    AuditFeedback.ClosingEvalQueued -> stringResource(R.string.report_closing_eval_created)
                    AuditFeedback.ThesisInvalidated -> stringResource(R.string.thesis_invalidated_ok)
                    AuditFeedback.LessonApproved -> stringResource(R.string.lesson_approved_ok)
                    is AuditFeedback.Failed -> stringResource(R.string.report_action_failed) + localizeApiError(fb.error)
                }
                Text(
                    text = msg,
                    style = MaterialTheme.typography.bodySmall,
                    color = if (isErr) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary,
                )
            }
        }
    }
}

@Composable
private fun SectionFailedPlaceholder() {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 36.dp, horizontal = 16.dp),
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
}

@Composable
private fun StaleRefreshBanner() {
    Card(
        modifier = Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.errorContainer),
    ) {
        Text(
            text = stringResource(R.string.audit_stale_refresh_failed),
            color = MaterialTheme.colorScheme.onErrorContainer,
            style = MaterialTheme.typography.bodySmall,
            modifier = Modifier.padding(12.dp),
        )
    }
}

@Composable
private fun ScorecardSection(state: SectionLoadState<ResearchScorecardResponse?>) {
    if (!state.loaded && state.loadFailed) {
        SectionFailedPlaceholder()
        return
    }
    val resp = state.value ?: return
    val cohorts = resp.cohorts.orEmpty()

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        if (state.loaded && state.loadFailed) {
            item(key = "stale") { StaleRefreshBanner() }
        }
        item(key = "spec-banner") {
            Card(
                modifier = Modifier.fillMaxWidth(),
                colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
            ) {
                Text(
                    text = stringResource(
                        R.string.scorecard_spec_banner,
                        settlementSpecLabel(resp.settlementSpecVersion),
                    ),
                    style = MaterialTheme.typography.bodySmall,
                    modifier = Modifier.padding(12.dp),
                )
            }
        }
        if (cohorts.isEmpty()) {
            item(key = "empty-cohorts") {
                EmptyStateBlock(
                    title = stringResource(R.string.forecasts_empty_title),
                    detail = stringResource(R.string.scorecard_no_settled_yet),
                )
            }
        } else {
            items(cohorts, key = { "${it.settlementSpecVersion}-${it.horizonTradingDays}" }) { sc ->
                CohortScorecardCard(sc)
            }
        }
    }
}

@Composable
private fun CohortScorecardCard(sc: CohortScorecard) {
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = stringResource(R.string.horizon_days_title, sc.horizonTradingDays),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                val sufficient = sc.nEff >= 20
                Text(
                    text = if (sufficient) {
                        stringResource(R.string.scorecard_sample_sufficient, sc.nEff, sc.nRaw)
                    } else {
                        stringResource(R.string.scorecard_sample_accumulating, sc.nEff)
                    },
                    style = MaterialTheme.typography.labelMedium,
                    color = if (sufficient) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.secondary,
                )
            }

            if (!sc.windowStartDate.isNullOrBlank() && !sc.windowEndDate.isNullOrBlank()) {
                Text(
                    text = stringResource(R.string.scorecard_window_line, sc.windowStartDate, sc.windowEndDate),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }

            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
            ) {
                StatCell(stringResource(R.string.scorecard_cnt_open), sc.openCount.toString())
                StatCell(stringResource(R.string.scorecard_cnt_settled), sc.settledCount.toString())
                StatCell(stringResource(R.string.scorecard_cnt_abstained), sc.abstainedCount.toString())
                StatCell(stringResource(R.string.scorecard_cnt_voided), sc.voidedCount.toString())
            }

            Text(
                text = stringResource(
                    R.string.scorecard_coverage_line,
                    AuditFormatters.formatUnitRatioPct(sc.quantifiedCoverage, maxFractionDigits = 1),
                ),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            HorizontalDivider()

            if (sc.settledCount == 0) {
                Text(
                    text = stringResource(R.string.scorecard_no_settled_yet),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            } else {
                if (sc.nEff < 20) {
                    Text(
                        text = stringResource(R.string.scorecard_sample_note_low, sc.nEff, sc.nRaw),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.secondary,
                    )
                }

                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                ) {
                    StatCell(
                        label = stringResource(R.string.scorecard_metric_brier),
                        value = AuditFormatters.formatScore4(sc.brierScore),
                    )
                    StatCell(
                        label = stringResource(R.string.scorecard_metric_bss_fixed),
                        value = AuditFormatters.formatSignedScore4(sc.bssFixed),
                    )
                    StatCell(
                        label = stringResource(R.string.scorecard_metric_excess),
                        value = AuditFormatters.formatSignedPctPoints(sc.meanExcessReturnVsSpy),
                    )
                }

                val climValue = when {
                    sc.bssClimatology != null -> AuditFormatters.formatSignedScore4(sc.bssClimatology)
                    sc.bssClimatologyReason == "undefined_zero_uncertainty" ->
                        stringResource(R.string.scorecard_clim_zero_unc)
                    else -> "—"
                }
                Text(
                    text = "${stringResource(R.string.scorecard_metric_bss_clim)}: $climValue",
                    style = MaterialTheme.typography.bodySmall,
                )

                Spacer(Modifier.height(2.dp))
                Text(
                    text = stringResource(R.string.scorecard_murphy_title),
                    style = MaterialTheme.typography.labelMedium,
                    fontWeight = FontWeight.SemiBold,
                )
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                ) {
                    StatCell(
                        label = stringResource(R.string.scorecard_murphy_rel),
                        value = AuditFormatters.formatScore4(sc.murphyReliability),
                    )
                    StatCell(
                        label = stringResource(R.string.scorecard_murphy_res),
                        value = AuditFormatters.formatScore4(sc.murphyResolution),
                    )
                    StatCell(
                        label = stringResource(R.string.scorecard_murphy_unc),
                        value = AuditFormatters.formatScore4(sc.murphyUncertainty),
                    )
                }
                if (sc.murphyIdentityExact) {
                    Text(
                        text = "✓ ${stringResource(R.string.scorecard_murphy_exact_ok)}",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.primary,
                    )
                }

                val exactGroups = sc.exactProbabilityGroups.orEmpty()
                if (exactGroups.isNotEmpty()) {
                    HorizontalDivider()
                    Text(
                        text = stringResource(R.string.scorecard_exact_groups_title),
                        style = MaterialTheme.typography.labelMedium,
                        fontWeight = FontWeight.SemiBold,
                    )
                    exactGroups.forEach { g ->
                        Text(
                            text = stringResource(
                                R.string.scorecard_exact_groups_row,
                                AuditFormatters.formatUnitRatioPct(g.prob, maxFractionDigits = 0),
                                g.count,
                                AuditFormatters.formatUnitRatioPct(g.hitRate, maxFractionDigits = 1),
                                AuditFormatters.formatSignedPctPoints(g.meanExcessReturnVsSpy),
                            ),
                            style = MaterialTheme.typography.bodySmall,
                        )
                    }
                }

                val bins = sc.coarseVisualBins.orEmpty()
                if (bins.isNotEmpty()) {
                    HorizontalDivider()
                    Text(
                        text = stringResource(R.string.scorecard_bins_title),
                        style = MaterialTheme.typography.labelMedium,
                        fontWeight = FontWeight.SemiBold,
                    )
                    bins.forEach { b ->
                        Text(
                            text = stringResource(
                                R.string.scorecard_bins_row,
                                b.rangeLabel,
                                b.count,
                                AuditFormatters.formatUnitRatioPct(b.meanForecastProb, maxFractionDigits = 1),
                                AuditFormatters.formatUnitRatioPct(b.empiricalHitRate, maxFractionDigits = 1),
                            ),
                            style = MaterialTheme.typography.bodySmall,
                        )
                    }
                    Text(
                        text = stringResource(R.string.scorecard_bins_footnote),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

@Composable
private fun StatCell(label: String, value: String) {
    Column(horizontalAlignment = Alignment.Start) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Text(
            text = value,
            style = MaterialTheme.typography.bodyMedium,
            fontWeight = FontWeight.SemiBold,
        )
    }
}

@Composable
private fun ThesesSection(
    state: SectionLoadState<List<ResearchThesis>>,
    filter: String,
    onFilterChange: (String) -> Unit,
    onRequestInvalidate: (ResearchThesis) -> Unit,
) {
    val rows = state.value

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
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
                    selected = filter == "active",
                    onClick = { onFilterChange("active") },
                    label = {
                        val txt = stringResource(R.string.thesis_st_active)
                        Text(if (filter == "active" && state.loaded) "$txt (${rows.size})" else txt)
                    },
                )
                FilterChip(
                    selected = filter == "invalidated",
                    onClick = { onFilterChange("invalidated") },
                    label = {
                        val txt = stringResource(R.string.thesis_st_invalidated)
                        Text(if (filter == "invalidated" && state.loaded) "$txt (${rows.size})" else txt)
                    },
                )
                FilterChip(
                    selected = filter == "superseded",
                    onClick = { onFilterChange("superseded") },
                    label = {
                        val txt = stringResource(R.string.thesis_st_superseded)
                        Text(if (filter == "superseded" && state.loaded) "$txt (${rows.size})" else txt)
                    },
                )
                FilterChip(
                    selected = filter == "all",
                    onClick = { onFilterChange("all") },
                    label = {
                        Text(
                            if (filter == "all" && state.loaded) {
                                stringResource(R.string.filter_all, rows.size)
                            } else {
                                stringResource(R.string.filter_all_plain)
                            },
                        )
                    },
                )
            }
        }
        if (!state.loaded && state.loadFailed) {
            item(key = "failed") { SectionFailedPlaceholder() }
        } else if (state.loaded) {
            if (state.loadFailed) {
                item(key = "stale") { StaleRefreshBanner() }
            }
            if (rows.isEmpty()) {
                item(key = "empty") {
                    EmptyStateBlock(
                        title = stringResource(R.string.theses_empty_title),
                        detail = stringResource(R.string.theses_empty_detail),
                    )
                }
            } else {
                items(rows, key = { it.id }) { thesis ->
                    ThesisCard(thesis = thesis, onRequestInvalidate = { onRequestInvalidate(thesis) })
                }
            }
        }
    }
}

@Composable
private fun ThesisCard(thesis: ResearchThesis, onRequestInvalidate: () -> Unit) {
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = thesis.code,
                    style = MaterialTheme.typography.titleMedium,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = thesisStatusLabel(thesis.status),
                    style = MaterialTheme.typography.labelMedium,
                    color = when (thesis.status) {
                        "active" -> MaterialTheme.colorScheme.primary
                        "invalidated" -> MaterialTheme.colorScheme.error
                        else -> MaterialTheme.colorScheme.onSurfaceVariant
                    },
                )
            }
            Text(
                text = stringResource(
                    R.string.thesis_updated_at,
                    AuditFormatters.formatTimestampShort(thesis.updatedAt),
                ),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            LabeledBodyBlock(stringResource(R.string.thesis_label_core), thesis.thesisSummary)
            LabeledBodyBlock(stringResource(R.string.thesis_label_bull), thesis.bullCase.orEmpty())
            LabeledBodyBlock(stringResource(R.string.thesis_label_premortem), thesis.bearPremortem)
            LabeledBodyBlock(stringResource(R.string.thesis_label_invalidation), thesis.invalidationCondition)

            if (thesis.status == "invalidated" && !thesis.invalidationReason.isNullOrBlank()) {
                Text(
                    text = stringResource(R.string.thesis_label_inv_reason, thesis.invalidationReason),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }

            if (thesis.status == "active") {
                Row(modifier = Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                    OutlinedButton(onClick = onRequestInvalidate) {
                        Text(stringResource(R.string.btn_invalidate_thesis))
                    }
                }
            }
        }
    }
}

@Composable
private fun LabeledBodyBlock(label: String, body: String) {
    if (body.isBlank()) return
    Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelMedium,
            fontWeight = FontWeight.SemiBold,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Text(text = body, style = MaterialTheme.typography.bodySmall)
    }
}

@Composable
private fun ForecastsSection(
    state: SectionLoadState<List<ResearchForecastWithEval>>,
    filter: String,
    symbolFilter: String,
    forecastLimit: Int,
    knownSymbols: List<String>,
    onFilterChange: (String) -> Unit,
    onSymbolFilterChange: (String) -> Unit,
    onExpandWindow: () -> Unit,
) {
    val rows = state.value
    val symbols = remember(rows, knownSymbols, symbolFilter) {
        val merged = LinkedHashSet<String>()
        merged.addAll(knownSymbols)
        rows.forEach { merged.add(it.forecast.code) }
        if (symbolFilter != "all" && symbolFilter.isNotBlank()) merged.add(symbolFilter)
        merged.sorted()
    }

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        item(key = "filters") {
            Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .horizontalScroll(rememberScrollState()),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    FilterChip(
                        selected = filter == "all",
                        onClick = { onFilterChange("all") },
                        label = {
                            Text(
                                if (filter == "all" && state.loaded) {
                                    stringResource(R.string.filter_all, rows.size)
                                } else {
                                    stringResource(R.string.filter_all_plain)
                                },
                            )
                        },
                    )
                    FilterChip(
                        selected = filter == "open",
                        onClick = { onFilterChange("open") },
                        label = {
                            val txt = stringResource(R.string.fc_st_open)
                            Text(if (filter == "open" && state.loaded) "$txt (${rows.size})" else txt)
                        },
                    )
                    FilterChip(
                        selected = filter == "settled",
                        onClick = { onFilterChange("settled") },
                        label = {
                            val txt = stringResource(R.string.fc_st_settled)
                            Text(if (filter == "settled" && state.loaded) "$txt (${rows.size})" else txt)
                        },
                    )
                    FilterChip(
                        selected = filter == "abstained_insufficient_data",
                        onClick = { onFilterChange("abstained_insufficient_data") },
                        label = {
                            val txt = stringResource(R.string.fc_st_abstained)
                            Text(if (filter == "abstained_insufficient_data" && state.loaded) "$txt (${rows.size})" else txt)
                        },
                    )
                    FilterChip(
                        selected = filter == "voided",
                        onClick = { onFilterChange("voided") },
                        label = {
                            val txt = stringResource(R.string.fc_st_voided)
                            Text(if (filter == "voided" && state.loaded) "$txt (${rows.size})" else txt)
                        },
                    )
                }
                if (symbols.isNotEmpty()) {
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .horizontalScroll(rememberScrollState()),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        FilterChip(
                            selected = symbolFilter == "all",
                            onClick = { onSymbolFilterChange("all") },
                            label = { Text(stringResource(R.string.filter_all_plain)) },
                        )
                        symbols.forEach { sym ->
                            FilterChip(
                                selected = symbolFilter == sym,
                                onClick = { onSymbolFilterChange(sym) },
                                label = { Text(sym.removePrefix("US.")) },
                            )
                        }
                    }
                }
                if (state.loaded) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = stringResource(R.string.forecasts_window_note, forecastLimit, rows.size),
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.weight(1f),
                        )
                        if (rows.size >= forecastLimit && forecastLimit < UiState.MAX_FORECAST_WINDOW) {
                            OutlinedButton(onClick = onExpandWindow) {
                                Text(stringResource(R.string.btn_expand_forecast_window, UiState.MAX_FORECAST_WINDOW))
                            }
                        }
                    }
                }
            }
        }
        if (!state.loaded && state.loadFailed) {
            item(key = "failed") { SectionFailedPlaceholder() }
        } else if (state.loaded) {
            if (state.loadFailed) {
                item(key = "stale") { StaleRefreshBanner() }
            }
            if (rows.isEmpty()) {
                item(key = "empty") {
                    EmptyStateBlock(
                        title = stringResource(R.string.forecasts_empty_title),
                        detail = stringResource(R.string.forecasts_empty_detail),
                    )
                }
            } else {
                items(rows, key = { it.forecast.id }) { row ->
                    ForecastCard(row)
                }
            }
        }
    }
}

@Composable
private fun ForecastCard(row: ResearchForecastWithEval) {
    val f = row.forecast
    val ev = row.evaluation
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = "${f.code} · ${stringResource(R.string.horizon_short, f.horizonTradingDays)}",
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = forecastStatusLabel(f.forecastStatus),
                    style = MaterialTheme.typography.labelMedium,
                    color = when (f.forecastStatus) {
                        "settled" -> MaterialTheme.colorScheme.primary
                        "abstained_insufficient_data" -> MaterialTheme.colorScheme.secondary
                        "voided" -> MaterialTheme.colorScheme.error
                        else -> MaterialTheme.colorScheme.onSurfaceVariant
                    },
                )
            }

            Text(
                text = stringResource(R.string.fc_window_line, f.startTradingDate, f.dueTradingDate),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            if (!f.entryRawClose.isNullOrBlank() || !f.spyEntryRawClose.isNullOrBlank()) {
                Text(
                    text = stringResource(
                        R.string.fc_entry_closes,
                        f.entryRawClose?.ifBlank { "—" } ?: "—",
                        f.spyEntryRawClose?.ifBlank { "—" } ?: "—",
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }

            if (f.forecastStatus == "abstained_insufficient_data") {
                Text(
                    text = stringResource(
                        R.string.fc_abstain_banner,
                        f.abstainReason?.ifBlank { "—" } ?: "—",
                    ),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.secondary,
                )
            } else {
                Text(
                    text = stringResource(
                        R.string.fc_prob_line,
                        AuditFormatters.formatUnitRatioPct(f.probOutperformSpy, maxFractionDigits = 0),
                        probBasisLabel(f.probBasis),
                    ),
                    style = MaterialTheme.typography.bodySmall,
                    fontWeight = FontWeight.Medium,
                )
                if (!f.p10ExcessPct.isNullOrBlank() && !f.p50ExcessPct.isNullOrBlank() && !f.p90ExcessPct.isNullOrBlank()) {
                    Text(
                        text = stringResource(
                            R.string.fc_interval_line,
                            AuditFormatters.formatSignedPctPoints(f.p10ExcessPct, scale = 1),
                            AuditFormatters.formatSignedPctPoints(f.p50ExcessPct, scale = 1),
                            AuditFormatters.formatSignedPctPoints(f.p90ExcessPct, scale = 1),
                            intervalAnchorLabel(f.intervalAnchor),
                        ),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }

            if (f.forecastStatus == "open" && !f.pendingReason.isNullOrBlank()) {
                Text(
                    text = pendingReasonLabel(f.pendingReason),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.secondary,
                )
            }

            if (f.forecastStatus == "voided" && !f.voidReason.isNullOrBlank()) {
                Text(
                    text = voidReasonLabel(f.voidReason),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }

            if (ev != null) {
                EvaluationReceiptBlock(ev)
            }
        }
    }
}

@Composable
private fun EvaluationReceiptBlock(ev: ResearchEvaluation) {
    Surface(
        tonalElevation = 2.dp,
        shape = MaterialTheme.shapes.small,
        modifier = Modifier.fillMaxWidth(),
    ) {
        Column(modifier = Modifier.padding(10.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            val outcomeLabel = if (ev.outcome == 1) {
                stringResource(R.string.fc_eval_outcome_win)
            } else {
                stringResource(R.string.fc_eval_outcome_loss)
            }
            Text(
                text = stringResource(
                    R.string.fc_eval_header,
                    outcomeLabel,
                    AuditFormatters.formatScore4(ev.brierScore),
                ),
                style = MaterialTheme.typography.labelMedium,
                fontWeight = FontWeight.SemiBold,
                color = if (ev.outcome == 1) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.secondary,
            )
            Text(
                text = stringResource(
                    R.string.fc_eval_returns,
                    AuditFormatters.formatSignedPctPoints(ev.stockReturnPct),
                    AuditFormatters.formatSignedPctPoints(ev.spyReturnPct),
                    AuditFormatters.formatSignedPctPoints(ev.excessReturnVsSpy),
                    ev.rehabCutoffDate.ifBlank { ev.dueTradingDate },
                ),
                style = MaterialTheme.typography.bodySmall,
            )
            if (ev.derivedAdjStartClose.isNotBlank() && ev.derivedAdjEndClose.isNotBlank()) {
                Text(
                    text = stringResource(
                        R.string.fc_eval_closes_detail,
                        ev.derivedAdjStartClose,
                        ev.derivedAdjEndClose,
                        ev.rawStartClose.ifBlank { "—" },
                        ev.rawEndClose.ifBlank { "—" },
                        ev.spyDerivedAdjStartClose.ifBlank { "—" },
                        ev.spyDerivedAdjEndClose.ifBlank { "—" },
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}

@Composable
private fun LessonsSection(
    state: SectionLoadState<List<ResearchLesson>>,
    filter: String,
    onFilterChange: (String) -> Unit,
    onRequestApprove: (ResearchLesson) -> Unit,
) {
    val rows = state.value

    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        item(key = "banner") {
            Card(
                modifier = Modifier.fillMaxWidth(),
                colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
            ) {
                Text(
                    text = stringResource(R.string.lessons_governance_banner),
                    style = MaterialTheme.typography.bodySmall,
                    modifier = Modifier.padding(12.dp),
                )
            }
        }
        item(key = "lesson-filters") {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .horizontalScroll(rememberScrollState()),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                FilterChip(
                    selected = filter == "all",
                    onClick = { onFilterChange("all") },
                    label = {
                        Text(
                            if (filter == "all" && state.loaded) {
                                stringResource(R.string.filter_all, rows.size)
                            } else {
                                stringResource(R.string.filter_all_plain)
                            },
                        )
                    },
                )
                FilterChip(
                    selected = filter == "candidate_unvalidated",
                    onClick = { onFilterChange("candidate_unvalidated") },
                    label = {
                        val txt = stringResource(R.string.lesson_st_candidate)
                        Text(if (filter == "candidate_unvalidated" && state.loaded) "$txt (${rows.size})" else txt)
                    },
                )
                FilterChip(
                    selected = filter == "approved_heuristic",
                    onClick = { onFilterChange("approved_heuristic") },
                    label = {
                        val txt = stringResource(R.string.lesson_st_approved)
                        Text(if (filter == "approved_heuristic" && state.loaded) "$txt (${rows.size})" else txt)
                    },
                )
                FilterChip(
                    selected = filter == "episodic_case",
                    onClick = { onFilterChange("episodic_case") },
                    label = {
                        val txt = stringResource(R.string.lesson_st_episodic)
                        Text(if (filter == "episodic_case" && state.loaded) "$txt (${rows.size})" else txt)
                    },
                )
            }
        }
        if (!state.loaded && state.loadFailed) {
            item(key = "failed") { SectionFailedPlaceholder() }
        } else if (state.loaded) {
            if (state.loadFailed) {
                item(key = "stale") { StaleRefreshBanner() }
            }
            if (rows.isEmpty()) {
                item(key = "empty") {
                    EmptyStateBlock(
                        title = stringResource(R.string.lessons_empty_title),
                        detail = stringResource(R.string.lessons_empty_detail),
                    )
                }
            } else {
                items(rows, key = { it.id }) { lesson ->
                    LessonCard(lesson = lesson, onRequestApprove = { onRequestApprove(lesson) })
                }
            }
        }
    }
}

@Composable
private fun LessonCard(lesson: ResearchLesson, onRequestApprove: () -> Unit) {
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(modifier = Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = stringResource(R.string.horizon_short, lesson.horizonTradingDays),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Text(
                    text = lessonGovernanceLabel(lesson.governanceStatus),
                    style = MaterialTheme.typography.labelSmall,
                    color = when (lesson.governanceStatus) {
                        "approved_heuristic" -> MaterialTheme.colorScheme.primary
                        "candidate_unvalidated" -> MaterialTheme.colorScheme.secondary
                        "rejected" -> MaterialTheme.colorScheme.error
                        else -> MaterialTheme.colorScheme.onSurfaceVariant
                    },
                )
            }

            Text(text = lesson.summary, style = MaterialTheme.typography.bodySmall)

            Text(
                text = stringResource(
                    R.string.lesson_in_sample_meta,
                    lesson.nEff,
                    lesson.nRaw,
                    AuditFormatters.formatSignedScore4(lesson.inSampleBssFixed),
                    lesson.windowStartDate?.ifBlank { "—" } ?: "—",
                    lesson.windowEndDate?.ifBlank { "—" } ?: "—",
                ),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            if (lesson.holdoutNEff > 0 || !lesson.holdoutBssFixed.isNullOrBlank()) {
                Text(
                    text = stringResource(
                        R.string.lesson_holdout_meta,
                        lesson.holdoutNEff,
                        AuditFormatters.formatSignedScore4(lesson.holdoutBssFixed),
                        lesson.holdoutWindowStart?.ifBlank { "—" } ?: "—",
                        lesson.holdoutWindowEnd?.ifBlank { "—" } ?: "—",
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.primary,
                )
            }

            if (!lesson.approvalNote.isNullOrBlank()) {
                Text(
                    text = stringResource(R.string.lesson_approval_note, lesson.approvalNote),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }

            if (lesson.governanceStatus == "candidate_unvalidated") {
                Row(modifier = Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                    OutlinedButton(onClick = onRequestApprove) {
                        Text(stringResource(R.string.btn_approve_lesson))
                    }
                }
            }
        }
    }
}

@Composable
private fun EmptyStateBlock(title: String, detail: String) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 32.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text(title, style = MaterialTheme.typography.titleMedium)
        Spacer(Modifier.height(6.dp))
        Text(
            detail,
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

@Composable
private fun InvalidateThesisDialog(
    thesis: ResearchThesis,
    onDismiss: () -> Unit,
    onConfirm: (String, RecoveryThesisInput?, (ApiError?) -> Unit) -> Unit,
) {
    var reason by remember(thesis.id) { mutableStateOf("") }
    var withRecovery by remember(thesis.id) { mutableStateOf(false) }
    var recSummary by remember(thesis.id) { mutableStateOf("") }
    var recPremortem by remember(thesis.id) { mutableStateOf("") }
    var recInvalidation by remember(thesis.id) { mutableStateOf("") }
    var blankErr by remember(thesis.id) { mutableStateOf(false) }
    var recoveryErr by remember(thesis.id) { mutableStateOf(false) }
    var apiErr by remember(thesis.id) { mutableStateOf<ApiError?>(null) }
    var submitting by remember(thesis.id) { mutableStateOf(false) }

    AlertDialog(
        onDismissRequest = { if (!submitting) onDismiss() },
        title = { Text(stringResource(R.string.dialog_invalidate_title, thesis.code)) },
        text = {
            Column(
                modifier = Modifier.verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Text(
                    text = stringResource(R.string.dialog_invalidate_notice),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = reason,
                    onValueChange = {
                        reason = it
                        blankErr = false
                    },
                    label = { Text(stringResource(R.string.label_invalidate_reason)) },
                    modifier = Modifier.fillMaxWidth(),
                    minLines = 2,
                )
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier.fillMaxWidth(),
                ) {
                    Checkbox(
                        checked = withRecovery,
                        onCheckedChange = {
                            withRecovery = it
                            recoveryErr = false
                        },
                    )
                    Text(
                        text = stringResource(R.string.dialog_recovery_toggle),
                        style = MaterialTheme.typography.bodySmall,
                    )
                }
                if (withRecovery) {
                    OutlinedTextField(
                        value = recSummary,
                        onValueChange = {
                            recSummary = it
                            recoveryErr = false
                        },
                        label = { Text(stringResource(R.string.label_recovery_summary)) },
                        modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = recPremortem,
                        onValueChange = {
                            recPremortem = it
                            recoveryErr = false
                        },
                        label = { Text(stringResource(R.string.label_recovery_premortem)) },
                        modifier = Modifier.fillMaxWidth(),
                    )
                    OutlinedTextField(
                        value = recInvalidation,
                        onValueChange = {
                            recInvalidation = it
                            recoveryErr = false
                        },
                        label = { Text(stringResource(R.string.label_recovery_invalidation)) },
                        modifier = Modifier.fillMaxWidth(),
                    )
                }
                if (blankErr) {
                    Text(
                        text = stringResource(R.string.err_invalidate_reason_required),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }
                if (recoveryErr) {
                    Text(
                        text = stringResource(R.string.err_recovery_fields_required),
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
                    if (reason.isBlank()) {
                        blankErr = true
                        return@Button
                    }
                    val recovery = if (withRecovery) {
                        if (recSummary.isBlank() || recPremortem.isBlank() || recInvalidation.isBlank()) {
                            recoveryErr = true
                            return@Button
                        }
                        RecoveryThesisInput(
                            code = thesis.code,
                            thesisSummary = recSummary.trim(),
                            bearPremortem = recPremortem.trim(),
                            invalidationCondition = recInvalidation.trim(),
                        )
                    } else {
                        null
                    }
                    submitting = true
                    apiErr = null
                    onConfirm(reason.trim(), recovery) { err ->
                        submitting = false
                        apiErr = err
                    }
                },
            ) {
                Text(stringResource(if (submitting) R.string.btn_saving else R.string.btn_invalidate_thesis))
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
private fun ApproveLessonDialog(
    lesson: ResearchLesson,
    onDismiss: () -> Unit,
    onConfirm: (String, (ApiError?) -> Unit) -> Unit,
) {
    var note by remember(lesson.id) { mutableStateOf("") }
    var apiErr by remember(lesson.id) { mutableStateOf<ApiError?>(null) }
    var submitting by remember(lesson.id) { mutableStateOf(false) }

    AlertDialog(
        onDismissRequest = { if (!submitting) onDismiss() },
        title = { Text(stringResource(R.string.dialog_approve_lesson_title, lesson.horizonTradingDays)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(
                    text = stringResource(R.string.dialog_approve_lesson_notice),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Text(text = lesson.summary, style = MaterialTheme.typography.bodySmall)
                OutlinedTextField(
                    value = note,
                    onValueChange = { note = it },
                    label = { Text(stringResource(R.string.label_approve_note)) },
                    modifier = Modifier.fillMaxWidth(),
                )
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
                    submitting = true
                    apiErr = null
                    onConfirm(note.trim()) { err ->
                        submitting = false
                        apiErr = err
                    }
                },
            ) {
                Text(stringResource(if (submitting) R.string.btn_saving else R.string.btn_approve_lesson))
            }
        },
        dismissButton = {
            TextButton(enabled = !submitting, onClick = onDismiss) {
                Text(stringResource(R.string.btn_cancel))
            }
        },
    )
}

// ---- 双语枚举标签映射（杜绝在 UI 直接展示机器 snake_case 枚举值，U7） ----

@Composable
internal fun settlementSpecLabel(spec: String?): String = when (spec) {
    "us_rth_close_v1" -> stringResource(R.string.spec_us_rth_close_v1)
    else -> stringResource(R.string.spec_other)
}

@Composable
internal fun thesisStatusLabel(status: String?): String = when (status) {
    "active" -> stringResource(R.string.thesis_st_active)
    "invalidated" -> stringResource(R.string.thesis_st_invalidated)
    "superseded" -> stringResource(R.string.thesis_st_superseded)
    else -> stringResource(R.string.thesis_st_other)
}

@Composable
internal fun thesisActionLabel(action: String?): String = when (action) {
    "maintain" -> stringResource(R.string.thesis_act_maintain)
    "update" -> stringResource(R.string.thesis_act_update)
    "invalidate" -> stringResource(R.string.thesis_act_invalidate)
    else -> stringResource(R.string.thesis_st_other)
}

@Composable
internal fun forecastStatusLabel(status: String?): String = when (status) {
    "open" -> stringResource(R.string.fc_st_open)
    "settled" -> stringResource(R.string.fc_st_settled)
    "abstained_insufficient_data" -> stringResource(R.string.fc_st_abstained)
    "voided" -> stringResource(R.string.fc_st_voided)
    "quantified" -> stringResource(R.string.fc_st_quantified)
    else -> stringResource(R.string.fc_st_other)
}

@Composable
internal fun probBasisLabel(basis: String?): String = when (basis) {
    "subjective_prior_adjustment" -> stringResource(R.string.fc_basis_subjective)
    "unverified_neutral_default" -> stringResource(R.string.fc_basis_neutral)
    "insufficient_to_quantify" -> stringResource(R.string.fc_basis_insufficient)
    else -> stringResource(R.string.fc_basis_other)
}

@Composable
internal fun intervalAnchorLabel(anchor: String?): String = when (anchor) {
    "rv20_parametric_scale_unverified" -> stringResource(R.string.fc_anchor_rv20)
    else -> stringResource(R.string.fc_anchor_other)
}

@Composable
internal fun pendingReasonLabel(reason: String?): String = when (reason) {
    "missing_due_regular_close" -> stringResource(R.string.fc_pending_missing_close)
    else -> stringResource(R.string.fc_pending_generic)
}

@Composable
internal fun voidReasonLabel(reason: String?): String = when (reason) {
    "delisted_without_terminal_close" -> stringResource(R.string.fc_void_delisted)
    "halted_beyond_10_trading_days_past_due" -> stringResource(R.string.fc_void_halted)
    "unresolved_upstream_corporate_action" -> stringResource(R.string.fc_void_corp_action)
    else -> stringResource(R.string.fc_void_other)
}

@Composable
internal fun lessonGovernanceLabel(status: String?): String = when (status) {
    "episodic_case" -> stringResource(R.string.lesson_st_episodic)
    "candidate_unvalidated" -> stringResource(R.string.lesson_st_candidate)
    "approved_heuristic" -> stringResource(R.string.lesson_st_approved)
    "rejected" -> stringResource(R.string.lesson_st_rejected)
    else -> stringResource(R.string.lesson_st_other)
}
