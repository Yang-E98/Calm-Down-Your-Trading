package portfolio

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "p.db"), testLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func p(s string) money.Micros {
	v, err := money.ParseDecimal(s)
	if err != nil {
		panic(err)
	}
	return v
}

// cp 返回定点数指针（可空成本字段用）。
func cp(s string) *money.Micros {
	v := p(s)
	return &v
}

// fakeBroker 可注入各环节故障、统计调用次数，并支持在 Positions 中
// 阻塞（代际交错测试用）。
type fakeBroker struct {
	mu               sync.Mutex
	accounts         []provider.Account
	accountsErr      error
	positions        []provider.Position
	positionsErr     error
	quotes           []provider.Quote
	quotesErr        error
	subErr           error
	positionsCalls   int
	positionsEntered chan struct{} // 非 nil：进入 Positions 时发信号
	positionsGate    chan struct{} // 非 nil：阻塞直到该通道被关闭
}

func (f *fakeBroker) Accounts(context.Context) ([]provider.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts, f.accountsErr
}

func (f *fakeBroker) Positions(_ context.Context, _, _ string) ([]provider.Position, error) {
	f.mu.Lock()
	f.positionsCalls++
	entered, gate := f.positionsEntered, f.positionsGate
	pos, err := f.positions, f.positionsErr
	f.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if gate != nil {
		<-gate // 挂起：模拟慢速在途请求
	}
	return pos, err
}

func (f *fakeBroker) Funds(context.Context, string, string) (provider.Funds, error) {
	return provider.Funds{}, nil
}

func (f *fakeBroker) Subscribe(context.Context, []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subErr
}

func (f *fakeBroker) Unsubscribe(context.Context, []string) error { return nil }

func (f *fakeBroker) BasicQuotes(context.Context, []string) ([]provider.Quote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.quotes, f.quotesErr
}

