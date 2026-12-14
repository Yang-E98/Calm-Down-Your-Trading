package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func newSvc(t *testing.T) (*Service, *Files, *store.Store) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	files, err := NewFiles(filepath.Join(t.TempDir(), "analysis"))
	if err != nil {
		t.Fatal(err)
	}
	return NewService(log, st, files), files, st
}

var execA = NewExecutor("codex-local", "exec-token-A")

func goodReport() Report {
	return Report{
		Summary: "摘要", Detail: "详情", Stance: "neutral",
		Sources: []Source{{Name: "test-source", AsOf: "2026-09-11"}}, Invalidation: "跌破 100 失效",
	}
}

// 载荷白名单：输入文件只含 Payload 字段，绝无 positions / rules / note / account。
func TestPayloadAllowlistOnly(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	job, err := svc.CreateDailyReport(ctx, "us.aapl", 0, &PublicQuote{CurPrice: "180.25", QuoteTimeSource: "unknown"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if job.Code != "US.AAPL" || job.Status != store.AnalysisQueued || job.MaxAttempts != MaxAttempts {
		t.Fatalf("job: %+v", job)
	}
	raw, err := files.Read(job.InputKey, job.InputDigest, MaxInputBytes)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"positions", "rules", "note", "account", "qty", "cost"} {
		if _, ok := m[forbidden]; ok {
			t.Fatalf("载荷不得含 %q: %s", forbidden, raw)
		}
	}
	want := map[string]bool{"schema_version": true, "task_id": true, "kind": true, "market": true, "code": true,
		"as_of": true, "deadline": true, "prompt_version": true, "quote": true}
	for k := range m {
		if !want[k] {
			t.Fatalf("载荷出现未批准字段 %q", k)
		}
	}
	// 元数据视图不泄露 lease_token / 文件键
	view, _ := json.Marshal(job)
	if strings.Contains(string(view), "lease_token") || strings.Contains(string(view), "inputs/") {
		t.Fatalf("元数据视图泄露内部字段: %s", view)
	}
}

func TestCreateRejectsNonUSAndBadDeadline(t *testing.T) {
	svc, _, _ := newSvc(t)
	ctx := context.Background()
	for _, code := range []string{"HK.00700", "AAPL", "US.", "US.../x", "US.A B"} {
		if _, err := svc.CreateDailyReport(ctx, code, 0, nil, "opend_offline"); err == nil {
			t.Fatalf("%q 应被拒", code)
		}
	}
	if _, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Minute, nil, "opend_offline"); err == nil {
		t.Fatal("期限 < 一次执行应被拒")
	}
	if _, err := svc.CreateDailyReport(ctx, "US.AAPL", 25*time.Hour, nil, "opend_offline"); err == nil {
		t.Fatal("期限 > 24h 应被拒")
	}
	if _, err := svc.CreateDailyReport(ctx, "US.AAPL", 0, nil, ""); err == nil {
		t.Fatal("无行情且无原因应被拒")
	}
}

