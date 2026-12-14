package store

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path, testLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func mkRule(id, code string, price string) rules.Rule {
	p, _ := money.ParseDecimal(price)
	return rules.Rule{
		ID: id, Code: code, Direction: rules.Below, Price: p, Note: "测试理由",
		Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1,
		CreatedAt: time.Now(),
	}
}

// 验收条款：规则重启存活，含触发置位状态。
func TestRulesSurviveReopen(t *testing.T) {
	s, path := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180.25")); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertRule(mkRule("r2", "US.NVDA", "900")); err != nil {
		t.Fatal(err)
	}
	if v, err := s.ApplyRuleTransition("r2", 1, rules.StatusActive, rules.StatusTriggered); err != nil || v != 2 {
		t.Fatalf("触发转移应提交成功并返回版本 2: v=%d err=%v", v, err)
	}
	_ = s.Close()

	// 重开模拟后端重启
	s2, err := Open(path, testLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	list, err := s2.ListRules()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("重启后应有 2 条规则，got %d", len(list))
	}
	byID := map[string]rules.Rule{}
	for _, r := range list {
		byID[r.ID] = r
	}
	if p, _ := money.ParseDecimal("180.25"); byID["r1"].Price != p {
		t.Errorf("r1 价格失真: %v", byID["r1"].Price)
	}
	if byID["r2"].Status != rules.StatusTriggered || !byID["r2"].Triggered {
		t.Error("r2 的触发置位状态未存活")
	}
	if byID["r2"].Version != 2 {
		t.Errorf("状态更新应递增 version，got %d", byID["r2"].Version)
	}
}

// 验收条款：DB 写失败时报错（server 层保证不 Publish → 无幽灵规则）。
func TestInsertRuleFailsAfterClose(t *testing.T) {
	s, _ := openTemp(t)
	_ = s.Close()
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "1")); err == nil {
		t.Fatal("已关闭的 DB 写入应报错")
	}
}

// 验收条款（复审 5075117679 finding 3）：SnapshotBatch 的元数据与条目在
// 同一读事务内——与并发 ReplaceSnapshots 交错时，读到的批次必须是某个
// 一致的提交代（每个条目的 retrieved_at 与批次元数据一致），绝不混代。
func TestSnapshotBatchReadsConsistentGeneration(t *testing.T) {
	s, _ := openTemp(t)
	base := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	mkBatch := func(n int, at time.Time) []PositionSnapshot {
		items := make([]PositionSnapshot, n)
		for j := range items {
			items[j] = PositionSnapshot{Market: "US", Code: fmt.Sprintf("US.S%d", j),
				Qty: money.Scale, CostPrice: micros("1"), CurrentPrice: money.Scale,
				Currency: "USD", QuoteTimeSource: "unknown", RetrievedAt: at}
		}
		return items
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // 写者：不断交替提交不同大小/时间的完整批次
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			at := base.Add(time.Duration(i) * time.Second)
			if err := s.ReplaceSnapshots("111", "SIMULATE", at, mkBatch(1+i%3, at)); err != nil {
				t.Errorf("并发替换失败: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 300; i++ {
		b, err := s.SnapshotBatch("111", "SIMULATE")
		if err != nil {
			t.Fatalf("并发读取失败: %v", err)
		}
		if !b.Exists {
			continue // 写者尚未提交首个批次
		}
		for _, it := range b.Items {
			if !it.RetrievedAt.Equal(b.RetrievedAt) {
				t.Fatalf("混代读取：条目 %v ≠ 批次元数据 %v", it.RetrievedAt, b.RetrievedAt)
			}
		}
	}
	close(stop)
	wg.Wait()
}

// 验收条款：迁移失败回滚，schema 版本不变，且已有数据完好。
func TestMigrationFailureRollsBack(t *testing.T) {
	s, path := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180.25")); err != nil {
		t.Fatal(err)
	}
	bad := []migration{{version: 99, sql: `THIS IS NOT SQL;`}}
	if err := s.migrate(bad, testLog()); err == nil {
		t.Fatal("非法迁移应报错")
	}
	var v int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if want := migrations[len(migrations)-1].version; v != want {
		t.Fatalf("失败迁移不应推进版本（当前 schema v%d），got %d", want, v)
	}
	// 迁移前备份必须存在（库文件非空 + 有待办迁移）
	backups, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "backup", "*.bak"))
	if len(backups) == 0 {
		t.Error("迁移前应生成备份文件")
	}
	// 原数据完好
	list, err := s.ListRules()
	if err != nil || len(list) != 1 {
		t.Fatalf("回滚后原数据应完好: %v, %d", err, len(list))
	}
}

