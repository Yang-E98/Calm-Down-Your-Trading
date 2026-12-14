// opendcheck 是 Phase 1 的**只读**真实 OpenD 字段核对工具（Win11 验证门槛，
// BRIEF-20260827 §4：模拟环境 pb 字段语义必须用真实响应核对）。
//
// 只调用五个只读方法 + GetGlobalState：
//
//	Trd_GetAccList(2001) / Trd_GetPositionList(2102) / Trd_GetFunds(2101) /
//	Qot_Sub(3001) / Qot_GetBasicQot(3004)
//
// 安全与隐私边界（review 5c87a36 加固）：
//   - 本工具**不包含也永不添加**任何下单/解锁/改单调用（AGENTS §9 红线）；
//   - 仅接受 loopback **IP 字面量**的 OpenD 地址——拒绝一切主机名（含
//     localhost，主机名解析可能偏离被检查的字符串），与运行时监听白名单
//     的显式 IP 契约一致；
//   - stdout 是**可入库的形状证据**：只输出条数、多空分类、成本有效性、
//     报价时间来源等统计与 PASS/FAIL，绝不输出标的代码、名称、数量、
//     价格、余额；精确明细只能写入 -private-root 下固定的 gitignored 路径；
//   - 账户号一律脱敏（前 2 + 后 2 位）；
//   - 多合格账户且未指定 -account 时 fail-closed：不猜测、不查询持仓/资金。
//
// 退出码：0=全部调用成功，1=任一调用失败或选择歧义。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:11111", "OpenD 地址（仅允许 loopback IP 字面量，如 127.0.0.1:11111 / [::1]:11111）")
	account := flag.String("account", "", "指定账户号（存在多个合格账户时必填）")
	fallbackCode := flag.String("code", "US.AAPL", "无持仓时用于报价核对的标的")
	privateRoot := flag.String("private-root", "", "仓库根目录；设置后明细只写入 backend/data/validate/opendcheck-detail.json")
	flag.Parse()

	if err := run(*addr, *account, *fallbackCode, *privateRoot); err != nil {
		fmt.Fprintf(os.Stderr, "\nopendcheck FAILED: %v\n", err)
		os.Exit(1)
	}
}

// requireLoopback 只接受 loopback 的 **IP 字面量**。主机名（含 localhost）
// 一律拒绝：解析结果可能偏离被检查的字符串，与 server 监听白名单的
// 显式 IP 契约保持一致（Brief v5 fail-closed 语义）。
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("非法地址 %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("仅允许 IP 字面量（拒绝主机名 %q，包括 localhost）", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("仅允许 loopback 的 OpenD 地址，拒绝 %q", addr)
	}
	return nil
}

// redact 脱敏账户号：保留前 2 + 后 2 位。
func redact(id string) string {
	if len(id) <= 4 {
		return "****"
	}
	return id[:2] + strings.Repeat("*", len(id)-4) + id[len(id)-2:]
}

func isEligible(a provider.Account) bool {
	return provider.EligibleUSSimStock(a.TrdEnv, a.AccStatus, a.SimAccType, a.TrdMarketAuth)
}

// selectAccount 从完整账户列表中选定要核对的账户。fail-closed 语义
// （review finding 3）：
//   - 指定 -account 时，账户必须在合格集合内，否则报错；
//   - 未指定且恰好 1 个合格 → 选定；
//   - 未指定且 0 个合格 → 报错（五方法验收不能跳过持仓/资金后仍成功）；
//   - 未指定且多个合格 → 报错（绝不静默替用户选一个）。
func selectAccount(accts []provider.Account, requested string) (*provider.Account, error) {
	var elig []provider.Account
	for _, a := range accts {
		if isEligible(a) {
			elig = append(elig, a)
		}
	}
	if requested != "" {
		for i := range elig {
			if elig[i].AccountID == requested {
				return &elig[i], nil
			}
		}
		return nil, fmt.Errorf("指定账户 %s 不在合格账户集合中（合格数=%d）", redact(requested), len(elig))
	}
	switch len(elig) {
	case 0:
		return nil, fmt.Errorf("没有合格模拟账户（要求 SIMULATE+ACTIVE+US+STOCK）；无法完成持仓/资金核对")
	case 1:
		return &elig[0], nil
	default:
		ids := make([]string, len(elig))
		for i, a := range elig {
			ids[i] = redact(a.AccountID)
		}
		return nil, fmt.Errorf("存在 %d 个合格账户 %v：请用 -account 指定（fail-closed，不替用户猜测）", len(elig), ids)
	}
}

