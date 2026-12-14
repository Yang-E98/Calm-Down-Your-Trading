package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RecordSubscribed 在本连接 Sub 成功后写入可信年龄。这是一分钟退订窗的唯一时钟。
func (s *Store) RecordSubscribed(code string, connID uint64, at time.Time) error {
	ts := at.UTC().Format(time.RFC3339Nano)
	_, err := s.db.Exec(`INSERT INTO quote_subscriptions (code, conn_id, subscribed_at, observed_at)
		VALUES (?,?,?,?)
		ON CONFLICT(code, conn_id) DO UPDATE SET
			subscribed_at=excluded.subscribed_at,
			observed_at=excluded.observed_at`,
		code, int64(connID), ts, ts)
	if err != nil {
		return fmt.Errorf("store: record subscribed %s: %w", code, err)
	}
	return nil
}

// ObserveUnknown 对重启/新 ConnID 后看到、库中无可信 subscribed_at 的订阅
// 记下 observed_at=now。已有行（含已有年龄）不覆盖。禁止用 3003 猜更早时间。
func (s *Store) ObserveUnknown(code string, connID uint64, at time.Time) error {
	ts := at.UTC().Format(time.RFC3339Nano)
	_, err := s.db.Exec(`INSERT INTO quote_subscriptions (code, conn_id, subscribed_at, observed_at)
		VALUES (?,?,NULL,?)
		ON CONFLICT(code, conn_id) DO NOTHING`,
		code, int64(connID), ts)
	if err != nil {
		return fmt.Errorf("store: observe unknown sub %s: %w", code, err)
	}
	return nil
}

func (s *Store) DeleteSubscription(code string, connID uint64) error {
	_, err := s.db.Exec(`DELETE FROM quote_subscriptions WHERE code=? AND conn_id=?`, code, int64(connID))
	if err != nil {
		return fmt.Errorf("store: delete sub %s: %w", code, err)
	}
	return nil
}

// UnsubscribeAllowed 在持有满 hold（默认 60s）后才为真。
// 有 subscribed_at 用它；否则用 observed_at（未知年龄 = now 起再等满 hold）。
func (s *Store) UnsubscribeAllowed(code string, connID uint64, now time.Time, hold time.Duration) (bool, error) {
	var subAt, obsAt sql.NullString
	err := s.db.QueryRow(`SELECT subscribed_at, observed_at FROM quote_subscriptions
		WHERE code=? AND conn_id=?`, code, int64(connID)).Scan(&subAt, &obsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: sub age %s: %w", code, err)
	}
	var start time.Time
	if subAt.Valid {
		t, err := parseTime(subAt.String)
		if err != nil {
			return false, fmt.Errorf("store: subscribed_at %s: %w", code, err)
		}
		start = t
	} else if obsAt.Valid {
		t, err := parseTime(obsAt.String)
		if err != nil {
			return false, fmt.Errorf("store: observed_at %s: %w", code, err)
		}
		start = t
	} else {
		return false, nil
	}
	return !now.Before(start.Add(hold)), nil
}

// ListSnapshotCodes 返回最新完整持仓快照中的标的代码（去重、排序）。
func (s *Store) ListSnapshotCodes() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT code FROM position_snapshots ORDER BY code`)
	if err != nil {
		return nil, fmt.Errorf("store: list snapshot codes: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
