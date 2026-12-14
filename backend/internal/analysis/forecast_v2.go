package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	SchemaVersionV2          = 2
	KindClosingEval          = "closing_eval"
	BaselinePromptVersionV4  = "daily_baseline/v4"
	ClosingEvalPromptVersion = "closing_eval/v1"

	// MaxHistoricalContextBytes 是注入提示词的历史 Thesis/Forecast/Lesson 严格字节上限（16 KiB，BRIEF-M4 v3 §2.2-3）。
	MaxHistoricalContextBytes = 16 << 10
	// MaxHistoricalSnippetRunes 是单条历史模型输出文本回注时的最大字符数上限（防提示词膨胀与注入）。
	MaxHistoricalSnippetRunes = 240

	ForecastInputQuantified = "quantified"
	ForecastInputAbstained  = "abstained_insufficient_data"

	ProbBasisUnverifiedNeutral = "unverified_neutral_default"
	ProbBasisSubjectiveAdjust  = "subjective_prior_adjustment"
	ProbBasisInsufficient      = "insufficient_to_quantify"

	IntervalAnchorRV20Parametric = "rv20_parametric_scale_unverified"
)

var validHorizons = map[int]bool{5: true, 21: true, 63: true}

// ClaimRequest 是执行器在 POST /api/v1/analysis/executor/claim 可选声明的能力协商体（D4）。
// 旧执行器发空请求体时自动回退为 MaxSchemaVersion=1 + ["daily_report","daily_baseline"]。
type ClaimRequest struct {
	MaxSchemaVersion int      `json:"max_schema_version,omitempty"`
	SupportedKinds   []string `json:"supported_kinds,omitempty"`
}

// NormalizeClaimCaps 校验并归一化执行器能力声明：未知 kind 或非法版本直接返回错误（400）。
func NormalizeClaimCaps(req *ClaimRequest) (int, map[string]time.Duration, error) {
	allLeases := AllowedLeasesM4B()
	if req == nil || (req.MaxSchemaVersion == 0 && len(req.SupportedKinds) == 0) {
		return SchemaVersion, map[string]time.Duration{
			KindDailyReport:   LeaseDuration,
			KindDailyBaseline: BaselineLeaseDuration,
		}, nil
	}
	maxVer := req.MaxSchemaVersion
	if maxVer == 0 {
		maxVer = SchemaVersion
	}
	if maxVer < 1 || maxVer > SchemaVersionV3 {
		return 0, nil, fmt.Errorf("不支持的 max_schema_version=%d（允许 1..%d）", req.MaxSchemaVersion, SchemaVersionV3)
	}
	if len(req.SupportedKinds) == 0 {
		return maxVer, map[string]time.Duration{
			KindDailyReport:   LeaseDuration,
			KindDailyBaseline: BaselineLeaseDuration,
		}, nil
	}
	leases := make(map[string]time.Duration, len(req.SupportedKinds))
	for _, k := range req.SupportedKinds {
		k = strings.TrimSpace(k)
		d, ok := allLeases[k]
		if !ok {
			return 0, nil, fmt.Errorf("不支持的 task kind: %q", k)
		}
		// closing_eval 仅支持 schema_version=2；若执行器仅声明 v1 则不纳入可领集合
		if k == KindClosingEval && maxVer < SchemaVersionV2 {
			continue
		}
		leases[k] = d
	}
	if len(leases) == 0 {
		return 0, nil, errors.New("执行器可领取的受支持 kind 集合为空")
	}
	return maxVer, leases, nil
}

// AllowedLeasesM4B 返回包含 closing_eval 在内的全量受支持 kind → 租约时长映射。
func AllowedLeasesM4B() map[string]time.Duration {
	return map[string]time.Duration{
		KindDailyReport:   LeaseDuration,
		KindDailyBaseline: BaselineLeaseDuration,
		KindClosingEval:   BaselineLeaseDuration,
	}
}

// ---- ReportV2 双版本严格契约（D4 / S1 / R-S1） ----

type HorizonForecastV2 struct {
	HorizonTradingDays int     `json:"horizon_trading_days"`
	ForecastStatus     string  `json:"forecast_status"`
	ProbOutperformSPY  *string `json:"prob_outperform_spy,omitempty"`
	ProbBasis          string  `json:"prob_basis"`
	P10ExcessPct       *string `json:"p10_excess_pct,omitempty"`
	P50ExcessPct       *string `json:"p50_excess_pct,omitempty"`
	P90ExcessPct       *string `json:"p90_excess_pct,omitempty"`
	IntervalAnchor     string  `json:"interval_anchor,omitempty"`
	AbstainReason      string  `json:"abstain_reason,omitempty"`
}