func eligibleAcc(id string) provider.Account {
	return provider.Account{AccountID: id, TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"}
}

func newService(t *testing.T, st *store.Store, b provider.Broker, configured string) *Service {
	t.Helper()
	s := NewService(testLog(), st, configured)
	if b != nil {
		s.SetBroker(b)
	}
	return s
}

// ---- 账户资格与选择 ----

// 唯一合格账户自动选定；HK/禁用/实盘/期权账户不得制造假歧义（Brief v5 资格筛选）。
func TestAutoSelectSingleEligibleAmongNoise(t *testing.T) {
	b := &fakeBroker{accounts: []provider.Account{
		eligibleAcc("111"),
		{AccountID: "222", TrdEnv: "SIMULATE", SimAccType: "STOCK",
			TrdMarketAuth: []string{"HK"}, AccStatus: "ACTIVE"}, // 无 US 权限
		{AccountID: "333", TrdEnv: "SIMULATE", SimAccType: "STOCK",
			TrdMarketAuth: []string{"US"}, AccStatus: "DISABLED"}, // 禁用
		{AccountID: "444", TrdEnv: "REAL", SimAccType: "",
			TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"}, // 实盘
		{AccountID: "555", TrdEnv: "SIMULATE", SimAccType: "OPTION",
			TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"}, // 期权模拟
	}}
	st := testStore(t)
	s := newService(t, st, b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("唯一合格账户应自动选定: %v", err)
	}
	if env.AccountID != "111" || env.TrdEnv != "SIMULATE" || env.Source != SourceLive || env.Stale {
		t.Errorf("信封身份/来源错误: %+v", env)
	}
	// 完整成功的账户列表应刷新目录（全部 5 个账户，含不合格的）
	accts, err := st.Accounts()
	if err != nil || len(accts) != 5 {
		t.Errorf("目录应被完整刷新: %v %d", err, len(accts))
	}
	meta, _ := st.CatalogMeta()
	if meta.Generation != 1 {
		t.Errorf("目录 generation 应为 1: %+v", meta)
	}
}

// 验收条款（真实 OpenD 验收阻塞修复）：STOCK_AND_OPTION 型美股保证金
// 模拟账户（实测线路值）必须被资格判定接受并可自动选定。
func TestStockAndOptionAccountIsEligible(t *testing.T) {
	b := &fakeBroker{
		accounts: []provider.Account{{
			AccountID: "281756", TrdEnv: "SIMULATE", AccType: "MARGIN",
			SimAccType: "STOCK_AND_OPTION", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE",
		}},
		positions: []provider.Position{{Market: "US", Code: "US.AAPL", Qty: p("1"),
			CostPrice: cp("100"), CurrentPrice: p("104"), Currency: "USD"}},
	}
	s := newService(t, testStore(t), b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("STOCK_AND_OPTION 账户应合格并自动选定: %v", err)
	}
	if env.AccountID != "281756" || env.Source != SourceLive {
		t.Errorf("信封错误: %+v", env)
	}
}

func TestSelectionRequiredWithMultipleEligible(t *testing.T) {
	b := &fakeBroker{accounts: []provider.Account{eligibleAcc("111"), eligibleAcc("222")}}
	s := newService(t, testStore(t), b, "")
	_, err := s.Positions(context.Background())
	se, ok := AsStateError(err)
	if !ok || se.Code != CodeSelectionRequired {
		t.Fatalf("多合格账户应返回 selection_required: %v", err)
	}
	if len(se.Candidates) != 2 {
		t.Errorf("候选列表应含 2 个账户: %+v", se.Candidates)
	}
}

func TestIdentityUnavailableWhenNoEligible(t *testing.T) {
	b := &fakeBroker{accounts: []provider.Account{
		{AccountID: "9", TrdEnv: "REAL", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"},
	}}
	s := newService(t, testStore(t), b, "")
	_, err := s.Positions(context.Background())
	se, ok := AsStateError(err)
	if !ok || se.Code != CodeIdentityUnavailable {
		t.Fatalf("无合格账户应返回 identity_unavailable: %v", err)
	}
}

// 验收条款（Brief v4）：首次离线启动、无任何身份证据 → identity_unavailable + 空候选。
func TestOfflineFirstStartIdentityUnavailable(t *testing.T) {
	s := newService(t, testStore(t), nil, "")
	_, err := s.Positions(context.Background())
	se, ok := AsStateError(err)
	if !ok || se.Code != CodeIdentityUnavailable {
		t.Fatalf("首次离线启动应返回 identity_unavailable: %v", err)
	}
	if len(se.Candidates) != 0 {
		t.Errorf("候选列表必须为空（系统不假装知道未观察过的东西）: %+v", se.Candidates)
	}
}

// 离线 + 目录唯一历史账户 → 快照模式。
func TestOfflineSingleCachedAccountServesSnapshot(t *testing.T) {
	st := testStore(t)
	if err := st.ReplaceAccounts([]store.Account{{
		AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE",
	}}); err != nil {
		t.Fatal(err)
	}
	seedSnapshot(t, st, "111")
	s := newService(t, st, nil, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("离线唯一历史账户应服务快照: %v", err)
	}
	if env.Source != SourceSnapshot || !env.Stale || env.AccountID != "111" {
		t.Errorf("快照信封错误: %+v", env)
	}
}

func TestOfflineMultipleCachedSelectionRequired(t *testing.T) {
	st := testStore(t)
	if err := st.ReplaceAccounts([]store.Account{
		{AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN", SimAccType: "STOCK",
			TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"},
		{AccountID: "222", TrdEnv: "SIMULATE", AccType: "CASH", SimAccType: "STOCK",
			TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE"},
	}); err != nil {
		t.Fatal(err)
	}
	s := newService(t, st, nil, "")
	_, err := s.Positions(context.Background())
	se, ok := AsStateError(err)
	if !ok || se.Code != CodeSelectionRequired || len(se.Candidates) != 2 {
		t.Fatalf("离线多候选应返回 selection_required: %v", err)
	}
}

// 配置账户离线直接采用（快照模式），不需要任何目录证据。
func TestConfiguredAccountOfflineServesSnapshot(t *testing.T) {
	st := testStore(t)
	seedSnapshot(t, st, "777")
	s := newService(t, st, nil, "777")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("配置账户离线应服务快照: %v", err)
	}
	if env.AccountID != "777" || env.Source != SourceSnapshot || !env.Stale {
		t.Errorf("配置账户快照信封错误: %+v", env)
	}
}

// 配置账户在完整实时列表中不存在 → 降级 selection_required 并携带真实候选。
func TestConfiguredAccountMissingFromLiveList(t *testing.T) {
	b := &fakeBroker{accounts: []provider.Account{eligibleAcc("111")}}
	s := newService(t, testStore(t), b, "999")
	_, err := s.Positions(context.Background())
	se, ok := AsStateError(err)
	if !ok || se.Code != CodeSelectionRequired {
		t.Fatalf("配置账户缺失应降级: %v", err)
	}
	if len(se.Candidates) != 1 || se.Candidates[0].AccountID != "111" {
		t.Errorf("候选应为实时合格账户: %+v", se.Candidates)
	}
}

// ---- 实时批次、盈亏与快照 ----

func seedSnapshot(t *testing.T, st *store.Store, accountID string) {
	t.Helper()
	qt := time.Date(2026, 8, 28, 20, 0, 0, 0, time.UTC)
	at := time.Date(2026, 8, 28, 20, 5, 0, 0, time.UTC)
	if err := st.ReplaceSnapshots(accountID, "SIMULATE", at, []store.PositionSnapshot{{
		Market: "US", Code: "US.AAPL", Name: "Apple",
		Qty: p("5"), CostPrice: cp("180.25"), CurrentPrice: p("190"),
		Currency: "USD", QuoteAsOf: &qt, QuoteTimeSource: "broker",
		RetrievedAt: at,
	}}); err != nil {
		t.Fatal(err)
	}
}

// 实时成功：定点盈亏正确、报价合并、快照落库、信封 live。
func TestLiveFetchComputesFixedPointPL(t *testing.T) {
	qt := time.Date(2026, 9, 1, 14, 30, 0, 0, time.UTC)
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{
			Market: "US", Code: "US.AAPL", Name: "Apple",
			Qty: p("2"), CostPrice: cp("100"), CurrentPrice: p("104"), Currency: "USD",
		}},
		quotes: []provider.Quote{{
			Code: "US.AAPL", CurPrice: p("105"), QuoteAsOf: &qt, QuoteTimeSource: "broker",
		}},
	}
	st := testStore(t)
	s := newService(t, st, b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Items) != 1 {
		t.Fatalf("应有 1 条持仓: %+v", env)
	}
	it := env.Items[0]
	// 现价来自报价（105，覆盖持仓自带的 104）；盈亏在定点域：
	// PL = (105-100)×2 = 10；收益率 = 10/(100×2) = 0.05
	if it.CurrentPrice != p("105") {
		t.Errorf("现价应采用报价: %s", it.CurrentPrice)
	}
	if it.Side != "LONG" {
		t.Errorf("多头 side 应为 LONG: %s", it.Side)
	}
	if it.PLValue == nil || *it.PLValue != p("10") {
		t.Errorf("盈亏金额应为 10: %v", it.PLValue)
	}
	if it.PLRatio == nil || *it.PLRatio != p("0.05") {
		t.Errorf("盈亏比例应为 0.05: %v", it.PLRatio)
	}
	if it.QuoteAsOf == nil || !it.QuoteAsOf.Equal(qt) || it.QuoteTimeSource != "broker" {
		t.Errorf("报价时间未合并: %v %s", it.QuoteAsOf, it.QuoteTimeSource)
	}
	// 快照已整批落库
	batch, err := st.SnapshotBatch("111", "SIMULATE")
	if err != nil || !batch.Exists || len(batch.Items) != 1 || batch.Items[0].CurrentPrice != p("105") {
		t.Errorf("实时成功后快照应落库: %v %+v", err, batch)
	}
}

// 验收条款（milestone 3 review finding 3）：空头以负数量编码，盈亏公式
// 对空头方向自然成立（价格下跌 = 盈利）。
func TestShortPositionPL(t *testing.T) {
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{
			Market: "US", Code: "US.TSLA", Qty: p("-5"), // adapter 对 Short 产出负数量
			CostPrice: cp("100"), CurrentPrice: p("90"), Currency: "USD",
		}},
	}
	s := newService(t, testStore(t), b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	it := env.Items[0]
	if it.Side != "SHORT" {
		t.Errorf("负数量 side 应为 SHORT: %s", it.Side)
	}
	// 空头：价格 100→90，PL = (90−100)×(−5) = +50；收益率 = 50/|100×(−5)| = 0.1
	if it.PLValue == nil || *it.PLValue != p("50") {
		t.Errorf("空头下跌应盈利 50: %v", it.PLValue)
	}
	if it.PLRatio == nil || *it.PLRatio != p("0.1") {
		t.Errorf("空头收益率应为 0.1: %v", it.PLRatio)
	}
}

// 验收条款（finding 3）：券商未提供有效成本 → 成本与盈亏诚实置 null，
// 绝不按成本 0 冒算出假盈利。
func TestNilCostYieldsNullPL(t *testing.T) {
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{
			Market: "US", Code: "US.AAPL", Qty: p("5"),
			CostPrice: nil, CurrentPrice: p("190"), Currency: "USD",
		}},
	}
	st := testStore(t)
	s := newService(t, st, b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	it := env.Items[0]
	if it.CostPrice != nil || it.PLValue != nil || it.PLRatio != nil {
		t.Errorf("成本未知时成本/盈亏必须全为 null: %+v", it)
	}
	// 未知成本经快照往返仍为 null
	batch, _ := st.SnapshotBatch("111", "SIMULATE")
	if len(batch.Items) != 1 || batch.Items[0].CostPrice != nil {
		t.Errorf("快照不得把未知成本变成 0: %+v", batch.Items)
	}
}

// 报价失败不算批次失败：使用持仓自带市价，时间诚实标注 unknown。
func TestQuoteFailureDegradesToUnknownTime(t *testing.T) {
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{
			Market: "US", Code: "US.AAPL", Qty: p("1"),
			CostPrice: cp("100"), CurrentPrice: p("104"), Currency: "USD",
		}},
		quotesErr: errors.New("qot 未订阅"),
	}
	s := newService(t, testStore(t), b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	it := env.Items[0]
	if env.Source != SourceLive || it.CurrentPrice != p("104") {
		t.Errorf("应使用持仓自带市价且仍为 live: %+v", it)
	}
	if it.QuoteAsOf != nil || it.QuoteTimeSource != "unknown" {
		t.Errorf("无报价时间必须 null/unknown: %v %s", it.QuoteAsOf, it.QuoteTimeSource)
	}
}

