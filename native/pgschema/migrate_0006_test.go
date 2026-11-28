package pgschema_test

import (
	"context"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0006 在“停在 0005、已有业务数据”的库上应用：旧数据不变，压缩用量表可用，租户随任务继承、未归属行回退会话租户、不可改。
func TestMigrate0006OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0006")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0005"); err != nil || !slices.Equal(result.Applied, []string{"0001", "0002", "0003", "0004", "0005"}) {
		t.Fatalf("应用到 0005: %v %v", result.Applied, err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_compact_usage') IS NOT NULL`).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("0005 不应有压缩用量表: %v %v", exists, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t2', '合成租户', now())`); err != nil {
		t.Fatal(err)
	}
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '合成', '合成目标', '[]', 'sess-old', '2026-11-20T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0006", "0007", "0008", "0009"}) {
		t.Fatalf("应用 0006: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	var objective string
	if err := db.NewRaw(`SELECT objective FROM webapi_tasks WHERE id = 'task-old'`).Scan(ctx, &objective); err != nil || objective != "合成目标" {
		t.Fatalf("旧任务 = %q %v", objective, err)
	}
	insert := func(tenant, id, taskID string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_compact_usage (id, session_id, task_id, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, created_at)
VALUES (?, '', ?, 'demo', 300, 30, 330, 0, 0, '2026-11-27T00:00:00Z')`, id, taskID)
			return err
		})
	}
	if err := insert("default", "cu-1", "task-old"); err == nil {
		t.Fatal("跨租户归属应被触发器拒绝")
	}
	if err := insert("t2", "cu-1", "task-old"); err != nil {
		t.Fatal(err)
	}
	if err := insert("default", "cu-2", ""); err != nil {
		t.Fatal(err)
	}
	tenantOf := func(id string) string {
		var tenant string
		if err := db.NewRaw(`SELECT tenant_id FROM webapi_compact_usage WHERE id = ?`, id).Scan(ctx, &tenant); err != nil {
			t.Fatal(err)
		}
		return tenant
	}
	if tenantOf("cu-1") != "t2" || tenantOf("cu-2") != "default" {
		t.Fatalf("租户继承 %q %q", tenantOf("cu-1"), tenantOf("cu-2"))
	}
	if _, err := db.ExecContext(ctx, `UPDATE webapi_compact_usage SET tenant_id = 'default' WHERE id = 'cu-1'`); err == nil {
		t.Fatal("tenant_id 不可改")
	}
}
