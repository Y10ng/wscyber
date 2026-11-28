package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	filepb "github.com/chainreactors/cyber/aop/file"
	ptypb "github.com/chainreactors/cyber/aop/pty"
	coreextension "github.com/chainreactors/cyber/core/extension"
	"github.com/chainreactors/cyber/core/types"
	"github.com/chainreactors/cyber/exts/guardrail"
	"github.com/chainreactors/cyber/exts/jev"
	webext "github.com/chainreactors/cyber/exts/web"
	"github.com/chainreactors/cyber/pkg/aopws"
	webpkg "github.com/chainreactors/cyber/pkg/web"
	webservice "github.com/chainreactors/cyber/pkg/web/service"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	protobuf "google.golang.org/protobuf/proto"

	"wscyber/native/internal/testdb"
)

// P5b 身份链路（native/TENANCY.md §3.2、§3.3）：真实 Hub（fixture 节点）+ 两租户。全部为合成数据。
//   - /cyber.rpc.* 与 /api/ 无凭据 401；
//   - 访问密钥 + X-WSCyber-Tenant 的 WS 连接身份带到每条消息：OpenSession 落该租户；
//   - 他租户 session_id 的 Run/Cancel/Close/ListEvents/WatchEvents/命令/guardrail/JEV/Upload 全部 NOT_FOUND 类失败；
//   - PTY：浏览器 cookie（占位 admin）与访问密钥（system）可用；这里只验非管理员身份被拒由 overlay 单测覆盖；
//   - Connect 一元调用带同一身份（SessionService/GetSession 他租户 NotFound、ListSessions 只见本租户）；
//   - 未知租户头 400；不带租户头的访问密钥（system("")）不能新建会话。
func TestTenantTransportIdentity(t *testing.T) {
	opts, key := testOptions(t)
	opts.fixtureNode, opts.fixtureReport = true, &fixtureNodeReport{}
	addTenantForTest(t, opts.database.DSN(), "t-beta")
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- serveLocalHub(ctx, opts, func(addr string) { ready <- addr }) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("hub did not stop")
		}
	}()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(15 * time.Second):
		t.Fatal("hub startup timeout")
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 5 * time.Second}
	call := func(path, tenant, auth, body string) (int, string, http.Header) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://"+addr+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		if tenant != "" {
			req.Header.Set("X-WSCyber-Tenant", tenant)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw), res.Header
	}
	// 门禁：/cyber.rpc.* 与 /api/ 无凭据或错凭据 401。
	for _, path := range []string{"/cyber.rpc.chat.SessionService/ListSessions", "/cyber.rpc.agent.AgentService/ListAgents", "/cyber.rpc.aop.AOPService/Connect", "/cyber.rpc.config.ConfigService/GetConfig", "/api/webapi/task-list"} {
		for _, auth := range []string{"", "wrong-key"} {
			if status, raw, _ := call(path, "", auth, "{}"); status != http.StatusUnauthorized {
				t.Fatalf("%s auth=%q = %d %s, want 401", path, auth, status, raw)
			}
		}
	}
	// 未知租户 400；回显租户头。
	if status, raw, _ := call("/cyber.rpc.chat.SessionService/ListSessions", "no-such-tenant", key, "{}"); status != http.StatusBadRequest {
		t.Fatalf("unknown tenant = %d %s", status, raw)
	}
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+addr+"/api/webapi/task-list", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-WSCyber-Tenant", "t-beta")
	if res, err := client.Do(req); err != nil || res.StatusCode != 200 || res.Header.Get("X-WSCyber-Tenant") != "t-beta" {
		t.Fatalf("echo tenant: %v %v", res, err)
	} else {
		res.Body.Close()
	}
	req, _ = http.NewRequestWithContext(t.Context(), "GET", "http://"+addr+"/api/webapi/task-list", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	if res, err := client.Do(req); err != nil || res.StatusCode != 200 || res.Header.Get("X-WSCyber-Tenant") != "*" {
		t.Fatalf("echo all tenants: %v %v", res, err)
	} else {
		res.Body.Close()
	}
	waitFixtureNode(t, addr, key)

	alpha := dialTenant(t, addr, key, "default")
	beta := dialTenant(t, addr, key, "t-beta")
	none := dialTenant(t, addr, key, "")
	// system("") 不能新建会话（ErrTenantRequired → OPEN_SESSION_FAILED）。
	if failure := none.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{NodeId: fixtureNodeID, SessionId: "no-tenant-session"}}}); failure.GetCode() != "OPEN_SESSION_FAILED" || !strings.Contains(failure.GetMessage(), "tenant_required") {
		t.Fatalf("open without tenant = %v", failure)
	}
	opened := alpha.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{NodeId: fixtureNodeID, SessionId: "alpha-session", Title: "甲方会话"}}})
	if opened.GetOpenSessionResponse().GetAccepted().GetId() != "alpha-session" {
		t.Fatalf("alpha open = %v", opened)
	}
	if tenant := sessionTenantOf(t, opts.database.DSN(), "alpha-session"); tenant != "default" {
		t.Fatalf("alpha session tenant = %q", tenant)
	}
	// B 打开同一 session_id：撞库失败（TENANCY §2.4，上游表现为 OPEN_SESSION_FAILED）。
	if failure := beta.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{NodeId: fixtureNodeID, SessionId: "alpha-session"}}}); failure.GetCode() != "OPEN_SESSION_FAILED" {
		t.Fatalf("beta reopen alpha id = %v", failure)
	}
	// B 对 A 的会话：全部 NOT_FOUND。
	notFound := func(label string, message *aop.ProtocolMessage, check func(*aop.ProtocolMessage) bool) {
		t.Helper()
		answer := beta.call(message)
		if !check(answer) {
			t.Fatalf("%s: beta got %v", label, answer)
		}
	}
	notFound("RunTurn", &aop.ProtocolMessage{Message: &aop.ProtocolMessage_RunTurnRequest{RunTurnRequest: &aop.RunTurnRequest{SessionId: "alpha-session", TurnId: "x", Input: &aop.Message{Role: "user", Content: []*aop.Content{aop.Text("x")}}}}},
		func(m *aop.ProtocolMessage) bool {
			return m.GetRunTurnResponse().GetRejected().GetCode() == "NOT_FOUND"
		})
	notFound("CancelTurn", &aop.ProtocolMessage{Message: &aop.ProtocolMessage_CancelTurnRequest{CancelTurnRequest: &aop.CancelTurnRequest{SessionId: "alpha-session", TurnId: "x"}}},
		func(m *aop.ProtocolMessage) bool {
			return m.GetCancelTurnResponse().GetRejected().GetCode() == "NOT_FOUND"
		})
	notFound("CloseSession", &aop.ProtocolMessage{Message: &aop.ProtocolMessage_CloseSessionRequest{CloseSessionRequest: &aop.CloseSessionRequest{SessionId: "alpha-session"}}},
		func(m *aop.ProtocolMessage) bool {
			return m.GetCloseSessionResponse().GetRejected().GetCode() == "NOT_FOUND"
		})
	// ListEvents：dispatch 守卫（上游不先查会话）→ LIST_EVENTS_FAILED（session not found）。
	if failure := beta.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_ListEventsRequest{ListEventsRequest: &aop.ListEventsRequest{SessionId: "alpha-session", Limit: 10}}}); failure.GetCode() != "LIST_EVENTS_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("ListEvents cross-tenant = %v", failure)
	}
	// Connect SessionService/ListEvents 走上游 API（无守卫）：RLS 下他租户会话事件为空，不泄露。
	if failure := beta.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_WatchEventsRequest{WatchEventsRequest: &aop.WatchEventsRequest{SessionId: "alpha-session"}}}); failure.GetCode() != "WATCH_EVENTS_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("WatchEvents = %v", failure)
	}
	if failure := beta.failureAny(&types.CommandProtocolMessage{Message: &types.CommandProtocolMessage_Request{Request: &types.CommandRequest{SessionId: "alpha-session", Line: "/help"}}}); failure.GetCode() != "COMMAND_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("command = %v", failure)
	}
	if failure := beta.failureAny(&guardrail.ProtocolMessage{Message: &guardrail.ProtocolMessage_Pending{Pending: &guardrail.PendingRequest{SessionId: "alpha-session"}}}); failure.GetCode() != "GUARDRAIL_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("guardrail pending = %v", failure)
	}
	if failure := beta.failureAny(&guardrail.ProtocolMessage{Message: &guardrail.ProtocolMessage_Resolve{Resolve: &guardrail.ResolveRequest{SessionId: "alpha-session", OperationId: "op", Approve: true}}}); failure.GetCode() != "GUARDRAIL_FAILED" {
		t.Fatalf("guardrail resolve = %v", failure)
	}
	if failure := beta.failureAny(&jev.ProtocolMessage{Message: &jev.ProtocolMessage_Request{Request: &jev.GetLibraryRequest{SessionId: "alpha-session"}}}); failure.GetCode() != "JEV_QUERY_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("jev = %v", failure)
	}
	if failure := beta.failureAny(&filepb.ProtocolMessage{Message: &filepb.ProtocolMessage_UploadRequest{UploadRequest: &filepb.UploadRequest{SessionId: "alpha-session", Filename: "x.txt", Data: []byte("x")}}}); failure.GetCode() != "FILE_UPLOAD_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("upload = %v", failure)
	}
	// A 自己的 WatchEvents 照常（守卫不误伤）。
	watch := alpha.send(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_WatchEventsRequest{WatchEventsRequest: &aop.WatchEventsRequest{SessionId: "alpha-session"}}})
	alpha.send(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_CancelOperation{CancelOperation: &aop.CancelOperation{TargetId: watch}}})
	if listed := alpha.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_ListEventsRequest{ListEventsRequest: &aop.ListEventsRequest{SessionId: "alpha-session", Limit: 10}}}); listed.GetListEventsResponse() == nil {
		t.Fatalf("alpha ListEvents = %v", listed)
	}
	// PTY：system（访问密钥）可用；路由到不存在的节点只得 detached，而非 PTY_DENIED。
	if failure := beta.tryFailureAny(&ptypb.ProtocolMessage{Message: &ptypb.ProtocolMessage_Open{Open: &ptypb.Open{StreamId: "pty-1", NodeId: "no-such-node"}}}); failure != nil && failure.GetCode() == "PTY_DENIED" {
		t.Fatalf("system PTY denied: %v", failure)
	}

	// Connect 一元：同一身份。
	status, raw, _ := call("/cyber.rpc.chat.SessionService/GetSession", "t-beta", key, `{"session_id":"alpha-session"}`)
	if status != http.StatusNotFound || !strings.Contains(raw, "not_found") {
		t.Fatalf("connect GetSession cross-tenant = %d %s", status, raw)
	}
	status, raw, _ = call("/cyber.rpc.chat.SessionService/GetSession", "default", key, `{"session_id":"alpha-session"}`)
	if status != http.StatusOK || !strings.Contains(raw, "alpha-session") {
		t.Fatalf("connect GetSession own = %d %s", status, raw)
	}
	status, raw, _ = call("/cyber.rpc.chat.SessionService/ListSessions", "t-beta", key, `{}`)
	if status != http.StatusOK || strings.Contains(raw, "alpha-session") {
		t.Fatalf("connect ListSessions beta = %d %s", status, raw)
	}
	status, raw, _ = call("/cyber.rpc.chat.SessionService/ListSessions", "", key, `{}`)
	if status != http.StatusOK || !strings.Contains(raw, "alpha-session") {
		t.Fatalf("connect ListSessions all tenants = %d %s", status, raw)
	}
	// Connect 流（AOPService/Connect）同样带身份：经 Connect 的 B 不能看 A 的会话事件。
	status, raw, _ = call("/cyber.rpc.chat.SessionService/DeleteSession", "t-beta", key, `{"request_id":"del-x","session_id":"alpha-session"}`)
	if status != http.StatusOK || !strings.Contains(raw, "NOT_FOUND") {
		t.Fatalf("connect DeleteSession cross-tenant = %d %s", status, raw)
	}
}

