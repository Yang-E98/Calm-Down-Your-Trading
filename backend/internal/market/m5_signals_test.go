package market

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// TestM5SafetyGateFourWaySBCAndObjectiveResolution 精确验证 BRIEF-20261209-M5 v4 §6.2 / AC4 及
// validation/m5-v4-design-review-20261209/contract-checks.json 固定输入四分支算术：
// ocf=100, capex=80, net_cash=-10 (cash=40, debt=50), operating_margin=-0.1% (revenue=1000, op_income=-1).
func TestM5SafetyGateFourWaySBCAndObjectiveResolution(t *testing.T) {
	nyLoc, _ := time.LoadLocation(WindowTimezone)

	makeFacts := func(sbcConcept, sbcVal string) []store.SECXBRLFactRow {
		rows := []store.SECXBRLFactRow{
			{CIK: "0000100001", Taxonomy: "us-gaap", Concept: "Revenues", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "1000"},
			{CIK: "0000100001", Taxonomy: "us-gaap", Concept: "OperatingIncomeLoss", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "-1"},
			{CIK: "0000100001", Taxonomy: "us-gaap", Concept: "NetCashProvidedByUsedInOperatingActivities", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "100"},
			{CIK: "0000100001", Taxonomy: "us-gaap", Concept: "PaymentsToAcquirePropertyPlantAndEquipment", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "80"},
			{CIK: "0000100001", Taxonomy: "us-gaap", Concept: "CashAndCashEquivalentsAtCarryingValue", Unit: "USD", StartDate: "", EndDate: "2025-12-31", Form: "10-K", Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "40"},
			{CIK: "0000100001", Taxonomy: "us-gaap", Concept: "DebtAndCapitalLeaseObligations", Unit: "USD", StartDate: "", EndDate: "2025-12-31", Form: "10-K", Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "50"},
		}
		if sbcConcept != "" {
			rows = append(rows, store.SECXBRLFactRow{
				CIK: "0000100001", Taxonomy: "us-gaap", Concept: sbcConcept, Unit: "USD",
				StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K",
				Accn: "0000100001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: sbcVal,
			})
		}
		return rows
	}

	syncOK := store.SECXBRLSyncState{CIK: "0000100001", SyncedAccn: "0000100001-26-000001", SyncState: "synced"}
	cleanScan := SECSafetyScan{Code: "US.TEST", QueriedOK: true, HasCIK: true, HasPeriodicFiling: true}
	mkIn := func(fn *FundamentalItem) SafetyGateInput {
		return SafetyGateInput{
			MarketSupportStatus: provider.MarketCapabilitySupported,
			InstrumentSubtype:   "common_equity",
			QuantHistoryStatus:  StatusOK,
			QuantBarCount:       260,
			SPYReady:            true,
			SECScan:             cleanScan,
			Fundamental:         fn,
		}
	}

	// Case 1: verified_50 -> economic_fcf = -30, safety = flag_present (severe_cash_burn_leverage)
	fn50 := ComputeFundamentalMetrics("US.TEST", "0000100001", syncOK, makeFacts("ShareBasedCompensation", "50"), 1000)
	st50, flags50 := EvaluateSafetyGate(mkIn(&fn50))
	if st50 != SafetyStatusFlagPresent || len(flags50) != 1 || flags50[0] != "severe_cash_burn_leverage" {
		t.Fatalf("verified_50: got (%q, %v), want (flag_present, [severe_cash_burn_leverage])", st50, flags50)
	}

	// Case 2: missing -> economic_fcf = nil, safety = coverage_unknown (missing_verified_sbc)
	fnMissing := ComputeFundamentalMetrics("US.TEST", "0000100001", syncOK, makeFacts("", ""), 1000)
	if fnMissing.TTMEconomicFCF != nil {
		t.Fatalf("missing SBC must leave TTMEconomicFCF nil, got %v", *fnMissing.TTMEconomicFCF)
	}
	stMiss, flagsMiss := EvaluateSafetyGate(mkIn(&fnMissing))
	if stMiss != SafetyStatusCoverageUnknown {
		t.Fatalf("missing: got (%q, %v), want coverage_unknown", stMiss, flagsMiss)
	}

	// Case 3: verified_zero -> economic_fcf = +20, safety = verified_clear
	fnZero := ComputeFundamentalMetrics("US.TEST", "0000100001", syncOK, makeFacts("ShareBasedCompensation", "0"), 1000)
	stZero, flagsZero := EvaluateSafetyGate(mkIn(&fnZero))
	if stZero != SafetyStatusVerifiedClear || len(flagsZero) != 0 {
		t.Fatalf("verified_zero: got (%q, %v), want (verified_clear, [])", stZero, flagsZero)
	}

	// Case 4: unmapped_zero -> economic_fcf = nil, safety = coverage_unknown
	fnUnmapped := ComputeFundamentalMetrics("US.TEST", "0000100001", syncOK, makeFacts("UnmappedCustomSBCConcept", "0"), 1000)
	if fnUnmapped.TTMEconomicFCF != nil {
		t.Fatalf("unmapped SBC=0 must leave TTMEconomicFCF nil, got %v", *fnUnmapped.TTMEconomicFCF)
	}
	stUnmap, _ := EvaluateSafetyGate(mkIn(&fnUnmapped))
	if stUnmap != SafetyStatusCoverageUnknown {
		t.Fatalf("unmapped_zero: got %q, want coverage_unknown", stUnmap)
	}

	// 客观解除规则：45 天前 NT 10-Q 未补报 -> flag_present；60 天前 8-K 4.02 未重述 -> flag_present；补报/重述后解除！
	cutoff := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	scanUnresolved := buildSECSafetyScan("US.LATE", []secHistoryFilingRow{
		{form: "NT 10-Q", filingDate: "2026-10-20", reportDate: "2026-09-30", acceptedAt: "2026-10-20T18:00:00Z"},
		{form: "8-K", filingDate: "2026-10-05", reportDate: "2026-06-30", acceptedAt: "2026-10-05T18:00:00Z", items: []string{"4.02"}},
		{form: "10-Q", filingDate: "2026-08-10", reportDate: "2026-06-30", acceptedAt: "2026-08-10T18:00:00Z"},
	}, cutoff, nyLoc)
	inLate := mkIn(&fnZero)
	inLate.SECScan = scanUnresolved
	stLate, flagsLate := EvaluateSafetyGate(inLate)
	if stLate != SafetyStatusFlagPresent || len(flagsLate) != 2 {
		t.Fatalf("unresolved 12b-25/4.02: got (%q, %v), want flag_present with 2 flags", stLate, flagsLate)
	}

	// 同日不相关修正（如高管薪酬 10-Q/A）或缺失受影响财报期的修正绝不能解除 Item 4.02 或 12b-25（回应 F3）
	scanUnrelatedAmend := buildSECSafetyScan("US.LATE", []secHistoryFilingRow{
		{form: "10-Q/A", filingDate: "2026-11-10", reportDate: "2026-03-31", acceptedAt: "2026-11-10T18:00:00Z"},
		{form: "10-Q", filingDate: "2026-11-15", reportDate: "2026-06-30", acceptedAt: "2026-11-15T18:00:00Z"},
		{form: "NT 10-Q", filingDate: "2026-10-20", reportDate: "2026-09-30", acceptedAt: "2026-10-20T18:00:00Z"},
		{form: "8-K", filingDate: "2026-10-05", reportDate: "2026-06-30", acceptedAt: "2026-10-05T18:00:00Z", items: []string{"4.02"}},
	}, cutoff, nyLoc)
	inUnrelated := mkIn(&fnZero)
	inUnrelated.SECScan = scanUnrelatedAmend
	if stUnrel, flagsUnrel := EvaluateSafetyGate(inUnrelated); stUnrel != SafetyStatusFlagPresent || len(flagsUnrel) != 2 {
		t.Fatalf("unrelated amendment must keep both flags active, got (%q, %v)", stUnrel, flagsUnrel)
	}

	// 仅当报告期严格对应且已验证重述范围/无保留审计意见，且严格晚于原缺陷时才解除（回应 F3）
	scanResolved := buildSECSafetyScan("US.LATE", []secHistoryFilingRow{
		{form: "10-Q", filingDate: "2026-11-15", reportDate: "2026-09-30", acceptedAt: "2026-11-15T18:00:00Z"},
		{form: "10-Q/A", filingDate: "2026-11-10", reportDate: "2026-06-30", acceptedAt: "2026-11-10T18:00:00Z", verifiedRestatement: true},
		{form: "NT 10-Q", filingDate: "2026-10-20", reportDate: "2026-09-30", acceptedAt: "2026-10-20T18:00:00Z"},
		{form: "8-K", filingDate: "2026-10-05", reportDate: "2026-10-05", affectedPeriod: "2026-06-30", acceptedAt: "2026-10-05T18:00:00Z", items: []string{"4.02"}},
	}, cutoff, nyLoc)
	inCured := mkIn(&fnZero)
	inCured.SECScan = scanResolved
	if stCured, _ := EvaluateSafetyGate(inCured); stCured != SafetyStatusVerifiedClear {
		t.Fatalf("expected cured 12b-25 & 4.02 to be verified_clear, got %q", stCured)
	}

	// 6-K only FPI -> coverage_unknown；leveraged_etf (US.SKHX) -> flag_present (leveraged_or_inverse_etf)
	in6K := mkIn(&fnZero)
	in6K.SECScan = buildSECSafetyScan("US.FPI6K", []secHistoryFilingRow{{form: "6-K", filingDate: "2026-11-30"}}, cutoff, nyLoc)
	if st6K, _ := EvaluateSafetyGate(in6K); st6K != SafetyStatusCoverageUnknown {
		t.Fatalf("6-K only FPI got %q, want coverage_unknown", st6K)
	}
	inSKHX := mkIn(&fnZero)
	inSKHX.InstrumentSubtype = "leveraged_etf"
	if stETF, flagsETF := EvaluateSafetyGate(inSKHX); stETF != SafetyStatusFlagPresent || flagsETF[0] != "leveraged_or_inverse_etf" {
		t.Fatalf("US.SKHX leveraged_etf got (%q, %v), want (flag_present, [leveraged_or_inverse_etf])", stETF, flagsETF)
	}
}

