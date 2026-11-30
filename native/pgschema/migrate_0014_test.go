package pgschema_test

import (
	"context"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0014（P6c 我的模型）在“停在 0013、已有用户”的库上应用：只建三张表，不动数据。RLS：个人档与当前档只有本人
// 与 admin/system 可见可写；平台默认档任何身份可读、只有 admin/system 可写。全部为合成数据。
func TestMigrate0014UserModels(t *testing.T) {
	ctx := context.Background()
	db := testdb.NewEmpty(t).Open(t, "migrate-0014")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0013"); err != nil || len(result.Applied) != 13 {
		t.Fatalf("应用到 0013: %v %v", result.Applied, err)
	}
	sys(t, db, `INSERT INTO tenants (id, name, created_at) VALUES ('ws-u1', 'U1', 'x'), ('ws-u2', 'U2', 'x')`)
	sys(t, db, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u1', 'ws-u1', 'u1', 'U1', 'user', 'x', 'x', 'x'), ('u2', 'ws-u2', 'u2', 'U2', 'user', 'x', 'x', 'x')`)
	if result, err := pgschema.Migrate(ctx, db); err != nil || len(result.Applied) != 1 || result.Applied[0] != "0014" {
		t.Fatalf("应用 0014: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	insertProfile := func(user, id string) error {
		return asUser(ctx, db, "user", "ws-"+user, user, func(tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_model_profiles (id, owner_user_id, name, provider, model, created_at, updated_at) VALUES (?, ?, '档', 'openai', 'm', 'x', 'x')`, id, "u1")
			return err
		})
	}
	if err := insertProfile("u1", "p1"); err != nil {
		t.Fatalf("本人建档: %v", err)
	}
	if err := insertProfile("u2", "p2"); pgCode(err) != "42501" {
		t.Fatalf("u2 代 u1 建档应被拒: %v", err)
	}
	if err := asUser(ctx, db, "user", "ws-u1", "u1", func(tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_user_models (user_id, active_profile_id, node_id, updated_at) VALUES ('u1', 'p1', 'node-u1', 'x')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	count := func(role, tenant, user, query string) int {
		t.Helper()
		var n int
		if err := asUser(ctx, db, role, tenant, user, func(tx bun.Tx) error { return tx.QueryRowContext(ctx, query).Scan(&n) }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, table := range []string{"webapi_model_profiles", "webapi_user_models"} {
		if n := count("user", "ws-u1", "u1", `SELECT count(*) FROM `+table); n != 1 {
			t.Errorf("%s 本人可见 %d", table, n)
		}
		if n := count("user", "ws-u2", "u2", `SELECT count(*) FROM `+table); n != 0 {
			t.Errorf("%s 他人可见 %d", table, n)
		}
		if n := count("admin", "", "adm", `SELECT count(*) FROM `+table); n != 1 {
			t.Errorf("%s 管理员可见 %d", table, n)
		}
	}
	// 同一用户档名唯一。
	if err := asUser(ctx, db, "system", "", "", func(tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_model_profiles (id, owner_user_id, name, provider, model, created_at, updated_at) VALUES ('p3', 'u1', '档', 'openai', 'm', 'x', 'x')`)
		return err
	}); pgCode(err) != "23505" {
		t.Fatalf("同名档: %v", err)
	}
	// 平台默认档：普通用户可读不可写；admin 可写。
	if _, err := execAs(ctx, db, "user", "ws-u1", `INSERT INTO webapi_platform_model (id, updated_at) VALUES ('default', 'x')`); pgCode(err) != "42501" {
		t.Fatalf("普通用户写平台默认档: %v", err)
	}
	if _, err := execAs(ctx, db, "admin", "", `INSERT INTO webapi_platform_model (id, updated_at) VALUES ('default', 'x')`); err != nil {
		t.Fatal(err)
	}
	if n := count("user", "ws-u2", "u2", `SELECT count(*) FROM webapi_platform_model`); n != 1 {
		t.Fatalf("普通用户读平台默认档 %d", n)
	}
	if got := ownerOf(t, db, `SELECT allow_users::text FROM webapi_platform_model`); got != "false" {
		t.Fatalf("允许使用平台默认的默认值 = %s（§16.1 默认关闭）", got)
	}
	// 会话所有者＝节点所有者：管理员在 u1 的节点上建会话（ResetSession/按记录代发）记在 u1 名下；
	// 访问密钥（无所有者）保持 NULL；外部节点不处理；普通用户在他人节点上建会话 42501。
	sys(t, db, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES ('adm', NULL, 'adm', 'A', 'admin', 'x', 'x', 'x')`)
	insertSession := func(role, tenant, user, owner, id, node string) error {
		return asOwner(ctx, db, role, tenant, user, owner, func(tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO chat_sessions (id, node_id, status, archived, title, agent_name, session_json, created_at, updated_at) VALUES (?, ?, 'idle', false, '', '', '{}', 'x', 'x')`, id, node)
			return err
		})
	}
	if err := insertSession("admin", "ws-u1", "adm", "", "s-admin-on-u1", "node-u1"); err != nil {
		t.Fatal(err)
	}
	if err := insertSession("system", "ws-u1", "", "", "s-key-on-u1", "node-u1"); err != nil {
		t.Fatal(err)
	}
	if err := insertSession("admin", "ws-u1", "adm", "", "s-admin-external", "external-node"); err != nil {
		t.Fatal(err)
	}
	if err := insertSession("user", "ws-u2", "u2", "", "s-u2-on-u1", "node-u1"); pgCode(err) != "42501" {
		t.Fatalf("普通用户在他人节点建会话: %v", err)
	}
	for id, want := range map[string]string{"s-admin-on-u1": "u1", "s-key-on-u1": "<NULL>", "s-admin-external": "adm"} {
		if got := ownerOf(t, db, `SELECT owner_user_id FROM chat_sessions WHERE id = ?`, id); got != want {
			t.Errorf("%s 所有者 %s，期望 %s", id, got, want)
		}
	}
}
