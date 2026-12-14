package trigger

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func ts(t time.Time) *time.Time { return &t }

func baseEvent(recv, asOf time.Time) QuoteEvent {
	p, _ := money.ParseDecimal("180")
	return QuoteEvent{
		Quote: provider.Quote{
			Code: "US.AAPL", CurPrice: p,
			QuoteAsOf: ts(asOf), QuoteTimeSource: provider.QuoteTimeSourceBroker,
		},
		ReceivedAt: recv, ConnGeneration: 1, UsQotRight: QotRightLevel1, UsKnown: true,
	}
}

func liveTok() QualifyToken {
	return QualifyToken{Generation: 1, RightsRevision: 1, UsQotRight: QotRightLevel1, UsKnown: true, QotLogined: true, Evaluate: true}
}

func TestClassifyBoundaries(t *testing.T) {
	recv := time.Date(2026, 9, 4, 6, 0, 0, 0, time.UTC)
	staleAfter := 120 * time.Second
	skew := 30 * time.Second
	tok := liveTok()

	if q := Classify(baseEvent(recv, recv.Add(-120*time.Second)), 1, tok, staleAfter, skew); q != QualityQualified {
		t.Fatalf("恰好 stale_after 应放行, got %s", q)
	}
	if q := Classify(baseEvent(recv, recv.Add(-121*time.Second)), 1, tok, staleAfter, skew); q != QualityStale {
		t.Fatalf("超过 stale_after 应为 STALE, got %s", q)
	}
	if q := Classify(baseEvent(recv, recv.Add(30*time.Second)), 1, tok, staleAfter, skew); q != QualityQualified {
		t.Fatalf("恰好 max_future_skew 应放行, got %s", q)
	}
	if q := Classify(baseEvent(recv, recv.Add(31*time.Second)), 1, tok, staleAfter, skew); q != QualityFuture {
		t.Fatalf("超过 skew 应为 FUTURE, got %s", q)
	}
	if q := Classify(baseEvent(recv, recv.Add(-5*time.Second)), 1, tok, staleAfter, skew); q != QualityQualified {
		t.Fatalf("小负年龄（时钟回拨在 skew 内）应放行, got %s", q)
	}
	ev := baseEvent(recv, recv)
	ev.Quote.QuoteAsOf = nil
	ev.Quote.QuoteTimeSource = provider.QuoteTimeSourceUnknown
	if q := Classify(ev, 1, tok, staleAfter, skew); q != QualityUnknownTime {
		t.Fatalf("未知时间: %s", q)
	}
	ev = baseEvent(recv, recv)
	ev.Suspended = true
	if q := Classify(ev, 1, tok, staleAfter, skew); q != QualityReject {
		t.Fatalf("停牌: %s", q)
	}
	ev = baseEvent(recv, recv)
	ev.ConnGeneration = 9
	if q := Classify(ev, 1, tok, staleAfter, skew); q != QualityWrongGeneration {
		t.Fatalf("旧世代: %s", q)
	}
	tokBMP := tok
	tokBMP.UsQotRight = QotRightBmp
	if q := Classify(baseEvent(recv, recv), 1, tokBMP, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("BMP: %s", q)
	}
	tokUnknown := tok
	tokUnknown.UsKnown = false
	if q := Classify(baseEvent(recv, recv), 1, tokUnknown, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("未观测: %s", q)
	}
	tokNew := tok
	tokNew.UsQotRight = 99
	if q := Classify(baseEvent(recv, recv), 1, tokNew, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("未知枚举: %s", q)
	}
	tokOff := tok
	tokOff.QotLogined = false
	if q := Classify(baseEvent(recv, recv), 1, tokOff, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("未登录: %s", q)
	}
}

