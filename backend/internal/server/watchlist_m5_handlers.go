package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	watchlistGetEnrichBudget    = 240 * time.Millisecond // GET /api/v1/watchlist 入口共享增广总期限（确保全链路 < 300ms）
	watchlistQuoteTimeout       = 200 * time.Millisecond
	watchlistShockFlushBudget   = 35 * time.Millisecond // GET 内机会式单批刷盘上限（锁忙时立即让出由后台单飞重试，绝不拖慢响应）
	watchlistSyncTimeout        = 8 * time.Second
	watchlistSyncHoldingsMargin = 150 * time.Millisecond
	watchlistSyncCommitMargin   = 25 * time.Millisecond
	watchlistHeldLiveCap        = 2500 * time.Millisecond
	watchlistHeldProbeInterval  = 30 * time.Second
	watchlistHeldCacheTTL       = 6 * time.Hour

	GuardrailNoticeZH = "研究姿态参考，非自动交易指令；概率为相对 SPY 主观估计（未校准），跑赢下跌大盘不等于正收益。"
	GuardrailNoticeEN = "Research posture reference only — not an automated order. Probabilities vs SPY are subjective & uncalibrated; outperforming a falling SPY does not guarantee positive returns."
)

// WatchlistQuoteSource 抽象 M5 自选页快速只读报价快照（3203，零订阅额度；测试可注入桩）。
type WatchlistQuoteSource interface {
	SecuritySnapshots(ctx context.Context, codes []string) ([]opend.BenchmarkQuote, error)
}

// WatchlistSyncSource 抽象 M5 Moomoo 自选股只读同步（3222+3213；测试可注入桩）。
type WatchlistSyncSource interface {
	SyncUserWatchlist(ctx context.Context) ([]opend.WatchlistStaticItem, error)
}

func (s *Server) SetWatchlistSources(q WatchlistQuoteSource, syncSrc WatchlistSyncSource) {
	s.mu.Lock()
	s.watchlistQuoteSrc = q
	s.watchlistSyncSrc = syncSrc
	s.mu.Unlock()
}

func (s *Server) getWatchlistQuoteSource() WatchlistQuoteSource {
	s.mu.RLock()
	override := s.watchlistQuoteSrc
	cli := s.opend
	s.mu.RUnlock()
	if override != nil {
		return override
	}
	if cli != nil {
		return cli
	}
	return nil
}

func (s *Server) getWatchlistSyncSource() WatchlistSyncSource {
	s.mu.RLock()
	override := s.watchlistSyncSrc
	cli := s.opend
	s.mu.RUnlock()
	if override != nil {
		return override
	}
	if cli != nil {
		return cli
	}
	return nil
}

type realAccountState uint8

const (
	realAcctUnobserved realAccountState = iota // 尚未从在线 OpenD 观测到实盘账户目录
	realAcctResolved                           // 在线 OpenD 已唯一锁定合格 REAL 账户
	realAcctBlocked                            // 在线 OpenD 已确认多账户歧义或无合格 REAL 账户（禁止回退历史单快照猜账户）
)

