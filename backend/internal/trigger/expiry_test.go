package trigger

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func expiryLoop(t *testing.T, cfg Config) (*Loop, *store.Store, *rules.Engine, *recordingNotifier) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(t.TempDir(), "e.db"), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := rules.NewEngine()
	n := &recordingNotifier{}
	loop, err := NewLoop(log, st, eng, n, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return loop, st, eng, n
}

func seedRule(t *testing.T, st *store.Store, eng *rules.Engine, code string, until *time.Time) rules.Rule {
	t.Helper()
	p, _ := money.ParseDecimal("180")
	r := eng.Prepare(rules.Rule{Code: code, Direction: rules.Below, Price: p, Note: "当初", ValidUntil: until})
	if err := st.InsertRule(r); err != nil {
		t.Fatal(err)
	}
	eng.Publish(r)
	return r
}

func dbStatus(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	list, err := st.ListRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if r.ID == id {
			return r.Status
		}
	}
	return ""
}

func drainReconcile(l *Loop) bool {
	select {
	case <-l.reconcileCh:
		return true
	default:
		return false
	}
}

func isCapacity(err error) bool {
	var ce *CapacityError
	return errors.As(err, &ce)
}

// 没有任何 Wire（OpenD 未连接）时扫描照常持久化 expired，请求对账，不出站、不通知。
func TestExpireSweepRunsWithoutOpenD(t *testing.T) {
	loop, st, eng, n := expiryLoop(t, DefaultConfig())
	now := time.Now()
	past := now.Add(-48 * time.Hour)
	r := seedRule(t, st, eng, "US.AAPL", &past)

	if got := loop.expireDue(now); got != 1 {
		t.Fatalf("应过期 1 条, got %d", got)
	}
	if s := dbStatus(t, st, r.ID); s != rules.StatusExpired {
		t.Fatalf("权威库应为 expired, got %s", s)
	}
	if !drainReconcile(loop) {
		t.Error("有过期时应请求对账")
	}
	if evs, _ := st.ListTriggerEvents(); len(evs) != 0 {
		t.Errorf("过期不得写 trigger_events, got %d", len(evs))
	}
	if n.n != 0 {
		t.Errorf("过期不得通知, sends=%d", n.n)
	}
	if loop.expireDue(now) != 0 || drainReconcile(loop) {
		t.Error("无新过期时不应提交或请求对账")
	}
}

// evaluate=false 只暂停到价命中：时间过期继续，既有 PENDING 事件原样保留。
func TestExpireSweepContinuesWhenEvaluateOff(t *testing.T) {
	loop, st, eng, _ := expiryLoop(t, DefaultConfig())
	loop.SetEvaluate(false)
	now := time.Now()
	past := now.Add(-time.Hour)
	other := seedRule(t, st, eng, "US.MSFT", nil)
	if _, err := st.CommitTriggered(other.ID, 1, rules.StatusActive, rules.TriggerEvent{
		ID: "ev-pending", RuleID: other.ID, RuleVersion: 2, Code: other.Code, Direction: other.Direction,
		Price: other.Price, Note: other.Note, CreatedAt: now, Status: rules.EventPending,
	}); err != nil {
		t.Fatal(err)
	}
	r := seedRule(t, st, eng, "US.AAPL", &past)

	if got := loop.expireDue(now); got != 1 {
		t.Fatalf("evaluate=false 时仍应过期, got %d", got)
	}
	if s := dbStatus(t, st, r.ID); s != rules.StatusExpired {
		t.Fatalf("应持久化 expired, got %s", s)
	}
	evs, err := st.ListTriggerEvents()
	if err != nil || len(evs) != 1 || evs[0].ID != "ev-pending" || evs[0].Status != rules.EventPending {
		t.Fatalf("既有 PENDING 事件应原样保留且无新事件: %+v err=%v", evs, err)
	}
}

// 本地容量回归（seenSubInfo=false）：过期前已过期规则仍占名额，扫描后新标的可加。
func TestExpireSweepFreesLocalRuleCapacity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxBasicSubs = 1
	loop, st, eng, _ := expiryLoop(t, cfg)
	now := time.Now()
	past := now.Add(-48 * time.Hour)
	seedRule(t, st, eng, "US.AAPL", &past)

	if err := loop.CheckAdd("US.MSFT"); !isCapacity(err) {
		t.Fatalf("扫描前应因已过期规则占位被拒, got %v", err)
	}
	loop.expireDue(now)
	if err := loop.CheckAdd("US.MSFT"); err != nil {
		t.Fatalf("扫描后本地容量应释放, got %v", err)
	}
}

