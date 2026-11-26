package webapi

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chainreactors/proxyclient"
)

// 出口代理拨号（PX1，native/PROXY.md §1/§3）：代理只是 TCP 隧道。
//   - 路径 A：requestRecorder.send 把本次生效值放进请求 ctx（egressSendState），directTransport 的
//     DialContext 与 tlsChainVerifier.dialTLSAt 的 TCP 拨号经 egressTargetDialer 选择直连或代理；
//     TLS 握手、严格校验、AIA 补链不变。
//   - 路径 B：ProxyHub 上游拨号（egress.go dialUpstream）按令牌 → 会话 → 任务现查生效值。
// 生效值指向代理而代理不可用即失败，绝不回落直连（fail-closed）。
// 代理阶段失败只给固定类别，不含底层错误原文、地址或口令。

const (
	proxyConnectFailed = "proxy_connect_failed" // 连不上代理（含到代理的 TLS 失败、非代理协议应答）
	proxyAuthFailed    = "proxy_auth_failed"    // 代理认证失败
	proxyTargetRefused = "proxy_target_refused" // 代理拒绝或连不上目标
	proxyTimeout       = "proxy_timeout"        // 连代理/代理握手超时
	// egressConfigUnavailable：读取出口设置或解密代理口令失败（发送前 fail-closed）。
	egressConfigUnavailable = "egress_config_unavailable"
)

var proxyFailureText = map[string]string{
	proxyConnectFailed:      "连不上出口代理",
	proxyAuthFailed:         "出口代理认证失败",
	proxyTargetRefused:      "出口代理拒绝或连不上目标",
	proxyTimeout:            "连接出口代理超时",
	egressConfigUnavailable: "出口代理配置不可用",
}

// egressProxyError 是代理阶段失败：Error() 只含固定类别与中文说明。
type egressProxyError struct{ category string }

func (e *egressProxyError) Error() string {
	return e.category + "：经出口代理连接失败（" + proxyFailureText[e.category] + "），请求未发送"
}

// proxyFailureReason 是记录 reason 与模型工具结果的固定文案。
func proxyFailureReason(category string) string {
	return (&egressProxyError{category: category}).Error() + "；不是目标响应，可修正代理后重试"
}

// proxyURL 组装 proxyclient 用的 URL（口令只在内存里）。https 代理按主机名校验代理证书（系统根库）。
func (p *resolvedProxy) proxyURL() *url.URL {
	u := &url.URL{Scheme: proxyTypes[p.Type], Host: p.address()}
	if p.Username != "" || p.Password != "" {
		u.User = url.UserPassword(p.Username, p.Password)
	}
	if p.Type == "https" || p.Type == "socks5_tls" {
		u.RawQuery = url.Values{"tls-domain": {p.Host}}.Encode()
	}
	return u
}

// proxyDialTrace 记录分阶段耗时（测试连通用）；nil 不记录。
type proxyDialTrace struct {
	connected     bool
	connectTime   time.Duration // TCP（https/socks5_tls 不含到代理的 TLS）
	handshakeTime time.Duration // 代理协议握手（认证 + 连目标）
}

