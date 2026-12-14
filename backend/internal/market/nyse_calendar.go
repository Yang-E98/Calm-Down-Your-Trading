package market

import (
	"sync"
	"time"
)

var (
	nyLocationOnce sync.Once
	nyLocation     *time.Location
)

// NYLocation 返回 America/New_York 时区（精简容器缺失 tzdata 时回退固定 EST）。
func NYLocation() *time.Location {
	nyLocationOnce.Do(func() {
		loc, err := time.LoadLocation(WindowTimezone)
		if err != nil {
			loc = time.FixedZone("EST", -5*3600)
		}
		nyLocation = loc
	})
	return nyLocation
}

// IsNYSETradingDay 判定 YYYY-MM-DD 是否为 NYSE 常规交易日（剔除周末与 NYSE Rule 7.2 法定全天休市日）。
func IsNYSETradingDay(dateStr string) bool {
	t, ok := parseStrictISODate(dateStr)
	if !ok {
		return false
	}
	wd := t.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return false
	}
	return !isNYSEFullHoliday(t)
}

// IsNYSEHalfDay 判定 YYYY-MM-DD 是否为 NYSE 法定提前收盘半日市（13:00 America/New_York 常规盘收盘）。
func IsNYSEHalfDay(dateStr string) bool {
	if !IsNYSETradingDay(dateStr) {
		return false
	}
	t, _ := parseStrictISODate(dateStr)
	return isNYSEEarlyCloseHalfDay(t)
}

// NYSERegularCloseTime 返回指定交易日 NYSE 实际常规交易时段收盘时刻（America/New_York）：
// 普通交易日为 16:00:00 ET，半日市为 13:00:00 ET；非交易日返回 (zero, false)。
func NYSERegularCloseTime(dateStr string, nyLoc *time.Location) (time.Time, bool) {
	if !IsNYSETradingDay(dateStr) {
		return time.Time{}, false
	}
	if nyLoc == nil {
		nyLoc = NYLocation()
	}
	t, _ := parseStrictISODate(dateStr)
	y, m, d := t.Date()
	hour := 16
	if isNYSEEarlyCloseHalfDay(t) {
		hour = 13
	}
	return time.Date(y, m, d, hour, 0, 0, 0, nyLoc), true
}

// LatestCompletedNYSETradingDate 返回截至 asOf 已完成常规盘收盘的最近一个 NYSE 交易日（YYYY-MM-DD）：
// 半日市在 >= 13:00 ET 视为已完成收盘；普通交易日在 < 16:00 ET 时回退至上一已完成 NYSE 交易日（跳过周末与节假日）。
func LatestCompletedNYSETradingDate(asOf time.Time) string {
	loc := NYLocation()
	nowNY := asOf.In(loc)
	cur := time.Date(nowNY.Year(), nowNY.Month(), nowNY.Day(), 0, 0, 0, 0, time.UTC)
	todayStr := cur.Format("2006-01-02")
	if closeAt, ok := NYSERegularCloseTime(todayStr, loc); ok && !nowNY.Before(closeAt) {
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

// TrailingNYSETradingDates 返回截至 endDate（含）精确连续的 count 个 NYSE 常规交易日（按时间升序排列）：
// 用于核验 5 日分档资金流（3211）与 5 日常规盘成交额（3103）必须逐日完全重合，严禁跨缺失交易日错位拼凑（回应 F2）。
func TrailingNYSETradingDates(endDate string, count int) ([]string, bool) {
	if count <= 0 || !IsNYSETradingDay(endDate) {
		return nil, false
	}
	cur, ok := parseStrictISODate(endDate)
	if !ok {
		return nil, false
	}
	rev := make([]string, 0, count)
	rev = append(rev, endDate)
	for steps := 0; len(rev) < count && steps < count*10+30; steps++ {
		cur = cur.AddDate(0, 0, -1)
		ds := cur.Format("2006-01-02")
		if IsNYSETradingDay(ds) {
			rev = append(rev, ds)
		}
	}
	if len(rev) != count {
		return nil, false
	}
	out := make([]string, count)
	for i := 0; i < count; i++ {
		out[i] = rev[count-1-i]
	}
	return out, true
}

func isNYSEFullHoliday(t time.Time) bool {
	y, m, d := t.Date()
	switch m {
	case time.January:
		nyd := time.Date(y, time.January, 1, 0, 0, 0, 0, time.UTC)
		if (d == 1 && nyd.Weekday() != time.Saturday && nyd.Weekday() != time.Sunday) ||
			(d == 2 && nyd.Weekday() == time.Sunday) {
			return true
		}
		if d == nthWeekdayOfMonthUTC(y, time.January, time.Monday, 3) {
			return true
		}
	case time.February:
		if d == nthWeekdayOfMonthUTC(y, time.February, time.Monday, 3) {
			return true
		}
	case time.March, time.April:
		gfM, gfD := goodFridayMonthDayUTC(y)
		if m == gfM && d == gfD {
			return true
		}
	case time.May:
		if d == lastWeekdayOfMonthUTC(y, time.May, time.Monday) {
			return true
		}
	case time.June:
		if y >= 2022 && isObservedFixedHolidayUTC(y, time.June, 19, m, d) {
			return true
		}
	case time.July:
		if isObservedFixedHolidayUTC(y, time.July, 4, m, d) {
			return true
		}
	case time.September:
		if d == nthWeekdayOfMonthUTC(y, time.September, time.Monday, 1) {
			return true
		}
	case time.November:
		if d == nthWeekdayOfMonthUTC(y, time.November, time.Thursday, 4) {
			return true
		}
	case time.December:
		if isObservedFixedHolidayUTC(y, time.December, 25, m, d) {
			return true
		}
	}
	return false
}

func isObservedFixedHolidayUTC(y int, holidayMonth time.Month, holidayDay int, checkMonth time.Month, checkDay int) bool {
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

func nthWeekdayOfMonthUTC(y int, m time.Month, target time.Weekday, n int) int {
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	offset := (int(target) - int(first.Weekday()) + 7) % 7
	return 1 + offset + (n-1)*7
}

func lastWeekdayOfMonthUTC(y int, m time.Month, target time.Weekday) int {
	firstNext := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
	last := firstNext.AddDate(0, 0, -1)
	offset := (int(last.Weekday()) - int(target) + 7) % 7
	return last.Day() - offset
}

func goodFridayMonthDayUTC(y int) (time.Month, int) {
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
