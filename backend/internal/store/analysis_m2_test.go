package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

func seedKindJob(t *testing.T, s *Store, id, kind, code, tradingDate string, now time.Time, deadline time.Time) {
	t.Helper()
	j := AnalysisJob{
		ID: id, Kind: kind, Market: "US", Code: code, TradingDate: tradingDate,
		SchemaVersion: 1, PromptVersion: kind + "/v1", MaxAttempts: 2,
		CreatedAt: now, AsOf: now, Deadline: deadline,
		InputKey: "inputs/" + id + ".json", InputDigest: "d", InputBytes: 10,
	}
	if err := s.CreateAnalysisJob(context.Background(), j); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// 验收（BRIEF-20261208 v2 §8）：
//   - 按 kind 租约：daily_report=2m、daily_baseline=5m、未知 kind 绝不被领；
//   - 前面 deadline 不足 5m 的 baseline 不阻塞后面仍可完成的 report；
//   - 跨 kind 全局并发 1；迟到 fail/complete 均拒绝。
func TestClaimAnalysisJobByKindMixedQueueAndConcurrency(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	exec := Executor{ID: "sm-exec", Cred: "cred1"}
	leases := map[string]time.Duration{
		"daily_report":   2 * time.Minute,
		"daily_baseline": 5 * time.Minute,
	}

	// 1. 未知 kind 绝不被领
	seedKindJob(t, s, "unk1", "market_scan", "US.AAPL", "", now, now.Add(time.Hour))
	if j, err := s.ClaimAnalysisJobByKind(ctx, exec, leases); err != nil || j != nil {
		t.Fatalf("未知 kind 不得被领取: %+v err=%v", j, err)
	}

	// 2. 前面 baseline 仅剩 3m（<5m），后面 report 剩 3m（>=2m）：不得被 baseline 挡住
	seedKindJob(t, s, "b-short", "daily_baseline", "US.PORTFOLIO", "", now, now.Add(3*time.Minute))
	seedKindJob(t, s, "r-ok", "daily_report", "US.AAPL", "", now.Add(time.Second), now.Add(3*time.Minute))
	j1, err := s.ClaimAnalysisJobByKind(ctx, exec, leases)
	if err != nil || j1 == nil || j1.ID != "r-ok" {
		t.Fatalf("应跳过期限不足的 baseline 并领出 r-ok: %+v err=%v", j1, err)
	}
	if got := j1.LeaseUntil.Sub(now); got != 2*time.Minute {
		t.Fatalf("daily_report 租约应为 2m, got %s", got)
	}

	// 3. 跨 kind 全局并发 1：r-ok 租约未过期时，即使有合法 baseline 也绝不能领
	seedKindJob(t, s, "b-ok", "daily_baseline", "US.PORTFOLIO", "", now.Add(2*time.Second), now.Add(30*time.Minute))
	if j, err := s.ClaimAnalysisJobByKind(ctx, exec, leases); err != nil || j != nil {
		t.Fatalf("全局并发 1 应阻止在 report 运行时领 baseline: %+v err=%v", j, err)
	}

	// 完成 r-ok 后领取 b-ok → 应获得 5m 租约
	if err := s.CompleteAnalysisJob(ctx, j1.ID, exec, j1.LeaseToken, j1.Version, "reports/r.json", "dig", 10); err != nil {
		t.Fatal(err)
	}
	j2, err := s.ClaimAnalysisJobByKind(ctx, exec, leases)
	if err != nil || j2 == nil || j2.ID != "b-ok" {
		t.Fatalf("应领出 b-ok: %+v err=%v", j2, err)
	}
	if got := j2.LeaseUntil.Sub(now); got != 5*time.Minute {
		t.Fatalf("daily_baseline 租约应为 5m, got %s", got)
	}
	// 反向并发 1：baseline 跑着时不得领新的 daily_report
	seedKindJob(t, s, "r-2", "daily_report", "US.MSFT", "", now.Add(3*time.Second), now.Add(30*time.Minute))
	if j, err := s.ClaimAnalysisJobByKind(ctx, exec, leases); err != nil || j != nil {
		t.Fatalf("全局并发 1 应阻止在 baseline 运行时领 report: %+v err=%v", j, err)
	}
	// 推进到 5m+1s（租约过期）：迟到 complete/fail 均拒绝
	now = now.Add(5*time.Minute + time.Second)
	if err := s.CompleteAnalysisJob(ctx, j2.ID, exec, j2.LeaseToken, j2.Version, "reports/b.json", "dig", 10); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("baseline 过期 complete 应 stale, got %v", err)
	}
	if err := s.FailAnalysisJobWithKind(ctx, j2.ID, exec, j2.LeaseToken, j2.Version, "late", "quota_exhausted", 6*time.Hour); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("baseline 过期 fail 应 stale, got %v", err)
	}
}