type HoldingViewV2 struct {
	Code                  string              `json:"code"`
	ThesisSummary         string              `json:"thesis_summary"`
	BullCase              string              `json:"bull_case,omitempty"`
	BearPremortem         string              `json:"bear_premortem"`
	InvalidationCondition string              `json:"invalidation_condition"`
	ThesisAction          string              `json:"thesis_action,omitempty"` // maintain / update / invalidate
	InvalidationReason    string              `json:"invalidation_reason,omitempty"`
	Forecasts             []HorizonForecastV2 `json:"forecasts,omitempty"`
}

type CandidateLessonV2 struct {
	HorizonTradingDays int    `json:"horizon_trading_days"`
	Summary            string `json:"summary"`
}

type ClosingEvalSummaryV2 struct {
	ReviewedForecastsCount int                 `json:"reviewed_forecasts_count"`
	KeyErrorAttribution    string              `json:"key_error_attribution"`
	CandidateLessons       []CandidateLessonV2 `json:"candidate_lessons,omitempty"`
}

// ReportV2 完整保留 ReportV1 全部顶层同名同类型字段（确保回滚后旧二进制 json.Unmarshal 零报错读取，D4b），
// 并增加结构化持仓论点/预测（daily_baseline v2）与盘后复盘摘要（closing_eval v2）。
type ReportV2 struct {
	Summary          string                `json:"summary"`
	Detail           string                `json:"detail"`
	Stance           string                `json:"stance"`
	Reasons          []string              `json:"reasons,omitempty"`
	Sources          []Source              `json:"sources"`
	DataAsOf         string                `json:"data_as_of,omitempty"`
	Unknowns         []string              `json:"unknowns,omitempty"`
	Invalidation     string                `json:"invalidation"`
	InsufficientData bool                  `json:"insufficient_data"`
	HoldingViews     []HoldingViewV2       `json:"holding_views,omitempty"`
	EvalSummary      *ClosingEvalSummaryV2 `json:"eval_summary,omitempty"`
}

func (r ReportV2) ToV1() Report {
	return Report{
		Summary:          r.Summary,
		Detail:           r.Detail,
		Stance:           r.Stance,
		Reasons:          r.Reasons,
		Sources:          r.Sources,
		DataAsOf:         r.DataAsOf,
		Unknowns:         r.Unknowns,
		Invalidation:     r.Invalidation,
		InsufficientData: r.InsufficientData,
	}
}

