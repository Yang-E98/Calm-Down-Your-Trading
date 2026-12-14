package market

import (
	"testing"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
)

// TestM4BLatestRawCloseInversion 验证从前复权最新收盘价与 3105 复权因子精确反推原始不复权收盘价（零额外 OpenD 请求）。
func TestM4BLatestRawCloseInversion(t *testing.T) {
	bars := make([]opend.DailyBar, 25)
	for i := 0; i < 25; i++ {
		bars[i] = opend.DailyBar{
			Date:   "2026-11-01",
			Open:   49.0,
			High:   51.0,
			Low:    48.5,
			Close:  49.5,
			Volume: 100000,
		}
	}
	bars[24].Date = "2026-11-27"
	// 假设 2026-11-27 原始收盘为 100.00，次日 2026-11-30 发生 2:1 拆股（A=0.5, B=0），
	// 则前复权序列中 2026-11-27 的收盘被调整为 50.00；buildHoldingQuantItemWithRehab 应精确还原 LatestRawClose = "100.00"。
	bars[24].Close = 50.0
	rehab := []opend.RehabRow{
		{Date: "2026-11-30", CompanyActFlag: 1, FwdFactorA: 0.5, FwdFactorB: 0.0},
	}

	item := buildHoldingQuantItemWithRehab("US.NVDA", opend.BenchmarkQuote{}, false, bars, rehab, nil, StatusOK, "")
	if item.LatestClose == nil || *item.LatestClose != "50.0000" {
		t.Fatalf("LatestClose = %v, want 50.0000", item.LatestClose)
	}
	if item.LatestRawClose == nil || *item.LatestRawClose != "100.0000" {
		t.Fatalf("LatestRawClose = %v, want 100.0000", item.LatestRawClose)
	}
}
