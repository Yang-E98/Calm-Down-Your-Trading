package com.stockmanager.app.ui.screens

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
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.stockmanager.app.R
import com.stockmanager.app.data.WatchlistResponse
import com.stockmanager.app.data.WatchlistSignalRow
import com.stockmanager.app.ui.AuditFormatters
import com.stockmanager.app.ui.SectionLoadState

/**
 * 理由表「一键转存价格提醒规则」预填草稿：仅把标的代码、参考现价/提取价与失效理由带入
 * 计划页 AddRuleDialog 供用户人工核对确认，绝不自动静默创建规则。
 */
data class RulePrefillDraft(
    val code: String,
    val direction: String = "below",
    val price: String = "",
    val note: String = "",
)

/**
 * F6 / UI3：整句封闭白名单语法——显式标的仅接受当前完整市场代码（如 US.COST），其余仅保留无修饰现价句式；
 * 彻底杜绝同形英文词（如 US.COST 的 cost price、US.LOW 的 low price）、收盘限定（Daily close / When the market closes）、
 * 公司名或异标的（If Apple / 若苹果 / QQQ / US.QQQ）及复合条件误填，未通过验证时仅预填标的代码与备注由用户手填确认。
 */
private val marketQualifiedCodeRe = Regex("""^(?:US|SG|HK)\.[A-Z0-9]{1,8}(?:\.[A-Z0-9]{1,4})?$""")

private val verifiedEnFullSentenceRe = Regex(
    """^(?:(?:\d+\s*[DWMY]\s+)?(?:thesis|setup|view)\s+(?:is\s+)?invalid(?:ated)?\s+(?:if|when)\s+|(?:if|when)\s+)?(?:(the|its)\s+|((?:US|SG|HK)\.[A-Za-z0-9]{1,8}(?:\.[A-Za-z0-9]{1,4})?)(?:'s)?\s+)?(?:share\s+price|stock\s+price|intraday\s+price|spot\s+price|current\s+price|price)(?:\s+(?:(falls\s+below|drops\s+below|breaks\s+below|trades\s+below|dips\s+below|is\s+below|below|under)|(rises\s+above|breaks\s+above|trades\s+above|climbs\s+above|is\s+above|above|over))\s*|\s*(?:(<=|<)|(>=|>))\s*)\$?((?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d{1,4})?)(?:\s*USD)?(?:\s*[,.;]?\s*(?:thesis\s+(?:is\s+)?invalid(?:ated)?|invalidates?\s+(?:the\s+)?thesis))?\s*[.!]*$""",
    RegexOption.IGNORE_CASE,
)

private val verifiedZhFullSentenceRe = Regex(
    """^(?:(?:若|如果|当|一旦)\s*)?(?:(该股|本股|当前标的)\s*|((?:US|SG|HK)\.[A-Za-z0-9]{1,8}(?:\.[A-Za-z0-9]{1,4})?)\s*(?:的\s*)?)?(?:股价|股票价格|现价|盘中价)\s*(?:(跌破|下破|低于|小于|<=|<)|(升破|突破|站上|高于|大于|>=|>))\s*\$?((?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d{1,4})?)(?:\s*(?:美元|USD))?(?:\s*[，,。；;]?\s*(?:即失效|则失效|失效|论点失效))?\s*[。!！.]*$""",
)

