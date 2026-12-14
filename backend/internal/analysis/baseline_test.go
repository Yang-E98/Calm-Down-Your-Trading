package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
)

func strPtr(s string) *string       { return &s }
func decPtr(s string) *money.Micros { m, _ := money.ParseDecimal(s); return &m }
func decVal(s string) money.Micros  { m, _ := money.ParseDecimal(s); return m }

func TestValidateTradingDate(t *testing.T) {
	if got, err := ValidateTradingDate(""); err != nil || got != "" {
		t.Fatalf("empty should pass: %q %v", got, err)
	}
	if got, err := ValidateTradingDate("2026-12-08"); err != nil || got != "2026-12-08" {
		t.Fatalf("valid date failed: %q %v", got, err)
	}
	for _, bad := range []string{"2026-02-30", "2026-13-01", "2026-12-8", " 2026-12-08", "2026-12-08T00:00:00Z"} {
		if _, err := ValidateTradingDate(bad); err == nil {
			t.Errorf("invalid date %q must be rejected", bad)
		}
	}
}

// 验收（BRIEF-20261208 v2 §8）：全嵌套显式白名单投影 JSON 路径断言、空仓 [] 与 null 语义、
// 绝不出现任何敏感/未知字段。
func TestProjectBaselineContextStrictAllowlistAndEmpty(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	rc := &research.Context{
		Status:           "partial",
		TrdEnv:           "REAL",
		AccType:          "MARGIN",
		Source:           "opend_cache",
		Stale:            false,
		PriceTimeQuality: "unknown",
		Funds: research.Funds{
			Status:         "complete",
			Currency:       strPtr("USD"),
			TotalAssets:    decPtr("50000.00"),
			Cash:           decPtr("10000.00"),
			MarketVal:      decPtr("40000.00"),
			CurrencyBasis:  "explicit_usd",
			ValuationBasis: "account_total_assets_usd",
			CashBasis:      "native_usd_cash_info",
			RetrievedAt:    &now,
		},
		Items: []research.Item{{
			Market:                "US",
			Code:                  "US.AAPL",
			Name:                  "Apple",
			Side:                  "LONG",
			Qty:                   decVal("10"),
			CostPrice:             nil, // 未知成本必须保持 null，绝不补零
			CurrentPrice:          decVal("200"),
			Currency:              "USD",
			PLValue:               nil,
			PLRatio:               nil,
			MarketValue:           decPtr("2000"),
			PortfolioWeight:       decPtr("0.04"),
			USBookWeight:          decPtr("0.05"),
			QuoteAsOf:             nil,
			QuoteTimeSource:       "unknown",
			InstrumentType:        "equity",
			InstrumentEvidence:    "static_info",
			InstrumentRetrievedAt: &now,
		}},
		HoldingsRetrievedAt: &now,
		HoldingsCoverage:    research.Coverage{Scope: "us_positions_returned_by_opend", Status: "complete_for_scope"},
		ValuationCoverage:   "complete",
		PortfolioWeightBasis: research.WeightBasis{
			WeightBasis: "position_market_value_over_total_assets", DenominatorScope: "account_total_assets",
			DenominatorCurrency: "USD", ValuationBasis: "account_total_assets_usd",
		},
		USBookWeightBasis: research.WeightBasis{
			WeightBasis: "position_market_value_over_us_gross_market_value", DenominatorScope: "us_book_gross",
			DenominatorCurrency: "USD", ValuationBasis: "sum_abs_position_market_value",
		},
	}

	snap, err := ProjectBaselineContext(rc)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}

	assertKeysOnly := func(name string, obj map[string]any, allowed []string) {
		t.Helper()
		allow := map[string]bool{}
		for _, k := range allowed {
			allow[k] = true
		}
		for k := range obj {
			if !allow[k] {
				t.Errorf("%s 出现未批准字段 %q", name, k)
			}
		}
	}
	assertKeysOnly("root", m, []string{
		"status", "trd_env", "acc_type", "source", "stale", "price_time_quality",
		"funds", "items", "holdings_retrieved_at", "holdings_coverage",
		"valuation_coverage", "portfolio_weight_basis", "us_book_weight_basis",
	})
	assertKeysOnly("funds", m["funds"].(map[string]any), []string{
		"status", "reason", "currency", "total_assets", "cash", "market_val",
		"currency_basis", "funds_valuation_basis", "cash_basis", "cash_reason", "retrieved_at",
	})
	assertKeysOnly("holdings_coverage", m["holdings_coverage"].(map[string]any), []string{"scope", "status", "reason"})
	wbKeys := []string{"weight_basis", "denominator_scope", "denominator_currency", "valuation_basis", "reason"}
	assertKeysOnly("portfolio_weight_basis", m["portfolio_weight_basis"].(map[string]any), wbKeys)
	assertKeysOnly("us_book_weight_basis", m["us_book_weight_basis"].(map[string]any), wbKeys)

	item0 := m["items"].([]any)[0].(map[string]any)
	assertKeysOnly("items[0]", item0, []string{
		"market", "code", "name", "side", "qty", "cost_price", "current_price", "currency",
		"pl_value", "pl_ratio", "market_value", "portfolio_weight_as_of", "us_book_weight_as_of",
		"quote_as_of", "quote_time_source", "instrument_type", "instrument_evidence",
		"instrument_retrieved_at", "reason",
	})
	if item0["cost_price"] != nil || item0["pl_value"] != nil || item0["quote_as_of"] != nil {
		t.Fatalf("未知字段必须保持 null，不得补零: %+v", item0)
	}
	// 确认绝不含任何禁止字段名
	for _, forbidden := range []string{"account_id", "sim_acc_type", "trdmarket_auth", "acc_status", "candidates", "auth_token"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("载荷出现禁止字段 %s", forbidden)
		}
	}

	// 空仓 Items=nil 必须序列化为 [] 而非 null
	rcEmpty := &research.Context{Status: "complete", Items: nil}
	emptySnap, err := ProjectBaselineContext(rcEmpty)
	if err != nil {
		t.Fatal(err)
	}
	rawEmpty, _ := json.Marshal(emptySnap)
	if !strings.Contains(string(rawEmpty), `"items":[]`) {
		t.Fatalf("空仓必须序列化为 items:[], got %s", string(rawEmpty))
	}
}

