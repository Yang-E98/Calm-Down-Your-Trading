package server

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
)

type fakeResearchBuilder struct {
	mu    sync.Mutex
	calls atomic.Int32
	out   *research.Context
	err   error
	gate  chan struct{}
}

func (f *fakeResearchBuilder) Build(_ context.Context) (*research.Context, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out, f.err
}

// 验收（BRIEF-20261208 v2 §8 R2）：
//   - 首次创建 daily_baseline(trading_date) 成功后，30s 内及上游变为 503 后重复请求
//     均返回 409 duplicate 且 research.Build 调用次数不增加；
//   - 非法日期 / 非法 code 返回 400；空 trading_date 手动可重跑；
//   - research.Failure 映射 429 / 503 且不创建空壳任务；
//   - 并发首次请求不产生第二行。
func TestDailyBaselineRequestPreflightAndErrors(t *testing.T) {
	st := openTestStore(t)
	srv, _, an := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{ID: "sm-exec", Token: execTok})
	fb := &fakeResearchBuilder{out: &research.Context{Status: "complete", TrdEnv: "REAL", AccType: "MARGIN"}}
	srv.SetResearchBuilder(fb)
	h := srv.Handler()

	// 非法日期、非法 code 与未知字段（F3）均返回 400 且不调 Build
	if r := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-02-30"}`, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("非法日期应 400, got %d %s", r.Code, r.Body.String())
	}
	if r := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","code":"US.AAPL"}`, nil); r.Code != http.StatusBadRequest {
		t.Fatalf("非法 code 应 400, got %d", r.Code)
	}
	for i := 0; i < 2; i++ {
		if r := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_data":"2026-12-08","deadline_minutes":60}`, nil); r.Code != http.StatusBadRequest {
			t.Fatalf("F3 拼错字段 trading_data #%d 应 400, got %d %s", i, r.Code, r.Body.String())
		}
	}
	if fb.calls.Load() != 0 {
		t.Fatalf("参数/未知字段错误前不应调用 Build, got %d", fb.calls.Load())
	}
	if list, _ := an.List(context.Background(), 50); len(list) != 0 {
		t.Fatalf("未知字段请求不得创建任务, got %d", len(list))
	}

	// 首次创建成功
	r1 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-08","deadline_minutes":60}`, nil)
	if r1.Code != http.StatusCreated || fb.calls.Load() != 1 {
		t.Fatalf("首次创建应 201 且 Build=1: code=%d calls=%d body=%s", r1.Code, fb.calls.Load(), r1.Body.String())
	}

	// 立即重发（30s 内），且把 fake research 设为不可用（503）→ 前置查重必须直接返回 409 duplicate，不调 Build
	fb.mu.Lock()
	fb.err = &research.Failure{Code: "opend_unavailable"}
	fb.mu.Unlock()
	r2 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-08","deadline_minutes":60}`, nil)
	if r2.Code != http.StatusConflict || !strings.Contains(r2.Body.String(), `"error_code":"duplicate"`) {
		t.Fatalf("重复同日请求应 409 duplicate, got %d %s", r2.Code, r2.Body.String())
	}
	if fb.calls.Load() != 1 {
		t.Fatalf("前置查重命中时不得再调用 Build, got %d", fb.calls.Load())
	}

	// 新日期遇上游 503 / 429：直接映射错误且不创建空壳任务
	r503 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-09"}`, nil)
	if r503.Code != http.StatusServiceUnavailable {
		t.Fatalf("上游不可用应 503, got %d %s", r503.Code, r503.Body.String())
	}
	fb.mu.Lock()
	fb.err = &research.Failure{Code: "research_rate_limited"}
	fb.mu.Unlock()
	r429 := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-09"}`, nil)
	if r429.Code != http.StatusTooManyRequests {
		t.Fatalf("上游 429 应 429, got %d %s", r429.Code, r429.Body.String())
	}
	jobs, _ := an.List(context.Background(), 50)
	if len(jobs) != 1 {
		t.Fatalf("失败请求不得创建空壳任务, got %d", len(jobs))
	}

	// 恢复上游后，空 trading_date 手动请求可连续重跑
	fb.mu.Lock()
	fb.err = nil
	fb.mu.Unlock()
	for i := 0; i < 2; i++ {
		rm := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline"}`, nil)
		if rm.Code != http.StatusCreated {
			t.Fatalf("手动空 trading_date #%d 应 201, got %d %s", i, rm.Code, rm.Body.String())
		}
	}

	// 并发首次同日请求：恰好 1 个 201、1 个 409 duplicate
	gate := make(chan struct{})
	fb.gate = gate
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := do(h, "POST", "/api/v1/analysis/request", adminTok, `{"kind":"daily_baseline","trading_date":"2026-12-10"}`, nil)
			codes[idx] = rec.Code
		}(i)
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	fb.gate = nil
	if !((codes[0] == http.StatusCreated && codes[1] == http.StatusConflict) ||
		(codes[0] == http.StatusConflict && codes[1] == http.StatusCreated)) {
		t.Fatalf("并发首次请求应恰好 1 个 201 与 1 个 409, got %v", codes)
	}
}
