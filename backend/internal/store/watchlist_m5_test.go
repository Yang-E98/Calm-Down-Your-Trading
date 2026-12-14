package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWatchlistM5SeedSyncAndMonotonicShock(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "stock-manager.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	st, err := Open(dbPath, log)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })

	if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
		t.Fatalf("EnsureDefaultWatchlistSeed: %v", err)
	}
	items, err := st.ListWatchlistItems(ctx, false)
	if err != nil {
		t.Fatalf("ListWatchlistItems: %v", err)
	}
	if len(items) != 18 {
		t.Fatalf("seed count = %d, want 18", len(items))
	}

	// 软删除 US.ANT 后，Moomoo 自动同步与重复 Seed 均不得复活它；手工重新添加则恢复。
	removed, err := st.SoftRemoveWatchlistItem(ctx, "US.ANT")
	if err != nil || !removed {
		t.Fatalf("SoftRemoveWatchlistItem = (%v, %v), want (true, nil)", removed, err)
	}
	if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
		t.Fatalf("second EnsureDefaultWatchlistSeed: %v", err)
	}
	added, updated, err := st.MergeSyncedWatchlistItems(ctx, []WatchlistItem{
		{Code: "US.ANT", Market: "US", Name: "ANT Synced"},
		{Code: "US.AAPL", Market: "US", Name: "Apple Inc."},
	})
	if err != nil {
		t.Fatalf("MergeSyncedWatchlistItems: %v", err)
	}
	if added != 1 || updated != 0 {
		t.Fatalf("MergeSyncedWatchlistItems = (%d, %d), want (1, 0)", added, updated)
	}
	activeAfterSync, err := st.ListWatchlistItems(ctx, false)
	if err != nil {
		t.Fatalf("ListWatchlistItems after sync: %v", err)
	}
	if len(activeAfterSync) != 18 { // 18 - US.ANT + US.AAPL = 18
		t.Fatalf("active count = %d, want 18", len(activeAfterSync))
	}
	if _, err := st.UpsertWatchlistManualItem(ctx, WatchlistItem{Code: "US.ANT", Name: "ANT Manual", Pinned: true}); err != nil {
		t.Fatalf("UpsertWatchlistManualItem: %v", err)
	}
	activeRestored, err := st.ListWatchlistItems(ctx, false)
	if err != nil || len(activeRestored) != 19 || activeRestored[0].Code != "US.ANT" || !activeRestored[0].Pinned {
		t.Fatalf("unexpected restored list: len=%d first=%+v err=%v", len(activeRestored), activeRestored[0], err)
	}

	// 验证单调冲击时间戳保护（含带纳秒小数位与整秒 RFC3339Nano 的真实时序比较）。
	t1 := time.Date(2026, 12, 9, 13, 30, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 9, 13, 30, 0, 500_000_000, time.UTC) // 晚于 t1 0.5 秒（但字符串字典序 '.' < 'Z'）
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	if err := st.RecordWatchlistPriceShock(ctx, "US.NVDA", t1, "-0.0310"); err != nil {
		t.Fatalf("RecordWatchlistPriceShock t1: %v", err)
	}
	if err := st.RecordWatchlistPriceShock(ctx, "US.NVDA", t2, "-0.0420"); err != nil {
		t.Fatalf("RecordWatchlistPriceShock t2: %v", err)
	}
	if err := st.RecordWatchlistPriceShock(ctx, "US.NVDA", t0, "-0.0260"); err != nil {
		t.Fatalf("RecordWatchlistPriceShock t0: %v", err)
	}

	checkList, err := st.ListWatchlistItems(ctx, false)
	if err != nil {
		t.Fatalf("ListWatchlistItems: %v", err)
	}
	var nvda *WatchlistItem
	for i := range checkList {
		if checkList[i].Code == "US.NVDA" {
			nvda = &checkList[i]
			break
		}
	}
	if nvda == nil || nvda.LastPriceShockAt == nil || !nvda.LastPriceShockAt.Equal(t2) || nvda.LastPriceShockPct != "-0.0420" {
		t.Fatalf("monotonic price shock violated: got %+v, want t2=%s", nvda, t2)
	}
}

