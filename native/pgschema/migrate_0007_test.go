package pgschema_test

import (
	"context"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0007 在“停在 0006、已有业务数据”的库上应用：旧数据不变，自动验证两张表可用，
// 租户随任务继承、不可改；开关表以 task_id 为主键、尝试表状态受 CHECK 约束。
func TestMigrate0007OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0007")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0006"); err != nil || !slices.Equal(result.Applied, []string{"0001", "0002", "0003", "0004", "0005", "0006"}) {
		t.Fatalf("应用到 0006: %v %v", result.Applied, err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_task_auto_verify') IS NOT NULL`).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("0006 不应有自动验证开关表: %v %v", exists, err)
	}
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_auto_verify_runs') IS NOT NULL`).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("0006 不应有自动验证尝试表: %v %v", exists, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t2', '合成租户', now())`); err != nil {
		t.Fatal(err)
	}
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '合成', '合成目标', '[]', 'sess-old', '2026-11-27T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0007", "0008", "0009"}) {
		t.Fatalf("应用 0007: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	var objective string
	if err := db.NewRaw(`SELECT objective FROM webapi_tasks WHERE id = 'task-old'`).Scan(ctx, &objective); err != nil || objective != "合成目标" {
		t.Fatalf("旧任务 = %q %v", objective, err)
	}
	insertSwitch := func(tenant string, enabled bool) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_task_auto_verify (task_id, enabled, updated_at) VALUES ('task-old', ?, '2026-11-27T00:00:00Z')`, enabled)
			return err
		})
	}
	if err := insertSwitch("default", false); err == nil {
		t.Fatal("跨租户归属应被触发器拒绝")
	}
	if err := insertSwitch("t2", false); err != nil {
		t.Fatal(err)
	}
	var tenant string
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_task_auto_verify WHERE task_id = 'task-old'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("开关租户继承 %q %v", tenant, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE webapi_task_auto_verify SET tenant_id = 'default' WHERE task_id = 'task-old'`); err == nil {
		t.Fatal("tenant_id 不可改")
	}

	insertRun := func(tenant, id, status string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_auto_verify_runs (id, task_id, finding_id, finding_revision_id, status, verification_id, error_kind, started_at, ended_at)
VALUES (?, 'task-old', 'finding-1', 'revision-1', ?, '', '', '2026-11-27T00:00:00Z', '')`, id, status)
			return err
		})
	}
	if err := insertRun("t2", "run-1", "bogus"); err == nil {
		t.Fatal("status 枚举应被 CHECK 约束拒绝")
	}
	if err := insertRun("t2", "run-1", "started"); err != nil {
		t.Fatal(err)
	}
	if err := insertRun("default", "run-2", "failed"); err == nil {
		t.Fatal("跨租户归属应被触发器拒绝")
	}
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_auto_verify_runs WHERE id = 'run-1'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("尝试表租户继承 %q %v", tenant, err)
	}
	var indexExists bool
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_auto_verify_runs_task_started') IS NOT NULL`).Scan(ctx, &indexExists); err != nil || !indexExists {
		t.Fatalf("缺 (task_id, started_at DESC) 索引: %v %v", indexExists, err)
	}
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_auto_verify_runs_finding_revision') IS NOT NULL`).Scan(ctx, &indexExists); err != nil || !indexExists {
		t.Fatalf("缺 finding_revision 索引: %v %v", indexExists, err)
	}
}
