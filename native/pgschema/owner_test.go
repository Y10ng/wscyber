package pgschema_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 用户内隔离（TENANCY §15、0012）：同租户 t-alpha 两个普通用户 u1/u2 的合成数据。

// asOwner 同 asUser，另设 app.owner_user_id（“代表谁落库”）。
func asOwner(ctx context.Context, db *bun.DB, role, tenant, user, owner string, fn func(tx bun.Tx) error) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.role', ?, true), set_config('app.tenant_id', ?, true), set_config('app.user_id', ?, true), set_config('app.owner_user_id', ?, true)`,
			role, tenant, user, owner); err != nil {
			return err
		}
		return fn(tx)
	})
}

func execOwner(ctx context.Context, db *bun.DB, role, tenant, user, owner, query string, args ...any) (int64, error) {
	var affected int64
	err := asOwner(ctx, db, role, tenant, user, owner, func(tx bun.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		affected, err = res.RowsAffected()
		return err
	})
	return affected, err
}

func countWhere(t *testing.T, db *bun.DB, role, tenant, user, table, where string) int {
	t.Helper()
	var n int
	if err := asUser(context.Background(), db, role, tenant, user, func(tx bun.Tx) error {
		return tx.NewRaw(fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, table, where)).Scan(context.Background(), &n)
	}); err != nil {
		t.Fatalf("%s 以 %s(%s,%s) 计数: %v", table, role, tenant, user, err)
	}
	return n
}

func ownerOf(t *testing.T, db *bun.DB, query string, args ...any) string {
	t.Helper()
	var owner *string
	if err := asIdentity(context.Background(), db, "system", "", func(tx bun.Tx) error {
		return tx.NewRaw(query, args...).Scan(context.Background(), &owner)
	}); err != nil {
		t.Fatal(err)
	}
	if owner == nil {
		return "<NULL>"
	}
	return *owner
}

// ownerRow 生成 table 的一行：键与引用列取 key（u1/u2）对应的父行；patch 覆盖列值。
func ownerRow(table, key string, columns []rlsColumn, patch map[string]any, fresh bool) (string, []any) {
	var names, marks []string
	var args []any
	for _, col := range columns {
		value, ok := patch[col.name]
		if !ok {
			value = rlsValue(table, key, col)
			if text, isText := value.(string); isText && fresh && (strings.HasSuffix(text, ".example.test") || col.name == "id") {
				value = "fresh." + text
			}
		}
		names = append(names, col.name)
		marks = append(marks, "?")
		args = append(args, value)
	}
	for name, value := range patch {
		if !slices.ContainsFunc(columns, func(c rlsColumn) bool { return c.name == name }) {
			names = append(names, name)
			marks = append(marks, "?")
			args = append(args, value)
		}
	}
	return fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(names, ", "), strings.Join(marks, ", ")), args
}

// ownerPatch：同租户两用户的数据需要避开的唯一键/CHECK（漏洞编号租户内唯一；审批规则改为任务范围以便有所有者）。
func ownerPatch(table, key string) map[string]any {
	patch := map[string]any{}
	switch table {
	case "webapi_findings":
		patch["number"] = map[string]int{"u1": 1, "u2": 2}[key]
	case "webapi_approval_rules":
		patch["scope"], patch["scope_id"] = "task", "task-"+key
	}
	return patch
}

