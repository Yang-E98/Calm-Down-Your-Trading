package market

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
)

const (
	defaultSECUserAgent     = "StockManagerResearch/1.0 (personal-research-tool; contact: stock-manager-local@example.com)"
	defaultGenericUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36"
	secMinInterval          = 120 * time.Millisecond
	secTickerCacheTTL       = 24 * time.Hour
)

var errParseFailure = errors.New("market: upstream parse failure")

// BenchmarkProvider 抽象本机 OpenD 3203 只读快照能力（*opend.Client 天然满足；
// 若同时实现 HistoryProvider 则一并提供 3103/3104/3105 一致性复权日线能力）。
type BenchmarkProvider interface {
	SecuritySnapshots(ctx context.Context, codes []string) ([]opend.BenchmarkQuote, error)
}

// Endpoints 允许测试覆盖上游 URL 与对应允许域名；生产默认全为官方 HTTPS 端点。
type Endpoints struct {
	TreasuryURLTmpl     string // fmt.Sprintf(tmpl, year, year)
	TreasuryHosts       []string
	CBOEVIXURL          string
	CBOEVIXHosts        []string
	FREDCSVTmpl         string // fmt.Sprintf(tmpl, seriesID, cosd)
	FREDHosts           []string
	SECTickersURL       string
	SECSubURLTmpl       string // fmt.Sprintf(tmpl, cik10)
	SECCompanyFactsTmpl string // fmt.Sprintf(tmpl, cik10)
	SECHosts            []string
	NasdaqCalTmpl       string // fmt.Sprintf(tmpl, YYYY-MM-DD)
	NasdaqHosts         []string
	GoogleNewsTmpl      string // fmt.Sprintf(tmpl, url.QueryEscape(ticker))
	GoogleNewsHosts     []string
}

func DefaultEndpoints() Endpoints {
	return Endpoints{
		TreasuryURLTmpl:     "https://home.treasury.gov/resource-center/data-chart-center/interest-rates/daily-treasury-rates.csv/%d/all?type=daily_treasury_yield_curve&field_tdr_date_value=%d&page&_format=csv",
		TreasuryHosts:       []string{"home.treasury.gov"},
		CBOEVIXURL:          "https://cdn.cboe.com/api/global/us_indices/daily_prices/VIX_History.csv",
		CBOEVIXHosts:        []string{"cdn.cboe.com", "cdn-api.cboe.com", "www.cboe.com"},
		FREDCSVTmpl:         "https://fred.stlouisfed.org/graph/fredgraph.csv?id=%s&cosd=%s",
		FREDHosts:           []string{"fred.stlouisfed.org"},
		SECTickersURL:       "https://www.sec.gov/files/company_tickers.json",
		SECSubURLTmpl:       "https://data.sec.gov/submissions/CIK%s.json",
		SECCompanyFactsTmpl: "https://data.sec.gov/api/xbrl/companyfacts/CIK%s.json",
		SECHosts:            []string{"www.sec.gov", "data.sec.gov"},
		NasdaqCalTmpl:       "https://api.nasdaq.com/api/calendar/earnings?date=%s",
		NasdaqHosts:         []string{"api.nasdaq.com"},
		GoogleNewsTmpl:      "https://news.google.com/rss/search?q=%s+stock+when:3d&hl=en-US&gl=US&ceid=US:en",
		GoogleNewsHosts:     []string{"news.google.com"},
	}
}

// Collector 是 M3+M4A 外部公开市场、事件、定量与时点一致 XBRL 采集器（线程安全）。
type Collector struct {
	log       *slog.Logger
	http      *SafeHTTPClient
	endpoints Endpoints
	benchFn   func() BenchmarkProvider
	cache     CacheStore
	nowFn     func() time.Time
	nyLoc     *time.Location
	maxBytes  int

	// SEC 共享限速器与 24h ticker→CIK 缓存（保护 SEC <=10 req/s 政策，覆盖索引、submissions 与 companyfacts）
	secMu        sync.Mutex
	secLastReq   time.Time
	secMinGap    time.Duration
	secTickers   map[string]string
	secTickersAt time.Time

	// M5 建单有界缓存（由后台 PrewarmWatchlistData 异步刷新，建单 CollectWatchlistAsOf 只读有界缓存 + 单次 3203 快照，回应 F5）
	wlCacheMu    sync.RWMutex
	wlSECCache   map[string]wlCachedSECEntry
	wlNews       map[string]wlCachedNewsEntry
	wlMacro      *wlCachedMacroBundle
	wlRehabCache map[string]wlCachedRehabEntry
}

type wlCachedRehabEntry struct {
	digest string
	rows   []opend.RehabRow
}

type wlCachedSECEntry struct {
	items    []SECFilingItem
	scan     SECSafetyScan
	meta     secSymbolSubMeta
	cachedAt time.Time
}

type wlCachedNewsEntry struct {
	items    []NewsItem
	cachedAt time.Time
}

type wlCachedMacroBundle struct {
	treasury TreasurySection
	vix      VIXSection
	credit   MacroCreditSection
	earnings EarningsSection
	cachedAt time.Time
}

func NewCollector(log *slog.Logger, benchFn func() BenchmarkProvider) *Collector {
	if log == nil {
		log = slog.Default()
	}
	ny, err := time.LoadLocation(WindowTimezone)
	if err != nil {
		ny = time.FixedZone("EST", -5*3600)
	}
	return &Collector{
		log:       log,
		http:      NewSafeHTTPClient(),
		endpoints: DefaultEndpoints(),
		benchFn:   benchFn,
		nowFn:     time.Now,
		nyLoc:     ny,
		maxBytes:  DefaultMaxSnapshotBytes,
		secMinGap: secMinInterval,
	}
}

// SetCacheStore 注入 SQLite 日线与多版本 XBRL 缓存存储（可选；未设置时纯内存执行）。
func (c *Collector) SetCacheStore(cs CacheStore) {
	c.cache = cs
}

// SetEndpoints 覆盖外部源端点与主机白名单（单测可传空 Endpoints{} 以零网络开销仅运行本地 OpenD + SQLite 路径）。
func (c *Collector) SetEndpoints(ep Endpoints) {
	c.endpoints = ep
}

// SetNow 覆盖时钟函数（单测确定性时点用）。
func (c *Collector) SetNow(fn func() time.Time) {
	if fn != nil {
		c.nowFn = fn
	}
}

