package research

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// Capture一次捕获连接及代际校验；构建中不重新获取broker重试。
type Capture func() (provider.ResearchBroker, func() bool)

// AccountObserver 允许宿主在 Accounts 目录查询前捕获连接/观察序号，并在唯一实盘账户确认、
// 明确目录拒绝或后续持仓响应身份不符时立即按同一套围栏提交账户结论（独立于后续持仓读取成败）。
type AccountObserver struct {
	Begin      func(ctx context.Context) any
	OnResolved func(token any, accountID string, observedAt time.Time)
	OnRejected func(token any, reason string, observedAt time.Time)
	OnMismatch func(token any, reason string, observedAt time.Time)
}

type Service struct {
	account  string
	capture  Capture
	now      func() time.Time
	timeout  time.Duration
	observer AccountObserver
	mu       sync.Mutex
	busy     bool
	next     time.Time
}

func New(account string, capture Capture) *Service {
	return &Service{account: account, capture: capture, now: time.Now, timeout: 30 * time.Second}
}

// SetAccountObserver 注册进程内实盘账户目录观察钩子（初始化阶段调用）。
func (s *Service) SetAccountObserver(obs AccountObserver) {
	s.observer = obs
}

func (s *Service) Build(ctx context.Context) (*Context, error) {
	if ctx.Err() != nil {
		return nil, failure("research_cancelled")
	}
	s.mu.Lock()
	if s.busy || s.now().Before(s.next) {
		s.mu.Unlock()
		return nil, failure("research_rate_limited")
	}
	s.busy = true
	s.next = s.now().Add(30 * time.Second)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.busy = false; s.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if s.capture == nil {
		return nil, failure("research_unavailable")
	}
	b, current := s.capture()
	if b == nil || current == nil {
		return nil, failure("research_unavailable")
	}
	id := b.ConnectionID()
	alive := func() bool {
		if id == 0 || !current() || b.ConnectionID() != id {
			return false
		}
		select {
		case <-b.Done():
			return false
		default:
			return true
		}
	}
	check := func() error {
		if ctx.Err() != nil {
			return failure("research_cancelled")
		}
		if !alive() {
			return failure("research_connection_changed")
		}
		return nil
	}
	if err := check(); err != nil {
		return nil, err
	}
	obs := s.observer
	var obsToken any
	if obs.Begin != nil {
		obsToken = obs.Begin(ctx)
	}
	callCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	accounts, err := b.Accounts(callCtx)
	stop()
	accountsAt := s.now()
	if err := check(); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, failure("account_identity_unavailable")
	}
	account, err := selectAccount(accounts, s.account)
	if err != nil {
		var f *Failure
		if obs.OnRejected != nil && errors.As(err, &f) && f.IsDefinitiveIdentityFailure() {
			obs.OnRejected(obsToken, f.Code, accountsAt)
		}
		return nil, err
	}
	if obs.OnResolved != nil {
		obs.OnResolved(obsToken, account.AccountID, accountsAt)
	}
	start := s.now()
	callCtx, stop = context.WithTimeout(ctx, 5*time.Second)
	f, fundsErr := b.ResearchFunds(callCtx, account.AccountID)
	stop()
	fundsAt := s.now()
	if err := check(); err != nil {
		return nil, err
	}
	if errors.Is(fundsErr, provider.ErrResearchIdentity) {
		if obs.OnMismatch != nil {
			obs.OnMismatch(obsToken, "research_identity_mismatch", fundsAt)
		}
		return nil, definitiveFailure("research_identity_mismatch")
	}
	callCtx, stop = context.WithTimeout(ctx, 5*time.Second)
	positions, positionsErr := b.ResearchPositions(callCtx, account.AccountID)
	stop()
	positionsAt := s.now()
	if err := check(); err != nil {
		return nil, err
	}
	if errors.Is(positionsErr, provider.ErrResearchIdentity) {
		if obs.OnMismatch != nil {
			obs.OnMismatch(obsToken, "research_identity_mismatch", positionsAt)
		}
		return nil, definitiveFailure("research_identity_mismatch")
	}
	if positionsErr != nil {
		return nil, failure("no_position_data")
	}
	if err := validatePositions(positions); err != nil {
		return nil, err
	}
	out := &Context{Status: "complete", TrdEnv: "REAL", AccType: account.AccType, Source: "opend_cache", PriceTimeQuality: "unknown",
		Funds: mapFunds(f, fundsErr, fundsAt), Items: make([]Item, 0, len(positions)), HoldingsRetrievedAt: timePtr(positionsAt),
		HoldingsCoverage: Coverage{Scope: "us_positions_returned_by_opend", Status: "complete_for_scope"}, ValuationCoverage: "complete",
		PortfolioWeightBasis: WeightBasis{WeightBasis: "account_nav", DenominatorScope: "account", DenominatorCurrency: "USD", ValuationBasis: "unavailable"},
		USBookWeightBasis:    WeightBasis{WeightBasis: "us_gross_market_value", DenominatorScope: "us_positions_returned_by_opend", DenominatorCurrency: "USD", ValuationBasis: "position_batch"},
		resolvedAccountID:    account.AccountID}
	codes := make([]string, 0, len(positions))
	for _, p := range positions {
		if p.Market == "US" {
			codes = append(codes, p.Code)
		} else {
			out.HoldingsCoverage.Status = "partial"
			out.HoldingsCoverage.Reason = "holdings_market_mismatch"
		}
	}
	evidence := map[string]instrumentEvidence{}
	if len(codes) > 100 {
		for _, code := range codes {
			evidence[code] = instrumentEvidence{reason: "instrument_limit_exceeded"}
		}
	} else {
		for offset := 0; offset < len(codes); offset += 10 {
			if err := check(); err != nil {
				return nil, err
			}
			end := min(offset+10, len(codes))
			batch := codes[offset:end]
			callCtx, stop = context.WithTimeout(ctx, 5*time.Second)
			rows, readErr := b.ResearchInstruments(callCtx, batch)
			stop()
			at := s.now()
			if err := check(); err != nil {
				return nil, err
			}
			for code, e := range matchInstruments(batch, rows, readErr, at) {
				evidence[code] = e
			}
		}
	}
	paired := pairedTimes(start, fundsAt, positionsAt)
	nav := out.Funds.TotalAssets
	switch {
	case nav == nil:
		out.PortfolioWeightBasis.Reason = "nav_unavailable"
	case *nav <= 0:
		out.PortfolioWeightBasis.Reason = "nonpositive_nav"
	case !paired:
		out.PortfolioWeightBasis.Reason = "pairing_unproven"
	default:
		out.PortfolioWeightBasis.ValuationBasis = "paired_snapshot"
	}
	var gross money.Micros
	valid := 0
	for _, p := range positions {
		item, err := valuePosition(p, evidence[p.Code])
		if err != nil {
			return nil, failure("position_arithmetic_invalid")
		}
		if item.MarketValue != nil {
			valid++
			magnitude, err := abs(*item.MarketValue)
			if err != nil {
				return nil, failure("position_arithmetic_invalid")
			}
			gross, err = money.Add(gross, magnitude)
			if err != nil {
				return nil, failure("position_arithmetic_invalid")
			}
			if out.PortfolioWeightBasis.Reason == "" {
				weight, err := money.Div(*item.MarketValue, *nav)
				if err != nil {
					return nil, failure("position_arithmetic_invalid")
				}
				item.PortfolioWeight = &weight
			}
		}
		out.Items = append(out.Items, item)
	}
	if valid < len(positions) {
		out.ValuationCoverage = "partial"
		if valid == 0 {
			out.ValuationCoverage = "unavailable"
		}
	}
	switch {
	case valid != len(positions) || out.HoldingsCoverage.Status != "complete_for_scope":
		out.USBookWeightBasis.Reason = "incomplete_valuation"
	case gross <= 0:
		out.USBookWeightBasis.Reason = "nonpositive_gross"
	default:
		for i := range out.Items {
			weight, err := money.Div(*out.Items[i].MarketValue, gross)
			if err != nil {
				return nil, failure("position_arithmetic_invalid")
			}
			out.Items[i].USBookWeight = &weight
		}
	}
	if out.Funds.Status != "complete" || out.ValuationCoverage != "complete" || out.HoldingsCoverage.Status != "complete_for_scope" || out.PortfolioWeightBasis.Reason != "" {
		out.Status = "partial"
	}
	if err := check(); err != nil {
		return nil, err
	}
	return out, nil
}