// TestM5FlowAndPanicReboundLifecycle 精确验证 BRIEF-20261209-M5 v4 §6.3 优先级 1..8 与 §6.4 优先级 1..6。
func TestM5FlowAndPanicReboundLifecycle(t *testing.T) {
	nyLoc, _ := time.LoadLocation(WindowTimezone)

	// 1. SG 不支持市场 -> UNAVAILABLE / UNVERIFIED_COVERAGE
	sgFlow := EvaluateFlowState(provider.MarketCapabilityUnsupportedByOpenD, "2026-12-08", nil, nil, nyLoc)
	if sgFlow.FlowState != FlowStateUnavailable || sgFlow.FlowSourceKind != FlowSourceNone {
		t.Fatalf("SG flow = %+v, want UNAVAILABLE / none", sgFlow)
	}
	sgPanic := EvaluatePanicReboundStatus(PanicEvalInput{SafetyStatus: SafetyStatusCoverageUnknown, Flow: sgFlow, NYLoc: nyLoc})
	if sgPanic.Status != PanicStatusUnverifiedCoverage {
		t.Fatalf("SG panic = %+v, want UNVERIFIED_COVERAGE", sgPanic)
	}

	// 2. 周三 08:15 ET (13:15 UTC) 盘前 -3.2% 冲击；周三 09:35 ET 盘中 RTH_LIVE 时，最新已完成日仍为周二 2026-12-08：
	// t_completed_evidence = Tue 16:00 ET (21:00 UTC) <= Wed 08:15 ET (13:15 UTC) -> OVERSOLD_WAITING_POST_SHOCK_RTH！
	premarketShock := time.Date(2026, 12, 9, 13, 15, 0, 0, time.UTC)
	tueFlowSample := time.Date(2026, 12, 8, 21, 5, 0, 0, time.UTC)
	tueQuant := &HoldingQuantItem{
		Code:                    "US.NVDA",
		PriceHistoryStatus:      StatusOK,
		BarCount:                260,
		LatestBarDate:           "2026-12-08",
		Ret5DPct:                strPtr("-9.20"),
		CompletedBarVolRatio20D: strPtr("1.4500"),
		CompletedBarReturn1DPct: strPtr("1.80"),
		CompletedTurnover1D:     strPtr("100000000.00"),
		CompletedTurnover5D:     strPtr("500000000.00"),
	}
	tueFlowCache := &store.CapitalFlowCacheRow{
		Market:        "US",
		Code:          "US.NVDA",
		TradingDate:   "2026-12-08",
		SessionType:   "RTH_COMPLETED",
		FlowStatus:    "cached",
		MainNet1D:     4000000,  // +4% >= +3%
		SmallNet1D:    -2000000, // < 0
		MainNet5D:     15000000,
		RTHTurnover1D: 100000000,
		RTHTurnover5D: 500000000,
		SampledAt:     tueFlowSample,
	}

	flowAt0935 := EvaluateFlowState(provider.MarketCapabilitySupported, "2026-12-08", tueQuant, tueFlowCache, nyLoc)
	if flowAt0935.FlowState != FlowStateTierDivergenceHypothesis || flowAt0935.FlowSourceKind != FlowSourceOpenDRTHSizeTiers {
		t.Fatalf("flowAt0935 = %+v, want TIER_DIVERGENCE_HYPOTHESIS / opend_rth_size_tiers", flowAt0935)
	}
	panicAt0935 := EvaluatePanicReboundStatus(PanicEvalInput{
		SafetyStatus:     SafetyStatusVerifiedClear,
		Flow:             flowAt0935,
		Quant:            tueQuant,
		LastPriceShockAt: &premarketShock,
		NYLoc:            nyLoc,
	})
	if panicAt0935.Status != PanicStatusOversoldWaitingPostShockRTH || !panicAt0935.PostCloseNewShock {
		t.Fatalf("at Wed 09:35 ET: got %+v, want OVERSOLD_WAITING_POST_SHOCK_RTH", panicAt0935)
	}

	// 3. 周三 16:00 ET 收盘后但缓存尚未刷新至 2026-12-09 -> STALE_UNCONFIRMED + OVERSOLD_WAITING_POST_SHOCK_RTH
	flowBeforeRefresh := EvaluateFlowState(provider.MarketCapabilitySupported, "2026-12-09", tueQuant, tueFlowCache, nyLoc)
	if flowBeforeRefresh.FlowState != FlowStateStaleUnconfirmed || !flowBeforeRefresh.FlowIsStale {
		t.Fatalf("flowBeforeRefresh = %+v, want STALE_UNCONFIRMED", flowBeforeRefresh)
	}

	// 4. 周三 16:05 ET 日线与分档流向均刷新至 2026-12-09：
	// (a) 边界等式 t_completed_evidence == latest_shock_at -> 仍等待 OVERSOLD_WAITING_POST_SHOCK_RTH
	wedCloseExact := RTHCloseUTC("2026-12-09", nyLoc)
	wedQuant := *tueQuant
	wedQuant.LatestBarDate = "2026-12-09"
	wedFlowCache := *tueFlowCache
	wedFlowCache.TradingDate = "2026-12-09"
	wedFlowCache.SampledAt = wedCloseExact.Add(5 * time.Minute)
	flowWed := EvaluateFlowState(provider.MarketCapabilitySupported, "2026-12-09", &wedQuant, &wedFlowCache, nyLoc)
	panicBoundary := EvaluatePanicReboundStatus(PanicEvalInput{
		SafetyStatus:     SafetyStatusVerifiedClear,
		Flow:             flowWed,
		Quant:            &wedQuant,
		LastPriceShockAt: &wedCloseExact,
		NYLoc:            nyLoc,
	})
	if panicBoundary.Status != PanicStatusOversoldWaitingPostShockRTH {
		t.Fatalf("boundary equality: got %+v, want OVERSOLD_WAITING_POST_SHOCK_RTH", panicBoundary)
	}

	// (b) 冲击为盘前 08:15 ET < 16:00 ET -> CONFIRMED_REBOUND_SETUP！
	panicConfirmed := EvaluatePanicReboundStatus(PanicEvalInput{
		SafetyStatus:     SafetyStatusVerifiedClear,
		Flow:             flowWed,
		Quant:            &wedQuant,
		LastPriceShockAt: &premarketShock,
		NYLoc:            nyLoc,
	})
	if panicConfirmed.Status != PanicStatusConfirmedReboundSetup {
		t.Fatalf("post-close Wed: got %+v, want CONFIRMED_REBOUND_SETUP", panicConfirmed)
	}

	// (c) 存在红旗时：超跌为 FALLING_KNIFE_WARNING，非超跌为 SAFETY_GATE_BLOCKED（堵死非超跌红旗穿透）
	panicKnife := EvaluatePanicReboundStatus(PanicEvalInput{
		SafetyStatus: SafetyStatusFlagPresent, Flow: flowWed, Quant: &wedQuant, NYLoc: nyLoc,
	})
	if panicKnife.Status != PanicStatusFallingKnifeWarning {
		t.Fatalf("flag_present + oversold: got %+v, want FALLING_KNIFE_WARNING", panicKnife)
	}
	nonOversoldQuant := wedQuant
	nonOversoldQuant.Ret5DPct = strPtr("3.50")
	panicBlocked := EvaluatePanicReboundStatus(PanicEvalInput{
		SafetyStatus: SafetyStatusFlagPresent, Flow: flowWed, Quant: &nonOversoldQuant, NYLoc: nyLoc,
	})
	if panicBlocked.Status != PanicStatusSafetyGateBlocked {
		t.Fatalf("flag_present + non-oversold: got %+v, want SAFETY_GATE_BLOCKED", panicBlocked)
	}

	// 5. OpenD 3212 无权限时自动回退至完成盘量价代理 PROXY_ACCUMULATION（daily_ohlcv_proxy）
	permCache := &store.CapitalFlowCacheRow{
		Market: "US", Code: "US.NVDA", TradingDate: "2026-12-09",
		SessionType: "UNAVAILABLE", FlowStatus: "unavailable_permission", SampledAt: wedCloseExact,
	}
	flowProxy := EvaluateFlowState(provider.MarketCapabilitySupported, "2026-12-09", &wedQuant, permCache, nyLoc)
	if flowProxy.FlowState != FlowStateProxyAccumulation || flowProxy.FlowSourceKind != FlowSourceDailyOHLCVProxy {
		t.Fatalf("proxy fallback = %+v, want PROXY_ACCUMULATION / daily_ohlcv_proxy", flowProxy)
	}

	// 6. NYSE 半日市（2026-12-24 13:00 EST = 18:00 UTC）收盘时刻核验
	if got := RTHCloseUTC("2026-12-24", nyLoc); !got.Equal(time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("NYSE half-day close = %s", got)
	}
}

