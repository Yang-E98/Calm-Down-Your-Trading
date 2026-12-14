package provider

import (
	"math"
	"testing"
	"time"
)

// 验收条款（Brief v5 quote 时间诚实性）：updateTimestamp 优先并输出 UTC。
func TestUpdateTimestampTakesPriority(t *testing.T) {
	// 2026-01-15 15:30:00 UTC
	ts := float64(time.Date(2026, 1, 15, 15, 30, 0, 0, time.UTC).Unix())
	// 故意给一个矛盾的 updateTime：timestamp 存在时必须被忽略
	got, src := ParseQuoteTime(ts, "1999-01-01 00:00:00", "US")
	if src != QuoteTimeSourceBroker || got == nil {
		t.Fatalf("timestamp 有效时 source 应为 broker: %v %s", got, src)
	}
	want := time.Date(2026, 1, 15, 15, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("应直接采用 timestamp: got %v want %v", got, want)
	}
	if got.Location() != time.UTC {
		t.Error("输出必须为 UTC")
	}
}

// EST（冬令时，UTC-5）：美东字符串按 America/New_York 解析。
func TestUpdateTimeParsedAsEasternEST(t *testing.T) {
	got, src := ParseQuoteTime(0, "2026-01-15 10:30:00", "US")
	if src != QuoteTimeSourceBroker || got == nil {
		t.Fatalf("EST 解析失败: %v %s", got, src)
	}
	want := time.Date(2026, 1, 15, 15, 30, 0, 0, time.UTC) // 10:30 EST = 15:30 UTC
	if !got.Equal(want) {
		t.Errorf("EST 偏移错误: got %v want %v", got, want)
	}
}

// EDT（夏令时，UTC-4）：同一本地时刻的 UTC 偏移必须不同于 EST。
func TestUpdateTimeParsedAsEasternEDT(t *testing.T) {
	got, src := ParseQuoteTime(0, "2026-06-15 10:30:00", "US")
	if src != QuoteTimeSourceBroker || got == nil {
		t.Fatalf("EDT 解析失败: %v %s", got, src)
	}
	want := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC) // 10:30 EDT = 14:30 UTC
	if !got.Equal(want) {
		t.Errorf("EDT 偏移错误: got %v want %v", got, want)
	}
}

// 休市旧报价：昨日收盘时间照常解析为真实券商时间（不冒充新鲜）。
func TestStaleQuoteKeepsRealBrokerTime(t *testing.T) {
	got, src := ParseQuoteTime(0, "2026-08-28 16:00:00", "US")
	if src != QuoteTimeSourceBroker || got == nil {
		t.Fatalf("旧报价时间解析失败: %v %s", got, src)
	}
	want := time.Date(2026, 8, 28, 20, 0, 0, 0, time.UTC) // 16:00 EDT
	if !got.Equal(want) {
		t.Errorf("旧报价应保留真实时间: got %v want %v", got, want)
	}
}

// DST 春季跳变：2026-03-08 02:30 在纽约不存在 → null/unknown。
func TestDSTNonexistentLocalTimeIsUnknown(t *testing.T) {
	got, src := ParseQuoteTime(0, "2026-03-08 02:30:00", "US")
	if got != nil || src != QuoteTimeSourceUnknown {
		t.Fatalf("不存在的本地时间必须 null/unknown: %v %s", got, src)
	}
}

// DST 秋季回拨：2026-11-01 01:30 在纽约出现两次（歧义）→ null/unknown。
func TestDSTAmbiguousLocalTimeIsUnknown(t *testing.T) {
	got, src := ParseQuoteTime(0, "2026-11-01 01:30:00", "US")
	if got != nil || src != QuoteTimeSourceUnknown {
		t.Fatalf("歧义本地时间必须 null/unknown: %v %s", got, src)
	}
}

// 缺失/非法输入全部诚实降级，绝不猜测。
func TestMissingOrInvalidInputsAreUnknown(t *testing.T) {
	cases := []struct {
		name       string
		ts         float64
		updateTime string
		market     string
	}{
		{"全缺失", 0, "", "US"},
		{"垃圾字符串", 0, "not a time", "US"},
		{"未知市场", 0, "2026-01-15 10:30:00", "SG"},
		{"NaN timestamp 且无字符串", math.NaN(), "", "US"},
		{"Inf timestamp 且无字符串", math.Inf(1), "", "US"},
		{"负 timestamp 且无字符串", -1, "", "US"},
	}
	for _, c := range cases {
		if got, src := ParseQuoteTime(c.ts, c.updateTime, c.market); got != nil || src != QuoteTimeSourceUnknown {
			t.Errorf("%s: 应为 null/unknown，got %v %s", c.name, got, src)
		}
	}
}

// 验收条款（复审 5075117679 finding 2）：非零但非法的 timestamp 表示
// 券商时间数据本身不可信——直接 null/unknown，**绝不回退** updateTime
// （同源字符串不是可信替代证据）。只有缺失（0）才允许回退。
func TestInvalidNonzeroTimestampNeverFallsBack(t *testing.T) {
	valid := "2026-01-15 10:30:00"
	for _, ts := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1, 1e300, 253402300800} {
		if got, src := ParseQuoteTime(ts, valid, "US"); got != nil || src != QuoteTimeSourceUnknown {
			t.Errorf("非法 timestamp %v 不得回退字符串路径: %v %s", ts, got, src)
		}
	}
	// 缺失（0）：回退路径照常工作
	got, src := ParseQuoteTime(0, valid, "US")
	if src != QuoteTimeSourceBroker || got == nil {
		t.Fatalf("缺失 timestamp 应回退解析 updateTime: %v %s", got, src)
	}
}

// 验收条款（review 5073864346 finding 4）：可接受的 timestamp 上边界为
// RFC3339/JSON 可编码范围，绝不进入实现相关的 float→int 转换。
func TestTimestampBoundary(t *testing.T) {
	// 上边界本身合法（9999-12-31T23:59:59Z）
	got, src := ParseQuoteTime(253402300799, "", "US")
	if src != QuoteTimeSourceBroker || got == nil || got.Year() != 9999 {
		t.Fatalf("上边界应可接受: %v %s", got, src)
	}
	if _, err := got.MarshalJSON(); err != nil {
		t.Errorf("边界时间必须可 JSON 编码: %v", err)
	}
	// 刚越界一秒：unknown
	if got, src := ParseQuoteTime(253402300800, "", "US"); got != nil || src != QuoteTimeSourceUnknown {
		t.Errorf("越界一秒应为 unknown: %v %s", got, src)
	}
}
