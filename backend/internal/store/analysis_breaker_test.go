package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func seedQueuedJob(t *testing.T, s *Store, id string, now time.Time) {
	t.Helper()
	j := AnalysisJob{
		ID:            id,
		Kind:          "daily_report",
		Market:        "US",
		Code:          "US.AAPL",
		SchemaVersion: 1,
		PromptVersion: "daily_report/v1",
		MaxAttempts:   2,
		CreatedAt:     now,
		AsOf:          now,
		Deadline:      now.Add(24 * time.Hour),
		InputKey:      "inputs/" + id + ".json",
		InputDigest:   "d",
		InputBytes:    10,
	}
	if err := s.CreateAnalysisJob(context.Background(), j); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// 验收（BRIEF-20261207 v2 §2.1-E）：
//   - quota_exhausted → 任务直接 failed 不再重入队，写持久熔断（重启保留），6h 后自动解除；
//   - auth_expired → 直接 failed，强制人工 Resume 才解除；
//   - 迟到/旧租约的 Fail 返回 ErrAnalysisStale，绝不触发全局熔断；
//   - Resume 绝不清零当日领取预留计数。
func TestAnalysisCircuitBreakerAndPersistence(t *testing.T) {
	ctx := context.Background()
	s, path := openTemp(t)
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC) // SGT 09:00，确保 +10h 仍在同一 UTC+8 自然日内
	s.SetClock(func() time.Time { return now })
	exec := Executor{ID: "sm-exec", Cred: "cred1"}

	seedQueuedJob(t, s, "j1", now)
	seedQueuedJob(t, s, "j2", now)
	j1, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
	if err != nil || j1 == nil || j1.ID != "j1" {
		t.Fatalf("claim j1: %v %v", j1, err)
	}

	// 旧租约/错误凭据调用 Fail(quota_exhausted) → ErrAnalysisStale，不得触发熔断
	if err := s.FailAnalysisJobWithKind(ctx, j1.ID, exec, "wrong-lease", j1.Version, "quota", "quota_exhausted", 6*time.Hour); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("旧租约应 ErrAnalysisStale, got %v", err)
	}
	st, err := s.GetAnalysisExecutorState(ctx)
	if err != nil || st.Paused {
		t.Fatalf("stale fail 不得触发熔断: %+v err=%v", st, err)
	}

	// 合法租约上报 quota_exhausted → 任务直接 failed（不回 queued），全局暂停 6h
	if err := s.FailAnalysisJobWithKind(ctx, j1.ID, exec, j1.LeaseToken, j1.Version, "rate limit hit", "quota_exhausted", 6*time.Hour); err != nil {
		t.Fatalf("fail quota: %v", err)
	}
	got1, err := s.GetAnalysisJob(ctx, "j1")
	if err != nil || got1.Status != AnalysisFailed {
		t.Fatalf("quota_exhausted 任务应直接 failed 不再重入队, got %+v err=%v", got1, err)
	}
	// 熔断期间不能再领 j2
	if j2, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute); err != nil || j2 != nil {
		t.Fatalf("熔断期不得领取新任务, got %v err=%v", j2, err)
	}

	// 模拟重启（重新 Open 同库）：熔断与当日计数必须存活
	_ = s.Close()
	s2, err := Open(path, testLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.SetClock(func() time.Time { return now.Add(time.Hour) })
	st2, err := s2.GetAnalysisExecutorState(ctx)
	if err != nil || !st2.Paused || st2.PauseReason != "quota_exhausted" || st2.DailyClaimsUsed != 1 {
		t.Fatalf("重启后熔断与计数应保留: %+v err=%v", st2, err)
	}
	if j2, err := s2.ClaimAnalysisJob(ctx, exec, 2*time.Minute); err != nil || j2 != nil {
		t.Fatalf("重启后未满冷却期仍应拒绝领取: %v %v", j2, err)
	}

	// 6 小时冷却到期后自动恢复领取 j2
	s2.SetClock(func() time.Time { return now.Add(6 * time.Hour) })
	j2, err := s2.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
	if err != nil || j2 == nil || j2.ID != "j2" {
		t.Fatalf("冷却到期应恢复领取 j2: %v %v", j2, err)
	}

	// auth_expired → 强制人工恢复（即使过了 24h 也不自动解除）
	if err := s2.FailAnalysisJobWithKind(ctx, j2.ID, exec, j2.LeaseToken, j2.Version, "token expired", "auth_expired", 0); err != nil {
		t.Fatalf("fail auth: %v", err)
	}
	seedQueuedJob(t, s2, "j3", now.Add(6*time.Hour))
	s2.SetClock(func() time.Time { return now.Add(10 * time.Hour) })
	if j3, err := s2.ClaimAnalysisJob(ctx, exec, 2*time.Minute); err != nil || j3 != nil {
		t.Fatalf("auth_expired 不得自动解除: %v %v", j3, err)
	}
	st3, err := s2.GetAnalysisExecutorState(ctx)
	if err != nil || !st3.Paused || !st3.RequiresManualResume || st3.DailyClaimsUsed != 2 {
		t.Fatalf("auth_expired 状态不符: %+v err=%v", st3, err)
	}

	// 管理员 Resume：解除暂停但绝不重置当日已用次数
	if err := s2.ResumeAnalysisExecutor(ctx, "re-logged in"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	st4, err := s2.GetAnalysisExecutorState(ctx)
	if err != nil || st4.Paused || st4.DailyClaimsUsed != 2 {
		t.Fatalf("resume 应解除暂停且保留当日计数 2: %+v err=%v", st4, err)
	}
	j3, err := s2.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
	if err != nil || j3 == nil || j3.ID != "j3" {
		t.Fatalf("resume 后应可领取 j3: %v %v", j3, err)
	}
}

// 验收（BRIEF-20261207 v2 §2.1-E）：每日 10 次领取预留上限（含重试与失败，不退还，跨 UTC+8 自然日重置）。
func TestAnalysisDailyClaimLimit(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	// 2026-12-07 23:50 +08 = 15:50 UTC
	now := time.Date(2026, 12, 7, 15, 50, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	exec := Executor{ID: "sm-exec", Cred: "cred1"}

	// 创建 6 个任务，每个允许 2 次尝试（总计 12 次），每日上限 10 应在第 11 次截断
	for i := 0; i < 6; i++ {
		seedQueuedJob(t, s, fmt.Sprintf("d%d", i), now)
	}
	claimed := 0
	for i := 0; i < 12; i++ {
		j, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
		if err != nil {
			t.Fatalf("#%d claim err: %v", i, err)
		}
		if j == nil {
			break
		}
		claimed++
		// 上报 transient 失败（不退还预留计数）
		if err := s.FailAnalysisJobWithKind(ctx, j.ID, exec, j.LeaseToken, j.Version, "transient err", "transient", 0); err != nil {
			t.Fatalf("#%d fail err: %v", i, err)
		}
	}
	if claimed != DefaultDailyClaimLimit {
		t.Fatalf("每日上限应为 %d，实际领取 %d", DefaultDailyClaimLimit, claimed)
	}
	st, err := s.GetAnalysisExecutorState(ctx)
	if err != nil || st.DailyClaimsUsed != DefaultDailyClaimLimit || st.DailyDay != "2026-12-07" {
		t.Fatalf("预算快照异常: %+v err=%v", st, err)
	}

	// 推进 15 分钟跨过 UTC+8 零点（2026-12-08 00:05 +08）→ 新自然日可继续领取
	s.SetClock(func() time.Time { return now.Add(15 * time.Minute) })
	j, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
	if err != nil || j == nil {
		t.Fatalf("跨 UTC+8 新自然日应恢复领取: %v %v", j, err)
	}
	stNext, _ := s.GetAnalysisExecutorState(ctx)
	if stNext.DailyDay != "2026-12-08" || stNext.DailyClaimsUsed != 1 {
		t.Fatalf("新自然日计数应为 1: %+v", stNext)
	}
}

// 回归 F1（Codex 复审 bd24318）：时间已过期但尚未被重领的租约、已重领的旧租约、
// 以及已超任务 deadline 的租约，调用 Fail 必须返回 ErrAnalysisStale，绝不改任务
// 状态，也绝不触发全局熔断。
func TestExpiredLeaseOrDeadlineCannotFailOrTripBreaker(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"quota_exhausted", "auth_expired", "transient"} {
		t.Run("expired_unclaimed_"+kind, func(t *testing.T) {
			s, _ := openTemp(t)
			now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
			s.SetClock(func() time.Time { return now })
			seedQueuedJob(t, s, "exp1", now)
			e := Executor{ID: "sm-exec", Cred: "cred1"}
			j, err := s.ClaimAnalysisJob(ctx, e, 2*time.Minute)
			if err != nil || j == nil {
				t.Fatalf("claim: %v", err)
			}
			// 推进到租约过期后 1 秒，且尚未被任何人重新领取
			now = now.Add(2*time.Minute + time.Second)
			err = s.FailAnalysisJobWithKind(ctx, j.ID, e, j.LeaseToken, j.Version, "late fail", kind, 6*time.Hour)
			if !errors.Is(err, ErrAnalysisStale) {
				t.Fatalf("过期租约 Fail(%s) 应 ErrAnalysisStale, got %v", kind, err)
			}
			st, _ := s.GetAnalysisExecutorState(ctx)
			if st.Paused {
				t.Fatalf("过期租约 Fail(%s) 不得触发全局熔断: %+v", kind, st)
			}
			// 任务尚未被篡改为 failed，仍可被正常重领
			j2, err := s.ClaimAnalysisJob(ctx, e, 2*time.Minute)
			if err != nil || j2 == nil || j2.ID != "exp1" || j2.Attempt != 2 {
				t.Fatalf("过期任务应仍可被重领为 attempt=2: %+v err=%v", j2, err)
			}
			// 已重领后，旧租约同样无法触发熔断
			if err := s.FailAnalysisJobWithKind(ctx, j.ID, e, j.LeaseToken, j.Version, "stale after reclaim", kind, 6*time.Hour); !errors.Is(err, ErrAnalysisStale) {
				t.Fatalf("已重领后的旧租约应 ErrAnalysisStale, got %v", err)
			}
			if st2, _ := s.GetAnalysisExecutorState(ctx); st2.Paused {
				t.Fatalf("已重领后的旧租约不得触发熔断: %+v", st2)
			}
		})
	}

	t.Run("past_deadline_boundary", func(t *testing.T) {
		s, _ := openTemp(t)
		now := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
		s.SetClock(func() time.Time { return now })
		// deadline 恰好在 2 分钟后（等于 lease_until）
		jIn := AnalysisJob{
			ID: "dl1", Kind: "daily_report", Market: "US", Code: "US.AAPL",
			SchemaVersion: 1, PromptVersion: "daily_report/v1", MaxAttempts: 2,
			CreatedAt: now, AsOf: now, Deadline: now.Add(2 * time.Minute),
			InputKey: "inputs/dl1.json", InputDigest: "d", InputBytes: 10,
		}
		if err := s.CreateAnalysisJob(ctx, jIn); err != nil {
			t.Fatal(err)
		}
		e := Executor{ID: "sm-exec", Cred: "cred1"}
		j, err := s.ClaimAnalysisJob(ctx, e, 2*time.Minute)
		if err != nil || j == nil {
			t.Fatalf("claim: %v", err)
		}
		// 恰好到达 deadline（now == deadline）：与 CompleteAnalysisJob 一致（deadline <= nowStr 拒绝）
		now = now.Add(2 * time.Minute)
		if err := s.FailAnalysisJobWithKind(ctx, j.ID, e, j.LeaseToken, j.Version, "at deadline", "auth_expired", 0); !errors.Is(err, ErrAnalysisStale) {
			t.Fatalf("到达 deadline 时 Fail 应 ErrAnalysisStale, got %v", err)
		}
		if st, _ := s.GetAnalysisExecutorState(ctx); st.Paused {
			t.Fatalf("超 deadline 不得触发熔断: %+v", st)
		}
	})
}
