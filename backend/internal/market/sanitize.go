package market

import (
	"encoding/json"
	"html"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var (
	usTickerRe = regexp.MustCompile(`^[A-Z]{1,5}(\.[A-Z])?$`)
	htmlTagRe  = regexp.MustCompile(`<[^>]*>`)
)

// ValidateUSTicker 校验并提取合法公开美股代码（仅接受 US.<TICKER> 形态）。
// 任何非美股、含路径穿越或非法字符的代码一律拒绝，绝不拼入外网 URL。
func ValidateUSTicker(code string) (ticker string, ok bool) {
	code = strings.TrimSpace(code)
	if !strings.HasPrefix(code, "US.") {
		return "", false
	}
	tk := code[3:]
	if !usTickerRe.MatchString(tk) {
		return "", false
	}
	return tk, true
}

// SanitizeExternalText 清洗外部不可信文本（新闻标题、媒体名、SEC 描述）：
//  1. 解码常见 HTML/XML 实体并剥离 <...> 标签；
//  2. 移除 ASCII/Unicode 控制字符与零宽/双向文本控制符（防隐藏注入）；
//  3. 换行/制表/连续空白折叠为单个空格；
//  4. 按 rune 长度硬截断至 maxRunes。
func SanitizeExternalText(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 {
		return ""
	}
	// 先去标签再解码实体再二次去标签，防双重编码绕过（如 &lt;script&gt;）
	cleaned := htmlTagRe.ReplaceAllString(s, " ")
	cleaned = html.UnescapeString(cleaned)
	cleaned = htmlTagRe.ReplaceAllString(cleaned, " ")

	var b strings.Builder
	b.Grow(len(cleaned))
	prevSpace := true
	for _, r := range cleaned {
		if isInvisibleOrControl(r) {
			if r == '\n' || r == '\r' || r == '\t' {
				if !prevSpace {
					b.WriteByte(' ')
					prevSpace = true
				}
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	out := strings.TrimSpace(b.String())
	runes := []rune(out)
	if len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes]))
	}
	return out
}

func isInvisibleOrControl(r rune) bool {
	if unicode.IsControl(r) {
		return true
	}
	// 零宽字符、BOM、双向文本覆盖（Bidi override）
	if (r >= 0x200B && r <= 0x200F) ||
		(r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2060 && r <= 0x206F) ||
		r == 0xFEFF {
		return true
	}
	return false
}

