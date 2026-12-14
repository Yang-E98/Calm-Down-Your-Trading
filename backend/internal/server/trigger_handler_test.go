package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/trigger"
)

func TestListTriggerEventsOmitsNoteAndPrice(t *testing.T) {
	st := openTestStore(t)
	srv, _ := newTestServer(t, st)
	p, _ := money.ParseDecimal("180.25")
	if err := st.InsertRule(rules.Rule{ID: "r1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "秘密理由",
		Market: "US", Currency: "USD", Status: rules.StatusActive, Version: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitTriggered("r1", 1, rules.StatusActive, rules.TriggerEvent{
		ID: "e1", Code: "US.AAPL", Direction: rules.Below, Price: p, Note: "秘密理由", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/trigger-events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "秘密理由") {
		t.Fatalf("出站控制面不得暴露 note: %s", body)
	}
	if strings.Contains(body, "180.25") || strings.Contains(body, "price") {
		t.Fatalf("出站控制面不得暴露 price: %s", body)
	}
	var got struct {
		Pending int `json:"pending"`
		Items   []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Code   string `json:"code"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Pending != 1 || len(got.Items) != 1 || got.Items[0].ID != "e1" {
		t.Fatalf("got %+v", got)
	}
}

func TestConcurrentLastSlotAddRule(t *testing.T) {
	st := openTestStore(t)
	srv, eng := newTestServer(t, st)
	cfg := trigger.DefaultConfig()
	cfg.MaxBasicSubs = 2
	loop, err := trigger.NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st, eng, notify.Noop{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetLoop(loop)
	h := srv.Handler()

	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/api/v1/rules",
		strings.NewReader(`{"code":"US.AAPL","direction":"below","price":"1","note":"a"}`)))
	if first.Code != http.StatusCreated {
		t.Fatalf("seed: %d %s", first.Code, first.Body.String())
	}
	if got := len(eng.List()); got != 1 {
		t.Fatalf("seed 后引擎应有 1 条, got %d", got)
	}

	msft := httptest.NewRecorder()
	h.ServeHTTP(msft, httptest.NewRequest(http.MethodPost, "/api/v1/rules",
		strings.NewReader(`{"code":"US.MSFT","direction":"below","price":"1","note":"b"}`)))
	if msft.Code != http.StatusCreated {
		t.Fatalf("sequential MSFT: %d %s", msft.Code, msft.Body.String())
	}
	nvda := httptest.NewRecorder()
	h.ServeHTTP(nvda, httptest.NewRequest(http.MethodPost, "/api/v1/rules",
		strings.NewReader(`{"code":"US.NVDA","direction":"below","price":"1","note":"c"}`)))
	if nvda.Code != http.StatusConflict {
		t.Fatalf("sequential NVDA 应 409，got %d %s (rules=%d)", nvda.Code, nvda.Body.String(), len(eng.List()))
	}

	st2 := openTestStore(t)
	srv2, eng2 := newTestServer(t, st2)
	cfg2 := trigger.DefaultConfig()
	cfg2.MaxBasicSubs = 1
	loop2, err := trigger.NewLoop(slog.New(slog.NewTextHandler(io.Discard, nil)), st2, eng2, notify.Noop{}, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	srv2.SetLoop(loop2)
	h2 := srv2.Handler()
	var created, conflict atomic.Int32
	var wg sync.WaitGroup
	bodies := []string{
		`{"code":"US.MSFT","direction":"below","price":"1","note":"b"}`,
		`{"code":"US.NVDA","direction":"below","price":"1","note":"c"}`,
	}
	for _, body := range bodies {
		wg.Add(1)
		go func(body string) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rules", strings.NewReader(body)))
			switch rec.Code {
			case http.StatusCreated:
				created.Add(1)
			case http.StatusConflict:
				conflict.Add(1)
			default:
				t.Errorf("unexpected %d %s", rec.Code, rec.Body.String())
			}
		}(body)
	}
	wg.Wait()
	if created.Load() != 1 || conflict.Load() != 1 {
		t.Fatalf("last slot 应恰好 1 个 201 + 1 个 409, created=%d conflict=%d list=%d", created.Load(), conflict.Load(), len(eng2.List()))
	}
}
