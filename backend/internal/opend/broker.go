package opend

// Client 对 provider.Broker 的实现：账户、持仓、资金与基础报价。
// 全部只读查询；本包在 Phase 4 之前绝不出现任何下单调用（安全红线）。

import (
	"context"
	"fmt"
	"strconv"

	"github.com/futuopen/ftapi4go/pb/getuserinfo"
	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetbasicqot"
	"github.com/futuopen/ftapi4go/pb/qotgetsubinfo"
	"github.com/futuopen/ftapi4go/pb/qotsub"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"github.com/futuopen/ftapi4go/pb/trdgetacclist"
	"github.com/futuopen/ftapi4go/pb/trdgetfunds"
	"github.com/futuopen/ftapi4go/pb/trdgetpositionlist"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// 编译期断言：Client 实现完整的券商数据面。
var _ provider.Broker = (*Client)(nil)

// Accounts 调用 Trd_GetAccList(2001) 返回全部交易账户。
// 返回 nil error 即表示响应完整成功（目录整表替换的前提）。
func (c *Client) Accounts(ctx context.Context) ([]provider.Account, error) {
	req := &trdgetacclist.Request{C2S: &trdgetacclist.C2S{
		UserID:                proto.Uint64(c.LoginUserID),
		TrdCategory:           proto.Int32(int32(trdcommon.TrdCategory_TrdCategory_Security)),
		NeedGeneralSecAccount: proto.Bool(true),
	}}
	resp := &trdgetacclist.Response{}
	if err := c.call(ctx, ProtoIDTrdGetAccList, req, resp); err != nil {
		return nil, err
	}
	if resp.GetRetType() != retTypeOK {
		return nil, fmt.Errorf("opend: Trd_GetAccList failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	list := resp.GetS2C().GetAccList()
	out := make([]provider.Account, 0, len(list))
	for _, a := range list {
		out = append(out, accountFromPB(a))
	}
	return out, nil
}

// tradeHeader 构造交易请求头。accountID 是十进制字符串形式的账户号。
func tradeHeader(accountID, trdEnv string) (*trdcommon.TrdHeader, error) {
	accID, err := strconv.ParseUint(accountID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("opend: 非法账户 ID %q: %w", accountID, err)
	}
	env, err := trdEnvEnum(trdEnv)
	if err != nil {
		return nil, err
	}
	return &trdcommon.TrdHeader{
		TrdEnv:    proto.Int32(env),
		AccID:     proto.Uint64(accID),
		TrdMarket: proto.Int32(int32(trdcommon.TrdMarket_TrdMarket_US)), // Phase 1 仅美股
	}, nil
}

// Positions 调用 Trd_GetPositionList(2102) 返回美股持仓。
// 批次内任一标的定点转换失败即整批返回错误（部分失败语义）。
func (c *Client) Positions(ctx context.Context, accountID, trdEnv string) ([]provider.Position, error) {
	header, err := tradeHeader(accountID, trdEnv)
	if err != nil {
		return nil, err
	}
	req := &trdgetpositionlist.Request{C2S: &trdgetpositionlist.C2S{Header: header}}
	resp := &trdgetpositionlist.Response{}
	if err := c.call(ctx, ProtoIDTrdGetPositions, req, resp); err != nil {
		return nil, err
	}
	if resp.GetRetType() != retTypeOK {
		return nil, fmt.Errorf("opend: Trd_GetPositionList failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	list := resp.GetS2C().GetPositionList()
	out := make([]provider.Position, 0, len(list))
	for _, p := range list {
		pos, err := positionFromPB(p)
		if err != nil {
			// 整批拒绝：绝不返回部分批次冒充完整持仓
			return nil, fmt.Errorf("opend: 持仓批次转换失败（整批拒绝）: %w", err)
		}
		out = append(out, pos)
	}
	return out, nil
}

// Funds 调用 Trd_GetFunds(2101) 返回账户资金概览。
func (c *Client) Funds(ctx context.Context, accountID, trdEnv string) (provider.Funds, error) {
	header, err := tradeHeader(accountID, trdEnv)
	if err != nil {
		return provider.Funds{}, err
	}
	req := &trdgetfunds.Request{C2S: &trdgetfunds.C2S{Header: header}}
	resp := &trdgetfunds.Response{}
	if err := c.call(ctx, ProtoIDTrdGetFunds, req, resp); err != nil {
		return provider.Funds{}, err
	}
	if resp.GetRetType() != retTypeOK {
		return provider.Funds{}, fmt.Errorf("opend: Trd_GetFunds failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	f := resp.GetS2C().GetFunds()
	total, err := money.FromFloat64(f.GetTotalAssets())
	if err != nil {
		return provider.Funds{}, fmt.Errorf("opend: funds totalAssets=%v: %w", f.GetTotalAssets(), err)
	}
	cash, err := money.FromFloat64(f.GetCash())
	if err != nil {
		return provider.Funds{}, fmt.Errorf("opend: funds cash=%v: %w", f.GetCash(), err)
	}
	mv, err := money.FromFloat64(f.GetMarketVal())
	if err != nil {
		return provider.Funds{}, fmt.Errorf("opend: funds marketVal=%v: %w", f.GetMarketVal(), err)
	}
	return provider.Funds{TotalAssets: total, Cash: cash, MarketVal: mv}, nil
}

// securityList 把 "US.AAPL" 形式的代码列表转为 pb Security 列表。
func securityList(codes []string) ([]*qotcommon.Security, error) {
	out := make([]*qotcommon.Security, 0, len(codes))
	for _, full := range codes {
		market, code, err := splitCode(full)
		if err != nil {
			return nil, err
		}
		m, err := qotMarketEnum(market)
		if err != nil {
			return nil, err
		}
		out = append(out, &qotcommon.Security{Market: proto.Int32(m), Code: proto.String(code)})
	}
	return out, nil
}

// Subscribe 调用 Qot_Sub(3001) 订阅基础报价并注册推送。
// Phase 2：IsRegOrUnRegPush=true、IsFirstPush=true（本地已有报价时先推一帧交给质量门）。
// 重复订阅幂等。
func (c *Client) Subscribe(ctx context.Context, codes []string) error {
	return c.subOrUnsub(ctx, codes, true)
}

// Unsubscribe 调用 Qot_Sub(3001) 反订阅基础报价。调用方负责一分钟持有窗。
func (c *Client) Unsubscribe(ctx context.Context, codes []string) error {
	return c.subOrUnsub(ctx, codes, false)
}

func (c *Client) subOrUnsub(ctx context.Context, codes []string, sub bool) error {
	if len(codes) == 0 {
		return nil
	}
	secs, err := securityList(codes)
	if err != nil {
		return err
	}
	req := &qotsub.Request{C2S: &qotsub.C2S{
		SecurityList:     secs,
		SubTypeList:      []int32{int32(qotcommon.SubType_SubType_Basic)},
		IsSubOrUnSub:     proto.Bool(sub),
		IsFirstPush:      proto.Bool(sub), // 退订时无意义；订阅时要求先推一次
		IsRegOrUnRegPush: proto.Bool(sub),
	}}
	resp := &qotsub.Response{}
	if err := c.call(ctx, ProtoIDQotSub, req, resp); err != nil {
		return err
	}
	if resp.GetRetType() != retTypeOK {
		op := "Qot_Sub"
		if !sub {
			op = "Qot_UnSub"
		}
		return fmt.Errorf("opend: %s failed: %s (errCode=%d)", op, resp.GetRetMsg(), resp.GetErrCode())
	}
	return nil
}

// SubSnapshot 是 Qot_GetSubInfo(3003) 的精简视图。没有订阅时间戳——不得用来重建年龄。
type SubSnapshot struct {
	RemainQuota  int
	TotalUsed    int
	OwnUsedQuota int
	OwnBasic     []string // 本连接 isOwnConnData=true 的 Basic 订阅代码
}

// GetSubInfo 查询全部连接的订阅（isReqAllConn=true），但只把 isOwnConnData 的
// Basic 列表当作本连接可退订集合。
func (c *Client) GetSubInfo(ctx context.Context) (SubSnapshot, error) {
	req := &qotgetsubinfo.Request{C2S: &qotgetsubinfo.C2S{IsReqAllConn: proto.Bool(true)}}
	resp := &qotgetsubinfo.Response{}
	if err := c.call(ctx, ProtoIDQotGetSubInfo, req, resp); err != nil {
		return SubSnapshot{}, err
	}
	if resp.GetRetType() != retTypeOK {
		return SubSnapshot{}, fmt.Errorf("opend: Qot_GetSubInfo failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	s2c := resp.GetS2C()
	out := SubSnapshot{RemainQuota: int(s2c.GetRemainQuota()), TotalUsed: int(s2c.GetTotalUsedQuota())}
	seen := map[string]struct{}{}
	for _, conn := range s2c.GetConnSubInfoList() {
		if !conn.GetIsOwnConnData() {
			continue
		}
		out.OwnUsedQuota = int(conn.GetUsedQuota())
		for _, info := range conn.GetSubInfoList() {
			if qotcommon.SubType(info.GetSubType()) != qotcommon.SubType_SubType_Basic {
				continue
			}
			for _, sec := range info.GetSecurityList() {
				market, err := qotMarketString(sec.GetMarket())
				if err != nil {
					continue
				}
				code := joinCode(market, sec.GetCode())
				if _, ok := seen[code]; ok {
					continue
				}
				seen[code] = struct{}{}
				out.OwnBasic = append(out.OwnBasic, code)
			}
		}
	}
	return out, nil
}

// GetUserInfoUSRight 调用 GetUserInfo(1005) 只取美股 QotRight。引导失败由调用方保持 fail-closed。
func (c *Client) GetUserInfoUSRight(ctx context.Context) (int32, error) {
	req := &getuserinfo.Request{C2S: &getuserinfo.C2S{
		Flag: proto.Int32(int32(getuserinfo.UserInfoField_UserInfoField_QotRight)),
	}}
	resp := &getuserinfo.Response{}
	if err := c.call(ctx, ProtoIDGetUserInfo, req, resp); err != nil {
		return 0, err
	}
	if resp.GetRetType() != retTypeOK {
		return 0, fmt.Errorf("opend: GetUserInfo failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	return resp.GetS2C().GetUsQotRight(), nil
}

// BasicQuotes 调用 Qot_GetBasicQot(3004) 返回一批标的的基础报价。
// 价格转换失败即整批返回错误；券商时间缺失/歧义按契约降级为 nil/unknown。
func (c *Client) BasicQuotes(ctx context.Context, codes []string) ([]provider.Quote, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	secs, err := securityList(codes)
	if err != nil {
		return nil, err
	}
	req := &qotgetbasicqot.Request{C2S: &qotgetbasicqot.C2S{SecurityList: secs}}
	resp := &qotgetbasicqot.Response{}
	if err := c.call(ctx, ProtoIDQotGetBasicQot, req, resp); err != nil {
		return nil, err
	}
	if resp.GetRetType() != retTypeOK {
		return nil, fmt.Errorf("opend: Qot_GetBasicQot failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	list := resp.GetS2C().GetBasicQotList()
	out := make([]provider.Quote, 0, len(list))
	for _, q := range list {
		quote, err := quoteFromPB(q)
		if err != nil {
			return nil, fmt.Errorf("opend: 报价批次转换失败（整批拒绝）: %w", err)
		}
		out = append(out, quote)
	}
	return out, nil
}
