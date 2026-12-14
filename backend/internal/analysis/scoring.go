package analysis

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	// FrozenBSRefFixedStr 是预先冻结的常数抛硬币参考基准 Brier Score = 0.25（不可事后切换，BRIEF-M4 v3 §2.2-2 D5）。
	FrozenBSRefFixedStr = "0.250000"

	ExcessReturnBasisUnadjusted = "benchmark_relative_unadjusted_for_beta"
	ExcessReturnChineseLabel    = "相对 SPY 券商前复权超额收益（未做 Beta 风险调整，非 CAPM Alpha）"
)

var allowedDiscreteProbs = map[string]*big.Rat{
	"0.05": big.NewRat(1, 20),
	"0.10": big.NewRat(2, 20),
	"0.15": big.NewRat(3, 20),
	"0.20": big.NewRat(4, 20),
	"0.25": big.NewRat(5, 20),
	"0.30": big.NewRat(6, 20),
	"0.35": big.NewRat(7, 20),
	"0.40": big.NewRat(8, 20),
	"0.45": big.NewRat(9, 20),
	"0.50": big.NewRat(10, 20),
	"0.55": big.NewRat(11, 20),
	"0.60": big.NewRat(12, 20),
	"0.65": big.NewRat(13, 20),
	"0.70": big.NewRat(14, 20),
	"0.75": big.NewRat(15, 20),
	"0.80": big.NewRat(16, 20),
	"0.85": big.NewRat(17, 20),
	"0.90": big.NewRat(18, 20),
	"0.95": big.NewRat(19, 20),
}

func parseDiscreteProbabilityRat(s string) (*big.Rat, bool) {
	r, ok := allowedDiscreteProbs[strings.TrimSpace(s)]
	if !ok {
		return nil, false
	}
	return new(big.Rat).Set(r), true
}

// ProbabilityGroupStat 表示严格按相等精确概率值 f_k 分组统计的组内命中率与超额收益（用于精确 Murphy 三分解）。
type ProbabilityGroupStat struct {
	Prob                     string `json:"prob"`
	Count                    int    `json:"count"`
	HitRate                  string `json:"hit_rate"`
	MeanExcessReturnVsSPYPct string `json:"mean_excess_return_vs_spy"`
}

// CoarseVisualBin 仅供前端可靠性图展示使用，显式声明不代入 Murphy 恒等式（回应 D5）。
type CoarseVisualBin struct {
	RangeLabel                   string `json:"range_label"`
	Count                        int    `json:"count"`
	MeanForecastProb             string `json:"mean_forecast_prob"`
	EmpiricalHitRate             string `json:"empirical_hit_rate"`
	DiscretizedVisualSummaryOnly bool   `json:"discretized_visual_summary_only"`
	Note                         string `json:"note"`
}

// CohortScorecard 是固定按 (settlement_spec_version, horizon_trading_days) 计算的客观成绩单（BRIEF-M4 v3 §2.2-2 D5）。
type CohortScorecard struct {
	SettlementSpecVersion    string                 `json:"settlement_spec_version"`
	HorizonTradingDays       int                    `json:"horizon_trading_days"`
	WindowStartDate          string                 `json:"window_start_date,omitempty"`
	WindowEndDate            string                 `json:"window_end_date,omitempty"`
	OpenCount                int                    `json:"open_count"`
	SettledCount             int                    `json:"settled_count"`
	AbstainedCount           int                    `json:"abstained_count"`
	VoidedCount              int                    `json:"voided_count"`
	QuantifiedCoverage       *string                `json:"quantified_coverage"`
	NRaw                     int                    `json:"n_raw"`
	NEff                     int                    `json:"n_eff"`
	CorrelationNote          string                 `json:"correlation_note"`
	BSRefFixed               string                 `json:"bs_ref_fixed"`
	BrierScore               *string                `json:"brier_score"`
	BSSFixed                 *string                `json:"bss_fixed"`
	BSSClimatology           *string                `json:"bss_climatology"`
	BSSClimatologyReason     string                 `json:"bss_climatology_reason,omitempty"`
	MurphyReliability        *string                `json:"murphy_reliability"`
	MurphyResolution         *string                `json:"murphy_resolution"`
	MurphyUncertainty        *string                `json:"murphy_uncertainty"`
	MurphyIdentityExact      bool                   `json:"murphy_identity_exact"`
	MeanExcessReturnVsSPYPct *string                `json:"mean_excess_return_vs_spy"`
	ExcessReturnBasis        string                 `json:"excess_return_basis"`
	ExcessReturnLabel        string                 `json:"excess_return_label"`
	InterpretationNote       string                 `json:"interpretation_note"`
	ExactProbabilityGroups   []ProbabilityGroupStat `json:"exact_probability_groups"`
	CoarseVisualBins         []CoarseVisualBin      `json:"coarse_visual_bins"`

	bssFixedRat *big.Rat
}

