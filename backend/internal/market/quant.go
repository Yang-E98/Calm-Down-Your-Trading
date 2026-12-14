package market

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	spyBenchmarkCode   = "US.SPY"
	ohlcRelTolerance   = 1e-6
	minClosedOverlap   = 3
	fullWindowLookback = 410 // 410 自然日约含 280 个美股交易日，足可覆盖 260 根日 K
)

// HistoryProvider 抽象 OpenD 3103/3104/3105 历史日线、额度与公司行动复权因子只读接口（*opend.Client 天然满足）。
// 与 BenchmarkProvider 分离，使仅实现 3203 的测试桩仍能保持向后兼容。
type HistoryProvider interface {
	HistoryKLQuota(ctx context.Context) (opend.HistoryKLQuota, error)
	RequestRehab(ctx context.Context, code string) ([]opend.RehabRow, error)
	RequestForwardDailyKL(ctx context.Context, code, beginDate, endDate string, maxBars int) ([]opend.DailyBar, error)
}

// CacheStore 抽象 M4A SQLite 缓存表读写接口（*store.Store 天然满足）。
type CacheStore interface {
	LoadMarketDailyBars(ctx context.Context, market, code string) (store.MarketRehabState, bool, []store.MarketDailyBar, error)
	ReplaceMarketDailyBars(ctx context.Context, market, code, rehabDigest string, bars []store.MarketDailyBar) error
	GetSECXBRLSyncState(ctx context.Context, cik string) (store.SECXBRLSyncState, bool, error)
	SaveSECXBRLFactsAndSyncState(ctx context.Context, st store.SECXBRLSyncState, facts []store.SECXBRLFactRow) error
	ListSECXBRLFacts(ctx context.Context, cik string) ([]store.SECXBRLFactRow, error)
}

// RehabRowsCacheStore 为可选缓存扩展接口（*store.Store 满足），用于与前复权日线同步保存/读取 3105 复权因子以精确还原不复权收盘锚点（回应 F7）。
type RehabRowsCacheStore interface {
	SaveMarketRehabRows(ctx context.Context, market, code, rehabDigest string, rows []store.MarketRehabRow) error
	LoadMarketRehabRows(ctx context.Context, market, code string) (string, bool, []store.MarketRehabRow, error)
}

type quotaTracker struct {
	remain   int32
	minFloor int32
	pulled   map[string]bool
}

func (q *quotaTracker) canPull(code string) bool {
	if q == nil {
		return false
	}
	if q.pulled[code] {
		return true // 滚动 7 天内已拉取过的证券重拉 260 根消耗 0 新额度
	}
	floor := q.minFloor
	if floor <= 0 {
		floor = MinRemainKLQuota
	}
	return q.remain >= floor
}

func (q *quotaTracker) markPulled(code string) {
	if q == nil {
		return
	}
	if !q.pulled[code] {
		q.pulled[code] = true
		if q.remain > 0 {
			q.remain--
		}
	}
}

func (c *Collector) collectHoldingsQuant(
	ctx context.Context,
	queried, omitted []string,
	quoteMap map[string]opend.BenchmarkQuote,
	bp BenchmarkProvider,
) HoldingsQuantSection {
	now := c.nowFn().UTC()
	sec := HoldingsQuantSection{
		Status:        StatusUnavailable,
		Source:        "opend_3203_3103_3105",
		ReturnBasis:   ReturnBasisBrokerForwardAdjusted,
		BenchmarkCode: spyBenchmarkCode,
		RetrievedAt:   now,
		QueriedCodes:  []string{},
		OmittedCodes:  append([]string{}, omitted...),
		FailedCodes:   []string{},
		Items:         []HoldingQuantItem{},
	}
	if len(queried) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec
	}
	if bp == nil {
		sec.Reason = ReasonOpenDOffline
		sec.FailedCodes = append(sec.FailedCodes, queried...)
		return sec
	}

	hp, hasHP := bp.(HistoryProvider)
	var qt *quotaTracker
	var quotaReason string
	if hasHP {
		qctx, cancel := context.WithTimeout(ctx, perRequestTimeout)
		q, err := hp.HistoryKLQuota(qctx)
		cancel()
		if err != nil {
			quotaReason = classifyFetchReason(ctx, err)
		} else {
			pulledCopy := make(map[string]bool, len(q.PulledCodes))
			for k, v := range q.PulledCodes {
				pulledCopy[k] = v
			}
			qt = &quotaTracker{remain: q.RemainQuota, pulled: pulledCopy}
		}
	} else {
		quotaReason = ReasonProviderUnavailable
	}

	nowNY := now.In(c.nyLoc)
	maxClosedDate := latestClosedUSBarDate(nowNY)
	beginFull := nowNY.AddDate(0, 0, -fullWindowLookback).Format("2006-01-02")

	// 1. 先刷新 US.SPY 基准序列（供每只持仓按精确交易日对齐计算相对 SPY 超额收益与超额波动率）
	var spyBars []opend.DailyBar
	if qt != nil {
		bars, spyRehab, stStatus, stReason := c.refreshConsistentForwardBars(ctx, hp, qt, spyBenchmarkCode, beginFull, maxClosedDate)
		spySnap, hasSPYSnap := quoteMap[spyBenchmarkCode]
		spyItem := buildHoldingQuantItemWithRehab(spyBenchmarkCode, spySnap, hasSPYSnap, bars, spyRehab, nil, stStatus, stReason)
		sec.SPY = &spyItem
		if stStatus == StatusOK {
			spyBars = bars
		}
	} else if spySnap, hasSPYSnap := quoteMap[spyBenchmarkCode]; hasSPYSnap {
		spyItem := buildHoldingQuantItem(spyBenchmarkCode, spySnap, true, nil, nil, StatusUnavailable, quotaReason)
		sec.SPY = &spyItem
	}

	// 2. 逐只构建前 12 只核心持仓估值与前复权价格结构
	allOK := true
	anyData := false
	for _, code := range queried {
		snapQuote, hasSnap := quoteMap[code]
		var (
			bars      []opend.DailyBar
			rehabRows []opend.RehabRow
			stStatus  = StatusUnavailable
			stReason  = quotaReason
		)
		if ctx.Err() != nil {
			stReason = ReasonTimeout
		} else if qt != nil {
			bars, rehabRows, stStatus, stReason = c.refreshConsistentForwardBars(ctx, hp, qt, code, beginFull, maxClosedDate)
		}

		item := buildHoldingQuantItemWithRehab(code, snapQuote, hasSnap, bars, rehabRows, spyBars, stStatus, stReason)
		if hasSnap || stStatus == StatusOK {
			anyData = true
			sec.QueriedCodes = append(sec.QueriedCodes, code)
		} else {
			sec.FailedCodes = append(sec.FailedCodes, code)
		}
		if !hasSnap || stStatus != StatusOK {
			allOK = false
		}
		sec.Items = append(sec.Items, item)
	}

	switch {
	case !anyData:
		sec.Status = StatusUnavailable
		if ctx.Err() != nil {
			sec.Reason = ReasonTimeout
		} else if quotaReason != "" {
			sec.Reason = quotaReason
		} else {
			sec.Reason = ReasonUpstreamError
		}
	case !allOK || len(sec.OmittedCodes) > 0 || len(sec.FailedCodes) > 0:
		sec.Status = StatusPartial
		if sec.Reason == "" && quotaReason != "" {
			sec.Reason = quotaReason
		}
	default:
		sec.Status = StatusOK
	}
	return sec
}

