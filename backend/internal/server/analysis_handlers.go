package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

type marketCollector interface {
	Collect(ctx context.Context, rawCodes []string) *market.Snapshot
}

type watchlistMarketCollector interface {
	CollectWatchlist(ctx context.Context, rawCodes []string) *market.Snapshot
}

// SetMarketCollector 注入 M3 外部公开数据采集器（生产用 market.NewCollector，测试可注入假实现）。
func (s *Server) SetMarketCollector(mc marketCollector) {
	s.mu.Lock()
	s.market = mc
	s.mu.Unlock()
}

func (s *Server) getMarket() marketCollector {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.market
}

// ConfigureMarket 启用默认 M3+M4A+M5 外部公开市场数据采集器与异步 RTH 分档资金流预热器。
func (s *Server) ConfigureMarket() {
	mc := market.NewCollector(s.log, func() market.BenchmarkProvider {
		cli := s.getOpenD()
		if cli == nil {
			return nil
		}
		return cli
	})
	if s.store != nil {
		mc.SetCacheStore(s.store)
		ref := market.NewCapitalFlowRefresher(s.log, s.store, func() market.CapitalFlowProvider {
			cli := s.getOpenD()
			if cli == nil {
				return nil
			}
			return cli
		})
		ref.SetHeldCodesContextProvider(s.prewarmHeldWatchlistCodes)
		ref.SetHistoryPrewarmer(mc.PrewarmWatchlistData)
		s.mu.Lock()
		s.flowRefresher = ref
		s.mu.Unlock()
	}
	s.SetMarketCollector(mc)
}

// StartBackgroundRefresher 启动 M5 异步单飞 RTH 分档资金流刷新循环（每 15 分钟一轮，绝不阻塞同步请求）。
func (s *Server) StartBackgroundRefresher(ctx context.Context) {
	s.mu.RLock()
	ref := s.flowRefresher
	s.mu.RUnlock()
	if ref == nil {
		return
	}
	go ref.RunLoop(ctx, 15*time.Minute)
}

// Phase 3A 分析路由（BRIEF-20260910 v2，用户批准范围 2026-09-11 21:10 +08）。
//
// 管理端（管理 token）：创建 daily_report、看任务元数据、读已完成报告。
// 执行器端（executor token）：claim / payload / complete / fail。
// 旧 pending/result/results：410，旧无围栏消费者退役。
//
// 请求体一律先限流再解析（结果 256 KiB + 少量头部余量）。

const (
	requestBodyLimit       = 8 << 10
	completeBodyLimit      = analysis.MaxResultBytes + 64<<10
	quoteFetchTimeout      = 3 * time.Second
	baselineTotalBudget    = 25 * time.Second // D2：整条创建请求总预算（< WriteTimeout 30s）
	baselineMaxCollectCap  = 15 * time.Second // D2：Collect 子预算上限
	baselineWriteReserve   = 3 * time.Second  // D2：留给落盘、SQLite 短事务与 HTTP 响应的硬余量
	baselineMinCollectTime = 2 * time.Second  // D2：剩余预算不足 2s 直接降级跳过外网抓取
)

// handleGone 是退役接口的统一 410 响应，带迁移提示。
func handleGone(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Sunset", "Fri, 11 Sep 2026 00:00:00 GMT")
	writeJSON(w, http.StatusGone, map[string]string{
		"error": "retired in Phase 3A: use POST /api/v1/analysis/executor/claim + /complete (executor token) " +
			"or GET /api/v1/analysis/tasks + /reports/{id} (admin token)",
		"error_code": "analysis_legacy_retired",
	})
}

func (s *Server) analysisReady(w http.ResponseWriter) bool {
	if s.analysis == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "analysis service 未启动"})
		return false
	}
	return true
}

// writeAnalysisErr 把服务层错误映射为 HTTP 语义（幂等/冲突/失效/期限/忙）。
func writeAnalysisErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrAnalysisBusy):
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "error_code": "analysis_busy"})
	case errors.Is(err, store.ErrAnalysisNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "error_code": "not_found"})
	case errors.Is(err, store.ErrAnalysisStale):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "lease_stale"})
	case errors.Is(err, store.ErrAnalysisDeadline):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "deadline_passed"})
	case errors.Is(err, store.ErrAnalysisConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "content_conflict"})
	case errors.Is(err, store.ErrAnalysisDuplicate):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "duplicate"})
	case errors.Is(err, analysis.ErrTooLarge):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error(), "error_code": "too_large"})
	case errors.Is(err, analysis.ErrM5RolledBack):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "m5_rolled_back"})
	case errors.Is(err, analysis.ErrReportNotReady):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "error_code": "report_not_ready"})
	case errors.Is(err, analysis.ErrDigestMismatch):
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error(), "error_code": "storage_error"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

