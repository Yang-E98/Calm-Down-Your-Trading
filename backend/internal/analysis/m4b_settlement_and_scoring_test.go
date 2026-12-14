package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

type fakeSettlementSource struct {
	barsByCode          map[string][]SettlementBar
	rehabByCode         map[string][]opend.RehabRow
	delistedByCode      map[string]bool
	confirmedHaltByCode map[string]bool
	barsErrByCode       map[string]error
	rehabErrByCode      map[string]error
}

func (f *fakeSettlementSource) RawRegularDailyCloses(_ context.Context, code, beginDate, endDate string) ([]SettlementBar, bool, error) {
	if f.delistedByCode[code] {
		return nil, true, nil
	}
	if err := f.barsErrByCode[code]; err != nil {
		return nil, false, err
	}
	var out []SettlementBar
	for _, b := range f.barsByCode[code] {
		if (beginDate == "" || b.Date >= beginDate) && (endDate == "" || b.Date <= endDate) {
			out = append(out, b)
		}
	}
	return out, false, nil
}

func (f *fakeSettlementSource) ConfirmedContinuousHaltPastGrace(_ context.Context, code, _, _ string) (bool, error) {
	return f.confirmedHaltByCode[code], nil
}

func (f *fakeSettlementSource) CorporateActions(_ context.Context, code string) ([]opend.RehabRow, error) {
	if err := f.rehabErrByCode[code]; err != nil {
		return nil, err
	}
	return f.rehabByCode[code], nil
}

func newM4BTestService(t *testing.T) (*Service, *store.Store, Executor) {
	t.Helper()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(dir, "m4b.db"), log)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	files, err := NewFiles(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatalf("new files: %v", err)
	}
	svc := NewService(log, st, files)
	exec := NewExecutor("sm-exec", "exec-secret-token")
	return svc, st, exec
}

func ptrStr(s string) *string { return &s }