type fakeCapFlowProvider struct {
	calledCodes []string
	permErr     bool
}

func (f *fakeCapFlowProvider) CapitalDistribution(_ context.Context, code string) (opend.CapitalDistributionSnapshot, error) {
	f.calledCodes = append(f.calledCodes, code)
	if f.permErr {
		return opend.CapitalDistributionSnapshot{}, opend.ErrQuotePermissionUnavailable
	}
	return opend.CapitalDistributionSnapshot{Code: code, InSuper: 5000000, InBig: 3000000, OutSuper: 1000000, OutBig: 1000000}, nil
}

func (f *fakeCapFlowProvider) CapitalFlowDaily(_ context.Context, _ string, _, _ string) ([]opend.CapitalFlowDayRow, error) {
	return []opend.CapitalFlowDayRow{{Date: "2026-12-08", InFlow: 4500000, MainInFlow: 6000000, SmlInFlow: -1500000}}, nil
}

type memFlowStore struct {
	items []store.WatchlistItem
	saved map[string]store.CapitalFlowCacheRow
}

func (m *memFlowStore) ListWatchlistItems(_ context.Context, _ bool) ([]store.WatchlistItem, error) {
	return m.items, nil
}
func (m *memFlowStore) LoadMarketDailyBars(_ context.Context, _, _ string) (store.MarketRehabState, bool, []store.MarketDailyBar, error) {
	return store.MarketRehabState{}, true, []store.MarketDailyBar{{BarDate: "2026-12-08", Close: 100, Volume: 1000000}}, nil
}
func (m *memFlowStore) UpsertCapitalFlowCache(_ context.Context, row store.CapitalFlowCacheRow) error {
	m.saved[row.Code] = row
	return nil
}

