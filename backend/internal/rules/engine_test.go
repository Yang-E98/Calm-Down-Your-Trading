package rules

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
)

func price(s string) money.Micros {
	p, err := money.ParseDecimal(s)
	if err != nil {
		panic(err)
	}
	return p
}

// fakeCommitter 是测试用持久层：可注入落库故障，记录提交次数。
type fakeCommitter struct {
	mu      sync.Mutex
	err     error
	commits map[string]int
}

func (f *fakeCommitter) ApplyRuleTransition(id string, fromVersion int, fromStatus, toStatus string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, f.err
	}
	if f.commits == nil {
		f.commits = map[string]int{}
	}
	f.commits[id]++
	return fromVersion + 1, nil
}

// 定点触发判断：精确到 1e-6 的边界，无浮点误差；权威顺序为先落库后改内存。
func TestEvaluateFixedPointBoundary(t *testing.T) {
	e := NewEngine()
	e.Add(Rule{Code: "US.AAPL", Direction: Below, Price: price("180.25"), Note: "止损"})
	st := &fakeTriggered{}

	// 高于触发价 1 微单位：不触发
	if hits, err := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("180.250001")); err != nil || len(hits) != 0 {
		t.Fatalf("180.250001 不应触发 below 180.25，hits=%v err=%v", hits, err)
	}
	// 恰好等于：触发，提交版本与内存版本一致
	hits, err := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("180.25"))
	if err != nil || len(hits) != 1 {
		t.Fatalf("恰好到价应触发，hits=%d err=%v", len(hits), err)
	}
	if hits[0].Rule.Status != StatusTriggered || !hits[0].Rule.Triggered {
		t.Error("触发后状态应为 triggered")
	}
	if hits[0].Rule.Version != 2 {
		t.Errorf("触发的规则应携带提交后的版本 2，got %d", hits[0].Rule.Version)
	}
	if got := e.List()[0]; got.Status != StatusTriggered || got.Version != 2 {
		t.Errorf("内存状态/版本应与提交一致: %+v", got)
	}
	// 已触发不再重复
	if hits, _ := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("100")); len(hits) != 0 {
		t.Error("已触发规则不应重复命中")
	}
}

// Evaluate 只提案不改内存；过期转移经 ExpireDue 同样先落库后应用。
func TestEvaluateExpiryProposeThenCommit(t *testing.T) {
	e := NewEngine()
	past := time.Now().Add(-time.Hour)
	r := e.Prepare(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), ValidUntil: &past})
	e.Publish(r)

	props := e.Evaluate("US.AAPL", price("100"))
	if len(props) != 1 || props[0].To != StatusExpired {
		t.Fatalf("过期规则应产生 expired 提案，got %+v", props)
	}
	if e.List()[0].Status != StatusActive {
		t.Fatal("提案阶段不得修改内存状态")
	}

	st := &fakeCommitter{}
	n, err := e.ExpireDue(st, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("过期应提交 1 条: n=%d err=%v", n, err)
	}
	got := e.List()[0]
	if got.Status != StatusExpired || got.Version != 2 {
		t.Errorf("提交后内存应为 expired 且版本同步，got %+v", got)
	}
	if st.commits[r.ID] != 1 {
		t.Errorf("过期转移应被持久化，commits=%v", st.commits)
	}
}

// 落库失败时内存不变（权威不分叉），故障恢复后下一轮评估自然重试。
func TestCommitFailureLeavesMemoryUnchanged(t *testing.T) {
	e := NewEngine()
	e.Add(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), Note: "止损"})
	st := &fakeTriggered{err: errors.New("db down")}

	hits, err := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("100"))
	if err == nil || len(hits) != 0 {
		t.Fatalf("落库失败应报错且无触发: hits=%v err=%v", hits, err)
	}
	if got := e.List()[0]; got.Status != StatusActive || got.Version != 1 {
		t.Fatalf("落库失败不得改内存，got %+v", got)
	}
	// 故障恢复后重试成功
	st.err = nil
	hits, err = e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("100"))
	if err != nil || len(hits) != 1 {
		t.Fatalf("恢复后应重试触发成功: hits=%d err=%v", len(hits), err)
	}
	if got := e.List()[0]; got.Status != StatusTriggered || got.Version != 2 {
		t.Errorf("重试提交后内存应同步，got %+v", got)
	}
}

// CAS 未命中（他方已抢先提交）：提案静默作废，不报错、不通知、不改内存。
func TestStaleTransitionSilentlyDropped(t *testing.T) {
	e := NewEngine()
	e.Add(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), Note: "n"})
	st := &fakeTriggered{err: fmt.Errorf("store: wrap: %w", ErrStaleTransition)}

	hits, err := e.EvaluateAndCommitQualified(st, func() bool { return true }, "US.AAPL", price("100"))
	if err != nil {
		t.Fatalf("stale 提案应静默作废而非报错: %v", err)
	}
	if len(hits) != 0 {
		t.Error("stale 提案不得产生触发通知")
	}
	if got := e.List()[0]; got.Status != StatusActive || got.Version != 1 {
		t.Errorf("stale 提案不得改内存，got %+v", got)
	}
}

// ApplyCommitted 拒绝乱序回放旧版本。
func TestApplyCommittedRejectsStaleVersion(t *testing.T) {
	e := NewEngine()
	r := e.Add(Rule{Code: "US.AAPL", Direction: Below, Price: price("180"), Note: "n"})
	e.ApplyCommitted(r.ID, StatusTriggered, 3)
	e.ApplyCommitted(r.ID, StatusActive, 2) // 乱序旧提交，必须被忽略
	got := e.List()[0]
	if got.Status != StatusTriggered || got.Version != 3 {
		t.Errorf("旧版本提交不得覆盖新状态，got %+v", got)
	}
}

// Hydrate 必须恢复 ID 序号，重启后新增不与历史规则撞 ID。
func TestHydrateRestoresSequence(t *testing.T) {
	e := NewEngine()
	e.Hydrate([]Rule{
		{ID: "r7", Code: "US.AAPL", Direction: Below, Price: price("1"), Status: StatusActive},
		{ID: "r3", Code: "US.NVDA", Direction: Above, Price: price("2"), Status: StatusTriggered},
	})
	r := e.Prepare(Rule{Code: "US.TSLA", Direction: Above, Price: price("3")})
	if r.ID != "r8" {
		t.Fatalf("Hydrate 后新 ID 应从最大序号继续（r8），got %s", r.ID)
	}
	if got := len(e.List()); got != 2 {
		t.Fatalf("Hydrate 应加载 2 条，got %d", got)
	}
}

// 并发安全：并行 Add/EvaluateAndCommitQualified/List 在 -race 下无竞态，ID 无重复。
func TestConcurrentAddEvaluate(t *testing.T) {
	e := NewEngine()
	st := &fakeTriggered{}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			e.Add(Rule{Code: fmt.Sprintf("US.S%d", i%5), Direction: Below, Price: price("10"), Note: "n"})
		}(i)
		go func(i int) {
			defer wg.Done()
			_, _ = e.EvaluateAndCommitQualified(st, func() bool { return true }, fmt.Sprintf("US.S%d", i%5), price("5"))
			e.List()
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, r := range e.List() {
		if seen[r.ID] {
			t.Fatalf("重复 ID: %s", r.ID)
		}
		seen[r.ID] = true
	}
	if len(seen) != 50 {
		t.Fatalf("应有 50 条规则，got %d", len(seen))
	}
}
