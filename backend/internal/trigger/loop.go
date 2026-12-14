package trigger

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// Wire 是 trigger 对 OpenD 连接的最小依赖（测试可假实现）。
type Wire interface {
	Subscribe(ctx context.Context, codes []string) error
	Unsubscribe(ctx context.Context, codes []string) error
	GetSubInfo(ctx context.Context) (opend.SubSnapshot, error)
	ConnectionID() uint64
	GetGlobalState(ctx context.Context) (*opend.GlobalState, error)
	GetUserInfoUSRight(ctx context.Context) (int32, error)
}

// CapacityError 新建规则因订阅额度被拒绝（HTTP 409）。
type CapacityError struct {
	Message     string `json:"error"`
	ErrorCode   string `json:"error_code"`
	Monitored   int    `json:"monitored"`
	Cap         int    `json:"cap"`
	RemainQuota int    `json:"remain_quota"`
}

func (e *CapacityError) Error() string { return e.Message }

type Loop struct {
	log      *slog.Logger
	st       *store.Store
	eng      *rules.Engine
	notifier notify.Notifier
	cfg      Config
	rights   *Rights
	queue    *Queue

	mu         sync.Mutex
	wire       Wire
	attachGen  uint64
	session    string
	bootCancel context.CancelFunc

	admitMu     sync.Mutex
	capMu       sync.Mutex
	lastMaxHold int
	lastRemain  int
	seenSubInfo bool
	monitored   map[string]struct{}
	unmonitored map[string]struct{}

	alertMu   sync.Mutex
	lastAlert map[string]time.Time
	opsPend   map[string]string
	opsWake   chan struct{}
	staged    stagedRights

	reconcileCh chan struct{}
	evalCh      chan struct{}
}