// 一致性：每张业务表要么有 owner_user_id、要么在租户共享白名单里；归属用户的表用 owner_rw（审计 audit_rw）、
// 挂所有者不可改触发器、且新行所有者有来源（根表默认值或 BEFORE INSERT 触发器）。新加的表漏了即失败。
func TestOwnerColumnConsistency(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "owner-consistency")
	tables := rlsBusinessTables(t, db)
	owned, err := pgschema.OwnedTables(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	shared := append([]string{}, pgschema.SharedTables...)
	for _, table := range tables {
		has, isShared := slices.Contains(owned, table), slices.Contains(shared, table)
		if has == isShared {
			t.Errorf("%s：有所有者列=%v、在租户共享白名单=%v，必须恰居其一（§15.2 一致性）", table, has, isShared)
		}
	}
	// webapi_counters 属身份组表（不在 rlsBusinessTables），同样是租户共享、无所有者列。
	if slices.Contains(owned, "webapi_counters") || !slices.Contains(shared, "webapi_counters") {
		t.Errorf("webapi_counters 应是租户共享且无所有者列")
	}
	if len(owned) != 59 {
		t.Errorf("归属用户的表 %d 张，期望 59: %v", len(owned), owned)
	}
	policies := map[string][]string{}
	rows, err := db.QueryContext(ctx, `SELECT tablename::text, policyname::text FROM pg_policies WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var table, policy string
		if err := rows.Scan(&table, &policy); err != nil {
			t.Fatal(err)
		}
		policies[table] = append(policies[table], policy)
	}
	rows.Close()
	triggers := map[string][]string{}
	rows, err = db.QueryContext(ctx, `SELECT c.relname::text, t.tgname::text FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
WHERE c.relnamespace = 'public'::regnamespace AND NOT t.tgisinternal`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var table, trigger string
		if err := rows.Scan(&table, &trigger); err != nil {
			t.Fatal(err)
		}
		triggers[table] = append(triggers[table], trigger)
	}
	rows.Close()
	defaults := map[string]string{}
	rows, err = db.QueryContext(ctx, `SELECT table_name::text, COALESCE(column_default, '') FROM information_schema.columns WHERE table_schema = 'public' AND column_name = 'owner_user_id'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var table, def string
		if err := rows.Scan(&table, &def); err != nil {
			t.Fatal(err)
		}
		defaults[table] = def
	}
	rows.Close()
	for _, table := range owned {
		want := "owner_rw"
		if table == "webapi_audit_events" {
			want = "audit_rw"
		}
		if !slices.Equal(policies[table], []string{want}) {
			t.Errorf("%s 策略 %v，期望只有 %s", table, policies[table], want)
		}
		if !slices.Contains(triggers[table], "wscyber_owner_immutable") {
			t.Errorf("%s 缺所有者不可改触发器", table)
		}
		source := strings.Contains(defaults[table], "wscyber_current_owner()")
		for _, name := range []string{"wscyber_tenant_inherit", "wscyber_audit_owner", "wscyber_rule_owner"} {
			source = source || slices.Contains(triggers[table], name)
		}
		if !source {
			t.Errorf("%s 新行所有者没有来源（根表默认值或继承/专用触发器）", table)
		}
	}
	for _, table := range shared {
		if !slices.Equal(policies[table], []string{"tenant_rw"}) {
			t.Errorf("租户共享表 %s 策略 %v，期望 tenant_rw", table, policies[table])
		}
	}
}

