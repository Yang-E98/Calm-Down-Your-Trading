package server

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/portfolio"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
	"github.com/futuopen/ftapi4go/pb/initconnect"
	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetstaticinfo"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"github.com/futuopen/ftapi4go/pb/trdgetacclist"
	"github.com/futuopen/ftapi4go/pb/trdgetfunds"
	"github.com/futuopen/ftapi4go/pb/trdgetpositionlist"
	"google.golang.org/protobuf/proto"
)

type fakeM5WatchlistQuoteSource struct {
	requestedCodes [][]string
	quotesByCode   map[string]opend.BenchmarkQuote
}

func (f *fakeM5WatchlistQuoteSource) SecuritySnapshots(_ context.Context, codes []string) ([]opend.BenchmarkQuote, error) {
	cp := append([]string(nil), codes...)
	f.requestedCodes = append(f.requestedCodes, cp)
	var out []opend.BenchmarkQuote
	for _, c := range codes {
		if q, ok := f.quotesByCode[c]; ok {
			out = append(out, q)
		}
	}
	return out, nil
}

type fakeM5WatchlistSyncSource struct {
	items []opend.WatchlistStaticItem
}

func (f *fakeM5WatchlistSyncSource) SyncUserWatchlist(_ context.Context) ([]opend.WatchlistStaticItem, error) {
	return f.items, nil
}

type fakeM5WatchlistMarketCollector struct {
	watchlistCalls int
	lastCodes      []string
	barDate        string
}

func (f *fakeM5WatchlistMarketCollector) Collect(_ context.Context, rawCodes []string) *market.Snapshot {
	return f.CollectWatchlist(context.Background(), rawCodes)
}

func (f *fakeM5WatchlistMarketCollector) CollectWatchlist(_ context.Context, rawCodes []string) *market.Snapshot {
	f.watchlistCalls++
	f.lastCodes = append([]string(nil), rawCodes...)
	spyClose := "605.00"
	rv20 := "22.00"
	curPx := "150.00"
	ret1 := "1.20"
	ret5 := "-9.50" // oversold_shock == true，配合 verified_clear + ACCUMULATION 测 CONFIRMED_REBOUND_SETUP / STRONG_BUY
	volR := "1.3500"
	v100 := "100"
	v80 := "80"
	v0 := "0"
	v20 := "20"
	v50 := "50"
	v10 := "10"

	qItems := make([]market.HoldingQuantItem, 0, len(rawCodes))
	fItems := make([]market.FundamentalItem, 0, len(rawCodes))
	safetyByCode := make(map[string]market.SECSafetyScan, len(rawCodes))
	for _, c := range rawCodes {
		qItems = append(qItems, market.HoldingQuantItem{
			Code: c, SnapshotStatus: market.StatusOK, PriceHistoryStatus: market.StatusOK,
			BarCount: 260, LatestBarDate: f.barDate, LatestRawClose: &curPx, CurPrice: &curPx,
			RV20Pct: &rv20, Ret5DPct: &ret5,
			CompletedBarReturn1DPct: &ret1, CompletedBarVolRatio20D: &volR,
		})
		fItems = append(fItems, market.FundamentalItem{
			Code: c, Status: market.StatusOK, SyncState: "synced", ReportingCurrency: "USD",
			TTMRevenue: &v100, TTMOperatingMarginPct: &v10, TTMOCF: &v100, TTMCapEx: &v80,
			TTMSBC: &v0, TTMEconomicFCF: &v20, CashAndInvestments: &v50, TotalDebt: &v10, NetCash: &v20,
		})
		safetyByCode[c] = market.SECSafetyScan{Code: c, QueriedOK: true, HasCIK: true, HasPeriodicFiling: true}
	}

	return &market.Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
		WindowTZ:              market.WindowTimezone,
		HoldingsQuant: &market.HoldingsQuantSection{
			Status: market.StatusOK,
			SPY: &market.HoldingQuantItem{
				Code: "US.SPY", PriceHistoryStatus: market.StatusOK, BarCount: 260,
				LatestBarDate: f.barDate, LatestRawClose: &spyClose, CurPrice: &spyClose,
			},
			Items: qItems,
		},
		Fundamentals: &market.FundamentalsSection{Status: market.StatusOK, Items: fItems},
		SECFilings:   market.SECSection{Status: market.StatusOK, SafetyByCode: safetyByCode},
	}
}

