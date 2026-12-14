package store

import (
	"errors"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

func mkEvent(id, ruleID string, ver int) rules.TriggerEvent {
	p, _ := money.ParseDecimal("180.25")
	return rules.TriggerEvent{
		ID: id, RuleID: ruleID, RuleVersion: ver, Code: "US.AAPL",
		Direction: rules.Below, Price: p, Note: "当初理由",
		CreatedAt: time.Now().UTC(), Status: rules.EventPending,
	}
}

func TestCommitTriggeredAtomicOutbox(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180.25")); err != nil {
		t.Fatal(err)
	}
	v, err := s.CommitTriggered("r1", 1, rules.StatusActive, mkEvent("e1", "r1", 2))
	if err != nil || v != 2 {
		t.Fatalf("v=%d err=%v", v, err)
	}
	list, err := s.ListRules()
	if err != nil || list[0].Status != rules.StatusTriggered || list[0].Version != 2 {
		t.Fatalf("规则应 triggered v2: %+v %v", list, err)
	}
	ev, err := s.GetTriggerEvent("e1")
	if err != nil || ev.Status != rules.EventPending || ev.Note != "当初理由" || ev.RuleVersion != 2 {
		t.Fatalf("出站: %+v %v", ev, err)
	}
	// 同一规则再提交：CAS 失败，不得第二行
	if _, err := s.CommitTriggered("r1", 1, rules.StatusActive, mkEvent("e2", "r1", 2)); !errors.Is(err, rules.ErrStaleTransition) {
		t.Fatalf("重复 CAS 应为 stale, err=%v", err)
	}
	all, _ := s.ListTriggerEvents()
	if len(all) != 1 {
		t.Fatalf("应只有一行出站, got %d", len(all))
	}
}

func TestLeaseTokenSuccessorFencing(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitTriggered("r1", 1, rules.StatusActive, mkEvent("e1", "r1", 2)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	first, err := s.ClaimDueEvent(now, 30*time.Second)
	if err != nil || first == nil || first.LeaseToken == "" {
		t.Fatalf("第一次领取: %+v %v", first, err)
	}
	oldToken := first.LeaseToken

	// 租约过期后后继者领取
	later := now.Add(31 * time.Second)
	second, err := s.ClaimDueEvent(later, 30*time.Second)
	if err != nil || second == nil || second.LeaseToken == oldToken {
		t.Fatalf("后继领取应换 token: %+v %v", second, err)
	}
	// 过期 worker 成功/失败都必须 0 行
	if err := s.CompleteDelivered("e1", oldToken, later); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("过期成功应为 stale lease, err=%v", err)
	}
	if err := s.ReturnPending("e1", oldToken, 1, "timeout", later.Add(time.Second)); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("过期回 PENDING 应为 stale, err=%v", err)
	}
	if err := s.BlockEvent("e1", oldToken, "nope", rules.BlockReasonPermanent); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("过期 BLOCKED 应为 stale, err=%v", err)
	}
	if err := s.CompleteDelivered("e1", second.LeaseToken, later); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetTriggerEvent("e1")
	if got.Status != rules.EventDelivered {
		t.Fatalf("后继者应送达: %+v", got)
	}
	// 后继已 DELIVERED 后，过期 worker 不得打回
	if err := s.ReturnPending("e1", oldToken, 2, "late", later); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("送达后回写应为 stale, err=%v", err)
	}
	got, _ = s.GetTriggerEvent("e1")
	if got.Status != rules.EventDelivered {
		t.Fatalf("不得从 DELIVERED 打回, got %s", got.Status)
	}
}