// ComputeNonOverlappingClusters 计算保守的非重叠结算簇数 N_eff（回应 S3 / D5）：
//  1. 同一结算日 due_trading_date 的多只持仓预测先聚为单簇 [min(start_trading_date), due_trading_date]（防截面相关虚增）；
//  2. 按结算日升序排列，贪心选取满足 next.start_trading_date >= prev.due_trading_date 的互不重叠窗口（防滚动窗口重叠虚增）。
func ComputeNonOverlappingClusters(evals []store.ResearchEvaluation) int {
	if len(evals) == 0 {
		return 0
	}
	byDue := make(map[string]string) // dueDate -> minStartDate
	for _, ev := range evals {
		if prevStart, exists := byDue[ev.DueTradingDate]; !exists || ev.StartTradingDate < prevStart {
			byDue[ev.DueTradingDate] = ev.StartTradingDate
		}
	}
	type interval struct {
		start string
		end   string
	}
	clusters := make([]interval, 0, len(byDue))
	for due, st := range byDue {
		clusters = append(clusters, interval{start: st, end: due})
	}
	sort.Slice(clusters, func(i, j int) bool {
		if clusters[i].end != clusters[j].end {
			return clusters[i].end < clusters[j].end
		}
		return clusters[i].start > clusters[j].start
	})
	nEff := 0
	lastEnd := ""
	for _, c := range clusters {
		if lastEnd == "" || c.start >= lastEnd {
			nEff++
			lastEnd = c.end
		}
	}
	return nEff
}

