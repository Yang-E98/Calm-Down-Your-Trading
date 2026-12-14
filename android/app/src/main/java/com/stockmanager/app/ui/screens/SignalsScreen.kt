package com.stockmanager.app.ui.screens

import androidx.appcompat.app.AppCompatDelegate
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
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
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.FilterChip
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.stockmanager.app.R
import com.stockmanager.app.data.WatchlistResponse
import com.stockmanager.app.data.WatchlistSignalRow
import com.stockmanager.app.ui.ApiError
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.SectionLoadState
import com.stockmanager.app.ui.localizeApiError
import com.stockmanager.app.ui.theme.LossRed
import com.stockmanager.app.ui.theme.ProfitGreen

/**
 * M5 Tab 1「预测表 / Signals」：
 * - 顶部常驻防误导护栏横幅（明确标注未校准 LLM 主观概率，严禁视为胜率或自动下单信号）；
 * - 支持按 全部 / 持仓 / 美股 / 新加坡 / 强买·买 / 卖·强卖 / 确认企稳回升 / 红旗·未知 筛选；
 * - 展示 6 态信号、跑赢 US.SPY 主观概率（21D/5D/63D）、实时现价与盘前涨跌、RTH 资金流口径及恐慌/安全状态；
 * - 点击任意行直接定位跳转到 Tab 2「理由表 / Why」对应标的卡片。
 */
@Composable
fun SignalsScreen(
    connectionKey: String,
    loading: Boolean,
    watchlistState: SectionLoadState<WatchlistResponse?>,
    onTriggerBaselineV3: ((ApiError?) -> Unit) -> Unit,
    onSelectSymbolForWhy: (String) -> Unit,
) {
    var filter by remember(connectionKey) { mutableStateOf("all") }
    var runBusy by remember(connectionKey) { mutableStateOf(false) }
    var runQueued by remember(connectionKey) { mutableStateOf(false) }
    var runError by remember(connectionKey) { mutableStateOf<ApiError?>(null) }

    val resp = watchlistState.value
    val allItems = resp?.items.orEmpty()
    val filtered = remember(allItems, filter) {
        allItems.filter { row -> matchesSignalFilter(row, filter) }
    }

    Column(Modifier.fillMaxSize()) {
        if (loading) {
            LinearProgressIndicator(Modifier.fillMaxWidth())
        }

        if (!watchlistState.loaded && watchlistState.loadFailed) {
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

        LazyColumn(
            modifier = Modifier.fillMaxSize(),
            contentPadding = PaddingValues(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item(key = "guardrail") {
                M5GuardrailHeaderCard(
                    resp = resp,
                    staleFailed = watchlistState.loaded && watchlistState.loadFailed,
                    runBusy = runBusy,
                    runQueued = runQueued,
                    runError = runError,
                    onRunV3 = {
                        runBusy = true
                        runQueued = false
                        runError = null
                        onTriggerBaselineV3 { err ->
                            runBusy = false
                            if (err == null) runQueued = true else runError = err
                        }
                    },
                )
            }

            item(key = "filters") {
                SignalFilterBar(
                    allItems = allItems,
                    selected = filter,
                    onSelect = { filter = it },
                )
            }

            if (filtered.isEmpty() && watchlistState.loaded) {
                item(key = "empty") {
                    EmptyHint(
                        title = stringResource(R.string.m5_empty_title),
                        detail = stringResource(R.string.m5_empty_detail),
                    )
                }
            } else {
                items(filtered, key = { it.code }) { row ->
                    SignalRowCard(
                        row = row,
                        onClick = { onSelectSymbolForWhy(row.code) },
                    )
                }
            }
        }
    }
}

internal fun matchesSignalFilter(row: WatchlistSignalRow, filter: String): Boolean = when (filter) {
    "held" -> row.isHeld
    "us" -> row.market == "US"
    "sg" -> row.market == "SG"
    "buy" -> row.rating == "STRONG_BUY" || row.rating == "BUY"
    "sell" -> row.rating == "STRONG_SELL" || row.rating == "SELL"
    "rebound" -> row.panicReboundStatus == "CONFIRMED_REBOUND_SETUP"
    "risk" -> row.safetyStatus == "flag_present" ||
        row.safetyStatus == "coverage_unknown" ||
        row.marketSupportStatus != "supported"
    else -> true
}

@Composable
internal fun M5GuardrailBannerText(resp: WatchlistResponse?): String {
    val appLang = AppCompatDelegate.getApplicationLocales().toLanguageTags()
    val sysLang = LocalConfiguration.current.locales[0]?.language.orEmpty()
    val isZh = if (appLang.isNotBlank()) appLang.startsWith("zh") else sysLang.startsWith("zh")
    val serverText = if (isZh) resp?.guardrailNoticeZh.orEmpty() else resp?.guardrailNoticeEn.orEmpty()
    return serverText.ifBlank { stringResource(R.string.m5_guardrail_default) }
}

@Composable
private fun M5GuardrailHeaderCard(
    resp: WatchlistResponse?,
    staleFailed: Boolean,
    runBusy: Boolean,
    runQueued: Boolean,
    runError: ApiError?,
    onRunV3: () -> Unit,
) {
    Card(
        modifier = Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.secondaryContainer),
    ) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(
                text = M5GuardrailBannerText(resp),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSecondaryContainer,
                fontWeight = FontWeight.Medium,
            )
            if (resp != null) {
                Text(
                    text = stringResource(
                        R.string.m5_as_of_line,
                        AuditFormatters.formatTimestampShort(resp.asOf),
                        resp.baselineSchemaVersion,
                        resp.benchmarkCode.ifBlank { "US.SPY" },
                    ),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSecondaryContainer,
                )
            }
            if (staleFailed) {
                Text(
                    text = stringResource(R.string.reports_stale_refresh_failed),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Button(onClick = onRunV3, enabled = !runBusy) {
                    Text(stringResource(R.string.m5_btn_run_v3))
                }
            }
            if (runQueued) {
                Text(
                    text = stringResource(R.string.m5_v3_queued),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.primary,
                )
            }
            runError?.let { err ->
                Text(
                    text = stringResource(R.string.report_action_failed) + localizeApiError(err),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                )
            }
        }
    }
}