func TestCapitalFlowRefresherSkipsSGAndRecordsPermissionFallback(t *testing.T) {
	st := &memFlowStore{
		items: []store.WatchlistItem{
			{Code: "US.NVDA", Market: "US", MarketSupportStatus: provider.MarketCapabilitySupported},
			{Code: "SG.D05", Market: "SG", MarketSupportStatus: provider.MarketCapabilityUnsupportedByOpenD},
		},
		saved: map[string]store.CapitalFlowCacheRow{},
	}
	fp := &fakeCapFlowProvider{permErr: true}
	ref := NewCapitalFlowRefresher(nil, st, func() CapitalFlowProvider { return fp })
	ref.SetStepGap(0)
	ref.SetNow(func() time.Time { return time.Date(2026, 12, 8, 21, 30, 0, 0, time.UTC) })

	if err := ref.RefreshOnce(context.Background()); err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if len(fp.calledCodes) != 1 || fp.calledCodes[0] != "US.NVDA" {
		t.Fatalf("calledCodes = %v, want only [US.NVDA]", fp.calledCodes)
	}
	if st.saved["US.NVDA"].FlowStatus != "unavailable_permission" {
		t.Fatalf("saved US.NVDA = %+v, want unavailable_permission", st.saved["US.NVDA"])
	}
}

type countingWatchlistOpenD struct {
	snapshotCalls int
	quotaCalls    int
	rehabCalls    int
	klineCalls    int
	remainQuota   int32
}

