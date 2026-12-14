package com.stockmanager.app.data

import com.stockmanager.app.ui.screens.fmtRatioPercent
import com.stockmanager.app.ui.screens.fmtSigned
import com.stockmanager.app.ui.screens.isValidPrice
import kotlinx.serialization.encodeToString
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File

/**
 * 跨客户端线协议契约测试（BRIEF-20260827 v5 验收条款）。
 *
 * 契约的唯一来源是 backend/internal/server/testdata/ 下的金样夹具——
 * 后端的 TestPositionsEnvelopeWireContract / TestRuleWireContract 保证
 * 夹具与 Go 实际序列化逐字节一致；本测试用与运行时完全相同的 Json 配置
 * （ApiFactory.json）解码同一份文件。任何一端改动线协议，两端测试必须
 * 同步通过，契约漂移在 CI 即被拦截。
 */
class ContractTest {

    /** 从仓库根定位后端契约夹具（gradle 测试工作目录随环境变化，向上探测）。 */
    private fun fixture(name: String): String {
        var dir: File? = File(System.getProperty("user.dir") ?: ".").absoluteFile
        repeat(5) {
            val f = File(dir, "backend/internal/server/testdata/$name")
            if (f.exists()) return f.readText()
            dir = dir?.parentFile ?: return@repeat
        }
        error("找不到契约夹具 $name（应位于 backend/internal/server/testdata/）")
    }

    @Test
    fun positionsEnvelopeDecodesFromSharedFixture() {
        val env = ApiFactory.json.decodeFromString<PositionsEnvelope>(fixture("positions_envelope.json"))

        // 信封级契约：离线快照必须可识别
        assertEquals("snapshot", env.source)
        assertTrue(env.stale)
        assertEquals("26000000", env.accountId)
        assertEquals("SIMULATE", env.trdEnv)
        assertEquals("2026-09-01T14:42:46Z", env.retrievedAt)
        assertEquals(2, env.items.size)

        // 多头：十进制字符串原样保留，绝不经浮点
        val long = env.items[0]
        assertEquals("US.AAPL", long.code)
        assertEquals("LONG", long.side)
        assertEquals("2", long.qty)
        assertEquals("100", long.costPrice)
        assertEquals("105", long.currentPrice)
        assertEquals("10", long.plValue)
        assertEquals("0.05", long.plRatio)
        assertEquals("broker", long.quoteTimeSource)
        assertEquals("2026-09-01T14:30:00Z", long.quoteAsOf)

        // 空头 + 未知成本：null 必须保持 null（绝不变成 "0" 或假盈亏）
        val short = env.items[1]
        assertEquals("SHORT", short.side)
        assertEquals("-5", short.qty)
        assertNull(short.costPrice)
        assertNull(short.plValue)
        assertNull(short.plRatio)
        assertNull(short.quoteAsOf)
        assertEquals("unknown", short.quoteTimeSource)
    }