// dialViaProxy 经代理建立到 address 的隧道。连代理 + 代理握手共用 budget（与直连拨号预算相同），
// 并受 ctx 截止/取消约束（proxyclient 自身不读 ctx：这里在底层连接上设截止并在取消时关闭）。
func dialViaProxy(ctx context.Context, proxy *resolvedProxy, network, address string, budget time.Duration, trace *proxyDialTrace) (net.Conn, error) {
	start := time.Now()
	deadline := start.Add(budget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var mu sync.Mutex
	var raw net.Conn
	var connectErr error
	// 代理握手应答的明文观察（SOCKS5 方法/认证结果、HTTP CONNECT 状态行）：proxyclient 固定版本把
	// SOCKS5 口令认证失败的错误变量遮蔽吞掉（后续表现为对目标的 EOF），靠这里补回固定类别。
	sniffer := newProxySniffer(proxy.Type)
	upstream := func(_ context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(dialCtx, network, addr)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			connectErr = err
			return nil, err
		}
		_ = conn.SetDeadline(deadline)
		raw = conn
		if trace != nil {
			trace.connected, trace.connectTime = true, time.Since(start)
		}
		return &sniffedConn{Conn: conn, sniffer: sniffer}, nil
	}
	stop := context.AfterFunc(dialCtx, func() {
		mu.Lock()
		defer mu.Unlock()
		if raw != nil {
			_ = raw.Close()
		}
	})
	closeRaw := func() {
		mu.Lock()
		defer mu.Unlock()
		if raw != nil {
			_ = raw.Close()
		}
	}
	dial, err := proxyclient.NewClientWithDial(proxy.proxyURL(), upstream)
	if err != nil {
		stop()
		return nil, &egressProxyError{category: proxyConnectFailed}
	}
	conn, err := dial(dialCtx, network, address)
	if !stop() { // 截止/取消已触发并关闭了底层连接
		if conn != nil {
			_ = conn.Close()
		}
		closeRaw()
		return nil, &egressProxyError{category: proxyTimeoutOrCanceled(ctx)}
	}
	if err != nil {
		closeRaw()
		mu.Lock()
		failedConnect, wasConnected := connectErr, raw != nil
		mu.Unlock()
		return nil, &egressProxyError{category: classifyProxyError(ctx, proxy, err, failedConnect, wasConnected, sniffer)}
	}
	if trace != nil {
		trace.handshakeTime = time.Since(start) - trace.connectTime
	}
	mu.Lock()
	if raw != nil {
		_ = raw.SetDeadline(time.Time{})
	}
	mu.Unlock()
	return conn, nil
}

func proxyTimeoutOrCanceled(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return proxyConnectFailed
	}
	return proxyTimeout
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout()
}

// classifyProxyError 把 proxyclient 的错误映射为固定类别：
//   - 连不上代理（TCP/DNS/到代理的 TLS）→ proxy_connect_failed；超时 → proxy_timeout；
//   - 已连上代理后的认证失败（SOCKS5 应答观察 或 CONNECT 407/固定文案）→ proxy_auth_failed；
//   - 已连上代理但代理没有建立到目标的隧道（拒绝、EOF/RST、无应答）→ proxy_target_refused。
//
// 分类只依赖观察到的握手应答与固定文案，不含底层错误原文。
func classifyProxyError(ctx context.Context, proxy *resolvedProxy, err, connectErr error, connected bool, sniffer *proxyHandshakeSniffer) string {
	if connectErr != nil || !connected {
		if isTimeout(err) || isTimeout(connectErr) {
			return proxyTimeout
		}
		return proxyConnectFailed
	}
	if sniffer.authFailed() {
		return proxyAuthFailed
	}
	if isTimeout(err) || ctx.Err() != nil {
		return proxyTimeoutOrCanceled(ctx)
	}
	message := err.Error()
	switch {
	case strings.HasPrefix(message, "proxy CONNECT failed: 407"):
		return proxyAuthFailed
	case strings.HasPrefix(message, "proxy CONNECT failed:"):
		return proxyTargetRefused
	case message == "password authentication failed.", message == "socks method negotiation failed.", message == "unexpected auth",
		strings.Contains(message, "identd"):
		return proxyAuthFailed
	case message == "Can't complete SOCKS5 connection.", strings.HasPrefix(message, "Socks connection request"):
		return proxyTargetRefused
	}
	// 到 https/socks5_tls 代理的 TLS 失败算“连不上代理”；其它已连上代理后的中断是代理没能建立到目标的隧道。
	var recordErr tls.RecordHeaderError
	var verificationError *tls.CertificateVerificationError
	if errors.As(err, &recordErr) || errors.As(err, &verificationError) || strings.HasPrefix(message, "tls:") {
		return proxyConnectFailed
	}
	if strings.Contains(message, "IPv6 is not supported by SOCKS4") {
		return proxyTargetRefused
	}
	return proxyTargetRefused
}

// proxyHandshakeSniffer 观察代理的明文握手应答（socks5/socks4/http）。https 与 socks5_tls 的应答在
// TLS 内，无法观察（authoritative=false），认证失败会退化为 proxy_target_refused。
type proxyHandshakeSniffer struct {
	kind          string
	authoritative bool

	mu       sync.Mutex
	buf      []byte
	rejected bool
}

