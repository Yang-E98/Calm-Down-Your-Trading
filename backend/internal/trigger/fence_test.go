package trigger

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pbnotify "github.com/futuopen/ftapi4go/pb/notify"
	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotupdatebasicqot"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

type fakeWire struct {
	mu sync.Mutex
	id uint64

	gs    *opend.GlobalState
	gsErr error

	usRight int32
	usErr   error

	userOnce    sync.Once
	userStarted chan struct{}
	userRelease chan struct{}

	snap       opend.SubSnapshot
	subInfoErr error
	subErr     error
	unsubErr   error
	subs       []string
	unsubs     []string
}

func (f *fakeWire) ConnectionID() uint64 { return f.id }

func (f *fakeWire) Subscribe(_ context.Context, codes []string) error {
	if f.subErr != nil {
		return f.subErr
	}
	f.mu.Lock()
	f.subs = append(f.subs, codes...)
	f.mu.Unlock()
	return nil
}

func (f *fakeWire) Unsubscribe(_ context.Context, codes []string) error {
	if f.unsubErr != nil {
		return f.unsubErr
	}
	f.mu.Lock()
	f.unsubs = append(f.unsubs, codes...)
	f.mu.Unlock()
	return nil
}

func (f *fakeWire) GetSubInfo(context.Context) (opend.SubSnapshot, error) {
	if f.subInfoErr != nil {
		return opend.SubSnapshot{}, f.subInfoErr
	}
	return f.snap, nil
}

func (f *fakeWire) GetGlobalState(ctx context.Context) (*opend.GlobalState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.gsErr != nil {
		return nil, f.gsErr
	}
	if f.gs == nil {
		return &opend.GlobalState{}, nil
	}
	return f.gs, nil
}