    @Test
    fun ruleDecodesFromSharedFixtureAndEncodesStringPrice() {
        val r = ApiFactory.json.decodeFromString<Rule>(fixture("rule.json"))
        assertEquals("180.25", r.price) // 十进制字符串，不是 number
        assertEquals("below", r.direction)

        // 提交端契约：price 编码为 JSON 字符串
        val out = ApiFactory.json.encodeToString(
            Rule(code = "US.AAPL", direction = "below", price = "180.25", note = "n"),
        )
        assertTrue("提交 JSON 必须是字符串 price: $out", """"price":"180.25"""" in out)
    }

    @Test
    fun ratioPercentUsesDecimalShiftNotFloat() {
        assertEquals("+5.00%", fmtRatioPercent("0.05"))
        assertEquals("-10.00%", fmtRatioPercent("-0.1"))
        assertEquals("+0.01%", fmtRatioPercent("0.000149")) // half-even 展示舍入
        assertEquals("+123.46%", fmtRatioPercent("1.234567"))
        assertEquals("+0.00%", fmtRatioPercent("0.00005"))  // 恰半 → 向偶（0 偶保持）
        assertEquals("+0.02%", fmtRatioPercent("0.00015"))  // 恰半 → 向偶（1 奇进位）
        assertEquals("+100.00%", fmtRatioPercent("0.99995")) // 进位跨整数位
        assertEquals("—", fmtRatioPercent(null))
    }

    /**
     * 验收条款（review a8600d8 finding 3）：负数舍零符号归正——与 Web pct()
     * 逐用例一致（BigDecimal signum()==0 时输出 "+0.00%"）。
     */
    @Test
    fun negativeRoundedZeroSignParity() {
        assertEquals("+0.00%", fmtRatioPercent("-0.000049")) // 舍入后全零 → "+"
        assertEquals("+0.00%", fmtRatioPercent("-0.00005"))  // 恰半向偶归零 → "+"
        assertEquals("-0.01%", fmtRatioPercent("-0.000051")) // 舍入后非零 → 负号保留
        assertEquals("-0.02%", fmtRatioPercent("-0.00015"))  // 恰半向偶进位 → 负号保留
    }

    @Test
    fun signedAmountFormatting() {
        assertEquals("+10.5", fmtSigned("10.5"))
        assertEquals("-3.2", fmtSigned("-3.2"))
        assertEquals("—", fmtSigned(null))
    }

    /**
     * 验收条款（review 3fe647d finding 3）：必填字段缺失必须解码失败，
     * 绝不用默认值伪造成 "0" 数量/价格或 live 状态。
     */
    @Test
    fun missingMandatoryFieldsFailDecoding() {
        // item 缺 qty
        val noQty = """{"items":[{"market":"US","code":"US.A","name":"","side":"LONG",
            "cost_price":null,"current_price":"1","pl_value":null,"pl_ratio":null,
            "currency":"USD","quote_as_of":null,"quote_time_source":"unknown"}],
            "retrieved_at":"2026-09-01T00:00:00Z","source":"live","stale":false,
            "account_id":"1","trd_env":"SIMULATE"}"""
        assertTrue(runCatching {
            ApiFactory.json.decodeFromString<PositionsEnvelope>(noQty)
        }.isFailure)

        // 信封缺 stale
        val noStale = """{"items":[],"retrieved_at":"2026-09-01T00:00:00Z",
            "source":"live","account_id":"1","trd_env":"SIMULATE"}"""
        assertTrue(runCatching {
            ApiFactory.json.decodeFromString<PositionsEnvelope>(noStale)
        }.isFailure)

        // 信封缺 items（≠ 空仓）
        val noItems = """{"retrieved_at":"2026-09-01T00:00:00Z","source":"live",
            "stale":false,"account_id":"1","trd_env":"SIMULATE"}"""
        assertTrue(runCatching {
            ApiFactory.json.decodeFromString<PositionsEnvelope>(noItems)
        }.isFailure)
    }

    /** 信封不变量：source/stale 矛盾等结构违背必须被识别。 */
    @Test
    fun envelopeInvariantValidation() {
        val fixtureEnv = ApiFactory.json.decodeFromString<PositionsEnvelope>(fixture("positions_envelope.json"))
        assertNull(fixtureEnv.contractViolation()) // 金样必须合法

        assertTrue(fixtureEnv.copy(source = "live").contractViolation() != null)  // stale=true 矛盾
        assertTrue(fixtureEnv.copy(source = "cache").contractViolation() != null) // 非法 source
        assertTrue(fixtureEnv.copy(retrievedAt = "").contractViolation() != null)
        assertTrue(
            fixtureEnv.copy(items = listOf(fixtureEnv.items[0].copy(side = "BOTH")))
                .contractViolation() != null,
        )
        // 账户/环境身份必备（review a8600d8 finding 2）
        assertTrue(fixtureEnv.copy(accountId = "").contractViolation() != null)
        assertTrue(fixtureEnv.copy(trdEnv = "").contractViolation() != null)
    }

    @Test
    fun priceValidationMatchesBackendContract() {
        assertTrue(isValidPrice("180.25"))
        assertTrue(isValidPrice("0.000001")) // 恰好 6 位小数
        assertTrue(isValidPrice("1"))
        assertFalse(isValidPrice("0"))         // 必须为正
        assertFalse(isValidPrice("0.0000001")) // 7 位小数：后端会 400，前端提前拦
        assertFalse(isValidPrice("1e5"))       // 禁科学计数法
        assertFalse(isValidPrice("-1"))
        assertFalse(isValidPrice(".5"))
        assertFalse(isValidPrice("5."))
        assertFalse(isValidPrice(""))
    }
}