// TestM4BD3IdempotencyHalfDaysSplitsPostExpiryDividendAndGraceVoided 完整覆盖 BRIEF-M4 v3 §7 D3 / R-D1 / R-D2 全部 6 类对抗性测试及 S1 门禁：
//   - (a) Complete 重复重放幂等（Thesis / Forecast / Lesson 不产生重复行）；
//   - (b) SettleDueForecasts 进程重启重复扫描幂等（单条 Evaluation 唯一键 CAS）；
//   - (c) 跨感恩节次日半日市（2026-11-27 13:00 ET）与平安夜半日市（2026-12-24 13:00 ET）结算，且严禁盘后价（after_market）替代常规盘收盘价；
//   - (d) 途中 Thesis 标记 invalidated + 新建恢复 Thesis，已开出 open Forecast 绝不丢失、照常结算进入全量分母；
//   - (e) 窗口内 (T_0, T_H] 发生 2:1 拆股：entry_raw_close 保持不可变 100，派生 50->50 = 0%；
//   - (f) 到期后 d_j > T_H 发生 $10 特别现金分红：T_H 当日准时结算与延迟至 T_{H+3} 结算得出 100% 相同的收益、胜负与 Brier；
//   - 附加：S1 缺失 RV20 强制弃权门禁、10 交易日宽限窗与受限三类 voided 枚举校验。
func TestM4BD3IdempotencyHalfDaysSplitsPostExpiryDividendAndGraceVoided(t *testing.T) {
	ctx := context.Background()
	svc, st, exec := newM4BTestService(t)

	// 1. 验证感恩节次日 2026-11-27 与平安夜 2026-12-24 均为 NYSE 半日市（13:00 ET 收盘）
	if !IsNYSEHalfDay("2026-11-27") || !IsNYSEHalfDay("2026-12-24") {
		t.Fatal("expected 2026-11-27 and 2026-12-24 to be NYSE half-days")
	}
	// 验证 2026-11-27 往后推进 5 个交易日准确落在 2026-12-04，推进 21 个交易日跨过圣诞节（2026-12-25 休市）落在 2026-12-29
	due5, err := AdvanceNYSETradingDays("2026-11-27", 5)
	if err != nil || due5 != "2026-12-04" {
		t.Fatalf("AdvanceNYSETradingDays(2026-11-27, 5) = %q, %v; want 2026-12-04", due5, err)
	}
	dueFromDec17, err := AdvanceNYSETradingDays("2026-12-17", 5)
	if err != nil || dueFromDec17 != "2026-12-24" {
		t.Fatalf("AdvanceNYSETradingDays(2026-12-17, 5) = %q, %v; want half-day 2026-12-24", dueFromDec17, err)
	}

	// 2. 在 2026-12-18 盘前创建 v2 daily_baseline（起点 T_0 = 2026-12-17，5D 到期日 T_H = 2026-12-24 半日市！）
	//    组合含 3 只持仓：
	//      - US.SPLIT：有 RV20，窗口内发生 2:1 拆股；
	//      - US.DIV：有 RV20，到期后 2026-12-28 发生 $10 特别分红；
	//      - US.NORV：缺失 RV20（触发 S1 门禁）。
	tCreate := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) // 07:00 ET pre-market
	svc.SetClock(func() time.Time { return tCreate })

	snap := BaselineSnapshot{
		Status: "complete",
		TrdEnv: "REAL",
		Items: []BaselineItem{
			{Market: "US", Code: "US.SPLIT", Side: "LONG"},
			{Market: "US", Code: "US.DIV", Side: "LONG"},
			{Market: "US", Code: "US.NORV", Side: "LONG"},
		},
	}
	mkt := &market.Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           tCreate,
		HoldingsQuant: &market.HoldingsQuantSection{
			Status: market.StatusOK,
			SPY: &market.HoldingQuantItem{
				Code:               "US.SPY",
				PriceHistoryStatus: market.StatusOK,
				LatestBarDate:      "2026-12-17",
				LatestClose:        ptrStr("500.00"),
				LatestRawClose:     ptrStr("500.00"),
				RV20Pct:            ptrStr("12.50"),
			},
			Items: []market.HoldingQuantItem{
				{
					Code:               "US.SPLIT",
					PriceHistoryStatus: market.StatusOK,
					LatestBarDate:      "2026-12-17",
					LatestClose:        ptrStr("100.00"),
					LatestRawClose:     ptrStr("100.00"),
					RV20Pct:            ptrStr("28.00"),
				},
				{
					Code:               "US.DIV",
					PriceHistoryStatus: market.StatusOK,
					LatestBarDate:      "2026-12-17",
					LatestClose:        ptrStr("100.00"),
					LatestRawClose:     ptrStr("100.00"),
					RV20Pct:            ptrStr("22.00"),
				},
				{
					Code:               "US.NORV",
					PriceHistoryStatus: market.StatusUnavailable,
					LatestBarDate:      "",
					RV20Pct:            nil, // 缺失 RV20！
				},
			},
		},
		Fundamentals: &market.FundamentalsSection{
			Status: market.StatusOK,
			Items: []market.FundamentalItem{
				{
					Code:           "US.SPLIT",
					Status:         market.StatusOK,
					SyncState:      "synced",
					RevenueLatestQ: ptrStr("25000000000"),
					TTMFCF:         ptrStr("8000000000"),
				},
				{
					Code:           "US.DIV",
					Status:         market.StatusOK,
					SyncState:      "synced",
					RevenueLatestQ: ptrStr("12000000000"),
					TTMFCF:         ptrStr("4500000000"),
				},
				{
					Code:   "US.NORV",
					Status: market.StatusUnavailable,
				},
			},
		},
	}

	job, err := svc.CreateDailyBaselineWithSchema(ctx, "2026-12-18", 30*time.Minute, snap, mkt, SchemaVersionV2)
	if err != nil {
		t.Fatalf("CreateDailyBaselineWithSchema v2: %v", err)
	}
	claimed, err := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{
		MaxSchemaVersion: SchemaVersionV2,
		SupportedKinds:   []string{KindDailyBaseline},
	})
	if err != nil || claimed == nil {
		t.Fatalf("ClaimWithCaps v2: %v", err)
	}

	fullQuantHorizons := func(p string, withInterval bool) []HorizonForecastV2 {
		out := make([]HorizonForecastV2, 0, 3)
		for _, h := range []int{5, 21, 63} {
			fc := HorizonForecastV2{
				HorizonTradingDays: h,
				ForecastStatus:     ForecastInputQuantified,
				ProbOutperformSPY:  ptrStr(p),
				ProbBasis:          ProbBasisSubjectiveAdjust,
			}
			if withInterval {
				fc.P10ExcessPct = ptrStr("-5.0")
				fc.P50ExcessPct = ptrStr("-0.5")
				fc.P90ExcessPct = ptrStr("4.0")
				fc.IntervalAnchor = IntervalAnchorRV20Parametric
			}
			out = append(out, fc)
		}
		return out
	}
	fullAbstainHorizons := func(reason string) []HorizonForecastV2 {
		out := make([]HorizonForecastV2, 0, 3)
		for _, h := range []int{5, 21, 63} {
			out = append(out, HorizonForecastV2{
				HorizonTradingDays: h,
				ForecastStatus:     ForecastInputAbstained,
				ProbBasis:          ProbBasisInsufficient,
				AbstainReason:      reason,
			})
		}
		return out
	}

	// 2a. 验证 S1 服务端硬门禁：完整覆盖三只持仓与三期限，但对缺失 RV20 的 US.NORV 强填 quantified 概率，Complete 必须直接拒绝！
	illegalS1 := ReportV2{
		Summary:      "盘前结论",
		Detail:       "正文",
		Stance:       "neutral",
		Sources:      []Source{{Name: "sec_xbrl"}},
		Invalidation: "SPY < 480",
		HoldingViews: []HoldingViewV2{
			{
				Code:                  "US.SPLIT",
				ThesisSummary:         "算力扩张",
				BearPremortem:         "资本开支放缓",
				InvalidationCondition: "指引下调",
				ThesisAction:          "maintain",
				Forecasts:             fullQuantHorizons("0.40", true),
			},
			{
				Code:                  "US.DIV",
				ThesisSummary:         "现金流回报",
				BearPremortem:         "消费疲软",
				InvalidationCondition: "FCF 转负",
				ThesisAction:          "maintain",
				Forecasts:             fullQuantHorizons("0.70", false),
			},
			{
				Code:                  "US.NORV",
				ThesisSummary:         "次新股逻辑",
				BearPremortem:         "流动性枯竭",
				InvalidationCondition: "跌破发行价",
				ThesisAction:          "maintain",
				Forecasts:             fullQuantHorizons("0.55", false),
			},
		},
	}
	if _, err := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: job.ID, LeaseToken: claimed.LeaseToken, Version: claimed.Version,
		SchemaVersion: SchemaVersionV2, ReportV2: &illegalS1, Report: illegalS1.ToV1(),
	}); err == nil || !strings.Contains(err.Error(), "S1") {
		t.Fatalf("expected S1 abstention gate rejection for missing RV20, got %v", err)
	}

	// 2b. 提交合法的 ReportV2（覆盖全部 3 只持仓 × 5/21/63 三期限 = 9 条预测；US.NORV 诚实弃权 abstained_insufficient_data）
	validRep := ReportV2{
		Summary:      "盘前结论",
		Detail:       "正文",
		Stance:       "bullish",
		Sources:      []Source{{Name: "sec_xbrl", AsOf: "2026-12-17"}},
		Invalidation: "SPY < 480",
		HoldingViews: []HoldingViewV2{
			{
				Code:                  "US.SPLIT",
				ThesisSummary:         "算力需求扩张",
				BullCase:              "毛利率维持高位",
				BearPremortem:         "客户资本开支骤降导致未来一季跑输 15%",
				InvalidationCondition: "下调季度指引",
				ThesisAction:          "maintain",
				Forecasts:             fullQuantHorizons("0.40", true),
			},
			{
				Code:                  "US.DIV",
				ThesisSummary:         "高自由现金流回报",
				BullCase:              "特别派息支撑",
				BearPremortem:         "消费疲软拖累同店销售",
				InvalidationCondition: "FCF 转负",
				ThesisAction:          "maintain",
				Forecasts:             fullQuantHorizons("0.70", false),
			},
			{
				Code:                  "US.NORV",
				ThesisSummary:         "观察仓",
				BearPremortem:         "次新股解禁抛压",
				InvalidationCondition: "解禁日放量破位",
				ThesisAction:          "maintain",
				Forecasts:             fullAbstainHorizons("历史日线不足 20 根，缺失 RV20 锚点"),
			},
		},
	}

	reqComplete := CompleteRequest{
		TaskID: job.ID, LeaseToken: claimed.LeaseToken, Version: claimed.Version,
		SchemaVersion: SchemaVersionV2, ReportV2: &validRep, Report: validRep.ToV1(),
	}
	if _, err := svc.Complete(ctx, exec, reqComplete); err != nil {
		t.Fatalf("Complete v2 first call: %v", err)
	}
	// (a) 重复 Complete 重放幂等：不报错、不重复插入 Thesis 或 Forecast
	if _, err := svc.Complete(ctx, exec, reqComplete); err != nil {
		t.Fatalf("Complete v2 idempotent replay: %v", err)
	}
	allTheses, err := st.ListResearchTheses(ctx, "", 50)
	if err != nil || len(allTheses) != 3 {
		t.Fatalf("expected exactly 3 theses after duplicate Complete replay, got %d (err=%v)", len(allTheses), err)
	}
	allForecasts, err := st.ListResearchForecastsWithEval(ctx, "", "", 50)
	if err != nil || len(allForecasts) != 9 {
		t.Fatalf("expected exactly 9 forecasts (3 holdings x 3 horizons) after duplicate Complete replay, got %d (err=%v)", len(allForecasts), err)
	}

	// (d) 途中标记 US.SPLIT 的 Thesis 失效并新建恢复观察 Thesis：原 open 预测绝不可被删除或撤回！
	var splitThesisID string
	for _, th := range allTheses {
		if th.Code == "US.SPLIT" {
			splitThesisID = th.ID
		}
	}
	if _, err := st.InvalidateResearchThesis(ctx, splitThesisID, "盘中公告短期订单推迟"); err != nil {
		t.Fatalf("InvalidateResearchThesis: %v", err)
	}
	if _, err := st.CreateRecoveryThesis(ctx, store.ResearchThesis{
		Market:                "US",
		Code:                  "US.SPLIT",
		ThesisSummary:         "重评推迟后的新平衡点",
		BearPremortem:         "订单彻底取消",
		InvalidationCondition: "次季营收负增长",
	}); err != nil {
		t.Fatalf("CreateRecoveryThesis: %v", err)
	}
	openBeforeSettle, _ := st.ListResearchForecastsWithEval(ctx, store.ForecastStatusOpen, "", 50)
	if len(openBeforeSettle) != 6 {
		t.Fatalf("invalidating thesis + creating recovery thesis must NOT touch open forecasts; got %d open, want 6", len(openBeforeSettle))
	}

	// (c) 2026-12-24 平安夜半日市：
	//   - 在 12:30 ET（半日市 13:00 ET 收盘前）：SettleDueForecasts 绝不提前结算！
	tBeforeHalfDayClose := time.Date(2026, 12, 24, 17, 30, 0, 0, time.UTC) // 12:30 EST
	svc.SetClock(func() time.Time { return tBeforeHalfDayClose })

	srcOnTime := &fakeSettlementSource{
		barsByCode: map[string][]SettlementBar{
			"US.SPY": {
				{Date: "2026-12-17", Close: "500.00", Session: "regular"},
				{Date: "2026-12-24", Close: "510.00", Session: "regular"}, // SPY +2.0%
			},
			"US.SPLIT": {
				{Date: "2026-12-17", Close: "100.00", Session: "regular"},
				// 2026-12-21 发生 2:1 拆股（A=0.5, B=0），12-24 原始收盘 50.00 -> 拆股复权后 50->50 = 0.0%（跑输 SPY +2.0%，Outcome=0）
				{Date: "2026-12-24", Close: "50.00", Session: "regular"},
			},
			"US.DIV": {
				{Date: "2026-12-17", Close: "100.00", Session: "regular"},
				{Date: "2026-12-24", Close: "110.00", Session: "after_market"}, // 仅给盘后成交价 -> 必须被拒绝！
			},
		},
		rehabByCode: map[string][]opend.RehabRow{
			"US.SPLIT": {
				{Date: "2026-12-21", CompanyActFlag: 1, FwdFactorA: 0.5, FwdFactorB: 0.0},
			},
		},
	}

	sumEarly, err := svc.SettleDueForecasts(ctx, srcOnTime)
	if err != nil || sumEarly.SettledCount != 0 {
		t.Fatalf("must not settle before 13:00 ET half-day close; got settled=%d err=%v", sumEarly.SettledCount, err)
	}

	// 推进时钟至 2026-12-24 13:05 ET（半日市常规盘已收盘）：
	//   - US.SPLIT 正常结算（entry_raw_close 保持 100.00，derived_adj_start=50.000000，return=0.000000%，跑输 SPY -> Outcome=0）；
	//   - US.DIV 因只有 after_market 盘后价被严词拒绝，进入宽限窗 pending_settlement_data！
	tAfterHalfDayClose := time.Date(2026, 12, 24, 18, 5, 0, 0, time.UTC) // 13:05 EST
	svc.SetClock(func() time.Time { return tAfterHalfDayClose })

	sumHalfDay, err := svc.SettleDueForecasts(ctx, srcOnTime)
	if err != nil || sumHalfDay.SettledCount != 1 || sumHalfDay.PendingGraceCount != 1 {
		t.Fatalf("at 13:05 ET half-day: got %+v, err=%v; want settled=1, pending_grace=1 (after_market rejected)", sumHalfDay, err)
	}

	// 核验 (e)：US.SPLIT 的不可变 entry_raw_close 仍为 100.00，结算行 derived_adj_start_close=50.000000，stock_return_pct=0.000000
	splitRows, err := st.ListResearchForecastsWithEval(ctx, store.ForecastStatusSettled, "US.SPLIT", 10)
	if err != nil || len(splitRows) != 1 || splitRows[0].Evaluation == nil {
		t.Fatalf("expected settled US.SPLIT row, got %v (err=%v)", splitRows, err)
	}
	if splitRows[0].Forecast.EntryRawClose != "100.00" {
		t.Fatalf("entry_raw_close mutated! got %q, want 100.00", splitRows[0].Forecast.EntryRawClose)
	}
	evSplit := splitRows[0].Evaluation
	if evSplit.DerivedAdjStartClose != "50.000000" || evSplit.StockReturnPct != "0.000000" || evSplit.Outcome != 0 {
		t.Fatalf("unexpected US.SPLIT evaluation after 2:1 split: %+v", evSplit)
	}

	// (f) R-D1 终极无漂移证明：
	//   1) 直接计算 US.DIV 在 2026-12-24 当日准时结算（常规盘收盘 110.00，尚无 12-28 的 $10 特别分红）的精确结果；
	//   2) 将时钟推迟至 2026-12-30（12-28 已发生 $10 特别现金分红：FwdFactorA=1.0, FwdFactorB=-10.0），执行迟到结算；
	//   3) 对比两者：因 DeriveCutoffAdjustedReturn 严格过滤 d_j ∈ (T_0, T_H]，迟到结算绝不把 d_j=2026-12-28 的分红混入，两者结果必须逐字节一致！
	onTimeCalc, err := DeriveCutoffAdjustedReturn("100.00", "110.00", "2026-12-17", "2026-12-24", nil)
	if err != nil {
		t.Fatalf("onTimeCalc: %v", err)
	}

	tLate := time.Date(2026, 12, 30, 22, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return tLate })
	srcLateWithPostDividend := &fakeSettlementSource{
		barsByCode: map[string][]SettlementBar{
			"US.SPY": {
				{Date: "2026-12-17", Close: "500.00", Session: "regular"},
				{Date: "2026-12-24", Close: "510.00", Session: "regular"},
			},
			"US.DIV": {
				{Date: "2026-12-17", Close: "100.00", Session: "regular"},
				{Date: "2026-12-24", Close: "110.00", Session: "regular"},
			},
		},
		rehabByCode: map[string][]opend.RehabRow{
			"US.DIV": {
				// 到期日 2026-12-24 之后（2026-12-28）除息 $10！若未按 T_H 截断，adjStart 会变成 90 -> 收益虚高成 +22.222222%！
				{Date: "2026-12-28", CompanyActFlag: 32, FwdFactorA: 1.0, FwdFactorB: -10.0},
			},
		},
	}
	sumLate, err := svc.SettleDueForecasts(ctx, srcLateWithPostDividend)
	if err != nil || sumLate.SettledCount != 1 {
		t.Fatalf("late settlement failed: %+v err=%v", sumLate, err)
	}
	// (b) 崩溃重启重复扫描幂等：再次执行 SettleDueForecasts 不会重复插入或改动任何已结算行
	sumReplay, err := svc.SettleDueForecasts(ctx, srcLateWithPostDividend)
	if err != nil || sumReplay.SettledCount != 0 {
		t.Fatalf("repeated settlement must be idempotent (settled=0), got %+v err=%v", sumReplay, err)
	}

	divRows, err := st.ListResearchForecastsWithEval(ctx, store.ForecastStatusSettled, "US.DIV", 10)
	if err != nil || len(divRows) != 1 || divRows[0].Evaluation == nil {
		t.Fatalf("expected settled US.DIV row, got %v (err=%v)", divRows, err)
	}
	evDiv := divRows[0].Evaluation
	if evDiv.DerivedAdjStartClose != onTimeCalc.DerivedAdjStartClose ||
		evDiv.StockReturnPct != onTimeCalc.ReturnPctStr ||
		evDiv.StockReturnPct != "10.000000" ||
		evDiv.ExcessReturnVsSPY != "8.000000" ||
		evDiv.Outcome != 1 {
		t.Fatalf("post-expiry dividend leaked into historical settlement! got %+v, want 10.000000%% return", evDiv)
	}

	// 3. 验证受限三类 voided 枚举与 >10 个交易日停牌宽限期自动作废
	if err := store.ValidateVoidReason("subjective_model_regret"); err == nil {
		t.Fatal("ValidateVoidReason must reject arbitrary subjective void reason")
	}
	// 插入一条长期停牌的 open 预测（T_0=2026-11-02, T_H=2026-11-09），在 11 个交易日后（2026-11-25）缺收盘价 -> voided(halted_beyond_10_trading_days_past_due)
	tHaltCreate := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return tHaltCreate })
	haltJob := store.AnalysisJob{
		ID: "job-halt", Kind: KindDailyBaseline, Market: "US", Code: BaselineCode,
		SchemaVersion: 2, PromptVersion: BaselinePromptVersionV4, MaxAttempts: 2,
		CreatedAt: tHaltCreate, AsOf: tHaltCreate, Deadline: tHaltCreate.Add(time.Hour),
		InputKey: "inputs/h.json", InputDigest: "dh", InputBytes: 10,
	}
	if err := st.CreateAnalysisJob(ctx, haltJob); err != nil {
		t.Fatalf("CreateAnalysisJob halt: %v", err)
	}
	claimH, err := st.ClaimAnalysisJobWithCaps(ctx, exec, 2, map[string]time.Duration{KindDailyBaseline: 5 * time.Minute})
	if err != nil || claimH == nil {
		t.Fatalf("ClaimAnalysisJobWithCaps halt: claim=%v err=%v", claimH, err)
	}
	_ = st.CompleteAnalysisJobWithMemory(ctx, haltJob.ID, exec, claimH.LeaseToken, claimH.Version, "reports/h.json", "rh", 10, nil, []store.ResearchForecast{
		{
			ID: "fc-halt", JobID: haltJob.ID, SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
			Market: "US", Code: "US.HALT", HorizonTradingDays: 5,
			StartTradingDate: "2026-11-02", DueTradingDate: "2026-11-09",
			EntryRawClose: "40.00", SPYEntryRawClose: "495.00",
			ForecastStatus: store.ForecastStatusOpen, ProbOutperformSPY: "0.55", ProbBasis: ProbBasisSubjectiveAdjust,
		},
		{
			ID: "fc-gap", JobID: haltJob.ID, SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
			Market: "US", Code: "US.GAP", HorizonTradingDays: 5,
			StartTradingDate: "2026-11-02", DueTradingDate: "2026-11-09",
			EntryRawClose: "100.00", SPYEntryRawClose: "495.00",
			ForecastStatus: store.ForecastStatusOpen, ProbOutperformSPY: "0.60", ProbBasis: ProbBasisSubjectiveAdjust,
		},
	}, nil, nil)

	haltMarketSrc := &fakeSettlementSource{
		barsByCode: map[string][]SettlementBar{
			"US.SPY": {
				{Date: "2026-11-02", Close: "495.00", Session: "regular"},
				{Date: "2026-11-09", Close: "500.00", Session: "regular"},
			},
			// US.GAP 仅缺 2026-11-09 当日一根 K 线，次日 2026-11-10 与 2026-11-25 均正常成交
			"US.GAP": {
				{Date: "2026-11-02", Close: "100.00", Session: "regular"},
				{Date: "2026-11-10", Close: "104.00", Session: "regular"},
				{Date: "2026-11-25", Close: "108.00", Session: "regular"},
			},
		},
	}

	// 第 5 个交易日（2026-11-16 <= 10 天宽限窗）缺行情：两条均保持 open
	svc.SetClock(func() time.Time { return time.Date(2026, 11, 16, 22, 0, 0, 0, time.UTC) })
	sumGrace, err := svc.SettleDueForecasts(ctx, haltMarketSrc)
	if err != nil || sumGrace.PendingGraceCount != 2 || sumGrace.VoidedCount != 0 {
		t.Fatalf("within 10-day grace window must stay open, got %+v err=%v", sumGrace, err)
	}
	// F4 回归 (a)：第 11 个交易日后（2026-11-25 > 10 天宽限窗）若遭遇上游网络/OpenD 查询报错，绝不可误判为停牌 voided！
	svc.SetClock(func() time.Time { return time.Date(2026, 11, 25, 22, 0, 0, 0, time.UTC) })
	outageSrc := &fakeSettlementSource{
		barsByCode: haltMarketSrc.barsByCode,
		barsErrByCode: map[string]error{
			"US.HALT": errors.New("temporary OpenD gateway timeout"),
			"US.GAP":  errors.New("temporary OpenD gateway timeout"),
		},
	}
	sumOutage, err := svc.SettleDueForecasts(ctx, outageSrc)
	if err != nil || sumOutage.VoidedCount != 0 || sumOutage.PendingGraceCount != 2 {
		t.Fatalf("F4 violated: transient upstream query error past grace window must NOT void forecast, got %+v err=%v", sumOutage, err)
	}
	// F4 回归 (b)：上游无报错但仅缺少 2026-11-09 收盘价且无客观长期停牌证明时，即使已过 10 个交易日也必须保持 open（严禁误作废为长期停牌！）
	sumNoProof, err := svc.SettleDueForecasts(ctx, haltMarketSrc)
	if err != nil || sumNoProof.VoidedCount != 0 || sumNoProof.PendingGraceCount != 2 {
		t.Fatalf("F4 violated: missing due-date bar without objective halt proof must stay open, got %+v err=%v", sumNoProof, err)
	}
	// F4 回归 (c)：即便错误声称 US.GAP 长期停牌，只要观察窗 [2026-11-09, 2026-11-25] 内存在次日恢复成交 K 线（2026-11-10），同样拒绝 voided！
	// 而 US.HALT 具备客观连续停牌证明且观察窗内确无任何常规盘成交记录，依法转为 voided(halted_beyond_10_trading_days_past_due)。
	confirmedSrc := &fakeSettlementSource{
		barsByCode: haltMarketSrc.barsByCode,
		confirmedHaltByCode: map[string]bool{
			"US.HALT": true,
			"US.GAP":  true, // 被 2026-11-10 恢复成交 K 线证伪！
		},
	}
	sumVoid, err := svc.SettleDueForecasts(ctx, confirmedSrc)
	if err != nil || sumVoid.VoidedCount != 1 || sumVoid.PendingGraceCount != 1 {
		t.Fatalf("expected only genuinely halted US.HALT voided and resumed US.GAP kept open, got %+v err=%v", sumVoid, err)
	}
	voidRows, _ := st.ListResearchForecastsWithEval(ctx, store.ForecastStatusVoided, "US.HALT", 5)
	if len(voidRows) != 1 || voidRows[0].Forecast.VoidReason != store.VoidReasonHaltedBeyondGrace {
		t.Fatalf("unexpected voided forecast row: %+v", voidRows)
	}
	// F4 回归 (d)：次日（2026-11-26）上游补齐 US.GAP 原到期日 2026-11-09 的常规盘收盘价（102.00），同时 2026-11-20 存在到期后现金分红：
	// 必须严格按原 (2026-11-02, 2026-11-09] 窗口（100->102 = +2.000000% vs SPY 495->500 = +1.010101%）正常结算，绝不用 11-10/11-25 价格或纳入到期后分红！
	svc.SetClock(func() time.Time { return time.Date(2026, 11, 26, 22, 0, 0, 0, time.UTC) })
	repairedSrc := &fakeSettlementSource{
		barsByCode: map[string][]SettlementBar{
			"US.SPY": haltMarketSrc.barsByCode["US.SPY"],
			"US.GAP": {
				{Date: "2026-11-02", Close: "100.00", Session: "regular"},
				{Date: "2026-11-09", Close: "102.00", Session: "regular"}, // 补齐原到期日收盘价
				{Date: "2026-11-10", Close: "104.00", Session: "regular"},
				{Date: "2026-11-25", Close: "108.00", Session: "regular"},
			},
		},
		rehabByCode: map[string][]opend.RehabRow{
			"US.GAP": {
				{Date: "2026-11-20", CompanyActFlag: 32, FwdFactorA: 1.0, FwdFactorB: -5.0}, // 到期后分红，必须截断忽略
			},
		},
	}
	sumRepaired, err := svc.SettleDueForecasts(ctx, repairedSrc)
	if err != nil || sumRepaired.SettledCount != 1 {
		t.Fatalf("repaired original due-date close must settle pending US.GAP forecast, got %+v err=%v", sumRepaired, err)
	}
	gapSettled, _ := st.ListResearchForecastsWithEval(ctx, store.ForecastStatusSettled, "US.GAP", 5)
	if len(gapSettled) != 1 || gapSettled[0].Evaluation == nil || gapSettled[0].Evaluation.StockReturnPct != "2.000000" || gapSettled[0].Evaluation.Outcome != 1 {
		t.Fatalf("unexpected US.GAP repaired settlement evaluation: %+v", gapSettled)
	}
}

