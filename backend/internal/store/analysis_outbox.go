package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

const (
	AnalysisOutboxMaxAttempts = 5
	AnalysisOutboxLease       = 30 * time.Second
	AnalysisOutboxMaxAge      = 24 * time.Hour
)

// AnalysisOutboxItem 是一条已被领取待投递的报告就绪通知（仅含元数据，绝不含报告正文）。
type AnalysisOutboxItem struct {
	ID           string
	JobID        string
	Kind         string
	Code         string
	ReportDigest string
	Attempt      int
	LeaseToken   string
	CreatedAt    time.Time
}

// outboxBackoff 按当前尝试次数返回指数退避（1m / 2m / 4m / 8m）。
func analysisOutboxBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Minute << (attempt - 1)
	if d > 8*time.Minute {
		return 8 * time.Minute
	}
	return d
}

// sweepAnalysisOutboxTx 在 analysisTx 写锁内执行有界终态收尾（BRIEF-20261208 v2 §2-D + §13）：
//  1. 超过 24h 的 PENDING 与已过期 SENDING → BLOCKED (expired_before_delivery)；
//     绝不清理尚在有效租约内的 SENDING；
//  2. 第 5 次尝试后崩溃且租约已过期的 SENDING（attempt >= 5）→ BLOCKED
//     (delivery_unconfirmed_after_max_attempts)，绝不触发第 6 次发送。
//
// 清扫不依赖 notifier 是否已配置、不发网络请求、不增加 attempt。
func sweepAnalysisOutboxTx(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
	nowStr := fmtTime(now)
	cutoffStr := fmtTime(now.Add(-AnalysisOutboxMaxAge))
	var total int64

	// 1. >24h 历史旧行（覆盖 PENDING 与已过期 SENDING，不碰有效租约 SENDING）
	res1, err := tx.ExecContext(ctx, `UPDATE analysis_outbox
		SET status=?, lease_token='', lease_until=NULL, last_error='expired_before_delivery'
		WHERE id IN (
			SELECT id FROM analysis_outbox
			WHERE created_at < ?
			  AND (status=? OR (status=? AND lease_until IS NOT NULL AND lease_until < ?))
			LIMIT ?
		)`,
		rules.EventBlocked, cutoffStr, rules.EventPending, rules.EventSending, nowStr, sweepBatch)
	if err != nil {
		return 0, fmt.Errorf("store: sweep old analysis_outbox: %w", err)
	}
	n1, _ := res1.RowsAffected()
	total += n1

	// 2. 第 5 次发送崩溃后租约过期的 SENDING → BLOCKED（绝不第 6 次发送）
	res2, err := tx.ExecContext(ctx, `UPDATE analysis_outbox
		SET status=?, lease_token='', lease_until=NULL, last_error='delivery_unconfirmed_after_max_attempts'
		WHERE id IN (
			SELECT id FROM analysis_outbox
			WHERE status=? AND lease_until IS NOT NULL AND lease_until < ? AND attempt >= ?
			LIMIT ?
		)`,
		rules.EventBlocked, rules.EventSending, nowStr, AnalysisOutboxMaxAttempts, sweepBatch)
	if err != nil {
		return total, fmt.Errorf("store: sweep max-attempt analysis_outbox: %w", err)
	}
	n2, _ := res2.RowsAffected()
	total += n2
	return total, nil
}

// SweepAnalysisOutbox 独立运行有界终态清扫（即使 notifier 未配置也可安全收尾）。
func (s *Store) SweepAnalysisOutbox(ctx context.Context) (int64, error) {
	var n int64
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		n, err = sweepAnalysisOutboxTx(ctx, tx, s.clock())
		return err
	})
	return n, err
}

