package market

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	xbrlRetryCooldown     = 15 * time.Minute
	xbrlTagsAbsentHorizon = 48 * time.Hour
	xbrlFactRetentionDays = 2200 // 保留近 ~6 年周期事实，足可覆盖 YoY/TTM/多轮修订回放且控制单库体积
)

var (
	// D2：周期财务报表与全部对应 /A 修订表单白名单（拒绝 DEF 14A、8-K 等非完整报表帧）
	periodicXBRLForms = map[string]bool{
		"10-K": true, "10-K/A": true,
		"10-Q": true, "10-Q/A": true,
		"20-F": true, "20-F/A": true,
		"40-F": true, "40-F/A": true,
	}

	secItemTokenRe = regexp.MustCompile(`^[0-9]{1,2}\.[0-9]{2}[A-Za-z]?$`)
	secAccnRe      = regexp.MustCompile(`^[0-9]{10}-[0-9]{2}-[0-9]{6}$`)
)

// 标准 US-GAAP 与 IFRS 概念白名单（仅落库核心估值/利润/现金流/资产负债/股本标签，保持单事务毫秒级完成）。
var (
	revenueConcepts = []string{
		"RevenueFromContractWithCustomerExcludingAssessedTax",
		"RevenueFromContractWithCustomerIncludingAssessedTax",
		"Revenues",
		"SalesRevenueNet",
		"RevenuesNetOfInterestExpense",
		"Revenue",
	}
	grossProfitConcepts = []string{
		"GrossProfit",
	}
	costOfRevConcepts = []string{
		"CostOfGoodsAndServicesSold",
		"CostOfRevenue",
		"CostOfSales",
	}
	opIncomeConcepts = []string{
		"OperatingIncomeLoss",
		"ProfitLossFromOperatingActivities",
	}
	netIncomeConcepts = []string{
		"NetIncomeLoss",
		"ProfitLoss",
	}
	assetsConcepts = []string{
		"Assets",
	}
	cashConcepts = []string{
		"CashAndCashEquivalentsAtCarryingValue",
		"CashCashEquivalentsRestrictedCashAndRestrictedCashEquivalents",
		"CashAndCashEquivalents",
	}
	shortInvConcepts = []string{
		"MarketableSecuritiesCurrent",
		"ShortTermInvestments",
		"AvailableForSaleSecuritiesDebtSecuritiesCurrent",
	}
	totalDebtAggConcepts = []string{
		"DebtAndCapitalLeaseObligations",
	}
	longDebtConcepts = []string{
		"LongTermDebtNoncurrent",
		"LongTermDebt",
	}
	shortDebtConcepts = []string{
		"DebtCurrent",
		"LongTermDebtCurrent",
		"ShortTermBorrowings",
		"CommercialPaper",
	}
	ocfConcepts = []string{
		"NetCashProvidedByUsedInOperatingActivities",
		"NetCashProvidedByUsedInOperatingActivitiesContinuingOperations",
		"CashFlowsFromUsedInOperatingActivities",
	}
	capexConcepts = []string{
		"PaymentsToAcquirePropertyPlantAndEquipment",
		"PaymentsToAcquireProductiveAssets",
		"PurchaseOfPropertyPlantAndEquipmentClassifiedAsInvestingActivities",
	}
	sbcConcepts = []string{
		"ShareBasedCompensation",
		"AllocatedShareBasedCompensationExpense",
		"ExpenseFromShareBasedPaymentTransactions",
	}
	dilutedSharesConcepts = []string{
		"WeightedAverageNumberOfDilutedSharesOutstanding",
		"WeightedAverageShares",
	}

	allowedXBRLConcepts = buildAllowedConceptMap()
)

func buildAllowedConceptMap() map[string]bool {
	m := make(map[string]bool, 40)
	for _, list := range [][]string{
		revenueConcepts, grossProfitConcepts, costOfRevConcepts,
		opIncomeConcepts, netIncomeConcepts, assetsConcepts,
		cashConcepts, shortInvConcepts, totalDebtAggConcepts, longDebtConcepts, shortDebtConcepts,
		ocfConcepts, capexConcepts, sbcConcepts, dilutedSharesConcepts,
	} {
		for _, c := range list {
			m[c] = true
		}
	}
	return m
}

// secSymbolSubMeta 保存从单次 submissions/CIK{cik10}.json 提取的同步锚点与受理时间映射（0 额外请求）。
type secSymbolSubMeta struct {
	code             string
	cik              string
	ok               bool
	parseFail        bool
	accnAccepted     map[string]string // accn -> normalized RFC3339 UTC
	safetyRows       []secHistoryFilingRow
	targetAccn       string
	targetForm       string
	targetFiledDate  string
	targetAcceptedAt string
}

// parseSECItemsEntry 兼容解析 SEC submissions.filings.recent.items[i]：
// 实盘常见为逗号分隔字符串（如 "2.02,9.01"），亦兼容字符串数组（["2.02","9.01"]），严格过滤至合法条款号。
func parseSECItemsEntry(raw json.RawMessage) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
		return nil
	}
	var tokens []string
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		for _, part := range strings.Split(s, ",") {
			tokens = append(tokens, strings.TrimSpace(part))
		}
	} else {
		var arr []string
		if err := json.Unmarshal(raw, &arr); err == nil {
			for _, part := range arr {
				for _, sub := range strings.Split(part, ",") {
					tokens = append(tokens, strings.TrimSpace(sub))
				}
			}
		}
	}
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		tok = strings.TrimPrefix(strings.TrimSpace(tok), "Item ")
		tok = strings.TrimSpace(tok)
		if tok == "" || !secItemTokenRe.MatchString(tok) || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
		if len(out) >= 12 {
			break
		}
	}
	return out
}

func normalizeSECAccn(raw string) string {
	s := strings.TrimSpace(raw)
	if secAccnRe.MatchString(s) {
		return s
	}
	// 部分申报不带连字符（18 位纯数字），统一规范为 10-2-6
	if len(s) == 18 {
		allDigits := true
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return s[:10] + "-" + s[10:12] + "-" + s[12:]
		}
	}
	return ""
}

