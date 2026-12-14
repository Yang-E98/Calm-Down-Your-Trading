package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

type m5DynamicQuoteStub func(context.Context, []string) ([]opend.BenchmarkQuote, error)

func (fn m5DynamicQuoteStub) SecuritySnapshots(ctx context.Context, codes []string) ([]opend.BenchmarkQuote, error) {
	return fn(ctx, codes)
}

// TestM5D5ShockWatermarkSurvivesWALContentionAndResolvesOnlyAfterPostShockRTH 完整验证 D5 / AC5.2：
// 1. 09:25 ET 在并发 BEGIN IMMEDIATE WAL 写锁占用 265ms 期间收到 08:15 ET -5.0% 盘前冲击，
//    当次 GET (<300ms) 立即进入 OVERSOLD_WAITING_POST_SHOCK_RTH 并将 STRONG_BUY 钳制为 BUY（零分裂状态）；
// 2. 09:35 ET 开盘反弹至 -1.5% 后仍保持等待且最多 BUY，同时独立 SQLite 连接核实 08:15 事件已真实落盘；
// 3. 16:05 ET 当日正盘收盘后：在当日 v3 完成盘快照刷新前仍保持等待；刷新落库（21:00Z > 13:15Z）后解除等待恢复确认回升，
//    且 OpenD 3203 残留的今晨 PreMarket 字段绝不被误打为盘后新冲击；
// 4. 即使锁释放后没有任何后续 HTTP 请求，后台单飞刷盘器也会自动将待写冲击落入磁盘；
// 5. 待写期间发起 v3 daily_baseline 建单，载荷构造器同样立即读取到待写冲击水位并置 post_close_new_shock=true。
func TestM5D5ShockWatermarkSurvivesWALContentionAndResolvesOnlyAfterPostShockRTH(t *testing.T) {
	t.Run("competing_wal_writer_0925_0935_and_post_shock_rth_close", func(t *testing.T) {
		ctx := context.Background()
		dbPath := filepath.Join(t.TempDir(), "d5_wal_timeline.db")
		st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
			t.Fatal(err)
		}

		extDB, err := sql.Open("sqlite", "file:"+dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extDB.Close() })
		writerConn, err := extDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = writerConn.Close() })

		insertSnapshot := func(tradingDate, asOf string) {
			t.Helper()
			if _, err := writerConn.ExecContext(ctx, `INSERT OR REPLACE INTO watchlist_signal_snapshots
				(code, job_id, as_of, trading_date, market, instrument_subtype, market_support_status, rating,
				 safety_status, flow_state, flow_source_kind, panic_rebound_status, updated_at)
				VALUES ('US.GOOG', 'job-'||?, ?, ?, 'US', 'common_equity', 'supported', ?, ?, ?, ?, ?, ?)`,
				tradingDate, asOf, tradingDate,
				analysis.RatingStrongBuy, market.SafetyStatusVerifiedClear, market.FlowStateAccumulation,
				market.FlowSourceOpenDRTHSizeTiers, market.PanicStatusConfirmedReboundSetup, asOf,
			); err != nil {
				t.Fatal(err)
			}
		}
		insertSnapshot("2026-12-08", "2026-12-08T21:05:00Z")

		srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
		h := srv.Handler()
		now := time.Date(2026, 12, 9, 14, 25, 0, 0, time.UTC) // 09:25 ET
		srv.SetClock(func() time.Time { return now })

		fetchGOOG := func() WatchlistSignalRow {
			t.Helper()
			rec := do(h, http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/watchlist status=%d body=%s", rec.Code, rec.Body.String())
			}
			var body struct {
				Items []WatchlistSignalRow `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			for _, row := range body.Items {
				if row.Code == "US.GOOG" {
					return row
				}
			}
			t.Fatal("US.GOOG missing")
			return WatchlistSignalRow{}
		}

		base := fetchGOOG()
		if base.Rating != analysis.RatingStrongBuy || base.PanicReboundStatus != market.PanicStatusConfirmedReboundSetup {
			t.Fatalf("unexpected baseline: rating=%s panic=%s", base.Rating, base.PanicReboundStatus)
		}

		shockPct := "-5.00"
		shockAt := time.Date(2026, 12, 9, 13, 15, 0, 0, time.UTC) // 08:15 ET
		released := make(chan error, 1)
		srv.SetWatchlistSources(m5DynamicQuoteStub(func(qCtx context.Context, _ []string) ([]opend.BenchmarkQuote, error) {
			if _, err := writerConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			go func() {
				time.Sleep(265 * time.Millisecond)
				_, err := writerConn.ExecContext(ctx, "ROLLBACK")
				released <- err
			}()
			timer := time.NewTimer(150 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-qCtx.Done():
				return nil, qCtx.Err()
			}
			return []opend.BenchmarkQuote{{
				Code:      "US.GOOG",
				CurPrice:  "100.00",
				PrevClose: "100.00",
				QuoteAsOf: &shockAt,
				PreMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &shockPct},
			}}, nil
		}), nil)

		start := time.Now()
		at0925 := fetchGOOG()
		elapsed := time.Since(start)
		if elapsed >= 300*time.Millisecond {
			t.Fatalf("09:25 GET exceeded 300ms target under competing WAL writer: %s", elapsed)
		}
		if at0925.PreMarketChangePct == nil || *at0925.PreMarketChangePct != shockPct {
			t.Fatalf("09:25 missing premarket shock quote: %+v", at0925.PreMarketChangePct)
		}
		if !at0925.PostCloseNewShock || at0925.Rating != analysis.RatingBuy ||
			at0925.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH {
			t.Fatalf("09:25 failed D5 clamp while writer active: rating=%s panic=%s shock=%v",
				at0925.Rating, at0925.PanicReboundStatus, at0925.PostCloseNewShock)
		}

		if err := <-released; err != nil {
			t.Fatal(err)
		}

		// 09:35 ET：开盘反弹至 -1.5%，必须继续保持等待且最多 BUY
		now = time.Date(2026, 12, 9, 14, 35, 0, 0, time.UTC)
		srv.SetWatchlistSources(m5DynamicQuoteStub(func(context.Context, []string) ([]opend.BenchmarkQuote, error) {
			return []opend.BenchmarkQuote{{Code: "US.GOOG", CurPrice: "98.50", PrevClose: "100.00"}}, nil
		}), nil)
		at0935 := fetchGOOG()
		if !at0935.PostCloseNewShock || at0935.Rating != analysis.RatingBuy ||
			at0935.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH {
			t.Fatalf("09:35 rebound cleared premarket shock prematurely: rating=%s panic=%s shock=%v",
				at0935.Rating, at0935.PanicReboundStatus, at0935.PostCloseNewShock)
		}

		// 用完全独立的外部 SQLite 连接直接查表，确认 08:15 事件已真实落入磁盘（绝非仅内存伪装）
		var rawShockAt, rawShockPct sql.NullString
		if err := extDB.QueryRowContext(ctx,
			`SELECT last_price_shock_at, last_price_shock_pct FROM watchlist_items WHERE code='US.GOOG'`,
		).Scan(&rawShockAt, &rawShockPct); err != nil {
			t.Fatal(err)
		}
		parsedRawShockAt, parseErr := time.Parse(time.RFC3339Nano, rawShockAt.String)
		if !rawShockAt.Valid || parseErr != nil || !parsedRawShockAt.Equal(shockAt) || rawShockPct.String != "-0.0500" {
			t.Fatalf("expected raw SQLite persistence of %s / -0.0500, got %+v / %+v",
				shockAt.Format(time.RFC3339Nano), rawShockAt, rawShockPct)
		}

		// 16:05 ET（当日正盘已收盘，但新快照尚未落库）：昨日快照已过期，仍必须压制 STRONG_BUY
		now = time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC)
		rthCloseAt := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)
		srv.SetWatchlistSources(m5DynamicQuoteStub(func(context.Context, []string) ([]opend.BenchmarkQuote, error) {
			// 模拟 OpenD 3203 在 16:05 ET 仍保留今晨 PreMarket 字段（QuoteAsOf = 16:00 ET 正盘收盘）
			return []opend.BenchmarkQuote{{
				Code:      "US.GOOG",
				CurPrice:  "103.00",
				PrevClose: "100.00",
				QuoteAsOf: &rthCloseAt,
				PreMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &shockPct},
			}}, nil
		}), nil)
		at1605BeforeRefresh := fetchGOOG()
		if at1605BeforeRefresh.Rating == analysis.RatingStrongBuy ||
			at1605BeforeRefresh.PanicReboundStatus == market.PanicStatusConfirmedReboundSetup {
			t.Fatalf("16:05 before refresh must remain clamped, got rating=%s panic=%s",
				at1605BeforeRefresh.Rating, at1605BeforeRefresh.PanicReboundStatus)
		}

		// 当日完整正盘（2026-12-09，t_rth_close=21:00Z > 13:15Z）承接证据刷新落库后，正式解除等待恢复 STRONG_BUY！
		insertSnapshot("2026-12-09", "2026-12-09T21:05:00Z")
		at1605AfterRefresh := fetchGOOG()
		if at1605AfterRefresh.PostCloseNewShock || at1605AfterRefresh.Rating != analysis.RatingStrongBuy ||
			at1605AfterRefresh.PanicReboundStatus != market.PanicStatusConfirmedReboundSetup {
			t.Fatalf("post-shock completed RTH refresh failed to unlock rebound: rating=%s panic=%s shock=%v",
				at1605AfterRefresh.Rating, at1605AfterRefresh.PanicReboundStatus, at1605AfterRefresh.PostCloseNewShock)
		}
	})

	t.Run("background_drainer_and_v3_baseline_read_pending_shock_under_lock", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "d5_bg_and_v3.db")
		st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
			t.Fatal(err)
		}

		extDB, err := sql.Open("sqlite", "file:"+dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extDB.Close() })
		writerConn, err := extDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = writerConn.Close() })

		// 外部写者先占住 BEGIN IMMEDIATE
		if _, err := writerConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		locked := true
		t.Cleanup(func() {
			if locked {
				_, _ = writerConn.ExecContext(ctx, "ROLLBACK")
			}
		})

		t1 := time.Date(2026, 12, 9, 13, 10, 0, 0, time.UTC)
		t2 := time.Date(2026, 12, 9, 13, 20, 0, 0, time.UTC)
		st.ObserveWatchlistPriceShock("US.NVDA", t1, "-0.0310")
		st.ObserveWatchlistPriceShock("US.NVDA", t2, "-0.0520") // 同标的更高水位覆盖

		// 写锁仍未释放时，准备 v3 分析服务
		v3Now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
		collector := &fakeM5WatchlistMarketCollector{barDate: "2026-12-08"}
		srv, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "sm-exec", Token: execTok})
		an.SetClock(func() time.Time { return v3Now })
		srv.SetResearchBuilder(&fakeResearchBuilder{out: &research.Context{
			Status: "complete", TrdEnv: "REAL", AccType: "MARGIN",
		}})
		srv.SetMarketCollector(collector)
		srv.SetClock(func() time.Time { return v3Now })

		// 读取 ListWatchlistItems（写锁仍被占用）：必须立即看到 t2 (-0.0520) 水位
		readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		itemsWhileLocked, err := st.ListWatchlistItems(readCtx, false)
		cancel()
		if err != nil {
			t.Fatalf("ListWatchlistItems under write lock failed: %v", err)
		}
		foundNVDA := false
		for _, it := range itemsWhileLocked {
			if it.Code == "US.NVDA" {
				foundNVDA = true
				if it.LastPriceShockAt == nil || !it.LastPriceShockAt.Equal(t2) || it.LastPriceShockPct != "-0.0520" {
					t.Fatalf("expected pending latest shock t2/-0.0520 while locked, got %+v / %q", it.LastPriceShockAt, it.LastPriceShockPct)
				}
			}
		}
		if !foundNVDA {
			t.Fatal("US.NVDA missing")
		}

		// 写锁仍未释放且裸 SQLite 冲击列仍为空时，同时验证：
		// (a) 此前已在内存的 US.NVDA 冲击对 v3 生效；
		// (b) v3 自己在持锁期间首次从行情快照发现的 US.GOOG 盘前 -5.0% 新冲击同样立即进入等待状态（裸 SQLite 仍为 NULL）！
		var stillNullNVDA, stillNullGOOG sql.NullString
		if err := writerConn.QueryRowContext(ctx,
			`SELECT last_price_shock_at FROM watchlist_items WHERE code='US.NVDA'`,
		).Scan(&stillNullNVDA); err != nil {
			t.Fatal(err)
		}
		if err := writerConn.QueryRowContext(ctx,
			`SELECT last_price_shock_at FROM watchlist_items WHERE code='US.GOOG'`,
		).Scan(&stillNullGOOG); err != nil {
			t.Fatal(err)
		}
		if stillNullNVDA.Valid || stillNullGOOG.Valid {
			t.Fatalf("expected raw SQLite columns still NULL while writer holds lock, got NVDA=%+v GOOG=%+v", stillNullNVDA, stillNullGOOG)
		}
		mktLocked := collector.CollectWatchlist(ctx, []string{"US.NVDA", "US.GOOG"})
		freshDrop := "-5.00"
		for idx := range mktLocked.HoldingsQuant.Items {
			if mktLocked.HoldingsQuant.Items[idx].Code == "US.GOOG" {
				mktLocked.HoldingsQuant.Items[idx].PreMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &freshDrop}
			}
		}
		buildCtx, bCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		lockedPayload, _, err := an.BuildBaselineV3Payload(
			buildCtx, "locked-v3-probe", "2026-12-09", v3Now, v3Now.Add(time.Hour),
			analysis.BaselineSnapshot{}, itemsWhileLocked, nil, mktLocked,
		)
		bCancel()
		if err != nil {
			t.Fatalf("BuildBaselineV3Payload under write lock failed: %v", err)
		}
		if err := writerConn.QueryRowContext(ctx,
			`SELECT last_price_shock_at FROM watchlist_items WHERE code='US.GOOG'`,
		).Scan(&stillNullGOOG); err != nil || stillNullGOOG.Valid {
			t.Fatalf("expected US.GOOG raw SQLite column still NULL while writer holds lock, got %+v err=%v", stillNullGOOG, err)
		}
		checkedLockedNVDA, checkedLockedGOOG := false, false
		for _, sym := range lockedPayload.WatchlistSymbols {
			if sym.Code == "US.NVDA" {
				checkedLockedNVDA = true
				pv := sym.PriceVolumeFlowSummary
				if !pv.PostCloseNewShock || pv.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH {
					t.Fatalf("pending shock did not gate v3 US.NVDA while writer locked: %+v", pv)
				}
			}
			if sym.Code == "US.GOOG" {
				checkedLockedGOOG = true
				pv := sym.PriceVolumeFlowSummary
				if !pv.PostCloseNewShock || pv.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH {
					t.Fatalf("first-discovered shock under lock did not gate v3 US.GOOG: %+v", pv)
				}
			}
		}
		if !checkedLockedNVDA || !checkedLockedGOOG {
			t.Fatalf("symbols missing in locked v3 payload: NVDA=%v GOOG=%v", checkedLockedNVDA, checkedLockedGOOG)
		}

		// 释放外部写锁，不触发任何 HTTP GET 或 ListWatchlistItems，验证后台单飞刷盘器独立落盘
		if _, err := writerConn.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		locked = false

		deadline := time.Now().Add(2 * time.Second)
		for {
			var rawAt, rawPct sql.NullString
			if err := extDB.QueryRowContext(ctx,
				`SELECT last_price_shock_at, last_price_shock_pct FROM watchlist_items WHERE code='US.NVDA'`,
			).Scan(&rawAt, &rawPct); err == nil && rawAt.Valid && rawPct.String == "-0.0520" {
				if parsedAt, pErr := time.Parse(time.RFC3339Nano, rawAt.String); pErr == nil && parsedAt.Equal(t2) {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("background drainer did not persist t2 shock to SQLite within 2s (pending=%v)", st.HasPendingWatchlistShocks())
			}
			time.Sleep(15 * time.Millisecond)
		}

		// 随后创建并认领 v3 任务，验证 v3 载荷中 US.NVDA 的 post_close_new_shock 为 true
		reqRec := do(srv.Handler(), http.MethodPost, "/api/v1/analysis/request", adminTok,
			`{"kind":"daily_baseline","trading_date":"2026-12-09","schema_version":3}`, nil)
		if reqRec.Code != http.StatusCreated {
			t.Fatalf("create v3 job: %d %s", reqRec.Code, reqRec.Body.String())
		}
		claimRec := do(srv.Handler(), http.MethodPost, "/api/v1/analysis/executor/claim", execTok,
			`{"max_schema_version":3,"supported_kinds":["daily_baseline"]}`, nil)
		if claimRec.Code != http.StatusOK {
			t.Fatalf("claim v3 job: %d %s", claimRec.Code, claimRec.Body.String())
		}
		var claimed struct {
			Payload struct {
				WatchlistSymbols []struct {
					Code                   string `json:"code"`
					PriceVolumeFlowSummary struct {
						PostCloseNewShock  bool   `json:"post_close_new_shock"`
						PanicReboundStatus string `json:"panic_rebound_status"`
					} `json:"price_volume_flow_summary"`
				} `json:"watchlist_symbols"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(claimRec.Body.Bytes(), &claimed); err != nil {
			t.Fatal(err)
		}
		foundCandidate := false
		for _, c := range claimed.Payload.WatchlistSymbols {
			if c.Code == "US.NVDA" {
				foundCandidate = true
				if !c.PriceVolumeFlowSummary.PostCloseNewShock ||
					c.PriceVolumeFlowSummary.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH {
					t.Fatalf("v3 candidate US.NVDA missed D5 shock gate: %+v", c.PriceVolumeFlowSummary)
				}
			}
		}
		if !foundCandidate {
			t.Fatal("US.NVDA missing in v3 watchlist_symbols")
		}
	})
}