// ComputeCohortScorecard 使用精确有理数运算生成单一同群成绩单，严格保证 Murphy (1973) BS == REL - RES + UNC 零误差恒等成立。
func ComputeCohortScorecard(
	specVersion string,
	horizonDays int,
	counts store.ForecastCohortCounts,
	evals []store.ResearchEvaluation,
) (CohortScorecard, error) {
	if specVersion == "" {
		specVersion = store.SettlementSpecUSRTHCloseV1
	}
	sc := CohortScorecard{
		SettlementSpecVersion:  specVersion,
		HorizonTradingDays:     horizonDays,
		OpenCount:              counts.OpenCount,
		SettledCount:           len(evals),
		AbstainedCount:         counts.AbstainedCount,
		VoidedCount:            counts.VoidedCount,
		NRaw:                   len(evals),
		NEff:                   ComputeNonOverlappingClusters(evals),
		CorrelationNote:        "同日多股与滚动重叠预测非独立试验；治理门槛严格以非重叠有效簇数 n_eff 为准",
		BSRefFixed:             FrozenBSRefFixedStr,
		ExcessReturnBasis:      ExcessReturnBasisUnadjusted,
		ExcessReturnLabel:      ExcessReturnChineseLabel,
		InterpretationNote:     "bss_fixed > 0 仅表示当前样本窗口内优于 0.25 预冻结常数基准，不等同于统计证明样本外泛化能力；诚实中性(0.50)或数据不足弃权不予惩罚",
		ExactProbabilityGroups: []ProbabilityGroupStat{},
		CoarseVisualBins:       []CoarseVisualBin{},
	}

	quantifiedTotal := counts.OpenCount + len(evals) + counts.VoidedCount
	totalAll := quantifiedTotal + counts.AbstainedCount
	if totalAll > 0 {
		cov := big.NewRat(int64(quantifiedTotal), int64(totalAll))
		s := formatRatFixed(cov, 6)
		sc.QuantifiedCoverage = &s
	}

	if len(evals) == 0 {
		return sc, nil
	}

	nRat := big.NewRat(int64(len(evals)), 1)
	sumBrier := big.NewRat(0, 1)
	sumOutcome := int64(0)
	sumExcess := big.NewRat(0, 1)

	type groupAcc struct {
		probStr   string
		probRat   *big.Rat
		count     int64
		hits      int64
		excessSum *big.Rat
	}
	groupsMap := make(map[string]*groupAcc)

	minStart := evals[0].StartTradingDate
	maxDue := evals[0].DueTradingDate

	for _, ev := range evals {
		if ev.StartTradingDate < minStart {
			minStart = ev.StartTradingDate
		}
		if ev.DueTradingDate > maxDue {
			maxDue = ev.DueTradingDate
		}
		fRat, ok := parseDiscreteProbabilityRat(ev.ProbOutperformSPY)
		if !ok {
			return sc, fmt.Errorf("scoring: evaluation %s 含非离散网格概率 %q", ev.ForecastID, ev.ProbOutperformSPY)
		}
		if ev.Outcome != 0 && ev.Outcome != 1 {
			return sc, fmt.Errorf("scoring: evaluation %s 含非法二元结果 %d", ev.ForecastID, ev.Outcome)
		}
		exRat, okEx := new(big.Rat).SetString(strings.TrimSpace(ev.ExcessReturnVsSPY))
		if !okEx {
			return sc, fmt.Errorf("scoring: evaluation %s 含非法超额收益 %q", ev.ForecastID, ev.ExcessReturnVsSPY)
		}

		oRat := big.NewRat(int64(ev.Outcome), 1)
		diff := new(big.Rat).Sub(fRat, oRat)
		sq := new(big.Rat).Mul(diff, diff)
		sumBrier.Add(sumBrier, sq)
		sumOutcome += int64(ev.Outcome)
		sumExcess.Add(sumExcess, exRat)

		key := strings.TrimSpace(ev.ProbOutperformSPY)
		g, exists := groupsMap[key]
		if !exists {
			g = &groupAcc{probStr: key, probRat: fRat, excessSum: big.NewRat(0, 1)}
			groupsMap[key] = g
		}
		g.count++
		g.hits += int64(ev.Outcome)
		g.excessSum.Add(g.excessSum, exRat)
	}

	sc.WindowStartDate = minStart
	sc.WindowEndDate = maxDue

	bsRat := new(big.Rat).Quo(sumBrier, nRat)
	oBar := big.NewRat(sumOutcome, int64(len(evals)))
	oneMinusOBar := new(big.Rat).Sub(big.NewRat(1, 1), oBar)
	uncRat := new(big.Rat).Mul(oBar, oneMinusOBar)

	groupKeys := make([]string, 0, len(groupsMap))
	for k := range groupsMap {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)

	relSum := big.NewRat(0, 1)
	resSum := big.NewRat(0, 1)
	for _, k := range groupKeys {
		g := groupsMap[k]
		nkRat := big.NewRat(g.count, 1)
		okBar := big.NewRat(g.hits, g.count)

		// n_k * (f_k - \bar{o}_k)^2
		dRel := new(big.Rat).Sub(g.probRat, okBar)
		dRelSq := new(big.Rat).Mul(dRel, dRel)
		relSum.Add(relSum, new(big.Rat).Mul(nkRat, dRelSq))

		// n_k * (\bar{o}_k - \bar{o})^2
		dRes := new(big.Rat).Sub(okBar, oBar)
		dResSq := new(big.Rat).Mul(dRes, dRes)
		resSum.Add(resSum, new(big.Rat).Mul(nkRat, dResSq))

		meanEx := new(big.Rat).Quo(g.excessSum, nkRat)
		sc.ExactProbabilityGroups = append(sc.ExactProbabilityGroups, ProbabilityGroupStat{
			Prob:                     g.probStr,
			Count:                    int(g.count),
			HitRate:                  formatRatFixed(okBar, 6),
			MeanExcessReturnVsSPYPct: formatRatFixed(meanEx, 6),
		})
	}

	relRat := new(big.Rat).Quo(relSum, nRat)
	resRat := new(big.Rat).Quo(resSum, nRat)
	rhs := new(big.Rat).Sub(relRat, resRat)
	rhs.Add(rhs, uncRat)
	if bsRat.Cmp(rhs) != 0 {
		return sc, fmt.Errorf("scoring: Murphy 精确恒等式校验失败: BS=%s vs REL-RES+UNC=%s", bsRat.RatString(), rhs.RatString())
	}
	sc.MurphyIdentityExact = true

	// 预冻结固定常数基准 BS_ref,fixed = 1/4 = 0.25 -> BSS_fixed = 1 - BS / 0.25
	refFixed := big.NewRat(1, 4)
	bssFixed := new(big.Rat).Sub(big.NewRat(1, 1), new(big.Rat).Quo(bsRat, refFixed))
	sc.bssFixedRat = bssFixed

	bsStr := formatRatFixed(bsRat, 6)
	bssFixedStr := formatRatFixed(bssFixed, 6)
	relStr := formatRatFixed(relRat, 6)
	resStr := formatRatFixed(resRat, 6)
	uncStr := formatRatFixed(uncRat, 6)
	meanExTotal := formatRatFixed(new(big.Rat).Quo(sumExcess, nRat), 6)

	sc.BrierScore = &bsStr
	sc.BSSFixed = &bssFixedStr
	sc.MurphyReliability = &relStr
	sc.MurphyResolution = &resStr
	sc.MurphyUncertainty = &uncStr
	sc.MeanExcessReturnVsSPYPct = &meanExTotal

	// 气候基准零分母保护（回应 D5c）：全胜或全败时 UNC == 0，必须返回 nil + undefined_zero_uncertainty
	if uncRat.Sign() == 0 {
		sc.BSSClimatology = nil
		sc.BSSClimatologyReason = "undefined_zero_uncertainty"
	} else {
		bssClim := new(big.Rat).Sub(big.NewRat(1, 1), new(big.Rat).Quo(bsRat, uncRat))
		s := formatRatFixed(bssClim, 6)
		sc.BSSClimatology = &s
	}

	sc.CoarseVisualBins = buildCoarseVisualBins(evals)
	return sc, nil
}