// 验收条款（v5）：目录整表替换——消失账户退出、first_seen 保留、
// generation 递增、空列表拒绝（失败响应不清空旧目录）。
func TestAccountCatalogReplaceSemantics(t *testing.T) {
	s, _ := openTemp(t)
	a1 := Account{AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"}
	a2 := Account{AccountID: "222", TrdEnv: "SIMULATE", AccType: "CASH",
		SimAccType: "STOCK", TrdMarketAuth: []string{"HK"}, AccStatus: "ACTIVE"}
	if err := s.ReplaceAccounts([]Account{a1, a2}); err != nil {
		t.Fatal(err)
	}
	first, err := s.Accounts()
	if err != nil || len(first) != 2 {
		t.Fatalf("第一代目录应有 2 个账户: %v %d", err, len(first))
	}
	gen1 := first[0].Generation
	firstSeen111 := first[0].FirstSeen

	time.Sleep(5 * time.Millisecond) // 让 validated_at 可区分
	// 第二次刷新：222 消失（被券商移除），111 存活
	if err := s.ReplaceAccounts([]Account{a1}); err != nil {
		t.Fatal(err)
	}
	second, err := s.Accounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 || second[0].AccountID != "111" {
		t.Fatalf("被移除账户应退出目录: %+v", second)
	}
	if second[0].Generation != gen1+1 {
		t.Errorf("generation 应递增: %d -> %d", gen1, second[0].Generation)
	}
	if !second[0].FirstSeen.Equal(firstSeen111) {
		t.Error("存活账户的 first_seen 应保留")
	}
	if !second[0].ValidatedAt.After(second[0].FirstSeen) {
		t.Error("validated_at 应更新")
	}
}

// 验收条款（milestone 2 review 5073335209 finding 2）：完整成功的空目录是
// 合法替换——清空目录、generation 继续单调递增，最后一个被移除的账户不会
// 永远滞留；「从未刷新」与「真实为空」可区分。
func TestEmptyCatalogIsCompleteReplacement(t *testing.T) {
	s, _ := openTemp(t)
	// 新库：从未有过完整刷新
	meta0, err := s.CatalogMeta()
	if err != nil {
		t.Fatal(err)
	}
	if meta0.Generation != 0 || meta0.ReplacedAt != nil {
		t.Fatalf("新库应为 generation=0 / replaced_at=nil（身份未知），got %+v", meta0)
	}

	a1 := Account{AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"}
	if err := s.ReplaceAccounts([]Account{a1}); err != nil {
		t.Fatal(err)
	}
	meta1, _ := s.CatalogMeta()
	if meta1.Generation != 1 || meta1.ReplacedAt == nil {
		t.Fatalf("首次刷新后 generation 应为 1: %+v", meta1)
	}

	// 完整成功的空结果：账户在券商侧被全部移除
	if err := s.ReplaceAccounts(nil); err != nil {
		t.Fatalf("完整成功的空目录替换应被接受: %v", err)
	}
	accts, err := s.Accounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(accts) != 0 {
		t.Fatalf("空替换后目录应为空（旧账户不得滞留）: %+v", accts)
	}
	meta2, _ := s.CatalogMeta()
	if meta2.Generation != 2 {
		t.Fatalf("空替换也应推进 generation: %+v", meta2)
	}

	// 空目录之后再次刷新：generation 不回退、不重复
	if err := s.ReplaceAccounts([]Account{a1}); err != nil {
		t.Fatal(err)
	}
	meta3, _ := s.CatalogMeta()
	if meta3.Generation != 3 {
		t.Fatalf("generation 必须跨空目录单调递增: %+v", meta3)
	}
	third, _ := s.Accounts()
	if len(third) != 1 || third[0].Generation != 3 {
		t.Fatalf("重建目录应携带最新 generation: %+v", third)
	}
}

func micros(s string) *money.Micros {
	v, err := money.ParseDecimal(s)
	if err != nil {
		panic(err)
	}
	return &v
}

// 验收条款：快照整批替换 + 键完整性 + quote 时间为 null 的表示 +
// 空仓与「从未拉取」的区分（milestone 3 review finding 2）。
func TestSnapshotsReplaceAndLoad(t *testing.T) {
	s, _ := openTemp(t)

	// 从未拉取：Exists=false
	if b, err := s.SnapshotBatch("111", "SIMULATE"); err != nil || b.Exists {
		t.Fatalf("从未拉取应为 Exists=false: %+v %v", b, err)
	}

	qt := time.Date(2026, 8, 27, 13, 30, 0, 0, time.UTC)
	at1 := time.Date(2026, 8, 27, 13, 31, 0, 0, time.UTC)
	batch1 := []PositionSnapshot{
		{Market: "US", Code: "US.AAPL", Name: "Apple", Qty: 5 * money.Scale,
			CostPrice: micros("180.25"), CurrentPrice: 191_452_300, Currency: "USD",
			QuoteAsOf: &qt, QuoteTimeSource: "broker", RetrievedAt: at1},
		{Market: "US", Code: "US.NVDA", Name: "NVIDIA", Qty: money.Scale / 2,
			CostPrice: nil, CurrentPrice: 900 * money.Scale, Currency: "USD",
			QuoteAsOf: nil, QuoteTimeSource: "unknown", RetrievedAt: at1},
	}
	if err := s.ReplaceSnapshots("111", "SIMULATE", at1, batch1); err != nil {
		t.Fatal(err)
	}
	b, err := s.SnapshotBatch("111", "SIMULATE")
	if err != nil || !b.Exists || len(b.Items) != 2 {
		t.Fatalf("应有 2 条快照: %v %+v", err, b)
	}
	if !b.RetrievedAt.Equal(at1) {
		t.Errorf("批次时间失真: %v", b.RetrievedAt)
	}
	got := b.Items
	if got[0].Code != "US.AAPL" || !got[0].QuoteAsOf.Equal(qt) || got[0].QuoteTimeSource != "broker" {
		t.Errorf("AAPL 快照失真: %+v", got[0])
	}
	if got[0].CostPrice == nil || *got[0].CostPrice != 180_250_000 {
		t.Errorf("成本往返失真: %v", got[0].CostPrice)
	}
	// 未知成本往返保持 NULL，不得变成 0
	if got[1].CostPrice != nil {
		t.Errorf("未知成本应保持 null: %v", *got[1].CostPrice)
	}
	if got[1].QuoteAsOf != nil || got[1].QuoteTimeSource != "unknown" {
		t.Errorf("缺失券商时间应为 null+unknown: %+v", got[1])
	}

	// 清仓 = 空批次合法：条目清空但批次元数据存在（≠ 从未拉取）
	at2 := at1.Add(time.Hour)
	if err := s.ReplaceSnapshots("111", "SIMULATE", at2, nil); err != nil {
		t.Fatal(err)
	}
	b, err = s.SnapshotBatch("111", "SIMULATE")
	if err != nil || !b.Exists || len(b.Items) != 0 {
		t.Fatalf("清仓应为 Exists=true + 空条目: %v %+v", err, b)
	}
	if !b.RetrievedAt.Equal(at2) {
		t.Errorf("空批次也应更新批次时间: %v", b.RetrievedAt)
	}
	// 不同账户互不影响
	if err := s.ReplaceSnapshots("222", "SIMULATE", at1, batch1[:1]); err != nil {
		t.Fatal(err)
	}
	if b, _ := s.SnapshotBatch("111", "SIMULATE"); len(b.Items) != 0 {
		t.Error("账户隔离被破坏")
	}
}

// 验收条款（milestone 2 review 5073335209 finding 1）：规则状态转移的权威
// 顺序是「SQLite CAS 提交成功 → 内存应用」。覆盖触发/过期的成功与失败路径、
// CAS 去重、以及重启后内存与权威库一致。
func TestRuleTransitionAuthority(t *testing.T) {
	s, path := openTemp(t)
	eng := rules.NewEngine()
	p := func(v string) money.Micros { m, _ := money.ParseDecimal(v); return m }

	r1 := eng.Prepare(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: p("180"), Note: "止损"})
	if err := s.InsertRule(r1); err != nil {
		t.Fatal(err)
	}
	eng.Publish(r1)
	past := time.Now().Add(-time.Hour)
	r2 := eng.Prepare(rules.Rule{Code: "US.NVDA", Direction: rules.Above, Price: p("900"), Note: "止盈", ValidUntil: &past})
	if err := s.InsertRule(r2); err != nil {
		t.Fatal(err)
	}
	eng.Publish(r2)

	// 成功路径：触发提案 CAS 落库后内存/DB 状态与版本一致
	hits, err := eng.EvaluateAndCommitQualified(s, func() bool { return true }, "US.AAPL", p("175"))
	if err != nil || len(hits) != 1 {
		t.Fatalf("应触发 1 条: hits=%d err=%v", len(hits), err)
	}
	// 过期路径：按时间扫描的过期转移同样被持久化
	if n, err := eng.ExpireDue(s, time.Now()); err != nil || n != 1 {
		t.Fatalf("过期转移落库失败: n=%d err=%v", n, err)
	}
	dbRules, err := s.ListRules()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]rules.Rule{}
	for _, r := range dbRules {
		byID[r.ID] = r
	}
	if byID[r1.ID].Status != rules.StatusTriggered || byID[r1.ID].Version != 2 {
		t.Errorf("权威库应为 triggered v2: %+v", byID[r1.ID])
	}
	if byID[r2.ID].Status != rules.StatusExpired || byID[r2.ID].Version != 2 {
		t.Errorf("权威库应为 expired v2: %+v", byID[r2.ID])
	}
	for _, m := range eng.List() {
		if m.Status != byID[m.ID].Status || m.Version != byID[m.ID].Version {
			t.Errorf("内存与权威库分叉: mem=%+v db=%+v", m, byID[m.ID])
		}
	}

	// CAS 去重：基于旧版本的重复提案必须拿到 ErrStaleTransition
	if _, err := s.ApplyRuleTransition(r1.ID, 1, rules.StatusActive, rules.StatusTriggered); !errors.Is(err, rules.ErrStaleTransition) {
		t.Fatalf("旧版本提案应 CAS 未命中, got %v", err)
	}

	// 失败路径：DB 不可用时提交失败，内存保持 active 不分叉
	r3 := eng.Prepare(rules.Rule{Code: "US.TSLA", Direction: rules.Below, Price: p("200"), Note: "n"})
	if err := s.InsertRule(r3); err != nil {
		t.Fatal(err)
	}
	eng.Publish(r3)
	_ = s.Close()
	hits, err = eng.EvaluateAndCommitQualified(s, func() bool { return true }, "US.TSLA", p("100"))
	if err == nil || len(hits) != 0 {
		t.Fatalf("DB 关闭时提交应失败且无触发: hits=%d err=%v", len(hits), err)
	}
	for _, m := range eng.List() {
		if m.ID == r3.ID && (m.Status != rules.StatusActive || m.Version != 1) {
			t.Fatalf("落库失败后内存不得改变: %+v", m)
		}
	}

	// 重启一致性：Hydrate 后内存 = 权威库；未提交的转移不存在
	s2, err := Open(path, testLog())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	persisted, err := s2.ListRules()
	if err != nil {
		t.Fatal(err)
	}
	eng2 := rules.NewEngine()
	eng2.Hydrate(persisted)
	byID2 := map[string]rules.Rule{}
	for _, r := range eng2.List() {
		byID2[r.ID] = r
	}
	if byID2[r1.ID].Status != rules.StatusTriggered || byID2[r1.ID].Version != 2 {
		t.Errorf("重启后触发状态应存活: %+v", byID2[r1.ID])
	}
	if byID2[r2.ID].Status != rules.StatusExpired || byID2[r2.ID].Version != 2 {
		t.Errorf("重启后过期状态应存活: %+v", byID2[r2.ID])
	}
	if byID2[r3.ID].Status != rules.StatusActive || byID2[r3.ID].Version != 1 {
		t.Errorf("未提交的转移不得出现在权威库: %+v", byID2[r3.ID])
	}
	// 重启后失败的触发自然重试成功
	if hits, err := eng2.EvaluateAndCommitQualified(s2, func() bool { return true }, "US.TSLA", p("100")); err != nil || len(hits) != 1 {
		t.Fatalf("重启后应重试触发成功: hits=%d err=%v", len(hits), err)
	}
}

