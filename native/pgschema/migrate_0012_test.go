package pgschema_test

import (
	"context"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0012（P6a2 用户内隔离）在“停在 0011、已有业务数据与管理员”的库上应用：只增列与策略，既有行 owner_user_id 为 NULL
// （本租户范围规则除外：触发器只在写入时算，旧行也是 NULL），只有管理员/system 可见；回填后归最早的管理员、
// 共享语义行写 ”（§15.7，预览库升级路径）。全部为合成数据。
func TestMigrate0012OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	db := testdb.NewEmpty(t).Open(t, "migrate-0012")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0011"); err != nil || len(result.Applied) != 11 {
		t.Fatalf("应用到 0011: %v %v", result.Applied, err)
	}
	// 升级前：预览库已有管理员 admin 与 default 租户的业务数据（无所有者概念）。
	sys(t, db, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-admin', NULL, 'admin', '管理员', 'admin', 'x', '2026-11-28T00:00:00.000Z', 'x'),
('u-alice', 'default', 'alice', 'Alice', 'user', 'x', '2026-11-28T01:00:00.000Z', 'x')`)
	for _, query := range []string{
		`INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '', '', '[]', 'sess-old', 'x')`,
		`INSERT INTO webapi_task_policies (task_id, scope, approval, updated_at) VALUES ('task-old', '{}', '{}', 'x')`,
		`INSERT INTO chat_sessions (id, node_id, status, archived, title, agent_name, session_json, created_at, updated_at) VALUES ('sess-old', 'n', 'idle', false, '', '', '{}', 'x', 'x')`,
		`INSERT INTO chat_aop_events (id, session_id, event_id, cursor, turn_id, emitter, sequence, event_proto, created_at) VALUES ('e-old', 'sess-old', 'ev', 1, 't', 'x', 1, '\x00'::bytea, 'x')`,
		`INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r-g', '合成', true, 'global', '', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`,
		`INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, next_attempt_at, last_error, created_at, sent_at) VALUES ('n-d', 'digest:old', 'weekly_digest', '', '', '', '', 'sent', 1, NULL, '', 'x', 'x')`,
		`INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json) VALUES ('au-sla', 'x', 'user', 'vuln.sla', 'sla', '', '', '', '', '{}')`,
		`INSERT INTO webapi_vuln_sla (id, critical_days, high_days, medium_days, low_days, updated_at) VALUES (1, 1, 2, 3, 4, 'x')`,
	} {
		if _, err := execAs(ctx, db, "system", "default", query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || len(result.Applied) != 3 || result.Applied[0] != "0012" || result.Applied[2] != "0014" {
		t.Fatalf("应用 0012: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	// 升级后、回填前：旧行全部 NULL；普通用户看不到（含原本“全局”的规则），管理员看得到；共享设置表不受影响。
	for _, query := range []string{
		`SELECT owner_user_id FROM webapi_tasks WHERE id = 'task-old'`,
		`SELECT owner_user_id FROM chat_aop_events WHERE id = 'e-old'`,
		`SELECT owner_user_id FROM webapi_approval_rules WHERE id = 'r-g'`,
	} {
		if got := ownerOf(t, db, query); got != "<NULL>" {
			t.Errorf("%s → %s，期望 NULL", query, got)
		}
	}
	if n := countWhere(t, db, "user", "default", "u-alice", "webapi_tasks", "true"); n != 0 {
		t.Errorf("回填前普通用户不应看到旧任务: %d", n)
	}
	if n := countWhere(t, db, "admin", "default", "u-admin", "webapi_tasks", "true"); n != 1 {
		t.Errorf("回填前管理员应看到旧任务: %d", n)
	}
	if n := countWhere(t, db, "user", "default", "u-alice", "webapi_vuln_sla", "true"); n != 1 {
		t.Errorf("共享设置对普通用户可见: %d", n)
	}
	// 回填（Hub 启动时已有管理员 → 归最早的管理员 admin）。
	var result pgschema.OwnerBackfill
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
		var err error
		result, err = pgschema.BackfillOwners(ctx, tx, "系统", time.Now())
		return err
	}); err != nil || !result.Done || result.OwnerID != "u-admin" {
		t.Fatalf("回填 %+v %v", result, err)
	}
	for query, want := range map[string]string{
		`SELECT owner_user_id FROM webapi_tasks WHERE id = 'task-old'`:              "u-admin",
		`SELECT owner_user_id FROM webapi_task_policies WHERE task_id = 'task-old'`: "u-admin",
		`SELECT owner_user_id FROM chat_sessions WHERE id = 'sess-old'`:             "u-admin",
		`SELECT owner_user_id FROM chat_aop_events WHERE id = 'e-old'`:              "u-admin",
		`SELECT owner_user_id FROM webapi_approval_rules WHERE id = 'r-g'`:          "",
		`SELECT owner_user_id FROM webapi_notifications WHERE id = 'n-d'`:           "",
		`SELECT owner_user_id FROM webapi_audit_events WHERE id = 'au-sla'`:         "",
	} {
		if got := ownerOf(t, db, query); got != want {
			t.Errorf("%s → %q，期望 %q", query, got, want)
		}
	}
	if n := countWhere(t, db, "user", "default", "u-alice", "webapi_approval_rules", "true"); n != 1 {
		t.Errorf("回填后本租户范围规则对普通用户可见: %d", n)
	}
	if n := countWhere(t, db, "user", "default", "u-alice", "webapi_tasks", "true"); n != 0 {
		t.Errorf("回填后旧任务归管理员，普通用户仍不可见: %d", n)
	}
	// 升级后新写入：普通用户自己的任务带所有者。
	if _, err := execOwner(ctx, db, "user", "default", "u-alice", "", `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-new', '', '', '[]', '', 'x')`); err != nil {
		t.Fatal(err)
	}
	if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_tasks WHERE id = 'task-new'`); got != "u-alice" {
		t.Errorf("新任务所有者 %s", got)
	}
}