// refreshConsistentForwardBars 严格执行 BRIEF-M4 v3 §2.1(2) 一致性复权日 K 线契约（回应 D1 / R-D1）：
//  1. 调 3105 读取最新公司行动表并计算 CanonicalRehabDigest（0 订阅额度、0 历史额度）；
//  2. 无缓存或 rehab_digest 变化 → 拉取完整 260 根前复权日线并在单事务内整窗替换；
//  3. rehab_digest 未变 → 增量拉取尾部窗口并强制断言 >=3 根已收盘重叠日线的 OHLC 相对误差 <= 1e-6，
//     任何不一致立即触发整窗 260 根重建（滚动 7 天内同标的 0 额外额度）；
//  4. 若因额度不足（remainQuota<30 且未拉取）或上游故障无法完成重建，必须 fail-closed 返回
//     stale_rehab_mismatch / quota_protected / unavailable 并返回 nil bars，绝不拼接拆股/除息前后的混合价格！
func (c *Collector) refreshConsistentForwardBars(
	ctx context.Context,
	hp HistoryProvider,
	qt *quotaTracker,
	code, beginFull, maxClosedDate string,
) (bars []opend.DailyBar, rehabRows []opend.RehabRow, status string, reason string) {
	rctx, rcancel := context.WithTimeout(ctx, perRequestTimeout)
	rehabRows, err := hp.RequestRehab(rctx, code)
	rcancel()
	if err != nil {
		return nil, nil, StatusUnavailable, classifyFetchReason(ctx, err)
	}
	liveDigest := opend.CanonicalRehabDigest(rehabRows)

	var (
		cachedMeta store.MarketRehabState
		hasCache   bool
		cachedRows []store.MarketDailyBar
	)
	if c.cache != nil {
		m, ok, rows, lerr := c.cache.LoadMarketDailyBars(ctx, "US", code)
		if lerr == nil && ok {
			cachedMeta = m
			hasCache = true
			for _, r := range rows {
				if r.BarDate <= maxClosedDate {
					cachedRows = append(cachedRows, r)
				}
			}
		}
	}

	pullFull := func(mismatchOnFail bool) ([]opend.DailyBar, []opend.RehabRow, string, string) {
		if !qt.canPull(code) {
			if mismatchOnFail {
				return nil, nil, StatusStaleRehabMismatch, ReasonQuotaProtected
			}
			return nil, nil, StatusQuotaProtected, ReasonQuotaProtected
		}
		kctx, kcancel := context.WithTimeout(ctx, perRequestTimeout)
		fullBarsRaw, kerr := hp.RequestForwardDailyKL(kctx, code, beginFull, maxClosedDate, MaxDailyBarsWindow)
		kcancel()
		if kerr != nil {
			if mismatchOnFail {
				return nil, nil, StatusStaleRehabMismatch, classifyFetchReason(ctx, kerr)
			}
			return nil, nil, StatusUnavailable, classifyFetchReason(ctx, kerr)
		}
		qt.markPulled(code)
		fullBars := filterCompletedDailyBars(fullBarsRaw, maxClosedDate)
		if len(fullBars) == 0 {
			return nil, nil, StatusUnavailable, ReasonUpstreamError
		}
		if c.cache != nil {
			if serr := c.cache.ReplaceMarketDailyBars(ctx, "US", code, liveDigest, toStoreDailyBars(fullBars)); serr != nil {
				if mismatchOnFail {
					return nil, nil, StatusStaleRehabMismatch, ReasonCacheUnavailable
				}
				return nil, nil, StatusUnavailable, ReasonCacheUnavailable
			}
			c.saveVerifiedRehabRows(ctx, code, liveDigest, rehabRows)
		}
		return fullBars, rehabRows, StatusOK, ReasonNone
	}

	// 情形 A：无缓存、缓存条数过少、或公司行动摘要已变化 → 整窗 260 根原子重建
	if !hasCache || len(cachedRows) < 5 {
		return pullFull(false)
	}
	if cachedMeta.RehabDigest != liveDigest {
		return pullFull(true)
	}

	// 情形 B：rehab_digest 未变，但当前标的未在 7 日已拉取列表且剩余额度 < 30
	if !qt.canPull(code) {
		// 仅当已收盘缓存最后日期距 maxClosedDate 不超过 4 个自然日（覆盖周末/连休）且复权摘要已通过 3105 在线核验时，才安全复用；否则 fail-closed
		minFresh := addISOCalendarDays(maxClosedDate, -4)
		lastCachedDate := cachedRows[len(cachedRows)-1].BarDate
		if lastCachedDate >= minFresh {
			c.saveVerifiedRehabRows(ctx, code, liveDigest, rehabRows)
			return fromStoreDailyBars(cachedRows), rehabRows, StatusOK, ReasonNone
		}
		return nil, nil, StatusQuotaProtected, ReasonQuotaProtected
	}

	// 情形 C：rehab_digest 未变且允许拉取 → 拉取已收盘尾部重叠窗口并做 >=3 根已收盘 K 线 OHLC 1e-6 一致性校验
	startIdx := len(cachedRows) - 6
	if startIdx < 0 {
		startIdx = 0
	}
	beginTail := cachedRows[startIdx].BarDate
	kctx, kcancel := context.WithTimeout(ctx, perRequestTimeout)
	tailBarsRaw, kerr := hp.RequestForwardDailyKL(kctx, code, beginTail, maxClosedDate, 32)
	kcancel()
	if kerr != nil {
		return nil, nil, StatusUnavailable, classifyFetchReason(ctx, kerr)
	}
	qt.markPulled(code)
	tailBars := filterCompletedDailyBars(tailBarsRaw, maxClosedDate)

	cachedByDate := make(map[string]store.MarketDailyBar, len(cachedRows))
	for _, cb := range cachedRows {
		cachedByDate[cb.BarDate] = cb
	}
	closedOverlap := 0
	overlapMismatch := false
	for _, tb := range tailBars {
		cb, exists := cachedByDate[tb.Date]
		if !exists {
			continue
		}
		closedOverlap++
		if !ohlcWithinTolerance(cb, tb, ohlcRelTolerance) {
			overlapMismatch = true
			break
		}
	}

	// 重叠已收盘 K 线不足 3 根或任意一根超 1e-6 误差 → 立即触发 260 根整窗重建（刚拉过同一标的，消耗 0 额外额度）
	if overlapMismatch || closedOverlap < minClosedOverlap {
		return pullFull(true)
	}

	mergedMap := make(map[string]opend.DailyBar, len(cachedRows)+len(tailBars))
	for _, cb := range cachedRows {
		mergedMap[cb.BarDate] = opend.DailyBar{
			Date: cb.BarDate, Open: cb.Open, High: cb.High, Low: cb.Low, Close: cb.Close, Volume: cb.Volume,
		}
	}
	for _, tb := range tailBars {
		mergedMap[tb.Date] = tb
	}
	merged := make([]opend.DailyBar, 0, len(mergedMap))
	for _, b := range mergedMap {
		merged = append(merged, b)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Date < merged[j].Date })
	if len(merged) > MaxDailyBarsWindow {
		merged = merged[len(merged)-MaxDailyBarsWindow:]
	}
	if c.cache != nil {
		if serr := c.cache.ReplaceMarketDailyBars(ctx, "US", code, liveDigest, toStoreDailyBars(merged)); serr != nil {
			return nil, nil, StatusUnavailable, ReasonCacheUnavailable
		}
		c.saveVerifiedRehabRows(ctx, code, liveDigest, rehabRows)
	}
	return merged, rehabRows, StatusOK, ReasonNone
}