func buildCoarseVisualBins(evals []store.ResearchEvaluation) []CoarseVisualBin {
	type bucketDef struct {
		label string
		lo    *big.Rat
		hi    *big.Rat
	}
	defs := []bucketDef{
		{"0.05-0.20", big.NewRat(1, 20), big.NewRat(4, 20)},
		{"0.25-0.40", big.NewRat(5, 20), big.NewRat(8, 20)},
		{"0.45-0.55", big.NewRat(9, 20), big.NewRat(11, 20)},
		{"0.60-0.75", big.NewRat(12, 20), big.NewRat(15, 20)},
		{"0.80-0.95", big.NewRat(16, 20), big.NewRat(19, 20)},
	}
	out := make([]CoarseVisualBin, 0, len(defs))
	for _, d := range defs {
		var cnt, hits int64
		probSum := big.NewRat(0, 1)
		for _, ev := range evals {
			r, ok := parseDiscreteProbabilityRat(ev.ProbOutperformSPY)
			if !ok {
				continue
			}
			if r.Cmp(d.lo) >= 0 && r.Cmp(d.hi) <= 0 {
				cnt++
				hits += int64(ev.Outcome)
				probSum.Add(probSum, r)
			}
		}
		if cnt == 0 {
			continue
		}
		cRat := big.NewRat(cnt, 1)
		out = append(out, CoarseVisualBin{
			RangeLabel:                   d.label,
			Count:                        int(cnt),
			MeanForecastProb:             formatRatFixed(new(big.Rat).Quo(probSum, cRat), 6),
			EmpiricalHitRate:             formatRatFixed(big.NewRat(hits, cnt), 6),
			DiscretizedVisualSummaryOnly: true,
			Note:                         "离散化视觉汇总，不代入 Murphy 恒等式",
		})
	}
	return out
}

// ClassifyCandidateLesson 按同群成绩单的非重叠有效簇数 N_eff 与样本内 BSS_fixed 确定经验等级（D5d）：
//   - N_eff >= 20 且 BSS_fixed > 0：进入 candidate_unvalidated 候选池（冻结训练窗口，待后续独立样本外留出验证与人工确认）；
//   - 其余情形（含 N_eff < 10 或重叠样本虚高而 N_eff < 20）：一律归入单案复盘提示 episodic_case，禁止泛化为规则。
func ClassifyCandidateLesson(jobID string, horizonDays int, summary string, sc CohortScorecard) (store.ResearchLesson, error) {
	id, err := NewUUID()
	if err != nil {
		return store.ResearchLesson{}, err
	}
	clean := sanitizeUntrustedModelSnippet(summary, MaxHistoricalSnippetRunes)
	if clean == "" {
		return store.ResearchLesson{}, errors.New("lesson summary 为空")
	}
	lesson := store.ResearchLesson{
		ID:                    id,
		SourceJobID:           jobID,
		SettlementSpecVersion: sc.SettlementSpecVersion,
		HorizonTradingDays:    horizonDays,
		Category:              store.LessonCategoryEpisodic,
		GovernanceStatus:      store.LessonStatusEpisodic,
		Summary:               clean,
		WindowStartDate:       sc.WindowStartDate,
		WindowEndDate:         sc.WindowEndDate,
		NRaw:                  sc.NRaw,
		NEff:                  sc.NEff,
	}
	if sc.BSSFixed != nil {
		lesson.InSampleBSSFixed = *sc.BSSFixed
	}
	if sc.NEff >= 20 && sc.bssFixedRat != nil && sc.bssFixedRat.Sign() > 0 {
		lesson.Category = store.LessonCategoryCandidate
		lesson.GovernanceStatus = store.LessonStatusCandidateUnvalidated
	}
	return lesson, nil
}

