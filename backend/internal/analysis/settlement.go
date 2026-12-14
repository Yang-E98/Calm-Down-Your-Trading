package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	// SettlementGraceTradingDays 是到期日 T_H 之后等待迟到收盘价/复权因子的宽限交易日数（BRIEF-M4 v3 §2.2-1）。
	SettlementGraceTradingDays = 10
	// knownCompanyActMask 覆盖 qotcommon.CompanyAct 已定义的 8 类标准位（1..128）；超出位（如分立等未知事件）拒绝盲算。
	knownCompanyActMask int64 = 0xFF
)

var (
	ErrSettlementDataMissing     = errors.New("settlement: 缺少常规交易时段收盘价或尚未到达常规盘收盘时刻")
	ErrAfterHoursSessionRejected = errors.New("settlement: 严禁使用盘前/盘后成交价替代常规盘收盘价")
	ErrUnresolvedCorporateAction = errors.New("settlement: 存在未知公司行动标志、非法复权因子或派生起点 <= 0")
)

// SettlementBar 表示单根不复权（RehabType_None=0）日线收盘记录。
// Session 为空或 "regular" 表示常规交易时段收盘；任何 "after_market" / "pre_market" 均被显式拒绝（R-D2）。
type SettlementBar struct {
	Date       string
	Close      string
	Session    string
	ObservedAt *time.Time
}

// SettlementMarketSource 抽象结算所需的只读原始不复权常规盘日线与 3105 公司行动接口。
type SettlementMarketSource interface {
	RawRegularDailyCloses(ctx context.Context, code, beginDate, endDate string) (bars []SettlementBar, delistedWithoutClose bool, err error)
	CorporateActions(ctx context.Context, code string) ([]opend.RehabRow, error)
}

// ObjectiveLongHaltProver 是可选的客观连续停牌证明接口（F4 门禁）：
// 单纯历史日线查询缺少某日 K 线（无论是否已超过 10 个交易日宽限窗）绝不等价于证券连续停牌，必须保持 open 待处理；
// 仅当数据源实现了本接口、对 [dueDate, observeEndDate] 返回经核实的客观连续停牌证明（confirmed=true, err=nil），
// 且复核 [dueDate, observeEndDate] 观察窗内确无任何常规盘恢复成交记录时，才允许转为 halted_beyond_10_trading_days_past_due。
type ObjectiveLongHaltProver interface {
	ConfirmedContinuousHaltPastGrace(ctx context.Context, code, dueDate, observeEndDate string) (confirmed bool, err error)
}

// OpenDSettlementSource 将 *opend.Client 适配为只读 SettlementMarketSource（KLType_Day 仅含常规交易时段，RehabType_None=0）。
type OpenDSettlementSource struct {
	Client interface {
		RequestRawDailyKL(ctx context.Context, code, beginDate, endDate string, maxBars int) ([]opend.DailyBar, error)
		RequestRehab(ctx context.Context, code string) ([]opend.RehabRow, error)
	}
}

func (o OpenDSettlementSource) RawRegularDailyCloses(ctx context.Context, code, beginDate, endDate string) ([]SettlementBar, bool, error) {
	if o.Client == nil {
		return nil, false, errors.New("opend client unavailable")
	}
	bars, err := o.Client.RequestRawDailyKL(ctx, code, beginDate, endDate, 500)
	if err != nil {
		return nil, false, err
	}
	out := make([]SettlementBar, len(bars))
	for i, b := range bars {
		out[i] = SettlementBar{
			Date:    b.Date,
			Close:   strconv.FormatFloat(b.Close, 'f', 6, 64),
			Session: "regular",
		}
	}
	return out, false, nil
}

func (o OpenDSettlementSource) CorporateActions(ctx context.Context, code string) ([]opend.RehabRow, error) {
	if o.Client == nil {
		return nil, errors.New("opend client unavailable")
	}
	return o.Client.RequestRehab(ctx, code)
}