func TestQueueMergeAndDrop(t *testing.T) {
	q := NewQueue(1)
	p, _ := money.ParseDecimal("1")
	a := QuoteEvent{Quote: provider.Quote{Code: "US.A", CurPrice: p}, ConnGeneration: 1}
	b := QuoteEvent{Quote: provider.Quote{Code: "US.B", CurPrice: p}, ConnGeneration: 1}
	p2, _ := money.ParseDecimal("2")
	a2 := QuoteEvent{Quote: provider.Quote{Code: "US.A", CurPrice: p2}, ConnGeneration: 1}
	if !q.Enqueue(a) {
		t.Fatal("first should fit")
	}
	if q.Enqueue(b) {
		t.Fatal("new code when full must drop")
	}
	if q.Dropped() != 1 {
		t.Fatalf("dropped=%d", q.Dropped())
	}
	if !q.Enqueue(a2) {
		t.Fatal("same code must overwrite even when full")
	}
	got := q.TakeAll()
	if len(got) != 1 || got[0].Quote.CurPrice != p2 {
		t.Fatalf("merge latest: %+v", got)
	}
	q.Enqueue(QuoteEvent{Quote: provider.Quote{Code: "US.A"}, ConnGeneration: 1})
	q.DropNotGeneration(2)
	if len(q.TakeAll()) != 0 {
		t.Fatal("old generation must be dropped")
	}
}

func TestRightsBarrier(t *testing.T) {
	r := NewRights(true)
	r.BeginGeneration()
	gen, rev := r.SnapshotForBootstrap()
	r.ApplyQotRight(QotRightBmp)
	if r.ApplyBootstrap(gen, rev, QotRightLevel2) {
		t.Fatal("1003 先到后，晚到 GetUserInfo 必须丢弃")
	}
	tok := r.Snapshot()
	if tok.UsQotRight != QotRightBmp || tok.AllowsTrigger() {
		t.Fatalf("应保持 BMP fail-closed: %+v", tok)
	}

	r.RLock()
	done := make(chan struct{})
	go func() {
		r.BeginGeneration()
		close(done)
	}()
	select {
	case <-done:
		r.RUnlock()
		t.Fatal("写锁不得插入读锁中的评估")
	case <-time.After(80 * time.Millisecond):
	}
	r.RUnlock()
	<-done
}

func TestRightsBootstrapAfterLoginBump(t *testing.T) {
	r := NewRights(true)
	r.BeginGeneration()
	gen0, rev0 := r.SnapshotForBootstrap()
	if !r.SetQotLoginedFor(1, true) {
		t.Fatal("同世代 SetQotLogined 应成功")
	}
	if r.ApplyBootstrap(gen0, rev0, QotRightLevel1) {
		t.Fatal("未重拍 revision 时，登录 bump 必须让引导失败")
	}
	gen, rev := r.SnapshotForBootstrap()
	if !r.ApplyBootstrap(gen, rev, QotRightLevel1) {
		t.Fatal("GetGlobalState 之后重拍 revision，引导应写入")
	}
	tok := r.Snapshot()
	if !tok.AllowsTrigger() {
		t.Fatalf("qotLogined + LV1 应 QUALIFIED: %+v", tok)
	}
}

func TestFillDesiredRulesFirst(t *testing.T) {
	want, overflow := FillDesired([]string{"US.B", "US.A"}, []string{"US.Z", "US.A"}, 2)
	if len(want) != 2 || want[0] != "US.A" || want[1] != "US.B" {
		t.Fatalf("规则优先: %v", want)
	}
	if len(overflow) != 1 || overflow[0] != "US.Z" {
		t.Fatalf("持仓溢出: %v", overflow)
	}
	if WouldExceedRuleCap([]string{"US.A"}, "US.A", 1) {
		t.Fatal("同代码不应超帽")
	}
	if !WouldExceedRuleCap([]string{"US.A"}, "US.B", 1) {
		t.Fatal("新独有代码应超帽")
	}
}

func TestRetryDelayCapped(t *testing.T) {
	if d := RetryDelay(1, 0); d != 2*time.Second {
		t.Fatalf("attempt1=%s", d)
	}
	if d := RetryDelay(8, 0); d != 256*time.Second {
		t.Fatalf("attempt8=%s", d)
	}
	if d := RetryDelay(20, 0); d != 256*time.Second && d != 5*time.Minute {
		// 2^8=256s < 5m
		if d > 5*time.Minute {
			t.Fatalf("must cap at 5m, got %s", d)
		}
	}
}