// BudgetExhaustedSnapshot 在剩余请求预算不足（<2s）时零网络请求直接返回全降级快照（D2）。
func BudgetExhaustedSnapshot(now time.Time, rawCodes []string) *Snapshot {
	now = now.UTC()
	queried, omitted := partitionUSCodes(rawCodes, MaxHoldingsToQuery)
	allOmitted := append(append([]string{}, queried...), omitted...)
	return &Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           now,
		WindowTZ:              WindowTimezone,
		Benchmarks: BenchmarksSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "opend_snapshot_3203", RetrievedAt: now, Items: []BenchmarkItem{},
		},
		Treasury: TreasurySection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "us_treasury_yield_curve", Unit: "percent", RetrievedAt: now,
		},
		VIX: VIXSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "cboe_vix_history", RetrievedAt: now,
		},
		MacroCredit: &MacroCreditSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "fred_public_csv", Unit: "percent", RetrievedAt: now,
		},
		HoldingsQuant: &HoldingsQuantSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "opend_3203_3103_3105",
			ReturnBasis: ReturnBasisBrokerForwardAdjusted, BenchmarkCode: spyBenchmarkCode, RetrievedAt: now,
			QueriedCodes: []string{}, OmittedCodes: allOmitted, FailedCodes: []string{}, Items: []HoldingQuantItem{},
		},
		Fundamentals: &FundamentalsSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "sec_edgar_xbrl",
			AsOf: now, RetrievedAt: now,
			QueriedCodes: []string{}, OmittedCodes: allOmitted, FailedCodes: []string{}, Items: []FundamentalItem{},
		},
		SECFilings: SECSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "sec_edgar", RetrievedAt: now,
			WindowDays: SECWindowDays, WindowTZ: WindowTimezone,
			QueriedCodes: []string{}, OmittedCodes: allOmitted, FailedCodes: []string{}, Items: []SECFilingItem{},
		},
		EarningsCalendar: EarningsSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "nasdaq_earnings_calendar",
			SourceProvider: "nasdaq_zacks_calendar", RetrievedAt: now,
			WindowDays: EarningsHorizonDays, WindowTZ: WindowTimezone,
			QueriedDates: []string{}, FailedDates: []string{}, OmittedCodes: omitted, Items: []EarningsItem{},
		},
		News: NewsSection{
			Status: StatusUnavailable, Reason: ReasonBudgetExhausted, Source: "google_news_rss", RetrievedAt: now,
			WindowDays: NewsWindowDays, WindowTZ: WindowTimezone,
			QueriedCodes: []string{}, OmittedCodes: allOmitted, FailedCodes: []string{}, Items: []NewsItem{},
		},
	}
}

// Collect 并行采集全部独立数据源：任一源失败/超时只影响自身状态，绝不吞掉已完成源，绝不返回错误。
func (c *Collector) Collect(ctx context.Context, rawCodes []string) *Snapshot {
	return c.CollectAsOf(ctx, rawCodes, c.nowFn().UTC())
}

// CollectAsOf 允许在回放或回归测试中指定精确观察时点 asOf（实时调用由 Collect 传入当前 UTC）。
func (c *Collector) CollectAsOf(ctx context.Context, rawCodes []string, asOf time.Time) *Snapshot {
	asOf = asOf.UTC()
	queried, omitted := partitionUSCodes(rawCodes, MaxHoldingsToQuery)

	snap := &Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           asOf,
		WindowTZ:              WindowTimezone,
	}

	// 先执行单次本机 OpenD 3203 批量快照查询（合并基准 ETF 与前 12 只持仓，0 订阅额度、0 历史额度），
	// 同时为 Benchmarks、HoldingsQuant 以及 Fundamentals 的 USD 总市值比值提供同源输入。
	var bp BenchmarkProvider
	if c.benchFn != nil {
		bp = c.benchFn()
	}
	benchSec, quoteMap, usdMarketCap := c.fetchBatchSnapshots(ctx, asOf, bp, queried)
	snap.Benchmarks = benchSec

	var wg sync.WaitGroup
	wg.Add(6)
	go func() {
		defer wg.Done()
		hq := c.collectHoldingsQuant(ctx, queried, omitted, quoteMap, bp)
		snap.HoldingsQuant = &hq
	}()
	go func() { defer wg.Done(); snap.Treasury = c.collectTreasury(ctx) }()
	go func() { defer wg.Done(); snap.VIX = c.collectVIX(ctx) }()
	go func() {
		defer wg.Done()
		mc := c.collectMacroCredit(ctx)
		snap.MacroCredit = &mc
	}()
	go func() {
		defer wg.Done()
		secFilings, metas := c.collectSECWithMeta(ctx, asOf, queried, omitted)
		snap.SECFilings = secFilings
		fn := c.collectFundamentals(ctx, asOf, queried, omitted, metas, usdMarketCap)
		snap.Fundamentals = &fn
	}()
	go func() {
		defer wg.Done()
		var subWg sync.WaitGroup
		subWg.Add(2)
		go func() { defer subWg.Done(); snap.EarningsCalendar = c.collectEarnings(ctx, queried, omitted) }()
		go func() { defer subWg.Done(); snap.News = c.collectNews(ctx, queried, omitted) }()
		subWg.Wait()
	}()
	wg.Wait()

	if raw, err := TrimSnapshotToByteLimit(snap, c.maxBytes); err != nil {
		if c.log != nil {
			c.log.Warn("market: 快照字节硬上限裁剪后仍超限，强制返回最小降级快照", "max_bytes", c.maxBytes, "bytes", len(raw), "err", err)
		}
		// F2 硬边界兜底：绝不静默返回超过 maxBytes 的快照
		degraded := BudgetExhaustedSnapshot(asOf, nil)
		degraded.Benchmarks.Reason = ReasonSizeLimit
		degraded.Treasury.Reason = ReasonSizeLimit
		degraded.VIX.Reason = ReasonSizeLimit
		degraded.MacroCredit.Reason = ReasonSizeLimit
		degraded.HoldingsQuant.Reason = ReasonSizeLimit
		degraded.Fundamentals.Reason = ReasonSizeLimit
		degraded.SECFilings.Reason = ReasonSizeLimit
		degraded.EarningsCalendar.Reason = ReasonSizeLimit
		degraded.News.Reason = ReasonSizeLimit
		return degraded
	}
	return snap
}

// CollectWatchlist 以当前系统 UTC 时刻采集最多 25 只美股自选股的公开市场与 SEC 数据（M5）。
func (c *Collector) CollectWatchlist(ctx context.Context, rawCodes []string) *Snapshot {
	return c.CollectWatchlistAsOf(ctx, rawCodes, c.nowFn().UTC())
}

// CollectWatchlistAsOf 为 M5 同步建单（POST /api/v1/analysis/request）读取有界缓存快照（回应 F5 / §6.3(1)）：
//   - OpenD 仅发起最多 1 次有界批量 3203 快照（<= 2s 超时），零次调用 3104/3105/3103/3212/3211；
//   - 日线（market_bars_daily）、SEC submissions、XBRL（sec_xbrl_facts）、宏观与新闻全部从本地有界缓存读取（零 25 股远程同步扇出）；
//   - 任何冷缓存或额度耗尽缺口均独立保留状态并流向 coverage_unknown -> ABSTAIN，保留既有 Collect / CollectAsOf 零改动。
func (c *Collector) CollectWatchlistAsOf(ctx context.Context, rawCodes []string, asOf time.Time) *Snapshot {
	asOf = asOf.UTC()
	queried, omitted := partitionUSCodes(rawCodes, MaxWatchlistUSQuery)

	snap := &Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           asOf,
		WindowTZ:              WindowTimezone,
	}

	var bp BenchmarkProvider
	if c.benchFn != nil {
		bp = c.benchFn()
	}
	snapCtx, snapCancel := context.WithTimeout(ctx, 2*time.Second)
	benchSec, quoteMap, usdMarketCap := c.fetchBatchSnapshots(snapCtx, asOf, bp, queried)
	snapCancel()
	snap.Benchmarks = benchSec

	hq := c.collectWatchlistCachedQuant(ctx, asOf, queried, omitted, quoteMap)
	snap.HoldingsQuant = &hq

	secFilings, metas := c.loadCachedWatchlistSEC(asOf, queried, omitted)
	snap.SECFilings = secFilings
	// maxSyncFetches = 0：仅读取 SQLite 已同步 XBRL 事实缓存，绝不在建单路径同步拉取远程 companyfacts.json
	fn := c.collectFundamentalsWithLimit(ctx, asOf, queried, omitted, metas, usdMarketCap, 0)
	snap.Fundamentals = &fn

	c.populateCachedWatchlistAux(asOf, queried, omitted, snap)
	return snap
}

const watchlistAuxCacheTTL = 30 * time.Minute

