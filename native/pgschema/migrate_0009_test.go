package pgschema_test

import (
	"context"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0009 在“停在 0008、已有业务数据”的库上应用：旧数据不变，判断模型配置与用量两张表可用；
// 配置取 app.tenant_id、用量随任务继承租户（无任务回退 app.tenant_id），tenant_id 不可改；枚举与超时范围受 CHECK 约束。
func TestMigrate0009OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0009")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0008"); err != nil || len(result.Applied) != 8 {
		t.Fatalf("应用到 0008: %v %v", result.Applied, err)
	}
	for _, table := range []string{"webapi_judge_settings", "webapi_judge_usage"} {
		var exists bool
		if err := db.NewRaw(`SELECT to_regclass('public.' || ?) IS NOT NULL`, table).Scan(ctx, &exists); err != nil || exists {
			t.Fatalf("0008 不应有 %s: %v %v", table, exists, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t2', '合成租户', now())`); err != nil {
		t.Fatal(err)
	}
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '合成', '合成目标', '[]', 'sess-old', '2026-11-28T00:00:00Z')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at)
VALUES ('r-old', '合成规则', true, 'task', 'task-old', 'http', 'judge', '{"path":"/api/**"}', '', 'manual', '', '2026-11-28T00:00:00.000Z', '2026-11-28T00:00:00.000Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0009"}) {
		t.Fatalf("应用 0009: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	var action string
	if err := db.NewRaw(`SELECT action FROM webapi_approval_rules WHERE id = 'r-old'`).Scan(ctx, &action); err != nil || action != "judge" {
		t.Fatalf("旧规则 = %q %v", action, err)
	}

	insertSettings := func(tenant, id, source, provider string, timeout int, strictness, onError string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_judge_settings (id, enabled, source, provider, base_url, model, api_key_cipher, timeout_seconds, strictness, on_error, updated_at)
VALUES (?, false, ?, ?, '', '', '', ?, ?, ?, '2026-11-28T00:00:00.000Z')`, id, source, provider, timeout, strictness, onError)
			return err
		})
	}
	for _, bad := range []struct {
		source, provider string
		timeout          int
		strictness, err  string
	}{
		{"elsewhere", "openai", 20, "standard", "review"},
		{"custom", "gemini", 20, "standard", "review"},
		{"custom", "jev", 0, "standard", "review"},
		{"custom", "jev", 121, "standard", "review"},
		{"custom", "jev", 20, "paranoid", "review"},
		{"custom", "jev", 20, "standard", "allow"},
	} {
		if err := insertSettings("t2", "bad", bad.source, bad.provider, bad.timeout, bad.strictness, bad.err); err == nil {
			t.Fatalf("非法配置 %+v 应被 CHECK 拒绝", bad)
		}
	}
	if err := insertSettings("t2", "default", "custom", "jev", 120, "strict", "deny"); err != nil {
		t.Fatal(err)
	}
	var tenant string
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_judge_settings WHERE id = 'default'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("配置租户 %q %v", tenant, err)
	}

	insertUsage := func(tenant, id, taskID string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_judge_usage (id, session_id, task_id, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, created_at)
VALUES (?, 'sess-old', ?, 'judge-model', 10, 5, 15, 0, 0, '2026-11-28T00:00:00Z')`, id, taskID)
			return err
		})
	}
	if err := insertUsage("default", "ju-x", "task-old"); err == nil {
		t.Fatal("用量跨租户归属应被触发器拒绝")
	}
	if err := insertUsage("t2", "ju-1", "task-old"); err != nil {
		t.Fatal(err)
	}
	if err := insertUsage("t2", "ju-2", ""); err != nil { // 连接测试：无任务，回退 app.tenant_id
		t.Fatal(err)
	}
	for id, want := range map[string]string{"ju-1": "t2", "ju-2": "t2"} {
		if err := db.NewRaw(`SELECT tenant_id FROM webapi_judge_usage WHERE id = ?`, id).Scan(ctx, &tenant); err != nil || tenant != want {
			t.Fatalf("用量 %s 租户 %q %v", id, tenant, err)
		}
	}
	for _, table := range []string{"webapi_judge_settings", "webapi_judge_usage"} {
		if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET tenant_id = 'default'`); err == nil {
			t.Fatalf("%s.tenant_id 不可改", table)
		}
	}
	var exists bool
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_judge_usage_task_created') IS NOT NULL`).Scan(ctx, &exists); err != nil || !exists {
		t.Fatalf("缺索引 webapi_judge_usage_task_created: %v %v", exists, err)
	}
}
