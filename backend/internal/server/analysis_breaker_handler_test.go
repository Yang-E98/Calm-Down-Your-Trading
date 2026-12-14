package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// 验收（BRIEF-20261207 v2 §2.1-E / Codex 复审修正）：
//   - 未知 error_kind 返回 400；
//   - auth_expired 触发熔断，后续 claim 返回 204，GET /tasks 可见暂停状态；
//   - executor token 调用 POST /api/v1/analysis/resume 返回 401；
//   - 管理 token 调用 POST /api/v1/analysis/resume 解除熔断且不清零当日计数。
func TestAnalysisBreakerHTTPRoutes(t *testing.T) {
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "sm-exec", Token: execTok})
	h := srv.Handler()

	// 创建两条任务
	for i := 0; i < 2; i++ {
		rec := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_report","code":"US.AAPL"}`, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create #%d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// 领取第 1 条
	rec := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim 1: %d %s", rec.Code, rec.Body.String())
	}
	var claimed struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
		LeaseToken string `json:"lease_token"`
		Version    int    `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil {
		t.Fatal(err)
	}

	// 未知 error_kind 必须 400
	badBody := fmt.Sprintf(`{"task_id":%q,"lease_token":%q,"version":%d,"error":"x","error_kind":"made_up"}`,
		claimed.Task.ID, claimed.LeaseToken, claimed.Version)
	if r := do(h, "POST", "/api/v1/analysis/executor/fail", execTok, badBody, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("未知 error_kind 应 400, got %d %s", r.Code, r.Body.String())
	}
	// 未知 JSON 字段必须 400
	unkField := fmt.Sprintf(`{"task_id":%q,"lease_token":%q,"version":%d,"error":"x","extra":1}`,
		claimed.Task.ID, claimed.LeaseToken, claimed.Version)
	if r := do(h, "POST", "/api/v1/analysis/executor/fail", execTok, unkField, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("未知字段应 400, got %d", r.Code)
	}
	// 回归 F3：尾随第二个 JSON 或垃圾文本必须在修改任何状态前返回 400
	trailingFail := fmt.Sprintf(`{"task_id":%q,"lease_token":%q,"version":%d,"error":"x","error_kind":"auth_expired"} {"error_kind":"made_up"}`,
		claimed.Task.ID, claimed.LeaseToken, claimed.Version)
	if r := do(h, "POST", "/api/v1/analysis/executor/fail", execTok, trailingFail, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("尾随第二个 JSON 应 400, got %d %s", r.Code, r.Body.String())
	}
	// 上述非法请求不得触发熔断
	if tRec := do(h, "GET", "/api/v1/analysis/tasks", adminTok, "", nil); strings.Contains(tRec.Body.String(), `"paused":true`) {
		t.Fatalf("非法尾随 JSON 请求不得修改熔断状态: %s", tRec.Body.String())
	}

	// 上报 auth_expired 触发熔断
	authFail := fmt.Sprintf(`{"task_id":%q,"lease_token":%q,"version":%d,"error":"login expired","error_kind":"auth_expired"}`,
		claimed.Task.ID, claimed.LeaseToken, claimed.Version)
	if r := do(h, "POST", "/api/v1/analysis/executor/fail", execTok, authFail, nil); r.Code != http.StatusOK {
		t.Fatalf("fail auth_expired: %d %s", r.Code, r.Body.String())
	}
	// 熔断期间再 claim 应 204
	if r := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, "", nil); r.Code != http.StatusNoContent {
		t.Fatalf("熔断期间 claim 应 204, got %d", r.Code)
	}
	// GET /api/v1/analysis/tasks 应暴露暂停状态与已用计数 1
	tasksRec := do(h, "GET", "/api/v1/analysis/tasks", adminTok, "", nil)
	if tasksRec.Code != http.StatusOK || !strings.Contains(tasksRec.Body.String(), `"paused":true`) ||
		!strings.Contains(tasksRec.Body.String(), `"pause_reason":"auth_expired"`) ||
		!strings.Contains(tasksRec.Body.String(), `"daily_claims_used":1`) {
		t.Fatalf("tasks 应含熔断状态与计数: %d %s", tasksRec.Code, tasksRec.Body.String())
	}

	// executor token 无权恢复
	if r := do(h, "POST", "/api/v1/analysis/resume", execTok, `{"reason":"self"}`, nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("executor token 调用 resume 应 401, got %d", r.Code)
	}
	// 回归 F3：resume 尾随垃圾文本应 400 且不得解除熔断；合法空白允许通过
	if r := do(h, "POST", "/api/v1/analysis/resume", adminTok, `{"reason":"ok"} trailing-garbage`, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("resume 尾随垃圾应 400, got %d %s", r.Code, r.Body.String())
	}
	if tRec := do(h, "GET", "/api/v1/analysis/tasks", adminTok, "", nil); !strings.Contains(tRec.Body.String(), `"paused":true`) {
		t.Fatalf("非法 resume 请求不得解除熔断: %s", tRec.Body.String())
	}
	// 管理员恢复（含合法尾随空白）：解除熔断但不清零当日计数
	resRec := do(h, "POST", "/api/v1/analysis/resume", adminTok, "  {\"reason\":\"re-authenticated\"} \n\t ", nil)
	if resRec.Code != http.StatusOK || !strings.Contains(resRec.Body.String(), `"paused":false`) ||
		!strings.Contains(resRec.Body.String(), `"daily_claims_used":1`) {
		t.Fatalf("admin resume 异常: %d %s", resRec.Code, resRec.Body.String())
	}
	// 恢复后可领取第 2 条
	if r := do(h, "POST", "/api/v1/analysis/executor/claim", execTok, "", nil); r.Code != http.StatusOK {
		t.Fatalf("resume 后应可领取第 2 条, got %d %s", r.Code, r.Body.String())
	}
}
