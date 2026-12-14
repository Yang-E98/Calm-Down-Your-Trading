// Package server 提供给 Android App 的 REST API。
//
// 安全模型：不暴露公网。App 与后端通过 Tailscale 组网，
// 监听地址配置为 tailscale IP（或开发期 127.0.0.1）。
package server

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/portfolio"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/trigger"
)

type Server struct {
	log       *slog.Logger
	rules     *rules.Engine
	portfolio *portfolio.Service
	analysis  *analysis.Service // Phase 3A 任务权威服务；nil 时分析路由返回 503
	store     *store.Store      // 规则的权威源；nil 仅允许出现在单元测试中
	authToken string            // 管理 Bearer；为空则关闭管理鉴权（仅限本机开发）

	// 执行器凭据（Brief v2 §5「数据、权限与展示」）：独立于管理 token。
	// executorEnabled 只有在 token 非空且 != authToken 时为 true。
	// executor 是绑定到任务行的身份（ID + 凭据指纹）；轮换 token → 指纹变 →
	// 旧租约在新身份下不可完成（Codex 评审 R2）。
	executorToken   string
	executor        analysis.Executor
	executorEnabled bool

	mu                sync.RWMutex
	opend             *opend.Client // 可能为 nil（OpenD 未启动/断线中），由守护循环更新
	loop              *trigger.Loop
	research          researchBuilder
	market            marketCollector
	flowRefresher     *market.CapitalFlowRefresher
	watchlistQuoteSrc  WatchlistQuoteSource
	watchlistSyncSrc   WatchlistSyncSource
	researchAccount    string
	heldWeightsCache   map[string]string
	heldSnapshotAcctID string
	heldCodesAt        time.Time
	heldWeightsAt      time.Time
	heldAcctState      realAccountState
	heldResolvedAcctID string
	heldBlockedReason  string
	heldAcctObservedAt time.Time
	heldNextObsSeq     uint64 // 每次发起实盘账户观察时分配的单调递增序号
	heldAppliedObsSeq  uint64 // 已生效的最新实盘账户观察高水位序号（晚到的旧观察 seq <= applied 一律丢弃）
	heldAcctEpoch      uint64 // 活跃账户身份纪元（切换账户、解除阻断或进入阻断时递增）
	heldLastProbeAt    time.Time
	heldLastProbeGen   uint64
	nowFn              func() time.Time
	settlementSrc     analysis.SettlementMarketSource // 可选测试覆盖；生产环境默认走 getOpenD()
	opendGeneration   uint64

	// M3 D2 全链路预算（默认 25s/15s/3s/2s；测试可覆盖以便毫秒级验证超时与降级）
	baselineBudgetCfg *baselineBudgetConfig
}

type baselineBudgetConfig struct {
	total        time.Duration
	maxCollect   time.Duration
	writeReserve time.Duration
	minCollect   time.Duration
}

// ExecutorAuth 是执行器身份与凭据配置。
type ExecutorAuth struct {
	ID    string
	Token string
}

func New(log *slog.Logger, eng *rules.Engine, pf *portfolio.Service, an *analysis.Service, st *store.Store, authToken string, exec ExecutorAuth) *Server {
	s := &Server{log: log, rules: eng, portfolio: pf, analysis: an, store: st, authToken: authToken,
		executorToken: exec.Token}
	// 缺失、空值或与管理 token 相同均拒绝启用执行器接口（fail-closed）
	s.executorEnabled = exec.Token != "" && exec.ID != "" && exec.Token != authToken
	if s.executorEnabled {
		s.executor = analysis.NewExecutor(exec.ID, exec.Token)
	} else if log != nil {
		log.Warn("analysis.executor_token 未配置/与管理 token 相同，执行器接口已禁用（503）")
	}
	s.ConfigureResearch("")
	return s
}

// ExecutorEnabled 报告执行器接口是否启用（healthz 展示）。
func (s *Server) ExecutorEnabled() bool { return s.executorEnabled }

// Executor 返回当前执行器身份（ID + 凭据指纹；零值 = 未启用）。main 用它在
// 启动时撤销外来租约并驱动 inbox 导入。
func (s *Server) Executor() analysis.Executor { return s.executor }

// SetOpenD 由重连守护循环在连接建立/断开时调用。
func (s *Server) SetOpenD(c *opend.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opend = c
	s.opendGeneration++
}

func (s *Server) getOpenD() *opend.Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.opend
}

// SetLoop 由 main 在 Phase 2 触发环启动后注入；测试可不设（跳过额度检查）。
func (s *Server) SetLoop(l *trigger.Loop) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loop = l
}