func addISOCalendarDays(isoDate string, deltaDays int) string {
	t, err := time.Parse("2006-01-02", isoDate)
	if err != nil {
		return isoDate
	}
	return t.AddDate(0, 0, deltaDays).Format("2006-01-02")
}

// latestClosedUSBarDate 返回截至美东时刻 nowNY 已完成常规盘收盘的最大日线日期（回应 W1）：
//   - 周六/周日无当日常规盘，返回前一自然日（覆盖已完成收盘的周五）；
//   - 工作日在 NYSE 当日常规盘收盘时刻（普通日 16:00 ET，提前收盘半日市 13:00 ET）之前，
//     当日 K 线尚未完结，最大已收盘日为前一自然日；到达或晚于收盘时刻后包含当日。
func latestClosedUSBarDate(nowNY time.Time) string {
	today := nowNY.Format("2006-01-02")
	wd := nowNY.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return addISOCalendarDays(today, -1)
	}
	closeMinutes := 16 * 60
	if isNYSEEarlyCloseHalfDay(nowNY) {
		closeMinutes = 13 * 60
	}
	if nowNY.Hour()*60+nowNY.Minute() < closeMinutes {
		return addISOCalendarDays(today, -1)
	}
	return today
}

// isNYSEEarlyCloseHalfDay 判定 NYSE 法定提前收盘半日市（13:00 ET 收盘）：
//  1. 感恩节次日星期五（11 月第四个星期四之后的周五，如 2026-11-27）；
//  2. 平安夜 12 月 24 日（当其落在周一至周五时，如 2026-12-24）；
//  3. 独立日前一日 7 月 3 日（当 7 月 4 日落在周二至周五时）。
func isNYSEEarlyCloseHalfDay(d time.Time) bool {
	y, m, day := d.Date()
	wd := d.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return false
	}
	switch m {
	case time.November:
		nov1 := time.Date(y, time.November, 1, 0, 0, 0, 0, time.UTC)
		offset := (int(time.Thursday) - int(nov1.Weekday()) + 7) % 7
		fourthThu := 1 + offset + 21
		return day == fourthThu+1
	case time.December:
		return day == 24
	case time.July:
		if day == 3 {
			jul4 := time.Date(y, time.July, 4, 0, 0, 0, 0, time.UTC).Weekday()
			return jul4 >= time.Tuesday && jul4 <= time.Friday
		}
	}
	return false
}

func filterCompletedDailyBars(bars []opend.DailyBar, maxClosedDate string) []opend.DailyBar {
	if len(bars) == 0 {
		return nil
	}
	out := make([]opend.DailyBar, 0, len(bars))
	for _, b := range bars {
		if b.Date <= maxClosedDate {
			out = append(out, b)
		}
	}
	return out
}

func ohlcWithinTolerance(cb store.MarketDailyBar, tb opend.DailyBar, tol float64) bool {
	return relDiff(cb.Open, tb.Open) <= tol &&
		relDiff(cb.High, tb.High) <= tol &&
		relDiff(cb.Low, tb.Low) <= tol &&
		relDiff(cb.Close, tb.Close) <= tol
}

func relDiff(a, b float64) float64 {
	denom := math.Max(math.Max(math.Abs(a), math.Abs(b)), 1e-9)
	return math.Abs(a-b) / denom
}

