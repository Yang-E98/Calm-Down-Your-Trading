package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

// WatchlistSource 标识自选股条目的来源。
const (
	WatchlistSourceMoomooSync = "moomoo_sync"
	WatchlistSourceManual     = "manual"
	WatchlistSourceSeed       = "seed"
)

// WatchlistItem 是 watchlist_items 表中的单只自选证券元数据与单调冲击时间戳状态。
// 隐私红线：此表仅存代码与市场元数据，绝不存持仓标志、股数、成本或账户号。
type WatchlistItem struct {
	Code                string     `json:"code"`
	Market              string     `json:"market"`
	Name                string     `json:"name"`
	SecType             string     `json:"sec_type"`
	InstrumentSubtype   string     `json:"instrument_subtype"`
	MarketSupportStatus string     `json:"market_support_status"`
	Source              string     `json:"source"`
	Pinned              bool       `json:"pinned"`
	RemovedByUser       bool       `json:"removed_by_user"`
	LastPriceShockAt    *time.Time `json:"last_price_shock_at,omitempty"`
	LastPriceShockPct   string     `json:"last_price_shock_pct,omitempty"`
	LastFilingShockAt   *time.Time `json:"last_filing_shock_at,omitempty"`
	LastFilingShockCode string     `json:"last_filing_shock_code,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// DefaultM5WatchlistSeed 返回用户已确认的 18 只初始自选池（15 美股正股/ADR + 1 美股杠杆 ETF + 2 新加坡正股）。
func DefaultM5WatchlistSeed() []WatchlistItem {
	return []WatchlistItem{
		{Code: "US.GOOG", Market: "US", Name: "Alphabet Class C", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.SPCX", Market: "US", Name: "SPAC and New Issue ETF", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.NVDA", Market: "US", Name: "NVIDIA", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.INTC", Market: "US", Name: "Intel", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.IBM", Market: "US", Name: "IBM", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.ORCL", Market: "US", Name: "Oracle", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.SKHY", Market: "US", Name: "SK Hynix ADR / Note", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.AMZN", Market: "US", Name: "Amazon", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.ANT", Market: "US", Name: "ANT", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.NFLX", Market: "US", Name: "Netflix", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.QCOM", Market: "US", Name: "Qualcomm", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.CRWV", Market: "US", Name: "CoreWeave", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.NBIS", Market: "US", Name: "Nebius Group", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.MU", Market: "US", Name: "Micron Technology", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.UBER", Market: "US", Name: "Uber Technologies", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "US.SKHX", Market: "US", Name: "2X Long SK Hynix Daily ETF", SecType: "trust_fund", InstrumentSubtype: "leveraged_etf", MarketSupportStatus: provider.MarketCapabilitySupported, Source: WatchlistSourceSeed},
		{Code: "SG.D05", Market: "SG", Name: "DBS Group Holdings", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilityUnsupportedByOpenD, Source: WatchlistSourceSeed},
		{Code: "SG.C6L", Market: "SG", Name: "Singapore Airlines", SecType: "equity", InstrumentSubtype: "common_equity", MarketSupportStatus: provider.MarketCapabilityUnsupportedByOpenD, Source: WatchlistSourceSeed},
	}
}

// CapitalFlowCacheDay 是 market_capital_flow_cache.daily_json 内保存的单日历史资金流摘要。
type CapitalFlowCacheDay struct {
	Date        string  `json:"date"`
	InFlow      float64 `json:"in_flow"`
	MainInFlow  float64 `json:"main_in_flow"`
	SmlInFlow   float64 `json:"sml_in_flow"`
	RTHTurnover float64 `json:"rth_turnover,omitempty"`
}

// CapitalFlowCacheRow 对应 market_capital_flow_cache 表中的单只美股 RTH 资金流缓存。
type CapitalFlowCacheRow struct {
	Market        string                `json:"market"`
	Code          string                `json:"code"`
	TradingDate   string                `json:"trading_date"`
	SessionType   string                `json:"session_type"` // RTH_COMPLETED | RTH_LIVE | UNAVAILABLE
	FlowStatus    string                `json:"flow_status"`  // live | cached | unavailable_permission | unavailable_holiday | unavailable_network
	InSuper       float64               `json:"in_super"`
	InBig         float64               `json:"in_big"`
	InMid         float64               `json:"in_mid"`
	InSmall       float64               `json:"in_small"`
	OutSuper      float64               `json:"out_super"`
	OutBig        float64               `json:"out_big"`
	OutMid        float64               `json:"out_mid"`
	OutSmall      float64               `json:"out_small"`
	MainNet1D     float64               `json:"main_net_1d"`
	SmallNet1D    float64               `json:"small_net_1d"`
	MainNet5D     float64               `json:"main_net_5d"`
	RTHTurnover1D float64               `json:"rth_turnover_1d"`
	RTHTurnover5D float64               `json:"rth_turnover_5d"`
	Days          []CapitalFlowCacheDay `json:"days,omitempty"`
	SampledAt     time.Time             `json:"sampled_at"`
	UpdatedAt     time.Time             `json:"updated_at"`
}

// WatchlistSignalSnapshot 对应 watchlist_signal_snapshots 表中的最新 M5 评级与五段式理由快照。
type WatchlistSignalSnapshot struct {
	Code                  string     `json:"code"`
	JobID                 string     `json:"job_id"`
	AsOf                  time.Time  `json:"as_of"`
	TradingDate           string     `json:"trading_date"`
	Market                string     `json:"market"`
	Name                  string     `json:"name"`
	InstrumentSubtype     string     `json:"instrument_subtype"`
	MarketSupportStatus   string     `json:"market_support_status"`
	Rating                string     `json:"rating"`
	ClampedFrom           string     `json:"clamped_from,omitempty"`
	ClampReason           string     `json:"clamp_reason,omitempty"`
	ProbOutperform21D     string     `json:"prob_outperform_21d,omitempty"`
	ProbOutperform5D      string     `json:"prob_outperform_5d,omitempty"`
	ProbOutperform63D     string     `json:"prob_outperform_63d,omitempty"`
	ProbBasis             string     `json:"prob_basis"`
	BenchmarkCode         string     `json:"benchmark_code"`
	SafetyStatus          string     `json:"safety_status"`
	SafetyFlags           []string   `json:"safety_flags"`
	FlowState             string     `json:"flow_state"`
	FlowSourceKind        string     `json:"flow_source_kind"`
	FlowSampledAt         *time.Time `json:"flow_sampled_at,omitempty"`
	FlowIsStale           bool       `json:"flow_is_stale"`
	PanicReboundStatus    string     `json:"panic_rebound_status"`
	FundamentalRationale  string     `json:"fundamental_rationale"`
	FlowVolumeEvidence    string     `json:"flow_volume_evidence"`
	SafetyAndCrowdingNote string     `json:"safety_and_crowding_note"`
	CounterCase           string     `json:"counter_case"`
	InvalidationCondition string     `json:"invalidation_condition"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

func normalizeWatchlistItem(it WatchlistItem) (WatchlistItem, error) {
	code := strings.ToUpper(strings.TrimSpace(it.Code))
	parts := strings.SplitN(code, ".", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return WatchlistItem{}, fmt.Errorf("store: invalid watchlist code %q", it.Code)
	}
	mkt := parts[0]
	it.Code = code
	it.Market = mkt
	if strings.TrimSpace(it.SecType) == "" {
		if code == "US.SKHX" {
			it.SecType = "trust_fund"
		} else {
			it.SecType = "equity"
		}
	}
	if strings.TrimSpace(it.InstrumentSubtype) == "" {
		if code == "US.SKHX" {
			it.InstrumentSubtype = "leveraged_etf"
		} else if it.SecType == "trust_fund" {
			it.InstrumentSubtype = "etf_or_fund"
		} else {
			it.InstrumentSubtype = "common_equity"
		}
	}
	it.MarketSupportStatus = provider.MarketQuoteCapability(mkt)
	switch it.Source {
	case WatchlistSourceMoomooSync, WatchlistSourceManual, WatchlistSourceSeed:
	default:
		it.Source = WatchlistSourceManual
	}
	return it, nil
}

// EnsureDefaultWatchlistSeed 仅在 watchlist_items 为空时幂等初始化 18 只初始自选池；
// 若表中已有任意记录（含用户手工自选或已软删除 removed_by_user=1 条目），立即无锁返回。
func (s *Store) EnsureDefaultWatchlistSeed(ctx context.Context) error {
	var existing int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM watchlist_items`).Scan(&existing); err == nil && existing > 0 {
		return nil
	}
	seeds := DefaultM5WatchlistSeed()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin watchlist seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ts := fmtTime(s.clock())
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO watchlist_items
		(code, market, name, sec_type, instrument_subtype, market_support_status, source, pinned, removed_by_user, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,0,0,?,?)
		ON CONFLICT(code) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("store: prepare watchlist seed: %w", err)
	}
	defer stmt.Close()

	for _, raw := range seeds {
		it, err := normalizeWatchlistItem(raw)
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx,
			it.Code, it.Market, it.Name, it.SecType, it.InstrumentSubtype, it.MarketSupportStatus, WatchlistSourceSeed, ts, ts,
		); err != nil {
			return fmt.Errorf("store: insert watchlist seed %s: %w", it.Code, err)
		}
	}
	return tx.Commit()
}

// ListWatchlistItems 查询当前自选池（按 pinned DESC, market='US' 优先, code ASC 确定性排序），
// 并自动以单调高水位语义叠加任何待落盘的价格/申报冲击（确保 GET 与 v3 建单对已观测冲击零延迟可见）。
// 若 ctx 携带显式 deadline（如 GET 增广共享期限或 8s 同步预算），使用有界 busy 分片确保按时返回。
func (s *Store) ListWatchlistItems(ctx context.Context, includeRemoved bool) ([]WatchlistItem, error) {
	q := `SELECT code, market, name, sec_type, instrument_subtype, market_support_status, source,
		pinned, removed_by_user, last_price_shock_at, last_price_shock_pct,
		last_filing_shock_at, last_filing_shock_code, created_at, updated_at
		FROM watchlist_items`
	if !includeRemoved {
		q += ` WHERE removed_by_user = 0`
	}
	q += ` ORDER BY pinned DESC, CASE WHEN market='US' THEN 0 WHEN market='SG' THEN 1 ELSE 2 END ASC, code ASC`

	scanRows := func(rows *sql.Rows) ([]WatchlistItem, error) {
		defer rows.Close()
		var out []WatchlistItem
		for rows.Next() {
			var it WatchlistItem
			var pinned, removed int
			var priceShockAt, filingShockAt sql.NullString
			var createdStr, updatedStr string
			if err := rows.Scan(
				&it.Code, &it.Market, &it.Name, &it.SecType, &it.InstrumentSubtype,
				&it.MarketSupportStatus, &it.Source, &pinned, &removed,
				&priceShockAt, &it.LastPriceShockPct, &filingShockAt, &it.LastFilingShockCode,
				&createdStr, &updatedStr,
			); err != nil {
				return nil, fmt.Errorf("store: scan watchlist item: %w", err)
			}
			it.Pinned = pinned == 1
			it.RemovedByUser = removed == 1
			if priceShockAt.Valid && strings.TrimSpace(priceShockAt.String) != "" {
				if t, err := parseTime(priceShockAt.String); err == nil {
					it.LastPriceShockAt = &t
				}
			}
			if filingShockAt.Valid && strings.TrimSpace(filingShockAt.String) != "" {
				if t, err := parseTime(filingShockAt.String); err == nil {
					it.LastFilingShockAt = &t
				}
			}
			it.CreatedAt, _ = parseTime(createdStr)
			it.UpdatedAt, _ = parseTime(updatedStr)
			out = append(out, it)
		}
		return out, rows.Err()
	}

	var (
		out []WatchlistItem
		err error
	)
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		err = s.withBoundedBusyConn(ctx, func(callCtx context.Context, conn *sql.Conn) error {
			rows, qerr := conn.QueryContext(callCtx, q)
			if qerr != nil {
				return fmt.Errorf("store: list watchlist items: %w", qerr)
			}
			var serr error
			out, serr = scanRows(rows)
			return serr
		})
	} else {
		var rows *sql.Rows
		rows, err = s.db.QueryContext(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("store: list watchlist items: %w", err)
		}
		out, err = scanRows(rows)
	}
	if err != nil {
		return nil, err
	}

	// 1. 先把当前内存待落盘高水位合并到返回切片（防止下一步机会式刷盘清掉刚提交项造成瞬时缝隙）
	s.OverlayWatchlistShocks(out)
	// 2. 若仍有待落盘冲击且调用方上下文充裕，顺带执行一次有界单飞落盘（写锁已释放时 <1ms 落库）
	if s.HasPendingWatchlistShocks() && ctx.Err() == nil {
		if dl, hasDL := ctx.Deadline(); !hasDL || time.Until(dl) >= 15*time.Millisecond {
			_ = s.tryFlushPendingShocksBounded(ctx, 35*time.Millisecond)
		}
	}
	// 3. 再次合并期间可能并发产生的新水位
	s.OverlayWatchlistShocks(out)
	return out, nil
}

// UpsertWatchlistManualItem 手工新增或恢复自选股条目（显式将 removed_by_user 置回 0）。
func (s *Store) UpsertWatchlistManualItem(ctx context.Context, raw WatchlistItem) (WatchlistItem, error) {
	raw.Source = WatchlistSourceManual
	it, err := normalizeWatchlistItem(raw)
	if err != nil {
		return WatchlistItem{}, err
	}
	ts := fmtTime(s.clock())
	pinned := 0
	if it.Pinned {
		pinned = 1
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO watchlist_items
		(code, market, name, sec_type, instrument_subtype, market_support_status, source, pinned, removed_by_user, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,0,?,?)
		ON CONFLICT(code) DO UPDATE SET
			market=excluded.market,
			name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE watchlist_items.name END,
			sec_type=excluded.sec_type,
			instrument_subtype=excluded.instrument_subtype,
			market_support_status=excluded.market_support_status,
			source='manual',
			pinned=excluded.pinned,
			removed_by_user=0,
			updated_at=excluded.updated_at`,
		it.Code, it.Market, strings.TrimSpace(it.Name), it.SecType, it.InstrumentSubtype, it.MarketSupportStatus,
		WatchlistSourceManual, pinned, ts, ts,
	)
	if err != nil {
		return WatchlistItem{}, fmt.Errorf("store: upsert manual watchlist item %s: %w", it.Code, err)
	}
	items, err := s.ListWatchlistItems(ctx, true)
	if err != nil {
		return WatchlistItem{}, err
	}
	for _, row := range items {
		if row.Code == it.Code {
			return row, nil
		}
	}
	return it, nil
}

