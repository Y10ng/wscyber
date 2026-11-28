package webapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chainreactors/cyber/aop/traffic"
	"github.com/uptrace/bun"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// CONNECT 隧道里原始 TCP 直通的记录（PX1b，native/POLICY.md「全工具出口（B2）」）。
//
// 上游 ProxyHub 对 CONNECT 隧道按首段数据分流（mitmproxy entry.dispatchTunnel）：TLS → MITM 解密，
// 明文 HTTP → 逐请求转发，这两类的内层请求由 FlowCompletedObserved 记录；其余（服务端先发、
// 客户端非 HTTP/TLS、无数据）原样 transfer，上游没有任何 flow 事件，ProxyHub 的 addon 也不对外开放。
// 本项目在自己接管的上游拨号（dialUpstream）返回的连接上按同样判据分流：判定为原始 TCP 时写一条
// method=CONNECT、url=tcp://host:port 的出口记录（建立即 sent=true），连接关闭时补上下行字节数与完成时间。
// 隧道上游拨号失败（含代理阶段）写一条 sent=false 的 CONNECT 记录。

const egressTunnelMethod = "CONNECT"

type tunnelKind int32

const (
	tunnelUndecided tunnelKind = iota
	tunnelRaw                  // 原始 TCP 直通
	tunnelInner                // TLS（MITM）或明文 HTTP：内层请求另有记录
)

// httpRequestPrefixes 与上游 helper.IsHTTPRequest 相同。
var httpRequestPrefixes = [][]byte{[]byte("GET "), []byte("POST "), []byte("PUT "), []byte("DELETE "), []byte("HEAD "), []byte("OPTIONS "), []byte("PATCH "), []byte("TRACE ")}

// classifyTunnelWrite 判定 ProxyHub 写往目标的第一段数据：TLS ClientHello（MITM 自己发起的握手）或 HTTP 请求行
// 为内层协议；其它为客户端原样直通的字节。
func classifyTunnelWrite(p []byte) tunnelKind {
	if len(p) >= 3 && p[0] == 0x16 && p[1] == 0x03 && p[2] <= 0x03 { // 同上游 helper.IsTls
		return tunnelInner
	}
	for _, prefix := range httpRequestPrefixes {
		if bytes.HasPrefix(p, prefix) {
			return tunnelInner
		}
	}
	return tunnelRaw
}

func tunnelURL(address string) string { return "tcp://" + egressAddrKey(address) }

func tunnelHost(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return strings.ToLower(address)
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

func tunnelFlow(address, errText string, at time.Time) *traffic.Flow {
	flow := &traffic.Flow{Error: errText, Request: &traffic.HttpRequest{Method: egressTunnelMethod, Url: tunnelURL(address), Protocol: "tcp"}}
	flow.Timestamp = timestamppb.New(at)
	return flow
}

// tunnelDialFailureReason：隧道直连目标失败的固定类别（不含底层错误原文/地址）。
func tunnelDialFailureReason(err error) string {
	var networkError net.Error
	var dnsError *net.DNSError
	category := "其它连接错误"
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		category = "超时"
	case errors.As(err, &dnsError):
		category = "DNS解析失败"
	case errors.Is(err, syscall.ECONNREFUSED):
		category = "连接被拒绝"
	}
	return "未建立隧道：连接目标失败（" + category + "），未发送"
}

// recordTunnelFailure 写一条隧道未建立的 CONNECT 记录（sent=false）。
func (e *egressEndpoint) recordTunnelFailure(route egressRoute, taskID, address string, mark *EgressProxyMark, reason string, startedAt time.Time) {
	ctx, cancel := context.WithTimeout(e.store.withSessionTenant(context.Background(), route.sessionID), 5*time.Second)
	defer cancel()
	if taskID == "" && route.sessionID != "" {
		if task, err := e.store.egressTaskForSession(ctx, route.sessionID); err == nil && task != nil {
			taskID = task.ID
		}
	}
	now := e.now().UTC().Format(time.RFC3339Nano)
	model := &egressFlowModel{
		TaskID: taskID, SessionID: route.sessionID, TurnID: route.turnID, CallID: route.callID, Tool: route.tool,
		Method: egressTunnelMethod, URL: tunnelURL(address), Host: tunnelHost(address), Decision: egressAllowed, Error: reason,
		CreatedAt: startedAt.Format(time.RFC3339Nano), CompletedAt: sql.NullString{String: now, Valid: true},
	}
	model.Sent.Valid = true // sent=false：隧道未建立，目标没有收到任何字节。
	if err := e.store.insertEgressFlow(ctx, model, tunnelFlow(address, reason, startedAt), mark); err != nil {
		log.Printf("wscyber: 写出口隧道失败记录失败")
	}
}