func toStoreDailyBars(bars []opend.DailyBar) []store.MarketDailyBar {
	out := make([]store.MarketDailyBar, len(bars))
	for i, b := range bars {
		out[i] = store.MarketDailyBar{
			BarDate: b.Date, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume,
		}
	}
	return out
}

// deriveRawCloseAtDate 从截至当日的前复权收盘价逆推 barDate 当日的原始不复权常规盘收盘价 P_raw(T_0)：
// 当 barDate 之后尚无除权除息事件（绝大多数日常盘前场景）时直接等于 fwdClose；
// 若当日盘前恰为除权除息生效日（r.Date > barDate），按时间逆序执行 P_prev = (P - B_j) / A_j 精确还原。
func deriveRawCloseAtDate(barDate string, fwdClose float64, rehabRows []opend.RehabRow) (float64, bool) {
	if fwdClose <= 0 || math.IsNaN(fwdClose) || math.IsInf(fwdClose, 0) {
		return 0, false
	}
	if len(rehabRows) == 0 {
		return fwdClose, true
	}
	sorted := append([]opend.RehabRow(nil), rehabRows...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Date != sorted[j].Date {
			return sorted[i].Date < sorted[j].Date
		}
		return sorted[i].CompanyActFlag < sorted[j].CompanyActFlag
	})
	raw := fwdClose
	for i := len(sorted) - 1; i >= 0; i-- {
		r := sorted[i]
		if r.Date <= barDate {
			break
		}
		if r.FwdFactorA <= 0 || math.IsNaN(r.FwdFactorA) || math.IsInf(r.FwdFactorA, 0) || math.IsNaN(r.FwdFactorB) || math.IsInf(r.FwdFactorB, 0) {
			return 0, false
		}
		raw = (raw - r.FwdFactorB) / r.FwdFactorA
		if raw <= 0 || math.IsNaN(raw) || math.IsInf(raw, 0) {
			return 0, false
		}
	}
	return raw, true
}

func fromStoreDailyBars(rows []store.MarketDailyBar) []opend.DailyBar {
	out := make([]opend.DailyBar, len(rows))
	for i, r := range rows {
		out[i] = opend.DailyBar{
			Date: r.BarDate, Open: r.Open, High: r.High, Low: r.Low, Close: r.Close, Volume: r.Volume,
		}
	}
	return out
}

func (c *Collector) saveVerifiedRehabRows(ctx context.Context, code, digest string, rows []opend.RehabRow) {
	if c == nil || digest == "" {
		return
	}
	copied := append([]opend.RehabRow(nil), rows...)
	c.wlCacheMu.Lock()
	if c.wlRehabCache == nil {
		c.wlRehabCache = make(map[string]wlCachedRehabEntry)
	}
	c.wlRehabCache[code] = wlCachedRehabEntry{digest: digest, rows: copied}
	c.wlCacheMu.Unlock()

	if rc, ok := c.cache.(RehabRowsCacheStore); ok {
		storeRows := make([]store.MarketRehabRow, len(rows))
		for i, r := range rows {
			storeRows[i] = store.MarketRehabRow{
				Date:           r.Date,
				CompanyActFlag: r.CompanyActFlag,
				FwdFactorA:     r.FwdFactorA,
				FwdFactorB:     r.FwdFactorB,
			}
		}
		_ = rc.SaveMarketRehabRows(ctx, "US", code, digest, storeRows)
	}
}

func (c *Collector) loadVerifiedRehabRows(ctx context.Context, code, expectedDigest string) ([]opend.RehabRow, bool) {
	if expectedDigest == "" || expectedDigest == ReasonQuotaExhausted {
		return nil, false
	}
	// 空公司行动表的确定性 SHA-256 摘要可直接证明无除权除息因子
	if expectedDigest == opend.CanonicalRehabDigest(nil) {
		return nil, true
	}
	if rc, ok := c.cache.(RehabRowsCacheStore); ok {
		if dig, found, srows, err := rc.LoadMarketRehabRows(ctx, "US", code); err == nil && found && dig == expectedDigest {
			out := make([]opend.RehabRow, len(srows))
			for i, sr := range srows {
				out[i] = opend.RehabRow{
					Date:           sr.Date,
					CompanyActFlag: sr.CompanyActFlag,
					FwdFactorA:     sr.FwdFactorA,
					FwdFactorB:     sr.FwdFactorB,
				}
			}
			return out, true
		}
	}
	c.wlCacheMu.RLock()
	entry, ok := c.wlRehabCache[code]
	c.wlCacheMu.RUnlock()
	if ok && entry.digest == expectedDigest {
		return append([]opend.RehabRow(nil), entry.rows...), true
	}
	return nil, false
}

