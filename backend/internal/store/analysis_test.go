package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

func mkJob(id, code string, now time.Time, deadlineIn time.Duration) AnalysisJob {
	return AnalysisJob{
		ID: id, Kind: "daily_report", Market: "US", Code: code, SchemaVersion: 1, PromptVersion: "daily_report/v1",
		MaxAttempts: 2, CreatedAt: now, AsOf: now, Deadline: now.Add(deadlineIn),
		InputKey: "inputs/" + id + ".json", InputDigest: "d", InputBytes: 10,
	}
}

const uuidA = "11111111-1111-4111-8111-111111111111"
const uuidB = "22222222-2222-4222-8222-222222222222"

var (
	e1 = Executor{ID: "e1", Cred: "c1"}
	e2 = Executor{ID: "e2", Cred: "c2"}
)

// at 把 store 时钟固定到 t（分析路径的期限/租约判定在事务内读该时钟）。
func at(s *Store, t time.Time) { s.SetClock(func() time.Time { return t }) }

// 领取是原子 CAS：双执行器并发只能有一个拿到有效租约（Brief §7 条款 1）。
func TestClaimIsAtomicAcrossExecutors(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, now)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidA, "US.AAPL", now, time.Hour)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := 0
	for _, exec := range []Executor{e1, e2, e1, e2} {
		wg.Add(1)
		go func(exec Executor) {
			defer wg.Done()
			for i := 0; i < 20; i++ { // 忙则重试：50 ms busy_timeout 下并发可能返回 ErrAnalysisBusy
				j, err := s.ClaimAnalysisJob(ctx, exec, 2*time.Minute)
				if errors.Is(err, ErrAnalysisBusy) {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if j != nil {
					mu.Lock()
					got++
					mu.Unlock()
				}
				return
			}
		}(exec)
	}
	wg.Wait()
	if got != 1 {
		t.Fatalf("并发领取应恰好 1 个成功，got %d", got)
	}
	j, _ := s.GetAnalysisJob(ctx, uuidA)
	if j.Status != AnalysisLeased || j.Attempt != 1 || j.Version != 2 || j.LeaseToken == "" || j.ExecutorCred == "" {
		t.Fatalf("领取后状态错误: %+v", j)
	}
}

// 并发 1：一个有效租约存在时，第二条任务不可领取；租约过期后可领取。
func TestClaimConcurrencyOne(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, now)
	for _, id := range []string{uuidA, uuidB} {
		if err := s.CreateAnalysisJob(ctx, mkJob(id, "US.AAPL", now, time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	j1, err := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	if err != nil || j1 == nil {
		t.Fatalf("首领取失败: %v %v", err, j1)
	}
	at(s, now.Add(time.Minute))
	j2, err := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	if err != nil || j2 != nil {
		t.Fatalf("并发 1 应阻止第二次领取: %v %v", err, j2)
	}
	at(s, now.Add(3*time.Minute)) // 租约过期
	j3, err := s.ClaimAnalysisJob(ctx, e2, 2*time.Minute)
	if err != nil || j3 == nil {
		t.Fatalf("租约过期后应可领取: %v", err)
	}
}

// 旧租约完成被拒；身份/凭据不匹配被拒；新租约完成成功；同租约同摘要幂等；
// 同租约不同摘要冲突；重复完成不重复建立出站。
func TestCompleteRequiresCurrentLease(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, now)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidA, "US.AAPL", now, time.Hour)); err != nil {
		t.Fatal(err)
	}
	old, _ := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	at(s, now.Add(3*time.Minute))
	cur, err := s.ClaimAnalysisJob(ctx, e2, 2*time.Minute)
	if err != nil || cur == nil {
		t.Fatalf("第二次领取失败: %v", err)
	}
	at(s, now.Add(4*time.Minute))
	if err := s.CompleteAnalysisJob(ctx, uuidA, e1, old.LeaseToken, old.Version, "reports/x.json", "dig1", 1); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("旧租约完成应 ErrAnalysisStale，got %v", err)
	}
	if err := s.CompleteAnalysisJob(ctx, uuidA, Executor{ID: "e9", Cred: "c2"}, cur.LeaseToken, cur.Version, "reports/x.json", "dig1", 1); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("执行器 ID 不匹配应 ErrAnalysisStale，got %v", err)
	}
	// 同 ID、不同凭据指纹（token 已轮换）→ 拒（R2）
	if err := s.CompleteAnalysisJob(ctx, uuidA, Executor{ID: "e2", Cred: "rotated"}, cur.LeaseToken, cur.Version, "reports/x.json", "dig1", 1); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("凭据指纹不匹配应 ErrAnalysisStale，got %v", err)
	}
	if err := s.CompleteAnalysisJob(ctx, uuidA, e2, cur.LeaseToken, cur.Version, "reports/x.json", "dig1", 1); err != nil {
		t.Fatalf("当前租约完成应成功: %v", err)
	}
	if err := s.CompleteAnalysisJob(ctx, uuidA, e2, cur.LeaseToken, cur.Version, "reports/x.json", "dig1", 1); err != nil {
		t.Fatalf("同租约同摘要应幂等: %v", err)
	}
	if err := s.CompleteAnalysisJob(ctx, uuidA, e2, cur.LeaseToken, cur.Version, "reports/y.json", "dig2", 1); !errors.Is(err, ErrAnalysisConflict) {
		t.Fatalf("同租约不同摘要应冲突，got %v", err)
	}
	j, _ := s.GetAnalysisJob(ctx, uuidA)
	if j.Status != AnalysisCompleted || j.ReportDigest != "dig1" {
		t.Fatalf("完成后状态错误: %+v", j)
	}
	p, sd, b, err := s.AnalysisOutboxOpenCount(ctx)
	if err != nil || p != 1 || sd != 0 || b != 0 {
		t.Fatalf("完成应同事务插入 1 条 PENDING 出站: %d %d %d %v", p, sd, b, err)
	}
}