// PrewarmWatchlistData 由后台 CapitalFlowRefresher 按统一的 25 股优先级异步调用（回应 F5）：
// 依次补齐 OpenD 历史日线（3104 额度保护 remainQuota<=20）、SEC submissions + XBRL companyfacts 缓存、宏观/财报日历与新闻缓存，
// 全程监听 ctx.Done() 立即中止。
func (c *Collector) PrewarmWatchlistData(ctx context.Context, rawCodes []string) error {
	if c == nil {
		return nil
	}
	queried, _ := partitionUSCodes(rawCodes, MaxWatchlistUSQuery)
	if len(queried) == 0 {
		return nil
	}
	if err := c.PrewarmWatchlistHistory(ctx, queried); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	asOf := c.nowFn().UTC()
	if c.endpoints.SECTickersURL != "" && c.endpoints.SECSubURLTmpl != "" {
		secFilings, metas := c.collectSECWithMeta(ctx, asOf, queried, nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		itemsByCode := make(map[string][]SECFilingItem, len(queried))
		for _, it := range secFilings.Items {
			itemsByCode[it.Code] = append(itemsByCode[it.Code], it)
		}
		metaByCode := make(map[string]secSymbolSubMeta, len(metas))
		for _, m := range metas {
			metaByCode[m.code] = m
		}
		c.wlCacheMu.Lock()
		if c.wlSECCache == nil {
			c.wlSECCache = make(map[string]wlCachedSECEntry, len(queried))
		}
		for _, code := range queried {
			m, hasM := metaByCode[code]
			sc, hasS := secFilings.SafetyByCode[code]
			if hasM && m.ok && hasS && sc.QueriedOK {
				c.wlSECCache[code] = wlCachedSECEntry{
					items:    itemsByCode[code],
					scan:     sc,
					meta:     m,
					cachedAt: asOf,
				}
			}
		}
		c.wlCacheMu.Unlock()

		if c.endpoints.SECCompanyFactsTmpl != "" && c.cache != nil {
			_ = c.collectFundamentalsWithLimit(ctx, asOf, queried, nil, metas, nil, MaxWatchlistUSQuery)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	tr := c.collectTreasury(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	vx := c.collectVIX(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	mc := c.collectMacroCredit(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	ec := c.collectEarnings(ctx, queried, nil)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	nw := c.collectNews(ctx, queried, nil)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	newsByCode := make(map[string][]NewsItem, len(queried))
	for _, ni := range nw.Items {
		newsByCode[ni.Code] = append(newsByCode[ni.Code], ni)
	}
	queriedNewsOK := make(map[string]bool, len(nw.QueriedCodes))
	for _, code := range nw.QueriedCodes {
		queriedNewsOK[code] = true
	}

	c.wlCacheMu.Lock()
	c.wlMacro = &wlCachedMacroBundle{
		treasury: tr,
		vix:      vx,
		credit:   mc,
		earnings: ec,
		cachedAt: asOf,
	}
	if c.wlNews == nil {
		c.wlNews = make(map[string]wlCachedNewsEntry, len(queried))
	}
	for _, code := range queried {
		if queriedNewsOK[code] {
			c.wlNews[code] = wlCachedNewsEntry{items: newsByCode[code], cachedAt: asOf}
		}
	}
	c.wlCacheMu.Unlock()
	return nil
}

func (c *Collector) loadCachedWatchlistSEC(asOf time.Time, queried, omitted []string) (SECSection, []secSymbolSubMeta) {
	sec := SECSection{
		Status:       StatusUnavailable,
		Source:       "sec_edgar_cached",
		RetrievedAt:  asOf,
		WindowDays:   SECWindowDays,
		WindowTZ:     WindowTimezone,
		QueriedCodes: []string{},
		OmittedCodes: append([]string{}, omitted...),
		FailedCodes:  []string{},
		Items:        []SECFilingItem{},
		SafetyByCode: make(map[string]SECSafetyScan, len(queried)),
	}
	if len(queried) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec, nil
	}
	nyLoc := c.nyLoc
	if nyLoc == nil {
		nyLoc = NYLocation()
	}
	nyNow := asOf.In(nyLoc)
	todayDate := time.Date(nyNow.Year(), nyNow.Month(), nyNow.Day(), 0, 0, 0, 0, time.UTC)
	cutoffDate := todayDate.AddDate(0, 0, -SECWindowDays)
	metas := make([]secSymbolSubMeta, 0, len(queried))
	c.wlCacheMu.RLock()
	for _, code := range queried {
		entry, ok := c.wlSECCache[code]
		age := asOf.Sub(entry.cachedAt)
		// F3：严格要求 entry.cachedAt <= asOf 且未超 TTL，绝不从未来缓存时间（cachedAt > asOf）倒读晚于观察时点的公告！
		if ok && age >= 0 && age <= watchlistAuxCacheTTL {
			var filteredItems []SECFilingItem
			postAsOfDetected := false
			for _, it := range entry.items {
				parsedDate, okDate := parseStrictISODate(strings.TrimSpace(it.FilingDate))
				if strings.TrimSpace(it.FilingDate) != "" && (!okDate || parsedDate.After(todayDate)) {
					postAsOfDetected = true
					continue
				}
				if strings.TrimSpace(it.AcceptanceDateTime) != "" && !isFilingAvailableAt(it.AcceptanceDateTime, it.FilingDate, asOf, nyLoc) {
					postAsOfDetected = true
					continue
				}
				if okDate && parsedDate.Before(cutoffDate) {
					continue
				}
				filteredItems = append(filteredItems, it)
			}
			var scan SECSafetyScan
			scanValid := true
			if len(entry.meta.safetyRows) > 0 {
				var pitRows []secHistoryFilingRow
				for _, r := range entry.meta.safetyRows {
					if parsedDate, okDate := parseStrictISODate(strings.TrimSpace(r.filingDate)); !okDate || parsedDate.After(todayDate) {
						continue
					}
					if strings.TrimSpace(r.acceptedAt) != "" && !isFilingAvailableAt(r.acceptedAt, r.filingDate, asOf, nyLoc) {
						continue
					}
					pitRows = append(pitRows, r)
				}
				scan = buildSECSafetyScan(code, pitRows, cutoffDate, nyLoc)
			} else if postAsOfDetected {
				scanValid = false
			} else {
				scan = entry.scan
			}
			if scanValid {
				metaCopy := entry.meta
				if metaCopy.targetAccn != "" && !isFilingAvailableAt(metaCopy.targetAcceptedAt, metaCopy.targetFiledDate, asOf, nyLoc) {
					metaCopy.targetAccn = ""
					metaCopy.targetForm = ""
					metaCopy.targetFiledDate = ""
					metaCopy.targetAcceptedAt = ""
				}
				sec.QueriedCodes = append(sec.QueriedCodes, code)
				sec.Items = append(sec.Items, filteredItems...)
				sec.SafetyByCode[code] = scan
				metas = append(metas, metaCopy)
				continue
			}
		}
		sec.FailedCodes = append(sec.FailedCodes, code)
		sec.SafetyByCode[code] = SECSafetyScan{Code: code, QueriedOK: false}
		metas = append(metas, secSymbolSubMeta{code: code})
	}
	c.wlCacheMu.RUnlock()

	switch {
	case len(sec.QueriedCodes) == 0:
		sec.Status = StatusUnavailable
		sec.Reason = ReasonColdCache
	case len(sec.FailedCodes) > 0 || len(sec.OmittedCodes) > 0:
		sec.Status = StatusPartial
	default:
		sec.Status = StatusOK
	}
	return sec, metas
}

func (c *Collector) populateCachedWatchlistAux(asOf time.Time, queried, omitted []string, snap *Snapshot) {
	c.wlCacheMu.RLock()
	mb := c.wlMacro
	var newsItems []NewsItem
	var newsQueried, newsFailed []string
	for _, code := range queried {
		if ne, ok := c.wlNews[code]; ok && asOf.Sub(ne.cachedAt) >= 0 && asOf.Sub(ne.cachedAt) <= watchlistAuxCacheTTL {
			newsQueried = append(newsQueried, code)
			newsItems = append(newsItems, ne.items...)
		} else {
			newsFailed = append(newsFailed, code)
		}
	}
	c.wlCacheMu.RUnlock()

	if mb != nil && asOf.Sub(mb.cachedAt) >= 0 && asOf.Sub(mb.cachedAt) <= watchlistAuxCacheTTL {
		snap.Treasury = mb.treasury
		snap.VIX = mb.vix
		creditCopy := mb.credit
		snap.MacroCredit = &creditCopy
		ecCopy := mb.earnings
		ecCopy.OmittedCodes = append([]string{}, omitted...)
		snap.EarningsCalendar = ecCopy
	} else {
		snap.Treasury = TreasurySection{Status: StatusUnavailable, Reason: ReasonColdCache, Source: "us_treasury_cached", RetrievedAt: asOf}
		snap.VIX = VIXSection{Status: StatusUnavailable, Reason: ReasonColdCache, Source: "cboe_vix_cached", RetrievedAt: asOf}
		snap.MacroCredit = &MacroCreditSection{Status: StatusUnavailable, Reason: ReasonColdCache, Source: "fred_cached", RetrievedAt: asOf}
		snap.EarningsCalendar = EarningsSection{
			Status: StatusUnavailable, Reason: ReasonColdCache, Source: "nasdaq_earnings_calendar",
			SourceProvider: "nasdaq_zacks_calendar", RetrievedAt: asOf,
			WindowDays: EarningsHorizonDays, WindowTZ: WindowTimezone,
			QueriedDates: []string{}, FailedDates: []string{}, OmittedCodes: append([]string{}, omitted...), Items: []EarningsItem{},
		}
	}

	nwSec := NewsSection{
		Status: StatusUnavailable, Source: "google_news_rss_cached", RetrievedAt: asOf,
		WindowDays: NewsWindowDays, WindowTZ: WindowTimezone,
		QueriedCodes: append([]string{}, newsQueried...),
		OmittedCodes: append([]string{}, omitted...),
		FailedCodes:  append([]string{}, newsFailed...),
		Items:        append([]NewsItem{}, newsItems...),
	}
	switch {
	case len(queried) == 0:
		nwSec.Status = StatusOK
		nwSec.Reason = ReasonEmptySymbols
	case len(newsQueried) == 0:
		nwSec.Status = StatusUnavailable
		nwSec.Reason = ReasonColdCache
	case len(newsFailed) > 0 || len(omitted) > 0:
		nwSec.Status = StatusPartial
	default:
		nwSec.Status = StatusOK
	}
	snap.News = nwSec
}

// partitionUSCodes 过滤并去重合法美股代码（US.<TICKER>），按输入顺序（已按权重排序）取前 limit 只，
// 其余与非美股/畸形代码记录在 omitted（对畸形代码仅记录脱敏标记，绝不拼入 URL）。
func partitionUSCodes(rawCodes []string, limit int) (queried []string, omitted []string) {
	queried = []string{}
	omitted = []string{}
	seen := map[string]bool{}
	for _, raw := range rawCodes {
		tk, ok := ValidateUSTicker(raw)
		if !ok {
			continue
		}
		code := "US." + tk
		if seen[code] {
			continue
		}
		seen[code] = true
		if len(queried) < limit {
			queried = append(queried, code)
		} else {
			omitted = append(omitted, code)
		}
	}
	return queried, omitted
}

func classifyFetchReason(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return ReasonTimeout
	}
	if errors.Is(err, ErrBlockedDestination) {
		return ReasonBlockedDest
	}
	if errors.Is(err, ErrResponseTooLarge) {
		return ReasonSizeLimit
	}
	if errors.Is(err, errParseFailure) {
		return ReasonParseError
	}
	return ReasonUpstreamError
}

// ---- 1. OpenD 3203 大盘基准与核心持仓估值快照 ----

func (c *Collector) fetchBatchSnapshots(
	ctx context.Context,
	now time.Time,
	bp BenchmarkProvider,
	queried []string,
) (BenchmarksSection, map[string]opend.BenchmarkQuote, map[string]float64) {
	sec := BenchmarksSection{
		Status: StatusUnavailable, Source: "opend_snapshot_3203", RetrievedAt: now, Items: []BenchmarkItem{},
	}
	quoteMap := make(map[string]opend.BenchmarkQuote, len(DefaultBenchmarkCodes)+len(queried))
	usdCap := make(map[string]float64, len(queried))
	if bp == nil {
		sec.Reason = ReasonOpenDOffline
		return sec, quoteMap, usdCap
	}

	batchCodes := make([]string, 0, len(DefaultBenchmarkCodes)+len(queried))
	seenReq := make(map[string]bool, len(DefaultBenchmarkCodes)+len(queried))
	for _, code := range DefaultBenchmarkCodes {
		seenReq[code] = true
		batchCodes = append(batchCodes, code)
	}
	for _, code := range queried {
		if !seenReq[code] {
			seenReq[code] = true
			batchCodes = append(batchCodes, code)
		}
	}

	bctx, cancel := context.WithTimeout(ctx, perRequestTimeout)
	defer cancel()
	quotes, err := bp.SecuritySnapshots(bctx, batchCodes)
	if err != nil {
		sec.Reason = classifyFetchReason(ctx, err)
		return sec, quoteMap, usdCap
	}

	allowedBench := make(map[string]bool, len(DefaultBenchmarkCodes))
	for _, code := range DefaultBenchmarkCodes {
		allowedBench[code] = true
	}
	seenBench := make(map[string]bool, len(DefaultBenchmarkCodes))

	for _, q := range quotes {
		if !seenReq[q.Code] {
			continue
		}
		if len(q.CurPrice) > 32 || len(q.PrevClose) > 32 || len(q.Volume) > 32 || len(q.QuoteTimeSource) > 32 ||
			(q.ChangePct != nil && len(*q.ChangePct) > 32) {
			continue
		}
		if _, dup := quoteMap[q.Code]; !dup {
			quoteMap[q.Code] = q
			if q.MarketCap != nil {
				if mv, perr := strconv.ParseFloat(*q.MarketCap, 64); perr == nil && mv > 0 && !math.IsNaN(mv) && !math.IsInf(mv, 0) {
					usdCap[q.Code] = mv
				}
			}
		}
		if allowedBench[q.Code] && !seenBench[q.Code] {
			seenBench[q.Code] = true
			sec.Items = append(sec.Items, BenchmarkItem{
				Code:            q.Code,
				CurPrice:        q.CurPrice,
				PrevClose:       q.PrevClose,
				ChangePct:       q.ChangePct,
				Volume:          q.Volume,
				QuoteAsOf:       q.QuoteAsOf,
				QuoteTimeSource: q.QuoteTimeSource,
			})
		}
	}
	if len(sec.Items) == 0 {
		sec.Reason = ReasonUpstreamError
		return sec, quoteMap, usdCap
	}
	if len(sec.Items) < len(DefaultBenchmarkCodes) {
		sec.Status = StatusPartial
		return sec, quoteMap, usdCap
	}
	sec.Status = StatusOK
	return sec, quoteMap, usdCap
}

// ---- 2. 美国财政部每日美债收益率 CSV（含年初跨年回退）----

type treasuryRow struct {
	date string
	y2   string
	y10  string
	y30  string
}

func (c *Collector) collectTreasury(ctx context.Context) TreasurySection {
	now := c.nowFn().UTC()
	sec := TreasurySection{
		Status: StatusUnavailable, Source: "us_treasury_yield_curve", Unit: "percent", RetrievedAt: now,
	}
	year := now.In(c.nyLoc).Year()
	rows, err := c.fetchTreasuryYear(ctx, year)
	if err != nil {
		sec.Reason = classifyFetchReason(ctx, err)
		return sec
	}
	if len(rows) == 0 {
		// 1 月 1 日等年初合法零行（仅表头）：回退上一年
		prevRows, perr := c.fetchTreasuryYear(ctx, year-1)
		if perr != nil {
			sec.Reason = classifyFetchReason(ctx, perr)
			return sec
		}
		if len(prevRows) == 0 {
			sec.Reason = ReasonParseError
			return sec
		}
		rows = prevRows
	} else if len(rows) == 1 {
		// 年初仅 1 个交易日：尝试拉上一年补齐 prev_date
		if prevRows, perr := c.fetchTreasuryYear(ctx, year-1); perr == nil && len(prevRows) > 0 {
			rows = append(rows, prevRows[0])
		}
	}

	latest := rows[0]
	sec.Date = latest.date
	sec.Y2 = optStr(latest.y2)
	sec.Y10 = optStr(latest.y10)
	sec.Y30 = optStr(latest.y30)
	if latest.y2 != "" && latest.y10 != "" {
		if f10, e1 := strconv.ParseFloat(latest.y10, 64); e1 == nil {
			if f2, e2 := strconv.ParseFloat(latest.y2, 64); e2 == nil {
				sp := fmt.Sprintf("%.2f", f10-f2)
				sec.Spread10Y2Y = &sp
			}
		}
	}
	if len(rows) >= 2 {
		sec.PrevDate = rows[1].date
		sec.PrevY10 = optStr(rows[1].y10)
		sec.Status = StatusOK
	} else {
		sec.Status = StatusPartial
		sec.Reason = "single_day_only"
	}
	return sec
}

func (c *Collector) fetchTreasuryYear(ctx context.Context, year int) ([]treasuryRow, error) {
	u := fmt.Sprintf(c.endpoints.TreasuryURLTmpl, year, year)
	raw, err := c.http.Get(ctx, u, c.endpoints.TreasuryHosts, defaultGenericUserAgent, LimitTreasuryCSV)
	if err != nil {
		return nil, err
	}
	return parseTreasuryCSV(raw)
}

// parseTreasuryYield 严格校验并限制美债/FRED 收益率字段：
// 空串 / N/A / -- 视为正常缺失；有效数值须为常规十进制有限数、长度 <= 12 且 |v| < 1000，
// 拒绝超长数字字符串（如 0.000...1）、NaN/Inf 及科学计数法，防止单源撑爆 128 KiB 上限。
func parseTreasuryYield(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "N/A") || v == "--" {
		return "", true
	}
	if len(v) > 12 {
		return "", false
	}
	dotSeen := false
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if i == 0 && (ch == '+' || ch == '-') {
			continue
		}
		if ch == '.' && !dotSeen {
			dotSeen = true
			continue
		}
		if ch < '0' || ch > '9' {
			return "", false
		}
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 1000 {
		return "", false
	}
	return v, true
}

func parseTreasuryCSV(raw []byte) ([]treasuryRow, error) {
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil || len(recs) < 1 {
		return nil, fmt.Errorf("%w: empty treasury csv", errParseFailure)
	}
	idxDate, idx2, idx10, idx30 := -1, -1, -1, -1
	for i, h := range recs[0] {
		h = strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))
		switch h {
		case "Date":
			idxDate = i
		case "2 Yr":
			idx2 = i
		case "10 Yr":
			idx10 = i
		case "30 Yr":
			idx30 = i
		}
	}
	if idxDate < 0 || idx10 < 0 {
		return nil, fmt.Errorf("%w: treasury csv missing Date/10 Yr columns", errParseFailure)
	}
	var out []treasuryRow
	nonEmptyDataRows := 0
	for _, row := range recs[1:] {
		allBlank := true
		for _, cell := range row {
			if strings.TrimSpace(cell) != "" {
				allBlank = false
				break
			}
		}
		if allBlank {
			continue
		}
		nonEmptyDataRows++
		if idxDate >= len(row) {
			continue
		}
		dt, ok := normalizeMDYDate(strings.TrimSpace(row[idxDate]))
		if !ok {
			continue
		}
		get := func(idx int) (string, bool) {
			if idx < 0 || idx >= len(row) {
				return "", true
			}
			return parseTreasuryYield(row[idx])
		}
		y2, ok2 := get(idx2)
		y10, ok10 := get(idx10)
		y30, ok30 := get(idx30)
		if !ok2 || !ok10 || !ok30 {
			return nil, fmt.Errorf("%w: malformed or oversized treasury yield value", errParseFailure)
		}
		out = append(out, treasuryRow{date: dt, y2: y2, y10: y10, y30: y30})
	}
	// 有非空数据行但全部无法解析 → 格式损坏；仅合法表头（0 行）→ 返回空切片触发上一年回退
	if nonEmptyDataRows > 0 && len(out) == 0 {
		return nil, fmt.Errorf("%w: treasury csv has unparseable data rows", errParseFailure)
	}
	// 按 ISO 日期降序，最新在前
	sort.Slice(out, func(i, j int) bool { return out[i].date > out[j].date })
	return out, nil
}

// ---- 3. CBOE 官方 VIX CSV（CLOSE 与近 5 日日内 HIGH/LOW）----

func (c *Collector) collectVIX(ctx context.Context) VIXSection {
	now := c.nowFn().UTC()
	sec := VIXSection{Status: StatusUnavailable, Source: "cboe_vix_history", RetrievedAt: now}
	raw, err := c.http.Get(ctx, c.endpoints.CBOEVIXURL, c.endpoints.CBOEVIXHosts, defaultGenericUserAgent, LimitCBOEVIX)
	if err != nil {
		sec.Reason = classifyFetchReason(ctx, err)
		return sec
	}
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil || len(recs) < 2 {
		sec.Reason = ReasonParseError
		return sec
	}
	idxDate, idxHigh, idxLow, idxClose := -1, -1, -1, -1
	for i, h := range recs[0] {
		switch strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))) {
		case "DATE":
			idxDate = i
		case "HIGH":
			idxHigh = i
		case "LOW":
			idxLow = i
		case "CLOSE":
			idxClose = i
		}
	}
	if idxDate < 0 || idxClose < 0 || idxHigh < 0 || idxLow < 0 {
		sec.Reason = ReasonParseError
		return sec
	}
	type vixRow struct {
		date            string
		high, low, clos float64
	}
	var rows []vixRow
	for _, row := range recs[1:] {
		if idxDate >= len(row) || idxClose >= len(row) || idxHigh >= len(row) || idxLow >= len(row) {
			continue
		}
		dt, ok := normalizeMDYDate(strings.TrimSpace(row[idxDate]))
		if !ok {
			continue
		}
		hStr := strings.TrimSpace(row[idxHigh])
		lStr := strings.TrimSpace(row[idxLow])
		cStr := strings.TrimSpace(row[idxClose])
		if len(hStr) > 16 || len(lStr) > 16 || len(cStr) > 16 {
			continue
		}
		h, e1 := strconv.ParseFloat(hStr, 64)
		l, e2 := strconv.ParseFloat(lStr, 64)
		cl, e3 := strconv.ParseFloat(cStr, 64)
		if e1 != nil || e2 != nil || e3 != nil ||
			math.IsNaN(h) || math.IsInf(h, 0) || h < 0 || h >= 10000 ||
			math.IsNaN(l) || math.IsInf(l, 0) || l < 0 || l >= 10000 ||
			math.IsNaN(cl) || math.IsInf(cl, 0) || cl < 0 || cl >= 10000 {
			continue
		}
		rows = append(rows, vixRow{date: dt, high: h, low: l, clos: cl})
	}
	if len(rows) == 0 {
		sec.Reason = ReasonParseError
		return sec
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].date < rows[j].date })
	last := rows[len(rows)-1]
	sec.Date = last.date
	cStr := fmt.Sprintf("%.2f", last.clos)
	sec.Close = &cStr
	if len(rows) >= 2 {
		pStr := fmt.Sprintf("%.2f", rows[len(rows)-2].clos)
		sec.PrevClose = &pStr
	}
	start := len(rows) - 5
	if start < 0 {
		start = 0
	}
	hi, lo := math.Inf(-1), math.Inf(1)
	for _, rw := range rows[start:] {
		if rw.high > hi {
			hi = rw.high
		}
		if rw.low < lo {
			lo = rw.low
		}
	}
	hiStr, loStr := fmt.Sprintf("%.2f", hi), fmt.Sprintf("%.2f", lo)
	sec.High5D, sec.Low5D = &hiStr, &loStr
	sec.Status = StatusOK
	return sec
}

