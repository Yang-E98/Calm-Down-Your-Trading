package server

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
)

// 监听地址 fail-closed 白名单（BRIEF-20260827 §2，用户已批准的安全边界，
// 批准记录见 Brief §9）：
//   - loopback（127.0.0.0/8、::1）→ 允许，token 可为空（本机开发）
//   - Tailscale 网段（100.64.0.0/10、fd7a:115c:a1e0::/48）→ 允许，但必须配置 token
//   - 其他一切地址（含配置了 token 的局域网/公网单播、0.0.0.0、::）→ 拒绝启动
//
// 宁可拒绝服务也不带病运行：错误配置必须在启动时暴露，而不是静默暴露 API。
var (
	tailscaleV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

var (
	ErrListenUnspecified = errors.New("禁止监听 0.0.0.0 / ::（必须绑定具体的 loopback 或 Tailscale 地址）")
	ErrListenNotAllowed  = errors.New("监听地址不在白名单内：仅允许 loopback（127.x/::1）或 Tailscale 网段（100.64.0.0/10、fd7a:115c:a1e0::/48）；局域网/公网地址即使配置 token 也不允许")
	ErrListenNeedsToken  = errors.New("监听 Tailscale 地址必须配置非空 http.auth_token（openssl rand -hex 24）")
	ErrListenNotIP       = errors.New("监听地址必须是 IP 字面量（不解析任何主机名——包括 localhost——避免解析结果绕过白名单）")
)

// ValidateListenAddr 校验 listen 是否符合白名单，返回 nil 表示允许启动。
func ValidateListenAddr(listen, authToken string) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("监听地址格式错误 %q: %w", listen, err)
	}
	// 不给 localhost 开特例：主机名要走系统解析（/etc/hosts 可被改写），
	// 校验过的字符串和实际绑定的地址可能不一致。开发环境请写 127.0.0.1
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w（收到 %q，开发环境请使用 127.0.0.1）", ErrListenNotIP, host)
	}
	addr = addr.Unmap() // ::ffff:127.0.0.1 之类的 IPv4-mapped 形式按 IPv4 判断
	if addr.IsUnspecified() {
		return ErrListenUnspecified
	}
	if addr.IsLoopback() {
		return nil
	}
	if tailscaleV4.Contains(addr) || tailscaleV6.Contains(addr) {
		if authToken == "" {
			return ErrListenNeedsToken
		}
		return nil
	}
	return fmt.Errorf("%w（收到 %s）", ErrListenNotAllowed, addr)
}