// SoftRemoveWatchlistItem 软删除自选股条目（设置 removed_by_user=1，防止自动同步重新复活）。
func (s *Store) SoftRemoveWatchlistItem(ctx context.Context, code string) (bool, error) {
	norm := strings.ToUpper(strings.TrimSpace(code))
	ts := fmtTime(s.clock())
	res, err := s.db.ExecContext(ctx, `UPDATE watchlist_items
		SET removed_by_user=1, pinned=0, updated_at=?
		WHERE code=? AND removed_by_user=0`, ts, norm)
	if err != nil {
		return false, fmt.Errorf("store: remove watchlist item %s: %w", norm, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MergeSyncedWatchlistItems 幂等合并从 Moomoo 自选（3213）同步到的条目，严格尊重 removed_by_user=1，且锁等待受 ctx 截止时间约束。
func (s *Store) MergeSyncedWatchlistItems(ctx context.Context, incoming []WatchlistItem) (added int, updated int, err error) {
	err = s.withBoundedBusyConn(ctx, func(runCtx context.Context, conn *sql.Conn) error {
		added, updated = 0, 0
		tx, txErr := conn.BeginTx(runCtx, nil)
		if txErr != nil {
			return fmt.Errorf("store: begin watchlist sync tx: %w", txErr)
		}
		defer func() { _ = tx.Rollback() }()

		ts := fmtTime(s.clock())
		for _, raw := range incoming {
			raw.Source = WatchlistSourceMoomooSync
			it, err := normalizeWatchlistItem(raw)
			if err != nil {
				continue
			}
			var existingRemoved int
			qErr := tx.QueryRowContext(runCtx, `SELECT removed_by_user FROM watchlist_items WHERE code=?`, it.Code).Scan(&existingRemoved)
			if errors.Is(qErr, sql.ErrNoRows) {
				if _, err := tx.ExecContext(runCtx, `INSERT INTO watchlist_items
					(code, market, name, sec_type, instrument_subtype, market_support_status, source, pinned, removed_by_user, created_at, updated_at)
					VALUES (?,?,?,?,?,?,?,0,0,?,?)`,
					it.Code, it.Market, strings.TrimSpace(it.Name), it.SecType, it.InstrumentSubtype, it.MarketSupportStatus,
					WatchlistSourceMoomooSync, ts, ts,
				); err != nil {
					return fmt.Errorf("store: insert synced watchlist item %s: %w", it.Code, err)
				}
				added++
				continue
			}
			if qErr != nil {
				return fmt.Errorf("store: query watchlist item %s: %w", it.Code, qErr)
			}
			if existingRemoved == 1 {
				continue // 尊重用户手工移除决定
			}
			if _, err := tx.ExecContext(runCtx,
				"UPDATE watchlist_items SET name=CASE WHEN ?<>'' THEN ? ELSE name END, sec_type=?, instrument_subtype=?, market_support_status=?, updated_at=? WHERE code=? AND removed_by_user=0",
				strings.TrimSpace(it.Name), strings.TrimSpace(it.Name),
				it.SecType, it.InstrumentSubtype, it.MarketSupportStatus, ts, it.Code,
			); err != nil {
				return fmt.Errorf("store: update synced watchlist item %s: %w", it.Code, err)
			}
			updated++
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit watchlist sync: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return added, updated, nil
}

type pendingWatchlistShock struct {
	seq uint64
	at  time.Time
	val string
}

const (
	shockFlusherAttemptCap = 100 * time.Millisecond
	shockFlusherMaxRetries = 12
)

func (s *Store) initShockFlusher() {
	s.latestPriceShocks = make(map[string]pendingWatchlistShock)
	s.latestFilingShocks = make(map[string]pendingWatchlistShock)
	s.pendingPriceShocks = make(map[string]pendingWatchlistShock)
	s.pendingFilingShocks = make(map[string]pendingWatchlistShock)
	s.shockWake = make(chan struct{}, 1)
	s.shockFlushSem = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	s.shockCancel = cancel
	s.shockWG.Add(1)
	go func() {
		defer s.shockWG.Done()
		s.runShockFlushLoop(ctx)
	}()
}

func (s *Store) closeShockFlusher() {
	if s.shockCancel != nil {
		s.shockCancel()
	}
	s.shockWG.Wait()
	if s.HasPendingWatchlistShocks() {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		if ferr := s.FlushPendingWatchlistShocks(ctx); ferr != nil && s.log != nil {
			s.log.Warn("store: close shock flush failed", "err", ferr)
		}
		cancel()
	}
}

func (s *Store) nudgeShockFlusher() {
	if s.shockWake == nil {
		return
	}
	select {
	case s.shockWake <- struct{}{}:
	default:
	}
}

func (s *Store) runShockFlushLoop(ctx context.Context) {
	backoffs := []time.Duration{
		25 * time.Millisecond,
		40 * time.Millisecond,
		65 * time.Millisecond,
		100 * time.Millisecond,
		150 * time.Millisecond,
		200 * time.Millisecond,
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.shockWake:
		}
		for attempt := 0; attempt < shockFlusherMaxRetries && s.HasPendingWatchlistShocks(); attempt++ {
			if ctx.Err() != nil {
				return
			}
			attemptCtx, cancel := context.WithTimeout(ctx, shockFlusherAttemptCap)
			err := s.FlushPendingWatchlistShocks(attemptCtx)
			cancel()
			if err == nil && !s.HasPendingWatchlistShocks() {
				break
			}
			wait := backoffs[len(backoffs)-1]
			if attempt < len(backoffs) {
				wait = backoffs[attempt]
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// ObserveWatchlistPriceShock 将已观测到的价格冲击以单调高水位（max shockAt）原子记入进程读视图与待刷盘队列并唤醒异步刷盘器（D5）。
// 即使当前 SQLite 正被其他 WAL 写事务占用，或另一并发请求刚完成刷盘清理了 pending 队列，在途与后续 GET / v3 建单也能稳定读取该冲击。
func (s *Store) ObserveWatchlistPriceShock(code string, shockAt time.Time, shockPct string) bool {
	norm := strings.ToUpper(strings.TrimSpace(code))
	if norm == "" || shockAt.IsZero() {
		return false
	}
	shockUTC := shockAt.UTC()
	pct := strings.TrimSpace(shockPct)

	s.shockMu.Lock()
	if s.latestPriceShocks == nil {
		s.latestPriceShocks = make(map[string]pendingWatchlistShock)
	}
	if s.pendingPriceShocks == nil {
		s.pendingPriceShocks = make(map[string]pendingWatchlistShock)
	}
	if prev, ok := s.latestPriceShocks[norm]; ok && !shockUTC.After(prev.at) {
		s.shockMu.Unlock()
		return false
	}
	s.shockSeq++
	shock := pendingWatchlistShock{
		seq: s.shockSeq,
		at:  shockUTC,
		val: pct,
	}
	s.latestPriceShocks[norm] = shock
	s.pendingPriceShocks[norm] = shock
	s.shockMu.Unlock()
	s.nudgeShockFlusher()
	return true
}

// ObserveWatchlistFilingShock 将已观测到的 SEC 申报冲击以单调高水位（max shockAt）原子记入进程读视图与待刷盘队列并唤醒异步刷盘器（D5）。
func (s *Store) ObserveWatchlistFilingShock(code string, shockAt time.Time, shockCode string) bool {
	norm := strings.ToUpper(strings.TrimSpace(code))
	if norm == "" || shockAt.IsZero() {
		return false
	}
	shockUTC := shockAt.UTC()
	val := strings.TrimSpace(shockCode)

	s.shockMu.Lock()
	if s.latestFilingShocks == nil {
		s.latestFilingShocks = make(map[string]pendingWatchlistShock)
	}
	if s.pendingFilingShocks == nil {
		s.pendingFilingShocks = make(map[string]pendingWatchlistShock)
	}
	if prev, ok := s.latestFilingShocks[norm]; ok && !shockUTC.After(prev.at) {
		s.shockMu.Unlock()
		return false
	}
	s.shockSeq++
	shock := pendingWatchlistShock{
		seq: s.shockSeq,
		at:  shockUTC,
		val: val,
	}
	s.latestFilingShocks[norm] = shock
	s.pendingFilingShocks[norm] = shock
	s.shockMu.Unlock()
	s.nudgeShockFlusher()
	return true
}

// HasPendingWatchlistShocks 返回是否存在尚未持久化至 SQLite 的价格或申报冲击水位。
func (s *Store) HasPendingWatchlistShocks() bool {
	s.shockMu.Lock()
	defer s.shockMu.Unlock()
	return len(s.pendingPriceShocks) > 0 || len(s.pendingFilingShocks) > 0
}

// OverlayWatchlistShocks 合并 SQLite 快照与本进程已观测到的最新价格/申报冲击高水位（max(db, latestObserved)）。
// 后台落库提交仅清除 pending 待写项，不清除 latest* 读视图，从而彻底消除并发刷盘交接期间旧请求快照漏读已落库冲击的竞态。
func (s *Store) OverlayWatchlistShocks(items []WatchlistItem) {
	if len(items) == 0 {
		return
	}
	s.shockMu.Lock()
	defer s.shockMu.Unlock()
	if len(s.latestPriceShocks) == 0 && len(s.latestFilingShocks) == 0 {
		return
	}
	for i := range items {
		code := items[i].Code
		if p, ok := s.latestPriceShocks[code]; ok {
			if items[i].LastPriceShockAt == nil || p.at.After(*items[i].LastPriceShockAt) {
				atCopy := p.at
				items[i].LastPriceShockAt = &atCopy
				items[i].LastPriceShockPct = p.val
			}
		}
		if f, ok := s.latestFilingShocks[code]; ok {
			if items[i].LastFilingShockAt == nil || f.at.After(*items[i].LastFilingShockAt) {
				atCopy := f.at
				items[i].LastFilingShockAt = &atCopy
				items[i].LastFilingShockCode = f.val
			}
		}
	}
}

func (s *Store) tryFlushPendingShocksBounded(parent context.Context, capDur time.Duration) error {
	if !s.HasPendingWatchlistShocks() {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, capDur)
	defer cancel()
	return s.FlushPendingWatchlistShocks(ctx)
}

// FlushPendingWatchlistShocks 通过单飞批量 BEGIN IMMEDIATE 事务将全部待写冲击水位持久化至 SQLite。
// 事务内以 Go time.Time.After 执行严格单调校验（防 RFC3339Nano 变长字典序反转），
// 提交成功后仅按序列号 CAS 清除已落库版本，绝不误删提交期间新到达的更高水位事件。
func (s *Store) FlushPendingWatchlistShocks(ctx context.Context) error {
	if !s.HasPendingWatchlistShocks() {
		return nil
	}
	if s.shockFlushSem != nil {
		select {
		case s.shockFlushSem <- struct{}{}:
			defer func() { <-s.shockFlushSem }()
		case <-ctx.Done():
			s.nudgeShockFlusher()
			return ctx.Err()
		}
	}

	s.shockMu.Lock()
	if len(s.pendingPriceShocks) == 0 && len(s.pendingFilingShocks) == 0 {
		s.shockMu.Unlock()
		return nil
	}
	priceSnap := make(map[string]pendingWatchlistShock, len(s.pendingPriceShocks))
	for k, v := range s.pendingPriceShocks {
		priceSnap[k] = v
	}
	filingSnap := make(map[string]pendingWatchlistShock, len(s.pendingFilingShocks))
	for k, v := range s.pendingFilingShocks {
		filingSnap[k] = v
	}
	s.shockMu.Unlock()

	execCtx := ctx
	var cancel context.CancelFunc
	if _, hasDL := execCtx.Deadline(); !hasDL {
		execCtx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
	}

	err := s.withBoundedBusyConnOn(s.shockDB, false, execCtx, func(callCtx context.Context, conn *sql.Conn) error {
		tx, err := conn.BeginTx(callCtx, nil)
		if err != nil {
			return fmt.Errorf("store: begin immediate shock flush: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		nowStr := fmtTime(s.clock())
		for code, p := range priceSnap {
			var cur sql.NullString
			qerr := tx.QueryRowContext(callCtx, `SELECT last_price_shock_at FROM watchlist_items WHERE code=?`, code).Scan(&cur)
			if errors.Is(qerr, sql.ErrNoRows) {
				continue
			}
			if qerr != nil {
				return fmt.Errorf("store: read last_price_shock_at %s: %w", code, qerr)
			}
			if cur.Valid && strings.TrimSpace(cur.String) != "" {
				if prev, pErr := parseTime(cur.String); pErr == nil && !p.at.After(prev) {
					continue // 单调保护：绝不倒退或重刷等值时间戳
				}
			}
			if _, uerr := tx.ExecContext(callCtx, `UPDATE watchlist_items
				SET last_price_shock_at=?, last_price_shock_pct=?, updated_at=?
				WHERE code=?`,
				fmtTime(p.at), p.val, nowStr, code,
			); uerr != nil {
				return fmt.Errorf("store: update last_price_shock_at %s: %w", code, uerr)
			}
		}

		for code, f := range filingSnap {
			var cur sql.NullString
			qerr := tx.QueryRowContext(callCtx, `SELECT last_filing_shock_at FROM watchlist_items WHERE code=?`, code).Scan(&cur)
			if errors.Is(qerr, sql.ErrNoRows) {
				continue
			}
			if qerr != nil {
				return fmt.Errorf("store: read last_filing_shock_at %s: %w", code, qerr)
			}
			if cur.Valid && strings.TrimSpace(cur.String) != "" {
				if prev, pErr := parseTime(cur.String); pErr == nil && !f.at.After(prev) {
					continue
				}
			}
			if _, uerr := tx.ExecContext(callCtx, `UPDATE watchlist_items
				SET last_filing_shock_at=?, last_filing_shock_code=?, updated_at=?
				WHERE code=?`,
				fmtTime(f.at), f.val, nowStr, code,
			); uerr != nil {
				return fmt.Errorf("store: update last_filing_shock_at %s: %w", code, uerr)
			}
		}

		if cerr := tx.Commit(); cerr != nil {
			return fmt.Errorf("store: commit shock flush: %w", cerr)
		}
		return nil
	})

	if err != nil {
		s.nudgeShockFlusher()
		return err
	}

	s.shockMu.Lock()
	for code, p := range priceSnap {
		if cur, ok := s.pendingPriceShocks[code]; ok && cur.seq == p.seq {
			delete(s.pendingPriceShocks, code)
		}
	}
	for code, f := range filingSnap {
		if cur, ok := s.pendingFilingShocks[code]; ok && cur.seq == f.seq {
			delete(s.pendingFilingShocks, code)
		}
	}
	stillPending := len(s.pendingPriceShocks) > 0 || len(s.pendingFilingShocks) > 0
	s.shockMu.Unlock()
	if stillPending {
		s.nudgeShockFlusher()
	}
	return nil
}

// RecordWatchlistPriceShock 单调递增记录并尝试立即落盘 last_price_shock_at = max(existing, shockAt)（D5：开盘 09:30 ET 绝不清零）。
// 若当前 SQLite 写锁繁忙导致 ctx 超时，已记录的水位仍驻留内存并由后台单飞重试落盘。
func (s *Store) RecordWatchlistPriceShock(ctx context.Context, code string, shockAt time.Time, shockPct string) error {
	norm := strings.ToUpper(strings.TrimSpace(code))
	if norm == "" || shockAt.IsZero() {
		return nil
	}
	s.ObserveWatchlistPriceShock(norm, shockAt, shockPct)
	return s.FlushPendingWatchlistShocks(ctx)
}

// RecordWatchlistFilingShock 单调递增记录并尝试立即落盘 last_filing_shock_at = max(existing, shockAt)（D5）。
func (s *Store) RecordWatchlistFilingShock(ctx context.Context, code string, shockAt time.Time, shockCode string) error {
	norm := strings.ToUpper(strings.TrimSpace(code))
	if norm == "" || shockAt.IsZero() {
		return nil
	}
	s.ObserveWatchlistFilingShock(norm, shockAt, shockCode)
	return s.FlushPendingWatchlistShocks(ctx)
}

// UpsertCapitalFlowCache 写入或更新单只美股常规时段资金流缓存（market_capital_flow_cache）。
func (s *Store) UpsertCapitalFlowCache(ctx context.Context, row CapitalFlowCacheRow) error {
	mkt := strings.ToUpper(strings.TrimSpace(row.Market))
	code := strings.ToUpper(strings.TrimSpace(row.Code))
	if mkt == "" || code == "" {
		return errors.New("store: empty market/code for capital flow cache")
	}
	if row.SessionType == "" {
		row.SessionType = "RTH_COMPLETED"
	}
	if row.FlowStatus == "" {
		row.FlowStatus = "unavailable_network"
	}
	sampled := row.SampledAt
	if sampled.IsZero() {
		sampled = s.clock()
	}
	daysBytes, err := json.Marshal(row.Days)
	if err != nil {
		daysBytes = []byte("[]")
	}
	if row.Days == nil {
		daysBytes = []byte("[]")
	}
	nowStr := fmtTime(s.clock())
	_, err = s.db.ExecContext(ctx, `INSERT INTO market_capital_flow_cache
		(market, code, trading_date, session_type, flow_status,
		 in_super, in_big, in_mid, in_small, out_super, out_big, out_mid, out_small,
		 main_net_1d, small_net_1d, main_net_5d, rth_turnover_1d, rth_turnover_5d,
		 daily_json, sampled_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(market, code) DO UPDATE SET
			trading_date=excluded.trading_date,
			session_type=excluded.session_type,
			flow_status=excluded.flow_status,
			in_super=excluded.in_super,
			in_big=excluded.in_big,
			in_mid=excluded.in_mid,
			in_small=excluded.in_small,
			out_super=excluded.out_super,
			out_big=excluded.out_big,
			out_mid=excluded.out_mid,
			out_small=excluded.out_small,
			main_net_1d=excluded.main_net_1d,
			small_net_1d=excluded.small_net_1d,
			main_net_5d=excluded.main_net_5d,
			rth_turnover_1d=excluded.rth_turnover_1d,
			rth_turnover_5d=excluded.rth_turnover_5d,
			daily_json=excluded.daily_json,
			sampled_at=excluded.sampled_at,
			updated_at=excluded.updated_at`,
		mkt, code, strings.TrimSpace(row.TradingDate), row.SessionType, row.FlowStatus,
		row.InSuper, row.InBig, row.InMid, row.InSmall,
		row.OutSuper, row.OutBig, row.OutMid, row.OutSmall,
		row.MainNet1D, row.SmallNet1D, row.MainNet5D,
		row.RTHTurnover1D, row.RTHTurnover5D,
		string(daysBytes), fmtTime(sampled.UTC()), nowStr,
	)
	if err != nil {
		return fmt.Errorf("store: upsert capital flow cache %s: %w", code, err)
	}
	return nil
}

// ListCapitalFlowCache 读取全部已缓存的美股资金流快照，返回按完整代码（如 US.NVDA）索引的字典。
func (s *Store) ListCapitalFlowCache(ctx context.Context) (map[string]CapitalFlowCacheRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT market, code, trading_date, session_type, flow_status,
		in_super, in_big, in_mid, in_small, out_super, out_big, out_mid, out_small,
		main_net_1d, small_net_1d, main_net_5d, rth_turnover_1d, rth_turnover_5d,
		daily_json, sampled_at, updated_at
		FROM market_capital_flow_cache`)
	if err != nil {
		return nil, fmt.Errorf("store: list capital flow cache: %w", err)
	}
	defer rows.Close()

	out := make(map[string]CapitalFlowCacheRow)
	for rows.Next() {
		var r CapitalFlowCacheRow
		var dailyJSON, sampledStr, updatedStr string
		if err := rows.Scan(
			&r.Market, &r.Code, &r.TradingDate, &r.SessionType, &r.FlowStatus,
			&r.InSuper, &r.InBig, &r.InMid, &r.InSmall,
			&r.OutSuper, &r.OutBig, &r.OutMid, &r.OutSmall,
			&r.MainNet1D, &r.SmallNet1D, &r.MainNet5D,
			&r.RTHTurnover1D, &r.RTHTurnover5D,
			&dailyJSON, &sampledStr, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("store: scan capital flow cache: %w", err)
		}
		_ = json.Unmarshal([]byte(dailyJSON), &r.Days)
		r.SampledAt, _ = parseTime(sampledStr)
		r.UpdatedAt, _ = parseTime(updatedStr)
		out[r.Code] = r
	}
	return out, rows.Err()
}

// ListWatchlistSignalSnapshots 读取全部最新自选信号快照，按完整代码（如 US.NVDA / SG.D05）索引。
func (s *Store) ListWatchlistSignalSnapshots(ctx context.Context) (map[string]WatchlistSignalSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT code, job_id, as_of, trading_date, market, name,
		instrument_subtype, market_support_status, rating, clamped_from, clamp_reason,
		prob_outperform_21d, prob_outperform_5d, prob_outperform_63d, prob_basis, benchmark_code,
		safety_status, safety_flags_json, flow_state, flow_source_kind, flow_sampled_at, flow_is_stale,
		panic_rebound_status, fundamental_rationale, flow_volume_evidence, safety_and_crowding_note,
		counter_case, invalidation_condition, updated_at
		FROM watchlist_signal_snapshots`)
	if err != nil {
		return nil, fmt.Errorf("store: list watchlist signal snapshots: %w", err)
	}
	defer rows.Close()

	out := make(map[string]WatchlistSignalSnapshot)
	for rows.Next() {
		var snap WatchlistSignalSnapshot
		var asOfStr, flagsJSON, updatedStr string
		var flowSampled sql.NullString
		var flowStale int
		if err := rows.Scan(
			&snap.Code, &snap.JobID, &asOfStr, &snap.TradingDate, &snap.Market, &snap.Name,
			&snap.InstrumentSubtype, &snap.MarketSupportStatus, &snap.Rating, &snap.ClampedFrom, &snap.ClampReason,
			&snap.ProbOutperform21D, &snap.ProbOutperform5D, &snap.ProbOutperform63D, &snap.ProbBasis, &snap.BenchmarkCode,
			&snap.SafetyStatus, &flagsJSON, &snap.FlowState, &snap.FlowSourceKind, &flowSampled, &flowStale,
			&snap.PanicReboundStatus, &snap.FundamentalRationale, &snap.FlowVolumeEvidence, &snap.SafetyAndCrowdingNote,
			&snap.CounterCase, &snap.InvalidationCondition, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("store: scan watchlist signal snapshot: %w", err)
		}
		snap.AsOf, _ = parseTime(asOfStr)
		_ = json.Unmarshal([]byte(flagsJSON), &snap.SafetyFlags)
		if snap.SafetyFlags == nil {
			snap.SafetyFlags = []string{}
		}
		if flowSampled.Valid && strings.TrimSpace(flowSampled.String) != "" {
			if t, err := parseTime(flowSampled.String); err == nil {
				snap.FlowSampledAt = &t
			}
		}
		snap.FlowIsStale = flowStale == 1
		snap.UpdatedAt, _ = parseTime(updatedStr)
		out[snap.Code] = snap
	}
	return out, rows.Err()
}

// TerminateOpenM5Jobs 是 M5→M4B 协调回滚的受控维护事务（BRIEF-20261209-M5 v4 §6.1.3）：
// 将所有尚未终态化的 schema_version >= 3 任务（queued / leased）原子标为 failed（terminated_by_rollback_m5）、
// version+1 并清空 lease_token/lease_until，使任何迟到的执行器 v3 回传立即以 ErrAnalysisStale（409 Conflict）拒绝。
func (s *Store) TerminateOpenM5Jobs(ctx context.Context, reason string) (int64, error) {
	reason = strings.TrimSpace(truncateErr(reason))
	if reason == "" || reason == "terminated_by_rollback_m5" {
		reason = "terminated_by_rollback_m5"
	} else if !strings.HasPrefix(reason, "terminated_by_rollback_m5") {
		reason = truncateErr("terminated_by_rollback_m5: " + reason)
	}
	nowStr := fmtTime(s.clock())
	var affected int64
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, version=version+1, lease_token='', lease_until=NULL, completed_at=?, last_error=?
			WHERE schema_version>=3 AND status IN (?, ?)`,
			AnalysisFailed, nowStr, reason, AnalysisQueued, AnalysisLeased)
		if err != nil {
			return fmt.Errorf("store: terminate open m5 jobs: %w", err)
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

// CompleteAnalysisJobV3 在同一权威短事务内完成 M5 v3 任务并幂等写入：
//  1. analysis_jobs 终态 CAS + analysis_outbox 通知事件；
//  2. 核心持仓 research_theses 更新；
//  3. 全队列 100% 美股自选标的（US.*，严禁包含 SG.*）的 5D/21D/63D 不可变 research_forecasts（纯 INSERT，绝不覆盖旧行）；
//  4. 全自选池（US.* + SG.*）的最新 watchlist_signal_snapshots 看板快照。
func (s *Store) CompleteAnalysisJobV3(
	ctx context.Context,
	id string,
	exec Executor,
	token string,
	version int,
	reportKey, reportDigest string,
	reportBytes int64,
	theses []ResearchThesis,
	forecasts []ResearchForecast,
	invalidatedCodes map[string]string,
	snapshots []WatchlistSignalSnapshot,
) error {
	if reportKey == "" || reportDigest == "" {
		return errors.New("store: report key/digest 为空")
	}
	if !exec.valid() {
		return ErrAnalysisStale
	}
	for _, f := range forecasts {
		if strings.ToUpper(strings.TrimSpace(f.Market)) != "US" {
			return fmt.Errorf("store: non-US forecast forbidden in research_forecasts: %s (%s)", f.Code, f.Market)
		}
	}

	// 在进入写锁事务前完成 UUID 生成、JSON 序列化及批量 SQL/参数切片组装，确保写锁持有时间远低于 100ms DefaultAnalysisTxTimeout！
	obID, err := rules.NewID()
	if err != nil {
		return err
	}
	prepNow := s.clock()
	prepNowStr := fmtTime(prepNow)
	type sqlBatch struct {
		query string
		args  []any
	}
	const forecastChunkSize = 15
	var forecastBatches []sqlBatch
	for start := 0; start < len(forecasts); start += forecastChunkSize {
		end := start + forecastChunkSize
		if end > len(forecasts) {
			end = len(forecasts)
		}
		chunk := forecasts[start:end]
		var sb strings.Builder
		sb.WriteString(`INSERT INTO research_forecasts
			(id, job_id, thesis_id, settlement_spec_version, market, code, horizon_trading_days,
			 start_trading_date, due_trading_date, entry_raw_close, spy_entry_raw_close,
			 forecast_status, prob_outperform_spy, prob_basis, p10_excess_pct, p50_excess_pct, p90_excess_pct,
			 interval_anchor, abstain_reason, pending_reason, void_reason, voided_at, created_at, updated_at) VALUES `)
		args := make([]any, 0, len(chunk)*23)
		for i, f := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,NULL,?,?)")
			specVer := f.SettlementSpecVersion
			if specVer == "" {
				specVer = SettlementSpecUSRTHCloseV1
			}
			args = append(args,
				f.ID, id, f.ThesisID, specVer, f.Market, f.Code, f.HorizonTradingDays,
				f.StartTradingDate, f.DueTradingDate, f.EntryRawClose, f.SPYEntryRawClose,
				f.ForecastStatus, f.ProbOutperformSPY, f.ProbBasis,
				f.P10ExcessPct, f.P50ExcessPct, f.P90ExcessPct,
				f.IntervalAnchor, f.AbstainReason, f.PendingReason, f.VoidReason,
				prepNowStr, prepNowStr,
			)
		}
		sb.WriteString(` ON CONFLICT(job_id, market, code, horizon_trading_days) DO NOTHING`)
		forecastBatches = append(forecastBatches, sqlBatch{query: sb.String(), args: args})
	}

	const snapshotChunkSize = 15
	var snapshotBatches []sqlBatch
	for start := 0; start < len(snapshots); start += snapshotChunkSize {
		end := start + snapshotChunkSize
		if end > len(snapshots) {
			end = len(snapshots)
		}
		chunk := snapshots[start:end]
		var sb strings.Builder
		sb.WriteString(`INSERT INTO watchlist_signal_snapshots
			(code, job_id, as_of, trading_date, market, name, instrument_subtype, market_support_status,
			 rating, clamped_from, clamp_reason, prob_outperform_21d, prob_outperform_5d, prob_outperform_63d,
			 prob_basis, benchmark_code, safety_status, safety_flags_json,
			 flow_state, flow_source_kind, flow_sampled_at, flow_is_stale, panic_rebound_status,
			 fundamental_rationale, flow_volume_evidence, safety_and_crowding_note, counter_case, invalidation_condition,
			 updated_at) VALUES `)
		args := make([]any, 0, len(chunk)*29)
		for i, snap := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			flagsJSON := "[]"
			if len(snap.SafetyFlags) > 0 {
				if b, merr := json.Marshal(snap.SafetyFlags); merr == nil {
					flagsJSON = string(b)
				}
			}
			var flowSampled any
			if snap.FlowSampledAt != nil && !snap.FlowSampledAt.IsZero() {
				flowSampled = fmtTime(snap.FlowSampledAt.UTC())
			}
			flowStale := 0
			if snap.FlowIsStale {
				flowStale = 1
			}
			asOf := snap.AsOf
			if asOf.IsZero() {
				asOf = prepNow
			}
			probBasis := snap.ProbBasis
			if probBasis == "" {
				probBasis = "llm_subjective_uncalibrated"
			}
			bench := snap.BenchmarkCode
			if bench == "" {
				bench = "US.SPY"
			}
			args = append(args,
				snap.Code, id, fmtTime(asOf.UTC()), snap.TradingDate, snap.Market, snap.Name,
				snap.InstrumentSubtype, snap.MarketSupportStatus, snap.Rating, snap.ClampedFrom, snap.ClampReason,
				snap.ProbOutperform21D, snap.ProbOutperform5D, snap.ProbOutperform63D,
				probBasis, bench, snap.SafetyStatus, flagsJSON,
				snap.FlowState, snap.FlowSourceKind, flowSampled, flowStale, snap.PanicReboundStatus,
				snap.FundamentalRationale, snap.FlowVolumeEvidence, snap.SafetyAndCrowdingNote,
				snap.CounterCase, snap.InvalidationCondition, prepNowStr,
			)
		}
		sb.WriteString(` ON CONFLICT(code) DO UPDATE SET
			job_id=excluded.job_id,
			as_of=excluded.as_of,
			trading_date=excluded.trading_date,
			market=excluded.market,
			name=excluded.name,
			instrument_subtype=excluded.instrument_subtype,
			market_support_status=excluded.market_support_status,
			rating=excluded.rating,
			clamped_from=excluded.clamped_from,
			clamp_reason=excluded.clamp_reason,
			prob_outperform_21d=excluded.prob_outperform_21d,
			prob_outperform_5d=excluded.prob_outperform_5d,
			prob_outperform_63d=excluded.prob_outperform_63d,
			prob_basis=excluded.prob_basis,
			benchmark_code=excluded.benchmark_code,
			safety_status=excluded.safety_status,
			safety_flags_json=excluded.safety_flags_json,
			flow_state=excluded.flow_state,
			flow_source_kind=excluded.flow_source_kind,
			flow_sampled_at=excluded.flow_sampled_at,
			flow_is_stale=excluded.flow_is_stale,
			panic_rebound_status=excluded.panic_rebound_status,
			fundamental_rationale=excluded.fundamental_rationale,
			flow_volume_evidence=excluded.flow_volume_evidence,
			safety_and_crowding_note=excluded.safety_and_crowding_note,
			counter_case=excluded.counter_case,
			invalidation_condition=excluded.invalidation_condition,
			updated_at=excluded.updated_at`)
		snapshotBatches = append(snapshotBatches, sqlBatch{query: sb.String(), args: args})
	}

	var supersedeSQL string
	var supersedeArgs []any
	var thesesSQL string
	var thesesArgs []any
	if len(theses) > 0 {
		var supCodes []any
		var supPlaceholders []string
		seenSup := make(map[string]bool, len(theses))
		var tsb strings.Builder
		tsb.WriteString(`INSERT INTO research_theses
			(id, job_id, market, code, thesis_summary, bull_case, bear_premortem, invalidation_condition,
			 status, invalidated_at, invalidation_reason, created_at, updated_at) VALUES `)
		thesesArgs = make([]any, 0, len(theses)*13)
		for i, t := range theses {
			if t.Status == ThesisStatusActive && strings.ToUpper(strings.TrimSpace(t.Market)) == "US" && !seenSup[t.Code] {
				seenSup[t.Code] = true
				supPlaceholders = append(supPlaceholders, "?")
				supCodes = append(supCodes, t.Code)
			}
			if i > 0 {
				tsb.WriteByte(',')
			}
			tsb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?)")
			var invAt any
			if t.InvalidatedAt != nil {
				invAt = fmtTime(*t.InvalidatedAt)
			} else if t.Status == ThesisStatusInvalidated {
				invAt = prepNowStr
			}
			thesesArgs = append(thesesArgs,
				t.ID, id, t.Market, t.Code, t.ThesisSummary, t.BullCase, t.BearPremortem,
				t.InvalidationCondition, t.Status, invAt, truncateErr(t.InvalidationReason), prepNowStr, prepNowStr,
			)
		}
		tsb.WriteString(` ON CONFLICT(job_id, market, code) DO NOTHING`)
		thesesSQL = tsb.String()
		if len(supCodes) > 0 {
			supersedeSQL = `UPDATE research_theses SET status=?, updated_at=? WHERE market='US' AND status=? AND job_id<>? AND code IN (` +
				strings.Join(supPlaceholders, ",") + `)`
			supersedeArgs = make([]any, 0, 4+len(supCodes))
			supersedeArgs = append(supersedeArgs, ThesisStatusSuperseded, prepNowStr, ThesisStatusActive, id)
			supersedeArgs = append(supersedeArgs, supCodes...)
		}
	}

	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		nowStr := fmtTime(now)
		var status, curToken, curExec, curCred, curDigest, deadline string
		var curVer int
		var leaseUntil sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT status, lease_token, executor_id, executor_cred, version, deadline, lease_until, report_digest
			FROM analysis_jobs WHERE id=?`, id).
			Scan(&status, &curToken, &curExec, &curCred, &curVer, &deadline, &leaseUntil, &curDigest)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAnalysisNotFound
		}
		if err != nil {
			return fmt.Errorf("store: read analysis job v3: %w", err)
		}
		if curToken != token || curExec != exec.ID || curCred != exec.Cred {
			return ErrAnalysisStale
		}
		if status == AnalysisCompleted {
			if curDigest == reportDigest {
				return nil
			}
			return ErrAnalysisConflict
		}
		if status != AnalysisLeased || curVer != version {
			return ErrAnalysisStale
		}
		if !leaseUntil.Valid || leaseUntil.String < nowStr {
			return ErrAnalysisStale
		}
		if deadline <= nowStr {
			return ErrAnalysisDeadline
		}

		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, version=version+1, report_key=?, report_digest=?, report_bytes=?, completed_at=?, last_error=''
			WHERE id=? AND status=? AND lease_token=? AND version=?`,
			AnalysisCompleted, reportKey, reportDigest, reportBytes, nowStr,
			id, AnalysisLeased, token, version)
		if err != nil {
			return fmt.Errorf("store: complete analysis job v3: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrAnalysisStale
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO analysis_outbox (id, job_id, report_digest, created_at, status)
			VALUES (?,?,?,?,?)`, obID, id, reportDigest, nowStr, rules.EventPending); err != nil {
			return fmt.Errorf("store: insert analysis outbox v3: %w", err)
		}

		for code, reason := range invalidatedCodes {
			if _, err := tx.ExecContext(ctx, `UPDATE research_theses
				SET status=?, invalidated_at=?, invalidation_reason=?, updated_at=?
				WHERE market='US' AND code=? AND status=? AND job_id<>?`,
				ThesisStatusInvalidated, nowStr, truncateErr(reason), nowStr, code, ThesisStatusActive, id); err != nil {
				return fmt.Errorf("store: invalidate prior thesis %s: %w", code, err)
			}
		}

		if supersedeSQL != "" {
			if _, err := tx.ExecContext(ctx, supersedeSQL, supersedeArgs...); err != nil {
				return fmt.Errorf("store: batch supersede prior theses: %w", err)
			}
		}
		for _, t := range theses {
			if t.Status == ThesisStatusActive && strings.ToUpper(strings.TrimSpace(t.Market)) != "US" {
				if _, err := tx.ExecContext(ctx, `UPDATE research_theses
					SET status=?, updated_at=?
					WHERE market=? AND code=? AND status=? AND job_id<>?`,
					ThesisStatusSuperseded, nowStr, t.Market, t.Code, ThesisStatusActive, id); err != nil {
					return fmt.Errorf("store: supersede prior thesis %s: %w", t.Code, err)
				}
			}
		}
		if thesesSQL != "" {
			if _, err := tx.ExecContext(ctx, thesesSQL, thesesArgs...); err != nil {
				return fmt.Errorf("store: batch insert v3 theses: %w", err)
			}
		}

		for _, b := range forecastBatches {
			if _, err := tx.ExecContext(ctx, b.query, b.args...); err != nil {
				return fmt.Errorf("store: batch insert v3 forecasts: %w", err)
			}
		}
		for _, b := range snapshotBatches {
			if _, err := tx.ExecContext(ctx, b.query, b.args...); err != nil {
				return fmt.Errorf("store: batch upsert watchlist signal snapshots: %w", err)
			}
		}
		return nil
	})
}