type tenantWire struct {
	t      *testing.T
	stream *aopws.Stream
	seq    int
}

func dialTenant(t *testing.T, addr, key, tenant string) *tenantWire {
	t.Helper()
	headers := http.Header{"Authorization": {"Bearer " + key}}
	if tenant != "" {
		headers.Set("X-WSCyber-Tenant", tenant)
	}
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	conn, response, err := dialer.DialContext(t.Context(), "ws://"+addr+webpkg.ApplicationWebSocketPath, headers)
	if response != nil {
		response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	stream, err := aopws.New(t.Context(), conn, aopws.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Close() })
	return &tenantWire{t: t, stream: stream}
}

func (w *tenantWire) send(message protobuf.Message) string {
	w.t.Helper()
	w.seq++
	id := fmt.Sprintf("tenant-req-%d", w.seq)
	envelope, err := aop.Wrap(id, "", message)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.stream.Send(envelope); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// reply 等待 id 的第一条回复（超时返回 nil）。
func (w *tenantWire) reply(id string, wait time.Duration) protobuf.Message {
	w.t.Helper()
	type result struct {
		message protobuf.Message
		err     error
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		ch := make(chan result, 1)
		go func() {
			envelope, err := w.stream.Recv()
			if err != nil {
				ch <- result{err: err}
				return
			}
			if envelope.ReplyTo != id {
				ch <- result{}
				return
			}
			message, err := aop.Unwrap(envelope)
			ch <- result{message, err}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				w.t.Fatal(r.err)
			}
			if r.message != nil {
				return r.message
			}
		case <-time.After(time.Until(deadline)):
			return nil
		}
	}
	return nil
}

