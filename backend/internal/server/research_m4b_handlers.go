package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// SetSettlementSource 注入 M4B 预测到期结算市场数据源（生产默认使用本机只读 OpenD；测试可注入确定性桩）。
func (s *Server) SetSettlementSource(src analysis.SettlementMarketSource) {
	s.mu.Lock()
	s.settlementSrc = src
	s.mu.Unlock()
}

func (s *Server) getSettlementSource() analysis.SettlementMarketSource {
	s.mu.RLock()
	override := s.settlementSrc
	cli := s.opend
	s.mu.RUnlock()
	if override != nil {
		return override
	}
	if cli == nil {
		return nil
	}
	return analysis.OpenDSettlementSource{Client: cli}
}

// handleAnalysisRollbackM4B 执行 M4B→M4A/M3 协调回滚前维护动作（D4c）：
// 原子终止所有未完成的 schema_version >= 2 或 kind = "closing_eval" 任务并清零 lease_token，
// 防止旧二进制恢复运行后发生死任务卡死或跨版本迟到回传。
func (s *Server) handleAnalysisRollbackM4B(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, requestBodyLimit+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(raw) > requestBodyLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request too large"})
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := strictJSON(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
			return
		}
	}
	terminated, err := s.analysis.TerminateOpenM4BJobs(r.Context(), body.Reason)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	// 同时将默认 baseline schema 版本切回 v1（M3/M4A 兼容态）
	_ = s.analysis.SetDefaultBaselineSchemaVersion(analysis.SchemaVersion)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                        true,
		"terminated_m4b_open_jobs":  terminated,
		"baseline_schema_version":   s.analysis.DefaultBaselineSchemaVersion(),
	})
}

// handleSettleEvaluations 手动触发一次到期预测确定性结算并返回最新评分卡。
func (s *Server) handleSettleEvaluations(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, requestBodyLimit+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(raw) > requestBodyLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request too large"})
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var empty struct{}
		if err := strictJSON(raw, &empty); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
			return
		}
	}
	sum, err := s.analysis.SettleDueForecasts(r.Context(), s.getSettlementSource())
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	cards, err := s.analysis.Scorecard(r.Context(), store.SettlementSpecUSRTHCloseV1)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settlement_summary": sum,
		"scorecards":         cards,
	})
}

// handleResearchScorecard 返回按期限与结算规约分组的 Murphy (1973) 精确分组 Brier 分解与 N_eff 评分卡。
func (s *Server) handleResearchScorecard(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	spec := strings.TrimSpace(r.URL.Query().Get("settlement_spec_version"))
	cards, err := s.analysis.Scorecard(r.Context(), spec)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settlement_spec_version": store.SettlementSpecUSRTHCloseV1,
		"cohorts":                 cards,
	})
}

// handleResearchForecasts 返回预测登记与结算明细列表（支持 status 与 code 过滤）。
func (s *Server) handleResearchForecasts(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	limit := parsePositiveLimit(r.URL.Query().Get("limit"), 100, 500)
	items, err := s.analysis.Store().ListResearchForecastsWithEval(r.Context(), status, code, limit)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	if items == nil {
		items = []store.ResearchForecastWithEval{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleResearchTheses 返回持仓论点与事前验尸记录列表。
func (s *Server) handleResearchTheses(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parsePositiveLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.analysis.Store().ListResearchTheses(r.Context(), status, limit)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	if items == nil {
		items = []store.ResearchThesis{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleInvalidateThesis 标记论点失效（不撤回任何已开出 Forecast，D3/R-D1），并可选建立后续恢复观察论点。
func (s *Server) handleInvalidateThesis(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	raw, err := io.ReadAll(io.LimitReader(r.Body, requestBodyLimit+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(raw) > requestBodyLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request too large"})
		return
	}
	var body struct {
		Reason         string `json:"reason"`
		RecoveryThesis *struct {
			Code                  string `json:"code"`
			ThesisSummary         string `json:"thesis_summary"`
			BullCase              string `json:"bull_case"`
			BearPremortem         string `json:"bear_premortem"`
			InvalidationCondition string `json:"invalidation_condition"`
		} `json:"recovery_thesis"`
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason 为必填"})
		return
	}
	if err := strictJSON(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	invThesis, err := s.analysis.Store().InvalidateResearchThesis(r.Context(), id, body.Reason)
	if err != nil {
		if errors.Is(err, store.ErrResearchNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "error_code": "not_found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	resp := map[string]any{"ok": true, "invalidated_thesis": invThesis}
	if body.RecoveryThesis != nil {
		code, cerr := analysis.ValidateCode(body.RecoveryThesis.Code)
		if cerr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": cerr.Error()})
			return
		}
		newID, uerr := analysis.NewUUID()
		if uerr != nil {
			writeAnalysisErr(w, uerr)
			return
		}
		rec, err := s.analysis.Store().CreateRecoveryThesis(r.Context(), store.ResearchThesis{
			ID:                    newID,
			Market:                "US",
			Code:                  code,
			ThesisSummary:         body.RecoveryThesis.ThesisSummary,
			BullCase:              body.RecoveryThesis.BullCase,
			BearPremortem:         body.RecoveryThesis.BearPremortem,
			InvalidationCondition: body.RecoveryThesis.InvalidationCondition,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		resp["recovery_thesis"] = rec
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleResearchLessons 返回复盘经验列表（区分 episodic / candidate_unvalidated / approved_heuristic）。
func (s *Server) handleResearchLessons(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("governance_status"))
	limit := parsePositiveLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.analysis.Store().ListResearchLessons(r.Context(), status, limit)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	if items == nil {
		items = []store.ResearchLesson{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleApproveLesson 执行人工确认与样本外留出集门禁（D5：仅管理 Bearer，executor token 在此 401）。
func (s *Server) handleApproveLesson(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	raw, err := io.ReadAll(io.LimitReader(r.Body, requestBodyLimit+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(raw) > requestBodyLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request too large"})
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := strictJSON(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
			return
		}
	}
	lesson, err := s.analysis.ApproveLesson(r.Context(), id, body.Note)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrResearchNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "error_code": "not_found"})
		case errors.Is(err, store.ErrHoldoutGate):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "holdout_gate_blocked"})
		default:
			writeAnalysisErr(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, lesson)
}

func parsePositiveLimit(raw string, def, max int) int {
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}