func (f *fakeWire) GetUserInfoUSRight(ctx context.Context) (int32, error) {
	if f.userStarted != nil {
		f.userOnce.Do(func() { close(f.userStarted) })
	}
	if f.userRelease != nil {
		select {
		case <-f.userRelease:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if f.usErr != nil {
		return 0, f.usErr
	}
	return f.usRight, nil
}

func encodeQotRight(raw int32) []byte {
	b, err := proto.Marshal(&pbnotify.Response{
		RetType: proto.Int32(0),
		S2C: &pbnotify.S2C{
			Type: proto.Int32(int32(pbnotify.NotifyType_NotifyType_QotRight)),
			QotRight: &pbnotify.QotRight{
				HkQotRight: proto.Int32(0),
				UsQotRight: proto.Int32(raw),
				CnQotRight: proto.Int32(0),
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func encodeBasicHit(price float64) []byte {
	b, err := proto.Marshal(&qotupdatebasicqot.Response{
		RetType: proto.Int32(0),
		S2C: &qotupdatebasicqot.S2C{
			BasicQotList: []*qotcommon.BasicQot{{
				Security: &qotcommon.Security{
					Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
					Code:   proto.String("AAPL"),
				},
				IsSuspended:     proto.Bool(false),
				ListTime:        proto.String(""),
				PriceSpread:     proto.Float64(0),
				UpdateTime:      proto.String(""),
				HighPrice:       proto.Float64(price),
				OpenPrice:       proto.Float64(price),
				LowPrice:        proto.Float64(price),
				CurPrice:        proto.Float64(price),
				LastClosePrice:  proto.Float64(price),
				Volume:          proto.Int64(0),
				Turnover:        proto.Float64(0),
				TurnoverRate:    proto.Float64(0),
				Amplitude:       proto.Float64(0),
				UpdateTimestamp: proto.Float64(float64(time.Now().UTC().Unix())),
			}},
		},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func testLoop(t *testing.T) (*Loop, *store.Store, *rules.Engine) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := rules.NewEngine()
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, eng, &recordingNotifier{}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return loop, st, eng
}

func seedActiveAAPL(t *testing.T, st *store.Store, eng *rules.Engine) {
	t.Helper()
	p, _ := money.ParseDecimal("180")
	r := eng.Prepare(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初"})
	if err := st.InsertRule(r); err != nil {
		t.Fatal(err)
	}
	eng.Publish(r)
}

func qualify(t *testing.T, l *Loop, gen uint64) {
	t.Helper()
	qualifyWith(t, l, gen, QotRightLevel1)
}

func qualifyWith(t *testing.T, l *Loop, gen uint64, raw int32) {
	t.Helper()
	if !l.rights.SetQotLoginedFor(gen, true) {
		t.Fatal("SetQotLoginedFor")
	}
	if !l.rights.ApplyQotRightFor(gen, raw) {
		t.Fatal("ApplyQotRightFor")
	}
}

func TestStaleHandlersCannotMutateOrCAS(t *testing.T) {
	loop, st, eng := testLoop(t)
	seedActiveAAPL(t, st, eng)

	oldW, newW := &fakeWire{id: 1}, &fakeWire{id: 2}
	gen1, _ := loop.bind(oldW)
	qualify(t, loop, gen1)

	loop.Detach()
	gen2, _ := loop.bind(newW)
	qualify(t, loop, gen2)

	loop.handleNotify(oldW, gen1, encodeQotRight(QotRightBmp))
	tok := loop.rights.Snapshot()
	if tok.UsQotRight != QotRightLevel1 || !tok.AllowsTrigger() {
		t.Fatalf("旧连接 1003 不得改写当前世代: %+v", tok)
	}

	loop.handleQuote(oldW, gen1, encodeBasicHit(1))
	loop.consume()
	all, err := st.ListTriggerEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("旧连接 3005 不得 CAS, events=%d", len(all))
	}

	loop.handleQuote(newW, gen2, encodeBasicHit(1))
	loop.consume()
	all, err = st.ListTriggerEvents()
	if err != nil || len(all) != 1 {
		t.Fatalf("当前连接应命中一次: n=%d err=%v", len(all), err)
	}
}

func TestDetachDropsQueuedHits(t *testing.T) {
	loop, st, eng := testLoop(t)
	seedActiveAAPL(t, st, eng)
	oldW := &fakeWire{id: 1}
	gen, _ := loop.bind(oldW)
	qualify(t, loop, gen)
	loop.handleQuote(oldW, gen, encodeBasicHit(1))
	loop.Detach()
	loop.consume()
	all, _ := st.ListTriggerEvents()
	if len(all) != 0 {
		t.Fatalf("Detach 后队列不得再 CAS, n=%d", len(all))
	}
	if loop.MonitorState("US.AAPL") != "unknown" {
		t.Fatalf("断线后应为 unknown, got %s", loop.MonitorState("US.AAPL"))
	}
}

func TestBootstrapRecaptureQualifiesWithout1003(t *testing.T) {
	loop, _, _ := testLoop(t)
	fw := &fakeWire{
		id:      1,
		gs:      &opend.GlobalState{QotLogined: true},
		usRight: QotRightLevel1,
	}
	gen, ctx := loop.bind(fw)
	loop.bootstrap(ctx, fw, gen)
	tok := loop.rights.Snapshot()
	if !tok.AllowsTrigger() {
		t.Fatalf("无 1003 时 GetUserInfo LV1 应合格: %+v", tok)
	}
}

func TestBootstrapLateGetUserInfoDiscardedAfter1003(t *testing.T) {
	loop, _, _ := testLoop(t)
	started := make(chan struct{})
	release := make(chan struct{})
	fw := &fakeWire{
		id:          1,
		gs:          &opend.GlobalState{QotLogined: true},
		usRight:     QotRightLevel2,
		userStarted: started,
		userRelease: release,
	}
	gen, ctx := loop.bind(fw)
	done := make(chan struct{})
	go func() {
		loop.bootstrap(ctx, fw, gen)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("GetUserInfo 未开始")
	}
	loop.handleNotify(fw, gen, encodeQotRight(QotRightBmp))
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bootstrap 未结束")
	}
	tok := loop.rights.Snapshot()
	if tok.UsQotRight != QotRightBmp || tok.AllowsTrigger() {
		t.Fatalf("1003 BMP 应赢过晚到 LV2: %+v", tok)
	}
}

type blockingNotifier struct {
	started chan struct{}
	release chan struct{}
	n       int
}

func (b *blockingNotifier) Send(ctx context.Context, _, _ string, _ int) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		b.n++
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestNotifyCallbackDoesNotBlock(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	n := &blockingNotifier{started: make(chan struct{}, 1), release: make(chan struct{})}
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, rules.NewEngine(), n, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	loop.Start(ctx)

	fw := &fakeWire{id: 1}
	gen, _ := loop.bind(fw)
	returned := make(chan struct{})
	go func() {
		loop.handleNotify(fw, gen, encodeQotRight(QotRightBmp))
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("1003 回调不得等待 ntfy")
	}
	select {
	case <-n.started:
	case <-time.After(2 * time.Second):
		t.Fatal("运维告警 worker 应异步发送")
	}
	close(n.release)
}

func TestNotifyDoesNotBlockBehindRightsReadLock(t *testing.T) {
	loop, _, _ := testLoop(t)
	fw := &fakeWire{id: 1}
	gen, _ := loop.bind(fw)
	qualify(t, loop, gen)
	loop.flushStaged()
	loop.rights.RLock()
	returned := make(chan struct{})
	go func() {
		loop.handleNotify(fw, gen, encodeQotRight(QotRightBmp))
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(300 * time.Millisecond):
		loop.rights.RUnlock()
		t.Fatal("1003 回调不得等待评估读锁/SQLite")
	}
	loop.handleQuote(fw, gen, encodeBasicHit(1))
	got := loop.Queue().TakeAll()
	loop.rights.RUnlock()
	if len(got) != 1 || got[0].UsQotRight != QotRightBmp {
		t.Fatalf("同连接后续 3005 应看到暂存的 BMP: %+v", got)
	}
}

func TestHeldUndesiredOwnLeavesActiveUnmonitored(t *testing.T) {
	loop, _, eng := testLoop(t)
	eng.Add(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: 1, Note: "x"})
	eng.Add(rules.Rule{Code: "US.MSFT", Direction: rules.Below, Price: 1, Note: "x"})
	fw := &fakeWire{
		id: 1,
		gs: &opend.GlobalState{QotLogined: true},
		snap: opend.SubSnapshot{
			RemainQuota: 1,
			OwnBasic:    []string{"US.FOO"}, // 一分钟窗内不可退的非期望订阅
		},
	}
	loop.bind(fw)
	loop.reconcile(context.Background())
	if got := loop.MonitorState("US.AAPL"); got != "monitored" {
		t.Fatalf("remain=1 应订上排序后的第一个规则, got %s", got)
	}
	if got := loop.MonitorState("US.MSFT"); got != "unmonitored" {
		t.Fatalf("被 remain 截断的活跃规则应为 unmonitored, got %s", got)
	}
}

func TestSubscribeFailureIsNotMonitored(t *testing.T) {
	loop, _, eng := testLoop(t)
	eng.Add(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: 1, Note: "x"})
	fw := &fakeWire{
		id:     1,
		gs:     &opend.GlobalState{QotLogined: true},
		snap:   opend.SubSnapshot{RemainQuota: 10},
		subErr: errors.New("subscribe failed"),
	}
	loop.bind(fw)
	loop.reconcile(context.Background())
	if got := loop.MonitorState("US.AAPL"); got != "unmonitored" {
		t.Fatalf("Sub 失败后活跃规则应为 unmonitored, got %s", got)
	}
}

func TestRemainZeroAndOtherConnOccupancy(t *testing.T) {
	loop, _, eng := testLoop(t)
	eng.Add(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: 1, Note: "x"})
	eng.Add(rules.Rule{Code: "US.MSFT", Direction: rules.Below, Price: 1, Note: "x"})
	fw := &fakeWire{
		id:   1,
		gs:   &opend.GlobalState{QotLogined: true},
		snap: opend.SubSnapshot{RemainQuota: 0}, // 额度被其它连接占满
	}
	loop.bind(fw)
	loop.reconcile(context.Background())
	if got := loop.MonitorState("US.AAPL"); got != "unmonitored" {
		t.Fatalf("额度 0 时活跃规则应为 unmonitored, got %s", got)
	}
	if err := loop.CheckAdd("US.NVDA"); err == nil {
		t.Fatal("remain=0 应拒绝新代码")
	}
}

func TestGetSubInfoFailureKeepsLastConfirmed(t *testing.T) {
	loop, _, eng := testLoop(t)
	eng.Add(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: 1, Note: "x"})
	fw := &fakeWire{
		id:   1,
		gs:   &opend.GlobalState{QotLogined: true},
		snap: opend.SubSnapshot{RemainQuota: 5, OwnBasic: []string{"US.AAPL"}},
	}
	loop.bind(fw)
	loop.reconcile(context.Background())
	if loop.MonitorState("US.AAPL") != "monitored" {
		t.Fatalf("首次 3003 成功应为 monitored, got %s", loop.MonitorState("US.AAPL"))
	}
	fw.subInfoErr = errors.New("3003 down")
	loop.reconcile(context.Background())
	if loop.MonitorState("US.AAPL") != "monitored" {
		t.Fatalf("3003 失败应保留上次确认集, got %s", loop.MonitorState("US.AAPL"))
	}
}

func TestCrashAfterCommitBeforeSendLeavesPendingThenDelivers(t *testing.T) {
	loop, st, _ := testLoop(t)
	p, _ := money.ParseDecimal("180")
	if err := st.InsertRule(rules.Rule{ID: "r1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初",
		Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTriggered("r1", 1, rules.StatusActive, rules.TriggerEvent{
		ID: "e1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	ev, _ := st.GetTriggerEvent("e1")
	if ev.Status != rules.EventPending {
		t.Fatalf("崩溃窗口应保持 PENDING: %+v", ev)
	}
	loop.outboxOnce(context.Background())
	ev, _ = st.GetTriggerEvent("e1")
	if ev.Status != rules.EventDelivered {
		t.Fatalf("重启后应 DELIVERED: %+v", ev)
	}
}

func TestResendAfterCrashBetween2xxAndDelivered(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p, _ := money.ParseDecimal("180")
	if err := st.InsertRule(rules.Rule{ID: "r1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初",
		Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTriggered("r1", 1, rules.StatusActive, rules.TriggerEvent{
		ID: "e1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Lease = 30 * time.Millisecond
	cfg.SendTimeout = 10 * time.Millisecond
	rec := &recordingNotifier{}
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, rules.NewEngine(), rec, cfg)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimDueEvent(time.Now(), cfg.Lease)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	time.Sleep(50 * time.Millisecond)
	loop.outboxOnce(context.Background())
	if rec.n != 1 {
		t.Fatalf("租约过期后应再发一次, n=%d", rec.n)
	}
	ev, _ := st.GetTriggerEvent("e1")
	if ev.Status != rules.EventDelivered {
		t.Fatalf("后继者应 DELIVERED: %+v", ev)
	}
}

func TestBootstrapRecaptureQualifiesWithLV3(t *testing.T) {
	loop, _, _ := testLoop(t)
	fw := &fakeWire{
		id:      1,
		gs:      &opend.GlobalState{QotLogined: true},
		usRight: QotRightLevel3,
	}
	gen, ctx := loop.bind(fw)
	loop.bootstrap(ctx, fw, gen)
	tok := loop.rights.Snapshot()
	if !tok.AllowsTrigger() || tok.UsQotRight != QotRightLevel3 {
		t.Fatalf("无 1003 时 GetUserInfo LV3 应合格: %+v", tok)
	}
}

func TestBootstrapLateLV3DiscardedAfterBMP(t *testing.T) {
	loop, _, _ := testLoop(t)
	started := make(chan struct{})
	release := make(chan struct{})
	fw := &fakeWire{
		id:          1,
		gs:          &opend.GlobalState{QotLogined: true},
		usRight:     QotRightLevel3,
		userStarted: started,
		userRelease: release,
	}
	gen, ctx := loop.bind(fw)
	done := make(chan struct{})
	go func() {
		loop.bootstrap(ctx, fw, gen)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("GetUserInfo 未开始")
	}
	loop.handleNotify(fw, gen, encodeQotRight(QotRightBmp))
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bootstrap 未结束")
	}
	tok := loop.rights.Snapshot()
	if tok.UsQotRight != QotRightBmp || tok.AllowsTrigger() {
		t.Fatalf("1003 BMP 应赢过晚到 LV3 引导: %+v", tok)
	}
}

func TestStaleLV3NotifyDoesNotMutateCurrentGen(t *testing.T) {
	loop, _, _ := testLoop(t)
	oldW, newW := &fakeWire{id: 1}, &fakeWire{id: 2}
	gen1, _ := loop.bind(oldW)
	qualifyWith(t, loop, gen1, QotRightLevel1)
	loop.Detach()
	gen2, _ := loop.bind(newW)
	qualifyWith(t, loop, gen2, QotRightBmp)
	loop.handleNotify(oldW, gen1, encodeQotRight(QotRightLevel3))
	tok := loop.rights.Snapshot()
	if tok.UsQotRight != QotRightBmp || tok.AllowsTrigger() {
		t.Fatalf("旧连接 LV3 不得改写当前世代 BMP: %+v", tok)
	}
}

func TestLV3DowngradeToBMPBeforeQuote(t *testing.T) {
	loop, st, eng := testLoop(t)
	seedActiveAAPL(t, st, eng)
	fw := &fakeWire{id: 1}
	gen, _ := loop.bind(fw)
	qualifyWith(t, loop, gen, QotRightLevel3)
	loop.handleNotify(fw, gen, encodeQotRight(QotRightBmp))
	loop.handleQuote(fw, gen, encodeBasicHit(1))
	got := loop.Queue().TakeAll()
	if len(got) != 1 || got[0].UsQotRight != QotRightBmp {
		t.Fatalf("同连接 3005 应看到暂存 BMP: %+v", got)
	}
	for _, ev := range got {
		loop.evalOne(ev)
	}
	all, err := st.ListTriggerEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("BMP 降级后不得 CAS, events=%d", len(all))
	}
}

func TestLV3QualifiedHitOnce(t *testing.T) {
	loop, st, eng := testLoop(t)
	seedActiveAAPL(t, st, eng)
	fw := &fakeWire{id: 1}
	gen, _ := loop.bind(fw)
	qualifyWith(t, loop, gen, QotRightLevel3)
	loop.handleQuote(fw, gen, encodeBasicHit(1))
	loop.consume()
	all, err := st.ListTriggerEvents()
	if err != nil || len(all) != 1 {
		t.Fatalf("LV3 应命中一次: n=%d err=%v", len(all), err)
	}
	loop.handleQuote(fw, gen, encodeBasicHit(1))
	loop.consume()
	all, err = st.ListTriggerEvents()
	if err != nil || len(all) != 1 {
		t.Fatalf("同一规则只能落一条事件: n=%d err=%v", len(all), err)
	}
}
