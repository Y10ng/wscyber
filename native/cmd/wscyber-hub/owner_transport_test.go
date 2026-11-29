package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	filepb "github.com/chainreactors/cyber/aop/file"
	"github.com/chainreactors/cyber/core/types"
	"github.com/chainreactors/cyber/exts/guardrail"
	"github.com/chainreactors/cyber/exts/jev"
	"github.com/chainreactors/cyber/pkg/aopws"
	webpkg "github.com/chainreactors/cyber/pkg/web"
	"github.com/gorilla/websocket"

	"wscyber/native/auth"
)

// P6a2 用户内隔离的真实 Hub 链路（native/TENANCY.md §15）：CLI 建首个管理员时回填升级前的无主数据；同租户
// alice/carol 用口令登录，carol 对 alice 的原生会话的 RunTurn/CancelTurn/CloseSession/ListEvents/WatchEvents/
// 命令/guardrail/JEV/Upload 全部 NOT_FOUND 类失败，Connect GetSession 404、ListSessions 不含；共享设置双方可改；
// 管理员看全部。全部为合成数据。
func TestOwnerTransportSameTenant(t *testing.T) {
	t.Cleanup(auth.SetHashParamsForTest(auth.Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	opts, key := testOptions(t)
	opts.fixtureNode, opts.fixtureReport = true, &fixtureNodeReport{}
	dbFile := writeDatabaseURLFile(t, opts.database)
	cli := func(input string, args ...string) (string, error) {
		t.Helper()
		cliStdin = strings.NewReader(input)
		t.Cleanup(func() { cliStdin = nil })
		var out bytes.Buffer
		err := run(t.Context(), append(args, "--database-url-file", dbFile), &out)
		return out.String(), err
	}
	// 升级前的无主数据（还没有任何管理员）：建首个管理员时回填给他（§15.7）。
	if _, err := cli("x-pass-123456\n", "user", "add", "--tenant", "default", "--username", "early", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	legacyDB := openSystemDB(t, opts.database.DSN())
	if _, err := legacyDB.ExecContext(t.Context(), `BEGIN; SELECT set_config('app.tenant_id', 'default', true);
INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('legacy-task', '', '升级前的任务', '["https://legacy.example.test"]', '', '2026-11-01T00:00:00Z'); COMMIT`); err != nil {
		t.Fatal(err)
	}
	ownerOf := func(query string, args ...any) string {
		t.Helper()
		var owner *string
		if err := openSystemDB(t, opts.database.DSN()).NewRaw(query, args...).Scan(t.Context(), &owner); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if owner == nil {
			return "<NULL>"
		}
		return *owner
	}
	if got := ownerOf(`SELECT owner_user_id FROM webapi_tasks WHERE id = 'legacy-task'`); got != "<NULL>" {
		t.Fatalf("回填前 %s", got)
	}
	out, err := cli("admin-pass-123\n", "user", "add", "--admin", "--username", "root", "--display-name", "平台管理员", "--password-stdin")
	if err != nil {
		t.Fatal(err)
	}
	rootID, _, _ := strings.Cut(out[strings.Index(out, "id ")+3:], "，")
	if got := ownerOf(`SELECT owner_user_id FROM webapi_tasks WHERE id = 'legacy-task'`); got != rootID {
		t.Fatalf("CLI 建首个管理员后旧任务应归 %s，得 %s（%q）", rootID, got, out)
	}
	if got := ownerOf(`SELECT actor_name FROM webapi_audit_events WHERE action = 'owner.backfill'`); got != auth.ActorNameCLI {
		t.Fatalf("回填审计操作者 %s", got)
	}
	// 第二个管理员不再回填（只做一次）。
	if _, err := cli("admin2-pass-123\n", "user", "add", "--admin", "--username", "root2", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	var backfills int
	if err := openSystemDB(t, opts.database.DSN()).NewRaw(`SELECT count(*) FROM webapi_audit_events WHERE action = 'owner.backfill'`).Scan(t.Context(), &backfills); err != nil || backfills != 1 {
		t.Fatalf("回填次数 %d %v", backfills, err)
	}
	// 个人工作区（TENANCY §16.1）：首个管理员接手 default；之后的管理员与不带 --tenant 的普通用户各建 ws-<用户名>（名称＝显示名）。
	if out, err := cli("dave-pass-1234\n", "user", "add", "--username", "dave", "--display-name", "戴夫", "--password-stdin"); err != nil || !strings.Contains(out, "个人工作区 ws-dave") {
		t.Fatalf("user add 无 --tenant = %q %v", out, err)
	}
	if got := ownerOf(`SELECT string_agg(u.username || '=' || u.tenant_id || '/' || t.name || '/' || COALESCE(t.workspace_user_id = u.id, false)::text, ',' ORDER BY u.username) FROM users u JOIN tenants t ON t.id = u.tenant_id WHERE u.username IN ('root', 'root2', 'dave', 'early')`); got != "dave=ws-dave/戴夫/true,early=default/平台管理员/false,root=default/平台管理员/true,root2=ws-root2/root2/true" {
		t.Fatalf("工作区 = %s", got)
	}
	for _, user := range []string{"alice", "carol"} {
		if _, err := cli(user+"-pass-123\n", "user", "add", "--tenant", "default", "--username", user, "--password-stdin"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := openSystemDB(t, opts.database.DSN()).NewRaw(`UPDATE users SET must_change_password = false`).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}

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
	base := "http://" + addr
	type browserClient struct {
		*http.Client
		jar *cookiejar.Jar
	}
	login := func(user, pass string) browserClient {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		c := browserClient{&http.Client{Jar: jar, Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}, jar}
		req, _ := http.NewRequestWithContext(t.Context(), "POST", base+"/api/auth/login", strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
		req.Header.Set("Content-Type", "application/json")
		res, err := c.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("login %s: %v %v", user, res, err)
		}
		res.Body.Close()
		return c
	}
	do := func(c browserClient, method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	dial := func(c browserClient) *tenantWire {
		t.Helper()
		u, _ := url.Parse(base)
		header := http.Header{}
		for _, cookie := range c.jar.Cookies(u) {
			header.Add("Cookie", cookie.String())
		}
		dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
		conn, response, err := dialer.DialContext(t.Context(), "ws://"+addr+webpkg.ApplicationWebSocketPath, header)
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
	waitFixtureNode(t, addr, key)
	alice, carol, root := login("alice", "alice-pass-123"), login("carol", "carol-pass-123"), login("root", "admin-pass-123")
	var aliceID string
	if err := openSystemDB(t, opts.database.DSN()).NewRaw(`SELECT id FROM users WHERE username = 'alice'`).Scan(t.Context(), &aliceID); err != nil {
		t.Fatal(err)
	}

	// 原生会话：alice 开，归 alice。
	aliceWire, carolWire, rootWire := dial(alice), dial(carol), dial(root)
	// 每条连接的请求 ID 各不相同（请求账本主键全局唯一；真实客户端用随机 ID）。
	carolWire.seq, rootWire.seq = 1000, 2000
	opened := aliceWire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{NodeId: fixtureNodeID, SessionId: "alice-session", Title: "alice 的对话"}}})
	if opened.GetOpenSessionResponse().GetAccepted().GetId() != "alice-session" {
		t.Fatalf("alice open = %v", opened)
	}
	if got := ownerOf(`SELECT owner_user_id FROM chat_sessions WHERE id = 'alice-session'`); got != aliceID {
		t.Fatalf("会话所有者 %s，期望 %s", got, aliceID)
	}
	notFound := func(label string, message *aop.ProtocolMessage, check func(*aop.ProtocolMessage) bool) {
		t.Helper()
		if answer := carolWire.call(message); !check(answer) {
			t.Fatalf("%s: carol got %v", label, answer)
		}
	}
	notFound("RunTurn", &aop.ProtocolMessage{Message: &aop.ProtocolMessage_RunTurnRequest{RunTurnRequest: &aop.RunTurnRequest{SessionId: "alice-session", TurnId: "x", Input: &aop.Message{Role: "user", Content: []*aop.Content{aop.Text("x")}}}}},
		func(m *aop.ProtocolMessage) bool {
			return m.GetRunTurnResponse().GetRejected().GetCode() == "NOT_FOUND"
		})
	notFound("CancelTurn", &aop.ProtocolMessage{Message: &aop.ProtocolMessage_CancelTurnRequest{CancelTurnRequest: &aop.CancelTurnRequest{SessionId: "alice-session", TurnId: "x"}}},
		func(m *aop.ProtocolMessage) bool {
			return m.GetCancelTurnResponse().GetRejected().GetCode() == "NOT_FOUND"
		})
	notFound("CloseSession", &aop.ProtocolMessage{Message: &aop.ProtocolMessage_CloseSessionRequest{CloseSessionRequest: &aop.CloseSessionRequest{SessionId: "alice-session"}}},
		func(m *aop.ProtocolMessage) bool {
			return m.GetCloseSessionResponse().GetRejected().GetCode() == "NOT_FOUND"
		})
	if failure := carolWire.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_ListEventsRequest{ListEventsRequest: &aop.ListEventsRequest{SessionId: "alice-session", Limit: 10}}}); failure.GetCode() != "LIST_EVENTS_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("ListEvents = %v", failure)
	}
	if failure := carolWire.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_WatchEventsRequest{WatchEventsRequest: &aop.WatchEventsRequest{SessionId: "alice-session"}}}); failure.GetCode() != "WATCH_EVENTS_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("WatchEvents = %v", failure)
	}
	if failure := carolWire.failureAny(&types.CommandProtocolMessage{Message: &types.CommandProtocolMessage_Request{Request: &types.CommandRequest{SessionId: "alice-session", Line: "/help"}}}); failure.GetCode() != "COMMAND_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("command = %v", failure)
	}
	if failure := carolWire.failureAny(&guardrail.ProtocolMessage{Message: &guardrail.ProtocolMessage_Pending{Pending: &guardrail.PendingRequest{SessionId: "alice-session"}}}); failure.GetCode() != "GUARDRAIL_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("guardrail pending = %v", failure)
	}
	if failure := carolWire.failureAny(&guardrail.ProtocolMessage{Message: &guardrail.ProtocolMessage_Resolve{Resolve: &guardrail.ResolveRequest{SessionId: "alice-session", OperationId: "op", Approve: true}}}); failure.GetCode() != "GUARDRAIL_FAILED" {
		t.Fatalf("guardrail resolve = %v", failure)
	}
	if failure := carolWire.failureAny(&jev.ProtocolMessage{Message: &jev.ProtocolMessage_Request{Request: &jev.GetLibraryRequest{SessionId: "alice-session"}}}); failure.GetCode() != "JEV_QUERY_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("jev = %v", failure)
	}
	if failure := carolWire.failureAny(&filepb.ProtocolMessage{Message: &filepb.ProtocolMessage_UploadRequest{UploadRequest: &filepb.UploadRequest{SessionId: "alice-session", Filename: "x.txt", Data: []byte("x")}}}); failure.GetCode() != "FILE_UPLOAD_FAILED" || !strings.Contains(failure.GetMessage(), "not found") {
		t.Fatalf("upload = %v", failure)
	}
	// carol 打开同一 session_id：撞库失败（看不到 alice 的行）。
	if failure := carolWire.failure(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{NodeId: fixtureNodeID, SessionId: "alice-session"}}}); failure.GetCode() != "OPEN_SESSION_FAILED" {
		t.Fatalf("carol reopen alice id = %v", failure)
	}
	// alice 自己与管理员照常（守卫不误伤）；管理员操作不改会话所有者。
	if listed := aliceWire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_ListEventsRequest{ListEventsRequest: &aop.ListEventsRequest{SessionId: "alice-session", Limit: 10}}}); listed.GetListEventsResponse() == nil {
		t.Fatalf("alice ListEvents = %v", listed)
	}
	if listed := rootWire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_ListEventsRequest{ListEventsRequest: &aop.ListEventsRequest{SessionId: "alice-session", Limit: 10}}}); listed.GetListEventsResponse() == nil {
		t.Fatalf("admin ListEvents = %v", listed)
	}
	// Connect：carol GetSession 404、ListSessions 不含；alice 与管理员可见。
	if status, raw := do(carol, "POST", "/cyber.rpc.chat.SessionService/GetSession", `{"session_id":"alice-session"}`); status != http.StatusNotFound {
		t.Fatalf("carol GetSession = %d %s", status, raw)
	}
	if status, raw := do(carol, "POST", "/cyber.rpc.chat.SessionService/ListSessions", `{}`); status != 200 || strings.Contains(raw, "alice-session") {
		t.Fatalf("carol ListSessions = %d %s", status, raw)
	}
	if status, raw := do(carol, "POST", "/cyber.rpc.chat.SessionService/DeleteSession", `{"request_id":"del-c","session_id":"alice-session"}`); status != 200 || !strings.Contains(raw, "NOT_FOUND") {
		t.Fatalf("carol DeleteSession = %d %s", status, raw)
	}
	for name, c := range map[string]browserClient{"alice": alice, "admin": root} {
		if status, raw := do(c, "POST", "/cyber.rpc.chat.SessionService/ListSessions", `{}`); status != 200 || !strings.Contains(raw, "alice-session") {
			t.Fatalf("%s ListSessions = %d %s", name, status, raw)
		}
	}
	if got := ownerOf(`SELECT owner_user_id FROM chat_sessions WHERE id = 'alice-session'`); got != aliceID {
		t.Fatalf("会话所有者变了 %s", got)
	}

	// webapi 经口令会话：alice 的任务 carol 404；共享设置 carol 改、alice 读到；管理员看全部（含回填的旧任务）。
	taskBody := `{"known_info":"合成","objective":"alice 的任务","authorization":{"confirmed":true,"origins":["https://alice.example.test"]}}`
	if status, raw := do(alice, "PUT", "/api/webapi/tasks/alice-task", taskBody); status != 201 {
		t.Fatalf("alice 建任务 = %d %s", status, raw)
	}
	if got := ownerOf(`SELECT owner_user_id FROM webapi_tasks WHERE id = 'alice-task'`); got != aliceID {
		t.Fatalf("任务所有者 %s", got)
	}
	if status, _ := do(carol, "GET", "/api/webapi/tasks/alice-task", ""); status != 404 {
		t.Fatalf("carol 读 alice 的任务 = %d", status)
	}
	if _, raw := do(carol, "GET", "/api/webapi/task-list", ""); strings.Contains(raw, "alice-task") || strings.Contains(raw, "legacy-task") {
		t.Fatalf("carol 任务列表 %s", raw)
	}
	if status, raw := do(carol, "PUT", "/api/webapi/vuln-sla", `{"critical_days":5,"high_days":10,"medium_days":30,"low_days":90}`); status != 200 {
		t.Fatalf("carol 改 SLA = %d %s", status, raw)
	}
	if _, raw := do(alice, "GET", "/api/webapi/vuln-sla", ""); !strings.Contains(raw, `"critical_days":5`) {
		t.Fatalf("alice 读 SLA %s", raw)
	}
	status, raw := do(root, "GET", "/api/webapi/task-list", "")
	var list struct {
		Items []struct {
			TaskID      string `json:"task_id"`
			OwnerUserID string `json:"owner_user_id"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(raw), &list)
	owners := map[string]string{}
	for _, item := range list.Items {
		owners[item.TaskID] = item.OwnerUserID
	}
	if status != 200 || owners["alice-task"] != aliceID || owners["legacy-task"] != rootID {
		t.Fatalf("管理员任务列表 = %d %v", status, owners)
	}
}

// Hub 启动时回填（§15.7）：库里已有管理员（升级前的预览库：0012 之前建的 admin）而数据无主 → 启动即回填给最早的管理员。
func TestOwnerBackfillOnHubStart(t *testing.T) {
	opts, _ := testOptions(t)
	db := openSystemDB(t, opts.database.DSN())
	if _, err := db.ExecContext(t.Context(), `BEGIN;
INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES ('u-preview-admin', NULL, 'admin', '管理员', 'admin', 'x', '2026-11-20T00:00:00.000Z', 'x');
SELECT set_config('app.tenant_id', 'default', true);
INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('preview-task', '', '预览任务', '["https://preview.example.test"]', '', '2026-11-20T00:00:00Z');
COMMIT`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- serveLocalHub(ctx, opts, func(addr string) { ready <- addr }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(15 * time.Second):
		t.Fatal("hub startup timeout")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Error("hub did not stop")
	}
	var owner, actor string
	if err := db.NewRaw(`SELECT owner_user_id FROM webapi_tasks WHERE id = 'preview-task'`).Scan(t.Context(), &owner); err != nil || owner != "u-preview-admin" {
		t.Fatalf("启动回填 owner=%q %v", owner, err)
	}
	if err := db.NewRaw(`SELECT actor_name FROM webapi_audit_events WHERE action = 'owner.backfill'`).Scan(t.Context(), &actor); err != nil || actor != auth.ActorNameSystem {
		t.Fatalf("启动回填审计 %q %v", actor, err)
	}
}