// 券商额度按既有对账最终收敛：remain=0 时，持有窗内、退订失败、退订成功但
// 尚未重新观测额度，都不得假报可用；后续 GetSubInfo 观测到额度后才允许。
func TestExpireSweepBrokerQuotaConvergesThroughReconcile(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UnsubHold = time.Hour
	loop, st, eng, _ := expiryLoop(t, cfg)
	w := &fakeWire{id: 7, snap: opend.SubSnapshot{OwnBasic: []string{"US.AAPL"}, RemainQuota: 0}}
	gen, _ := loop.bind(w)
	qualify(t, loop, gen)
	ctx := context.Background()

	until := time.Now().Add(time.Hour)
	seedRule(t, st, eng, "US.AAPL", &until)
	loop.reconcile(ctx)
	if err := loop.CheckAdd("US.MSFT"); !isCapacity(err) {
		t.Fatalf("基线：remain=0 应拒绝, got %v", err)
	}

	if loop.expireDue(until.Add(time.Second)) != 1 {
		t.Fatal("应过期最后一条规则")
	}
	loop.reconcile(ctx)
	if len(w.unsubs) != 0 {
		t.Fatalf("持有窗内不得退订: %v", w.unsubs)
	}
	if err := loop.CheckAdd("US.MSFT"); !isCapacity(err) {
		t.Fatalf("持有窗内不得假报可用, got %v", err)
	}

	loop.cfg.UnsubHold = 0
	w.unsubErr = errors.New("unsub failed")
	loop.reconcile(ctx)
	if err := loop.CheckAdd("US.MSFT"); !isCapacity(err) {
		t.Fatalf("退订失败不得假报可用, got %v", err)
	}

	w.unsubErr = nil
	loop.reconcile(ctx)
	if !slices.Contains(w.unsubs, "US.AAPL") {
		t.Fatalf("持有窗过后应退订 AAPL: %v", w.unsubs)
	}
	if err := loop.CheckAdd("US.MSFT"); !isCapacity(err) {
		t.Fatalf("退订成功但未重新观测额度前不得假报可用, got %v", err)
	}

	w.snap = opend.SubSnapshot{RemainQuota: 1}
	loop.reconcile(ctx)
	if err := loop.CheckAdd("US.MSFT"); err != nil {
		t.Fatalf("后续额度观测确认后应允许新标的, got %v", err)
	}
}

// 同一代码仍被其他活跃规则或持仓需要时，过期后订阅保留不退；无其他需求的对照组
// 必须退订，证明持有窗已真正关闭、保留确实来自期望集。NewLoop 会把非正的
// UnsubHold 恢复成一分钟，所以持有窗必须在构造之后改。
func TestExpireSweepKeepsSubscriptionStillNeeded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		seed      func(t *testing.T, st *store.Store, eng *rules.Engine)
		wantUnsub bool
	}{
		{"其他活跃规则", func(t *testing.T, st *store.Store, eng *rules.Engine) {
			seedRule(t, st, eng, "US.AAPL", nil)
		}, false},
		{"持仓", func(t *testing.T, st *store.Store, _ *rules.Engine) {
			p, _ := money.ParseDecimal("1")
			at := time.Now().UTC()
			if err := st.ReplaceSnapshots("111", "SIMULATE", at, []store.PositionSnapshot{{
				AccountID: "111", TrdEnv: "SIMULATE", Market: "US", Code: "US.AAPL", Qty: p,
				CurrentPrice: p, Currency: "USD", QuoteTimeSource: "unknown", RetrievedAt: at,
			}}); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"对照：无其他需求", func(*testing.T, *store.Store, *rules.Engine) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loop, st, eng, _ := expiryLoop(t, DefaultConfig())
			loop.cfg.UnsubHold = 0
			w := &fakeWire{id: 9, snap: opend.SubSnapshot{OwnBasic: []string{"US.AAPL"}, RemainQuota: 0}}
			gen, _ := loop.bind(w)
			qualify(t, loop, gen)
			until := time.Now().Add(time.Hour)
			target := seedRule(t, st, eng, "US.AAPL", &until)
			tc.seed(t, st, eng)

			if loop.expireDue(until.Add(time.Second)) != 1 {
				t.Fatal("目标规则应被扫描过期")
			}
			if s := dbStatus(t, st, target.ID); s != rules.StatusExpired {
				t.Fatalf("目标规则应为 expired, got %s", s)
			}
			loop.reconcile(context.Background())
			if got := slices.Contains(w.unsubs, "US.AAPL"); got != tc.wantUnsub {
				t.Fatalf("退订 AAPL = %v, want %v (unsubs=%v)", got, tc.wantUnsub, w.unsubs)
			}
		})
	}
}

// Start 后立即扫描一次，不等第一个周期。
func TestStartRunsImmediateExpirySweep(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ExpireEvery = time.Hour
	loop, st, eng, _ := expiryLoop(t, cfg)
	past := time.Now().Add(-time.Hour)
	r := seedRule(t, st, eng, "US.AAPL", &past)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loop.Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for dbStatus(t, st, r.ID) != rules.StatusExpired {
		if time.Now().After(deadline) {
			t.Fatal("Start 后应立即执行一次过期扫描")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
