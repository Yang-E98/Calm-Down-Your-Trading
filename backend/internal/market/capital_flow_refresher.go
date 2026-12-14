package market

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// CapitalFlowProvider 抽象 OpenD 3212/3211 只读常规时段资金流能力（*opend.Client 天然满足）。
type CapitalFlowProvider interface {
	CapitalDistribution(ctx context.Context, code string) (opend.CapitalDistributionSnapshot, error)
	CapitalFlowDaily(ctx context.Context, code, beginDate, endDate string) ([]opend.CapitalFlowDayRow, error)
}

// CapitalFlowStore 抽象 SQLite 自选池与资金流缓存读写接口（*store.Store 天然满足）。
type CapitalFlowStore interface {
	ListWatchlistItems(ctx context.Context, includeRemoved bool) ([]store.WatchlistItem, error)
	LoadMarketDailyBars(ctx context.Context, market, code string) (store.MarketRehabState, bool, []store.MarketDailyBar, error)
	UpsertCapitalFlowCache(ctx context.Context, row store.CapitalFlowCacheRow) error
}

// CapitalFlowRefresher 是后台单飞节流的常规时段（RTH）历史日线、SEC/XBRL 与分档资金流预热器（BRIEF-20261209-M5 v4 §6.3）：
//   - 严禁在同步 HTTP /analysis/request 或 /watchlist 请求路径内逐股阻塞调用 3212/3211 或 3103/3104/3105；
//   - 严格沿用 is_held -> pinned -> code 排序且最多处理前 25 支受支持美股（回应 F5），自动跳过 SG.*；
//   - 仅当源数据日期、收盘时点、真实 5 日历史与同日收盘日线全部核验一致时才写入 RTH_COMPLETED，绝不用拉取时刻重贴旧源标签或拿 1 天充当 5 天（回应 F2）。
type CapitalFlowRefresher struct {
	log              *slog.Logger
	store            CapitalFlowStore
	providerFn       func() CapitalFlowProvider
	heldCodesFn      func() map[string]bool
	heldCodesCtxFn   func(ctx context.Context) map[string]bool
	historyPrewarmer func(ctx context.Context, codes []string) error
	stepGap          time.Duration
	nowFn            func() time.Time
	nyLoc            *time.Location
	mu               sync.Mutex
}

func NewCapitalFlowRefresher(log *slog.Logger, st CapitalFlowStore, providerFn func() CapitalFlowProvider) *CapitalFlowRefresher {
	if log == nil {
		log = slog.Default()
	}
	return &CapitalFlowRefresher{
		log:        log,
		store:      st,
		providerFn: providerFn,
		stepGap:    1150 * time.Millisecond,
		nowFn:      time.Now,
		nyLoc:      NYLocation(),
	}
}

func (r *CapitalFlowRefresher) SetStepGap(d time.Duration) {
	if d >= 0 {
		r.stepGap = d
	}
}

func (r *CapitalFlowRefresher) SetNow(fn func() time.Time) {
	if fn != nil {
		r.nowFn = fn
	}
}

// SetHeldCodesProvider 注入当前已知美股持仓集合，使后台预热与建单共享同一 25 股优先级（is_held -> pinned -> code）。
func (r *CapitalFlowRefresher) SetHeldCodesProvider(fn func() map[string]bool) {
	r.heldCodesFn = fn
}

// SetHeldCodesContextProvider 注入可取消的后台 REAL 持仓代码刷新提供者（仅在后台预热中按节流周期运行，绝不阻塞同步 GET）。
func (r *CapitalFlowRefresher) SetHeldCodesContextProvider(fn func(ctx context.Context) map[string]bool) {
	r.heldCodesCtxFn = fn
}

// SetHistoryPrewarmer 注入后台日线（3104/3105/3103）与 SEC/XBRL 缓存预热函数（回应 F5）。
func (r *CapitalFlowRefresher) SetHistoryPrewarmer(fn func(ctx context.Context, codes []string) error) {
	r.historyPrewarmer = fn
}

