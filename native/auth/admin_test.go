package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// P7a 个人工作区与用户管理（TENANCY §16）。全部为合成数据。

func sqlExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if err := s.tx(context.Background(), false, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func sqlString(t *testing.T, s *Store, query string, args ...any) string {
	t.Helper()
	var out string
	if err := s.tx(context.Background(), true, func(ctx context.Context, tx bun.Tx) error {
		return tx.QueryRowContext(ctx, query, args...).Scan(&out)
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

var rootActor = func(f *fixture) Actor {
	return Actor{Kind: ActorKindUser, UserID: f.userIDs["root"], Name: "平台管理员（root）"}
}

func TestWorkspacePerUser(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// 首个管理员接手 default：改名为其显示名、设为其工作区（fixture 的 root）。
	if got := sqlString(t, f.store, `SELECT tenant_id || '|' || (SELECT name || '|' || workspace_user_id FROM tenants WHERE id = 'default') FROM users WHERE username = 'root'`); got != "default|平台管理员|"+f.userIDs["root"] {
		t.Fatalf("root 工作区 = %s", got)
	}
	// 建普通用户与第二个管理员：各得一个 ws-<用户名>，名称＝显示名，用户与工作区一一对应。
	dave, temp, err := f.svc.AdminCreateUser(ctx, "Dave.W@corp", "戴夫", RoleUser, "", rootActor(f))
	if err != nil || temp == "" || len(temp) != TempPasswordLength {
		t.Fatalf("建 dave = %+v %q %v", dave, temp, err)
	}
	if dave.TenantID != "ws-dave-w-corp" || dave.TenantName != "戴夫" || !dave.OwnWorkspace || !dave.MustChangePassword || dave.Role != RoleUser {
		t.Fatalf("dave = %+v", dave)
	}
	erin, temp2, err := f.svc.AdminCreateUser(ctx, "erin", "Erin", RoleAdmin, "erin-pass-123", rootActor(f))
	if err != nil || temp2 != "" || erin.TenantID != "ws-erin" || !erin.OwnWorkspace || !erin.MustChangePassword {
		t.Fatalf("建 erin = %+v %q %v", erin, temp2, err)
	}
	// 同名前缀撞 ID：加 -2。
	if other, _, err := f.svc.AdminCreateUser(ctx, "dave_w@corp", "", RoleUser, "", rootActor(f)); err != nil || other.TenantID != "ws-dave-w-corp-2" || other.TenantName != "dave_w@corp" {
		t.Fatalf("撞 ID = %+v %v", other, err)
	}
	// 显示名可以重复（0013 去掉租户名唯一）。
	if _, _, err := f.svc.AdminCreateUser(ctx, "dave2", "戴夫", RoleUser, "", rootActor(f)); err != nil {
		t.Fatalf("重复显示名: %v", err)
	}
	if _, _, err := f.svc.AdminCreateUser(ctx, "dave2", "x", RoleUser, "", rootActor(f)); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("重名 = %v", err)
	}
	if got := sqlString(t, f.store, `SELECT count(*)::text FROM tenants WHERE id LIKE 'ws-dave2%'`); got != "1" {
		t.Fatalf("重名不应留下工作区: %s", got)
	}
	if _, _, err := f.svc.AdminCreateUser(ctx, "frank", "", "superuser", "", rootActor(f)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("未知角色 = %v", err)
	}
	// 临时口令：能登录、须先改口令；改完进自己的（空）工作区。
	d := f.browser()
	res := d.login("dave.w@corp", temp)
	if res.status != 200 || res.body["must_change_password"] != true {
		t.Fatalf("临时口令登录 = %d %s", res.status, res.raw)
	}
	if res := d.do("GET", "/api/webapi/x", "", nil); res.status != 403 || res.body["error"] != "password_change_required" {
		t.Fatalf("改口令前 = %d %s", res.status, res.raw)
	}
	if res := d.do("POST", "/api/auth/password", `{"current_password":"`+temp+`","new_password":"dave-new-pass-1"}`, nil); res.status != 200 {
		t.Fatalf("改口令 = %d %s", res.status, res.raw)
	}
	res = d.do("GET", "/api/auth/session", "", nil)
	tenants := res.body["tenants"].([]any)
	current := res.body["tenant"].(map[string]any)
	owner := current["owner_user"].(map[string]any)
	if len(tenants) != 1 || current["id"] != "ws-dave-w-corp" || current["mine"] != true || owner["display_name"] != "戴夫" || res.body["user"].(map[string]any)["workspace_id"] != "ws-dave-w-corp" {
		t.Fatalf("dave session = %s", res.raw)
	}
	if res := d.do("GET", "/api/webapi/x", "", nil); res.body["role"] != "user" || res.body["tenant"] != "ws-dave-w-corp" {
		t.Fatalf("dave 身份 = %s", res.raw)
	}
	// 第二个管理员：默认进自己的工作区；tenants 带主人显示名、标出自己的；可切全部用户与他人工作区。
	e := f.browser()
	e.mustLogin("erin", "erin-pass-123")
	e.do("POST", "/api/auth/password", `{"current_password":"erin-pass-123","new_password":"erin-new-pass-1"}`, nil)
	res = e.do("GET", "/api/auth/session", "", nil)
	if current := res.body["tenant"].(map[string]any); current["id"] != "ws-erin" || current["mine"] != true {
		t.Fatalf("erin 默认工作区 = %s", res.raw)
	}
	mine, owners := 0, map[string]string{}
	for _, item := range res.body["tenants"].([]any) {
		tenant := item.(map[string]any)
		if tenant["mine"] == true {
			mine++
		}
		if o, ok := tenant["owner_user"].(map[string]any); ok {
			owners[tenant["id"].(string)] = o["display_name"].(string)
		}
	}
	if mine != 1 || owners["default"] != "平台管理员" || owners["ws-erin"] != "Erin" || owners["ws-dave-w-corp"] != "戴夫" {
		t.Fatalf("erin tenants = %s", res.raw)
	}
	if _, ok := owners["t-alpha"]; ok {
		t.Fatal("CLI tenant add 建的租户不应有主人")
	}
	if res := e.do("GET", "/api/webapi/x", "", nil); res.body["role"] != "admin" || res.body["tenant"] != "ws-erin" {
		t.Fatalf("erin 身份 = %s", res.raw)
	}
	e.do("POST", "/api/auth/tenant", `{"tenant_id":"ws-dave-w-corp"}`, nil)
	if res := e.do("GET", "/api/webapi/x", "", nil); res.body["tenant"] != "ws-dave-w-corp" {
		t.Fatalf("erin 切 dave = %s", res.raw)
	}
	res = e.do("POST", "/api/auth/tenant", `{"tenant_id":""}`, nil)
	if res.body["tenant"] != nil {
		t.Fatalf("erin 全部用户 = %s", res.raw)
	}
	// 审计：user.create 带工作区。
	if got := sqlString(t, f.store, `SELECT detail_json FROM webapi_audit_events WHERE action = 'user.create' AND target_id = ?`, dave.ID); !strings.Contains(got, `"tenant_id":"ws-dave-w-corp"`) || !strings.Contains(got, `"workspace_created":true`) {
		t.Fatalf("user.create 审计 = %s", got)
	}
}

func TestAdminUpdateRules(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	root := rootActor(f)
	rootID := f.userIDs["root"]
	// 唯一启用的管理员：不能停用/降级自己（自己优先报），他人也不能把最后一个管理员降级。
	disable, demote := true, RoleUser
	if _, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{Disabled: &disable}, root); !errors.Is(err, ErrSelfDisable) {
		t.Fatalf("停用自己 = %v", err)
	}
	if _, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{Role: &demote}, root); !errors.Is(err, ErrSelfDemote) {
		t.Fatalf("降级自己 = %v", err)
	}
	keyActor := Actor{Kind: ActorKindSystem, Name: ActorNameAccessKey}
	if _, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{Role: &demote}, keyActor); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("降级最后一个管理员 = %v", err)
	}
	if _, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{Disabled: &disable}, keyActor); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("停用最后一个管理员 = %v", err)
	}
	if _, err := f.svc.AdminUpdateUser(ctx, "u-nope", UserUpdate{Disabled: &disable}, root); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("不存在 = %v", err)
	}
	// 改显示名：同步其个人工作区名称；审计。
	name := "  平台管理员甲  "
	info, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{DisplayName: &name}, root)
	if err != nil || info.DisplayName != "平台管理员甲" || info.TenantName != "平台管理员甲" {
		t.Fatalf("改显示名 = %+v %v", info, err)
	}
	// 提升 alice 为管理员：其会话被删、已连长连接断开（避免带旧角色继续用）；重新登录后是管理员、默认进其所在租户。
	a := f.browser()
	a.mustLogin("alice", "alice-pass-123")
	aliceWS := a.hold("alice-ws")
	promote := RoleAdmin
	if info, err := f.svc.AdminUpdateUser(ctx, f.userIDs["alice"], UserUpdate{Role: &promote}, root); err != nil || info.Role != RoleAdmin {
		t.Fatalf("提升 alice = %+v %v", info, err)
	}
	if !closedWithin(aliceWS, 3*time.Second) {
		t.Fatal("改角色后长连接未断开")
	}
	if res := a.do("GET", "/api/auth/session", "", nil); res.body["authenticated"] != false {
		t.Fatalf("改角色后会话仍有效 %s", res.raw)
	}
	a.mustLogin("alice", "alice-pass-123")
	if res := a.do("GET", "/api/webapi/x", "", nil); res.body["role"] != "admin" || res.body["tenant"] != "t-alpha" {
		t.Fatalf("提升后身份 = %s", res.raw)
	}
	// 现在有两个管理员：root 可降级 alice；alice 可停用 root？不能——root 停用后剩 alice 一个仍可以（alice 启用）。
	aliceActor := Actor{Kind: ActorKindUser, UserID: f.userIDs["alice"], Name: "Alice（alice）"}
	r := f.browser()
	r.mustLogin("root", "root-pass-123")
	rootWS := r.hold("root-ws")
	if _, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{Disabled: &disable}, aliceActor); err != nil {
		t.Fatalf("alice 停用 root: %v", err)
	}
	if !closedWithin(rootWS, 3*time.Second) {
		t.Fatal("停用后长连接未断开")
	}
	if res := f.browser().login("root", "root-pass-123"); res.status != 403 {
		t.Fatalf("停用后登录 = %d", res.status)
	}
	// alice 现在是唯一启用的管理员：不能降级自己，access key 也不能降级她；启用 root 后可以。
	if _, err := f.svc.AdminUpdateUser(ctx, f.userIDs["alice"], UserUpdate{Role: &demote}, keyActor); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("降级唯一启用管理员 = %v", err)
	}
	enable := false
	if _, err := f.svc.AdminUpdateUser(ctx, rootID, UserUpdate{Disabled: &enable}, aliceActor); err != nil {
		t.Fatal(err)
	}
	if info, err := f.svc.AdminUpdateUser(ctx, f.userIDs["alice"], UserUpdate{Role: &demote}, root); err != nil || info.Role != RoleUser {
		t.Fatalf("降级 alice = %+v %v", info, err)
	}
	// 非法输入。
	bad, empty := "owner", ""
	if _, err := f.svc.AdminUpdateUser(ctx, f.userIDs["bob"], UserUpdate{Role: &bad}, root); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("非法角色 = %v", err)
	}
	if _, err := f.svc.AdminUpdateUser(ctx, f.userIDs["bob"], UserUpdate{DisplayName: &empty}, root); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("空显示名 = %v", err)
	}
	actions := auditActions(t, f.store)
	for _, want := range []string{"user.update|user|" + rootID + "|平台管理员（root）|", "user.disable|user|" + f.userIDs["alice"] + "|Alice（alice）|", "user.enable|user|" + f.userIDs["alice"]} {
		if !containsPrefix(actions, want) {
			t.Fatalf("审计缺 %s：%v", want, actions)
		}
	}
	if got := sqlString(t, f.store, `SELECT string_agg(detail_json, ' ' ORDER BY at, id) FROM webapi_audit_events WHERE action = 'user.update'`); !strings.Contains(got, `"field":"display_name"`) || !strings.Contains(got, `"field":"role"`) {
		t.Fatalf("user.update 明细 = %s", got)
	}
}