// WatchlistHoldingsCoverage 描述自选池在合并/展示 REAL 实盘持仓时的覆盖状态与降级原因（0 账号/金额泄露）。
type WatchlistHoldingsCoverage struct {
	Scope  string `json:"scope"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

func (s *Server) beginAccountObservation() (gen uint64, obsSeq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldNextObsSeq++
	return s.opendGeneration, s.heldNextObsSeq
}

func (s *Server) recordRealAccountBlocked(reason string) {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldNextObsSeq++
	s.heldAppliedObsSeq = s.heldNextObsSeq
	s.setRealAccountBlockedLocked(reason, now)
}

func (s *Server) commitAccountBlockedFenced(expectedGen, obsSeq uint64, reason string, observedAt time.Time) {
	if observedAt.IsZero() {
		observedAt = s.nowUTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opendGeneration != expectedGen || obsSeq <= s.heldAppliedObsSeq {
		return
	}
	s.heldAppliedObsSeq = obsSeq
	s.setRealAccountBlockedLocked(reason, observedAt)
}

func (s *Server) commitAccountResolvedFenced(expectedGen, obsSeq uint64, acctID string, observedAt time.Time) (uint64, bool) {
	acctID = strings.TrimSpace(acctID)
	if acctID == "" {
		return 0, false
	}
	if observedAt.IsZero() {
		observedAt = s.nowUTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opendGeneration != expectedGen || obsSeq <= s.heldAppliedObsSeq {
		return 0, false
	}
	s.heldAppliedObsSeq = obsSeq
	s.applyResolvedAccountLocked(acctID, observedAt)
	return s.heldAcctEpoch, true
}

func (s *Server) commitIdentityMismatchFenced(expectedGen, expectedAcctEpoch, obsSeq uint64, reason string, observedAt time.Time) {
	if observedAt.IsZero() {
		observedAt = s.nowUTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 身份不符属于原请求的同一次观察：只有当前仍生效的观察可以阻断共享状态，且绝不重新取号阻断已在途的新观察。
	if s.opendGeneration != expectedGen || s.heldAcctEpoch != expectedAcctEpoch || obsSeq != s.heldAppliedObsSeq {
		return
	}
	s.setRealAccountBlockedLocked(reason, observedAt)
}

func (s *Server) setRealAccountBlockedLocked(reason string, observedAt time.Time) {
	if reason == "" {
		reason = "account_selection_required"
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	} else {
		observedAt = observedAt.UTC()
	}
	s.heldAcctState = realAcctBlocked
	s.heldResolvedAcctID = ""
	s.heldSnapshotAcctID = ""
	s.heldBlockedReason = reason
	s.heldAcctObservedAt = observedAt
	s.heldAcctEpoch++
	s.heldWeightsCache = nil
	s.heldCodesAt = time.Time{}
	s.heldWeightsAt = time.Time{}
}

func (s *Server) applyResolvedAccountLocked(acctID string, observedAt time.Time) {
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	} else {
		observedAt = observedAt.UTC()
	}
	wasBlocked := s.heldAcctState == realAcctBlocked
	wasUnobserved := s.heldAcctState == realAcctUnobserved
	acctChanged := (s.heldResolvedAcctID != "" && s.heldResolvedAcctID != acctID) ||
		(s.heldSnapshotAcctID != "" && s.heldSnapshotAcctID != acctID)
	s.heldAcctState = realAcctResolved
	s.heldResolvedAcctID = acctID
	s.heldBlockedReason = ""
	if wasBlocked || wasUnobserved || acctChanged || observedAt.After(s.heldAcctObservedAt) {
		s.heldAcctObservedAt = observedAt
	}
	if wasBlocked || acctChanged {
		s.heldSnapshotAcctID = acctID
		s.heldAcctEpoch++
		s.heldWeightsCache = nil
		s.heldCodesAt = time.Time{}
		s.heldWeightsAt = time.Time{}
		return
	}
	if wasUnobserved {
		s.heldAcctEpoch++
		if s.heldSnapshotAcctID == "" && len(s.heldWeightsCache) > 0 {
			s.heldWeightsCache = nil
			s.heldCodesAt = time.Time{}
			s.heldWeightsAt = time.Time{}
		}
	}
	if s.heldSnapshotAcctID == "" {
		s.heldSnapshotAcctID = acctID
	}
}

// recordResearchHoldings 在每次成功构建研究上下文并投影 BaselineSnapshot 时按持仓观测时刻单调更新内存脱敏持仓快照（0 落盘、0 隐私金额/账号）。
func (s *Server) recordResearchHoldings(rc *research.Context, snap analysis.BaselineSnapshot) {
	acctID, codes, weights, hasValuedWeights, observedAt, ok := s.prepareResearchHoldings(rc, snap)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldNextObsSeq++
	s.heldAppliedObsSeq = s.heldNextObsSeq
	s.publishRealHoldingsLocked(acctID, codes, weights, hasValuedWeights, observedAt)
}

func (s *Server) recordResearchHoldingsDirectFenced(
	rc *research.Context,
	snap analysis.BaselineSnapshot,
	expectedGen uint64,
	obsSeq uint64,
) {
	acctID, codes, weights, hasValuedWeights, observedAt, ok := s.prepareResearchHoldings(rc, snap)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opendGeneration != expectedGen || obsSeq <= s.heldAppliedObsSeq {
		return
	}
	s.heldAppliedObsSeq = obsSeq
	s.publishRealHoldingsLocked(acctID, codes, weights, hasValuedWeights, observedAt)
}

func (s *Server) recordResearchHoldingsForEpoch(
	rc *research.Context,
	snap analysis.BaselineSnapshot,
	expectedGen uint64,
	expectedAcctEpoch uint64,
	obsSeq uint64,
) {
	acctID, codes, weights, hasValuedWeights, observedAt, ok := s.prepareResearchHoldings(rc, snap)
	if !ok || acctID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opendGeneration != expectedGen || s.heldAcctEpoch != expectedAcctEpoch ||
		s.heldAcctState != realAcctResolved || s.heldResolvedAcctID != acctID {
		return
	}
	if obsSeq < s.heldAppliedObsSeq && !s.heldCodesAt.IsZero() && !observedAt.After(s.heldCodesAt) {
		return
	}
	s.writeHoldingsSnapshotLocked(codes, weights, hasValuedWeights, observedAt)
}

func (s *Server) prepareResearchHoldings(
	rc *research.Context,
	snap analysis.BaselineSnapshot,
) (string, map[string]bool, map[string]string, bool, time.Time, bool) {
	acctID := ""
	if rc != nil {
		if rc.TrdEnv != "" && rc.TrdEnv != "REAL" {
			return "", nil, nil, false, time.Time{}, false
		}
		if rc.HoldingsCoverage.Status != "" && rc.HoldingsCoverage.Status != "complete_for_scope" {
			return "", nil, nil, false, time.Time{}, false
		}
		acctID = strings.TrimSpace(rc.ResolvedAccountID())
	}
	var observedAt time.Time
	switch {
	case snap.HoldingsRetrievedAt != nil && !snap.HoldingsRetrievedAt.IsZero():
		observedAt = snap.HoldingsRetrievedAt.UTC()
	case rc != nil && rc.HoldingsRetrievedAt != nil && !rc.HoldingsRetrievedAt.IsZero():
		observedAt = rc.HoldingsRetrievedAt.UTC()
	default:
		observedAt = s.nowUTC()
	}
	codes, weights, hasValuedWeights := extractHoldingsFromBaseline(snap, rc != nil)
	return acctID, codes, weights, hasValuedWeights, observedAt, true
}

// cacheHeldWeightsFromBaseline 供直接传入 BaselineSnapshot 的调用路径按持仓观测时刻单调更新脱敏持仓快照（清仓替换为空集）。
func (s *Server) cacheHeldWeightsFromBaseline(snap analysis.BaselineSnapshot) {
	observedAt := s.nowUTC()
	if snap.HoldingsRetrievedAt != nil && !snap.HoldingsRetrievedAt.IsZero() {
		observedAt = snap.HoldingsRetrievedAt.UTC()
	}
	codes, weights, hasValuedWeights := extractHoldingsFromBaseline(snap, false)
	s.publishRealHoldings("", codes, weights, hasValuedWeights, observedAt)
}

func extractHoldingsFromBaseline(snap analysis.BaselineSnapshot, requireNonZeroQty bool) (map[string]bool, map[string]string, bool) {
	codes := make(map[string]bool, len(snap.Items))
	weights := make(map[string]string, len(snap.Items))
	hasValuedWeights := false
	for _, it := range snap.Items {
		if requireNonZeroQty && it.Qty == 0 {
			continue
		}
		code := strings.ToUpper(strings.TrimSpace(it.Code))
		if code == "" {
			continue
		}
		codes[code] = true
		w := it.PortfolioWeight
		if w == nil {
			w = it.USBookWeight
		}
		if w != nil {
			if wf, err := strconv.ParseFloat(w.String(), 64); err == nil && wf >= 0 {
				weights[code] = fmt.Sprintf("%.1f", wf*100.0)
				hasValuedWeights = true
				continue
			}
		}
		weights[code] = ""
	}
	return codes, weights, hasValuedWeights
}

func (s *Server) publishRealHoldings(acctID string, codes map[string]bool, weights map[string]string, hasValuedWeights bool, observedAt time.Time) {
	if observedAt.IsZero() {
		observedAt = s.nowUTC()
	} else {
		observedAt = observedAt.UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldNextObsSeq++
	s.heldAppliedObsSeq = s.heldNextObsSeq
	s.publishRealHoldingsLocked(acctID, codes, weights, hasValuedWeights, observedAt)
}

// publishRealHoldingsLocked 严格绑定已验证账户身份、代际版本与双独立时钟：
//   - 若当前处于已确认阻断（realAcctBlocked），仅允许携带明确已验证账户身份（acctID!=""）且观测时刻不早于阻断时刻的新结果解除阻断；
//   - 若已验证账户身份切换（如 101 -> 102），立即清空前一账户的成员与估值权重，绝不跨账户复用；
//   - 仅当本次真正采样到配对估值权重（hasValuedWeights）或已验证清仓（len(codes)==0）时才推进 heldWeightsAt。
func (s *Server) publishRealHoldingsLocked(acctID string, codes map[string]bool, weights map[string]string, hasValuedWeights bool, observedAt time.Time) {
	if s.heldAcctState == realAcctBlocked {
		if acctID == "" || (!s.heldAcctObservedAt.IsZero() && observedAt.Before(s.heldAcctObservedAt)) {
			return
		}
		s.applyResolvedAccountLocked(acctID, observedAt)
	} else if acctID != "" {
		s.applyResolvedAccountLocked(acctID, observedAt)
	} else if s.heldResolvedAcctID != "" && s.heldSnapshotAcctID != "" && s.heldResolvedAcctID != s.heldSnapshotAcctID {
		return
	}
	s.writeHoldingsSnapshotLocked(codes, weights, hasValuedWeights, observedAt)
}

func (s *Server) writeHoldingsSnapshotLocked(codes map[string]bool, weights map[string]string, hasValuedWeights bool, observedAt time.Time) {
	if !s.heldCodesAt.IsZero() && observedAt.Before(s.heldCodesAt) {
		return
	}
	s.heldCodesAt = observedAt

	next := make(map[string]string, len(codes))
	if len(codes) == 0 {
		s.heldWeightsCache = next
		s.heldWeightsAt = observedAt
		return
	}
	if hasValuedWeights && (s.heldWeightsAt.IsZero() || !observedAt.Before(s.heldWeightsAt)) {
		for code := range codes {
			next[code] = weights[code]
		}
		s.heldWeightsCache = next
		s.heldWeightsAt = observedAt
		return
	}

	weightsStillFresh := !s.heldWeightsAt.IsZero() &&
		observedAt.Sub(s.heldWeightsAt) >= 0 &&
		observedAt.Sub(s.heldWeightsAt) <= watchlistHeldCacheTTL
	for code := range codes {
		if weightsStillFresh {
			next[code] = s.heldWeightsCache[code]
		} else {
			next[code] = ""
		}
	}
	s.heldWeightsCache = next
}

func (s *Server) realHoldingsStore() (*store.Store, string) {
	s.mu.RLock()
	resAcc := s.researchAccount
	s.mu.RUnlock()
	if s.store != nil {
		return s.store, resAcc
	}
	st, _ := s.portfolio.StoreAndConfiguredAccount()
	return st, resAcc
}

func selectRealAccountForHoldings(accounts []provider.Account, configured string) (provider.Account, string) {
	var eligible []provider.Account
	for _, a := range accounts {
		id, err := strconv.ParseUint(a.AccountID, 10, 64)
		if err != nil || id == 0 || a.TrdEnv != "REAL" || !a.AccStatusPresent || a.AccStatus != "ACTIVE" || (a.AccType != "CASH" && a.AccType != "MARGIN") {
			continue
		}
		us := false
		for _, m := range a.TrdMarketAuth {
			if m == "US" {
				us = true
			}
		}
		if us && (configured == "" || configured == a.AccountID) {
			eligible = append(eligible, a)
		}
	}
	if len(eligible) == 0 {
		return provider.Account{}, "account_identity_unavailable"
	}
	if len(eligible) != 1 {
		return provider.Account{}, "account_selection_required"
	}
	return eligible[0], ""
}

// refreshRealHoldingsForPrewarm 仅在可取消的后台预热路径按节流周期（30s）向 OpenD 拉取 REAL 实盘持仓代码并发布至内存快照；
// GET /api/v1/watchlist 绝不调用本函数，确保查询严格满足 < 300ms 预算且零额外账户 RPC（回应 F5）。
func (s *Server) refreshRealHoldingsForPrewarm(parentCtx context.Context) {
	s.probeLiveRealHoldings(parentCtx, false)
}

func (s *Server) probeLiveRealHoldings(parentCtx context.Context, force bool) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return
	}
	now := s.nowUTC()
	s.mu.Lock()
	c, gen, resAcc := s.opend, s.opendGeneration, s.researchAccount
	if c == nil {
		s.mu.Unlock()
		return
	}
	if !force && s.heldLastProbeGen == gen && !s.heldLastProbeAt.IsZero() &&
		now.Sub(s.heldLastProbeAt) >= 0 && now.Sub(s.heldLastProbeAt) < watchlistHeldProbeInterval {
		s.mu.Unlock()
		return
	}
	s.heldLastProbeAt = now
	s.heldLastProbeGen = gen
	s.heldNextObsSeq++
	startObsSeq := s.heldNextObsSeq
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(parentCtx, watchlistHeldLiveCap)
	defer cancel()

	accounts, err := c.Accounts(ctx)
	if err != nil {
		return
	}
	acct, blockedReason := selectRealAccountForHoldings(accounts, resAcc)
	if blockedReason != "" {
		if ctx.Err() != nil {
			return
		}
		s.commitAccountBlockedFenced(gen, startObsSeq, blockedReason, s.nowUTC())
		return
	}
	if ctx.Err() != nil {
		return
	}
	acctEpoch, accepted := s.commitAccountResolvedFenced(gen, startObsSeq, acct.AccountID, s.nowUTC())
	if !accepted {
		return
	}

	rows, err := c.ResearchPositions(ctx, acct.AccountID)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, provider.ErrResearchIdentity) {
			s.commitIdentityMismatchFenced(gen, acctEpoch, startObsSeq, "research_identity_mismatch", s.nowUTC())
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	observedAt := s.nowUTC()
	seenID := make(map[uint64]bool, len(rows))
	seenCode := make(map[string]bool, len(rows))
	codes := make(map[string]bool, len(rows))
	for _, p := range rows {
		if p.ID == 0 || p.Code == "" || seenID[p.ID] || seenCode[p.Code] || (p.Side != "LONG" && p.Side != "SHORT") || (p.Side == "LONG" && p.Qty < 0) || (p.Side == "SHORT" && p.Qty > 0) {
			return
		}
		seenID[p.ID] = true
		seenCode[p.Code] = true
		if p.Qty == 0 {
			continue
		}
		code := strings.ToUpper(strings.TrimSpace(p.Code))
		if strings.HasPrefix(code, "US.") || strings.HasPrefix(code, "SG.") {
			codes[code] = true
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opend != c || s.opendGeneration != gen || s.heldAcctEpoch != acctEpoch ||
		s.heldAcctState != realAcctResolved || s.heldResolvedAcctID != acct.AccountID || ctx.Err() != nil {
		return
	}
	if startObsSeq < s.heldAppliedObsSeq && !s.heldCodesAt.IsZero() && !observedAt.After(s.heldCodesAt) {
		return
	}
	s.writeHoldingsSnapshotLocked(codes, nil, false, observedAt)
}

// ensureRealHoldingsForSync 在显式 POST /api/v1/watchlist/sync 的预留预算与取消信号内补齐冷启动空持仓缓存，
// 并返回来自同一原子快照的持仓代码集合与覆盖状态，杜绝合并集合与响应覆盖说明不一致（回应 F5）。
func (s *Server) ensureRealHoldingsForSync(ctx context.Context) (map[string]bool, WatchlistHoldingsCoverage) {
	now := s.nowUTC()
	s.mu.RLock()
	codesFresh := s.heldAcctState != realAcctBlocked &&
		!s.heldCodesAt.IsZero() &&
		now.Sub(s.heldCodesAt) >= 0 &&
		now.Sub(s.heldCodesAt) <= watchlistHeldCacheTTL
	s.mu.RUnlock()
	if !codesFresh && ctx != nil && ctx.Err() == nil {
		s.probeLiveRealHoldings(ctx, true)
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, WatchlistHoldingsCoverage{
			Scope:  "us_positions_returned_by_opend",
			Status: "unavailable",
			Reason: "no_position_data",
		}
	}
	_, codes, cov := s.snapshotLocalHoldingsContext(ctx, s.nowUTC())
	return codes, cov
}

func (s *Server) prewarmHeldWatchlistCodes(ctx context.Context) map[string]bool {
	s.refreshRealHoldingsForPrewarm(ctx)
	return s.heldWatchlistCodesMap()
}

func (s *Server) localHeldWeights(ctx context.Context) map[string]*string {
	weights, _, _ := s.snapshotLocalHoldingsContext(ctx, s.nowUTC())
	return weights
}

// snapshotLocalHoldings 原子读取同一代际下的持仓权重映射、持仓代码集合与覆盖结论（零网络调用）。
func (s *Server) snapshotLocalHoldings(now time.Time) (map[string]*string, map[string]bool, WatchlistHoldingsCoverage) {
	return s.snapshotLocalHoldingsContext(context.Background(), now)
}

// snapshotLocalHoldingsContext 在请求截止时间约束下原子读取同一代际的持仓权重映射、持仓代码集合与覆盖结论（零网络调用）：
//   - 若在线已确认多账户歧义、无合格账户或响应身份不符（realAcctBlocked），严格阻断历史 SQLite 单快照猜测；
//   - 若在线已唯一锁定账户 ID，离线 SQLite 回退与内存估值权重均严格限定在该账户 ID；
//   - 若读取 SQLite 快照期间并发发生了账户代际跳变（heldAcctEpoch 变化），自动以新代际状态重读，确保单次响应内成员、权重与覆盖结论恒一致。
func (s *Server) snapshotLocalHoldingsContext(ctx context.Context, now time.Time) (map[string]*string, map[string]bool, WatchlistHoldingsCoverage) {
	if ctx == nil {
		ctx = context.Background()
	}
	st, _ := s.realHoldingsStore()
	for attempt := 0; attempt < 3; attempt++ {
		cov := WatchlistHoldingsCoverage{Scope: "us_positions_returned_by_opend", Status: "unavailable"}

		s.mu.RLock()
		epoch := s.heldAcctEpoch
		acctState := s.heldAcctState
		resolvedAcct := s.heldResolvedAcctID
		snapAcct := s.heldSnapshotAcctID
		blockedReason := s.heldBlockedReason
		cached := s.heldWeightsCache
		codesAt := s.heldCodesAt
		weightsAt := s.heldWeightsAt
		resAcc := s.researchAccount
		hasOpenD := s.opend != nil
		s.mu.RUnlock()

		if acctState == realAcctBlocked {
			cov.Reason = blockedReason
			return nil, nil, cov
		}

		codesFresh := !codesAt.IsZero() && now.Sub(codesAt) >= 0 && now.Sub(codesAt) <= watchlistHeldCacheTTL
		effectiveAcc := resAcc
		if effectiveAcc == "" && acctState == realAcctResolved && resolvedAcct != "" {
			effectiveAcc = resolvedAcct
		}
		weightsFresh := !weightsAt.IsZero() &&
			now.Sub(weightsAt) >= 0 &&
			now.Sub(weightsAt) <= watchlistHeldCacheTTL &&
			(effectiveAcc == "" || snapAcct == "" || snapAcct == effectiveAcc)

		if st != nil && ctx.Err() == nil {
			realBatch, err := st.RealSnapshotBatchContext(ctx, effectiveAcc)
			s.mu.RLock()
			sameEpoch := s.heldAcctEpoch == epoch
			s.mu.RUnlock()
			if !sameEpoch {
				continue
			}
			if err == nil && realBatch.Exists && (!codesFresh || realBatch.RetrievedAt.After(codesAt)) {
				cov.Status = "snapshot_fallback"
				codes := make(map[string]bool, len(realBatch.Items))
				for _, p := range realBatch.Items {
					if p.Qty == 0 {
						continue
					}
					code := strings.ToUpper(strings.TrimSpace(p.Code))
					if strings.HasPrefix(code, "US.") || strings.HasPrefix(code, "SG.") {
						codes[code] = true
					}
				}
				if len(codes) == 0 {
					return nil, nil, cov
				}
				allowWeights := weightsFresh && (snapAcct == "" || snapAcct == realBatch.AccountID)
				outWeights := make(map[string]*string, len(codes))
				for code := range codes {
					if allowWeights {
						if v, ok := cached[code]; ok && v != "" {
							vc := v
							outWeights[code] = &vc
							continue
						}
					}
					outWeights[code] = nil
				}
				return outWeights, codes, cov
			}
		}

		if codesFresh {
			cov.Status = "complete_for_scope"
			codes := make(map[string]bool, len(cached))
			for k := range cached {
				if strings.HasPrefix(k, "US.") || strings.HasPrefix(k, "SG.") {
					codes[k] = true
				}
			}
			if len(codes) == 0 {
				return nil, nil, cov
			}
			outWeights := make(map[string]*string, len(codes))
			for code := range codes {
				if weightsFresh {
					if v, ok := cached[code]; ok && v != "" {
						vc := v
						outWeights[code] = &vc
						continue
					}
				}
				outWeights[code] = nil
			}
			return outWeights, codes, cov
		}

		if !hasOpenD {
			cov.Reason = "opend_disconnected"
		} else {
			cov.Reason = "no_position_data"
		}
		return nil, nil, cov
	}
	return nil, nil, WatchlistHoldingsCoverage{
		Scope:  "us_positions_returned_by_opend",
		Status: "unavailable",
		Reason: "no_position_data",
	}
}

func (s *Server) resolveLocalRealHoldings(now time.Time) (map[string]bool, WatchlistHoldingsCoverage) {
	_, codes, cov := s.snapshotLocalHoldings(now)
	return codes, cov
}

// heldWatchlistCodesMap 纯本地只读消费已发布的 REAL 美股持仓集合供 25 支预热优先级排序使用（零网络调用，回应 F5）。
func (s *Server) heldWatchlistCodesMap() map[string]bool {
	all, _ := s.resolveLocalRealHoldings(s.nowUTC())
	if len(all) == 0 {
		return nil
	}
	out := make(map[string]bool, len(all))
	for code := range all {
		if strings.HasPrefix(code, "US.") {
			out[code] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// WatchlistSignalRow 是 GET /api/v1/watchlist 返回的单股完整信号与理由视图（严格脱敏，0 账号/股数/成本/金额）。
type WatchlistSignalRow struct {
	Code                string     `json:"code"`
	Market              string     `json:"market"`
	Name                string     `json:"name"`
	SecType             string     `json:"sec_type"`
	InstrumentSubtype   string     `json:"instrument_subtype"`
	MarketSupportStatus string     `json:"market_support_status"`
	Source              string     `json:"source"`
	Pinned              bool       `json:"pinned"`
	IsHeld              bool       `json:"is_held"`
	NAVWeightPct        *string    `json:"nav_weight_pct,omitempty"`
	CurPrice            *string    `json:"cur_price,omitempty"`
	PrevClose           *string    `json:"prev_close,omitempty"`
	ChangePct           *string    `json:"change_pct,omitempty"`
	PreMarketPrice      *string    `json:"premarket_price,omitempty"`
	PreMarketChangePct  *string    `json:"premarket_change_pct,omitempty"`
	LastPriceShockAt    *time.Time `json:"last_price_shock_at,omitempty"`
	LastPriceShockPct   string     `json:"last_price_shock_pct,omitempty"`
	LastFilingShockAt   *time.Time `json:"last_filing_shock_at,omitempty"`
	LastFilingShockCode string     `json:"last_filing_shock_code,omitempty"`

	JobID                 string     `json:"job_id,omitempty"`
	SignalAsOf            *time.Time `json:"signal_as_of,omitempty"`
	TradingDate           string     `json:"trading_date,omitempty"`
	Rating                string     `json:"rating"`
	ClampedFrom           string     `json:"clamped_from,omitempty"`
	ClampReason           string     `json:"clamp_reason,omitempty"`
	ProbOutperform21D     *string    `json:"prob_outperform_21d"`
	ProbOutperform5D      *string    `json:"prob_outperform_5d"`
	ProbOutperform63D     *string    `json:"prob_outperform_63d"`
	ProbBasis             string     `json:"prob_basis"`
	BenchmarkCode         string     `json:"benchmark_code"`
	SafetyStatus          string     `json:"safety_status"`
	SafetyFlags           []string   `json:"safety_flags"`
	FlowState             string     `json:"flow_state"`
	FlowSourceKind        string     `json:"flow_source_kind"`
	FlowSampledAt         *time.Time `json:"flow_sampled_at,omitempty"`
	FlowIsStale           bool       `json:"flow_is_stale"`
	PanicReboundStatus    string     `json:"panic_rebound_status"`
	PostCloseNewShock     bool       `json:"post_close_new_shock"`
	FundamentalRationale  string     `json:"fundamental_rationale"`
	FlowVolumeEvidence    string     `json:"flow_volume_evidence"`
	SafetyAndCrowdingNote string     `json:"safety_and_crowding_note"`
	CounterCase           string     `json:"counter_case"`
	InvalidationCondition string     `json:"invalidation_condition"`
}

func optNonEmptyPtr(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

// handleGetWatchlist 返回 M5 表一（预测表）与表二（理由表）的统一视图（目标 < 300ms，零同步 3211/3212 调用）。
func (s *Server) handleGetWatchlist(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	ctx := r.Context()
	enrichCtx, enrichCancel := context.WithTimeout(ctx, watchlistGetEnrichBudget)
	defer enrichCancel()

	if err := s.store.EnsureDefaultWatchlistSeed(ctx); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	items, err := s.store.ListWatchlistItems(ctx, false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	snaps, err := s.store.ListWatchlistSignalSnapshots(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	flowCache, err := s.store.ListCapitalFlowCache(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// 收集支持行情的 US.* 代码发起最多 1 次有界批量快照（共享入口期限，绝不叠加等待，绝不传 SG.*）
	var usCodes []string
	existingPriceShockAt := make(map[string]*time.Time, len(items))
	for _, it := range items {
		existingPriceShockAt[it.Code] = it.LastPriceShockAt
		if it.Market == "US" && it.MarketSupportStatus == "supported" {
			usCodes = append(usCodes, it.Code)
		}
	}
	quoteMap := make(map[string]opend.BenchmarkQuote, len(usCodes))
	now := s.nowUTC()
	nyLoc := market.NYLocation()
	expectedRTHDate := market.LatestCompletedNYSETradingDate(now)

	if qSrc := s.getWatchlistQuoteSource(); qSrc != nil && len(usCodes) > 0 && enrichCtx.Err() == nil {
		qCtx, cancel := context.WithTimeout(enrichCtx, watchlistQuoteTimeout)
		if qs, qerr := qSrc.SecuritySnapshots(qCtx, usCodes); qerr == nil {
			// 行情请求可能跨开盘或收盘，以收到快照时刻判定所属时段。
			quoteObservedAt := s.nowUTC()
			for _, q := range qs {
				c := strings.ToUpper(strings.TrimSpace(q.Code))
				quoteMap[c] = q
				// D5：一旦收到有效的盘前/盘后价格冲击（<= -2.5%），无论剩余预算是否耗尽、无论 SQLite 是否写锁繁忙，
				// 均无条件先记入内存单调高水位，杜绝同一响应展示 -5% 报价却遗漏安全门钳制的分裂状态！
				shockAt, shockPct, shocked := detectLiveQuoteShockAt(q, quoteObservedAt, expectedRTHDate, nyLoc)
				if shocked {
					if prevAt := existingPriceShockAt[c]; prevAt == nil || shockAt.After(*prevAt) {
						s.store.ObserveWatchlistPriceShock(c, shockAt, shockPct)
						atCopy := shockAt
						existingPriceShockAt[c] = &atCopy
					}
				}
			}
		}
		cancel()
	}

	// 将本次新观测（以及此前因写锁繁忙暂留内存）的冲击水位立即合并至当前 items 视图，确保当次响应 100% 生效
	s.store.OverlayWatchlistShocks(items)
	// 若存在待落盘冲击水位且共享入口预算未耗尽，执行最多 1 次有界批量事务刷盘（繁忙时 <=35ms 让出并交后台单飞重试）
	if s.store.HasPendingWatchlistShocks() && enrichCtx.Err() == nil {
		flushCtx, fCancel := context.WithTimeout(enrichCtx, watchlistShockFlushBudget)
		_ = s.store.FlushPendingWatchlistShocks(flushCtx)
		fCancel()
	}

	// 单次原子快照：与行情增广共享同一入口期限 enrichCtx（避免 250ms+250ms 串行叠加超出 300ms 目标）
	heldMap, _, holdingsCov := s.snapshotLocalHoldingsContext(enrichCtx, now)

	rows := make([]WatchlistSignalRow, 0, len(items))
	for _, it := range items {
		wPct, isHeld := heldMap[it.Code]
		row := WatchlistSignalRow{
			Code:                it.Code,
			Market:              it.Market,
			Name:                it.Name,
			SecType:             it.SecType,
			InstrumentSubtype:   it.InstrumentSubtype,
			MarketSupportStatus: it.MarketSupportStatus,
			Source:              it.Source,
			Pinned:              it.Pinned,
			IsHeld:              isHeld,
			NAVWeightPct:        wPct,
			LastPriceShockAt:    it.LastPriceShockAt,
			LastPriceShockPct:   it.LastPriceShockPct,
			LastFilingShockAt:   it.LastFilingShockAt,
			LastFilingShockCode: it.LastFilingShockCode,
			ProbBasis:           analysis.ProbBasisLLMSubjectiveUncalibrated,
			BenchmarkCode:       "US.SPY",
			SafetyFlags:         []string{},
		}

		if q, ok := quoteMap[it.Code]; ok {
			if strings.TrimSpace(q.CurPrice) != "" {
				cp := q.CurPrice
				row.CurPrice = &cp
			}
			if strings.TrimSpace(q.PrevClose) != "" {
				pc := q.PrevClose
				row.PrevClose = &pc
			}
			if q.ChangePct != nil {
				row.ChangePct = q.ChangePct
			}
			if q.PreMarket != nil {
				if strings.TrimSpace(q.PreMarket.Price) != "" {
					pmp := q.PreMarket.Price
					row.PreMarketPrice = &pmp
				}
				row.PreMarketChangePct = q.PreMarket.ChangePct
			}
		}

		// 1. OpenD 不支持市场（如 SG.D05 / SG.C6L）：始终确定性输出 unsupported_by_opend -> ABSTAIN
		if it.MarketSupportStatus != "supported" {
			row.Rating = analysis.RatingAbstain
			row.ClampReason = "unsupported_market"
			row.SafetyStatus = market.SafetyStatusCoverageUnknown
			row.FlowState = market.FlowStateUnavailable
			row.FlowSourceKind = market.FlowSourceNone
			row.PanicReboundStatus = market.PanicStatusUnverifiedCoverage
			row.FundamentalRationale = "OpenD 暂不支持新加坡市场（SGX）行情与 SEC 财报覆盖，服务端确定性观望（ABSTAIN）。"
			row.FlowVolumeEvidence = "无 OpenD 常规时段（RTH）分档资金流或日线数据（market_support_status = unsupported_by_opend）。"
			row.SafetyAndCrowdingNote = "安全门：coverage_unknown（非美股 SEC XBRL 管辖范围）。"
			row.CounterCase = "本地汇率、利率及区域航油/息差波动需通过 SGX 官方公告独立核验。"
			row.InvalidationCondition = "通过券商终端与 SGX 披露手工核对关键价位提醒。"
			rows = append(rows, row)
			continue
		}

		// 2. 已有 v3 信号快照：叠加实时 post-close 新冲击防线（08:15 ET 盘前冲击立即阻断昨日回升确认！）
		if snap, hasSnap := snaps[it.Code]; hasSnap {
			asOf := snap.AsOf
			row.JobID = snap.JobID
			row.SignalAsOf = &asOf
			row.TradingDate = snap.TradingDate
			row.Rating = snap.Rating
			row.ClampedFrom = snap.ClampedFrom
			row.ClampReason = snap.ClampReason
			row.ProbOutperform21D = optNonEmptyPtr(snap.ProbOutperform21D)
			row.ProbOutperform5D = optNonEmptyPtr(snap.ProbOutperform5D)
			row.ProbOutperform63D = optNonEmptyPtr(snap.ProbOutperform63D)
			if snap.ProbBasis != "" {
				row.ProbBasis = snap.ProbBasis
			}
			if snap.BenchmarkCode != "" {
				row.BenchmarkCode = snap.BenchmarkCode
			}
			row.SafetyStatus = snap.SafetyStatus
			if len(snap.SafetyFlags) > 0 {
				row.SafetyFlags = snap.SafetyFlags
			}
			row.FlowState = snap.FlowState
			row.FlowSourceKind = snap.FlowSourceKind
			row.FlowSampledAt = snap.FlowSampledAt
			row.FlowIsStale = snap.FlowIsStale
			row.PanicReboundStatus = snap.PanicReboundStatus
			row.FundamentalRationale = snap.FundamentalRationale
			row.FlowVolumeEvidence = snap.FlowVolumeEvidence
			row.SafetyAndCrowdingNote = snap.SafetyAndCrowdingNote
			row.CounterCase = snap.CounterCase
			row.InvalidationCondition = snap.InvalidationCondition

			// F2：先按独立 NYSE 交易日历核验快照自身证据日期是否已落后于最新完成盘（如今日 16:05 ET 后昨日快照已过期）。
			if expectedRTHDate != "" && snap.TradingDate != "" && snap.TradingDate < expectedRTHDate {
				row.FlowIsStale = true
				row.FlowState = market.FlowStateStaleUnconfirmed
				if row.PanicReboundStatus == market.PanicStatusConfirmedReboundSetup {
					row.PanicReboundStatus = market.PanicStatusOversoldWaitingFlow
				}
				if row.Rating == analysis.RatingStrongBuy {
					row.ClampedFrom = analysis.RatingStrongBuy
					row.Rating = analysis.RatingBuy
					row.ClampReason = "stale_completed_session_snapshot"
				}
			}

			// 动态复核盘后/盘前新冲击：若最新冲击发生时刻 >= 已完成证据收盘时刻或流向已过期，立即进入 OVERSOLD_WAITING_POST_SHOCK_RTH 并撤下 STRONG_BUY！
			tEvidence := market.RTHCloseUTC(snap.TradingDate, nyLoc)
			latestShock := latestTimePtr(it.LastPriceShockAt, it.LastFilingShockAt)
			if latestShock != nil && (tEvidence.IsZero() || !tEvidence.After(*latestShock) || row.FlowIsStale) {
				row.PostCloseNewShock = true
				if row.SafetyStatus == market.SafetyStatusVerifiedClear {
					row.PanicReboundStatus = market.PanicStatusOversoldWaitingPostShockRTH
					if row.Rating == analysis.RatingStrongBuy {
						row.ClampedFrom = analysis.RatingStrongBuy
						row.Rating = analysis.RatingBuy
						row.ClampReason = "post_close_new_shock_pending_rth"
					}
				} else if row.SafetyStatus == market.SafetyStatusFlagPresent {
					row.PanicReboundStatus = market.PanicStatusFallingKnifeWarning
				}
			}
			rows = append(rows, row)
			continue
		}

		// 3. 尚未运行首个 v3 分析任务前的确定性冷启动状态（复用统一 EvaluateFlowState 完成盘缓存判定，回应 F2/P3）
		row.Rating = analysis.RatingAbstain
		row.ClampReason = "awaiting_v3_baseline"
		row.SafetyStatus = market.SafetyStatusCoverageUnknown
		row.PanicReboundStatus = market.PanicStatusUnverifiedCoverage
		if it.InstrumentSubtype == "leveraged_etf" {
			row.SafetyStatus = market.SafetyStatusFlagPresent
			row.SafetyFlags = []string{"leveraged_or_inverse_etf"}
			row.PanicReboundStatus = market.PanicStatusSafetyGateBlocked
			row.SafetyAndCrowdingNote = "杠杆/反向 ETF（含每日波动率损耗风险），安全门强制标记 flag_present，最高评级不超 NEUTRAL。"
		} else {
			row.SafetyAndCrowdingNote = "等待首次 M5 daily_baseline (v3) 运行完成 SEC XBRL 与申报核验。"
		}
		if fc, hasFC := flowCache[it.Code]; hasFC {
			fcCopy := fc
			flowRes := market.EvaluateFlowState(it.MarketSupportStatus, expectedRTHDate, nil, &fcCopy, nyLoc)
			row.TradingDate = flowRes.FlowTradingDate
			row.FlowSourceKind = flowRes.FlowSourceKind
			row.FlowSampledAt = flowRes.FlowSampledAt
			row.FlowState = flowRes.FlowState
			row.FlowIsStale = flowRes.FlowIsStale
			switch {
			case flowRes.FlowSourceKind == market.FlowSourceOpenDRTHSizeTiers && !flowRes.FlowIsStale:
				sampledStr := "—"
				if flowRes.FlowSampledAt != nil {
					sampledStr = flowRes.FlowSampledAt.UTC().Format(time.RFC3339)
				}
				row.FlowVolumeEvidence = fmt.Sprintf("已预热 %s RTH_COMPLETED 分档资金流缓存（%s，采样于 %s），待 v3 任务综合裁定。", flowRes.FlowTradingDate, flowRes.FlowState, sampledStr)
			case flowRes.FlowIsStale:
				row.FlowVolumeEvidence = fmt.Sprintf("已有 %s 分档资金流缓存已落后于最新完成盘 %s，等待后台刷新器更新。", flowRes.FlowTradingDate, expectedRTHDate)
			default:
				row.FlowVolumeEvidence = "尚未采集已完成 RTH 分档资金流，后台刷新器将自动预热或降级使用日线 OHLCV 代理。"
			}
		} else {
			row.FlowState = market.FlowStateUnavailable
			row.FlowSourceKind = market.FlowSourceNone
			row.FlowVolumeEvidence = "尚未采集已完成 RTH 分档资金流，后台刷新器将自动预热或降级使用日线 OHLCV 代理。"
		}
		row.FundamentalRationale = "尚未生成 M5 v3 研究快照，可在中枢或管理台发起 daily_baseline (schema_version=3)。"
		row.CounterCase = "冷启动阶段缺少完整基本面与反方对照证据，保持观望（ABSTAIN）。"
		row.InvalidationCondition = "请先运行一次 daily_baseline (v3) 获取具体失效条件。"
		rows = append(rows, row)
	}

	// 稳定排序：实盘持仓优先 -> pinned -> 美股优先 -> 代码字典序
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].IsHeld != rows[j].IsHeld {
			return rows[i].IsHeld
		}
		if rows[i].Pinned != rows[j].Pinned {
			return rows[i].Pinned
		}
		if rows[i].Market != rows[j].Market {
			if rows[i].Market == "US" {
				return true
			}
			if rows[j].Market == "US" {
				return false
			}
		}
		return rows[i].Code < rows[j].Code
	})

	schemaVer := analysis.SchemaVersion
	if s.analysis != nil {
		schemaVer = s.analysis.DefaultBaselineSchemaVersion()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"as_of":                   now,
		"prob_basis":              analysis.ProbBasisLLMSubjectiveUncalibrated,
		"benchmark_code":          "US.SPY",
		"guardrail_notice_zh":     GuardrailNoticeZH,
		"guardrail_notice_en":     GuardrailNoticeEN,
		"opend_connected":         s.getOpenD() != nil || s.getWatchlistQuoteSource() != nil,
		"baseline_schema_version": schemaVer,
		"holdings_coverage":       holdingsCov,
		"items":                   rows,
	})
}

func detectLiveQuoteShockAt(q opend.BenchmarkQuote, now time.Time, _ string, nyLoc *time.Location) (time.Time, string, bool) {
	return market.WatchlistQuoteShock(q, now, nyLoc)
}

func latestTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.After(*a) {
		return b
	}
	return a
}

// handleSyncWatchlist 从 Moomoo OpenD 只读同步用户自选股（3222+3213），合并本地持仓并尊重用户软删除记录。
func (s *Server) handleSyncWatchlist(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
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

	syncSrc := s.getWatchlistSyncSource()
	if syncSrc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":      "OpenD 未连接，暂无法同步 Moomoo 自选股",
			"error_code": "opend_disconnected",
		})
		return
	}

	syncCtx, cancel := context.WithTimeout(r.Context(), watchlistSyncTimeout)
	defer cancel()
	syncDeadline, hasDeadline := syncCtx.Deadline()

	synced, err := syncSrc.SyncUserWatchlist(syncCtx)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if syncCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{
				"error":      "watchlist sync budget exceeded",
				"error_code": "sync_timeout",
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error":      err.Error(),
			"error_code": "opend_sync_failed",
		})
		return
	}

	toMerge := make([]store.WatchlistItem, 0, len(synced))
	for _, it := range synced {
		toMerge = append(toMerge, store.WatchlistItem{
			Code:                it.Code,
			Market:              it.Market,
			Name:                it.Name,
			SecType:             it.SecType,
			InstrumentSubtype:   it.InstrumentSubtype,
			MarketSupportStatus: provider.MarketQuoteCapability(it.Market),
			Source:              store.WatchlistSourceMoomooSync,
		})
	}

	// F5 & 同步预算：共享 8s 总截止时间并为本地事务预留短预算，使用同一份原子快照的代码集合与覆盖结论
	persistCtx := syncCtx
	var persistCancel context.CancelFunc
	if hasDeadline {
		persistCtx, persistCancel = context.WithDeadline(syncCtx, syncDeadline.Add(-watchlistSyncCommitMargin))
		defer persistCancel()
	}

	var heldCodes map[string]bool
	var holdingsCov WatchlistHoldingsCoverage
	if hasDeadline {
		if rem := time.Until(syncDeadline) - watchlistSyncHoldingsMargin; rem > 0 {
			holdCtx, holdCancel := context.WithTimeout(persistCtx, rem)
			heldCodes, holdingsCov = s.ensureRealHoldingsForSync(holdCtx)
			holdCancel()
		} else {
			_, heldCodes, holdingsCov = s.snapshotLocalHoldingsContext(persistCtx, s.nowUTC())
		}
	} else {
		heldCodes, holdingsCov = s.ensureRealHoldingsForSync(persistCtx)
	}

	if r.Context().Err() != nil {
		return
	}
	if syncCtx.Err() != nil || persistCtx.Err() != nil || (hasDeadline && time.Until(syncDeadline) <= watchlistSyncCommitMargin) {
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{
			"error":      "watchlist sync budget exceeded before persistence",
			"error_code": "sync_timeout",
		})
		return
	}

	for code := range heldCodes {
		parts := strings.SplitN(code, ".", 2)
		if len(parts) == 2 && (parts[0] == "US" || parts[0] == "SG") {
			toMerge = append(toMerge, store.WatchlistItem{
				Code:                code,
				Market:              parts[0],
				MarketSupportStatus: provider.MarketQuoteCapability(parts[0]),
				Source:              store.WatchlistSourceMoomooSync,
			})
		}
	}

	added, updated, err := s.store.MergeSyncedWatchlistItems(persistCtx, toMerge)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if syncCtx.Err() != nil || persistCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{
				"error":      "watchlist sync budget exceeded during persistence",
				"error_code": "sync_timeout",
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.triggerAsyncFlowRefresh()

	active, _ := s.store.ListWatchlistItems(syncCtx, false)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                       true,
		"added":                    added,
		"updated":                  updated,
		"synced_total":             len(synced),
		"active_total":             len(active),
		"holdings_coverage_status": holdingsCov.Status,
		"holdings_coverage":        holdingsCov,
	})
}

// handleUpsertWatchlistItem 手工添加、置顶或恢复自选股（清除 removed_by_user=0）。
func (s *Server) handleUpsertWatchlistItem(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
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
		Code              string `json:"code"`
		Name              string `json:"name"`
		SecType           string `json:"sec_type"`
		InstrumentSubtype string `json:"instrument_subtype"`
		Pinned            bool   `json:"pinned"`
	}
	if err := strictJSON(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	item, err := s.store.UpsertWatchlistManualItem(r.Context(), store.WatchlistItem{
		Code:              body.Code,
		Name:              body.Name,
		SecType:           body.SecType,
		InstrumentSubtype: body.InstrumentSubtype,
		Pinned:            body.Pinned,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if item.Market == "US" {
		s.triggerAsyncFlowRefresh()
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":   true,
		"item": item,
	})
}

// handleDeleteWatchlistItem 软删除自选股（设置 removed_by_user=1，防止后续 Moomoo 自动同步重新加回）。
func (s *Server) handleDeleteWatchlistItem(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing code"})
		return
	}
	removed, err := s.store.SoftRemoveWatchlistItem(r.Context(), code)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !removed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "watchlist item not found", "error_code": "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"code":    code,
		"removed": true,
	})
}

// handleAnalysisRollbackM5 执行 M5→M4B 协调回退（BRIEF-20261209-M5 v4 §5A.3 / AC1.2）：
// 单事务终止所有未完成 schema_version >= 3 任务（last_error="terminated_by_rollback_m5"），
// 清空租约并递增 version 拦截在途迟到回传（409 Conflict），同时将默认 baseline_schema_version 切回 2。
func (s *Server) handleAnalysisRollbackM5(w http.ResponseWriter, r *http.Request) {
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
	sum, err := s.analysis.PrepareM5Rollback(r.Context(), body.Reason)
	if err != nil {
		writeAnalysisErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                              true,
		"terminated_m5_open_jobs":         sum.TerminatedJobs,
		"terminated_jobs":                 sum.TerminatedJobs,
		"baseline_schema_version":         sum.DefaultBaselineSchemaVersion,
		"default_baseline_schema_version": sum.DefaultBaselineSchemaVersion,
		"rolled_back_at":                  sum.RolledBackAt,
	})
}

func (s *Server) triggerAsyncFlowRefresh() {
	s.mu.RLock()
	ref := s.flowRefresher
	s.mu.RUnlock()
	if ref == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = ref.RefreshOnce(ctx)
	}()
}

func (s *Server) nowUTC() time.Time {
	s.mu.RLock()
	fn := s.nowFn
	s.mu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

// SetClock 供单元测试注入确定性时钟。
func (s *Server) SetClock(fn func() time.Time) {
	s.mu.Lock()
	s.nowFn = fn
	s.mu.Unlock()
}
