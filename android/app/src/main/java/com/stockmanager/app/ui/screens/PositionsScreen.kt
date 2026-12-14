package com.stockmanager.app.ui.screens

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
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
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LocalContentColor
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.stockmanager.app.R
import com.stockmanager.app.data.OpendState
import com.stockmanager.app.data.PositionItem
import com.stockmanager.app.data.PositionsEnvelope
import com.stockmanager.app.data.ResearchContext
import com.stockmanager.app.data.ResearchForecastWithEval
import com.stockmanager.app.data.ResearchItem
import com.stockmanager.app.data.ResearchThesis
import com.stockmanager.app.data.Rule
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.SectionLoadState
import com.stockmanager.app.ui.localizeApiError
import com.stockmanager.app.ui.qotMarketStateLabel
import com.stockmanager.app.ui.theme.LossRed
import com.stockmanager.app.ui.theme.ProfitGreen
import java.math.BigDecimal
import java.math.RoundingMode
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter

/**
 * 持仓页：
 * - 默认展示真实账户只读持仓（GET /api/v1/research/context，含 USD 资金、总敞口倍数、口径说明与两套权重）；
 * - 顶部提供「真实 / 模拟」切换芯片与美股实时盘口时段标签；
 * - 点击任意持仓卡片即可弹出「个股 360° 决策全景卡」，聚合展示该标的的仓位、确定性价格规则、生效论点与最新 5D/21D/63D 预测，并保留完整 SectionLoadState 加载/失败/缓存时间语义（U4）。
 */
@Composable
fun PositionsScreen(
    connectionKey: String,
    researchContext: ResearchContext?,
    researchRateLimited: Boolean,
    paperEnv: PositionsEnvelope?,
    opendState: OpendState?,
    rules: List<Rule>,
    holdingResearchCode: String?,
    holdingResearchLoading: Boolean,
    holdingResearchUpdatedAt: String?,
    thesesState: SectionLoadState<List<ResearchThesis>>,
    forecastsState: SectionLoadState<List<ResearchForecastWithEval>>,
    onLoadHoldingResearch: (String) -> Unit,
    onAddRule: (String, String, String, String, (ApiError?) -> Unit) -> Unit,
    onTriggerDailyReport: (String, Int, (ApiError?) -> Unit) -> Unit,
) {
    // 0 = 真实账户只读（默认），1 = 模拟账户
    var mode by remember { mutableIntStateOf(0) }
    var selectedCode by remember(connectionKey) { mutableStateOf<String?>(null) }
    var planTargetCode by remember(connectionKey) { mutableStateOf<String?>(null) }

    Column(Modifier.fillMaxSize()) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 16.dp, vertical = 6.dp),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                FilterChip(
                    selected = mode == 0,
                    onClick = { mode = 0 },
                    label = { Text(stringResource(R.string.positions_mode_real)) },
                )
                FilterChip(
                    selected = mode == 1,
                    onClick = { mode = 1 },
                    label = { Text(stringResource(R.string.positions_mode_paper)) },
                )
            }
            opendState?.let { st ->
                Surface(
                    color = MaterialTheme.colorScheme.secondaryContainer,
                    shape = MaterialTheme.shapes.extraSmall,
                ) {
                    Text(
                        text = "${stringResource(R.string.sys_mkt_us)}: ${qotMarketStateLabel(st.marketUs)}",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSecondaryContainer,
                        modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp),
                    )
                }
            }
        }

        if (mode == 0) {
            RealPositionsBody(
                ctx = researchContext,
                rateLimited = researchRateLimited,
                onSelectSymbol = { code -> selectedCode = code },
            )
        } else {
            PaperPositionsBody(
                env = paperEnv,
                onSelectSymbol = { code -> selectedCode = code },
            )
        }
    }

    selectedCode?.let { symbol ->
        LaunchedEffect(symbol, connectionKey) {
            onLoadHoldingResearch(symbol)
        }
        val matchesSymbol = holdingResearchCode == symbol
        val effectiveThesesState = if (matchesSymbol) thesesState else SectionLoadState(emptyList())
        val effectiveForecastsState = if (matchesSymbol) forecastsState else SectionLoadState(emptyList())
        Holding360Dialog(
            code = symbol,
            realItem = researchContext?.items.orEmpty().firstOrNull { it.code == symbol },
            paperItem = paperEnv?.items.orEmpty().firstOrNull { it.code == symbol },
            symbolRules = rules.filter { it.code == symbol },
            researchLoading = holdingResearchLoading || !matchesSymbol,
            researchUpdatedAt = if (matchesSymbol) holdingResearchUpdatedAt else null,
            thesesState = effectiveThesesState,
            forecastsState = effectiveForecastsState,
            onRetryResearch = { onLoadHoldingResearch(symbol) },
            onDismiss = { selectedCode = null },
            onRequestNewPlan = { planTargetCode = symbol },
            onTriggerDailyReport = onTriggerDailyReport,
        )
    }

    planTargetCode?.let { targetCode ->
        AddRuleDialog(
            initialCode = targetCode,
            onDismiss = { planTargetCode = null },
            onAdd = onAddRule,
        )
    }
}