// 验收（BRIEF-20261208 v2 §8 R1）：协调回滚兼容性回归。
// 合成库同时含 queued、leased、completed 三类 daily_baseline 与一条 queued daily_report；
// 执行 TerminateOpenBaselineJobs 后，旧 M1 无 kind 过滤的 ClaimAnalysisJob 绝不再返回
// 任何 baseline，completed 报告仍可读，daily_report 仍可领，旧租约回传被拒。
func TestRollbackTerminateOpenBaselineJobsOldM1Compatibility(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	exec := Executor{ID: "sm-exec", Cred: "cred1"}
	leases := map[string]time.Duration{"daily_report": 2 * time.Minute, "daily_baseline": 5 * time.Minute}

	seedKindJob(t, s, "b-done", "daily_baseline", "US.PORTFOLIO", "2026-12-07", now, now.Add(time.Hour))
	doneClaim, _ := s.ClaimAnalysisJobByKind(ctx, exec, leases)
	if err := s.CompleteAnalysisJob(ctx, doneClaim.ID, exec, doneClaim.LeaseToken, doneClaim.Version, "reports/done.json", "dig-done", 42); err != nil {
		t.Fatal(err)
	}

	seedKindJob(t, s, "b-leased", "daily_baseline", "US.PORTFOLIO", "2026-12-08", now, now.Add(time.Hour))
	leasedClaim, _ := s.ClaimAnalysisJobByKind(ctx, exec, leases)
	seedKindJob(t, s, "b-queued", "daily_baseline", "US.PORTFOLIO", "", now, now.Add(time.Hour))
	seedKindJob(t, s, "r-queued", "daily_report", "US.AAPL", "", now, now.Add(time.Hour))

	// 执行回滚维护事务：终态化所有开放 baseline（queued + leased）
	n, err := s.TerminateOpenBaselineJobs(ctx, "rollback_m2")
	if err != nil || n != 2 {
		t.Fatalf("应终态化 2 条开放 baseline: n=%d err=%v", n, err)
	}

	// 旧 M1 无 kind 过滤的 ClaimAnalysisJob 只能领出 daily_report，绝不返回 baseline
	j1, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
	if err != nil || j1 == nil || j1.ID != "r-queued" {
		t.Fatalf("旧 M1 应领出 daily_report r-queued, got %+v err=%v", j1, err)
	}
	// 完成 r-queued 后再领应为空（无任何 baseline 被领出）
	_ = s.CompleteAnalysisJob(ctx, j1.ID, exec, j1.LeaseToken, j1.Version, "reports/r.json", "dig-r", 10)
	if j2, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute); err != nil || j2 != nil {
		t.Fatalf("旧 M1 不得再领出任何 baseline: %+v err=%v", j2, err)
	}

	// completed baseline 历史元数据与报告键完好保留
	doneRow, err := s.GetAnalysisJob(ctx, "b-done")
	if err != nil || doneRow.Status != AnalysisCompleted || doneRow.ReportKey != "reports/done.json" {
		t.Fatalf("completed baseline 应保留可读: %+v err=%v", doneRow, err)
	}
	// 原 leased baseline 的旧 token/version 回传被拒
	if err := s.CompleteAnalysisJob(ctx, leasedClaim.ID, exec, leasedClaim.LeaseToken, leasedClaim.Version, "reports/x.json", "dx", 10); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("旧 leased baseline 回传应 ErrAnalysisStale, got %v", err)
	}
}