func TestCompleteAnalysisJobV3AndRollbackFencing(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "stock-manager.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	st, err := Open(dbPath, log)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	exec := Executor{ID: "exec-m5", Cred: "cred-m5"}

	job1 := AnalysisJob{
		ID: "job-m5-1", Kind: "daily_baseline", Market: "US", Code: "US.WATCHLIST",
		SchemaVersion: 3, PromptVersion: "daily_baseline/v5",
		MaxAttempts: 2, CreatedAt: now, AsOf: now, Deadline: now.Add(30 * time.Minute),
		InputKey: "inputs/job-m5-1.json", InputDigest: "dig1", InputBytes: 1024,
	}
	if err := st.CreateAnalysisJob(ctx, job1); err != nil {
		t.Fatalf("CreateAnalysisJob: %v", err)
	}

	// 旧执行器 maxSchemaVersion=2 绝不能领取 schema_version=3 任务。
	claimedOld, err := st.ClaimAnalysisJobWithCaps(ctx, exec, 2, map[string]time.Duration{"daily_baseline": 5 * time.Minute})
	if err != nil || claimedOld != nil {
		t.Fatalf("maxSchemaVersion=2 must skip v3 job: got (%v, %v)", claimedOld, err)
	}

	claimed, err := st.ClaimAnalysisJobWithCaps(ctx, exec, 3, map[string]time.Duration{"daily_baseline": 5 * time.Minute})
	if err != nil || claimed == nil || claimed.ID != job1.ID {
		t.Fatalf("maxSchemaVersion=3 claim failed: (%v, %v)", claimed, err)
	}

	// SG.* 严禁混入美股专属 research_forecasts。
	errSG := st.CompleteAnalysisJobV3(ctx, job1.ID, exec, claimed.LeaseToken, claimed.Version,
		"reports/job-m5-1.json", "repdig1", 2048,
		nil,
		[]ResearchForecast{{ID: "bad-sg", Market: "SG", Code: "SG.D05", HorizonTradingDays: 21, StartTradingDate: "2026-12-09", DueTradingDate: "2027-01-08", ForecastStatus: ForecastStatusAbstained}},
		nil, nil,
	)
	if errSG == nil {
		t.Fatalf("expected non-US forecast in research_forecasts to be rejected")
	}

	err = st.CompleteAnalysisJobV3(ctx, job1.ID, exec, claimed.LeaseToken, claimed.Version,
		"reports/job-m5-1.json", "repdig1", 2048,
		nil,
		[]ResearchForecast{
			{
				ID: "fc-nvda-21", Market: "US", Code: "US.NVDA", HorizonTradingDays: 21,
				StartTradingDate: "2026-12-09", DueTradingDate: "2027-01-08",
				EntryRawClose: "140.00", SPYEntryRawClose: "605.00",
				ForecastStatus: ForecastStatusOpen, ProbOutperformSPY: "0.6200", ProbBasis: "llm_subjective_uncalibrated",
			},
		},
		nil,
		[]WatchlistSignalSnapshot{
			{
				Code: "US.NVDA", TradingDate: "2026-12-09", Market: "US", Name: "NVIDIA",
				InstrumentSubtype: "common_equity", MarketSupportStatus: "supported",
				Rating: "BUY", ProbOutperform21D: "0.6200", SafetyStatus: "verified_clear",
				FlowState: "ACCUMULATION", FlowSourceKind: "opend_rth_size_tiers",
				PanicReboundStatus: "NONE",
				FundamentalRationale: "FCF solid", FlowVolumeEvidence: "Main +11M",
				SafetyAndCrowdingNote: "Clear", CounterCase: "Capex cycle slowdown",
				InvalidationCondition: "RTH close < 128",
			},
			{
				Code: "SG.D05", TradingDate: "2026-12-09", Market: "SG", Name: "DBS Group Holdings",
				InstrumentSubtype: "common_equity", MarketSupportStatus: "unsupported_by_opend",
				Rating: "ABSTAIN", SafetyStatus: "coverage_unknown",
				FlowState: "UNAVAILABLE", FlowSourceKind: "none",
				PanicReboundStatus: "UNVERIFIED_COVERAGE",
				FundamentalRationale: "OpenD SG quote unsupported", FlowVolumeEvidence: "N/A",
				SafetyAndCrowdingNote: "Coverage unknown", CounterCase: "NIM compression",
				InvalidationCondition: "Manual review on SGX filing",
			},
		},
	)
	if err != nil {
		t.Fatalf("CompleteAnalysisJobV3: %v", err)
	}

	snaps, err := st.ListWatchlistSignalSnapshots(ctx)
	if err != nil || len(snaps) != 2 || snaps["US.NVDA"].Rating != "BUY" || snaps["SG.D05"].Rating != "ABSTAIN" {
		t.Fatalf("unexpected snapshots: %+v err=%v", snaps, err)
	}

	// 验证 TerminateOpenM5Jobs 只终止在途 v3，不影响 v2，并拦截迟到 v3 提交；同时验证 ConsistentBackup 对 v9 生效。
	jobV3Open := AnalysisJob{
		ID: "job-m5-open", Kind: "daily_baseline", Market: "US", Code: "US.WATCHLIST2",
		SchemaVersion: 3, PromptVersion: "daily_baseline/v5",
		MaxAttempts: 2, CreatedAt: now.Add(time.Minute), AsOf: now.Add(time.Minute), Deadline: now.Add(35 * time.Minute),
		InputKey: "inputs/job-m5-open.json", InputDigest: "dig2", InputBytes: 512,
	}
	if err := st.CreateAnalysisJob(ctx, jobV3Open); err != nil {
		t.Fatalf("CreateAnalysisJob open v3: %v", err)
	}
	claimedOpen, err := st.ClaimAnalysisJobWithCaps(ctx, exec, 3, map[string]time.Duration{"daily_baseline": 5 * time.Minute})
	if err != nil || claimedOpen == nil {
		t.Fatalf("claim open v3: %v", err)
	}
	nTerm, err := st.TerminateOpenM5Jobs(ctx, "rollback_to_m4b")
	if err != nil || nTerm != 1 {
		t.Fatalf("TerminateOpenM5Jobs = (%d, %v), want (1, nil)", nTerm, err)
	}
	errLate := st.CompleteAnalysisJobV3(ctx, claimedOpen.ID, exec, claimedOpen.LeaseToken, claimedOpen.Version,
		"reports/late.json", "latedig", 512, nil, nil, nil, nil)
	if !errors.Is(errLate, ErrAnalysisStale) {
		t.Fatalf("late v3 completion after rollback = %v, want ErrAnalysisStale", errLate)
	}

	bakPath := filepath.Join(dir, "v9-backup.db")
	if err := st.ConsistentBackup(ctx, bakPath); err != nil {
		t.Fatalf("ConsistentBackup on v9 DB failed: %v", err)
	}
}