// TrimSnapshotToByteLimit 保证最终 MarketSnapshot 序列化后的 UTF-8 字节数严格不超过 maxBytes
// （默认 128 KiB）。超限时先定向降级异常膨胀的标量子源（防单个畸形源挤掉正常新闻/SEC/财报），
// 再依次裁剪新闻 → SEC → 财报 → 元数据列表 → 按体积降序降级剩余大源，绝不静默返回超限快照。
func TrimSnapshotToByteLimit(snap *Snapshot, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxSnapshotBytes
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	if len(raw) <= maxBytes {
		return raw, nil
	}

	sectionBytes := func(v any) int {
		b, e := json.Marshal(v)
		if e != nil {
			return 0
		}
		return len(b)
	}
	degradeTreasury := func() {
		snap.Treasury = TreasurySection{
			Status:      StatusUnavailable,
			Reason:      ReasonSizeLimit,
			Source:      snap.Treasury.Source,
			Unit:        snap.Treasury.Unit,
			RetrievedAt: snap.Treasury.RetrievedAt,
		}
	}
	degradeVIX := func() {
		snap.VIX = VIXSection{
			Status:      StatusUnavailable,
			Reason:      ReasonSizeLimit,
			Source:      snap.VIX.Source,
			RetrievedAt: snap.VIX.RetrievedAt,
		}
	}
	degradeMacroCredit := func() {
		if snap.MacroCredit == nil {
			return
		}
		snap.MacroCredit = &MacroCreditSection{
			Status:      StatusUnavailable,
			Reason:      ReasonSizeLimit,
			Source:      snap.MacroCredit.Source,
			Unit:        snap.MacroCredit.Unit,
			RetrievedAt: snap.MacroCredit.RetrievedAt,
		}
	}
	degradeBenchmarks := func() {
		snap.Benchmarks = BenchmarksSection{
			Status:      StatusUnavailable,
			Reason:      ReasonSizeLimit,
			Source:      snap.Benchmarks.Source,
			RetrievedAt: snap.Benchmarks.RetrievedAt,
			Items:       []BenchmarkItem{},
		}
	}
	degradeHoldingsQuant := func() {
		if snap.HoldingsQuant == nil {
			return
		}
		snap.HoldingsQuant = &HoldingsQuantSection{
			Status:        StatusUnavailable,
			Reason:        ReasonSizeLimit,
			Source:        snap.HoldingsQuant.Source,
			ReturnBasis:   snap.HoldingsQuant.ReturnBasis,
			BenchmarkCode: snap.HoldingsQuant.BenchmarkCode,
			RetrievedAt:   snap.HoldingsQuant.RetrievedAt,
			QueriedCodes:  []string{},
			OmittedCodes:  []string{},
			FailedCodes:   []string{},
			Items:         []HoldingQuantItem{},
		}
	}
	degradeFundamentals := func() {
		if snap.Fundamentals == nil {
			return
		}
		snap.Fundamentals = &FundamentalsSection{
			Status:       StatusUnavailable,
			Reason:       ReasonSizeLimit,
			Source:       snap.Fundamentals.Source,
			AsOf:         snap.Fundamentals.AsOf,
			RetrievedAt:  snap.Fundamentals.RetrievedAt,
			QueriedCodes: []string{},
			OmittedCodes: []string{},
			FailedCodes:  []string{},
			Items:        []FundamentalItem{},
		}
	}

	// 0. 定向隔离异常膨胀的标量/固定小源，避免先删光其他正常源仍无法满足上限
	const (
		maxHealthyTreasuryBytes    = 2048
		maxHealthyVIXBytes         = 2048
		maxHealthyMacroCreditBytes = 2048
		maxHealthyBenchmarksBytes  = 8192
	)
	if len(raw) > maxBytes && sectionBytes(snap.Treasury) > maxHealthyTreasuryBytes {
		degradeTreasury()
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > maxBytes && sectionBytes(snap.VIX) > maxHealthyVIXBytes {
		degradeVIX()
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > maxBytes && snap.MacroCredit != nil && sectionBytes(snap.MacroCredit) > maxHealthyMacroCreditBytes {
		degradeMacroCredit()
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > maxBytes && sectionBytes(snap.Benchmarks) > maxHealthyBenchmarksBytes {
		degradeBenchmarks()
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}

	// 1. 优先裁剪新闻条目
	for len(raw) > maxBytes && len(snap.News.Items) > 0 {
		snap.News.Items = snap.News.Items[:len(snap.News.Items)-1]
		snap.News.TruncatedCount++
		if snap.News.Status == StatusOK {
			snap.News.Status = StatusPartial
		}
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	// 2. 再裁剪 SEC 条目
	for len(raw) > maxBytes && len(snap.SECFilings.Items) > 0 {
		snap.SECFilings.Items = snap.SECFilings.Items[:len(snap.SECFilings.Items)-1]
		snap.SECFilings.TruncatedCount++
		if snap.SECFilings.Status == StatusOK {
			snap.SECFilings.Status = StatusPartial
		}
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	// 3. 再裁剪财报条目（兜底新闻/SEC 为空但财报超限的场景）
	for len(raw) > maxBytes && len(snap.EarningsCalendar.Items) > 0 {
		snap.EarningsCalendar.Items = snap.EarningsCalendar.Items[:len(snap.EarningsCalendar.Items)-1]
		snap.EarningsCalendar.TruncatedCount++
		if snap.EarningsCalendar.Status == StatusOK {
			snap.EarningsCalendar.Status = StatusPartial
		}
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	// 3b. 若仍超限，按末位权重从低到高依次裁剪基本面与定量条目
	for len(raw) > maxBytes && snap.Fundamentals != nil && len(snap.Fundamentals.Items) > 0 {
		snap.Fundamentals.Items = snap.Fundamentals.Items[:len(snap.Fundamentals.Items)-1]
		snap.Fundamentals.TruncatedCount++
		if snap.Fundamentals.Status == StatusOK {
			snap.Fundamentals.Status = StatusPartial
		}
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	for len(raw) > maxBytes && snap.HoldingsQuant != nil && len(snap.HoldingsQuant.Items) > 0 {
		snap.HoldingsQuant.Items = snap.HoldingsQuant.Items[:len(snap.HoldingsQuant.Items)-1]
		snap.HoldingsQuant.TruncatedCount++
		if snap.HoldingsQuant.Status == StatusOK {
			snap.HoldingsQuant.Status = StatusPartial
		}
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > maxBytes && snap.HoldingsQuant != nil && snap.HoldingsQuant.SPY != nil {
		snap.HoldingsQuant.SPY = nil
		if snap.HoldingsQuant.Status == StatusOK {
			snap.HoldingsQuant.Status = StatusPartial
		}
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	// 4. 若仍超限（例如极端多持仓导致 omitted/failed/queried 列表超大），缩减元数据列表并明确降级
	if len(raw) > maxBytes {
		trimStringSlice := func(sl *[]string, status *string, reason *string) bool {
			if len(*sl) == 0 {
				return false
			}
			half := len(*sl) / 2
			*sl = (*sl)[:half]
			if *status == StatusOK {
				*status = StatusPartial
			}
			if *reason == "" {
				*reason = ReasonSizeLimit
			}
			return true
		}
		for len(raw) > maxBytes {
			changed := false
			changed = trimStringSlice(&snap.News.OmittedCodes, &snap.News.Status, &snap.News.Reason) || changed
			changed = trimStringSlice(&snap.SECFilings.OmittedCodes, &snap.SECFilings.Status, &snap.SECFilings.Reason) || changed
			changed = trimStringSlice(&snap.EarningsCalendar.OmittedCodes, &snap.EarningsCalendar.Status, &snap.EarningsCalendar.Reason) || changed
			if snap.Fundamentals != nil {
				changed = trimStringSlice(&snap.Fundamentals.OmittedCodes, &snap.Fundamentals.Status, &snap.Fundamentals.Reason) || changed
			}
			if snap.HoldingsQuant != nil {
				changed = trimStringSlice(&snap.HoldingsQuant.OmittedCodes, &snap.HoldingsQuant.Status, &snap.HoldingsQuant.Reason) || changed
			}
			changed = trimStringSlice(&snap.News.FailedCodes, &snap.News.Status, &snap.News.Reason) || changed
			changed = trimStringSlice(&snap.SECFilings.FailedCodes, &snap.SECFilings.Status, &snap.SECFilings.Reason) || changed
			if snap.Fundamentals != nil {
				changed = trimStringSlice(&snap.Fundamentals.FailedCodes, &snap.Fundamentals.Status, &snap.Fundamentals.Reason) || changed
				changed = trimStringSlice(&snap.Fundamentals.WarmingUpCodes, &snap.Fundamentals.Status, &snap.Fundamentals.Reason) || changed
				changed = trimStringSlice(&snap.Fundamentals.PendingLagCodes, &snap.Fundamentals.Status, &snap.Fundamentals.Reason) || changed
			}
			if snap.HoldingsQuant != nil {
				changed = trimStringSlice(&snap.HoldingsQuant.FailedCodes, &snap.HoldingsQuant.Status, &snap.HoldingsQuant.Reason) || changed
			}
			changed = trimStringSlice(&snap.News.QueriedCodes, &snap.News.Status, &snap.News.Reason) || changed
			changed = trimStringSlice(&snap.SECFilings.QueriedCodes, &snap.SECFilings.Status, &snap.SECFilings.Reason) || changed
			if snap.Fundamentals != nil {
				changed = trimStringSlice(&snap.Fundamentals.QueriedCodes, &snap.Fundamentals.Status, &snap.Fundamentals.Reason) || changed
			}
			if snap.HoldingsQuant != nil {
				changed = trimStringSlice(&snap.HoldingsQuant.QueriedCodes, &snap.HoldingsQuant.Status, &snap.HoldingsQuant.Reason) || changed
			}
			changed = trimStringSlice(&snap.EarningsCalendar.FailedDates, &snap.EarningsCalendar.Status, &snap.EarningsCalendar.Reason) || changed
			changed = trimStringSlice(&snap.EarningsCalendar.QueriedDates, &snap.EarningsCalendar.Status, &snap.EarningsCalendar.Reason) || changed
			if !changed {
				break
			}
			raw, err = json.Marshal(snap)
			if err != nil {
				return nil, err
			}
		}
	}
	// 5. 最终兜底：按子源体积从大到小逐个定向降级，极端低限额下最后卸载可选 M4A 扩展节
	if len(raw) > maxBytes {
		type candidate struct {
			size int
			drop func()
		}
		cands := []candidate{
			{size: sectionBytes(snap.Fundamentals), drop: degradeFundamentals},
			{size: sectionBytes(snap.HoldingsQuant), drop: degradeHoldingsQuant},
			{size: sectionBytes(snap.Benchmarks), drop: degradeBenchmarks},
			{size: sectionBytes(snap.MacroCredit), drop: degradeMacroCredit},
			{size: sectionBytes(snap.Treasury), drop: degradeTreasury},
			{size: sectionBytes(snap.VIX), drop: degradeVIX},
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].size > cands[j].size })
		for _, cd := range cands {
			if len(raw) <= maxBytes {
				break
			}
			cd.drop()
			raw, err = json.Marshal(snap)
			if err != nil {
				return nil, err
			}
		}
	}
	for _, dropOpt := range []func(){
		func() { snap.Fundamentals = nil },
		func() { snap.HoldingsQuant = nil },
		func() { snap.MacroCredit = nil },
	} {
		if len(raw) <= maxBytes {
			break
		}
		dropOpt()
		raw, err = json.Marshal(snap)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > maxBytes {
		return raw, ErrResponseTooLarge
	}
	return raw, nil
}