// collectWatchlistCachedQuant 仅供同步建单 CollectWatchlistAsOf 调用（回应 F5 / F7 / §6.3(1)）：
// 严格只读 SQLite market_bars_daily 有界缓存（0 次 3104/3105/3103 网络 RPC），缺口诚实标为 cold_cache 或 quota_exhausted；
// 且仅在已加载与缓存 rehab_digest 完全一致的 3105 复权因子（或验证零除权摘要）时才逆推 LatestRawClose，绝不把前复权价冒充原始不复权收盘价！
func (c *Collector) collectWatchlistCachedQuant(
	ctx context.Context,
	asOf time.Time,
	queried, omitted []string,
	quoteMap map[string]opend.BenchmarkQuote,
) HoldingsQuantSection {
	sec := HoldingsQuantSection{
		Status:        StatusUnavailable,
		Source:        "sqlite_market_bars_cache+opend_3203",
		ReturnBasis:   ReturnBasisBrokerForwardAdjusted,
		BenchmarkCode: spyBenchmarkCode,
		RetrievedAt:   asOf,
		QueriedCodes:  []string{},
		OmittedCodes:  append([]string{}, omitted...),
		FailedCodes:   []string{},
		Items:         []HoldingQuantItem{},
	}
	if len(queried) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec
	}
	maxClosedDate := LatestCompletedNYSETradingDate(asOf)

	loadCachedSymbol := func(code string) ([]opend.DailyBar, []opend.RehabRow, bool, string, string) {
		if ctx.Err() != nil {
			return nil, nil, false, StatusUnavailable, ReasonTimeout
		}
		if c.cache == nil {
			return nil, nil, false, StatusUnavailable, ReasonCacheUnavailable
		}
		meta, ok, rows, err := c.cache.LoadMarketDailyBars(ctx, "US", code)
		if err != nil {
			return nil, nil, false, StatusUnavailable, ReasonCacheUnavailable
		}
		if ok && meta.RehabDigest == ReasonQuotaExhausted {
			return nil, nil, false, StatusQuotaExhausted, ReasonQuotaExhausted
		}
		if !ok || len(rows) == 0 {
			return nil, nil, false, StatusUnavailable, ReasonColdCache
		}
		var filtered []store.MarketDailyBar
		for _, r := range rows {
			if r.BarDate <= maxClosedDate {
				filtered = append(filtered, r)
			}
		}
		if len(filtered) == 0 {
			return nil, nil, false, StatusUnavailable, ReasonColdCache
		}
		rehabRows, rehabVerified := c.loadVerifiedRehabRows(ctx, code, meta.RehabDigest)
		return fromStoreDailyBars(filtered), rehabRows, rehabVerified, StatusOK, ReasonNone
	}

	var spyBars []opend.DailyBar
	spyCachedBars, spyRehab, spyRehabOK, spyStatus, spyReason := loadCachedSymbol(spyBenchmarkCode)
	spySnap, hasSPYSnap := quoteMap[spyBenchmarkCode]
	if spyStatus == StatusOK || hasSPYSnap {
		var spyItem HoldingQuantItem
		if spyRehabOK {
			spyItem = buildHoldingQuantItemWithRehab(spyBenchmarkCode, spySnap, hasSPYSnap, spyCachedBars, spyRehab, nil, spyStatus, spyReason)
		} else {
			spyItem = buildHoldingQuantItem(spyBenchmarkCode, spySnap, hasSPYSnap, spyCachedBars, nil, spyStatus, spyReason)
		}
		sec.SPY = &spyItem
		if spyStatus == StatusOK {
			spyBars = spyCachedBars
		}
	}

	allOK := true
	anyData := false
	for _, code := range queried {
		snapQuote, hasSnap := quoteMap[code]
		bars, rehabRows, rehabOK, stStatus, stReason := loadCachedSymbol(code)
		var item HoldingQuantItem
		if rehabOK {
			item = buildHoldingQuantItemWithRehab(code, snapQuote, hasSnap, bars, rehabRows, spyBars, stStatus, stReason)
		} else {
			item = buildHoldingQuantItem(code, snapQuote, hasSnap, bars, spyBars, stStatus, stReason)
		}
		if hasSnap || stStatus == StatusOK {
			anyData = true
			sec.QueriedCodes = append(sec.QueriedCodes, code)
		} else {
			sec.FailedCodes = append(sec.FailedCodes, code)
		}
		if stStatus != StatusOK {
			allOK = false
		}
		sec.Items = append(sec.Items, item)
	}

	switch {
	case !anyData:
		sec.Status = StatusUnavailable
		if ctx.Err() != nil {
			sec.Reason = ReasonTimeout
		} else {
			sec.Reason = ReasonColdCache
		}
	case !allOK || len(sec.OmittedCodes) > 0 || len(sec.FailedCodes) > 0:
		sec.Status = StatusPartial
	default:
		sec.Status = StatusOK
	}
	return sec
}

// PrewarmWatchlistHistory 在后台异步补齐 US.SPY 与前 25 只优先级美股的一致性前复权日线缓存（回应 F5 / §6.3(1)）：
// 先调 3104 动态读取 remainQuota；若 remainQuota <= 20（MinRemainWatchlistKLQuota = 21），
// 停止拉取未缓存新标的并将缺口持久化标记为 quota_exhausted（建单读取时归入 coverage_unknown -> ABSTAIN）。
func (c *Collector) PrewarmWatchlistHistory(ctx context.Context, queried []string) error {
	if c == nil || c.cache == nil || len(queried) == 0 {
		return nil
	}
	var bp BenchmarkProvider
	if c.benchFn != nil {
		bp = c.benchFn()
	}
	hp, ok := bp.(HistoryProvider)
	if !ok || hp == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	qctx, qcancel := context.WithTimeout(ctx, perRequestTimeout)
	q, err := hp.HistoryKLQuota(qctx)
	qcancel()
	if err != nil {
		return err
	}
	pulledCopy := make(map[string]bool, len(q.PulledCodes))
	for k, v := range q.PulledCodes {
		pulledCopy[k] = v
	}
	qt := &quotaTracker{
		remain:   q.RemainQuota,
		minFloor: MinRemainWatchlistKLQuota, // remainQuota <= 20 时禁止拉取未缓存新标的
		pulled:   pulledCopy,
	}

	now := c.nowFn().UTC()
	nowNY := now.In(c.nyLoc)
	maxClosedDate := latestClosedUSBarDate(nowNY)
	beginFull := nowNY.AddDate(0, 0, -fullWindowLookback).Format("2006-01-02")

	targets := make([]string, 0, 1+len(queried))
	targets = append(targets, spyBenchmarkCode)
	for _, code := range queried {
		if code != spyBenchmarkCode {
			targets = append(targets, code)
		}
	}

	for _, code := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		meta, hasCache, cachedRows, _ := c.cache.LoadMarketDailyBars(ctx, "US", code)
		hasUsableCache := hasCache && meta.RehabDigest != ReasonQuotaExhausted && len(cachedRows) >= 5
		if !hasUsableCache && !qt.canPull(code) {
			// remainQuota <= 20 且尚无有效缓存：不发 3105/3103 请求，诚实落库 quota_exhausted 哨兵！
			_ = c.cache.ReplaceMarketDailyBars(ctx, "US", code, ReasonQuotaExhausted, nil)
			continue
		}
		_, _, stStatus, _ := c.refreshConsistentForwardBars(ctx, hp, qt, code, beginFull, maxClosedDate)
		if (stStatus == StatusQuotaProtected || stStatus == StatusQuotaExhausted) && !hasUsableCache {
			_ = c.cache.ReplaceMarketDailyBars(ctx, "US", code, ReasonQuotaExhausted, nil)
		}
	}
	return nil
}

