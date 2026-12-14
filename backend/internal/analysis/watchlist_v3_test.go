package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func mustRat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic(s)
	}
	return r
}

func TestM5SixStateClampingMatrix(t *testing.T) {
	// 1. 不支持市场（SG.*）与 coverage_unknown 强制 ABSTAIN
	if r, from, reason := ClampWatchlistRating(RatingStrongBuy, provider.MarketCapabilityUnsupportedByOpenD, market.SafetyStatusVerifiedClear, mustRat("0.70"), false, market.FlowStateAccumulation, market.PanicStatusNone); r != RatingAbstain || from != RatingStrongBuy || reason == "" {
		t.Fatalf("SG clamp = (%q, %q, %q), want ABSTAIN", r, from, reason)
	}
	if r, from, _ := ClampWatchlistRating(RatingBuy, provider.MarketCapabilitySupported, market.SafetyStatusCoverageUnknown, mustRat("0.65"), false, market.FlowStateAccumulation, market.PanicStatusUnverifiedCoverage); r != RatingAbstain || from != RatingBuy {
		t.Fatalf("coverage_unknown clamp = (%q, %q), want ABSTAIN", r, from)
	}

	// 2. flag_present（即使非超跌且 p=0.65）最高只能给 NEUTRAL（堵死 D4 穿透漏洞）
	if r, from, reason := ClampWatchlistRating(RatingBuy, provider.MarketCapabilitySupported, market.SafetyStatusFlagPresent, mustRat("0.65"), false, market.FlowStateAccumulation, market.PanicStatusSafetyGateBlocked); r != RatingNeutral || from != RatingBuy || reason != "safety_flag_present_cap_neutral" {
		t.Fatalf("flag_present BUY(0.65) = (%q, %q, %q), want (NEUTRAL, BUY, safety_flag_present_cap_neutral)", r, from, reason)
	}

	// 3. verified_clear + p=0.65 但存在未确认盘前新冲击 post_close_new_shock=true -> STRONG_BUY 降为 BUY
	if r, from, reason := ClampWatchlistRating(RatingStrongBuy, provider.MarketCapabilitySupported, market.SafetyStatusVerifiedClear, mustRat("0.65"), true, market.FlowStateTierDivergenceHypothesis, market.PanicStatusOversoldWaitingPostShockRTH); r != RatingBuy || from != RatingStrongBuy || reason != "strong_buy_blocked_by_post_close_shock" {
		t.Fatalf("post_close_new_shock STRONG_BUY = (%q, %q, %q), want BUY", r, from, reason)
	}

	// 4. verified_clear + p=0.65 + post_close_new_shock=false + TIER_DIVERGENCE_HYPOTHESIS -> 允许 STRONG_BUY
	if r, from, _ := ClampWatchlistRating(RatingStrongBuy, provider.MarketCapabilitySupported, market.SafetyStatusVerifiedClear, mustRat("0.65"), false, market.FlowStateTierDivergenceHypothesis, market.PanicStatusConfirmedReboundSetup); r != RatingStrongBuy || from != "" {
		t.Fatalf("valid STRONG_BUY = (%q, %q), want STRONG_BUY unclamped", r, from)
	}

	// 5. STRONG_SELL 在缺少 DISTRIBUTION 且无 flag_present 时降为 SELL
	if r, from, _ := ClampWatchlistRating(RatingStrongSell, provider.MarketCapabilitySupported, market.SafetyStatusVerifiedClear, mustRat("0.35"), false, market.FlowStateNeutralFlow, market.PanicStatusNone); r != RatingSell || from != RatingStrongSell {
		t.Fatalf("STRONG_SELL without DISTRIBUTION = (%q, %q), want SELL", r, from)
	}
}