func (p *countingWatchlistOpenD) SecuritySnapshots(_ context.Context, codes []string) ([]opend.BenchmarkQuote, error) {
	p.snapshotCalls++
	out := make([]opend.BenchmarkQuote, 0, len(codes))
	for _, c := range codes {
		out = append(out, opend.BenchmarkQuote{Code: c, CurPrice: "100.00", PrevClose: "99.00", Volume: "1000"})
	}
	return out, nil
}
func (p *countingWatchlistOpenD) HistoryKLQuota(_ context.Context) (opend.HistoryKLQuota, error) {
	p.quotaCalls++
	return opend.HistoryKLQuota{RemainQuota: p.remainQuota, PulledCodes: map[string]bool{}}, nil
}
func (p *countingWatchlistOpenD) RequestRehab(_ context.Context, _ string) ([]opend.RehabRow, error) {
	p.rehabCalls++
	return nil, nil
}
func (p *countingWatchlistOpenD) RequestForwardDailyKL(_ context.Context, _, _, _ string, _ int) ([]opend.DailyBar, error) {
	p.klineCalls++
	return genFlatBars("2026-12-08", 60, 100.0), nil
}

// TestCollectWatchlistColdStartBudgetAndPrewarmQuotaExhausted 验证 F5：
// 1. CollectWatchlistAsOf 冷启动最多仅发 1 次 3203 快照，0 次 3104/3105/3103 RPC；
// 2. PrewarmWatchlistHistory 在 remainQuota <= 20 时禁止拉取新日线并标记 quota_exhausted -> coverage_unknown。
func TestCollectWatchlistColdStartBudgetAndPrewarmQuotaExhausted(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(t.TempDir()+"/m5_f5.db", logger)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mockOpenD := &countingWatchlistOpenD{remainQuota: 20}
	col := NewCollector(logger, func() BenchmarkProvider { return mockOpenD })
	col.SetCacheStore(st)
	asOf := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	col.SetNow(func() time.Time { return asOf })

	codes := []string{"US.AAPL", "US.MSFT", "US.NVDA"}
	snap := col.CollectWatchlistAsOf(context.Background(), codes, asOf)
	if mockOpenD.snapshotCalls != 1 || mockOpenD.quotaCalls != 0 || mockOpenD.rehabCalls != 0 || mockOpenD.klineCalls != 0 {
		t.Fatalf("cold start RPC counts = (snap=%d, quota=%d, rehab=%d, kline=%d), want (1, 0, 0, 0)",
			mockOpenD.snapshotCalls, mockOpenD.quotaCalls, mockOpenD.rehabCalls, mockOpenD.klineCalls)
	}
	if snap.HoldingsQuant == nil || len(snap.HoldingsQuant.Items) != 3 {
		t.Fatalf("unexpected HoldingsQuant: %+v", snap.HoldingsQuant)
	}
	for _, it := range snap.HoldingsQuant.Items {
		if it.PriceHistoryStatus != StatusUnavailable || it.PriceHistoryReason != ReasonColdCache {
			t.Fatalf("cold start item %s = (%q, %q), want (unavailable, cold_cache)", it.Code, it.PriceHistoryStatus, it.PriceHistoryReason)
		}
	}

	// remainQuota == 20 <= 20：后台预热不得拉取任何 3105/3103 新标的，且建单读取精确呈报 quota_exhausted
	if err := col.PrewarmWatchlistHistory(context.Background(), codes); err != nil {
		t.Fatalf("PrewarmWatchlistHistory: %v", err)
	}
	if mockOpenD.quotaCalls != 1 || mockOpenD.rehabCalls != 0 || mockOpenD.klineCalls != 0 {
		t.Fatalf("remainQuota=20 prewarm RPCs = (quota=%d, rehab=%d, kline=%d), want (1, 0, 0)",
			mockOpenD.quotaCalls, mockOpenD.rehabCalls, mockOpenD.klineCalls)
	}
	snapAfterQuota := col.CollectWatchlistAsOf(context.Background(), codes, asOf)
	for _, it := range snapAfterQuota.HoldingsQuant.Items {
		if it.PriceHistoryStatus != StatusQuotaExhausted {
			t.Fatalf("expected quota_exhausted for %s when remainQuota=20, got %q", it.Code, it.PriceHistoryStatus)
		}
		stGate, flags := EvaluateSafetyGate(SafetyGateInput{
			MarketSupportStatus: provider.MarketCapabilitySupported,
			InstrumentSubtype:   "common_equity",
			QuantHistoryStatus:  it.PriceHistoryStatus,
			QuantBarCount:       it.BarCount,
			SPYReady:            false,
		})
		if stGate != SafetyStatusCoverageUnknown || len(flags) == 0 || flags[0] != "price_history_quota_exhausted" {
			t.Fatalf("quota_exhausted safety gate = (%q, %v), want (coverage_unknown, [price_history_quota_exhausted ...])", stGate, flags)
		}
	}

	// 3. 验证取消传递与 CapitalFlowRefresher 严格遵守 <= 25 只优先级上限（is_held -> pinned -> code）
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := col.PrewarmWatchlistData(cancelCtx, codes); err == nil {
		t.Fatalf("expected canceled context error from PrewarmWatchlistData")
	}

	manyItems := make([]store.WatchlistItem, 0, 30)
	for i := 0; i < 30; i++ {
		code := "US.SYM" + string(rune('A'+(i/10))) + string(rune('A'+(i%10)))
		manyItems = append(manyItems, store.WatchlistItem{
			Code:                code,
			Market:              "US",
			MarketSupportStatus: provider.MarketCapabilitySupported,
			Pinned:              i == 28, // US.SYMCI (index 28) is pinned -> must jump ahead of unpinned!
		})
	}
	st30 := &memFlowStore{items: manyItems, saved: map[string]store.CapitalFlowCacheRow{}}
	fp30 := &fakeCapFlowProvider{permErr: true}
	var prewarmedCodes []string
	ref30 := NewCapitalFlowRefresher(logger, st30, func() CapitalFlowProvider { return fp30 })
	ref30.SetStepGap(0)
	ref30.SetNow(func() time.Time { return time.Date(2026, 12, 8, 21, 30, 0, 0, time.UTC) })
	ref30.SetHeldCodesProvider(func() map[string]bool {
		return map[string]bool{"US.SYMCJ": true} // US.SYMCJ (index 29) is held -> #1 priority!
	})
	ref30.SetHistoryPrewarmer(func(_ context.Context, rawCodes []string) error {
		prewarmedCodes = append([]string(nil), rawCodes...)
		return nil
	})
	if err := ref30.RefreshOnce(context.Background()); err != nil {
		t.Fatalf("ref30.RefreshOnce: %v", err)
	}
	if len(fp30.calledCodes) != MaxWatchlistUSQuery || len(prewarmedCodes) != MaxWatchlistUSQuery {
		t.Fatalf("expected exact 25-symbol cap on refresher (%d) & prewarmer (%d)", len(fp30.calledCodes), len(prewarmedCodes))
	}
	if fp30.calledCodes[0] != "US.SYMCJ" || fp30.calledCodes[1] != "US.SYMCI" {
		t.Fatalf("priority order violated: got first two %v, want [US.SYMCJ US.SYMCI]", fp30.calledCodes[:2])
	}

	// 4. F5（12-10 复审）：未入自选池或已被软移除（未出现在 ListWatchlistItems(ctx, false)）的持仓美股
	// 必须同样排入后台预热与资金流刷新第 1 优先级，绝不遗漏为 cold_cache。
	fpHeldOnly := &fakeCapFlowProvider{permErr: true}
	var prewarmedHeldOnly []string
	refHeldOnly := NewCapitalFlowRefresher(logger, st30, func() CapitalFlowProvider { return fpHeldOnly })
	refHeldOnly.SetStepGap(0)
	refHeldOnly.SetNow(func() time.Time { return time.Date(2026, 12, 8, 21, 30, 0, 0, time.UTC) })
	refHeldOnly.SetHeldCodesProvider(func() map[string]bool {
		return map[string]bool{"US.HELD": true}
	})
	refHeldOnly.SetHistoryPrewarmer(func(_ context.Context, rawCodes []string) error {
		prewarmedHeldOnly = append([]string(nil), rawCodes...)
		return nil
	})
	if err := refHeldOnly.RefreshOnce(context.Background()); err != nil {
		t.Fatalf("refHeldOnly.RefreshOnce: %v", err)
	}
	if len(prewarmedHeldOnly) != MaxWatchlistUSQuery || prewarmedHeldOnly[0] != "US.HELD" || fpHeldOnly.calledCodes[0] != "US.HELD" {
		t.Fatalf("held-only US symbol must be #1 in prewarm (%v) and flow refresh (%v)", prewarmedHeldOnly[:2], fpHeldOnly.calledCodes[:2])
	}
}

