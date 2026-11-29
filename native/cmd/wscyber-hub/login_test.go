package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/pkg/aopws"
	webpkg "github.com/chainreactors/cyber/pkg/web"
	"github.com/gorilla/websocket"

	"wscyber/native/auth"
)

// P6a 用户链（native/TENANCY.md §10 P6a）：真实 Hub（fixture 节点）+ CLI 建号 → 登录 → 切换租户 →
// 普通用户越权 403/404 → 禁用即断线（已连 WebSocket 被断开）；审计记 actor_user_id。全部为合成数据。
func TestLoginUserChain(t *testing.T) {
	t.Cleanup(auth.SetHashParamsForTest(auth.Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	sweep := auth.DefaultSweepInterval
	auth.DefaultSweepInterval = 200 * time.Millisecond
	t.Cleanup(func() { auth.DefaultSweepInterval = sweep })
	opts, key := testOptions(t)
	opts.fixtureNode, opts.fixtureReport = true, &fixtureNodeReport{}
	dbFile := writeDatabaseURLFile(t, opts.database)

	// CLI（Hub 未启动：连库先迁移，此处已是最新）。
	cli := func(input string, args ...string) (string, error) {
		t.Helper()
		cliStdin = strings.NewReader(input)
		t.Cleanup(func() { cliStdin = nil })
		var out bytes.Buffer
		err := run(t.Context(), append(args, "--database-url-file", dbFile), &out)
		return out.String(), err
	}
	if out, err := cli("", "tenant", "add", "--id", "t-beta", "--name", "合成租户乙"); err != nil || !strings.Contains(out, "已创建租户 t-beta") {
		t.Fatalf("tenant add: %q %v", out, err)
	}
	if _, err := cli("admin-pass-123\n", "user", "add", "--admin", "--username", "root", "--display-name", "平台管理员", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli("alice-pass-123\n", "user", "add", "--tenant", "default", "--username", "alice", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli("bob-pass-1234\n", "user", "add", "--tenant", "t-beta", "--username", "bob", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli("other-pass-123\n", "user", "add", "--tenant", "default", "--username", "alice", "--password-stdin"); err == nil || !strings.Contains(err.Error(), "用户名已存在") {
		t.Fatalf("重复用户名: %v", err)
	}
	if _, err := cli("x-pass-12345\n", "user", "add", "--tenant", "no-such", "--username", "carol", "--password-stdin"); err == nil || !strings.Contains(err.Error(), "租户不存在") {
		t.Fatalf("不存在租户: %v", err)
	}
	if _, err := cli("short\n", "user", "add", "--tenant", "default", "--username", "dave", "--password-stdin"); err == nil {
		t.Fatal("短口令应被拒")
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
	browser := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar, Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	}
	do := func(c *http.Client, method, path, body string, headers ...string) (int, map[string]any, http.Header) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		if out == nil {
			out = map[string]any{"raw": string(raw)}
		}
		return res.StatusCode, out, res.Header
	}
	login := func(c *http.Client, user, pass string) {
		t.Helper()
		if status, body, _ := do(c, "POST", "/api/auth/login", `{"username":"`+user+`","password":"`+pass+`"}`); status != 200 {
			t.Fatalf("login %s = %d %v", user, status, body)
		}
	}
	taskBody := func(objective string) string {
		return `{"known_info":"合成","objective":"` + objective + `","authorization":{"confirmed":true,"origins":["https://alpha.example.test"]}}`
	}

	// 浏览器访问密钥登录被拒；bearer 有效。
	if status, body, _ := do(browser(), "POST", "/api/auth/login", `{"token":"`+key+`"}`); status != 400 || body["error"] != "access_key_login_disabled" {
		t.Fatalf("访问密钥浏览器登录 = %d %v", status, body)
	}
	if status, _, _ := do(browser(), "GET", "/api/webapi/task-list", "", "Authorization", "Bearer "+key, "X-WSCyber-Tenant", "t-beta"); status != 200 {
		t.Fatalf("bearer = %d", status)
	}

	admin := browser()
	login(admin, "root", "admin-pass-123")
	// 管理员默认进自己的工作区（TENANCY §16：首个管理员接手 default）；切到全部用户视图下新建任务 409 tenant_required；切到 t-beta 后建任务。
	if status, body, h := do(admin, "GET", "/api/auth/session", ""); status != 200 || body["tenant"].(map[string]any)["id"] != "default" || body["tenant"].(map[string]any)["mine"] != true || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("管理员默认工作区 = %d %v", status, body)
	}
	if status, body, h := do(admin, "POST", "/api/auth/tenant", `{"tenant_id":""}`); status != 200 || h.Get("X-WSCyber-Tenant") != "*" {
		t.Fatalf("切到全部用户 = %d %v", status, body)
	}
	if status, body, _ := do(admin, "PUT", "/api/webapi/tasks/root-all", taskBody("全部租户视图")); status != 409 || body["error"] != "tenant_required" {
		t.Fatalf("全部租户视图新建 = %d %v", status, body)
	}
	if status, body, h := do(admin, "POST", "/api/auth/tenant", `{"tenant_id":"t-beta"}`); status != 200 || h.Get("X-WSCyber-Tenant") != "t-beta" {
		t.Fatalf("切换 = %d %v", status, body)
	}
	if status, body, _ := do(admin, "PUT", "/api/webapi/tasks/beta-task", taskBody("乙方任务"), "X-WSCyber-Expect-Tenant", "t-beta"); status != 201 {
		t.Fatalf("t-beta 建任务 = %d %v", status, body)
	}
	if status, body, _ := do(admin, "PUT", "/api/webapi/tasks/beta-task-2", taskBody("乙方任务"), "X-WSCyber-Expect-Tenant", "default"); status != 409 || body["error"] != "tenant_changed" {
		t.Fatalf("期望租户不符 = %d %v", status, body)
	}
	listIDs := func(c *http.Client) string {
		_, body, _ := do(c, "GET", "/api/webapi/task-list", "")
		raw, _ := json.Marshal(body)
		return string(raw)
	}
	if ids := listIDs(admin); !strings.Contains(ids, "beta-task") {
		t.Fatalf("t-beta 列表 = %s", ids)
	}
	do(admin, "POST", "/api/auth/tenant", `{"tenant_id":"default"}`)
	if ids := listIDs(admin); strings.Contains(ids, "beta-task") {
		t.Fatalf("切换到 default 后列表仍含 t-beta 任务 = %s", ids)
	}

	// 普通用户：须先改口令（CLI 建号），之后越权 403/404。
	alice := browser()
	login(alice, "alice", "alice-pass-123")
	if status, body, _ := do(alice, "GET", "/api/webapi/task-list", ""); status != 403 || body["error"] != "password_change_required" {
		t.Fatalf("改口令前 = %d %v", status, body)
	}
	if status, body, _ := do(alice, "POST", "/api/auth/password", `{"current_password":"alice-pass-123","new_password":"alice-new-456"}`); status != 200 {
		t.Fatalf("改口令 = %d %v", status, body)
	}
	if status, body, _ := do(alice, "PUT", "/api/webapi/tasks/alice-task", taskBody("甲方任务")); status != 201 {
		t.Fatalf("alice 建任务 = %d %v", status, body)
	}
	for _, check := range []struct {
		method, path, body string
		want               int
		headers            []string
	}{
		{"GET", "/api/webapi/tasks/beta-task", "", 404, nil},
		{"GET", "/api/webapi/task-list", "", 403, []string{"X-WSCyber-Tenant", "t-beta"}},
		{"POST", "/api/auth/tenant", `{"tenant_id":"t-beta"}`, 403, nil},
		{"GET", "/api/auth/agent-token", "", 403, nil},
		{"POST", "/cyber.rpc.config.ConfigService/UpdateConfig", `{}`, 403, nil},
		{"POST", "/cyber.rpc.config.ConfigService/TestLLM", `{}`, 403, nil},
		{"POST", "/cyber.rpc.chat.SessionService/GetSession", `{"session_id":"nope"}`, 404, nil},
		{"GET", "/api/webapi/tasks/alice-task", "", 200, nil},
	} {
		if status, body, _ := do(alice, check.method, check.path, check.body, check.headers...); status != check.want {
			t.Errorf("alice %s %s = %d %v，期望 %d", check.method, check.path, status, body, check.want)
		}
	}
	if status, _, _ := do(admin, "GET", "/api/auth/agent-token", ""); status != 200 {
		t.Fatalf("admin agent-token = %d", status)
	}

	// 禁用即断线：alice 的已连 WebSocket 被断开，会话失效。
	header := http.Header{}
	u, _ := http.NewRequest("GET", base, nil)
	for _, c := range alice.Jar.Cookies(u.URL) {
		header.Add("Cookie", c.Name+"="+c.Value)
	}
	conn, response, err := (&websocket.Dialer{HandshakeTimeout: 3 * time.Second}).DialContext(t.Context(), "ws://"+addr+webpkg.ApplicationWebSocketPath, header)
	if response != nil {
		response.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stream, err := aopws.New(t.Context(), conn, aopws.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	wire := &tenantWire{t: t, stream: stream}
	if failure := wire.tryFailureAny(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_WatchEventsRequest{WatchEventsRequest: &aop.WatchEventsRequest{SessionId: "nope"}}}); failure == nil {
		t.Fatal("WS 未建立")
	}
	if _, err := cli("", "user", "disable", "--username", "alice"); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				close(closed)
				return
			}
		}
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("停用后已连 WebSocket 未断开")
	}
	if status, _, _ := do(alice, "GET", "/api/webapi/task-list", ""); status != 401 {
		t.Fatalf("停用后 = %d", status)
	}
	if status, body, _ := do(browser(), "POST", "/api/auth/login", `{"username":"alice","password":"alice-new-456"}`); status != 403 || body["error"] != "account_disabled" {
		t.Fatalf("停用后登录 = %d %v", status, body)
	}

	// 审计：alice 建任务记 actor_user_id；管理员建任务落 t-beta；CLI 停用记“命令行”。
	var rows []string
	db := openSystemDB(t, opts.database.DSN())
	r, err := db.QueryContext(t.Context(), `SELECT action || '|' || actor || '|' || actor_name || '|' || COALESCE(tenant_id, '') || '|' || (actor_user_id <> '')::text FROM webapi_audit_events ORDER BY at, id`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var s string
		_ = r.Scan(&s)
		rows = append(rows, s)
	}
	r.Close()
	joined := strings.Join(rows, "\n")
	for _, want := range []string{"task.create|user|alice|default|true", "task.create|user|平台管理员（root）|t-beta|true", "user.disable|system|命令行|default|false",
		"auth.login|user|alice|default|true", "auth.password_change|user|alice|default|true", "tenant.create|system|命令行||false"} {
		if !strings.Contains(joined, want) {
			t.Errorf("审计缺 %q：\n%s", want, joined)
		}
	}
}