// 验收（BRIEF-20261208 v2 §8 R3 + §13 终态边界补充）：
//   - 过期 SENDING 崩溃恢复、旧 token ack 拒绝、发送后丢失 DB ack 重试；
//   - 第 5 次 SENDING 崩溃租约过期后转 BLOCKED（delivery_unconfirmed_after_max_attempts），
//     绝不启动第 6 次发送；尚有效的第 5 次租约不被提前清理；
//   - >24h 的 PENDING 与过期 SENDING 均转 BLOCKED（expired_before_delivery）不发送；
//   - Sweep 不增加 attempt。
func TestAnalysisOutboxStateMachineAndTerminalBoundaries(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	exec := Executor{ID: "sm-exec", Cred: "cred1"}

	createCompleted := func(id string, at time.Time) {
		t.Helper()
		s.SetClock(func() time.Time { return at })
		seedKindJob(t, s, id, "daily_report", "US.AAPL", "", at, at.Add(time.Hour))
		c, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
		if err != nil || c == nil {
			t.Fatalf("claim %s: %v", id, err)
		}
		if err := s.CompleteAnalysisJob(ctx, c.ID, exec, c.LeaseToken, c.Version, "reports/"+id+".json", "dig-"+id, 10); err != nil {
			t.Fatalf("complete %s: %v", id, err)
		}
	}

	// 1. 模拟崩溃恢复 + 旧 token 围栏 + 第 5 次崩溃后终态 BLOCKED（无第 6 次）
	createCompleted("ob-5", now)
	var prevTok string
	for attempt := 1; attempt <= 4; attempt++ {
		item, err := s.ClaimDueAnalysisOutbox(ctx)
		if err != nil || item == nil || item.Attempt != attempt {
			t.Fatalf("attempt %d claim: %+v err=%v", attempt, item, err)
		}
		if prevTok != "" {
			// 旧 token ack 必须被拒绝
			if err := s.CompleteAnalysisOutbox(ctx, item.ID, prevTok); !errors.Is(err, ErrAnalysisStale) {
				t.Fatalf("旧 token complete 应 stale, got %v", err)
			}
		}
		prevTok = item.LeaseToken
		// 模拟发送时崩溃（不调 Complete/Fail），推进 31 秒使 SENDING 租约过期
		now = now.Add(31 * time.Second)
		s.SetClock(func() time.Time { return now })
	}
	// 第 5 次领取
	item5, err := s.ClaimDueAnalysisOutbox(ctx)
	if err != nil || item5 == nil || item5.Attempt != 5 {
		t.Fatalf("attempt 5 claim: %+v err=%v", item5, err)
	}
	// 尚在有效租约内（+10s）：Sweep 绝不得提前清理
	now = now.Add(10 * time.Second)
	s.SetClock(func() time.Time { return now })
	if n, err := s.SweepAnalysisOutbox(ctx); err != nil || n != 0 {
		t.Fatalf("有效第 5 次租约不得被提前清理: n=%d err=%v", n, err)
	}
	// 租约过期（再 +25s，共 35s > 30s）：Sweep 将其转 BLOCKED，绝无第 6 次发送，attempt 保持 5
	now = now.Add(25 * time.Second)
	s.SetClock(func() time.Time { return now })
	if n, err := s.SweepAnalysisOutbox(ctx); err != nil || n != 1 {
		t.Fatalf("过期第 5 次 SENDING 应转 BLOCKED: n=%d err=%v", n, err)
	}
	if item6, err := s.ClaimDueAnalysisOutbox(ctx); err != nil || item6 != nil {
		t.Fatalf("绝不得发生第 6 次领取: %+v err=%v", item6, err)
	}
	if err := s.CompleteAnalysisOutbox(ctx, item5.ID, item5.LeaseToken); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("已 BLOCKED 后旧 token ack 应 stale, got %v", err)
	}
	var stStr, lastErr string
	var att int
	if err := s.adb.QueryRow(`SELECT status, attempt, last_error FROM analysis_outbox WHERE id=?`, item5.ID).Scan(&stStr, &att, &lastErr); err != nil {
		t.Fatal(err)
	}
	if stStr != rules.EventBlocked || att != 5 || lastErr != "delivery_unconfirmed_after_max_attempts" {
		t.Fatalf("末次崩溃终态不符: status=%s attempt=%d err=%q", stStr, att, lastErr)
	}

	// 2. >24h 的 PENDING 与过期 SENDING 均在 Sweep 后转 BLOCKED/expired_before_delivery，不消耗 attempt，不发送
	s.SetDailyClaimLimit(100)
	base := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	createCompleted("old-send", base)
	createCompleted("old-pend", base.Add(time.Second))
	// 把最早创建的 old-send 领走进入 SENDING（attempt=1），old-pend 保持 PENDING（attempt=0）
	s.SetClock(func() time.Time { return base.Add(2 * time.Second) })
	oldSendItem, err := s.ClaimDueAnalysisOutbox(ctx)
	if err != nil || oldSendItem == nil || oldSendItem.JobID != "old-send" {
		t.Fatalf("claim old-send: %+v err=%v", oldSendItem, err)
	}
	// 推进 25 小时
	s.SetClock(func() time.Time { return base.Add(25 * time.Hour) })
	if n, err := s.SweepAnalysisOutbox(ctx); err != nil || n != 2 {
		t.Fatalf(">24h 的 PENDING 与过期 SENDING 均应转 BLOCKED: n=%d err=%v", n, err)
	}
	if next, err := s.ClaimDueAnalysisOutbox(ctx); err != nil || next != nil {
		t.Fatalf("超 24h 行不得再发送: %+v err=%v", next, err)
	}
	var oldPendAtt int
	var oldPendErr string
	_ = s.adb.QueryRow(`SELECT attempt, last_error FROM analysis_outbox WHERE job_id='old-pend'`).Scan(&oldPendAtt, &oldPendErr)
	if oldPendAtt != 0 || oldPendErr != "expired_before_delivery" {
		t.Fatalf("超龄 PENDING 清扫不得增加 attempt: att=%d err=%q", oldPendAtt, oldPendErr)
	}
}
