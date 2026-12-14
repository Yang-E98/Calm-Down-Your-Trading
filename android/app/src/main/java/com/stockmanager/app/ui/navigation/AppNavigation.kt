package com.stockmanager.app.ui.navigation

import androidx.annotation.StringRes
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Build
import androidx.compose.material.icons.filled.DashboardCustomize
import androidx.compose.material.icons.filled.Description
import androidx.compose.material.icons.filled.Flag
import androidx.compose.material.icons.filled.Hub
import androidx.compose.material.icons.filled.Insights
import androidx.compose.material.icons.filled.Memory
import androidx.compose.material.icons.filled.PieChart
import androidx.compose.material.icons.filled.QueryStats
import androidx.compose.material.icons.filled.Radar
import androidx.compose.material.icons.filled.RuleFolder
import androidx.compose.material.icons.filled.Sensors
import androidx.compose.material.icons.filled.Tune
import androidx.compose.ui.graphics.vector.ImageVector
import com.stockmanager.app.R

/**
 * 底部固定 5 大主导航槽位（Material 3 黄金上限）：
 * 高频核心动线永远锁定在这 5 个主入口；所有新增系统诊断、运维治理、跨市场扩展研判与离线算力功能，
 * 均通过声明式 [HubFeatureRegistry] 挂载到第 5 槽位（工作台 / Hub）中，避免未来加功能导致底栏拥挤或推翻导航结构。
 */
enum class PrimaryTab(
    @StringRes val titleRes: Int,
    val icon: ImageVector,
) {
    SIGNALS(R.string.tab_signals, Icons.Filled.Radar),
    WHY(R.string.tab_why, Icons.Filled.RuleFolder),
    POSITIONS(R.string.tab_positions, Icons.Filled.PieChart),
    PLANS(R.string.tab_plans, Icons.Filled.Flag),
    HUB(R.string.tab_hub, Icons.Filled.DashboardCustomize),
}

enum class HubAvailability {
    /** 已上线并接通真实后端 API */
    ONLINE,
    /** 架构预留扩展槽位（诚实标注未启用或待审批前置条件，绝不放置假按钮） */
    PLANNED_SLOT,
}

enum class HubModuleId {
    WATCHLIST_MANAGE,
    REPORTS,
    AUDIT,
    SYSTEM_MARKET,
    CONNECTION_LOCALE,
    OPS_MAINTENANCE,
    SLOT_PORTFOLIO_REVIEW,
    SLOT_MARKET_SCAN,
    SLOT_STRATEGY_REVIEW,
    SLOT_LOCAL_COMPUTE,
}

/**
 * 模块化工作台能力描述符：未来新增二级页面只需在此注册表追加一项并在 HubScreen 挂载对应 Composable。
 */
data class HubFeatureSpec(
    val id: HubModuleId,
    @StringRes val titleRes: Int,
    @StringRes val subtitleRes: Int,
    val icon: ImageVector,
    val availability: HubAvailability,
)

object HubFeatureRegistry {
    val all: List<HubFeatureSpec> = listOf(
        HubFeatureSpec(
            id = HubModuleId.WATCHLIST_MANAGE,
            titleRes = R.string.hub_mod_watchlist_title,
            subtitleRes = R.string.hub_mod_watchlist_sub,
            icon = Icons.Filled.Hub,
            availability = HubAvailability.ONLINE,
        ),
        HubFeatureSpec(
            id = HubModuleId.REPORTS,
            titleRes = R.string.hub_mod_reports_title,
            subtitleRes = R.string.hub_mod_reports_sub,
            icon = Icons.Filled.Description,
            availability = HubAvailability.ONLINE,
        ),
        HubFeatureSpec(
            id = HubModuleId.AUDIT,
            titleRes = R.string.hub_mod_audit_title,
            subtitleRes = R.string.hub_mod_audit_sub,
            icon = Icons.Filled.QueryStats,
            availability = HubAvailability.ONLINE,
        ),
        HubFeatureSpec(
            id = HubModuleId.SYSTEM_MARKET,
            titleRes = R.string.hub_mod_system_title,
            subtitleRes = R.string.hub_mod_system_sub,
            icon = Icons.Filled.Sensors,
            availability = HubAvailability.ONLINE,
        ),
        HubFeatureSpec(
            id = HubModuleId.CONNECTION_LOCALE,
            titleRes = R.string.hub_mod_conn_title,
            subtitleRes = R.string.hub_mod_conn_sub,
            icon = Icons.Filled.Tune,
            availability = HubAvailability.ONLINE,
        ),
        HubFeatureSpec(
            id = HubModuleId.OPS_MAINTENANCE,
            titleRes = R.string.hub_mod_ops_title,
            subtitleRes = R.string.hub_mod_ops_sub,
            icon = Icons.Filled.Build,
            availability = HubAvailability.ONLINE,
        ),
        HubFeatureSpec(
            id = HubModuleId.SLOT_PORTFOLIO_REVIEW,
            titleRes = R.string.hub_slot_portfolio_title,
            subtitleRes = R.string.hub_slot_portfolio_sub,
            icon = Icons.Filled.Insights,
            availability = HubAvailability.PLANNED_SLOT,
        ),
        HubFeatureSpec(
            id = HubModuleId.SLOT_MARKET_SCAN,
            titleRes = R.string.hub_slot_scan_title,
            subtitleRes = R.string.hub_slot_scan_sub,
            icon = Icons.Filled.Radar,
            availability = HubAvailability.PLANNED_SLOT,
        ),
        HubFeatureSpec(
            id = HubModuleId.SLOT_STRATEGY_REVIEW,
            titleRes = R.string.hub_slot_strategy_title,
            subtitleRes = R.string.hub_slot_strategy_sub,
            icon = Icons.Filled.RuleFolder,
            availability = HubAvailability.PLANNED_SLOT,
        ),
        HubFeatureSpec(
            id = HubModuleId.SLOT_LOCAL_COMPUTE,
            titleRes = R.string.hub_slot_compute_title,
            subtitleRes = R.string.hub_slot_compute_sub,
            icon = Icons.Filled.Memory,
            availability = HubAvailability.PLANNED_SLOT,
        ),
    )

    val onlineModules: List<HubFeatureSpec> = all.filter { it.availability == HubAvailability.ONLINE }
    val plannedSlots: List<HubFeatureSpec> = all.filter { it.availability == HubAvailability.PLANNED_SLOT }
}