// egressTunnelConn 包装隧道的上游连接：计字节、按首段数据分流、原始 TCP 时写/补记录。
type egressTunnelConn struct {
	net.Conn
	e         *egressEndpoint
	route     egressRoute
	taskID    string
	address   string
	mark      *EgressProxyMark
	startedAt time.Time

	written, read atomic.Int64
	kind          atomic.Int32
	decideOnce    sync.Once
	inserted      chan struct{} // 原始 TCP 记录写入完成（成功与否）后关闭
	recordID      atomic.Pointer[string]
	closeOnce     sync.Once
}

func newEgressTunnelConn(e *egressEndpoint, conn net.Conn, route egressRoute, taskID, address string, mark *EgressProxyMark, startedAt time.Time) *egressTunnelConn {
	return &egressTunnelConn{Conn: conn, e: e, route: route, taskID: taskID, address: address, mark: mark, startedAt: startedAt, inserted: make(chan struct{})}
}

func (c *egressTunnelConn) decide(kind tunnelKind) {
	c.decideOnce.Do(func() {
		c.kind.Store(int32(kind))
		if kind != tunnelRaw {
			close(c.inserted)
			return
		}
		go c.insert()
	})
}

func (c *egressTunnelConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.read.Add(int64(n))
		c.decide(tunnelRaw) // 目标先发数据（SSH/SMTP/MySQL 等）：上游原样直通
	}
	return n, err
}

func (c *egressTunnelConn) Write(p []byte) (int, error) {
	if len(p) > 0 && tunnelKind(c.kind.Load()) == tunnelUndecided {
		c.decide(classifyTunnelWrite(p))
	}
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.written.Add(int64(n))
	}
	return n, err
}

func (c *egressTunnelConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() {
		c.decide(tunnelRaw) // 关闭前没有任何数据：隧道已建立但空闲，也按原始 TCP 记一条
		if tunnelKind(c.kind.Load()) == tunnelRaw {
			go c.complete()
		}
	})
	return err
}

func (c *egressTunnelConn) insert() {
	defer close(c.inserted)
	ctx, cancel := context.WithTimeout(c.e.store.withSessionTenant(context.Background(), c.route.sessionID), 5*time.Second)
	defer cancel()
	model := &egressFlowModel{
		TaskID: c.taskID, SessionID: c.route.sessionID, TurnID: c.route.turnID, CallID: c.route.callID, Tool: c.route.tool,
		Method: egressTunnelMethod, URL: tunnelURL(c.address), Host: tunnelHost(c.address), Decision: egressAllowed,
		CreatedAt: c.startedAt.Format(time.RFC3339Nano),
	}
	model.Sent.Bool, model.Sent.Valid = true, true // 隧道已建立即视为已发送
	if err := c.e.store.insertEgressFlow(ctx, model, tunnelFlow(c.address, "", c.startedAt), c.mark); err != nil {
		log.Printf("wscyber: 写出口隧道记录失败")
		return
	}
	id := model.ID
	c.recordID.Store(&id)
}

// complete 在隧道关闭后补字节数与完成时间（等建立时的记录先写完）。
func (c *egressTunnelConn) complete() {
	<-c.inserted
	id := c.recordID.Load()
	if id == nil {
		return
	}
	ctx, cancel := context.WithTimeout(c.e.store.withSessionTenant(context.Background(), c.route.sessionID), 5*time.Second)
	defer cancel()
	completedAt := c.e.now().UTC().Format(time.RFC3339Nano)
	if err := c.e.store.completeEgressTunnel(ctx, *id, c.written.Load(), c.read.Load(), completedAt); err != nil {
		log.Printf("wscyber: 补写出口隧道字节数失败")
	}
}

// completeEgressTunnel 补原始 TCP 隧道记录的上下行字节数与完成时间（只更新本记录这三列）。
func (s *taskStore) completeEgressTunnel(ctx context.Context, id string, requestBytes, responseBytes int64, completedAt string) error {
	return s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*egressFlowModel)(nil)).
			Set("request_bytes = ?", requestBytes).Set("response_bytes = ?", responseBytes).Set("completed_at = ?", completedAt).
			Where("id = ? AND method = ? AND completed_at IS NULL", id, egressTunnelMethod).Exec(ctx)
		return err
	})
}