// RunLoop 在后台周期性预热美股自选池的历史日线与 RTH 资金流缓存（默认每 15 分钟一轮，启动后延迟 5s 首轮预热）。
func (r *CapitalFlowRefresher) RunLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	initTimer := time.NewTimer(5 * time.Second)
	select {
	case <-ctx.Done():
		initTimer.Stop()
		return
	case <-initTimer.C:
	}
	_ = r.RefreshOnce(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = r.RefreshOnce(ctx)
		}
	}
}

// RefreshOnce 单飞执行一轮最多 25 只优先级美股的历史缓存预热 + 3212/3211 RTH 资金流刷新。
func (r *CapitalFlowRefresher) RefreshOnce(ctx context.Context) error {
	if r == nil || r.store == nil {
		return nil
	}
	if !r.mu.TryLock() {
		return nil // 已有单飞刷新在途，直接跳过
	}
	defer r.mu.Unlock()

	items, err := r.store.ListWatchlistItems(ctx, false)
	if err != nil {
		return err
	}
	var heldMap map[string]bool
	if r.heldCodesCtxFn != nil {
		heldMap = r.heldCodesCtxFn(ctx)
	} else if r.heldCodesFn != nil {
		heldMap = r.heldCodesFn()
	}
	usItems, _ := PrioritizeWatchlistUSItems(items, heldMap)
	if len(usItems) == 0 {
		return nil
	}

	if r.historyPrewarmer != nil {
		codes := make([]string, 0, len(usItems))
		for _, it := range usItems {
			codes = append(codes, it.Code)
		}
		if err := r.historyPrewarmer(ctx, codes); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}

	var p CapitalFlowProvider
	if r.providerFn != nil {
		p = r.providerFn()
	}
	if p == nil {
		return nil
	}

	now := r.nowFn().UTC()
	nowNY := now.In(r.nyLoc)
	endDate := nowNY.Format("2006-01-02")
	beginDate := nowNY.AddDate(0, 0, -21).Format("2006-01-02")

	for idx, it := range usItems {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if idx > 0 && r.stepGap > 0 {
			timer := time.NewTimer(r.stepGap)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		r.refreshOneSymbol(ctx, p, it, beginDate, endDate)
	}
	return nil
}

func (r *CapitalFlowRefresher) refreshOneSymbol(
	ctx context.Context,
	p CapitalFlowProvider,
	it store.WatchlistItem,
	beginDate, endDate string,
) {
	now := r.nowFn().UTC()
	nowNY := now.In(r.nyLoc)
	expectedCompletedDate := LatestCompletedNYSETradingDate(now)

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	dist, distErr := p.CapitalDistribution(cctx, it.Code)
	cancel()

	if distErr != nil {
		status := "unavailable_network"
		if errors.Is(distErr, opend.ErrQuotePermissionUnavailable) {
			status = "unavailable_permission"
		}
		_ = r.store.UpsertCapitalFlowCache(ctx, store.CapitalFlowCacheRow{
			Market:      it.Market,
			Code:        it.Code,
			TradingDate: expectedCompletedDate,
			SessionType: "UNAVAILABLE",
			FlowStatus:  status,
			SampledAt:   now,
		})
		return
	}

	if r.stepGap > 0 {
		timer := time.NewTimer(r.stepGap)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	fctx, fcancel := context.WithTimeout(ctx, 5*time.Second)
	dailyRows, flowErr := p.CapitalFlowDaily(fctx, it.Code, beginDate, endDate)
	fcancel()

	// 1. 仅保留合法 NYSE 交易日且已完结收盘（Date <= expectedCompletedDate）的 3211 日度资金流序列。
	completedByDate := make(map[string]opend.CapitalFlowDayRow)
	var completed []opend.CapitalFlowDayRow
	if flowErr == nil && len(dailyRows) > 0 {
		for _, dr := range dailyRows {
			if IsNYSETradingDay(dr.Date) && dr.Date <= expectedCompletedDate {
				completedByDate[dr.Date] = dr
			}
		}
		for _, dr := range completedByDate {
			completed = append(completed, dr)
		}
		sort.Slice(completed, func(i, j int) bool { return completed[i].Date < completed[j].Date })
	}

	// 2. 核验 3212 分档分布自身的源时间戳是否对应某个已完成常规交易时段（严禁用拉取时间 now 伪造或重贴日期标签）。
	distSourceDate := ""
	distSourceCompleted := false
	var distSourceTime time.Time
	if dist.UpdateAsOf != nil && !dist.UpdateAsOf.IsZero() {
		distSourceTime = dist.UpdateAsOf.UTC()
		candDate := distSourceTime.In(r.nyLoc).Format("2006-01-02")
		closeUTC := RTHCloseUTC(candDate, r.nyLoc)
		if !closeUTC.IsZero() && !distSourceTime.Before(closeUTC) && candDate <= expectedCompletedDate {
			distSourceDate = candDate
			distSourceCompleted = true
		} else if IsNYSETradingDay(candDate) {
			distSourceDate = candDate
		}
	}

	// 3. 按 NYSE 交易日历严格逐日对齐近 5 个连续交易日的 3211 资金流与日线成交额（回应 F2）：
	// 若 5 个日历交易日中任意一天在 3211 或缓存日线缺失（例如 3211 缺 12-07 拿 12-02 充数），一律拒绝标为 RTH_COMPLETED！
	closedBarsByDate := make(map[string]store.MarketDailyBar)
	if _, ok, bars, berr := r.store.LoadMarketDailyBars(ctx, it.Market, it.Code); berr == nil && ok && len(bars) > 0 {
		for _, b := range bars {
			if IsNYSETradingDay(b.BarDate) && b.BarDate <= expectedCompletedDate && b.Close > 0 && b.Volume > 0 {
				closedBarsByDate[b.BarDate] = b
			}
		}
	}

	aligned5DForDate := func(targetDate string) (
		lastRow opend.CapitalFlowDayRow,
		main5D, turn1D, turn5D float64,
		days []store.CapitalFlowCacheDay,
		ok5D bool,
	) {
		expectedDates, okCal := TrailingNYSETradingDates(targetDate, 5)
		if !okCal {
			return opend.CapitalFlowDayRow{}, 0, 0, 0, nil, false
		}
		days = make([]store.CapitalFlowCacheDay, 0, 5)
		for _, d := range expectedDates {
			dr, hasFlow := completedByDate[d]
			b, hasBar := closedBarsByDate[d]
			if !hasFlow || !hasBar || b.Close <= 0 || b.Volume <= 0 {
				return opend.CapitalFlowDayRow{}, 0, 0, 0, nil, false
			}
			dayTurn := b.Close * float64(b.Volume)
			main5D += dr.MainInFlow
			turn5D += dayTurn
			days = append(days, store.CapitalFlowCacheDay{
				Date:        dr.Date,
				InFlow:      dr.InFlow,
				MainInFlow:  dr.MainInFlow,
				SmlInFlow:   dr.SmlInFlow,
				RTHTurnover: dayTurn,
			})
		}
		lastBar := closedBarsByDate[targetDate]
		turn1D = lastBar.Close * float64(lastBar.Volume)
		if turn1D <= 0 || turn5D <= 0 {
			return opend.CapitalFlowDayRow{}, 0, 0, 0, nil, false
		}
		return completedByDate[targetDate], main5D, turn1D, turn5D, days, true
	}

	isDuringRTH := isUSWeekdayDuringRTH(nowNY)

	// 路径 A：盘后/休市且 3212 自身已核验为某交易日收盘后快照，且 3211 与日线均具备逐日重合的完整 5 日历史。
	// 注意：TradingDate 与 SampledAt 严格保留源交易日（如昨日旧 3212 保留昨日日期与源时刻，绝不重贴为今日！）。
	if !isDuringRTH && distSourceCompleted && distSourceDate != "" {
		if _, main5D, turn1D, turn5D, cacheDays, okAligned := aligned5DForDate(distSourceDate); okAligned {
			status := "live"
			sampledAt := distSourceTime
			if distSourceDate < expectedCompletedDate {
				status = "cached"
			} else if now.After(distSourceTime) {
				sampledAt = now
			}
			_ = r.store.UpsertCapitalFlowCache(ctx, store.CapitalFlowCacheRow{
				Market:        it.Market,
				Code:          it.Code,
				TradingDate:   distSourceDate,
				SessionType:   "RTH_COMPLETED",
				FlowStatus:    status,
				InSuper:       dist.InSuper,
				InBig:         dist.InBig,
				InMid:         dist.InMid,
				InSmall:       dist.InSmall,
				OutSuper:      dist.OutSuper,
				OutBig:        dist.OutBig,
				OutMid:        dist.OutMid,
				OutSmall:      dist.OutSmall,
				MainNet1D:     dist.MainNetInflow(),
				SmallNet1D:    dist.SmallNetInflow(),
				MainNet5D:     main5D,
				RTHTurnover1D: turn1D,
				RTHTurnover5D: turn5D,
				Days:          cacheDays,
				SampledAt:     sampledAt,
			})
			return
		}
	}

	// 路径 B：盘中（或 3212 尚未完结今日收盘），但 3211 与日线已完整覆盖上一完成交易日 expectedCompletedDate 的逐日对齐 5 日历史。
	if lastRow, main5D, turn1D, turn5D, cacheDays, okAligned := aligned5DForDate(expectedCompletedDate); okAligned {
		closeUTC := RTHCloseUTC(expectedCompletedDate, r.nyLoc)
		if !closeUTC.IsZero() {
			_ = r.store.UpsertCapitalFlowCache(ctx, store.CapitalFlowCacheRow{
				Market:        it.Market,
				Code:          it.Code,
				TradingDate:   expectedCompletedDate,
				SessionType:   "RTH_COMPLETED",
				FlowStatus:    "cached",
				MainNet1D:     lastRow.MainInFlow,
				SmallNet1D:    lastRow.SmlInFlow,
				MainNet5D:     main5D,
				RTHTurnover1D: turn1D,
				RTHTurnover5D: turn5D,
				Days:          cacheDays,
				SampledAt:     closeUTC,
			})
			return
		}
	}

	// 路径 C：3211 缺失/缺日错位/不足 5 日、3212 为盘中残缺值、或源日期与同日收盘日线不齐 —— 严禁写入 RTH_COMPLETED！
	// 注意：session_type 与 flow_status 必须同时满足 SQLite v9 market_capital_flow_cache CHECK 约束。
	incompleteDate := distSourceDate
	if incompleteDate == "" && len(completed) > 0 {
		incompleteDate = completed[len(completed)-1].Date
	}
	sampledAt := now
	if !distSourceTime.IsZero() {
		sampledAt = distSourceTime
	}
	sessionType := "UNAVAILABLE"
	flowStatus := "unavailable_network"
	if isDuringRTH {
		sessionType = "RTH_LIVE"
		flowStatus = "live"
	} else if dist.TotalGrossActivity() == 0 && len(completed) == 0 {
		sessionType = "UNAVAILABLE"
		flowStatus = "unavailable_holiday"
	}
	_ = r.store.UpsertCapitalFlowCache(ctx, store.CapitalFlowCacheRow{
		Market:      it.Market,
		Code:        it.Code,
		TradingDate: incompleteDate,
		SessionType: sessionType,
		FlowStatus:  flowStatus,
		SampledAt:   sampledAt,
	})
}

func isUSWeekdayDuringRTH(nowNY time.Time) bool {
	todayStr := nowNY.Format("2006-01-02")
	if !IsNYSETradingDay(todayStr) {
		return false
	}
	mins := nowNY.Hour()*60 + nowNY.Minute()
	closeMins := 16 * 60
	if IsNYSEHalfDay(todayStr) {
		closeMins = 13 * 60
	}
	return mins >= 9*60+30 && mins < closeMins
}
