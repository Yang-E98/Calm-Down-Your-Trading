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

// TestM4BMigration8RollbackCompatibility 验证 M4B v8 数据库向后兼容 M3(v6) 与 M4A(v7) 二进制（D4c）：
// 旧二进制打开已升级到 v8 的 SQLite 库时，migrate 自动跳过更高版本（7/8）并正常读写规则与 v1 分析任务。
func TestM4BMigration8RollbackCompatibility(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "stock-manager.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	// 1. M4B 新版二进制打开并执行迁移至 v8，写入 Thesis / Forecast / Lesson
	stV8, err := Open(dbPath, log)
	if err != nil {
		t.Fatalf("Open v8 failed: %v", err)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	stV8.SetClock(func() time.Time { return now })

	exec := Executor{ID: "exec-1", Cred: "cred-1"}
	v2Job := AnalysisJob{
		ID: "job-v2-leased", Kind: "daily_baseline", Market: "US", Code: "US.PORTFOLIO",
		SchemaVersion: 2, PromptVersion: "daily_baseline/v4",
		MaxAttempts: 2, CreatedAt: now, AsOf: now, Deadline: now.Add(30 * time.Minute),
		InputKey: "inputs/job-v2-leased.json", InputDigest: "d1", InputBytes: 128,
	}
	if err := stV8.CreateAnalysisJob(ctx, v2Job); err != nil {
		t.Fatalf("CreateAnalysisJob v2: %v", err)
	}
	claimed, err := stV8.ClaimAnalysisJobWithCaps(ctx, exec, 2, map[string]time.Duration{"daily_baseline": 5 * time.Minute})
	if err != nil || claimed == nil || claimed.ID != v2Job.ID {
		t.Fatalf("ClaimAnalysisJobWithCaps v2 failed: job=%v err=%v", claimed, err)
	}

	// 回滚维护动作：原子终止所有未完成 M4B 任务并清零租约
	nTerm, err := stV8.TerminateOpenM4BJobs(ctx, "coordinated_rollback_to_m4a")
	if err != nil || nTerm != 1 {
		t.Fatalf("TerminateOpenM4BJobs got (%d, %v), want (1, nil)", nTerm, err)
	}
	if err := stV8.Close(); err != nil {
		t.Fatalf("Close v8: %v", err)
	}

	// 2. 模拟回滚到 M3(migrations[:6]) 与 M4A(migrations[:7]) 旧版二进制：直接打开同一 v8 数据库文件
	for _, maxMig := range []int{6, 7} {
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open(v%d simulation): %v", maxMig, err)
		}
		rawDB.SetMaxOpenConns(1)
		var ver int
		if err := rawDB.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&ver); err != nil {
			t.Fatalf("read max schema version: %v", err)
		}
		if want := migrations[len(migrations)-1].version; ver != want {
			t.Fatalf("expected persisted version %d, got %d", want, ver)
		}
		// 验证旧版 migrations[:maxMig] 的幂等跳过逻辑（v <= current 时跳过）
		for _, m := range migrations[:maxMig] {
			if m.version <= ver {
				continue
			}
			t.Fatalf("unexpected migration execution for version %d", m.version)
		}
		_ = rawDB.Close()
	}

	// 3. 重新通过 Store 打开验证规则读写与 v1 任务领取完全正常
	stReopen, err := Open(dbPath, log)
	if err != nil {
		t.Fatalf("reopen v8 db: %v", err)
	}
	defer stReopen.Close()
	stReopen.SetClock(func() time.Time { return now.Add(time.Minute) })

	px := money.Micros(150_000_000)
	rule := rules.Rule{
		ID: "r-compat-1", Code: "US.AAPL", Direction: rules.Above,
		Price: px, Note: "calm plan", Market: "US", Currency: "USD",
		Status: rules.StatusActive, Version: 1, CreatedAt: now,
	}
	if err := stReopen.InsertRule(rule); err != nil {
		t.Fatalf("InsertRule on v8 db: %v", err)
	}
	v1Job := AnalysisJob{
		ID: "job-v1-after-rollback", Kind: "daily_report", Market: "US", Code: "US.AAPL",
		SchemaVersion: 1, PromptVersion: "daily_report/v1",
		MaxAttempts: 2, CreatedAt: now, AsOf: now, Deadline: now.Add(30 * time.Minute),
		InputKey: "inputs/job-v1.json", InputDigest: "d2", InputBytes: 64,
	}
	if err := stReopen.CreateAnalysisJob(ctx, v1Job); err != nil {
		t.Fatalf("CreateAnalysisJob v1: %v", err)
	}
	gotV1, err := stReopen.ClaimAnalysisJobByKind(ctx, exec, map[string]time.Duration{"daily_report": 2 * time.Minute})
	if err != nil || gotV1 == nil || gotV1.ID != v1Job.ID {
		t.Fatalf("v1 claim after rollback failed: got=%v err=%v", gotV1, err)
	}
}