func TestClassifySendErr(t *testing.T) {
	retry, _ := classifySendErr(notify.StatusError{Status: 429})
	if !retry {
		t.Fatal("429 retryable")
	}
	retry, reason := classifySendErr(notify.StatusError{Status: 403})
	if retry || reason == "" {
		t.Fatal("403 blocked")
	}
	retry, _ = classifySendErr(notify.StatusError{Status: 500})
	if !retry {
		t.Fatal("500 retryable")
	}
}

func TestOutboxNoopBlocksNotDelivered(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p, _ := money.ParseDecimal("180")
	r := rules.Rule{ID: "r1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初",
		Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: time.Now()}
	if err := st.InsertRule(r); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTriggered("r1", 1, rules.StatusActive, rules.TriggerEvent{
		ID: "e1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "当初", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	eng := rules.NewEngine()
	cfg := DefaultConfig()
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, eng, notify.Noop{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	loop.outboxOnce(context.Background())
	ev, err := st.GetTriggerEvent("e1")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Status != rules.EventBlocked || ev.BlockReason != rules.BlockReasonConfig {
		t.Fatalf("Noop 必须 BLOCKED/config，got %+v", ev)
	}
}

func TestCheckAddCapacity(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := rules.NewEngine()
	eng.Add(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: 1, Note: "x"})
	cfg := DefaultConfig()
	cfg.MaxBasicSubs = 1
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, eng, notify.Noop{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	loop.capMu.Lock()
	loop.lastMaxHold = 1
	loop.lastRemain = 0
	loop.capMu.Unlock()
	if err := loop.CheckAdd("US.AAPL"); err != nil {
		t.Fatalf("同代码应允许: %v", err)
	}
	if err := loop.CheckAdd("US.MSFT"); err == nil {
		t.Fatal("超帽新代码应 409")
	} else if _, ok := err.(*CapacityError); !ok {
		t.Fatalf("应为 CapacityError, got %T %v", err, err)
	}

	loop.capMu.Lock()
	loop.seenSubInfo = true
	loop.lastMaxHold = 80
	loop.lastRemain = 0
	loop.monitored = map[string]struct{}{"US.AAPL": {}}
	loop.capMu.Unlock()
	if err := loop.CheckAdd("US.AAPL"); err != nil {
		t.Fatalf("已确认订阅的代码应允许: %v", err)
	}
	if err := loop.CheckAdd("US.NVDA"); err == nil {
		t.Fatal("remain=0 时新独有代码应 409")
	}
}

func TestAdmitAddSerializesLastSlot(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := rules.NewEngine()
	cfg := DefaultConfig()
	cfg.MaxBasicSubs = 2
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, eng, notify.Noop{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	eng.Add(rules.Rule{Code: "US.AAPL", Direction: rules.Below, Price: 1, Note: "a"})
	var n int
	if err := loop.AdmitAdd("US.MSFT", func() error {
		eng.Add(rules.Rule{Code: "US.MSFT", Direction: rules.Below, Price: 1, Note: "b"})
		n++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := loop.AdmitAdd("US.NVDA", func() error {
		t.Fatal("最后一个名额已被占用，不应 commit")
		return nil
	}); err == nil {
		t.Fatal("应 409")
	} else if _, ok := err.(*CapacityError); !ok {
		t.Fatalf("got %T %v", err, err)
	}
	if n != 1 {
		t.Fatalf("n=%d", n)
	}
}

func TestEvaluateFalseStillDrainsOutbox(t *testing.T) {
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
	rec := &recordingNotifier{}
	loop, err := NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, rules.NewEngine(), rec, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	loop.SetEvaluate(false)
	loop.outboxOnce(context.Background())
	if rec.n != 1 {
		t.Fatalf("evaluate=false 时出站仍应发送, n=%d", rec.n)
	}
	ev, _ := st.GetTriggerEvent("e1")
	if ev.Status != rules.EventDelivered {
		t.Fatalf("应 DELIVERED: %+v", ev)
	}
}

type recordingNotifier struct{ n int }

func (r *recordingNotifier) Send(context.Context, string, string, int) error {
	r.n++
	return nil
}

func TestAllowsUSRealtimeExactTable(t *testing.T) {
	allow := []int32{QotRightLevel1, QotRightLevel2, QotRightLevel3}
	deny := []int32{QotRightUnknow, QotRightBmp, QotRightSF, QotRightNo, -1, 7, 99}
	for _, raw := range allow {
		if !AllowsUSRealtime(raw, true) {
			t.Fatalf("known raw=%d 应接纳", raw)
		}
		if AllowsUSRealtime(raw, false) {
			t.Fatalf("unknown raw=%d 应拒绝", raw)
		}
	}
	for _, raw := range deny {
		if AllowsUSRealtime(raw, true) {
			t.Fatalf("known raw=%d 应拒绝（禁止范围比较）", raw)
		}
		if AllowsUSRealtime(raw, false) {
			t.Fatalf("unknown raw=%d 应拒绝", raw)
		}
	}
}

func lv3Tok() QualifyToken {
	tok := liveTok()
	tok.UsQotRight = QotRightLevel3
	return tok
}

func lv3Event(recv, asOf time.Time) QuoteEvent {
	ev := baseEvent(recv, asOf)
	ev.UsQotRight = QotRightLevel3
	return ev
}

func TestClassifyLV3QualityGates(t *testing.T) {
	recv := time.Date(2026, 9, 8, 13, 30, 0, 0, time.UTC)
	staleAfter := 120 * time.Second
	skew := 30 * time.Second
	tok := lv3Tok()

	if q := Classify(lv3Event(recv, recv.Add(-5*time.Second)), 1, tok, staleAfter, skew); q != QualityQualified {
		t.Fatalf("LV3 新鲜行情应 QUALIFIED, got %s", q)
	}
	if q := Classify(lv3Event(recv, recv.Add(-121*time.Second)), 1, tok, staleAfter, skew); q != QualityStale {
		t.Fatalf("LV3 STALE: %s", q)
	}
	if q := Classify(lv3Event(recv, recv.Add(31*time.Second)), 1, tok, staleAfter, skew); q != QualityFuture {
		t.Fatalf("LV3 FUTURE: %s", q)
	}
	ev := lv3Event(recv, recv)
	ev.Quote.QuoteAsOf = nil
	ev.Quote.QuoteTimeSource = provider.QuoteTimeSourceUnknown
	if q := Classify(ev, 1, tok, staleAfter, skew); q != QualityUnknownTime {
		t.Fatalf("LV3 UNKNOWN_TIME: %s", q)
	}
	ev = lv3Event(recv, recv)
	ev.Suspended = true
	if q := Classify(ev, 1, tok, staleAfter, skew); q != QualityReject {
		t.Fatalf("LV3 停牌: %s", q)
	}
	ev = lv3Event(recv, recv)
	ev.ConnGeneration = 9
	if q := Classify(ev, 1, tok, staleAfter, skew); q != QualityWrongGeneration {
		t.Fatalf("LV3 旧世代: %s", q)
	}
	tokOff := tok
	tokOff.QotLogined = false
	if q := Classify(lv3Event(recv, recv), 1, tokOff, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("LV3 登录丢失: %s", q)
	}
	tokEval := tok
	tokEval.Evaluate = false
	if q := Classify(lv3Event(recv, recv), 1, tokEval, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("LV3 evaluate=false: %s", q)
	}
	tokBMP := tok
	tokBMP.UsQotRight = QotRightBmp
	if q := Classify(lv3Event(recv, recv), 1, tokBMP, staleAfter, skew); q != QualityDegraded {
		t.Fatalf("LV3 事件但 token 已降为 BMP: %s", q)
	}
}
