package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

// ErrStaleLease 表示完成/回写时 lease_token 已失效（后继者已领取或已送达）。
// 调用方必须空操作，不得改 status/error/next_attempt_at。
var ErrStaleLease = errors.New("store: 租约已失效（0 行）")

const maxLastError = 512

// CommitTriggered 同一事务：CAS active→triggered 并插入 PENDING 出站。
// 事件 rule_version 以提交后的新版本为准。CAS 未命中 → ErrStaleTransition。
func (s *Store) CommitTriggered(id string, fromVersion int, fromStatus string, ev rules.TriggerEvent) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: begin commit triggered: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ts := now()
	res, err := tx.Exec(`UPDATE rules SET status=?, version=version+1, updated_at=?
		WHERE id=? AND version=? AND status=?`,
		rules.StatusTriggered, ts, id, fromVersion, fromStatus)
	if err != nil {
		return 0, fmt.Errorf("store: cas triggered: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, fmt.Errorf("store: rule %s (v%d,%s)→triggered: %w",
			id, fromVersion, fromStatus, rules.ErrStaleTransition)
	}
	newVer := fromVersion + 1
	if ev.ID == "" {
		return 0, errors.New("store: trigger event id 为空")
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	_, err = tx.Exec(`INSERT INTO trigger_events
		(id, rule_id, rule_version, code, direction, price_micros, note, created_at, status)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		ev.ID, id, newVer, ev.Code, string(ev.Direction), int64(ev.Price), ev.Note,
		ev.CreatedAt.UTC().Format(time.RFC3339Nano), rules.EventPending)
	if err != nil {
		return 0, fmt.Errorf("store: insert trigger_events: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit triggered: %w", err)
	}
	return newVer, nil
}

// ClaimDueEvent 领取一条到期的 PENDING 或租约过期的 SENDING。
// 每次领取铸造新的 lease_token；RowsAffected!=1 则视为未领到。
func (s *Store) ClaimDueEvent(now time.Time, lease time.Duration) (*rules.TriggerEvent, error) {
	token, err := rules.NewID()
	if err != nil {
		return nil, fmt.Errorf("store: lease token: %w", err)
	}
	until := now.Add(lease)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	untilStr := until.UTC().Format(time.RFC3339Nano)

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: begin claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var pick string
	err = tx.QueryRow(`SELECT id FROM trigger_events
		WHERE (status=? AND (next_attempt_at IS NULL OR next_attempt_at<=?))
		   OR (status=? AND lease_until IS NOT NULL AND lease_until<?)
		ORDER BY created_at
		LIMIT 1`,
		rules.EventPending, nowStr, rules.EventSending, nowStr).Scan(&pick)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: pick due event: %w", err)
	}

	res, err := tx.Exec(`UPDATE trigger_events
		SET status=?, lease_token=?, lease_until=?
		WHERE id=? AND (
			(status=? AND (next_attempt_at IS NULL OR next_attempt_at<=?))
			OR (status=? AND lease_until IS NOT NULL AND lease_until<?)
		)`,
		rules.EventSending, token, untilStr, pick,
		rules.EventPending, nowStr, rules.EventSending, nowStr)
	if err != nil {
		return nil, fmt.Errorf("store: claim update: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: claim commit: %w", err)
	}
	ev, err := s.GetTriggerEvent(pick)
	if err != nil {
		return nil, err
	}
	return ev, nil
}

// CompleteDelivered 仅当本 token 仍持有 SENDING 时标 DELIVERED。
func (s *Store) CompleteDelivered(id, token string, at time.Time) error {
	return s.finishLease(id, token, rules.EventDelivered, "", "", &at, nil, 0, false)
}

// ReturnPending 可重试失败：同一 token 把 SENDING 打回 PENDING 并写入退避。
func (s *Store) ReturnPending(id, token string, attempt int, lastErr string, nextAt time.Time) error {
	return s.finishLease(id, token, rules.EventPending, lastErr, "", nil, &nextAt, attempt, true)
}

// BlockEvent 配置/永久错误：同一 token 进入 BLOCKED。
func (s *Store) BlockEvent(id, token, lastErr, reason string) error {
	return s.finishLease(id, token, rules.EventBlocked, lastErr, reason, nil, nil, 0, false)
}

func (s *Store) finishLease(id, token, toStatus, lastErr, blockReason string, deliveredAt, nextAt *time.Time, attempt int, setAttempt bool) error {
	lastErr = truncateErr(lastErr)
	var delivered, next any
	if deliveredAt != nil {
		delivered = deliveredAt.UTC().Format(time.RFC3339Nano)
	}
	if nextAt != nil {
		next = nextAt.UTC().Format(time.RFC3339Nano)
	}
	q := `UPDATE trigger_events SET status=?, last_error=?, block_reason=?`
	args := []any{toStatus, lastErr, blockReason}
	if deliveredAt != nil {
		q += `, delivered_at=?`
		args = append(args, delivered)
	}
	if nextAt != nil {
		q += `, next_attempt_at=?`
		args = append(args, next)
	} else if toStatus == rules.EventDelivered || toStatus == rules.EventBlocked {
		q += `, next_attempt_at=NULL, lease_until=NULL`
	}
	if setAttempt {
		q += `, attempt=?`
		args = append(args, attempt)
	}
	q += ` WHERE id=? AND status=? AND lease_token=?`
	args = append(args, id, rules.EventSending, token)
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return fmt.Errorf("store: finish lease →%s: %w", toStatus, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrStaleLease
	}
	return nil
}

// RequeueBlocked 把 BLOCKED 收回 PENDING（人工 API）。不提供丢弃已命中事件的路径。
func (s *Store) RequeueBlocked(id string) error {
	nowStr := now()
	res, err := s.db.Exec(`UPDATE trigger_events
		SET status=?, next_attempt_at=?, last_error='', block_reason='', lease_token='', lease_until=NULL
		WHERE id=? AND status=?`,
		rules.EventPending, nowStr, id, rules.EventBlocked)
	if err != nil {
		return fmt.Errorf("store: requeue: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("store: requeue %s: 不是 BLOCKED 或不存在", id)
	}
	return nil
}

// RequeueConfigBlocked 在 ntfy 从「未配置」变为「已配置」时，把配置类 BLOCKED 收回。
func (s *Store) RequeueConfigBlocked() (int, error) {
	nowStr := now()
	res, err := s.db.Exec(`UPDATE trigger_events
		SET status=?, next_attempt_at=?, last_error='', block_reason='', lease_token='', lease_until=NULL
		WHERE status=? AND block_reason=?`,
		rules.EventPending, nowStr, rules.EventBlocked, rules.BlockReasonConfig)
	if err != nil {
		return 0, fmt.Errorf("store: requeue config blocked: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) GetTriggerEvent(id string) (*rules.TriggerEvent, error) {
	row := s.db.QueryRow(`SELECT id, rule_id, rule_version, code, direction, price_micros, note,
		created_at, status, attempt, last_error, next_attempt_at, lease_token, lease_until,
		delivered_at, block_reason FROM trigger_events WHERE id=?`, id)
	ev, err := scanTriggerEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: trigger event %s 不存在", id)
	}
	if err != nil {
		return nil, err
	}
	return ev, nil
}

func (s *Store) ListTriggerEvents() ([]rules.TriggerEvent, error) {
	rows, err := s.db.Query(`SELECT id, rule_id, rule_version, code, direction, price_micros, note,
		created_at, status, attempt, last_error, next_attempt_at, lease_token, lease_until,
		delivered_at, block_reason FROM trigger_events ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("store: list trigger_events: %w", err)
	}
	defer rows.Close()
	var out []rules.TriggerEvent
	for rows.Next() {
		ev, err := scanTriggerEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ev)
	}
	return out, rows.Err()
}

