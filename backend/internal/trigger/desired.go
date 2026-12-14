package trigger

import "sort"

// FillDesired 先活跃规则（字典序），再持仓。max 为可订阅上限。
func FillDesired(ruleCodes, posCodes []string, max int) (want, overflow []string) {
	if max < 0 {
		max = 0
	}
	seen := make(map[string]struct{}, len(ruleCodes)+len(posCodes))
	var ordered []string
	appendUnique := func(in []string) {
		cp := append([]string(nil), in...)
		sort.Strings(cp)
		for _, c := range cp {
			if c == "" {
				continue
			}
			if _, ok := seen[c]; ok {
				continue
			}
			seen[c] = struct{}{}
			ordered = append(ordered, c)
		}
	}
	appendUnique(ruleCodes)
	appendUnique(posCodes)
	if len(ordered) <= max {
		return ordered, nil
	}
	return ordered[:max], ordered[max:]
}

func uniqueSorted(in []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, c := range in {
		if c == "" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// WouldExceedRuleCap 新建规则的独有代码是否会超过可订阅数。
func WouldExceedRuleCap(existingRuleCodes []string, newCode string, maxHold int) bool {
	if newCode == "" {
		return true
	}
	set := map[string]struct{}{}
	for _, c := range existingRuleCodes {
		if c != "" {
			set[c] = struct{}{}
		}
	}
	if _, ok := set[newCode]; ok {
		return false
	}
	return len(set)+1 > maxHold
}
