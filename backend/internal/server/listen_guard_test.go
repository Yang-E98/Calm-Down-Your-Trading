package server

import (
	"errors"
	"testing"
)

// 验收矩阵（BRIEF §8）：loopback ✓；Tailscale+token ✓；Tailscale 无 token ✗；
// CGNAT 边界外 ✗；局域网（即使有 token）✗；0.0.0.0/:: ✗；IPv6 网段内外等价用例。
func TestValidateListenAddr(t *testing.T) {
	const token = "test-token"
	cases := []struct {
		name    string
		listen  string
		token   string
		wantErr error // nil 表示允许；非 nil 用 errors.Is 匹配
	}{
		// loopback：允许，token 可为空
		{"loopback v4", "127.0.0.1:8080", "", nil},
		{"loopback v4 高位", "127.255.255.254:8080", "", nil},
		{"loopback v6", "[::1]:8080", "", nil},
		{"IPv4-mapped loopback", "[::ffff:127.0.0.1]:8080", "", nil},

		// 主机名一律拒绝——包括 localhost（解析结果可能与校验字符串不一致）
		{"localhost 拒绝", "localhost:8080", "", ErrListenNotIP},

		// Tailscale IPv4 CGNAT 100.64.0.0/10：网段内 + token 允许
		{"tailscale 下界", "100.64.0.0:8080", token, nil},
		{"tailscale 典型", "100.100.50.1:8080", token, nil},
		{"tailscale 上界", "100.127.255.255:8080", token, nil},
		// 网段内无 token：拒绝
		{"tailscale 无 token", "100.100.50.1:8080", "", ErrListenNeedsToken},
		// CGNAT 边界外（Codex 复审指定的边界样例）：拒绝
		{"低于 CGNAT", "100.63.255.255:8080", token, ErrListenNotAllowed},
		{"高于 CGNAT", "100.128.0.0:8080", token, ErrListenNotAllowed},

		// Tailscale IPv6 fd7a:115c:a1e0::/48：网段内外
		{"tailscale v6 内", "[fd7a:115c:a1e0::1]:8080", token, nil},
		{"tailscale v6 内无 token", "[fd7a:115c:a1e0::1]:8080", "", ErrListenNeedsToken},
		{"tailscale v6 外", "[fd7a:115c:a1e1::1]:8080", token, ErrListenNotAllowed},

		// 局域网/公网：即使有 token 也拒绝
		{"局域网 192.168", "192.168.1.10:8080", token, ErrListenNotAllowed},
		{"局域网 10.x", "10.0.0.5:8080", token, ErrListenNotAllowed},
		{"公网", "203.0.113.7:8080", token, ErrListenNotAllowed},

		// 未指定地址：拒绝
		{"0.0.0.0", "0.0.0.0:8080", token, ErrListenUnspecified},
		{"::", "[::]:8080", token, ErrListenUnspecified},

		// 任意主机名：拒绝（防解析绕过）
		{"主机名", "myhost.example:8080", token, ErrListenNotIP},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateListenAddr(c.listen, c.token)
			if c.wantErr == nil {
				if err != nil {
					t.Fatalf("应允许 %q（token=%q），got err: %v", c.listen, c.token, err)
				}
				return
			}
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("%q（token=%q）应返回 %v，got %v", c.listen, c.token, c.wantErr, err)
			}
		})
	}
}

func TestValidateListenAddrMalformed(t *testing.T) {
	for _, listen := range []string{"", "8080", "127.0.0.1", "http://127.0.0.1:8080"} {
		if err := ValidateListenAddr(listen, ""); err == nil {
			t.Errorf("畸形地址 %q 应报错", listen)
		}
	}
}
