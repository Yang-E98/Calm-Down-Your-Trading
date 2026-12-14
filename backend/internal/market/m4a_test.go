package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

type fakeQuantOpenD struct {
	mu          sync.Mutex
	quotes      []opend.BenchmarkQuote
	quota       opend.HistoryKLQuota
	rehabByCode map[string][]opend.RehabRow
	barsByCode  map[string][]opend.DailyBar
	klCalls     map[string]int
	klErrByCode map[string]error
}

func (f *fakeQuantOpenD) SecuritySnapshots(_ context.Context, _ []string) ([]opend.BenchmarkQuote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]opend.BenchmarkQuote(nil), f.quotes...), nil
}

func (f *fakeQuantOpenD) HistoryKLQuota(_ context.Context) (opend.HistoryKLQuota, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := make(map[string]bool, len(f.quota.PulledCodes))
	for k, v := range f.quota.PulledCodes {
		copied[k] = v
	}
	return opend.HistoryKLQuota{
		UsedQuota:   f.quota.UsedQuota,
		RemainQuota: f.quota.RemainQuota,
		PulledCodes: copied,
	}, nil
}

func (f *fakeQuantOpenD) RequestRehab(_ context.Context, code string) ([]opend.RehabRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]opend.RehabRow(nil), f.rehabByCode[code]...), nil
}

func (f *fakeQuantOpenD) RequestForwardDailyKL(_ context.Context, code, beginDate, endDate string, maxBars int) ([]opend.DailyBar, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.klCalls == nil {
		f.klCalls = map[string]int{}
	}
	f.klCalls[code]++
	if err := f.klErrByCode[code]; err != nil {
		return nil, err
	}
	all := f.barsByCode[code]
	var out []opend.DailyBar
	for _, b := range all {
		if b.Date >= beginDate && b.Date <= endDate {
			out = append(out, b)
		}
	}
	if maxBars > 0 && len(out) > maxBars {
		out = out[len(out)-maxBars:]
	}
	return out, nil
}

func genFlatBars(endISO string, count int, price float64) []opend.DailyBar {
	endT, _ := time.Parse("2006-01-02", endISO)
	bars := make([]opend.DailyBar, 0, count)
	d := endT
	for len(bars) < count {
		if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
			bars = append(bars, opend.DailyBar{
				Date:   d.Format("2006-01-02"),
				Open:   price,
				High:   price * 1.01,
				Low:    price * 0.99,
				Close:  price,
				Volume: 1000000,
			})
		}
		d = d.AddDate(0, 0, -1)
	}
	slices.Reverse(bars)
	return bars
}