func (w *tenantWire) call(message *aop.ProtocolMessage) *aop.ProtocolMessage {
	w.t.Helper()
	answer, _ := w.reply(w.send(message), 10*time.Second).(*aop.ProtocolMessage)
	if answer == nil {
		w.t.Fatal("no reply")
	}
	return answer
}

func (w *tenantWire) failure(message *aop.ProtocolMessage) *aop.ProtocolError {
	w.t.Helper()
	return w.failureAny(message)
}

func (w *tenantWire) failureAny(message protobuf.Message) *aop.ProtocolError {
	w.t.Helper()
	failure := w.tryFailureAny(message)
	if failure == nil {
		w.t.Fatal("expected protocol error")
	}
	return failure
}

// tryFailureAny 返回 id 的协议错误回复；非错误回复或超时返回 nil。
func (w *tenantWire) tryFailureAny(message protobuf.Message) *aop.ProtocolError {
	w.t.Helper()
	answer := w.reply(w.send(message), 3*time.Second)
	protocol, _ := answer.(*aop.ProtocolMessage)
	return protocol.GetProtocolError()
}

func waitFixtureNode(t *testing.T, addr, key string) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 3 * time.Second}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://"+addr+"/cyber.rpc.agent.AgentService/ListAgents", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := client.Do(req)
		if err != nil {
			continue
		}
		var body struct {
			Agents []json.RawMessage `json:"agents"`
		}
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		for _, agent := range body.Agents {
			if strings.Contains(string(agent), fixtureNodeID) && strings.Contains(string(agent), `"provider"`) {
				return
			}
		}
	}
	t.Fatal("fixture node not ready")
}

