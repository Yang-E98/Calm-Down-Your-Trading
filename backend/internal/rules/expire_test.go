package rules

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// casCommitter 按 (id, version, status) 做真正的比较交换，可按 id 注入一次性故障。
type casCommitter struct {
	mu    sync.Mutex
	state map[string]struct {
		status  string
		version int
	}
	failIDs map[string]error
	commits int
}

func newCAS(rs ...Rule) *casCommitter {
	c := &casCommitter{state: map[string]struct {
		status  string
		version int
	}{}, failIDs: map[string]error{}}
	for _, r := range rs {
		c.state[r.ID] = struct {
			status  string
			version int
		}{r.Status, r.Version}
	}
	return c
}

func (c *casCommitter) ApplyRuleTransition(id string, fromVersion int, fromStatus, toStatus string) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err, ok := c.failIDs[id]; ok {
		return 0, err
	}
	cur, ok := c.state[id]
	if !ok || cur.version != fromVersion || cur.status != fromStatus {
		return 0, fmt.Errorf("cas: %w", ErrStaleTransition)
	}
	c.state[id] = struct {
		status  string
		version int
	}{toStatus, fromVersion + 1}
	c.commits++
	return fromVersion + 1, nil
}

func ruleByID(e *Engine, id string) Rule {
	for _, r := range e.List() {
		if r.ID == id {
			return r
		}
	}
	return Rule{}
}

func TestExpireDueBoundaries(t *testing.T) {
	now := time.Date(2026, 10, 20, 15, 0, 0, 0, time.UTC)
	before, after := now.Add(-time.Second), now.Add(time.Second)
	e := NewEngine()
	due := e.Add(Rule{Code: "US.A", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &before})
	noLimit := e.Add(Rule{Code: "US.B", Direction: Below, Price: price("1"), Note: "n"})
	future := e.Add(Rule{Code: "US.C", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &after})
	exact := e.Add(Rule{Code: "US.D", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &now})
	done := e.Add(Rule{Code: "US.E", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &before})
	e.ApplyCommitted(done.ID, StatusTriggered, 2)

	st := newCAS(e.List()...)
	n, err := e.ExpireDue(st, now)
	if err != nil || n != 1 {
		t.Fatalf("应恰好过期 1 条: n=%d err=%v", n, err)
	}
	if got := ruleByID(e, due.ID); got.Status != StatusExpired || got.Version != 2 {
		t.Errorf("已过期规则应为 expired v2: %+v", got)
	}
	for _, id := range []string{noLimit.ID, future.ID, exact.ID} {
		if got := ruleByID(e, id); got.Status != StatusActive || got.Version != 1 {
			t.Errorf("%s 不应过期（无期限/未到期/恰等于期限）: %+v", id, got)
		}
	}
	if got := ruleByID(e, done.ID); got.Status != StatusTriggered {
		t.Errorf("非 active 规则不应被扫: %+v", got)
	}
	if n, _ := e.ExpireDue(st, now); n != 0 {
		t.Errorf("重复扫描不应再提交: n=%d", n)
	}
}

func TestExpireDueFailureThenRecovery(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	e := NewEngine()
	ok := e.Add(Rule{Code: "US.A", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &past})
	bad := e.Add(Rule{Code: "US.B", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &past})
	st := newCAS(e.List()...)
	st.failIDs[bad.ID] = errors.New("db down")

	n, err := e.ExpireDue(st, now)
	if err == nil || n != 1 {
		t.Fatalf("部分失败应返回错误且成功 1 条: n=%d err=%v", n, err)
	}
	if got := ruleByID(e, ok.ID); got.Status != StatusExpired {
		t.Errorf("成功的规则应照常应用: %+v", got)
	}
	if got := ruleByID(e, bad.ID); got.Status != StatusActive || got.Version != 1 {
		t.Fatalf("失败的规则内存不得前进: %+v", got)
	}

	delete(st.failIDs, bad.ID)
	n, err = e.ExpireDue(st, now)
	if err != nil || n != 1 {
		t.Fatalf("恢复后下一轮应重试成功: n=%d err=%v", n, err)
	}
	if got := ruleByID(e, bad.ID); got.Status != StatusExpired || got.Version != 2 {
		t.Errorf("重试后应为 expired v2: %+v", got)
	}
}

func TestExpireDueStaleIsSilent(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	e := NewEngine()
	r := e.Add(Rule{Code: "US.A", Direction: Below, Price: price("1"), Note: "n", ValidUntil: &past})
	st := newCAS(Rule{ID: r.ID, Status: StatusTriggered, Version: 2})

	n, err := e.ExpireDue(st, now)
	if err != nil || n != 0 {
		t.Fatalf("stale CAS 应静默跳过: n=%d err=%v", n, err)
	}
	if got := ruleByID(e, r.ID); got.Status != StatusActive || got.Version != 1 {
		t.Errorf("stale 不得改内存: %+v", got)
	}
}
