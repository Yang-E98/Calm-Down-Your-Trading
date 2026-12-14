package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func m(v int64) money.Micros   { return money.Micros(v * 1000000) }
func mp(v int64) *money.Micros { x := m(v); return &x }

type fakeBroker struct {
	accounts               []provider.Account
	funds                  provider.ResearchFunds
	positions              []provider.ResearchPosition
	fundsErr, positionsErr error
	instrument             func([]string) ([]provider.ResearchInstrument, error)
	onFunds                func(context.Context)
	calls                  []string
	done                   chan struct{}
}

func (b *fakeBroker) ConnectionID() uint64  { return 17 }
func (b *fakeBroker) Done() <-chan struct{} { return b.done }
func (b *fakeBroker) Accounts(context.Context) ([]provider.Account, error) {
	b.calls = append(b.calls, "accounts")
	return b.accounts, nil
}
func (b *fakeBroker) ResearchFunds(ctx context.Context, a string) (provider.ResearchFunds, error) {
	b.calls = append(b.calls, "funds")
	if b.onFunds != nil {
		b.onFunds(ctx)
	}
	return b.funds, b.fundsErr
}
func (b *fakeBroker) ResearchPositions(context.Context, string) ([]provider.ResearchPosition, error) {
	b.calls = append(b.calls, "positions")
	return b.positions, b.positionsErr
}
func (b *fakeBroker) ResearchInstruments(_ context.Context, c []string) ([]provider.ResearchInstrument, error) {
	b.calls = append(b.calls, fmt.Sprintf("static:%d", len(c)))
	if b.instrument != nil {
		return b.instrument(c)
	}
	out := []provider.ResearchInstrument{}
	for _, code := range c {
		out = append(out, provider.ResearchInstrument{Code: code, Type: "equity"})
	}
	return out, nil
}
func baseline() (*Service, *fakeBroker) {
	b := &fakeBroker{accounts: []provider.Account{{AccountID: "101", TrdEnv: "REAL", AccStatus: "ACTIVE", AccStatusPresent: true, AccType: "MARGIN", TrdMarketAuth: []string{"US", "HK"}}}, funds: provider.ResearchFunds{Currency: "USD", TotalAssets: mp(2000), MarketVal: mp(1700), CashRows: []provider.ResearchCash{{Currency: "USD", Cash: mp(300)}}}, done: make(chan struct{})}
	for i, q := range []int64{4, 6} {
		b.positions = append(b.positions, provider.ResearchPosition{ID: uint64(i + 1), Side: "LONG", Value: m(q * 100), Position: provider.Position{Market: "US", Code: fmt.Sprintf("US.SYN%d", i), Name: "synthetic", Currency: "USD", Qty: m(q), CurrentPrice: m(100), CostPrice: mp(80)}})
	}
	return New("", func() (provider.ResearchBroker, func() bool) { return b, func() bool { return true } }), b
}
func build(t *testing.T, s *Service) *Context {
	t.Helper()
	o, e := s.Build(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	return o
}
func eq(t *testing.T, p *money.Micros, v money.Micros) {
	t.Helper()
	if p == nil || *p != v {
		t.Fatalf("got %v want %v", p, v)
	}
}
func TestBaselineAndAllowlist(t *testing.T) { // A01 F01 F04 V01 W01 T02 T03 S02 S04
	s, b := baseline()
	o := build(t, s)
	eq(t, o.Items[0].MarketValue, m(400))
	eq(t, o.Items[0].PortfolioWeight, 200000)
	eq(t, o.Items[0].USBookWeight, 400000)
	eq(t, o.Funds.Cash, m(300))
	if o.Status != "complete" || o.Funds.ValuationBasis != "broker_converted" || o.Funds.CurrencyBasis != "response_usd" || o.Funds.CashBasis != "native_usd_cash_info" || o.Source != "opend_cache" || o.Stale || o.Items[0].QuoteAsOf != nil || o.PriceTimeQuality != "unknown" {
		t.Fatalf("bad metadata: %+v", o)
	}
	if strings.Join(b.calls, ",") != "accounts,funds,positions,static:2" {
		t.Fatal(b.calls)
	}
	raw, _ := json.Marshal(o)
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	allowed := map[string]bool{}
	for _, k := range strings.Fields("status trd_env acc_type source stale price_time_quality funds items holdings_retrieved_at holdings_coverage valuation_coverage portfolio_weight_basis us_book_weight_basis market code name side qty cost_price current_price currency pl_value pl_ratio market_value portfolio_weight_as_of us_book_weight_as_of quote_as_of quote_time_source instrument_type instrument_evidence instrument_retrieved_at reason total_assets cash market_val currency_basis funds_valuation_basis cash_basis cash_reason retrieved_at scope weight_basis denominator_scope denominator_currency valuation_basis") {
		allowed[k] = true
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, v := range x {
				if !allowed[k] {
					t.Errorf("unexpected key %s", k)
				}
				walk(v)
			}
		case []any:
			for _, v := range x {
				walk(v)
			}
		}
	}
	walk(decoded)
	if strings.Contains(string(raw), "101") || strings.Contains(string(raw), "retMsg") {
		t.Fatal("identity leaked")
	}
	if decoded["items"].([]any)[0].(map[string]any)["qty"] != "4" {
		t.Fatal("numeric field is not decimal string")
	}
}
func TestAccountSelection(t *testing.T) { // A02 A03
	_, b := baseline()
	a := b.accounts[0]
	cases := []struct {
		name       string
		rows       []provider.Account
		configured string
		ok         bool
	}{{"unique", []provider.Account{a}, "", true}, {"multiple", []provider.Account{a, a}, "", false}, {"none", nil, "", false}, {"wrong explicit", []provider.Account{a}, "999", false}, {"explicit", []provider.Account{a}, "101", true}}
	for _, field := range []string{"env", "status", "missing-status", "type", "market", "id"} {
		v := a
		switch field {
		case "env":
			v.TrdEnv = "SIMULATE"
		case "status":
			v.AccStatus = "UNKNOWN"
		case "missing-status":
			v.AccStatusPresent = false
		case "type":
			v.AccType = "UNKNOWN"
		case "market":
			v.TrdMarketAuth = []string{"HK"}
		case "id":
			v.AccountID = "bad"
		}
		cases = append(cases, struct {
			name       string
			rows       []provider.Account
			configured string
			ok         bool
		}{field, []provider.Account{v}, "", false})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := selectAccount(c.rows, c.configured)
			if (err == nil) != c.ok {
				t.Fatal(err)
			}
			if err != nil && strings.Contains(err.Error(), "101") {
				t.Fatal("identity leaked")
			}
		})
	}
}
func TestFundsDegradation(t *testing.T) { // F02 F03 F05 F06 F07 W02
	for _, name := range []string{"HKD", "SGD", "UNKNOWN", "", "missing-nav", "missing-market", "missing-cash", "duplicate-cash", "nil-cash", "negative", "zero-nav", "error"} {
		t.Run(name, func(t *testing.T) {
			s, b := baseline()
			switch name {
			case "HKD", "SGD", "UNKNOWN", "":
				b.funds.Currency = name
			case "missing-nav":
				b.funds.TotalAssets = nil
			case "missing-market":
				b.funds.MarketVal = nil
			case "missing-cash":
				b.funds.CashRows = nil
			case "duplicate-cash":
				b.funds.CashRows = append(b.funds.CashRows, b.funds.CashRows[0])
			case "nil-cash":
				b.funds.CashRows[0].Cash = nil
			case "negative":
				b.funds.TotalAssets = mp(-1)
				b.funds.CashRows[0].Cash = mp(-3)
			case "zero-nav":
				b.funds.TotalAssets = mp(0)
			case "error":
				b.fundsErr = errors.New("secret account 101")
			}
			o := build(t, s)
			eq(t, o.Items[0].USBookWeight, 400000)
			validNav := name == "missing-market" || name == "missing-cash" || name == "duplicate-cash" || name == "nil-cash"
			if (o.Items[0].PortfolioWeight != nil) != validNav {
				t.Fatalf("NAV propagation %s", name)
			}
			if name == "missing-cash" || name == "duplicate-cash" || name == "nil-cash" {
				if o.Funds.Cash != nil {
					t.Fatal("cash fallback")
				}
			}
			if name == "negative" {
				eq(t, o.Funds.Cash, m(-3))
				eq(t, o.Funds.TotalAssets, m(-1))
			}
		})
	}
}
func TestEvidenceAndPartialValuation(t *testing.T) { // I03 I04 I05 V05 V06 W03 C02
	for _, name := range []string{"missing", "unsupported", "unknown", "duplicate", "extra", "currency", "market", "mismatch"} {
		t.Run(name, func(t *testing.T) {
			s, b := baseline()
			b.instrument = func(c []string) ([]provider.ResearchInstrument, error) {
				r := []provider.ResearchInstrument{{Code: c[0], Type: "equity"}}
				if len(c) > 1 {
					r = append(r, provider.ResearchInstrument{Code: c[1], Type: "equity"})
				}
				switch name {
				case "missing":
					r = r[:1]
				case "unsupported", "unknown":
					r[1].Type = name
				case "duplicate":
					r = append(r, r[0])
				case "extra":
					r = append(r, provider.ResearchInstrument{Code: "US.EXTRA", Type: "equity"})
				}
				return r, nil
			}
			switch name {
			case "currency":
				b.positions[1].Currency = "HKD"
			case "market":
				b.positions[1].Market = "HK"
				b.positions[1].Code = "HK.SYN"
			case "mismatch":
				b.positions[1].Value = m(1)
			}
			o := build(t, s)
			if len(o.Items) != 2 || o.Items[1].MarketValue != nil || o.Items[1].PLValue != nil {
				t.Fatal(o.Items)
			}
			for _, r := range o.Items {
				if r.USBookWeight != nil {
					t.Fatal("partial normalization")
				}
			}
			if name != "duplicate" && name != "extra" {
				eq(t, o.Items[0].PortfolioWeight, 200000)
			}
		})
	}
}
func TestBatchesAndLimit(t *testing.T) { // I06 I07
	for _, n := range []int{11, 100, 101} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, b := baseline()
			p := b.positions[0]
			b.positions = nil
			for i := 0; i < n; i++ {
				q := p
				q.ID = uint64(i + 1)
				q.Code = fmt.Sprintf("US.SYN%d", i)
				b.positions = append(b.positions, q)
			}
			calls := 0
			b.instrument = func(c []string) ([]provider.ResearchInstrument, error) {
				calls++
				if len(c) > 10 {
					t.Fatal("oversized batch")
				}
				if calls == 2 {
					return nil, context.DeadlineExceeded
				}
				out := []provider.ResearchInstrument{}
				for _, code := range c {
					out = append(out, provider.ResearchInstrument{Code: code, Type: "trust_fund"})
				}
				return out, nil
			}
			o := build(t, s)
			if len(o.Items) != n {
				t.Fatal("truncated")
			}
			want := (n + 9) / 10
			if n > 100 {
				want = 0
			}
			if calls != want {
				t.Fatal(calls, want)
			}
			if n > 100 && o.Items[0].Reason != "instrument_limit_exceeded" {
				t.Fatal(o.Items[0])
			}
			for _, r := range o.Items {
				if r.USBookWeight != nil {
					t.Fatal("partial gross")
				}
			}
		})
	}
}
func TestSignedValuesCostsAndDenominators(t *testing.T) { // V02 V07 W04
	s, b := baseline()
	b.positions[1].Side = "SHORT"
	b.positions[1].Qty = m(-6)
	b.positions[1].Value = m(-600)
	b.positions[0].CostPrice = nil
	b.positions[1].CostPrice = mp(0)
	b.funds.TotalAssets = mp(100)
	o := build(t, s)
	eq(t, o.Items[0].PortfolioWeight, m(4))
	eq(t, o.Items[1].PortfolioWeight, m(-6))
	eq(t, o.Items[1].USBookWeight, -600000)
	if o.Items[0].PLValue != nil || o.Items[1].PLRatio != nil {
		t.Fatal("cost null rules")
	}
	s, b = baseline()
	for i := range b.positions {
		b.positions[i].Qty = 0
		b.positions[i].Value = 0
	}
	o = build(t, s)
	if o.USBookWeightBasis.Reason != "nonpositive_gross" || o.Items[0].USBookWeight != nil {
		t.Fatal("zero gross")
	}
}
func TestToleranceAndOverflow(t *testing.T) { // V04 V08
	_, b := baseline()
	p := b.positions[0]
	p.Qty = m(1)
	p.CurrentPrice = m(10)
	p.Value = m(10) + 10000
	e := instrumentEvidence{kind: "equity"}
	large := p
	large.CurrentPrice = m(9999)
	large.Value = m(10000)
	if v, err := valuePosition(large, e); err != nil || v.MarketValue == nil {
		t.Fatal("relative boundary", err)
	}
	large.CurrentPrice--
	if v, err := valuePosition(large, e); err != nil || v.MarketValue != nil {
		t.Fatal("outside relative boundary", err)
	}
	v, err := valuePosition(p, e)
	if err != nil || v.MarketValue == nil {
		t.Fatal("boundary", err)
	}
	p.Value++
	v, err = valuePosition(p, e)
	if err != nil || v.MarketValue != nil || v.Reason != "valuation_mismatch" {
		t.Fatal("outside tolerance", err)
	}
	for _, name := range []string{"multiply", "subtract", "abs", "gross", "divide"} {
		t.Run(name, func(t *testing.T) {
			s, b := baseline()
			switch name {
			case "multiply":
				b.positions[0].Qty = math.MaxInt64
			case "subtract":
				b.positions[0].Value = math.MinInt64
			case "abs":
				b.positions[0].Qty = -1000000
				b.positions[0].Side = "SHORT"
				b.positions[0].CurrentPrice = math.MaxInt64
				b.positions[0].Value = math.MinInt64
			case "gross":
				for i := range b.positions {
					b.positions[i].Qty = m(1)
					b.positions[i].CurrentPrice = math.MaxInt64/2 + 1
					b.positions[i].Value = b.positions[i].CurrentPrice
					b.positions[i].CostPrice = nil
				}
			case "divide":
				b.funds.TotalAssets = func() *money.Micros { x := money.Micros(1); return &x }()
				b.positions[0].Qty = m(1)
				b.positions[0].CurrentPrice = math.MaxInt64 / 2
				b.positions[0].Value = b.positions[0].CurrentPrice
				b.positions[0].CostPrice = nil
			}
			o, err := s.Build(context.Background())
			if err == nil || o != nil {
				t.Fatal("overflow accepted")
			}
		})
	}
}
func TestEmptyFailureDuplicatesAndIdentity(t *testing.T) { // A04 V03 C01 C02
	for _, name := range []string{"empty", "failed", "duplicate-id", "duplicate-code", "side", "negative-long", "funds-identity", "positions-identity", "disconnect"} {
		t.Run(name, func(t *testing.T) {
			s, b := baseline()
			switch name {
			case "empty":
				b.positions = nil
			case "failed":
				b.positionsErr = errors.New("secret")
			case "duplicate-id":
				b.positions[1].ID = b.positions[0].ID
			case "duplicate-code":
				b.positions[1].Code = b.positions[0].Code
			case "side":
				b.positions[0].Side = "UNKNOWN"
			case "negative-long":
				b.positions[0].Qty = -1
			case "funds-identity":
				b.fundsErr = provider.ErrResearchIdentity
			case "positions-identity":
				b.positionsErr = provider.ErrResearchIdentity
			case "disconnect":
				b.onFunds = func(context.Context) { close(b.done) }
			}
			o, err := s.Build(context.Background())
			if name == "empty" {
				if err != nil || o.Items == nil || len(o.Items) != 0 || o.HoldingsCoverage.Status != "complete_for_scope" {
					t.Fatal(o, err)
				}
			} else if err == nil || o != nil {
				t.Fatal("invalid accepted")
			}
		})
	}
}
func TestPairing(t *testing.T) { // T01
	start := time.Now()
	for _, d := range []time.Duration{30 * time.Second, 30*time.Second + 1} {
		if pairedTimes(start, start.Add(time.Second), start.Add(d)) != (d <= 30*time.Second) {
			t.Fatal(d)
		}
	}
	s, _ := baseline()
	n := 0
	s.now = func() time.Time {
		n++
		if n >= 5 {
			return start.Add(31 * time.Second)
		}
		return start
	}
	o := build(t, s)
	if o.Items[0].PortfolioWeight != nil {
		t.Fatal("unpaired NAV")
	}
	eq(t, o.Items[0].USBookWeight, 400000)
}
func TestAdmissionCancellationAndGeneration(t *testing.T) { // S03 A04
	s, b := baseline()
	entered, release := make(chan struct{}), make(chan struct{})
	b.onFunds = func(context.Context) { close(entered); <-release }
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = s.Build(context.Background()) }()
	<-entered
	_, err := s.Build(context.Background())
	if err == nil || err.Error() != "research_rate_limited" {
		t.Fatal(err)
	}
	close(release)
	wg.Wait()
	_, err = s.Build(context.Background())
	if err == nil || err.Error() != "research_rate_limited" {
		t.Fatal(err)
	}
	s, b = baseline()
	s.timeout = 5 * time.Millisecond
	b.onFunds = func(ctx context.Context) { <-ctx.Done() }
	if _, err = s.Build(context.Background()); err == nil {
		t.Fatal("deadline ignored")
	}
	s, _ = baseline()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = s.Build(ctx); err == nil {
		t.Fatal("cancel ignored")
	}
	s, b = baseline()
	current := true
	s.capture = func() (provider.ResearchBroker, func() bool) { return b, func() bool { return current } }
	b.onFunds = func(context.Context) { current = false }
	if _, err = s.Build(context.Background()); err == nil || err.Error() != "research_connection_changed" {
		t.Fatal(err)
	}
	s, _ = baseline()
	now := time.Now()
	s.now = func() time.Time { return now }
	_ = build(t, s)
	now = now.Add(30 * time.Second)
	_ = build(t, s)
}