// 两用户逐表：互不可见、不可改删、不可越权插入；子表继承所有者；admin/system 全见；共享表双方可见可改。
func TestOwnerIsolationEveryTable(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "owner-isolation")
	addTenant(t, db, "t-alpha")
	tables := rlsBusinessTables(t, db)
	columns := rlsTableColumns(t, db)
	order := []string{}
	for _, parent := range rlsParents {
		order = append(order, parent.table)
	}
	for _, table := range tables {
		if !slices.Contains(order, table) {
			order = append(order, table)
		}
	}
	for _, key := range []string{"u1", "u2"} {
		for _, table := range order {
			if slices.Contains(pgschema.SharedTables, table) && key == "u2" {
				continue // 共享表只由 u1 写一行，看 u2 能否看见/修改
			}
			query, args := ownerRow(table, key, columns[table], ownerPatch(table, key), false)
			if err := asUser(ctx, db, "user", "t-alpha", key, func(tx bun.Tx) error {
				_, err := tx.ExecContext(ctx, query, args...)
				return err
			}); err != nil {
				t.Fatalf("%s 以 user(t-alpha,%s) 插入: %v\n%s", table, key, err, query)
			}
		}
	}

	for _, table := range tables {
		t.Run(table, func(t *testing.T) {
			if slices.Contains(pgschema.SharedTables, table) {
				for _, user := range []string{"u1", "u2"} {
					if n := countWhere(t, db, "user", "t-alpha", user, table, "true"); n != 1 {
						t.Errorf("共享表 %s 对 %s 可见 %d 行，期望 1", table, user, n)
					}
				}
				if n, err := execOwner(ctx, db, "user", "t-alpha", "u2", "", fmt.Sprintf(`UPDATE %s SET tenant_id = tenant_id`, table)); err != nil || n != 1 {
					t.Errorf("共享表 %s 由 u2 修改 u1 写的行: %d %v", table, n, err)
				}
				return
			}
			for _, user := range []string{"u1", "u2"} {
				if n := countWhere(t, db, "user", "t-alpha", user, table, "true"); n != 1 {
					t.Errorf("%s 可见 %d 行，期望只见自己的 1 行", user, n)
				}
				if n := countWhere(t, db, "system", "", "", table, "owner_user_id = '"+user+"'"); n != 1 {
					t.Errorf("%s 名下应恰有 1 行（子表继承父行所有者）: %d", user, n)
				}
			}
			if n := countWhere(t, db, "admin", "t-alpha", "adm", table, "true"); n != 2 {
				t.Errorf("admin(t-alpha) 应见 2 行: %d", n)
			}
			if n := countWhere(t, db, "system", "", "", table, "true"); n != 2 {
				t.Errorf("system(\"\") 应见 2 行: %d", n)
			}
			// u1 改/删 u2 的行：影响 0 行。
			if n, err := execOwner(ctx, db, "user", "t-alpha", "u1", "", fmt.Sprintf(`UPDATE %s SET tenant_id = tenant_id WHERE owner_user_id = 'u2'`, table)); err != nil || n != 0 {
				t.Errorf("u1 改 u2 行: %d %v", n, err)
			}
			if n, err := execOwner(ctx, db, "user", "t-alpha", "u1", "", fmt.Sprintf(`DELETE FROM %s WHERE owner_user_id = 'u2'`, table)); err != nil || n != 0 {
				t.Errorf("u1 删 u2 行: %d %v", n, err)
			}
			// u1 越权插入：引用 u2 的父行并显式写所有者 u2 → 根表 WITH CHECK（42501）、子表看不到父行（WT003）、
			// 审批规则看不到任务（WT005）。
			patch := ownerPatch(table, "u2")
			if table == "webapi_findings" {
				patch["number"] = 9
			}
			patch["owner_user_id"] = "u2"
			query, args := ownerRow(table, "u2", columns[table], patch, true)
			if _, err := execOwner(ctx, db, "user", "t-alpha", "u1", "", query, args...); !slices.Contains([]string{"42501", "WT003", "WT005"}, pgCode(err)) {
				t.Errorf("u1 写入 u2 名下的行应被拒绝: %v", err)
			}
			// 所有者不可改（值 → 他值 WT007）。
			if _, err := execAs(ctx, db, "system", "", fmt.Sprintf(`UPDATE %s SET owner_user_id = 'u2' WHERE owner_user_id = 'u1'`, table)); pgCode(err) != "WT007" {
				t.Errorf("改所有者应 WT007: %v", err)
			}
			if n := countWhere(t, db, "system", "", "", table, "true"); n != 2 {
				t.Errorf("越权尝试后数据应不变: %d", n)
			}
		})
	}
}

