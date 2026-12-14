package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockingNotifier struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (n *blockingNotifier) Send(ctx context.Context, _, _ string, _ int) error {
	n.once.Do(func() { close(n.entered) })
	select {
	case <-n.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// 回归 F2（Codex 复审 84038c4）：慢/阻塞通知不得阻塞文件 inbox 导入，
// 且取消父 ctx 时 RunMaintenance 与独立 outbox worker 必须迅速退出。
func TestInboxProgressDuringSlowNotification(t *testing.T) {
	svc, files, _ := newSvc(t)
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).UnixNano())
	svc.SetClock(func() time.Time { return time.Unix(0, clock.Load()).UTC() })
	ctx, cancel := context.WithCancel(context.Background())

	mkLeased := func() CompleteRequest {
		t.Helper()
		j, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "not_subscribed")
		if err != nil {
			t.Fatal(err)
		}
		c, err := svc.Claim(ctx, execA)
		if err != nil || c == nil {
			t.Fatalf("claim: %v", err)
		}
		return CompleteRequest{TaskID: j.ID, LeaseToken: c.LeaseToken, Version: c.Version, SchemaVersion: 1, Report: goodReport()}
	}
	first := mkLeased()
	if _, err := svc.Complete(ctx, execA, first); err != nil {
		t.Fatal(err)
	}
	second := mkLeased()
	clock.Add(int64(110 * time.Second))

	n := &blockingNotifier{entered: make(chan struct{}), release: make(chan struct{})}
	svc.SetNotifier(n)
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.RunMaintenance(ctx, 10*time.Millisecond, execA)
	}()

	select {
	case <-n.entered:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("outbox worker did not enter notifier")
	}
	raw, _ := json.Marshal(second)
	if err := os.WriteFile(filepath.Join(files.InboxDir(), "timely.json"), raw, 0o600); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	processed := filepath.Join(files.InboxDir(), "processed", "timely.json")
	deadline := time.Now().Add(500 * time.Millisecond)
	ok := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(processed); err == nil {
			ok = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunMaintenance did not exit promptly after context cancel")
	}
	if !ok {
		t.Fatal("inbox 导入被阻塞通知卡住，未在租约内处理完成")
	}
}

type countingFailNotifier struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (c *countingFailNotifier) Send(_ context.Context, _, _ string, _ int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.err
}

func (c *countingFailNotifier) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// 回归 F4（Codex 复审 84038c4）：真实待投事件遇到 notifier 持续报错时，
// 精确执行 1m / 2m / 4m / 8m 退避（未到期不发），第 5 次失败转 BLOCKED，绝无第 6 次发送。
func TestOutboxFailureBackoffAndTerminalBlocked(t *testing.T) {
	svc, _, _ := newSvc(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })

	snap := BaselineSnapshot{Status: "complete", Items: []BaselineItem{}}
	job, err := svc.CreateDailyBaseline(ctx, "2026-12-08", 30*time.Minute, snap)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.Claim(ctx, execA)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := svc.Complete(ctx, execA, CompleteRequest{
		TaskID: job.ID, LeaseToken: claim.LeaseToken, Version: claim.Version, SchemaVersion: 1, Report: goodReport(),
	}); err != nil {
		t.Fatal(err)
	}

	fn := &countingFailNotifier{err: errors.New("ntfy 502")}
	svc.SetNotifier(fn)

	// 第 1 次立即尝试失败 → 退避 1m
	if d := svc.DeliverOutbox(ctx); d != 0 || fn.count() != 1 {
		t.Fatalf("attempt 1: d=%d calls=%d", d, fn.count())
	}
	backoffs := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute}
	for i, wait := range backoffs {
		// 到期前 1 秒不得发送
		now = now.Add(wait - time.Second)
		svc.SetClock(func() time.Time { return now })
		_ = svc.DeliverOutbox(ctx)
		if got := fn.count(); got != i+1 {
			t.Fatalf("退避 %s 未到期却提前发送: calls=%d want=%d", wait, got, i+1)
		}
		// 到达退避点，触发第 i+2 次发送（失败）
		now = now.Add(time.Second)
		svc.SetClock(func() time.Time { return now })
		_ = svc.DeliverOutbox(ctx)
		if got := fn.count(); got != i+2 {
			t.Fatalf("到期后应执行第 %d 次尝试: calls=%d", i+2, got)
		}
	}

	// 第 5 次失败后应进入 BLOCKED，推进 1 小时再扫绝无第 6 次发送
	p, sending, blocked, err := svc.Store().AnalysisOutboxOpenCount(ctx)
	if err != nil || p != 0 || sending != 0 || blocked != 1 {
		t.Fatalf("第 5 次失败后应为 BLOCKED: p=%d s=%d b=%d err=%v", p, sending, blocked, err)
	}
	now = now.Add(time.Hour)
	svc.SetClock(func() time.Time { return now })
	_ = svc.DeliverOutbox(ctx)
	if got := fn.count(); got != 5 {
		t.Fatalf("BLOCKED 后绝不得发第 6 次: calls=%d", got)
	}
}