type splitRehabOpenD struct{}

func (splitRehabOpenD) SecuritySnapshots(_ context.Context, codes []string) ([]opend.BenchmarkQuote, error) {
	out := make([]opend.BenchmarkQuote, 0, len(codes))
	for _, c := range codes {
		out = append(out, opend.BenchmarkQuote{Code: c, CurPrice: "100.00", PrevClose: "100.00", Volume: "1000"})
	}
	return out, nil
}
func (splitRehabOpenD) HistoryKLQuota(_ context.Context) (opend.HistoryKLQuota, error) {
	return opend.HistoryKLQuota{RemainQuota: 90, PulledCodes: map[string]bool{}}, nil
}
func (splitRehabOpenD) RequestRehab(_ context.Context, code string) ([]opend.RehabRow, error) {
	if code == "US.SPLIT" {
		return []opend.RehabRow{{Date: "2026-12-09", CompanyActFlag: 1, FwdFactorA: 0.5, FwdFactorB: 0}}, nil
	}
	return nil, nil
}
func (splitRehabOpenD) RequestForwardDailyKL(_ context.Context, _, _, _ string, _ int) ([]opend.DailyBar, error) {
	return genFlatBars("2026-12-08", 30, 100.0), nil
}

type alignedFlowProvider struct {
	dist opend.CapitalDistributionSnapshot
	days []opend.CapitalFlowDayRow
}

func (p alignedFlowProvider) CapitalDistribution(_ context.Context, _ string) (opend.CapitalDistributionSnapshot, error) {
	return p.dist, nil
}
func (p alignedFlowProvider) CapitalFlowDaily(_ context.Context, _, _, _ string) ([]opend.CapitalFlowDayRow, error) {
	return p.days, nil
}

type alignedFlowStore struct {
	items []store.WatchlistItem
	bars  []store.MarketDailyBar
	saved store.CapitalFlowCacheRow
}

func (s *alignedFlowStore) ListWatchlistItems(_ context.Context, _ bool) ([]store.WatchlistItem, error) {
	return s.items, nil
}
func (s *alignedFlowStore) LoadMarketDailyBars(_ context.Context, _, _ string) (store.MarketRehabState, bool, []store.MarketDailyBar, error) {
	return store.MarketRehabState{Market: "US", Code: "US.SYN", BarCount: len(s.bars)}, true, s.bars, nil
}
func (s *alignedFlowStore) UpsertCapitalFlowCache(_ context.Context, row store.CapitalFlowCacheRow) error {
	s.saved = row
	return nil
}