// 成本显式为零：盈亏金额照常计算，比例（基数为零）诚实置 null。
func TestZeroCostRatioIsNull(t *testing.T) {
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{
			Market: "US", Code: "US.FREE", Qty: p("10"),
			CostPrice: cp("0"), CurrentPrice: p("3"), Currency: "USD",
		}},
	}
	s := newService(t, testStore(t), b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	it := env.Items[0]
	if it.PLRatio != nil {
		t.Errorf("零成本比例应为 null: %v", *it.PLRatio)
	}
	if it.PLValue == nil || *it.PLValue != p("30") {
		t.Errorf("零成本盈亏金额应照常计算: %v", it.PLValue)
	}
}

// 验收条款（Brief v5 部分失败）：实时批次失败 → 旧快照完整保留并以
// snapshot/stale=true 返回；失败批次绝不标 live。
func TestLiveFailureFallsBackToSnapshot(t *testing.T) {
	st := testStore(t)
	if err := st.ReplaceAccounts([]store.Account{{
		AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE",
	}}); err != nil {
		t.Fatal(err)
	}
	seedSnapshot(t, st, "111")
	b := &fakeBroker{
		accounts:     []provider.Account{eligibleAcc("111")},
		positionsErr: errors.New("OpenD 调用超时"),
	}
	s := newService(t, st, b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("有旧快照时应回退而非报错: %v", err)
	}
	if env.Source != SourceSnapshot || !env.Stale {
		t.Fatalf("失败批次不得标 live: %+v", env)
	}
	// 信封时间 = 快照原始取数时间，不冒充现在
	want := time.Date(2026, 8, 28, 20, 5, 0, 0, time.UTC)
	if !env.RetrievedAt.Equal(want) {
		t.Errorf("retrieved_at 应为快照原始时间: %v", env.RetrievedAt)
	}
	// 旧快照原样保留
	batch, _ := st.SnapshotBatch("111", "SIMULATE")
	if len(batch.Items) != 1 || batch.Items[0].CurrentPrice != p("190") {
		t.Errorf("旧快照被污染: %+v", batch.Items)
	}
}