// 回归 F4（Codex 复审 84038c4）：熔断告警去重与新熔断周期覆盖。
//   - 首次有效 quota_exhausted 发 1 条告警；
//   - 重复/已失效 Fail 不得新增告警；
//   - 管理员 Resume 后，新周期的 auth_expired 触发 1 条新告警，且文案含 auth_expired。
func TestBreakerAlertDedupeAndRecoveryCycle(t *testing.T) {
	svc, _, _ := newSvc(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })

	fn := &fakeNotifier{}
	svc.SetNotifier(fn)

	j1, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "not_subscribed")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := svc.Claim(ctx, execA)
	if err != nil || c1 == nil {
		t.Fatalf("claim j1: %v", err)
	}
	if err := svc.Fail(ctx, execA, FailRequest{
		TaskID: j1.ID, LeaseToken: c1.LeaseToken, Version: c1.Version,
		Error: "429 quota", ErrorKind: ErrorKindQuotaExhausted,
	}); err != nil {
		t.Fatal(err)
	}
	waitMsgs := func(want int) []sentMsg {
		deadline := time.Now().Add(time.Second)
		for len(fn.list()) < want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		return fn.list()
	}
	msgs := waitMsgs(1)
	if len(msgs) != 1 || !strings.Contains(msgs[0].body, ErrorKindQuotaExhausted) {
		t.Fatalf("首次熔断应发 1 条 quota_exhausted 告警: %+v", msgs)
	}

	// 重复回传同一租约（已失效）→ 返回 ErrAnalysisStale 且不得新增告警
	if err := svc.Fail(ctx, execA, FailRequest{
		TaskID: j1.ID, LeaseToken: c1.LeaseToken, Version: c1.Version,
		Error: "429 quota replay", ErrorKind: ErrorKindQuotaExhausted,
	}); err == nil {
		t.Fatal("重复回传已失效租约应返回错误")
	}
	time.Sleep(50 * time.Millisecond)
	if got := len(fn.list()); got != 1 {
		t.Fatalf("重复/失效回传不得新增告警: got %d", got)
	}

	// 管理员 Resume 后，新熔断周期的 auth_expired 应触发 1 条新告警
	if err := svc.ResumeExecutor(ctx, "recovered"); err != nil {
		t.Fatal(err)
	}
	j2, err := svc.CreateDailyReport(ctx, "US.MSFT", time.Hour, nil, "not_subscribed")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := svc.Claim(ctx, execA)
	if err != nil || c2 == nil {
		t.Fatalf("claim j2: %v", err)
	}
	if err := svc.Fail(ctx, execA, FailRequest{
		TaskID: j2.ID, LeaseToken: c2.LeaseToken, Version: c2.Version,
		Error: "401 login expired", ErrorKind: ErrorKindAuthExpired,
	}); err != nil {
		t.Fatal(err)
	}
	msgs = waitMsgs(2)
	if len(msgs) != 2 || !strings.Contains(msgs[1].body, ErrorKindAuthExpired) {
		t.Fatalf("新周期 auth_expired 应发第 2 条告警: %+v", msgs)
	}
}

// 补强 R1 证据：终态化开放 baseline 后，已完成 baseline 的实际报告文件经 Service.Report 仍可读且 SHA256 校验通过。
func TestRollbackCompletedBaselineReportFileReadable(t *testing.T) {
	svc, _, _ := newSvc(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })

	snap := BaselineSnapshot{Status: "complete", Items: []BaselineItem{}}
	doneJob, err := svc.CreateDailyBaseline(ctx, "2026-12-07", time.Hour, snap)
	if err != nil {
		t.Fatal(err)
	}
	c, err := svc.Claim(ctx, execA)
	if err != nil || c == nil {
		t.Fatalf("claim doneJob: %v", err)
	}
	if _, err := svc.Complete(ctx, execA, CompleteRequest{
		TaskID: doneJob.ID, LeaseToken: c.LeaseToken, Version: c.Version, SchemaVersion: 1, Report: goodReport(),
	}); err != nil {
		t.Fatal(err)
	}
	// 再建 1 条开放 baseline 并执行回滚维护
	if _, err := svc.CreateDailyBaseline(ctx, "2026-12-08", time.Hour, snap); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.Store().TerminateOpenBaselineJobs(ctx, "rollback_m2"); err != nil || n != 1 {
		t.Fatalf("terminate open baseline: n=%d err=%v", n, err)
	}
	// 已完成 baseline 的实际报告文件必须通过 Service.Report SHA256 核验可读
	view, err := svc.Report(ctx, doneJob.ID)
	if err != nil || view == nil || view.Report.Summary != goodReport().Summary {
		t.Fatalf("回滚后已完成 baseline 报告文件应可读: view=%+v err=%v", view, err)
	}
}
