// researchprobe 是 Issue #8 一次性只读 OpenD 结构采样。
// 不 unlock、不下单、不 Qot_Sub、不改生产 Broker 映射。
// stdout 只打结构；精确数值只写入 gitignored backend/data/validate/。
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

	"github.com/futuopen/ftapi4go/pb/trdcommon"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:11111", "OpenD 地址（仅 loopback IP 字面量）")
	account := flag.String("account", "", "显式 REAL 账户号；多个合格候选时必填")
	privateRoot := flag.String("private-root", "", "仓库根目录；设置后明细写入 backend/data/validate/research-probe-detail.json")
	marketCodes := flag.String("market-codes", "", "只读静态资料和快照，逗号分隔，最多10只；不读取账户")
	flag.Parse()
	if *marketCodes != "" {
		if err := runMarket(*addr, *privateRoot, strings.Split(*marketCodes, ",")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(*addr, *account, *privateRoot); err != nil {
		fmt.Fprintf(os.Stderr, "\nresearchprobe FAILED: %v\n", err)
		os.Exit(1)
	}
}

func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("非法地址 %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("仅允许 IP 字面量（拒绝主机名 %q）", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("仅允许 loopback，拒绝 %q", addr)
	}
	return nil
}

func redact(id string) string {
	if len(id) <= 4 {
		return "****"
	}
	return id[:2] + strings.Repeat("*", len(id)-4) + id[len(id)-2:]
}