func buildHoldingQuantItemWithRehab(
	code string,
	snap opend.BenchmarkQuote,
	hasSnap bool,
	bars []opend.DailyBar,
	rehabRows []opend.RehabRow,
	spyBars []opend.DailyBar,
	histStatus, histReason string,
) HoldingQuantItem {
	item := buildHoldingQuantItem(code, snap, hasSnap, bars, spyBars, histStatus, histReason)
	if histStatus == StatusOK && len(bars) > 0 {
		lastBar := bars[len(bars)-1]
		if rawClose, ok := deriveRawCloseAtDate(lastBar.Date, lastBar.Close, rehabRows); ok {
			item.LatestRawClose = fmtDecPtr(rawClose, 4)
		}
	}
	return item
}

func buildHoldingQuantItem(
	code string,
	snap opend.BenchmarkQuote,
	hasSnap bool,
	bars []opend.DailyBar,
	spyBars []opend.DailyBar,
	histStatus, histReason string,
) HoldingQuantItem {
	item := HoldingQuantItem{
		Code:               code,
		SnapshotStatus:     StatusUnavailable,
		PriceHistoryStatus: histStatus,
		PriceHistoryReason: histReason,
		ReturnBasis:        ReturnBasisBrokerForwardAdjusted,
	}

	var curPriceFloat float64
	hasCurPrice := false
	if hasSnap && isBoundedField(snap.CurPrice, 24) {
		item.SnapshotStatus = StatusOK
		item.QuoteAsOf = snap.QuoteAsOf
		cp := snap.CurPrice
		item.CurPrice = &cp
		if snap.PrevClose != "" && isBoundedField(snap.PrevClose, 24) {
			pv := snap.PrevClose
			item.PrevClose = &pv
		}
		if snap.ChangePct != nil && isBoundedField(*snap.ChangePct, 24) {
			item.ChangePct = cloneStrPtr(snap.ChangePct)
		}
		item.High52W = boundedClonePtr(snap.High52W, 24)
		item.Low52W = boundedClonePtr(snap.Low52W, 24)
		item.TurnoverRatePct = boundedClonePtr(snap.TurnoverRatePct, 24)
		item.VolumeRatio = boundedClonePtr(snap.VolumeRatio, 24)
		item.AmplitudePct = boundedClonePtr(snap.AmplitudePct, 24)
		item.PreMarket = snap.PreMarket
		item.AfterMarket = snap.AfterMarket
		item.PETTM = boundedClonePtr(snap.PETTM, 24)
		item.PB = boundedClonePtr(snap.PB, 24)
		item.MarketCap = boundedClonePtr(snap.MarketCap, 24)
		item.OutstandingShares = boundedClonePtr(snap.OutstandingShares, 24)
		item.EPS = boundedClonePtr(snap.EPS, 24)
		item.DividendYieldTTMPct = boundedClonePtr(snap.DividendYieldTTMPct, 24)

		if f, err := strconv.ParseFloat(snap.CurPrice, 64); err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
			curPriceFloat = f
			hasCurPrice = true
		}
		// 3203 自带同快照基准下的现价与 52 周高低点：即便历史日线不可用，同快照内距离比值依然自洽
		if hasCurPrice && item.High52W != nil {
			if hi, err := strconv.ParseFloat(*item.High52W, 64); err == nil && hi > 0 {
				item.DistFrom52WHighPct = fmtPctPtr((curPriceFloat/hi - 1.0) * 100.0)
			}
		}
		if hasCurPrice && item.Low52W != nil {
			if lo, err := strconv.ParseFloat(*item.Low52W, 64); err == nil && lo > 0 {
				item.DistFrom52WLowPct = fmtPctPtr((curPriceFloat/lo - 1.0) * 100.0)
			}
		}
	}

	// Fail-closed：一旦历史复权序列状态非 ok，严禁把任何日线均线、波动率或区间收益拼入输出！
	if histStatus != StatusOK || len(bars) == 0 {
		return item
	}

	n := len(bars)
	lastBar := bars[n-1]
	item.BarCount = n
	item.LatestBarDate = lastBar.Date
	item.LatestClose = fmtDecPtr(lastBar.Close, 4)

	// 用于均线偏离率的同基准参考价：若 3203 现价可用则用现价（同处于最新前复权基准），否则用最新已收盘日线收盘价
	refPrice := lastBar.Close
	if hasCurPrice {
		refPrice = curPriceFloat
	}

	// 修复 F3：52 周高低点仅使用经校验的 OpenD 3203 快照字段，绝不用短窗口（如 5 根或几十根）日线冒充年度区间！

	if sma20, ok := calcSMA(bars, 20); ok {
		item.SMA20 = fmtDecPtr(sma20, 4)
		item.PriceVsSMA20Pct = fmtPctPtr((refPrice/sma20 - 1.0) * 100.0)
	}
	if sma50, ok := calcSMA(bars, 50); ok {
		item.SMA50 = fmtDecPtr(sma50, 4)
		item.PriceVsSMA50Pct = fmtPctPtr((refPrice/sma50 - 1.0) * 100.0)
	}
	if sma200, ok := calcSMA(bars, 200); ok {
		item.SMA200 = fmtDecPtr(sma200, 4)
		item.PriceVsSMA200Pct = fmtPctPtr((refPrice/sma200 - 1.0) * 100.0)
	}

	if atr14, ok := calcATR(bars, 14); ok {
		item.ATR14 = fmtDecPtr(atr14, 4)
		if lastBar.Close > 0 {
			item.ATR14Pct = fmtPctPtr((atr14 / lastBar.Close) * 100.0)
		}
	}

	if rv20, ok := calcRealizedVolAnnualizedPct(bars, 20); ok {
		item.RV20Pct = fmtPctPtr(rv20)
	}
	if rv60, ok := calcRealizedVolAnnualizedPct(bars, 60); ok {
		item.RV60Pct = fmtPctPtr(rv60)
	}

	// 多期限券商前复权收益率与按精确日期对齐的相对 US.SPY 超额收益（绝不混用错位交易日）
	spyByDate := make(map[string]float64, len(spyBars))
	for _, sb := range spyBars {
		spyByDate[sb.Date] = sb.Close
	}

	item.Ret5DPct, item.ExcessRet5DVsSPYPct = calcHorizonAndExcessPct(bars, spyByDate, 5, code == spyBenchmarkCode)
	item.Ret21DPct, item.ExcessRet21DVsSPYPct = calcHorizonAndExcessPct(bars, spyByDate, 21, code == spyBenchmarkCode)
	item.Ret63DPct, item.ExcessRet63DVsSPYPct = calcHorizonAndExcessPct(bars, spyByDate, 63, code == spyBenchmarkCode)
	item.Ret126DPct, item.ExcessRet126DVsSPYPct = calcHorizonAndExcessPct(bars, spyByDate, 126, code == spyBenchmarkCode)

	if code != spyBenchmarkCode {
		if exRV20, ok := calcExcessRealizedVolPct(bars, spyByDate, 20); ok {
			item.ExcessRV20VsSPYPct = fmtPctPtr(exRV20)
		}
	}

	// 近 5 交易日隔夜（昨收->今开）与盘中（今开->今收）复合收益拆分（Lou, Polk & Skouras 2019 JFE）
	if ov, intra, ok := calcOvernightIntradaySplitPct(bars, 5); ok {
		item.Overnight5DPct = fmtPctPtr(ov)
		item.Intraday5DPct = fmtPctPtr(intra)
	}

	populateM5CompletedBarMetrics(&item, bars)
	return item
}