// ---- 4. SEC EDGAR 公告（全局限速 + 24h CIK 缓存 + 14 天美东窗口 + M4A 8-K 条款号 & 周期申报锚点）----

var allowedSECForms = map[string]bool{
	"8-K": true, "8-K/A": true,
	"10-Q": true, "10-Q/A": true,
	"10-K": true, "10-K/A": true,
	"20-F": true, "20-F/A": true,
	"40-F": true, "40-F/A": true,
	"NT 10-Q": true, "NT 10-Q/A": true,
	"NT 10-K": true, "NT 10-K/A": true,
	"NT 20-F": true, "NT 20-F/A": true,
	"NT 40-F": true, "NT 40-F/A": true,
	"6-K": true, "4": true,
}

func (c *Collector) secThrottleWait(ctx context.Context) error {
	c.secMu.Lock()
	defer c.secMu.Unlock()
	if !c.secLastReq.IsZero() && c.secMinGap > 0 {
		wait := c.secMinGap - time.Since(c.secLastReq)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	c.secLastReq = time.Now()
	return nil
}

func (c *Collector) getSECTickers(ctx context.Context) (map[string]string, error) {
	c.secMu.Lock()
	if c.secTickers != nil && c.nowFn().Sub(c.secTickersAt) < secTickerCacheTTL {
		m := c.secTickers
		c.secMu.Unlock()
		return m, nil
	}
	c.secMu.Unlock()

	if err := c.secThrottleWait(ctx); err != nil {
		return nil, err
	}
	raw, err := c.http.Get(ctx, c.endpoints.SECTickersURL, c.endpoints.SECHosts, defaultSECUserAgent, LimitSECTickers)
	if err != nil {
		return nil, err
	}
	var parsed map[string]struct {
		CIK    int64  `json:"cik_str"`
		Ticker string `json:"ticker"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: sec tickers json: %v", errParseFailure, err)
	}
	out := make(map[string]string, len(parsed))
	for _, entry := range parsed {
		tk := strings.ToUpper(strings.TrimSpace(entry.Ticker))
		if tk != "" && entry.CIK > 0 {
			out[tk] = fmt.Sprintf("%010d", entry.CIK)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: sec tickers empty", errParseFailure)
	}
	c.secMu.Lock()
	c.secTickers = out
	c.secTickersAt = c.nowFn()
	c.secMu.Unlock()
	return out, nil
}

// parseStrictISODate 严格解析 YYYY-MM-DD（禁止任意附加字符、换行或标签文本）。
func parseStrictISODate(s string) (time.Time, bool) {
	if len(s) != 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Format("2006-01-02") != s {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func (c *Collector) collectSEC(ctx context.Context, queried, omitted []string) SECSection {
	sec, _ := c.collectSECWithMeta(ctx, c.nowFn().UTC(), queried, omitted)
	return sec
}

func (c *Collector) collectSECWithMeta(
	ctx context.Context,
	asOf time.Time,
	queried, omitted []string,
) (SECSection, []secSymbolSubMeta) {
	sec := SECSection{
		Status: StatusUnavailable, Source: "sec_edgar", RetrievedAt: asOf,
		WindowDays: SECWindowDays, WindowTZ: WindowTimezone,
		QueriedCodes: []string{}, OmittedCodes: append([]string{}, omitted...),
		FailedCodes: []string{}, Items: []SECFilingItem{},
		SafetyByCode: make(map[string]SECSafetyScan, len(queried)),
	}
	metas := make([]secSymbolSubMeta, 0, len(queried))
	if len(queried) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec, metas
	}
	tickersMap, err := c.getSECTickers(ctx)
	if err != nil {
		sec.Reason = classifyFetchReason(ctx, err)
		sec.FailedCodes = append(sec.FailedCodes, queried...)
		for _, code := range queried {
			metas = append(metas, secSymbolSubMeta{code: code, parseFail: errors.Is(err, errParseFailure)})
		}
		return sec, metas
	}
	nyNow := asOf.In(c.nyLoc)
	todayDate := time.Date(nyNow.Year(), nyNow.Month(), nyNow.Day(), 0, 0, 0, 0, time.UTC)
	cutoffDate := todayDate.AddDate(0, 0, -SECWindowDays)
	parseFailCount := 0
	hadInvalidDates := false

	for _, code := range queried {
		if ctx.Err() != nil {
			sec.FailedCodes = append(sec.FailedCodes, code)
			metas = append(metas, secSymbolSubMeta{code: code})
			continue
		}
		tk, _ := ValidateUSTicker(code)
		cik, ok := tickersMap[tk]
		if !ok {
			// SEC 用连字符存部分分类股（如 BRK-B）
			cik, ok = tickersMap[strings.ReplaceAll(tk, ".", "-")]
		}
		if !ok {
			sec.FailedCodes = append(sec.FailedCodes, code)
			metas = append(metas, secSymbolSubMeta{code: code})
			continue
		}
		if err := c.secThrottleWait(ctx); err != nil {
			sec.FailedCodes = append(sec.FailedCodes, code)
			metas = append(metas, secSymbolSubMeta{code: code, cik: cik})
			continue
		}
		u := fmt.Sprintf(c.endpoints.SECSubURLTmpl, cik)
		raw, err := c.http.Get(ctx, u, c.endpoints.SECHosts, defaultSECUserAgent, LimitSECSubmission)
		if err != nil {
			sec.FailedCodes = append(sec.FailedCodes, code)
			metas = append(metas, secSymbolSubMeta{code: code, cik: cik})
			continue
		}
		var sub struct {
			Filings *struct {
				Recent *struct {
					Form               *[]string         `json:"form"`
					FilingDate         *[]string         `json:"filingDate"`
					ReportDate         []string          `json:"reportDate"`
					AcceptanceDateTime []string          `json:"acceptanceDateTime"`
					AccessionNumber    []string          `json:"accessionNumber"`
					Items              []json.RawMessage `json:"items"`
					Description        []string          `json:"primaryDocDescription"`
				} `json:"recent"`
			} `json:"filings"`
		}
		if err := json.Unmarshal(raw, &sub); err != nil ||
			sub.Filings == nil || sub.Filings.Recent == nil ||
			sub.Filings.Recent.Form == nil || sub.Filings.Recent.FilingDate == nil ||
			len(*sub.Filings.Recent.Form) != len(*sub.Filings.Recent.FilingDate) {
			sec.FailedCodes = append(sec.FailedCodes, code)
			parseFailCount++
			metas = append(metas, secSymbolSubMeta{code: code, cik: cik, parseFail: true})
			continue
		}
		rec := sub.Filings.Recent
		forms := *rec.Form
		dates := *rec.FilingDate

		meta := secSymbolSubMeta{
			code:         code,
			cik:          cik,
			ok:           true,
			accnAccepted: make(map[string]string, 64),
		}

		var symItems []SECFilingItem
		var safetyRows []secHistoryFilingRow
		symTruncated := 0
		symInvalidDates := 0
		for i := 0; i < len(forms); i++ {
			form := strings.ToUpper(strings.TrimSpace(datesSafeAt(forms, i)))
			fDate := strings.TrimSpace(dates[i])
			parsedDate, ok := parseStrictISODate(fDate)
			if !ok || parsedDate.After(todayDate) {
				// F1：严格拒绝非法格式或未来日期，绝不原样透传，且向下标记降级
				symInvalidDates++
				continue
			}

			accn := ""
			if i < len(rec.AccessionNumber) {
				accn = normalizeSECAccn(rec.AccessionNumber[i])
			}
			accAt := ""
			if i < len(rec.AcceptanceDateTime) {
				accAt = normalizeAcceptanceTime(rec.AcceptanceDateTime[i])
			}
			if accn != "" && accAt != "" {
				meta.accnAccepted[accn] = accAt
			}
			// 若精确 acceptanceDateTime 晚于观察时点 asOf（回放场景），不纳入当前时点可见集合
			if accAt != "" && !isFilingAvailableAt(accAt, fDate, asOf, c.nyLoc) {
				continue
			}

			var rowItemCodes []string
			if i < len(rec.Items) {
				rowItemCodes = parseSECItemsEntry(rec.Items[i])
			}
			repDate := ""
			if i < len(rec.ReportDate) {
				if _, rok := parseStrictISODate(strings.TrimSpace(rec.ReportDate[i])); rok {
					repDate = strings.TrimSpace(rec.ReportDate[i])
				}
			}
			safetyRows = append(safetyRows, secHistoryFilingRow{
				form:       form,
				filingDate: fDate,
				reportDate: repDate,
				acceptedAt: accAt,
				accn:       accn,
				items:      rowItemCodes,
			})

			// 记录最新一条已公开可用的周期/修订报表作为 XBRL 同步目标（recent 按最新在前排列）
			if meta.targetAccn == "" && accn != "" && periodicXBRLForms[form] && isFilingAvailableAt(accAt, fDate, asOf, c.nyLoc) {
				meta.targetAccn = accn
				meta.targetForm = form
				meta.targetFiledDate = fDate
				meta.targetAcceptedAt = accAt
			}

			if !allowedSECForms[form] || parsedDate.Before(cutoffDate) {
				continue
			}
			if len(symItems) >= MaxSECPerSymbol {
				// F6：窗口内符合表单条件但超出单标的上限的条目必须计入 truncated_count
				symTruncated++
				continue
			}
			desc := ""
			if i < len(rec.Description) {
				desc = SanitizeExternalText(rec.Description[i], MaxTitleRunes)
			}
			symItems = append(symItems, SECFilingItem{
				Code:               code,
				Form:               form,
				FilingDate:         fDate,
				ReportDate:         repDate,
				AcceptanceDateTime: accAt,
				AccessionNumber:    accn,
				Items:              rowItemCodes,
				Description:        desc,
			})
		}
		if symInvalidDates > 0 && len(symItems) == 0 && meta.targetAccn == "" {
			// 全是无效/未来日期时绝不伪装成“成功无事件”
			sec.FailedCodes = append(sec.FailedCodes, code)
			parseFailCount++
			meta.ok = false
			meta.parseFail = true
			metas = append(metas, meta)
			continue
		}
		if symInvalidDates > 0 {
			hadInvalidDates = true
		}
		meta.safetyRows = append([]secHistoryFilingRow(nil), safetyRows...)
		sec.SafetyByCode[code] = buildSECSafetyScan(code, safetyRows, cutoffDate, c.nyLoc)
		sec.QueriedCodes = append(sec.QueriedCodes, code)
		sec.Items = append(sec.Items, symItems...)
		sec.TruncatedCount += symTruncated
		metas = append(metas, meta)
	}

	switch {
	case len(sec.QueriedCodes) == 0:
		sec.Status = StatusUnavailable
		switch {
		case ctx.Err() != nil:
			sec.Reason = ReasonTimeout
		case parseFailCount > 0:
			sec.Reason = ReasonParseError
		default:
			sec.Reason = ReasonUpstreamError
		}
	case len(sec.FailedCodes) > 0 || len(sec.OmittedCodes) > 0 || sec.TruncatedCount > 0 || hadInvalidDates:
		sec.Status = StatusPartial
		if hadInvalidDates && sec.Reason == "" {
			sec.Reason = ReasonParseError
		}
	default:
		sec.Status = StatusOK
	}
	return sec, metas
}

func datesSafeAt(sl []string, idx int) string {
	if idx < 0 || idx >= len(sl) {
		return ""
	}
	return sl[idx]
}

// ---- 5. Nasdaq 未来 7 日预计财报日历（美东日历，按日查询后本地求交集，零持仓外泄）----

type nasdaqEarningsRow struct {
	Symbol      string `json:"symbol"`
	Time        string `json:"time"`
	EPSForecast string `json:"epsForecast"`
}

func (c *Collector) collectEarnings(ctx context.Context, queried, omitted []string) EarningsSection {
	now := c.nowFn().UTC()
	sec := EarningsSection{
		Status: StatusUnavailable, Source: "nasdaq_earnings_calendar",
		SourceProvider: "nasdaq_zacks_calendar", RetrievedAt: now,
		WindowDays: EarningsHorizonDays, WindowTZ: WindowTimezone,
		QueriedDates: []string{}, FailedDates: []string{},
		OmittedCodes: append([]string{}, omitted...), Items: []EarningsItem{},
	}
	wantTickers := map[string]string{} // ticker -> US.TICKER
	for _, code := range queried {
		if tk, ok := ValidateUSTicker(code); ok {
			wantTickers[tk] = code
		}
	}
	if len(wantTickers) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec
	}

	nyToday := now.In(c.nyLoc)
	var dates []string
	for offset := 0; offset < EarningsHorizonDays; offset++ {
		d := nyToday.AddDate(0, 0, offset)
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			continue
		}
		dates = append(dates, d.Format("2006-01-02"))
	}

	seenItems := map[string]bool{}
	parseFailCount := 0
	for _, ds := range dates {
		if ctx.Err() != nil {
			sec.FailedDates = append(sec.FailedDates, ds)
			continue
		}
		u := fmt.Sprintf(c.endpoints.NasdaqCalTmpl, ds)
		raw, err := c.http.Get(ctx, u, c.endpoints.NasdaqHosts, defaultGenericUserAgent, LimitNasdaqCal)
		if err != nil {
			sec.FailedDates = append(sec.FailedDates, ds)
			continue
		}
		var resp struct {
			Data *struct {
				Rows json.RawMessage `json:"rows"`
			} `json:"data"`
			Status *struct {
				RCode *int `json:"rCode"`
			} `json:"status"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			sec.FailedDates = append(sec.FailedDates, ds)
			parseFailCount++
			continue
		}
		// F3：校验上游状态与必需 envelope，拒绝错误响应或缺失 data/rows 节点
		if resp.Status != nil && resp.Status.RCode != nil && *resp.Status.RCode != 200 {
			sec.FailedDates = append(sec.FailedDates, ds)
			parseFailCount++
			continue
		}
		if resp.Data == nil || len(resp.Data.Rows) == 0 {
			sec.FailedDates = append(sec.FailedDates, ds)
			parseFailCount++
			continue
		}
		trimmedRows := bytes.TrimSpace(resp.Data.Rows)
		var rows []nasdaqEarningsRow
		if bytes.Equal(trimmedRows, []byte("null")) {
			// 上游合法空日可能返回 rows:null，但必须伴随显式 status.rCode==200
			if resp.Status == nil || resp.Status.RCode != nil && *resp.Status.RCode != 200 || resp.Status.RCode == nil {
				sec.FailedDates = append(sec.FailedDates, ds)
				parseFailCount++
				continue
			}
		} else if err := json.Unmarshal(trimmedRows, &rows); err != nil {
			sec.FailedDates = append(sec.FailedDates, ds)
			parseFailCount++
			continue
		}

		sec.QueriedDates = append(sec.QueriedDates, ds)
		for _, row := range rows {
			sym := strings.ToUpper(strings.TrimSpace(row.Symbol))
			code, hit := wantTickers[sym]
			if !hit {
				continue
			}
			// F2：按 (code, date) 去重，防止上游重复行放大快照
			dedupKey := code + "|" + ds
			if seenItems[dedupKey] {
				continue
			}
			seenItems[dedupKey] = true
			if len(sec.Items) >= MaxEarningsItems {
				sec.TruncatedCount++
				continue
			}
			tod := normalizeNasdaqTimeOfDay(row.Time)
			var eps *string
			if v := SanitizeExternalText(row.EPSForecast, 32); v != "" && v != "N/A" && v != "--" {
				eps = &v
			}
			sec.Items = append(sec.Items, EarningsItem{
				Code:           code,
				Date:           ds,
				DateCertainty:  "estimated_unconfirmed",
				SourceProvider: "nasdaq_zacks_calendar",
				TimeOfDay:      tod,
				EPSForecast:    eps,
			})
		}
	}

	switch {
	case len(sec.QueriedDates) == 0:
		sec.Status = StatusUnavailable
		switch {
		case ctx.Err() != nil:
			sec.Reason = ReasonTimeout
		case parseFailCount > 0:
			sec.Reason = ReasonParseError
		default:
			sec.Reason = ReasonUpstreamError
		}
	case len(sec.FailedDates) > 0 || len(sec.OmittedCodes) > 0 || sec.TruncatedCount > 0:
		sec.Status = StatusPartial
	default:
		sec.Status = StatusOK
	}
	return sec
}

