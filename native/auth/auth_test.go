package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
)

// 全部为合成数据：两租户 t-alpha / t-beta、用户 root（管理员）、alice@t-alpha、bob@t-beta。
func TestMain(m *testing.M) { testdb.Main(m) }

const testKey = "synthetic-access-key"

type fixture struct {
	t       *testing.T
	svc     *Service
	store   *Store
	server  *httptest.Server
	clock   *fakeClock
	userIDs map[string]string
	// held 记录长连接请求（模拟已连 WebSocket）：被取消时关闭对应通道。
	mu   sync.Mutex
	held map[string]chan struct{}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Cleanup(SetHashParamsForTest(Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	db := testdb.New(t).Open(t, "auth-test")
	store := NewStore(db)
	clock := &fakeClock{now: time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)}
	svc := NewService(store, testKey)
	svc.SetClock(clock.Now)
	f := &fixture{t: t, svc: svc, store: store, clock: clock, userIDs: map[string]string{}, held: map[string]chan struct{}{}}
	ctx := context.Background()
	for _, tenant := range []string{"t-alpha", "t-beta"} {
		if err := store.CreateTenant(ctx, tenant, "合成租户 "+tenant, cliActorForTest, clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []NewUser{
		{Username: "root", DisplayName: "平台管理员", Role: RoleAdmin, Password: "root-pass-123"},
		{Username: "alice", DisplayName: "Alice", Role: RoleUser, TenantID: "t-alpha", Password: "alice-pass-123"},
		{Username: "bob", DisplayName: "Bob", Role: RoleUser, TenantID: "t-beta", Password: "bob-pass-1234"},
	} {
		created, err := store.CreateUser(ctx, u, cliActorForTest, clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		f.userIDs[u.Username] = created.ID
	}
	if _, err := store.CreateUser(ctx, NewUser{Username: "alice", Role: RoleUser, TenantID: "t-alpha", Password: "another-pass"}, cliActorForTest, clock.Now()); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("重复用户名 = %v", err)
	}
	native := webservice.NewAuth(testKey)
	native.SetRequestAuthenticator(svc)
	mux := http.NewServeMux()
	native.RegisterRoutes(mux)
	echo := func(w http.ResponseWriter, r *http.Request) {
		identity, _ := webservice.IdentityFrom(r.Context())
		actor, _ := ActorFrom(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"role": identity.Role, "tenant": identity.TenantID, "user": identity.UserID, "actor": actor.Name})
	}
	for _, pattern := range []string{"/api/webapi/", "/cyber.rpc.", "/api/aop/node/ws", "/"} {
		mux.HandleFunc(pattern, echo)
	}
	mux.HandleFunc("/api/hold/{name}", func(w http.ResponseWriter, r *http.Request) {
		done := make(chan struct{})
		f.mu.Lock()
		f.held[r.PathValue("name")] = done
		f.mu.Unlock()
		<-r.Context().Done()
		close(done)
	})
	f.server = httptest.NewServer(native.Middleware(mux))
	t.Cleanup(f.server.Close)
	return f
}

var cliActorForTest = Actor{Kind: ActorKindSystem, Name: ActorNameCLI}

// client 是带 cookie 罐的浏览器模拟。
type client struct {
	f    *fixture
	http *http.Client
}

func (f *fixture) browser() *client {
	jar, _ := cookiejar.New(nil)
	return &client{f: f, http: &http.Client{Jar: jar, Timeout: 10 * time.Second}}
}

type response struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func (c *client) do(method, path, body string, headers map[string]string) response {
	c.f.t.Helper()
	req, _ := http.NewRequest(method, c.f.server.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.f.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := response{status: res.StatusCode, header: res.Header, raw: string(raw)}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

func (c *client) login(username, password string) response {
	c.f.t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	return c.do("POST", "/api/auth/login", string(body), nil)
}

func (c *client) mustLogin(username, password string) {
	c.f.t.Helper()
	if res := c.login(username, password); res.status != 200 {
		c.f.t.Fatalf("login %s = %d %s", username, res.status, res.raw)
	}
}

func bearer(tenant string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + testKey}
	if tenant != "" {
		h[webservice.TenantHeader] = tenant
	}
	return h
}

// hold 发起一个长连接请求（模拟已连 WebSocket），返回其结束通知。
func (c *client) hold(name string) <-chan struct{} {
	c.f.t.Helper()
	go func() {
		req, _ := http.NewRequest("GET", c.f.server.URL+"/api/hold/"+name, nil)
		res, err := c.http.Do(req)
		if err == nil {
			res.Body.Close()
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		c.f.mu.Lock()
		done := c.f.held[name]
		c.f.mu.Unlock()
		if done != nil {
			return done
		}
	}
	c.f.t.Fatalf("长连接 %s 未建立", name)
	return nil
}

func closedWithin(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

func auditActions(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	err := s.tx(context.Background(), true, func(ctx context.Context, tx bun.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT action || '|' || actor || '|' || actor_user_id || '|' || actor_name || '|' || COALESCE(tenant_id, '') FROM webapi_audit_events ORDER BY at, id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func containsPrefix(list []string, prefix string) bool {
	for _, item := range list {
		if strings.HasPrefix(item, prefix) {
			return true
		}
	}
	return false
}

func TestLoginLogoutAndSession(t *testing.T) {
	f := newFixture(t)
	b := f.browser()
	if res := b.do("GET", "/api/auth/session", "", nil); res.status != 200 || res.body["authenticated"] != false {
		t.Fatalf("未登录 session = %d %s", res.status, res.raw)
	}
	if res := b.do("GET", "/api/webapi/x", "", nil); res.status != 401 {
		t.Fatalf("未登录业务接口 = %d", res.status)
	}
	// 模拟管理员新建/重置后的“须先改口令”（§12 Q9）。
	if err := f.store.tx(context.Background(), false, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE users SET must_change_password = true WHERE username = 'alice'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	res := b.login("Alice", "alice-pass-123") // 用户名不区分大小写
	if res.status != 200 || res.body["authenticated"] != true || res.body["auth_kind"] != "password" || res.body["must_change_password"] != true {
		t.Fatalf("login = %d %s", res.status, res.raw)
	}
	user := res.body["user"].(map[string]any)
	tenant := res.body["tenant"].(map[string]any)
	if user["username"] != "alice" || user["role"] != "user" || tenant["id"] != "t-alpha" || len(res.body["tenants"].([]any)) != 1 {
		t.Fatalf("payload = %s", res.raw)
	}
	cookie := res.header.Get("Set-Cookie")
	for _, attr := range []string{"cyber_session=", "HttpOnly", "SameSite=Strict", "Path=/", "Max-Age=604800"} {
		if !strings.Contains(cookie, attr) {
			t.Fatalf("cookie 缺 %s: %s", attr, cookie)
		}
	}
	if strings.Contains(cookie, "Secure") {
		t.Fatal("HTTP 下不应 Secure")
	}
	// CLI 建的普通用户须先改口令：业务接口 403，session/password 可用。
	if res := b.do("GET", "/api/webapi/x", "", nil); res.status != 403 || res.body["error"] != "password_change_required" {
		t.Fatalf("改口令前业务接口 = %d %s", res.status, res.raw)
	}
	if res := b.do("POST", "/api/auth/password", `{"current_password":"alice-pass-123","new_password":"alice"}`, nil); res.status != 400 || res.body["error"] != "password_rule" {
		t.Fatalf("口令规则 = %d %s", res.status, res.raw)
	}
	if res := b.do("POST", "/api/auth/password", `{"current_password":"alice-pass-123","new_password":"alice-new-456"}`, nil); res.status != 200 || res.body["must_change_password"] != false {
		t.Fatalf("改口令 = %d %s", res.status, res.raw)
	}
	res = b.do("GET", "/api/webapi/x", "", nil)
	if res.status != 200 || res.body["role"] != "user" || res.body["tenant"] != "t-alpha" || res.body["user"] != f.userIDs["alice"] || res.body["actor"] != "Alice（alice）" ||
		res.header.Get(webservice.TenantHeader) != "t-alpha" {
		t.Fatalf("身份 = %d %s", res.status, res.raw)
	}
	if res := b.do("POST", "/api/auth/logout", "", nil); res.status != 200 || !strings.Contains(res.header.Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("logout = %d %v", res.status, res.header)
	}
	if res := b.do("GET", "/api/webapi/x", "", nil); res.status != 401 {
		t.Fatalf("登出后 = %d", res.status)
	}
	actions := auditActions(t, f.store)
	for _, want := range []string{"user.create|system||命令行|", "tenant.create|system||命令行|", "auth.login|user|" + f.userIDs["alice"] + "|Alice（alice）|t-alpha",
		"auth.password_change|user|" + f.userIDs["alice"], "auth.logout|user|" + f.userIDs["alice"]} {
		if !containsPrefix(actions, want) {
			t.Fatalf("审计缺 %s：%v", want, actions)
		}
	}
}

func TestLoginFailuresAndLock(t *testing.T) {
	f := newFixture(t)
	b := f.browser()
	if res := b.login("nobody", "whatever-123"); res.status != 401 || res.body["error"] != "invalid_credentials" {
		t.Fatalf("不存在用户 = %d %s", res.status, res.raw)
	}
	if res := b.login("bob", "wrong-pass"); res.status != 401 || res.body["error"] != "invalid_credentials" {
		t.Fatalf("错口令 = %d %s", res.status, res.raw)
	}
	for i := 0; i < 4; i++ {
		b.login("bob", "wrong-pass")
	}
	// 第 5 次失败后锁定：正确口令也 429 + Retry-After。
	res := b.login("bob", "bob-pass-1234")
	if res.status != 429 || res.header.Get("Retry-After") == "" {
		t.Fatalf("锁定后 = %d %v", res.status, res.header)
	}
	if !containsPrefix(auditActions(t, f.store), "auth.login_locked|system||登录限速|t-beta") {
		t.Fatalf("缺锁定审计 %v", auditActions(t, f.store))
	}
	// 他人不受影响。
	if res := b.login("alice", "alice-pass-123"); res.status != 200 {
		t.Fatalf("alice = %d", res.status)
	}
	f.clock.Add(UserLockDuration + time.Second)
	if res := b.login("bob", "bob-pass-1234"); res.status != 200 {
		t.Fatalf("锁到期后 = %d %s", res.status, res.raw)
	}
	// 成功清零：再错 4 次仍可登录。
	for i := 0; i < 4; i++ {
		b.login("bob", "wrong-pass")
	}
	if res := b.login("bob", "bob-pass-1234"); res.status != 200 {
		t.Fatalf("清零后 = %d", res.status)
	}
	// 来源地址：15 分钟 50 次失败即拒。
	for i := 0; i < AddrFailureLimit; i++ {
		b.login("ghost"+string(rune('a'+i%26))+string(rune('a'+i/26)), "wrong-pass-x")
	}
	if res := b.login("alice", "alice-pass-123"); res.status != 429 {
		t.Fatalf("来源限速 = %d", res.status)
	}
}

func TestDisabledArchivedAndAccessKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	b := f.browser()
	// 浏览器不能用访问密钥登录；旧的访问密钥派生 cookie 不再有效。
	if res := b.do("POST", "/api/auth/login", `{"token":"`+testKey+`"}`, nil); res.status != 400 || res.body["error"] != "access_key_login_disabled" {
		t.Fatalf("访问密钥登录 = %d %s", res.status, res.raw)
	}
	if res := b.do("GET", "/api/webapi/x", "", map[string]string{"Cookie": webservice.CookieName + "=" + webservice.SessionValue(testKey)}); res.status != 401 {
		t.Fatalf("旧 cookie = %d", res.status)
	}
	// bearer 访问密钥：system(租户头)；错误 bearer 不回落 cookie。
	if res := b.do("GET", "/api/webapi/x", "", bearer("t-beta")); res.status != 200 || res.body["role"] != "system" || res.body["tenant"] != "t-beta" || res.body["actor"] != ActorNameAccessKey {
		t.Fatalf("bearer = %d %s", res.status, res.raw)
	}
	if res := b.do("GET", "/api/webapi/x", "", bearer("no-such")); res.status != 400 {
		t.Fatalf("未知租户 = %d", res.status)
	}
	if res := b.do("GET", "/api/auth/session", "", bearer("t-beta")); res.status != 200 || res.body["auth_kind"] != "access_key" {
		t.Fatalf("bearer session = %s", res.raw)
	}
	b.mustLogin("bob", "bob-pass-1234")
	if res := b.do("GET", "/api/auth/session", "", map[string]string{"Authorization": "Bearer wrong"}); res.body["authenticated"] != false {
		t.Fatalf("错 bearer 回落 cookie: %s", res.raw)
	}
	// 停用：正确口令 403；已登录会话立即失效，已连长连接断开。
	ended := b.hold("bob-ws")
	if err := f.svc.DisableUser(ctx, f.userIDs["bob"], true, Actor{Kind: ActorKindUser, UserID: f.userIDs["root"], Name: "平台管理员（root）"}); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(ended, 3*time.Second) {
		t.Fatal("停用后长连接未断开")
	}
	if res := b.do("GET", "/api/auth/session", "", nil); res.body["authenticated"] != false {
		t.Fatalf("停用后会话仍有效 %s", res.raw)
	}
	if res := f.browser().login("bob", "bob-pass-1234"); res.status != 403 || res.body["error"] != "account_disabled" {
		t.Fatalf("停用后登录 = %d %s", res.status, res.raw)
	}
	if res := f.browser().login("bob", "wrong-pass"); res.status != 401 {
		t.Fatalf("停用+错口令 = %d", res.status)
	}
	if !containsPrefix(auditActions(t, f.store), "user.disable|user|"+f.userIDs["root"]+"|平台管理员（root）|") {
		t.Fatalf("停用审计 %v", auditActions(t, f.store))
	}
	// 归档租户：其用户不能登录，已登录会话由复核断开。
	a := f.browser()
	a.mustLogin("alice", "alice-pass-123")
	aliceWS := a.hold("alice-ws")
	if err := f.store.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tenants SET archived = true WHERE id = 't-alpha'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.svc.Sweep(ctx)
	if !closedWithin(aliceWS, 3*time.Second) {
		t.Fatal("归档后长连接未断开")
	}
	if res := f.browser().login("alice", "alice-pass-123"); res.status != 403 || res.body["error"] != "tenant_archived" {
		t.Fatalf("归档租户登录 = %d %s", res.status, res.raw)
	}
	// 管理员不受租户归档影响。
	f.browser().mustLogin("root", "root-pass-123")
}

func TestExpiryAndTouchThrottle(t *testing.T) {
	f := newFixture(t)
	b := f.browser()
	b.mustLogin("root", "root-pass-123")
	lastSeen := func() string {
		var v string
		_ = f.store.tx(context.Background(), true, func(ctx context.Context, tx bun.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT last_seen_at FROM user_sessions`).Scan(&v)
		})
		return v
	}
	first := lastSeen()
	f.clock.Add(2 * time.Minute)
	b.do("GET", "/api/webapi/x", "", nil)
	if lastSeen() != first {
		t.Fatal("5 分钟内不应续期")
	}
	f.clock.Add(4 * time.Minute)
	b.do("GET", "/api/webapi/x", "", nil)
	if lastSeen() == first {
		t.Fatal("超过 5 分钟应续期")
	}
	// 空闲：12 小时无请求即过期（缓存不延长空闲期限）。
	f.clock.Add(SessionIdle + time.Minute)
	if res := b.do("GET", "/api/webapi/x", "", nil); res.status != 401 {
		t.Fatalf("空闲过期 = %d", res.status)
	}
	// 绝对：持续活跃也在 7 天后过期。
	c := f.browser()
	c.mustLogin("root", "root-pass-123")
	for elapsed := 6 * time.Hour; elapsed < SessionAbsolute; elapsed += 6 * time.Hour {
		f.clock.Add(6 * time.Hour)
		if res := c.do("GET", "/api/webapi/x", "", nil); res.status != 200 {
			t.Fatalf("活跃 %s 时 = %d", elapsed, res.status)
		}
	}
	f.clock.Add(6 * time.Hour)
	if res := c.do("GET", "/api/webapi/x", "", nil); res.status != 401 {
		t.Fatalf("绝对过期 = %d", res.status)
	}
	if n, err := f.store.deleteExpired(context.Background(), f.clock.Now().Add(time.Minute)); err != nil || n != 2 {
		t.Fatalf("清理过期 = %d %v", n, err)
	}
}

func TestPasswordChangeKicksOtherSessions(t *testing.T) {
	f := newFixture(t)
	one, two := f.browser(), f.browser()
	one.mustLogin("root", "root-pass-123")
	two.mustLogin("root", "root-pass-123")
	ws := two.hold("root-two")
	if res := one.do("POST", "/api/auth/password", `{"current_password":"wrong","new_password":"root-new-456"}`, nil); res.status != 401 {
		t.Fatalf("当前口令错 = %d", res.status)
	}
	if res := one.do("POST", "/api/auth/password", `{"current_password":"root-pass-123","new_password":"root-new-456"}`, nil); res.status != 200 {
		t.Fatalf("改口令 = %d %s", res.status, res.raw)
	}
	if !closedWithin(ws, 3*time.Second) {
		t.Fatal("其它会话长连接未断开")
	}
	if res := two.do("GET", "/api/webapi/x", "", nil); res.status != 401 {
		t.Fatalf("其它会话 = %d", res.status)
	}
	if res := one.do("GET", "/api/webapi/x", "", nil); res.status != 200 {
		t.Fatalf("本会话 = %d", res.status)
	}
	if res := f.browser().login("root", "root-pass-123"); res.status != 401 {
		t.Fatal("旧口令仍可登录")
	}
	f.browser().mustLogin("root", "root-new-456")
	// CLI 重置（Hub 外改库）：会话已删，复核断开长连接。
	ws = one.hold("root-one")
	if _, err := f.store.SetPasswordByName(context.Background(), "root", "root-cli-789", true, cliActorForTest, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.svc.Sweep(context.Background())
	if !closedWithin(ws, 3*time.Second) {
		t.Fatal("CLI 重置后长连接未断开")
	}
}

func TestTenantSwitchAndPolicy(t *testing.T) {
	f := newFixture(t)
	admin := f.browser()
	admin.mustLogin("root", "root-pass-123")
	res := admin.do("GET", "/api/auth/session", "", nil)
	// TENANCY §16：管理员默认进自己的工作区（首个管理员接手 default）。
	if current, _ := res.body["tenant"].(map[string]any); current == nil || current["id"] != "default" || current["mine"] != true || len(res.body["tenants"].([]any)) != 3 {
		t.Fatalf("管理员初始 = %s", res.raw)
	}
	if res := admin.do("GET", "/api/webapi/x", "", nil); res.body["tenant"] != "default" || res.header.Get(webservice.TenantHeader) != "default" {
		t.Fatalf("管理员默认工作区 = %s", res.raw)
	}
	admin.do("POST", "/api/auth/tenant", `{"tenant_id":""}`, nil)
	if res := admin.do("GET", "/api/webapi/x", "", nil); res.body["tenant"] != "" || res.header.Get(webservice.TenantHeader) != "*" {
		t.Fatalf("全部用户视图 = %s", res.raw)
	}
	ws := admin.hold("admin-ws")
	if res := admin.do("POST", "/api/auth/tenant", `{"tenant_id":"no-such"}`, nil); res.status != 404 {
		t.Fatalf("不存在租户 = %d", res.status)
	}
	res = admin.do("POST", "/api/auth/tenant", `{"tenant_id":"t-beta"}`, nil)
	if res.status != 200 || res.body["tenant"].(map[string]any)["id"] != "t-beta" || res.header.Get(webservice.TenantHeader) != "t-beta" {
		t.Fatalf("切换 = %d %s", res.status, res.raw)
	}
	if !closedWithin(ws, 3*time.Second) {
		t.Fatal("切换租户后旧长连接未断开")
	}
	if res := admin.do("GET", "/api/webapi/x", "", nil); res.body["tenant"] != "t-beta" || res.body["role"] != "admin" {
		t.Fatalf("切换后身份 = %s", res.raw)
	}
	// 多标签：期望租户不符 409。
	if res := admin.do("POST", "/api/webapi/x", "{}", map[string]string{webservice.ExpectTenantHeader: "*"}); res.status != 409 || res.body["error"] != "tenant_changed" {
		t.Fatalf("期望租户 = %d %s", res.status, res.raw)
	}
	if res := admin.do("POST", "/api/webapi/x", "{}", map[string]string{webservice.ExpectTenantHeader: "t-beta"}); res.status != 200 {
		t.Fatalf("期望租户一致 = %d", res.status)
	}
	admin.do("POST", "/api/auth/tenant", `{"tenant_id":""}`, nil)
	if res := admin.do("GET", "/api/webapi/x", "", nil); res.body["tenant"] != "" {
		t.Fatalf("回全部租户视图 = %s", res.raw)
	}

	user := f.browser()
	user.mustLogin("bob", "bob-pass-1234")
	user.do("POST", "/api/auth/password", `{"current_password":"bob-pass-1234","new_password":"bob-new-5678"}`, nil)
	if res := user.do("POST", "/api/auth/tenant", `{"tenant_id":"t-alpha"}`, nil); res.status != 403 {
		t.Fatalf("普通用户切换 = %d", res.status)
	}
	if res := user.do("GET", "/api/webapi/x", "", map[string]string{webservice.TenantHeader: "t-alpha"}); res.status != 403 || res.body["error"] != "tenant_header_not_allowed" {
		t.Fatalf("普通用户带他租户头 = %d %s", res.status, res.raw)
	}

	// 路径策略矩阵：每类路径 × 管理员、普通用户、访问密钥、无凭据。
	paths := []struct {
		method, path string
		admin, user  int
		key, anon    int
	}{
		{"GET", "/api/webapi/tasks", 200, 200, 200, 401},
		{"POST", "/cyber.rpc.chat.SessionService/ListSessions", 200, 200, 200, 401},
		{"POST", "/cyber.rpc.config.ConfigService/GetConfig", 200, 200, 200, 401},
		{"POST", "/cyber.rpc.config.ConfigService/UpdateConfig", 200, 403, 200, 401},
		{"POST", "/cyber.rpc.config.ConfigService/ActivateProfile", 200, 403, 200, 401},
		{"POST", "/cyber.rpc.config.ConfigService/TestLLM", 200, 403, 200, 401},
		{"POST", "/cyber.rpc.config.ConfigService/ListModels", 200, 403, 200, 401},
		{"POST", "/cyber.rpc.config.ConfigService/TestConnection", 200, 403, 200, 401},
		{"GET", "/api/webapi/admin/users", 200, 403, 200, 401},
		{"GET", "/api/auth/agent-token", 200, 403, 200, 401},
		{"GET", "/api/aop/node/ws", 403, 403, 200, 401},
		{"GET", "/health", 200, 200, 200, 200},
		{"GET", "/", 200, 200, 200, 200},
	}
	anon := f.browser()
	for _, p := range paths {
		for _, who := range []struct {
			name    string
			c       *client
			headers map[string]string
			want    int
		}{{"admin", admin, nil, p.admin}, {"user", user, nil, p.user}, {"key", anon, bearer(""), p.key}, {"anon", anon, nil, p.anon}} {
			if p.path == "/health" {
				continue // 测试 mux 未挂 /health 处理器以外的语义；公开路径由 "/" 覆盖
			}
			if res := who.c.do(p.method, p.path, "{}", who.headers); res.status != who.want {
				t.Errorf("%s %s 以 %s = %d，期望 %d（%s）", p.method, p.path, who.name, res.status, who.want, res.raw)
			}
		}
	}
	// agent-token 不把密钥给普通用户。
	if res := user.do("GET", "/api/auth/agent-token", "", nil); strings.Contains(res.raw, testKey) {
		t.Fatal("agent-token 泄露给普通用户")
	}
}

// Connect 拦截器以只含头的请求再调一次 Authenticate：命中缓存，不额外查库。
func TestConnectInterceptorHitsCache(t *testing.T) {
	f := newFixture(t)
	b := f.browser()
	b.mustLogin("root", "root-pass-123")
	before := f.svc.Lookups()
	res := b.do("POST", "/cyber.rpc.chat.SessionService/ListSessions", "{}", nil)
	if res.status != 200 {
		t.Fatal(res.raw)
	}
	u, _ := http.NewRequest("GET", f.server.URL, nil)
	header := http.Header{}
	for _, c := range b.http.Jar.Cookies(u.URL) {
		header.Add("Cookie", c.Name+"="+c.Value)
	}
	native := webservice.NewAuth(testKey)
	native.SetRequestAuthenticator(f.svc)
	for range 3 {
		if !native.Authenticate(&http.Request{Header: header}) {
			t.Fatal("只含头的请求未通过")
		}
	}
	if got := f.svc.Lookups() - before; got > 1 {
		t.Fatalf("查库 %d 次，期望 ≤1（中间件一次，拦截器命中缓存）", got)
	}
	// 30s 后缓存过期才再查。
	f.clock.Add(CacheTTL + time.Second)
	native.Authenticate(&http.Request{Header: header})
	if got := f.svc.Lookups() - before; got != 2 {
		t.Fatalf("缓存过期后查库 %d 次", got)
	}
}

func TestPasswordHashing(t *testing.T) {
	ctx := context.Background()
	restore := SetHashParamsForTest(Argon2Params{Memory: 64, Time: 1, Threads: 1})
	hash, err := HashPassword(ctx, "synthetic-pass")
	restore()
	if err != nil || !strings.HasPrefix(hash, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Fatalf("hash = %q %v", hash, err)
	}
	if ok, _ := VerifyPassword(ctx, hash, "synthetic-pass"); !ok {
		t.Fatal("正确口令未通过")
	}
	if ok, _ := VerifyPassword(ctx, hash, "synthetic-pasS"); ok {
		t.Fatal("错误口令通过")
	}
	if ok, _ := VerifyPassword(ctx, "garbage", "x"); ok {
		t.Fatal("无效哈希通过")
	}
	if ProductionParams != (Argon2Params{Memory: 64 * 1024, Time: 3, Threads: 2}) {
		t.Fatal("生产参数被改")
	}
	for _, bad := range []string{"short", strings.Repeat("x", 129), "Alice1234"} {
		if CheckPasswordRule("alice1234", bad) == nil {
			t.Errorf("口令 %q 应不合规", bad)
		}
	}
	if err := CheckPasswordRule("alice", "长度八个字符的口令"); err != nil {
		t.Fatal(err)
	}
}