// 验收条款（finding 3）：持久化数据损坏必须可观测——必填字段损坏报错并带
// 上下文；可选的 quote_as_of 损坏显式降级为 null/unknown，绝不伪造时间。
func TestCorruptPersistedDataIsObservable(t *testing.T) {
	s, _ := openTemp(t)

	// 规则 created_at 损坏 → ListRules 报错
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180.25")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE rules SET created_at='not-a-time' WHERE id='r1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListRules(); err == nil {
		t.Error("损坏的 created_at 应报错而非静默返回零值时间")
	}

	// 账户授权 JSON 损坏 → Accounts 报错
	a1 := Account{AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"}
	if err := s.ReplaceAccounts([]Account{a1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE accounts SET trdmarket_auth='{broken'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accounts(); err == nil {
		t.Error("损坏的 trdmarket_auth 应报错而非静默置 nil")
	}

	// 快照：可选 quote_as_of 损坏 → 降级 null/unknown；必填 retrieved_at 损坏 → 报错
	qt := time.Date(2026, 8, 27, 13, 30, 0, 0, time.UTC)
	batch := []PositionSnapshot{{Market: "US", Code: "US.AAPL", Qty: money.Scale,
		CostPrice: micros("1"), CurrentPrice: money.Scale, Currency: "USD",
		QuoteAsOf: &qt, QuoteTimeSource: "broker", RetrievedAt: time.Now()}}
	if err := s.ReplaceSnapshots("111", "SIMULATE", time.Now(), batch); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE position_snapshots SET quote_as_of='garbage'`); err != nil {
		t.Fatal(err)
	}
	got, err := s.SnapshotBatch("111", "SIMULATE")
	if err != nil {
		t.Fatalf("可选字段损坏不应阻断读取: %v", err)
	}
	if got.Items[0].QuoteAsOf != nil || got.Items[0].QuoteTimeSource != "unknown" {
		t.Errorf("损坏的 quote_as_of 应降级为 null/unknown（绝不能出现公元元年时间）: %+v", got.Items[0])
	}
	if _, err := s.db.Exec(`UPDATE position_snapshots SET retrieved_at='garbage'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SnapshotBatch("111", "SIMULATE"); err == nil {
		t.Error("损坏的 retrieved_at 应报错")
	}
	// 批次元数据损坏同样可观测
	if _, err := s.db.Exec(`UPDATE snapshot_meta SET retrieved_at='garbage'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SnapshotBatch("111", "SIMULATE"); err == nil {
		t.Error("损坏的 snapshot_meta retrieved_at 应报错")
	}
}

// 验收条款（finding 4）：拿不到一致备份时必须中止迁移，schema 与数据不变。
// 故障注入：用同名文件占住 backup 目录使备份不可创建。
func TestBackupFailureAbortsMigration(t *testing.T) {
	s, path := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180.25")); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(filepath.Dir(path), "backup")
	if err := os.RemoveAll(backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	next := []migration{{version: 99, sql: `CREATE TABLE t99 (id INTEGER PRIMARY KEY);`}}
	if err := s.migrate(next, testLog()); err == nil {
		t.Fatal("备份失败必须中止迁移")
	}
	// schema 版本未推进、迁移 SQL 未执行
	var v int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if want := migrations[len(migrations)-1].version; v != want {
		t.Fatalf("中止的迁移不得推进 schema 版本（当前 v%d），got %d", want, v)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM t99`).Scan(&n); err == nil {
		t.Error("中止的迁移不得留下新表 t99")
	}
	// 原有数据完好
	list, err := s.ListRules()
	if err != nil || len(list) != 1 {
		t.Fatalf("中止迁移后数据应完好: %v, %d", err, len(list))
	}
}