// 验收 M4A D1：覆盖 (a) 2:1 拆股、(b) 现金分红除息、(c) 缓存进程重启与重叠 K 线校验、(d) 低额度 fail-closed 降级。
func TestM4AD1RehabConsistencyAndFailClosed(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "d1.db")
	st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	spyBars := genFlatBars("2026-12-07", 210, 600.0)
	preSplitBars := genFlatBars("2026-12-04", 210, 200.0)

	mockOD := &fakeQuantOpenD{
		quotes: []opend.BenchmarkQuote{
			{Code: "US.SPY", CurPrice: "600", PrevClose: "600", Volume: "1000"},
			{Code: "US.NVDA", CurPrice: "200", PrevClose: "200", Volume: "2000", PETTM: optStr("42.50"), MarketCap: optStr("3000000000000")},
			{Code: "US.DIV", CurPrice: "100", PrevClose: "100", Volume: "1500"},
		},
		quota: opend.HistoryKLQuota{RemainQuota: 500, PulledCodes: map[string]bool{}},
		rehabByCode: map[string][]opend.RehabRow{
			"US.SPY":  {},
			"US.NVDA": {},
			"US.DIV":  {},
		},
		barsByCode: map[string][]opend.DailyBar{
			"US.SPY":  spyBars,
			"US.NVDA": preSplitBars,
			"US.DIV":  genFlatBars("2026-12-04", 70, 100.0),
		},
	}

	newQuantCollector := func(nowUTC time.Time) *Collector {
		c := NewCollector(slog.New(slog.NewTextHandler(io.Discard, nil)), func() BenchmarkProvider { return mockOD })
		c.SetCacheStore(st)
		c.nowFn = func() time.Time { return nowUTC }
		return c
	}

	// 第 1 步（2026-12-05 盘前）：首次建仓拉取完整前复权窗口并写入 SQLite
	t1 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	c1 := newQuantCollector(t1)
	hq1 := c1.collectHoldingsQuant(ctx, []string{"US.NVDA", "US.DIV"}, nil, map[string]opend.BenchmarkQuote{
		"US.SPY":  mockOD.quotes[0],
		"US.NVDA": mockOD.quotes[1],
		"US.DIV":  mockOD.quotes[2],
	}, mockOD)
	if hq1.Status != StatusOK || len(hq1.Items) != 2 {
		t.Fatalf("首次采集应全部成功: %+v", hq1)
	}
	if *hq1.Items[0].SMA20 != "200.0000" || *hq1.Items[0].Ret21DPct != "0.00" || hq1.Items[0].ReturnBasis != ReturnBasisBrokerForwardAdjusted {
		t.Fatalf("拆股前指标异常: %+v", hq1.Items[0])
	}

	// 第 2 步 (c)：模拟进程重启，rehab_digest 未变且 >=3 根已收盘 K 线重合 → 仅增量拉尾部，不破坏一致性
	spyBarsDay2 := append(append([]opend.DailyBar(nil), spyBars...), opend.DailyBar{
		Date: "2026-12-07", Open: 600, High: 606, Low: 594, Close: 600, Volume: 1000000,
	})
	mockOD.barsByCode["US.SPY"] = spyBarsDay2
	mockOD.barsByCode["US.NVDA"] = append(append([]opend.DailyBar(nil), preSplitBars...), opend.DailyBar{
		Date: "2026-12-07", Open: 200, High: 202, Low: 198, Close: 200, Volume: 1000000,
	})
	mockOD.klCalls = map[string]int{}
	t2 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	c2 := newQuantCollector(t2)
	hqRestart := c2.collectHoldingsQuant(ctx, []string{"US.NVDA"}, nil, map[string]opend.BenchmarkQuote{
		"US.SPY":  mockOD.quotes[0],
		"US.NVDA": mockOD.quotes[1],
	}, mockOD)
	if hqRestart.Status != StatusOK || mockOD.klCalls["US.NVDA"] != 1 {
		t.Fatalf("缓存重启且重叠一致时应仅做 1 次尾部增量拉取: status=%s calls=%d", hqRestart.Status, mockOD.klCalls["US.NVDA"])
	}

	// 第 3 步 (a) & (b)：US.NVDA 发生 2:1 拆股（200 -> 100），US.DIV 发生 $2.00 现金分红除息（100 -> 98）
	mockOD.barsByCode["US.SPY"] = genFlatBars("2026-12-08", 210, 600.0)
	mockOD.rehabByCode["US.NVDA"] = []opend.RehabRow{
		{Date: "2026-12-08", CompanyActFlag: 1, FwdFactorA: 0.5, FwdFactorB: 0, BwdFactorA: 2.0, BwdFactorB: 0, SplitBase: 1, SplitErt: 2},
	}
	mockOD.barsByCode["US.NVDA"] = genFlatBars("2026-12-08", 210, 100.0)

	mockOD.rehabByCode["US.DIV"] = []opend.RehabRow{
		{Date: "2026-12-08", CompanyActFlag: 64, FwdFactorA: 1.0, FwdFactorB: -2.0, BwdFactorA: 1.0, BwdFactorB: 2.0, Dividend: 2.0},
	}
	mockOD.barsByCode["US.DIV"] = genFlatBars("2026-12-08", 70, 98.0)

	splitQuotes := map[string]opend.BenchmarkQuote{
		"US.SPY":  {Code: "US.SPY", CurPrice: "600", PrevClose: "600", Volume: "1000"},
		"US.NVDA": {Code: "US.NVDA", CurPrice: "100", PrevClose: "100", Volume: "4000", PETTM: optStr("42.50")},
		"US.DIV":  {Code: "US.DIV", CurPrice: "98", PrevClose: "98", Volume: "1500"},
	}
	mockOD.quotes = []opend.BenchmarkQuote{splitQuotes["US.SPY"], splitQuotes["US.NVDA"], splitQuotes["US.DIV"]}

	// 先测 (d) fail-closed：假设新滚动周期刚开始（PulledCodes 为空）且 RemainQuota=29 (<30) → 严禁把拆股后 100 与拆股前缓存 200 拼接成 -50%！
	mockOD.quota = opend.HistoryKLQuota{RemainQuota: 29, PulledCodes: map[string]bool{"US.SPY": true}}
	hqLowQuota := c2.collectHoldingsQuant(ctx, []string{"US.NVDA", "US.DIV"}, nil, splitQuotes, mockOD)
	if hqLowQuota.Status != StatusPartial {
		t.Fatalf("低额度无法重建但有 3203 快照时应标 partial: %+v", hqLowQuota)
	}
	for _, it := range hqLowQuota.Items {
		if it.PriceHistoryStatus != StatusStaleRehabMismatch || it.PriceHistoryReason != ReasonQuotaProtected {
			t.Fatalf("%s 必须标为 stale_rehab_mismatch/quota_protected: %+v", it.Code, it)
		}
		if it.SMA20 != nil || it.PriceVsSMA20Pct != nil || it.Ret5DPct != nil || it.ATR14 != nil || it.RV20Pct != nil {
			t.Fatalf("%s fail-closed 时所有日线派生指标必须清空为 nil，严禁出现假 -50%% 跳变: %+v", it.Code, it)
		}
	}

	// 再测 (a) & (b) 整窗重建：恢复正常额度（或标的已在 7 天已拉取列表），2:1 拆股与 $2 除息均原子重建整窗
	mockOD.quota = opend.HistoryKLQuota{RemainQuota: 200, PulledCodes: map[string]bool{}}
	hqRebuilt := c2.collectHoldingsQuant(ctx, []string{"US.NVDA", "US.DIV"}, nil, splitQuotes, mockOD)
	if hqRebuilt.Status != StatusOK {
		t.Fatalf("额度恢复后拆股与除息标的应完成整窗原子重建: %+v", hqRebuilt)
	}
	nvda := hqRebuilt.Items[0]
	div := hqRebuilt.Items[1]
	if nvda.PriceHistoryStatus != StatusOK || *nvda.SMA20 != "100.0000" || *nvda.SMA200 != "100.0000" ||
		*nvda.PriceVsSMA20Pct != "0.00" || *nvda.Ret5DPct != "0.00" || *nvda.ExcessRet21DVsSPYPct != "0.00" {
		t.Fatalf("2:1 拆股整窗重建后应与全窗重算精确一致（0.00%% 无跳变）: %+v", nvda)
	}
	if div.PriceHistoryStatus != StatusOK || *div.SMA20 != "98.0000" || *div.Ret5DPct != "0.00" || *div.ATR14 != "1.9600" {
		t.Fatalf("现金除息整窗重建后应无假下跌: %+v", div)
	}

	// 第 4 步：即使 rehab_digest 未变，只要重叠已收盘 K 线出现 >1e-6 偏差，也必须自动触发第 2 次整窗 260 根重建
	tweakedBars := genFlatBars("2026-12-09", 210, 50.0) // 模拟上游复权价格变化但未改 rehab 表
	mockOD.barsByCode["US.NVDA"] = tweakedBars
	mockOD.barsByCode["US.SPY"] = genFlatBars("2026-12-09", 210, 600.0)
	mockOD.klCalls = map[string]int{}
	c3 := newQuantCollector(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	hqOverlapRebuild := c3.collectHoldingsQuant(ctx, []string{"US.NVDA"}, nil, map[string]opend.BenchmarkQuote{
		"US.SPY":  {Code: "US.SPY", CurPrice: "600", Volume: "1000"},
		"US.NVDA": {Code: "US.NVDA", CurPrice: "50", Volume: "4000"},
	}, mockOD)
	if hqOverlapRebuild.Status != StatusOK || mockOD.klCalls["US.NVDA"] != 2 || *hqOverlapRebuild.Items[0].SMA200 != "50.0000" {
		t.Fatalf("重叠 K 线不一致时必须先尾部检测再触发整窗重建（共 2 次调用）且更新 SMA200=50: calls=%d item=%+v",
			mockOD.klCalls["US.NVDA"], hqOverlapRebuild.Items[0])
	}
}