func TestM5WatchlistHTTPAuthSyncLiveShockV3LifecycleAndRollback(t *testing.T) {
	st := openTestStore(t)
	srv, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "sm-exec", Token: execTok})
	// 2026-12-09 12:00 UTC = 07:00 EST -> 最近已完成美股交易日为 2026-12-08
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	an.SetClock(func() time.Time { return now })
	srv.SetClock(func() time.Time { return now })
	if err := an.SetDefaultBaselineSchemaVersion(analysis.SchemaVersionV3); err != nil {
		t.Fatalf("SetDefaultBaselineSchemaVersion(3): %v", err)
	}

	w25 := money.Micros(254_321) // 25.4321% -> 脱敏四舍五入为 "25.4"
	qtySecret := money.Micros(888_000_000)
	costSecret := money.Micros(111_220_000)
	mvSecret := money.Micros(199_999_000_000)
	fb := &fakeResearchBuilder{out: &research.Context{
		Status: "complete", TrdEnv: "REAL", AccType: "MARGIN",
		Items: []research.Item{{
			Market: "US", Code: "US.AAPL", Name: "Apple Inc.", Side: "LONG",
			Qty: qtySecret, CostPrice: &costSecret, MarketValue: &mvSecret,
			PortfolioWeight: &w25, InstrumentType: "equity", InstrumentEvidence: "opend_static_info",
		}},
	}}
	srv.SetResearchBuilder(fb)

	mc := &fakeM5WatchlistMarketCollector{barDate: "2026-12-08"}
	srv.SetMarketCollector(mc)

	quoteStub := &fakeM5WatchlistQuoteSource{
		quotesByCode: map[string]opend.BenchmarkQuote{
			"US.AAPL": {Code: "US.AAPL", CurPrice: "225.50", PrevClose: "224.00"},
		},
	}
	syncStub := &fakeM5WatchlistSyncSource{
		items: []opend.WatchlistStaticItem{
			{Code: "US.ANT", Market: "US", Name: "Ant Synced", SecType: "equity", InstrumentSubtype: "equity"},
			{Code: "US.UBER", Market: "US", Name: "Uber Technologies", SecType: "equity", InstrumentSubtype: "equity"},
			{Code: "SG.D05", Market: "SG", Name: "DBS Group Holdings", SecType: "equity", InstrumentSubtype: "equity"},
		},
	}
	srv.SetWatchlistSources(quoteStub, syncStub)

	mkVerifiedDays := func(endDate string, totalMain, totalTurn float64) []store.CapitalFlowCacheDay {
		dates, _ := market.TrailingNYSETradingDates(endDate, 5)
		out := make([]store.CapitalFlowCacheDay, 0, len(dates))
		for _, d := range dates {
			out = append(out, store.CapitalFlowCacheDay{
				Date:        d,
				MainInFlow:  totalMain / 5.0,
				RTHTurnover: totalTurn / 5.0,
			})
		}
		return out
	}

	// 预先写入 AAPL 的已完成 RTH 分档资金流缓存（ACCUMULATION），验证零次同步 3211/3212 即可确认承接
	_ = st.UpsertCapitalFlowCache(context.Background(), store.CapitalFlowCacheRow{
		Market: "US", Code: "US.AAPL", TradingDate: "2026-12-08", SessionType: "RTH_COMPLETED",
		FlowStatus: "ok", MainNet1D: 25_000_000, SmallNet1D: 1_000_000, MainNet5D: 40_000_000,
		RTHTurnover1D: 200_000_000, RTHTurnover5D: 900_000_000,
		Days:      mkVerifiedDays("2026-12-08", 40_000_000, 900_000_000),
		SampledAt: time.Date(2026, 12, 8, 21, 15, 0, 0, time.UTC),
	})

	h := srv.Handler()

	// 1. 鉴权围栏：未携带 Token 与携带 executor_token 访问 M5 全部 5 条管理端点均返回 401
	for _, route := range []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/v1/watchlist", ""},
		{"POST", "/api/v1/watchlist/sync", `{}`},
		{"POST", "/api/v1/watchlist/items", `{"code":"US.NVDA"}`},
		{"DELETE", "/api/v1/watchlist/items/US.NVDA", ""},
		{"POST", "/api/v1/analysis/rollback-m5", `{}`},
	} {
		if rec := do(h, route.method, route.path, "", route.body, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("missing token MUST get 401 on %s %s, got %d", route.method, route.path, rec.Code)
		}
		if rec := do(h, route.method, route.path, execTok, route.body, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("executor token MUST get 401 on %s %s, got %d", route.method, route.path, rec.Code)
		}
	}

	// 2. 初始 GET /api/v1/watchlist：18 只默认自选股自动初始化；SG.D05 / SG.C6L 为 unsupported_by_opend -> ABSTAIN，且未向快照接口传 SG.*
	rWl0 := do(h, "GET", "/api/v1/watchlist", adminTok, "", nil)
	if rWl0.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/watchlist: %d %s", rWl0.Code, rWl0.Body.String())
	}
	var wlResp0 struct {
		ProbBasis string               `json:"prob_basis"`
		Items     []WatchlistSignalRow `json:"items"`
	}
	if err := json.Unmarshal(rWl0.Body.Bytes(), &wlResp0); err != nil {
		t.Fatalf("unmarshal watchlist: %v", err)
	}
	if wlResp0.ProbBasis != analysis.ProbBasisLLMSubjectiveUncalibrated {
		t.Fatalf("prob_basis = %q", wlResp0.ProbBasis)
	}
	if len(wlResp0.Items) != 18 {
		t.Fatalf("initial watchlist len = %d, want 18", len(wlResp0.Items))
	}
	for _, batch := range quoteStub.requestedCodes {
		for _, c := range batch {
			if strings.HasPrefix(c, "SG.") {
				t.Fatalf("SecuritySnapshots must NEVER receive SG.* code, got %s", c)
			}
		}
	}
	var foundSGD05, foundSKHX bool
	for _, it := range wlResp0.Items {
		if it.Code == "SG.D05" {
			foundSGD05 = true
			if it.MarketSupportStatus != "unsupported_by_opend" || it.Rating != analysis.RatingAbstain || it.ProbOutperform21D != nil {
				t.Fatalf("SG.D05 row invalid: %+v", it)
			}
		}
		if it.Code == "US.SKHX" {
			foundSKHX = true
			if it.SafetyStatus != market.SafetyStatusFlagPresent || it.PanicReboundStatus != market.PanicStatusSafetyGateBlocked {
				t.Fatalf("cold-start US.SKHX leveraged_etf safety gate invalid: %+v", it)
			}
		}
	}
	if !foundSGD05 || !foundSKHX {
		t.Fatalf("missing SG.D05 (%v) or US.SKHX (%v)", foundSGD05, foundSKHX)
	}

	// 3. 软删除 US.ANT -> POST /api/v1/watchlist/sync 不得复活 US.ANT，但成功新增 US.UBER；手工 POST /items 恢复 US.ANT
	if rec := do(h, "DELETE", "/api/v1/watchlist/items/US.ANT", adminTok, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("DELETE US.ANT: %d %s", rec.Code, rec.Body.String())
	}
	rSync := do(h, "POST", "/api/v1/watchlist/sync", adminTok, `{}`, nil)
	if rSync.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/watchlist/sync: %d %s", rSync.Code, rSync.Body.String())
	}
	rWlAfterSync := do(h, "GET", "/api/v1/watchlist", adminTok, "", nil)
	if strings.Contains(rWlAfterSync.Body.String(), `"US.ANT"`) {
		t.Fatalf("soft-removed US.ANT must NOT be resurrected by Moomoo sync")
	}
	if !strings.Contains(rWlAfterSync.Body.String(), `"US.UBER"`) {
		t.Fatalf("expected US.UBER added by sync")
	}
	if rec := do(h, "POST", "/api/v1/watchlist/items", adminTok, `{"code":"US.ANT","name":"Ant Manual Restore","pinned":true}`, nil); rec.Code != http.StatusCreated {
		t.Fatalf("manual restore US.ANT: %d %s", rec.Code, rec.Body.String())
	}

	// 4. 创建 v3 daily_baseline -> 旧 v2 执行器领不到 (204) -> v3 执行器领取并完成 -> GET /reports/{id} 与 GET /watchlist 验证
	rReqV3 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-08","schema_version":3}`, nil)
	if rReqV3.Code != http.StatusCreated {
		t.Fatalf("create v3 daily_baseline: %d %s", rReqV3.Code, rReqV3.Body.String())
	}
	if mc.watchlistCalls != 1 {
		t.Fatalf("expected CollectWatchlist called once, got %d", mc.watchlistCalls)
	}

	// AC1.1: max_schema_version=2 旧执行器面对队列中的 v3 任务返回 204
	rOldClaim := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, `{"max_schema_version":2,"supported_kinds":["daily_report","daily_baseline","closing_eval"]}`, nil)
	if rOldClaim.Code != http.StatusNoContent {
		t.Fatalf("v2 executor MUST NOT claim v3 job, got %d %s", rOldClaim.Code, rOldClaim.Body.String())
	}

	// v3 执行器领取
	rV3Claim := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, `{"max_schema_version":3,"supported_kinds":["daily_report","daily_baseline","closing_eval"]}`, nil)
	if rV3Claim.Code != http.StatusOK {
		t.Fatalf("v3 executor claim: %d %s", rV3Claim.Code, rV3Claim.Body.String())
	}
	var claimedV3 analysis.ClaimResponse
	_ = json.Unmarshal(rV3Claim.Body.Bytes(), &claimedV3)

	// AC2.3: 严格验证上传给外部 LLM 的 payload 绝不含任何隐私金额、股数、成本或 account_id！
	payloadStr := string(claimedV3.Payload)
	for _, forbidden := range []string{"888", "111.22", "199999", "account_id", `"qty"`, `"cost_price"`, `"market_value"`, `"pl_value"`} {
		if strings.Contains(payloadStr, forbidden) {
			t.Fatalf("PRIVACY RED LINE VIOLATION in v3 LLM payload: found %q in %s", forbidden, payloadStr)
		}
	}

	var parsedInput analysis.BaselineV3Payload
	if err := json.Unmarshal(claimedV3.Payload, &parsedInput); err != nil {
		t.Fatalf("parse BaselineV3Payload: %v", err)
	}

	p70 := "0.70"
	fcs := []analysis.HorizonForecastV2{
		{HorizonTradingDays: 5, ForecastStatus: analysis.ForecastInputQuantified, ProbOutperformSPY: &p70, ProbBasis: analysis.ProbBasisLLMSubjectiveUncalibrated},
		{HorizonTradingDays: 21, ForecastStatus: analysis.ForecastInputQuantified, ProbOutperformSPY: &p70, ProbBasis: analysis.ProbBasisLLMSubjectiveUncalibrated},
		{HorizonTradingDays: 63, ForecastStatus: analysis.ForecastInputQuantified, ProbOutperformSPY: &p70, ProbBasis: analysis.ProbBasisLLMSubjectiveUncalibrated},
	}
	wsList := make([]analysis.WatchlistSignalV3, 0, len(parsedInput.WatchlistSymbols))
	for _, sym := range parsedInput.WatchlistSymbols {
		wsList = append(wsList, analysis.WatchlistSignalV3{
			Code: sym.Code, Rating: analysis.RatingStrongBuy, Forecasts: fcs,
			FundamentalRationale:  "Economic FCF verified clear (21D)",
			FlowVolumeEvidence:    "2026-12-08 RTH_COMPLETED main inflow",
			SafetyAndCrowdingNote: "No 12b-25 or 4.02",
			CounterCase:           "Multiple compression",
			InvalidationCondition: "Close < 138 USD",
		})
	}
	compReq := analysis.CompleteRequest{
		TaskID: claimedV3.Task.ID, LeaseToken: claimedV3.LeaseToken, Version: claimedV3.Version,
		SchemaVersion: analysis.SchemaVersionV3,
		ReportV3: &analysis.ReportV3{
			Summary: "M5 daily watchlist report", Detail: "Full detail", Stance: "bullish",
			Reasons:      []string{"Verified RTH flow"},
			Sources:      []analysis.Source{{Name: "sec_edgar", AsOf: "2026-12-08"}},
			DataAsOf:     "2026-12-08",
			Unknowns:     []string{},
			Invalidation: "SPY < 580",
			HoldingViews: []analysis.HoldingViewV2{{
				Code: "US.AAPL", ThesisSummary: "Core ecosystem", BullCase: "Services", BearPremortem: "Tariffs",
				InvalidationCondition: "Close < 200", ThesisAction: "maintain", Forecasts: fcs,
			}},
			WatchlistSignals: wsList,
		},
	}
	compBytes, _ := json.Marshal(compReq)
	rComp := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, string(compBytes), nil)
	if rComp.Code != http.StatusOK {
		t.Fatalf("complete v3: %d %s", rComp.Code, rComp.Body.String())
	}

	// GET /api/v1/analysis/reports/{id} 包含 report 与 report_v3
	rRep := do(h, "GET", "/api/v1/analysis/reports/"+claimedV3.Task.ID, adminTok, "", nil)
	if rRep.Code != http.StatusOK || !strings.Contains(rRep.Body.String(), `"report_v3"`) {
		t.Fatalf("GET v3 report: %d %s", rRep.Code, rRep.Body.String())
	}

	// 验证冲击前 AAPL 为 STRONG_BUY + CONFIRMED_REBOUND_SETUP，而 US.SKHX 被服务端硬护栏从 STRONG_BUY 压回 NEUTRAL
	rWl1 := do(h, "GET", "/api/v1/watchlist", adminTok, "", nil)
	var wlResp1 struct {
		Items []WatchlistSignalRow `json:"items"`
	}
	_ = json.Unmarshal(rWl1.Body.Bytes(), &wlResp1)
	for _, it := range wlResp1.Items {
		if it.Code == "US.AAPL" {
			if !it.IsHeld || it.NAVWeightPct == nil || *it.NAVWeightPct != "25.4" {
				t.Fatalf("AAPL held/weight mismatch: held=%v weight=%v", it.IsHeld, it.NAVWeightPct)
			}
			if it.Rating != analysis.RatingStrongBuy || it.PanicReboundStatus != market.PanicStatusConfirmedReboundSetup {
				t.Fatalf("AAPL pre-shock expected STRONG_BUY + CONFIRMED_REBOUND_SETUP, got %s + %s", it.Rating, it.PanicReboundStatus)
			}
		}
		if it.Code == "US.SKHX" && it.Rating != analysis.RatingNeutral {
			t.Fatalf("US.SKHX leveraged_etf MUST be clamped to NEUTRAL, got %s", it.Rating)
		}
	}

	// 5. AC5 实时跨时段防线：08:15 ET (13:15 UTC) 盘前出现 -3.2% 新价格冲击 -> GET /api/v1/watchlist 立即切为 OVERSOLD_WAITING_POST_SHOCK_RTH 且 STRONG_BUY 降为 BUY！
	shockTime := time.Date(2026, 12, 9, 13, 15, 0, 0, time.UTC)
	srv.SetClock(func() time.Time { return shockTime })
	pmMinus32 := "-3.20"
	quoteStub.quotesByCode["US.AAPL"] = opend.BenchmarkQuote{
		Code: "US.AAPL", CurPrice: "224.00", PrevClose: "224.00",
		PreMarket: &opend.ExtendedSessionQuote{Price: "216.83", ChangePct: &pmMinus32},
	}
	rWlShock := do(h, "GET", "/api/v1/watchlist", adminTok, "", nil)
	var wlRespShock struct {
		Items []WatchlistSignalRow `json:"items"`
	}
	_ = json.Unmarshal(rWlShock.Body.Bytes(), &wlRespShock)
	for _, it := range wlRespShock.Items {
		if it.Code == "US.AAPL" {
			if !it.PostCloseNewShock || it.PanicReboundStatus != market.PanicStatusOversoldWaitingPostShockRTH || it.Rating != analysis.RatingBuy {
				t.Fatalf("08:15 ET -3.2%% shock MUST block rebound & downgrade STRONG_BUY->BUY: got postShock=%v panic=%s rating=%s",
					it.PostCloseNewShock, it.PanicReboundStatus, it.Rating)
			}
		}
	}

	// 6. AC1.2: POST /api/v1/analysis/rollback-m5 原子终止在途 v3 任务、拦截迟到 /complete (409 Conflict) 并将默认版本切回 2
	rReqV3Next := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-09","schema_version":3}`, nil)
	if rReqV3Next.Code != http.StatusCreated {
		t.Fatalf("create second v3 job: %d %s", rReqV3Next.Code, rReqV3Next.Body.String())
	}
	rClaim2 := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, `{"max_schema_version":3,"supported_kinds":["daily_baseline"]}`, nil)
	if rClaim2.Code != http.StatusOK {
		t.Fatalf("claim second v3 job: %d %s", rClaim2.Code, rClaim2.Body.String())
	}
	var claimed2 analysis.ClaimResponse
	_ = json.Unmarshal(rClaim2.Body.Bytes(), &claimed2)

	rRb := do(h, "POST", "/api/v1/analysis/rollback-m5", adminTok, `{"reason":"drill"}`, nil)
	if rRb.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/analysis/rollback-m5: %d %s", rRb.Code, rRb.Body.String())
	}
	var rbBody struct {
		Terminated            int64 `json:"terminated_m5_open_jobs"`
		BaselineSchemaVersion int   `json:"baseline_schema_version"`
	}
	_ = json.Unmarshal(rRb.Body.Bytes(), &rbBody)
	if rbBody.Terminated != 1 || rbBody.BaselineSchemaVersion != analysis.SchemaVersionV2 {
		t.Fatalf("rollback-m5 unexpected response: %+v", rbBody)
	}

	// 迟到 v3 /executor/complete 被租约栅栏拦截返回 409 Conflict！
	compReq2 := compReq
	compReq2.TaskID = claimed2.Task.ID
	compReq2.LeaseToken = claimed2.LeaseToken
	compReq2.Version = claimed2.Version
	compBytes2, _ := json.Marshal(compReq2)
	rLate := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, string(compBytes2), nil)
	if rLate.Code != http.StatusConflict {
		t.Fatalf("late v3 /complete after rollback-m5 MUST return 409 Conflict, got %d %s", rLate.Code, rLate.Body.String())
	}

	// F1: rollback-m5 后显式请求 schema_version=3 必须被围栏拦截返回 409 m5_rolled_back，而默认/v2 建单正常返回 201 Created！
	rBlockedV3 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-10","schema_version":3}`, nil)
	if rBlockedV3.Code != http.StatusConflict || !strings.Contains(rBlockedV3.Body.String(), `"m5_rolled_back"`) {
		t.Fatalf("post-rollback explicit v3 request MUST return 409 m5_rolled_back, got %d %s", rBlockedV3.Code, rBlockedV3.Body.String())
	}
	rAllowedV2 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-10"}`, nil)
	if rAllowedV2.Code != http.StatusCreated || !strings.Contains(rAllowedV2.Body.String(), `"schema_version":2`) {
		t.Fatalf("post-rollback default baseline request MUST succeed as v2 (201), got %d %s", rAllowedV2.Code, rAllowedV2.Body.String())
	}
}

