package store

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

const (
	sideExpire  = "expire"  // ExpireDue → ApplyRuleTransition
	sideTrigger = "trigger" // EvaluateAndCommitQualified 到价 → CommitTriggered
)

// barrierStore 让两条路径都停在 CAS 入口，两者到齐后才放行，保证两份提案
// 基于同一版本竞争真实 SQLite CAS。first 非空时由该方先提交、另一方等它返回
// 后再提交；为空时同时放行。任何一方等待超时都记为失败，绝不静默放行。
type barrierStore struct {
	*Store
	first     string
	arrived   atomic.Int32
	timedOut  atomic.Bool
	gate      chan struct{}
	firstDone chan struct{}
}

func newBarrier(s *Store, first string) *barrierStore {
	return &barrierStore{Store: s, first: first, gate: make(chan struct{}), firstDone: make(chan struct{})}
}

func (b *barrierStore) await(ch <-chan struct{}) {
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		b.timedOut.Store(true)
	}
}

func (b *barrierStore) enter(side string) {
	if b.arrived.Add(1) == 2 {
		close(b.gate)
	}
	b.await(b.gate)
	if b.first != "" && side != b.first {
		b.await(b.firstDone)
	}
}

func (b *barrierStore) leave(side string) {
	if side == b.first {
		close(b.firstDone)
	}
}

func (b *barrierStore) ApplyRuleTransition(id string, fromVersion int, fromStatus, toStatus string) (int, error) {
	b.enter(sideExpire)
	defer b.leave(sideExpire)
	return b.Store.ApplyRuleTransition(id, fromVersion, fromStatus, toStatus)
}

func (b *barrierStore) CommitTriggered(id string, fromVersion int, fromStatus string, ev rules.TriggerEvent) (int, error) {
	b.enter(sideTrigger)
	defer b.leave(sideTrigger)
	return b.Store.CommitTriggered(id, fromVersion, fromStatus, ev)
}

// raceRound 让一条新规则同时收到到价提案与过期提案，验证恰好一个提交成功，
// 且 DB、内存与 trigger_events 三者一致，返回最终状态。
func raceRound(t *testing.T, s *Store, eng *rules.Engine, i int, first string) string {
	t.Helper()
	price, _ := money.ParseDecimal("180")
	code := fmt.Sprintf("US.R%d", i)
	until := time.Now().Add(time.Hour)
	r := eng.Prepare(rules.Rule{Code: code, Direction: rules.Below, Price: price, Note: "n", ValidUntil: &until})
	if err := s.InsertRule(r); err != nil {
		t.Fatal(err)
	}
	eng.Publish(r)

	b := newBarrier(s, first)
	var wg sync.WaitGroup
	var hits []rules.Trigger
	var expired int
	var trigErr, expErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		hits, trigErr = eng.EvaluateAndCommitQualified(b, func() bool { return true }, code, price)
	}()
	go func() {
		defer wg.Done()
		expired, expErr = eng.ExpireDue(b, until.Add(time.Second))
	}()
	wg.Wait()

	if b.timedOut.Load() || b.arrived.Load() != 2 {
		t.Fatalf("#%d 两条路径都必须到达 CAS 屏障: arrived=%d timedOut=%v", i, b.arrived.Load(), b.timedOut.Load())
	}
	if trigErr != nil || expErr != nil {
		t.Fatalf("#%d 不应有普通错误: trig=%v exp=%v", i, trigErr, expErr)
	}
	if len(hits)+expired != 1 {
		t.Fatalf("#%d 应恰好一个提交成功: hits=%d expired=%d", i, len(hits), expired)
	}

	dbRules, err := s.ListRules()
	if err != nil {
		t.Fatal(err)
	}
	var db, mem rules.Rule
	for _, x := range dbRules {
		if x.ID == r.ID {
			db = x
		}
	}
	for _, x := range eng.List() {
		if x.ID == r.ID {
			mem = x
		}
	}
	if db.Status != mem.Status || db.Version != mem.Version || db.Version != 2 {
		t.Fatalf("#%d DB 与内存分叉: db=%s v%d mem=%s v%d", i, db.Status, db.Version, mem.Status, mem.Version)
	}
	events, err := s.ListTriggerEvents()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.RuleID == r.ID {
			n++
		}
	}
	switch db.Status {
	case rules.StatusTriggered:
		if n != 1 || len(hits) != 1 {
			t.Fatalf("#%d triggered 应恰好一行事件且一次命中: events=%d hits=%d", i, n, len(hits))
		}
	case rules.StatusExpired:
		if n != 0 || expired != 1 {
			t.Fatalf("#%d expired 不得有事件行且应计 1 次过期: events=%d expired=%d", i, n, expired)
		}
	default:
		t.Fatalf("#%d 意外状态 %s", i, db.Status)
	}
	return db.Status
}

// 验收（BRIEF-20261020 §8）：固定提交顺序，两种获胜结果都必须可达且一致。
func TestExpireDueRaceOrderedOutcomes(t *testing.T) {
	for _, tc := range []struct{ first, want string }{
		{sideExpire, rules.StatusExpired},
		{sideTrigger, rules.StatusTriggered},
	} {
		t.Run(tc.first+"-first", func(t *testing.T) {
			s, _ := openTemp(t)
			if got := raceRound(t, s, rules.NewEngine(), 0, tc.first); got != tc.want {
				t.Fatalf("%s 先提交应得到 %s, got %s", tc.first, tc.want, got)
			}
		})
	}
}

// 不固定顺序的并发提交：每一轮都必须真正双方到达并保持一致。
func TestExpireDueRacesQualifiedTrigger(t *testing.T) {
	s, _ := openTemp(t)
	eng := rules.NewEngine()
	outcomes := map[string]int{}
	for i := 0; i < 40; i++ {
		outcomes[raceRound(t, s, eng, i, "")]++
	}
	t.Logf("竞争结果分布: %v", outcomes)
}