@Composable
private fun SignalFilterBar(
    allItems: List<WatchlistSignalRow>,
    selected: String,
    onSelect: (String) -> Unit,
) {
    val chips = listOf(
        "all" to stringResource(R.string.m5_filter_all, allItems.size),
        "held" to stringResource(R.string.m5_filter_held, allItems.count { matchesSignalFilter(it, "held") }),
        "us" to stringResource(R.string.m5_filter_us, allItems.count { matchesSignalFilter(it, "us") }),
        "sg" to stringResource(R.string.m5_filter_sg, allItems.count { matchesSignalFilter(it, "sg") }),
        "buy" to stringResource(R.string.m5_filter_buy, allItems.count { matchesSignalFilter(it, "buy") }),
        "sell" to stringResource(R.string.m5_filter_sell, allItems.count { matchesSignalFilter(it, "sell") }),
        "rebound" to stringResource(R.string.m5_filter_rebound, allItems.count { matchesSignalFilter(it, "rebound") }),
        "risk" to stringResource(R.string.m5_filter_risk, allItems.count { matchesSignalFilter(it, "risk") }),
    )
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .horizontalScroll(rememberScrollState()),
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        chips.forEach { (key, label) ->
            FilterChip(
                selected = selected == key,
                onClick = { onSelect(key) },
                label = { Text(label) },
            )
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun SignalRowCard(
    row: WatchlistSignalRow,
    onClick: () -> Unit,
) {
    Card(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick),
    ) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = if (row.name.isNotBlank()) "${row.code} · ${row.name}" else row.code,
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                }
                RatingBadge(rating = row.rating)
            }

            FlowRow(
                horizontalArrangement = Arrangement.spacedBy(6.dp),
                verticalArrangement = Arrangement.spacedBy(4.dp),
            ) {
                if (row.isHeld) {
                    val heldLabel = if (!row.navWeightPct.isNullOrBlank()) {
                        stringResource(R.string.m5_badge_held_wt, row.navWeightPct)
                    } else {
                        stringResource(R.string.m5_badge_held)
                    }
                    SmallMetaChip(text = heldLabel, color = MaterialTheme.colorScheme.primary)
                }
                if (row.marketSupportStatus != "supported") {
                    SmallMetaChip(
                        text = stringResource(R.string.m5_badge_sg_unsupported),
                        color = MaterialTheme.colorScheme.error,
                    )
                }
                if (row.instrumentSubtype == "leveraged_etf" || row.instrumentSubtype == "inverse_etf") {
                    SmallMetaChip(
                        text = stringResource(R.string.m5_badge_lev_etf),
                        color = MaterialTheme.colorScheme.tertiary,
                    )
                }
                if (row.postCloseNewShock) {
                    SmallMetaChip(
                        text = stringResource(R.string.m5_badge_post_shock),
                        color = MaterialTheme.colorScheme.error,
                    )
                }
                if (row.flowIsStale) {
                    SmallMetaChip(
                        text = stringResource(R.string.m5_badge_flow_stale),
                        color = MaterialTheme.colorScheme.error,
                    )
                }
                if (row.clampedFrom.isNotBlank()) {
                    SmallMetaChip(
                        text = stringResource(R.string.m5_badge_clamped, row.clampedFrom, row.clampReason),
                        color = MaterialTheme.colorScheme.error,
                    )
                }
            }

            Text(
                text = stringResource(
                    R.string.m5_col_price_line,
                    row.curPrice?.takeIf { it.isNotBlank() } ?: "—",
                    AuditFormatters.formatSignedPctPoints(row.changePct),
                    row.preMarketPrice?.takeIf { it.isNotBlank() } ?: "—",
                    AuditFormatters.formatSignedPctPoints(row.preMarketChangePct),
                ),
                style = MaterialTheme.typography.bodySmall,
            )

            Text(
                text = stringResource(
                    R.string.m5_col_prob_line,
                    row.benchmarkCode.ifBlank { "US.SPY" },
                    AuditFormatters.formatUnitRatioPct(row.probOutperform21d, maxFractionDigits = 0),
                    AuditFormatters.formatUnitRatioPct(row.probOutperform5d, maxFractionDigits = 0),
                    AuditFormatters.formatUnitRatioPct(row.probOutperform63d, maxFractionDigits = 0),
                ),
                style = MaterialTheme.typography.bodySmall,
                fontWeight = FontWeight.Medium,
            )

            Text(
                text = stringResource(
                    R.string.m5_col_flow_line,
                    row.flowState.ifBlank { "UNAVAILABLE" },
                    flowSourceLabel(row.flowSourceKind),
                ),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )

            Text(
                text = stringResource(
                    R.string.m5_col_safety_line,
                    row.safetyStatus.ifBlank { "coverage_unknown" },
                    row.panicReboundStatus.ifBlank { "UNVERIFIED_COVERAGE" },
                ),
                style = MaterialTheme.typography.labelSmall,
                color = if (row.safetyStatus == "flag_present") {
                    MaterialTheme.colorScheme.error
                } else {
                    MaterialTheme.colorScheme.onSurfaceVariant
                },
            )

            Text(
                text = stringResource(R.string.m5_tap_for_why),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.primary,
            )
        }
    }
}