// ---- 管理端 ----

// handleAnalysisRequest 创建一条 daily_report（单股公开行情）或 daily_baseline（M2 真实组合白名单）。
func (s *Server) handleAnalysisRequest(w http.ResponseWriter, r *http.Request) {
	// F5：入口即记录起始时刻，后续读取请求体、校验、前置查重、Build、Collect、落盘共享同一总预算
	entryTime := time.Now()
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
	// 先解析 kind 并拒绝尾随垃圾/多值 JSON
	var kindProbe struct {
		Kind string `json:"kind"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&kindProbe); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: trailing data"})
		return
	}
	if kindProbe.Kind == "" {
		kindProbe.Kind = analysis.KindDailyReport
	}

	var body struct {
		Kind            string `json:"kind"`
		Code            string `json:"code"`
		TradingDate     string `json:"trading_date"`
		DeadlineMinutes int    `json:"deadline_minutes"`
		SchemaVersion   int    `json:"schema_version"`
	}
	if kindProbe.Kind == analysis.KindDailyReport {
		// 历史例外（Phase 3A TestAnalysisEndToEndHTTP）：daily_report 忽略并剥离额外字段
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
			return
		}
		body.Kind = analysis.KindDailyReport
	} else {
		// F3：新增 daily_baseline 及其他 kind 一律 strictJSON 拒绝未知字段（先于 Build/写入）
		if err := strictJSON(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
			return
		}
	}
	switch body.Kind {
	case analysis.KindDailyReport:
		if body.TradingDate != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "daily_report 不支持 trading_date"})
			return
		}
		code, err := analysis.ValidateCode(body.Code)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		quote, reason := s.publicQuote(r.Context(), code)
		job, err := s.analysis.CreateDailyReport(r.Context(), code, time.Duration(body.DeadlineMinutes)*time.Minute, quote, reason)
		if err != nil {
			if errors.Is(err, store.ErrAnalysisBusy) || errors.Is(err, store.ErrAnalysisDuplicate) || errors.Is(err, analysis.ErrTooLarge) {
				writeAnalysisErr(w, err)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, job)

	case analysis.KindDailyBaseline:
		// F5 / D2：从 handler 入口 entryTime 起算总预算（默认 25s，低于 WriteTimeout 30s 与客户端 35s），
		// 后续查重、Build、Collect、落盘共享同一 reqCtx/reqDeadline，避免慢读 body + 慢 Build 挤爆 WriteTimeout。
		totalBudget, maxCollectCap, writeReserve, minCollect := s.baselineBudgets()
		reqDeadline := entryTime.Add(totalBudget)
		reqCtx, reqCancel := context.WithDeadline(r.Context(), reqDeadline)
		defer reqCancel()

		if body.Code != "" && body.Code != analysis.BaselineCode {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "daily_baseline 的 code 须省略或为 US.PORTFOLIO",
			})
			return
		}
		td, err := analysis.ValidateTradingDate(body.TradingDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if body.SchemaVersion != 0 &&
			body.SchemaVersion != analysis.SchemaVersion &&
			body.SchemaVersion != analysis.SchemaVersionV2 &&
			body.SchemaVersion != analysis.SchemaVersionV3 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "schema_version 必须为 1、2 或 3"})
			return
		}
		effectiveSchema := body.SchemaVersion
		if effectiveSchema == 0 {
			effectiveSchema = s.analysis.DefaultBaselineSchemaVersion()
		}
		var (
			v3Epoch       uint64
			v3AbortCtx    = reqCtx
			v3AbortCancel context.CancelFunc
			v3Unreg       = func() {}
		)
		if effectiveSchema == analysis.SchemaVersionV3 {
			v3AbortCtx, v3AbortCancel = context.WithCancel(reqCtx)
			defer v3AbortCancel()
			v3Epoch, v3Unreg, err = s.analysis.BeginBaselineV3Request(v3AbortCancel)
			if err != nil {
				writeAnalysisErr(w, err)
				return
			}
			defer v3Unreg()
		}
		if r.Context().Err() != nil {
			return
		}
		if reqCtx.Err() != nil {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "request budget exhausted before preflight", "error_code": "request_timeout"})
			return
		}
		// R2 前置查重：使用同一 reqCtx，在调用有 30s 节流的 research.Build 之前快速返回 409 duplicate
		if td != "" {
			exists, err := s.analysis.HasDailyBaseline(reqCtx, td)
			if err != nil {
				if r.Context().Err() != nil {
					return
				}
				if reqCtx.Err() != nil {
					writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "request budget exhausted during preflight", "error_code": "request_timeout"})
					return
				}
				writeAnalysisErr(w, err)
				return
			}
			if exists {
				writeAnalysisErr(w, store.ErrAnalysisDuplicate)
				return
			}
		}
		rb := s.getResearch()
		if rb == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "research service unavailable", "error_code": "research_unavailable"})
			return
		}

		rc, err := rb.Build(reqCtx)
		if err != nil {
			if r.Context().Err() != nil {
				return // 客户端已主动取消，绝不建任务
			}
			if reqCtx.Err() != nil {
				writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "request budget exhausted during research build", "error_code": "request_timeout"})
				return
			}
			code := "research_unavailable"
			var failure *research.Failure
			if errors.As(err, &failure) {
				code = failure.Code
			}
			status := http.StatusServiceUnavailable
			if code == "research_rate_limited" {
				status = http.StatusTooManyRequests
				w.Header().Set("Retry-After", "30")
			}
			writeJSON(w, status, map[string]string{"error": "research context unavailable", "error_code": code})
			return
		}
		if r.Context().Err() != nil {
			return
		}
		if reqCtx.Err() != nil || time.Now().After(reqDeadline) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "request budget exhausted after research build", "error_code": "request_timeout"})
			return
		}
		snap, err := analysis.ProjectBaselineContext(rc)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		var mkt *market.Snapshot
		if mc := s.getMarket(); mc != nil {
			codes := sortedBaselineCodes(snap.Items)
			if effectiveSchema == analysis.SchemaVersionV3 && s.store != nil {
				_ = s.store.EnsureDefaultWatchlistSeed(reqCtx)
				if wlItems, werr := s.store.ListWatchlistItems(reqCtx, false); werr == nil {
					codes = mergeM5WatchlistCollectCodes(codes, wlItems)
				}
			}
			rem := time.Until(reqDeadline) - writeReserve
			if rem > maxCollectCap {
				rem = maxCollectCap
			}
			if rem < minCollect {
				mkt = market.BudgetExhaustedSnapshot(time.Now().UTC(), codes)
			} else {
				cctx, ccancel := context.WithTimeout(v3AbortCtx, rem)
				if effectiveSchema == analysis.SchemaVersionV3 {
					if wmc, ok := mc.(watchlistMarketCollector); ok {
						mkt = wmc.CollectWatchlist(cctx, codes)
					} else {
						mkt = mc.Collect(cctx, codes)
					}
				} else {
					mkt = mc.Collect(cctx, codes)
				}
				ccancel()
			}
		}
		// 若父请求在采集期间被客户端取消或整体超时，绝不落盘或创建任务（防孤儿文件）
		if r.Context().Err() != nil {
			return
		}
		if effectiveSchema == analysis.SchemaVersionV3 && v3AbortCtx.Err() != nil && reqCtx.Err() == nil {
			writeAnalysisErr(w, analysis.ErrM5RolledBack)
			return
		}
		if reqCtx.Err() != nil || time.Now().After(reqDeadline) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "request deadline exceeded before persistence", "error_code": "request_timeout"})
			return
		}
		job, err := s.analysis.CreateDailyBaselineWithSchemaAndEpoch(reqCtx, td, time.Duration(body.DeadlineMinutes)*time.Minute, snap, mkt, effectiveSchema, v3Epoch)
		if err != nil {
			if errors.Is(err, store.ErrAnalysisBusy) ||
				errors.Is(err, store.ErrAnalysisDuplicate) ||
				errors.Is(err, analysis.ErrTooLarge) ||
				errors.Is(err, analysis.ErrM5RolledBack) {
				writeAnalysisErr(w, err)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, job)

	case analysis.KindClosingEval:
		if body.Code != "" && body.Code != analysis.BaselineCode {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "closing_eval 的 code 须省略或为 US.PORTFOLIO",
			})
			return
		}
		if body.SchemaVersion != 0 && body.SchemaVersion != analysis.SchemaVersionV2 {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "closing_eval 仅支持 schema_version=2",
			})
			return
		}
		job, err := s.analysis.CreateClosingEval(
			r.Context(),
			body.TradingDate,
			time.Duration(body.DeadlineMinutes)*time.Minute,
			s.getSettlementSource(),
		)
		if err != nil {
			if errors.Is(err, store.ErrAnalysisBusy) || errors.Is(err, store.ErrAnalysisDuplicate) || errors.Is(err, analysis.ErrTooLarge) {
				writeAnalysisErr(w, err)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, job)

	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":      "仅批准 daily_report、daily_baseline 与 closing_eval；其他 kind 不在批准范围内",
			"error_code": "kind_not_approved",
		})
	}
}

// publicQuoteSource 是公开报价所需的最小 OpenD 面：只读 GetBasicQot。
// *opend.Client 满足本接口。**不含 Subscribe**——分析路径不得新增订阅。
type publicQuoteSource interface {
	BasicQuotes(ctx context.Context, codes []string) ([]provider.Quote, error)
}

// publicQuote 在事务外取一条公开基础报价，规则（Codex 复审 PR #5 needs-fix 后）：
//
//   - 基础订阅额度是 Phase 2 触发环独占管理的共享资源（reconcile.go：对账、
//     一分钟持有窗、按 RemainQuota 截断）。分析侧若自行 Subscribe，会在持有窗内
//     占掉最后一个名额，让一条活跃规则变成 unmonitored——到价提醒优先级高于
//     可选的分析报价，所以这里**永不 Subscribe**。
//   - 只有当触发环报告该代码已是本连接**已确认监控**（规则 ∪ 持仓 desired-set
//     内且订阅成功）时才 GetBasicQot；否则不碰 OpenD，如实返回 `not_subscribed`，
//     模型据此写"资料不足"。
//   - OpenD 未连接 → `opend_offline`；触发环未注入（测试）或尚未完成首次对账 →
//     视为未订阅。
func (s *Server) publicQuote(ctx context.Context, code string) (*analysis.PublicQuote, string) {
	cli := s.getOpenD()
	if cli == nil {
		return nil, "opend_offline"
	}
	loop := s.getLoop()
	if loop == nil || loop.MonitorState(code) != "monitored" {
		return nil, "not_subscribed"
	}
	ctx, cancel := context.WithTimeout(ctx, quoteFetchTimeout)
	defer cancel()
	return fetchPublicQuote(ctx, s.log, cli, code)
}

// fetchPublicQuote 只读已订阅标的的基础报价；任何错误 → quote_error，返回集不含
// 该代码 → not_subscribed；不发明价格。调用方必须先确认该代码已被触发环订阅。
func fetchPublicQuote(ctx context.Context, log *slog.Logger, src publicQuoteSource, code string) (*analysis.PublicQuote, string) {
	quotes, err := src.BasicQuotes(ctx, []string{code})
	if err != nil {
		if log != nil {
			log.Info("analysis: 公开报价不可用，任务照常创建", "code", code, "err", err)
		}
		return nil, "quote_error"
	}
	for _, q := range quotes {
		if q.Code == code {
			return &analysis.PublicQuote{
				CurPrice:        q.CurPrice.String(),
				QuoteAsOf:       q.QuoteAsOf,
				QuoteTimeSource: q.QuoteTimeSource,
				Suspended:       q.Suspended,
			}, ""
		}
	}
	return nil, "not_subscribed"
}

func (s *Server) handleAnalysisTasks(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	list, err := s.analysis.List(r.Context(), 100)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	pending, sending, blocked, _ := s.analysis.Store().AnalysisOutboxOpenCount(r.Context())
	execState, _ := s.analysis.ExecutorState(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"items":            list,
		"outbox_pending":   pending,
		"outbox_sending":   sending,
		"outbox_blocked":   blocked,
		"executor_enabled": s.executorEnabled,
		"executor_state":   execState,
	})
}

// handleAnalysisResume 供管理端显式解除熔断（位于 /analysis/executor/ 前缀外，
// 仅接受管理 Bearer，拒绝 executor token；解除不重置当日领取计数）。
func (s *Server) handleAnalysisResume(w http.ResponseWriter, r *http.Request) {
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
	if err := s.analysis.ResumeExecutor(r.Context(), body.Reason); err != nil {
		writeAnalysisErr(w, err)
		return
	}
	st, err := s.analysis.ExecutorState(r.Context())
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "executor_state": st})
}

func (s *Server) handleAnalysisTask(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	job, err := s.analysis.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleAnalysisReport(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	view, err := s.analysis.Report(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// ---- 执行器端 ----

func (s *Server) handleExecutorClaim(w http.ResponseWriter, r *http.Request) {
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
	var caps *analysis.ClaimRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		var req analysis.ClaimRequest
		if err := strictJSON(raw, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
			return
		}
		if _, _, err := analysis.NormalizeClaimCaps(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		caps = &req
	}
	resp, err := s.analysis.ClaimWithCaps(r.Context(), s.executor, caps)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	if resp == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExecutorPayload(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	lease := r.Header.Get("X-Lease-Token")
	if lease == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 X-Lease-Token"})
		return
	}
	raw, err := s.analysis.PayloadFor(r.Context(), r.PathValue("id"), s.executor, lease)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

func (s *Server) handleExecutorComplete(w http.ResponseWriter, r *http.Request) {
	if !s.analysisReady(w) {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, completeBodyLimit+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(raw) > completeBodyLimit {
		writeAnalysisErr(w, analysis.ErrTooLarge)
		return
	}
	var req analysis.CompleteRequest
	if err := strictJSON(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	job, err := s.analysis.Complete(r.Context(), s.executor, req)
	if err != nil {
		if errors.Is(err, store.ErrAnalysisBusy) || errors.Is(err, store.ErrAnalysisStale) ||
			errors.Is(err, store.ErrAnalysisDeadline) || errors.Is(err, store.ErrAnalysisConflict) ||
			errors.Is(err, store.ErrAnalysisNotFound) || errors.Is(err, analysis.ErrTooLarge) {
			writeAnalysisErr(w, err)
			return
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "error_code": "report_invalid"})
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleExecutorFail(w http.ResponseWriter, r *http.Request) {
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
	var req analysis.FailRequest
	if err := strictJSON(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := s.analysis.Fail(r.Context(), s.executor, req); err != nil {
		if errors.Is(err, store.ErrAnalysisBusy) || errors.Is(err, store.ErrAnalysisStale) {
			writeAnalysisErr(w, err)
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// strictJSON：未知字段与尾随数据均拒绝（执行器/管理端不得夹带 schema 外字段或第二个 JSON 值）。
func strictJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

func (s *Server) baselineBudgets() (total, maxCollect, writeReserve, minCollect time.Duration) {
	s.mu.RLock()
	cfg := s.baselineBudgetCfg
	s.mu.RUnlock()
	if cfg != nil {
		return cfg.total, cfg.maxCollect, cfg.writeReserve, cfg.minCollect
	}
	return baselineTotalBudget, baselineMaxCollectCap, baselineWriteReserve, baselineMinCollectTime
}

// sortedBaselineCodes 按组合权重（优先）或绝对市值降序提取持仓代码，
// 确保超出 12 只上限时优先查询核心持仓，顺序确定可复现。
func sortedBaselineCodes(items []analysis.BaselineItem) []string {
	type weighted struct {
		code string
		w    int64
	}
	arr := make([]weighted, 0, len(items))
	for _, it := range items {
		var score int64
		if it.PortfolioWeight != nil {
			score = int64(*it.PortfolioWeight)
		} else if it.MarketValue != nil {
			score = int64(*it.MarketValue)
		}
		if score < 0 {
			score = -score
		}
		arr = append(arr, weighted{code: it.Code, w: score})
	}
	sort.SliceStable(arr, func(i, j int) bool {
		if arr[i].w != arr[j].w {
			return arr[i].w > arr[j].w
		}
		return arr[i].code < arr[j].code
	})
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		out = append(out, x.code)
	}
	return out
}

// mergeM5WatchlistCollectCodes 直接复用 market.PrioritizeWatchlistUSItems（is_held -> pinned -> code，最多 25 只美股，剔除 SG.*）：
// 后台预热（CapitalFlowRefresher.RefreshOnce）与同步 v3 建单调用完全相同的并集与排序函数（回应 F5）。
func mergeM5WatchlistCollectCodes(heldCodes []string, wlItems []store.WatchlistItem) []string {
	heldSet := make(map[string]bool, len(heldCodes))
	for _, c := range heldCodes {
		u := strings.ToUpper(strings.TrimSpace(c))
		if strings.HasPrefix(u, "US.") {
			heldSet[u] = true
		}
	}
	included, _ := market.PrioritizeWatchlistUSItems(wlItems, heldSet)
	out := make([]string, 0, len(included))
	for _, it := range included {
		out = append(out, it.Code)
	}
	return out
}
