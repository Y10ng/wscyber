package pgschema_test

import (
	"context"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0008 在“停在 0007、已有业务数据”的库上应用：旧数据不变，审批规则四张表可用；
// 规则与内置开关取 app.tenant_id，拦截记录随任务、说明随审批记录继承租户，tenant_id 不可改；枚举受 CHECK 约束。
func TestMigrate0008OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0008")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0007"); err != nil || len(result.Applied) != 7 {
		t.Fatalf("应用到 0007: %v %v", result.Applied, err)
	}
	for _, table := range []string{"webapi_approval_rules", "webapi_approval_builtin_state", "webapi_gate_decisions", "webapi_approval_notes"} {
		var exists bool
		if err := db.NewRaw(`SELECT to_regclass('public.' || ?) IS NOT NULL`, table).Scan(ctx, &exists); err != nil || exists {
			t.Fatalf("0007 不应有 %s: %v %v", table, exists, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t2', '合成租户', now())`); err != nil {
		t.Fatal(err)
	}
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '合成', '合成目标', '[]', 'sess-old', '2026-11-27T00:00:00Z')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_approvals (id, operation_id, task_id, session_id, parent_session_id, turn_id, call_id, tool, summary, reason, status, decided_by, status_reason, hub_instance, created_at, expires_at, decided_at)
VALUES ('ap-old', 'op-old', 'task-old', 'sess-old', '', 'turn', 'call', 'bash', 'rm -rf /tmp/x', '合成', 'rejected', 'user', '', 'hub', '2026-11-27T00:00:00.000Z', '2026-11-27T00:10:00.000Z', '2026-11-27T00:01:00.000Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0008", "0009"}) {
		t.Fatalf("应用 0008: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	var summary string
	if err := db.NewRaw(`SELECT summary FROM webapi_approvals WHERE id = 'ap-old'`).Scan(ctx, &summary); err != nil || summary != "rm -rf /tmp/x" {
		t.Fatalf("旧审批记录 = %q %v", summary, err)
	}

	insertRule := func(tenant, id, scope, scopeID, tool, action, source string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at)
VALUES (?, '合成规则', true, ?, ?, ?, ?, '{}', '', ?, '', '2026-11-27T00:00:00.000Z', '2026-11-27T00:00:00.000Z')`, id, scope, scopeID, tool, action, source)
			return err
		})
	}
	for _, bad := range [][]string{
		{"r-bad1", "everywhere", "", "http", "deny", "manual"},
		{"r-bad2", "global", "x", "http", "deny", "manual"},
		{"r-bad3", "task", "", "http", "deny", "manual"},
		{"r-bad4", "global", "", "ftp", "deny", "manual"},
		{"r-bad5", "global", "", "http", "maybe", "manual"},
		{"r-bad6", "global", "", "http", "deny", "imported"},
	} {
		if err := insertRule("t2", bad[0], bad[1], bad[2], bad[3], bad[4], bad[5]); err == nil {
			t.Fatalf("非法规则 %v 应被 CHECK 拒绝", bad)
		}
	}
	// judge 为 AP2 预留，表结构已接受。
	if err := insertRule("t2", "r-1", "task", "task-old", "command", "judge", "approval"); err != nil {
		t.Fatal(err)
	}
	var tenant string
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_approval_rules WHERE id = 'r-1'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("规则租户 %q %v", tenant, err)
	}
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_approval_builtin_state (rule_id, enabled, updated_at) VALUES ('cmd.rm', false, '2026-11-27T00:00:00.000Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_approval_builtin_state WHERE rule_id = 'cmd.rm'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("内置开关租户 %q %v", tenant, err)
	}

	insertGate := func(tenant, id, outcome, decidedBy string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_gate_decisions (id, task_id, session_id, parent_session_id, turn_id, call_id, tool, summary, outcome, decided_by, rule_id, rule_name, would_be, reason, approval_id, model_json, created_at)
VALUES (?, 'task-old', 'sess-old', '', 'turn', 'call', 'bash', 'rm -rf /tmp/x', ?, ?, 'cmd.rm', '递归/强制删除', '', '合成', '', '', '2026-11-27T00:00:00.000Z')`, id, outcome, decidedBy)
			return err
		})
	}
	if err := insertGate("t2", "gd-bad", "judge", "builtin"); err == nil {
		t.Fatal("outcome 枚举应被 CHECK 拒绝")
	}
	if err := insertGate("t2", "gd-bad", "deny", "someone"); err == nil {
		t.Fatal("decided_by 枚举应被 CHECK 拒绝")
	}
	if err := insertGate("default", "gd-x", "deny", "user_rule"); err == nil {
		t.Fatal("跨租户归属应被触发器拒绝")
	}
	if err := insertGate("t2", "gd-1", "deny", "unattended"); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_gate_decisions WHERE id = 'gd-1'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("拦截记录租户继承 %q %v", tenant, err)
	}
	insertNote := func(tenant string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_approval_notes (approval_id, note, created_at) VALUES ('ap-old', '合成说明', '2026-11-27T00:01:00.000Z')`)
			return err
		})
	}
	if err := insertNote("default"); err == nil {
		t.Fatal("说明跨租户归属应被触发器拒绝")
	}
	if err := insertNote("t2"); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_approval_notes WHERE approval_id = 'ap-old'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("说明租户继承 %q %v", tenant, err)
	}
	for _, table := range []string{"webapi_approval_rules", "webapi_approval_builtin_state", "webapi_gate_decisions", "webapi_approval_notes"} {
		if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET tenant_id = 'default'`); err == nil {
			t.Fatalf("%s.tenant_id 不可改", table)
		}
	}
	for _, index := range []string{"webapi_gate_decisions_task_created", "webapi_gate_decisions_rule_created", "webapi_gate_decisions_created", "webapi_gate_decisions_approval", "webapi_approval_rules_scope"} {
		var exists bool
		if err := db.NewRaw(`SELECT to_regclass('public.' || ?) IS NOT NULL`, index).Scan(ctx, &exists); err != nil || !exists {
			t.Fatalf("缺索引 %s: %v %v", index, exists, err)
		}
	}
}