// checked 运算溢出 → 整批拒绝 → 回退旧快照，旧快照不被部分覆盖。
func TestOverflowRejectsBatchAndPreservesSnapshot(t *testing.T) {
	st := testStore(t)
	if err := st.ReplaceAccounts([]store.Account{{
		AccountID: "111", TrdEnv: "SIMULATE", AccType: "MARGIN",
		SimAccType: "STOCK", TrdMarketAuth: []string{"US"}, AccStatus: "ACTIVE",
	}}); err != nil {
		t.Fatal(err)
	}
	seedSnapshot(t, st, "111")
	huge := money.Micros(1 << 62)
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{
			{Market: "US", Code: "US.AAPL", Qty: p("1"),
				CostPrice: cp("100"), CurrentPrice: p("105"), Currency: "USD"}, // 正常
			{Market: "US", Code: "US.HUGE", Qty: huge,
				CostPrice: cp("0.01"), CurrentPrice: huge, Currency: "USD"}, // Mul 溢出
		},
	}
	s := newService(t, st, b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("溢出批次应回退快照: %v", err)
	}
	if env.Source != SourceSnapshot || !env.Stale || len(env.Items) != 1 || env.Items[0].Code != "US.AAPL" {
		t.Fatalf("应返回旧快照: %+v", env)
	}
	batch, _ := st.SnapshotBatch("111", "SIMULATE")
	if len(batch.Items) != 1 || batch.Items[0].CurrentPrice != p("190") {
		t.Errorf("溢出批次不得部分覆盖旧快照: %+v", batch.Items)
	}
}

