package rules

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 资格令牌在 check 与 CAS 之间变假 → 零 triggered、零出站。
func TestEvaluateAndCommitQualifiedAbortsWhenTokenStale(t *testing.T) {
	e := NewEngine()
	e.Add(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), Note: "止损"})
	st := &fakeTriggered{}
	var calls atomic.Int32
	still := func() bool {
		n := calls.Add(1)
		return n == 1 // 入口通过，Commit 前第二次核验失败
	}
	hits, err := e.EvaluateAndCommitQualified(st, still, "US.AAPL", price("100"))
	if err != nil || len(hits) != 0 {
		t.Fatalf("资格失效应零命中: hits=%v err=%v", hits, err)
	}
	if st.commits != 0 || st.triggered != 0 {
		t.Fatalf("不得 CAS/出站: commits=%d triggered=%d", st.commits, st.triggered)
	}
	if got := e.List()[0]; got.Status != StatusActive {
		t.Fatalf("内存应保持 active, got %+v", got)
	}
}

func TestEvaluateAndCommitQualifiedInsertsOutbox(t *testing.T) {
	e := NewEngine()
	r := e.Add(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), Note: "当初理由"})
	st := &fakeTriggered{}
	hits, err := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("180"))
	if err != nil || len(hits) != 1 {
		t.Fatalf("应命中一次: hits=%d err=%v", len(hits), err)
	}
	if hits[0].EventID == "" || hits[0].Rule.Note != "当初理由" {
		t.Fatalf("应带回事件 id 与原文 note: %+v", hits[0])
	}
	if st.triggered != 1 || st.commits != 0 {
		t.Fatalf("命中应走 CommitTriggered 而不是裸 CAS: triggered=%d commits=%d", st.triggered, st.commits)
	}
	if got := e.List()[0]; got.Status != StatusTriggered || got.Version != 2 {
		t.Fatalf("内存应同步 triggered v2: %+v", got)
	}
	_ = r
}

func TestEvaluateAndCommitQualifiedExpirySkipsOutbox(t *testing.T) {
	e := NewEngine()
	past := time.Now().Add(-time.Hour)
	r := e.Prepare(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), ValidUntil: &past})
	e.Publish(r)
	st := &fakeTriggered{}
	hits, err := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("100"))
	if err != nil || len(hits) != 0 {
		t.Fatalf("过期不得出站: hits=%v err=%v", hits, err)
	}
	if st.triggered != 0 || st.commits != 1 {
		t.Fatalf("过期应只走 ApplyRuleTransition: triggered=%d commits=%d", st.triggered, st.commits)
	}
}

type fakeTriggered struct {
	mu        sync.Mutex
	err       error
	commits   int
	triggered int
}

func (f *fakeTriggered) ApplyRuleTransition(id string, fromVersion int, fromStatus, toStatus string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, f.err
	}
	f.commits++
	return fromVersion + 1, nil
}

func (f *fakeTriggered) CommitTriggered(id string, fromVersion int, fromStatus string, ev TriggerEvent) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, f.err
	}
	f.triggered++
	return fromVersion + 1, nil
}