func selectAccount(accounts []provider.Account, configured string) (provider.Account, error) {
	var eligible []provider.Account
	for _, a := range accounts {
		id, err := strconv.ParseUint(a.AccountID, 10, 64)
		if err != nil || id == 0 || a.TrdEnv != "REAL" || !a.AccStatusPresent || a.AccStatus != "ACTIVE" || (a.AccType != "CASH" && a.AccType != "MARGIN") {
			continue
		}
		us := false
		for _, m := range a.TrdMarketAuth {
			if m == "US" {
				us = true
			}
		}
		if us && (configured == "" || configured == a.AccountID) {
			eligible = append(eligible, a)
		}
	}
	if len(eligible) == 0 {
		return provider.Account{}, definitiveFailure("account_identity_unavailable")
	}
	if len(eligible) != 1 {
		return provider.Account{}, definitiveFailure("account_selection_required")
	}
	return eligible[0], nil
}

func validatePositions(rows []provider.ResearchPosition) error {
	ids, keys := map[uint64]bool{}, map[string]bool{}
	for _, p := range rows {
		if p.ID == 0 || p.Code == "" || ids[p.ID] || keys[p.Code] || (p.Side != "LONG" && p.Side != "SHORT") || (p.Side == "LONG" && p.Qty < 0) || (p.Side == "SHORT" && p.Qty > 0) {
			return failure("position_batch_invalid")
		}
		ids[p.ID], keys[p.Code] = true, true
	}
	return nil
}

func pairedTimes(start, funds, positions time.Time) bool {
	return !start.IsZero() && !funds.Before(start) && !positions.Before(funds) && positions.Sub(start) <= 30*time.Second && positions.Sub(funds) <= 30*time.Second
}
func timePtr(t time.Time) *time.Time { u := t.UTC(); return &u }