func NewLoop(log *slog.Logger, st *store.Store, eng *rules.Engine, n notify.Notifier, cfg Config) (*Loop, error) {
	if cfg.MaxBasicSubs <= 0 {
		cfg.MaxBasicSubs = 80
	}
	if cfg.Lease <= 0 {
		cfg.Lease = 30 * time.Second
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = 10 * time.Second
	}
	if cfg.SendTimeout >= cfg.Lease {
		return nil, fmt.Errorf("trigger: send_timeout (%s) 必须小于 lease (%s)", cfg.SendTimeout, cfg.Lease)
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = 120 * time.Second
	}
	if cfg.MaxFutureSkew <= 0 {
		cfg.MaxFutureSkew = 30 * time.Second
	}
	if cfg.UnsubHold <= 0 {
		cfg.UnsubHold = time.Minute
	}
	if cfg.ReconcileEvery <= 0 {
		cfg.ReconcileEvery = 15 * time.Second
	}
	if cfg.DegradedAlertEvery <= 0 {
		cfg.DegradedAlertEvery = 5 * time.Minute
	}
	if cfg.OutboxPoll <= 0 {
		cfg.OutboxPoll = 200 * time.Millisecond
	}
	if cfg.ExpireEvery <= 0 {
		cfg.ExpireEvery = 30 * time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	return &Loop{
		log:         log,
		st:          st,
		eng:         eng,
		notifier:    n,
		cfg:         cfg,
		rights:      NewRights(cfg.Evaluate),
		queue:       NewQueue(cfg.QueueSlots),
		monitored:   map[string]struct{}{},
		unmonitored: map[string]struct{}{},
		lastAlert:   map[string]time.Time{},
		opsPend:     map[string]string{},
		opsWake:     make(chan struct{}, 1),
		lastMaxHold: cfg.MaxBasicSubs,
		reconcileCh: make(chan struct{}, 1),
		evalCh:      make(chan struct{}, 1),
	}, nil
}

func (l *Loop) Rights() *Rights { return l.rights }
func (l *Loop) Queue() *Queue   { return l.queue }

func (l *Loop) SetEvaluate(v bool) { l.rights.SetEvaluate(v) }

func (l *Loop) Start(ctx context.Context) {
	go l.runOpsAlerts(ctx)
	go l.runOutbox(ctx)
	go l.runEval(ctx)
	go l.runReconcile(ctx)
	go l.runExpiry(ctx)
}

func (l *Loop) RequestReconcile() {
	select {
	case l.reconcileCh <- struct{}{}:
	default:
	}
}

func (l *Loop) RequestEval() {
	select {
	case l.evalCh <- struct{}{}:
	default:
	}
}

// Attach 在新 Client 连上后调用：世代切换 → 先注册 1003 再 3005 → 再引导 GetUserInfo。
// 回调闭包捕获 (cli, gen)：旧连接的迟到帧不得改写当前世代，也不得把新世代戳到旧报价上。
func (l *Loop) Attach(cli *opend.Client) {
	if cli == nil {
		l.Detach()
		return
	}
	gen, bootCtx := l.bind(cli)
	cli.OnPush(opend.ProtoIDNotify, func(body []byte) { l.handleNotify(cli, gen, body) })
	cli.OnPush(opend.ProtoIDQotUpdateBasic, func(body []byte) { l.handleQuote(cli, gen, body) })
	go l.bootstrap(bootCtx, cli, gen)
	l.RequestReconcile()
}

// bind 切换世代并记下当前 Wire。测试用假连接走这里，避免构造 *opend.Client。
func (l *Loop) bind(src Wire) (uint64, context.Context) {
	l.cancelBootstrap()
	gen := l.rights.BeginGeneration()
	l.staged.reset(gen)
	l.queue.DropNotGeneration(gen)
	bootCtx, cancel := context.WithCancel(context.Background())
	l.mu.Lock()
	l.wire = src
	l.attachGen = gen
	l.session = ""
	l.bootCancel = cancel
	l.mu.Unlock()
	return gen, bootCtx
}

func (l *Loop) Detach() {
	l.cancelBootstrap()
	dead := l.rights.BeginGeneration()
	l.staged.reset(dead)
	l.queue.DropNotGeneration(dead)
	l.capMu.Lock()
	l.seenSubInfo = false
	l.monitored = map[string]struct{}{}
	l.unmonitored = map[string]struct{}{}
	l.capMu.Unlock()
	l.mu.Lock()
	l.wire = nil
	l.attachGen = 0
	l.session = ""
	l.mu.Unlock()
}

func (l *Loop) cancelBootstrap() {
	l.mu.Lock()
	c := l.bootCancel
	l.bootCancel = nil
	l.mu.Unlock()
	if c != nil {
		c()
	}
}

func (l *Loop) isActive(src Wire, gen uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wire != nil && l.wire == src && l.attachGen == gen
}

func (l *Loop) currentWireGen() (Wire, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wire, l.attachGen
}

func (l *Loop) bootstrap(ctx context.Context, src Wire, gen uint64) {
	if !l.isActive(src, gen) {
		return
	}
	if gs, err := src.GetGlobalState(ctx); err == nil && gs != nil {
		if !l.rights.SetQotLoginedFor(gen, gs.QotLogined) {
			return
		}
		l.mu.Lock()
		if l.wire == src && l.attachGen == gen {
			l.session = opend.MarketStateName(gs.MarketUS)
		}
		l.mu.Unlock()
	} else if err != nil {
		if ctx.Err() != nil {
			return
		}
		l.log.Warn("GetGlobalState 引导失败，保持 fail-closed", "err", err)
	}
	if !l.isActive(src, gen) {
		return
	}
	// 必须在 GetUserInfo 前重拍 revision：SetQotLogined 自己会 +revision，
	// 若仍用 Attach 时的旧 rev，健康已登录连接会永远 usKnown=false。
	g2, rev := l.rights.SnapshotForBootstrap()
	if g2 != gen {
		return
	}
	raw, err := src.GetUserInfoUSRight(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		l.log.Error("GetUserInfo(1005) 失败，美股权限保持未观测", "err", err)
		l.alertOps("rights_bootstrap", "GetUserInfo 失败，到价评估暂停")
		return
	}
	if !l.isActive(src, gen) {
		return
	}
	l.flushStaged()
	if !l.rights.ApplyBootstrap(gen, rev, raw) {
		l.log.Info("丢弃晚到的 GetUserInfo，1003 已更新权限", "captured_gen", gen, "captured_rev", rev)
		return
	}
	l.log.Info("已应用 GetUserInfo 美股权限", "us_qot_right", raw)
}

func (l *Loop) handleNotify(src Wire, gen uint64, body []byte) {
	if !l.isActive(src, gen) {
		return
	}
	n, err := opend.DecodeNotify(body)
	if err != nil {
		l.log.Warn("解码 1003 失败", "err", err)
		return
	}
	switch n.Type {
	case 3: // CONN_STATUS
		if n.QotLogined != nil {
			l.staged.stageLogin(gen, *n.QotLogined)
			if !*n.QotLogined {
				l.alertOps("qot_logout", "行情登录丢失，已暂停到价评估")
			}
		}
	case 4: // QOT_RIGHT
		if n.UsQotRight != nil {
			l.staged.stageRight(gen, *n.UsQotRight)
			if !AllowsUSRealtime(*n.UsQotRight, true) {
				l.alertOps("qot_right", fmt.Sprintf("美股权限非 LV1/LV2/LV3（raw=%d），已暂停到价评估", *n.UsQotRight))
			}
		}
	default:
		l.log.Info("忽略未知 1003 子类型", "type", n.Type)
	}
}

func (l *Loop) handleQuote(src Wire, gen uint64, body []byte) {
	if !l.isActive(src, gen) {
		return
	}
	pushes := opend.DecodeUpdateBasicQot(body)
	if len(pushes) == 0 {
		return
	}
	tok := l.staged.overlay(l.rights.Snapshot())
	if tok.Generation != gen {
		return
	}
	l.mu.Lock()
	session := l.session
	l.mu.Unlock()
	now := time.Now().UTC()
	for _, p := range pushes {
		ev := QuoteEvent{
			Quote:          p.Quote,
			ReceivedAt:     now,
			ConnGeneration: gen, // 闭包捕获的世代，禁止用当下 Snapshot 重贴标签
			UsQotRight:     tok.UsQotRight,
			UsKnown:        tok.UsKnown,
			Session:        session,
			Suspended:      p.Suspended,
		}
		if !l.queue.Enqueue(ev) {
			l.log.Error("行情队列已满，丢弃入站", "code", p.Quote.Code, "dropped", l.queue.Dropped())
		}
	}
	l.RequestEval()
}

func (l *Loop) runEval(ctx context.Context) {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.evalCh:
			l.consume()
		case <-t.C:
			l.consume()
		}
	}
}

