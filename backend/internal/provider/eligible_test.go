package provider

import "testing"

// 验收条款（2026-09-01 真实 OpenD 验收阻塞的修复）：资格判定精确接受
// STOCK 与 STOCK_AND_OPTION（美股保证金模拟账户实测为后者），其余
// 类型与未知值一律 fail-closed。
func TestEligibleUSSimStock(t *testing.T) {
	us := []string{"US"}
	cases := []struct {
		name             string
		env, status, sim string
		auth             []string
		want             bool
	}{
		{"STOCK 合格", "SIMULATE", "ACTIVE", "STOCK", us, true},
		{"STOCK_AND_OPTION 合格（真实美股保证金模拟账户）", "SIMULATE", "ACTIVE", "STOCK_AND_OPTION", us, true},
		{"OPTION 拒绝", "SIMULATE", "ACTIVE", "OPTION", us, false},
		{"FUTURES 拒绝", "SIMULATE", "ACTIVE", "FUTURES", us, false},
		{"空类型拒绝（未知线路值不得宽泛放行）", "SIMULATE", "ACTIVE", "", us, false},
		{"未来未知类型拒绝", "SIMULATE", "ACTIVE", "SIM_9", us, false},
		{"实盘拒绝", "REAL", "ACTIVE", "STOCK", us, false},
		{"禁用拒绝", "SIMULATE", "DISABLED", "STOCK_AND_OPTION", us, false},
		{"无 US 权限拒绝", "SIMULATE", "ACTIVE", "STOCK", []string{"HK"}, false},
		{"多市场含 US 合格", "SIMULATE", "ACTIVE", "STOCK_AND_OPTION", []string{"HK", "US"}, true},
		{"空权限拒绝", "SIMULATE", "ACTIVE", "STOCK", nil, false},
	}
	for _, c := range cases {
		if got := EligibleUSSimStock(c.env, c.status, c.sim, c.auth); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