@Composable
internal fun RatingBadge(rating: String) {
    val (label, color) = when (rating.uppercase()) {
        "STRONG_BUY" -> stringResource(R.string.m5_rating_strong_buy) to ProfitGreen
        "BUY" -> stringResource(R.string.m5_rating_buy) to ProfitGreen
        "NEUTRAL" -> stringResource(R.string.m5_rating_neutral) to MaterialTheme.colorScheme.primary
        "SELL" -> stringResource(R.string.m5_rating_sell) to LossRed
        "STRONG_SELL" -> stringResource(R.string.m5_rating_strong_sell) to LossRed
        else -> stringResource(R.string.m5_rating_abstain) to MaterialTheme.colorScheme.outline
    }
    Surface(
        color = color.copy(alpha = 0.14f),
        shape = MaterialTheme.shapes.small,
    ) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelMedium,
            color = color,
            fontWeight = FontWeight.Bold,
            modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp),
        )
    }
}

@Composable
internal fun SmallMetaChip(text: String, color: Color) {
    Surface(
        color = color.copy(alpha = 0.12f),
        shape = MaterialTheme.shapes.extraSmall,
    ) {
        Text(
            text = text,
            style = MaterialTheme.typography.labelSmall,
            color = color,
            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
        )
    }
}

@Composable
internal fun flowSourceLabel(kind: String): String = when (kind) {
    "opend_rth_size_tiers" -> stringResource(R.string.m5_flow_src_3212)
    "daily_ohlcv_proxy" -> stringResource(R.string.m5_flow_src_ohlcv)
    else -> stringResource(R.string.m5_flow_src_none)
}
