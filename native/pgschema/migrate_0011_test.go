package pgschema_test

import (
	"context"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0011（P6a 登录）在“停在 0010、已有用户/会话/审计”的库上应用：只增列，既有行取默认值，策略不变
// （user_sessions 仍只有 system 可见；users 本人可见），新列可写。全部为合成数据。
func TestMigrate0011OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	db := testdb.NewEmpty(t).Open(t, "migrate-0011")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0010"); err != nil || len(result.Applied) != 10 {
		t.Fatalf("应用到 0010: %v %v", result.Applied, err)
	}
	if _, err := execAs(ctx, db, "admin", "", `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-a', NULL, 'admin', '管理员', 'admin', 'x', 'x', 'x'), ('u-b', 'default', 'alice', 'Alice', 'user', 'x', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := execAs(ctx, db, "system", "", `INSERT INTO user_sessions (token_hash, user_id, created_at, expires_at, last_seen_at) VALUES ('\x01'::bytea, 'u-b', 'x', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := execAs(ctx, db, "system", "default", `INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json) VALUES ('au-1', 'x', 'user', 'a', 'k', '', '', '', '', '{}')`); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.MigrateUpTo(ctx, db, "0011"); err != nil || len(result.Applied) != 1 || result.Applied[0] != "0011" {
		t.Fatalf("应用 0011: %v %v", result.Applied, err)
	}
	var must bool
	var changed, login, idle, actorID, actorName, updated string
	var active *string
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT must_change_password, password_changed_at, last_login_at FROM users WHERE id = 'u-b'`).Scan(&must, &changed, &login); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT active_tenant_id, idle_expires_at FROM user_sessions`).Scan(&active, &idle); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT updated_at FROM tenants WHERE id = 'default'`).Scan(&updated); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT actor_user_id, actor_name FROM webapi_audit_events WHERE id = 'au-1'`).Scan(&actorID, &actorName)
	}); err != nil {
		t.Fatal(err)
	}
	if must || changed != "" || login != "" || active != nil || idle != "" || actorID != "" || actorName != "" || updated != "" {
		t.Fatalf("既有行默认值不符: %v %q %q %v %q %q %q %q", must, changed, login, active, idle, actorID, actorName, updated)
	}
	// 管理员会话选中租户（引用 tenants）。
	if _, err := execAs(ctx, db, "system", "", `UPDATE user_sessions SET active_tenant_id = 'default', idle_expires_at = 'y'`); err != nil {
		t.Fatal(err)
	}
	if _, err := execAs(ctx, db, "system", "", `UPDATE user_sessions SET active_tenant_id = 'no-such'`); pgCode(err) != "23503" {
		t.Fatalf("不存在的租户应被外键拒绝: %v", err)
	}
	// 策略不变：user_sessions 只有 system 可见。
	var n int
	if err := asIdentity(ctx, db, "admin", "", func(tx bun.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM user_sessions`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("admin 可见会话 %d %v", n, err)
	}
}
