package pgschema_test

import (
	"context"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0013（P7a 个人工作区）在“停在 0012、已有管理员与数据”的库上应用：只加 tenants.workspace_user_id、去掉租户名唯一，
// 不动数据；之后 BackfillWorkspaces 把 default 交给最早的管理员（改显示名、设其 tenant_id，数据不搬），
// 其余管理员各建 ws-<用户名>；幂等、审计。全部为合成数据。
func TestMigrate0013OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	db := testdb.NewEmpty(t).Open(t, "migrate-0013")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0012"); err != nil || len(result.Applied) != 12 {
		t.Fatalf("应用到 0012: %v %v", result.Applied, err)
	}
	sys(t, db, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-admin', NULL, 'admin', '管理员', 'admin', 'x', '2026-11-28T00:00:00.000Z', 'x'),
('u-admin2', NULL, 'admin.two', '第二管理员', 'admin', 'x', '2026-11-28T03:00:00.000Z', 'x'),
('u-alice', 'default', 'alice', 'Alice', 'user', 'x', '2026-11-28T01:00:00.000Z', 'x')`)
	if _, err := execAs(ctx, db, "system", "default", `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '', '', '[]', 'sess-old', 'x')`); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || len(result.Applied) != 1 || result.Applied[0] != "0013" {
		t.Fatalf("应用 0013: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	// 迁移本身不改数据：default 仍无主、管理员仍无工作区。
	if got := ownerOf(t, db, `SELECT COALESCE(workspace_user_id, '-') || '|' || name FROM tenants WHERE id = 'default'`); got != "-|默认租户" {
		t.Fatalf("迁移后 default = %s", got)
	}
	// 租户名不再唯一（个人工作区名称＝显示名）；工作区主人唯一。
	sys(t, db, `INSERT INTO tenants (id, name, created_at) VALUES ('t-dup', '默认租户', 'x')`)
	sys(t, db, `UPDATE tenants SET workspace_user_id = 'u-alice' WHERE id = 't-dup'`)
	if _, err := execAs(ctx, db, "system", "", `UPDATE tenants SET workspace_user_id = 'u-alice' WHERE id = 'default'`); pgCode(err) != "23505" {
		t.Fatalf("同一用户两个工作区 = %v", err)
	}
	sys(t, db, `UPDATE tenants SET workspace_user_id = NULL WHERE id = 't-dup'`)

	var result pgschema.WorkspaceBackfill
	run := func() {
		t.Helper()
		if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
			var err error
			result, err = pgschema.BackfillWorkspaces(ctx, tx, "系统", time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if !result.Done || len(result.Assignments) != 2 || result.Assignments[0].TenantID != "default" || result.Assignments[1].TenantID != "ws-admin-two" {
		t.Fatalf("回填 = %+v", result)
	}
	for query, want := range map[string]string{
		`SELECT workspace_user_id || '|' || name FROM tenants WHERE id = 'default'`:                                "u-admin|管理员",
		`SELECT workspace_user_id || '|' || name FROM tenants WHERE id = 'ws-admin-two'`:                           "u-admin2|第二管理员",
		`SELECT string_agg(id || '=' || tenant_id, ',' ORDER BY id) FROM users`:                                    "u-admin=default,u-admin2=ws-admin-two,u-alice=default",
		`SELECT tenant_id FROM webapi_tasks WHERE id = 'task-old'`:                                                 "default",
		`SELECT count(*)::text FROM webapi_audit_events WHERE action = 'workspace.backfill' AND tenant_id IS NULL`: "1",
	} {
		if got := ownerOf(t, db, query); got != want {
			t.Errorf("%s → %s，期望 %s", query, got, want)
		}
	}
	run()
	if result.Done {
		t.Fatalf("再次回填应什么都不做：%+v", result)
	}
	if got := ownerOf(t, db, `SELECT count(*)::text FROM webapi_audit_events WHERE action = 'workspace.backfill'`); got != "1" {
		t.Fatalf("审计 %s 条", got)
	}
}
