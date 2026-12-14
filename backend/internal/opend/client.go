package opend

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/futuopen/ftapi4go/pb/getglobalstate"
	"github.com/futuopen/ftapi4go/pb/initconnect"
	"github.com/futuopen/ftapi4go/pb/keepalive"
	"google.golang.org/protobuf/proto"
)

const (
	clientVersion = 100 // 客户端版本号，上报给 OpenD
	clientID      = "stock-manager"
	retTypeOK     = 0
)

// Client 是 OpenD 的高层客户端。
// 生命周期：Dial -> (业务调用 / 推送回调) -> Close。
// 连接断开后 Client 即失效，由调用方（server 层的守护循环）重新 Dial。
type Client struct {
	conn *conn
	log  *slog.Logger

	// InitConnect 握手结果
	ConnID      uint64
	LoginUserID uint64
	keepAliveIv time.Duration
}

// Dial 建立 TCP 连接并完成 InitConnect 握手，随后自动启动心跳。
//
// 注意：OpenD 必须已经启动并登录 moomoo 账号，默认监听 127.0.0.1:11111。
func Dial(ctx context.Context, addr string, log *slog.Logger) (*Client, error) {
	c, err := dialConn(addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	cli := &Client{conn: c, log: log}
	if err := cli.initConnect(ctx); err != nil {
		c.close()
		return nil, err
	}
	go cli.keepAliveLoop()
	return cli, nil
}

// Done 在连接断开时关闭，供上层守护循环感知并重连。
func (c *Client) Done() <-chan struct{} { return c.conn.done }

// Close 主动关闭连接。
func (c *Client) Close() { c.conn.close() }

// OnPush 注册推送回调，protoID 如 ProtoIDQotUpdateBasic（报价推送）、
// ProtoIDTrdUpdateOrder（订单状态推送）。回调收到的是原始 protobuf 包体。
func (c *Client) OnPush(protoID uint32, fn func(body []byte)) {
	c.conn.onPush(protoID, fn)
}

func (c *Client) initConnect(ctx context.Context) error {
	req := &initconnect.Request{
		C2S: &initconnect.C2S{
			ClientVer:           proto.Int32(clientVersion),
			ClientID:            proto.String(clientID),
			RecvNotify:          proto.Bool(true),
			PacketEncAlgo:       proto.Int32(-1), // -1 = 不加密（本机回环通信）
			PushProtoFmt:        proto.Int32(0),  // 推送使用 Protobuf 格式
			ProgrammingLanguage: proto.String("Go"),
		},
	}
	resp := &initconnect.Response{}
	if err := c.call(ctx, ProtoIDInitConnect, req, resp); err != nil {
		return err
	}
	if resp.GetRetType() != retTypeOK {
		return fmt.Errorf("opend: InitConnect failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	s2c := resp.GetS2C()
	c.ConnID = s2c.GetConnID()
	c.LoginUserID = s2c.GetLoginUserID()
	c.keepAliveIv = time.Duration(s2c.GetKeepAliveInterval()) * time.Second
	if c.keepAliveIv <= 0 {
		c.keepAliveIv = 10 * time.Second
	}
	c.log.Info("opend connected",
		"connID", c.ConnID, "userID", c.LoginUserID,
		"serverVer", s2c.GetServerVer(), "keepAlive", c.keepAliveIv)
	return nil
}

const keepAliveFailLimit = 3

// keepaliveStrike 连续失败计数：成功清零；满 3 次应 Close 交给 maintainOpenD 重连。
func keepaliveStrike(prev int, failed bool) (next int, closeNow bool) {
	if !failed {
		return 0, false
	}
	next = prev + 1
	return next, next >= keepAliveFailLimit
}

func (c *Client) keepAliveLoop() {
	t := time.NewTicker(c.keepAliveIv)
	defer t.Stop()
	fails := 0
	for {
		select {
		case <-c.conn.done:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			req := &keepalive.Request{C2S: &keepalive.C2S{Time: proto.Int64(time.Now().Unix())}}
			resp := &keepalive.Response{}
			err := c.call(ctx, ProtoIDKeepAlive, req, resp)
			cancel()
			failed := err != nil || resp.GetRetType() != retTypeOK
			if failed {
				c.log.Warn("opend keepalive failed", "err", err, "ret", resp.GetRetType(), "fails", fails+1)
			}
			var closeNow bool
			fails, closeNow = keepaliveStrike(fails, failed)
			if closeNow {
				c.log.Error("opend keepalive 连续失败，主动关闭连接", "limit", keepAliveFailLimit)
				c.Close()
				return
			}
		}
	}
}

// ConnectionID 返回 InitConnect 的 ConnID，供订阅年龄表识别本连接。
func (c *Client) ConnectionID() uint64 { return c.ConnID }

// GlobalState 是 OpenD 全局状态的精简视图。
type GlobalState struct {
	QotLogined bool  `json:"qot_logined"` // 行情已登录
	TrdLogined bool  `json:"trd_logined"` // 交易已登录
	ServerVer  int32 `json:"server_ver"`  // OpenD 版本
	MarketHK   int32 `json:"market_hk"`   // 各市场状态枚举值，见 Qot_Common.QotMarketState
	MarketUS   int32 `json:"market_us"`
	MarketSH   int32 `json:"market_sh"`
	Time       int64 `json:"time"`
}

// GetGlobalState 查询 OpenD 全局状态，可作为连通性/登录态健康检查。
func (c *Client) GetGlobalState(ctx context.Context) (*GlobalState, error) {
	req := &getglobalstate.Request{
		C2S: &getglobalstate.C2S{UserID: proto.Uint64(c.LoginUserID)},
	}
	resp := &getglobalstate.Response{}
	if err := c.call(ctx, ProtoIDGetGlobalState, req, resp); err != nil {
		return nil, err
	}
	if resp.GetRetType() != retTypeOK {
		return nil, fmt.Errorf("opend: GetGlobalState failed: %s", resp.GetRetMsg())
	}
	s := resp.GetS2C()
	return &GlobalState{
		QotLogined: s.GetQotLogined(),
		TrdLogined: s.GetTrdLogined(),
		ServerVer:  s.GetServerVer(),
		MarketHK:   s.GetMarketHK(),
		MarketUS:   s.GetMarketUS(),
		MarketSH:   s.GetMarketSH(),
		Time:       s.GetTime(),
	}, nil
}

// call 发送 protobuf 请求并解析响应，是所有 API 的公共通道。
// 后续新增接口（订阅行情 3001、查持仓 2102、下单 2202 等）只需
// 引入对应 pb 包并复用本方法。
func (c *Client) call(ctx context.Context, protoID uint32, req, resp proto.Message) error {
	body, err := proto.Marshal(req)
	if err != nil {
		return fmt.Errorf("opend: marshal proto %d: %w", protoID, err)
	}
	raw, err := c.conn.request(ctx, protoID, body)
	if err != nil {
		return err
	}
	if err := proto.Unmarshal(raw, resp); err != nil {
		return fmt.Errorf("opend: unmarshal proto %d: %w", protoID, err)
	}
	return nil
}