// openSystemDB 打开会话默认 app.role=system、不设租户（system("")）的测试连接池。
func openSystemDB(t *testing.T, dsn string) *bun.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["app.role"] = "system"
	db := bun.NewDB(stdlib.OpenDB(*cfg), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func addTenantForTest(t *testing.T, dsn, id string) {
	t.Helper()
	if _, err := openSystemDB(t, dsn).NewRaw(`INSERT INTO tenants (id, name, created_at) VALUES (?, ?, '2026-11-28T00:00:00Z') ON CONFLICT DO NOTHING`, id, "租户 "+id).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func sessionTenantOf(t *testing.T, dsn, id string) string {
	t.Helper()
	var tenant string
	if err := openSystemDB(t, dsn).NewRaw(`SELECT tenant_id FROM chat_sessions WHERE id = ?`, id).Scan(t.Context(), &tenant); err != nil {
		t.Fatal(err)
	}
	return tenant
}

// pipeStream 是内存 aop.EnvelopeStream（直接驱动 ServeApplication，模拟带普通用户身份的连接）。
type pipeStream struct {
	in  chan *aop.Envelope
	out chan *aop.Envelope
}

func (p *pipeStream) Recv() (*aop.Envelope, error) {
	envelope, ok := <-p.in
	if !ok {
		return nil, io.EOF
	}
	return envelope, nil
}

func (p *pipeStream) Send(envelope *aop.Envelope) error {
	p.out <- envelope
	return nil
}

// PTY 只给管理员/系统身份（TENANCY §3.3）：普通用户连接收 PTY_DENIED；P5 浏览器（占位 admin）与访问密钥不受影响。
func TestTenantPTYRequiresAdministrator(t *testing.T) {
	database := testdb.New(t)
	extension := webext.New(webext.Config{Product: "pty-test", Database: database.DSN(), AccessKey: "pty-test-key"})
	set, err := coreextension.New(extension)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer set.Close(context.Background())
	service := extension.Service()
	for role, wantDenied := range map[string]bool{"user": true, "admin": false, "system": false} {
		stream := &pipeStream{in: make(chan *aop.Envelope, 4), out: make(chan *aop.Envelope, 4)}
		ctx := webservice.WithIdentity(t.Context(), webservice.Identity{Role: role, TenantID: "default"})
		done := make(chan error, 1)
		go func() { done <- service.ServeApplication(ctx, stream) }()
		envelope, _ := aop.Wrap("pty-open", "", &ptypb.ProtocolMessage{Message: &ptypb.ProtocolMessage_Open{Open: &ptypb.Open{StreamId: "s-" + role, NodeId: "no-node"}}})
		stream.in <- envelope
		var denied bool
		select {
		case reply := <-stream.out:
			message, _ := aop.Unwrap(reply)
			protocol, _ := message.(*aop.ProtocolMessage)
			denied = protocol.GetProtocolError().GetCode() == "PTY_DENIED"
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no PTY reply", role)
		}
		close(stream.in)
		<-done
		if denied != wantDenied {
			t.Fatalf("%s PTY denied = %v, want %v", role, denied, wantDenied)
		}
	}
}