// ---- 形状证据（可入库；绝不含代码/名称/数量/价格/余额）----

func accountsShape(accts []provider.Account) []string {
	lines := make([]string, 0, len(accts))
	for _, a := range accts {
		lines = append(lines, fmt.Sprintf("  - id=%s env=%s type=%s sim=%s auth=%v status=%s eligible=%v",
			redact(a.AccountID), a.TrdEnv, a.AccType, a.SimAccType,
			a.TrdMarketAuth, a.AccStatus, isEligible(a)))
	}
	return lines
}

func positionsShape(ps []provider.Position) string {
	long, short, costPresent := 0, 0, 0
	for _, p := range ps {
		if p.Qty < 0 {
			short++
		} else {
			long++
		}
		if p.CostPrice != nil {
			costPresent++
		}
	}
	return fmt.Sprintf("%d 条持仓（LONG=%d SHORT=%d；cost 有效=%d/%d；数量/价格全部通过定点转换）",
		len(ps), long, short, costPresent, len(ps))
}

func quotesShape(qs []provider.Quote) string {
	broker, unknown := 0, 0
	for _, q := range qs {
		if q.QuoteTimeSource == provider.QuoteTimeSourceBroker {
			broker++
		} else {
			unknown++
		}
	}
	return fmt.Sprintf("%d 条报价（quote_time_source: broker=%d unknown=%d；价格全部通过定点转换）",
		len(qs), broker, unknown)
}

const fundsShapeLine = "total_assets/cash/market_val 三字段定点转换成功（数值仅写入明细文件）"

// detailPayload 是私有明细文件内容（仅限 gitignored 目录，本机自查用）。
type detailPayload struct {
	GeneratedAt time.Time           `json:"generated_at"`
	Accounts    []provider.Account  `json:"accounts"`
	Positions   []provider.Position `json:"positions,omitempty"`
	Funds       *provider.Funds     `json:"funds,omitempty"`
	Quotes      []provider.Quote    `json:"quotes,omitempty"`
}