private fun latestForecastsByHorizon(
    all: List<ResearchForecastWithEval>,
    code: String,
): List<ResearchForecastWithEval> = all
    .asSequence()
    .filter { it.forecast.code == code }
    .groupBy { it.forecast.horizonTradingDays }
    .values
    .mapNotNull { rows -> rows.maxByOrNull { it.forecast.createdAt } }
    .sortedBy { it.forecast.horizonTradingDays }

@Composable
private fun RealPositionsBody(
    ctx: ResearchContext?,
    rateLimited: Boolean,
    onSelectSymbol: (String) -> Unit,
) {
    if (ctx == null) {
        EmptyHint(
            title = stringResource(R.string.real_positions_empty_title),
            detail = stringResource(R.string.real_positions_empty_detail),
        )
        return
    }
    val items = ctx.items.orEmpty()
    LazyColumn(
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(horizontal = 16.dp, vertical = 8.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        item(key = "funds") {
            RealFundsSummaryCard(ctx, rateLimited)
        }
        if (items.isEmpty()) {
            item(key = "flat") {
                EmptyHint(
                    title = stringResource(R.string.real_us_empty_title),
                    detail = stringResource(R.string.real_us_empty_detail),
                )
            }
        } else {
            items(items, key = { it.code }) { item ->
                RealPositionCard(p = item, onClick = { onSelectSymbol(item.code) })
            }
        }
    }
}

@Composable
private fun RealFundsSummaryCard(ctx: ResearchContext, rateLimited: Boolean) {
    val ccy = ctx.funds.currency ?: "USD"
    val exposure = AuditFormatters.computeGrossExposureMultiplier(
        marketVal = ctx.funds.marketVal,
        totalAssets = ctx.funds.totalAssets,
    )
    val scopeNote = buildList {
        if (ctx.holdingsCoverage.status.isNotBlank()) {
            add(stringResource(R.string.coverage_us_item, coverageStatusLabel(ctx.holdingsCoverage.status)))
        }
        if (ctx.valuationCoverage.isNotBlank()) {
            add(stringResource(R.string.coverage_val_item, coverageStatusLabel(ctx.valuationCoverage)))
        }
        if (ctx.priceTimeQuality.isNotBlank()) {
            add(stringResource(R.string.coverage_quote_time_item, coverageStatusLabel(ctx.priceTimeQuality)))
        }
    }.joinToString(" · ")

    Card(
        modifier = Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceVariant),
    ) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    text = stringResource(R.string.real_account_badge, ctx.trdEnv, ctx.accType, ccy),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                ctx.holdingsRetrievedAt?.let { ts ->
                    Text(
                        text = fmtLocalTime(ts),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                MetricCol(stringResource(R.string.funds_nav), ctx.funds.totalAssets ?: "—")
                MetricCol(stringResource(R.string.funds_market_val), ctx.funds.marketVal ?: "—")
                MetricCol(stringResource(R.string.funds_cash_usd), ctx.funds.cash ?: "—")
                if (exposure != null) {
                    MetricCol(stringResource(R.string.funds_gross_exposure), exposure)
                }
            }
            if (ctx.funds.currencyBasis.isNotBlank() || ctx.funds.cashBasis.isNotBlank()) {
                Text(
                    text = stringResource(
                        R.string.funds_basis_line,
                        fundsCurrencyBasisLabel(ctx.funds.currencyBasis),
                        fundsCashBasisLabel(ctx.funds.cashBasis),
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (scopeNote.isNotBlank()) {
                Text(
                    text = stringResource(R.string.real_coverage_line, scopeNote),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (ctx.status == "partial" || ctx.valuationCoverage == "partial") {
                Text(
                    text = stringResource(R.string.real_partial_warning),
                    style = MaterialTheme.typography.labelSmall,
                    color = Color(0xFF6B5300),
                )
            }
            if (rateLimited) {
                Text(
                    text = stringResource(R.string.real_positions_rate_limited),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}

@Composable
private fun MetricCol(label: String, value: String) {
    Column {
        Text(label, style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        Text(value, style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.Medium)
    }
}

@Composable
private fun RealPositionCard(p: ResearchItem, onClick: () -> Unit) {
    val plColor = when {
        p.plValue == null -> LocalContentColor.current
        p.plValue.startsWith("-") -> LossRed
        else -> ProfitGreen
    }
    Card(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick),
    ) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(
                Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Column(Modifier.weight(1f)) {
                    Text(p.name.ifEmpty { p.code }, style = MaterialTheme.typography.titleMedium)
                    Row(
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(p.code, style = MaterialTheme.typography.bodySmall)
                        if (p.instrumentType.isNotBlank()) {
                            Text(
                                text = "· ${instrumentTypeLabel(p.instrumentType)}",
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                        if (p.side == "SHORT") {
                            Text(
                                stringResource(R.string.position_side_short),
                                style = MaterialTheme.typography.bodySmall,
                                color = LossRed,
                            )
                        }
                    }
                }
                Column(horizontalAlignment = Alignment.End) {
                    Text(p.currentPrice, style = MaterialTheme.typography.titleMedium)
                    Text(
                        fmtRatioPercent(p.plRatio),
                        style = MaterialTheme.typography.bodyMedium,
                        color = plColor,
                    )
                }
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                Text(
                    stringResource(R.string.position_qty_cost, p.qty, p.costPrice ?: "—"),
                    style = MaterialTheme.typography.bodySmall,
                )
                Text(fmtSigned(p.plValue), style = MaterialTheme.typography.bodySmall, color = plColor)
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                Text(
                    stringResource(R.string.real_position_mv, p.marketValue ?: "—", p.currency),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Text(
                    stringResource(
                        R.string.real_position_weights,
                        fmtWeightPercent(p.portfolioWeight),
                        fmtWeightPercent(p.usBookWeight),
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            Text(
                text = stringResource(R.string.position_tap_360),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.primary,
            )
        }
    }
}

@Composable
private fun PaperPositionsBody(
    env: PositionsEnvelope?,
    onSelectSymbol: (String) -> Unit,
) {
    if (env == null) {
        EmptyHint(
            title = stringResource(R.string.positions_empty_title),
            detail = stringResource(R.string.positions_empty_detail),
        )
        return
    }
    Column(Modifier.fillMaxSize()) {
        Text(
            stringResource(R.string.position_account_label, env.accountId, env.trdEnv),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.padding(horizontal = 16.dp, vertical = 4.dp),
        )
        if (env.stale) {
            SnapshotBanner(env.retrievedAt)
        }
        if (env.items.isEmpty()) {
            EmptyHint(
                title = stringResource(R.string.positions_flat_title),
                detail = stringResource(R.string.positions_flat_detail),
            )
            return@Column
        }
        LazyColumn(
            modifier = Modifier
                .fillMaxSize()
                .padding(horizontal = 16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            items(env.items, key = { it.code }) { p ->
                PositionCard(p = p, onClick = { onSelectSymbol(p.code) })
            }
        }
    }
}

/** 离线快照黄色警示：诚实新鲜度——显示快照的原始取数时间，绝不冒充现在。 */
@Composable
private fun SnapshotBanner(retrievedAt: String) {
    Text(
        stringResource(R.string.positions_snapshot_banner, fmtLocalTime(retrievedAt)),
        style = MaterialTheme.typography.bodySmall,
        color = Color(0xFF6B5300),
        modifier = Modifier
            .fillMaxWidth()
            .background(Color(0xFFFFE08A))
            .padding(horizontal = 16.dp, vertical = 8.dp),
    )
}

@Composable
private fun PositionCard(p: PositionItem, onClick: () -> Unit) {
    val plColor = when {
        p.plValue == null -> LocalContentColor.current
        p.plValue.startsWith("-") -> LossRed
        else -> ProfitGreen
    }
    Card(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick),
    ) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(
                Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Column {
                    Text(p.name.ifEmpty { p.code }, style = MaterialTheme.typography.titleMedium)
                    Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        Text(p.code, style = MaterialTheme.typography.bodySmall)
                        if (p.side == "SHORT") {
                            Text(
                                stringResource(R.string.position_side_short),
                                style = MaterialTheme.typography.bodySmall,
                                color = LossRed,
                            )
                        }
                    }
                }
                Column(horizontalAlignment = Alignment.End) {
                    Text(p.currentPrice, style = MaterialTheme.typography.titleMedium)
                    Text(
                        fmtRatioPercent(p.plRatio),
                        style = MaterialTheme.typography.bodyMedium,
                        color = plColor,
                    )
                }
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
                Text(
                    stringResource(R.string.position_qty_cost, p.qty, p.costPrice ?: "—"),
                    style = MaterialTheme.typography.bodySmall,
                )
                Text(fmtSigned(p.plValue), style = MaterialTheme.typography.bodySmall, color = plColor)
            }
            Text(
                text = stringResource(R.string.position_tap_360),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.primary,
            )
        }
    }
}

@Composable
private fun Holding360Dialog(
    code: String,
    realItem: ResearchItem?,
    paperItem: PositionItem?,
    symbolRules: List<Rule>,
    researchLoading: Boolean,
    researchUpdatedAt: String?,
    thesesState: SectionLoadState<List<ResearchThesis>>,
    forecastsState: SectionLoadState<List<ResearchForecastWithEval>>,
    onRetryResearch: () -> Unit,
    onDismiss: () -> Unit,
    onRequestNewPlan: () -> Unit,
    onTriggerDailyReport: (String, Int, (ApiError?) -> Unit) -> Unit,
) {
    val isUsSymbol = code.startsWith("US.")
    var reportBusy by remember(code) { mutableStateOf(false) }
    var reportQueued by remember(code) { mutableStateOf(false) }
    var reportErr by remember(code) { mutableStateOf<ApiError?>(null) }
    val activeThesis = thesesState.value.firstOrNull { it.code == code && it.status == "active" }
    val symbolForecasts = latestForecastsByHorizon(forecastsState.value, code)

    AlertDialog(
        onDismissRequest = onDismiss,
        title = {
            Column {
                Text(stringResource(R.string.holding_360_title, code))
                val name = realItem?.name?.ifBlank { null } ?: paperItem?.name?.ifBlank { null }
                if (name != null) {
                    Text(
                        text = name,
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                realItem?.quoteAsOf?.takeIf { it.isNotBlank() }?.let { ts ->
                    Text(
                        text = stringResource(R.string.holding_360_quote_asof, fmtLocalTime(ts)),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }

                // 快捷纪律动作：设价格提醒 + 跑个股日报（美股）
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Button(onClick = onRequestNewPlan) {
                        Text(stringResource(R.string.holding_360_actions_plan))
                    }
                    if (isUsSymbol) {
                        OutlinedButton(
                            enabled = !reportBusy,
                            onClick = {
                                reportBusy = true
                                reportQueued = false
                                reportErr = null
                                onTriggerDailyReport(code, 30) { err ->
                                    reportBusy = false
                                    if (err == null) reportQueued = true else reportErr = err
                                }
                            },
                        ) {
                            Text(stringResource(R.string.holding_360_actions_report))
                        }
                    }
                }
                if (reportQueued) {
                    Text(
                        text = stringResource(R.string.holding_360_report_queued, code),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.primary,
                    )
                }
                reportErr?.let { err ->
                    Text(
                        text = stringResource(R.string.report_action_failed) + localizeApiError(err),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }

                HorizontalDivider()

                // 1. 纪律交易计划
                Text(
                    text = stringResource(R.string.holding_360_sec_plans, symbolRules.size),
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                )
                if (symbolRules.isEmpty()) {
                    Text(
                        text = stringResource(R.string.holding_360_no_plans),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                } else {
                    symbolRules.forEach { r ->
                        val dirLabel = stringResource(
                            if (r.direction == "below") R.string.rule_falls_below else R.string.rule_rises_above,
                            r.price,
                        )
                        Surface(
                            tonalElevation = 1.dp,
                            shape = MaterialTheme.shapes.small,
                            modifier = Modifier.fillMaxWidth(),
                        ) {
                            Column(Modifier.padding(8.dp), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                                Row(
                                    Modifier.fillMaxWidth(),
                                    horizontalArrangement = Arrangement.SpaceBetween,
                                    verticalAlignment = Alignment.CenterVertically,
                                ) {
                                    Text(
                                        text = dirLabel,
                                        style = MaterialTheme.typography.labelMedium,
                                        fontWeight = FontWeight.SemiBold,
                                        color = if (r.direction == "below") LossRed else ProfitGreen,
                                    )
                                    RuleMonitorBadge(r)
                                }
                                if (r.note.isNotBlank()) {
                                    Text(text = r.note, style = MaterialTheme.typography.bodySmall)
                                }
                            }
                        }
                    }
                }

                HorizontalDivider()

                // 2. 当前生效持仓论点（U4：严格区分加载中、首次失败、缓存刷新失败与真正成功为空）
                Text(
                    text = stringResource(R.string.holding_360_sec_thesis),
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                )
                when {
                    !thesesState.loaded && thesesState.loadFailed -> {
                        HoldingResearchFailedRow(onRetry = onRetryResearch)
                    }
                    !thesesState.loaded -> {
                        Text(
                            text = stringResource(R.string.holding_360_research_loading),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    else -> {
                        if (thesesState.loadFailed) {
                            HoldingResearchStaleRow(updatedAt = researchUpdatedAt, loading = researchLoading, onRetry = onRetryResearch)
                        }
                        if (activeThesis == null) {
                            Text(
                                text = stringResource(R.string.holding_360_no_thesis),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        } else {
                            Text(text = activeThesis.thesisSummary, style = MaterialTheme.typography.bodySmall)
                            if (!activeThesis.bullCase.isNullOrBlank()) {
                                Text(
                                    text = "${stringResource(R.string.thesis_label_bull)}: ${activeThesis.bullCase}",
                                    style = MaterialTheme.typography.bodySmall,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                            }
                            Text(
                                text = "${stringResource(R.string.thesis_label_premortem)}: ${activeThesis.bearPremortem}",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                            Text(
                                text = "${stringResource(R.string.thesis_label_invalidation)}: ${activeThesis.invalidationCondition}",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.error,
                            )
                        }
                    }
                }

                HorizontalDivider()

                // 3. 最新多期限概率预测（U4：严格区分加载中、首次失败、缓存刷新失败与真正成功为空）
                Text(
                    text = stringResource(R.string.holding_360_sec_forecasts),
                    style = MaterialTheme.typography.labelLarge,
                    fontWeight = FontWeight.SemiBold,
                )
                when {
                    !forecastsState.loaded && forecastsState.loadFailed -> {
                        HoldingResearchFailedRow(onRetry = onRetryResearch)
                    }
                    !forecastsState.loaded -> {
                        Text(
                            text = stringResource(R.string.holding_360_research_loading),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    else -> {
                        if (forecastsState.loadFailed) {
                            HoldingResearchStaleRow(updatedAt = researchUpdatedAt, loading = researchLoading, onRetry = onRetryResearch)
                        }
                        if (symbolForecasts.isEmpty()) {
                            Text(
                                text = stringResource(R.string.holding_360_no_forecasts),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        } else {
                            symbolForecasts.forEach { row ->
                                val f = row.forecast
                                val hTag = stringResource(R.string.horizon_short, f.horizonTradingDays)
                                val summary = if (f.forecastStatus == "abstained_insufficient_data") {
                                    "${forecastStatusLabel(f.forecastStatus)} (${f.abstainReason.orEmpty()})"
                                } else {
                                    "${AuditFormatters.formatUnitRatioPct(f.probOutperformSpy, maxFractionDigits = 0)} · ${forecastStatusLabel(f.forecastStatus)} (${f.startTradingDate}→${f.dueTradingDate})"
                                }
                                Text(text = "• $hTag: $summary", style = MaterialTheme.typography.bodySmall)
                            }
                        }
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
private fun HoldingResearchFailedRow(onRetry: () -> Unit) {
    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = Arrangement.SpaceBetween,
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            text = stringResource(R.string.holding_360_research_failed),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.error,
            modifier = Modifier.weight(1f),
        )
        TextButton(onClick = onRetry) {
            Text(stringResource(R.string.btn_retry_short))
        }
    }
}

@Composable
private fun HoldingResearchStaleRow(updatedAt: String?, loading: Boolean, onRetry: () -> Unit) {
    val label = if (!updatedAt.isNullOrBlank()) {
        stringResource(R.string.holding_360_research_stale_time, fmtLocalTime(updatedAt))
    } else {
        stringResource(R.string.holding_360_research_stale)
    }
    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = Arrangement.SpaceBetween,
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.error,
            modifier = Modifier.weight(1f),
        )
        TextButton(enabled = !loading, onClick = onRetry) {
            Text(stringResource(R.string.btn_retry_short))
        }
    }
}

@Composable
fun EmptyHint(title: String, detail: String) {
    Column(
        modifier = Modifier
            .fillMaxSize()
            .padding(32.dp),
        verticalArrangement = Arrangement.Center,
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text(title, style = MaterialTheme.typography.titleMedium)
        Spacer(Modifier.height(8.dp))
        Text(
            detail,
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

/**
 * 收益率小数字符串 → 百分比展示（"0.05" → "+5.00%"）。
 * 用 BigDecimal 移位而非 Double 乘法：展示层同样不引入二进制浮点。
 */
internal fun fmtRatioPercent(ratio: String?): String {
    if (ratio == null) return "—"
    return runCatching {
        val pct = BigDecimal(ratio).movePointRight(2).setScale(2, RoundingMode.HALF_EVEN)
        (if (pct.signum() >= 0) "+" else "") + pct.toPlainString() + "%"
    }.getOrDefault("—")
}

@Composable
private fun coverageStatusLabel(raw: String): String = when (raw) {
    "complete", "complete_for_scope" -> stringResource(R.string.cov_complete)
    "partial" -> stringResource(R.string.cov_partial)
    "unavailable" -> stringResource(R.string.cov_unavailable)
    "broker" -> stringResource(R.string.cov_broker_time)
    "unknown" -> stringResource(R.string.cov_unknown)
    else -> stringResource(R.string.cov_other)
}

@Composable
private fun fundsCurrencyBasisLabel(raw: String): String = when (raw) {
    "broker_usd_total" -> stringResource(R.string.basis_currency_usd)
    else -> stringResource(R.string.cov_other)
}

@Composable
private fun fundsCashBasisLabel(raw: String): String = when (raw) {
    "native_usd_cash" -> stringResource(R.string.basis_cash_native_usd)
    else -> stringResource(R.string.cov_other)
}

@Composable
private fun instrumentTypeLabel(raw: String): String = when (raw) {
    "equity" -> stringResource(R.string.inst_type_equity)
    "trust_fund" -> stringResource(R.string.inst_type_trust)
    else -> stringResource(R.string.cov_other)
}

/** 仓位权重小数字符串 → 无正号百分比（"0.1523" → "15.2%"）。 */
internal fun fmtWeightPercent(weight: String?): String {
    if (weight == null) return "—"
    return runCatching {
        val pct = BigDecimal(weight).movePointRight(2).setScale(1, RoundingMode.HALF_EVEN)
        pct.toPlainString() + "%"
    }.getOrDefault("—")
}

/** 盈亏金额展示：正数加 "+"；null → "—"。字符串原样保留，不经浮点。 */
internal fun fmtSigned(v: String?): String {
    if (v == null) return "—"
    return if (v.startsWith("-")) v else "+$v"
}

/** UTC RFC3339 → 本地时间短格式；解析失败时原样显示（诚实优先）。 */
internal fun fmtLocalTime(rfc3339: String): String = runCatching {
    DateTimeFormatter.ofPattern("MM-dd HH:mm")
        .withZone(ZoneId.systemDefault())
        .format(Instant.parse(rfc3339))
}.getOrDefault(rfc3339)