func normalizeAcceptanceTime(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000Z", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// isFilingAvailableAt 判断申报在观察时点 asOf 是否已公开可用（D2 时点可用性契约）：
//   - 有精确 accepted_at：要求 accepted_at <= asOf；
//   - 旧申报缺失 accepted_at：仅当 filed_date < ny_date(asOf) 时视为盘前已可用，防同日盘前偷看盘后才披露的报表。
func isFilingAvailableAt(acceptedAt, filedDate string, asOf time.Time, nyLoc *time.Location) bool {
	if acceptedAt != "" {
		t, err := time.Parse(time.RFC3339, acceptedAt)
		if err != nil {
			t, err = time.Parse(time.RFC3339Nano, acceptedAt)
		}
		if err != nil {
			return false
		}
		return !t.After(asOf)
	}
	if _, ok := parseStrictISODate(filedDate); !ok {
		return false
	}
	nyAsOfDate := asOf.In(nyLoc).Format("2006-01-02")
	return filedDate < nyAsOfDate
}

// collectFundamentals 基于 submissions 阶段提取的 CIK 与最新周期申报元数据，执行有界 companyfacts 同步与时点选值计算（D2）。
func (c *Collector) collectFundamentals(
	ctx context.Context,
	asOf time.Time,
	queried, omitted []string,
	metas []secSymbolSubMeta,
	usdMarketCapByCode map[string]float64,
) FundamentalsSection {
	return c.collectFundamentalsWithLimit(ctx, asOf, queried, omitted, metas, usdMarketCapByCode, MaxSyncXBRLPerCollect)
}

func (c *Collector) collectFundamentalsWithLimit(
	ctx context.Context,
	asOf time.Time,
	queried, omitted []string,
	metas []secSymbolSubMeta,
	usdMarketCapByCode map[string]float64,
	maxSyncFetches int,
) FundamentalsSection {
	now := c.nowFn().UTC()
	sec := FundamentalsSection{
		Status:       StatusUnavailable,
		Source:       "sec_edgar_xbrl",
		AsOf:         asOf,
		RetrievedAt:  now,
		QueriedCodes: []string{},
		OmittedCodes: append([]string{}, omitted...),
		FailedCodes:  []string{},
		Items:        []FundamentalItem{},
	}
	if len(queried) == 0 {
		sec.Status = StatusOK
		sec.Reason = ReasonEmptySymbols
		return sec
	}
	if c.endpoints.SECCompanyFactsTmpl == "" {
		sec.Reason = ReasonUpstreamError
		sec.FailedCodes = append(sec.FailedCodes, queried...)
		return sec
	}

	syncFetchesUsed := 0
	parseFailCount := 0
	minFactEndDate := asOf.In(c.nyLoc).AddDate(0, 0, -xbrlFactRetentionDays).Format("2006-01-02")

	for _, meta := range metas {
		if !meta.ok || meta.cik == "" {
			sec.FailedCodes = append(sec.FailedCodes, meta.code)
			if meta.parseFail {
				parseFailCount++
			}
			continue
		}
		if ctx.Err() != nil {
			sec.FailedCodes = append(sec.FailedCodes, meta.code)
			continue
		}

		item, fetched, pFail := c.resolveOneSymbolFundamentals(
			ctx, asOf, minFactEndDate, meta, usdMarketCapByCode[meta.code], syncFetchesUsed < maxSyncFetches,
		)
		if fetched {
			syncFetchesUsed++
		}
		if pFail {
			parseFailCount++
		}

		switch item.Status {
		case StatusUnavailable:
			sec.FailedCodes = append(sec.FailedCodes, meta.code)
		case StatusWarmingUp:
			sec.WarmingUpCodes = append(sec.WarmingUpCodes, meta.code)
			sec.QueriedCodes = append(sec.QueriedCodes, meta.code)
			sec.Items = append(sec.Items, item)
		default:
			if item.LatestFilingPendingXBRL {
				sec.PendingLagCodes = append(sec.PendingLagCodes, meta.code)
			}
			sec.QueriedCodes = append(sec.QueriedCodes, meta.code)
			sec.Items = append(sec.Items, item)
		}
	}

	switch {
	case len(sec.QueriedCodes) == 0:
		sec.Status = StatusUnavailable
		switch {
		case ctx.Err() != nil:
			sec.Reason = ReasonTimeout
		case parseFailCount > 0:
			sec.Reason = ReasonParseError
		default:
			sec.Reason = ReasonUpstreamError
		}
	case len(sec.FailedCodes) > 0 || len(sec.OmittedCodes) > 0 || len(sec.WarmingUpCodes) > 0 || len(sec.PendingLagCodes) > 0:
		sec.Status = StatusPartial
	default:
		sec.Status = StatusOK
	}
	return sec
}

func (c *Collector) resolveOneSymbolFundamentals(
	ctx context.Context,
	asOf time.Time,
	minFactEndDate string,
	meta secSymbolSubMeta,
	usdMarketCap float64,
	allowSyncFetch bool,
) (item FundamentalItem, didFetch bool, parseFail bool) {
	item = FundamentalItem{
		Code:      meta.code,
		CIK:       meta.cik,
		Status:    StatusUnavailable,
		SyncState: StatusUnavailable,
	}

	// 无周期性 10-K/10-Q/20-F/40-F 申报的发行人（如部分 ETF/外国私募仅发 6-K）：如实标 unknown，绝不伪造 0
	if meta.targetAccn == "" {
		item.Status = StatusPartial
		item.SyncState = "xbrl_tags_absent"
		item.UnknownReasons = []string{"no_periodic_xbrl_filing_in_submissions"}
		return item, false, false
	}

	var (
		syncState store.SECXBRLSyncState
		hasState  bool
		cached    []store.SECXBRLFactRow
	)
	if c.cache != nil {
		// 本地 SQLite 只读查询使用 500ms 独立短超时，防止外层网络预算刚到期时丢失本地已缓存旧报与同步状态
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
		if st, ok, err := c.cache.GetSECXBRLSyncState(rctx, meta.cik); err == nil && ok {
			syncState = st
			hasState = true
		}
		if rows, err := c.cache.ListSECXBRLFacts(rctx, meta.cik); err == nil {
			cached = rows
		}
		rcancel()
	}

	needsSync := !hasState || syncState.SyncedAccn != meta.targetAccn || len(cached) == 0
	prevSyncState := syncState
	outSyncState := syncState
	inCooldown := false
	if needsSync && hasState && prevSyncState.PendingAccn == meta.targetAccn {
		switch prevSyncState.SyncState {
		case "xbrl_tags_absent":
			inCooldown = true
		case "pending_xbrl_lag":
			if prevSyncState.NextRetryAt != nil && asOf.Before(*prevSyncState.NextRetryAt) {
				inCooldown = true
			}
		}
	}

	// 修复 F1 & F4：
	//   - outSyncState 用于输出与失败兜底披露（只要目标尚未确认同步，即披露待同步）；
	//   - prevSyncState 保持缓存原始状态不改写，传给 buildNextXBRLSyncState 以便在新目标到达时重新起算独立 48h 窗口，同目标则延续原首次发现时刻。
	if needsSync && !(hasState && prevSyncState.SyncState == "xbrl_tags_absent" && prevSyncState.PendingAccn == meta.targetAccn) {
		outSyncState.CIK = meta.cik
		outSyncState.SyncState = "pending_xbrl_lag"
		outSyncState.PendingAccn = meta.targetAccn
		outSyncState.PendingForm = meta.targetForm
		outSyncState.PendingFiled = meta.targetFiledDate
		item.LatestFilingPendingXBRL = true
		item.PendingForm = meta.targetForm
		item.PendingFilingDate = meta.targetFiledDate
		item.PendingAccn = meta.targetAccn
	}

	var (
		gotParseFail      bool
		refreshFailReason string
	)

	if needsSync && !inCooldown {
		if !allowSyncFetch {
			// M4A 请求预算保护：单次请求已达 2 只同步拉取上限，未缓存标的返回 warming_up，已缓存旧报标的保留旧报并提示待同步
			if len(cached) == 0 {
				item.Status = StatusWarmingUp
				item.SyncState = StatusWarmingUp
				item.LatestFilingPendingXBRL = true
				item.PendingForm = meta.targetForm
				item.PendingFilingDate = meta.targetFiledDate
				item.PendingAccn = meta.targetAccn
				item.UnknownReasons = []string{"xbrl_cache_warming_up"}
				return item, false, false
			}
			refreshFailReason = "xbrl_refresh_budget_deferred"
		} else {
			if err := c.secThrottleWait(ctx); err != nil {
				if len(cached) == 0 {
					return item, false, false
				}
				refreshFailReason = "xbrl_refresh_canceled"
			} else {
				didFetch = true
				u := fmt.Sprintf(c.endpoints.SECCompanyFactsTmpl, meta.cik)
				raw, ferr := c.http.GetWithTimeout(ctx, u, c.endpoints.SECHosts, defaultSECUserAgent, LimitSECCompanyFacts, xbrlRequestTimeout)
				if ferr != nil {
					if len(cached) == 0 {
						return item, true, false
					}
					refreshFailReason = "xbrl_refresh_upstream_error"
				} else {
					extracted, foundTarget, perr := parseSECCompanyFacts(raw, meta.cik, minFactEndDate, meta.targetAccn, meta.accnAccepted)
					if perr != nil {
						gotParseFail = true
						if len(cached) == 0 {
							return item, true, true
						}
						refreshFailReason = "xbrl_refresh_parse_error"
					} else {
						newState := buildNextXBRLSyncState(meta, prevSyncState, hasState, foundTarget, asOf)
						if c.cache != nil {
							if serr := c.cache.SaveSECXBRLFactsAndSyncState(ctx, newState, extracted); serr == nil {
								outSyncState = newState
								hasState = true
								if rows, lerr := c.cache.ListSECXBRLFacts(ctx, meta.cik); lerr == nil {
									cached = rows
								} else {
									cached = mergeFactRowsInMemory(cached, extracted)
								}
							} else {
								if len(cached) == 0 {
									return item, true, false
								}
								refreshFailReason = "xbrl_cache_persist_error"
							}
						} else {
							outSyncState = newState
							hasState = true
							cached = mergeFactRowsInMemory(cached, extracted)
						}
					}
				}
			}
		}
	} else if !needsSync && len(cached) > 0 && c.cache != nil {
		// 若已有同步事实中存在空 accepted_at 而本次 submissions 提供了精确受理时间，轻量补齐
		var patch []store.SECXBRLFactRow
		for _, f := range cached {
			if f.AcceptedAt == "" {
				if accTime := meta.accnAccepted[f.Accn]; accTime != "" {
					fCopy := f
					fCopy.AcceptedAt = accTime
					patch = append(patch, fCopy)
				}
			}
		}
		if len(patch) > 0 {
			_ = c.cache.SaveSECXBRLFactsAndSyncState(ctx, prevSyncState, patch)
			if rows, lerr := c.cache.ListSECXBRLFacts(ctx, meta.cik); lerr == nil {
				cached = rows
			}
		}
	}

	// 同时将本次 submissions 中的 accepted_at 注入内存视图，确保无磁盘缓存单测同样具备精确时点过滤
	enriched := make([]store.SECXBRLFactRow, len(cached))
	for i, f := range cached {
		if f.AcceptedAt == "" {
			if accTime := meta.accnAccepted[f.Accn]; accTime != "" {
				f.AcceptedAt = accTime
			}
		}
		enriched[i] = f
	}

	pitFacts := SelectPointInTimeFacts(enriched, asOf, c.nyLoc)
	computed := ComputeFundamentalMetrics(meta.code, meta.cik, outSyncState, pitFacts, usdMarketCap)
	if refreshFailReason != "" {
		computed.Status = StatusPartial
		hasReason := false
		for _, r := range computed.UnknownReasons {
			if r == refreshFailReason {
				hasReason = true
				break
			}
		}
		if !hasReason {
			computed.UnknownReasons = append(computed.UnknownReasons, refreshFailReason)
		}
	}
	return computed, didFetch, gotParseFail
}

// buildNextXBRLSyncState 实现 D2 跨 API 传播延迟防护：
// 唯有在提取出的事实集合中确认见到 accn == target_accn，才允许把 synced_accn 推进至 target_accn！
func buildNextXBRLSyncState(
	meta secSymbolSubMeta,
	prev store.SECXBRLSyncState,
	hasPrev bool,
	foundTarget bool,
	now time.Time,
) store.SECXBRLSyncState {
	if foundTarget {
		return store.SECXBRLSyncState{
			CIK:        meta.cik,
			SyncedAccn: meta.targetAccn,
			SyncState:  "synced",
			UpdatedAt:  now,
		}
	}
	firstSeen := now
	if hasPrev && prev.PendingAccn == meta.targetAccn && prev.FirstSeenAt != nil {
		firstSeen = *prev.FirstSeenAt
	}
	st := store.SECXBRLSyncState{
		CIK:          meta.cik,
		SyncedAccn:   prev.SyncedAccn, // 保持上一已确认编号，绝不把旧事实永久绑定到新 accn
		PendingAccn:  meta.targetAccn,
		PendingForm:  meta.targetForm,
		PendingFiled: meta.targetFiledDate,
		FirstSeenAt:  &firstSeen,
		UpdatedAt:    now,
	}
	if now.Sub(firstSeen) >= xbrlTagsAbsentHorizon {
		st.SyncState = "xbrl_tags_absent"
	} else {
		st.SyncState = "pending_xbrl_lag"
		retry := now.Add(xbrlRetryCooldown)
		st.NextRetryAt = &retry
	}
	return st
}

type rawCompanyFactsDoc struct {
	Facts map[string]map[string]struct {
		Units map[string][]struct {
			Start string      `json:"start"`
			End   string      `json:"end"`
			Val   json.Number `json:"val"`
			Accn  string      `json:"accn"`
			Form  string      `json:"form"`
			Filed string      `json:"filed"`
		} `json:"units"`
	} `json:"facts"`
}

func parseSECCompanyFacts(
	raw []byte,
	cik, minEndDate, targetAccn string,
	accnAccepted map[string]string,
) (facts []store.SECXBRLFactRow, foundTarget bool, err error) {
	var doc rawCompanyFactsDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || doc.Facts == nil {
		return nil, false, fmt.Errorf("%w: companyfacts json: %v", errParseFailure, err)
	}

	for _, tax := range []string{"us-gaap", "ifrs-full"} {
		conceptsMap, ok := doc.Facts[tax]
		if !ok {
			continue
		}
		for concept, cNode := range conceptsMap {
			if !allowedXBRLConcepts[concept] {
				continue
			}
			for unit, entries := range cNode.Units {
				cleanUnit := strings.TrimSpace(unit)
				if cleanUnit == "" || len(cleanUnit) > 16 {
					continue
				}
				for _, e := range entries {
					form := strings.ToUpper(strings.TrimSpace(e.Form))
					if !periodicXBRLForms[form] {
						continue
					}
					accn := normalizeSECAccn(e.Accn)
					if accn == "" {
						continue
					}
					if _, ok := parseStrictISODate(e.End); !ok {
						continue
					}
					if e.Start != "" {
						if _, ok := parseStrictISODate(e.Start); !ok {
							continue
						}
					}
					if _, ok := parseStrictISODate(e.Filed); !ok {
						continue
					}
					valStr, ok := sanitizeXBRLDecimal(e.Val.String())
					if !ok {
						continue
					}
					if accn == targetAccn {
						foundTarget = true
					}
					if e.End < minEndDate {
						continue
					}
					facts = append(facts, store.SECXBRLFactRow{
						CIK:        cik,
						Taxonomy:   tax,
						Concept:    concept,
						Unit:       cleanUnit,
						StartDate:  e.Start,
						EndDate:    e.End,
						Form:       form,
						Accn:       accn,
						FiledDate:  e.Filed,
						AcceptedAt: accnAccepted[accn],
						ValText:    valStr,
					})
				}
			}
		}
	}
	return facts, foundTarget, nil
}

// sanitizeXBRLDecimal 严格校验 XBRL 数值：仅接受常规十进制有限数（长度 <= 28，|v| < 1e16），
// 拒绝超长字符串、NaN/Inf 与科学计数法，防止畸形财报数值污染比率或放大快照。
func sanitizeXBRLDecimal(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > 28 {
		return "", false
	}
	dotSeen := false
	digits := 0
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if i == 0 && (ch == '+' || ch == '-') {
			continue
		}
		if ch == '.' && !dotSeen {
			dotSeen = true
			continue
		}
		if ch < '0' || ch > '9' {
			return "", false
		}
		digits++
	}
	if digits == 0 {
		return "", false
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 1e16 {
		return "", false
	}
	return v, true
}

func mergeFactRowsInMemory(existing, incoming []store.SECXBRLFactRow) []store.SECXBRLFactRow {
	type key struct {
		tax, concept, unit, start, end, accn string
	}
	m := make(map[key]store.SECXBRLFactRow, len(existing)+len(incoming))
	for _, r := range existing {
		m[key{r.Taxonomy, r.Concept, r.Unit, r.StartDate, r.EndDate, r.Accn}] = r
	}
	for _, r := range incoming {
		k := key{r.Taxonomy, r.Concept, r.Unit, r.StartDate, r.EndDate, r.Accn}
		if prev, ok := m[k]; ok {
			if prev.AcceptedAt == "" && r.AcceptedAt != "" {
				prev.AcceptedAt = r.AcceptedAt
				m[k] = prev
			}
			continue
		}
		m[k] = r
	}
	out := make([]store.SECXBRLFactRow, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// SelectPointInTimeFacts 按 D2 时点可用性契约筛选 accepted_at <= asOf 的可见事实，
// 并在同一 (taxonomy, concept, unit, start_date, end_date) 多版本申报（如原报 vs 10-Q/A、10-K/A 或后续比较列）间
// 确定性选取截至 asOf 已受理的最新版本（同秒按 filed_date 与 accn 字典序决胜），彻底杜绝回放旧任务时的后见之明。
func SelectPointInTimeFacts(rows []store.SECXBRLFactRow, asOf time.Time, nyLoc *time.Location) []store.SECXBRLFactRow {
	if nyLoc == nil {
		nyLoc = time.UTC
	}
	type periodKey struct {
		tax, concept, unit, start, end string
	}
	best := make(map[periodKey]store.SECXBRLFactRow)
	for _, r := range rows {
		if !isFilingAvailableAt(r.AcceptedAt, r.FiledDate, asOf, nyLoc) {
			continue
		}
		k := periodKey{r.Taxonomy, r.Concept, r.Unit, r.StartDate, r.EndDate}
		cur, exists := best[k]
		if !exists || isFactNewerVersion(r, cur) {
			best[k] = r
		}
	}
	out := make([]store.SECXBRLFactRow, 0, len(best))
	for _, r := range best {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Concept != out[j].Concept {
			return out[i].Concept < out[j].Concept
		}
		if out[i].EndDate != out[j].EndDate {
			return out[i].EndDate < out[j].EndDate
		}
		return out[i].Accn < out[j].Accn
	})
	return out
}

func isFactNewerVersion(cand, cur store.SECXBRLFactRow) bool {
	candT, candHasT := parseRFC3339UTC(cand.AcceptedAt)
	curT, curHasT := parseRFC3339UTC(cur.AcceptedAt)
	switch {
	case candHasT && curHasT:
		if !candT.Equal(curT) {
			return candT.After(curT)
		}
	case candHasT && !curHasT:
		// 若一方有精确受理时间而另一方来自更早/更晚申报日，先比较申报日，同日有精确时间者优先
		if cand.FiledDate != cur.FiledDate {
			return cand.FiledDate > cur.FiledDate
		}
		return true
	case !candHasT && curHasT:
		if cand.FiledDate != cur.FiledDate {
			return cand.FiledDate > cur.FiledDate
		}
		return false
	default:
		if cand.FiledDate != cur.FiledDate {
			return cand.FiledDate > cur.FiledDate
		}
	}
	if cand.FiledDate != cur.FiledDate {
		return cand.FiledDate > cur.FiledDate
	}
	return cand.Accn > cur.Accn
}

func parseRFC3339UTC(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ---- 会计期间分类、兼容 YTD 差分与比率计算（D2(c)）----

type numFact struct {
	store.SECXBRLFactRow
	val  float64
	days int // instant 事实 days == 0
}

type quarterVal struct {
	endDate string
	val     float64
	form    string
	filed   string
	accn    string
}

// ComputeFundamentalMetrics 从已通过时点过滤的 pitFacts 计算单只持仓财务比率（纯函数，便于离线回归验证）。
func ComputeFundamentalMetrics(
	code, cik string,
	syncState store.SECXBRLSyncState,
	pitFacts []store.SECXBRLFactRow,
	usdMarketCap float64,
) FundamentalItem {
	item := FundamentalItem{
		Code:      code,
		CIK:       cik,
		Status:    StatusOK,
		SyncState: syncState.SyncState,
	}
	if item.SyncState == "" {
		item.SyncState = "synced"
	}
	var unknowns []string
	addUnknown := func(reason string) {
		for _, r := range unknowns {
			if r == reason {
				return
			}
		}
		unknowns = append(unknowns, reason)
	}

	if syncState.SyncState == "pending_xbrl_lag" && syncState.PendingAccn != "" {
		item.LatestFilingPendingXBRL = true
		item.PendingForm = syncState.PendingForm
		item.PendingFilingDate = syncState.PendingFiled
		item.PendingAccn = syncState.PendingAccn
		addUnknown("latest_periodic_filing_pending_xbrl_propagation")
	} else if syncState.SyncState == "xbrl_tags_absent" {
		if syncState.PendingAccn != "" && syncState.SyncedAccn != syncState.PendingAccn {
			item.LatestFilingPendingXBRL = true
			item.PendingForm = syncState.PendingForm
			item.PendingFilingDate = syncState.PendingFiled
			item.PendingAccn = syncState.PendingAccn
		}
		addUnknown("xbrl_standard_tags_absent")
	}

	parsed := make([]numFact, 0, len(pitFacts))
	for _, f := range pitFacts {
		v, err := strconv.ParseFloat(f.ValText, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		days := 0
		if f.StartDate != "" {
			d, ok := isoDateDiffDays(f.StartDate, f.EndDate)
			if !ok || d <= 0 {
				continue
			}
			days = d
		}
		parsed = append(parsed, numFact{SECXBRLFactRow: f, val: v, days: days})
	}
	if len(parsed) == 0 {
		item.Status = StatusPartial
		addUnknown("no_available_xbrl_facts_as_of")
		item.UnknownReasons = unknowns
		return item
	}

	// 1. 确定主报告货币（按最新资产/营收事实的货币单位；严禁跨币种混合计算）
	currency := detectPrimaryCurrency(parsed)
	if currency == "" {
		item.Status = StatusPartial
		addUnknown("reporting_currency_unresolved")
		item.UnknownReasons = unknowns
		return item
	}
	item.ReportingCurrency = currency

	// 记录截至 asOf 已生效的最新报表元数据
	latestRow := latestEffectiveFilingRow(parsed, currency)
	item.LatestPeriodEnd = latestRow.EndDate
	item.LatestForm = latestRow.Form
	item.LatestFiledDate = latestRow.FiledDate
	item.LatestAccn = latestRow.Accn

	// 2. 营收单季序列、同比增速、环比与加减速
	revQs, revFY := extractQuarterlyAndAnnualSeries(parsed, revenueConcepts, currency)
	if len(revQs) > 0 {
		latestQ := revQs[len(revQs)-1]
		item.RevenueLatestQ = fmtMoneyScalarPtr(latestQ.val)
		if len(revQs) >= 2 && isConsecutiveQuarter(revQs[len(revQs)-2].endDate, latestQ.endDate) && revQs[len(revQs)-2].val > 0 {
			qoq := (latestQ.val/revQs[len(revQs)-2].val - 1.0) * 100.0
			item.RevenueQoQPct = fmtPctPtr(qoq)
		}
		yoyCur, hasYoYCur := findYoYGrowthPct(revQs, len(revQs)-1)
		if hasYoYCur {
			item.RevenueYoYPct = fmtPctPtr(yoyCur)
			if len(revQs) >= 2 {
				if yoyPrev, hasYoYPrev := findYoYGrowthPct(revQs, len(revQs)-2); hasYoYPrev {
					item.RevenuePrevYoYPct = fmtPctPtr(yoyPrev)
					item.RevenueAccelPts = fmtPctPtr(yoyCur - yoyPrev)
				}
			}
		} else {
			addUnknown("revenue_yoy_base_missing")
		}
	} else if len(revFY) >= 2 {
		// 仅披露年度报表的 20-F/40-F 发行人：用年度同比增速，不伪造单季营收
		lastFY := revFY[len(revFY)-1]
		prevFY := revFY[len(revFY)-2]
		if isApproxOneYearApart(prevFY.endDate, lastFY.endDate) && prevFY.val > 0 {
			item.RevenueYoYPct = fmtPctPtr((lastFY.val/prevFY.val - 1.0) * 100.0)
		}
		addUnknown("quarterly_revenue_absent")
	} else {
		addUnknown("missing_revenue_tag")
	}

	// 3. 毛利率与营业利润率（及同比百分点变化）
	gpQs, _ := extractQuarterlyAndAnnualSeries(parsed, grossProfitConcepts, currency)
	if len(gpQs) == 0 {
		gpQs = deriveGrossProfitFromCost(parsed, revenueConcepts, costOfRevConcepts, currency)
	}
	if len(revQs) > 0 && len(gpQs) > 0 {
		gpByEnd := mapQuarterByEnd(gpQs)
		latestRev := revQs[len(revQs)-1]
		if gp, ok := gpByEnd[latestRev.endDate]; ok && latestRev.val > 0 {
			gmCur := (gp / latestRev.val) * 100.0
			item.GrossMarginPct = fmtPctPtr(gmCur)
			if priorIdx := findPriorYearQuarterIdx(revQs, len(revQs)-1); priorIdx >= 0 {
				pRev := revQs[priorIdx]
				if pGP, okP := gpByEnd[pRev.endDate]; okP && pRev.val > 0 {
					gmPrev := (pGP / pRev.val) * 100.0
					item.GrossMarginYoYChangePts = fmtPctPtr(gmCur - gmPrev)
				}
			}
		} else {
			addUnknown("missing_gross_profit_for_latest_period")
		}
	} else {
		addUnknown("missing_gross_profit_tag")
	}

	opQs, _ := extractQuarterlyAndAnnualSeries(parsed, opIncomeConcepts, currency)
	if len(revQs) > 0 && len(opQs) > 0 {
		opByEnd := mapQuarterByEnd(opQs)
		latestRev := revQs[len(revQs)-1]
		if op, ok := opByEnd[latestRev.endDate]; ok && latestRev.val > 0 {
			omCur := (op / latestRev.val) * 100.0
			item.OperatingMarginPct = fmtPctPtr(omCur)
			if priorIdx := findPriorYearQuarterIdx(revQs, len(revQs)-1); priorIdx >= 0 {
				pRev := revQs[priorIdx]
				if pOP, okP := opByEnd[pRev.endDate]; okP && pRev.val > 0 {
					omPrev := (pOP / pRev.val) * 100.0
					item.OperatingMarginYoYPts = fmtPctPtr(omCur - omPrev)
				}
			}
		} else {
			addUnknown("missing_operating_income_for_latest_period")
		}
	} else {
		addUnknown("missing_operating_income_tag")
	}

	// 4. TTM 营收、营业利润率（同时覆盖 10-Q/10-K 与 20-F/40-F 年度披露 FPI）、经营现金流、CapEx、FCF、SBC、Economic FCF（D2(c) / M5 D4：绝不把缺标签或未映射标签当 0）
	ttmRev, revEnd, okTTMRev := computeTTMFlow(parsed, revenueConcepts, currency)
	if okTTMRev && ttmRev > 0 {
		item.TTMRevenue = fmtMoneyScalarPtr(ttmRev)
		if ttmOpInc, opEnd, okTTMOp := computeTTMFlow(parsed, opIncomeConcepts, currency); okTTMOp && opEnd == revEnd {
			item.TTMOperatingMarginPct = fmtPctPtr((ttmOpInc / ttmRev) * 100.0)
			item.TTMIncomePeriodEnd = revEnd
		}
	}

	ttmOCF, ocfEnd, okOCF := computeTTMFlow(parsed, ocfConcepts, currency)
	if okOCF {
		item.TTMOCF = fmtMoneyScalarPtr(ttmOCF)
	} else {
		addUnknown("ttm_ocf_unavailable_or_incompatible_ytd")
	}

	ttmCapEx, capexEnd, okCapEx := computeTTMFlow(parsed, capexConcepts, currency)
	if okCapEx {
		// XBRL 中 PaymentsToAcquire... 标准为正数流出；若极少数发行人按负值填报，取绝对值表示资本开支规模
		ttmCapEx = math.Abs(ttmCapEx)
		item.TTMCapEx = fmtMoneyScalarPtr(ttmCapEx)
	} else {
		addUnknown("missing_or_incompatible_capex_tag")
	}

	var ttmFCF float64
	hasTTMFCF := false
	if okOCF && okCapEx && ocfEnd == capexEnd {
		ttmFCF = ttmOCF - ttmCapEx
		hasTTMFCF = true
		item.TTMFCF = fmtMoneyScalarPtr(ttmFCF)
	} else if okOCF && okCapEx && ocfEnd != capexEnd {
		addUnknown("ocf_capex_period_end_mismatch")
	}

	ttmSBC, sbcEnd, okSBC := computeTTMFlow(parsed, sbcConcepts, currency)
	if okSBC {
		item.TTMSBC = fmtMoneyScalarPtr(ttmSBC)
		if hasTTMFCF && sbcEnd == ocfEnd {
			econFCF := ttmFCF - ttmSBC
			item.TTMEconomicFCF = fmtMoneyScalarPtr(econFCF)
			item.TTMCashFlowPeriodEnd = ocfEnd
		} else if hasTTMFCF {
			addUnknown("sbc_period_end_mismatch")
		}
	} else {
		addUnknown("missing_sbc_tag")
	}

	// FCF Yield 仅在财报货币严格为 USD 且 OpenD 3203 USD 总市值有效时计算，严禁跨币种直除！
	if hasTTMFCF {
		if currency != "USD" {
			addUnknown("non_usd_reporting_currency")
		} else if usdMarketCap > 0 {
			item.FCFYieldPct = fmtPctPtr((ttmFCF / usdMarketCap) * 100.0)
			if item.TTMEconomicFCF != nil && okSBC && sbcEnd == ocfEnd {
				econFCF := ttmFCF - ttmSBC
				item.EconomicFCFYieldPct = fmtPctPtr((econFCF / usdMarketCap) * 100.0)
			}
		} else {
			addUnknown("usd_market_cap_unavailable")
		}
	}

	// Sloan (1996) 应计项比率：(TTM Net Income - TTM OCF) / Total Assets
	ttmNI, niEnd, okNI := computeTTMFlow(parsed, netIncomeConcepts, currency)
	latestAssets, assetsEnd, okAssets := latestInstantConcept(parsed, assetsConcepts, currency)
	if okNI && okOCF && okAssets && niEnd == ocfEnd && niEnd == assetsEnd && latestAssets > 0 {
		item.AccrualRatioPct = fmtPctPtr(((ttmNI - ttmOCF) / latestAssets) * 100.0)
	} else {
		addUnknown("accrual_ratio_inputs_incomplete")
	}

	// 5. 资产负债表流动性与净现金（修复 F2：严格区分合计标签与并存组成项，要求同期末非流动债与流动债两侧完整且无重叠，否则留空并说明原因）
	cashVal, cashEnd, okCash := latestInstantConcept(parsed, cashConcepts, currency)
	if okCash {
		totalCash := cashVal
		if stInv, invEnd, okInv := latestInstantConcept(parsed, shortInvConcepts, currency); okInv && invEnd == cashEnd && stInv > 0 {
			totalCash += stInv
		}
		item.CashAndInvestments = fmtMoneyScalarPtr(totalCash)

		if totalDebt, debtReason, okDebt := resolveTotalDebtAtDate(parsed, currency, cashEnd); okDebt {
			item.TotalDebt = fmtMoneyScalarPtr(totalDebt)
			item.NetCash = fmtMoneyScalarPtr(totalCash - totalDebt)
			item.BalanceSheetPeriodEnd = cashEnd
		} else {
			addUnknown(debtReason)
		}
	} else {
		addUnknown("missing_cash_tag")
	}

	if item.TTMIncomePeriodEnd != "" && item.TTMCashFlowPeriodEnd != "" && item.BalanceSheetPeriodEnd != "" {
		if item.TTMIncomePeriodEnd != item.TTMCashFlowPeriodEnd ||
			item.TTMIncomePeriodEnd != item.BalanceSheetPeriodEnd ||
			(item.LatestPeriodEnd != "" && item.TTMIncomePeriodEnd != item.LatestPeriodEnd) {
			addUnknown("safety_inputs_period_end_mismatch")
		}
	}

	// 6. 稀释股本及同比稀释/回购增速（Pontiff & Woodgate 2008 JF）
	shQs, shFY := extractSharesSeries(parsed, dilutedSharesConcepts)
	if len(shQs) > 0 {
		lastSh := shQs[len(shQs)-1]
		if lastSh.val > 0 {
			item.DilutedSharesLatest = fmtMoneyScalarPtr(lastSh.val)
			if yoySh, okShYoY := findYoYGrowthPct(shQs, len(shQs)-1); okShYoY {
				item.DilutedSharesYoYPct = fmtPctPtr(yoySh)
			}
		}
	} else if len(shFY) > 0 {
		lastSh := shFY[len(shFY)-1]
		if lastSh.val > 0 {
			item.DilutedSharesLatest = fmtMoneyScalarPtr(lastSh.val)
			if len(shFY) >= 2 && isApproxOneYearApart(shFY[len(shFY)-2].endDate, lastSh.endDate) && shFY[len(shFY)-2].val > 0 {
				item.DilutedSharesYoYPct = fmtPctPtr((lastSh.val/shFY[len(shFY)-2].val - 1.0) * 100.0)
			}
		}
	} else {
		addUnknown("missing_diluted_shares_tag")
	}

	if item.LatestFilingPendingXBRL || (len(unknowns) > 0 && item.RevenueLatestQ == nil && item.TTMOCF == nil && item.CashAndInvestments == nil) {
		item.Status = StatusPartial
	}
	item.UnknownReasons = unknowns
	return item
}

func detectPrimaryCurrency(facts []numFact) string {
	bestEnd := ""
	bestUnit := ""
	for _, f := range facts {
		if strings.EqualFold(f.Unit, "shares") || strings.Contains(f.Unit, "/") {
			continue
		}
		if len(f.Unit) == 3 && f.EndDate >= bestEnd {
			if f.EndDate > bestEnd || f.Unit == "USD" {
				bestEnd = f.EndDate
				bestUnit = strings.ToUpper(f.Unit)
			}
		}
	}
	return bestUnit
}

func latestEffectiveFilingRow(facts []numFact, unit string) numFact {
	var best numFact
	for _, f := range facts {
		if !strings.EqualFold(f.Unit, unit) {
			continue
		}
		if best.EndDate == "" || f.EndDate > best.EndDate ||
			(f.EndDate == best.EndDate && isFactNewerVersion(f.SECXBRLFactRow, best.SECXBRLFactRow)) {
			best = f
		}
	}
	return best
}

// pickBestConcept 选择在指定单位下拥有最新报告期末日的标准标签（同期末日按标准优先级排序），
// 确保诸如 Apple 在 2018 后切换收入准则标签时自动命中当前活跃准则标签。
func pickBestConcept(facts []numFact, candidates []string, wantUnit string) (tax, concept string, ok bool) {
	bestEnd := ""
	bestRank := len(candidates) + 1
	for rank, cand := range candidates {
		for _, f := range facts {
			if f.Concept != cand || !strings.EqualFold(f.Unit, wantUnit) {
				continue
			}
			if f.EndDate > bestEnd || (f.EndDate == bestEnd && rank < bestRank) {
				bestEnd = f.EndDate
				bestRank = rank
				tax = f.Taxonomy
				concept = f.Concept
				ok = true
			}
		}
	}
	return tax, concept, ok
}

// extractQuarterlyAndAnnualSeries 在严格相同 (taxonomy, concept, unit) 内提取单季序列与完整财年序列，
// 仅在相同 start_date 且期间端点相差 75..105 天时执行 6M-3M / 9M-6M / FY-9M 兼容差分（D2(c)）。
func extractQuarterlyAndAnnualSeries(facts []numFact, candidates []string, unit string) (quarters []quarterVal, annuals []quarterVal) {
	tax, concept, ok := pickBestConcept(facts, candidates, unit)
	if !ok {
		return nil, nil
	}
	return buildConceptSeries(facts, tax, concept, unit)
}

func extractSharesSeries(facts []numFact, candidates []string) (quarters []quarterVal, annuals []quarterVal) {
	tax, concept, ok := pickBestConcept(facts, candidates, "shares")
	if !ok {
		return nil, nil
	}
	// 股本为期间加权平均数（不做累计相减，仅取单季 75..105d 与全年 345..380d）
	qMap := make(map[string]quarterVal)
	fyMap := make(map[string]quarterVal)
	for _, f := range facts {
		if f.Taxonomy != tax || f.Concept != concept || !strings.EqualFold(f.Unit, "shares") {
			continue
		}
		switch {
		case f.days >= 75 && f.days <= 105:
			qMap[f.EndDate] = quarterVal{endDate: f.EndDate, val: f.val, form: f.Form, filed: f.FiledDate, accn: f.Accn}
		case f.days >= 345 && f.days <= 380:
			fyMap[f.EndDate] = quarterVal{endDate: f.EndDate, val: f.val, form: f.Form, filed: f.FiledDate, accn: f.Accn}
		}
	}
	return sortedQuarterSlice(qMap), sortedQuarterSlice(fyMap)
}

func buildConceptSeries(facts []numFact, tax, concept, unit string) (quarters []quarterVal, annuals []quarterVal) {
	type startEnd struct{ start, end string }
	qDirect := make(map[string]numFact)
	ytd3M := make(map[startEnd]numFact)
	ytd6M := make(map[startEnd]numFact)
	ytd9M := make(map[startEnd]numFact)
	fyMap := make(map[startEnd]numFact)

	for _, f := range facts {
		if f.Taxonomy != tax || f.Concept != concept || !strings.EqualFold(f.Unit, unit) || f.StartDate == "" {
			continue
		}
		se := startEnd{f.StartDate, f.EndDate}
		switch {
		case f.days >= 75 && f.days <= 105:
			if cur, exists := qDirect[f.EndDate]; !exists || isFactNewerVersion(f.SECXBRLFactRow, cur.SECXBRLFactRow) {
				qDirect[f.EndDate] = f
			}
			ytd3M[se] = f
		case f.days >= 170 && f.days <= 200:
			ytd6M[se] = f
		case f.days >= 255 && f.days <= 290:
			ytd9M[se] = f
		case f.days >= 345 && f.days <= 380:
			fyMap[se] = f
		}
	}

	qResolved := make(map[string]quarterVal, len(qDirect)+8)
	for end, f := range qDirect {
		qResolved[end] = quarterVal{endDate: end, val: f.val, form: f.Form, filed: f.FiledDate, accn: f.Accn}
	}

	// 兼容 YTD 差分：严格要求 start_date 完全一致且相邻期末日间隔 75..105 天（防财年起算日重述或跳季错减）
	for se6, f6 := range ytd6M {
		if _, exists := qResolved[se6.end]; exists {
			continue
		}
		for se3, f3 := range ytd3M {
			if se3.start != se6.start {
				continue
			}
			if step, ok := isoDateDiffDays(se3.end, se6.end); ok && step >= 75 && step <= 105 {
				qResolved[se6.end] = quarterVal{
					endDate: se6.end, val: f6.val - f3.val, form: f6.Form, filed: f6.FiledDate, accn: f6.Accn,
				}
				break
			}
		}
	}

	for se9, f9 := range ytd9M {
		if _, exists := qResolved[se9.end]; exists {
			continue
		}
		for se6, f6 := range ytd6M {
			if se6.start != se9.start {
				continue
			}
			if step, ok := isoDateDiffDays(se6.end, se9.end); ok && step >= 75 && step <= 105 {
				qResolved[se9.end] = quarterVal{
					endDate: se9.end, val: f9.val - f6.val, form: f9.Form, filed: f9.FiledDate, accn: f9.Accn,
				}
				break
			}
		}
	}

	fyResolved := make(map[string]quarterVal, len(fyMap))
	for seFY, fFY := range fyMap {
		fyResolved[seFY.end] = quarterVal{
			endDate: seFY.end, val: fFY.val, form: fFY.Form, filed: fFY.FiledDate, accn: fFY.Accn,
		}
		if _, exists := qResolved[seFY.end]; exists {
			continue
		}
		for se9, f9 := range ytd9M {
			if se9.start != seFY.start {
				continue
			}
			if step, ok := isoDateDiffDays(se9.end, seFY.end); ok && step >= 75 && step <= 105 {
				qResolved[seFY.end] = quarterVal{
					endDate: seFY.end, val: fFY.val - f9.val, form: fFY.Form, filed: fFY.FiledDate, accn: fFY.Accn,
				}
				break
			}
		}
	}

	return sortedQuarterSlice(qResolved), sortedQuarterSlice(fyResolved)
}

func computeTTMFlow(facts []numFact, candidates []string, unit string) (ttm float64, periodEnd string, ok bool) {
	qs, fys := extractQuarterlyAndAnnualSeries(facts, candidates, unit)
	bestQEnd := ""
	if len(qs) > 0 {
		bestQEnd = qs[len(qs)-1].endDate
	}
	bestFYEnd := ""
	if len(fys) > 0 {
		bestFYEnd = fys[len(fys)-1].endDate
	}

	// 若最新期末就是完整财年（10-K / 20-F），直接采用经审计的全年累计流量，无需拼凑四季度
	if bestFYEnd != "" && bestFYEnd >= bestQEnd {
		lastFY := fys[len(fys)-1]
		return lastFY.val, lastFY.endDate, true
	}

	// 否则要求存在严格连续衔接的最近 4 个单季（每相邻两季间隔 75..105 天），缺任一季即返回 false（绝不补 0）
	if len(qs) < 4 {
		return 0, "", false
	}
	tail := qs[len(qs)-4:]
	sum := 0.0
	for i := 0; i < 4; i++ {
		if i > 0 && !isConsecutiveQuarter(tail[i-1].endDate, tail[i].endDate) {
			return 0, "", false
		}
		sum += tail[i].val
	}
	if math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, "", false
	}
	return sum, tail[3].endDate, true
}

func deriveGrossProfitFromCost(facts []numFact, revCandidates, costCandidates []string, unit string) []quarterVal {
	revQs, _ := extractQuarterlyAndAnnualSeries(facts, revCandidates, unit)
	costQs, _ := extractQuarterlyAndAnnualSeries(facts, costCandidates, unit)
	if len(revQs) == 0 || len(costQs) == 0 {
		return nil
	}
	costByEnd := mapQuarterByEnd(costQs)
	var out []quarterVal
	for _, rq := range revQs {
		if cVal, ok := costByEnd[rq.endDate]; ok {
			out = append(out, quarterVal{
				endDate: rq.endDate,
				val:     rq.val - cVal,
				form:    rq.form,
				filed:   rq.filed,
				accn:    rq.accn,
			})
		}
	}
	return out
}

func latestInstantConcept(facts []numFact, candidates []string, unit string) (val float64, endDate string, ok bool) {
	tax, concept, found := pickBestConcept(facts, candidates, unit)
	if !found {
		return 0, "", false
	}
	var best numFact
	has := false
	for _, f := range facts {
		if f.Taxonomy != tax || f.Concept != concept || !strings.EqualFold(f.Unit, unit) || f.StartDate != "" {
			continue
		}
		if !has || f.EndDate > best.EndDate || (f.EndDate == best.EndDate && isFactNewerVersion(f.SECXBRLFactRow, best.SECXBRLFactRow)) {
			best = f
			has = true
		}
	}
	if !has {
		return 0, "", false
	}
	return best.val, best.EndDate, true
}

// instantExactConceptAtDate 读取指定时点（EndDate == targetEnd, StartDate == ""）下某一确定科目的最新有效非负余额。
func instantExactConceptAtDate(facts []numFact, concept, unit, targetEnd string) (float64, bool) {
	var best numFact
	has := false
	for _, f := range facts {
		if f.Concept != concept || !strings.EqualFold(f.Unit, unit) || f.StartDate != "" || f.EndDate != targetEnd || f.val < 0 {
			continue
		}
		if !has || (f.Taxonomy == "us-gaap" && best.Taxonomy != "us-gaap") ||
			(f.Taxonomy == best.Taxonomy && isFactNewerVersion(f.SECXBRLFactRow, best.SECXBRLFactRow)) {
			best = f
			has = true
		}
	}
	if !has {
		return 0, false
	}
	return best.val, true
}

// resolveTotalDebtAtDate 计算资产负债表同一期末（cashEnd）可证明完整且不重复计数的总有息债务：
//  1. 若存在全表总债务汇总标签 DebtAndCapitalLeaseObligations 且不低于已披露分项之和，采用该汇总；
//  2. 否则要求分类资产负债表的“非流动长期债务（LongTermDebtNoncurrent）”与“流动债务”两侧在同一期末均明确披露（绝不把缺失侧当 0）：
//     - 流动债务侧优先采用汇总标签 DebtCurrent（并校验并存分项之和未超出 DebtCurrent，防漏计或重计）；
//     - 无 DebtCurrent 时，对不重叠分项 LongTermDebtCurrent + (CommercialPaper 或 ShortTermBorrowings) 求和；
//       若无 DebtCurrent 但同时出现 CommercialPaper 与 ShortTermBorrowings，因无法证明父子包含或互斥，保守弃权；
//  3. 任何单侧缺失、口径未分类（如仅有 LongTermDebt）或汇总/分项冲突，一律返回 false 并给出明确 debt_* 原因。
func resolveTotalDebtAtDate(facts []numFact, unit, cashEnd string) (total float64, unknownReason string, ok bool) {
	totAgg, hasTotAgg := instantExactConceptAtDate(facts, "DebtAndCapitalLeaseObligations", unit, cashEnd)
	ltNoncur, hasLTNoncur := instantExactConceptAtDate(facts, "LongTermDebtNoncurrent", unit, cashEnd)
	ltUnclass, hasLTUnclass := instantExactConceptAtDate(facts, "LongTermDebt", unit, cashEnd)
	curAgg, hasCurAgg := instantExactConceptAtDate(facts, "DebtCurrent", unit, cashEnd)
	ltCur, hasLTCur := instantExactConceptAtDate(facts, "LongTermDebtCurrent", unit, cashEnd)
	cp, hasCP := instantExactConceptAtDate(facts, "CommercialPaper", unit, cashEnd)
	stBorrow, hasSTBorrow := instantExactConceptAtDate(facts, "ShortTermBorrowings", unit, cashEnd)

	var (
		curDebt      float64
		curOK        bool
		curErrReason string
	)
	if hasCurAgg {
		// 校验已披露分项未超出流动债务汇总标签（例如某发行人将商业票据列在 DebtCurrent 之外）
		maxShortOther := cp + stBorrow
		if hasCP && hasSTBorrow {
			if cp > stBorrow {
				maxShortOther = cp
			} else {
				maxShortOther = stBorrow
			}
		}
		minDisjointCur := ltCur + maxShortOther
		if minDisjointCur > curAgg*(1+1e-4)+1e-2 {
			curErrReason = "debt_current_aggregate_conflict"
		} else {
			curDebt = curAgg
			curOK = true
		}
	} else if hasLTCur || hasCP || hasSTBorrow {
		if hasCP && hasSTBorrow {
			curErrReason = "debt_short_term_component_overlap_ambiguous"
		} else {
			curDebt = ltCur + cp + stBorrow
			curOK = true
		}
	}

	if hasTotAgg {
		if curErrReason != "" {
			return 0, curErrReason, false
		}
		if hasLTNoncur && curOK && (ltNoncur+curDebt) > totAgg*(1+1e-4)+1e-2 {
			return 0, "debt_total_aggregate_conflict", false
		}
		return totAgg, "", true
	}

	if curErrReason != "" {
		return 0, curErrReason, false
	}
	if hasLTNoncur && curOK {
		sum := ltNoncur + curDebt
		if hasLTUnclass && ltUnclass > sum*(1+1e-4)+1e-2 {
			return 0, "debt_long_term_aggregate_conflict", false
		}
		return sum, "", true
	}

	switch {
	case !hasLTNoncur && (hasCurAgg || hasLTCur || hasCP || hasSTBorrow || hasLTUnclass):
		return 0, "debt_noncurrent_component_missing", false
	case hasLTNoncur && !curOK:
		return 0, "debt_current_component_missing", false
	default:
		return 0, "debt_tags_absent_for_latest_balance_sheet", false
	}
}

func sortedQuarterSlice(m map[string]quarterVal) []quarterVal {
	out := make([]quarterVal, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].endDate < out[j].endDate })
	return out
}

func mapQuarterByEnd(qs []quarterVal) map[string]float64 {
	m := make(map[string]float64, len(qs))
	for _, q := range qs {
		m[q.endDate] = q.val
	}
	return m
}

func findPriorYearQuarterIdx(qs []quarterVal, curIdx int) int {
	if curIdx <= 0 || curIdx >= len(qs) {
		return -1
	}
	curEnd := qs[curIdx].endDate
	for i := curIdx - 1; i >= 0; i-- {
		if isApproxOneYearApart(qs[i].endDate, curEnd) {
			return i
		}
	}
	return -1
}

func findYoYGrowthPct(qs []quarterVal, curIdx int) (float64, bool) {
	priorIdx := findPriorYearQuarterIdx(qs, curIdx)
	if priorIdx < 0 || qs[priorIdx].val <= 0 {
		return 0, false
	}
	g := (qs[curIdx].val/qs[priorIdx].val - 1.0) * 100.0
	if math.IsNaN(g) || math.IsInf(g, 0) || math.Abs(g) >= 100000 {
		return 0, false
	}
	return g, true
}

func isConsecutiveQuarter(prevEnd, curEnd string) bool {
	d, ok := isoDateDiffDays(prevEnd, curEnd)
	return ok && d >= 75 && d <= 105
}

func isApproxOneYearApart(prevEnd, curEnd string) bool {
	d, ok := isoDateDiffDays(prevEnd, curEnd)
	return ok && d >= 348 && d <= 380
}

func isoDateDiffDays(startISO, endISO string) (int, bool) {
	t0, ok0 := parseStrictISODate(startISO)
	t1, ok1 := parseStrictISODate(endISO)
	if !ok0 || !ok1 || t1.Before(t0) {
		return 0, false
	}
	return int(t1.Sub(t0).Hours() / 24), true
}

func fmtMoneyScalarPtr(v float64) *string {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= 1e16 {
		return nil
	}
	// 对整数级财报科目输出无小数常规字符串，非整数保留两位小数
	var s string
	if math.Abs(v-math.Round(v)) < 1e-6 {
		s = fmt.Sprintf("%.0f", v)
	} else {
		s = fmt.Sprintf("%.2f", v)
	}
	if len(s) > 28 {
		return nil
	}
	return &s
}