// DerivedReturnResult 保存截至 T_H 冻结复权换算后的精确有理数收益率与落库字符串。
type DerivedReturnResult struct {
	RawStartClose        string
	RawEndClose          string
	DerivedAdjStartClose string
	DerivedAdjEndClose   string
	ReturnRat            *big.Rat
	ReturnPctStr         string
	FilteredEvents       []opend.RehabRow
}

// DeriveCutoffAdjustedReturn 严格执行 BRIEF-M4 v3 §2.2-1（回应 R-D1）的到期截止复权换算：
//   - 仅筛选 startDate < r.Date <= cutoffDueDate（即 d_j ∈ (T_0, T_H]）的公司行动；
//   - 严禁纳入 d_j > T_H 的到期后派息或拆股，确保延迟至 T_{H+k} 结算与 T_H 当日准时结算得出完全相同的收益率与胜负；
//   - 按时间升序将 P -> P * A_j + B_j 作用于 P_raw(T_0)；若含未知 CompanyActFlag、非法因子或派生起点 <= 0，返回 ErrUnresolvedCorporateAction。
func DeriveCutoffAdjustedReturn(
	rawStartStr, rawEndStr, startDate, cutoffDueDate string,
	rehabRows []opend.RehabRow,
) (*DerivedReturnResult, error) {
	rawStart, ok := parsePositiveRat(rawStartStr)
	if !ok {
		return nil, fmt.Errorf("%w: invalid raw_start_close %q", ErrSettlementDataMissing, rawStartStr)
	}
	rawEnd, ok := parsePositiveRat(rawEndStr)
	if !ok {
		return nil, fmt.Errorf("%w: invalid raw_end_close %q", ErrSettlementDataMissing, rawEndStr)
	}

	inWindow := make([]opend.RehabRow, 0, len(rehabRows))
	for _, r := range rehabRows {
		if r.Date > startDate && r.Date <= cutoffDueDate {
			inWindow = append(inWindow, r)
		}
	}
	sort.Slice(inWindow, func(i, j int) bool {
		if inWindow[i].Date != inWindow[j].Date {
			return inWindow[i].Date < inWindow[j].Date
		}
		return inWindow[i].CompanyActFlag < inWindow[j].CompanyActFlag
	})

	adjStart := new(big.Rat).Set(rawStart)
	for _, r := range inWindow {
		if r.CompanyActFlag <= 0 || (r.CompanyActFlag & ^knownCompanyActMask) != 0 {
			return nil, fmt.Errorf("%w: unsupported company_act_flag=%d on %s", ErrUnresolvedCorporateAction, r.CompanyActFlag, r.Date)
		}
		if math.IsNaN(r.FwdFactorA) || math.IsInf(r.FwdFactorA, 0) || r.FwdFactorA <= 0 ||
			math.IsNaN(r.FwdFactorB) || math.IsInf(r.FwdFactorB, 0) {
			return nil, fmt.Errorf("%w: invalid rehab factors on %s", ErrUnresolvedCorporateAction, r.Date)
		}
		aRat, okA := floatToExactDecimalRat(r.FwdFactorA)
		bRat, okB := floatToExactDecimalRat(r.FwdFactorB)
		if !okA || !okB || aRat.Sign() <= 0 {
			return nil, fmt.Errorf("%w: unparseable rehab factors on %s", ErrUnresolvedCorporateAction, r.Date)
		}
		adjStart.Mul(adjStart, aRat)
		adjStart.Add(adjStart, bRat)
		if adjStart.Sign() <= 0 {
			return nil, fmt.Errorf("%w: derived_adj_start_close <= 0 after %s", ErrUnresolvedCorporateAction, r.Date)
		}
	}

	adjEnd := new(big.Rat).Set(rawEnd)
	ret := new(big.Rat).Quo(adjEnd, adjStart)
	ret.Sub(ret, big.NewRat(1, 1))
	retPct := new(big.Rat).Mul(ret, big.NewRat(100, 1))

	return &DerivedReturnResult{
		RawStartClose:        formatRatFixed(rawStart, 6),
		RawEndClose:          formatRatFixed(rawEnd, 6),
		DerivedAdjStartClose: formatRatFixed(adjStart, 6),
		DerivedAdjEndClose:   formatRatFixed(adjEnd, 6),
		ReturnRat:            ret,
		ReturnPctStr:         formatRatFixed(retPct, 6),
		FilteredEvents:       inWindow,
	}, nil
}

