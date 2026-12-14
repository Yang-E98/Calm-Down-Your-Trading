package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
)

const (
	adminTok = "admin-token-aaaaaaaaaaaaaaaaaaaaaaaa"
	execTok  = "exec-token-bbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func do(h http.Handler, method, path, token, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// 路由矩阵（Brief v2 §5 / §7 v2 增补）：
//   - executor token 只能进 /analysis/executor/*；管理路由 401
//   - 管理 token 不能进 executor 路由（401）：管理凭证不能绕过领取直接完成
//   - 无 token 两边都 401
func TestRouteMatrix(t *testing.T) {
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "codex-local", Token: execTok})
	h := srv.Handler()

	adminRoutes := []struct{ m, p string }{
		{"GET", "/api/v1/rules"}, {"GET", "/api/v1/positions"}, {"GET", "/api/v1/trigger-events"},
		{"GET", "/api/v1/analysis/tasks"}, {"POST", "/api/v1/analysis/request"},
		{"POST", "/api/v1/analysis/resume"},
		{"GET", "/api/v1/analysis/reports/x"}, {"GET", "/api/v1/opend/state"},
	}
	for _, r := range adminRoutes {
		if rec := do(h, r.m, r.p, execTok, `{}`, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("executor token 访问 %s %s 应 401，got %d", r.m, r.p, rec.Code)
		}
		if rec := do(h, r.m, r.p, "", `{}`, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("无 token 访问 %s %s 应 401，got %d", r.m, r.p, rec.Code)
		}
		if rec := do(h, r.m, r.p, adminTok, `{}`, nil); rec.Code == http.StatusUnauthorized {
			t.Errorf("管理 token 访问 %s %s 不应 401", r.m, r.p)
		}
	}
	execRoutes := []struct{ m, p string }{
		{"POST", "/api/v1/analysis/executor/claim"}, {"POST", "/api/v1/analysis/executor/complete"},
		{"POST", "/api/v1/analysis/executor/fail"}, {"GET", "/api/v1/analysis/executor/tasks/x/payload"},
	}
	for _, r := range execRoutes {
		if rec := do(h, r.m, r.p, adminTok, `{}`, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("管理 token 访问 %s %s 应 401，got %d", r.m, r.p, rec.Code)
		}
		if rec := do(h, r.m, r.p, "", `{}`, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("无 token 访问 %s %s 应 401，got %d", r.m, r.p, rec.Code)
		}
		if rec := do(h, r.m, r.p, execTok, `{}`, nil); rec.Code == http.StatusUnauthorized {
			t.Errorf("executor token 访问 %s %s 不应 401", r.m, r.p)
		}
	}
	// healthz 开放且报告执行器已启用
	rec := do(h, "GET", "/healthz", "", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"executor_enabled":true`) {
		t.Fatalf("healthz: %d %s", rec.Code, rec.Body.String())
	}
}

// 空 executor token / 与管理 token 相同 → 执行器接口整体禁用（503），
// 且管理 token 依旧不能借道。
func TestExecutorDisabledWhenTokenEmptyOrEqual(t *testing.T) {
	st := openTestStore(t)
	for name, exec := range map[string]ExecutorAuth{
		"empty":       {ID: "codex-local", Token: ""},
		"equal-admin": {ID: "codex-local", Token: adminTok},
		"no-id":       {ID: "", Token: execTok},
	} {
		srv, _, _ := newTestServerWithAuth(t, st, adminTok, exec)
		if srv.ExecutorEnabled() {
			t.Fatalf("%s: 执行器应禁用", name)
		}
		h := srv.Handler()
		for _, tok := range []string{"", adminTok, exec.Token, execTok} {
			if rec := do(h, "POST", "/api/v1/analysis/executor/claim", tok, `{}`, nil); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: token=%q 应 503，got %d", name, tok, rec.Code)
			}
		}
		// 管理路由不受影响
		if rec := do(h, "GET", "/api/v1/analysis/tasks", adminTok, "", nil); rec.Code != http.StatusOK {
			t.Errorf("%s: 管理任务列表应 200，got %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// 旧 Pending/Result/Results 返回 410（任何 token）。
func TestLegacyAnalysisRoutesGone(t *testing.T) {
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "codex-local", Token: execTok})
	h := srv.Handler()
	for _, r := range []struct{ m, p string }{
		{"GET", "/api/v1/analysis/pending"}, {"POST", "/api/v1/analysis/result"}, {"GET", "/api/v1/analysis/results"},
	} {
		rec := do(h, r.m, r.p, adminTok, `{"request_id":"x"}`, nil)
		if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "analysis_legacy_retired") {
			t.Errorf("%s %s 应 410，got %d %s", r.m, r.p, rec.Code, rec.Body.String())
		}
	}
}

// 端到端：管理端创建（无 positions/rules/note）→ 执行器 claim → complete
// → 管理端读报告；旧租约/坏 schema/超大/未知字段的 HTTP 语义。
func TestAnalysisEndToEndHTTP(t *testing.T) {
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "codex-local", Token: execTok})
	h := srv.Handler()

	// 非批准 kind → 400 kind_not_approved
	rec := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"portfolio_review","code":"US.AAPL"}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "kind_not_approved") {
		t.Fatalf("非批准 kind: %d %s", rec.Code, rec.Body.String())
	}
	// 旧字段 note 被忽略（不进入载荷）；code 校验
	rec = do(h, "POST", "/api/v1/analysis/request", adminTok, `{"code":"HK.00700"}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非美股应 400: %d", rec.Code)
	}
	rec = do(h, "POST", "/api/v1/analysis/request", adminTok, `{"code":"us.aapl","note":"秘密备注","deadline_minutes":30}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var job struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	if strings.Contains(rec.Body.String(), "秘密备注") || strings.Contains(rec.Body.String(), "lease_token") {
		t.Fatalf("响应泄露: %s", rec.Body.String())
	}

	// 执行器领取
	rec = do(h, "POST", "/api/v1/analysis/executor/claim", execTok, ``, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	var claim struct {
		LeaseToken string          `json:"lease_token"`
		Version    int             `json:"version"`
		Payload    json.RawMessage `json:"payload"`
		Task       struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &claim)
	if claim.Task.ID != job.ID || claim.LeaseToken == "" {
		t.Fatalf("claim body: %s", rec.Body.String())
	}
	if strings.Contains(string(claim.Payload), "秘密备注") || strings.Contains(string(claim.Payload), "positions") {
		t.Fatalf("载荷泄露: %s", claim.Payload)
	}
	// 再领取：并发 1 → 204
	if rec = do(h, "POST", "/api/v1/analysis/executor/claim", execTok, ``, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("并发 1 应 204: %d", rec.Code)
	}
	// payload 重读需要正确租约头
	if rec = do(h, "GET", "/api/v1/analysis/executor/tasks/"+job.ID+"/payload", execTok, "", map[string]string{"X-Lease-Token": "wrong"}); rec.Code != http.StatusConflict {
		t.Fatalf("错误租约读载荷应 409: %d", rec.Code)
	}
	if rec = do(h, "GET", "/api/v1/analysis/executor/tasks/"+job.ID+"/payload", execTok, "", map[string]string{"X-Lease-Token": claim.LeaseToken}); rec.Code != http.StatusOK {
		t.Fatalf("正确租约读载荷应 200: %d", rec.Code)
	}
	// 管理端在完成前读报告 → 409 report_not_ready
	if rec = do(h, "GET", "/api/v1/analysis/reports/"+job.ID, adminTok, "", nil); rec.Code != http.StatusConflict {
		t.Fatalf("未完成读报告应 409: %d", rec.Code)
	}

	report := `"report":{"summary":"s","detail":"d","stance":"neutral","sources":[{"name":"x","as_of":"2026-09-11"}],"invalidation":"i","insufficient_data":false}`
	// 未知字段 → 400
	rec = do(h, "POST", "/api/v1/analysis/executor/complete", execTok,
		`{"task_id":"`+job.ID+`","lease_token":"`+claim.LeaseToken+`","version":`+itoa(claim.Version)+`,"schema_version":1,"order":{"qty":1},`+report+`}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知字段应 400: %d %s", rec.Code, rec.Body.String())
	}
	// 错误租约 → 409 lease_stale
	rec = do(h, "POST", "/api/v1/analysis/executor/complete", execTok,
		`{"task_id":"`+job.ID+`","lease_token":"deadbeefdeadbeef","version":`+itoa(claim.Version)+`,"schema_version":1,`+report+`}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "lease_stale") {
		t.Fatalf("错误租约应 409 lease_stale: %d %s", rec.Code, rec.Body.String())
	}
	// 报告缺来源 → 422
	rec = do(h, "POST", "/api/v1/analysis/executor/complete", execTok,
		`{"task_id":"`+job.ID+`","lease_token":"`+claim.LeaseToken+`","version":`+itoa(claim.Version)+`,"schema_version":1,"report":{"summary":"s","detail":"d","stance":"neutral","insufficient_data":false}}`, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺来源应 422: %d %s", rec.Code, rec.Body.String())
	}
	// 超大 → 413
	rec = do(h, "POST", "/api/v1/analysis/executor/complete", execTok,
		`{"task_id":"`+job.ID+`","lease_token":"`+claim.LeaseToken+`","version":`+itoa(claim.Version)+`,"schema_version":1,"report":{"summary":"s","detail":"`+strings.Repeat("x", analysis.MaxResultBytes+1)+`","stance":"neutral","sources":[{"name":"x"}],"invalidation":"i","insufficient_data":false}}`, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大应 413: %d", rec.Code)
	}
	// 正确完成 → 200
	good := `{"task_id":"` + job.ID + `","lease_token":"` + claim.LeaseToken + `","version":` + itoa(claim.Version) + `,"schema_version":1,` + report + `}`
	if rec = do(h, "POST", "/api/v1/analysis/executor/complete", execTok, good, nil); rec.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", rec.Code, rec.Body.String())
	}
	// 幂等重放 → 200
	if rec = do(h, "POST", "/api/v1/analysis/executor/complete", execTok, good, nil); rec.Code != http.StatusOK {
		t.Fatalf("幂等重放应 200: %d %s", rec.Code, rec.Body.String())
	}
	// 管理端读报告
	rec = do(h, "GET", "/api/v1/analysis/reports/"+job.ID, adminTok, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"summary":"s"`) {
		t.Fatalf("report: %d %s", rec.Code, rec.Body.String())
	}
	// 任务列表含出站计数，且不泄露租约
	rec = do(h, "GET", "/api/v1/analysis/tasks", adminTok, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outbox_pending":1`) || strings.Contains(rec.Body.String(), claim.LeaseToken) {
		t.Fatalf("tasks: %d %s", rec.Code, rec.Body.String())
	}
}