func TestRequeueBlocked(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitTriggered("r1", 1, rules.StatusActive, mkEvent("e1", "r1", 2)); err != nil {
		t.Fatal(err)
	}
	ev, err := s.ClaimDueEvent(time.Now(), time.Minute)
	if err != nil || ev == nil {
		t.Fatal(err)
	}
	if err := s.BlockEvent(ev.ID, ev.LeaseToken, "empty topic", rules.BlockReasonConfig); err != nil {
		t.Fatal(err)
	}
	n, err := s.RequeueConfigBlocked()
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	got, _ := s.GetTriggerEvent("e1")
	if got.Status != rules.EventPending {
		t.Fatalf("应收回 PENDING: %+v", got)
	}
}

func TestQualifiedPathWritesOneEvent(t *testing.T) {
	s, _ := openTemp(t)
	e := rules.NewEngine()
	r := e.Prepare(mkRule("ignored", "US.AAPL", "180.25"))
	if err := s.InsertRule(r); err != nil {
		t.Fatal(err)
	}
	e.Publish(r)
	hits, err := e.EvaluateAndCommitQualified(s, func() bool { return true }, "US.AAPL", r.Price)
	if err != nil || len(hits) != 1 || hits[0].EventID == "" {
		t.Fatalf("hits=%v err=%v", hits, err)
	}
	all, err := s.ListTriggerEvents()
	if err != nil || len(all) != 1 {
		t.Fatalf("events=%d err=%v", len(all), err)
	}
	if hits2, _ := e.EvaluateAndCommitQualified(s, func() bool { return true }, "US.AAPL", r.Price); len(hits2) != 0 {
		t.Fatal("已 triggered 不得第二次出站")
	}
}

func TestUnknownSubscriptionAgeWaitsHold(t *testing.T) {
	s, _ := openTemp(t)
	now := time.Date(2026, 9, 4, 6, 0, 0, 0, time.UTC)
	if err := s.ObserveUnknown("US.AAPL", 42, now); err != nil {
		t.Fatal(err)
	}
	ok, err := s.UnsubscribeAllowed("US.AAPL", 42, now.Add(59*time.Second), time.Minute)
	if err != nil || ok {
		t.Fatalf("未知年龄 59s 不得退订: ok=%v err=%v", ok, err)
	}
	ok, err = s.UnsubscribeAllowed("US.AAPL", 42, now.Add(time.Minute), time.Minute)
	if err != nil || !ok {
		t.Fatalf("未知年龄满 60s 应允许: ok=%v err=%v", ok, err)
	}
	// 成功 Sub 后以 subscribed_at 为准，observe 不得覆盖
	subAt := now.Add(2 * time.Minute)
	if err := s.RecordSubscribed("US.AAPL", 42, subAt); err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveUnknown("US.AAPL", 42, subAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ok, _ = s.UnsubscribeAllowed("US.AAPL", 42, subAt.Add(59*time.Second), time.Minute)
	if ok {
		t.Fatal("有 subscribed_at 时不得被 ObserveUnknown 提前放行")
	}
}

func TestListOpenOutboxOmitsNoteAndPrice(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.InsertRule(mkRule("r1", "US.AAPL", "180")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitTriggered("r1", 1, rules.StatusActive, mkEvent("e1", "r1", 2)); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListOpenOutbox()
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if rows[0].ID != "e1" || rows[0].Status != rules.EventPending || rows[0].Code != "US.AAPL" {
		t.Fatalf("open row: %+v", rows[0])
	}
	ids, err := s.ListBlockedIDs()
	if err != nil || len(ids) != 0 {
		t.Fatalf("blocked ids=%v err=%v", ids, err)
	}
	ev, err := s.ClaimDueEvent(time.Now(), time.Minute)
	if err != nil || ev == nil {
		t.Fatal(err)
	}
	if err := s.BlockEvent(ev.ID, ev.LeaseToken, "empty topic", rules.BlockReasonConfig); err != nil {
		t.Fatal(err)
	}
	ids, err = s.ListBlockedIDs()
	if err != nil || len(ids) != 1 || ids[0] != "e1" {
		t.Fatalf("blocked ids=%v err=%v", ids, err)
	}
}
