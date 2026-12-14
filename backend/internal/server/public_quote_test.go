package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// recordingQuoteSrc 记录 BasicQuotes 调用；它**故意不实现 Subscribe**——
// 编译期即保证 fetchPublicQuote 不可能发起订阅（Codex 复审 PR #5 P1）。
type recordingQuoteSrc struct {
	mu        sync.Mutex
	calls     []string
	quotes    []provider.Quote
	quotesErr error
}

func (f *recordingQuoteSrc) BasicQuotes(_ context.Context, codes []string) ([]provider.Quote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "BasicQuotes:"+strings.Join(codes, ","))
	return f.quotes, f.quotesErr
}

func (f *recordingQuoteSrc) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func mustMicros(t *testing.T, s string) money.Micros {
	t.Helper()
	v, err := money.ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// 已订阅标的：只读 BasicQuotes，一次调用，字段原样映射。
func TestFetchPublicQuoteReadsWithoutSubscribing(t *testing.T) {
	asOf := time.Date(2026, 9, 11, 20, 0, 0, 0, time.UTC)
	src := &recordingQuoteSrc{quotes: []provider.Quote{{
		Code:            "US.AAPL",
		CurPrice:        mustMicros(t, "180.25"),
		QuoteAsOf:       &asOf,
		QuoteTimeSource: provider.QuoteTimeSourceBroker,
	}}}
	q, reason := fetchPublicQuote(context.Background(), discardLog(), src, "US.AAPL")
	if reason != "" {
		t.Fatalf("成功路径不应有缺失原因: %q", reason)
	}
	if q == nil || q.CurPrice != "180.25" || q.QuoteTimeSource != provider.QuoteTimeSourceBroker || q.Suspended {
		t.Fatalf("报价映射错误: %+v", q)
	}
	if q.QuoteAsOf == nil || !q.QuoteAsOf.Equal(asOf) {
		t.Fatalf("quote_as_of 应原样传递: %+v", q.QuoteAsOf)
	}
	if got := src.snapshot(); len(got) != 1 || got[0] != "BasicQuotes:US.AAPL" {
		t.Fatalf("应恰好一次 BasicQuotes、零次 Subscribe: %v", got)
	}
}

func TestFetchPublicQuoteErrorIsQuoteError(t *testing.T) {
	src := &recordingQuoteSrc{quotesErr: errors.New("opend: Qot_GetBasicQot failed")}
	q, reason := fetchPublicQuote(context.Background(), discardLog(), src, "US.MSFT")
	if q != nil || reason != "quote_error" {
		t.Fatalf("报价失败应 quote_error 且无报价: q=%+v reason=%q", q, reason)
	}
}

func TestFetchPublicQuoteMissingCodeIsNotSubscribed(t *testing.T) {
	src := &recordingQuoteSrc{quotes: []provider.Quote{{Code: "US.OTHER", CurPrice: mustMicros(t, "10")}}}
	q, reason := fetchPublicQuote(context.Background(), discardLog(), src, "US.AAPL")
	if q != nil || reason != "not_subscribed" {
		t.Fatalf("返回集不含请求代码应 not_subscribed: q=%+v reason=%q", q, reason)
	}
}

func TestPublicQuoteOfflineWhenOpenDNil(t *testing.T) {
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "codex-local", Token: execTok})
	q, reason := srv.publicQuote(context.Background(), "US.AAPL")
	if q != nil || reason != "opend_offline" {
		t.Fatalf("未注入 OpenD 应 opend_offline: q=%+v reason=%q", q, reason)
	}
}

// 分析请求不得与 Phase 2 额度竞争：触发环未把该代码列为已确认监控时，
// publicQuote 不向 OpenD 发任何请求（既不 Subscribe 也不 GetBasicQot），
// 如实返回 not_subscribed；任务照常创建。这里用 opend.Client 之外的路径无法
// 注入假连接，所以通过 loop==nil / MonitorState!="monitored" 的分支断言行为，
// 并由 publicQuoteSource 不含 Subscribe 在编译期封死订阅路径。
func TestPublicQuoteNeverSubscribes(t *testing.T) {
	var _ publicQuoteSource = (*recordingQuoteSrc)(nil) // 接口无 Subscribe：编译即证明
	st := openTestStore(t)
	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "codex-local", Token: execTok})
	// 无触发环 + 无 OpenD → opend_offline 优先（不碰订阅）
	if _, reason := srv.publicQuote(context.Background(), "US.AAPL"); reason != "opend_offline" {
		t.Fatalf("got %q", reason)
	}
}