// privateDetailPath 将明细目的地锁定为仓库内已声明 gitignore 的固定路径。
// 调用方不能传入文件名，因此不存在 .. 穿越或任意覆盖；同时拒绝把
// backend/data/validate 通过目录链接重定向到仓库外或其他受跟踪目录。
func privateDetailPath(repoRoot string) (string, error) {
	if repoRoot == "" {
		return "", nil
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", fmt.Errorf("解析仓库根目录失败: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("仓库根目录不可用: %w", err)
	}
	ignore, err := os.ReadFile(filepath.Join(resolvedRoot, ".gitignore"))
	if err != nil {
		return "", fmt.Errorf("读取仓库 .gitignore 失败: %w", err)
	}
	ignored := false
	for _, line := range strings.Split(strings.ReplaceAll(string(ignore), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "backend/data/" {
			ignored = true
			break
		}
	}
	if !ignored {
		return "", fmt.Errorf("拒绝写入明细：.gitignore 未声明 backend/data/")
	}

	expectedDir := filepath.Join(resolvedRoot, "backend", "data", "validate")
	if err := os.MkdirAll(expectedDir, 0o700); err != nil {
		return "", fmt.Errorf("创建私有明细目录失败: %w", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(expectedDir)
	if err != nil {
		return "", fmt.Errorf("解析私有明细目录失败: %w", err)
	}
	rel, err := filepath.Rel(expectedDir, resolvedDir)
	if err != nil || rel != "." {
		return "", fmt.Errorf("拒绝写入明细：backend/data/validate 被目录链接重定向")
	}
	return filepath.Join(resolvedDir, "opendcheck-detail.json"), nil
}

func run(addr, account, fallbackCode, privateRoot string) error {
	if err := requireLoopback(addr); err != nil {
		return err
	}
	detail, err := privateDetailPath(privateRoot)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cli, err := opend.Dial(ctx, addr, log)
	if err != nil {
		return fmt.Errorf("OpenD 连接失败（请确认 OpenD 已启动并登录）: %w", err)
	}
	defer cli.Close()

	payload := detailPayload{GeneratedAt: time.Now().UTC()}
	fmt.Printf("### opendcheck 只读字段核对（%s UTC）\n\n", payload.GeneratedAt.Format("2006-01-02 15:04"))

	// 0. GetGlobalState：登录态
	state, err := cli.GetGlobalState(ctx)
	if err != nil {
		return fmt.Errorf("GetGlobalState: %w", err)
	}
	fmt.Printf("- GlobalState: qot_logined=%v trd_logined=%v server_ver=%d\n",
		state.QotLogined, state.TrdLogined, state.ServerVer)

	// 1. Trd_GetAccList(2001)
	accts, err := cli.Accounts(ctx)
	if err != nil {
		return fmt.Errorf("Trd_GetAccList: %w", err)
	}
	payload.Accounts = accts
	fmt.Printf("- Trd_GetAccList: %d 个账户\n", len(accts))
	for _, l := range accountsShape(accts) {
		fmt.Println(l)
	}
	chosen, err := selectAccount(accts, account)
	if err != nil {
		return err
	}
	quoteCodes := []string{fallbackCode}
	if chosen != nil {
		fmt.Printf("- 选定账户: %s（%s）\n", redact(chosen.AccountID), chosen.TrdEnv)

		// 2. Trd_GetPositionList(2102)：side/qty 符号、可选 cost 的 nil 语义
		positions, err := cli.Positions(ctx, chosen.AccountID, chosen.TrdEnv)
		if err != nil {
			return fmt.Errorf("Trd_GetPositionList: %w", err)
		}
		payload.Positions = positions
		fmt.Printf("- Trd_GetPositionList: %s\n", positionsShape(positions))
		if len(positions) > 0 {
			quoteCodes = quoteCodes[:0]
			for _, p := range positions {
				quoteCodes = append(quoteCodes, p.Code)
			}
		}

		// 3. Trd_GetFunds(2101)
		funds, err := cli.Funds(ctx, chosen.AccountID, chosen.TrdEnv)
		if err != nil {
			return fmt.Errorf("Trd_GetFunds: %w", err)
		}
		payload.Funds = &funds
		fmt.Printf("- Trd_GetFunds: %s\n", fundsShapeLine)
	}

	// 4. Qot_Sub(3001) + 5. Qot_GetBasicQot(3004)：时间契约核对
	if err := cli.Subscribe(ctx, quoteCodes); err != nil {
		return fmt.Errorf("Qot_Sub(%d 个标的): %w", len(quoteCodes), err)
	}
	fmt.Printf("- Qot_Sub: 订阅 %d 个标的成功\n", len(quoteCodes))
	quotes, err := cli.BasicQuotes(ctx, quoteCodes)
	if err != nil {
		return fmt.Errorf("Qot_GetBasicQot: %w", err)
	}
	payload.Quotes = quotes
	fmt.Printf("- Qot_GetBasicQot: %s\n", quotesShape(quotes))

	if detail != "" {
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return fmt.Errorf("明细序列化失败: %w", err)
		}
		if err := os.WriteFile(detail, raw, 0o600); err != nil {
			return fmt.Errorf("明细写入失败: %w", err)
		}
		fmt.Println("- 完整明细（含精确数值）已写入 gitignored 私有目录")
	}

	fmt.Println("\n**opendcheck PASSED**：五个只读方法全部调用成功；未触碰任何下单接口。")
	return nil
}
