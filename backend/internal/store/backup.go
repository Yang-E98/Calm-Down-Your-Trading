package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ConsistentBackup 使用同一进程内的 modernc.org/sqlite 驱动执行 `VACUUM INTO` 生成事务一致性快照（修复 B1）：
//   - 与运行中的业务连接共享同一进程内 WAL 索引，在单一 SQLite 读事务快照点导出独立、无 WAL 的紧凑数据库文件；
//   - 绝不调用外部 C libsqlite3 打开活跃库（彻底杜绝 0 字节 WAL 触发 SQLITE_IOERR_SHORT_READ 522）；
//   - 绝不采用无锁先后 cp .db / -wal（彻底杜绝并发提交与 checkpoint 交错拼出从未存在过的混合状态）；
//   - 导出后在独立只读连接上执行 PRAGMA integrity_check 与 schema_migrations 读取核验，通过后原子覆盖目标路径（0600）。
func (s *Store) ConsistentBackup(ctx context.Context, dstPath string) error {
	dstPath = strings.TrimSpace(dstPath)
	if dstPath == "" {
		return errors.New("store: backup destination path is empty")
	}
	absDst, err := filepath.Abs(dstPath)
	if err != nil {
		return fmt.Errorf("store: resolve backup path: %w", err)
	}
	absSrc, err := filepath.Abs(s.path)
	if err == nil && absDst == absSrc {
		return errors.New("store: backup destination must not equal live database path")
	}
	parentDir := filepath.Dir(absDst)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return fmt.Errorf("store: create backup dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(parentDir, ".sm-vacuum-into-*.db.tmp")
	if err != nil {
		return fmt.Errorf("store: create temp backup file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	// VACUUM INTO 要求目标文件尚不存在
	_ = os.Remove(tmpPath)
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	quotedTmp := strings.ReplaceAll(tmpPath, "'", "''")
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", quotedTmp)); err != nil {
		return fmt.Errorf("store: VACUUM INTO failed: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("store: chmod temp backup: %w", err)
	}

	if err := verifyStandaloneBackupFile(ctx, tmpPath); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, absDst); err != nil {
		return fmt.Errorf("store: finalize backup rename: %w", err)
	}
	return nil
}

func verifyStandaloneBackupFile(ctx context.Context, path string) error {
	vdb, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		return fmt.Errorf("store: open backup for verification: %w", err)
	}
	defer vdb.Close()

	var ic string
	if err := vdb.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ic); err != nil {
		return fmt.Errorf("store: backup integrity_check query failed: %w", err)
	}
	if ic != "ok" {
		return fmt.Errorf("store: backup integrity_check=%q (want ok)", ic)
	}

	var migCount int
	if err := vdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migCount); err != nil {
		return fmt.Errorf("store: backup schema_migrations readability failed: %w", err)
	}
	if migCount <= 0 {
		return errors.New("store: backup schema_migrations is empty")
	}
	return nil
}