// 验收 M4A D2 & R-S2：覆盖 (a) 10-Q/A 与 10-K/A 修订更新、(b) pending_xbrl_lag 跨 API 延迟、(c) 缺标签/跨期不兼容/非 USD 置 null、(d) accepted_at <= as_of 回放防后见之明，以及 8-K 4.01/4.02 条款号解析。
func TestM4AD2XBRLPointInTimeAmendmentsAndLag(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "d2.db")
	st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var xbrlServedWithNewQ atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/tickers", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"0":{"cik_str":320193,"ticker":"AAPL"},"1":{"cik_str":999001,"ticker":"EURC"}}`)
	})
	// AAPL submissions：包含一条 8-K（Item 4.01 换审计师）、一条 8-K（Item 2.02,9.01）、最新 Q1 10-Q（000030）及此前 10-K/A（000025）与原 10-K（000020）
	mux.HandleFunc("/sec/0000320193", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{
			"filings": {"recent": {
				"form":               ["8-K", "10-Q", "10-K/A", "10-K", "8-K"],
				"filingDate":         ["2026-12-06", "2026-12-01", "2026-11-15", "2026-10-30", "2026-12-02"],
				"reportDate":         ["2026-12-06", "2026-09-26", "2026-06-27", "2026-06-27", "2026-12-02"],
				"acceptanceDateTime": ["2026-12-06T21:10:00.000Z", "2026-12-01T21:05:00.000Z", "2026-11-15T20:00:00.000Z", "2026-10-30T20:00:00.000Z", "2026-12-02T13:00:00.000Z"],
				"accessionNumber":    ["0000320193-26-000031", "0000320193-26-000030", "0000320193-26-000025", "0000320193-26-000020", "0000320193-26-000028"],
				"items":              ["4.01", "", "", "", "2.02,9.01"],
				"primaryDocDescription": ["Auditor transition Form 8-K", "Q1 report", "Amended 10-K/A", "Annual report", "Earnings release"]
			}}
		}`)
	})
	mux.HandleFunc("/sec/0000999001", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{
			"filings": {"recent": {
				"form":               ["20-F"],
				"filingDate":         ["2026-11-10"],
				"reportDate":         ["2026-09-30"],
				"acceptanceDateTime": ["2026-11-10T15:00:00.000Z"],
				"accessionNumber":    ["0000999001-26-000001"],
				"items":              [""],
				"primaryDocDescription": ["Annual 20-F"]
			}}
		}`)
	})

	mux.HandleFunc("/xbrl/0000320193", func(w http.ResponseWriter, _ *http.Request) {
		// 含去年同季（2025-09-27）、原 10-K（000020，营收 100B）与 10-K/A 修订（000025，营收下修为 92B）；
		// 故意省略 SBC 标签，以验证 missing_sbc_tag -> null（绝不补 0）；
		// 第 1 次请求模拟 SEC XBRL 传播延迟（不含 000030），开关打开后才返回最新 10-Q（000030，单季营收 115B）。
		newQRev := ""
		if xbrlServedWithNewQ.Load() {
			newQRev = `,{"start":"2026-06-28","end":"2026-09-26","val":115000000000,"accn":"0000320193-26-000030","form":"10-Q","filed":"2026-12-01"}`
		}
		payload := fmt.Sprintf(`{"facts":{"us-gaap":{
			"Revenues":{"units":{"USD":[
				{"start":"2024-06-30","end":"2024-09-28","val":80000000000,"accn":"0000320193-25-000001","form":"10-Q","filed":"2024-11-01"},
				{"start":"2025-06-29","end":"2025-09-27","val":100000000000,"accn":"0000320193-25-000010","form":"10-Q","filed":"2025-11-01"},
				{"start":"2026-03-29","end":"2026-06-27","val":100000000000,"accn":"0000320193-26-000020","form":"10-K","filed":"2026-10-30"},
				{"start":"2026-03-29","end":"2026-06-27","val":92000000000,"accn":"0000320193-26-000025","form":"10-K/A","filed":"2026-11-15"}%s
			]}},
			"GrossProfit":{"units":{"USD":[
				{"start":"2025-06-29","end":"2025-09-27","val":45000000000,"accn":"0000320193-25-000010","form":"10-Q","filed":"2025-11-01"},
				{"start":"2026-03-29","end":"2026-06-27","val":46000000000,"accn":"0000320193-26-000020","form":"10-K","filed":"2026-10-30"},
				{"start":"2026-03-29","end":"2026-06-27","val":41400000000,"accn":"0000320193-26-000025","form":"10-K/A","filed":"2026-11-15"},
				{"start":"2026-06-28","end":"2026-09-26","val":55200000000,"accn":"0000320193-26-000030","form":"10-Q","filed":"2026-12-01"}
			]}},
			"NetCashProvidedByUsedInOperatingActivities":{"units":{"USD":[
				{"start":"2025-06-29","end":"2026-06-27","val":120000000000,"accn":"0000320193-26-000025","form":"10-K/A","filed":"2026-11-15"},
				{"start":"2026-04-01","end":"2026-09-26","val":70000000000,"accn":"0000320193-26-000030","form":"10-Q","filed":"2026-12-01"}
			]}},
			"PaymentsToAcquirePropertyPlantAndEquipment":{"units":{"USD":[
				{"start":"2025-06-29","end":"2026-06-27","val":10000000000,"accn":"0000320193-26-000025","form":"10-K/A","filed":"2026-11-15"}
			]}}
		}}}`, newQRev)
		// 注意：上面 GrossProfit 在延迟阶段不应带 000030，否则 foundTarget 会为 true；精确按开关控制：
		if !xbrlServedWithNewQ.Load() {
			payload = strings.ReplaceAll(payload, `,
				{"start":"2026-06-28","end":"2026-09-26","val":55200000000,"accn":"0000320193-26-000030","form":"10-Q","filed":"2026-12-01"}`, "")
			payload = strings.ReplaceAll(payload, `,
				{"start":"2026-04-01","end":"2026-09-26","val":70000000000,"accn":"0000320193-26-000030","form":"10-Q","filed":"2026-12-01"}`, "")
		}
		_, _ = io.WriteString(w, payload)
	})

	// 非 USD 发行人（EUR）+ 不兼容 6M YTD（无对应同 start_date 3M Q1）
	mux.HandleFunc("/xbrl/0000999001", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"facts":{"ifrs-full":{
			"Revenue":{"units":{"EUR":[
				{"start":"2024-10-01","end":"2025-09-30","val":5000000000,"accn":"0000999001-25-000001","form":"20-F","filed":"2025-11-10"},
				{"start":"2025-10-01","end":"2026-09-30","val":6000000000,"accn":"0000999001-26-000001","form":"20-F","filed":"2026-11-10"}
			]}},
			"CashFlowsFromUsedInOperatingActivities":{"units":{"EUR":[
				{"start":"2025-10-01","end":"2026-09-30","val":1500000000,"accn":"0000999001-26-000001","form":"20-F","filed":"2026-11-10"}
			]}},
			"PurchaseOfPropertyPlantAndEquipmentClassifiedAsInvestingActivities":{"units":{"EUR":[
				{"start":"2025-10-01","end":"2026-09-30","val":300000000,"accn":"0000999001-26-000001","form":"20-F","filed":"2026-11-10"}
			]}}
		}}}`)
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	u, _ := url.Parse(ts.URL)
	hosts := []string{u.Hostname()}

	newSECCollector := func(nowUTC time.Time) *Collector {
		c := NewCollector(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
		c.SetCacheStore(st)
		c.http.allowHTTPTest = true
		c.http.allowPrivateTest = true
		c.secMinGap = 0
		c.nowFn = func() time.Time { return nowUTC }
		c.endpoints.SECTickersURL = ts.URL + "/tickers"
		c.endpoints.SECSubURLTmpl = ts.URL + "/sec/%s"
		c.endpoints.SECCompanyFactsTmpl = ts.URL + "/xbrl/%s"
		c.endpoints.SECHosts = hosts
		return c
	}

	// 1. 测试 (b) pending_xbrl_lag + 8-K 条款号提取 + 10-K/A 修订生效 + 缺 SBC 置 nil
	tLag := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cLag := newSECCollector(tLag)
	secSec, metas := cLag.collectSECWithMeta(ctx, tLag, []string{"US.AAPL", "US.EURC"}, nil)
	if secSec.Status != StatusOK || len(secSec.Items) < 2 {
		t.Fatalf("SEC 公告解析失败: %+v", secSec)
	}
	if !slices.Equal(secSec.Items[0].Items, []string{"4.01"}) || !slices.Equal(secSec.Items[2].Items, []string{"2.02", "9.01"}) {
		t.Fatalf("8-K items[] 条款号提取异常: %+v", secSec.Items)
	}

	fundLag := cLag.collectFundamentals(ctx, tLag, []string{"US.AAPL", "US.EURC"}, nil, metas, map[string]float64{
		"US.AAPL": 3_000_000_000_000,
		"US.EURC": 10_000_000_000,
	})
	if fundLag.Status != StatusPartial || !slices.Contains(fundLag.PendingLagCodes, "US.AAPL") {
		t.Fatalf("未同步出最新 10-Q 时必须标 partial 且列出 PendingLagCodes: %+v", fundLag)
	}
	aaplLag := fundLag.Items[0]
	if !aaplLag.LatestFilingPendingXBRL || aaplLag.SyncState != "pending_xbrl_lag" ||
		aaplLag.PendingForm != "10-Q" || aaplLag.PendingAccn != "0000320193-26-000030" {
		t.Fatalf("D2(b) 必须显式披露 pending_xbrl_lag 与待同步表单: %+v", aaplLag)
	}
	// 此时已生效的最新数据应来自 10-K/A（92B 而非原 10-K 的 100B），且 SBC 缺失必须置 nil！
	if aaplLag.RevenueLatestQ == nil || *aaplLag.RevenueLatestQ != "92000000000" {
		t.Fatalf("D2(a) 10-K/A 修订值应覆盖原 10-K（92B）: %+v", aaplLag)
	}
	if aaplLag.TTMFCF == nil || *aaplLag.TTMFCF != "110000000000" || aaplLag.TTMSBC != nil || aaplLag.TTMEconomicFCF != nil {
		t.Fatalf("D2(c) 缺 SBC 标签时 TTMSBC 与 TTMEconomicFCF 必须保持 nil（绝不补 0）: %+v", aaplLag)
	}

	// 检查非 USD 发行人 EURC：保留 EUR 货币与内部年度增速 20.00%，拒绝除以 USD 市值计算 FCFYieldPct
	eurc := fundLag.Items[1]
	if eurc.ReportingCurrency != "EUR" || eurc.RevenueYoYPct == nil || *eurc.RevenueYoYPct != "20.00" || eurc.FCFYieldPct != nil {
		t.Fatalf("D2(c) 非 USD 发行人不得跨币种除以 USD 市值: %+v", eurc)
	}
	if !slices.Contains(eurc.UnknownReasons, "non_usd_reporting_currency") {
		t.Fatalf("非 USD 发行人应记录 non_usd_reporting_currency: %+v", eurc.UnknownReasons)
	}

	// 2. 16 分钟冷却期后 SEC companyfacts 同步完成：synced_accn 推进至 000030，最新营收升为 115B（同比 +15.00%）
	// 且不兼容 start_date（2026-04-01 vs 2026-03-29）的 6M OCF 绝不被错误差分！
	xbrlServedWithNewQ.Store(true)
	tSynced := tLag.Add(16 * time.Minute)
	cSynced := newSECCollector(tSynced)
	_, metas2 := cSynced.collectSECWithMeta(ctx, tSynced, []string{"US.AAPL"}, nil)
	fundSynced := cSynced.collectFundamentals(ctx, tSynced, []string{"US.AAPL"}, nil, metas2, map[string]float64{"US.AAPL": 3_000_000_000_000})
	aaplSynced := fundSynced.Items[0]
	if aaplSynced.LatestFilingPendingXBRL || aaplSynced.SyncState != "synced" ||
		aaplSynced.RevenueLatestQ == nil || *aaplSynced.RevenueLatestQ != "115000000000" ||
		aaplSynced.RevenueYoYPct == nil || *aaplSynced.RevenueYoYPct != "15.00" {
		t.Fatalf("XBRL 传播完成后应更新至 115B 且清除 pending 标记: %+v", aaplSynced)
	}

	// 3. 测试 (d) 时点可用性回放（防修订后见之明）：
	// 数据库中此时已同时存有原 10-K（2026-10-30 受理，100B）、10-K/A（2026-11-15 受理，92B）和 Q1 10-Q（2026-12-01 受理，115B）。
	// 将观察时点回拨到 2026-11-01T12:00:00Z（10-K/A 尚未提交）重放：必须严格读回原报 100B（毛利率 46.00%），绝不偷看未来修订！
	tReplay := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	allCached, err := st.ListSECXBRLFacts(ctx, "0000320193")
	if err != nil {
		t.Fatalf("ListSECXBRLFacts: %v", err)
	}
	pitReplay := SelectPointInTimeFacts(allCached, tReplay, cSynced.nyLoc)
	replayItem := ComputeFundamentalMetrics("US.AAPL", "0000320193", store.SECXBRLSyncState{SyncState: "synced"}, pitReplay, 3_000_000_000_000)
	if replayItem.RevenueLatestQ == nil || *replayItem.RevenueLatestQ != "100000000000" ||
		replayItem.LatestForm != "10-K" || replayItem.GrossMarginPct == nil || *replayItem.GrossMarginPct != "46.00" {
		t.Fatalf("D2(d) 历史时点回放绝不得读取未来 10-K/A 或 10-Q 重述数据: %+v", replayItem)
	}
}

// 验收 M4A FRED 序列解析、异常数值拒绝与单次请求最多同步拉取 2 只 companyfacts 的入口预算保护。
func TestM4AFREDBoundsAndSyncFetchCap(t *testing.T) {
	ctx := context.Background()
	var xbrlHits atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/fred", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		switch id {
		case SeriesHYOAS:
			_, _ = io.WriteString(w, "observation_date,BAMLH0A0HYM2\n2026-11-26,.\n2026-11-27,3.68\n2026-11-30,3.60\n2026-12-01,3.51\n2026-12-02,3.48\n2026-12-03,3.48\n2026-12-04,3.55\n")
		case SeriesRealYield10Y:
			_, _ = io.WriteString(w, "observation_date,DFII10\n2026-11-26,\n2026-12-03,1.95\n2026-12-04,1.90\n")
		}
	})
	mux.HandleFunc("/tickers", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"0":{"cik_str":1001,"ticker":"AAA"},"1":{"cik_str":1002,"ticker":"BBB"},"2":{"cik_str":1003,"ticker":"CCC"}}`)
	})
	mux.HandleFunc("/sec/", func(w http.ResponseWriter, r *http.Request) {
		cik := strings.TrimPrefix(r.URL.Path, "/sec/")
		_, _ = fmt.Fprintf(w, `{"filings":{"recent":{"form":["10-K"],"filingDate":["2026-11-01"],"acceptanceDateTime":["2026-11-01T20:00:00Z"],"accessionNumber":["%s-26-000001"]}}}`, cik)
	})
	mux.HandleFunc("/xbrl/", func(w http.ResponseWriter, r *http.Request) {
		xbrlHits.Add(1)
		cik := strings.TrimPrefix(r.URL.Path, "/xbrl/")
		_, _ = fmt.Fprintf(w, `{"facts":{"us-gaap":{"Revenues":{"units":{"USD":[{"start":"2025-10-01","end":"2026-09-30","val":1000000,"accn":"%s-26-000001","form":"10-K","filed":"2026-11-01"}]}}}}}`, cik)
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	u, _ := url.Parse(ts.URL)
	hosts := []string{u.Hostname()}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	c := NewCollector(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	c.http.allowHTTPTest = true
	c.http.allowPrivateTest = true
	c.secMinGap = 0
	c.nowFn = func() time.Time { return now }
	c.endpoints.FREDCSVTmpl = ts.URL + "/fred?id=%s&cosd=%s"
	c.endpoints.FREDHosts = hosts
	c.endpoints.TreasuryURLTmpl = ts.URL + "/missing/%d/%d"
	c.endpoints.TreasuryHosts = hosts
	c.endpoints.CBOEVIXURL = ts.URL + "/missing/vix"
	c.endpoints.CBOEVIXHosts = hosts
	c.endpoints.NasdaqCalTmpl = ts.URL + "/missing/cal?d=%s"
	c.endpoints.NasdaqHosts = hosts
	c.endpoints.GoogleNewsTmpl = ts.URL + "/missing/rss?q=%s"
	c.endpoints.GoogleNewsHosts = hosts
	c.endpoints.SECTickersURL = ts.URL + "/tickers"
	c.endpoints.SECSubURLTmpl = ts.URL + "/sec/%s"
	c.endpoints.SECCompanyFactsTmpl = ts.URL + "/xbrl/%s"
	c.endpoints.SECHosts = hosts

	mc := c.collectMacroCredit(ctx)
	if mc.Status != StatusOK || mc.HYOAS == nil || mc.HYOAS.Latest != "3.55" ||
		mc.HYOAS.Change5DPts == nil || *mc.HYOAS.Change5DPts != "-0.13" ||
		mc.RealYield10Y == nil || mc.RealYield10Y.Latest != "1.90" {
		t.Fatalf("FRED 宏观信用序列解析异常: %+v", mc)
	}

	// 验证超长/非有限/科学计数法 FRED 数值一律拒绝
	for _, bad := range []string{
		"observation_date,DFII10\n2026-12-04,0.000000000001\n",
		"observation_date,DFII10\n2026-12-04,NaN\n",
		"observation_date,DFII10\n2026-12-04,1.2e3\n",
		"observation_date,DFII10\n2026-12-04,5000\n",
	} {
		if _, err := parseFREDCSV([]byte(bad), SeriesRealYield10Y); err == nil {
			t.Fatalf("畸形 FRED CSV 必须拒绝: %q", bad)
		}
	}

	// 验证单次请求最多同步拉取 2 只 companyfacts，第 3 只标为 warming_up 且总体不超 128 KiB
	_, metas := c.collectSECWithMeta(ctx, now, []string{"US.AAA", "US.BBB", "US.CCC"}, nil)
	fn := c.collectFundamentals(ctx, now, []string{"US.AAA", "US.BBB", "US.CCC"}, nil, metas, nil)
	if xbrlHits.Load() != 2 || !slices.Equal(fn.WarmingUpCodes, []string{"US.CCC"}) {
		t.Fatalf("单次请求同步 XBRL 拉取必须严格限流为 2 只，其余标 warming_up: hits=%d warming=%v", xbrlHits.Load(), fn.WarmingUpCodes)
	}

	snap := c.Collect(ctx, []string{"US.AAA", "US.BBB", "US.CCC"})
	raw, err := json.Marshal(snap)
	if err != nil || len(raw) > DefaultMaxSnapshotBytes {
		t.Fatalf("M4A 完整快照不得超过 128 KiB: len=%d err=%v", len(raw), err)
	}
}

// 回归 Codex M4A 实现复审（167d5b0）：
//   - F1：旧报已缓存且 submissions 已见新 10-Q/A 时，无论事实接口返回畸形 JSON、HTTP 500、上下文取消或写库失败，均须暴露待同步且传播 parseFail；
//   - F2：总有息债务严格区分汇总与并存组成项，缺任一期限侧或重叠歧义时保守留空并记录原因；
//   - F3：无 3203 52 周字段时，短窗口日线绝不冒充 52 周高低点；
//   - W1：美东常规盘收盘前（普通日 16:00 ET / 法定半日市 13:00 ET）排除当日未完结日线，收盘后才纳入历史日线指标。
func TestM4AReviewFixesF1F2F3W1(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mkFact := func(concept, val string) store.SECXBRLFactRow {
		return store.SECXBRLFactRow{
			CIK: "0000320193", Taxonomy: "us-gaap", Concept: concept, Unit: "USD",
			EndDate: "2026-09-30", Form: "10-Q", Accn: "0000320193-26-000001",
			FiledDate: "2026-11-01", AcceptedAt: "2026-11-01T12:00:00Z", ValText: val,
		}
	}

	// ---- F1：畸形 JSON / HTTP 500 / 取消四分支均保留待同步披露 ----
	st, err := store.Open(filepath.Join(t.TempDir(), "f1.db"), logger)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oldRow := mkFact("CashAndCashEquivalentsAtCarryingValue", "100")
	if err := st.SaveSECXBRLFactsAndSyncState(ctx, store.SECXBRLSyncState{
		CIK: oldRow.CIK, SyncedAccn: oldRow.Accn, SyncState: "synced", UpdatedAt: now.Add(-time.Hour),
	}, []store.SECXBRLFactRow{oldRow}); err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32 // 0=malformed JSON, 1=HTTP 500, 2=valid target JSON
	targetAccn := "0000320193-26-000002"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			_, _ = io.WriteString(w, `{malformed-json`)
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			_, _ = io.WriteString(w, `{"cik":320193,"facts":{"us-gaap":{"CashAndCashEquivalentsAtCarryingValue":{"units":{"USD":[{"end":"2026-09-30","val":120,"accn":"`+targetAccn+`","form":"10-Q/A","filed":"2026-12-07"}]}}}}}`)
		}
	}))
	defer ts.Close()

	c := NewCollector(logger, nil)
	c.SetCacheStore(st)
	c.http.allowHTTPTest = true
	c.http.allowPrivateTest = true
	c.secMinGap = 0
	c.endpoints.SECCompanyFactsTmpl = ts.URL + "/%s"
	c.endpoints.SECHosts = []string{"127.0.0.1", "localhost"}
	meta := secSymbolSubMeta{
		code: "US.AAPL", cik: oldRow.CIK, ok: true,
		targetAccn: targetAccn, targetForm: "10-Q/A", targetFiledDate: "2026-12-07",
	}

	// 1a. 畸形 JSON：parseFail=true，且旧值必须带 LatestFilingPendingXBRL=true、Status=partial
	itMalformed, fetched, pFail := c.resolveOneSymbolFundamentals(ctx, now, "2020-01-01", meta, 0, true)
	if !fetched || !pFail || !itMalformed.LatestFilingPendingXBRL || itMalformed.PendingAccn != targetAccn ||
		itMalformed.Status != StatusPartial || !slices.Contains(itMalformed.UnknownReasons, "xbrl_refresh_parse_error") {
		t.Fatalf("F1 畸形 JSON 未暴露待同步或未传播 parseFail: fetched=%v pFail=%v item=%+v", fetched, pFail, itMalformed)
	}

	// 1b. 上游 500：LatestFilingPendingXBRL=true 且记录 xbrl_refresh_upstream_error
	mode.Store(1)
	it500, _, pFail500 := c.resolveOneSymbolFundamentals(ctx, now, "2020-01-01", meta, 0, true)
	if pFail500 || !it500.LatestFilingPendingXBRL || it500.PendingAccn != targetAccn ||
		!slices.Contains(it500.UnknownReasons, "xbrl_refresh_upstream_error") {
		t.Fatalf("F1 HTTP 500 未暴露待同步: item=%+v", it500)
	}

	// 1c. 上下文取消（节流等待期间取消）：LatestFilingPendingXBRL=true 且记录 xbrl_refresh_canceled
	c.secMinGap = time.Second
	c.secLastReq = time.Now()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	itCanceled, _, _ := c.resolveOneSymbolFundamentals(cancelCtx, now, "2020-01-01", meta, 0, true)
	if !itCanceled.LatestFilingPendingXBRL || itCanceled.PendingAccn != targetAccn ||
		!slices.Contains(itCanceled.UnknownReasons, "xbrl_refresh_canceled") {
		t.Fatalf("F1 取消路径未暴露待同步: item=%+v", itCanceled)
	}
	c.secMinGap = 0

	// 1d. 写库故障注入（SaveSECXBRLFactsAndSyncState 返回错误）：仍须保留 LatestFilingPendingXBRL=true 且记录 xbrl_cache_persist_error
	mode.Store(2)
	c.SetCacheStore(&failingSaveCacheStore{CacheStore: st})
	itPersistFail, _, pFailPersist := c.resolveOneSymbolFundamentals(ctx, now, "2020-01-01", meta, 0, true)
	if pFailPersist || !itPersistFail.LatestFilingPendingXBRL || itPersistFail.PendingAccn != targetAccn ||
		!slices.Contains(itPersistFail.UnknownReasons, "xbrl_cache_persist_error") {
		t.Fatalf("F1 写库失败故障注入未保留待同步披露: item=%+v", itPersistFail)
	}
	c.SetCacheStore(st)

	// 1e. 恢复正常写库且确认见到 targetAccn 后，才清除待同步并更新为 120
	itSynced, _, pFailOK := c.resolveOneSymbolFundamentals(ctx, now, "2020-01-01", meta, 0, true)
	if pFailOK || itSynced.LatestFilingPendingXBRL || itSynced.SyncState != "synced" ||
		itSynced.CashAndInvestments == nil || *itSynced.CashAndInvestments != "120" {
		t.Fatalf("F1 新目标确认到达后应推进为 synced 且更新现金=120: %+v", itSynced)
	}

	// ---- F2：总债务完整性与防漏计/防重计 ----
	// 2a. 并存组成项：非流动长期债 50 + 长期债当期部分 20 + 商业票据 40 = 110，净现金 100 - 110 = -10
	itAppleStyle := ComputeFundamentalMetrics("US.AAPL", oldRow.CIK, store.SECXBRLSyncState{SyncState: "synced"}, []store.SECXBRLFactRow{
		mkFact("CashAndCashEquivalentsAtCarryingValue", "100"),
		mkFact("LongTermDebtNoncurrent", "50"),
		mkFact("LongTermDebtCurrent", "20"),
		mkFact("CommercialPaper", "40"),
	}, 0)
	if itAppleStyle.TotalDebt == nil || *itAppleStyle.TotalDebt != "110" || itAppleStyle.NetCash == nil || *itAppleStyle.NetCash != "-10" {
		t.Fatalf("F2 并存债务组成项漏计: debt=%v netCash=%v", itAppleStyle.TotalDebt, itAppleStyle.NetCash)
	}

	// 2b. 缺失非流动债务侧：严禁把缺失侧当 0
	itMissingLT := ComputeFundamentalMetrics("US.AAPL", oldRow.CIK, store.SECXBRLSyncState{SyncState: "synced"}, []store.SECXBRLFactRow{
		mkFact("CashAndCashEquivalentsAtCarryingValue", "100"),
		mkFact("LongTermDebtCurrent", "20"),
	}, 0)
	if itMissingLT.TotalDebt != nil || itMissingLT.NetCash != nil || !slices.Contains(itMissingLT.UnknownReasons, "debt_noncurrent_component_missing") {
		t.Fatalf("F2 缺非流动债务不得当 0: %+v", itMissingLT)
	}

	// 2c. 缺失流动债务侧：严禁把流动侧当 0
	itMissingCur := ComputeFundamentalMetrics("US.AAPL", oldRow.CIK, store.SECXBRLSyncState{SyncState: "synced"}, []store.SECXBRLFactRow{
		mkFact("CashAndCashEquivalentsAtCarryingValue", "100"),
		mkFact("LongTermDebtNoncurrent", "50"),
	}, 0)
	if itMissingCur.TotalDebt != nil || itMissingCur.NetCash != nil || !slices.Contains(itMissingCur.UnknownReasons, "debt_current_component_missing") {
		t.Fatalf("F2 缺流动债务不得当 0: %+v", itMissingCur)
	}

	// 2d. 流动汇总标签 DebtCurrent=60 与子项 20+40 并存时不得重复累加为 120
	itParentAndChild := ComputeFundamentalMetrics("US.AAPL", oldRow.CIK, store.SECXBRLSyncState{SyncState: "synced"}, []store.SECXBRLFactRow{
		mkFact("CashAndCashEquivalentsAtCarryingValue", "100"),
		mkFact("LongTermDebtNoncurrent", "50"),
		mkFact("DebtCurrent", "60"),
		mkFact("LongTermDebtCurrent", "20"),
		mkFact("CommercialPaper", "40"),
	}, 0)
	if itParentAndChild.TotalDebt == nil || *itParentAndChild.TotalDebt != "110" || *itParentAndChild.NetCash != "-10" {
		t.Fatalf("F2 汇总标签与子项并存时应使用汇总不重复累加: %+v", itParentAndChild)
	}

	// ---- F3：5 根短窗口无 3203 字段时不得冒充 52 周高低点；有 3203 字段时正常填充 ----
	shortItem := buildHoldingQuantItem("US.IPO", opend.BenchmarkQuote{Code: "US.IPO", CurPrice: "100"}, true, genFlatBars("2026-12-07", 5, 100), nil, StatusOK, ReasonNone)
	if shortItem.High52W != nil || shortItem.Low52W != nil || shortItem.DistFrom52WHighPct != nil {
		t.Fatalf("F3 短窗口不得伪造 52 周高低点: %+v", shortItem)
	}
	snapWith52W := opend.BenchmarkQuote{Code: "US.IPO", CurPrice: "90", High52W: optStr("100"), Low52W: optStr("50")}
	valid52WItem := buildHoldingQuantItem("US.IPO", snapWith52W, true, genFlatBars("2026-12-07", 5, 90), nil, StatusOK, ReasonNone)
	if valid52WItem.High52W == nil || *valid52WItem.High52W != "100" || *valid52WItem.DistFrom52WHighPct != "-10.00" {
		t.Fatalf("3203 提供有效 52 周高低点时应正常计算偏离率: %+v", valid52WItem)
	}

	// ---- W1：常规日 10:00 ET 排除当日未完结日线；16:05 ET 及半日市 13:05 ET 收盘后纳入 ----
	ny, _ := time.LoadLocation(WindowTimezone)
	if got := latestClosedUSBarDate(time.Date(2026, 12, 8, 10, 0, 0, 0, ny)); got != "2026-12-07" {
		t.Fatalf("普通交易日 10:00 ET 最大已收盘日应为 2026-12-07, got %s", got)
	}
	if got := latestClosedUSBarDate(time.Date(2026, 12, 8, 16, 5, 0, 0, ny)); got != "2026-12-08" {
		t.Fatalf("普通交易日 16:05 ET 最大已收盘日应为 2026-12-08, got %s", got)
	}
	if got := latestClosedUSBarDate(time.Date(2026, 11, 27, 12, 30, 0, 0, ny)); got != "2026-11-26" {
		t.Fatalf("感恩节次日半日市 12:30 ET 未收盘应排除当日, got %s", got)
	}
	if got := latestClosedUSBarDate(time.Date(2026, 11, 27, 13, 5, 0, 0, ny)); got != "2026-11-27" {
		t.Fatalf("感恩节次日半日市 13:05 ET 已收盘应纳入当日, got %s", got)
	}
}