// 期限边界：领取要求 now+lease<=deadline；完成要求 now<deadline；期限后拒绝
// 即使租约形式有效；重启（新 Store 实例）不重置次数与期限。
func TestDeadlineAndAttemptBudget(t *testing.T) {
	s, path := openTemp(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, now)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidA, "US.AAPL", now, 5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	at(s, now.Add(3*time.Minute+30*time.Second)) // now+2min > deadline
	if j, err := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute); err != nil || j != nil {
		t.Fatalf("期限内容纳不了一次执行时不得领取: %v %v", err, j)
	}
	at(s, now.Add(3*time.Minute)) // now+2min == deadline
	j, err := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	if err != nil || j == nil {
		t.Fatalf("边界 now+lease==deadline 应可领取: %v", err)
	}
	at(s, now.Add(5*time.Minute)) // == deadline
	if err := s.CompleteAnalysisJob(ctx, uuidA, e1, j.LeaseToken, j.Version, "reports/x.json", "d", 1); !errors.Is(err, ErrAnalysisDeadline) {
		t.Fatalf("期限时刻完成应 ErrAnalysisDeadline，got %v", err)
	}
	at(s, now.Add(4*time.Minute+59*time.Second))
	if err := s.CompleteAnalysisJob(ctx, uuidA, e1, j.LeaseToken, j.Version, "reports/x.json", "d", 1); err != nil {
		t.Fatalf("期限内完成应成功: %v", err)
	}

	// 次数预算：max 2；两次领取后第三次不可领；重启后依旧
	at(s, now)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidB, "US.MSFT", now, 24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	a1, _ := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	if a1 == nil {
		t.Fatal("第一次领取失败")
	}
	if err := s.FailAnalysisJob(ctx, uuidB, e1, a1.LeaseToken, a1.Version, "model timeout"); err != nil {
		t.Fatal(err)
	}
	jb, _ := s.GetAnalysisJob(ctx, uuidB)
	if jb.Status != AnalysisQueued || jb.Attempt != 1 || jb.LastError != "model timeout" {
		t.Fatalf("失败后应回 queued 且次数保留: %+v", jb)
	}
	_ = s.Close()
	s2, err := Open(path, testLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	at(s2, now.Add(time.Minute))
	a2, _ := s2.ClaimAnalysisJob(ctx, e2, 2*time.Minute)
	if a2 == nil || a2.Attempt != 2 {
		t.Fatalf("重启后第二次领取应 attempt=2: %+v", a2)
	}
	if err := s2.FailAnalysisJob(ctx, uuidB, e2, a2.LeaseToken, a2.Version, "quota"); err != nil {
		t.Fatal(err)
	}
	jb, _ = s2.GetAnalysisJob(ctx, uuidB)
	if jb.Status != AnalysisFailed {
		t.Fatalf("次数耗尽应 failed: %+v", jb)
	}
	at(s2, now.Add(2*time.Minute))
	if j, _ := s2.ClaimAnalysisJob(ctx, e1, 2*time.Minute); j != nil {
		t.Fatalf("次数耗尽后不得再领取: %+v", j)
	}
}

// R4 回归：期限/租约判定用的是**事务内取锁后**读到的时钟，不是请求开始时的。
// 用一个"每次读取都前进"的时钟：预检时租约有效，事务内已过期 → 必须拒绝。
func TestCompleteReadsClockAfterLockAcquisition(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, base)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidA, "US.AAPL", base, time.Hour)); err != nil {
		t.Fatal(err)
	}
	j, err := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	if err != nil || j == nil {
		t.Fatal(err)
	}
	// 时钟：第一次读返回租约内（模拟请求开始），之后每次读都返回租约已过期
	calls := 0
	s.SetClock(func() time.Time {
		calls++
		if calls == 1 {
			return base.Add(time.Minute)
		}
		return base.Add(3 * time.Minute)
	})
	_ = s.clock() // 消耗"请求开始"的那次读取
	err = s.CompleteAnalysisJob(ctx, uuidA, e1, j.LeaseToken, j.Version, "reports/x.json", "d", 1)
	if !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("事务内时钟已过租约，必须拒绝，got %v", err)
	}
}