type sentMsg struct {
	title    string
	body     string
	priority int
}

type fakeNotifier struct {
	mu   sync.Mutex
	err  error
	msgs []sentMsg
}

func (f *fakeNotifier) Send(_ context.Context, title, message string, priority int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.msgs = append(f.msgs, sentMsg{title: title, body: message, priority: priority})
	return nil
}

func (f *fakeNotifier) list() []sentMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sentMsg, len(f.msgs))
	copy(out, f.msgs)
	return out
}

// 验收（BRIEF-20261208 v2 §8 R3）：
//   - Noop / 未配置时不标 DELIVERED、不消耗 attempt，配置后可正常投递；
//   - 发往 notifier 的纯可信模板绝不含报告正文中的敏感 canary（持仓/金额）；
//   - 有效熔断触发 best-effort 告警且同原因不重复刷屏。
func TestOutboxDeliveryPrivacyNoopAndBreakerAlert(t *testing.T) {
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
	// 在报告 summary 与 detail 注入高敏 canary
	canary := "SECRET_HOLDING_999999_USD"
	rep := Report{
		Summary: "组合含 " + canary, Detail: "详细仓位 " + canary,
		Stance: "neutral", Sources: []Source{{Name: "snapshot"}}, Invalidation: "i",
	}
	if _, err := svc.Complete(ctx, execA, CompleteRequest{
		TaskID: job.ID, LeaseToken: claim.LeaseToken, Version: claim.Version, SchemaVersion: 1, Report: rep,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Noop notifier 不得标 DELIVERED、不得消耗 attempt
	svc.SetNotifier(notify.Noop{})
	if n := svc.DeliverOutbox(ctx); n != 0 {
		t.Fatalf("Noop 不得标送达: %d", n)
	}
	p, sending, blocked, _ := svc.Store().AnalysisOutboxOpenCount(ctx)
	if p != 1 || sending != 0 || blocked != 0 {
		t.Fatalf("Noop 后应仍为 1 条 PENDING: p=%d s=%d b=%d", p, sending, blocked)
	}

	// 2. 配置真实 fakeNotifier 后投递成功且正文绝不含 canary
	fn := &fakeNotifier{}
	svc.SetNotifier(fn)
	if n := svc.DeliverOutbox(ctx); n != 1 {
		t.Fatalf("应投递 1 条, got %d", n)
	}
	msgs := fn.list()
	if len(msgs) != 1 {
		t.Fatalf("期望 1 条通知, got %d", len(msgs))
	}
	if strings.Contains(msgs[0].title, canary) || strings.Contains(msgs[0].body, canary) {
		t.Fatalf("纯可信模板绝不得泄露报告正文或敏感数字: %+v", msgs[0])
	}
	if !strings.Contains(msgs[0].body, KindDailyBaseline) || !strings.Contains(msgs[0].body, BaselineCode) {
		t.Fatalf("模板缺少类型或对象: %+v", msgs[0])
	}
	p, sending, blocked, _ = svc.Store().AnalysisOutboxOpenCount(ctx)
	if p != 0 || sending != 0 || blocked != 0 {
		t.Fatalf("投递后应无未完成 outbox: p=%d s=%d b=%d", p, sending, blocked)
	}

	// 3. 熔断触发尽力告警（先设模拟错误再测恢复，验证仅新熔断触发）
	j2, err := svc.CreateDailyReport(ctx, "US.AAPL", 30*time.Minute, nil, "not_subscribed")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := svc.Claim(ctx, execA)
	if err != nil || c2 == nil {
		t.Fatalf("claim j2: %v", err)
	}
	if err := svc.Fail(ctx, execA, FailRequest{
		TaskID: j2.ID, LeaseToken: c2.LeaseToken, Version: c2.Version,
		Error: "429 rate limit", ErrorKind: ErrorKindQuotaExhausted,
	}); err != nil {
		t.Fatal(err)
	}
	// 等待异步 best-effort goroutine 发送完成
	deadline := time.Now().Add(time.Second)
	for len(fn.list()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	msgs = fn.list()
	if len(msgs) != 2 || !strings.Contains(msgs[1].body, ErrorKindQuotaExhausted) {
		t.Fatalf("熔断应发纯状态告警: %+v", msgs)
	}
	// 失败路径（notifier 返回错误）不使 DeliverOutbox 崩溃，进退避重试
	fn.mu.Lock()
	fn.err = errors.New("ntfy down")
	fn.mu.Unlock()
	_ = svc.DeliverOutbox(ctx)
}
