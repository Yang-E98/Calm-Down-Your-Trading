package trigger

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func RetryDelay(attempt int, jitter time.Duration) time.Duration {
	exp := attempt
	if exp < 0 {
		exp = 0
	}
	if exp > 8 {
		exp = 8
	}
	d := time.Second * time.Duration(1<<uint(exp))
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	if jitter < 0 {
		jitter = 0
	}
	return d + jitter
}

func jitter1s() time.Duration {
	return time.Duration(rand.IntN(1000)) * time.Millisecond
}

// classifySendErr：超时/网络/429/5xx 可重试；401/403/其它 4xx 永久 BLOCKED。
func classifySendErr(err error) (retryable bool, blockReason string) {
	if err == nil {
		return false, ""
	}
	var se notify.StatusError
	if errors.As(err, &se) {
		if se.Status == 429 || se.Status >= 500 {
			return true, ""
		}
		if se.Status >= 400 && se.Status < 500 {
			return false, rules.BlockReasonPermanent
		}
		if se.Status == 0 {
			return false, rules.BlockReasonConfig
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true, ""
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true, ""
	}
	if strings.Contains(err.Error(), "ntfy send") {
		return true, ""
	}
	return true, ""
}

func (l *Loop) runOutbox(ctx context.Context) {
	if notify.IsConfigured(l.notifier) {
		if n, err := l.st.RequeueConfigBlocked(); err != nil {
			l.log.Error("requeue config-blocked failed", "err", err)
		} else if n > 0 {
			l.log.Info("requeued config-blocked trigger events", "n", n)
		}
	}
	t := time.NewTicker(l.cfg.OutboxPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.outboxOnce(ctx)
		}
	}
}

func (l *Loop) outboxOnce(ctx context.Context) {
	ev, err := l.st.ClaimDueEvent(time.Now(), l.cfg.Lease)
	if err != nil {
		l.log.Error("claim trigger event failed", "err", err)
		return
	}
	if ev == nil {
		return
	}
	if !notify.IsConfigured(l.notifier) {
		if err := l.st.BlockEvent(ev.ID, ev.LeaseToken, "ntfy 未配置或 Noop", rules.BlockReasonConfig); errors.Is(err, store.ErrStaleLease) {
			return
		} else if err != nil {
			l.log.Error("block unconfigured event failed", "id", ev.ID, "err", err)
		}
		l.alertOps("notify_unconfigured", "到价事件无法投递：ntfy 未配置")
		return
	}
	title, body := FormatHit(ev.Code, ev.Direction, ev.Price, ev.Note, ev.ID)
	sendCtx, cancel := context.WithTimeout(ctx, l.cfg.SendTimeout)
	err = l.notifier.Send(sendCtx, title, body, 5)
	cancel()
	now := time.Now()
	if err == nil {
		if err := l.st.CompleteDelivered(ev.ID, ev.LeaseToken, now); errors.Is(err, store.ErrStaleLease) {
			return
		} else if err != nil {
			l.log.Error("mark delivered failed", "id", ev.ID, "err", err)
		}
		return
	}
	retry, reason := classifySendErr(err)
	if ctx.Err() != nil {
		retry = true
	}
	if retry {
		next := now.Add(RetryDelay(ev.Attempt+1, jitter1s()))
		if err := l.st.ReturnPending(ev.ID, ev.LeaseToken, ev.Attempt+1, err.Error(), next); errors.Is(err, store.ErrStaleLease) {
			return
		} else if err != nil {
			l.log.Error("return pending failed", "id", ev.ID, "err", err)
		}
		return
	}
	if reason == "" {
		reason = rules.BlockReasonPermanent
	}
	if err := l.st.BlockEvent(ev.ID, ev.LeaseToken, err.Error(), reason); errors.Is(err, store.ErrStaleLease) {
		return
	} else if err != nil {
		l.log.Error("block event failed", "id", ev.ID, "err", err)
	}
	l.alertOps("notify_blocked", fmt.Sprintf("trigger event %s BLOCKED: %v", ev.ID, err))
}