// populateM5CompletedBarMetrics 严格基于已收盘常规时段日线（RTH_COMPLETED）提取量比、成交额与近 5 日低点/急跌标记，
// 绝不使用盘中未收盘残缺成交量除以 20 日全天均量（M5 D3）。
func populateM5CompletedBarMetrics(item *HoldingQuantItem, bars []opend.DailyBar) {
	n := len(bars)
	if n == 0 {
		return
	}
	last := bars[n-1]
	aboveOpen := last.Close > last.Open
	item.CompletedBarCloseAboveOpen = &aboveOpen
	nearHigh := (last.High > last.Low && (last.Close-last.Low)/(last.High-last.Low) >= 0.65) ||
		(n >= 2 && bars[n-2].Close > 0 && last.Close > bars[n-2].Close && last.Close >= last.Open)
	item.CompletedBarCloseNearHigh = &nearHigh

	if last.Open > 0 && last.Close > 0 {
		item.CompletedBarIntradayOCPct = fmtPctPtr((last.Close/last.Open - 1.0) * 100.0)
	}
	if last.Close > 0 && last.Volume >= 0 {
		item.CompletedTurnover1D = fmtDecPtr(last.Close*float64(last.Volume), 2)
	}
	if n >= 2 && bars[n-2].Close > 0 {
		ret1d := (last.Close/bars[n-2].Close - 1.0) * 100.0
		item.CompletedBarReturn1DPct = fmtPctPtr(ret1d)
		if last.Open > 0 {
			item.CompletedBarOpenGapPct = fmtPctPtr((last.Open/bars[n-2].Close - 1.0) * 100.0)
		}
	}
	if n >= 3 && bars[n-3].Close > 0 {
		item.PrevBarReturn1DPct = fmtPctPtr((bars[n-2].Close/bars[n-3].Close - 1.0) * 100.0)
	}
	// vol_ratio_20d = vol_d / mean(vol_{d-20..d-1})（不含当日 d 自身；若刚满 20 根则退化为前 n-1 根均值）
	if n >= 21 {
		volSum := 0.0
		validVol := true
		for _, b := range bars[n-21 : n-1] {
			if b.Volume < 0 {
				validVol = false
				break
			}
			volSum += float64(b.Volume)
		}
		if validVol && volSum > 0 {
			avgVol20 := volSum / 20.0
			item.CompletedBarVolRatio20D = fmtDecPtr(float64(last.Volume)/avgVol20, 4)
		}
		if n >= 22 {
			prevSum := 0.0
			validPrev := true
			for _, b := range bars[n-22 : n-2] {
				if b.Volume < 0 {
					validPrev = false
					break
				}
				prevSum += float64(b.Volume)
			}
			if validPrev && prevSum > 0 {
				item.PrevBarVolRatio20D = fmtDecPtr(float64(bars[n-2].Volume)/(prevSum/20.0), 4)
			}
		}
	}
	if n >= 5 {
		turn5 := 0.0
		for _, b := range bars[n-5:] {
			if b.Close > 0 && b.Volume > 0 {
				turn5 += b.Close * float64(b.Volume)
			}
		}
		if turn5 > 0 {
			item.CompletedTurnover5D = fmtDecPtr(turn5, 2)
		}
	}
	if n >= 2 {
		priorStart := n - 6
		if priorStart < 0 {
			priorStart = 0
		}
		priorSlice := bars[priorStart : n-1]
		if len(priorSlice) > 0 {
			minLow := priorSlice[0].Low
			for _, b := range priorSlice[1:] {
				if b.Low > 0 && (minLow <= 0 || b.Low < minLow) {
					minLow = b.Low
				}
			}
			if minLow > 0 {
				item.MinLowPrior5Bars = fmtDecPtr(minLow, 4)
			}
		}
	}
	shockStart := n - 5
	if shockStart < 1 {
		shockStart = 1
	}
	for i := shockStart; i < n; i++ {
		if bars[i-1].Close > 0 {
			r := (bars[i].Close/bars[i-1].Close - 1.0) * 100.0
			if r <= -4.0 {
				item.HadRecentDailyDropShock = true
				item.LatestDailyDropShockDate = bars[i].Date
			}
		}
	}
	if n >= 6 && bars[n-6].Close > 0 {
		r5 := (last.Close/bars[n-6].Close - 1.0) * 100.0
		if r5 <= -8.0 {
			item.HadRecentDailyDropShock = true
			if item.LatestDailyDropShockDate == "" {
				item.LatestDailyDropShockDate = last.Date
			}
		}
	}
}