func (l *Loop) consume() {
	l.flushStaged()
	batch := l.queue.TakeAll()
	for _, ev := range batch {
		l.evalOne(ev)
	}
}

func (l *Loop) flushStaged() {
	_, gen := l.currentWireGen()
	if gen == 0 {
		return
	}
	login, right := l.staged.take(gen)
	if login != nil {
		l.rights.SetQotLoginedFor(gen, *login)
	}
	if right != nil {
		l.rights.ApplyQotRightFor(gen, *right)
	}
}

func (l *Loop) evalOne(ev QuoteEvent) {
	l.rights.RLock()
	base := l.rights.SnapshotLocked()
	tok := l.staged.overlay(base)
	q := Classify(ev, tok.Generation, tok, l.cfg.StaleAfter, l.cfg.MaxFutureSkew)
	if q != QualityQualified {
		l.rights.RUnlock()
		if q == QualityDegraded && tok.Evaluate {
			l.alertOps("degraded", "行情质量 DEGRADED，跳过到价评估")
		}
		return
	}
	still := func() bool {
		if !l.rights.MatchesLocked(base) {
			return false
		}
		now := l.staged.overlay(l.rights.SnapshotLocked())
		return now.AllowsTrigger() && now.Generation == tok.Generation
	}
	hits, err := l.eng.EvaluateAndCommitQualified(l.st, still, ev.Quote.Code, ev.Quote.CurPrice)
	l.rights.RUnlock()
	if err != nil {
		l.log.Error("EvaluateAndCommitQualified 失败", "code", ev.Quote.Code, "err", err)
	}
	for _, h := range hits {
		l.log.Info("规则命中已落库", "event_id", h.EventID, "rule_id", h.Rule.ID, "code", h.Rule.Code, "quality", QualityQualified)
	}
	if len(hits) > 0 {
		l.RequestReconcile()
		l.RequestEval() // 出站由 worker 扫表，这里只为尽快让规则订阅集收敛
	}
}