// Scorecard 查询全部三个标准期限（5D / 21D / 63D）的确定性成绩单。
func (s *Service) Scorecard(ctx context.Context, specVersion string) ([]CohortScorecard, error) {
	if strings.TrimSpace(specVersion) == "" {
		specVersion = store.SettlementSpecUSRTHCloseV1
	}
	horizons := []int{5, 21, 63}
	out := make([]CohortScorecard, 0, len(horizons))
	for _, h := range horizons {
		counts, err := s.st.CountForecastStatusesByCohort(ctx, specVersion, h)
		if err != nil {
			return nil, err
		}
		evals, err := s.st.ListCohortEvaluations(ctx, specVersion, h)
		if err != nil {
			return nil, err
		}
		sc, err := ComputeCohortScorecard(specVersion, h, counts, evals)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, nil
}

// ApproveLesson 执行样本外非重叠留出验证门（holdout_n_eff >= 10 且 holdout_bss_fixed > 0）并记录管理端人工确认（D5d）：
// 留出集严格限定为 start_trading_date >= lesson.WindowEndDate 的后续非重叠预测样本，严禁复用归纳期样本充当验证集。
func (s *Service) ApproveLesson(ctx context.Context, lessonID, note string) (*store.ResearchLesson, error) {
	lesson, err := s.st.GetResearchLesson(ctx, strings.TrimSpace(lessonID))
	if err != nil {
		return nil, err
	}
	if lesson.GovernanceStatus == store.LessonStatusApprovedHeuristic {
		return lesson, nil
	}
	if lesson.GovernanceStatus != store.LessonStatusCandidateUnvalidated {
		return nil, fmt.Errorf("%w: 当前状态 %q 不可晋升（仅允许 candidate_unvalidated）", store.ErrHoldoutGate, lesson.GovernanceStatus)
	}
	if lesson.WindowEndDate == "" {
		return nil, fmt.Errorf("%w: 候选经验缺少冻结归纳期末尾日期", store.ErrHoldoutGate)
	}

	allEvals, err := s.st.ListCohortEvaluations(ctx, lesson.SettlementSpecVersion, lesson.HorizonTradingDays)
	if err != nil {
		return nil, err
	}
	holdoutEvals := make([]store.ResearchEvaluation, 0)
	for _, ev := range allEvals {
		if ev.StartTradingDate >= lesson.WindowEndDate {
			holdoutEvals = append(holdoutEvals, ev)
		}
	}
	holdoutSC, err := ComputeCohortScorecard(
		lesson.SettlementSpecVersion,
		lesson.HorizonTradingDays,
		store.ForecastCohortCounts{SettledCount: len(holdoutEvals)},
		holdoutEvals,
	)
	if err != nil {
		return nil, err
	}
	if holdoutSC.NEff < 10 {
		return nil, fmt.Errorf("%w: 非重叠样本外留出簇数 holdout_n_eff=%d 不足 10", store.ErrHoldoutGate, holdoutSC.NEff)
	}
	if holdoutSC.bssFixedRat == nil || holdoutSC.bssFixedRat.Sign() <= 0 || holdoutSC.BSSFixed == nil {
		return nil, fmt.Errorf("%w: 样本外留出窗口未跑赢 0.25 固定基准 (holdout_bss_fixed=%v)", store.ErrHoldoutGate, holdoutSC.BSSFixed)
	}
	return s.st.ApproveResearchLesson(
		ctx,
		lesson.ID,
		holdoutSC.WindowStartDate,
		holdoutSC.WindowEndDate,
		holdoutSC.NEff,
		*holdoutSC.BSSFixed,
		note,
	)
}
