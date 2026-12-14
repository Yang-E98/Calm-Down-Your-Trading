package analysis

import (
	"fmt"
	"sync"
	"time"
)

var (
	nyLocationOnce sync.Once
	nyLocation     *time.Location
)

// NYLocation 返回 America/New_York 时区（若容器精简镜像缺失 tzdata 则回退固定 EST/EDT 近似，Mac/Ubuntu 生产均有标准 tzdata）。
func NYLocation() *time.Location {
	nyLocationOnce.Do(func() {
		loc, err := time.LoadLocation("America/New_York")
		if err != nil {
			loc = time.FixedZone("EST", -5*3600)
		}
		nyLocation = loc
	})
	return nyLocation
}

// IsNYSETradingDay 判定 YYYY-MM-DD 是否为 NYSE 常规交易日（剔除周末与 NYSE Rule 7.2 法定休市日）。
func IsNYSETradingDay(dateStr string) bool {
	t, ok := parseISODateUTC(dateStr)
	if !ok {
		return false
	}
	wd := t.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return false
	}
	return !isNYSEFullHoliday(t)
}

// IsNYSEHalfDay 判定 YYYY-MM-DD 是否为 NYSE 法定提前收盘半日市（13:00 America/New_York 常规盘收盘，回应 R-D2）：
//  1. 感恩节次日周五（如 2026-11-27）；
//  2. 平安夜 12 月 24 日（当其为正常交易日时，如 2026-12-24 周四）；
//  3. 独立日前一日 7 月 3 日（当其为正常交易日且 7 月 4 日落在周二至周五时）。
func IsNYSEHalfDay(dateStr string) bool {
	if !IsNYSETradingDay(dateStr) {
		return false
	}
	t, _ := parseISODateUTC(dateStr)
	y, m, d := t.Date()
	switch m {
	case time.November:
		fourthThu := nthWeekdayOfMonth(y, time.November, time.Thursday, 4)
		return d == fourthThu+1
	case time.December:
		return d == 24
	case time.July:
		if d == 3 {
			jul4 := time.Date(y, time.July, 4, 0, 0, 0, 0, time.UTC).Weekday()
			return jul4 >= time.Tuesday && jul4 <= time.Friday
		}
	}
	return false
}

// NYSERegularCloseTime 返回指定交易日 NYSE 当日实际常规交易时段收盘时刻（America/New_York）：
// 普通交易日为 16:00:00 ET，提前收盘半日市为 13:00:00 ET；非交易日返回 (zero, false)。
func NYSERegularCloseTime(dateStr string) (time.Time, bool) {
	if !IsNYSETradingDay(dateStr) {
		return time.Time{}, false
	}
	t, _ := parseISODateUTC(dateStr)
	y, m, d := t.Date()
	hour := 16
	if IsNYSEHalfDay(dateStr) {
		hour = 13
	}
	return time.Date(y, m, d, hour, 0, 0, 0, NYLocation()), true
}

// LatestCompletedNYSETradingDate 返回截至 asOf 已完成常规盘收盘的最近一个 NYSE 交易日 T_0：
// 若当日为半日市（13:00 ET 收盘），asOf >= 13:00 ET 即视为当日已完成收盘；
// 若当日为普通交易日（16:00 ET 收盘），asOf < 16:00 ET 时回退至上一已完成交易日。
func LatestCompletedNYSETradingDate(asOf time.Time) string {
	nowNY := asOf.In(NYLocation())
	cur := time.Date(nowNY.Year(), nowNY.Month(), nowNY.Day(), 0, 0, 0, 0, time.UTC)
	todayStr := cur.Format("2006-01-02")
	if closeAt, ok := NYSERegularCloseTime(todayStr); ok && !nowNY.Before(closeAt) {
		return todayStr
	}
	for i := 0; i < 15; i++ {
		cur = cur.AddDate(0, 0, -1)
		ds := cur.Format("2006-01-02")
		if IsNYSETradingDay(ds) {
			return ds
		}
	}
	return todayStr
}

// AdvanceNYSETradingDays 从交易日 startDate 向后精确推进 tradingDays 个 NYSE 交易日（含半日市，跳过周末与法定假日）。
func AdvanceNYSETradingDays(startDate string, tradingDays int) (string, error) {
	if !IsNYSETradingDay(startDate) {
		return "", fmt.Errorf("start_trading_date %q 不是有效 NYSE 交易日", startDate)
	}
	if tradingDays <= 0 || tradingDays > 504 {
		return "", fmt.Errorf("horizon_trading_days 非法: %d", tradingDays)
	}
	cur, _ := parseISODateUTC(startDate)
	rem := tradingDays
	for rem > 0 {
		cur = cur.AddDate(0, 0, 1)
		ds := cur.Format("2006-01-02")
		if IsNYSETradingDay(ds) {
			rem--
		}
	}
	return cur.Format("2006-01-02"), nil
}