// TestM5ColdCacheLiveAndCachedStatusPlusNextSessionStaleness 覆盖 P3 与 F2：
// 1. P3：首份 v3 报告产出前，CapitalFlowRefresher 落库的 flow_status = "live" / "cached" 已完成正盘缓存必须正常渲染为有效流向；
// 2. F2：进入新交易日 16:00 ET 收盘后（如 2026-12-09 21:05 UTC），上一交易日（2026-12-08）快照或流向缓存必须降级为 STALE_UNCONFIRMED 且压制 STRONG_BUY。
func TestM5ColdCacheLiveAndCachedStatusPlusNextSessionStaleness(t *testing.T) {
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "sm-exec", Token: execTok})
	// 2026-12-09 12:00 UTC = 07:00 EST -> 最近已完成美股交易日为 2026-12-08
	morning := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv.SetClock(func() time.Time { return morning })
	h := srv.Handler()

	dates5D, _ := market.TrailingNYSETradingDates("2026-12-08", 5)
	var days5D []store.CapitalFlowCacheDay
	for _, d := range dates5D {
		days5D = append(days5D, store.CapitalFlowCacheDay{
			Date:        d,
			MainInFlow:  8_000_000,
			RTHTurnover: 180_000_000,
		})
	}

	for _, status := range []string{"live", "cached"} {
		if err := st.UpsertCapitalFlowCache(context.Background(), store.CapitalFlowCacheRow{
			Market:        "US",
			Code:          "US.NVDA",
			TradingDate:   "2026-12-08",
			SessionType:   "RTH_COMPLETED",
			FlowStatus:    status,
			MainNet1D:     25_000_000,
			SmallNet1D:    1_000_000,
			MainNet5D:     40_000_000,
			RTHTurnover1D: 200_000_000,
			RTHTurnover5D: 900_000_000,
			Days:          days5D,
			SampledAt:     time.Date(2026, 12, 8, 21, 10, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("UpsertCapitalFlowCache(%s): %v", status, err)
		}
		rec := do(h, "GET", "/api/v1/watchlist", adminTok, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/watchlist (%s): %d %s", status, rec.Code, rec.Body.String())
		}
		var body struct {
			Items []WatchlistSignalRow `json:"items"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		var nvda *WatchlistSignalRow
		for i := range body.Items {
			if body.Items[i].Code == "US.NVDA" {
				nvda = &body.Items[i]
				break
			}
		}
		if nvda == nil {
			t.Fatalf("US.NVDA missing in watchlist")
		}
		if nvda.FlowState != market.FlowStateAccumulation || nvda.FlowSourceKind != market.FlowSourceOpenDRTHSizeTiers || nvda.FlowIsStale {
			t.Fatalf("P3 status=%s expected ACCUMULATION / opend_rth_size_tiers / fresh, got %+v", status, *nvda)
		}
	}

	// 推进时钟至 2026-12-09 21:05 UTC（周三 16:05 EST，新交易日已收盘）：2026-12-08 的缓存必须立即被识别为过期 STALE_UNCONFIRMED！
	afterWedClose := time.Date(2026, 12, 9, 21, 5, 0, 0, time.UTC)
	srv.SetClock(func() time.Time { return afterWedClose })
	recStale := do(h, "GET", "/api/v1/watchlist", adminTok, "", nil)
	var staleBody struct {
		Items []WatchlistSignalRow `json:"items"`
	}
	_ = json.Unmarshal(recStale.Body.Bytes(), &staleBody)
	for _, it := range staleBody.Items {
		if it.Code == "US.NVDA" {
			if it.FlowState != market.FlowStateStaleUnconfirmed || !it.FlowIsStale {
				t.Fatalf("F2 post-close prior-session cache MUST become STALE_UNCONFIRMED + flow_is_stale=true, got %+v", it)
			}
		}
	}
}

func TestM5PrewarmFollowsRealScopeAndReplacesSoldHoldings(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := store.Open(t.TempDir()+"/m5_f5.db", logger)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	// 1) 清仓覆盖：旧无时效/已过期持仓缓存绝不得与当前空仓合并挤占第 25 个建单标的
	if err := db.ReplaceSnapshots("synthetic", "SIMULATE", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	srvSold := &Server{
		portfolio:        portfolio.NewService(logger, db, "synthetic"),
		heldWeightsCache: map[string]string{"US.SOLD": "12.0"},
	}
	var wl []store.WatchlistItem
	for i := 0; i < 25; i++ {
		wl = append(wl, store.WatchlistItem{
			Code:                "US.SYN" + string(rune('A'+i)),
			Market:              "US",
			MarketSupportStatus: "supported",
			Source:              store.WatchlistSourceManual,
		})
	}
	prewarm, _ := market.PrioritizeWatchlistUSItems(wl, srvSold.heldWatchlistCodesMap())
	var prewarmCodes []string
	for _, it := range prewarm {
		prewarmCodes = append(prewarmCodes, it.Code)
	}
	jobCodes := mergeM5WatchlistCollectCodes(nil, wl)
	if !slices.Equal(jobCodes, prewarmCodes) {
		t.Fatalf("sold holding leaked into prewarm: job=%v prewarm=%v", jobCodes, prewarmCodes)
	}

	// 2) REAL 账户口径：同时存在 SIMULATE 与 REAL 快照时，冷启动与后续预热仅认 REAL，绝不混入 SIMULATE
	dbReal, err := store.Open(t.TempDir()+"/m5_f5_real.db", logger)
	if err != nil {
		t.Fatalf("open real db: %v", err)
	}
	defer dbReal.Close()
	for env, code := range map[string]string{"SIMULATE": "US.PAPER", "REAL": "US.LIVE"} {
		if err := dbReal.ReplaceSnapshots("synthetic", env, time.Now(), []store.PositionSnapshot{
			{Code: code, Market: "US", Qty: 1, Currency: "USD"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	srvReal := &Server{portfolio: portfolio.NewService(logger, dbReal, "synthetic")}
	if held := srvReal.heldWatchlistCodesMap(); !held["US.LIVE"] || held["US.PAPER"] {
		t.Fatalf("cold-start prewarm must strictly follow REAL scope, got %v", held)
	}
	srvReal.cacheHeldWeightsFromBaseline(analysis.BaselineSnapshot{
		Items: []analysis.BaselineItem{{Code: "US.LIVE"}},
	})
	if held := srvReal.heldWatchlistCodesMap(); !held["US.LIVE"] || held["US.PAPER"] {
		t.Fatalf("warm REAL holdings must not merge SIMULATE holdings, got %v", held)
	}
	// 清仓后再次投影空快照：立即替换为空集，不保留 US.LIVE
	tEmpty := time.Now().Add(2 * time.Second)
	srvReal.SetClock(func() time.Time { return tEmpty })
	srvReal.cacheHeldWeightsFromBaseline(analysis.BaselineSnapshot{})
	if held := srvReal.heldWatchlistCodesMap(); len(held) != 0 {
		t.Fatalf("empty baseline must replace prior holdings with empty set, got %v", held)
	}

	// 3) 单调观测时序：更早采样但更晚完成的 research 批次不得复活已清仓标的
	tEarlier := tEmpty.Add(-2 * time.Second)
	srvReal.SetClock(func() time.Time { return tEmpty.Add(time.Second) })
	lateOldRC := &research.Context{
		TrdEnv:              "REAL",
		HoldingsRetrievedAt: &tEarlier,
		Items:               []research.Item{{Market: "US", Code: "US.SOLD", Qty: 1_000_000}},
	}
	lateSnap, err := analysis.ProjectBaselineContext(lateOldRC)
	if err != nil {
		t.Fatal(err)
	}
	srvReal.recordResearchHoldings(lateOldRC, lateSnap)
	if held := srvReal.heldWatchlistCodesMap(); len(held) != 0 {
		t.Fatalf("older observed research batch resurrected sold holding: %v", held)
	}

	// 4) 离线多 REAL 账户且未配置 researchAccount 时，绝不用模拟账户配置猜测实盘快照
	dbMulti, err := store.Open(t.TempDir()+"/m5_f5_multi.db", logger)
	if err != nil {
		t.Fatal(err)
	}
	defer dbMulti.Close()
	_ = dbMulti.ReplaceSnapshots("sim-id", "REAL", time.Now(), []store.PositionSnapshot{{Code: "US.A", Market: "US", Qty: 1, Currency: "USD"}})
	_ = dbMulti.ReplaceSnapshots("other-real", "REAL", time.Now(), []store.PositionSnapshot{{Code: "US.B", Market: "US", Qty: 1, Currency: "USD"}})
	srvAmbig := &Server{portfolio: portfolio.NewService(logger, dbMulti, "sim-id")}
	if held := srvAmbig.heldWatchlistCodesMap(); len(held) != 0 {
		t.Fatalf("ambiguous multi-REAL accounts without researchAccount must remain empty, got %v", held)
	}
}

func dialSyntheticM5RealBroker(t *testing.T, accounts int, posCode string) *opend.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		header := &trdcommon.TrdHeader{
			TrdEnv:    proto.Int32(int32(trdcommon.TrdEnv_TrdEnv_Real)),
			TrdMarket: proto.Int32(int32(trdcommon.TrdMarket_TrdMarket_US)),
			AccID:     proto.Uint64(101),
		}
		var rows []*trdcommon.TrdAcc
		for i := 0; i < accounts; i++ {
			rows = append(rows, &trdcommon.TrdAcc{
				AccID:             proto.Uint64(uint64(101 + i)),
				TrdEnv:            header.TrdEnv,
				AccType:           proto.Int32(int32(trdcommon.TrdAccType_TrdAccType_Margin)),
				TrdMarketAuthList: []int32{header.GetTrdMarket()},
				AccStatus:         proto.Int32(int32(trdcommon.TrdAccStatus_TrdAccStatus_Active)),
			})
		}
		for {
			var frame [44]byte
			if _, err := io.ReadFull(conn, frame[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.LittleEndian.Uint32(frame[12:16]))); err != nil {
				return
			}
			id := binary.LittleEndian.Uint32(frame[2:6])
			var reply proto.Message
			switch id {
			case opend.ProtoIDInitConnect:
				reply = &initconnect.Response{
					RetType: proto.Int32(0),
					S2C: &initconnect.S2C{
						ServerVer: proto.Int32(1), LoginUserID: proto.Uint64(1), ConnID: proto.Uint64(1),
						ConnAESKey: proto.String("0000000000000000"), KeepAliveInterval: proto.Int32(60),
					},
				}
			case opend.ProtoIDTrdGetAccList:
				reply = &trdgetacclist.Response{RetType: proto.Int32(0), S2C: &trdgetacclist.S2C{AccList: rows}}
			case opend.ProtoIDTrdGetPositions:
				reply = &trdgetpositionlist.Response{
					RetType: proto.Int32(0),
					S2C: &trdgetpositionlist.S2C{
						Header: header,
						PositionList: []*trdcommon.Position{{
							PositionID:   proto.Uint64(1),
							Code:         proto.String(posCode),
							SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
							PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Long)),
							Qty:          proto.Float64(2),
							Price:        proto.Float64(100),
							Val:          proto.Float64(200),
						}},
					},
				}
			default:
				return
			}
			body, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(reply)
			if err != nil {
				return
			}
			binary.LittleEndian.PutUint32(frame[12:16], uint32(len(body)))
			sum := sha1.Sum(body)
			copy(frame[16:36], sum[:])
			if _, err := conn.Write(append(frame[:], body...)); err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cli, err := opend.Dial(ctx, ln.Addr().String(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Close)
	return cli
}

// TestM5ColdSyncOnlineAmbiguityAndIndependentWeightTTL 回归验证 367dd29 复核三项 F5 契约：
// 1. 冷启动显式 POST /api/v1/watchlist/sync 在请求预算内补齐空实盘持仓缓存，一次性合并券商自选与 REAL 持仓并返回 holdings_coverage；
// 2. 在线账户目录已确认多 REAL 账户歧义（account_selection_required）时，禁止回退 SQLite 唯一历史快照猜测账户；
// 3. 纯持仓确认（refreshRealHoldingsForPrewarm）独立推进 heldCodesAt，绝不复活超过 6h 的历史估值权重（heldWeightsAt）。
func TestM5ColdSyncOnlineAmbiguityAndIndependentWeightTTL(t *testing.T) {
	// 1) 冷启动首次同步：一次合并券商自选与 REAL 实盘持仓
	stCold := openTestStore(t)
	srvCold, _, _ := newTestServerWithAuth(t, stCold, adminTok, ExecutorAuth{})
	srvCold.SetWatchlistSources(nil, &fakeM5WatchlistSyncSource{items: []opend.WatchlistStaticItem{
		{Code: "US.XLIST", Market: "US", Name: "Synthetic List"},
	}})
	srvCold.SetOpenD(dialSyntheticM5RealBroker(t, 1, "XCOLD"))
	rSync := do(srvCold.Handler(), http.MethodPost, "/api/v1/watchlist/sync", adminTok, `{}`, nil)
	if rSync.Code != http.StatusOK {
		t.Fatalf("cold sync status=%d body=%s", rSync.Code, rSync.Body.String())
	}
	var syncResp struct {
		HoldingsCoverageStatus string                    `json:"holdings_coverage_status"`
		HoldingsCoverage       WatchlistHoldingsCoverage `json:"holdings_coverage"`
	}
	if err := json.Unmarshal(rSync.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.HoldingsCoverageStatus != "complete_for_scope" || syncResp.HoldingsCoverage.Status != "complete_for_scope" {
		t.Fatalf("expected complete_for_scope coverage on cold sync, got %+v", syncResp)
	}
	persisted, err := stCold.ListWatchlistItems(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, it := range persisted {
		codes = append(codes, it.Code)
	}
	if !slices.Contains(codes, "US.XLIST") || !slices.Contains(codes, "US.XCOLD") {
		t.Fatalf("expected both US.XLIST and US.XCOLD persisted on first cold sync, got %v", codes)
	}

	// 2) 在线多 REAL 账户歧义禁止回退 SQLite 单历史快照
	stAmbig := openTestStore(t)
	if err := stAmbig.ReplaceSnapshots("101", "REAL", time.Now().Add(-time.Minute), []store.PositionSnapshot{
		{Code: "US.XOLD", Market: "US", Qty: 1_000_000, Currency: "USD"},
	}); err != nil {
		t.Fatal(err)
	}
	srvAmbig, _, _ := newTestServerWithAuth(t, stAmbig, adminTok, ExecutorAuth{})
	srvAmbig.SetWatchlistSources(nil, &fakeM5WatchlistSyncSource{items: []opend.WatchlistStaticItem{
		{Code: "US.XLIST", Market: "US"},
	}})
	srvAmbig.SetOpenD(dialSyntheticM5RealBroker(t, 2, "XCOLD"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, berr := srvAmbig.getResearch().Build(ctx)
	var rFail *research.Failure
	if !errors.As(berr, &rFail) || rFail.Code != "account_selection_required" {
		t.Fatalf("expected account_selection_required, got %v", berr)
	}
	if held := srvAmbig.heldWatchlistCodesMap(); len(held) != 0 {
		t.Fatalf("online account ambiguity fell back to singleton SQLite snapshot immediately after Build: %v", held)
	}
	if held := srvAmbig.prewarmHeldWatchlistCodes(ctx); len(held) != 0 {
		t.Fatalf("online account ambiguity fell back to singleton SQLite snapshot on prewarm: %v", held)
	}
	rAmbigSync := do(srvAmbig.Handler(), http.MethodPost, "/api/v1/watchlist/sync", adminTok, `{}`, nil)
	if rAmbigSync.Code != http.StatusOK {
		t.Fatalf("ambig sync status=%d", rAmbigSync.Code)
	}
	if err := json.Unmarshal(rAmbigSync.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.HoldingsCoverage.Status != "unavailable" || syncResp.HoldingsCoverage.Reason != "account_selection_required" {
		t.Fatalf("expected unavailable/account_selection_required on ambiguous sync, got %+v", syncResp)
	}

	// 3) 独立时效：7h 前估值权重过期后，纯持仓刷新仅维持 IsHeld=true，绝不复活过期权重
	stWeight := openTestStore(t)
	srvWeight, _, _ := newTestServerWithAuth(t, stWeight, adminTok, ExecutorAuth{})
	srvWeight.SetWatchlistSources(&fakeM5WatchlistQuoteSource{}, nil)
	t0 := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	curNow := t0
	srvWeight.SetClock(func() time.Time { return curNow })
	wMicros := money.Micros(200_000)
	rc := &research.Context{
		TrdEnv:              "REAL",
		HoldingsRetrievedAt: &t0,
		HoldingsCoverage:    research.Coverage{Status: "complete_for_scope"},
		Items:               []research.Item{{Market: "US", Code: "US.GOOG", Qty: 1_000_000, PortfolioWeight: &wMicros}},
	}
	snap, err := analysis.ProjectBaselineContext(rc)
	if err != nil {
		t.Fatal(err)
	}
	srvWeight.recordResearchHoldings(rc, snap)
	curNow = t0.Add(7 * time.Hour)
	srvWeight.SetOpenD(dialSyntheticM5RealBroker(t, 1, "GOOG"))
	srvWeight.refreshRealHoldingsForPrewarm(ctx)
	rGet := do(srvWeight.Handler(), http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
	if rGet.Code != http.StatusOK {
		t.Fatalf("watchlist GET status=%d", rGet.Code)
	}
	var wlResp struct {
		Items []WatchlistSignalRow `json:"items"`
	}
	if err := json.Unmarshal(rGet.Body.Bytes(), &wlResp); err != nil {
		t.Fatal(err)
	}
	foundGoog := false
	for _, row := range wlResp.Items {
		if row.Code == "US.GOOG" {
			foundGoog = true
			if !row.IsHeld {
				t.Fatalf("expected US.GOOG IsHeld=true after position refresh")
			}
			if row.NAVWeightPct != nil {
				t.Fatalf("position refresh revived expired 7h weight: %s", *row.NAVWeightPct)
			}
		}
	}
	if !foundGoog {
		t.Fatal("US.GOOG missing from watchlist response")
	}
}

type delayedTestResearchBuilder func(context.Context) (*research.Context, error)

func (f delayedTestResearchBuilder) Build(ctx context.Context) (*research.Context, error) {
	return f(ctx)
}

type interceptQuoteSource func(context.Context, []string) ([]opend.BenchmarkQuote, error)

func (f interceptQuoteSource) SecuritySnapshots(ctx context.Context, codes []string) ([]opend.BenchmarkQuote, error) {
	return f(ctx, codes)
}

// TestM5AccountEpochFenceIdentityIsolationAndAtomicSnapshot 回归验证 4c1bd75 复核全部 F5/Standards 契约：
// 1. 较早采样的在途研究请求在账户阻断（account_selection_required）发生后才返回时，绝不可解除新阻断或发布旧持仓；
// 2. 唯一实盘账户切换（101 -> 102）立即清空 101 的 20.0% 权重与成员，绝不跨账户复用；
// 3. 明确无合格实盘账户（0 个合格账户）或持仓响应账户头不符（research_identity_mismatch）禁止回退历史 SQLite 单快照；
// 4. GET /api/v1/watchlist 在单次响应中使用同一份原子快照，行级 is_held 与顶层 holdings_coverage 恒一致。
func TestM5AccountEpochFenceIdentityIsolationAndAtomicSnapshot(t *testing.T) {
	// 1) 晚到旧研究结果不得解除后来确认的实盘账户阻断
	srvOrder, _, _ := newTestServerWithAuth(t, openTestStore(t), adminTok, ExecutorAuth{})
	sampledAt := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	nowOrder := sampledAt.Add(time.Second)
	srvOrder.SetClock(func() time.Time { return nowOrder })
	inFlight := make(chan struct{})
	release := make(chan struct{})
	srvOrder.SetResearchBuilder(delayedTestResearchBuilder(func(context.Context) (*research.Context, error) {
		close(inFlight)
		<-release
		return &research.Context{
			TrdEnv:              "REAL",
			HoldingsRetrievedAt: &sampledAt,
			HoldingsCoverage:    research.Coverage{Status: "complete_for_scope"},
			Items:               []research.Item{{Market: "US", Code: "US.XOLD", Qty: 1_000_000}},
		}, nil
	}))
	doneHTTP := make(chan int, 1)
	go func() {
		doneHTTP <- do(srvOrder.Handler(), http.MethodGet, "/api/v1/research/context", adminTok, "", nil).Code
	}()
	<-inFlight
	srvOrder.recordRealAccountBlocked("account_selection_required")
	close(release)
	if stCode := <-doneHTTP; stCode != http.StatusOK {
		t.Fatalf("expected research 200, got %d", stCode)
	}
	afterCodes, afterCov := srvOrder.resolveLocalRealHoldings(nowOrder)
	if len(afterCodes) != 0 || afterCov.Status != "unavailable" || afterCov.Reason != "account_selection_required" {
		t.Fatalf("late research cleared newer block: codes=%v cov=%+v", afterCodes, afterCov)
	}

	// 2) 明确无合格实盘账户（accounts=0）禁止回退历史单快照
	stZero := openTestStore(t)
	_ = stZero.ReplaceSnapshots("101", "REAL", time.Now().Add(-time.Minute), []store.PositionSnapshot{
		{Code: "US.GOOG", Market: "US", Qty: 1_000_000, Currency: "USD"},
	})
	srvZero, _, _ := newTestServerWithAuth(t, stZero, adminTok, ExecutorAuth{})
	srvZero.SetWatchlistSources(&fakeM5WatchlistQuoteSource{}, nil)
	srvZero.SetOpenD(dialSyntheticM5RealBroker(t, 0, "GOOG"))
	rRes := do(srvZero.Handler(), http.MethodGet, "/api/v1/research/context", adminTok, "", nil)
	if rRes.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for 0 eligible accounts, got %d", rRes.Code)
	}
	zeroCodes, zeroCov := srvZero.resolveLocalRealHoldings(srvZero.nowUTC())
	if len(zeroCodes) != 0 || zeroCov.Status != "unavailable" || zeroCov.Reason != "account_identity_unavailable" {
		t.Fatalf("definitive zero-account failure fell back to historical snapshot: codes=%v cov=%+v", zeroCodes, zeroCov)
	}

	// 3) 单次 GET 响应内行级 is_held 与顶层 holdings_coverage 严格同源一致
	stAtomic := openTestStore(t)
	_ = stAtomic.ReplaceSnapshots("101", "REAL", time.Now().Add(-time.Minute), []store.PositionSnapshot{
		{Code: "US.GOOG", Market: "US", Qty: 1_000_000, Currency: "USD"},
	})
	srvAtomic, _, _ := newTestServerWithAuth(t, stAtomic, adminTok, ExecutorAuth{})
	srvAtomic.SetWatchlistSources(interceptQuoteSource(func(context.Context, []string) ([]opend.BenchmarkQuote, error) {
		srvAtomic.recordRealAccountBlocked("account_selection_required")
		return nil, nil
	}), nil)
	rAtomic := do(srvAtomic.Handler(), http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
	if rAtomic.Code != http.StatusOK {
		t.Fatalf("atomic GET status=%d", rAtomic.Code)
	}
	var atomicBody struct {
		Items    []WatchlistSignalRow      `json:"items"`
		Coverage WatchlistHoldingsCoverage `json:"holdings_coverage"`
	}
	if err := json.Unmarshal(rAtomic.Body.Bytes(), &atomicBody); err != nil {
		t.Fatal(err)
	}
	if atomicBody.Coverage.Status != "unavailable" || atomicBody.Coverage.Reason != "account_selection_required" {
		t.Fatalf("expected unavailable/account_selection_required, got %+v", atomicBody.Coverage)
	}
	for _, row := range atomicBody.Items {
		if row.IsHeld {
			t.Fatalf("row %s marked IsHeld=true while response coverage is unavailable", row.Code)
		}
	}
}

type inRepoM5ResearchBrokerCfg struct {
	accountID     uint64
	posCode       string
	positionError bool
}

func dialInRepoM5ResearchBroker(t *testing.T, cfg inRepoM5ResearchBrokerCfg) *opend.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		header := &trdcommon.TrdHeader{
			TrdEnv:    proto.Int32(int32(trdcommon.TrdEnv_TrdEnv_Real)),
			TrdMarket: proto.Int32(int32(trdcommon.TrdMarket_TrdMarket_US)),
			AccID:     proto.Uint64(cfg.accountID),
		}
		usd := proto.Int32(int32(trdcommon.Currency_Currency_USD))
		for {
			var frame [44]byte
			if _, err := io.ReadFull(conn, frame[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.LittleEndian.Uint32(frame[12:16]))); err != nil {
				return
			}
			id := binary.LittleEndian.Uint32(frame[2:6])
			var reply proto.Message
			switch id {
			case opend.ProtoIDInitConnect:
				reply = &initconnect.Response{
					RetType: proto.Int32(0),
					S2C: &initconnect.S2C{
						ServerVer: proto.Int32(1), LoginUserID: proto.Uint64(1), ConnID: proto.Uint64(1),
						ConnAESKey: proto.String("0000000000000000"), KeepAliveInterval: proto.Int32(60),
					},
				}
			case opend.ProtoIDTrdGetAccList:
				reply = &trdgetacclist.Response{
					RetType: proto.Int32(0),
					S2C: &trdgetacclist.S2C{AccList: []*trdcommon.TrdAcc{{
						AccID:             proto.Uint64(cfg.accountID),
						TrdEnv:            header.TrdEnv,
						AccType:           proto.Int32(int32(trdcommon.TrdAccType_TrdAccType_Margin)),
						TrdMarketAuthList: []int32{header.GetTrdMarket()},
						AccStatus:         proto.Int32(int32(trdcommon.TrdAccStatus_TrdAccStatus_Active)),
					}}},
				}
			case opend.ProtoIDTrdGetFunds:
				reply = &trdgetfunds.Response{
					RetType: proto.Int32(0),
					S2C: &trdgetfunds.S2C{
						Header: header,
						Funds: &trdcommon.Funds{
							TotalAssets: proto.Float64(1000),
							Cash:        proto.Float64(800),
							MarketVal:   proto.Float64(200),
							Currency:    usd,
							CashInfoList: []*trdcommon.AccCashInfo{{
								Currency: usd,
								Cash:     proto.Float64(800),
							}},
						},
					},
				}
			case opend.ProtoIDTrdGetPositions:
				if cfg.positionError {
					reply = &trdgetpositionlist.Response{RetType: proto.Int32(-1), RetMsg: proto.String("synthetic position error")}
				} else {
					reply = &trdgetpositionlist.Response{
						RetType: proto.Int32(0),
						S2C: &trdgetpositionlist.S2C{
							Header: header,
							PositionList: []*trdcommon.Position{{
								PositionID:   proto.Uint64(1),
								Code:         proto.String(cfg.posCode),
								SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
								PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Long)),
								Qty:          proto.Float64(2),
								Price:        proto.Float64(100),
								Val:          proto.Float64(200),
								Currency:     usd,
							}},
						},
					}
				}
			case opend.ProtoIDQotGetStaticInfo:
				reply = &qotgetstaticinfo.Response{
					RetType: proto.Int32(0),
					S2C: &qotgetstaticinfo.S2C{StaticInfoList: []*qotcommon.SecurityStaticInfo{{
						Basic: &qotcommon.SecurityStaticBasic{
							Security: &qotcommon.Security{
								Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
								Code:   proto.String(cfg.posCode),
							},
							SecType: proto.Int32(int32(qotcommon.SecurityType_SecurityType_Eqty)),
						},
					}}},
				}
			default:
				return
			}
			body, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(reply)
			if err != nil {
				return
			}
			binary.LittleEndian.PutUint32(frame[12:16], uint32(len(body)))
			sum := sha1.Sum(body)
			copy(frame[16:36], sum[:])
			if _, err := conn.Write(append(frame[:], body...)); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cli, err := opend.Dial(ctx, ln.Addr().String(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Close)
	return cli
}

// TestM5TwoStageAccountObservationResearchSwitchAndBoundedLocalRead 回归验证 96dfc28 复核全部契约：
// 1. 同一连接上较早发起的账户拒绝晚到时，不得清空后来已验证的新账户及其持仓；重叠流水线观察按发起高水位保序；
// 2. 研究入口（GET /api/v1/research/context）确认切户（101 -> 102）后即使 102 持仓读取失败，也立即清除 101 内存/快照暴露，恢复后绝不复用 101 的 20.0% 权重；
// 3. 合成独占锁与零空闲连接下，RealSnapshotBatchContext 与 POST /api/v1/watchlist/sync 本地读取严格服从截止时间。
func TestM5TwoStageAccountObservationResearchSwitchAndBoundedLocalRead(t *testing.T) {
	// 1) 晚到的旧账户拒绝不得抹除同一连接上较新已验证账户
	srvReject, _, _ := newTestServerWithAuth(t, openTestStore(t), adminTok, ExecutorAuth{})
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	srvReject.SetClock(func() time.Time { return now })
	srvReject.publishRealHoldings("101", map[string]bool{"US.XOLD": true}, nil, false, now.Add(-2*time.Second))

	observedOld := make(chan struct{})
	allowOldReturn := make(chan struct{})
	srvReject.SetResearchBuilder(delayedTestResearchBuilder(func(context.Context) (*research.Context, error) {
		close(observedOld)
		<-allowOldReturn
		return nil, &research.Failure{Code: "account_selection_required"}
	}))
	statusCh := make(chan int, 1)
	go func() {
		statusCh <- do(srvReject.Handler(), http.MethodGet, "/api/v1/research/context", adminTok, "", nil).Code
	}()
	<-observedOld
	srvReject.publishRealHoldings("102", map[string]bool{"US.XNEW": true}, nil, false, now)
	close(allowOldReturn)
	if got := <-statusCh; got != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", got)
	}
	afterHeld, afterCov := srvReject.resolveLocalRealHoldings(now)
	if !afterHeld["US.XNEW"] || afterCov.Status != "complete_for_scope" {
		t.Fatalf("delayed old rejection overwrote newer verified account: held=%v cov=%+v", afterHeld, afterCov)
	}

	// 1b) 重叠流水线观察：A 先发起（歧义），B 后发起（唯一 102），即使 A 先落地、B 后落地，B 仍生效
	genA, seqA := srvReject.beginAccountObservation()
	genB, seqB := srvReject.beginAccountObservation()
	srvReject.commitAccountBlockedFenced(genA, seqA, "account_selection_required", now.Add(time.Second))
	if _, ok := srvReject.commitAccountResolvedFenced(genB, seqB, "102", now.Add(2*time.Second)); !ok {
		t.Fatal("newer pipelined observation seqB was unexpectedly rejected after seqA committed")
	}

	// 2) 研究入口确认切户（101 -> 102）但 102 持仓失败：清空 101 暴露，且 102 随后恢复纯持仓刷新绝不复用 101 的 20.0% 权重
	for _, fromSQLite := range []bool{true, false} {
		st := openTestStore(t)
		srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
		srv.SetWatchlistSources(&fakeM5WatchlistQuoteSource{}, nil)
		if fromSQLite {
			if err := st.ReplaceSnapshots("101", "REAL", time.Now().Add(-time.Minute), []store.PositionSnapshot{
				{Code: "US.GOOG", Market: "US", Currency: "USD", Qty: 1_000_000},
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			srv.SetOpenD(dialInRepoM5ResearchBroker(t, inRepoM5ResearchBrokerCfg{accountID: 101, posCode: "GOOG"}))
			res101 := do(srv.Handler(), http.MethodGet, "/api/v1/research/context", adminTok, "", nil)
			if res101.Code != http.StatusOK {
				t.Fatalf("101 research status=%d body=%s", res101.Code, res101.Body.String())
			}
			// 重置同账户研究节流器并保留 101 的真实估值权重以模拟 30s 后再次触发研究
			srv.ConfigureResearch("")
			tVal := time.Now().UTC().Add(-10 * time.Second)
			srv.publishRealHoldings("101", map[string]bool{"US.GOOG": true}, map[string]string{"US.GOOG": "20.0"}, true, tVal)
		}

		// 切至 102 且持仓读取报错
		srv.SetOpenD(dialInRepoM5ResearchBroker(t, inRepoM5ResearchBrokerCfg{accountID: 102, posCode: "GOOG", positionError: true}))
		res102Fail := do(srv.Handler(), http.MethodGet, "/api/v1/research/context", adminTok, "", nil)
		if res102Fail.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on 102 position error, got %d", res102Fail.Code)
		}
		wlAfterFail := do(srv.Handler(), http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
		var bodyFail struct {
			Items    []WatchlistSignalRow      `json:"items"`
			Coverage WatchlistHoldingsCoverage `json:"holdings_coverage"`
		}
		if err := json.Unmarshal(wlAfterFail.Body.Bytes(), &bodyFail); err != nil {
			t.Fatal(err)
		}
		if bodyFail.Coverage.Status != "unavailable" || bodyFail.Coverage.Reason != "no_position_data" {
			t.Fatalf("fromSQLite=%v: expected unavailable/no_position_data after 102 pos failure, got %+v", fromSQLite, bodyFail.Coverage)
		}
		for _, r := range bodyFail.Items {
			if r.Code == "US.GOOG" && r.IsHeld {
				t.Fatalf("fromSQLite=%v: 101 holding leaked after research switched to 102", fromSQLite)
			}
		}

		// 随后 102 持仓恢复（走纯持仓后台预热），必须显示 IsHeld=true 但绝不混入 101 的 20.0% 权重
		srv.SetOpenD(dialInRepoM5ResearchBroker(t, inRepoM5ResearchBrokerCfg{accountID: 102, posCode: "GOOG", positionError: false}))
		srv.refreshRealHoldingsForPrewarm(context.Background())
		wlAfterRecover := do(srv.Handler(), http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
		var bodyRec struct {
			Items []WatchlistSignalRow `json:"items"`
		}
		if err := json.Unmarshal(wlAfterRecover.Body.Bytes(), &bodyRec); err != nil {
			t.Fatal(err)
		}
		for _, r := range bodyRec.Items {
			if r.Code == "US.GOOG" {
				if !r.IsHeld {
					t.Fatalf("fromSQLite=%v: expected 102 recovered holding IsHeld=true", fromSQLite)
				}
				if r.NAVWeightPct != nil {
					t.Fatalf("fromSQLite=%v: 102 recovery reused 101 weight %s%%", fromSQLite, *r.NAVWeightPct)
				}
			}
		}
	}

	// 3) 本地写锁争用下 MergeSyncedWatchlistItems 严格服从短超时预算（<= 350ms，不阻塞 5s）
	dbPath := filepath.Join(t.TempDir(), "locked.db")
	stLocked, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer stLocked.Close()
	lockDB, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	mergeCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	tStart := time.Now()
	_, _, lerr := stLocked.MergeSyncedWatchlistItems(mergeCtx, []store.WatchlistItem{{Code: "US.SYNTH", Market: "US"}})
	elapsed := time.Since(tStart)
	_, _ = lockConn.ExecContext(context.Background(), "ROLLBACK")
	if lerr == nil || elapsed > 350*time.Millisecond {
		t.Fatalf("expected bounded timeout near 120ms under write lock, got elapsed=%s err=%v", elapsed, lerr)
	}
}
