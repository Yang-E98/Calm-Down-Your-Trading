package trigger

import (
	"context"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

func (l *Loop) runReconcile(ctx context.Context) {
	t := time.NewTicker(l.cfg.ReconcileEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.reconcileCh:
			l.reconcile(ctx)
		case <-t.C:
			l.reconcile(ctx)
		}
	}
}

func (l *Loop) reconcile(ctx context.Context) {
	w, gen := l.currentWireGen()
	if w == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if gs, err := w.GetGlobalState(rctx); err == nil && gs != nil {
		if l.rights.SetQotLoginedFor(gen, gs.QotLogined) {
			l.mu.Lock()
			if l.wire == w && l.attachGen == gen {
				l.session = opend.MarketStateName(gs.MarketUS)
			}
			l.mu.Unlock()
		}
	}
	if !l.isActive(w, gen) {
		return
	}
	snap, err := w.GetSubInfo(rctx)
	if err != nil {
		l.log.Error("Qot_GetSubInfo 失败，本周期不对账、不盲目 UnsubAll，保留上次已确认集合", "err", err)
		return
	}
	if snap.RemainQuota < 0 {
		snap.RemainQuota = 0
	}
	connID := w.ConnectionID()
	now := time.Now()
	own := make(map[string]struct{}, len(snap.OwnBasic))
	for _, c := range snap.OwnBasic {
		own[c] = struct{}{}
		if err := l.st.ObserveUnknown(c, connID, now); err != nil {
			l.log.Error("observe unknown subscription failed", "code", c, "err", err)
		}
	}
	maxHold := l.cfg.MaxBasicSubs
	usable := len(snap.OwnBasic) + snap.RemainQuota
	if usable < maxHold {
		maxHold = usable
	}
	if maxHold < 0 {
		maxHold = 0
	}

	var active []string
	for _, r := range l.eng.List() {
		if r.Status == rules.StatusActive {
			active = append(active, r.Code)
		}
	}
	pos, err := l.st.ListSnapshotCodes()
	if err != nil {
		l.log.Error("list snapshot codes failed", "err", err)
		pos = nil
	}
	want, _ := FillDesired(active, pos, maxHold)
	wantSet := make(map[string]struct{}, len(want))
	for _, c := range want {
		wantSet[c] = struct{}{}
	}

	var toSub, toUnsub []string
	for _, c := range want {
		if _, ok := own[c]; !ok {
			toSub = append(toSub, c)
		}
	}
	for c := range own {
		if _, ok := wantSet[c]; ok {
			continue
		}
		okUn, err := l.st.UnsubscribeAllowed(c, connID, now, l.cfg.UnsubHold)
		if err != nil {
			l.log.Error("unsubscribe age check failed", "code", c, "err", err)
			continue
		}
		if !okUn {
			continue
		}
		toUnsub = append(toUnsub, c)
	}
	if snap.RemainQuota == 0 {
		toSub = nil
	} else if len(toSub) > snap.RemainQuota {
		toSub = toSub[:snap.RemainQuota]
	}

	confirmed := make(map[string]struct{}, len(own)+len(toSub))
	for c := range own {
		confirmed[c] = struct{}{}
	}

	if len(toSub) > 0 {
		if err := w.Subscribe(rctx, toSub); err != nil {
			l.log.Error("Subscribe 失败", "err", err, "n", len(toSub))
		} else {
			at := time.Now()
			for _, c := range toSub {
				confirmed[c] = struct{}{}
				if err := l.st.RecordSubscribed(c, connID, at); err != nil {
					l.log.Error("record subscribed_at failed", "code", c, "err", err)
				}
			}
		}
	}
	if len(toUnsub) > 0 {
		if err := w.Unsubscribe(rctx, toUnsub); err != nil {
			l.log.Error("Unsubscribe 失败", "err", err, "n", len(toUnsub))
		} else {
			for _, c := range toUnsub {
				delete(confirmed, c)
				if err := l.st.DeleteSubscription(c, connID); err != nil {
					l.log.Error("delete subscription row failed", "code", c, "err", err)
				}
			}
		}
	}

	if !l.isActive(w, gen) {
		return
	}

	mon := make(map[string]struct{}, len(want))
	for _, c := range want {
		if _, ok := confirmed[c]; ok {
			mon[c] = struct{}{}
		}
	}
	unmon := map[string]struct{}{}
	for _, r := range l.eng.List() {
		if r.Status != rules.StatusActive {
			continue
		}
		if _, ok := mon[r.Code]; !ok {
			unmon[r.Code] = struct{}{}
		}
	}
	if len(unmon) > 0 {
		l.alertOps("unmonitored", "部分活跃规则因额度未能订阅，已标 unmonitored")
	}
	l.capMu.Lock()
	l.seenSubInfo = true
	l.lastMaxHold = maxHold
	l.lastRemain = snap.RemainQuota
	l.monitored = mon
	l.unmonitored = unmon
	l.capMu.Unlock()
}
