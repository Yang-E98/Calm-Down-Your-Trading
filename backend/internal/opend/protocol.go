// Package opend 实现与 moomoo OpenD 本地网关通信的底层协议。
//
// 协议格式（参考官方文档「底层协议介绍」）：
// 每个数据包 = 44 字节协议头 + Protobuf 包体，协议头使用小端字节序。
//
//	szHeaderFlag  [2]byte   固定 "FT"
//	nProtoID      uint32    协议号（如 InitConnect=1001）
//	nProtoFmtType uint8     包体格式：0=Protobuf 1=Json
//	nProtoVer     uint8     协议版本，固定 0
//	nSerialNo     uint32    包序号，请求/响应配对使用
//	nBodyLen      uint32    包体长度
//	arrBodySHA1   [20]byte  包体 SHA1 校验值
//	arrReserved   [8]byte   保留字段
package opend

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// 常用协议号。完整列表见官方文档，后续按需补充。
const (
	ProtoIDInitConnect            uint32 = 1001 // 初始化连接
	ProtoIDGetGlobalState         uint32 = 1002 // 获取全局状态
	ProtoIDNotify                 uint32 = 1003 // 推送：系统通知（含 QOT_RIGHT / CONN_STATUS）
	ProtoIDKeepAlive              uint32 = 1004 // 心跳保活
	ProtoIDGetUserInfo            uint32 = 1005 // 查询用户信息（含 usQotRight 引导）
	ProtoIDQotGetSubInfo          uint32 = 3003 // 查询订阅额度与实际集合
	ProtoIDQotSub                 uint32 = 3001 // 订阅/反订阅行情
	ProtoIDQotGetBasicQot            uint32 = 3004 // 获取基础报价
	ProtoIDQotRequestHistoryKL       uint32 = 3103 // 在线获取单只股票历史 K 线（只读）
	ProtoIDQotRequestHistoryKLQuota  uint32 = 3104 // 查询历史 K 线已用与剩余额度（只读，0 额度消耗）
	ProtoIDQotRequestRehab           uint32 = 3105 // 查询单只股票复权因子（只读，0 额度消耗）
	ProtoIDQotGetStaticInfo          uint32 = 3202 // 指定证券静态类型证据
	ProtoIDQotGetSecuritySnapshot    uint32 = 3203 // 指定证券快照（诊断与估值快照，0 订阅额度）
	ProtoIDQotGetCapitalFlow         uint32 = 3211 // 指定证券资金流向（只读常规时段 RTH，30 次/30s，0 订阅额度）
	ProtoIDQotGetCapitalDistribution uint32 = 3212 // 指定证券资金分布（只读常规时段特大/大/中/小单分档，30 次/30s，0 订阅额度）
	ProtoIDQotGetUserSecurity        uint32 = 3213 // 获取指定分组自选股列表（只读，10 次/30s）
	ProtoIDQotGetUserSecurityGroup   uint32 = 3222 // 获取自选股分组列表（只读，10 次/30s）
	ProtoIDQotGetKL               uint32 = 3006 // 获取 K 线
	ProtoIDQotUpdateBasic         uint32 = 3005 // 推送：基础报价
	ProtoIDTrdGetAccList          uint32 = 2001 // 获取交易账户列表
	ProtoIDTrdUnlockTrade         uint32 = 2005 // 解锁交易（实盘必须）
	ProtoIDTrdGetFunds            uint32 = 2101 // 获取账户资金
	ProtoIDTrdGetPositions        uint32 = 2102 // 获取账户持仓
	ProtoIDTrdPlaceOrder          uint32 = 2202 // 下单
	ProtoIDTrdModifyOrder         uint32 = 2205 // 改单/撤单
	ProtoIDTrdUpdateOrder         uint32 = 2208 // 推送：订单状态变更
	ProtoIDTrdSubAccPush          uint32 = 2008 // 订阅账户交易推送
)

const (
	headerLen     = 44
	protoFmtPB    = 0 // Protobuf 格式
	headerFlag0   = 'F'
	headerFlag1   = 'T'
	maxBodyLen    = 64 << 20 // 64MB 上限，防御异常包
	protoVersion0 = 0
)

var (
	// ErrBadHeader 表示收到的协议头不合法。
	ErrBadHeader = errors.New("opend: invalid packet header")
	// ErrChecksum 表示包体 SHA1 校验失败。
	ErrChecksum = errors.New("opend: body sha1 mismatch")
)

// frame 是一个完整的协议数据包。
type frame struct {
	ProtoID  uint32
	SerialNo uint32
	Body     []byte
}

// encodeFrame 将 frame 编码为线上字节流。
func encodeFrame(f frame) []byte {
	buf := make([]byte, headerLen+len(f.Body))
	buf[0] = headerFlag0
	buf[1] = headerFlag1
	binary.LittleEndian.PutUint32(buf[2:6], f.ProtoID)
	buf[6] = protoFmtPB
	buf[7] = protoVersion0
	binary.LittleEndian.PutUint32(buf[8:12], f.SerialNo)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(len(f.Body)))
	sum := sha1.Sum(f.Body)
	copy(buf[16:36], sum[:])
	// buf[36:44] 保留字段置零
	copy(buf[headerLen:], f.Body)
	return buf
}

// readFrame 从 r 中读取并校验一个完整数据包。
func readFrame(r io.Reader) (frame, error) {
	var hdr [headerLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return frame{}, err
	}
	if hdr[0] != headerFlag0 || hdr[1] != headerFlag1 {
		return frame{}, fmt.Errorf("%w: flag=%q", ErrBadHeader, hdr[:2])
	}
	bodyLen := binary.LittleEndian.Uint32(hdr[12:16])
	if bodyLen > maxBodyLen {
		return frame{}, fmt.Errorf("%w: body len %d exceeds limit", ErrBadHeader, bodyLen)
	}
	body := make([]byte, bodyLen)
	if _, err := io.ReadFull(r, body); err != nil {
		return frame{}, err
	}
	sum := sha1.Sum(body)
	if string(sum[:]) != string(hdr[16:36]) {
		return frame{}, ErrChecksum
	}
	return frame{
		ProtoID:  binary.LittleEndian.Uint32(hdr[2:6]),
		SerialNo: binary.LittleEndian.Uint32(hdr[8:12]),
		Body:     body,
	}, nil
}
