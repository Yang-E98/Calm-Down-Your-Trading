package market

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	maxRedirects         = 3
	perRequestTimeout    = 5 * time.Second
	xbrlRequestTimeout   = 4 * time.Second
	LimitSECCompanyFacts = 16 << 20  // 16 MiB（SEC companyfacts 全量 JSON 流式硬上限）
	LimitSECTickers      = 4 << 20   // 4 MiB
	LimitSECSubmission   = 4 << 20   // 4 MiB
	LimitCBOEVIX         = 2 << 20   // 2 MiB
	LimitNasdaqCal       = 2 << 20   // 2 MiB
	LimitTreasuryCSV     = 1 << 20   // 1 MiB
	LimitGoogleRSS       = 512 << 10 // 512 KiB
	LimitFREDCSV         = 64 << 10  // 64 KiB（FRED 近期窗口 CSV 硬上限，BRIEF-M4 v3 §2.1(4)）
)

var (
	ErrBlockedDestination = errors.New("market: destination blocked by allowlist/IP guard")
	ErrResponseTooLarge   = errors.New("market: response exceeded per-source byte limit")
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	linkLocalPrefix = netip.MustParsePrefix("169.254.0.0/16")
	rfc1918A        = netip.MustParsePrefix("10.0.0.0/8")
	rfc1918B        = netip.MustParsePrefix("172.16.0.0/12")
	rfc1918C        = netip.MustParsePrefix("192.168.0.0/16")
	loopback4       = netip.MustParsePrefix("127.0.0.0/8")
	thisNet4        = netip.MustParsePrefix("0.0.0.0/8")
	multicast4      = netip.MustParsePrefix("224.0.0.0/4")
	reserved4       = netip.MustParsePrefix("240.0.0.0/4")
)

// isBlockedAddr 拒绝全部 IPv6 以及全部 loopback/私网/Tailscale/link-local/metadata/保留 IPv4（D3）。
func isBlockedAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.Is4() {
		return true
	}
	if !addr.IsGlobalUnicast() {
		return true
	}
	for _, p := range []netip.Prefix{
		loopback4, rfc1918A, rfc1918B, rfc1918C, cgnatPrefix, linkLocalPrefix, thisNet4, multicast4, reserved4,
	} {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// SafeHTTPClient 是面向公开外部数据源的受限 HTTP 客户端（BRIEF-20261208-M3 v2 §2-A D3）：
//   - 仅允许 https（单测可显式注入 allowHTTPForTest）；
//   - 逐跳检查重定向：最多 3 跳，每跳必须属于该源允许 host 集合；
//   - 强制 IPv4 拨号并在拨号前校验解析出的 IPv4 不得为私网/回环/Tailscale/metadata；
//   - 禁用 cookie，绝不携带或转发任何 Authorization 头；
//   - 按源设置解压后读取字节上限。
type SafeHTTPClient struct {
	transport        *http.Transport
	resolver         func(ctx context.Context, host string) ([]netip.Addr, error)
	dialRaw          func(ctx context.Context, network, addr string) (net.Conn, error)
	allowPrivateTest bool // 仅单测 httptest 用
	allowHTTPTest    bool // 仅单测 httptest 用
}

func NewSafeHTTPClient() *SafeHTTPClient {
	sc := &SafeHTTPClient{}
	d := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 15 * time.Second}
	sc.dialRaw = d.DialContext
	sc.resolver = func(ctx context.Context, host string) ([]netip.Addr, error) {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		return ips, nil
	}
	sc.transport = &http.Transport{
		DialContext:           sc.safeDialContext,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		DisableKeepAlives:     false,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     false, // 避免部分政府/公开源 HTTP/2 兼容问题
	}
	return sc
}

func (s *SafeHTTPClient) safeDialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid dial addr", ErrBlockedDestination)
	}
	var addrs []netip.Addr
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		addrs = []netip.Addr{ip}
	} else {
		addrs, err = s.resolver(ctx, host)
		if err != nil {
			return nil, err
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: no ipv4 address", ErrBlockedDestination)
	}
	var lastErr error
	for _, ip := range addrs {
		if !s.allowPrivateTest && isBlockedAddr(ip) {
			return nil, fmt.Errorf("%w: blocked IP %s", ErrBlockedDestination, ip)
		}
		conn, derr := s.dialRaw(ctx, "tcp4", net.JoinHostPort(ip.Unmap().String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr == nil {
		lastErr = ErrBlockedDestination
	}
	return nil, lastErr
}

// Get 执行一次带逐跳域名白名单和大小上限校验的受限 GET 请求（默认单请求超时 5s）。
func (s *SafeHTTPClient) Get(ctx context.Context, rawURL string, allowedHosts []string, userAgent string, maxBytes int64) ([]byte, error) {
	return s.GetWithTimeout(ctx, rawURL, allowedHosts, userAgent, maxBytes, perRequestTimeout)
}

// GetWithTimeout 与 Get 相同，但允许按源指定更严格的单请求超时（如 SEC companyfacts 4s）。
func (s *SafeHTTPClient) GetWithTimeout(ctx context.Context, rawURL string, allowedHosts []string, userAgent string, maxBytes int64, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = perRequestTimeout
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: bad url", ErrBlockedDestination)
	}
	if err := s.checkURL(u, allowedHosts); err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{
		Transport: s.transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrBlockedDestination)
			}
			// 绝不向任何跳转目标转发 Authorization / Cookie
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return s.checkURL(req.URL, allowedHosts)
		},
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	req.Header.Set("Accept", "*/*")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, ErrResponseTooLarge
	}
	return body, nil
}

func (s *SafeHTTPClient) checkURL(u *url.URL, allowedHosts []string) error {
	if u == nil {
		return ErrBlockedDestination
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(s.allowHTTPTest && scheme == "http") {
		return fmt.Errorf("%w: scheme %q denied", ErrBlockedDestination, u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range allowedHosts {
		if strings.EqualFold(host, h) {
			return nil
		}
	}
	return fmt.Errorf("%w: host %q not in allowlist", ErrBlockedDestination, host)
}
