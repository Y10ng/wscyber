package pgschema_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// asTenant 在事务内只设置 app.tenant_id（is_local=true，与 §4.4 的助手一致）后执行 fn；tenant 为空则什么都不设。
func asTenant(ctx context.Context, db *bun.DB, tenant string, fn func(tx bun.Tx) error) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if tenant != "" {
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', ?, true)`, tenant); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// asIdentity 在事务内按存储助手的方式设置身份（role 为空＝不设任何身份）后执行 fn。
// system("")/admin("") 即 role 给出、tenant 为空（跨租户）。
func asIdentity(ctx context.Context, db *bun.DB, role, tenant string, fn func(tx bun.Tx) error) error {
	return asUser(ctx, db, role, tenant, "", fn)
}

func asUser(ctx context.Context, db *bun.DB, role, tenant, user string, fn func(tx bun.Tx) error) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if role != "" {
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.role', ?, true), set_config('app.tenant_id', ?, true), set_config('app.user_id', ?, true)`, role, tenant, user); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// sys 以 system("") 执行一条语句（测试构造/核对数据用）。
func sys(t *testing.T, db *bun.DB, query string, args ...any) {
	t.Helper()
	if err := asIdentity(context.Background(), db, "system", "", func(tx bun.Tx) error {
		_, err := tx.ExecContext(context.Background(), query, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func addTenant(t *testing.T, db *bun.DB, id string) {
	t.Helper()
	sys(t, db, `INSERT INTO tenants (id, name, created_at) VALUES (?, ?, '2026-11-28T00:00:00Z')`, id, "合成租户 "+id)
}

func insertTask(ctx context.Context, conn bun.IConn, id string) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES (?, '', '', '[]', '', '2026-11-22T00:00:00Z')`, id)
	return err
}

func insertAsset(ctx context.Context, conn bun.IConn, id string) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO webapi_assets (id, name, owner, environment, known_info, objective, origins_json, forbidden, scope, approval, archived, created_at, updated_at)
VALUES (?, '合成资产', '', 'test', '', '', '["https://app.example.test"]', '', '{}', '{}', false, 'x', 'x')`, id)
	return err
}

func insertPolicy(ctx context.Context, conn bun.IConn, taskID string) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO webapi_task_policies (task_id, scope, approval, updated_at) VALUES (?, '{}', '{}', '2026-11-22T00:00:00Z')`, taskID)
	return err
}

// tenantOf 以 system("") 读一个 tenant_id（NULL 读成空串）。
func tenantOf(t *testing.T, db *bun.DB, query string, args ...any) string {
	t.Helper()
	var tenant *string
	if err := asIdentity(context.Background(), db, "system", "", func(tx bun.Tx) error {
		return tx.NewRaw(query, args...).Scan(context.Background(), &tenant)
	}); err != nil {
		t.Fatal(err)
	}
	if tenant == nil {
		return ""
	}
	return *tenant
}

func TestTenantDefaultsAndInheritance(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "tenant-test")
	addTenant(t, db, "t2")

	// 根表：没有 app.tenant_id 时插入失败（失败可见，不落默认租户）；跨租户的 system("") 也一样。
	if err := insertTask(ctx, db, "task-none"); pgCode(err) != "WT001" {
		t.Fatalf("未设租户插根表应 WT001: %v", err)
	}
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error { return insertTask(ctx, tx, "task-none") }); pgCode(err) != "WT001" {
		t.Fatalf("system(\"\") 插根表应 WT001: %v", err)
	}
	// 根表：取 app.tenant_id。
	if err := asTenant(ctx, db, "default", func(tx bun.Tx) error { return insertTask(ctx, tx, "task-a") }); err != nil {
		t.Fatal(err)
	}
	if err := asTenant(ctx, db, "t2", func(tx bun.Tx) error { return insertTask(ctx, tx, "task-b") }); err != nil {
		t.Fatal(err)
	}
	if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_tasks WHERE id = 'task-b'`); got != "t2" {
		t.Fatalf("task-b 租户 %q", got)
	}

	// 子表：system("") 时从父行继承（上游 context.Background() 写事件即此路径）。
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error { return insertPolicy(ctx, tx, "task-b") }); err != nil {
		t.Fatal(err)
	}
	if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_task_policies WHERE task_id = 'task-b'`); got != "t2" {
		t.Fatalf("子表应继承父行租户，得到 %q", got)
	}
	// 子表：会话租户与父行一致时允许。
	if err := asTenant(ctx, db, "default", func(tx bun.Tx) error { return insertPolicy(ctx, tx, "task-a") }); err != nil {
		t.Fatal(err)
	}
	// 子表：父行不存在 → 拒绝。
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error { return insertPolicy(ctx, tx, "task-missing") }); pgCode(err) != "WT003" {
		t.Fatalf("无父行应 WT003: %v", err)
	}
	if err := asTenant(ctx, db, "default", func(tx bun.Tx) error { return insertPolicy(ctx, tx, "task-missing") }); pgCode(err) != "WT003" {
		t.Fatalf("设了租户也不能绕过父行检查: %v", err)
	}
	// 子表：设了租户 default 时他租户父行不可见（RLS）→ WT003，不泄露存在性以外的信息。
	sys(t, db, `DELETE FROM webapi_task_policies`)
	if err := asTenant(ctx, db, "default", func(tx bun.Tx) error { return insertPolicy(ctx, tx, "task-b") }); pgCode(err) != "WT003" {
		t.Fatalf("他租户父行应不可见（WT003）: %v", err)
	}
	// 子表：显式 tenant_id 与父行不一致 → 拒绝。
	err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_task_policies (task_id, scope, approval, updated_at, tenant_id) VALUES ('task-b', '{}', '{}', 'x', 'default')`)
		return err
	})
	if pgCode(err) != "WT002" {
		t.Fatalf("显式租户不一致应 WT002: %v", err)
	}

	// 多级：verification_results ← verifications ← tasks。
	sys(t, db, `INSERT INTO webapi_verifications (id, task_id, finding_id, source_revision_id, session_id, created_at) VALUES ('ver-b', 'task-b', 'f', 'r', 'sess-ver-b', 'x')`)
	sys(t, db, `INSERT INTO webapi_verification_results (verification_id, session_id, turn_id, call_id, payload_json, created_at) VALUES ('ver-b', 's', 't', 'c', '{}', 'x')`)
	if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_verification_results WHERE verification_id = 'ver-b'`); got != "t2" {
		t.Fatalf("孙表租户 %q", got)
	}

	// 外键列为空（如出口流量 task_id 未知）→ 回退 app.tenant_id；都没有则失败。
	insertFlow := func(conn bun.IConn, id string) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO webapi_egress_flows (id, task_id, session_id, turn_id, call_id, tool, method, url, host, decision, error, flow_pb, request_bytes, response_bytes, preview_truncated, created_at)
VALUES (?, '', '', '', '', 'bash', 'GET', 'http://x/', 'x', 'allow', '', '\x00'::bytea, 0, 0, false, 'x')`, id)
		return err
	}
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error { return insertFlow(tx, "flow-none") }); pgCode(err) != "WT001" {
		t.Fatalf("空外键且未设租户应 WT001: %v", err)
	}
	if err := asTenant(ctx, db, "t2", func(tx bun.Tx) error { return insertFlow(tx, "flow-t2") }); err != nil {
		t.Fatal(err)
	}
	if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_egress_flows WHERE id = 'flow-t2'`); got != "t2" {
		t.Fatalf("回退会话租户，得到 %q", got)
	}

	// 原生事件从会话继承。
	if err := asTenant(ctx, db, "t2", func(tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO chat_sessions (id, node_id, status, archived, title, agent_name, session_json, created_at, updated_at) VALUES ('sess-1', 'n', 'idle', false, '', '', '{}', 'x', 'x')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sys(t, db, `INSERT INTO chat_aop_events (id, session_id, event_id, cursor, turn_id, emitter, sequence, event_proto, created_at) VALUES ('e1', 'sess-1', 'ev1', 1, 't', 'x', 1, '\x00'::bytea, 'x')`)
	if got := tenantOf(t, db, `SELECT tenant_id FROM chat_aop_events WHERE id = 'e1'`); got != "t2" {
		t.Fatalf("事件应继承会话租户，得到 %q", got)
	}
	// raw_artifacts 的 identity 游标。
	if err := asTenant(ctx, db, "t2", func(tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO raw_artifacts (event_id, event_proto, created_at) VALUES ('a1', '\x00'::bytea, 'x'), ('a2', '\x00'::bytea, 'x')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var maxCursor int64
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
		return tx.NewRaw(`SELECT max(cursor) FROM raw_artifacts`).Scan(ctx, &maxCursor)
	}); err != nil || maxCursor != 2 {
		t.Fatalf("identity 游标 %d %v", maxCursor, err)
	}

	// 不允许改 tenant_id。
	err = asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE webapi_tasks SET tenant_id = 'default' WHERE id = 'task-b'`)
		return err
	})
	if pgCode(err) != "WT004" {
		t.Fatalf("改 tenant_id 应 WT004: %v", err)
	}
	sys(t, db, `UPDATE webapi_tasks SET objective = 'changed' WHERE id = 'task-b'`)
}