// ClaimDueAnalysisOutbox 原子领取一条可投递的报告就绪通知（含过期 SENDING 崩溃恢复）。
// 调用前应由上层确认 notifier 已配置（Noop 不得调用本方法）。无到期项返回 nil, nil。
func (s *Store) ClaimDueAnalysisOutbox(ctx context.Context) (*AnalysisOutboxItem, error) {
	token, err := rules.NewID()
	if err != nil {
		return nil, fmt.Errorf("store: outbox lease token: %w", err)
	}
	var item *AnalysisOutboxItem
	err = s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		nowStr := fmtTime(now)
		cutoffStr := fmtTime(now.Add(-AnalysisOutboxMaxAge))
		untilStr := fmtTime(now.Add(AnalysisOutboxLease))

		if _, err := sweepAnalysisOutboxTx(ctx, tx, now); err != nil {
			return err
		}

		var id, jobID, kind, code, digest, createdStr string
		var attempt int
		err := tx.QueryRowContext(ctx, `SELECT o.id, o.job_id, j.kind, j.code, o.report_digest, o.attempt, o.created_at
			FROM analysis_outbox o
			JOIN analysis_jobs j ON j.id = o.job_id
			WHERE o.created_at >= ?
			  AND o.attempt < ?
			  AND (
			    (o.status = ? AND (o.lease_until IS NULL OR o.lease_until <= ?))
			    OR
			    (o.status = ? AND o.lease_until IS NOT NULL AND o.lease_until < ?)
			  )
			ORDER BY o.created_at ASC
			LIMIT 1`,
			cutoffStr, AnalysisOutboxMaxAttempts,
			rules.EventPending, nowStr,
			rules.EventSending, nowStr).
			Scan(&id, &jobID, &kind, &code, &digest, &attempt, &createdStr)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: pick analysis_outbox: %w", err)
		}

		res, err := tx.ExecContext(ctx, `UPDATE analysis_outbox
			SET status=?, lease_token=?, lease_until=?, attempt=attempt+1
			WHERE id=?
			  AND attempt < ?
			  AND (
			    (status = ? AND (lease_until IS NULL OR lease_until <= ?))
			    OR
			    (status = ? AND lease_until IS NOT NULL AND lease_until < ?)
			  )`,
			rules.EventSending, token, untilStr, id,
			AnalysisOutboxMaxAttempts,
			rules.EventPending, nowStr,
			rules.EventSending, nowStr)
		if err != nil {
			return fmt.Errorf("store: claim analysis_outbox: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		createdAt, _ := parseTime(createdStr)
		item = &AnalysisOutboxItem{
			ID:           id,
			JobID:        jobID,
			Kind:         kind,
			Code:         code,
			ReportDigest: digest,
			Attempt:      attempt + 1,
			LeaseToken:   token,
			CreatedAt:    createdAt,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return item, nil
}

// CompleteAnalysisOutbox 以 lease_token 围栏标记已投递（旧/失效 token 返回 ErrAnalysisStale）。
func (s *Store) CompleteAnalysisOutbox(ctx context.Context, id, leaseToken string) error {
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		res, err := tx.ExecContext(ctx, `UPDATE analysis_outbox
			SET status=?, delivered_at=?, lease_token='', lease_until=NULL, last_error=''
			WHERE id=? AND status=? AND lease_token=?`,
			rules.EventDelivered, nowStr, id, rules.EventSending, leaseToken)
		if err != nil {
			return fmt.Errorf("store: complete analysis_outbox: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrAnalysisStale
		}
		return nil
	})
}

// FailAnalysisOutbox 以 lease_token 围栏记录发送失败：未达上限回 PENDING 并设退避，
// 达 5 次置 BLOCKED。旧/失效 token 返回 ErrAnalysisStale。
func (s *Store) FailAnalysisOutbox(ctx context.Context, id, leaseToken string, attempt int, reason string) error {
	reason = truncateErr(reason)
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		var res sql.Result
		var err error
		if attempt >= AnalysisOutboxMaxAttempts {
			res, err = tx.ExecContext(ctx, `UPDATE analysis_outbox
				SET status=?, lease_token='', lease_until=NULL, last_error=?
				WHERE id=? AND status=? AND lease_token=?`,
				rules.EventBlocked, reason, id, rules.EventSending, leaseToken)
		} else {
			nextDue := fmtTime(now.Add(analysisOutboxBackoff(attempt)))
			res, err = tx.ExecContext(ctx, `UPDATE analysis_outbox
				SET status=?, lease_token='', lease_until=?, last_error=?
				WHERE id=? AND status=? AND lease_token=?`,
				rules.EventPending, nextDue, reason, id, rules.EventSending, leaseToken)
		}
		if err != nil {
			return fmt.Errorf("store: fail analysis_outbox: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrAnalysisStale
		}
		return nil
	})
}