func (s *Server) getLoop() *trigger.Loop {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loop
}

// 电脑端控制台：单页 Web UI，随二进制一起分发
//
//go:embed web/index.html
var webIndex []byte

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// GET /{$} 只匹配根路径，不吞掉其他路由
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(webIndex)
	})
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/v1/opend/state", s.handleOpenDState)
	mux.HandleFunc("GET /api/v1/positions", s.handlePositions)
	mux.HandleFunc("GET /api/v1/research/context", s.handleResearchContext)
	mux.HandleFunc("GET /api/v1/rules", s.handleListRules)
	mux.HandleFunc("POST /api/v1/rules", s.handleAddRule)
	mux.HandleFunc("GET /api/v1/trigger-events", s.handleListTriggerEvents)
	mux.HandleFunc("POST /api/v1/trigger-events/{id}/requeue", s.handleRequeueTriggerEvent)
	// Phase 3A：旧的无围栏消费者退役（410），管理端只看元数据/报告，执行器
	// 走独立凭据的四条路由。见 analysis_handlers.go。
	mux.HandleFunc("GET /api/v1/analysis/pending", handleGone)
	mux.HandleFunc("POST /api/v1/analysis/result", handleGone)
	mux.HandleFunc("GET /api/v1/analysis/results", handleGone)
	mux.HandleFunc("POST /api/v1/analysis/request", s.handleAnalysisRequest)
	mux.HandleFunc("POST /api/v1/analysis/resume", s.handleAnalysisResume)
	mux.HandleFunc("POST /api/v1/analysis/rollback-m4b", s.handleAnalysisRollbackM4B)
	mux.HandleFunc("POST /api/v1/analysis/rollback-m5", s.handleAnalysisRollbackM5)
	mux.HandleFunc("GET /api/v1/analysis/tasks", s.handleAnalysisTasks)
	mux.HandleFunc("GET /api/v1/analysis/tasks/{id}", s.handleAnalysisTask)
	mux.HandleFunc("GET /api/v1/analysis/reports/{id}", s.handleAnalysisReport)
	mux.HandleFunc("POST /api/v1/analysis/executor/claim", s.handleExecutorClaim)
	mux.HandleFunc("GET /api/v1/analysis/executor/tasks/{id}/payload", s.handleExecutorPayload)
	mux.HandleFunc("POST /api/v1/analysis/executor/complete", s.handleExecutorComplete)
	mux.HandleFunc("POST /api/v1/analysis/executor/fail", s.handleExecutorFail)
	// M4B 预测结算、Murphy 严格评分卡与研究记忆治理（仅管理 Bearer，executor token 在此 401）
	mux.HandleFunc("POST /api/v1/research/evaluations/settle", s.handleSettleEvaluations)
	mux.HandleFunc("GET /api/v1/research/scorecard", s.handleResearchScorecard)
	mux.HandleFunc("GET /api/v1/research/forecasts", s.handleResearchForecasts)
	mux.HandleFunc("GET /api/v1/research/theses", s.handleResearchTheses)
	mux.HandleFunc("POST /api/v1/research/theses/{id}/invalidate", s.handleInvalidateThesis)
	mux.HandleFunc("GET /api/v1/research/lessons", s.handleResearchLessons)
	mux.HandleFunc("POST /api/v1/research/lessons/{id}/approve", s.handleApproveLesson)
	// M5 自选池信号与五维理由管理路由（仅管理 Bearer，executor token 在此 401）
	mux.HandleFunc("GET /api/v1/watchlist", s.handleGetWatchlist)
	mux.HandleFunc("POST /api/v1/watchlist/sync", s.handleSyncWatchlist)
	mux.HandleFunc("POST /api/v1/watchlist/items", s.handleUpsertWatchlistItem)
	mux.HandleFunc("DELETE /api/v1/watchlist/items/{code}", s.handleDeleteWatchlistItem)
	return s.withAuth(mux)
}

const executorPrefix = "/api/v1/analysis/executor/"