func privateDetailPath(repoRoot string) (string, error) {
	if repoRoot == "" {
		return "", nil
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", err
	}
	ignore, err := os.ReadFile(filepath.Join(resolvedRoot, ".gitignore"))
	if err != nil {
		return "", fmt.Errorf("读取 .gitignore 失败: %w", err)
	}
	ignored := false
	for _, line := range strings.Split(strings.ReplaceAll(string(ignore), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "backend/data/" {
			ignored = true
			break
		}
	}
	if !ignored {
		return "", fmt.Errorf("拒绝写入：.gitignore 未声明 backend/data/")
	}
	expectedDir := filepath.Join(resolvedRoot, "backend", "data", "validate")
	if err := os.MkdirAll(expectedDir, 0o700); err != nil {
		return "", err
	}
	resolvedDir, err := filepath.EvalSymlinks(expectedDir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(expectedDir, resolvedDir)
	if err != nil || rel != "." {
		return "", fmt.Errorf("backend/data/validate 被目录链接重定向")
	}
	return filepath.Join(resolvedDir, "research-probe-detail.json"), nil
}

type privateFile struct {
	GeneratedAt    time.Time                  `json:"generated_at"`
	ChosenRedacted string                     `json:"chosen_id_redacted"`
	FundsUSD       *opend.PrivateFundsNums    `json:"funds_usd_request"`
	FundsEvidence  opend.FundsProbe           `json:"funds_evidence"`
	Positions      []opend.PrivatePositionRow `json:"positions"`
}

func run(addr, requested, privateRoot string) error {
	if err := requireLoopback(addr); err != nil {
		return err
	}
	detail, err := privateDetailPath(privateRoot)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cli, err := opend.Dial(ctx, addr, log)
	if err != nil {
		return fmt.Errorf("OpenD 连接失败: %w", err)
	}
	defer cli.Close()

	fmt.Printf("### researchprobe 只读结构采样（%s UTC）\n\n", time.Now().UTC().Format("2006-01-02 15:04"))
	fmt.Println("- 未调用 unlock / place_order / Qot_Sub；未改生产 Broker")

	st, err := cli.GetGlobalState(ctx)
	if err != nil {
		return fmt.Errorf("GetGlobalState: %w", err)
	}
	fmt.Printf("- GlobalState: qot_logined=%v trd_logined=%v server_ver=%d market_us=%d\n",
		st.QotLogined, st.TrdLogined, st.ServerVer, st.MarketUS)

	accts, err := cli.Accounts(ctx)
	if err != nil {
		return fmt.Errorf("Trd_GetAccList: %w", err)
	}
	fmt.Printf("- Trd_GetAccList: %d 个账户\n", len(accts))
	var realUS, simUS []provider.Account
	for _, a := range accts {
		okR := opend.EligibleResearchREALUS(a)
		okS := provider.EligibleUSSimStock(a.TrdEnv, a.AccStatus, a.SimAccType, a.TrdMarketAuth)
		fmt.Printf("  - id=%s env=%s type=%s sim=%s auth=%v status=%s research_real_us=%v phase2_sim=%v\n",
			redact(a.AccountID), a.TrdEnv, a.AccType, a.SimAccType, a.TrdMarketAuth, a.AccStatus, okR, okS)
		if okR {
			realUS = append(realUS, a)
		}
		if okS {
			simUS = append(simUS, a)
		}
	}
	fmt.Printf("- 合格 REAL+US: %d；Phase2 SIMULATE+US: %d（采样不回退模拟）\n", len(realUS), len(simUS))

	chosen, err := selectResearch(realUS, requested)
	if err != nil {
		return err
	}
	fmt.Printf("- 选定研究账户: %s env=%s type=%s\n", redact(chosen.AccountID), chosen.TrdEnv, chosen.AccType)

	// 研究采样默认显式请求 USD；不再把省略 currency 当作默认币种。
	usd := int32(trdcommon.Currency_Currency_USD)
	usdP, usdPriv, err := cli.ProbeGetFunds(ctx, chosen.AccountID, chosen.TrdEnv, &usd)
	if err != nil {
		return fmt.Errorf("USD GetFunds: %w", err)
	}
	if !usdP.CurrencyPresent || usdP.CurrencyEnum != usd || usdPriv == nil {
		return fmt.Errorf("USD funds response currency missing or mismatched")
	}
	printFunds("默认 USD（显式 C2S.currency=USD）", usdP)
	posRows, posPriv, posAt, err := cli.ProbeGetPositions(ctx, chosen.AccountID, chosen.TrdEnv)
	if err != nil {
		return fmt.Errorf("GetPositionList: %w", err)
	}
	fmt.Printf("- Trd_GetPositionList retrieved_at=%s n=%d\n", posAt.Format(time.RFC3339), len(posRows))
	shapes := map[opend.CodeShape]int{}
	match, mismatch, other := 0, 0, 0
	for _, r := range posRows {
		shapes[r.CodeShape]++
		switch r.ValVsQtyPrice {
		case "within_tolerance":
			match++
		case "mismatch":
			mismatch++
		default:
			other++
		}
		fmt.Printf("  - shape=%s len=%d digit=%v space=%v secMarket=%d ccy_present=%v ccy=%s side=%d cost=%v val_vs_qty_price=%s\n",
			r.CodeShape, r.CodeLen, r.CodeHasDigit, r.CodeHasSpace, r.SecMarket, r.CurrencyPresent, r.CurrencyName, r.PositionSide, r.CostPresent, r.ValVsQtyPrice)
	}
	fmt.Printf("- 代码形态计数: %v；val 核对 within=%d mismatch=%d other=%d（形态≠类型证明）\n", shapes, match, mismatch, other)

	fundsAt := usdP.RetrievedAt
	fundsAtLabel := "USD"
	skew := time.Duration(0)
	if !fundsAt.IsZero() && !posAt.IsZero() {
		skew = posAt.Sub(fundsAt)
		if skew < 0 {
			skew = -skew
		}
	}
	fmt.Printf("- %s 资金与持仓读取差: %s（设计门 30s 配对参考）\n", fundsAtLabel, skew)

	if detail != "" {
		raw, err := json.MarshalIndent(privateFile{
			GeneratedAt:    time.Now().UTC(),
			ChosenRedacted: redact(chosen.AccountID),
			FundsUSD:       usdPriv,
			FundsEvidence:  usdP,
			Positions:      posPriv,
		}, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(detail, raw, 0o600); err != nil {
			return err
		}
		fmt.Println("- 含数值的明细已写入 gitignored backend/data/validate/research-probe-detail.json")
	}
	fmt.Println("\n**researchprobe 完成**：只读；无订阅；无解锁。")
	return nil
}

func printFunds(label string, p opend.FundsProbe) {
	fmt.Printf("- GetFunds %s retrieved_at=%s nil=%v ccy_present=%v enum=%d name=%s cashInfo=%v marketInfo=%v header_market=%d power=%v total=%v cash=%v mv=%v\n",
		label, p.RetrievedAt.Format(time.RFC3339), p.FundsMessageNil, p.CurrencyPresent, p.CurrencyEnum, p.CurrencyName,
		p.CashInfoCurrencies, p.MarketInfoMarkets, p.RespHeaderMarket,
		p.HasPower, p.HasTotalAssets, p.HasCash, p.HasMarketVal)
}

func selectResearch(elig []provider.Account, requested string) (*provider.Account, error) {
	if requested != "" {
		for i := range elig {
			if elig[i].AccountID == requested {
				return &elig[i], nil
			}
		}
		return nil, fmt.Errorf("指定账户 %s 不在合格 REAL+US 集合（n=%d），不回退模拟", redact(requested), len(elig))
	}
	switch len(elig) {
	case 0:
		return nil, fmt.Errorf("没有合格 REAL+ACTIVE+US 证券账户；不回退模拟")
	case 1:
		return &elig[0], nil
	default:
		ids := make([]string, len(elig))
		for i, a := range elig {
			ids[i] = redact(a.AccountID)
		}
		return nil, fmt.Errorf("存在 %d 个合格 REAL+US %v：请用 -account 指定（不默认第一项）", len(elig), ids)
	}
}