// set_config(..., true) 用过后，同一连接的下一个事务里 app.tenant_id 是空串而不是未定义；
// 必须仍按“未设置”处理，否则会落到空租户或沿用上个请求的租户。
func TestTenantSettingDoesNotLeakAcrossTransactions(t *testing.T) {
	ctx := context.Background()
	database := testdb.New(t)
	db, err := pgschema.OpenDB(database.URL, "tenant-leak", pgschema.PoolOptions{MaxOpenConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := asTenant(ctx, db, "default", func(tx bun.Tx) error { return insertTask(ctx, tx, "task-1") }); err != nil {
		t.Fatal(err)
	}
	if err := insertTask(ctx, db, "task-2"); pgCode(err) != "WT001" {
		t.Fatalf("上一事务的租户不应残留: %v", err)
	}
	var visible int
	if err := db.NewRaw(`SELECT count(*) FROM webapi_tasks`).Scan(ctx, &visible); err != nil || visible != 0 {
		t.Fatalf("上一事务的身份不应残留（无身份读应为空）: %d %v", visible, err)
	}
}

func TestCountersAndTenantScopedFindingNumber(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "tenant-counter")
	addTenant(t, db, "t2")
	// 应用的取号写法（webapi finding_store）：显式给出任务租户，在该租户身份下执行（与 RLS 无关）。
	next := func(identityTenant, tenant string) (int64, error) {
		var value int64
		err := asIdentity(ctx, db, "system", identityTenant, func(tx bun.Tx) error {
			return tx.NewRaw(`INSERT INTO webapi_counters (tenant_id, name, value) VALUES (?, 'finding_number', 1)
ON CONFLICT (tenant_id, name) DO UPDATE SET value = webapi_counters.value + 1 RETURNING value`, tenant).Scan(ctx, &value)
		})
		return value, err
	}
	a, errA := next("default", "default")
	b, errB := next("", "default")
	c, errC := next("t2", "t2")
	if errA != nil || errB != nil || errC != nil || a != 1 || b != 2 || c != 1 {
		t.Fatalf("计数器 %d %d %d (%v %v %v)", a, b, c, errA, errB, errC)
	}
	// 他租户身份下碰不到别人的计数器：插入被 WITH CHECK 拒绝。
	if _, err := next("t2", "default"); pgCode(err) != "42501" {
		t.Fatalf("他租户计数器应被 RLS 拒绝: %v", err)
	}
	// 漏洞编号租户内唯一：两个租户可各有 1 号，同租户重复则冲突。
	for _, task := range []struct{ id, tenant string }{{"ta", "default"}, {"tb", "t2"}} {
		if err := asTenant(ctx, db, task.tenant, func(tx bun.Tx) error { return insertTask(ctx, tx, task.id) }); err != nil {
			t.Fatal(err)
		}
	}
	insertFinding := func(id, task string) error {
		return asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_findings (id, task_id, number, status, current_revision, current_revision_id, created_at, updated_at) VALUES (?, ?, 1, 'candidate', 1, 'r', 'x', 'x')`, id, task)
			return err
		})
	}
	if err := insertFinding("f1", "ta"); err != nil {
		t.Fatal(err)
	}
	if err := insertFinding("f2", "tb"); err != nil {
		t.Fatalf("不同租户同编号应允许: %v", err)
	}
	if err := insertFinding("f3", "ta"); pgCode(err) != "23505" {
		t.Fatalf("同租户同编号应唯一冲突: %v", err)
	}
}
