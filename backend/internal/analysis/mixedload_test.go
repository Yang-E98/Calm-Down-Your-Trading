package analysis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// 混合负载上线门（BRIEF-20260910 v2 §5/§7）。默认跳过；在目标主机上运行：
//
//	SM_MIXED_LOAD=1 go test ./internal/analysis -run TestMixedLoadContentionGate -v -count=1
//
// 步骤：同机临时库上先跑无分析的 Phase 2 CAS 基线（N 次规则 CAS，与
// EvaluateAndCommitQualified 走同一 store 写路径），再在另一临时库上边跑
// 相同 CAS 工作量、边由并发分析循环做「创建（最大输入）→ 领取 → 完成
// （最大报告）」。阈值：
//   - CAS 全部成功，零 busy/timeout/漏提交；
//   - CAS p99 增量 ≤ 10 ms；
//   - 分析写事务 p99 ≤ 10 ms、max ≤ 100 ms、busy 计数记录（非零则报告）。
//
// 任一失败即视为门未通过：分析保持关闭并重新评审隔离方案，不得只加大
// Phase 2 的 busy_timeout 掩盖。结果打印基线与样本量，供验收记录。
func TestMixedLoadContentionGate(t *testing.T) {
	if os.Getenv("SM_MIXED_LOAD") == "" {
		t.Skip("set SM_MIXED_LOAD=1 to run the mixed-load contention gate on the target host")
	}
	const casN = 10_000
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	baseline := runCASWorkload(t, log, casN, nil)
	t.Logf("baseline: n=%d p50=%s p99=%s max=%s stale=%d errors=%d",
		casN, baseline.p50, baseline.p99, baseline.max, baseline.stale, baseline.errs)

	var analysisStats store.AnalysisTxStats
	var cycles, busy atomic.Int64
	mixed := runCASWorkload(t, log, casN, func(ctx context.Context, st *store.Store) {
		files, err := NewFiles(filepath.Join(t.TempDir(), "analysis"))
		if err != nil {
			t.Error(err)
			return
		}
		svc := NewService(log, st, files)
		st.SetDailyClaimLimit(100000) // 混合负载压测需要超过默认每日 10 次上限
		defer func() { analysisStats = st.AnalysisTxStats() }()
		bench := NewExecutor("bench", "bench-token")
		bigDetail := strings.Repeat("x", MaxResultBytes-2048)
		for ctx.Err() == nil {
			job, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "opend_offline")
			if err != nil {
				if errors.Is(err, store.ErrAnalysisBusy) {
					busy.Add(1)
					time.Sleep(2 * time.Millisecond)
					continue
				}
				t.Error(err)
				return
			}
			var resp *ClaimResponse
			for ctx.Err() == nil {
				resp, err = svc.Claim(ctx, bench)
				if errors.Is(err, store.ErrAnalysisBusy) {
					busy.Add(1)
					time.Sleep(2 * time.Millisecond)
					continue
				}
				break
			}
			if err != nil || resp == nil {
				continue
			}
			req := CompleteRequest{TaskID: job.ID, LeaseToken: resp.LeaseToken, Version: resp.Version, SchemaVersion: 1,
				Report: Report{Summary: "s", Detail: bigDetail, Stance: "neutral", Sources: []Source{{Name: "bench"}}, Invalidation: "i"}}
			for ctx.Err() == nil {
				_, err = svc.Complete(ctx, bench, req)
				if errors.Is(err, store.ErrAnalysisBusy) {
					busy.Add(1)
					time.Sleep(2 * time.Millisecond)
					continue
				}
				break
			}
			if err == nil {
				cycles.Add(1)
			}
		}
	})
	t.Logf("mixed: n=%d p50=%s p99=%s max=%s stale=%d errors=%d | analysis cycles=%d busy_retries=%d tx=%+v",
		casN, mixed.p50, mixed.p99, mixed.max, mixed.stale, mixed.errs, cycles.Load(), busy.Load(), analysisStats)

	if mixed.errs != 0 || mixed.stale != 0 || baseline.errs != 0 || baseline.stale != 0 {
		t.Fatalf("CAS 出现错误/漏提交: baseline errs=%d stale=%d, mixed errs=%d stale=%d", baseline.errs, baseline.stale, mixed.errs, mixed.stale)
	}
	if delta := mixed.p99 - baseline.p99; delta > 10*time.Millisecond {
		t.Fatalf("CAS p99 增量 %s 超过 10 ms（baseline %s → mixed %s）", delta, baseline.p99, mixed.p99)
	}
	if analysisStats.P99 > 10*time.Millisecond {
		t.Fatalf("分析写事务 p99 %s 超过 10 ms", analysisStats.P99)
	}
	if analysisStats.Max > 100*time.Millisecond {
		t.Fatalf("分析写事务 max %s 超过 100 ms", analysisStats.Max)
	}
	if cycles.Load() == 0 {
		t.Fatal("分析循环零完成：负载未真正施加")
	}
}

type casResult struct {
	p50, p99, max time.Duration
	stale, errs   int
}

// runCASWorkload 在新临时库上插入 n 条规则并逐条做 active→disabled CAS；
// background 非空时与 CAS 并发运行直到工作量结束。
func runCASWorkload(t *testing.T, log *slog.Logger, n int, background func(ctx context.Context, st *store.Store)) casResult {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "mixed.db"), log)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	price, _ := money.ParseDecimal("100")
	for i := 0; i < n; i++ {
		if err := st.InsertRule(rules.Rule{ID: fmt.Sprintf("r%06d", i), Code: "US.AAPL", Direction: rules.Below, Price: price,
			Note: "bench", Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	if background != nil {
		go func() { defer close(done); background(ctx, st) }()
	} else {
		close(done)
	}
	durs := make([]time.Duration, 0, n)
	var res casResult
	for i := 0; i < n; i++ {
		start := time.Now()
		_, err := st.ApplyRuleTransition(fmt.Sprintf("r%06d", i), 1, rules.StatusActive, rules.StatusDisabled)
		durs = append(durs, time.Since(start))
		switch {
		case errors.Is(err, rules.ErrStaleTransition):
			res.stale++
		case err != nil:
			res.errs++
		}
	}
	cancel()
	<-done
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	res.p50 = durs[len(durs)/2]
	res.p99 = durs[(len(durs)*99)/100]
	res.max = durs[len(durs)-1]
	return res
}