type failingSaveCacheStore struct {
	CacheStore
}

func (f *failingSaveCacheStore) SaveSECXBRLFactsAndSyncState(_ context.Context, _ store.SECXBRLSyncState, _ []store.SECXBRLFactRow) error {
	return errors.New("injected sqlite write failure")
}

// 回归 F4（Codex 复审 5153357）：
//  1. 旧目标无论处于 pending_xbrl_lag (>48h) 还是 xbrl_tags_absent (>48h)，一旦 submissions 切换到新目标，
//     首次未命中时必须重新起算 FirstSeenAt=now、NextRetryAt=now+15m，并在窗口内事实到达后再次拉取推进至 synced；
//  2. 同一目标连续等待超过 48h 时，保持原 FirstSeenAt 不重置并按设计收敛为 xbrl_tags_absent。
func TestM4AF4NewFilingResetsRetryClockAndPreservesSameTargetHorizon(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, initState := range []string{"pending_xbrl_lag", "xbrl_tags_absent"} {
		t.Run(initState, func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
			oldFirst := now.Add(-72 * time.Hour)
			oldRetry := now.Add(-71 * time.Hour)

			st, err := store.Open(filepath.Join(t.TempDir(), "f4.db"), logger)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			oldFact := store.SECXBRLFactRow{
				CIK: "0000320193", Taxonomy: "us-gaap", Concept: "CashAndCashEquivalentsAtCarryingValue",
				Unit: "USD", EndDate: "2026-09-30", Form: "10-Q", Accn: "0000320193-26-000001",
				FiledDate: "2026-11-01", AcceptedAt: "2026-11-01T12:00:00Z", ValText: "100",
			}
			if err := st.SaveSECXBRLFactsAndSyncState(ctx, store.SECXBRLSyncState{
				CIK: oldFact.CIK, SyncedAccn: oldFact.Accn,
				PendingAccn: "0000320193-26-000002", PendingForm: "10-Q/A", PendingFiled: "2026-12-05",
				FirstSeenAt: &oldFirst, NextRetryAt: &oldRetry, SyncState: initState, UpdatedAt: oldFirst,
			}, []store.SECXBRLFactRow{oldFact}); err != nil {
				t.Fatal(err)
			}

			newTarget := "0000320193-26-000003"
			var serveNew atomic.Bool
			var reqs atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqs.Add(1)
				accn, filed, val := oldFact.Accn, "2026-11-01", "100"
				if serveNew.Load() {
					accn, filed, val = newTarget, "2026-12-08", "120"
				}
				_, _ = io.WriteString(w, `{"facts":{"us-gaap":{"CashAndCashEquivalentsAtCarryingValue":{"units":{"USD":[{"end":"2026-09-30","val":`+val+`,"accn":"`+accn+`","form":"10-Q/A","filed":"`+filed+`"}]}}}}}`)
			}))
			defer ts.Close()

			c := NewCollector(logger, nil)
			c.SetCacheStore(st)
			c.http.allowHTTPTest = true
			c.http.allowPrivateTest = true
			c.secMinGap = 0
			c.endpoints.SECCompanyFactsTmpl = ts.URL + "/%s"
			c.endpoints.SECHosts = []string{"127.0.0.1", "localhost"}
			meta := secSymbolSubMeta{
				code: "US.AAPL", cik: oldFact.CIK, ok: true,
				targetAccn: newTarget, targetForm: "10-Q/A", targetFiledDate: "2026-12-08",
			}

			// 1. 新目标首次滞后：必须赋予独立 FirstSeenAt=now、NextRetryAt=now+15m、SyncState=pending_xbrl_lag
			it1, fetched1, _ := c.resolveOneSymbolFundamentals(ctx, now, "2020-01-01", meta, 0, true)
			saved1, _, _ := st.GetSECXBRLSyncState(ctx, oldFact.CIK)
			if !fetched1 || it1.SyncState != "pending_xbrl_lag" || !it1.LatestFilingPendingXBRL ||
				saved1.FirstSeenAt == nil || !saved1.FirstSeenAt.Equal(now) ||
				saved1.NextRetryAt == nil || !saved1.NextRetryAt.Equal(now.Add(15*time.Minute)) {
				t.Fatalf("F4 新目标未重置独立计时: item=%+v state=%+v", it1, saved1)
			}

			// 2. 同一新目标若在 20 分钟后仍未到达：保留原 FirstSeenAt=now（绝不每次重置 48h 起点）
			t20m := now.Add(20 * time.Minute)
			_, fetched2, _ := c.resolveOneSymbolFundamentals(ctx, t20m, "2020-01-01", meta, 0, true)
			saved2, _, _ := st.GetSECXBRLSyncState(ctx, oldFact.CIK)
			if !fetched2 || saved2.FirstSeenAt == nil || !saved2.FirstSeenAt.Equal(now) {
				t.Fatalf("同目标重试不得覆盖原始 FirstSeenAt: state=%+v", saved2)
			}

			// 3. 24 小时后新目标事实到达：正常发出请求并推进为 synced、现金更新为 120
			serveNew.Store(true)
			it3, fetched3, _ := c.resolveOneSymbolFundamentals(ctx, now.Add(24*time.Hour), "2020-01-01", meta, 0, true)
			if !fetched3 || reqs.Load() != 3 || it3.SyncState != "synced" || it3.LatestFilingPendingXBRL ||
				it3.CashAndInvestments == nil || *it3.CashAndInvestments != "120" {
				t.Fatalf("F4 窗口内新目标到达后应成功同步: reqs=%d item=%+v", reqs.Load(), it3)
			}
		})
	}
}