// 触发器与特殊行：显式不同所有者 WT006、引用同所有者、” 共享行、NULL 行仅 admin/system、默认所有者来源、审计可见性。
func TestOwnerTriggersAndSpecialRows(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "owner-triggers")
	addTenant(t, db, "t-alpha")
	for _, user := range []string{"u1", "u2"} {
		if err := asUser(ctx, db, "user", "t-alpha", user, func(tx bun.Tx) error {
			if err := insertTask(ctx, tx, "task-"+user); err != nil {
				return err
			}
			if err := insertAsset(ctx, tx, "asset-"+user); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_findings (id, task_id, number, status, current_revision, current_revision_id, created_at, updated_at) VALUES (?, ?, ?, 'candidate', 1, 'r', 'x', 'x')`,
				"wf-"+user, "task-"+user, map[string]int{"u1": 1, "u2": 2}[user])
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	sys(t, db, `INSERT INTO webapi_proxies (id, name, type, host, port, username, secret_cipher, note, created_at, updated_at, tenant_id) VALUES ('px-1', '合成代理', 'http', 'proxy.example.test', 8080, '', '', '', 'x', 'x', 't-alpha')`)

	t.Run("默认所有者来源", func(t *testing.T) {
		// admin 在所选租户新建＝admin 自己；按记录操作（app.owner_user_id）＝记录所有者；system 无所有者＝NULL。
		if _, err := execOwner(ctx, db, "admin", "t-alpha", "adm", "", `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-adm', '', '', '[]', '', 'x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := execOwner(ctx, db, "admin", "t-alpha", "adm", "u1", `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-for-u1', '', '', '[]', '', 'x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := execOwner(ctx, db, "system", "t-alpha", "", "", `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-null', '', '', '[]', '', 'x')`); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]string{"task-adm": "adm", "task-for-u1": "u1", "task-null": "<NULL>", "task-u2": "u2"} {
			if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_tasks WHERE id = ?`, id); got != want {
				t.Errorf("%s 所有者 %s，期望 %s", id, got, want)
			}
		}
		// NULL 行只有 admin/system 可见。
		for _, user := range []string{"u1", "u2"} {
			if n := countWhere(t, db, "user", "t-alpha", user, "webapi_tasks", "id = 'task-null'"); n != 0 {
				t.Errorf("%s 不应看见无所有者行", user)
			}
		}
		if n := countWhere(t, db, "admin", "t-alpha", "adm", "webapi_tasks", "id = 'task-null'"); n != 1 {
			t.Errorf("admin 应看见无所有者行")
		}
		// 普通用户不能“代表他人”落库：owner GUC 设成他人 → WITH CHECK 拒绝。
		if _, err := execOwner(ctx, db, "user", "t-alpha", "u1", "u2", `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-x', '', '', '[]', '', 'x')`); pgCode(err) != "42501" {
			t.Errorf("user 代表他人落库应 42501: %v", err)
		}
		// 管理员按记录操作写子表：继承父行所有者（与 GUC 无关）。
		if _, err := execOwner(ctx, db, "admin", "t-alpha", "adm", "", `INSERT INTO webapi_task_policies (task_id, scope, approval, updated_at) VALUES ('task-u2', '{}', '{}', 'x')`); err != nil {
			t.Fatal(err)
		}
		if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_task_policies WHERE task_id = 'task-u2'`); got != "u2" {
			t.Errorf("子表应继承父行所有者 u2，得 %s", got)
		}
		// 显式给出不同所有者 → WT006。
		if _, err := execAs(ctx, db, "system", "", `INSERT INTO webapi_task_policies (task_id, scope, approval, updated_at, owner_user_id) VALUES ('task-u1', '{}', '{}', 'x', 'u2')`); pgCode(err) != "WT006" {
			t.Errorf("显式不同所有者应 WT006: %v", err)
		}
		// 外键列为空的子表行（普通对话出口记录）：回退当前所有者。
		if _, err := execOwner(ctx, db, "system", "t-alpha", "", "u2", `INSERT INTO webapi_egress_flows (id, task_id, session_id, turn_id, call_id, tool, method, url, host, decision, error, flow_pb, request_bytes, response_bytes, preview_truncated, created_at)
VALUES ('flow-u2', '', 's', '', '', 'bash', 'GET', 'http://x/', 'x', 'allow', '', '\x00'::bytea, 0, 0, false, 'x')`); err != nil {
			t.Fatal(err)
		}
		if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_egress_flows WHERE id = 'flow-u2'`); got != "u2" {
			t.Errorf("无任务出口记录应落会话所有者 u2，得 %s", got)
		}
		// 回填：NULL → 值允许（不可改只拦值 → 他值）。
		if _, err := execAs(ctx, db, "system", "", `UPDATE webapi_tasks SET owner_user_id = 'adm' WHERE id = 'task-null'`); err != nil {
			t.Errorf("NULL → 值应允许: %v", err)
		}
		if _, err := execAs(ctx, db, "system", "", `UPDATE webapi_tasks SET owner_user_id = NULL WHERE id = 'task-null'`); pgCode(err) != "WT007" {
			t.Errorf("值 → NULL 应 WT007: %v", err)
		}
	})

	t.Run("引用同所有者", func(t *testing.T) {
		cases := []struct{ name, query string }{
			{"asset_tasks.asset_id", `INSERT INTO webapi_asset_tasks (task_id, asset_id, created_at) VALUES ('task-u1', 'asset-u2', 'x')`},
			{"asset_vuln_members.finding_id", `INSERT INTO webapi_asset_vuln_members (finding_id, vuln_id, asset_id, task_id, link, created_at, updated_at) VALUES ('wf-u2', 'v1', 'asset-u1', 'task-u1', '', 'x', 'x')`},
			{"asset_vuln_members.task_id", `INSERT INTO webapi_asset_vuln_members (finding_id, vuln_id, asset_id, task_id, link, created_at, updated_at) VALUES ('wf-u1', 'v1', 'asset-u1', 'task-u2', '', 'x', 'x')`},
		}
		for _, tc := range cases {
			// 管理员（两边都可见）下也拒绝：所有者不同 WT005。
			if _, err := execOwner(ctx, db, "admin", "t-alpha", "adm", "", tc.query); pgCode(err) != "WT005" {
				t.Errorf("%s 引用他人对象应 WT005: %v", tc.name, err)
			}
		}
		if _, err := execOwner(ctx, db, "user", "t-alpha", "u1", "", `INSERT INTO webapi_asset_tasks (task_id, asset_id, created_at) VALUES ('task-u1', 'asset-u1', 'x')`); err != nil {
			t.Errorf("同所有者引用应允许: %v", err)
		}
		// 引用租户共享对象（代理档）只核对租户。
		if _, err := execOwner(ctx, db, "user", "t-alpha", "u2", "", `INSERT INTO webapi_task_egress (task_id, mode, proxy_id, updated_at) VALUES ('task-u2', 'proxy', 'px-1', 'x')`); err != nil {
			t.Errorf("引用共享代理档应允许: %v", err)
		}
	})

	t.Run("审批规则所有者", func(t *testing.T) {
		insertRule := func(role, user, id, scope, scopeID string) error {
			_, err := execOwner(ctx, db, role, "t-alpha", user, "", `INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES (?, '合成', true, ?, ?, 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`, id, scope, scopeID)
			return err
		}
		if err := insertRule("user", "u1", "r-global", "global", ""); err != nil {
			t.Fatal(err)
		}
		if err := insertRule("user", "u1", "r-task", "task", "task-u1"); err != nil {
			t.Fatal(err)
		}
		if err := insertRule("admin", "adm", "r-admin", "task", "task-u2"); err != nil {
			t.Fatal(err)
		}
		if err := insertRule("user", "u1", "r-cross", "task", "task-u2"); pgCode(err) != "WT005" {
			t.Errorf("规则引用他人任务应 WT005: %v", err)
		}
		for id, want := range map[string]string{"r-global": "", "r-task": "u1", "r-admin": "u2"} {
			if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_approval_rules WHERE id = ?`, id); got != want {
				t.Errorf("%s 所有者 %q，期望 %q", id, got, want)
			}
		}
		// 本租户范围规则（''）双方可见、可改；任务范围规则只有所有者可见。
		if n := countWhere(t, db, "user", "t-alpha", "u2", "webapi_approval_rules", "true"); n != 2 {
			t.Errorf("u2 应见本租户范围规则 + 自己任务的规则: %d", n)
		}
		if n, err := execOwner(ctx, db, "user", "t-alpha", "u2", "", `UPDATE webapi_approval_rules SET note = 'u2 改' WHERE id = 'r-global'`); err != nil || n != 1 {
			t.Errorf("u2 改共享规则: %d %v", n, err)
		}
		// 改范围重算所有者：u1 把自己的任务规则改成本租户范围 → ''。
		if n, err := execOwner(ctx, db, "user", "t-alpha", "u1", "", `UPDATE webapi_approval_rules SET scope = 'global', scope_id = '' WHERE id = 'r-task'`); err != nil || n != 1 {
			t.Errorf("改范围: %d %v", n, err)
		}
		if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_approval_rules WHERE id = 'r-task'`); got != "" {
			t.Errorf("改为本租户范围后所有者应为 ''，得 %q", got)
		}
	})

	t.Run("共享通知与审计可见性", func(t *testing.T) {
		// 周报（无对象）显式 ''：双方可见；任务通知随任务所有者。
		if _, err := execAs(ctx, db, "system", "t-alpha", `INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, next_attempt_at, last_error, created_at, sent_at, owner_user_id)
VALUES ('n-digest', 'digest:w1', 'weekly_digest', '', '', '', '', 'queued', 0, 'x', '', 'x', NULL, '')`); err != nil {
			t.Fatal(err)
		}
		if _, err := execAs(ctx, db, "system", "t-alpha", `INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, next_attempt_at, last_error, created_at, sent_at)
VALUES ('n-task', 'k-task', 'approval_pending', 'task-u1', '', '', '', 'queued', 0, 'x', '', 'x', NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := execAs(ctx, db, "system", "t-alpha", `INSERT INTO webapi_notification_ops (notification_id, title, asset_id, session_id, payload_json) VALUES ('n-digest', '周报', '', '', '{}')`); err != nil {
			t.Fatal(err)
		}
		if n := countWhere(t, db, "user", "t-alpha", "u2", "webapi_notifications", "true"); n != 1 {
			t.Errorf("u2 应只见周报: %d", n)
		}
		if n := countWhere(t, db, "user", "t-alpha", "u1", "webapi_notifications", "true"); n != 2 {
			t.Errorf("u1 应见周报与自己任务的通知: %d", n)
		}
		if n := countWhere(t, db, "user", "t-alpha", "u2", "webapi_notification_ops", "true"); n != 1 {
			t.Errorf("周报运营载荷随父行共享: %d", n)
		}
		insertAudit := func(role, tenant, user, id, task, actorUser, owner string) error {
			cols, vals := "", ""
			args := []any{id, task, actorUser}
			if owner != "-" {
				cols, vals = ", owner_user_id", ", ?"
				args = append(args, owner)
			}
			_, err := execOwner(ctx, db, role, tenant, user, "", `INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json, actor_user_id`+cols+`)
VALUES (?, 'x', 'user', 'a', 'k', '', ?, '', '', '{}', ?`+vals+`)`, args...)
			return err
		}
		for _, row := range []struct{ id, task, actor, owner string }{
			{"au-u1-obj-by-u2", "task-u1", "u2", "-"}, // u2 在 u1 的任务上操作（如管理员以外不会发生；验证策略口径）
			{"au-u1-own", "task-u1", "u1", "-"},
			{"au-shared", "", "u1", ""},
			{"au-other", "", "u3", "-"},
		} {
			if err := insertAudit("system", "t-alpha", "", row.id, row.task, row.actor, row.owner); err != nil {
				t.Fatalf("%s: %v", row.id, err)
			}
		}
		if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_audit_events WHERE id = 'au-u1-obj-by-u2'`); got != "u1" {
			t.Errorf("审计所有者应取任务所有者 u1，得 %s", got)
		}
		visible := func(user string) []string {
			var ids []string
			if err := asUser(ctx, db, "user", "t-alpha", user, func(tx bun.Tx) error {
				return tx.NewRaw(`SELECT id FROM webapi_audit_events ORDER BY id`).Scan(ctx, &ids)
			}); err != nil {
				t.Fatal(err)
			}
			return ids
		}
		if got := visible("u1"); !slices.Equal(got, []string{"au-shared", "au-u1-obj-by-u2", "au-u1-own"}) {
			t.Errorf("u1 可见审计 %v", got)
		}
		if got := visible("u2"); !slices.Equal(got, []string{"au-shared", "au-u1-obj-by-u2"}) {
			t.Errorf("u2 可见审计 %v（自己的操作 + 共享设置事件）", got)
		}
		// 普通用户不能写他人名下、且不是自己操作的审计。
		if err := insertAudit("user", "t-alpha", "u2", "au-forge", "", "u1", "u1"); pgCode(err) != "42501" {
			t.Errorf("伪造他人审计应 42501: %v", err)
		}
	})
}