// 既无实时也无快照 → no_position_data（HTTP 503）。
func TestNoLiveNoSnapshot503(t *testing.T) {
	b := &fakeBroker{
		accounts:     []provider.Account{eligibleAcc("111")},
		positionsErr: errors.New("down"),
	}
	s := newService(t, testStore(t), b, "")
	_, err := s.Positions(context.Background())
	se, ok := AsStateError(err)
	if !ok || se.Code != CodeNoPositionData {
		t.Fatalf("无数据应返回 no_position_data: %v", err)
	}
}

// TTL 缓存：窗口内第二次调用不再访问券商。
func TestTTLCacheAvoidsRefetch(t *testing.T) {
	b := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{Market: "US", Code: "US.AAPL", Qty: p("1"),
			CostPrice: cp("100"), CurrentPrice: p("104"), Currency: "USD"}},
	}
	s := newService(t, testStore(t), b, "")
	base := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	now := base
	s.now = func() time.Time { return now }

	if _, err := s.Positions(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = base.Add(2 * time.Second) // TTL 5s 内
	if _, err := s.Positions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.positionsCalls != 1 {
		t.Errorf("TTL 内应命中缓存，实际调用 %d 次", b.positionsCalls)
	}
	now = base.Add(10 * time.Second) // TTL 过期
	if _, err := s.Positions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.positionsCalls != 2 {
		t.Errorf("TTL 过期应重新拉取，实际调用 %d 次", b.positionsCalls)
	}
}

// 空持仓（清仓）是合法实时结果：空 items + 空快照批次（含元数据）。
func TestEmptyPositionsIsValidLive(t *testing.T) {
	st := testStore(t)
	seedSnapshot(t, st, "111") // 旧快照会被空批次合法替换（清仓）
	b := &fakeBroker{accounts: []provider.Account{eligibleAcc("111")}}
	s := newService(t, st, b, "")
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if env.Source != SourceLive || len(env.Items) != 0 {
		t.Fatalf("清仓应为合法 live 空信封: %+v", env)
	}
	batch, _ := st.SnapshotBatch("111", "SIMULATE")
	if !batch.Exists || len(batch.Items) != 0 {
		t.Errorf("清仓后应为空批次 + 元数据存在: %+v", batch)
	}
}

// 验收条款（milestone 3 review finding 2）：完整成功的空仓在离线/重启后
// 返回空快照信封，而不是假的 no_position_data 503。
func TestEmptyPortfolioSurvivesOffline(t *testing.T) {
	st := testStore(t)
	b := &fakeBroker{accounts: []provider.Account{eligibleAcc("111")}} // 空持仓
	s := newService(t, st, b, "")
	if _, err := s.Positions(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 断线：目录里有唯一合格账户，应服务空快照而不是 503
	s.SetBroker(nil)
	env, err := s.Positions(context.Background())
	if err != nil {
		t.Fatalf("空仓离线应返回空快照信封: %v", err)
	}
	if env.Source != SourceSnapshot || !env.Stale || len(env.Items) != 0 {
		t.Errorf("空仓离线信封错误: %+v", env)
	}
	if env.AccountID != "111" {
		t.Errorf("信封应携带账户身份: %+v", env)
	}
}

// 验收条款（finding 1）：连接代际——断线立即失效 live 缓存；重连后
// 用新的完整账户列表重新校验（旧选定账户可能已被移除）。
func TestSetBrokerInvalidatesCacheAndSelection(t *testing.T) {
	st := testStore(t)
	b1 := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{Market: "US", Code: "US.AAPL", Qty: p("1"),
			CostPrice: cp("100"), CurrentPrice: p("104"), Currency: "USD"}},
	}
	s := newService(t, st, b1, "")
	env, err := s.Positions(context.Background())
	if err != nil || env.Source != SourceLive {
		t.Fatalf("首次应为 live: %v %+v", err, env)
	}

	// 断线：TTL 未过期也不得继续用缓存冒充 live
	s.SetBroker(nil)
	env, err = s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if env.Source != SourceSnapshot || !env.Stale {
		t.Fatalf("断线后不得返回 live 缓存: %+v", env)
	}

	// 重连：券商侧 111 已被移除，只剩 222——必须重新解析而不是沿用旧选定
	b2 := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("222")},
		positions: []provider.Position{{Market: "US", Code: "US.NVDA", Qty: p("1"),
			CostPrice: cp("800"), CurrentPrice: p("900"), Currency: "USD"}},
	}
	s.SetBroker(b2)
	env, err = s.Positions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if env.AccountID != "222" || env.Source != SourceLive {
		t.Errorf("重连后应重新校验并选定新账户: %+v", env)
	}
}