func TestM5V3DecoderIsolation64KiBCapFullCohortAndRollback(t *testing.T) {
	// AC1.1: v1 与 v2 严格解码器拒绝含 watchlist_signals 的载荷
	v3Wire := `{"task_id":"t1","lease_token":"l1","version":1,"schema_version":2,"report":{"summary":"s","detail":"d","stance":"neutral","sources":[{"name":"sec","as_of":"2026-12-09","url":""}],"invalidation":"inv","insufficient_data":false,"watchlist_signals":[]}}`
	var cr2 CompleteRequest
	if err := json.Unmarshal([]byte(v3Wire), &cr2); err == nil {
		t.Fatalf("schema_version=2 strict decoder must reject watchlist_signals")
	}

	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(dir, "m5.db"), log)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	files, err := NewFiles(filepath.Join(dir, "analysis"))
	if err != nil {
		t.Fatalf("NewFiles: %v", err)
	}
	svc := NewService(log, st, files)
	// 周三 2026-12-09 21:30 UTC (16:30 EST，美股已收盘，latest completed date = 2026-12-09)
	now := time.Date(2026, 12, 9, 21, 30, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })
	if err := svc.SetDefaultBaselineSchemaVersion(SchemaVersionV3); err != nil {
		t.Fatalf("SetDefaultBaselineSchemaVersion(3): %v", err)
	}

	ctx := context.Background()

	// AC2.2: 构造 28 只美股 + 2 只 SG 股 + 大量长新闻事件，验证 <= 25 美股纳入上限与 <= 64 KiB 硬闸门及精确 payload_bytes
	for i := 1; i <= 28; i++ {
		code := fmt.Sprintf("US.SYM%02d", i)
		_, _ = st.UpsertWatchlistManualItem(ctx, store.WatchlistItem{Code: code, Name: fmt.Sprintf("Company %02d", i)})
	}
	_, _ = st.UpsertWatchlistManualItem(ctx, store.WatchlistItem{Code: "SG.D05", Name: "DBS Group"})
	_, _ = st.UpsertWatchlistManualItem(ctx, store.WatchlistItem{Code: "SG.C6L", Name: "Singapore Airlines"})

	spyRaw := "605.1200"
	rv := "24.50"
	curPx := "120.00"
	ret1 := "1.50"
	volR := "1.4000"
	val100 := "100"
	val80 := "80"
	val0 := "0"
	val20 := "20"
	val50 := "50"
	val10 := "10"

	quantItems := make([]market.HoldingQuantItem, 0, 28)
	fundItems := make([]market.FundamentalItem, 0, 28)
	safetyMap := make(map[string]market.SECSafetyScan, 28)
	var newsFlood []market.NewsItem
	for i := 1; i <= 28; i++ {
		code := fmt.Sprintf("US.SYM%02d", i)
		quantItems = append(quantItems, market.HoldingQuantItem{
			Code: code, SnapshotStatus: market.StatusOK, PriceHistoryStatus: market.StatusOK,
			BarCount: 260, LatestBarDate: "2026-12-09", LatestRawClose: &curPx, CurPrice: &curPx,
			RV20Pct: &rv, CompletedBarReturn1DPct: &ret1, CompletedBarVolRatio20D: &volR,
		})
		// 让 SYM01 为 verified_clear，SYM02 为 coverage_unknown（缺 SBC），SYM03 为 flag_present（12b-25）
		scan := market.SECSafetyScan{Code: code, QueriedOK: true, HasCIK: true, HasPeriodicFiling: true}
		fi := market.FundamentalItem{
			Code: code, Status: market.StatusOK, SyncState: "synced", ReportingCurrency: "USD",
			TTMRevenue: &val100, TTMOperatingMarginPct: &val10, TTMOCF: &val100, TTMCapEx: &val80,
			TTMSBC: &val0, TTMEconomicFCF: &val20, CashAndInvestments: &val50, TotalDebt: &val10, NetCash: &val20,
		}
		if i == 2 {
			fi.TTMSBC = nil
			fi.TTMEconomicFCF = nil
		}
		if i == 3 {
			scan.Unresolved12b25 = true
		}
		safetyMap[code] = scan
		fundItems = append(fundItems, fi)
		for k := 0; k < 4; k++ {
			newsFlood = append(newsFlood, market.NewsItem{
				Code: code, PublishedAt: "2026-12-09T15:00:00Z", Publisher: "Wire",
				Title: strings.Repeat("Long headline text for budget stress test ", 4),
			})
		}
	}

	mktSnap := &market.Snapshot{
		CollectedAt: now,
		HoldingsQuant: &market.HoldingsQuantSection{
			Status: market.StatusOK,
			SPY: &market.HoldingQuantItem{
				Code: "US.SPY", PriceHistoryStatus: market.StatusOK, BarCount: 260,
				LatestBarDate: "2026-12-09", LatestRawClose: &spyRaw,
			},
			Items: quantItems,
		},
		Fundamentals: &market.FundamentalsSection{Status: market.StatusOK, Items: fundItems},
		SECFilings:   market.SECSection{Status: market.StatusOK, SafetyByCode: safetyMap},
		News:         market.NewsSection{Status: market.StatusOK, Items: newsFlood},
	}

	w15 := money.Micros(152_345) // 15.2345% -> 脱敏四舍五入为 "15.2"
	portSnap := BaselineSnapshot{
		Source: "live",
		Items: []BaselineItem{
			{Code: "US.SYM01", Market: "US", Name: "Company 01", PortfolioWeight: &w15, InstrumentType: "equity", InstrumentEvidence: "opend_static_info"},
		},
	}

	jobV3, err := svc.CreateDailyBaselineWithMarket(ctx, "2026-12-09", 45*time.Minute, portSnap, mktSnap)
	if err != nil {
		t.Fatalf("CreateDailyBaselineWithMarket(v3): %v", err)
	}
	if jobV3.SchemaVersion != SchemaVersionV3 || jobV3.PromptVersion != BaselinePromptVersionV5 {
		t.Fatalf("unexpected job meta: %+v", jobV3)
	}
	if jobV3.InputBytes > MaxBaselineV3InputBytes {
		t.Fatalf("input_bytes %d > 64 KiB cap %d", jobV3.InputBytes, MaxBaselineV3InputBytes)
	}

	exec := NewExecutor("exec-m5", "secret-token-m5")

	// 旧 v2 执行器不得领走 v3 任务
	claimV2, err := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{MaxSchemaVersion: 2, SupportedKinds: []string{KindDailyBaseline}})
	if err != nil || claimV2 != nil {
		t.Fatalf("v2 executor must not claim v3 job: got (%v, %v)", claimV2, err)
	}

	// 新 v3 执行器成功领取并核验载荷字节数、隐私红线与 coverage_stats
	claimV3, err := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{MaxSchemaVersion: 3, SupportedKinds: []string{KindDailyBaseline}})
	if err != nil || claimV3 == nil || claimV3.Task.ID != jobV3.ID {
		t.Fatalf("v3 executor claim failed: (%v, %v)", claimV3, err)
	}
	if len(claimV3.Payload) > MaxBaselineV3InputBytes {
		t.Fatalf("claimed payload len %d > 65536", len(claimV3.Payload))
	}
	if strings.Contains(string(claimV3.Payload), "account_id") || strings.Contains(string(claimV3.Payload), "cost_price") {
		t.Fatalf("privacy violation in v3 payload")
	}
	var decodedPayload BaselineV3Payload
	if err := json.Unmarshal(claimV3.Payload, &decodedPayload); err != nil {
		t.Fatalf("unmarshal v3 payload: %v", err)
	}
	if decodedPayload.CoverageStats.PayloadBytes != len(claimV3.Payload) {
		t.Fatalf("payload_bytes=%d != actual len=%d", decodedPayload.CoverageStats.PayloadBytes, len(claimV3.Payload))
	}
	if decodedPayload.CoverageStats.UnsupportedSGCount != 2 {
		t.Fatalf("unsupported_sg_count=%d, want 2", decodedPayload.CoverageStats.UnsupportedSGCount)
	}

	// 构造模型回传：故意对 SYM02(coverage_unknown) 越界给 BUY，对 SYM03(flag_present) 越界给 STRONG_BUY，验证服务端强制降级！
	p65 := "0.65"
	signals := make([]WatchlistSignalV3, 0, len(decodedPayload.WatchlistSymbols))
	for _, sym := range decodedPayload.WatchlistSymbols {
		rating := RatingBuy
		if sym.Code == "US.SYM03" {
			rating = RatingStrongBuy // 应被 flag_present 强制降为 NEUTRAL
		}
		fcs := []HorizonForecastV2{
			{HorizonTradingDays: 5, ForecastStatus: ForecastInputQuantified, ProbOutperformSPY: &p65, ProbBasis: ProbBasisLLMSubjectiveUncalibrated},
			{HorizonTradingDays: 21, ForecastStatus: ForecastInputQuantified, ProbOutperformSPY: &p65, ProbBasis: ProbBasisLLMSubjectiveUncalibrated},
			{HorizonTradingDays: 63, ForecastStatus: ForecastInputQuantified, ProbOutperformSPY: &p65, ProbBasis: ProbBasisLLMSubjectiveUncalibrated},
		}
		signals = append(signals, WatchlistSignalV3{
			Code: sym.Code, Rating: rating, Forecasts: fcs,
			FundamentalRationale: "TTM FCF positive (21D)", FlowVolumeEvidence: "RTH_COMPLETED 2026-12-09 proxy",
			SafetyAndCrowdingNote: "Checked", CounterCase: "Macro slowdown", InvalidationCondition: "Close < 105",
		})
	}
	rep3 := ReportV3{
		Summary: "M5 daily watchlist summary", Detail: "Full details", Stance: "neutral",
		Sources:          []Source{{Name: "sec_edgar", AsOf: "2026-12-09"}},
		Invalidation:     "SPY < 580",
		InsufficientData: false,
		HoldingViews: []HoldingViewV2{
			{
				Code: "US.SYM01", ThesisSummary: "Core holding", BullCase: "FCF", BearPremortem: "Multiple compression",
				InvalidationCondition: "Close < 105", ThesisAction: "maintain",
				Forecasts: signals[0].Forecasts,
			},
		},
		WatchlistSignals: signals,
	}

	compReq := CompleteRequest{
		TaskID: jobV3.ID, LeaseToken: claimV3.LeaseToken, Version: claimV3.Version,
		SchemaVersion: SchemaVersionV3, ReportV3: &rep3, Report: rep3.ToV1(),
	}
	doneJob, err := svc.Complete(ctx, exec, compReq)
	if err != nil || doneJob.Status != store.AnalysisCompleted {
		t.Fatalf("Complete v3 failed: job=%+v err=%v", doneJob, err)
	}
	// 验证重放幂等（含 Clamping 改写后的落盘摘要匹配）
	if _, err := svc.Complete(ctx, exec, compReq); err != nil {
		t.Fatalf("idempotent replay of clamped v3 failed: %v", err)
	}

	// AC6.1 & AC6.2: 全队列 28 只美股 × 3 期限 = 84 条 research_forecasts 全部写入，且 0 条 SG.*！
	allFC, err := st.ListResearchForecastsWithEval(ctx, "", "", 200)
	if err != nil {
		t.Fatalf("ListResearchForecastsWithEval: %v", err)
	}
	if len(allFC) != 28*3 {
		t.Fatalf("forecast row count = %d, want %d (28 US symbols * 3 horizons)", len(allFC), 28*3)
	}
	for _, row := range allFC {
		if row.Forecast.Market != "US" || strings.HasPrefix(row.Forecast.Code, "SG.") {
			t.Fatalf("unexpected non-US forecast row: %+v", row.Forecast)
		}
	}

	// 核验快照中的服务端硬降级结果与 SG 确定性弃权
	snaps, err := st.ListWatchlistSignalSnapshots(ctx)
	if err != nil {
		t.Fatalf("ListWatchlistSignalSnapshots: %v", err)
	}
	if snaps["US.SYM02"].Rating != RatingAbstain || snaps["US.SYM02"].ClampedFrom != RatingBuy {
		t.Fatalf("US.SYM02 (coverage_unknown) snapshot = %+v, want clamped ABSTAIN", snaps["US.SYM02"])
	}
	if snaps["US.SYM03"].Rating != RatingNeutral || snaps["US.SYM03"].ClampedFrom != RatingStrongBuy {
		t.Fatalf("US.SYM03 (flag_present 12b-25) snapshot = %+v, want clamped NEUTRAL", snaps["US.SYM03"])
	}
	if snaps["SG.D05"].Rating != RatingAbstain || snaps["SG.D05"].MarketSupportStatus != provider.MarketCapabilityUnsupportedByOpenD {
		t.Fatalf("SG.D05 snapshot = %+v, want unsupported_by_opend -> ABSTAIN", snaps["SG.D05"])
	}

	// 验证 Report() 同时返回 v1 report 与 report_v3
	rvOut, err := svc.Report(ctx, jobV3.ID)
	if err != nil || rvOut.ReportV3 == nil || rvOut.Report.Summary != "M5 daily watchlist summary" {
		t.Fatalf("svc.Report(v3) failed: %+v err=%v", rvOut, err)
	}

	// AC1.2: PrepareM5Rollback 终止在途 v3 任务、拦截迟到回传并将默认版本切回 2
	jobOpen, err := svc.CreateDailyBaselineWithMarket(ctx, "", 45*time.Minute, portSnap, mktSnap)
	if err != nil {
		t.Fatalf("create second v3 job: %v", err)
	}
	claimOpen, err := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{MaxSchemaVersion: 3, SupportedKinds: []string{KindDailyBaseline}})
	if err != nil || claimOpen == nil {
		t.Fatalf("claim second v3 job: %v", err)
	}
	rbSum, err := svc.PrepareM5Rollback(ctx, "")
	if err != nil || rbSum.TerminatedJobs != 1 || rbSum.DefaultBaselineSchemaVersion != SchemaVersionV2 {
		t.Fatalf("PrepareM5Rollback = %+v, err=%v", rbSum, err)
	}
	afterJob, _ := svc.Get(ctx, jobOpen.ID)
	if afterJob.Status != store.AnalysisFailed || afterJob.LastError != "terminated_by_rollback_m5" {
		t.Fatalf("terminated v3 job state = %+v, want failed / terminated_by_rollback_m5", afterJob)
	}
	_, errLate := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: jobOpen.ID, LeaseToken: claimOpen.LeaseToken, Version: claimOpen.Version,
		SchemaVersion: SchemaVersionV3, ReportV3: &rep3, Report: rep3.ToV1(),
	})
	if !errors.Is(errLate, store.ErrAnalysisStale) {
		t.Fatalf("late v3 complete after rollback = %v, want ErrAnalysisStale", errLate)
	}
}