internal fun extractVerifiedPriceTrigger(invText: String, targetCode: String = ""): Pair<String?, String> {
    val text = invText.trim()
    if (text.isEmpty()) return null to ""
    val codeNorm = targetCode.trim().uppercase()
    val hasMarketQualifiedCode = marketQualifiedCodeRe.matches(codeNorm)

    verifiedEnFullSentenceRe.matchEntire(text)?.let { em ->
        val explicitCode = em.groupValues.getOrNull(2).orEmpty()
        if (explicitCode.isNotEmpty() && (!hasMarketQualifiedCode || explicitCode.uppercase() != codeNorm)) {
            return null to ""
        }
        val px = em.groupValues.getOrNull(7).orEmpty().replace(",", "")
        if (isValidPrice(px)) {
            val isBelow = em.groupValues.getOrNull(3).orEmpty().isNotEmpty() ||
                em.groupValues.getOrNull(5).orEmpty().isNotEmpty()
            return (if (isBelow) "below" else "above") to px
        }
        return null to ""
    }

    verifiedZhFullSentenceRe.matchEntire(text)?.let { zm ->
        val explicitCode = zm.groupValues.getOrNull(2).orEmpty()
        if (explicitCode.isNotEmpty() && (!hasMarketQualifiedCode || explicitCode.uppercase() != codeNorm)) {
            return null to ""
        }
        val px = zm.groupValues.getOrNull(5).orEmpty().replace(",", "")
        if (isValidPrice(px)) {
            val isBelow = zm.groupValues.getOrNull(3).orEmpty().isNotEmpty()
            return (if (isBelow) "below" else "above") to px
        }
    }
    return null to ""
}

internal fun buildRulePrefillFromSignal(row: WatchlistSignalRow): RulePrefillDraft {
    val inv = row.invalidationCondition.trim()
    val (verifiedDir, verifiedPrice) = extractVerifiedPriceTrigger(inv, row.code)
    val defaultDir = if (row.rating == "SELL" || row.rating == "STRONG_SELL") "above" else "below"
    val note = if (inv.isNotEmpty()) {
        "[M5 ${row.rating}] $inv"
    } else {
        "[M5 ${row.code}]"
    }
    return RulePrefillDraft(
        code = row.code,
        direction = verifiedDir ?: defaultDir,
        price = verifiedPrice,
        note = note,
    )
}

/**
 * M5 Tab 2「理由表 / Why」：
 * - 逐标的呈现结构化五维理由（基本面与已核验 SBC 经济 FCF、已收盘正盘 RTH_COMPLETED 资金流证据、
 *   财务安全红旗与杠杆品种护栏、反方证伪 Counter-Case、明确失效条件 Invalidation）；
 * - 支持从「预测表」点击标的直接滚动聚焦，并支持将失效条件一键预填至「计划」页新增价格规则弹窗。
 */
@Composable
fun RationaleScreen(
    loading: Boolean,
    watchlistState: SectionLoadState<WatchlistResponse?>,
    focusedCode: String?,
    onClearFocus: () -> Unit,
    onPrefillRule: (RulePrefillDraft) -> Unit,
) {
    val resp = watchlistState.value
    val allItems = resp?.items.orEmpty()
    val displayItems = if (!focusedCode.isNullOrBlank()) {
        allItems.filter { it.code.equals(focusedCode, ignoreCase = true) }.ifEmpty { allItems }
    } else {
        allItems
    }
    val listState = rememberLazyListState()

    LaunchedEffect(focusedCode, displayItems.size) {
        if (!focusedCode.isNullOrBlank() && displayItems.isNotEmpty()) {
            listState.scrollToItem(0)
        }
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
            state = listState,
            modifier = Modifier.fillMaxSize(),
            contentPadding = PaddingValues(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item(key = "guardrail") {
                Card(
                    modifier = Modifier.fillMaxWidth(),
                    colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.secondaryContainer),
                ) {
                    Column(Modifier.padding(12.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
                        Text(
                            text = M5GuardrailBannerText(resp),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSecondaryContainer,
                            fontWeight = FontWeight.Medium,
                        )
                        if (watchlistState.loaded && watchlistState.loadFailed) {
                            Text(
                                text = stringResource(R.string.reports_stale_refresh_failed),
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.error,
                            )
                        }
                    }
                }
            }

            if (!focusedCode.isNullOrBlank()) {
                item(key = "focus-banner") {
                    Card(
                        modifier = Modifier.fillMaxWidth(),
                        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.primaryContainer),
                    ) {
                        Row(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(horizontal = 12.dp, vertical = 6.dp),
                            horizontalArrangement = Arrangement.SpaceBetween,
                            verticalAlignment = Alignment.CenterVertically,
                        ) {
                            Text(
                                text = stringResource(R.string.m5_why_focused_banner, focusedCode),
                                style = MaterialTheme.typography.labelLarge,
                                color = MaterialTheme.colorScheme.onPrimaryContainer,
                            )
                            TextButton(onClick = onClearFocus) {
                                Text(stringResource(R.string.m5_why_clear_focus))
                            }
                        }
                    }
                }
            }

            if (displayItems.isEmpty() && watchlistState.loaded) {
                item(key = "empty") {
                    EmptyHint(
                        title = stringResource(R.string.m5_empty_title),
                        detail = stringResource(R.string.m5_empty_detail),
                    )
                }
            } else {
                items(displayItems, key = { it.code }) { row ->
                    RationaleCard(
                        row = row,
                        onPrefillRule = { onPrefillRule(buildRulePrefillFromSignal(row)) },
                    )
                }
            }
        }
    }
}