func computeSettlementRehabDigest(cutoffDate string, stockEvents, spyEvents []opend.RehabRow) string {
	var b strings.Builder
	b.WriteString("settlement_rehab_v1|cutoff=")
	b.WriteString(cutoffDate)
	b.WriteString("\nstock:")
	b.WriteString(opend.CanonicalRehabDigest(stockEvents))
	b.WriteString("\nspy:")
	b.WriteString(opend.CanonicalRehabDigest(spyEvents))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func extractValidatedRegularClose(bars []SettlementBar, targetDate string) (string, error) {
	rthClose, ok := NYSERegularCloseTime(targetDate)
	if !ok {
		return "", fmt.Errorf("%w: %s is not an NYSE trading day", ErrSettlementDataMissing, targetDate)
	}
	foundAfterHours := false
	for _, b := range bars {
		if b.Date != targetDate {
			continue
		}
		sess := strings.ToLower(strings.TrimSpace(b.Session))
		if sess != "" && sess != "regular" {
			foundAfterHours = true
			continue
		}
		if b.ObservedAt != nil && b.ObservedAt.In(NYLocation()).Before(rthClose) {
			// 该报价采样早于当日实际常规盘收盘时刻（16:00 ET 或半日市 13:00 ET），尚未完结
			continue
		}
		if _, ok := parsePositiveRat(b.Close); !ok {
			continue
		}
		return strings.TrimSpace(b.Close), nil
	}
	if foundAfterHours {
		return "", ErrAfterHoursSessionRejected
	}
	return "", fmt.Errorf("%w: missing regular close for %s", ErrSettlementDataMissing, targetDate)
}

// SettlementRunSummary 汇总一轮确定性盘后结算的执行结果。
type SettlementRunSummary struct {
	AsOf               time.Time `json:"as_of"`
	MaxCompletedDate   string    `json:"max_completed_trading_date"`
	EvaluatedCandidates int      `json:"evaluated_candidates"`
	SettledCount       int       `json:"settled_count"`
	PendingGraceCount  int       `json:"pending_grace_count"`
	VoidedCount        int       `json:"voided_count"`
}

// SettleDueForecasts 纯确定性扫描并结算所有已到达常规盘收盘时刻（普通日 16:00 ET / 半日市 13:00 ET）的 open 预测：
//   - 即使关联 Thesis 已被标记 invalidated 或新建恢复论点，所有 open 预测一律照常结算计入全量成绩单（D3d）；
//   - 严格应用 (T_0, T_H] 截止复权换算（R-D1）；
//   - 10 个交易日宽限窗内缺数据保持 open(pending_settlement_data)，超宽限期按三类枚举转 voided。
func (s *Service) SettleDueForecasts(ctx context.Context, src SettlementMarketSource) (SettlementRunSummary, error) {
	now := s.now().UTC()
	maxDate := LatestCompletedNYSETradingDate(now)
	sum := SettlementRunSummary{
		AsOf:             now,
		MaxCompletedDate: maxDate,
	}
	dueList, err := s.st.ListOpenDueForecasts(ctx, maxDate, 500)
	if err != nil {
		return sum, err
	}
	if len(dueList) == 0 {
		return sum, nil
	}
	if src == nil {
		for _, f := range dueList {
			_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, "pending_settlement_data")
			sum.PendingGraceCount++
		}
		return sum, nil
	}

	type symbolCache struct {
		bars     []SettlementBar
		delisted bool
		barsErr  error
		rehab    []opend.RehabRow
		rehabErr error
	}
	cache := make(map[string]*symbolCache)
	loadSymbol := func(code, minDate, endDate string) *symbolCache {
		key := code + "|" + minDate + "|" + endDate
		if c, ok := cache[key]; ok {
			return c
		}
		bars, delisted, berr := src.RawRegularDailyCloses(ctx, code, minDate, endDate)
		rehab, rerr := src.CorporateActions(ctx, code)
		c := &symbolCache{bars: bars, delisted: delisted, barsErr: berr, rehab: rehab, rehabErr: rerr}
		cache[key] = c
		return c
	}

	for _, f := range dueList {
		rthClose, ok := NYSERegularCloseTime(f.DueTradingDate)
		if !ok || now.In(NYLocation()).Before(rthClose) {
			continue
		}
		sum.EvaluatedCandidates++
		pastDueDays := CountCompletedNYSETradingDaysAfter(f.DueTradingDate, now)

		probRat, okProb := parseDiscreteProbabilityRat(f.ProbOutperformSPY)
		if !okProb {
			// open 预测在创建时已严格校验离散网格；异常脏数据走受控作废防崩溃
			if pastDueDays > SettlementGraceTradingDays {
				if v, _ := s.st.VoidOpenForecast(ctx, f.ID, store.VoidReasonUnresolvedCorpAction); v {
					sum.VoidedCount++
				}
			}
			continue
		}

		stData := loadSymbol(f.Code, f.StartTradingDate, f.DueTradingDate)
		spyData := loadSymbol("US.SPY", f.StartTradingDate, f.DueTradingDate)

		// F4：严格区分上游临时网络/网关查询故障与客观市场事实！
		// 任何 barsErr 或 rehabErr 均属临时取数失败，无论是否超过 10 个交易日宽限窗，一律保持 open 待后续恢复后结算，严禁伪造为停牌或公司行动异常作废。
		if stData.barsErr != nil || spyData.barsErr != nil || stData.rehabErr != nil || spyData.rehabErr != nil {
			_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, "transient_upstream_query_error")
			sum.PendingGraceCount++
			continue
		}

		// 仅在上游查询成功且明确返回客观无终值退市证据时，才按 delisted_without_terminal_close 作废
		if stData.delisted {
			if v, verr := s.st.VoidOpenForecast(ctx, f.ID, store.VoidReasonDelisted); verr == nil && v {
				sum.VoidedCount++
			}
			continue
		}

		spyStartRaw, err3 := extractValidatedRegularClose(spyData.bars, f.StartTradingDate)
		if err3 != nil && f.SPYEntryRawClose != "" {
			if _, ok := parsePositiveRat(f.SPYEntryRawClose); ok && !errors.Is(err3, ErrAfterHoursSessionRejected) {
				spyStartRaw = f.SPYEntryRawClose
				err3 = nil
			}
		}
		spyEndRaw, err4 := extractValidatedRegularClose(spyData.bars, f.DueTradingDate)
		// 若连大盘基准 US.SPY 在已完成 NYSE 交易日的常规盘收盘价都尚未返回，说明数据源尚未就绪（非个股停牌），继续保持待处理！
		if err3 != nil || err4 != nil {
			_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, "pending_benchmark_regular_close")
			sum.PendingGraceCount++
			continue
		}

		stockStartRaw, err1 := extractValidatedRegularClose(stData.bars, f.StartTradingDate)
		if err1 != nil && f.EntryRawClose != "" {
			// 若上游分页未返回起点但预测行已冻结 T_0 原始常规盘收盘价，允许使用冻结起点（仍须验证非空有限正数）
			if _, ok := parsePositiveRat(f.EntryRawClose); ok && !errors.Is(err1, ErrAfterHoursSessionRejected) {
				stockStartRaw = f.EntryRawClose
				err1 = nil
			}
		}
		stockEndRaw, err2 := extractValidatedRegularClose(stData.bars, f.DueTradingDate)
		if err1 != nil || err2 != nil {
			// F4（回应 REVIEW-20261209-m4b-fixes）：严禁将“到期日缺一根日线 + 超过 10 个交易日”直接推断为连续长期停牌！
			// 上游单日历史缺口或短暂停牌次日恢复成交时，若草率 voided 会永久破坏全量成绩单样本。
			// 在缺乏可信长期停牌客观证明前，一律保持 open 待处理；待后续补齐原到期日收盘价后仍按原 (T_0, T_H] 窗口与截止公司行动结算。
			pendingReason := "missing_due_regular_close"
			if errors.Is(err1, ErrAfterHoursSessionRejected) || errors.Is(err2, ErrAfterHoursSessionRejected) {
				pendingReason = "rejected_non_regular_session_close"
			} else if err1 != nil {
				pendingReason = "missing_entry_regular_close"
			}

			if err1 == nil && !errors.Is(err2, ErrAfterHoursSessionRejected) && pastDueDays > SettlementGraceTradingDays {
				if prover, okProver := src.(ObjectiveLongHaltProver); okProver {
					observeEnd := LatestCompletedNYSETradingDate(now)
					if observeEnd > f.DueTradingDate {
						confirmed, herr := prover.ConfirmedContinuousHaltPastGrace(ctx, f.Code, f.DueTradingDate, observeEnd)
						if herr == nil && confirmed {
							obsBars, _, oerr := src.RawRegularDailyCloses(ctx, f.Code, f.DueTradingDate, observeEnd)
							if oerr == nil && !hasAnyRegularSessionBarInRange(obsBars, f.DueTradingDate, observeEnd) {
								if v, verr := s.st.VoidOpenForecast(ctx, f.ID, store.VoidReasonHaltedBeyondGrace); verr == nil && v {
									sum.VoidedCount++
								}
								continue
							}
						}
					}
				}
			}

			_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, pendingReason)
			sum.PendingGraceCount++
			continue
		}

		handleCorpActionAnomaly := func() {
			if pastDueDays <= SettlementGraceTradingDays {
				_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, "pending_corporate_action_resolution")
				sum.PendingGraceCount++
				return
			}
			if v, verr := s.st.VoidOpenForecast(ctx, f.ID, store.VoidReasonUnresolvedCorpAction); verr == nil && v {
				sum.VoidedCount++
			}
		}

		// 若创建时已冻结 entry_raw_close / spy_entry_raw_close 且上游返回了不同起点（相对误差 > 1e-5），说明上游修改了历史原始价或发生异常并股重编，进入公司行动异常处理
		if f.EntryRawClose != "" && !ratWithinRelTol(f.EntryRawClose, stockStartRaw, 1e-5) {
			handleCorpActionAnomaly()
			continue
		}
		if f.SPYEntryRawClose != "" && !ratWithinRelTol(f.SPYEntryRawClose, spyStartRaw, 1e-5) {
			handleCorpActionAnomaly()
			continue
		}

		stockRes, sErr := DeriveCutoffAdjustedReturn(stockStartRaw, stockEndRaw, f.StartTradingDate, f.DueTradingDate, stData.rehab)
		if sErr != nil {
			if errors.Is(sErr, ErrUnresolvedCorporateAction) {
				handleCorpActionAnomaly()
			} else {
				_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, "pending_settlement_data")
				sum.PendingGraceCount++
			}
			continue
		}
		spyRes, bErr := DeriveCutoffAdjustedReturn(spyStartRaw, spyEndRaw, f.StartTradingDate, f.DueTradingDate, spyData.rehab)
		if bErr != nil {
			if errors.Is(bErr, ErrUnresolvedCorporateAction) {
				handleCorpActionAnomaly()
			} else {
				_ = s.st.MarkForecastPendingSettlement(ctx, f.ID, "pending_settlement_data")
				sum.PendingGraceCount++
			}
			continue
		}

		excessRat := new(big.Rat).Sub(stockRes.ReturnRat, spyRes.ReturnRat)
		excessPctRat := new(big.Rat).Mul(excessRat, big.NewRat(100, 1))
		outcome := 0
		if excessRat.Sign() > 0 { // 精确等于 0 计为 0（Brief §2.2-1）
			outcome = 1
		}
		diff := new(big.Rat).Sub(probRat, big.NewRat(int64(outcome), 1))
		brierRat := new(big.Rat).Mul(diff, diff)

		ev := store.ResearchEvaluation{
			ForecastID:              f.ID,
			SettlementSpecVersion:   f.SettlementSpecVersion,
			Market:                  f.Market,
			Code:                    f.Code,
			HorizonTradingDays:      f.HorizonTradingDays,
			StartTradingDate:        f.StartTradingDate,
			DueTradingDate:          f.DueTradingDate,
			RawStartClose:           stockRes.RawStartClose,
			RawEndClose:             stockRes.RawEndClose,
			DerivedAdjStartClose:    stockRes.DerivedAdjStartClose,
			DerivedAdjEndClose:      stockRes.DerivedAdjEndClose,
			SPYRawStartClose:        spyRes.RawStartClose,
			SPYRawEndClose:          spyRes.RawEndClose,
			SPYDerivedAdjStartClose: spyRes.DerivedAdjStartClose,
			SPYDerivedAdjEndClose:   spyRes.DerivedAdjEndClose,
			RehabCutoffDate:         f.DueTradingDate,
			SettlementRehabDigest:   computeSettlementRehabDigest(f.DueTradingDate, stockRes.FilteredEvents, spyRes.FilteredEvents),
			StockReturnPct:          stockRes.ReturnPctStr,
			SPYReturnPct:            spyRes.ReturnPctStr,
			ExcessReturnVsSPY:       formatRatFixed(excessPctRat, 6),
			Outcome:                 outcome,
			ProbOutperformSPY:       f.ProbOutperformSPY,
			BrierScore:              formatRatFixed(brierRat, 6),
			SettledAt:               now,
		}
		inserted, ierr := s.st.SettleOpenForecast(ctx, ev)
		if ierr != nil {
			return sum, ierr
		}
		if inserted {
			sum.SettledCount++
		}
	}
	return sum, nil
}