// TestM4BD5MurphyExactIdentityZeroDenominatorBetaLabelAndLessonHoldoutGate 完整覆盖 BRIEF-M4 v3 §7 D5 全部 4 项数学与治理门禁：
//   - (a) Beta=2 股票 +20% vs SPY +10%：明确记作 excess_return_vs_spy="10.000000"，口径标注非 CAPM Alpha；
//   - (b) Murphy (1973) 按相等精确离散概率分组（含 0.10->0, 0.20->1 同落 [0.05,0.20] 粗桶），BS == REL - RES + UNC 零误差成立，粗桶显式标注 discretized_visual_summary_only=true；
//   - (c) UNC == 0（全胜或全败）时 bss_climatology == nil 且 reason == "undefined_zero_uncertainty"，绝不 NaN/Inf/panic；
//   - (d) 同日 20 股（N_eff=1）与连续 20 日重叠 21D 窗口（N_eff=1）严禁升格 candidate_unvalidated；非重叠 N_eff>=20 进入候选池，且 ApproveLesson 强制要求后续非重叠样本外 holdout_n_eff >= 10 且 holdout_bss_fixed > 0。
func TestM4BD5MurphyExactIdentityZeroDenominatorBetaLabelAndLessonHoldoutGate(t *testing.T) {
	// ---- (a) & (b): Murphy 精确分组恒等式与 Beta 标签校验 ----
	// 构造对抗性样本：0.10->0 与 0.20->1 同落 [0.05, 0.20] 粗分桶！
	// 若错误使用粗分桶均值 (0.15) 代入 Murphy 分解，REL - RES + UNC 将偏离真实 BS；
	// 使用相等精确概率值分组时，BS = ((0.10-0)^2 + (0.20-1)^2)/2 = (0.01 + 0.64)/2 = 0.325000，且 BS == REL - RES + UNC 精确恒等！
	evalsMurphy := []store.ResearchEvaluation{
		{
			ForecastID: "e1", SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
			Market: "US", Code: "US.BETA2", HorizonTradingDays: 21,
			StartTradingDate: "2026-01-05", DueTradingDate: "2026-02-04",
			StockReturnPct: "20.000000", SPYReturnPct: "10.000000",
			ExcessReturnVsSPY: "10.000000", // Beta=2 股票随大盘涨 +20% vs SPY +10%
			Outcome: 1, ProbOutperformSPY: "0.20", BrierScore: "0.640000",
		},
		{
			ForecastID: "e2", SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
			Market: "US", Code: "US.DEF", HorizonTradingDays: 21,
			StartTradingDate: "2026-02-05", DueTradingDate: "2026-03-06",
			StockReturnPct: "2.000000", SPYReturnPct: "5.000000",
			ExcessReturnVsSPY: "-3.000000",
			Outcome: 0, ProbOutperformSPY: "0.10", BrierScore: "0.010000",
		},
	}
	sc, err := ComputeCohortScorecard(
		store.SettlementSpecUSRTHCloseV1,
		21,
		store.ForecastCohortCounts{SettledCount: 2, AbstainedCount: 1, VoidedCount: 1},
		evalsMurphy,
	)
	if err != nil {
		t.Fatalf("ComputeCohortScorecard: %v", err)
	}
	if !sc.MurphyIdentityExact || sc.BrierScore == nil || *sc.BrierScore != "0.325000" {
		t.Fatalf("Murphy exact identity failed: %+v", sc)
	}
	if sc.ExcessReturnBasis != ExcessReturnBasisUnadjusted || !strings.Contains(sc.ExcessReturnLabel, "非 CAPM Alpha") {
		t.Fatalf("Beta=2 excess return must explicitly state unadjusted non-Alpha basis: basis=%q label=%q", sc.ExcessReturnBasis, sc.ExcessReturnLabel)
	}
	if len(sc.CoarseVisualBins) != 1 || !sc.CoarseVisualBins[0].DiscretizedVisualSummaryOnly {
		t.Fatalf("coarse visual bin [0.05-0.20] must carry discretized_visual_summary_only=true: %+v", sc.CoarseVisualBins)
	}

	// ---- (c): UNC == 0 全胜与全败零分母防护 ----
	for _, allOutcome := range []int{1, 0} {
		scZero, err := ComputeCohortScorecard(
			store.SettlementSpecUSRTHCloseV1,
			5,
			store.ForecastCohortCounts{SettledCount: 2},
			[]store.ResearchEvaluation{
				{ForecastID: "z1", StartTradingDate: "2026-01-05", DueTradingDate: "2026-01-12", ExcessReturnVsSPY: "1.0", Outcome: allOutcome, ProbOutperformSPY: "0.70"},
				{ForecastID: "z2", StartTradingDate: "2026-01-12", DueTradingDate: "2026-01-20", ExcessReturnVsSPY: "2.0", Outcome: allOutcome, ProbOutperformSPY: "0.80"},
			},
		)
		if err != nil {
			t.Fatalf("UNC==0 (outcome=%d) failed: %v", allOutcome, err)
		}
		if scZero.MurphyUncertainty == nil || *scZero.MurphyUncertainty != "0.000000" {
			t.Fatalf("expected murphy_uncertainty=0.000000, got %v", scZero.MurphyUncertainty)
		}
		if scZero.BSSClimatology != nil || scZero.BSSClimatologyReason != "undefined_zero_uncertainty" {
			t.Fatalf("expected bss_climatology=nil + undefined_zero_uncertainty when UNC==0, got %v / %q",
				scZero.BSSClimatology, scZero.BSSClimatologyReason)
		}
		if scZero.BSSFixed == nil {
			t.Fatal("bss_fixed against 0.25 must still be defined when UNC==0")
		}
	}

	// ---- (d): N_eff 防虚增（同日 20 股 = 1 簇；连续 20 日重叠 21D = 1 簇）与样本外留出集门禁 ----
	// d1. 同日对 20 只股票发出 21D 预测：N_raw=20，但 N_eff=1！
	sameDay20 := make([]store.ResearchEvaluation, 20)
	for i := 0; i < 20; i++ {
		sameDay20[i] = store.ResearchEvaluation{
			ForecastID: fmt.Sprintf("sd-%d", i), StartTradingDate: "2026-01-05", DueTradingDate: "2026-02-04",
			ExcessReturnVsSPY: "5.0", Outcome: 1, ProbOutperformSPY: "0.80",
		}
	}
	scSameDay, err := ComputeCohortScorecard(store.SettlementSpecUSRTHCloseV1, 21, store.ForecastCohortCounts{SettledCount: 20}, sameDay20)
	if err != nil || scSameDay.NRaw != 20 || scSameDay.NEff != 1 {
		t.Fatalf("same-day 20 stocks: got NRaw=%d NEff=%d err=%v, want NRaw=20 NEff=1", scSameDay.NRaw, scSameDay.NEff, err)
	}
	lessonSameDay, err := ClassifyCandidateLesson("job-sd", 21, "同日科技股普涨归因", scSameDay)
	if err != nil || lessonSameDay.GovernanceStatus != store.LessonStatusEpisodic {
		t.Fatalf("same-day 20 stocks (NEff=1) MUST stay episodic_case, got %+v", lessonSameDay)
	}

	// d2. 连续 20 个交易日每天滚动发 1 条 21D 预测（全部与首条 [2026-01-05, 2026-02-04] 重叠）：N_raw=20，N_eff=1！
	rolling20 := make([]store.ResearchEvaluation, 20)
	curStart := "2026-01-05"
	for i := 0; i < 20; i++ {
		due, derr := AdvanceNYSETradingDays(curStart, 21)
		if derr != nil {
			t.Fatalf("AdvanceNYSETradingDays: %v", derr)
		}
		rolling20[i] = store.ResearchEvaluation{
			ForecastID: fmt.Sprintf("roll-%d", i), StartTradingDate: curStart, DueTradingDate: due,
			ExcessReturnVsSPY: "4.0", Outcome: 1, ProbOutperformSPY: "0.80",
		}
		curStart, _ = AdvanceNYSETradingDays(curStart, 1)
	}
	scRolling, err := ComputeCohortScorecard(store.SettlementSpecUSRTHCloseV1, 21, store.ForecastCohortCounts{SettledCount: 20}, rolling20)
	if err != nil || scRolling.NRaw != 20 || scRolling.NEff != 1 {
		t.Fatalf("rolling 20 overlapping 21D windows: got NRaw=%d NEff=%d err=%v, want NRaw=20 NEff=1", scRolling.NRaw, scRolling.NEff, err)
	}
	lessonRolling, err := ClassifyCandidateLesson("job-roll", 21, "滚动重叠窗口伪显著观察", scRolling)
	if err != nil || lessonRolling.GovernanceStatus != store.LessonStatusEpisodic {
		t.Fatalf("rolling overlapping 20 windows (NEff=1) MUST stay episodic_case, got %+v", lessonRolling)
	}

	// d3. 端到端数据库验证：20 个互不重叠的 5D 结算簇（N_eff=20, BSS_fixed > 0）进入 candidate_unvalidated；
	//     在样本外后续非重叠簇不足 10 个时 ApproveLesson 返回 ErrHoldoutGate；补足 >=10 个非重叠留出簇且 holdout_bss_fixed > 0 后晋升 approved_heuristic！
	ctx := context.Background()
	svc, st, exec := newM4BTestService(t)
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })

	seedEvalCluster := func(idx int, startDate string, prob string, outcome int, excess string) string {
		clusterNow := now.AddDate(0, 0, idx)
		svc.SetClock(func() time.Time { return clusterNow })
		dueDate, err := AdvanceNYSETradingDays(startDate, 5)
		if err != nil {
			t.Fatalf("advance 5d from %s: %v", startDate, err)
		}
		fID := fmt.Sprintf("fc-nonoverlap-%d", idx)
		jID := fmt.Sprintf("job-nonoverlap-%d", idx)
		j := store.AnalysisJob{
			ID: jID, Kind: KindDailyBaseline, Market: "US", Code: BaselineCode,
			SchemaVersion: 2, PromptVersion: BaselinePromptVersionV4, MaxAttempts: 2,
			CreatedAt: clusterNow, AsOf: clusterNow, Deadline: clusterNow.Add(time.Hour),
			InputKey: "inputs/" + jID + ".json", InputDigest: "d", InputBytes: 2,
		}
		if err := st.CreateAnalysisJob(ctx, j); err != nil {
			t.Fatalf("CreateAnalysisJob %d: %v", idx, err)
		}
		cl, err := st.ClaimAnalysisJobWithCaps(ctx, exec, 2, map[string]time.Duration{KindDailyBaseline: 5 * time.Minute})
		if err != nil || cl == nil {
			t.Fatalf("ClaimAnalysisJobWithCaps %d: cl=%v err=%v", idx, cl, err)
		}
		if err := st.CompleteAnalysisJobWithMemory(ctx, jID, exec, cl.LeaseToken, cl.Version, "reports/"+jID+".json", "r", 2, nil, []store.ResearchForecast{
			{
				ID: fID, JobID: jID, SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
				Market: "US", Code: "US.AAPL", HorizonTradingDays: 5,
				StartTradingDate: startDate, DueTradingDate: dueDate,
				ForecastStatus: store.ForecastStatusOpen, ProbOutperformSPY: prob, ProbBasis: ProbBasisSubjectiveAdjust,
			},
		}, nil, nil); err != nil {
			t.Fatalf("CompleteAnalysisJobWithMemory %d: %v", idx, err)
		}
		_, err = st.SettleOpenForecast(ctx, store.ResearchEvaluation{
			ForecastID: fID, SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
			Market: "US", Code: "US.AAPL", HorizonTradingDays: 5,
			StartTradingDate: startDate, DueTradingDate: dueDate,
			RawStartClose: "100.000000", RawEndClose: "103.000000",
			DerivedAdjStartClose: "100.000000", DerivedAdjEndClose: "103.000000",
			SPYRawStartClose: "500.000000", SPYRawEndClose: "505.000000",
			SPYDerivedAdjStartClose: "500.000000", SPYDerivedAdjEndClose: "505.000000",
			RehabCutoffDate: dueDate, SettlementRehabDigest: "dig",
			StockReturnPct: "3.000000", SPYReturnPct: "1.000000",
			ExcessReturnVsSPY: excess, Outcome: outcome, ProbOutperformSPY: prob, BrierScore: "0.040000",
			SettledAt: clusterNow,
		})
		if err != nil {
			t.Fatalf("SettleOpenForecast %d: %v", idx, err)
		}
		return dueDate // 下一个非重叠簇以 dueDate 作为 startDate（start >= prev.end）
	}

	cursor := "2026-01-05"
	for i := 0; i < 20; i++ {
		cursor = seedEvalCluster(i, cursor, "0.80", 1, "2.000000")
	}

	// 通过 closing_eval 生成候选 Lesson（此时 5D N_eff == 20, BSS_fixed > 0 -> 自动归为 candidate_unvalidated）
	ceJob, err := svc.CreateClosingEval(ctx, "2026-06-05", 30*time.Minute, nil)
	if err != nil {
		t.Fatalf("CreateClosingEval: %v", err)
	}
	ceClaim, err := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{
		MaxSchemaVersion: 2, SupportedKinds: []string{KindClosingEval},
	})
	if err != nil || ceClaim == nil {
		t.Fatalf("Claim closing_eval: %v", err)
	}
	ceRep := ReportV2{
		Summary:      "盘后校准复盘",
		Detail:       "正文",
		Stance:       "neutral",
		Sources:      []Source{{Name: "scorecard"}},
		Invalidation: "后续 10 簇 BSS 转负则撤回",
		EvalSummary: &ClosingEvalSummaryV2{
			ReviewedForecastsCount: 20,
			KeyErrorAttribution:    "高自由现金流跳空动量延续",
			CandidateLessons: []CandidateLessonV2{
				{HorizonTradingDays: 5, Summary: "季报扣 SBC 自由现金流改善且放量突破时 5D 相对强弱延续性较好"},
			},
		},
	}
	if _, err := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: ceJob.ID, LeaseToken: ceClaim.LeaseToken, Version: ceClaim.Version,
		SchemaVersion: 2, ReportV2: &ceRep, Report: ceRep.ToV1(),
	}); err != nil {
		t.Fatalf("Complete closing_eval: %v", err)
	}

	lessons, err := st.ListResearchLessons(ctx, store.LessonStatusCandidateUnvalidated, 10)
	if err != nil || len(lessons) != 1 {
		t.Fatalf("expected 1 candidate_unvalidated lesson (NEff=20), got %v (err=%v)", lessons, err)
	}
	candID := lessons[0].ID

	// 尚无样本外留出簇（holdout_n_eff == 0 < 10）：ApproveLesson 必须被门禁拦截（绝不允许复用前 20 簇归纳集！）
	if _, err := svc.ApproveLesson(ctx, candID, "try premature approve"); !errors.Is(err, store.ErrHoldoutGate) {
		t.Fatalf("expected ErrHoldoutGate before 10 post-window holdout clusters, got %v", err)
	}

	// 补充 10 个发生在 WindowEndDate 之后的非重叠留出簇且保持正技能（0.80 -> 1）
	for i := 20; i < 30; i++ {
		cursor = seedEvalCluster(i, cursor, "0.80", 1, "2.000000")
	}
	approved, err := svc.ApproveLesson(ctx, candID, "10 个独立样本外留出簇验证通过")
	if err != nil {
		t.Fatalf("ApproveLesson after 10 valid holdout clusters failed: %v", err)
	}
	if approved.GovernanceStatus != store.LessonStatusApprovedHeuristic || approved.HoldoutNEff != 10 {
		t.Fatalf("unexpected approved lesson state: %+v", approved)
	}

	// 附：验证 BuildHistoricalMemoryContext 硬上限 <= 16 KiB 且 untrusted_historical_model_text == true
	mem, err := svc.BuildHistoricalMemoryContext(ctx)
	if err != nil {
		t.Fatalf("BuildHistoricalMemoryContext: %v", err)
	}
	rawMem, _ := json.Marshal(mem)
	if !mem.UntrustedHistoricalModelText || len(rawMem) > MaxHistoricalContextBytes {
		t.Fatalf("historical memory context violated safety/size cap: untrusted=%v bytes=%d", mem.UntrustedHistoricalModelText, len(rawMem))
	}
}