func TestAdminResetPassword(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	b := f.browser()
	b.mustLogin("bob", "bob-pass-1234")
	b.do("POST", "/api/auth/password", `{"current_password":"bob-pass-1234","new_password":"bob-new-5678"}`, nil)
	ws := b.hold("bob-ws")
	info, temp, err := f.svc.AdminResetPassword(ctx, f.userIDs["bob"], rootActor(f))
	if err != nil || temp == "" || !info.MustChangePassword {
		t.Fatalf("重置 = %+v %q %v", info, temp, err)
	}
	if !closedWithin(ws, 3*time.Second) {
		t.Fatal("重置后旧长连接未断开")
	}
	if res := b.do("GET", "/api/auth/session", "", nil); res.body["authenticated"] != false {
		t.Fatalf("重置后旧会话仍有效 %s", res.raw)
	}
	if res := f.browser().login("bob", "bob-new-5678"); res.status != 401 {
		t.Fatalf("旧口令 = %d", res.status)
	}
	nb := f.browser()
	if res := nb.login("bob", temp); res.status != 200 || res.body["must_change_password"] != true {
		t.Fatalf("临时口令登录 = %d %s", res.status, res.raw)
	}
	if res := nb.do("GET", "/api/webapi/x", "", nil); res.status != 403 || res.body["error"] != "password_change_required" {
		t.Fatalf("改口令前 = %d %s", res.status, res.raw)
	}
	// 再重置一次：口令不同（每次新生成），库里只有哈希。
	_, temp2, err := f.svc.AdminResetPassword(ctx, f.userIDs["bob"], rootActor(f))
	if err != nil || temp2 == temp {
		t.Fatalf("第二次重置 = %q %v", temp2, err)
	}
	if got := sqlString(t, f.store, `SELECT password_hash FROM users WHERE username = 'bob'`); strings.Contains(got, temp2) || !strings.HasPrefix(got, "$argon2id$") {
		t.Fatalf("口令哈希 = %s", got)
	}
	if got := sqlString(t, f.store, `SELECT count(*)::text FROM webapi_audit_events WHERE action = 'user.reset_password' AND detail_json NOT LIKE '%' || ? || '%'`, temp2); got != "2" {
		t.Fatalf("重置审计（不含口令）= %s", got)
	}
	if _, _, err := f.svc.AdminResetPassword(ctx, "u-nope", rootActor(f)); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("不存在 = %v", err)
	}
}

