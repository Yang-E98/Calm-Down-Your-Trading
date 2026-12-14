package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

// M4B 研究记忆常量与状态枚举（BRIEF-20261208-M4 v3 §2.2）。
const (
	SettlementSpecUSRTHCloseV1 = "us_rth_close_v1"

	ThesisStatusActive      = "active"
	ThesisStatusInvalidated = "invalidated"
	ThesisStatusSuperseded  = "superseded"

	ForecastStatusOpen      = "open"
	ForecastStatusSettled   = "settled"
	ForecastStatusAbstained = "abstained_insufficient_data"
	ForecastStatusVoided    = "voided"

	VoidReasonDelisted             = "delisted_without_terminal_close"
	VoidReasonHaltedBeyondGrace    = "halted_beyond_10_trading_days_past_due"
	VoidReasonUnresolvedCorpAction = "unresolved_upstream_corporate_action"

	LessonCategoryEpisodic  = "episodic_case"
	LessonCategoryCandidate = "candidate_heuristic"

	LessonStatusEpisodic             = "episodic_case"
	LessonStatusCandidateUnvalidated = "candidate_unvalidated"
	LessonStatusApprovedHeuristic    = "approved_heuristic"
	LessonStatusRejected             = "rejected"
)

var (
	ErrResearchNotFound = errors.New("store: research 记录不存在")
	ErrHoldoutGate      = errors.New("store: 样本外留出验证门槛未满足")
)

var validVoidReasons = map[string]bool{
	VoidReasonDelisted:             true,
	VoidReasonHaltedBeyondGrace:    true,
	VoidReasonUnresolvedCorpAction: true,
}

// ValidateVoidReason 强制校验行政作废原因必须属于三类客观不可结算枚举（D3）。
func ValidateVoidReason(r string) error {
	if !validVoidReasons[r] {
		return fmt.Errorf("store: 非法 void_reason %q（仅允许客观退市/超期停牌/公司行动因子异常）", r)
	}
	return nil
}