func TestRealSnapshotBatchContextRespectsDeadlineUnderExclusiveLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "excl.db")
	st, err := Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	// 清空空闲连接以同时验证新建物理连接与只读事务锁等待均服从 ctx 期限。
	st.db.SetMaxIdleConns(0)

	lockDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(context.Background(), "PRAGMA locking_mode=EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	if _, err := lockConn.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, rerr := st.RealSnapshotBatchContext(readCtx, "")
	elapsed := time.Since(start)
	_, _ = lockConn.ExecContext(context.Background(), "ROLLBACK")

	if rerr == nil || elapsed > 350*time.Millisecond {
		t.Fatalf("RealSnapshotBatchContext under exclusive lock elapsed=%s err=%v, want timeout <=350ms", elapsed, rerr)
	}
}

func TestWatchlistShockWriteBehindCASAndCloseDrain(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "shock_cas.db")
	var logBuf strings.Builder
	st, err := Open(dbPath, slog.New(slog.NewTextHandler(&logBuf, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.EnsureDefaultWatchlistSeed(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}

	extDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer extDB.Close()
	lockConn, err := extDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()

	// 1. 占用写锁期间连续写入多标的与同标的递增水位（价格冲击 + 公告冲击）
	if _, err := lockConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	tEarly := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	tLate := time.Date(2026, 12, 9, 13, 15, 0, 0, time.UTC)
	tFiling := time.Date(2026, 12, 9, 13, 25, 0, 0, time.UTC)

	shortCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	_ = st.RecordWatchlistPriceShock(shortCtx, "US.GOOG", tEarly, "-0.0300")
	cancel()
	st.ObserveWatchlistPriceShock("US.GOOG", tLate, "-0.0550")
	st.ObserveWatchlistPriceShock("US.GOOG", tEarly, "-0.0260") // 旧时间不得回退
	st.ObserveWatchlistFilingShock("US.NVDA", tFiling, "8-K Item 4.02")

	if !st.HasPendingWatchlistShocks() {
		t.Fatal("expected pending shocks while BEGIN IMMEDIATE held")
	}

	// 2. 释放写锁后直接调用 Close()，验证优雅关闭也会在关库前刷清残留水位
	if _, err := lockConn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var googAt, googPct sql.NullString
	if err := extDB.QueryRowContext(ctx,
		`SELECT last_price_shock_at, last_price_shock_pct FROM watchlist_items WHERE code='US.GOOG'`,
	).Scan(&googAt, &googPct); err != nil {
		t.Fatal(err)
	}
	if !googAt.Valid || googAt.String != fmtTime(tLate) || googPct.String != "-0.0550" {
		t.Fatalf("US.GOOG persisted=%+v/%+v, want %s/-0.0550; logs=%s", googAt, googPct, fmtTime(tLate), logBuf.String())
	}

	var nvdaFilingAt, nvdaFilingCode sql.NullString
	if err := extDB.QueryRowContext(ctx,
		`SELECT last_filing_shock_at, last_filing_shock_code FROM watchlist_items WHERE code='US.NVDA'`,
	).Scan(&nvdaFilingAt, &nvdaFilingCode); err != nil {
		t.Fatal(err)
	}
	if !nvdaFilingAt.Valid || nvdaFilingAt.String != fmtTime(tFiling) || nvdaFilingCode.String != "8-K Item 4.02" {
		t.Fatalf("US.NVDA filing persisted=%+v/%+v, want %s/8-K Item 4.02", nvdaFilingAt, nvdaFilingCode, fmtTime(tFiling))
	}
}