// 升级路径：0013 之前建的管理员（tenant_id NULL）由回填补工作区：最早的接手 default，其余新建；幂等、审计。
func TestBackfillWorkspaces(t *testing.T) {
	t.Cleanup(SetHashParamsForTest(Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	db := testdb.New(t).Open(t, "auth-workspace-backfill")
	store := NewStore(db)
	ctx := context.Background()
	sqlExec(t, store, `INSERT INTO tenants (id, name, created_at) VALUES ('t-old', '旧演示租户', 'x')`)
	sqlExec(t, store, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-a2', NULL, 'ops2', '运维二', 'admin', 'x', '2026-11-28T02:00:00.000Z', 'x'),
('u-a1', NULL, 'ops1', '运维一', 'admin', 'x', '2026-11-28T01:00:00.000Z', 'x'),
('u-u1', 'default', 'old-user', '旧用户', 'user', 'x', '2026-11-28T00:30:00.000Z', 'x')`)
	svc := NewService(store, testKey)
	result, err := svc.BackfillWorkspaces(ctx)
	if err != nil || !result.Done || len(result.Assignments) != 2 {
		t.Fatalf("回填 = %+v %v", result, err)
	}
	if a := result.Assignments[0]; a.UserID != "u-a1" || a.TenantID != pgschema.DefaultTenant || a.Created {
		t.Fatalf("最早的管理员应接手 default: %+v", a)
	}
	if a := result.Assignments[1]; a.UserID != "u-a2" || a.TenantID != "ws-ops2" || !a.Created {
		t.Fatalf("其余管理员新建: %+v", a)
	}
	if got := sqlString(t, store, `SELECT name || '|' || workspace_user_id FROM tenants WHERE id = 'default'`); got != "运维一|u-a1" {
		t.Fatalf("default = %s", got)
	}
	if got := sqlString(t, store, `SELECT string_agg(id || '=' || COALESCE(tenant_id, '-'), ',' ORDER BY id) FROM users`); got != "u-a1=default,u-a2=ws-ops2,u-u1=default" {
		t.Fatalf("users = %s", got)
	}
	// 幂等：再跑什么都不做，审计只一条。
	if again, err := svc.BackfillWorkspaces(ctx); err != nil || again.Done {
		t.Fatalf("再次回填 = %+v %v", again, err)
	}
	if got := sqlString(t, store, `SELECT count(*)::text || '|' || max(actor_name) || '|' || max(COALESCE(tenant_id, 'NULL')) FROM webapi_audit_events WHERE action = 'workspace.backfill'`); got != "1|系统|NULL" {
		t.Fatalf("回填审计 = %s", got)
	}
	// 回填后再建管理员：default 已有主 → 新建 ws-*。
	created, err := store.CreateUser(ctx, NewUser{Username: "ops3", Role: RoleAdmin, Password: "ops3-pass-123"}, cliActorForTest, time.Now())
	if err != nil || created.TenantID != "ws-ops3" || !created.WorkspaceCreated {
		t.Fatalf("回填后建管理员 = %+v %v", created, err)
	}
}

// CLI 在 Hub 启动前建号（升级库、旧管理员尚未回填）：同事务先补旧管理员，最早的旧管理员拿到 default，新管理员新建。
func TestCreateUserBackfillsFirst(t *testing.T) {
	t.Cleanup(SetHashParamsForTest(Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	db := testdb.New(t).Open(t, "auth-workspace-cli")
	store := NewStore(db)
	ctx := context.Background()
	sqlExec(t, store, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-old', NULL, 'old-admin', '旧管理员', 'admin', 'x', '2026-11-28T01:00:00.000Z', 'x')`)
	created, err := store.CreateUser(ctx, NewUser{Username: "new-admin", Role: RoleAdmin, Password: "new-pass-123"}, cliActorForTest, time.Now())
	if err != nil || created.TenantID != "ws-new-admin" || created.DefaultClaimed {
		t.Fatalf("新管理员 = %+v %v", created, err)
	}
	if got := sqlString(t, store, `SELECT tenant_id FROM users WHERE id = 'u-old'`); got != "default" {
		t.Fatalf("旧管理员 = %s", got)
	}
	// 普通用户与 --tenant：放进已有租户不建工作区；不存在的租户报错。
	in, err := store.CreateUser(ctx, NewUser{Username: "ops-user", Role: RoleUser, TenantID: "default", Password: "ops-pass-123"}, cliActorForTest, time.Now())
	if err != nil || in.TenantID != "default" || in.WorkspaceCreated {
		t.Fatalf("--tenant = %+v %v", in, err)
	}
	if _, err := store.CreateUser(ctx, NewUser{Username: "ops-user2", Role: RoleUser, TenantID: "nope", Password: "ops-pass-123"}, cliActorForTest, time.Now()); !errors.Is(err, ErrNoSuchTenant) {
		t.Fatalf("不存在租户 = %v", err)
	}
	if got := sqlString(t, store, `SELECT COALESCE(workspace_user_id, '-') FROM tenants WHERE id = 'default'`); got != "u-old" {
		t.Fatalf("default 主人 = %s", got)
	}
}

func TestWorkspaceBaseID(t *testing.T) {
	for in, want := range map[string]string{
		"alice": "ws-alice", "a.b_c@d": "ws-a-b-c-d", "x..y": "ws-x-y", "ab-": "ws-ab",
		"verylongusername-with-many-characters-0123456789": "ws-verylongusername-with-many-ch",
	} {
		if got := pgschema.WorkspaceBaseID(in); got != want || len(got) > 32 || ValidateTenantID(got) != nil {
			t.Errorf("WorkspaceBaseID(%q) = %q, want %q", in, got, want)
		}
	}
}