// TestM4BF1F2F3CreationContracts 固化 M4B 审阅 F1 / F2 / F3 回归断言：
//   - F1：陈旧行情缓存（如 2026-12-18 盘前任务遇到 2026-12-16 K 线）拒绝 quantified，且诚实弃权记录仍冻结规范 T_0=2026-12-17 / T_5=2026-12-24（绝不被旧缓存漂移至 12-16 / 12-23）；
//   - F2：漏报持仓或漏报 5/21/63 任一期限直接拒绝，杜绝静默缩小 Coverage 分母；
//   - F3：缺失核心财报指标或缺失 SPY 正数原始基准收盘价时拒绝 quantified。
func TestM4BF1F2F3CreationContracts(t *testing.T) {
	ctx := context.Background()
	svc, st, exec := newM4BTestService(t)
	tCreate := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) // 2026-12-18 盘前 -> 规范 T_0 = 2026-12-17
	svc.SetClock(func() time.Time { return tCreate })

	snap := BaselineSnapshot{
		Status: "complete",
		TrdEnv: "REAL",
		Items: []BaselineItem{
			{Market: "US", Code: "US.AAPL", Side: "LONG"},
			{Market: "US", Code: "US.MSFT", Side: "LONG"},
		},
	}

	makeAbstain3 := func(reason string) []HorizonForecastV2 {
		return []HorizonForecastV2{
			{HorizonTradingDays: 5, ForecastStatus: ForecastInputAbstained, ProbBasis: ProbBasisInsufficient, AbstainReason: reason},
			{HorizonTradingDays: 21, ForecastStatus: ForecastInputAbstained, ProbBasis: ProbBasisInsufficient, AbstainReason: reason},
			{HorizonTradingDays: 63, ForecastStatus: ForecastInputAbstained, ProbBasis: ProbBasisInsufficient, AbstainReason: reason},
		}
	}
	makeQuant3 := func(p string) []HorizonForecastV2 {
		return []HorizonForecastV2{
			{HorizonTradingDays: 5, ForecastStatus: ForecastInputQuantified, ProbOutperformSPY: ptrStr(p), ProbBasis: ProbBasisSubjectiveAdjust},
			{HorizonTradingDays: 21, ForecastStatus: ForecastInputQuantified, ProbOutperformSPY: ptrStr(p), ProbBasis: ProbBasisSubjectiveAdjust},
			{HorizonTradingDays: 63, ForecastStatus: ForecastInputQuantified, ProbOutperformSPY: ptrStr(p), ProbBasis: ProbBasisSubjectiveAdjust},
		}
	}

	// ---- F1：陈旧 K 线（2026-12-16 != 规范 T_0 2026-12-17）----
	staleMkt := &market.Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           tCreate,
		HoldingsQuant: &market.HoldingsQuantSection{
			Status: market.StatusOK,
			SPY: &market.HoldingQuantItem{
				Code: "US.SPY", PriceHistoryStatus: market.StatusOK,
				LatestBarDate: "2026-12-16", LatestClose: ptrStr("500.00"), LatestRawClose: ptrStr("500.00"), RV20Pct: ptrStr("12.00"),
			},
			Items: []market.HoldingQuantItem{
				{Code: "US.AAPL", PriceHistoryStatus: market.StatusOK, LatestBarDate: "2026-12-16", LatestClose: ptrStr("200.00"), LatestRawClose: ptrStr("200.00"), RV20Pct: ptrStr("22.00")},
				{Code: "US.MSFT", PriceHistoryStatus: market.StatusOK, LatestBarDate: "2026-12-16", LatestClose: ptrStr("400.00"), LatestRawClose: ptrStr("400.00"), RV20Pct: ptrStr("20.00")},
			},
		},
		Fundamentals: &market.FundamentalsSection{
			Status: market.StatusOK,
			Items: []market.FundamentalItem{
				{Code: "US.AAPL", Status: market.StatusOK, SyncState: "synced", RevenueLatestQ: ptrStr("90000000000"), TTMFCF: ptrStr("100000000000")},
				{Code: "US.MSFT", Status: market.StatusOK, SyncState: "synced", RevenueLatestQ: ptrStr("65000000000"), TTMFCF: ptrStr("70000000000")},
			},
		},
	}
	jStale, err := svc.CreateDailyBaselineWithSchema(ctx, "2026-12-18", 30*time.Minute, snap, staleMkt, SchemaVersionV2)
	if err != nil {
		t.Fatalf("CreateDailyBaselineWithSchema staleMkt: %v", err)
	}
	clStale, _ := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{MaxSchemaVersion: 2, SupportedKinds: []string{KindDailyBaseline}})

	// 陈旧 K 线强填 quantified -> 必须被 F1 门禁拒绝！
	repStaleQuant := ReportV2{
		Summary: "s", Detail: "d", Stance: "neutral", Sources: []Source{{Name: "sec"}}, Invalidation: "inv",
		HoldingViews: []HoldingViewV2{
			{Code: "US.AAPL", ThesisSummary: "t", BearPremortem: "p", InvalidationCondition: "i", ThesisAction: "maintain", Forecasts: makeQuant3("0.55")},
			{Code: "US.MSFT", ThesisSummary: "t", BearPremortem: "p", InvalidationCondition: "i", ThesisAction: "maintain", Forecasts: makeQuant3("0.55")},
		},
	}
	if _, err := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: jStale.ID, LeaseToken: clStale.LeaseToken, Version: clStale.Version,
		SchemaVersion: 2, ReportV2: &repStaleQuant, Report: repStaleQuant.ToV1(),
	}); err == nil || !strings.Contains(err.Error(), "F1") {
		t.Fatalf("expected F1 rejection on stale bar date 2026-12-16, got %v", err)
	}

	// 陈旧 K 线诚实弃权 -> 正常入库，且 StartTradingDate 必须锚定 2026-12-17（绝不漂移到 2026-12-16！）
	repStaleAbstain := ReportV2{
		Summary: "s", Detail: "d", Stance: "neutral", Sources: []Source{{Name: "sec"}}, Invalidation: "inv",
		HoldingViews: []HoldingViewV2{
			{Code: "US.AAPL", ThesisSummary: "t", BearPremortem: "p", InvalidationCondition: "i", ThesisAction: "maintain", Forecasts: makeAbstain3("stale bar 2026-12-16")},
			{Code: "US.MSFT", ThesisSummary: "t", BearPremortem: "p", InvalidationCondition: "i", ThesisAction: "maintain", Forecasts: makeAbstain3("stale bar 2026-12-16")},
		},
	}
	if _, err := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: jStale.ID, LeaseToken: clStale.LeaseToken, Version: clStale.Version,
		SchemaVersion: 2, ReportV2: &repStaleAbstain, Report: repStaleAbstain.ToV1(),
	}); err != nil {
		t.Fatalf("Complete honest abstention on staleMkt failed: %v", err)
	}
	fcs, _ := st.ListResearchForecastsWithEval(ctx, "", "US.AAPL", 10)
	for _, fc := range fcs {
		if fc.Forecast.StartTradingDate != "2026-12-17" {
			t.Fatalf("F1 violated: StartTradingDate shifted to %q, want canonical 2026-12-17", fc.Forecast.StartTradingDate)
		}
		if fc.Forecast.HorizonTradingDays == 5 && fc.Forecast.DueTradingDate != "2026-12-24" {
			t.Fatalf("F1 violated: 5D DueTradingDate shifted to %q, want 2026-12-24", fc.Forecast.DueTradingDate)
		}
	}

	// ---- F2 & F3：漏报持仓 / 缺核心财报 / 缺 SPY 原始收盘价 ----
	noFundMkt := &market.Snapshot{
		UntrustedExternalText: true,
		CollectedAt:           tCreate,
		HoldingsQuant: &market.HoldingsQuantSection{
			Status: market.StatusOK,
			SPY: &market.HoldingQuantItem{
				Code: "US.SPY", PriceHistoryStatus: market.StatusOK,
				LatestBarDate: "2026-12-17", LatestClose: ptrStr("500.00"), LatestRawClose: ptrStr("500.00"), RV20Pct: ptrStr("12.00"),
			},
			Items: []market.HoldingQuantItem{
				{Code: "US.AAPL", PriceHistoryStatus: market.StatusOK, LatestBarDate: "2026-12-17", LatestClose: ptrStr("200.00"), LatestRawClose: ptrStr("200.00"), RV20Pct: ptrStr("22.00")},
				{Code: "US.MSFT", PriceHistoryStatus: market.StatusOK, LatestBarDate: "2026-12-17", LatestClose: ptrStr("400.00"), LatestRawClose: ptrStr("400.00"), RV20Pct: ptrStr("20.00")},
			},
		},
		Fundamentals: &market.FundamentalsSection{Status: market.StatusUnavailable},
	}
	jNoFund, err := svc.CreateDailyBaselineWithSchema(ctx, "2026-12-19", 30*time.Minute, snap, noFundMkt, SchemaVersionV2)
	if err != nil {
		t.Fatalf("CreateDailyBaselineWithSchema noFundMkt: %v", err)
	}
	clNoFund, _ := svc.ClaimWithCaps(ctx, exec, &ClaimRequest{MaxSchemaVersion: 2, SupportedKinds: []string{KindDailyBaseline}})

	// F2：漏报 US.MSFT -> 拒绝
	repOmit := ReportV2{
		Summary: "s", Detail: "d", Stance: "neutral", Sources: []Source{{Name: "sec"}}, Invalidation: "inv",
		HoldingViews: []HoldingViewV2{
			{Code: "US.AAPL", ThesisSummary: "t", BearPremortem: "p", InvalidationCondition: "i", ThesisAction: "maintain", Forecasts: makeAbstain3("no fund")},
		},
	}
	if _, err := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: jNoFund.ID, LeaseToken: clNoFund.LeaseToken, Version: clNoFund.Version,
		SchemaVersion: 2, ReportV2: &repOmit, Report: repOmit.ToV1(),
	}); err == nil || !strings.Contains(err.Error(), "F2") {
		t.Fatalf("expected F2 rejection when omitting US.MSFT, got %v", err)
	}

	// F3：缺核心财报强填 quantified -> 拒绝
	if _, err := svc.Complete(ctx, exec, CompleteRequest{
		TaskID: jNoFund.ID, LeaseToken: clNoFund.LeaseToken, Version: clNoFund.Version,
		SchemaVersion: 2, ReportV2: &repStaleQuant, Report: repStaleQuant.ToV1(),
	}); err == nil || !strings.Contains(err.Error(), "F3") {
		t.Fatalf("expected F3 rejection when fundamentals unavailable, got %v", err)
	}
}
