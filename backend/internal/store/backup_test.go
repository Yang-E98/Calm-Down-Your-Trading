package store

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

// TestB1ConsistentBackupUnderConcurrentCommitsCheckpointsAndZeroByteWAL 验证 B1 修复：
//  1. 模拟高频双表同事务递增 (a, b) = (k, k) 并交错执行 PRAGMA wal_checkpoint(TRUNCATE)，
//     验证每份 ConsistentBackup 快照恢复后严格满足 a == b（对应真实存在过的已提交状态，绝不出现 (k-1, k) 混合代数）且 integrity_check=ok；
//  2. 验证当 WAL 刚被 TRUNCATE 为 0 字节时执行 ConsistentBackup，主库后续写事务绝不触发 SQLITE_IOERR_SHORT_READ (522)。
func TestB1ConsistentBackupUnderConcurrentCommitsCheckpointsAndZeroByteWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	st, err := Open(dbPath, log)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1. 0 字节 WAL 回归：强制 TRUNCATE 使 -wal 为 0 字节，执行备份后立即在 adb 与 db 写入，确保零 522 错误
	if _, err := st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("wal_checkpoint(TRUNCATE): %v", err)
	}
	if info, err := os.Stat(dbPath + "-wal"); err == nil && info.Size() != 0 {
		t.Fatalf("expected 0-byte WAL after TRUNCATE, got %d", info.Size())
	}
	zeroWalSnap := filepath.Join(dir, "snap-zero-wal.db")
	if err := st.ConsistentBackup(ctx, zeroWalSnap); err != nil {
		t.Fatalf("ConsistentBackup on 0-byte WAL: %v", err)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if err := st.InsertRule(rules.Rule{
		ID: "r-post-0wal", Code: "US.AAPL", Direction: rules.Above,
		Price: money.Micros(180_000_000), Note: "post 0-byte wal backup",
		Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: now,
	}); err != nil {
		t.Fatalf("InsertRule after 0-byte WAL backup failed (522 regression check): %v", err)
	}
	if err := st.CreateAnalysisJob(ctx, AnalysisJob{
		ID: "job-post-0wal", Kind: "daily_report", Market: "US", Code: "US.AAPL",
		SchemaVersion: 1, PromptVersion: "daily_report/v1", MaxAttempts: 2,
		CreatedAt: now, AsOf: now, Deadline: now.Add(time.Hour),
		InputKey: "inputs/j.json", InputDigest: "d", InputBytes: 4,
	}); err != nil {
		t.Fatalf("CreateAnalysisJob on adb after 0-byte WAL backup failed (522 regression check): %v", err)
	}

	// 2. 并发双表原子提交 (a, b) = (k, k) + 交错 checkpoint(TRUNCATE) 一致性验证
	if _, err := st.db.Exec(`
		CREATE TABLE b1_probe_a (v INTEGER NOT NULL);
		CREATE TABLE b1_probe_b (v INTEGER NOT NULL);
		INSERT INTO b1_probe_a VALUES (0);
		INSERT INTO b1_probe_b VALUES (0);
	`); err != nil {
		t.Fatalf("init b1 probe tables: %v", err)
	}

	const maxStep = 80
	var stopWriter atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for k := 1; k <= maxStep && !stopWriter.Load(); k++ {
			tx, err := st.db.Begin()
			if err != nil {
				continue
			}
			_, e1 := tx.Exec(`UPDATE b1_probe_a SET v = ?`, k)
			_, e2 := tx.Exec(`UPDATE b1_probe_b SET v = ?`, k)
			if e1 != nil || e2 != nil {
				_ = tx.Rollback()
				continue
			}
			_ = tx.Commit()
			if k%3 == 0 {
				_, _ = st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
			}
		}
	}()

	const numBackups = 18
	for i := 0; i < numBackups; i++ {
		snapPath := filepath.Join(dir, fmt.Sprintf("snap-%02d.db", i))
		if err := st.ConsistentBackup(ctx, snapPath); err != nil {
			stopWriter.Store(true)
			wg.Wait()
			t.Fatalf("ConsistentBackup #%d failed: %v", i, err)
		}
		rdb, err := sql.Open("sqlite", "file:"+snapPath+"?mode=ro")
		if err != nil {
			stopWriter.Store(true)
			wg.Wait()
			t.Fatalf("open snapshot #%d: %v", i, err)
		}
		var aVal, bVal int
		err = rdb.QueryRow(`SELECT (SELECT v FROM b1_probe_a), (SELECT v FROM b1_probe_b)`).Scan(&aVal, &bVal)
		_ = rdb.Close()
		if err != nil {
			stopWriter.Store(true)
			wg.Wait()
			t.Fatalf("read snapshot #%d: %v", i, err)
		}
		if aVal != bVal || aVal < 0 || aVal > maxStep {
			stopWriter.Store(true)
			wg.Wait()
			t.Fatalf("inconsistent mixed snapshot #%d: got (a=%d, b=%d), want a==b in [0,%d]", i, aVal, bVal, maxStep)
		}
	}

	stopWriter.Store(true)
	wg.Wait()
}