// OutboxOpenCount 返回尚未终态（非 DELIVERED）的出站计数，供回滚排空检查。
func (s *Store) OutboxOpenCount() (pending, sending, blocked int, err error) {
	err = s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN status='PENDING' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='SENDING' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='BLOCKED' THEN 1 ELSE 0 END),0)
		FROM trigger_events`).Scan(&pending, &sending, &blocked)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("store: outbox counts: %w", err)
	}
	return pending, sending, blocked, nil
}

// OpenOutboxRow 是出站控制面视图：不含 note / price / lease_token。
type OpenOutboxRow struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	Code        string    `json:"code"`
	Attempt     int       `json:"attempt"`
	LastError   string    `json:"last_error,omitempty"`
	BlockReason string    `json:"block_reason,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// ListOpenOutbox 列出 PENDING/SENDING/BLOCKED，供回滚排空与人工 requeue。
func (s *Store) ListOpenOutbox() ([]OpenOutboxRow, error) {
	rows, err := s.db.Query(`SELECT id, status, code, attempt, last_error, block_reason, created_at
		FROM trigger_events
		WHERE status IN (?,?,?)
		ORDER BY created_at`,
		rules.EventPending, rules.EventSending, rules.EventBlocked)
	if err != nil {
		return nil, fmt.Errorf("store: list open outbox: %w", err)
	}
	defer rows.Close()
	var out []OpenOutboxRow
	for rows.Next() {
		var r OpenOutboxRow
		var created string
		if err := rows.Scan(&r.ID, &r.Status, &r.Code, &r.Attempt, &r.LastError, &r.BlockReason, &created); err != nil {
			return nil, err
		}
		t, err := parseTime(created)
		if err != nil {
			return nil, fmt.Errorf("store: open outbox %s created_at: %w", r.ID, err)
		}
		r.CreatedAt = t
		out = append(out, r)
	}
	if out == nil {
		out = []OpenOutboxRow{}
	}
	return out, rows.Err()
}