func calcSMA(bars []opend.DailyBar, window int) (float64, bool) {
	if window <= 0 || len(bars) < window {
		return 0, false
	}
	sum := 0.0
	for _, b := range bars[len(bars)-window:] {
		if b.Close <= 0 || math.IsNaN(b.Close) || math.IsInf(b.Close, 0) {
			return 0, false
		}
		sum += b.Close
	}
	avg := sum / float64(window)
	if avg <= 0 || math.IsNaN(avg) || math.IsInf(avg, 0) {
		return 0, false
	}
	return avg, true
}

func calcATR(bars []opend.DailyBar, window int) (float64, bool) {
	if window <= 0 || len(bars) < window+1 {
		return 0, false
	}
	sumTR := 0.0
	start := len(bars) - window
	for i := start; i < len(bars); i++ {
		prevClose := bars[i-1].Close
		cur := bars[i]
		tr1 := cur.High - cur.Low
		tr2 := math.Abs(cur.High - prevClose)
		tr3 := math.Abs(cur.Low - prevClose)
		tr := math.Max(tr1, math.Max(tr2, tr3))
		if math.IsNaN(tr) || math.IsInf(tr, 0) || tr < 0 {
			return 0, false
		}
		sumTR += tr
	}
	return sumTR / float64(window), true
}

func calcRealizedVolAnnualizedPct(bars []opend.DailyBar, window int) (float64, bool) {
	if window < 2 || len(bars) < window+1 {
		return 0, false
	}
	rets := make([]float64, 0, window)
	start := len(bars) - window
	for i := start; i < len(bars); i++ {
		c0, c1 := bars[i-1].Close, bars[i].Close
		if c0 <= 0 || c1 <= 0 {
			return 0, false
		}
		r := (c1 / c0) - 1.0
		if math.IsNaN(r) || math.IsInf(r, 0) {
			return 0, false
		}
		rets = append(rets, r)
	}
	return sampleStdAnnualizedPct(rets)
}

func calcExcessRealizedVolPct(bars []opend.DailyBar, spyByDate map[string]float64, window int) (float64, bool) {
	if window < 2 || len(bars) < window+1 || len(spyByDate) == 0 {
		return 0, false
	}
	exRets := make([]float64, 0, window)
	start := len(bars) - window
	for i := start; i < len(bars); i++ {
		s0, ok0 := spyByDate[bars[i-1].Date]
		s1, ok1 := spyByDate[bars[i].Date]
		if !ok0 || !ok1 || s0 <= 0 || s1 <= 0 || bars[i-1].Close <= 0 || bars[i].Close <= 0 {
			return 0, false
		}
		rStock := (bars[i].Close / bars[i-1].Close) - 1.0
		rSPY := (s1 / s0) - 1.0
		exRets = append(exRets, rStock-rSPY)
	}
	return sampleStdAnnualizedPct(exRets)
}

func sampleStdAnnualizedPct(xs []float64) (float64, bool) {
	if len(xs) < 2 {
		return 0, false
	}
	mean := 0.0
	for _, x := range xs {
		mean += x
	}
	mean /= float64(len(xs))
	varSq := 0.0
	for _, x := range xs {
		d := x - mean
		varSq += d * d
	}
	sd := math.Sqrt(varSq / float64(len(xs)-1))
	annPct := sd * math.Sqrt(252.0) * 100.0
	if math.IsNaN(annPct) || math.IsInf(annPct, 0) || annPct < 0 || annPct >= 10000 {
		return 0, false
	}
	return annPct, true
}

func calcHorizonAndExcessPct(
	bars []opend.DailyBar,
	spyByDate map[string]float64,
	tradingDays int,
	isSPY bool,
) (retPct *string, excessPct *string) {
	if tradingDays <= 0 || len(bars) <= tradingDays {
		return nil, nil
	}
	endBar := bars[len(bars)-1]
	startBar := bars[len(bars)-1-tradingDays]
	if startBar.Close <= 0 || endBar.Close <= 0 {
		return nil, nil
	}
	rStock := (endBar.Close/startBar.Close - 1.0) * 100.0
	retPct = fmtPctPtr(rStock)
	if isSPY || retPct == nil || len(spyByDate) == 0 {
		return retPct, nil
	}
	spyStart, ok0 := spyByDate[startBar.Date]
	spyEnd, ok1 := spyByDate[endBar.Date]
	if !ok0 || !ok1 || spyStart <= 0 || spyEnd <= 0 {
		return retPct, nil
	}
	rSPY := (spyEnd/spyStart - 1.0) * 100.0
	excessPct = fmtPctPtr(rStock - rSPY)
	return retPct, excessPct
}

func calcOvernightIntradaySplitPct(bars []opend.DailyBar, days int) (overnightPct, intradayPct float64, ok bool) {
	if days <= 0 || len(bars) < days+1 {
		return 0, 0, false
	}
	ovComp := 1.0
	inComp := 1.0
	start := len(bars) - days
	for i := start; i < len(bars); i++ {
		prevClose := bars[i-1].Close
		openP := bars[i].Open
		closeP := bars[i].Close
		if prevClose <= 0 || openP <= 0 || closeP <= 0 {
			return 0, 0, false
		}
		ovComp *= (openP / prevClose)
		inComp *= (closeP / openP)
	}
	ov := (ovComp - 1.0) * 100.0
	in := (inComp - 1.0) * 100.0
	if !allFiniteQuant(ov, in) || math.Abs(ov) >= 10000 || math.Abs(in) >= 10000 {
		return 0, 0, false
	}
	return ov, in, true
}

func fmtPctPtr(v float64) *string {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= 100000 {
		return nil
	}
	s := fmt.Sprintf("%.2f", v)
	if len(s) > 24 {
		return nil
	}
	return &s
}

func fmtDecPtr(v float64, prec int) *string {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= 1e9 {
		return nil
	}
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if len(s) > 24 {
		return nil
	}
	return &s
}

func boundedClonePtr(p *string, maxLen int) *string {
	if p == nil || !isBoundedField(*p, maxLen) {
		return nil
	}
	v := *p
	return &v
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func isBoundedField(s string, maxLen int) bool {
	return s != "" && len(s) <= maxLen
}

func allFiniteQuant(vals ...float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}