// ValidateReportV2 校验 ReportV2 的基础字段、诚实弃权门禁（S1）、主观默认先验标注（R-S1）与概率离散网格。
func ValidateReportV2(r ReportV2) error {
	if err := ValidateReport(r.ToV1()); err != nil {
		return err
	}
	seenCode := make(map[string]bool, len(r.HoldingViews))
	for i, hv := range r.HoldingViews {
		code, err := ValidateCode(hv.Code)
		if err != nil {
			return fmt.Errorf("holding_views[%d].code 非法: %w", i, err)
		}
		if seenCode[code] {
			return fmt.Errorf("holding_views 重复出现代码 %s", code)
		}
		seenCode[code] = true
		if strings.TrimSpace(hv.ThesisSummary) == "" {
			return fmt.Errorf("holding_views[%d](%s).thesis_summary 为必填", i, code)
		}
		if strings.TrimSpace(hv.BearPremortem) == "" {
			return fmt.Errorf("holding_views[%d](%s).bear_premortem（空头反证）为必填", i, code)
		}
		if strings.TrimSpace(hv.InvalidationCondition) == "" {
			return fmt.Errorf("holding_views[%d](%s).invalidation_condition 为必填", i, code)
		}
		switch hv.ThesisAction {
		case "", "maintain", "update", "invalidate":
		default:
			return fmt.Errorf("holding_views[%d](%s).thesis_action 非法: %q", i, code, hv.ThesisAction)
		}

		seenHorizon := make(map[int]bool, len(hv.Forecasts))
		for j, fc := range hv.Forecasts {
			if !validHorizons[fc.HorizonTradingDays] {
				return fmt.Errorf("holding_views[%d].forecasts[%d]: horizon_trading_days 必须为 5/21/63", i, j)
			}
			if seenHorizon[fc.HorizonTradingDays] {
				return fmt.Errorf("holding_views[%d](%s) 重复出现期限 %d", i, code, fc.HorizonTradingDays)
			}
			seenHorizon[fc.HorizonTradingDays] = true

			switch fc.ForecastStatus {
			case ForecastInputAbstained:
				if fc.ProbOutperformSPY != nil && strings.TrimSpace(*fc.ProbOutperformSPY) != "" {
					return fmt.Errorf("holding_views[%d](%s/%dd): 弃权预测严禁填写 prob_outperform_spy（绝不伪装为 0.50）", i, code, fc.HorizonTradingDays)
				}
				if fc.ProbBasis != "" && fc.ProbBasis != ProbBasisInsufficient {
					return fmt.Errorf("holding_views[%d](%s/%dd): 弃权预测 prob_basis 必须为 %q", i, code, fc.HorizonTradingDays, ProbBasisInsufficient)
				}
				if fc.P10ExcessPct != nil || fc.P50ExcessPct != nil || fc.P90ExcessPct != nil {
					return fmt.Errorf("holding_views[%d](%s/%dd): 弃权预测严禁伪造分位区间", i, code, fc.HorizonTradingDays)
				}
				if strings.TrimSpace(fc.AbstainReason) == "" {
					return fmt.Errorf("holding_views[%d](%s/%dd): 弃权预测必须填写 abstain_reason", i, code, fc.HorizonTradingDays)
				}
			case ForecastInputQuantified:
				if fc.ProbOutperformSPY == nil {
					return fmt.Errorf("holding_views[%d](%s/%dd): 量化预测必须提供 prob_outperform_spy", i, code, fc.HorizonTradingDays)
				}
				probStr := strings.TrimSpace(*fc.ProbOutperformSPY)
				if _, ok := parseDiscreteProbabilityRat(probStr); !ok {
					return fmt.Errorf("holding_views[%d](%s/%dd): prob_outperform_spy %q 必须落在 0.05..0.95 的 0.05 离散网格上", i, code, fc.HorizonTradingDays, probStr)
				}
				if fc.ProbBasis != ProbBasisUnverifiedNeutral && fc.ProbBasis != ProbBasisSubjectiveAdjust {
					return fmt.Errorf("holding_views[%d](%s/%dd): 量化预测 prob_basis 必须显式标注 %q 或 %q（严禁宣称已验证历史胜率频率）",
						i, code, fc.HorizonTradingDays, ProbBasisUnverifiedNeutral, ProbBasisSubjectiveAdjust)
				}
				hasAnyInterval := fc.P10ExcessPct != nil || fc.P50ExcessPct != nil || fc.P90ExcessPct != nil
				if hasAnyInterval {
					if fc.P10ExcessPct == nil || fc.P50ExcessPct == nil || fc.P90ExcessPct == nil {
						return fmt.Errorf("holding_views[%d](%s/%dd): 分位区间 p10/p50/p90 必须同时提供或同时省略", i, code, fc.HorizonTradingDays)
					}
					p10, ok1 := parseFiniteRat(*fc.P10ExcessPct)
					p50, ok2 := parseFiniteRat(*fc.P50ExcessPct)
					p90, ok3 := parseFiniteRat(*fc.P90ExcessPct)
					if !ok1 || !ok2 || !ok3 || p10.Cmp(p50) > 0 || p50.Cmp(p90) > 0 {
						return fmt.Errorf("holding_views[%d](%s/%dd): 分位区间必须满足有限数值且 p10 <= p50 <= p90", i, code, fc.HorizonTradingDays)
					}
					if fc.IntervalAnchor != IntervalAnchorRV20Parametric {
						return fmt.Errorf("holding_views[%d](%s/%dd): 提供分位区间时 interval_anchor 必须为 %q（声明参数波动率缩放假设）",
							i, code, fc.HorizonTradingDays, IntervalAnchorRV20Parametric)
					}
				} else if fc.IntervalAnchor != "" {
					return fmt.Errorf("holding_views[%d](%s/%dd): 未提供分位区间时 interval_anchor 应省略", i, code, fc.HorizonTradingDays)
				}
			default:
				return fmt.Errorf("holding_views[%d](%s/%dd): 非法 forecast_status %q", i, code, fc.HorizonTradingDays, fc.ForecastStatus)
			}
		}
	}

	if r.EvalSummary != nil {
		if r.EvalSummary.ReviewedForecastsCount < 0 {
			return errors.New("eval_summary.reviewed_forecasts_count 不能为负数")
		}
		for i, cl := range r.EvalSummary.CandidateLessons {
			if !validHorizons[cl.HorizonTradingDays] {
				return fmt.Errorf("eval_summary.candidate_lessons[%d]: horizon_trading_days 必须为 5/21/63", i)
			}
			if strings.TrimSpace(cl.Summary) == "" {
				return fmt.Errorf("eval_summary.candidate_lessons[%d]: summary 不能为空", i)
			}
		}
	}
	return nil
}

