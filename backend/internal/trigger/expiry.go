package trigger

import (
	"context"
	"time"
)

// runExpiry 独立于 OpenD 连接与 evaluate 开关做按时过期（BRIEF-20261020）：
// 启动即扫一次，之后按 ExpireEvery 周期扫描。对账在断线时会直接返回，
// 所以过期不能挂在对账上。
func (l *Loop) runExpiry(ctx context.Context) {
	l.expireDue(time.Now())
	t := time.NewTicker(l.cfg.ExpireEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			l.expireDue(now)
		}
	}
}

// expireDue 不取 rights 锁：过期不是到价命中，与行情路径的竞争由 CAS 裁决。
// 有规则过期时请求对账；券商侧额度仍按既有对账约定最终收敛。
func (l *Loop) expireDue(now time.Time) int {
	n, err := l.eng.ExpireDue(l.st, now)
	if err != nil {
		l.log.Error("规则按时过期提交失败，下一周期重试", "err", err)
	}
	if n > 0 {
		l.log.Info("规则已按时过期", "n", n)
		l.RequestReconcile()
	}
	return n
}