// 回填（§15.7）：首个管理员出现前不做；之后一次性把 NULL 归给最早的管理员，共享语义行写 ”；再次调用不重复。
func TestBackfillOwners(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "owner-backfill")
	seedLegacyOwnerless(t, db)
	run := func() pgschema.OwnerBackfill {
		var result pgschema.OwnerBackfill
		if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
			var err error
			result, err = pgschema.BackfillOwners(ctx, tx, "命令行", time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := run(); got.Done {
		t.Fatalf("没有管理员时不应回填: %+v", got)
	}
	sys(t, db, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-admin', NULL, 'admin', '管理员', 'admin', 'x', '2026-11-01T00:00:00.000Z', 'x'),
('u-admin2', NULL, 'admin2', '管理员二', 'admin', 'x', '2026-11-02T00:00:00.000Z', 'x')`)
	got := run()
	if !got.Done || got.OwnerID != "u-admin" || got.Rows["webapi_tasks"] != 1 || got.Rows["chat_aop_events"] != 1 {
		t.Fatalf("回填结果 %+v", got)
	}
	checkLegacyBackfilled(t, db, "u-admin")
	if again := run(); again.Done {
		t.Fatalf("回填只做一次: %+v", again)
	}
}

// seedLegacyOwnerless 写一组“升级前”的无主数据（system(default) 写入，owner 为 NULL）。
func seedLegacyOwnerless(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := context.Background()
	for _, query := range []string{
		`INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '', '', '[]', 'sess-old', 'x')`,
		`INSERT INTO webapi_assets (id, name, owner, environment, known_info, objective, origins_json, forbidden, scope, approval, archived, created_at, updated_at) VALUES ('asset-old', '合成资产', '', 'test', '', '', '["https://app.example.test"]', '', '{}', '{}', false, 'x', 'x')`,
		`INSERT INTO webapi_task_policies (task_id, scope, approval, updated_at) VALUES ('task-old', '{}', '{}', 'x')`,
		`INSERT INTO chat_sessions (id, node_id, status, archived, title, agent_name, session_json, created_at, updated_at) VALUES ('sess-old', 'n', 'idle', false, '', '', '{}', 'x', 'x')`,
		`INSERT INTO chat_aop_events (id, session_id, event_id, cursor, turn_id, emitter, sequence, event_proto, created_at) VALUES ('e-old', 'sess-old', 'ev', 1, 't', 'x', 1, '\x00'::bytea, 'x')`,
		`INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r-g', '合成', true, 'global', '', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`,
		`INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r-t', '合成', true, 'task', 'task-old', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`,
		`INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, next_attempt_at, last_error, created_at, sent_at) VALUES ('n-d', 'digest:old', 'weekly_digest', '', '', '', '', 'sent', 1, NULL, '', 'x', 'x')`,
		`INSERT INTO webapi_notification_ops (notification_id, title, asset_id, session_id, payload_json) VALUES ('n-d', '周报', '', '', '{}')`,
		`INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, next_attempt_at, last_error, created_at, sent_at) VALUES ('n-t', 'k-old', 'approval_pending', 'task-old', '', '', '', 'sent', 1, NULL, '', 'x', 'x')`,
		`INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json) VALUES ('au-proxy', 'x', 'user', 'proxy.create', 'proxy', 'p', '', '', '', '{}')`,
		`INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json) VALUES ('au-task', 'x', 'user', 'task.create', 'task', 'task-old', 'task-old', '', '', '{}')`,
		`INSERT INTO webapi_vuln_sla (id, critical_days, high_days, medium_days, low_days, updated_at) VALUES (1, 1, 2, 3, 4, 'x')`,
	} {
		if _, err := execAs(ctx, db, "system", "default", query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	if got := ownerOf(t, db, `SELECT owner_user_id FROM webapi_approval_rules WHERE id = 'r-g'`); got != "" {
		t.Fatalf("本租户范围规则新写入即 ''，得 %s", got)
	}
}

func checkLegacyBackfilled(t *testing.T, db *bun.DB, admin string) {
	t.Helper()
	for _, tc := range []struct{ query, want string }{
		{`SELECT owner_user_id FROM webapi_tasks WHERE id = 'task-old'`, admin},
		{`SELECT owner_user_id FROM webapi_assets WHERE id = 'asset-old'`, admin},
		{`SELECT owner_user_id FROM webapi_task_policies WHERE task_id = 'task-old'`, admin},
		{`SELECT owner_user_id FROM chat_sessions WHERE id = 'sess-old'`, admin},
		{`SELECT owner_user_id FROM chat_aop_events WHERE id = 'e-old'`, admin},
		{`SELECT owner_user_id FROM webapi_approval_rules WHERE id = 'r-g'`, ""},
		{`SELECT owner_user_id FROM webapi_approval_rules WHERE id = 'r-t'`, admin},
		{`SELECT owner_user_id FROM webapi_notifications WHERE id = 'n-d'`, ""},
		{`SELECT owner_user_id FROM webapi_notification_ops WHERE notification_id = 'n-d'`, ""},
		{`SELECT owner_user_id FROM webapi_notifications WHERE id = 'n-t'`, admin},
		{`SELECT owner_user_id FROM webapi_audit_events WHERE id = 'au-proxy'`, ""},
		{`SELECT owner_user_id FROM webapi_audit_events WHERE id = 'au-task'`, admin},
	} {
		if got := ownerOf(t, db, tc.query); got != tc.want {
			t.Errorf("%s → %q，期望 %q", tc.query, got, tc.want)
		}
	}
	var marker int
	if err := asIdentity(context.Background(), db, "system", "", func(tx bun.Tx) error {
		return tx.NewRaw(`SELECT count(*) FROM webapi_audit_events WHERE action = 'owner.backfill' AND tenant_id IS NULL AND target_id = ? AND actor_name = '命令行'`, admin).Scan(context.Background(), &marker)
	}); err != nil || marker != 1 {
		t.Errorf("回填审计 %d %v", marker, err)
	}
	// 回填后普通用户（同租户 default）看不到这些数据，管理员能看到。
	if n := countWhere(t, db, "user", "default", "u-someone", "webapi_tasks", "true"); n != 0 {
		t.Errorf("普通用户不应看到回填给管理员的任务: %d", n)
	}
	if n := countWhere(t, db, "admin", "default", admin, "webapi_tasks", "true"); n != 1 {
		t.Errorf("管理员应看到回填的任务: %d", n)
	}
}