// ListBlockedIDs 启动时枚举仍卡在 BLOCKED 的事件，便于人工 requeue。
func (s *Store) ListBlockedIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM trigger_events WHERE status=? ORDER BY created_at`, rules.EventBlocked)
	if err != nil {
		return nil, fmt.Errorf("store: list blocked ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTriggerEvent(row rowScanner) (*rules.TriggerEvent, error) {
	var ev rules.TriggerEvent
	var price int64
	var dir, created, status string
	var next, leaseUntil, delivered sql.NullString
	if err := row.Scan(&ev.ID, &ev.RuleID, &ev.RuleVersion, &ev.Code, &dir, &price, &ev.Note,
		&created, &status, &ev.Attempt, &ev.LastError, &next, &ev.LeaseToken, &leaseUntil,
		&delivered, &ev.BlockReason); err != nil {
		return nil, err
	}
	ev.Direction = rules.Direction(dir)
	ev.Price = money.Micros(price)
	ev.Status = status
	t, err := parseTime(created)
	if err != nil {
		return nil, fmt.Errorf("store: trigger_events %s created_at: %w", ev.ID, err)
	}
	ev.CreatedAt = t
	if next.Valid {
		t, err := parseTime(next.String)
		if err != nil {
			return nil, fmt.Errorf("store: trigger_events %s next_attempt_at: %w", ev.ID, err)
		}
		ev.NextAttemptAt = &t
	}
	if leaseUntil.Valid {
		t, err := parseTime(leaseUntil.String)
		if err != nil {
			return nil, fmt.Errorf("store: trigger_events %s lease_until: %w", ev.ID, err)
		}
		ev.LeaseUntil = &t
	}
	if delivered.Valid {
		t, err := parseTime(delivered.String)
		if err != nil {
			return nil, fmt.Errorf("store: trigger_events %s delivered_at: %w", ev.ID, err)
		}
		ev.DeliveredAt = &t
	}
	return &ev, nil
}

func truncateErr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLastError {
		return s
	}
	return s[:maxLastError]
}
