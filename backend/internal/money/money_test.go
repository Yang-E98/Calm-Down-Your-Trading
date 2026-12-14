package money

import (
	"encoding/json"
	"math"
	"testing"
)

// 验收条款：证明 float64 会错、定点不错（BRIEF §8）。
func TestFloatErrorContrast(t *testing.T) {
	// 必须用运行时变量：Go 的常量表达式在编译期做任意精度运算，
	// 字面量 0.1+0.2 == 0.3 恒为真，暴露不出 float64 的误差
	x, y, z := 0.1, 0.2, 0.3
	if x+y == z {
		t.Fatal("前提失效：float64 的 0.1+0.2 竟然等于 0.3")
	}
	a, _ := ParseDecimal("0.1")
	b, _ := ParseDecimal("0.2")
	c, _ := ParseDecimal("0.3")
	sum, err := Add(a, b)
	if err != nil || sum != c {
		t.Fatalf("定点 0.1+0.2 应精确等于 0.3，got %v err %v", sum, err)
	}
}

func TestParseDecimal(t *testing.T) {
	cases := []struct {
		in      string
		want    Micros
		wantErr error
	}{
		{"180.25", 180_250_000, nil},
		{"0", 0, nil},
		{"0.000001", 1, nil},
		{"-0.000001", -1, nil},
		{"1", Scale, nil},
		{"-42.5", -42_500_000, nil},
		{"9223372036854.775807", math.MaxInt64, nil},
		{"-9223372036854.775808", math.MinInt64, nil},
		// 拒绝：超范围
		{"9223372036854.775808", 0, ErrOutOfRange},
		{"-9223372036854.775809", 0, ErrOutOfRange},
		{"99999999999999999999", 0, ErrOutOfRange},
		// 拒绝：>6 位小数（不舍入）
		{"1.0000001", 0, ErrTooManyDecimals},
		{"0.1234567", 0, ErrTooManyDecimals},
		// 拒绝：非法格式
		{"", 0, ErrInvalidFormat},
		{"1e6", 0, ErrInvalidFormat},
		{"1E6", 0, ErrInvalidFormat},
		{"NaN", 0, ErrInvalidFormat},
		{"Inf", 0, ErrInvalidFormat},
		{"+1", 0, ErrInvalidFormat},
		{".5", 0, ErrInvalidFormat},
		{"5.", 0, ErrInvalidFormat},
		{"1,000", 0, ErrInvalidFormat},
		{"0x10", 0, ErrInvalidFormat},
		{" 1", 0, ErrInvalidFormat},
	}
	for _, c := range cases {
		got, err := ParseDecimal(c.in)
		if c.wantErr != nil {
			if err == nil || !errorsIs(err, c.wantErr) {
				t.Errorf("ParseDecimal(%q) 应返回 %v，got val=%v err=%v", c.in, c.wantErr, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("ParseDecimal(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
}

func errorsIs(err, target error) bool {
	for e := err; e != nil; {
		if e == target {
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// JSON 字符串往返无损（验收条款）。
func TestJSONRoundTrip(t *testing.T) {
	for _, s := range []string{"180.25", "0", "-42.5", "0.000001", "9223372036854.775807", "-9223372036854.775808", "100"} {
		v, err := ParseDecimal(s)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %q: %v", s, err)
		}
		var back Micros
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		if back != v {
			t.Errorf("round trip %q: %v -> %s -> %v", s, v, raw, back)
		}
	}
	// 裸 number 必须被拒绝
	var m Micros
	if err := json.Unmarshal([]byte(`180.25`), &m); err == nil {
		t.Error("裸 JSON number 应被拒绝")
	}
}

func TestString(t *testing.T) {
	cases := map[Micros]string{
		180_250_000:   "180.25",
		0:             "0",
		1:             "0.000001",
		-1:            "-0.000001",
		Scale:         "1",
		-42_500_000:   "-42.5",
		math.MinInt64: "-9223372036854.775808",
		math.MaxInt64: "9223372036854.775807",
	}
	for in, want := range cases {
		if got := in.String(); got != want {
			t.Errorf("(%d).String() = %q, want %q", int64(in), got, want)
		}
	}
}

// adapter 边界：NaN/Inf/超范围拒绝 + half-even 舍入（验收条款）。
func TestFromFloat64(t *testing.T) {
	if _, err := FromFloat64(math.NaN()); err != ErrNotFinite {
		t.Error("NaN 应被拒绝")
	}
	if _, err := FromFloat64(math.Inf(1)); err != ErrNotFinite {
		t.Error("+Inf 应被拒绝")
	}
	if _, err := FromFloat64(math.Inf(-1)); err != ErrNotFinite {
		t.Error("-Inf 应被拒绝")
	}
	if _, err := FromFloat64(1e19); err != ErrOutOfRange {
		t.Error("1e19 应超范围")
	}
	if _, err := FromFloat64(-1e19); err != ErrOutOfRange {
		t.Error("-1e19 应超范围")
	}
	// half-even：x.5 微单位边界向偶数舍入
	// 2.5e-6 -> 2（偶）；3.5e-6 -> 4（偶）
	if v, _ := FromFloat64(2.5e-6); v != 2 {
		t.Errorf("2.5 micros 应 half-even 到 2，got %d", v)
	}
	if v, _ := FromFloat64(3.5e-6); v != 4 {
		t.Errorf("3.5 micros 应 half-even 到 4，got %d", v)
	}
	if v, _ := FromFloat64(180.25); v != 180_250_000 {
		t.Errorf("180.25 -> %d", v)
	}
}

// 中间溢出（验收条款）：最终值合法但朴素 int64 乘法必然溢出的用例。
func TestMulIntermediateOverflow(t *testing.T) {
	// price = $10,000 = 1e10 micros; qty = 100,000 股 = 1e11 micros
	// 朴素乘法 1e10*1e11 = 1e21 > MaxInt64(≈9.2e18) 溢出；
	// 真实市值 = 1e21/1e6 = 1e15 micros = $1e9，完全在 int64 范围内
	price := Micros(10_000 * Scale)
	qty := Micros(100_000 * Scale)
	got, err := Mul(price, qty)
	if err != nil {
		t.Fatalf("128 位中间值不应溢出: %v", err)
	}
	want := Micros(1_000_000_000 * Scale)
	if got != want {
		t.Errorf("Mul = %v, want %v", got, want)
	}
	// 负数一侧
	got2, err := Mul(-price, qty)
	if err != nil || got2 != -want {
		t.Errorf("Mul 负数 = %v, %v; want %v", got2, err, -want)
	}
}

func TestMulFinalOverflow(t *testing.T) {
	big := Micros(math.MaxInt64)
	if _, err := Mul(big, 2*Scale); err != ErrOverflow {
		t.Error("最终结果溢出应返回 ErrOverflow")
	}
	if _, err := Mul(big, big); err != ErrOverflow {
		t.Error("巨大中间值应返回 ErrOverflow")
	}
}

// tie-rounding：乘法微单位恰半余数向偶数舍入（验收条款）。
func TestMulTieRounding(t *testing.T) {
	// 0.000001 × 0.5 = 5e-13 单位 = 0.5 micros → half-even 到 0（偶）
	r1, err := Mul(1, Micros(Scale/2))
	if err != nil || r1 != 0 {
		t.Errorf("0.5 micros 应舍入到 0，got %v err %v", r1, err)
	}
	// 0.000003 × 0.5 = 1.5 micros → half-even 到 2（偶）
	r2, err := Mul(3, Micros(Scale/2))
	if err != nil || r2 != 2 {
		t.Errorf("1.5 micros 应舍入到 2，got %v err %v", r2, err)
	}
}

// 碎股：0.37 股 × $191.4523 的市值精确计算（验收条款）。
func TestFractionalShares(t *testing.T) {
	qty, _ := ParseDecimal("0.37")
	price, _ := ParseDecimal("191.4523")
	got, err := Mul(qty, price)
	if err != nil {
		t.Fatal(err)
	}
	// 0.37 × 191.4523 = 70.837351，恰在 1e-6 精度内无需舍入
	want, _ := ParseDecimal("70.837351")
	if got != want {
		t.Errorf("碎股市值 = %v, want %v", got, want)
	}
}

func TestDiv(t *testing.T) {
	// 收益率：盈亏 70.83 ÷ 成本 191.4523 = 0.369961...（1e-6 量化）
	pl, _ := ParseDecimal("70.83")
	cost, _ := ParseDecimal("191.4523")
	got, err := Div(pl, cost)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ParseDecimal("0.369962") // 0.3699616... half-even 到 1e-6
	if got != want {
		t.Errorf("Div = %v, want %v", got, want)
	}
	// 精确整除
	if v, err := Div(Micros(10*Scale), Micros(4*Scale)); err != nil || v != Micros(2_500_000) {
		t.Errorf("10/4 = %v, %v; want 2.5", v, err)
	}
	// 负数
	if v, err := Div(Micros(-10*Scale), Micros(4*Scale)); err != nil || v != Micros(-2_500_000) {
		t.Errorf("-10/4 = %v, %v", v, err)
	}
	// 除零
	if _, err := Div(Micros(Scale), 0); err != ErrDivByZero {
		t.Error("除零应返回 ErrDivByZero")
	}
	// 中间值合法但商超 64 位：MaxInt64 / 0.000001 → 溢出
	if _, err := Div(math.MaxInt64, 1); err != ErrOverflow {
		t.Error("巨大商应返回 ErrOverflow")
	}
	// tie：0.000001 / 2 = 0.5 micros → half-even 到 0
	if v, err := Div(1, Micros(2*Scale)); err != nil || v != 0 {
		t.Errorf("0.5 micros 商应舍入到 0，got %v err %v", v, err)
	}
	// tie：0.000003 / 2 = 1.5 micros → half-even 到 2
	if v, err := Div(3, Micros(2*Scale)); err != nil || v != 2 {
		t.Errorf("1.5 micros 商应舍入到 2，got %v err %v", v, err)
	}
}

func TestAddSubOverflow(t *testing.T) {
	if _, err := Add(math.MaxInt64, 1); err != ErrOverflow {
		t.Error("MaxInt64+1 应溢出")
	}
	if _, err := Add(math.MinInt64, -1); err != ErrOverflow {
		t.Error("MinInt64-1 应溢出")
	}
	if _, err := Sub(math.MaxInt64, math.MinInt64); err != ErrOverflow {
		t.Error("Max-Min 应溢出")
	}
	if v, err := Sub(-1, math.MinInt64); err != nil || v != math.MaxInt64 {
		t.Errorf("-1 - MinInt64 应等于 MaxInt64，got %v err %v", v, err)
	}
	if v, err := Add(Micros(1), Micros(2)); err != nil || v != 3 {
		t.Errorf("1+2=%v err %v", v, err)
	}
}
