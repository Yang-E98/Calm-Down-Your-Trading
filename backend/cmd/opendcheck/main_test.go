package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// 验收条款（review finding 4）：仅接受 loopback IP 字面量；主机名（含
// localhost）与非 loopback 地址一律拒绝。
func TestRequireLoopback(t *testing.T) {
	ok := []string{"127.0.0.1:11111", "127.0.0.2:11111", "[::1]:11111"}
	for _, a := range ok {
		if err := requireLoopback(a); err != nil {
			t.Errorf("%s 应被接受: %v", a, err)
		}
	}
	bad := []string{
		"localhost:11111",   // 主机名：解析可能偏离被检查的字符串
		"example.com:11111", // 主机名
		"100.64.0.1:11111",  // Tailscale 网段也不行——OpenD 只许本机
		"0.0.0.0:11111",     // 非 loopback
		"[fd7a:115c:a1e0::1]:11111",
		"127.0.0.1", // 缺端口
		"",
	}
	for _, a := range bad {
		if err := requireLoopback(a); err == nil {
			t.Errorf("%s 应被拒绝", a)
		}
	}
}

func mkAcc(id, env, sim, status string, auth ...string) provider.Account {
	return provider.Account{AccountID: id, TrdEnv: env, SimAccType: sim,
		AccStatus: status, TrdMarketAuth: auth, AccType: "MARGIN"}
}

// 验收条款（review finding 3）：账户选择 fail-closed——零/一/多/指定
// 四种情形；指定账户必须在合格集合内。
func TestSelectAccount(t *testing.T) {
	e1 := mkAcc("11110001", "SIMULATE", "STOCK", "ACTIVE", "US")
	e2 := mkAcc("22220002", "SIMULATE", "STOCK", "ACTIVE", "US", "HK")
	noise := []provider.Account{
		mkAcc("33330003", "REAL", "", "ACTIVE", "US"),            // 实盘
		mkAcc("44440004", "SIMULATE", "OPTION", "ACTIVE", "US"),  // 期权
		mkAcc("55550005", "SIMULATE", "STOCK", "DISABLED", "US"), // 禁用
		mkAcc("66660006", "SIMULATE", "STOCK", "ACTIVE", "HK"),   // 无 US 权限
	}

	// 零合格：必须失败，不能跳过持仓/资金后宣称五方法验收通过
	if got, err := selectAccount(noise, ""); err == nil || got != nil {
		t.Errorf("零合格必须失败: %v %v", got, err)
	}
	// 一个合格：自动选定
	got, err := selectAccount(append(noise, e1), "")
	if err != nil || got == nil || got.AccountID != "11110001" {
		t.Errorf("唯一合格应自动选定: %v %v", got, err)
	}
	// STOCK_AND_OPTION（真实美股保证金模拟账户类型）同样合格
	sao := mkAcc("77770007", "SIMULATE", "STOCK_AND_OPTION", "ACTIVE", "US")
	got, err = selectAccount(append(noise, sao), "")
	if err != nil || got == nil || got.AccountID != "77770007" {
		t.Errorf("STOCK_AND_OPTION 应合格: %v %v", got, err)
	}
	// 多个合格 + 未指定：fail-closed
	if _, err := selectAccount([]provider.Account{e1, e2}, ""); err == nil {
		t.Error("多合格未指定必须报错，不得静默选择")
	}
	// 指定且在合格集合内：选定
	got, err = selectAccount([]provider.Account{e1, e2}, "22220002")
	if err != nil || got == nil || got.AccountID != "22220002" {
		t.Errorf("指定合格账户应被选定: %v %v", got, err)
	}
	// 指定但不合格/不存在：报错
	if _, err := selectAccount([]provider.Account{e1, e2}, "33330003"); err == nil {
		t.Error("指定不合格账户必须报错")
	}
	// 错误信息中的账户号必须脱敏
	_, err = selectAccount([]provider.Account{e1, e2}, "99998888")
	if err == nil || strings.Contains(err.Error(), "99998888") {
		t.Errorf("错误信息不得包含完整账户号: %v", err)
	}
}

