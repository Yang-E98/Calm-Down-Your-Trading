package store

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

func quietStoreLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// 覆盖 M4A 日线整窗原子替换、XBRL 多版本保留（不覆盖修订前行）以及回滚到旧 M3 二进制时的库兼容性。
func TestMarketCacheAndOldBinaryRollbackCompatibility(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "m4a.db")
	st, err := Open(dbPath, quietStoreLog())
	if err != nil {
		t.Fatalf("Open v7 db: %v", err)
	}

	// 1. 写入 M1 规则 + M4A 日线窗口 + M4A 多版本 XBRL 事实
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if err := st.InsertRule(rules.Rule{
		ID:        "r-m4a",
		Code:      "US.AAPL",
		Direction: rules.Above,
		Price:     money.Micros(250_000_000),
		Note:      "hold discipline",
		Market:    "US",
		Currency:  "USD",
		Status:    rules.StatusActive,
		Version:   1,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("InsertRule: %v", err)
	}

	if err := st.ReplaceMarketDailyBars(ctx, "US", "US.AAPL", "digest-v1", []MarketDailyBar{
		{BarDate: "2026-12-05", Open: 200, High: 204, Low: 199, Close: 202, Volume: 1000},
		{BarDate: "2026-12-04", Open: 198, High: 201, Low: 197, Close: 200, Volume: 900},
	}); err != nil {
		t.Fatalf("ReplaceMarketDailyBars v1: %v", err)
	}
	meta, ok, bars, err := st.LoadMarketDailyBars(ctx, "US", "US.AAPL")
	if err != nil || !ok || meta.RehabDigest != "digest-v1" || len(bars) != 2 || bars[0].BarDate != "2026-12-04" {
		t.Fatalf("LoadMarketDailyBars v1 mismatch: ok=%v meta=%+v bars=%+v err=%v", ok, meta, bars, err)
	}

	// 模拟 2:1 拆股触发整窗替换：旧未拆股窗口必须被完全清除
	if err := st.ReplaceMarketDailyBars(ctx, "US", "US.AAPL", "digest-v2-split", []MarketDailyBar{
		{BarDate: "2026-12-04", Open: 99, High: 100.5, Low: 98.5, Close: 100, Volume: 900},
		{BarDate: "2026-12-05", Open: 100, High: 102, Low: 99.5, Close: 101, Volume: 1000},
		{BarDate: "2026-12-08", Open: 101, High: 103, Low: 100.5, Close: 102, Volume: 1100},
	}); err != nil {
		t.Fatalf("ReplaceMarketDailyBars v2: %v", err)
	}
	meta2, ok, bars2, err := st.LoadMarketDailyBars(ctx, "US", "US.AAPL")
	if err != nil || !ok || meta2.RehabDigest != "digest-v2-split" || len(bars2) != 3 || bars2[0].Close != 100 {
		t.Fatalf("LoadMarketDailyBars v2 mismatch: meta=%+v bars=%+v err=%v", meta2, bars2, err)
	}

	// 2. XBRL 原报与 10-Q/A 修订并存，互不覆盖
	origFact := SECXBRLFactRow{
		CIK: "0000320193", Taxonomy: "us-gaap", Concept: "Revenues", Unit: "USD",
		StartDate: "2026-06-28", EndDate: "2026-09-26", Form: "10-Q",
		Accn: "0000320193-26-000010", FiledDate: "2026-10-30", AcceptedAt: "", ValText: "94930000000",
	}
	if err := st.SaveSECXBRLFactsAndSyncState(ctx, SECXBRLSyncState{
		CIK: "0000320193", SyncedAccn: "0000320193-26-000010", SyncState: "synced", UpdatedAt: now,
	}, []SECXBRLFactRow{origFact}); err != nil {
		t.Fatalf("SaveSECXBRLFacts orig: %v", err)
	}

	// 补齐原报 accepted_at，同时写入 10-Q/A 修订行
	origWithAccepted := origFact
	origWithAccepted.AcceptedAt = "2026-10-30T20:31:00Z"
	origWithAccepted.ValText = "99999999999" // 故意放不同值：验证冲突时绝不篡改已落库 val_text
	amendFact := SECXBRLFactRow{
		CIK: "0000320193", Taxonomy: "us-gaap", Concept: "Revenues", Unit: "USD",
		StartDate: "2026-06-28", EndDate: "2026-09-26", Form: "10-Q/A",
		Accn: "0000320193-26-000025", FiledDate: "2026-11-15", AcceptedAt: "2026-11-15T21:10:00Z", ValText: "93500000000",
	}
	if err := st.SaveSECXBRLFactsAndSyncState(ctx, SECXBRLSyncState{
		CIK: "0000320193", SyncedAccn: "0000320193-26-000025", SyncState: "synced", UpdatedAt: now,
	}, []SECXBRLFactRow{origWithAccepted, amendFact}); err != nil {
		t.Fatalf("SaveSECXBRLFacts amend: %v", err)
	}

	facts, err := st.ListSECXBRLFacts(ctx, "0000320193")
	if err != nil || len(facts) != 2 {
		t.Fatalf("原报与修订必须双版本并存: len=%d err=%v", len(facts), err)
	}
	if facts[0].ValText != "94930000000" || facts[0].AcceptedAt != "2026-10-30T20:31:00Z" {
		t.Fatalf("原报应保留原值并补齐 accepted_at: %+v", facts[0])
	}
	if facts[1].Form != "10-Q/A" || facts[1].ValText != "93500000000" {
		t.Fatalf("修订报行异常: %+v", facts[1])
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close v7 db: %v", err)
	}

	// 3. 模拟前六版迁移集（migrations[:6]）打开已升至 v7 的数据库：验证高版本跳过与既有规则读取（迁移集兼容模拟）
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("reopen raw sqlite: %v", err)
	}
	defer rawDB.Close()
	oldStore := &Store{db: rawDB, path: dbPath, log: quietStoreLog(), analysisTxTimeout: DefaultAnalysisTxTimeout}
	if err := oldStore.migrate(migrations[:6], quietStoreLog()); err != nil {
		t.Fatalf("migrations[:6] 打开 v7 库必须无错跳过高版本迁移: %v", err)
	}
	persistedRules, err := oldStore.ListRules()
	if err != nil || len(persistedRules) != 1 || persistedRules[0].ID != "r-m4a" {
		t.Fatalf("migrations[:6] 读取既有规则异常: rules=%+v err=%v", persistedRules, err)
	}
}
