package server

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
)

// TestM4BD4DualVersionMatrixRollbackAndAdminAuthFence 完整覆盖 BRIEF-M4 v3 §7 D4 四种生产者/消费者组合与三项协调回滚验收，
// 以及管理端治理接口拒绝 executor_token（401）的安全围栏：
//   1. Old->Old（v1 daily_report/daily_baseline + 空请求体 /claim + schema_version=1 /complete）→ 200；
//   2. Old->New（旧执行器发空请求体 /claim 面对队列中的 v2 daily_baseline 与 closing_eval）→ 仅领取 v1 任务，对 v2/closing_eval 返回 204；
//      且向 v1 /complete 混传 v2 字段 holding_views 被 DisallowUnknownFields 直接拒绝（400）；
//   3. New->New（声明 max_schema_version=2 + supported_kinds 含 closing_eval）→ 正常领取并完成 v2 任务，未知字段同样 400 拒绝；
//   4. 协调回滚（POST /api/v1/analysis/rollback-m4b）：原子终止在途 leased/queued v2 任务，迟到 v2 /complete 返回 409 lease_stale（零脏写、零孤儿报告文件），
//      且旧二进制的 json.Unmarshal(&v1Report) 读取已完成 v2 报告文件零报错（无 storage_error）；
//   5. executor_token 访问 /rollback-m4b、/research/scorecard、/research/theses/{id}/invalidate、/research/lessons/{id}/approve 一律 401。
func TestM4BD4DualVersionMatrixRollbackAndAdminAuthFence(t *testing.T) {
	st := openTestStore(t)
	srv, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "sm-exec", Token: execTok})
	// 固定时钟在 2026-12-09 盘前（12:00 UTC = 07:00 EST），保证最近已完成交易日恒为 2026-12-08（F1）
	an.SetClock(func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) })
	fb := &fakeResearchBuilder{out: &research.Context{
		Status: "complete", TrdEnv: "REAL", AccType: "MARGIN",
		Items: []research.Item{{Market: "US", Code: "US.AAPL", Side: "LONG"}},
	}}
	rv20 := "24.50"
	rawClose := "200.00"
	mc := &fakeMarketCollector{}
	srv.SetResearchBuilder(fb)
	srv.SetMarketCollector(mc)
	// 为 v2 S1 门禁注入带 RV20 的量化快照
	srv.SetMarketCollector(&quantMarketCollector{rv20: &rv20, rawClose: &rawClose})
	h := srv.Handler()

	// ---- 5. 安全围栏：executor_token 访问任何 M4B 管理/治理路由一律 401 ----
	for _, route := range []struct {
		method string
		path   string
		body   string
	}{
		{"POST", "/api/v1/analysis/rollback-m4b", `{}`},
		{"POST", "/api/v1/research/evaluations/settle", `{}`},
		{"GET", "/api/v1/research/scorecard", ""},
		{"GET", "/api/v1/research/forecasts", ""},
		{"GET", "/api/v1/research/theses", ""},
		{"POST", "/api/v1/research/theses/th-1/invalidate", `{"reason":"x"}`},
		{"GET", "/api/v1/research/lessons", ""},
		{"POST", "/api/v1/research/lessons/ls-1/approve", `{}`},
	} {
		rec := do(h, route.method, route.path, execTok, route.body, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("executor token MUST get 401 on %s %s, got %d (%s)", route.method, route.path, rec.Code, rec.Body.String())
		}
	}

	// ---- 1 & 2. 同时入队：1 条 v2 daily_baseline、1 条 v2 closing_eval、1 条 v1 daily_report ----
	rV2Base := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-08","schema_version":2}`, nil)
	if rV2Base.Code != http.StatusCreated {
		t.Fatalf("create v2 daily_baseline: %d %s", rV2Base.Code, rV2Base.Body.String())
	}
	rCloseEval := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"closing_eval","trading_date":"2026-12-08"}`, nil)
	if rCloseEval.Code != http.StatusCreated {
		t.Fatalf("create closing_eval: %d %s", rCloseEval.Code, rCloseEval.Body.String())
	}
	rV1Rep := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_report","code":"US.AAPL"}`, nil)
	if rV1Rep.Code != http.StatusCreated {
		t.Fatalf("create v1 daily_report: %d %s", rV1Rep.Code, rV1Rep.Body.String())
	}

	// Old 执行器（空请求体 /claim）：必须跳过前两条 v2 任务，精准只领到 v1 daily_report！
	claimOld1 := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, "", nil)
	if claimOld1.Code != http.StatusOK {
		t.Fatalf("old executor claim expected 200 for v1 job, got %d %s", claimOld1.Code, claimOld1.Body.String())
	}
	var claimedV1 analysis.ClaimResponse
	_ = json.Unmarshal(claimOld1.Body.Bytes(), &claimedV1)
	if claimedV1.Task.Kind != analysis.KindDailyReport || claimedV1.Task.SchemaVersion != 1 {
		t.Fatalf("old executor claimed wrong task: %+v", claimedV1.Task)
	}

	// 向 v1 任务混传 v2 字段 holding_views → DisallowUnknownFields 在 JSON 解码层直接拒绝（400 Bad Request）！
	mixedV1Body := `{"task_id":"` + claimedV1.Task.ID + `","lease_token":"` + claimedV1.LeaseToken + `","version":` + itoa(claimedV1.Version) + `,"schema_version":1,"report":{"summary":"s","detail":"d","stance":"neutral","sources":[{"name":"n"}],"invalidation":"inv","insufficient_data":false,"holding_views":[]}}`
	recMixed := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, mixedV1Body, nil)
	if recMixed.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when submitting v2 field in schema_version=1, got %d %s", recMixed.Code, recMixed.Body.String())
	}

	// 合法完成该条 v1 任务（Old->Old 200）
	goodV1Body := `{"task_id":"` + claimedV1.Task.ID + `","lease_token":"` + claimedV1.LeaseToken + `","version":` + itoa(claimedV1.Version) + `,"schema_version":1,"report":{"summary":"s","detail":"d","stance":"neutral","sources":[{"name":"n"}],"invalidation":"inv","insufficient_data":false}}`
	recGoodV1 := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, goodV1Body, nil)
	if recGoodV1.Code != http.StatusOK {
		t.Fatalf("complete v1 failed: %d %s", recGoodV1.Code, recGoodV1.Body.String())
	}

	// Old 执行器再次空体 /claim：面对剩余的 v2 daily_baseline 与 closing_eval，必须返回 204 No Content（绝不误领 v2 或死循环报错）！
	claimOld2 := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, "", nil)
	if claimOld2.Code != http.StatusNoContent {
		t.Fatalf("old executor must get 204 when only v2/closing_eval remain, got %d %s", claimOld2.Code, claimOld2.Body.String())
	}

	// ---- 3. New 执行器声明 v2 能力领取并完成 v2 daily_baseline ----
	newCaps := `{"max_schema_version":2,"supported_kinds":["daily_report","daily_baseline","closing_eval"]}`
	claimNew1 := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, newCaps, nil)
	if claimNew1.Code != http.StatusOK {
		t.Fatalf("new executor claim v2 baseline: %d %s", claimNew1.Code, claimNew1.Body.String())
	}
	var claimedV2Base analysis.ClaimResponse
	_ = json.Unmarshal(claimNew1.Body.Bytes(), &claimedV2Base)
	if claimedV2Base.Task.Kind != analysis.KindDailyBaseline || claimedV2Base.Task.SchemaVersion != 2 {
		t.Fatalf("expected v2 daily_baseline, got %+v", claimedV2Base.Task)
	}
	// 验证 v2 输入载荷含 historical_memory 且 untrusted_historical_model_text=true
	var decodedPayload analysis.BaselinePayload
	if err := json.Unmarshal(claimedV2Base.Payload, &decodedPayload); err != nil ||
		decodedPayload.HistoricalMemory == nil || !decodedPayload.HistoricalMemory.UntrustedHistoricalModelText {
		t.Fatalf("v2 baseline payload missing untrusted_historical_model_text: err=%v payload=%s", err, string(claimedV2Base.Payload))
	}

	// v2 报告夹带未知字段 order_action → 400 Bad Request
	badUnknownV2 := `{"task_id":"` + claimedV2Base.Task.ID + `","lease_token":"` + claimedV2Base.LeaseToken + `","version":` + itoa(claimedV2Base.Version) + `,"schema_version":2,"report":{"summary":"s","detail":"d","stance":"bullish","sources":[{"name":"sec"}],"invalidation":"inv","insufficient_data":false,"order_action":"BUY"}}`
	if rec := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, badUnknownV2, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown field in v2 report, got %d %s", rec.Code, rec.Body.String())
	}

	// 合法完成 v2 daily_baseline（覆盖全部美股持仓 × 5/21/63 全部三个期限）
	goodV2Base := `{"task_id":"` + claimedV2Base.Task.ID + `","lease_token":"` + claimedV2Base.LeaseToken + `","version":` + itoa(claimedV2Base.Version) + `,"schema_version":2,"report":{"summary":"盘前结论","detail":"五节正文","stance":"bullish","reasons":["现金流稳健"],"sources":[{"name":"sec_xbrl","as_of":"2026-12-08","url":""}],"data_as_of":"2026-12-08","unknowns":[],"invalidation":"SPY<480","insufficient_data":false,"holding_views":[{"code":"US.AAPL","thesis_summary":"生态壁垒","bull_case":"服务高增","bear_premortem":"硬件换机周期拉长致跑输15%","invalidation_condition":"服务增速跌破8%","thesis_action":"maintain","invalidation_reason":"","forecasts":[{"horizon_trading_days":5,"forecast_status":"quantified","prob_outperform_spy":"0.55","prob_basis":"subjective_prior_adjustment","p10_excess_pct":"-2.5","p50_excess_pct":"0.5","p90_excess_pct":"3.5","interval_anchor":"rv20_parametric_scale_unverified","abstain_reason":""},{"horizon_trading_days":21,"forecast_status":"quantified","prob_outperform_spy":"0.60","prob_basis":"subjective_prior_adjustment","p10_excess_pct":"-4.0","p50_excess_pct":"1.5","p90_excess_pct":"7.0","interval_anchor":"rv20_parametric_scale_unverified","abstain_reason":""},{"horizon_trading_days":63,"forecast_status":"quantified","prob_outperform_spy":"0.65","prob_basis":"subjective_prior_adjustment","p10_excess_pct":"-7.0","p50_excess_pct":"3.0","p90_excess_pct":"12.0","interval_anchor":"rv20_parametric_scale_unverified","abstain_reason":""}]}],"eval_summary":null}}`
	if rec := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, goodV2Base, nil); rec.Code != http.StatusOK {
		t.Fatalf("complete v2 baseline failed: %d %s", rec.Code, rec.Body.String())
	}

	// 验证 D4b：已完成 v2 报告文件被旧版二进制（仅含 analysis.Report 的标准 json.Unmarshal）读取时 100% 零报错（无 storage_error）！
	completedJob, err := an.Get(t.Context(), claimedV2Base.Task.ID)
	if err != nil {
		t.Fatalf("get completed v2 job: %v", err)
	}
	rawSaved, err := an.Files().Read(completedJob.ReportKey, completedJob.ReportDigest, analysis.MaxResultBytes)
	if err != nil {
		t.Fatalf("read saved v2 report file: %v", err)
	}
	var legacyV1Reader analysis.Report
	if err := json.Unmarshal(rawSaved, &legacyV1Reader); err != nil || legacyV1Reader.Summary != "盘前结论" {
		t.Fatalf("rolled-back v1 reader failed to unmarshal saved v2 report: err=%v rep=%+v", err, legacyV1Reader)
	}
	// 同时验证新版 GET /api/v1/analysis/reports/{id} 正常返回 200 且带 report_v2
	recView := do(h, "GET", "/api/v1/analysis/reports/"+claimedV2Base.Task.ID, adminTok, "", nil)
	if recView.Code != http.StatusOK || !strings.Contains(recView.Body.String(), `"report_v2"`) {
		t.Fatalf("GET report v2 failed: %d %s", recView.Code, recView.Body.String())
	}

	// ---- 4. 协调回滚（POST /api/v1/analysis/rollback-m4b）与迟到在途 v2 回传拒绝验证 ----
	// 先让 New 执行器领取队列中最后一条 closing_eval（使其处于在途 leased 状态）
	claimCE := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, newCaps, nil)
	if claimCE.Code != http.StatusOK {
		t.Fatalf("claim closing_eval: %d %s", claimCE.Code, claimCE.Body.String())
	}
	var inFlightCE analysis.ClaimResponse
	_ = json.Unmarshal(claimCE.Body.Bytes(), &inFlightCE)

	reportsDir := filepath.Join(an.Files().Root(), "reports")
	beforeFiles := countFilesRecursive(reportsDir)

	// 管理端执行 M4B 协调回滚维护动作：原子终止所有在途/排队 M4B 任务并清零租约
	recRollback := do(h, "POST", "/api/v1/analysis/rollback-m4b", adminTok, `{"reason":"drill_rollback_to_m4a"}`, nil)
	if recRollback.Code != http.StatusOK || !strings.Contains(recRollback.Body.String(), `"terminated_m4b_open_jobs":1`) {
		t.Fatalf("rollback-m4b failed: %d %s", recRollback.Code, recRollback.Body.String())
	}

	// 此时在途执行器迟到交回 v2 closing_eval 结果 → 因租约已在回滚中清零，必须返回 409 lease_stale，且零脏写、零孤儿报告文件！
	lateCEBody := `{"task_id":"` + inFlightCE.Task.ID + `","lease_token":"` + inFlightCE.LeaseToken + `","version":` + itoa(inFlightCE.Version) + `,"schema_version":2,"report":{"summary":"late","detail":"late","stance":"neutral","reasons":[],"sources":[{"name":"s","as_of":"","url":""}],"data_as_of":"","unknowns":[],"invalidation":"inv","insufficient_data":false,"holding_views":[],"eval_summary":{"reviewed_forecasts_count":0,"key_error_attribution":"none","candidate_lessons":[{"horizon_trading_days":21,"summary":"should_never_persist"}]}}}`
	recLate := do(h, "POST", "/api/v1/analysis/executor/complete", execTok, lateCEBody, nil)
	if recLate.Code != http.StatusConflict {
		t.Fatalf("late v2 completion after rollback must get 409 Conflict, got %d %s", recLate.Code, recLate.Body.String())
	}
	afterFiles := countFilesRecursive(reportsDir)
	if afterFiles != beforeFiles {
		t.Fatalf("late rejected v2 completion left orphan report files: before=%d after=%d", beforeFiles, afterFiles)
	}
	lessonsAfterLate, _ := st.ListResearchLessons(t.Context(), "", 20)
	if len(lessonsAfterLate) != 0 {
		t.Fatalf("late rejected v2 completion dirty-wrote lessons: %+v", lessonsAfterLate)
	}
}