// TestM5D5FlushHandoffAndNYSESessionBoundaries 覆盖 Brief §37 / REVIEW-20261211-m5-419472b 全部边界：
//  1. 并发刷盘交接：外层 GET 先拿到旧 SQLite 快照，拉行情期间内层 GET 观测并落库 08:15 ET -5% 冲击（清掉 pending），外层返回仍须降级为 BUY + 等待；
//  2. NYSE 独立时钟：16:05 ET / 半日市 13:05 ET 当日日线尚未刷新时，晨间残留 PreMarket 与当日 RTH ChangePct 不得被重记为盘后新冲击；周六/休市日残留报价不得重记；
//  3. 常规盘盘中冲击：10:00 ET 无盘前字段（或盘前 +0.5% 平稳后盘中 -5% 跳水）在 GET 与 v3 均被捕获，而 07:30 ET 开盘前昨收 ChangePct 绝不误记。
func TestM5D5FlushHandoffAndNYSESessionBoundaries(t *testing.T) {
	ctx := context.Background()
	shockAt := time.Date(2026, 12, 9, 13, 15, 0, 0, time.UTC) // 08:15 ET

	t.Run("commit_during_inflight_quote_read", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "handoff.db")
		st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
			t.Fatal(err)
		}

		extDB, err := sql.Open("sqlite", "file:"+dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extDB.Close() })
		if _, err := extDB.ExecContext(ctx, `INSERT INTO watchlist_signal_snapshots
			(code, job_id, as_of, trading_date, market, instrument_subtype, market_support_status, rating,
			 safety_status, flow_state, flow_source_kind, panic_rebound_status, updated_at)
			VALUES ('US.GOOG','job-prev','2026-12-08T21:05:00Z','2026-12-08','US','common_equity','supported',
			        'STRONG_BUY','verified_clear','ACCUMULATION','opend_rth_size_tiers','CONFIRMED_REBOUND_SETUP','2026-12-08T21:05:00Z')`); err != nil {
			t.Fatal(err)
		}

		srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
		srv.SetClock(func() time.Time { return shockAt.Add(80 * time.Minute) }) // 09:35 ET
		h := srv.Handler()

		calls := 0
		srv.SetWatchlistSources(m5DynamicQuoteStub(func(qctx context.Context, _ []string) ([]opend.BenchmarkQuote, error) {
			calls++
			if calls == 1 {
				inner := do(h, http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
				if inner.Code != http.StatusOK {
					t.Fatalf("inner GET status=%d: %s", inner.Code, inner.Body.String())
				}
				if err := st.FlushPendingWatchlistShocks(qctx); err != nil {
					t.Fatal(err)
				}
				if st.HasPendingWatchlistShocks() {
					t.Fatal("expected pending queue empty after inner flush")
				}
				return []opend.BenchmarkQuote{{Code: "US.GOOG", CurPrice: "98.50", PrevClose: "100.00"}}, nil
			}
			drop := "-5.00"
			return []opend.BenchmarkQuote{{
				Code: "US.GOOG", CurPrice: "100.00", PrevClose: "100.00",
				QuoteAsOf: &shockAt,
				PreMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop},
			}}, nil
		}), nil)

		outer := do(h, http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
		if outer.Code != http.StatusOK {
			t.Fatalf("outer GET status=%d: %s", outer.Code, outer.Body.String())
		}
		var body struct {
			Items []WatchlistSignalRow `json:"items"`
		}
		if err := json.Unmarshal(outer.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, row := range body.Items {
			if row.Code == "US.GOOG" {
				if !row.PostCloseNewShock || row.Rating != analysis.RatingBuy || row.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH {
					t.Fatalf("outer GET missed committed shock after pending cleared: rating=%s panic=%s shock=%v",
						row.Rating, row.PanicReboundStatus, row.LastPriceShockAt)
				}
				return
			}
		}
		t.Fatal("US.GOOG missing")
	})

	t.Run("v3_stale_bar_halfday_and_weekend_do_not_relabel_historical_quotes", func(t *testing.T) {
		st := openTestStore(t)
		if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
			t.Fatal(err)
		}
		if err := st.RecordWatchlistPriceShock(ctx, "US.GOOG", shockAt, "-0.0500"); err != nil {
			t.Fatal(err)
		}
		_, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
		items, err := st.ListWatchlistItems(ctx, false)
		if err != nil {
			t.Fatal(err)
		}

		// 1) 16:05 ET 当日日线仍停留在 2026-12-08，快照同时残留晨间 PreMarket=-5% 与当日 ChangePct=-5%
		collector := &fakeM5WatchlistMarketCollector{barDate: "2026-12-08"}
		mkt := collector.CollectWatchlist(ctx, []string{"US.GOOG"})
		drop := "-5.00"
		mkt.HoldingsQuant.Items[0].PreMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
		mkt.HoldingsQuant.Items[0].ChangePct = &drop
		afterClose := time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC) // 16:05 ET
		if _, _, err := an.BuildBaselineV3Payload(ctx, "post-close-stale-bar", "2026-12-09", afterClose, afterClose.Add(time.Hour), analysis.BaselineSnapshot{}, items, nil, mkt); err != nil {
			t.Fatal(err)
		}

		// 2) 周六 2026-12-12 10:00 ET 休市日：残留周五 PreMarket=-5% 与 ChangePct=-5% 同样不得被误记为周六新冲击
		collector.barDate = "2026-12-09"
		items, _ = st.ListWatchlistItems(ctx, false)
		for _, it := range items {
			if it.Code == "US.GOOG" && (it.LastPriceShockAt == nil || !it.LastPriceShockAt.Equal(shockAt)) {
				t.Fatalf("16:05 ET relabeled morning shock: got %v want %v", it.LastPriceShockAt, shockAt)
			}
		}

		// 2026-12-09 日线刷新后，今晨 08:15 ET 冲击必须正常解除并恢复 CONFIRMED_REBOUND_SETUP
		mktRefreshed := collector.CollectWatchlist(ctx, []string{"US.GOOG"})
		payload, _, err := an.BuildBaselineV3Payload(ctx, "post-close-refreshed", "2026-12-09", afterClose.Add(time.Minute), afterClose.Add(time.Hour), analysis.BaselineSnapshot{}, items, nil, mktRefreshed)
		if err != nil {
			t.Fatal(err)
		}
		for _, sym := range payload.WatchlistSymbols {
			if sym.Code == "US.GOOG" {
				pv := sym.PriceVolumeFlowSummary
				if pv.PostCloseNewShock || pv.PanicReboundStatus != market.PanicStatusConfirmedReboundSetup {
					t.Fatalf("expected morning shock resolved after 16:00 ET refresh, got %+v", pv)
				}
			}
		}

		// 周六 2026-12-12 15:00 UTC (10:00 ET) 检验 GET 与 v3 构建器两条路径均不把周五残留 PreMarket/AfterMarket/ChangePct 记为周六新冲击
		sat := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
		if _, _, ok := detectLiveQuoteShockAt(
			opend.BenchmarkQuote{Code: "US.GOOG", CurPrice: "95.00", PrevClose: "100.00", ChangePct: &drop, PreMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}},
			sat, "2026-12-11", market.NYLocation(),
		); ok {
			t.Fatal("Saturday quote residue must not be classified as a new live shock")
		}
		collector.barDate = "2026-12-11"
		mktSat := collector.CollectWatchlist(ctx, []string{"US.GOOG"})
		mktSat.HoldingsQuant.Items[0].PreMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
		mktSat.HoldingsQuant.Items[0].AfterMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
		mktSat.HoldingsQuant.Items[0].ChangePct = &drop
		if _, _, err := an.BuildBaselineV3Payload(ctx, "sat-v3", "2026-12-12", sat, sat.Add(time.Hour), analysis.BaselineSnapshot{}, items, nil, mktSat); err != nil {
			t.Fatal(err)
		}
		itemsAfterSat, _ := st.ListWatchlistItems(ctx, false)
		for _, it := range itemsAfterSat {
			if it.Code == "US.GOOG" && (it.LastPriceShockAt == nil || !it.LastPriceShockAt.Equal(shockAt)) {
				t.Fatalf("Saturday v3 relabeled historical shock: got %v want %v", it.LastPriceShockAt, shockAt)
			}
		}

		// 半日市 2026-11-27 13:05 ET (18:05 UTC)：13:00 ET 已收盘，检验 GET 与 v3 两条路径均不把残留 PreMarket/未带盘后时点的 AfterMarket 记为新冲击
		halfDayAfterClose := time.Date(2026, 11, 27, 18, 5, 0, 0, time.UTC)
		if _, _, ok := detectLiveQuoteShockAt(
			opend.BenchmarkQuote{Code: "US.GOOG", CurPrice: "95.00", PrevClose: "100.00", ChangePct: &drop, PreMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}},
			halfDayAfterClose, "2026-11-27", market.NYLocation(),
		); ok {
			t.Fatal("NYSE half-day 13:05 ET residue must not be classified as a post-close shock")
		}
		stHalf := openTestStore(t)
		_ = stHalf.EnsureDefaultWatchlistSeed(ctx)
		_, _, anHalf := newTestServerWithAuth(t, stHalf, adminTok, ExecutorAuth{})
		itemsHalf, _ := stHalf.ListWatchlistItems(ctx, false)
		colHalf := &fakeM5WatchlistMarketCollector{barDate: "2026-11-25"}
		mktHalf := colHalf.CollectWatchlist(ctx, []string{"US.GOOG"})
		mktHalf.HoldingsQuant.Items[0].PreMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
		mktHalf.HoldingsQuant.Items[0].AfterMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
		mktHalf.HoldingsQuant.Items[0].ChangePct = &drop
		if _, _, err := anHalf.BuildBaselineV3Payload(ctx, "halfday-v3", "2026-11-27", halfDayAfterClose, halfDayAfterClose.Add(time.Hour), analysis.BaselineSnapshot{}, itemsHalf, nil, mktHalf); err != nil {
			t.Fatal(err)
		}
		itemsHalfAfter, _ := stHalf.ListWatchlistItems(ctx, false)
		for _, it := range itemsHalfAfter {
			if it.Code == "US.GOOG" && it.LastPriceShockAt != nil {
				t.Fatalf("NYSE half-day 13:05 ET v3 falsely recorded residue as shock: %v", it.LastPriceShockAt)
			}
		}
	})

	t.Run("after_hours_provenance_and_same_day_positive_control", func(t *testing.T) {
		flat, drop := "0.50", "-5.00"
		asOf0730 := time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC) // 07:30 ET
		asOf1605 := time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC)  // 16:05 ET

		// 1) 07:30 ET 盘前平稳，但残留昨日盘后 -5.00%（无今日收盘后 QuoteAsOf）-> 不得记为今日冲击
		st1 := openTestStore(t)
		_ = st1.EnsureDefaultWatchlistSeed(ctx)
		_, _, an1 := newTestServerWithAuth(t, st1, adminTok, ExecutorAuth{})
		items1, _ := st1.ListWatchlistItems(ctx, false)
		col1 := &fakeM5WatchlistMarketCollector{barDate: "2026-12-08"}
		mkt1 := col1.CollectWatchlist(ctx, []string{"US.GOOG"})
		mkt1.HoldingsQuant.Items[0].PreMarket = &opend.ExtendedSessionQuote{Price: "100.50", ChangePct: &flat}
		mkt1.HoldingsQuant.Items[0].AfterMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
		mkt1.HoldingsQuant.Items[0].ChangePct = &flat
		if _, _, err := an1.BuildBaselineV3Payload(ctx, "preopen-stale-ah", "2026-12-09", asOf0730, asOf0730.Add(time.Hour), analysis.BaselineSnapshot{}, items1, nil, mkt1); err != nil {
			t.Fatal(err)
		}
		after1, _ := st1.ListWatchlistItems(ctx, false)
		for _, it := range after1 {
			if it.Code == "US.GOOG" && it.LastPriceShockAt != nil {
				t.Fatalf("07:30 ET falsely recorded stale AfterMarket: %v", it.LastPriceShockAt)
			}
		}

		// 2) 16:05 ET 日线未刷新前拒绝无当日收盘后时点的旧 AfterMarket，16:06 ET 刷新完整证据后正常解除等待
		if _, _, err := an1.BuildBaselineV3Payload(ctx, "postclose-stale-ah", "2026-12-09", asOf1605, asOf1605.Add(time.Hour), analysis.BaselineSnapshot{}, after1, nil, mkt1); err != nil {
			t.Fatal(err)
		}
		after2, _ := st1.ListWatchlistItems(ctx, false)
		for _, it := range after2 {
			if it.Code == "US.GOOG" && it.LastPriceShockAt != nil {
				t.Fatalf("16:05 ET falsely recorded stale AfterMarket: %v", it.LastPriceShockAt)
			}
		}
		col1.barDate = "2026-12-09"
		mktRef := col1.CollectWatchlist(ctx, []string{"US.GOOG"})
		pRef, _, err := an1.BuildBaselineV3Payload(ctx, "postclose-ref", "2026-12-09", asOf1605.Add(time.Minute), asOf1605.Add(time.Hour), analysis.BaselineSnapshot{}, after2, nil, mktRef)
		if err != nil {
			t.Fatal(err)
		}
		for _, sym := range pRef.WatchlistSymbols {
			if sym.Code == "US.GOOG" && (sym.PriceVolumeFlowSummary.PostCloseNewShock || sym.PriceVolumeFlowSummary.PanicReboundStatus != market.PanicStatusConfirmedReboundSetup) {
				t.Fatalf("16:06 ET fresh close failed to confirm rebound: %+v", sym.PriceVolumeFlowSummary)
			}
		}

		// 3) 带券商 QuoteAsOf 的三向时间溯源对照（昨日 / 今日收盘前 15:55 / 今日收盘后 16:04）在 GET 与 v3 严格一致
		for _, tc := range []struct {
			name   string
			sample time.Time
			want   bool
		}{
			{"yesterday", asOf1605.AddDate(0, 0, -1), false},
			{"today_before_close", asOf1605.Add(-10 * time.Minute), false},
			{"today_after_close", asOf1605.Add(-time.Minute), true},
		} {
			gotAt, gotPct, gotOK := detectLiveQuoteShockAt(
				opend.BenchmarkQuote{QuoteAsOf: &tc.sample, AfterMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}},
				asOf1605, "2026-12-09", market.NYLocation(),
			)
			if gotOK != tc.want || (tc.want && (!gotAt.Equal(tc.sample) || gotPct != "-0.0500")) {
				t.Fatalf("GET %s: got (%v, %q, %v), want %v", tc.name, gotAt, gotPct, gotOK, tc.want)
			}

			stC := openTestStore(t)
			_ = stC.EnsureDefaultWatchlistSeed(ctx)
			_, _, anC := newTestServerWithAuth(t, stC, adminTok, ExecutorAuth{})
			itemsC, _ := stC.ListWatchlistItems(ctx, false)
			colC := &fakeM5WatchlistMarketCollector{barDate: "2026-12-09"}
			mktC := colC.CollectWatchlist(ctx, []string{"US.GOOG"})
			mktC.HoldingsQuant.Items[0].QuoteAsOf = &tc.sample
			mktC.HoldingsQuant.Items[0].AfterMarket = &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop}
			pC, _, err := anC.BuildBaselineV3Payload(ctx, "ctrl-"+tc.name, "2026-12-09", asOf1605, asOf1605.Add(time.Hour), analysis.BaselineSnapshot{}, itemsC, nil, mktC)
			if err != nil {
				t.Fatal(err)
			}
			for _, sym := range pC.WatchlistSymbols {
				if sym.Code == "US.GOOG" && sym.PriceVolumeFlowSummary.PostCloseNewShock != tc.want {
					t.Fatalf("v3 %s: PostCloseNewShock=%v, want %v", tc.name, sym.PriceVolumeFlowSummary.PostCloseNewShock, tc.want)
				}
			}
		}
	})

	t.Run("intraday_regular_session_shock_and_preopen_isolation", func(t *testing.T) {
		nyLoc := market.NYLocation()
		drop := "-5.00"
		flat := "0.50"

		// 1) 10:00 ET 常规盘首笔 -5%（无盘前/盘后字段）-> 捕获
		rth1000 := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
		if gotAt, gotPct, ok := detectLiveQuoteShockAt(
			opend.BenchmarkQuote{Code: "US.GOOG", CurPrice: "95.00", PrevClose: "100.00", ChangePct: &drop, QuoteAsOf: &rth1000},
			rth1000, "2026-12-08", nyLoc,
		); !ok || !gotAt.Equal(rth1000) || gotPct != "-0.0500" {
			t.Fatalf("10:00 ET regular session shock missed: ok=%v at=%v pct=%q", ok, gotAt, gotPct)
		}

		// 2) 10:00 ET 盘前平稳 (+0.50%) 后盘中跳水 (-5.00%) -> GET 与 v3 均须穿透平稳 PreMarket 捕获盘中冲击
		if _, gotPct, ok := detectLiveQuoteShockAt(
			opend.BenchmarkQuote{
				Code: "US.GOOG", CurPrice: "95.00", PrevClose: "100.00", ChangePct: &drop, QuoteAsOf: &rth1000,
				PreMarket: &opend.ExtendedSessionQuote{Price: "100.50", ChangePct: &flat},
			},
			rth1000, "2026-12-08", nyLoc,
		); !ok || gotPct != "-0.0500" {
			t.Fatalf("10:00 ET intraday crash after flat premarket missed in GET: ok=%v pct=%q", ok, gotPct)
		}

		st := openTestStore(t)
		_ = st.EnsureDefaultWatchlistSeed(ctx)
		_, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
		items, _ := st.ListWatchlistItems(ctx, false)
		collector := &fakeM5WatchlistMarketCollector{barDate: "2026-12-08"}

		// 3) 07:30 ET (12:30 UTC，对应 20:30 SGT 定时任务)：无盘前成交但残留昨收 ChangePct=-5% -> GET 与 v3 均不得误记
		preOpen := time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC)
		if _, _, ok := detectLiveQuoteShockAt(
			opend.BenchmarkQuote{Code: "US.GOOG", CurPrice: "95.00", PrevClose: "100.00", ChangePct: &drop, QuoteAsOf: &preOpen},
			preOpen, "2026-12-08", nyLoc,
		); ok {
			t.Fatal("07:30 ET pre-open must not misclassify yesterday regular-session ChangePct as today shock")
		}
		mktPreOpen := collector.CollectWatchlist(ctx, []string{"US.GOOG"})
		mktPreOpen.HoldingsQuant.Items[0].PreMarket = nil
		mktPreOpen.HoldingsQuant.Items[0].ChangePct = &drop
		if _, _, err := an.BuildBaselineV3Payload(ctx, "preopen-rth-pct", "2026-12-09", preOpen, preOpen.Add(time.Hour), analysis.BaselineSnapshot{}, items, nil, mktPreOpen); err != nil {
			t.Fatal(err)
		}
		afterPreOpen, _ := st.ListWatchlistItems(ctx, false)
		for _, it := range afterPreOpen {
			if it.Code == "US.GOOG" && it.LastPriceShockAt != nil {
				t.Fatalf("v3 at 07:30 ET falsely recorded yesterday ChangePct as shock: %v", it.LastPriceShockAt)
			}
		}

		// 4) 10:00 ET v3 构建（PreMarket=+0.50%，盘中 ChangePct=-5.00%）-> 必须准确记录 10:00 ET 冲击！
		mktIntraday := collector.CollectWatchlist(ctx, []string{"US.GOOG"})
		mktIntraday.HoldingsQuant.Items[0].PreMarket = &opend.ExtendedSessionQuote{Price: "100.50", ChangePct: &flat}
		mktIntraday.HoldingsQuant.Items[0].ChangePct = &drop
		payloadIntraday, _, err := an.BuildBaselineV3Payload(ctx, "intraday-rth-pct", "2026-12-09", rth1000, rth1000.Add(time.Hour), analysis.BaselineSnapshot{}, afterPreOpen, nil, mktIntraday)
		if err != nil {
			t.Fatal(err)
		}
		for _, sym := range payloadIntraday.WatchlistSymbols {
			if sym.Code == "US.GOOG" && !sym.PriceVolumeFlowSummary.PostCloseNewShock {
				t.Fatalf("v3 at 10:00 ET missed intraday ChangePct shock after flat PreMarket: %+v", sym.PriceVolumeFlowSummary)
			}
		}
	})

	t.Run("quote_arrives_across_open_and_close_bell", func(t *testing.T) {
		openAt := time.Date(2026, 12, 9, 14, 30, 0, 0, time.UTC) // 09:30:00 ET
		quoteAt, timeSrc := provider.ParseQuoteTime(float64(openAt.Unix()), "", "US")
		if quoteAt == nil || timeSrc != "broker" || !quoteAt.Equal(openAt) {
			t.Fatalf("whole-second broker time parse failed: %v (%s)", quoteAt, timeSrc)
		}

		// 1) 09:29:59.900 ET 发起 GET -> 09:30:00.025 ET 收到 09:30:00 整秒常规盘 -5% 快照 -> 首包与反弹后均须 BUY/等待，且 09:30:00 落盘
		dbPath := filepath.Join(t.TempDir(), "cross_open.db")
		st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
			t.Fatal(err)
		}
		extDB, err := sql.Open("sqlite", "file:"+dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = extDB.Close() })
		if _, err := extDB.ExecContext(ctx, `INSERT INTO watchlist_signal_snapshots
			(code, job_id, as_of, trading_date, market, instrument_subtype, market_support_status, rating,
			 safety_status, flow_state, flow_source_kind, panic_rebound_status, updated_at)
			VALUES ('US.GOOG','job-prev','2026-12-08T21:05:00Z','2026-12-08','US','common_equity','supported',
			        'STRONG_BUY','verified_clear','ACCUMULATION','opend_rth_size_tiers','CONFIRMED_REBOUND_SETUP','2026-12-08T21:05:00Z')`); err != nil {
			t.Fatal(err)
		}

		srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
		now := openAt.Add(-100 * time.Millisecond) // 09:29:59.900 ET
		srv.SetClock(func() time.Time { return now })
		drop, recovery := "-5.00", "-1.00"
		calls := 0
		srv.SetWatchlistSources(m5DynamicQuoteStub(func(context.Context, []string) ([]opend.BenchmarkQuote, error) {
			calls++
			if calls == 1 {
				now = openAt.Add(25 * time.Millisecond) // 09:30:00.025 ET
				return []opend.BenchmarkQuote{{Code: "US.GOOG", CurPrice: "95.00", PrevClose: "100.00", ChangePct: &drop, QuoteAsOf: quoteAt}}, nil
			}
			now = openAt.Add(time.Minute) // 09:31:00 ET 反弹至 -1.00%
			return []opend.BenchmarkQuote{{Code: "US.GOOG", CurPrice: "99.00", PrevClose: "100.00", ChangePct: &recovery, QuoteAsOf: &now}}, nil
		}), nil)

		fetchRow := func() WatchlistSignalRow {
			rec := do(srv.Handler(), http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Items []WatchlistSignalRow `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			for _, r := range body.Items {
				if r.Code == "US.GOOG" {
					return r
				}
			}
			t.Fatal("US.GOOG missing")
			return WatchlistSignalRow{}
		}

		first := fetchRow()
		if err := st.FlushPendingWatchlistShocks(ctx); err != nil {
			t.Fatal(err)
		}
		followup := fetchRow()
		for _, r := range []WatchlistSignalRow{first, followup} {
			if r.Rating != analysis.RatingBuy || r.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH ||
				!r.PostCloseNewShock || r.LastPriceShockAt == nil || !r.LastPriceShockAt.Equal(*quoteAt) {
				t.Fatalf("cross-open shock missed: rating=%s panic=%s shock=%v at=%v",
					r.Rating, r.PanicReboundStatus, r.PostCloseNewShock, r.LastPriceShockAt)
			}
		}
		var rawOpenAt sql.NullString
		if err := extDB.QueryRowContext(ctx, `SELECT last_price_shock_at FROM watchlist_items WHERE code='US.GOOG'`).Scan(&rawOpenAt); err != nil {
			t.Fatal(err)
		}
		if parsed, err := time.Parse(time.RFC3339Nano, rawOpenAt.String); !rawOpenAt.Valid || err != nil || !parsed.Equal(*quoteAt) {
			t.Fatalf("SQLite did not persist 09:30:00 broker time: %+v", rawOpenAt)
		}

		// 2) 15:59:59.900 ET 发起 GET -> 16:00:00.025 ET 收到 16:00:00.020 ET 盘后 -5% 快照 -> 同样准确识别收盘后新冲击
		closeAt := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC) // 16:00:00 ET
		ahSample := closeAt.Add(20 * time.Millisecond)
		if _, err := extDB.ExecContext(ctx, `UPDATE watchlist_signal_snapshots SET as_of='2026-12-09T21:00:01Z', trading_date='2026-12-09' WHERE code='US.GOOG'`); err != nil {
			t.Fatal(err)
		}
		now = closeAt.Add(-100 * time.Millisecond)
		srv.SetWatchlistSources(m5DynamicQuoteStub(func(context.Context, []string) ([]opend.BenchmarkQuote, error) {
			now = closeAt.Add(25 * time.Millisecond)
			return []opend.BenchmarkQuote{{
				Code: "US.GOOG", CurPrice: "100.00", PrevClose: "100.00", QuoteAsOf: &ahSample,
				AfterMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &drop},
			}}, nil
		}), nil)
		crossClose := fetchRow()
		if crossClose.Rating != analysis.RatingBuy || !crossClose.PostCloseNewShock ||
			crossClose.LastPriceShockAt == nil || !crossClose.LastPriceShockAt.Equal(ahSample) {
			t.Fatalf("cross-close after-hours shock missed: rating=%s shock=%v at=%v",
				crossClose.Rating, crossClose.PostCloseNewShock, crossClose.LastPriceShockAt)
		}
	})
}