// withAuth 是路由级鉴权矩阵（Brief v2 §5）：
//   - /healthz 与控制台页面开放；
//   - /api/v1/analysis/executor/* 只接受 executor token；管理 token 在此 401；
//     执行器接口未启用时 503，绝不退化为共用管理 token；
//   - 其余 /api/* 只接受管理 token；executor token 在此 401（不能读规则/持仓/
//     任务列表，也不能创建任务）。管理 token 为空 → 管理路由开放（仅 loopback 开发）。
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/research/context" {
			w.Header().Set("Cache-Control", "no-store")
			if s.authToken == "" {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error_code": "research_admin_disabled"})
				return
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error_code": "unauthorized"})
				return
			}
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasPrefix(r.URL.Path, executorPrefix) {
			if !s.executorEnabled {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "executor interface disabled: set analysis.executor_token (distinct from http.auth_token)",
				})
				return
			}
			if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.executorToken)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or missing executor token"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// 管理路由：executor token 显式拒绝（即使管理鉴权关闭）
		if s.executorEnabled && got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.executorToken)) == 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "executor token cannot access admin routes"})
			return
		}
		if s.authToken == "" {
			next.ServeHTTP(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.authToken)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or missing token"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"opend_connected":  s.getOpenD() != nil,
		"executor_enabled": s.executorEnabled,
		"time":             time.Now(),
	})
}

// handleOpenDState 返回 OpenD 全局状态（登录态、各市场开闭市）。
func (s *Server) handleOpenDState(w http.ResponseWriter, r *http.Request) {
	cli := s.getOpenD()
	if cli == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "OpenD 未连接"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	state, err := cli.GetGlobalState(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, state)
}

// handlePositions 返回持仓信封（BRIEF v5 响应契约）。
// 降级状态（账户歧义/身份不可用/无数据）→ 503 + 错误码 + 候选列表；
// 其余错误按内部错误处理。
func (s *Server) handlePositions(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	env, err := s.portfolio.Positions(ctx)
	if err != nil {
		if se, ok := portfolio.AsStateError(err); ok {
			writeJSON(w, http.StatusServiceUnavailable, se)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, env)
}

type ruleView struct {
	rules.Rule
	MonitorState string `json:"monitor_state,omitempty"`
}

func (s *Server) handleListRules(w http.ResponseWriter, _ *http.Request) {
	list := s.rules.List()
	loop := s.getLoop()
	if loop == nil {
		writeJSON(w, http.StatusOK, list)
		return
	}
	out := make([]ruleView, 0, len(list))
	for _, r := range list {
		v := ruleView{Rule: r}
		if r.Status == rules.StatusActive {
			v.MonitorState = loop.MonitorState(r.Code)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAddRule 新增交易计划规则。
// 写入顺序（BRIEF v5 权威性语义）：Prepare → SQLite 落库成功 → Publish 到内存
// 引擎。DB 写失败时返回 500 且引擎不变——绝不产生幽灵规则。
// price 字段是十进制字符串（canonical JSON），>6 位小数或非法格式直接 400。
func (s *Server) handleAddRule(w http.ResponseWriter, r *http.Request) {
	var rule rules.Rule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if rule.Code == "" || rule.Price <= 0 ||
		(rule.Direction != rules.Above && rule.Direction != rules.Below) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "code/price/direction(above|below) 为必填项，price 为正的十进制字符串（如 \"180.25\"）",
		})
		return
	}
	if strings.TrimSpace(rule.Note) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "note 为必填项（触发通知必须带上当初写下的理由）",
		})
		return
	}
	persist := func() (rules.Rule, error) {
		created := s.rules.Prepare(rule)
		if s.store != nil {
			if err := s.store.InsertRule(created); err != nil {
				return rules.Rule{}, err
			}
		}
		s.rules.Publish(created)
		return created, nil
	}
	if loop := s.getLoop(); loop != nil {
		var created rules.Rule
		err := loop.AdmitAdd(rule.Code, func() error {
			var err error
			created, err = persist()
			if err == nil {
				loop.RequestReconcile()
			}
			return err
		})
		if err != nil {
			var ce *trigger.CapacityError
			if errors.As(err, &ce) {
				writeJSON(w, http.StatusConflict, ce)
				return
			}
			s.log.Error("rule 持久化失败，未发布到引擎", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "持久化失败，规则未创建：" + err.Error(),
			})
			return
		}
		writeJSON(w, http.StatusCreated, created)
		return
	}
	created, err := persist()
	if err != nil {
		s.log.Error("rule 持久化失败，未发布到引擎", "id", created.ID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "持久化失败，规则未创建：" + err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleListTriggerEvents(w http.ResponseWriter, _ *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store 未启动"})
		return
	}
	pending, sending, blocked, err := s.store.OutboxOpenCount()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items, err := s.store.ListOpenOutbox()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pending": pending,
		"sending": sending,
		"blocked": blocked,
		"items":   items,
	})
}

func (s *Server) handleRequeueTriggerEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing id"})
		return
	}
	loop := s.getLoop()
	if loop == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "trigger loop 未启动"})
		return
	}
	if err := loop.Requeue(id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