func parseFiniteRat(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 24 {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

// DecodeAndValidateReportRaw 按显式 schemaVersion（1 或 2）执行 DisallowUnknownFields 严格解码与校验（D4）。
func DecodeAndValidateReportRaw(schemaVersion int, raw json.RawMessage) (v1 Report, v2 *ReportV2, canonical []byte, err error) {
	if len(raw) == 0 {
		return Report{}, nil, nil, errors.New("report 为空")
	}
	switch schemaVersion {
	case SchemaVersion:
		var r1 Report
		if err := strictDecode(raw, &r1); err != nil {
			return Report{}, nil, nil, fmt.Errorf("report v1 严格解码失败: %w", err)
		}
		if err := ValidateReport(r1); err != nil {
			return Report{}, nil, nil, err
		}
		b, err := json.MarshalIndent(r1, "", "  ")
		if err != nil {
			return Report{}, nil, nil, err
		}
		return r1, nil, b, nil
	case SchemaVersionV2:
		var r2 ReportV2
		if err := strictDecode(raw, &r2); err != nil {
			return Report{}, nil, nil, fmt.Errorf("report v2 严格解码失败: %w", err)
		}
		if err := ValidateReportV2(r2); err != nil {
			return Report{}, nil, nil, err
		}
		b, err := json.MarshalIndent(r2, "", "  ")
		if err != nil {
			return Report{}, nil, nil, err
		}
		return r2.ToV1(), &r2, b, nil
	default:
		return Report{}, nil, nil, fmt.Errorf("不支持的 schema_version=%d（仅支持 1 或 2）", schemaVersion)
	}
}

// ---- 历史记忆有界回注（<= 16 KiB，untrusted_historical_model_text: true） ----

type HistoricalThesisBrief struct {
	Code                  string `json:"code"`
	Status                string `json:"status"`
	ThesisSummary         string `json:"thesis_summary"`
	InvalidationCondition string `json:"invalidation_condition"`
	UpdatedAt             string `json:"updated_at"`
}

type HistoricalForecastBrief struct {
	Code               string `json:"code"`
	HorizonTradingDays int    `json:"horizon_trading_days"`
	StartTradingDate   string `json:"start_trading_date"`
	DueTradingDate     string `json:"due_trading_date"`
	ProbOutperformSPY  string `json:"prob_outperform_spy"`
}

type HistoricalLessonBrief struct {
	HorizonTradingDays int    `json:"horizon_trading_days"`
	GovernanceStatus   string `json:"governance_status"`
	StatusLabel        string `json:"status_label"`
	Summary            string `json:"summary"`
	NEff               int    `json:"n_eff"`
}

// HistoricalMemoryContext 是回注给盘前 v2 与盘后 closing_eval 的有界历史记忆快照（硬上限 <= 16 KiB）。
type HistoricalMemoryContext struct {
	UntrustedHistoricalModelText bool                      `json:"untrusted_historical_model_text"`
	ActiveTheses                 []HistoricalThesisBrief   `json:"active_theses"`
	OpenForecasts                []HistoricalForecastBrief `json:"open_forecasts"`
	ApprovedHeuristics           []HistoricalLessonBrief   `json:"approved_heuristics"`
	RecentEpisodicNotes          []HistoricalLessonBrief   `json:"recent_episodic_notes"`
}

func sanitizeUntrustedModelSnippet(s string, maxRunes int) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range s {
		if unicode.IsControl(r) {
			r = ' '
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteRune(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	runes := []rune(clean)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return clean
}

// BuildHistoricalMemoryContext 从 SQLite 读取当前活跃论点、待结算预测与已审启发式，
// 清洗截断所有历史模型文本（<=240 字符）并严格保证 JSON 序列化体积 <= 16 KiB。
func (s *Service) BuildHistoricalMemoryContext(ctx context.Context) (*HistoricalMemoryContext, error) {
	mem := &HistoricalMemoryContext{
		UntrustedHistoricalModelText: true,
		ActiveTheses:                 []HistoricalThesisBrief{},
		OpenForecasts:                []HistoricalForecastBrief{},
		ApprovedHeuristics:           []HistoricalLessonBrief{},
		RecentEpisodicNotes:          []HistoricalLessonBrief{},
	}

	theses, err := s.st.ListResearchTheses(ctx, store.ThesisStatusActive, 16)
	if err != nil {
		return nil, err
	}
	for _, t := range theses {
		mem.ActiveTheses = append(mem.ActiveTheses, HistoricalThesisBrief{
			Code:                  t.Code,
			Status:                t.Status,
			ThesisSummary:         sanitizeUntrustedModelSnippet(t.ThesisSummary, MaxHistoricalSnippetRunes),
			InvalidationCondition: sanitizeUntrustedModelSnippet(t.InvalidationCondition, MaxHistoricalSnippetRunes),
			UpdatedAt:             t.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}

	openRows, err := s.st.ListResearchForecastsWithEval(ctx, store.ForecastStatusOpen, "", 24)
	if err != nil {
		return nil, err
	}
	for _, row := range openRows {
		f := row.Forecast
		mem.OpenForecasts = append(mem.OpenForecasts, HistoricalForecastBrief{
			Code:               f.Code,
			HorizonTradingDays: f.HorizonTradingDays,
			StartTradingDate:   f.StartTradingDate,
			DueTradingDate:     f.DueTradingDate,
			ProbOutperformSPY:  f.ProbOutperformSPY,
		})
	}

	approved, err := s.st.ListResearchLessons(ctx, store.LessonStatusApprovedHeuristic, 12)
	if err != nil {
		return nil, err
	}
	for _, l := range approved {
		mem.ApprovedHeuristics = append(mem.ApprovedHeuristics, HistoricalLessonBrief{
			HorizonTradingDays: l.HorizonTradingDays,
			GovernanceStatus:   l.GovernanceStatus,
			StatusLabel:        l.StatusLabel,
			Summary:            sanitizeUntrustedModelSnippet(l.Summary, MaxHistoricalSnippetRunes),
			NEff:               l.NEff,
		})
	}

	episodic, err := s.st.ListResearchLessons(ctx, store.LessonStatusEpisodic, 8)
	if err != nil {
		return nil, err
	}
	for _, l := range episodic {
		mem.RecentEpisodicNotes = append(mem.RecentEpisodicNotes, HistoricalLessonBrief{
			HorizonTradingDays: l.HorizonTradingDays,
			GovernanceStatus:   l.GovernanceStatus,
			StatusLabel:        l.StatusLabel,
			Summary:            sanitizeUntrustedModelSnippet(l.Summary, MaxHistoricalSnippetRunes),
			NEff:               l.NEff,
		})
	}

	// 渐进裁剪确保序列化 JSON 严格 <= 16 KiB（优先保留活跃论点与已人工确认启发式）
	for {
		raw, merr := json.Marshal(mem)
		if merr != nil {
			return nil, merr
		}
		if len(raw) <= MaxHistoricalContextBytes {
			break
		}
		switch {
		case len(mem.RecentEpisodicNotes) > 0:
			mem.RecentEpisodicNotes = mem.RecentEpisodicNotes[:len(mem.RecentEpisodicNotes)-1]
		case len(mem.OpenForecasts) > 0:
			mem.OpenForecasts = mem.OpenForecasts[:len(mem.OpenForecasts)-1]
		case len(mem.ApprovedHeuristics) > 0:
			mem.ApprovedHeuristics = mem.ApprovedHeuristics[:len(mem.ApprovedHeuristics)-1]
		case len(mem.ActiveTheses) > 0:
			mem.ActiveTheses = mem.ActiveTheses[:len(mem.ActiveTheses)-1]
		default:
			return mem, nil
		}
	}
	return mem, nil
}

// ---- closing_eval 盘后复盘载荷与创建 ----

type ClosingEvalPayload struct {
	SchemaVersion     int                         `json:"schema_version"`
	TaskID            string                      `json:"task_id"`
	Kind              string                      `json:"kind"`
	Market            string                      `json:"market"`
	Code              string                      `json:"code"`
	TradingDate       string                      `json:"trading_date,omitempty"`
	AsOf              time.Time                   `json:"as_of"`
	Deadline          time.Time                   `json:"deadline"`
	PromptVersion     string                      `json:"prompt_version"`
	SettlementSummary SettlementRunSummary        `json:"settlement_summary"`
	CohortScorecards  []CohortScorecard           `json:"cohort_scorecards"`
	RecentSettled     []store.ResearchEvaluation  `json:"recent_settled"`
	HistoricalMemory  *HistoricalMemoryContext    `json:"historical_memory,omitempty"`
}

// CreateClosingEval 先执行确定性到期预测结算，再构建有界盘后复盘任务（schema_version=2，5m 固定租约，共享全局限流）。
func (s *Service) CreateClosingEval(
	ctx context.Context,
	tradingDate string,
	deadlineIn time.Duration,
	src SettlementMarketSource,
) (*store.AnalysisJob, error) {
	td, err := ValidateTradingDate(tradingDate)
	if err != nil {
		return nil, err
	}
	if deadlineIn <= 0 {
		deadlineIn = 60 * time.Minute
	}
	if deadlineIn > MaxDeadline {
		return nil, fmt.Errorf("相对期限不得超过 %s", MaxDeadline)
	}
	if deadlineIn < BaselineLeaseDuration {
		return nil, fmt.Errorf("closing_eval 相对期限至少 %s（一次完整执行）", BaselineLeaseDuration)
	}
	if td != "" {
		exists, err := s.st.HasDailyAnalysisJob(ctx, "US", td, KindClosingEval, BaselineCode)
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, store.ErrAnalysisDuplicate
		}
	}

	settleSum, err := s.SettleDueForecasts(ctx, src)
	if err != nil {
		return nil, err
	}
	scorecards, err := s.Scorecard(ctx, store.SettlementSpecUSRTHCloseV1)
	if err != nil {
		return nil, err
	}
	mem, err := s.BuildHistoricalMemoryContext(ctx)
	if err != nil {
		return nil, err
	}

	recentRows, err := s.st.ListResearchForecastsWithEval(ctx, store.ForecastStatusSettled, "", 20)
	if err != nil {
		return nil, err
	}
	recentEvals := make([]store.ResearchEvaluation, 0, len(recentRows))
	for _, r := range recentRows {
		if r.Evaluation != nil {
			recentEvals = append(recentEvals, *r.Evaluation)
		}
	}

	id, err := NewUUID()
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	payload := ClosingEvalPayload{
		SchemaVersion:     SchemaVersionV2,
		TaskID:            id,
		Kind:              KindClosingEval,
		Market:            "US",
		Code:              BaselineCode,
		TradingDate:       td,
		AsOf:              now,
		Deadline:          now.Add(deadlineIn),
		PromptVersion:     ClosingEvalPromptVersion,
		SettlementSummary: settleSum,
		CohortScorecards:  scorecards,
		RecentSettled:     recentEvals,
		HistoricalMemory:  mem,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, err
	}
	key, err := InputKey(id)
	if err != nil {
		return nil, err
	}
	digest, size, err := s.files.Write(key, raw, MaxInputBytes)
	if err != nil {
		return nil, err
	}
	job := store.AnalysisJob{
		ID: id, Kind: KindClosingEval, Market: "US", Code: BaselineCode,
		TradingDate: td, SchemaVersion: SchemaVersionV2, PromptVersion: ClosingEvalPromptVersion,
		MaxAttempts: MaxAttempts, CreatedAt: now, AsOf: now, Deadline: payload.Deadline,
		InputKey: key, InputDigest: digest, InputBytes: size,
	}
	if err := s.checkMetaSize(job); err != nil {
		_ = s.files.Remove(key)
		return nil, err
	}
	if err := s.st.CreateAnalysisJob(ctx, job); err != nil {
		_ = s.files.Remove(key)
		return nil, err
	}
	s.log.Info("analysis: closing_eval task created", "id", id, "trading_date", td, "settled", settleSum.SettledCount)
	return s.st.GetAnalysisJob(ctx, id)
}

// extractMemoryFromV2Completion 在任务完成前将 ReportV2 与不可变输入载荷对齐校验，
// 派生待原子写入 SQLite 的 Thesis / Forecast / Lesson 记录：
//   - F1：起点 T_0 严格只由 job.AsOf 与 NYSE 交易日历确定，严禁用陈旧缓存日线日期覆盖；
//   - F2：daily_baseline v2 必须完整覆盖组合内全部美股持仓 × {5, 21, 63} 三个标准期限（缺数据须显式弃权，严禁省略逃避分母）；
//   - F3 / S1：量化预测必须同时具备对齐 T_0 的正数个股/SPY 原始收盘价、个股 RV20 波动率以及核心财报指标（经静态证据确认为 ETF 的 trust_fund 除外）。
func (s *Service) extractMemoryFromV2Completion(
	ctx context.Context,
	job *store.AnalysisJob,
	rep ReportV2,
) (theses []store.ResearchThesis, forecasts []store.ResearchForecast, invalidated map[string]string, lessons []store.ResearchLesson, err error) {
	invalidated = make(map[string]string)

	if job.Kind == KindClosingEval {
		if len(rep.HoldingViews) > 0 {
			return nil, nil, nil, nil, errors.New("closing_eval 报告严禁携带 holding_views 新预测登记")
		}
		if rep.EvalSummary == nil {
			return nil, nil, nil, nil, errors.New("closing_eval 报告必须提供 eval_summary")
		}
	}

	if job.Kind == KindDailyBaseline {
		rawIn, rerr := s.files.Read(job.InputKey, job.InputDigest, MaxInputBytes)
		if rerr != nil {
			return nil, nil, nil, nil, fmt.Errorf("读取任务输入载荷失败: %w", rerr)
		}
		var bp BaselinePayload
		if uerr := json.Unmarshal(rawIn, &bp); uerr != nil {
			return nil, nil, nil, nil, fmt.Errorf("解析 baseline 输入载荷失败: %w", uerr)
		}

		expectedUSItems := make(map[string]BaselineItem, len(bp.Portfolio.Items))
		for _, it := range bp.Portfolio.Items {
			if it.Market == "US" || strings.HasPrefix(it.Code, "US.") {
				expectedUSItems[it.Code] = it
			}
		}

		// F1：预测观察起点 T_0 唯一由任务创建时刻 job.AsOf 与 NYSE 交易日历冻结，绝不允许被陈旧缓存日期覆盖！
		startDate := LatestCompletedNYSETradingDate(job.AsOf)

		var spyRawClose string
		spyReady := false
		quantByCode := make(map[string]market.HoldingQuantItem)
		if bp.MarketContext != nil && bp.MarketContext.HoldingsQuant != nil {
			hq := bp.MarketContext.HoldingsQuant
			if hq.SPY != nil &&
				hq.SPY.PriceHistoryStatus == market.StatusOK &&
				hq.SPY.LatestBarDate == startDate &&
				hq.SPY.LatestRawClose != nil {
				cand := strings.TrimSpace(*hq.SPY.LatestRawClose)
				if _, ok := parsePositiveRat(cand); ok {
					spyRawClose = cand
					spyReady = true
				}
			}
			for _, qi := range hq.Items {
				quantByCode[qi.Code] = qi
			}
		}

		fundByCode := make(map[string]market.FundamentalItem)
		fundamentalsSectionAvailable := false
		if bp.MarketContext != nil && bp.MarketContext.Fundamentals != nil {
			fs := bp.MarketContext.Fundamentals
			if fs.Status == market.StatusOK || fs.Status == market.StatusPartial {
				fundamentalsSectionAvailable = true
				for _, fi := range fs.Items {
					fundByCode[fi.Code] = fi
				}
			}
		}

		// F2：核对报告必须完整覆盖本次组合全部美股持仓（不允许省略缺数据标的以虚增覆盖率）
		seenHoldings := make(map[string]bool, len(rep.HoldingViews))
		for _, hv := range rep.HoldingViews {
			code, _ := ValidateCode(hv.Code)
			if _, ok := expectedUSItems[code]; !ok {
				return nil, nil, nil, nil, fmt.Errorf("holding_views 包含非本次美股组合白名单代码 %s", code)
			}
			seenHoldings[code] = true
		}
		if len(seenHoldings) != len(expectedUSItems) {
			missing := make([]string, 0, len(expectedUSItems)-len(seenHoldings))
			for code := range expectedUSItems {
				if !seenHoldings[code] {
					missing = append(missing, code)
				}
			}
			return nil, nil, nil, nil, fmt.Errorf("daily_baseline v2 漏报组合持仓 %v（缺数据持仓必须显式登记 abstained_insufficient_data，F2 门禁）", missing)
		}

		for _, hv := range rep.HoldingViews {
			code, _ := ValidateCode(hv.Code)
			// F2：每只预期美股持仓必须完整覆盖 5 / 21 / 63 全部三个标准期限（ValidateReportV2 已保证无重复且仅限 5/21/63）
			if len(hv.Forecasts) != len(validHorizons) {
				return nil, nil, nil, nil, fmt.Errorf("持仓 %s 仅提供 %d 个期限记录，必须完整覆盖 5/21/63 三个期限（F2 门禁）", code, len(hv.Forecasts))
			}

			qi, hasQuant := quantByCode[code]
			var entryRaw string
			stockQuantReady := false
			if hasQuant &&
				qi.PriceHistoryStatus == market.StatusOK &&
				qi.LatestBarDate == startDate &&
				qi.RV20Pct != nil &&
				qi.LatestRawClose != nil {
				rvStr := strings.TrimSpace(*qi.RV20Pct)
				rawStr := strings.TrimSpace(*qi.LatestRawClose)
				_, okRV := parsePositiveRat(rvStr)
				_, okRaw := parsePositiveRat(rawStr)
				if okRV && okRaw {
					entryRaw = rawStr
					stockQuantReady = true
				}
			}

			hasCoreFundamentals := hasSufficientFundamentalsForQuant(expectedUSItems[code], fundamentalsSectionAvailable, fundByCode[code])

			tID, err := NewUUID()
			if err != nil {
				return nil, nil, nil, nil, err
			}
			tStatus := store.ThesisStatusActive
			if hv.ThesisAction == "invalidate" {
				tStatus = store.ThesisStatusInvalidated
				reason := strings.TrimSpace(hv.InvalidationReason)
				if reason == "" {
					reason = hv.InvalidationCondition
				}
				invalidated[code] = reason
			}
			theses = append(theses, store.ResearchThesis{
				ID:                    tID,
				JobID:                 job.ID,
				Market:                "US",
				Code:                  code,
				ThesisSummary:         sanitizeUntrustedModelSnippet(hv.ThesisSummary, MaxHistoricalSnippetRunes),
				BullCase:              sanitizeUntrustedModelSnippet(hv.BullCase, MaxHistoricalSnippetRunes),
				BearPremortem:         sanitizeUntrustedModelSnippet(hv.BearPremortem, MaxHistoricalSnippetRunes),
				InvalidationCondition: sanitizeUntrustedModelSnippet(hv.InvalidationCondition, MaxHistoricalSnippetRunes),
				Status:                tStatus,
				InvalidationReason:    sanitizeUntrustedModelSnippet(hv.InvalidationReason, MaxHistoricalSnippetRunes),
			})

			for _, fc := range hv.Forecasts {
				if fc.ForecastStatus == ForecastInputQuantified {
					if !spyReady {
						return nil, nil, nil, nil, fmt.Errorf("基准 US.SPY 在任务起点 %s 缺少对齐日线或原始收盘价（F1/F3 门禁），持仓 %s 必须输出 abstained_insufficient_data", startDate, code)
					}
					if !stockQuantReady {
						return nil, nil, nil, nil, fmt.Errorf("持仓 %s 在任务起点 %s 缺少对齐日线、RV20 波动率锚点或有效原始收盘价（F1/S1/F3 门禁），必须诚实输出 abstained_insufficient_data", code, startDate)
					}
					if !hasCoreFundamentals {
						return nil, nil, nil, nil, fmt.Errorf("持仓 %s 缺少可用核心财报指标（F3 门禁），必须诚实输出 abstained_insufficient_data", code)
					}
				}
				dueDate, derr := AdvanceNYSETradingDays(startDate, fc.HorizonTradingDays)
				if derr != nil {
					return nil, nil, nil, nil, derr
				}
				fID, err := NewUUID()
				if err != nil {
					return nil, nil, nil, nil, err
				}
				rf := store.ResearchForecast{
					ID:                    fID,
					JobID:                 job.ID,
					ThesisID:              tID,
					SettlementSpecVersion: store.SettlementSpecUSRTHCloseV1,
					Market:                "US",
					Code:                  code,
					HorizonTradingDays:    fc.HorizonTradingDays,
					StartTradingDate:      startDate,
					DueTradingDate:        dueDate,
					EntryRawClose:         entryRaw,
					SPYEntryRawClose:      spyRawClose,
				}
				if fc.ForecastStatus == ForecastInputAbstained {
					rf.ForecastStatus = store.ForecastStatusAbstained
					rf.ProbBasis = ProbBasisInsufficient
					rf.AbstainReason = sanitizeUntrustedModelSnippet(fc.AbstainReason, MaxHistoricalSnippetRunes)
				} else {
					rf.ForecastStatus = store.ForecastStatusOpen
					rf.ProbOutperformSPY = strings.TrimSpace(*fc.ProbOutperformSPY)
					rf.ProbBasis = fc.ProbBasis
					if fc.P10ExcessPct != nil {
						rf.P10ExcessPct = strings.TrimSpace(*fc.P10ExcessPct)
						rf.P50ExcessPct = strings.TrimSpace(*fc.P50ExcessPct)
						rf.P90ExcessPct = strings.TrimSpace(*fc.P90ExcessPct)
						rf.IntervalAnchor = fc.IntervalAnchor
					}
				}
				forecasts = append(forecasts, rf)
			}
		}
	}

	if rep.EvalSummary != nil && len(rep.EvalSummary.CandidateLessons) > 0 {
		scorecards, serr := s.Scorecard(ctx, store.SettlementSpecUSRTHCloseV1)
		if serr != nil {
			return nil, nil, nil, nil, serr
		}
		scByH := make(map[int]CohortScorecard, len(scorecards))
		for _, sc := range scorecards {
			scByH[sc.HorizonTradingDays] = sc
		}
		for _, cl := range rep.EvalSummary.CandidateLessons {
			sc := scByH[cl.HorizonTradingDays]
			l, lerr := ClassifyCandidateLesson(job.ID, cl.HorizonTradingDays, cl.Summary, sc)
			if lerr != nil {
				return nil, nil, nil, nil, lerr
			}
			lessons = append(lessons, l)
		}
	}

	return theses, forecasts, invalidated, lessons, nil
}

// hasSufficientFundamentalsForQuant 判定某持仓在创建时是否具备可支撑量化预测的核心财报依据（F3 门禁）：
//   - 若经 OpenD 静态信息明确证实为 ETF/信托基金（trust_fund），无公司 10-K/10-Q 财报属证券性质使然，不因无 SEC XBRL 阻断；
//   - 其余美股公司权益（或证券类型未证实标的）必须存在状态为 ok/partial、同步态为 synced/pending_xbrl_lag 的 FundamentalItem，
//     且至少包含一项核心营收/利润率指标与一项核心现金流/流动性指标。
func hasSufficientFundamentalsForQuant(item BaselineItem, sectionOK bool, fi market.FundamentalItem) bool {
	if item.InstrumentType == "trust_fund" && item.InstrumentEvidence == "opend_static_info" {
		return true
	}
	if !sectionOK {
		return false
	}
	if fi.Code == "" || (fi.Status != market.StatusOK && fi.Status != market.StatusPartial) {
		return false
	}
	if fi.SyncState != "synced" && fi.SyncState != "pending_xbrl_lag" {
		return false
	}
	hasIncomeAnchor := nonEmptyStrPtr(fi.RevenueLatestQ) || nonEmptyStrPtr(fi.OperatingMarginPct)
	hasCashAnchor := nonEmptyStrPtr(fi.TTMFCF) || nonEmptyStrPtr(fi.TTMOCF) || nonEmptyStrPtr(fi.CashAndInvestments)
	return hasIncomeAnchor && hasCashAnchor
}

func nonEmptyStrPtr(p *string) bool {
	return p != nil && strings.TrimSpace(*p) != ""
}

// TerminateOpenM4BJobs 暴露 M4B→M4A/M3 协调回滚维护入口（D4c）。
func (s *Service) TerminateOpenM4BJobs(ctx context.Context, reason string) (int64, error) {
	return s.st.TerminateOpenM4BJobs(ctx, reason)
}
