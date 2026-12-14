// Package money 实现金额与数量的定点整数表示。
//
// 设计依据 BRIEF-20260827 §2 精度模型（design-approved v5）：
//   - 内部与 SQLite 一律使用 int64 微单位（scale 1e-6），比较与运算在整数域完成，
//     规避 float64 的二进制误差（0.1+0.2 类问题对止损触发是实质风险）
//   - JSON 输入输出一律十进制字符串（如 "180.25"），禁科学计数法；
//     用户输入超过 6 位小数直接拒绝，绝不静默舍入
//   - 两类舍入必须区分（Codex 里程碑 1 复审澄清）：
//     (1) 浮点→定点转换舍入：全系统唯一入口是 OpenD adapter 的 FromFloat64
//     （round-half-even），处理的是外部数据的表示误差；
//     (2) 定点运算结果量化：Mul/Div 的结果按 1e-6 精度 half-even 量化，
//     这是定点算术的固有行为（确定、可测试），不是数据转换舍入。
//     两者都有测试锁定
//   - 乘法中间值先放大 1e12，用 128 位中间值（math/bits）做带溢出检查的运算，
//     溢出返回错误而非静默回绕
package money

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"regexp"
	"strconv"
	"strings"
)

// Scale 每 1 个单位对应的微单位数（1e-6 精度）。
const Scale = 1_000_000

// Micros 定点数：以微单位（1/Scale）计的金额或数量。
type Micros int64

var (
	ErrInvalidFormat   = errors.New("money: 无效的十进制格式（仅接受如 \"180.25\" 的十进制字符串，禁科学计数法）")
	ErrTooManyDecimals = errors.New("money: 小数位超过 6 位（不做静默舍入，请修正输入）")
	ErrOutOfRange      = errors.New("money: 数值超出 int64 微单位可表示范围")
	ErrNotFinite       = errors.New("money: 拒绝 NaN/Inf 等非有限值")
	ErrOverflow        = errors.New("money: 运算中间值或结果溢出")
	ErrDivByZero       = errors.New("money: 除数为零")
)

// 仅接受：可选负号 + 整数部分 + 可选小数部分。禁空串、禁 ".5"、禁 "5."、禁指数。
var decimalRe = regexp.MustCompile(`^(-?)([0-9]+)(?:\.([0-9]+))?$`)

// ParseDecimal 严格解析十进制字符串为 Micros。
// 超过 6 位小数返回 ErrTooManyDecimals（不舍入）；格式非法返回 ErrInvalidFormat。
func ParseDecimal(s string) (Micros, error) {
	m := decimalRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%w: %q", ErrInvalidFormat, s)
	}
	neg, intStr, fracStr := m[1] == "-", m[2], m[3]
	if len(fracStr) > 6 {
		return 0, fmt.Errorf("%w: %q", ErrTooManyDecimals, s)
	}
	intPart, err := strconv.ParseUint(intStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q", ErrOutOfRange, s)
	}
	frac, _ := strconv.ParseUint(fracStr+strings.Repeat("0", 6-len(fracStr)), 10, 64) // ≤999999，不会失败

	// total = intPart*Scale + frac，全程带溢出检查
	hi, lo := bits.Mul64(intPart, Scale)
	if hi != 0 {
		return 0, fmt.Errorf("%w: %q", ErrOutOfRange, s)
	}
	total, carry := bits.Add64(lo, frac, 0)
	if carry != 0 {
		return 0, fmt.Errorf("%w: %q", ErrOutOfRange, s)
	}
	return fromMagnitude(total, neg, s)
}

// fromMagnitude 把 uint64 幅值 + 符号安全转换为 Micros。
func fromMagnitude(mag uint64, neg bool, src string) (Micros, error) {
	if neg {
		if mag > 1<<63 {
			return 0, fmt.Errorf("%w: %q", ErrOutOfRange, src)
		}
		return Micros(-int64(mag-1)) - 1, nil // 避免 mag==1<<63 时 int64(mag) 未定义幅值
	}
	if mag > math.MaxInt64 {
		return 0, fmt.Errorf("%w: %q", ErrOutOfRange, src)
	}
	return Micros(mag), nil
}