@Composable
private fun RationaleCard(
    row: WatchlistSignalRow,
    onPrefillRule: () -> Unit,
) {
    val hasFiveDims = row.fundamentalRationale.isNotBlank() ||
        row.flowVolumeEvidence.isNotBlank() ||
        row.safetyAndCrowdingNote.isNotBlank() ||
        row.counterCase.isNotBlank() ||
        row.invalidationCondition.isNotBlank()

    Card(Modifier.fillMaxWidth()) {
        SelectionContainer {
            Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(modifier = Modifier.weight(1f)) {
                        Text(
                            text = if (row.name.isNotBlank()) "${row.code} · ${row.name}" else row.code,
                            style = MaterialTheme.typography.titleMedium,
                            fontWeight = FontWeight.SemiBold,
                        )
                        Text(
                            text = buildString {
                                append("${row.safetyStatus} · ${row.flowState} · ${row.panicReboundStatus}")
                                if (row.flowIsStale) {
                                    append(" · ")
                                    append(stringResource(R.string.m5_badge_flow_stale))
                                }
                                if (!row.signalAsOf.isNullOrBlank()) {
                                    append(" · ")
                                    append(AuditFormatters.formatTimestampShort(row.signalAsOf))
                                }
                            },
                            style = MaterialTheme.typography.labelSmall,
                            color = if (row.flowIsStale) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    RatingBadge(rating = row.rating)
                }

                if (row.safetyFlags.isNotEmpty()) {
                    Text(
                        text = row.safetyFlags.joinToString(" · "),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }

                HorizontalDivider()

                if (!hasFiveDims) {
                    Text(
                        text = stringResource(R.string.m5_why_no_signal),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                } else {
                    DimensionBlock(
                        heading = stringResource(R.string.m5_why_dim_fundamental),
                        body = row.fundamentalRationale,
                    )
                    DimensionBlock(
                        heading = stringResource(R.string.m5_why_dim_flow),
                        meta = stringResource(
                            R.string.m5_why_flow_meta,
                            row.tradingDate.ifBlank { "—" },
                            AuditFormatters.formatTimestampShort(row.flowSampledAt),
                        ),
                        body = row.flowVolumeEvidence,
                    )
                    DimensionBlock(
                        heading = stringResource(R.string.m5_why_dim_safety),
                        body = row.safetyAndCrowdingNote,
                    )
                    DimensionBlock(
                        heading = stringResource(R.string.m5_why_dim_counter),
                        body = row.counterCase,
                    )
                    DimensionBlock(
                        heading = stringResource(R.string.m5_why_dim_invalidation),
                        body = row.invalidationCondition,
                    )
                }

                if (row.market == "US") {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.End,
                    ) {
                        OutlinedButton(onClick = onPrefillRule) {
                            Text(stringResource(R.string.m5_btn_prefill_rule))
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun DimensionBlock(
    heading: String,
    body: String,
    meta: String? = null,
) {
    Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
        Text(
            text = heading,
            style = MaterialTheme.typography.labelMedium,
            fontWeight = FontWeight.SemiBold,
            color = MaterialTheme.colorScheme.primary,
        )
        if (!meta.isNullOrBlank()) {
            Text(
                text = meta,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Text(
            text = body.ifBlank { "—" },
            style = MaterialTheme.typography.bodySmall,
        )
    }
}