// ResearchThesis 表示某只持仓在特定盘前任务中形成或更新的结构化投资论点。
// 注意：论点失效（invalidated）绝不删除或作废任何已发出的待结算预测（D3）。
type ResearchThesis struct {
	ID                    string     `json:"id"`
	JobID                 string     `json:"job_id"`
	Market                string     `json:"market"`
	Code                  string     `json:"code"`
	ThesisSummary         string     `json:"thesis_summary"`
	BullCase              string     `json:"bull_case,omitempty"`
	BearPremortem         string     `json:"bear_premortem,omitempty"`
	InvalidationCondition string     `json:"invalidation_condition"`
	Status                string     `json:"status"`
	InvalidatedAt         *time.Time `json:"invalidated_at,omitempty"`
	InvalidationReason    string     `json:"invalidation_reason,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// ResearchForecast 表示不可变的事前预测记录（或诚实弃权记录）。
type ResearchForecast struct {
	ID                    string     `json:"id"`
	JobID                 string     `json:"job_id"`
	ThesisID              string     `json:"thesis_id,omitempty"`
	SettlementSpecVersion string     `json:"settlement_spec_version"`
	Market                string     `json:"market"`
	Code                  string     `json:"code"`
	HorizonTradingDays    int        `json:"horizon_trading_days"`
	StartTradingDate      string     `json:"start_trading_date"`
	DueTradingDate        string     `json:"due_trading_date"`
	EntryRawClose         string     `json:"entry_raw_close,omitempty"`
	SPYEntryRawClose      string     `json:"spy_entry_raw_close,omitempty"`
	ForecastStatus        string     `json:"forecast_status"`
	ProbOutperformSPY     string     `json:"prob_outperform_spy,omitempty"`
	ProbBasis             string     `json:"prob_basis,omitempty"`
	P10ExcessPct          string     `json:"p10_excess_pct,omitempty"`
	P50ExcessPct          string     `json:"p50_excess_pct,omitempty"`
	P90ExcessPct          string     `json:"p90_excess_pct,omitempty"`
	IntervalAnchor        string     `json:"interval_anchor,omitempty"`
	AbstainReason         string     `json:"abstain_reason,omitempty"`
	PendingReason         string     `json:"pending_reason,omitempty"`
	VoidReason            string     `json:"void_reason,omitempty"`
	VoidedAt              *time.Time `json:"voided_at,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// ResearchEvaluation 保存单条已到期预测在冻结 T_H 截止复权基准下的完整结算证据与 Brier 评分（R-D1）。
type ResearchEvaluation struct {
	ForecastID              string    `json:"forecast_id"`
	SettlementSpecVersion   string    `json:"settlement_spec_version"`
	Market                  string    `json:"market"`
	Code                    string    `json:"code"`
	HorizonTradingDays      int       `json:"horizon_trading_days"`
	StartTradingDate        string    `json:"start_trading_date"`
	DueTradingDate          string    `json:"due_trading_date"`
	RawStartClose           string    `json:"raw_start_close"`
	RawEndClose             string    `json:"raw_end_close"`
	DerivedAdjStartClose    string    `json:"derived_adj_start_close"`
	DerivedAdjEndClose      string    `json:"derived_adj_end_close"`
	SPYRawStartClose        string    `json:"spy_raw_start_close"`
	SPYRawEndClose          string    `json:"spy_raw_end_close"`
	SPYDerivedAdjStartClose string    `json:"spy_derived_adj_start_close"`
	SPYDerivedAdjEndClose   string    `json:"spy_derived_adj_end_close"`
	RehabCutoffDate         string    `json:"rehab_cutoff_date"`
	SettlementRehabDigest   string    `json:"settlement_rehab_digest"`
	StockReturnPct          string    `json:"stock_return_pct"`
	SPYReturnPct            string    `json:"spy_return_pct"`
	ExcessReturnVsSPY       string    `json:"excess_return_vs_spy"`
	Outcome                 int       `json:"outcome"`
	ProbOutperformSPY       string    `json:"prob_outperform_spy"`
	BrierScore              string    `json:"brier_score"`
	SettledAt               time.Time `json:"settled_at"`
}

// ResearchForecastWithEval 用于管理端同时查看预测与结算详情。
type ResearchForecastWithEval struct {
	Forecast   ResearchForecast    `json:"forecast"`
	Evaluation *ResearchEvaluation `json:"evaluation,omitempty"`
}

// ForecastCohortCounts 汇总同群（settlement_spec_version + horizon_trading_days）各状态数量。
type ForecastCohortCounts struct {
	OpenCount      int `json:"open_count"`
	SettledCount   int `json:"settled_count"`
	AbstainedCount int `json:"abstained_count"`
	VoidedCount    int `json:"voided_count"`
}

// ResearchLesson 表示受非重叠有效簇数 N_eff 与样本外留出验证窗约束的错因/启发式记录（D5）。
type ResearchLesson struct {
	ID                    string     `json:"id"`
	SourceJobID           string     `json:"source_job_id,omitempty"`
	SettlementSpecVersion string     `json:"settlement_spec_version"`
	HorizonTradingDays    int        `json:"horizon_trading_days"`
	Category              string     `json:"category"`
	GovernanceStatus      string     `json:"governance_status"`
	StatusLabel           string     `json:"status_label"`
	Summary               string     `json:"summary"`
	WindowStartDate       string     `json:"window_start_date,omitempty"`
	WindowEndDate         string     `json:"window_end_date,omitempty"`
	NRaw                  int        `json:"n_raw"`
	NEff                  int        `json:"n_eff"`
	InSampleBSSFixed      string     `json:"in_sample_bss_fixed,omitempty"`
	HoldoutWindowStart    string     `json:"holdout_window_start,omitempty"`
	HoldoutWindowEnd      string     `json:"holdout_window_end,omitempty"`
	HoldoutNEff           int        `json:"holdout_n_eff"`
	HoldoutBSSFixed       string     `json:"holdout_bss_fixed,omitempty"`
	ApprovedByAdmin       bool       `json:"approved_by_admin"`
	ApprovalNote          string     `json:"approval_note,omitempty"`
	ApprovedAt            *time.Time `json:"approved_at,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

func lessonStatusLabel(status string) string {
	switch status {
	case LessonStatusApprovedHeuristic:
		return "经人工确认的启发式（非统计证明）"
	case LessonStatusCandidateUnvalidated:
		return "待验证启发式候选（须经非重叠样本外验证与人工确认）"
	case LessonStatusRejected:
		return "已驳回候选"
	default:
		return "单案复盘提示（样本不足以归纳泛化）"
	}
}

// CompleteAnalysisJobWithMemory 在同一权威短事务内完成 v2 任务并幂等落库 Thesis/Forecast/Lesson：
//   - 若租约已失效/被 TerminateOpenM4BJobs 撤销，立即返回 ErrAnalysisStale，零脏写；
//   - 重复回传同一摘要幂等返回 nil；
//   - 标记旧 Thesis 为 invalidated 或 superseded 时，绝不修改任何已存在 research_forecasts 行（D3）。
func (s *Store) CompleteAnalysisJobWithMemory(
	ctx context.Context,
	id string,
	exec Executor,
	token string,
	version int,
	reportKey, reportDigest string,
	reportBytes int64,
	theses []ResearchThesis,
	forecasts []ResearchForecast,
	invalidatedCodes map[string]string,
	lessons []ResearchLesson,
) error {
	if reportKey == "" || reportDigest == "" {
		return errors.New("store: report key/digest 为空")
	}
	if !exec.valid() {
		return ErrAnalysisStale
	}
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		nowStr := fmtTime(now)
		var status, curToken, curExec, curCred, curDigest, deadline string
		var curVer int
		var leaseUntil sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT status, lease_token, executor_id, executor_cred, version, deadline, lease_until, report_digest
			FROM analysis_jobs WHERE id=?`, id).
			Scan(&status, &curToken, &curExec, &curCred, &curVer, &deadline, &leaseUntil, &curDigest)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAnalysisNotFound
		}
		if err != nil {
			return fmt.Errorf("store: read analysis job: %w", err)
		}
		if curToken != token || curExec != exec.ID || curCred != exec.Cred {
			return ErrAnalysisStale
		}
		if status == AnalysisCompleted {
			if curDigest == reportDigest {
				return nil // 幂等重放
			}
			return ErrAnalysisConflict
		}
		if status != AnalysisLeased || curVer != version {
			return ErrAnalysisStale
		}
		if !leaseUntil.Valid || leaseUntil.String < nowStr {
			return ErrAnalysisStale
		}
		if deadline <= nowStr {
			return ErrAnalysisDeadline
		}
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, version=version+1, report_key=?, report_digest=?, report_bytes=?, completed_at=?, last_error=''
			WHERE id=? AND status=? AND lease_token=? AND version=?`,
			AnalysisCompleted, reportKey, reportDigest, reportBytes, nowStr,
			id, AnalysisLeased, token, version)
		if err != nil {
			return fmt.Errorf("store: complete analysis job v2: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrAnalysisStale
		}
		obID, err := rules.NewID()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO analysis_outbox (id, job_id, report_digest, created_at, status)
			VALUES (?,?,?,?,?)`, obID, id, reportDigest, nowStr, rules.EventPending); err != nil {
			return fmt.Errorf("store: insert analysis outbox: %w", err)
		}

		for code, reason := range invalidatedCodes {
			if _, err := tx.ExecContext(ctx, `UPDATE research_theses
				SET status=?, invalidated_at=?, invalidation_reason=?, updated_at=?
				WHERE market='US' AND code=? AND status=? AND job_id<>?`,
				ThesisStatusInvalidated, nowStr, truncateErr(reason), nowStr, code, ThesisStatusActive, id); err != nil {
				return fmt.Errorf("store: invalidate prior thesis %s: %w", code, err)
			}
		}

		for _, t := range theses {
			// 新建活跃论点时将此前仍处于 active 的旧论点平滑置为 superseded（不触碰 invalidated 或任何 forecast）
			if t.Status == ThesisStatusActive {
				if _, err := tx.ExecContext(ctx, `UPDATE research_theses
					SET status=?, updated_at=?
					WHERE market=? AND code=? AND status=? AND job_id<>?`,
					ThesisStatusSuperseded, nowStr, t.Market, t.Code, ThesisStatusActive, id); err != nil {
					return fmt.Errorf("store: supersede prior thesis %s: %w", t.Code, err)
				}
			}
			var invAt any
			if t.InvalidatedAt != nil {
				invAt = fmtTime(*t.InvalidatedAt)
			} else if t.Status == ThesisStatusInvalidated {
				invAt = nowStr
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO research_theses
				(id, job_id, market, code, thesis_summary, bull_case, bear_premortem, invalidation_condition,
				 status, invalidated_at, invalidation_reason, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(job_id, market, code) DO NOTHING`,
				t.ID, id, t.Market, t.Code, t.ThesisSummary, t.BullCase, t.BearPremortem,
				t.InvalidationCondition, t.Status, invAt, truncateErr(t.InvalidationReason), nowStr, nowStr); err != nil {
				return fmt.Errorf("store: insert thesis %s: %w", t.Code, err)
			}
		}

		for _, f := range forecasts {
			specVer := f.SettlementSpecVersion
			if specVer == "" {
				specVer = SettlementSpecUSRTHCloseV1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO research_forecasts
				(id, job_id, thesis_id, settlement_spec_version, market, code, horizon_trading_days,
				 start_trading_date, due_trading_date, entry_raw_close, spy_entry_raw_close,
				 forecast_status, prob_outperform_spy, prob_basis, p10_excess_pct, p50_excess_pct, p90_excess_pct,
				 interval_anchor, abstain_reason, pending_reason, void_reason, voided_at, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,NULL,?,?)
				ON CONFLICT(job_id, market, code, horizon_trading_days) DO NOTHING`,
				f.ID, id, f.ThesisID, specVer, f.Market, f.Code, f.HorizonTradingDays,
				f.StartTradingDate, f.DueTradingDate, f.EntryRawClose, f.SPYEntryRawClose,
				f.ForecastStatus, f.ProbOutperformSPY, f.ProbBasis,
				f.P10ExcessPct, f.P50ExcessPct, f.P90ExcessPct,
				f.IntervalAnchor, f.AbstainReason, f.PendingReason, f.VoidReason,
				nowStr, nowStr); err != nil {
				return fmt.Errorf("store: insert forecast %s/%dd: %w", f.Code, f.HorizonTradingDays, err)
			}
		}

		for _, l := range lessons {
			specVer := l.SettlementSpecVersion
			if specVer == "" {
				specVer = SettlementSpecUSRTHCloseV1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO research_lessons
				(id, source_job_id, settlement_spec_version, horizon_trading_days, category, governance_status,
				 summary, window_start_date, window_end_date, n_raw, n_eff, in_sample_bss_fixed,
				 holdout_window_start, holdout_window_end, holdout_n_eff, holdout_bss_fixed,
				 approved_by_admin, approval_note, approved_at, created_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,'',NULL,?,?)
				ON CONFLICT(source_job_id, horizon_trading_days, summary) DO NOTHING`,
				l.ID, id, specVer, l.HorizonTradingDays, l.Category, l.GovernanceStatus,
				l.Summary, l.WindowStartDate, l.WindowEndDate, l.NRaw, l.NEff, l.InSampleBSSFixed,
				l.HoldoutWindowStart, l.HoldoutWindowEnd, l.HoldoutNEff, l.HoldoutBSSFixed,
				nowStr, nowStr); err != nil {
				return fmt.Errorf("store: insert lesson: %w", err)
			}
		}
		return nil
	})
}

// InvalidateResearchThesis 显式将指定 Thesis 标为 invalidated；严禁联动删除或作废任何待结算预测（D3）。
func (s *Store) InvalidateResearchThesis(ctx context.Context, thesisID, reason string) (*ResearchThesis, error) {
	thesisID = strings.TrimSpace(thesisID)
	if thesisID == "" {
		return nil, ErrResearchNotFound
	}
	reason = truncateErr(reason)
	if reason == "" {
		reason = "manual_thesis_invalidation"
	}
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		res, err := tx.ExecContext(ctx, `UPDATE research_theses
			SET status=?, invalidated_at=?, invalidation_reason=?, updated_at=?
			WHERE id=?`,
			ThesisStatusInvalidated, nowStr, reason, nowStr, thesisID)
		if err != nil {
			return fmt.Errorf("store: invalidate thesis: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrResearchNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetResearchThesis(ctx, thesisID)
}

// CreateRecoveryThesis 允许在旧论点失效后新建恢复论点（如管理端或后续任务），仍不影响既有 open 预测。
func (s *Store) CreateRecoveryThesis(ctx context.Context, t ResearchThesis) (*ResearchThesis, error) {
	if t.ID == "" {
		id, err := rules.NewID()
		if err != nil {
			return nil, err
		}
		t.ID = id
	}
	if t.Market == "" {
		t.Market = "US"
	}
	if t.Status == "" {
		t.Status = ThesisStatusActive
	}
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		if t.Status == ThesisStatusActive {
			if _, err := tx.ExecContext(ctx, `UPDATE research_theses
				SET status=?, updated_at=?
				WHERE market=? AND code=? AND status=?`,
				ThesisStatusSuperseded, nowStr, t.Market, t.Code, ThesisStatusActive); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO research_theses
			(id, job_id, market, code, thesis_summary, bull_case, bear_premortem, invalidation_condition,
			 status, invalidated_at, invalidation_reason, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,NULL,'',?,?)`,
			t.ID, t.JobID, t.Market, t.Code, t.ThesisSummary, t.BullCase, t.BearPremortem,
			t.InvalidationCondition, t.Status, nowStr, nowStr)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetResearchThesis(ctx, t.ID)
}

func (s *Store) GetResearchThesis(ctx context.Context, id string) (*ResearchThesis, error) {
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	row := s.adb.QueryRowContext(ctx, `SELECT id, job_id, market, code, thesis_summary, bull_case, bear_premortem,
		invalidation_condition, status, invalidated_at, invalidation_reason, created_at, updated_at
		FROM research_theses WHERE id=?`, id)
	t, err := scanResearchThesis(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResearchNotFound
	}
	return t, err
}

func (s *Store) ListResearchTheses(ctx context.Context, statusFilter string, limit int) ([]ResearchThesis, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	var (
		rows *sql.Rows
		err  error
	)
	if statusFilter != "" {
		rows, err = s.adb.QueryContext(ctx, `SELECT id, job_id, market, code, thesis_summary, bull_case, bear_premortem,
			invalidation_condition, status, invalidated_at, invalidation_reason, created_at, updated_at
			FROM research_theses WHERE status=? ORDER BY updated_at DESC LIMIT ?`, statusFilter, limit)
	} else {
		rows, err = s.adb.QueryContext(ctx, `SELECT id, job_id, market, code, thesis_summary, bull_case, bear_premortem,
			invalidation_condition, status, invalidated_at, invalidation_reason, created_at, updated_at
			FROM research_theses ORDER BY updated_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list theses: %w", err)
	}
	defer rows.Close()
	out := []ResearchThesis{}
	for rows.Next() {
		t, serr := scanResearchThesis(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func scanResearchThesis(row rowScanner) (*ResearchThesis, error) {
	var t ResearchThesis
	var invAt sql.NullString
	var createdAt, updatedAt string
	if err := row.Scan(&t.ID, &t.JobID, &t.Market, &t.Code, &t.ThesisSummary, &t.BullCase, &t.BearPremortem,
		&t.InvalidationCondition, &t.Status, &invAt, &t.InvalidationReason, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	var err error
	if t.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if t.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	if invAt.Valid {
		tm, err := parseTime(invAt.String)
		if err != nil {
			return nil, err
		}
		t.InvalidatedAt = &tm
	}
	return &t, nil
}

// ListOpenDueForecasts 查询所有 due_trading_date <= maxDueTradingDate 且状态仍为 open 的待结算预测。
func (s *Store) ListOpenDueForecasts(ctx context.Context, maxDueTradingDate string, limit int) ([]ResearchForecast, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	rows, err := s.adb.QueryContext(ctx, `SELECT `+forecastCols+` FROM research_forecasts
		WHERE forecast_status=? AND due_trading_date<=?
		ORDER BY due_trading_date ASC, created_at ASC LIMIT ?`,
		ForecastStatusOpen, maxDueTradingDate, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list due forecasts: %w", err)
	}
	defer rows.Close()
	out := []ResearchForecast{}
	for rows.Next() {
		f, serr := scanResearchForecast(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

// MarkForecastPendingSettlement 在 10 个交易日宽限窗内标记暂缺结算收盘价/复权因子，保持 open 状态。
func (s *Store) MarkForecastPendingSettlement(ctx context.Context, forecastID, pendingReason string) error {
	pendingReason = truncateErr(pendingReason)
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		_, err := tx.ExecContext(ctx, `UPDATE research_forecasts
			SET pending_reason=?, updated_at=?
			WHERE id=? AND forecast_status=?`,
			pendingReason, nowStr, forecastID, ForecastStatusOpen)
		return err
	})
}

// VoidOpenForecast 将超过宽限期或确认无终值退市的 open 预测原子转为 voided（严格校验三类客观枚举原因）。
func (s *Store) VoidOpenForecast(ctx context.Context, forecastID, voidReason string) (bool, error) {
	if err := ValidateVoidReason(voidReason); err != nil {
		return false, err
	}
	var changed bool
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		res, err := tx.ExecContext(ctx, `UPDATE research_forecasts
			SET forecast_status=?, void_reason=?, voided_at=?, pending_reason='', updated_at=?
			WHERE id=? AND forecast_status=?`,
			ForecastStatusVoided, voidReason, nowStr, nowStr, forecastID, ForecastStatusOpen)
		if err != nil {
			return fmt.Errorf("store: void forecast: %w", err)
		}
		n, _ := res.RowsAffected()
		changed = n == 1
		return nil
	})
	return changed, err
}

// SettleOpenForecast 以 forecast_id 主键 + WHERE forecast_status='open' CAS 单事务原子写入成绩单：
// 崩溃重启或并发重复结算均幂等返回 (false, nil)，绝不产生重复或篡改评估记录（D3b）。
func (s *Store) SettleOpenForecast(ctx context.Context, ev ResearchEvaluation) (bool, error) {
	if ev.ForecastID == "" {
		return false, errors.New("store: forecast_id 为空")
	}
	var inserted bool
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		var existing int
		qerr := tx.QueryRowContext(ctx, `SELECT 1 FROM research_evaluations WHERE forecast_id=?`, ev.ForecastID).Scan(&existing)
		if qerr == nil {
			inserted = false
			return nil // 已结算，幂等跳过
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("store: check existing evaluation: %w", qerr)
		}
		res, err := tx.ExecContext(ctx, `UPDATE research_forecasts
			SET forecast_status=?, pending_reason='', updated_at=?
			WHERE id=? AND forecast_status=?`,
			ForecastStatusSettled, nowStr, ev.ForecastID, ForecastStatusOpen)
		if err != nil {
			return fmt.Errorf("store: transition forecast settled: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			inserted = false
			return nil // 已被并发结算或非 open 状态
		}
		settledStr := nowStr
		if !ev.SettledAt.IsZero() {
			settledStr = fmtTime(ev.SettledAt)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO research_evaluations
			(forecast_id, settlement_spec_version, market, code, horizon_trading_days,
			 start_trading_date, due_trading_date, raw_start_close, raw_end_close,
			 derived_adj_start_close, derived_adj_end_close, spy_raw_start_close, spy_raw_end_close,
			 spy_derived_adj_start_close, spy_derived_adj_end_close, rehab_cutoff_date,
			 settlement_rehab_digest, stock_return_pct, spy_return_pct, excess_return_vs_spy,
			 outcome, prob_outperform_spy, brier_score, settled_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ev.ForecastID, ev.SettlementSpecVersion, ev.Market, ev.Code, ev.HorizonTradingDays,
			ev.StartTradingDate, ev.DueTradingDate, ev.RawStartClose, ev.RawEndClose,
			ev.DerivedAdjStartClose, ev.DerivedAdjEndClose, ev.SPYRawStartClose, ev.SPYRawEndClose,
			ev.SPYDerivedAdjStartClose, ev.SPYDerivedAdjEndClose, ev.RehabCutoffDate,
			ev.SettlementRehabDigest, ev.StockReturnPct, ev.SPYReturnPct, ev.ExcessReturnVsSPY,
			ev.Outcome, ev.ProbOutperformSPY, ev.BrierScore, settledStr)
		if err != nil {
			return fmt.Errorf("store: insert evaluation: %w", err)
		}
		inserted = true
		return nil
	})
	return inserted, err
}

// ListResearchForecastsWithEval 按创建时间倒序返回预测及（若已结算）对应结算记录。
func (s *Store) ListResearchForecastsWithEval(ctx context.Context, statusFilter, codeFilter string, limit int) ([]ResearchForecastWithEval, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	var conds []string
	var args []any
	if statusFilter != "" {
		conds = append(conds, "forecast_status=?")
		args = append(args, statusFilter)
	}
	if codeFilter != "" {
		conds = append(conds, "code=?")
		args = append(args, codeFilter)
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	rows, err := s.adb.QueryContext(ctx, `SELECT `+forecastCols+` FROM research_forecasts `+where+` ORDER BY created_at DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list forecasts: %w", err)
	}
	defer rows.Close()
	forecasts := []ResearchForecast{}
	for rows.Next() {
		f, serr := scanResearchForecast(rows)
		if serr != nil {
			return nil, serr
		}
		forecasts = append(forecasts, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ResearchForecastWithEval, 0, len(forecasts))
	for _, f := range forecasts {
		item := ResearchForecastWithEval{Forecast: f}
		if f.ForecastStatus == ForecastStatusSettled {
			evRow := s.adb.QueryRowContext(ctx, `SELECT `+evaluationCols+` FROM research_evaluations WHERE forecast_id=?`, f.ID)
			if ev, eerr := scanResearchEvaluation(evRow); eerr == nil {
				item.Evaluation = ev
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// ListCohortEvaluations 返回特定 (settlement_spec_version, horizon_trading_days) 的全量已结算记录（升序）。
func (s *Store) ListCohortEvaluations(ctx context.Context, specVersion string, horizonDays int) ([]ResearchEvaluation, error) {
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	rows, err := s.adb.QueryContext(ctx, `SELECT `+evaluationCols+` FROM research_evaluations
		WHERE settlement_spec_version=? AND horizon_trading_days=?
		ORDER BY due_trading_date ASC, forecast_id ASC`, specVersion, horizonDays)
	if err != nil {
		return nil, fmt.Errorf("store: list cohort evaluations: %w", err)
	}
	defer rows.Close()
	out := []ResearchEvaluation{}
	for rows.Next() {
		ev, serr := scanResearchEvaluation(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *ev)
	}
	return out, rows.Err()
}

// CountForecastStatusesByCohort 统计指定同群下 open / settled / abstained / voided 计数（公开暴露 voided_count）。
func (s *Store) CountForecastStatusesByCohort(ctx context.Context, specVersion string, horizonDays int) (ForecastCohortCounts, error) {
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	var c ForecastCohortCounts
	err := s.adb.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN forecast_status='open' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN forecast_status='settled' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN forecast_status='abstained_insufficient_data' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN forecast_status='voided' THEN 1 ELSE 0 END), 0)
		FROM research_forecasts
		WHERE settlement_spec_version=? AND horizon_trading_days=?`,
		specVersion, horizonDays).Scan(&c.OpenCount, &c.SettledCount, &c.AbstainedCount, &c.VoidedCount)
	if err != nil {
		return c, fmt.Errorf("store: count forecast statuses: %w", err)
	}
	return c, nil
}

// SaveResearchLesson 供单测/服务层单独写入一条已按 N_eff 分级的经验记录。
func (s *Store) SaveResearchLesson(ctx context.Context, l ResearchLesson) (*ResearchLesson, error) {
	if l.ID == "" {
		id, err := rules.NewID()
		if err != nil {
			return nil, err
		}
		l.ID = id
	}
	if l.SettlementSpecVersion == "" {
		l.SettlementSpecVersion = SettlementSpecUSRTHCloseV1
	}
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		_, err := tx.ExecContext(ctx, `INSERT INTO research_lessons
			(id, source_job_id, settlement_spec_version, horizon_trading_days, category, governance_status,
			 summary, window_start_date, window_end_date, n_raw, n_eff, in_sample_bss_fixed,
			 holdout_window_start, holdout_window_end, holdout_n_eff, holdout_bss_fixed,
			 approved_by_admin, approval_note, approved_at, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,'',NULL,?,?)
			ON CONFLICT(source_job_id, horizon_trading_days, summary) DO NOTHING`,
			l.ID, l.SourceJobID, l.SettlementSpecVersion, l.HorizonTradingDays, l.Category, l.GovernanceStatus,
			l.Summary, l.WindowStartDate, l.WindowEndDate, l.NRaw, l.NEff, l.InSampleBSSFixed,
			l.HoldoutWindowStart, l.HoldoutWindowEnd, l.HoldoutNEff, l.HoldoutBSSFixed,
			nowStr, nowStr)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetResearchLesson(ctx, l.ID)
}

func (s *Store) GetResearchLesson(ctx context.Context, id string) (*ResearchLesson, error) {
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	row := s.adb.QueryRowContext(ctx, `SELECT `+lessonCols+` FROM research_lessons WHERE id=?`, id)
	l, err := scanResearchLesson(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResearchNotFound
	}
	return l, err
}

func (s *Store) ListResearchLessons(ctx context.Context, statusFilter string, limit int) ([]ResearchLesson, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	var (
		rows *sql.Rows
		err  error
	)
	if statusFilter != "" {
		rows, err = s.adb.QueryContext(ctx, `SELECT `+lessonCols+` FROM research_lessons
			WHERE governance_status=? ORDER BY updated_at DESC LIMIT ?`, statusFilter, limit)
	} else {
		rows, err = s.adb.QueryContext(ctx, `SELECT `+lessonCols+` FROM research_lessons
			ORDER BY updated_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list lessons: %w", err)
	}
	defer rows.Close()
	out := []ResearchLesson{}
	for rows.Next() {
		l, serr := scanResearchLesson(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ApproveResearchLesson 在服务层通过样本外留出验证窗门槛（holdout_n_eff>=10 且 holdout_bss_fixed>0）后，
// 由管理端确认将 candidate_unvalidated 晋升为 approved_heuristic（文案明确标为非统计证明）。
func (s *Store) ApproveResearchLesson(
	ctx context.Context,
	id, holdoutStart, holdoutEnd string,
	holdoutNEff int,
	holdoutBSSFixed, note string,
) (*ResearchLesson, error) {
	if holdoutNEff < 10 {
		return nil, ErrHoldoutGate
	}
	note = truncateErr(note)
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		var curStatus string
		if err := tx.QueryRowContext(ctx, `SELECT governance_status FROM research_lessons WHERE id=?`, id).Scan(&curStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrResearchNotFound
			}
			return err
		}
		if curStatus == LessonStatusApprovedHeuristic {
			return nil // 幂等
		}
		if curStatus != LessonStatusCandidateUnvalidated {
			return ErrHoldoutGate
		}
		res, err := tx.ExecContext(ctx, `UPDATE research_lessons
			SET governance_status=?, holdout_window_start=?, holdout_window_end=?,
			    holdout_n_eff=?, holdout_bss_fixed=?, approved_by_admin=1,
			    approval_note=?, approved_at=?, updated_at=?
			WHERE id=? AND governance_status=?`,
			LessonStatusApprovedHeuristic, holdoutStart, holdoutEnd,
			holdoutNEff, holdoutBSSFixed, note, nowStr, nowStr,
			id, LessonStatusCandidateUnvalidated)
		if err != nil {
			return fmt.Errorf("store: approve lesson: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrHoldoutGate
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetResearchLesson(ctx, id)
}

const forecastCols = `id, job_id, thesis_id, settlement_spec_version, market, code, horizon_trading_days,
	start_trading_date, due_trading_date, entry_raw_close, spy_entry_raw_close,
	forecast_status, prob_outperform_spy, prob_basis, p10_excess_pct, p50_excess_pct, p90_excess_pct,
	interval_anchor, abstain_reason, pending_reason, void_reason, voided_at, created_at, updated_at`

func scanResearchForecast(row rowScanner) (*ResearchForecast, error) {
	var f ResearchForecast
	var voidedAt sql.NullString
	var createdAt, updatedAt string
	if err := row.Scan(
		&f.ID, &f.JobID, &f.ThesisID, &f.SettlementSpecVersion, &f.Market, &f.Code, &f.HorizonTradingDays,
		&f.StartTradingDate, &f.DueTradingDate, &f.EntryRawClose, &f.SPYEntryRawClose,
		&f.ForecastStatus, &f.ProbOutperformSPY, &f.ProbBasis, &f.P10ExcessPct, &f.P50ExcessPct, &f.P90ExcessPct,
		&f.IntervalAnchor, &f.AbstainReason, &f.PendingReason, &f.VoidReason, &voidedAt, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	var err error
	if f.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if f.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	if voidedAt.Valid {
		tm, err := parseTime(voidedAt.String)
		if err != nil {
			return nil, err
		}
		f.VoidedAt = &tm
	}
	return &f, nil
}

const evaluationCols = `forecast_id, settlement_spec_version, market, code, horizon_trading_days,
	start_trading_date, due_trading_date, raw_start_close, raw_end_close,
	derived_adj_start_close, derived_adj_end_close, spy_raw_start_close, spy_raw_end_close,
	spy_derived_adj_start_close, spy_derived_adj_end_close, rehab_cutoff_date,
	settlement_rehab_digest, stock_return_pct, spy_return_pct, excess_return_vs_spy,
	outcome, prob_outperform_spy, brier_score, settled_at`

func scanResearchEvaluation(row rowScanner) (*ResearchEvaluation, error) {
	var ev ResearchEvaluation
	var settledAt string
	if err := row.Scan(
		&ev.ForecastID, &ev.SettlementSpecVersion, &ev.Market, &ev.Code, &ev.HorizonTradingDays,
		&ev.StartTradingDate, &ev.DueTradingDate, &ev.RawStartClose, &ev.RawEndClose,
		&ev.DerivedAdjStartClose, &ev.DerivedAdjEndClose, &ev.SPYRawStartClose, &ev.SPYRawEndClose,
		&ev.SPYDerivedAdjStartClose, &ev.SPYDerivedAdjEndClose, &ev.RehabCutoffDate,
		&ev.SettlementRehabDigest, &ev.StockReturnPct, &ev.SPYReturnPct, &ev.ExcessReturnVsSPY,
		&ev.Outcome, &ev.ProbOutperformSPY, &ev.BrierScore, &settledAt,
	); err != nil {
		return nil, err
	}
	var err error
	if ev.SettledAt, err = parseTime(settledAt); err != nil {
		return nil, err
	}
	return &ev, nil
}

const lessonCols = `id, source_job_id, settlement_spec_version, horizon_trading_days, category, governance_status,
	summary, window_start_date, window_end_date, n_raw, n_eff, in_sample_bss_fixed,
	holdout_window_start, holdout_window_end, holdout_n_eff, holdout_bss_fixed,
	approved_by_admin, approval_note, approved_at, created_at, updated_at`

func scanResearchLesson(row rowScanner) (*ResearchLesson, error) {
	var l ResearchLesson
	var approvedInt int
	var approvedAt sql.NullString
	var createdAt, updatedAt string
	if err := row.Scan(
		&l.ID, &l.SourceJobID, &l.SettlementSpecVersion, &l.HorizonTradingDays, &l.Category, &l.GovernanceStatus,
		&l.Summary, &l.WindowStartDate, &l.WindowEndDate, &l.NRaw, &l.NEff, &l.InSampleBSSFixed,
		&l.HoldoutWindowStart, &l.HoldoutWindowEnd, &l.HoldoutNEff, &l.HoldoutBSSFixed,
		&approvedInt, &l.ApprovalNote, &approvedAt, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	l.ApprovedByAdmin = approvedInt == 1
	l.StatusLabel = lessonStatusLabel(l.GovernanceStatus)
	var err error
	if l.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if l.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	if approvedAt.Valid {
		tm, err := parseTime(approvedAt.String)
		if err != nil {
			return nil, err
		}
		l.ApprovedAt = &tm
	}
	return &l, nil
}