// R3 回归：语句带上下文，100 ms 预算能中断慢 SQL；超时的持锁时间计入统计。
func TestAnalysisTxBudgetInterruptsSlowSQL(t *testing.T) {
	s, _ := openTemp(t)
	start := time.Now()
	err := s.analysisTx(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(0) UNION ALL SELECT x+1 FROM n WHERE x<5000000) SELECT sum(x) FROM n`)
		return err
	})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrAnalysisBusy) {
		t.Fatalf("超预算应归为 ErrAnalysisBusy，got %v", err)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("100 ms 预算未中断慢 SQL：elapsed=%s", elapsed)
	}
	st := s.AnalysisTxStats()
	if st.Timeouts != 1 || st.Count != 1 || st.Max < 50*time.Millisecond {
		t.Fatalf("超时持锁必须计入统计: %+v", st)
	}
}

// R2 回归：撤销外来租约——不属于当前身份/凭据的 leased 行立刻作废，attempt 保留。
func TestRevokeForeignLeases(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, now)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidA, "US.AAPL", now, time.Hour)); err != nil {
		t.Fatal(err)
	}
	j, _ := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute)
	rotated := Executor{ID: "e1", Cred: "rotated"}
	n, err := s.RevokeForeignLeases(ctx, rotated)
	if err != nil || n != 1 {
		t.Fatalf("应撤销 1 条: %d %v", n, err)
	}
	got, _ := s.GetAnalysisJob(ctx, uuidA)
	if got.Status != AnalysisQueued || got.Attempt != 1 || got.LeaseToken != "" {
		t.Fatalf("撤销后应回 queued、attempt 保留、租约清空: %+v", got)
	}
	// 旧租约在新身份下不可完成/失败
	if err := s.CompleteAnalysisJob(ctx, uuidA, rotated, j.LeaseToken, j.Version, "reports/x.json", "d", 1); !errors.Is(err, ErrAnalysisStale) {
		t.Fatalf("旧租约应 stale: %v", err)
	}
	// 新身份可重新领取（attempt 2）
	j2, _ := s.ClaimAnalysisJob(ctx, rotated, 2*time.Minute)
	if j2 == nil || j2.Attempt != 2 || j2.ExecutorCred != "rotated" {
		t.Fatalf("新身份应可再领: %+v", j2)
	}
	// 当前身份的租约不被撤销
	if n, _ := s.RevokeForeignLeases(ctx, rotated); n != 0 {
		t.Fatalf("自己的租约不得被撤销: %d", n)
	}
}

// 清扫：过期限的开放任务 → expired（含 leased）；有界批次。
func TestExpireSweep(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	at(s, now)
	if err := s.CreateAnalysisJob(ctx, mkJob(uuidA, "US.AAPL", now, 10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimAnalysisJob(ctx, e1, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	at(s, now.Add(11*time.Minute))
	n, err := s.ExpireAnalysisJobs(ctx)
	if err != nil || n != 1 {
		t.Fatalf("应清扫 1 条: %d %v", n, err)
	}
	j, _ := s.GetAnalysisJob(ctx, uuidA)
	if j.Status != AnalysisExpired || j.LeaseToken != "" {
		t.Fatalf("应为 expired 且租约清空: %+v", j)
	}
}

// 唯一键：同一 (market, trading_date, kind, code) 只允许一条；手动任务不受限。
func TestDailyUniqueKey(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Now()
	a := mkJob(uuidA, "US.AAPL", now, time.Hour)
	a.TradingDate = "2026-09-11"
	b := mkJob(uuidB, "US.AAPL", now, time.Hour)
	b.TradingDate = "2026-09-11"
	if err := s.CreateAnalysisJob(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAnalysisJob(ctx, b); !errors.Is(err, ErrAnalysisDuplicate) {
		t.Fatalf("同日同标的应 ErrAnalysisDuplicate，got %v", err)
	}
	c := mkJob("33333333-3333-4333-8333-333333333333", "US.AAPL", now, time.Hour)
	d := mkJob("44444444-4444-4444-8444-444444444444", "US.AAPL", now, time.Hour)
	if err := s.CreateAnalysisJob(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAnalysisJob(ctx, d); err != nil {
		t.Fatalf("手动任务不受唯一键限制: %v", err)
	}
}

// 定宽时间格式：字典序 == 时间序（RFC3339Nano 裁零会破坏比较）。
func TestFmtTimeLexicalOrder(t *testing.T) {
	a := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
	b := time.Date(2026, 1, 1, 0, 0, 5, 100_000_000, time.UTC)
	if !(fmtTime(a) < fmtTime(b)) {
		t.Fatalf("定宽格式字典序错误: %s vs %s", fmtTime(a), fmtTime(b))
	}
	if _, err := parseTime(fmtTime(b)); err != nil {
		t.Fatal(err)
	}
}