func TestPrivateDetailPathIsFixedAndGitignored(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("backend/data/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := privateDetailPath(root)
	if err != nil {
		t.Fatal(err)
	}
	// 期望值必须与实现一致地先解析符号链接：macOS 的 TempDir 位于
	// /var → /private/var 符号链接之下，直接用未解析的 root 拼期望路径
	// 会产生仅限 macOS 的假失败（实现解析符号链接是正确的防重定向行为）
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolvedRoot, "backend", "data", "validate", "opendcheck-detail.json")
	if got != want {
		t.Fatalf("明细路径必须固定在 gitignored 目录: got=%q want=%q", got, want)
	}
}

func TestPrivateDetailPathRequiresIgnoreDeclaration(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.tmp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := privateDetailPath(root); err == nil {
		t.Fatal("未声明 backend/data/ 时必须拒绝写入私有明细")
	}
}

func mp(s string) money.Micros {
	v, err := money.ParseDecimal(s)
	if err != nil {
		panic(err)
	}
	return v
}

// 验收条款（review finding 1）：形状证据绝不泄漏持仓明细。用合成密值
// 构造持仓/资金/报价，断言任何密值都不出现在可入库输出中。
func TestShapeEvidenceNeverLeaksSecrets(t *testing.T) {
	secretCode, secretName := "US.SECRETXYZ", "SecretCo Inc"
	secretQty, secretCost, secretCur := "123456.789", "987.654321", "555.559999"
	cost := mp(secretCost)
	positions := []provider.Position{
		{Market: "US", Code: secretCode, Name: secretName,
			Qty: mp(secretQty), CostPrice: &cost, CurrentPrice: mp(secretCur), Currency: "USD"},
		{Market: "US", Code: "US.SECRET2", Name: "Hidden",
			Qty: -mp("42.5"), CostPrice: nil, CurrentPrice: mp("77.77"), Currency: "USD"},
	}
	quotes := []provider.Quote{
		{Code: secretCode, CurPrice: mp(secretCur), QuoteTimeSource: provider.QuoteTimeSourceBroker},
		{Code: "US.SECRET2", CurPrice: mp("77.77"), QuoteTimeSource: provider.QuoteTimeSourceUnknown},
	}
	accts := []provider.Account{mkAcc("88887777", "SIMULATE", "STOCK", "ACTIVE", "US")}

	commitSafe := positionsShape(positions) + "\n" + quotesShape(quotes) + "\n" +
		fundsShapeLine + "\n" + strings.Join(accountsShape(accts), "\n")

	for _, secret := range []string{
		secretCode, "SECRETXYZ", secretName, "SecretCo",
		secretQty, secretCost, secretCur, "123456", "987.65", "555.55",
		"SECRET2", "Hidden", "42.5", "77.77",
		"88887777", // 完整账户号也不得出现
	} {
		if strings.Contains(commitSafe, secret) {
			t.Errorf("可入库输出泄漏了密值 %q:\n%s", secret, commitSafe)
		}
	}
	// 形状统计本身必须正确
	if !strings.Contains(commitSafe, "LONG=1 SHORT=1") || !strings.Contains(commitSafe, "cost 有效=1/2") {
		t.Errorf("形状统计错误:\n%s", commitSafe)
	}
	if !strings.Contains(commitSafe, "broker=1 unknown=1") {
		t.Errorf("报价时间来源统计错误:\n%s", commitSafe)
	}
	if !strings.Contains(commitSafe, "88****77") {
		t.Errorf("账户号应以脱敏形式出现:\n%s", commitSafe)
	}
}

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"12345678": "12****78",
		"1234":     "****",
		"12":       "****",
		"":         "****",
	}
	for in, want := range cases {
		if got := redact(in); got != want {
			t.Errorf("redact(%q)=%q want %q", in, got, want)
		}
	}
}