func parsePositiveRat(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 32 {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	return r, true
}

func floatToExactDecimalRat(v float64) (*big.Rat, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, false
	}
	return new(big.Rat).SetString(strconv.FormatFloat(v, 'f', 10, 64))
}

func formatRatFixed(r *big.Rat, prec int) string {
	if r == nil {
		return "0"
	}
	return r.FloatString(prec)
}

func ratWithinRelTol(aStr, bStr string, tol float64) bool {
	a, okA := parsePositiveRat(aStr)
	b, okB := parsePositiveRat(bStr)
	if !okA || !okB {
		return false
	}
	diff := new(big.Rat).Sub(a, b)
	diff.Abs(diff)
	rel := new(big.Rat).Quo(diff, b)
	f, _ := rel.Float64()
	return f <= tol
}

// hasAnyRegularSessionBarInRange 检查 [beginDate, endDate] 闭区间内是否存在任何有效常规盘（regular / 空 session）收盘价记录。
// 一旦存在恢复成交的常规盘 K 线，即可证伪“自到期日起连续停牌”的断言。
func hasAnyRegularSessionBarInRange(bars []SettlementBar, beginDate, endDate string) bool {
	for _, b := range bars {
		if b.Date < beginDate || b.Date > endDate {
			continue
		}
		sess := strings.ToLower(strings.TrimSpace(b.Session))
		if sess != "" && sess != "regular" {
			continue
		}
		if _, ok := parsePositiveRat(b.Close); ok {
			return true
		}
	}
	return false
}
