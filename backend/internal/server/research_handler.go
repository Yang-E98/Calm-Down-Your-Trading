package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
)

// researchBuilder 是研究上下文的最小只读面：*research.Service 天然满足，
// 同一实例同时服务 GET /api/v1/research/context 与 M2 daily_baseline（共用 30s 节流）。
type researchBuilder interface {
	Build(ctx context.Context) (*research.Context, error)
}

type researchObsCtxKey struct{}

type researchObsState struct {
	used         bool
	gen          uint64
	obsSeq       uint64
	acctEpoch    uint64
	acctAccepted bool
}

type recordingResearchBuilder struct {
	inner researchBuilder
	srv   *Server
}

func (r *recordingResearchBuilder) Build(ctx context.Context) (*research.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	startGen, startObsSeq := r.srv.beginAccountObservation()

	obsState := &researchObsState{
		gen:    startGen,
		obsSeq: startObsSeq,
	}
	runCtx := context.WithValue(ctx, researchObsCtxKey{}, obsState)

	out, err := r.inner.Build(runCtx)
	if err == nil && out != nil {
		if snap, perr := analysis.ProjectBaselineContext(out); perr == nil {
			if obsState.used {
				if obsState.acctAccepted {
					r.srv.recordResearchHoldingsForEpoch(out, snap, obsState.gen, obsState.acctEpoch, obsState.obsSeq)
				}
			} else {
				r.srv.recordResearchHoldingsDirectFenced(out, snap, startGen, startObsSeq)
			}
		}
		return out, nil
	}
	if !obsState.used {
		var failure *research.Failure
		if errors.As(err, &failure) && (failure.IsDefinitiveIdentityFailure() ||
			failure.Code == "account_selection_required" ||
			failure.Code == "research_identity_mismatch") {
			r.srv.commitAccountBlockedFenced(startGen, startObsSeq, failure.Code, r.srv.nowUTC())
		}
	}
	return out, err
}

// SetResearchBuilder 仅用于单元测试注入假研究构建器。
func (s *Server) SetResearchBuilder(b researchBuilder) {
	if b != nil {
		if _, ok := b.(*recordingResearchBuilder); !ok {
			b = &recordingResearchBuilder{inner: b, srv: s}
		}
	}
	s.mu.Lock()
	s.research = b
	s.mu.Unlock()
}

func (s *Server) getResearch() researchBuilder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.research
}

// ConfigureResearch is startup configuration, independent of trd.account_id.
func (s *Server) ConfigureResearch(account string) {
	s.mu.Lock()
	s.researchAccount = account
	s.heldAcctState = realAcctUnobserved
	s.heldResolvedAcctID = ""
	s.heldSnapshotAcctID = ""
	s.heldBlockedReason = ""
	s.heldAcctObservedAt = time.Time{}
	s.heldNextObsSeq++
	s.heldAppliedObsSeq = s.heldNextObsSeq
	s.heldAcctEpoch++
	s.heldWeightsCache = nil
	s.heldCodesAt = time.Time{}
	s.heldWeightsAt = time.Time{}
	s.heldLastProbeAt = time.Time{}
	s.heldLastProbeGen = 0
	s.mu.Unlock()
	service := research.New(account, func() (provider.ResearchBroker, func() bool) {
		s.mu.RLock()
		c, generation := s.opend, s.opendGeneration
		s.mu.RUnlock()
		if c == nil {
			return nil, nil
		}
		return c, func() bool {
			s.mu.RLock()
			defer s.mu.RUnlock()
			return s.opend == c && s.opendGeneration == generation
		}
	})
	service.SetAccountObserver(research.AccountObserver{
		Begin: func(ctx context.Context) any {
			gen, obsSeq := s.beginAccountObservation()
			if st, ok := ctx.Value(researchObsCtxKey{}).(*researchObsState); ok && st != nil {
				st.used = true
				st.gen = gen
				st.obsSeq = obsSeq
				return st
			}
			return &researchObsState{used: true, gen: gen, obsSeq: obsSeq}
		},
		OnResolved: func(token any, accountID string, observedAt time.Time) {
			st, ok := token.(*researchObsState)
			if !ok || st == nil {
				return
			}
			epoch, accepted := s.commitAccountResolvedFenced(st.gen, st.obsSeq, accountID, observedAt)
			st.acctEpoch = epoch
			st.acctAccepted = accepted
		},
		OnRejected: func(token any, reason string, observedAt time.Time) {
			st, ok := token.(*researchObsState)
			if !ok || st == nil {
				return
			}
			s.commitAccountBlockedFenced(st.gen, st.obsSeq, reason, observedAt)
		},
		OnMismatch: func(token any, reason string, observedAt time.Time) {
			st, ok := token.(*researchObsState)
			if !ok || st == nil || !st.acctAccepted {
				return
			}
			s.commitIdentityMismatchFenced(st.gen, st.acctEpoch, st.obsSeq, reason, observedAt)
			st.acctAccepted = false
		},
	})
	s.SetResearchBuilder(service)
}

func (s *Server) handleResearchContext(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	service := s.getResearch()
	code := "research_unavailable"
	if service != nil {
		out, err := service.Build(r.Context())
		if err == nil {
			writeJSON(w, http.StatusOK, out)
			return
		}
		var failure *research.Failure
		if errors.As(err, &failure) {
			code = failure.Code
		}
	}
	status := http.StatusServiceUnavailable
	if code == "research_rate_limited" {
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "30")
	}
	writeJSON(w, status, map[string]any{"error_code": code, "items": nil, "holdings_coverage": research.Coverage{Scope: "us_positions_returned_by_opend", Status: "unavailable"}})
}