// 验收条款（复审 5075117679 finding 1）：代际安全——拿着旧 broker 引用
// 的在途请求，在断线/重连（代际推进）之后不得固化旧账户、不得写快照、
// 不得发布 live 缓存。
func TestInFlightOldGenerationCannotCommit(t *testing.T) {
	st := testStore(t)
	entered := make(chan struct{})
	gate := make(chan struct{})
	b1 := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("111")},
		positions: []provider.Position{{Market: "US", Code: "US.AAPL", Qty: p("1"),
			CostPrice: cp("100"), CurrentPrice: p("104"), Currency: "USD"}},
		positionsEntered: entered,
		positionsGate:    gate,
	}
	s := newService(t, st, b1, "")

	// 旧代际请求：已完成账户解析，挂起在持仓拉取上
	type result struct {
		env *Envelope
		err error
	}
	done := make(chan result, 1)
	go func() {
		env, err := s.Positions(context.Background())
		done <- result{env, err}
	}()
	<-entered // 确认旧请求已持有旧 broker 并阻塞

	// 断线 + 重连到新代际：券商侧 111 已被移除，只剩 222
	s.SetBroker(nil)
	b2 := &fakeBroker{
		accounts: []provider.Account{eligibleAcc("222")},
		positions: []provider.Position{{Market: "US", Code: "US.NVDA", Qty: p("1"),
			CostPrice: cp("800"), CurrentPrice: p("900"), Currency: "USD"}},
	}
	s.SetBroker(b2)

	// 新代际请求正常完成并发布缓存
	env2, err := s.Positions(context.Background())
	if err != nil || env2.AccountID != "222" || env2.Source != SourceLive {
		t.Fatalf("新代际请求应正常服务 222: %v %+v", err, env2)
	}

	// 放行旧请求：其实时批次必须整体作废
	close(gate)
	old := <-done
	if old.err == nil && old.env.Source == SourceLive {
		t.Fatalf("旧代际在途请求不得发布 live 结果: %+v", old.env)
	}

	// 旧代际不得写入 111 的快照
	if batch, _ := st.SnapshotBatch("111", "SIMULATE"); batch.Exists {
		t.Error("旧代际在途请求不得写快照")
	}
	// 旧代际不得覆盖缓存/固化账户：TTL 内的下一次请求仍是 222 的 live 缓存
	env3, err := s.Positions(context.Background())
	if err != nil || env3.AccountID != "222" || env3.Source != SourceLive {
		t.Errorf("缓存/选定账户被旧代际污染: %v %+v", err, env3)
	}
	// 222 的快照完好（未被旧代际替换）
	if batch, _ := st.SnapshotBatch("222", "SIMULATE"); !batch.Exists || len(batch.Items) != 1 || batch.Items[0].Code != "US.NVDA" {
		t.Errorf("新代际快照被污染: %+v", batch)
	}
}

// 验收条款（复审 finding 4）：|成本×数量| 的绝对值在 MinInt64 边界必须
// checked 拒绝，而不是回绕成错误符号的收益率。
func TestCostBasisAbsOverflowRejects(t *testing.T) {
	minCost := money.Micros(math.MinInt64)
	cur := money.Micros(-1)
	_, err := buildItem(provider.Position{
		Market: "US", Code: "US.X", Qty: p("1"),
		CostPrice: &minCost, CurrentPrice: cur, Currency: "USD",
	}, cur, nil, "unknown")
	if err == nil {
		t.Fatal("|MinInt64| 成本基数取绝对值应溢出拒绝（整批作废），而非回绕")
	}
}
