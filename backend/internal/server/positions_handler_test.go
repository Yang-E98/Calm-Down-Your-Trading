package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 降级状态 → HTTP 503 + 错误码 + 候选列表（Brief v5 响应契约）。
// 首次离线启动（无 broker、空目录）应返回 account_identity_unavailable。
func TestPositionsIdentityUnavailable503(t *testing.T) {
	st := openTestStore(t)
	srv, _ := newTestServer(t, st)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/positions", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应返回 503，got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		ErrorCode  string `json:"error_code"`
		MessageZH  string `json:"message_zh"`
		Candidates []any  `json:"candidates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ErrorCode != "account_identity_unavailable" {
		t.Errorf("错误码应为 account_identity_unavailable: %+v", body)
	}
	if body.MessageZH == "" {
		t.Error("降级响应必须携带中文提示（双语契约）")
	}
	if body.Candidates == nil || len(body.Candidates) != 0 {
		t.Errorf("首次离线启动候选列表必须为空数组: %+v", body.Candidates)
	}
}