func normalizeNasdaqTimeOfDay(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(low, "pre-market"), strings.Contains(low, "before"):
		return "BMO"
	case strings.Contains(low, "after-hours"), strings.Contains(low, "after"):
		return "AMC"
	default:
		return "unknown"
	}
}

// ---- 6. Google News RSS（仅纯文本标题、发布时间与来源名，绝不输出跟踪 URL）----

type rssDoc struct {
	XMLName xml.Name `xml:"rss"`
	Channel *struct {
		Items []struct {
			Title   string `xml:"title"`
			PubDate string `xml:"pubDate"`
			Source  string `xml:"source"`
		} `xml:"item"`
	} `xml:"channel"`
}

func (c *Collector) collectNews(ctx context.Context, queried, omitted []string) NewsSection {
	now := c.nowFn().UTC()
	sec := NewsSection{
		Status: StatusUnavailable, Source: "google_news_rss", RetrievedAt: now,
		WindowDays: NewsWindowDays, WindowTZ: WindowTimezone,
		QueriedCodes: []string{}, OmittedCodes: append([]string{}, omitted...),
		FailedCodes: []string{}, Items: []NewsItem{},
	}
	if len(queried) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec
	}
	cutoff := now.Add(-time.Duration(NewsWindowDays) * 24 * time.Hour)

	type oneRes struct {
		code      string
		ok        bool
		parseFail bool
		items     []NewsItem
		truncated int
	}
	results := make([]oneRes, len(queried))
	sem := make(chan struct{}, 2) // 受控并发 2
	var wg sync.WaitGroup
	for i, code := range queried {
		wg.Add(1)
		go func(idx int, code string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = oneRes{code: code, ok: false}
				return
			}
			tk, _ := ValidateUSTicker(code)
			u := fmt.Sprintf(c.endpoints.GoogleNewsTmpl, url.QueryEscape(tk))
			raw, err := c.http.Get(ctx, u, c.endpoints.GoogleNewsHosts, defaultGenericUserAgent, LimitGoogleRSS)
			if err != nil {
				results[idx] = oneRes{code: code, ok: false}
				return
			}
			var doc rssDoc
			// F3：严格校验 <rss> 根元素与 <channel> 节点，拒绝非 RSS XML/HTML 错误页
			if err := xml.Unmarshal(raw, &doc); err != nil || doc.Channel == nil {
				results[idx] = oneRes{code: code, ok: false, parseFail: true}
				return
			}
			var items []NewsItem
			truncated := 0
			for _, it := range doc.Channel.Items {
				pubTime, pubStr := parseRSSDate(it.PubDate)
				if !pubTime.IsZero() && pubTime.Before(cutoff) {
					continue
				}
				title := SanitizeExternalText(it.Title, MaxTitleRunes)
				if title == "" {
					continue
				}
				if len(items) >= MaxNewsPerSymbol {
					// F6：窗口内且标题有效的超限新闻计入 truncated_count
					truncated++
					continue
				}
				pub := SanitizeExternalText(it.Source, MaxPublisherRunes)
				if pub == "" {
					pub = "unknown"
				}
				items = append(items, NewsItem{
					Code:        code,
					Title:       title,
					PublishedAt: pubStr,
					Publisher:   pub,
				})
			}
			results[idx] = oneRes{code: code, ok: true, items: items, truncated: truncated}
		}(i, code)
	}
	wg.Wait()

	parseFailCount := 0
	for _, r := range results {
		if r.ok {
			sec.QueriedCodes = append(sec.QueriedCodes, r.code)
			sec.Items = append(sec.Items, r.items...)
			sec.TruncatedCount += r.truncated
		} else {
			sec.FailedCodes = append(sec.FailedCodes, r.code)
			if r.parseFail {
				parseFailCount++
			}
		}
	}
	switch {
	case len(sec.QueriedCodes) == 0:
		sec.Status = StatusUnavailable
		switch {
		case ctx.Err() != nil:
			sec.Reason = ReasonTimeout
		case parseFailCount > 0:
			sec.Reason = ReasonParseError
		default:
			sec.Reason = ReasonUpstreamError
		}
	case len(sec.FailedCodes) > 0 || len(sec.OmittedCodes) > 0 || sec.TruncatedCount > 0:
		sec.Status = StatusPartial
	default:
		sec.Status = StatusOK
	}
	return sec
}

func parseRSSDate(s string) (time.Time, string) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), t.UTC().Format(time.RFC3339)
		}
	}
	return time.Time{}, "unknown"
}

func normalizeMDYDate(s string) (string, bool) {
	for _, layout := range []string{"01/02/2006", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02"), true
		}
	}
	return "", false
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}