// String 输出规范十进制字符串（去除小数尾零；整数不带小数点）。
func (m Micros) String() string {
	// 取幅值：m == MinInt64 时 -m 回绕为自身，uint64(-m) 恰为 1<<63，幅值正确
	u := uint64(m)
	sign := ""
	if m < 0 {
		u = uint64(-m)
		sign = "-"
	}
	intPart, frac := u/Scale, u%Scale
	if frac == 0 {
		return sign + strconv.FormatUint(intPart, 10)
	}
	fs := strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	return sign + strconv.FormatUint(intPart, 10) + "." + fs
}

// FromFloat64 是全系统唯一的 float64→定点转换入口（OpenD adapter 边界专用）。
// 舍入前先拒绝非有限值与超范围值；舍入方式为 round-half-even（四舍六入五成双）。
func FromFloat64(f float64) (Micros, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, ErrNotFinite
	}
	scaled := f * Scale
	// float64 在 |x| ≥ 2^63 附近无法精确表示 int64 边界，保守拒绝
	if scaled >= math.MaxInt64 || scaled <= math.MinInt64 {
		return 0, ErrOutOfRange
	}
	return Micros(math.RoundToEven(scaled)), nil
}

// Mul 计算 a×b/Scale（如 数量×单价=市值），128 位中间值，微单位精度 half-even 舍入。
// 中间或最终溢出返回 ErrOverflow。
func Mul(a, b Micros) (Micros, error) {
	neg := (a < 0) != (b < 0)
	ua, ub := magnitude(a), magnitude(b)
	hi, lo := bits.Mul64(ua, ub)
	if hi >= Scale { // 商无法放入 64 位
		return 0, ErrOverflow
	}
	q, r := bits.Div64(hi, lo, Scale)
	// half-even：余数过半进位；恰半时向偶数舍入
	if r*2 > Scale || (r*2 == Scale && q%2 == 1) {
		var carry uint64
		q, carry = bits.Add64(q, 1, 0)
		if carry != 0 {
			return 0, ErrOverflow
		}
	}
	res, err := fromMagnitude(q, neg, "mul result")
	if err != nil {
		return 0, ErrOverflow
	}
	return res, nil
}

// Div 计算 a×Scale/b（如 盈亏÷成本=收益率），128 位中间值，微单位精度
// half-even 舍入。b 为零返回 ErrDivByZero；中间或最终溢出返回 ErrOverflow。
func Div(a, b Micros) (Micros, error) {
	if b == 0 {
		return 0, ErrDivByZero
	}
	neg := (a < 0) != (b < 0)
	ua, ub := magnitude(a), magnitude(b)
	hi, lo := bits.Mul64(ua, Scale)
	if hi >= ub { // 商无法放入 64 位
		return 0, ErrOverflow
	}
	q, r := bits.Div64(hi, lo, ub)
	if r*2 > ub || (r*2 == ub && q%2 == 1) {
		var carry uint64
		q, carry = bits.Add64(q, 1, 0)
		if carry != 0 {
			return 0, ErrOverflow
		}
	}
	res, err := fromMagnitude(q, neg, "div result")
	if err != nil {
		return 0, ErrOverflow
	}
	return res, nil
}

// Add 带溢出检查的加法。
func Add(a, b Micros) (Micros, error) {
	s := int64(a) + int64(b)
	// 同号相加变号即溢出
	if (a > 0 && b > 0 && s < 0) || (a < 0 && b < 0 && s >= 0) {
		return 0, ErrOverflow
	}
	return Micros(s), nil
}

// Sub 带溢出检查的减法。
func Sub(a, b Micros) (Micros, error) {
	if b == math.MinInt64 {
		if a >= 0 {
			return 0, ErrOverflow
		}
		return a - Micros(b), nil
	}
	return Add(a, -b)
}

func magnitude(m Micros) uint64 {
	if m < 0 {
		return uint64(-m) // MinInt64 回绕后恰为 1<<63，幅值正确
	}
	return uint64(m)
}

// MarshalJSON 输出 JSON 十进制字符串（canonical JSON 契约）。
func (m Micros) MarshalJSON() ([]byte, error) {
	return []byte(`"` + m.String() + `"`), nil
}

// UnmarshalJSON 只接受十进制字符串；裸 number 一律拒绝（契约要求显式字符串）。
func (m *Micros) UnmarshalJSON(data []byte) error {
	s := string(data)
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return fmt.Errorf("%w: 金额/数量字段必须是十进制字符串，收到 %s", ErrInvalidFormat, s)
	}
	v, err := ParseDecimal(s[1 : len(s)-1])
	if err != nil {
		return err
	}
	*m = v
	return nil
}