type quantMarketCollector struct {
	rv20     *string
	rawClose *string
}

func (q *quantMarketCollector) Collect(_ context.Context, codes []string) *market.Snapshot {
	items := make([]market.HoldingQuantItem, 0, len(codes))
	fundItems := make([]market.FundamentalItem, 0, len(codes))
	rev := "94930000000"
	fcf := "108807000000"
	for _, c := range codes {
		items = append(items, market.HoldingQuantItem{
			Code:               c,
			PriceHistoryStatus: market.StatusOK,
			LatestBarDate:      "2026-12-08",
			LatestClose:        q.rawClose,
			LatestRawClose:     q.rawClose,
			RV20Pct:            q.rv20,
		})
		fundItems = append(fundItems, market.FundamentalItem{
			Code:           c,
			Status:         market.StatusOK,
			SyncState:      "synced",
			RevenueLatestQ: &rev,
			TTMFCF:         &fcf,
		})
	}
	spyClose := "500.00"
	return &market.Snapshot{
		UntrustedExternalText: true,
		HoldingsQuant: &market.HoldingsQuantSection{
			Status: market.StatusOK,
			SPY: &market.HoldingQuantItem{
				Code:               "US.SPY",
				PriceHistoryStatus: market.StatusOK,
				LatestBarDate:      "2026-12-08",
				LatestClose:        &spyClose,
				LatestRawClose:     &spyClose,
				RV20Pct:            q.rv20,
			},
			Items: items,
		},
		Fundamentals: &market.FundamentalsSection{
			Status: market.StatusOK,
			Items:  fundItems,
		},
	}
}

func countFilesRecursive(root string) int {
	n := 0
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}
