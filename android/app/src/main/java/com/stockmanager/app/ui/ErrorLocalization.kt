package com.stockmanager.app.ui

import androidx.compose.runtime.Composable
import androidx.compose.ui.res.stringResource
import com.stockmanager.app.R
import java.math.BigDecimal
import java.math.RoundingMode
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter

/**
 * 统一将 ApiError 映射为当前界面语言的可读提示（防御 U5/U7，禁止在中文界面直接透出英文 HTTP 状态名或机器错误码）。
 */
@Composable
internal fun localizeApiError(error: ApiError): String = when (error) {
    ApiError.ConnectFailed -> stringResource(R.string.err_connect)
    ApiError.Timeout -> stringResource(R.string.err_timeout)
    ApiError.Unauthorized -> stringResource(R.string.err_unauthorized)
    is ApiError.Degraded -> when (error.state.errorCode) {
        "account_selection_required" -> stringResource(R.string.degraded_selection_required)
        "account_identity_unavailable" -> stringResource(R.string.degraded_identity_unavailable)
        "no_position_data" -> stringResource(R.string.degraded_no_data)
        else -> error.state.message.ifBlank { stringResource(R.string.err_server_http, 503) }
    }
    is ApiError.ActionCode -> when (error.errorCode) {
        "holdout_gate_blocked" -> stringResource(R.string.err_holdout_gate)
        "subscription_capacity" -> stringResource(R.string.err_subscription_capacity)
        "duplicate" -> stringResource(R.string.err_duplicate_task)
        "rate_limited", "research_rate_limited" -> stringResource(R.string.err_rate_limited)
        "analysis_busy" -> stringResource(R.string.err_analysis_busy)
        "not_found" -> stringResource(R.string.err_not_found)
        "report_not_ready" -> stringResource(R.string.err_report_not_ready)
        "research_unavailable", "research_admin_disabled" -> stringResource(R.string.err_research_unavailable)
        else -> error.message.ifBlank { stringResource(R.string.err_server_http, error.httpCode) }
    }
    is ApiError.Other -> {
        val code = error.message.removePrefix("HTTP ").takeWhile { it.isDigit() }.toIntOrNull()
        if (code != null) stringResource(R.string.err_server_http, code) else error.message
    }
}

/**
 * Futu OpenD QotMarketState (ftapi4go pb/qotcommon) 官方整数枚举 → 双语可读状态。
 * 未知枚举值统一走诚实回退，绝不臆测盘前/盘后。
 */
@Composable
internal fun qotMarketStateLabel(code: Int): String = when (code) {
    0 -> stringResource(R.string.mkt_state_none)
    1, 19, 30, 36 -> stringResource(R.string.mkt_state_auction)
    2, 18 -> stringResource(R.string.mkt_state_waiting_open)
    3 -> stringResource(R.string.mkt_state_morning)
    4, 16, 24 -> stringResource(R.string.mkt_state_rest)
    5, 15, 23, 25, 32, 35 -> stringResource(R.string.mkt_state_open)
    6, 17, 26, 31 -> stringResource(R.string.mkt_state_closed)
    8 -> stringResource(R.string.mkt_state_premarket)
    9 -> stringResource(R.string.mkt_state_premarket_end)
    10 -> stringResource(R.string.mkt_state_afterhours)
    11 -> stringResource(R.string.mkt_state_afterhours_end)
    13, 33 -> stringResource(R.string.mkt_state_night_open)
    14, 34 -> stringResource(R.string.mkt_state_night_end)
    else -> stringResource(R.string.mkt_state_unknown, code)
}

/**
 * 十进制字符串精确格式化工具（全部基于 BigDecimal，绝不经过二进制 Double，并严格区分 [0,1] 比例与已乘 100 的百分点字段）。
 */
internal object AuditFormatters {
    private val HUNDRED = BigDecimal(100)

    /** 将 [0,1] 区间的小数比例（如 prob_outperform_spy="0.55" 或 quantified_coverage="0.666667"）格式化为百分比。 */
    fun formatUnitRatioPct(raw: String?, maxFractionDigits: Int = 1): String {
        val s = raw?.trim().orEmpty()
        if (s.isEmpty()) return "—"
        val bd = s.toBigDecimalOrNull() ?: return s
        val pct = bd.multiply(HUNDRED).setScale(maxFractionDigits, RoundingMode.HALF_UP).stripTrailingZeros()
        return "${pct.toPlainString()}%"
    }

    /** 将后端已乘 100 的百分点十进制字符串（如 excess_return_vs_spy="2.000000" 或 p50_excess_pct="-1.5"）格式化为带正负号百分比。 */
    fun formatSignedPctPoints(raw: String?, scale: Int = 2): String {
        val s = raw?.trim().orEmpty()
        if (s.isEmpty()) return "—"
        val bd = s.toBigDecimalOrNull() ?: return s
        val rounded = bd.setScale(scale, RoundingMode.HALF_UP)
        val sign = if (rounded > BigDecimal.ZERO) "+" else ""
        return "$sign${rounded.toPlainString()}%"
    }

    /** 格式化无量纲严格评分（Brier / REL / RES / UNC，保留 4 位小数）。 */
    fun formatScore4(raw: String?): String {
        val s = raw?.trim().orEmpty()
        if (s.isEmpty()) return "—"
        val bd = s.toBigDecimalOrNull() ?: return s
        return bd.setScale(4, RoundingMode.HALF_UP).toPlainString()
    }

    /** 格式化带正负号的技能得分（BSS_fixed / BSS_climatology，>0 代表优于参考基准）。 */
    fun formatSignedScore4(raw: String?): String {
        val s = raw?.trim().orEmpty()
        if (s.isEmpty()) return "—"
        val bd = s.toBigDecimalOrNull() ?: return s
        val rounded = bd.setScale(4, RoundingMode.HALF_UP)
        val sign = if (rounded > BigDecimal.ZERO) "+" else ""
        return "$sign${rounded.toPlainString()}"
    }

    /**
     * 计算总敞口倍数（持仓市值 ÷ 总资产净值，如 1.65x）：
     * 仅当两者均为合法十进制数且 totalAssets > 0 时返回精确 BigDecimal 商；否则返回 null（不猜测）。
     */
    fun computeGrossExposureMultiplier(marketVal: String?, totalAssets: String?): String? {
        val mv = marketVal?.trim()?.toBigDecimalOrNull() ?: return null
        val nav = totalAssets?.trim()?.toBigDecimalOrNull() ?: return null
        if (nav <= BigDecimal.ZERO) return null
        val ratio = mv.abs().divide(nav, 2, RoundingMode.HALF_UP)
        return "${ratio.toPlainString()}x"
    }

    /** 将 RFC3339 时间戳裁剪为紧凑可读的 YYYY-MM-DD HH:MM。 */
    fun formatTimestampShort(raw: String?): String {
        val s = raw?.trim().orEmpty()
        if (s.isEmpty()) return "—"
        return s.take(16).replace('T', ' ')
    }

    /** 将 OpenD 秒级 Unix 时间戳格式化为本地 YYYY-MM-DD HH:MM:SS。 */
    fun formatEpochSeconds(epochSec: Long): String {
        if (epochSec <= 0L) return "—"
        return runCatching {
            DateTimeFormatter.ofPattern("yyyy-MM-dd HH:mm:ss")
                .withZone(ZoneId.systemDefault())
                .format(Instant.ofEpochSecond(epochSec))
        }.getOrDefault(epochSec.toString())
    }
}