// CountCompletedNYSETradingDaysAfter 统计严格晚于 dueDate 且截至 asOf 已完成常规盘收盘的 NYSE 交易日数量（用于 10 交易日宽限窗判定）。
func CountCompletedNYSETradingDaysAfter(dueDate string, asOf time.Time) int {
	due, ok := parseISODateUTC(dueDate)
	if !ok {
		return 0
	}
	latest := LatestCompletedNYSETradingDate(asOf)
	if latest <= dueDate {
		return 0
	}
	end, ok := parseISODateUTC(latest)
	if !ok {
		return 0
	}
	cnt := 0
	for cur := due.AddDate(0, 0, 1); !cur.After(end); cur = cur.AddDate(0, 0, 1) {
		if IsNYSETradingDay(cur.Format("2006-01-02")) {
			cnt++
		}
	}
	return cnt
}

func parseISODateUTC(s string) (time.Time, bool) {
	if len(s) != 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Format("2006-01-02") != s {
		return time.Time{}, false
	}
	return t, true
}

// isNYSEFullHoliday 按 NYSE Rule 7.2 判定全天休市日：
//   - 新年（1/1；周日顺延至 1/2 周一；周六不提前至上年末 12/31 会计期末）
//   - 马丁·路德·金纪念日（1 月第 3 个周一）
//   - 华盛顿诞辰/总统日（2 月第 3 个周一）
//   - 耶稣受难日（复活节前周五）
//   - 阵亡将士纪念日（5 月最后一个周一）
//   - 六月节（2022 年起 6/19，周六提前至周五、周日顺延至周一）
//   - 独立日（7/4，周六提前至周五、周日顺延至周一）
//   - 劳工节（9 月第 1 个周一）
//   - 感恩节（11 月第 4 个周四）
//   - 圣诞节（12/25，周六提前至周五、周日顺延至周一）
func isNYSEFullHoliday(t time.Time) bool {
	y, m, d := t.Date()
	switch m {
	case time.January:
		// New Year's Day (no Dec 31 prior-year observance per NYSE Rule 7.2)
		nyd := time.Date(y, time.January, 1, 0, 0, 0, 0, time.UTC)
		if (d == 1 && nyd.Weekday() != time.Saturday && nyd.Weekday() != time.Sunday) ||
			(d == 2 && nyd.Weekday() == time.Sunday) {
			return true
		}
		if d == nthWeekdayOfMonth(y, time.January, time.Monday, 3) {
			return true
		}
	case time.February:
		if d == nthWeekdayOfMonth(y, time.February, time.Monday, 3) {
			return true
		}
	case time.March, time.April:
		gfM, gfD := goodFridayMonthDay(y)
		if m == gfM && d == gfD {
			return true
		}
	case time.May:
		if d == lastWeekdayOfMonth(y, time.May, time.Monday) {
			return true
		}
	case time.June:
		if y >= 2022 && isObservedFixedHoliday(y, time.June, 19, m, d) {
			return true
		}
	case time.July:
		if isObservedFixedHoliday(y, time.July, 4, m, d) {
			return true
		}
	case time.September:
		if d == nthWeekdayOfMonth(y, time.September, time.Monday, 1) {
			return true
		}
	case time.November:
		if d == nthWeekdayOfMonth(y, time.November, time.Thursday, 4) {
			return true
		}
	case time.December:
		if isObservedFixedHoliday(y, time.December, 25, m, d) {
			return true
		}
	}
	return false
}

func isObservedFixedHoliday(y int, holidayMonth time.Month, holidayDay int, checkMonth time.Month, checkDay int) bool {
	h := time.Date(y, holidayMonth, holidayDay, 0, 0, 0, 0, time.UTC)
	obs := h
	switch h.Weekday() {
	case time.Saturday:
		obs = h.AddDate(0, 0, -1)
	case time.Sunday:
		obs = h.AddDate(0, 0, 1)
	}
	return obs.Month() == checkMonth && obs.Day() == checkDay
}

func nthWeekdayOfMonth(y int, m time.Month, target time.Weekday, n int) int {
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	offset := (int(target) - int(first.Weekday()) + 7) % 7
	return 1 + offset + (n-1)*7
}

func lastWeekdayOfMonth(y int, m time.Month, target time.Weekday) int {
	firstNext := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
	last := firstNext.AddDate(0, 0, -1)
	offset := (int(last.Weekday()) - int(target) + 7) % 7
	return last.Day() - offset
}

// goodFridayMonthDay 使用 Meeus/Jones/Butcher 格里高利历复活节算法计算耶稣受难日月日。
func goodFridayMonthDay(y int) (time.Month, int) {
	a := y % 19
	b := y / 100
	c := y % 100
	d := b / 4
	e := b % 4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i := c / 4
	k := c % 4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	easterMonth := (h + l - 7*m + 114) / 31
	easterDay := ((h + l - 7*m + 114) % 31) + 1
	easter := time.Date(y, time.Month(easterMonth), easterDay, 0, 0, 0, 0, time.UTC)
	gf := easter.AddDate(0, 0, -2)
	return gf.Month(), gf.Day()
}