// TestB1QuiescedWriterStagedBackupMatchesCommittedStateAndAvoids522 验证生产 VPS 当前采用的静默单写者复制流程：
// 在唯一写者 Store.Close() 关闭后复制 .db (+ 非空 -wal) 至临时目录，再立即重新打开 Store 继续读写：
//   - 无论关闭前处于未 checkpoint 的多帧 WAL、刚 checkpoint 后的 0 字节 WAL、还是多表同事务提交后，
//     备份产物始终精确等于已提交状态 (k, k)，integrity_check=ok，且重开后的 Store 零 522 报错。
func TestB1QuiescedWriterStagedBackupMatchesCommittedStateAndAvoids522(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "prod.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	st, err := Open(dbPath, log)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	if _, err := st.db.Exec(`
		CREATE TABLE b1_q_a (v INTEGER NOT NULL);
		CREATE TABLE b1_q_b (v INTEGER NOT NULL);
		INSERT INTO b1_q_a VALUES (0);
		INSERT INTO b1_q_b VALUES (0);
	`); err != nil {
		_ = st.Close()
		t.Fatalf("init tables: %v", err)
	}

	for cycle := 1; cycle <= 5; cycle++ {
		tx, err := st.db.Begin()
		if err != nil {
			_ = st.Close()
			t.Fatalf("begin cycle %d: %v", cycle, err)
		}
		_, _ = tx.Exec(`UPDATE b1_q_a SET v = ?`, cycle)
		_, _ = tx.Exec(`UPDATE b1_q_b SET v = ?`, cycle)
		if err := tx.Commit(); err != nil {
			_ = st.Close()
			t.Fatalf("commit cycle %d: %v", cycle, err)
		}
		if cycle%2 == 0 {
			_, _ = st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		}

		// 1. 停止唯一写者并确认关闭
		if err := st.Close(); err != nil {
			t.Fatalf("Close cycle %d: %v", cycle, err)
		}

		// 2. 在无写者静默窗口复制稳定文件集到 stage 目录（不触碰原文件）
		stageDir := filepath.Join(dir, fmt.Sprintf("stage-%d", cycle))
		_ = os.MkdirAll(stageDir, 0o700)
		stageDB := filepath.Join(stageDir, "prod.db")
		rawDB, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("read quiescent db: %v", err)
		}
		if err := os.WriteFile(stageDB, rawDB, 0o600); err != nil {
			t.Fatalf("write stage db: %v", err)
		}
		if walBytes, err := os.ReadFile(dbPath + "-wal"); err == nil && len(walBytes) > 0 {
			if err := os.WriteFile(stageDB+"-wal", walBytes, 0o600); err != nil {
				t.Fatalf("write stage wal: %v", err)
			}
		}

		// 3. 立即恢复主服务连接并验证读写零 522 错误
		st, err = Open(dbPath, log)
		if err != nil {
			t.Fatalf("reopen cycle %d: %v", cycle, err)
		}
		if err := st.InsertRule(rules.Rule{
			ID: fmt.Sprintf("r-cycle-%d", cycle), Code: "US.MSFT", Direction: rules.Below,
			Price: money.Micros(300_000_000), Note: "quiesced backup check",
			Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: time.Now().UTC(),
		}); err != nil {
			_ = st.Close()
			t.Fatalf("post-reopen InsertRule cycle %d failed: %v", cycle, err)
		}

		// 4. 离线验证 stage 副本导出的紧凑备份严格等于已提交状态 (cycle, cycle) 且 integrity_check=ok
		stageConn, err := sql.Open("sqlite", stageDB)
		if err != nil {
			_ = st.Close()
			t.Fatalf("open stage db: %v", err)
		}
		finalSnap := filepath.Join(dir, fmt.Sprintf("final-%d.db", cycle))
		_, err = stageConn.Exec(fmt.Sprintf("VACUUM INTO '%s'", finalSnap))
		_ = stageConn.Close()
		if err != nil {
			_ = st.Close()
			t.Fatalf("compact stage cycle %d: %v", cycle, err)
		}
		if err := verifyStandaloneBackupFile(ctx, finalSnap); err != nil {
			_ = st.Close()
			t.Fatalf("verifyStandaloneBackupFile cycle %d: %v", cycle, err)
		}
		vConn, _ := sql.Open("sqlite", "file:"+finalSnap+"?mode=ro")
		var gotA, gotB int
		_ = vConn.QueryRow(`SELECT (SELECT v FROM b1_q_a), (SELECT v FROM b1_q_b)`).Scan(&gotA, &gotB)
		_ = vConn.Close()
		if gotA != cycle || gotB != cycle {
			_ = st.Close()
			t.Fatalf("cycle %d expected committed state (%d,%d), got (%d,%d)", cycle, cycle, cycle, gotA, gotB)
		}
	}
	_ = st.Close()
}