// TestM5Recheck1210Regressions 永久固化 Codex 12-10 复审全部行情与财务边界断言（F2 / F3 / F4 / F7）。
func TestM5Recheck1210Regressions(t *testing.T) {
	// 1. F3(a)：后续不同期间的 10-K（2026-12-31）绝不解除未补交的季度 NT 10-Q（2026-09-30）
	scan := buildSECSafetyScan("US.SYN", []secHistoryFilingRow{
		{form: "NT 10-Q", filingDate: "2026-11-15", reportDate: "2026-09-30", acceptedAt: "2026-11-15T21:10:00Z"},
		{form: "10-K", filingDate: "2027-02-20", reportDate: "2026-12-31", acceptedAt: "2027-02-20T21:10:00Z"},
	}, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), NYLocation())
	if !scan.Unresolved12b25 {
		t.Fatalf("unrelated 10-K must not cure delayed Q3 NT 10-Q: %+v", scan)
	}

	// 2. F3(b)：asOf 时点观察严禁读取晚于 asOf 的 SEC 缓存或晚于 asOf 受理的申报
	cacheAt := time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC)
	colFuture := &Collector{wlSECCache: map[string]wlCachedSECEntry{
		"US.SYN": {
			cachedAt: cacheAt,
			scan:     SECSafetyScan{QueriedOK: true, HasCIK: true, HasPeriodicFiling: true},
			items:    []SECFilingItem{{Code: "US.SYN", Form: "10-Q", FilingDate: "2026-12-09", AcceptanceDateTime: "2026-12-09T21:04:00Z"}},
		},
	}}
	secPast, _ := colFuture.loadCachedWatchlistSEC(cacheAt.Add(-5*time.Minute), []string{"US.SYN"}, nil)
	if secPast.SafetyByCode["US.SYN"].QueriedOK || len(secPast.Items) != 0 {
		t.Fatalf("21:00 asOf leaked 21:04/21:05 SEC cache: %+v", secPast)
	}

	// 3. F2：3211 缺失中间交易日（缺 12-07 拿 12-02 充数）与日线成交额错位时严禁标为 RTH_COMPLETED
	sampled := time.Date(2026, 12, 9, 21, 10, 0, 0, time.UTC)
	fs := &alignedFlowStore{
		items: []store.WatchlistItem{{Code: "US.SYN", Market: "US", MarketSupportStatus: provider.MarketCapabilitySupported}},
		bars: []store.MarketDailyBar{
			{BarDate: "2026-12-03", Close: 100, Volume: 1000},
			{BarDate: "2026-12-04", Close: 100, Volume: 1000},
			{BarDate: "2026-12-07", Close: 100, Volume: 1000},
			{BarDate: "2026-12-08", Close: 100, Volume: 1000},
			{BarDate: "2026-12-09", Close: 100, Volume: 1000},
		},
	}
	fp := alignedFlowProvider{
		dist: opend.CapitalDistributionSnapshot{Code: "US.SYN", InSuper: 3000, OutSmall: 1000, UpdateAsOf: &sampled},
		days: []opend.CapitalFlowDayRow{
			{Date: "2026-12-02", MainInFlow: 10000},
			{Date: "2026-12-03", MainInFlow: -2000},
			{Date: "2026-12-04", MainInFlow: -2000},
			{Date: "2026-12-08", MainInFlow: -2000},
			{Date: "2026-12-09", MainInFlow: 3000},
		},
	}
	ref := NewCapitalFlowRefresher(nil, fs, func() CapitalFlowProvider { return fp })
	ref.SetStepGap(0)
	ref.SetNow(func() time.Time { return sampled })
	if err := ref.RefreshOnce(context.Background()); err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if fs.saved.SessionType == "RTH_COMPLETED" {
		t.Fatalf("misaligned 5-session flow must not be marked RTH_COMPLETED: %+v", fs.saved)
	}

	// 4. F4：2026 经营利润率与 2025 现金流/净现金跨报告期混拼时必须判为 coverage_unknown（mismatched_fundamental_periods）
	facts := []store.SECXBRLFactRow{
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "Revenues", Unit: "USD", StartDate: "2026-01-01", EndDate: "2026-12-31", Form: "10-K", Accn: "0001-27-000002", FiledDate: "2027-02-15", AcceptedAt: "2027-02-15T21:05:00Z", ValText: "100"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "OperatingIncomeLoss", Unit: "USD", StartDate: "2026-01-01", EndDate: "2026-12-31", Form: "10-K", Accn: "0001-27-000002", FiledDate: "2027-02-15", AcceptedAt: "2027-02-15T21:05:00Z", ValText: "10"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "NetCashProvidedByUsedInOperatingActivities", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "10"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "PaymentsToAcquirePropertyPlantAndEquipment", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "25"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "ShareBasedCompensation", Unit: "USD", StartDate: "2025-01-01", EndDate: "2025-12-31", Form: "10-K", Accn: "0001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "15"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "CashAndCashEquivalentsAtCarryingValue", Unit: "USD", EndDate: "2025-12-31", Form: "10-K", Accn: "0001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "20"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "DebtCurrent", Unit: "USD", EndDate: "2025-12-31", Form: "10-K", Accn: "0001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "10"},
		{CIK: "0000000001", Taxonomy: "us-gaap", Concept: "LongTermDebtNoncurrent", Unit: "USD", EndDate: "2025-12-31", Form: "10-K", Accn: "0001-26-000001", FiledDate: "2026-02-15", AcceptedAt: "2026-02-15T21:05:00Z", ValText: "20"},
	}
	fn := ComputeFundamentalMetrics("US.SYN", "0000000001", store.SECXBRLSyncState{CIK: "0000000001", SyncState: "synced"}, facts, 1000)
	sgStatus, sgFlags := EvaluateSafetyGate(SafetyGateInput{
		MarketSupportStatus: provider.MarketCapabilitySupported,
		InstrumentSubtype:   "common_equity",
		QuantHistoryStatus:  StatusOK,
		QuantBarCount:       30,
		SPYReady:            true,
		SECScan:             SECSafetyScan{QueriedOK: true, HasCIK: true, HasPeriodicFiling: true},
		Fundamental:         &fn,
	})
	if sgStatus != SafetyStatusCoverageUnknown {
		t.Fatalf("mismatched 2026/2025 safety periods returned (%s, %v), want coverage_unknown", sgStatus, sgFlags)
	}

	// 5. F7：拆股生效日盘前（含跨进程重启新 Collector 实例）只读缓存建单必须还原真实不复权昨收 200.0000；
	// 若仅有旧版未附带复权因子的非空摘要，必须置 LatestRawClose=nil（触发预测弃权）绝不把前复权 100 冒充原始价！
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := store.Open(t.TempDir()+"/split_f7.db", logger)
	if err != nil {
		t.Fatalf("open split store: %v", err)
	}
	defer db.Close()

	preSplitMorning := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	colWarm := NewCollector(logger, func() BenchmarkProvider { return splitRehabOpenD{} })
	colWarm.SetCacheStore(db)
	colWarm.SetNow(func() time.Time { return preSplitMorning })
	if err := colWarm.PrewarmWatchlistHistory(context.Background(), []string{"US.SPLIT"}); err != nil {
		t.Fatalf("PrewarmWatchlistHistory: %v", err)
	}

	// 模拟进程重启后的全新 Collector 实例（无内存态），纯靠 SQLite 缓存还原 200.0000
	colColdRestart := NewCollector(logger, func() BenchmarkProvider { return splitRehabOpenD{} })
	colColdRestart.SetCacheStore(db)
	snapSplit := colColdRestart.CollectWatchlistAsOf(context.Background(), []string{"US.SPLIT"}, preSplitMorning)
	if len(snapSplit.HoldingsQuant.Items) != 1 || snapSplit.HoldingsQuant.Items[0].LatestRawClose == nil ||
		*snapSplit.HoldingsQuant.Items[0].LatestRawClose != "200.0000" {
		t.Fatalf("restarted cached split raw close = %+v, want 200.0000", snapSplit.HoldingsQuant.Items)
	}

	// 模拟无复权行记录的未知复权摘要缓存：LatestRawClose 必须为 nil（fail-closed）
	if err := db.ReplaceMarketDailyBars(context.Background(), "US", "US.LEGC", "unknown-nonempty-rehab-digest", []store.MarketDailyBar{
		{BarDate: "2026-12-08", Open: 100, High: 101, Low: 99, Close: 100, Volume: 1000},
	}); err != nil {
		t.Fatalf("ReplaceMarketDailyBars legacy: %v", err)
	}
	snapLegacy := colColdRestart.CollectWatchlistAsOf(context.Background(), []string{"US.LEGC"}, preSplitMorning)
	if len(snapLegacy.HoldingsQuant.Items) != 1 || snapLegacy.HoldingsQuant.Items[0].LatestRawClose != nil {
		t.Fatalf("unverified rehab digest must keep LatestRawClose=nil, got %+v", snapLegacy.HoldingsQuant.Items)
	}

	// 6. Final F3：缺失 SEC acceptedAt 时间戳的周期报告（无论同日盘中还是次日）一律不得自动解除 NT 10-Q 红旗
	ntNotice := secHistoryFilingRow{form: "NT 10-Q", filingDate: "2026-12-08", reportDate: "2026-09-30", acceptedAt: "2026-12-08T22:00:00Z"}
	unverifiedQuarter := secHistoryFilingRow{form: "10-Q", filingDate: "2026-12-09", reportDate: "2026-09-30"}
	scanMissingAccept := buildSECSafetyScan("US.SYN", []secHistoryFilingRow{ntNotice, unverifiedQuarter}, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), NYLocation())
	if !scanMissingAccept.Unresolved12b25 {
		t.Fatalf("10-Q missing acceptedAt must NOT cure NT 10-Q red flag")
	}

	// 7. Final 5D Flow Legacy Guard：旧版未逐日记录 RTHTurnover 的 daily_json 行不得冒充已对齐 5 日资金流触发 ACCUMULATION
	legacyDates, _ := TrailingNYSETradingDates("2026-12-09", 5)
	var legacyDays []store.CapitalFlowCacheDay
	for _, d := range legacyDates {
		legacyDays = append(legacyDays, store.CapitalFlowCacheDay{Date: d, MainInFlow: 3})
	}
	legacyRow := &store.CapitalFlowCacheRow{
		Market:        "US",
		Code:          "US.SYN",
		TradingDate:   "2026-12-09",
		SessionType:   "RTH_COMPLETED",
		FlowStatus:    "ok",
		MainNet1D:     3,
		MainNet5D:     15,
		RTHTurnover1D: 100,
		RTHTurnover5D: 410,
		Days:          legacyDays,
		SampledAt:     time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC),
	}
	if st := EvaluateFlowState(provider.MarketCapabilitySupported, "2026-12-09", nil, legacyRow, NYLocation()); st.FlowState == FlowStateAccumulation {
		t.Fatalf("legacy cache row without verified per-day turnover must not qualify as ACCUMULATION, got %+v", st)
	}

	// 8. Legacy v9 Empty Days Guard：早期 v9 行无日明细（Days 为空）且复用单日净额时不得误判为 ACCUMULATION
	legacyNoDays := &store.CapitalFlowCacheRow{
		Market:        "US",
		Code:          "US.SYN",
		TradingDate:   "2026-12-09",
		SessionType:   "RTH_COMPLETED",
		FlowStatus:    "live",
		MainNet1D:     3,
		MainNet5D:     3,
		RTHTurnover1D: 100,
		RTHTurnover5D: 500,
		SampledAt:     time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC),
	}
	if st := EvaluateFlowState(provider.MarketCapabilitySupported, "2026-12-09", nil, legacyNoDays, NYLocation()); st.FlowState == FlowStateAccumulation {
		t.Fatalf("legacy row with zero daily details must not qualify as ACCUMULATION, got %+v", st)
	}
}