// 完整生命周期：领取 → 完成 → 报告可读且摘要核对；文件先落盘、事务后提交。
func TestClaimCompleteReport(t *testing.T) {
	svc, files, st := newSvc(t)
	ctx := context.Background()
	job, err := svc.CreateDailyReport(ctx, "US.AAPL", 0, nil, "opend_offline")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.Claim(ctx, execA)
	if err != nil || resp == nil {
		t.Fatalf("claim: %v %v", err, resp)
	}
	var p Payload
	if err := json.Unmarshal(resp.Payload, &p); err != nil || p.TaskID != job.ID || p.QuoteMissingReason != "opend_offline" {
		t.Fatalf("payload: %v %+v", err, p)
	}
	// 第二个执行器身份用同一租约完成 → 拒
	req := CompleteRequest{TaskID: job.ID, LeaseToken: resp.LeaseToken, Version: resp.Version, SchemaVersion: 1, Report: goodReport()}
	if _, err := svc.Complete(ctx, Executor{ID: "other", Cred: "x"}, req); !errors.Is(err, store.ErrAnalysisStale) {
		t.Fatalf("执行器身份不匹配应 stale: %v", err)
	}
	done, err := svc.Complete(ctx, execA, req)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != store.AnalysisCompleted || done.ReportDigest == "" {
		t.Fatalf("完成状态: %+v", done)
	}
	// 幂等重放
	if _, err := svc.Complete(ctx, execA, req); err != nil {
		t.Fatalf("同租约同内容应幂等: %v", err)
	}
	// 同租约不同内容 → 冲突，且不覆盖文件
	req2 := req
	req2.Report.Summary = "改了"
	if _, err := svc.Complete(ctx, execA, req2); !errors.Is(err, store.ErrAnalysisConflict) {
		t.Fatalf("应冲突: %v", err)
	}
	view, err := svc.Report(ctx, job.ID)
	if err != nil || view.Report.Summary != "摘要" {
		t.Fatalf("report: %v %+v", err, view)
	}
	// 篡改报告文件 → storage_error，不展示
	p2 := filepath.Join(files.Root(), filepath.FromSlash(done.ReportKey))
	if err := os.WriteFile(p2, []byte(`{"summary":"tampered"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Report(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "storage_error") {
		t.Fatalf("篡改后应 storage_error: %v", err)
	}
	// 出站有 1 条 PENDING
	pending, _, _, _ := st.AnalysisOutboxOpenCount(ctx)
	if pending != 1 {
		t.Fatalf("outbox pending=%d", pending)
	}
}

// 事务拒绝（过期租约）时刚写的报告文件必须被清理，不留孤儿。
func TestStaleCompleteLeavesNoOrphanFile(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	now := base
	svc.SetClock(func() time.Time { return now })
	job, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "opend_offline")
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := svc.Claim(ctx, execA)
	now = base.Add(3 * time.Minute) // 租约（2 分钟）已过期
	req := CompleteRequest{TaskID: job.ID, LeaseToken: resp.LeaseToken, Version: resp.Version, SchemaVersion: 1, Report: goodReport()}
	if _, err := svc.Complete(ctx, execA, req); !errors.Is(err, store.ErrAnalysisStale) {
		t.Fatalf("过期租约应 stale: %v", err)
	}
	raw, _ := json.MarshalIndent(req.Report, "", "  ")
	key, _ := ReportKey(job.ID, resp.LeaseToken, Digest(raw))
	if files.Exists(key) {
		t.Fatal("被拒的完成不得留下孤儿报告文件")
	}
	entries, _ := os.ReadDir(filepath.Join(files.Root(), "reports"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("残留临时文件 %s", e.Name())
		}
	}
}

// 报告结构校验：非资料不足必须有来源与失效条件；schema 严格；超大拒绝。
func TestCompleteValidation(t *testing.T) {
	svc, _, _ := newSvc(t)
	ctx := context.Background()
	job, _ := svc.CreateDailyReport(ctx, "US.AAPL", 0, nil, "opend_offline")
	resp, _ := svc.Claim(ctx, execA)
	mk := func(r Report) CompleteRequest {
		return CompleteRequest{TaskID: job.ID, LeaseToken: resp.LeaseToken, Version: resp.Version, SchemaVersion: 1, Report: r}
	}
	noSrc := goodReport()
	noSrc.Sources = nil
	if _, err := svc.Complete(ctx, execA, mk(noSrc)); err == nil {
		t.Fatal("无来源应被拒")
	}
	noInv := goodReport()
	noInv.Invalidation = ""
	if _, err := svc.Complete(ctx, execA, mk(noInv)); err == nil {
		t.Fatal("无失效条件应被拒")
	}
	badStance := goodReport()
	badStance.Stance = "buy"
	if _, err := svc.Complete(ctx, execA, mk(badStance)); err == nil {
		t.Fatal("非法 stance 应被拒")
	}
	insufficient := Report{Summary: "资料不足", Detail: "无行情", Stance: "neutral", InsufficientData: true}
	// 资料不足允许无来源/失效条件（诚实降级）
	if err := ValidateReport(insufficient); err != nil {
		t.Fatalf("资料不足报告应合法: %v", err)
	}
	big := goodReport()
	big.Detail = strings.Repeat("x", MaxResultBytes)
	if _, err := svc.Complete(ctx, execA, mk(big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("超大应 ErrTooLarge: %v", err)
	}
	badSchema := mk(goodReport())
	badSchema.SchemaVersion = 2
	if _, err := svc.Complete(ctx, execA, badSchema); err == nil {
		t.Fatal("schema_version 不符应被拒")
	}
	// 未知字段（如下单参数）在严格解码阶段被拒
	var cr CompleteRequest
	if err := strictDecode([]byte(`{"task_id":"x","lease_token":"y","version":1,"schema_version":1,"report":{"summary":"s","detail":"d","stance":"neutral","order":{"qty":1}}}`), &cr); err == nil {
		t.Fatal("未知字段 order 应被严格解码拒绝")
	}
	// 任务仍 leased，可正常完成
	if _, err := svc.Complete(ctx, execA, mk(goodReport())); err != nil {
		t.Fatal(err)
	}
}

// R1 第二轮回归（Codex 复审 81614de）：同内容、同租约，15 个错误版本与 1 个
// 正确版本并发提交（共享同一文件键）。错误版本的清理不得删掉正确版本提交的
// 报告；任务若完成则报告必可读、库摘要 == 文件字节。
func TestSameBodyMixedVersionsKeepCommittedReport(t *testing.T) {
	svc, files, _ := newSvc(t)
	svc.Store().SetDailyClaimLimit(100) // 本并发回归需跑 25 轮 claim
	ctx := context.Background()
	for round := 0; round < 25; round++ {
		job, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "opend_offline")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := svc.Claim(ctx, execA)
		if err != nil || claim == nil {
			t.Fatalf("claim %v", err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				v := claim.Version
				if i < 15 {
					v--
				}
				<-start
				for {
					_, err := svc.Complete(ctx, execA, CompleteRequest{TaskID: job.ID, LeaseToken: claim.LeaseToken, Version: v, SchemaVersion: 1, Report: goodReport()})
					if errors.Is(err, store.ErrAnalysisBusy) {
						time.Sleep(2 * time.Millisecond)
						continue
					}
					return
				}
			}(i)
		}
		close(start)
		wg.Wait()
		j, err := svc.Get(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status != store.AnalysisCompleted {
			t.Fatalf("round %d: 正确版本应完成，got %s (%s)", round, j.Status, j.LastError)
		}
		if _, err := svc.Report(ctx, job.ID); err != nil {
			t.Fatalf("round %d: 已完成但报告不可读: %v", round, err)
		}
		raw, err := files.Read(j.ReportKey, j.ReportDigest, MaxResultBytes)
		if err != nil || Digest(raw) != j.ReportDigest {
			t.Fatalf("round %d: 库摘要与文件不一致: %v", round, err)
		}
	}
}

// REST 与文件 inbox 对同一任务同时回传（同内容、同租约）：只接受同一校验器
// 的有效结果，报告可读，出站恰好 1 条，inbox 文件进 processed（幂等成功）。
func TestRestAndInboxOverlapSameTask(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	job, _ := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "opend_offline")
	claim, _ := svc.Claim(ctx, execA)
	req := CompleteRequest{TaskID: job.ID, LeaseToken: claim.LeaseToken, Version: claim.Version, SchemaVersion: 1, Report: goodReport()}
	body, _ := json.Marshal(req)
	if err := os.WriteFile(filepath.Join(files.InboxDir(), "drop.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); svc.ImportInbox(ctx, execA) }()
	go func() {
		defer wg.Done()
		for {
			if _, err := svc.Complete(ctx, execA, req); !errors.Is(err, store.ErrAnalysisBusy) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	wg.Wait()
	if _, err := svc.Report(ctx, job.ID); err != nil {
		t.Fatalf("重叠回传后报告应可读: %v", err)
	}
	p, _, _, _ := svc.Store().AnalysisOutboxOpenCount(ctx)
	if p != 1 {
		t.Fatalf("出站应恰好 1 条，got %d", p)
	}
	if _, err := os.Stat(filepath.Join(files.InboxDir(), "processed", "drop.json")); err != nil {
		// inbox 若遇忙会留在原地等下一轮；此时再导入一次必须成功
		svc.ImportInbox(ctx, execA)
		if _, err := os.Stat(filepath.Join(files.InboxDir(), "processed", "drop.json")); err != nil {
			t.Fatal("inbox 文件应进入 processed（同内容幂等成功）")
		}
	}
}

// 请求取消：已完成任务的报告文件不得因一次被取消/失败的重复提交而被删除。
func TestCancelledCompleteNeverDeletesCommittedReport(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	job, _ := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "opend_offline")
	claim, _ := svc.Claim(ctx, execA)
	req := CompleteRequest{TaskID: job.ID, LeaseToken: claim.LeaseToken, Version: claim.Version, SchemaVersion: 1, Report: goodReport()}
	if _, err := svc.Complete(ctx, execA, req); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.Complete(cctx, execA, req); err == nil {
		t.Fatal("已取消的上下文应报错")
	}
	// 错误版本的同内容重放也不能删文件
	bad := req
	bad.Version = req.Version + 7
	_, _ = svc.Complete(ctx, execA, bad)
	if _, err := svc.Report(ctx, job.ID); err != nil {
		t.Fatalf("已提交报告必须仍可读: %v", err)
	}
	j, _ := svc.Get(ctx, job.ID)
	if !files.Exists(j.ReportKey) {
		t.Fatal("已提交报告文件被删除")
	}
}

// 文件键：路径穿越、分隔符、非 UUID 一律拒绝；已存在拒绝覆盖。
func TestFilesRejectBadKeysAndOverwrite(t *testing.T) {
	files, err := NewFiles(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"", "../x.json", "inputs/../../etc/passwd", "inputs/x.json", "reports/" + uuidA + ".json",
		"reports/" + uuidA + ".deadbeef.json", "reports/" + uuidA + ".deadbeef.zz.json",
		"inputs\\" + uuidA + ".json", "other/" + uuidA + ".json", "inputs/" + uuidA + ".zz.json", "inputs/" + uuidA + ".json/../a.json"} {
		if _, _, err := files.Write(k, []byte("{}"), 100); !errors.Is(err, ErrBadFileKey) {
			t.Fatalf("%q 应 ErrBadFileKey，got %v", k, err)
		}
	}
	key, _ := InputKey(uuidA)
	if _, _, err := files.Write(key, []byte("{}"), 100); err != nil {
		t.Fatal(err)
	}
	// 同键同内容：幂等；同键不同内容：拒绝覆盖
	if _, _, err := files.Write(key, []byte("{}"), 100); err != nil {
		t.Fatalf("同内容重写应幂等: %v", err)
	}
	if _, _, err := files.Write(key, []byte("{ }"), 100); err == nil {
		t.Fatal("同键不同内容应拒绝覆盖")
	}
	if _, _, err := files.Write(key+"x", []byte("{}"), 100); !errors.Is(err, ErrBadFileKey) {
		t.Fatal("非 .json 后缀应拒")
	}
	if _, _, err := files.Write("inputs/"+uuidB+".json", make([]byte, 101), 100); !errors.Is(err, ErrTooLarge) {
		t.Fatal("超限应 ErrTooLarge")
	}
	if _, err := ReportKey(uuidA, "not-hex!", Digest([]byte("x"))); !errors.Is(err, ErrBadFileKey) {
		t.Fatal("非 hex 租约应拒")
	}
	if _, err := ReportKey(uuidA, "deadbeefdeadbeef", "short"); !errors.Is(err, ErrBadFileKey) {
		t.Fatal("摘要过短应拒")
	}
}

// R1 回归：同一租约 12 个不同内容并发提交，恰好一个成功；赢家的报告必须始终
// 可读，库里引用的摘要与文件字节一致；其余内容不得覆盖或删除它；出站恰好 1 条。
func TestConcurrentConflictingCompletesKeepWinnerReadable(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	for round := 0; round < 5; round++ {
		job, err := svc.CreateDailyReport(ctx, "US.AAPL", time.Hour, nil, "opend_offline")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := svc.Claim(ctx, execA)
		if err != nil || claim == nil {
			t.Fatalf("claim: %v", err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var ok atomic.Int32
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				r := goodReport()
				r.Detail = fmt.Sprint(i) + strings.Repeat("x", 20000)
				<-start
				for {
					_, err := svc.Complete(ctx, execA, CompleteRequest{TaskID: job.ID, LeaseToken: claim.LeaseToken, Version: claim.Version, SchemaVersion: 1, Report: r})
					if errors.Is(err, store.ErrAnalysisBusy) {
						time.Sleep(2 * time.Millisecond)
						continue
					}
					if err == nil {
						ok.Add(1)
					}
					return
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if ok.Load() != 1 {
			t.Fatalf("round %d: 应恰好 1 个成功，got %d", round, ok.Load())
		}
		if _, err := svc.Report(ctx, job.ID); err != nil {
			t.Fatalf("round %d: 赢家报告不可读: %v", round, err)
		}
		j, _ := svc.Get(ctx, job.ID)
		raw, err := files.Read(j.ReportKey, j.ReportDigest, MaxResultBytes)
		if err != nil || Digest(raw) != j.ReportDigest {
			t.Fatalf("round %d: 文件字节与库摘要不一致: %v", round, err)
		}
		p, _, _, _ := svc.Store().AnalysisOutboxOpenCount(ctx)
		if p != round+1 {
			t.Fatalf("round %d: 出站应恰好 %d 条，got %d", round, round+1, p)
		}
	}
}

const uuidA = "11111111-1111-4111-8111-111111111111"
const uuidB = "22222222-2222-4222-8222-222222222222"

// 文件 inbox 走同一校验器：合法 → processed；坏文件 → rejected + .err；
// 文件名不可信（任务 ID 只从内容取）。
func TestImportInboxUsesSameValidator(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	job, _ := svc.CreateDailyReport(ctx, "US.AAPL", 0, nil, "opend_offline")
	resp, _ := svc.Claim(ctx, execA)
	good, _ := json.Marshal(CompleteRequest{TaskID: job.ID, LeaseToken: resp.LeaseToken, Version: resp.Version, SchemaVersion: 1, Report: goodReport()})
	inbox := files.InboxDir()
	if err := os.WriteFile(filepath.Join(inbox, "whatever-name.json"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "broken.json"), []byte(`{"task_id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "stale.json"), []byte(`{"task_id":"`+job.ID+`","lease_token":"deadbeefdeadbeef","version":9,"schema_version":1,"report":{"summary":"s","detail":"d","stance":"neutral","sources":[{"name":"x"}],"invalidation":"i","insufficient_data":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.ImportInbox(ctx, execA)
	if _, err := os.Stat(filepath.Join(inbox, "processed", "whatever-name.json")); err != nil {
		t.Fatal("合法回传应移入 processed")
	}
	for _, n := range []string{"broken.json", "stale.json"} {
		if _, err := os.Stat(filepath.Join(inbox, "rejected", n)); err != nil {
			t.Fatalf("%s 应移入 rejected", n)
		}
		if _, err := os.Stat(filepath.Join(inbox, "rejected", n+".err")); err != nil {
			t.Fatalf("%s 应有 .err 说明", n)
		}
	}
	j, _ := svc.Get(ctx, job.ID)
	if j.Status != store.AnalysisCompleted {
		t.Fatalf("文件模式完成后应 completed: %+v", j)
	}
}

// 输入文件损坏 → 领取把该次尝试标失败（可见），不返回坏载荷。
func TestClaimWithCorruptInputFails(t *testing.T) {
	svc, files, _ := newSvc(t)
	ctx := context.Background()
	job, _ := svc.CreateDailyReport(ctx, "US.AAPL", 0, nil, "opend_offline")
	p := filepath.Join(files.Root(), filepath.FromSlash(job.InputKey))
	if err := os.WriteFile(p, []byte(`{"tampered":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Claim(ctx, execA); err == nil {
		t.Fatal("损坏输入应报错")
	}
	j, _ := svc.Get(ctx, job.ID)
	if j.Attempt != 1 || j.Status != store.AnalysisQueued || !strings.Contains(j.LastError, "input file") {
		t.Fatalf("应记录可见失败: %+v", j)
	}
}