// AdmitAdd 把额度检查、落库、Publish 放在同一把锁里，避免两个请求同时抢走最后一个名额。
func (l *Loop) AdmitAdd(code string, commit func() error) error {
	l.admitMu.Lock()
	defer l.admitMu.Unlock()
	if err := l.checkAddLocked(code); err != nil {
		return err
	}
	return commit()
}

func (l *Loop) CheckAdd(code string) error {
	l.admitMu.Lock()
	defer l.admitMu.Unlock()
	return l.checkAddLocked(code)
}

func (l *Loop) checkAddLocked(code string) error {
	l.capMu.Lock()
	maxHold := l.lastMaxHold
	remain := l.lastRemain
	monitored := l.monitored
	seen := l.seenSubInfo
	l.capMu.Unlock()
	if maxHold <= 0 {
		maxHold = l.cfg.MaxBasicSubs
	}
	if _, ok := monitored[code]; ok {
		return nil
	}
	if seen && remain <= 0 {
		return &CapacityError{
			Message:     "订阅额度不足，该标的无法监控",
			ErrorCode:   "subscription_capacity",
			Monitored:   len(monitored),
			Cap:         l.cfg.MaxBasicSubs,
			RemainQuota: remain,
		}
	}
	var active []string
	for _, r := range l.eng.List() {
		if r.Status == rules.StatusActive {
			active = append(active, r.Code)
		}
	}
	if WouldExceedRuleCap(active, code, maxHold) {
		return &CapacityError{
			Message:     "订阅额度不足，该标的无法监控",
			ErrorCode:   "subscription_capacity",
			Monitored:   len(monitored),
			Cap:         l.cfg.MaxBasicSubs,
			RemainQuota: remain,
		}
	}
	pos, _ := l.st.ListSnapshotCodes()
	want, _ := FillDesired(append(append([]string{}, active...), code), pos, maxHold)
	for _, c := range want {
		if c == code {
			return nil
		}
	}
	return &CapacityError{
		Message:     "订阅额度不足，该标的无法监控",
		ErrorCode:   "subscription_capacity",
		Monitored:   len(monitored),
		Cap:         l.cfg.MaxBasicSubs,
		RemainQuota: remain,
	}
}

func (l *Loop) MonitorState(code string) string {
	l.capMu.Lock()
	defer l.capMu.Unlock()
	if !l.seenSubInfo {
		return "unknown"
	}
	if _, ok := l.monitored[code]; ok {
		return "monitored"
	}
	if _, ok := l.unmonitored[code]; ok {
		return "unmonitored"
	}
	return "unknown"
}

func (l *Loop) Requeue(id string) error {
	return l.st.RequeueBlocked(id)
}

func (l *Loop) OutboxOpenCount() (pending, sending, blocked int, err error) {
	return l.st.OutboxOpenCount()
}

func (l *Loop) OpenOutbox() ([]store.OpenOutboxRow, error) {
	return l.st.ListOpenOutbox()
}

func (l *Loop) alertOps(key, msg string) {
	l.alertMu.Lock()
	last := l.lastAlert[key]
	if time.Since(last) < l.cfg.DegradedAlertEvery {
		l.alertMu.Unlock()
		return
	}
	l.lastAlert[key] = time.Now()
	if l.opsPend == nil {
		l.opsPend = map[string]string{}
	}
	l.opsPend[key] = msg
	l.alertMu.Unlock()
	l.log.Error("ops", "key", key, "msg", msg)
	select {
	case l.opsWake <- struct{}{}:
	default:
	}
}

func (l *Loop) runOpsAlerts(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.opsWake:
			l.alertMu.Lock()
			batch := l.opsPend
			l.opsPend = map[string]string{}
			l.alertMu.Unlock()
			if !notify.IsConfigured(l.notifier) {
				continue
			}
			for _, msg := range batch {
				c, cancel := context.WithTimeout(ctx, l.cfg.SendTimeout)
				_ = l.notifier.Send(c, "Stock Manager 运维告警 / ops", msg, 3)
				cancel()
			}
		}
	}
}
