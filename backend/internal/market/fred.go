package market

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	SeriesHYOAS        = "BAMLH0A0HYM2" // ICE BofA US High Yield Index Option-Adjusted Spread (%)
	SeriesRealYield10Y = "DFII10"       // Market Yield on U.S. Treasury Securities at 10-Year Constant Maturity, Inflation-Indexed (%)
)

type fredPoint struct {
	date string
	val  string
	num  float64
}

func (c *Collector) collectMacroCredit(ctx context.Context) MacroCreditSection {
	now := c.nowFn().UTC()
	sec := MacroCreditSection{
		Status:      StatusUnavailable,
		Source:      "fred_public_csv",
		Unit:        "percent",
		RetrievedAt: now,
	}
	if c.endpoints.FREDCSVTmpl == "" || len(c.endpoints.FREDHosts) == 0 {
		sec.Reason = ReasonUpstreamError
		return sec
	}

	cosd := now.In(c.nyLoc).AddDate(0, 0, -FREDLookbackDays).Format("2006-01-02")

	var (
		hyItem   *FREDSeriesItem
		hyErr    error
		tipsItem *FREDSeriesItem
		tipsErr  error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		hyItem, hyErr = c.fetchFREDSeries(ctx, SeriesHYOAS, cosd)
	}()
	go func() {
		defer wg.Done()
		tipsItem, tipsErr = c.fetchFREDSeries(ctx, SeriesRealYield10Y, cosd)
	}()
	wg.Wait()

	sec.HYOAS = hyItem
	sec.RealYield10Y = tipsItem

	switch {
	case hyItem != nil && tipsItem != nil:
		sec.Status = StatusOK
	case hyItem != nil || tipsItem != nil:
		sec.Status = StatusPartial
		if hyErr != nil {
			sec.Reason = classifyFetchReason(ctx, hyErr)
		} else if tipsErr != nil {
			sec.Reason = classifyFetchReason(ctx, tipsErr)
		}
	default:
		sec.Status = StatusUnavailable
		if hyErr != nil {
			sec.Reason = classifyFetchReason(ctx, hyErr)
		} else if tipsErr != nil {
			sec.Reason = classifyFetchReason(ctx, tipsErr)
		} else {
			sec.Reason = ReasonUpstreamError
		}
	}
	return sec
}

func (c *Collector) fetchFREDSeries(ctx context.Context, seriesID, cosd string) (*FREDSeriesItem, error) {
	u := fmt.Sprintf(c.endpoints.FREDCSVTmpl, seriesID, cosd)
	raw, err := c.http.Get(ctx, u, c.endpoints.FREDHosts, defaultGenericUserAgent, LimitFREDCSV)
	if err != nil {
		return nil, err
	}
	pts, err := parseFREDCSV(raw, seriesID)
	if err != nil {
		return nil, err
	}
	latest := pts[len(pts)-1]
	item := &FREDSeriesItem{
		SeriesID: seriesID,
		Date:     latest.date,
		Latest:   latest.val,
	}
	if len(pts) >= 2 {
		prev := pts[len(pts)-2]
		item.PrevDate = prev.date
		v := prev.val
		item.Prev = &v
	}
	if len(pts) >= 6 {
		base := pts[len(pts)-6]
		diff := latest.num - base.num
		if !math.IsNaN(diff) && !math.IsInf(diff, 0) && math.Abs(diff) < 1000 {
			s := fmt.Sprintf("%.2f", diff)
			item.Change5DPts = &s
		}
	}
	return item, nil
}

// parseFREDCSV 严格解析 FRED 官方 CSV（兼容 observation_date 与 DATE 表头）：
// 节假日空值（"" 或 "."）正常跳过；任何超长（>12 字符）、非有限数、科学计数法或越界数值（|v|>=1000）
// 一律按格式损坏拒绝（继承 M3 边界保护）。
func parseFREDCSV(raw []byte, expectedSeries string) ([]fredPoint, error) {
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil || len(recs) < 2 {
		return nil, fmt.Errorf("%w: empty fred csv for %s", errParseFailure, expectedSeries)
	}
	if len(recs[0]) < 2 {
		return nil, fmt.Errorf("%w: fred csv header columns < 2", errParseFailure)
	}
	h0 := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(recs[0][0], "\ufeff")))
	h1 := strings.ToUpper(strings.TrimSpace(recs[0][1]))
	if (h0 != "OBSERVATION_DATE" && h0 != "DATE") || h1 != strings.ToUpper(expectedSeries) {
		return nil, fmt.Errorf("%w: unexpected fred csv header %q,%q", errParseFailure, h0, h1)
	}

	var pts []fredPoint
	for _, row := range recs[1:] {
		if len(row) < 2 {
			continue
		}
		dStr := strings.TrimSpace(row[0])
		vRaw := strings.TrimSpace(row[1])
		if dStr == "" && vRaw == "" {
			continue
		}
		if _, ok := parseStrictISODate(dStr); !ok {
			return nil, fmt.Errorf("%w: invalid fred date %q", errParseFailure, dStr)
		}
		if vRaw == "" || vRaw == "." || strings.EqualFold(vRaw, "N/A") {
			continue // FRED 节假日缺失观测正常标记为 "" 或 "."
		}
		cleanVal, ok := parseTreasuryYield(vRaw)
		if !ok || cleanVal == "" {
			return nil, fmt.Errorf("%w: malformed or oversized fred value %q", errParseFailure, vRaw)
		}
		num, err := strconv.ParseFloat(cleanVal, 64)
		if err != nil || math.IsNaN(num) || math.IsInf(num, 0) {
			return nil, fmt.Errorf("%w: non-finite fred float", errParseFailure)
		}
		pts = append(pts, fredPoint{date: dStr, val: cleanVal, num: num})
	}
	if len(pts) == 0 {
		return nil, fmt.Errorf("%w: fred csv has no valid observations for %s", errParseFailure, expectedSeries)
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].date < pts[j].date })
	return pts, nil
}