func newProxySniffer(kind string) *proxyHandshakeSniffer {
	return &proxyHandshakeSniffer{kind: kind, authoritative: kind != "https" && kind != "socks5_tls"}
}

type sniffedConn struct {
	net.Conn
	sniffer *proxyHandshakeSniffer
}

func (c *sniffedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.sniffer.observe(p[:n])
	}
	return n, err
}

func (s *proxyHandshakeSniffer) rejectedAuthNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected
}

// authFailed：观察到代理明确拒绝认证（SOCKS5 无可接受方法 / 口令认证失败；HTTP CONNECT 407）。
func (s *proxyHandshakeSniffer) authFailed() bool { return s != nil && s.rejectedAuthNow() }

func (s *proxyHandshakeSniffer) observe(chunk []byte) {
	if s == nil || !s.authoritative {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) < 128 {
		s.buf = append(s.buf, chunk...)
	}
	switch s.kind {
	case "socks5":
		buf := s.buf
		if len(buf) >= 2 && buf[0] == 5 {
			switch {
			case buf[1] == 0xff: // 没有可接受的方法
				s.rejected = true
			case buf[1] == 0x02 && len(buf) >= 4 && buf[2] == 1 && buf[3] != 0:
				s.rejected = true
			}
		}
	}
	if s.kind == "http" || s.kind == "https" {
		if status := httpStatusLine(s.buf); status == http.StatusProxyAuthRequired {
			s.rejected = true
		}
	}
}

// httpStatusLine 从 CONNECT 应答开头解析状态码；尚未读全返回 0。
func httpStatusLine(buf []byte) int {
	const prefix = "HTTP/"
	if len(buf) < len(prefix) || !strings.HasPrefix(string(buf), prefix) {
		return 0
	}
	line := string(buf)
	if index := strings.Index(line, "\r\n"); index >= 0 {
		line = line[:index]
	} else if len(buf) < 128 && !strings.Contains(line, "\r\n") && len(buf) >= 12 {
		// 状态行最多 12 字节左右；读满仍没有换行说明不是 HTTP 应答。
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return status
}

// ---- 路径 A：一次发送的出口状态 ----

// egressSendState 随一次 requestRecorder.send 的请求 ctx 传入拨号：decision 为本次生效值；
// 代理阶段失败时记 failure，且只要没有建立过任何连接，就可判定目标请求字节未发出。
type egressSendState struct {
	decision *egressDecision

	mu        sync.Mutex
	failure   string
	connected bool
}

type egressSendKey struct{}

func withEgressSend(ctx context.Context, state *egressSendState) context.Context {
	return context.WithValue(ctx, egressSendKey{}, state)
}

func egressSendFrom(ctx context.Context) *egressSendState {
	state, _ := ctx.Value(egressSendKey{}).(*egressSendState)
	return state
}

func (s *egressSendState) proxy() *resolvedProxy {
	if s == nil || s.decision == nil {
		return nil
	}
	return s.decision.Proxy
}

func (s *egressSendState) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var proxyErr *egressProxyError
	switch {
	case err == nil:
		s.connected = true
	case errors.As(err, &proxyErr):
		s.failure = proxyErr.category
	}
}

// unsentFailure 返回代理阶段失败类别；建立过连接（字节可能已发出）或无代理失败时返回空串。
func (s *egressSendState) unsentFailure() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected {
		return ""
	}
	return s.failure
}

// egressTargetDialer 是路径 A 的 TCP 拨号：ctx 里没有代理生效值即直连（与原 directDialer 相同）。
type egressTargetDialer struct{ direct *net.Dialer }

func (d egressTargetDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	state := egressSendFrom(ctx)
	proxy := state.proxy()
	if proxy == nil {
		return d.direct.DialContext(ctx, network, address)
	}
	conn, err := dialViaProxy(ctx, proxy, network, address, d.direct.Timeout, nil)
	state.record(err)
	return conn, err
}

var directTargetDialer = egressTargetDialer{direct: directDialer}

// contextDialer 是 tlsChainVerifier 的 TCP 拨号接口（*net.Dialer 与 egressTargetDialer 都满足）。
type contextDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}