// R2 回归（Codex 评审 78b645c）：轮换 executor token 后，新凭据不得完成旧租约
// （HTTP 409 lease_stale）；启动撤销把该任务放回 queued（attempt 保留），新凭据
// 可重新领取并完成。
func TestExecutorTokenRotationInvalidatesOldLease(t *testing.T) {
	st := openTestStore(t)
	old, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "codex-local", Token: execTok})
	if _, err := an.CreateDailyReport(context.Background(), "US.AAPL", 0, nil, "opend_offline"); err != nil {
		t.Fatal(err)
	}
	rec := do(old.Handler(), "POST", "/api/v1/analysis/executor/claim", execTok, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	var claim analysis.ClaimResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &claim); err != nil {
		t.Fatal(err)
	}
	const rotatedTok = "rotated-token-cccccccccccccccccccc"
	rotated := New(old.log, old.rules, old.portfolio, an, st, adminTok, ExecutorAuth{ID: "codex-local", Token: rotatedTok})
	body, _ := json.Marshal(analysis.CompleteRequest{TaskID: claim.Task.ID, LeaseToken: claim.LeaseToken, Version: claim.Version, SchemaVersion: 1,
		Report: analysis.Report{Summary: "s", Detail: "d", Stance: "neutral", InsufficientData: true}})
	// 旧 token 在新服务上 401
	if rec = do(rotated.Handler(), "POST", "/api/v1/analysis/executor/complete", execTok, string(body), nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("旧 token 应 401: %d", rec.Code)
	}
	// 新 token 用旧租约完成 → 409 lease_stale（未启动撤销时也必须拒绝）
	rec = do(rotated.Handler(), "POST", "/api/v1/analysis/executor/complete", rotatedTok, string(body), nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "lease_stale") {
		t.Fatalf("新凭据完成旧租约应 409 lease_stale: %d %s", rec.Code, rec.Body.String())
	}
	// 新 token 读旧租约载荷 → 409
	if rec = do(rotated.Handler(), "GET", "/api/v1/analysis/executor/tasks/"+claim.Task.ID+"/payload", rotatedTok, "", map[string]string{"X-Lease-Token": claim.LeaseToken}); rec.Code != http.StatusConflict {
		t.Fatalf("新凭据读旧租约载荷应 409: %d", rec.Code)
	}
	// 启动撤销：旧租约回 queued，新凭据可再领（attempt 2）并完成
	if n, err := an.RevokeForeignLeases(context.Background(), rotated.Executor()); err != nil || n != 1 {
		t.Fatalf("revoke: %d %v", n, err)
	}
	rec = do(rotated.Handler(), "POST", "/api/v1/analysis/executor/claim", rotatedTok, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("新凭据再领取: %d %s", rec.Code, rec.Body.String())
	}
	var claim2 analysis.ClaimResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &claim2)
	if claim2.Task.Attempt != 2 || claim2.LeaseToken == claim.LeaseToken {
		t.Fatalf("再领取应 attempt=2 且新租约: %+v", claim2.Task)
	}
	body2, _ := json.Marshal(analysis.CompleteRequest{TaskID: claim2.Task.ID, LeaseToken: claim2.LeaseToken, Version: claim2.Version, SchemaVersion: 1,
		Report: analysis.Report{Summary: "s", Detail: "d", Stance: "neutral", InsufficientData: true}})
	if rec = do(rotated.Handler(), "POST", "/api/v1/analysis/executor/complete", rotatedTok, string(body2), nil); rec.Code != http.StatusOK {
		t.Fatalf("新租约完成应 200: %d %s", rec.Code, rec.Body.String())
	}
}

func itoa(i int) string { return strconv.Itoa(i) }
