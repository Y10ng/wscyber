package pgschema_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 两租户合成数据（TENANCY §10 P5a 验证）：t-alpha / t-beta，目标域名 example.test。
var rlsTenants = []string{"t-alpha", "t-beta"}

// 身份表单独测（策略不同）；其余每张 public 表都按 tenant_rw 表驱动。
var identityTables = []string{"tenants", "users", "user_sessions", "webapi_counters"}

var migrationTables = []string{"wscyber_migrations", "wscyber_migration_locks"}

// 父行：表 → 行 id 前缀（同名外键列取同一前缀），先于其它表插入。
var rlsParents = []struct{ table, column, prefix string }{
	{"webapi_tasks", "task_id", "task"},
	{"webapi_assets", "asset_id", "asset"},
	{"chat_sessions", "session_id", "sess"},
	{"webapi_findings", "finding_id", "find"},
	{"webapi_approvals", "approval_id", "appr"},
	{"webapi_notifications", "notification_id", "notif"},
	{"webapi_verifications", "verification_id", "ver"},
	{"webapi_reports", "report_id", "rep"},
	{"webapi_retests", "retest_id", "ret"},
	{"webapi_schedule_runs", "run_id", "run"},
}

// CHECK 约束要求的取值（其余 NOT NULL 列按类型填中性合成值）。
var rlsOverrides = map[string]map[string]any{
	"webapi_approvals":           {"status": "pending", "decided_by": ""},
	"webapi_proxies":             {"type": "http", "port": 8080, "host": "proxy.example.test"},
	"webapi_asset_egress":        {"mode": "direct", "proxy_id": ""},
	"webapi_task_egress":         {"mode": "direct", "proxy_id": ""},
	"webapi_egress_settings":     {"default_proxy_id": ""},
	"webapi_record_egress_proxy": {"record_kind": "request"},
	"webapi_record_tls_warning":  {"category": "tls_other"},
	"webapi_auto_verify_runs":    {"status": "started"},
	"webapi_approval_rules":      {"scope": "global", "scope_id": "", "tool": "http", "action": "allow", "source": "manual"},
	"webapi_gate_decisions":      {"outcome": "allow", "decided_by": "builtin"},
	"webapi_judge_settings":      {"source": "research_model", "provider": "jev", "timeout_seconds": 20, "strictness": "standard", "on_error": "review"},
}

type rlsColumn struct {
	name, dataType string
}

// rlsTableColumns 列出 public 下每张表需要显式给值的列：NOT NULL、无默认值、非 identity、非 tenant_id。
func rlsTableColumns(t *testing.T, db *bun.DB) map[string][]rlsColumn {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `
SELECT c.table_name, c.column_name, c.data_type
FROM information_schema.columns c
JOIN information_schema.tables tb ON tb.table_schema = c.table_schema AND tb.table_name = c.table_name
WHERE c.table_schema = 'public' AND tb.table_type = 'BASE TABLE'
  AND c.is_nullable = 'NO' AND c.column_default IS NULL AND c.is_identity = 'NO' AND c.column_name <> 'tenant_id'
ORDER BY c.table_name, c.ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]rlsColumn{}
	for rows.Next() {
		var table string
		var col rlsColumn
		if err := rows.Scan(&table, &col.name, &col.dataType); err != nil {
			t.Fatal(err)
		}
		out[table] = append(out[table], col)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// rlsBusinessTables 从 pg_class 取全部 public 表（迁移表与身份表除外）：新加的表自动纳入。
func rlsBusinessTables(t *testing.T, db *bun.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') ORDER BY relname`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(migrationTables, name) && !slices.Contains(identityTables, name) && !slices.Contains(pgschema.UserTables, name) {
			tables = append(tables, name)
		}
	}
	return tables
}

// rlsRow 生成 table 在 tenant 下的一行（列名、占位与参数）；tenantOverride 非空时显式写 tenant_id。
// fresh 时本行自己的键与普通文本列换新值（引用父行的列不变），避免越权写入因主键冲突而“碰巧”失败。
func rlsRow(table, tenant string, columns []rlsColumn, tenantOverride string, fresh bool) (string, []any) {
	var names, marks []string
	var args []any
	for _, col := range columns {
		value := rlsValue(table, tenant, col)
		if text, ok := value.(string); ok && fresh && (strings.HasSuffix(text, ".example.test") || col.name == "id") {
			value = "fresh." + text
		}
		names = append(names, col.name)
		marks = append(marks, "?")
		args = append(args, value)
	}
	if tenantOverride != "" {
		names = append(names, "tenant_id")
		marks = append(marks, "?")
		args = append(args, tenantOverride)
	}
	return fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(names, ", "), strings.Join(marks, ", ")), args
}

func rlsValue(table, tenant string, col rlsColumn) any {
	if v, ok := rlsOverrides[table][col.name]; ok {
		return v
	}
	for _, parent := range rlsParents {
		if parent.table == table && col.name == "id" || parent.column == col.name {
			return parent.prefix + "-" + tenant
		}
	}
	switch col.dataType {
	case "bigint", "integer":
		return 1
	case "boolean":
		return false
	case "bytea":
		return []byte{0}
	}
	return fmt.Sprintf("%s.%s.%s.example.test", tenant, table, col.name)
}

// rlsSeed 以 system(t) 给每个租户的每张业务表插一行（父表先行）。
func rlsSeed(t *testing.T, db *bun.DB, tables []string, columns map[string][]rlsColumn) {
	t.Helper()
	ctx := context.Background()
	order := make([]string, 0, len(tables))
	for _, parent := range rlsParents {
		order = append(order, parent.table)
	}
	for _, table := range tables {
		if !slices.Contains(order, table) {
			order = append(order, table)
		}
	}
	for _, tenant := range rlsTenants {
		for _, table := range order {
			query, args := rlsRow(table, tenant, columns[table], "", false)
			if err := asIdentity(ctx, db, "system", tenant, func(tx bun.Tx) error {
				_, err := tx.ExecContext(ctx, query, args...)
				return err
			}); err != nil {
				t.Fatalf("%s 以 system(%s) 插入: %v\n%s", table, tenant, err, query)
			}
		}
	}
}

type rlsCounts struct{ total, alpha, beta int }

func countAs(t *testing.T, db *bun.DB, role, tenant, user, table string) rlsCounts {
	t.Helper()
	ctx := context.Background()
	var c rlsCounts
	if err := asUser(ctx, db, role, tenant, user, func(tx bun.Tx) error {
		return tx.NewRaw(fmt.Sprintf(`SELECT count(*), count(*) FILTER (WHERE tenant_id = 't-alpha'), count(*) FILTER (WHERE tenant_id = 't-beta') FROM %s`, table)).
			Scan(ctx, &c.total, &c.alpha, &c.beta)
	}); err != nil {
		t.Fatalf("%s 以 %s(%s) 计数: %v", table, role, tenant, err)
	}
	return c
}

func execAs(ctx context.Context, db *bun.DB, role, tenant, query string, args ...any) (int64, error) {
	var affected int64
	err := asIdentity(ctx, db, role, tenant, func(tx bun.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		affected, err = res.RowsAffected()
		return err
	})
	return affected, err
}

// 表驱动覆盖 0001–0009 的全部业务表：两租户互不可见/不可写；未设身份读为空、写失败；
// system("")/admin("") 全见；system(t)/admin(t)/user(t) 只见 t。
func TestRLSTenantIsolationEveryTable(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "rls-isolation")
	for _, tenant := range rlsTenants {
		addTenant(t, db, tenant)
	}
	tables := rlsBusinessTables(t, db)
	if len(tables) != 66 {
		t.Fatalf("业务表 %d 张，期望 66（0001 原生 4 + webapi 44，0002–0009 共 18）: %v", len(tables), tables)
	}
	columns := rlsTableColumns(t, db)
	rlsSeed(t, db, tables, columns)

	for _, table := range tables {
		t.Run(table, func(t *testing.T) {
			if got := countAs(t, db, "system", "", "", table); got != (rlsCounts{2, 1, 1}) {
				t.Errorf("system(\"\") 应全见: %+v", got)
			}
			if got := countAs(t, db, "admin", "", "", table); got != (rlsCounts{2, 1, 1}) {
				t.Errorf("admin(\"\") 应全见: %+v", got)
			}
			for _, role := range []string{"system", "admin", "user"} {
				wantAlpha, wantBeta := rlsCounts{1, 1, 0}, rlsCounts{1, 0, 1}
				// 种子审批规则是本租户范围（scope=global → owner ''），对普通用户同样可见。
				if role == "user" && !slices.Contains(pgschema.SharedTables, table) && table != "webapi_approval_rules" {
					// 0012 起归属用户的表：种子行由 system(t) 写、无所有者（NULL），普通用户不可见（§15.2；所有者隔离见 owner_test.go）。
					wantAlpha, wantBeta = rlsCounts{}, rlsCounts{}
				}
				if got := countAs(t, db, role, "t-alpha", "", table); got != wantAlpha {
					t.Errorf("%s(t-alpha) 应只见 t-alpha: %+v", role, got)
				}
				if got := countAs(t, db, role, "t-beta", "", table); got != wantBeta {
					t.Errorf("%s(t-beta) 应只见 t-beta: %+v", role, got)
				}
			}
			if got := countAs(t, db, "", "", "", table); got != (rlsCounts{}) {
				t.Errorf("未设身份应读为空: %+v", got)
			}
			if got := countAs(t, db, "user", "t-gamma", "", table); got != (rlsCounts{}) {
				t.Errorf("无数据的租户应读为空: %+v", got)
			}

			// 不可写他租户：UPDATE/DELETE 他租户行影响 0 行（行不可见）。
			if n, err := execAs(ctx, db, "system", "t-alpha", fmt.Sprintf(`UPDATE %s SET tenant_id = tenant_id WHERE tenant_id = 't-beta'`, table)); err != nil || n != 0 {
				t.Errorf("t-alpha 改 t-beta 行: %d %v", n, err)
			}
			if n, err := execAs(ctx, db, "user", "t-alpha", fmt.Sprintf(`DELETE FROM %s WHERE tenant_id = 't-beta'`, table)); err != nil || n != 0 {
				t.Errorf("t-alpha 删 t-beta 行: %d %v", n, err)
			}
			// 不可插他租户：以 t-alpha 身份写一行显式 tenant_id=t-beta（引用 t-beta 的父行）→ 根表 WITH CHECK 拒绝（42501），
			// 子表看不到他租户父行（WT003）或租户不一致（WT002）。
			query, args := rlsRow(table, "t-beta", columns[table], "t-beta", true)
			if _, err := execAs(ctx, db, "system", "t-alpha", query, args...); !slices.Contains([]string{"42501", "WT002", "WT003"}, pgCode(err)) {
				t.Errorf("t-alpha 身份插入 t-beta 行应被租户机制拒绝: %v", err)
			}
			// 未设身份写入失败（根表 WT001、子表看不到父行 WT003、可空表 WITH CHECK 拒绝 42501）。
			query, args = rlsRow(table, "t-alpha", columns[table], "", true)
			if _, err := execAs(ctx, db, "", "", query, args...); !slices.Contains([]string{"42501", "WT001", "WT003"}, pgCode(err)) {
				t.Errorf("未设身份插入应被拒绝: %v", err)
			}
			if n, err := execAs(ctx, db, "", "", fmt.Sprintf(`DELETE FROM %s`, table)); err != nil || n != 0 {
				t.Errorf("未设身份删除应影响 0 行: %d %v", n, err)
			}
			if got := countAs(t, db, "system", "", "", table); got != (rlsCounts{2, 1, 1}) {
				t.Errorf("越权尝试后数据应不变: %+v", got)
			}
		})
	}
}

// 身份表：tenants/users/user_sessions 用专用策略，webapi_counters 用 tenant_rw（§2.1）。
func TestRLSIdentityTables(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "rls-identity")
	for _, tenant := range rlsTenants {
		addTenant(t, db, tenant)
	}
	countTenants := func(role, tenant, user string) []string {
		var ids []string
		if err := asUser(ctx, db, role, tenant, user, func(tx bun.Tx) error {
			return tx.NewRaw(`SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM tenants`).Scan(ctx, pgdialect.Array(&ids))
		}); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	all := []string{"default", "t-alpha", "t-beta"}
	for _, tc := range []struct {
		role, tenant string
		want         []string
	}{
		{"system", "", all}, {"admin", "", all},
		{"system", "t-alpha", []string{"t-alpha"}}, {"admin", "t-beta", []string{"t-beta"}}, {"user", "t-alpha", []string{"t-alpha"}},
		{"", "", []string{}}, {"user", "", []string{}},
	} {
		if got := countTenants(tc.role, tc.tenant, ""); !slices.Equal(got, tc.want) {
			t.Errorf("tenants 以 %s(%s) 可见 %v，期望 %v", tc.role, tc.tenant, got, tc.want)
		}
	}
	// 新建租户只允许 admin("")/system("")（管理接口以 admin("") 执行）。
	for _, tc := range []struct{ role, tenant string }{{"system", "t-alpha"}, {"admin", "t-alpha"}, {"user", "t-alpha"}, {"", ""}} {
		if _, err := execAs(ctx, db, tc.role, tc.tenant, `INSERT INTO tenants (id, name, created_at) VALUES ('t-x', '合成租户 X', 'x')`); pgCode(err) != "42501" {
			t.Errorf("%s(%s) 建租户应被 RLS 拒绝: %v", tc.role, tc.tenant, err)
		}
	}
	if _, err := execAs(ctx, db, "admin", "", `INSERT INTO tenants (id, name, created_at) VALUES ('t-x', '合成租户 X', 'x')`); err != nil {
		t.Fatalf("admin(\"\") 建租户: %v", err)
	}
	if n, err := execAs(ctx, db, "user", "t-alpha", `UPDATE tenants SET name = '改名' WHERE id = 't-beta'`); err != nil || n != 0 {
		t.Errorf("user(t-alpha) 改他租户: %d %v", n, err)
	}

	// users：admin("")/system("") 全见；其它身份只见 app.user_id 本人。
	if _, err := execAs(ctx, db, "admin", "", `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
('u-admin', NULL, 'admin', '管理员', 'admin', 'x', 'x', 'x'),
('u-alpha', 't-alpha', 'alice', 'Alice', 'user', 'x', 'x', 'x'),
('u-beta', 't-beta', 'bob', 'Bob', 'user', 'x', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	countUsers := func(role, tenant, user string) []string {
		var ids []string
		if err := asUser(ctx, db, role, tenant, user, func(tx bun.Tx) error {
			return tx.NewRaw(`SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM users`).Scan(ctx, pgdialect.Array(&ids))
		}); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	for _, tc := range []struct {
		role, tenant, user string
		want               []string
	}{
		{"admin", "", "", []string{"u-admin", "u-alpha", "u-beta"}},
		{"system", "", "", []string{"u-admin", "u-alpha", "u-beta"}},
		{"user", "t-alpha", "u-alpha", []string{"u-alpha"}},
		{"admin", "t-beta", "u-admin", []string{"u-admin"}},
		{"system", "t-alpha", "", []string{}},
		{"", "", "", []string{}},
	} {
		if got := countUsers(tc.role, tc.tenant, tc.user); !slices.Equal(got, tc.want) {
			t.Errorf("users 以 %s(%s,%s) 可见 %v，期望 %v", tc.role, tc.tenant, tc.user, got, tc.want)
		}
	}
	if _, err := execAs(ctx, db, "admin", "t-alpha", `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES ('u-x', 't-alpha', 'x', 'X', 'user', 'x', 'x', 'x')`); pgCode(err) != "42501" {
		t.Errorf("admin(t-alpha) 建用户应被拒绝（只在 admin(\"\") 下）: %v", err)
	}

	// user_sessions：只有 system（不论是否设租户）。
	if _, err := execAs(ctx, db, "system", "", `INSERT INTO user_sessions (token_hash, user_id, created_at, expires_at, last_seen_at) VALUES ('\x01'::bytea, 'u-alpha', 'x', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role, tenant string
		want         int
	}{{"system", "", 1}, {"system", "t-alpha", 1}, {"admin", "", 0}, {"user", "t-alpha", 0}, {"", "", 0}} {
		var n int
		if err := asIdentity(ctx, db, tc.role, tc.tenant, func(tx bun.Tx) error {
			return tx.NewRaw(`SELECT count(*) FROM user_sessions`).Scan(ctx, &n)
		}); err != nil || n != tc.want {
			t.Errorf("user_sessions 以 %s(%s) 可见 %d（期望 %d）: %v", tc.role, tc.tenant, n, tc.want, err)
		}
	}
	if _, err := execAs(ctx, db, "admin", "", `INSERT INTO user_sessions (token_hash, user_id, created_at, expires_at, last_seen_at) VALUES ('\x02'::bytea, 'u-alpha', 'x', 'x', 'x')`); pgCode(err) != "42501" {
		t.Errorf("admin 写会话应被拒绝: %v", err)
	}

	// webapi_counters：tenant_rw。
	for _, tenant := range rlsTenants {
		if _, err := execAs(ctx, db, "system", tenant, `INSERT INTO webapi_counters (tenant_id, name, value) VALUES (?, 'finding_number', 5)`, tenant); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		role, tenant string
		want         rlsCounts
	}{{"system", "", rlsCounts{2, 1, 1}}, {"system", "t-alpha", rlsCounts{1, 1, 0}}, {"user", "t-beta", rlsCounts{1, 0, 1}}, {"", "", rlsCounts{}}} {
		if got := countAs(t, db, tc.role, tc.tenant, "", "webapi_counters"); got != tc.want {
			t.Errorf("webapi_counters 以 %s(%s): %+v", tc.role, tc.tenant, got)
		}
	}
}

// 单行设置表：两租户各一行，按应用的 ON CONFLICT (tenant_id, …) 写法重复写只改本租户那一行。
func TestRLSSingleRowSettingsPerTenant(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "rls-single-row")
	for _, tenant := range rlsTenants {
		addTenant(t, db, tenant)
	}
	upserts := []struct{ table, query string }{
		{"webapi_notify_settings", `INSERT INTO webapi_notify_settings (id, webhook_cipher, enabled, require_confirm, base_url, updated_at) VALUES ('wecom', '', true, false, ?, 'x')
ON CONFLICT (tenant_id, id) DO UPDATE SET base_url = EXCLUDED.base_url`},
		{"webapi_notify_ops_settings", `INSERT INTO webapi_notify_ops_settings (id, notify_approval, notify_schedule_failed, notify_weekly_digest, weekly_digest_since, updated_at) VALUES ('wecom', true, true, true, ?, 'x')
ON CONFLICT (tenant_id, id) DO UPDATE SET weekly_digest_since = EXCLUDED.weekly_digest_since`},
		{"webapi_vuln_sla", `INSERT INTO webapi_vuln_sla (id, critical_days, high_days, medium_days, low_days, updated_at) VALUES (1, 1, 2, 3, 4, ?)
ON CONFLICT (tenant_id, id) DO UPDATE SET updated_at = EXCLUDED.updated_at`},
		{"webapi_egress_settings", `INSERT INTO webapi_egress_settings (id, default_proxy_id, updated_at) VALUES ('default', '', ?)
ON CONFLICT (tenant_id, id) DO UPDATE SET updated_at = EXCLUDED.updated_at`},
		{"webapi_judge_settings", `INSERT INTO webapi_judge_settings (id, enabled, source, provider, base_url, model, api_key_cipher, timeout_seconds, strictness, on_error, updated_at)
VALUES ('default', false, 'research_model', 'jev', '', '', '', 20, 'standard', 'review', ?)
ON CONFLICT (tenant_id, id) DO UPDATE SET updated_at = EXCLUDED.updated_at`},
		{"webapi_approval_builtin_state", `INSERT INTO webapi_approval_builtin_state (rule_id, enabled, updated_at) VALUES ('builtin.rm', false, ?)
ON CONFLICT (tenant_id, rule_id) DO UPDATE SET updated_at = EXCLUDED.updated_at`},
	}
	for _, u := range upserts {
		t.Run(u.table, func(t *testing.T) {
			for round := range 2 {
				for _, tenant := range rlsTenants {
					if _, err := execAs(ctx, db, "system", tenant, u.query, fmt.Sprintf("%s-%d", tenant, round)); err != nil {
						t.Fatalf("%s 第 %d 轮写入: %v", tenant, round, err)
					}
				}
			}
			if got := countAs(t, db, "system", "", "", u.table); got != (rlsCounts{2, 1, 1}) {
				t.Fatalf("应两租户各一行: %+v", got)
			}
			// 每租户读到自己那一行（应用读法不带 tenant_id 条件，靠 RLS 收窄）。
			for _, tenant := range rlsTenants {
				if got := countAs(t, db, "admin", tenant, "", u.table); got.total != 1 {
					t.Fatalf("admin(%s) 读到 %d 行", tenant, got.total)
				}
			}
		})
	}
}

// 触发器：引用同租户（WT005）、审计归属、定级归属、可空用量、通知继承、账本平台级。
func TestRLSTenantTriggers(t *testing.T) {
	ctx := context.Background()
	db := testdb.New(t).Open(t, "rls-triggers")
	for _, tenant := range rlsTenants {
		addTenant(t, db, tenant)
		if err := asIdentity(ctx, db, "system", tenant, func(tx bun.Tx) error {
			if err := insertTask(ctx, tx, "task-"+tenant); err != nil {
				return err
			}
			if err := insertAsset(ctx, tx, "asset-"+tenant); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_proxies (id, name, type, host, port, username, secret_cipher, note, created_at, updated_at) VALUES (?, '合成代理', 'http', 'proxy.example.test', 8080, '', '', '', 'x', 'x')`, "px-"+tenant); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_findings (id, task_id, number, status, current_revision, current_revision_id, created_at, updated_at) VALUES (?, ?, 1, 'candidate', 1, 'r', 'x', 'x')`, "wf_"+tenant, "task-"+tenant)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("引用同租户", func(t *testing.T) {
		cases := []struct {
			name  string
			query func(ref string) string
		}{
			{"task_egress.proxy_id", func(ref string) string {
				return `INSERT INTO webapi_task_egress (task_id, mode, proxy_id, updated_at) VALUES ('task-t-alpha', 'proxy', '` + ref + `', 'x')`
			}},
			{"asset_egress.proxy_id", func(ref string) string {
				return `INSERT INTO webapi_asset_egress (asset_id, mode, proxy_id, updated_at) VALUES ('asset-t-alpha', 'proxy', '` + ref + `', 'x')`
			}},
			{"egress_settings.default_proxy_id", func(ref string) string {
				return `INSERT INTO webapi_egress_settings (id, default_proxy_id, updated_at) VALUES ('default', '` + ref + `', 'x')`
			}},
			{"asset_tasks.asset_id", func(ref string) string {
				return `INSERT INTO webapi_asset_tasks (task_id, asset_id, created_at) VALUES ('task-t-alpha', '` + ref + `', 'x')`
			}},
			{"asset_vuln_members.finding_id", func(ref string) string {
				return `INSERT INTO webapi_asset_vuln_members (finding_id, vuln_id, asset_id, task_id, link, created_at, updated_at) VALUES ('` + ref + `', 'v1', 'asset-t-alpha', 'task-t-alpha', '', 'x', 'x')`
			}},
			{"asset_vuln_members.task_id", func(ref string) string {
				return `INSERT INTO webapi_asset_vuln_members (finding_id, vuln_id, asset_id, task_id, link, created_at, updated_at) VALUES ('wf_t-alpha', 'v1', 'asset-t-alpha', '` + ref + `', '', 'x', 'x')`
			}},
			{"approval_rules.scope=task", func(ref string) string {
				return `INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r1', '合成', true, 'task', '` + ref + `', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`
			}},
			{"approval_rules.scope=asset", func(ref string) string {
				return `INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r1', '合成', true, 'asset', '` + ref + `', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`
			}},
		}
		refs := map[string][2]string{ // 同租户 / 他租户
			"proxy_id": {"px-t-alpha", "px-t-beta"}, "default_proxy_id": {"px-t-alpha", "px-t-beta"},
			"asset_id": {"asset-t-alpha", "asset-t-beta"}, "finding_id": {"wf_t-alpha", "wf_t-beta"}, "task_id": {"task-t-alpha", "task-t-beta"},
			"scope=task": {"task-t-alpha", "task-t-beta"}, "scope=asset": {"asset-t-alpha", "asset-t-beta"},
		}
		for _, tc := range cases {
			key := tc.name[strings.Index(tc.name, ".")+1:]
			pair := refs[key]
			// 他租户引用：t-alpha 身份下（他租户行不可见）与 system("") 下（可见但租户不同）都 WT005。
			if _, err := execAs(ctx, db, "system", "t-alpha", tc.query(pair[1])); pgCode(err) != "WT005" {
				t.Errorf("%s 以 system(t-alpha) 引用他租户应 WT005: %v", tc.name, err)
			}
			if !strings.Contains(tc.name, "egress_settings") && !strings.Contains(tc.name, "approval_rules") {
				if _, err := execAs(ctx, db, "system", "", tc.query(pair[1])); pgCode(err) != "WT005" {
					t.Errorf("%s 以 system(\"\") 引用他租户应 WT005: %v", tc.name, err)
				}
			}
			if _, err := execAs(ctx, db, "system", "t-alpha", tc.query("missing-ref")); pgCode(err) != "WT005" {
				t.Errorf("%s 引用不存在的行应 WT005: %v", tc.name, err)
			}
			// 同租户引用可写（写后清掉，下一例复用主键）。
			if _, err := execAs(ctx, db, "system", "t-alpha", tc.query(pair[0])); err != nil {
				t.Errorf("%s 同租户引用应允许: %v", tc.name, err)
			}
			for _, table := range []string{"webapi_task_egress", "webapi_asset_egress", "webapi_egress_settings", "webapi_asset_tasks", "webapi_asset_vuln_members", "webapi_approval_rules"} {
				sys(t, db, `DELETE FROM `+table)
			}
		}
		// UPDATE：改成他租户引用 WT005；引用列不变时改其它列不复核（引用行事后删除不妨碍）。
		if _, err := execAs(ctx, db, "system", "t-alpha", `INSERT INTO webapi_task_egress (task_id, mode, proxy_id, updated_at) VALUES ('task-t-alpha', 'proxy', 'px-t-alpha', 'x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := execAs(ctx, db, "system", "", `UPDATE webapi_task_egress SET proxy_id = 'px-t-beta' WHERE task_id = 'task-t-alpha'`); pgCode(err) != "WT005" {
			t.Errorf("改成他租户引用应 WT005: %v", err)
		}
		if _, err := execAs(ctx, db, "system", "t-alpha", `INSERT INTO webapi_proxies (id, name, type, host, port, username, secret_cipher, note, created_at, updated_at) VALUES ('px-tmp', '临时', 'http', 'proxy.example.test', 8080, '', '', '', 'x', 'x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := execAs(ctx, db, "system", "t-alpha", `UPDATE webapi_task_egress SET proxy_id = 'px-tmp' WHERE task_id = 'task-t-alpha'`); err != nil {
			t.Fatal(err)
		}
		sys(t, db, `DELETE FROM webapi_proxies WHERE id = 'px-tmp'`)
		if _, err := execAs(ctx, db, "system", "t-alpha", `UPDATE webapi_task_egress SET updated_at = 'y' WHERE task_id = 'task-t-alpha'`); err != nil {
			t.Errorf("引用列不变时改其它列应允许: %v", err)
		}
		// 全局规则无引用。
		if _, err := execAs(ctx, db, "system", "t-beta", `INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r-g', '合成', true, 'global', '', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`); err != nil {
			t.Errorf("全局规则: %v", err)
		}
	})

	t.Run("审计归属", func(t *testing.T) {
		insertAudit := func(role, tenant, id, taskID, assetID string) error {
			_, err := execAs(ctx, db, role, tenant, `INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json) VALUES (?, 'x', 'system', 'a', 'k', '', ?, ?, '', '{}')`, id, taskID, assetID)
			return err
		}
		for _, tc := range []struct {
			role, tenant, id, task, asset, want string
		}{
			{"system", "", "au-task", "task-t-beta", "asset-t-alpha", "t-beta"}, // 先任务
			{"system", "", "au-asset", "", "asset-t-alpha", "t-alpha"},          // 再资产
			{"system", "", "au-missing", "task-missing", "", ""},                // 都没有 → NULL（平台级）
			{"system", "", "au-global", "", "", ""},                             // 全局配置事件 → NULL
			{"system", "t-beta", "au-guc", "", "", "t-beta"},                    // GUC
			{"admin", "t-alpha", "au-guc-task", "task-t-alpha", "", "t-alpha"},
		} {
			if err := insertAudit(tc.role, tc.tenant, tc.id, tc.task, tc.asset); err != nil {
				t.Fatalf("%s: %v", tc.id, err)
			}
			if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_audit_events WHERE id = ?`, tc.id); got != tc.want {
				t.Errorf("%s 租户 %q，期望 %q", tc.id, got, tc.want)
			}
		}
		// 平台级审计只有未设租户的 admin/system 可见。
		if got := countAs(t, db, "system", "t-alpha", "", "webapi_audit_events"); got.total != 2 {
			t.Errorf("system(t-alpha) 应只见本租户 2 条审计: %+v", got)
		}
		if got := countAs(t, db, "admin", "", "", "webapi_audit_events"); got.total != 6 {
			t.Errorf("admin(\"\") 应见全部 6 条审计: %+v", got)
		}
		// 设了租户写他租户任务的审计：任务不可见 → 落 GUC 租户（不会写进他租户）。
		if err := insertAudit("system", "t-alpha", "au-cross", "task-t-beta", ""); err != nil {
			t.Fatal(err)
		}
		if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_audit_events WHERE id = 'au-cross'`); got != "t-alpha" {
			t.Errorf("au-cross 租户 %q", got)
		}
	})

	t.Run("定级归属", func(t *testing.T) {
		insertTriage := func(role, tenant, key, asset string) error {
			_, err := execAs(ctx, db, role, tenant, `INSERT INTO webapi_vuln_triage (vuln_key, asset_id, severity, disposition, owner, due_date, note, created_at, updated_at) VALUES (?, ?, 'high', 'open', '', '', '', 'x', 'x')`, key, asset)
			return err
		}
		for _, tc := range []struct{ role, tenant, key, asset, want string }{
			{"system", "", "vuln:a", "asset-t-alpha", "t-alpha"},
			{"system", "", "finding:wf_t-beta", "", "t-beta"},
			{"admin", "t-alpha", "finding:wf_t-alpha", "", "t-alpha"},
			{"system", "t-beta", "other:x", "", "t-beta"},
		} {
			if err := insertTriage(tc.role, tc.tenant, tc.key, tc.asset); err != nil {
				t.Fatalf("%s: %v", tc.key, err)
			}
			if got := tenantOf(t, db, `SELECT tenant_id FROM webapi_vuln_triage WHERE vuln_key = ?`, tc.key); got != tc.want {
				t.Errorf("%s 租户 %q，期望 %q", tc.key, got, tc.want)
			}
		}
		for _, tc := range []struct{ role, tenant, key, asset, code string }{
			{"system", "t-alpha", "finding:wf_t-beta2", "", "WT003"},
			{"system", "t-alpha", "vuln:b", "asset-t-beta", "WT003"}, // 他租户资产不可见
			{"system", "", "finding:wf_missing", "", "WT003"},
			{"system", "", "other:y", "", "WT001"},
		} {
			if err := insertTriage(tc.role, tc.tenant, tc.key, tc.asset); pgCode(err) != tc.code {
				t.Errorf("%s 应 %s: %v", tc.key, tc.code, err)
			}
		}
		if _, err := execAs(ctx, db, "system", "", `INSERT INTO webapi_vuln_triage (vuln_key, asset_id, severity, disposition, owner, due_date, note, created_at, updated_at, tenant_id) VALUES ('finding:wf_t-alpha2', '', 'high', 'open', '', '', '', 'x', 'x', 't-beta')`); pgCode(err) != "WT003" {
			t.Errorf("不存在的候选应 WT003: %v", err)
		}
		if _, err := execAs(ctx, db, "system", "", `INSERT INTO webapi_vuln_triage (vuln_key, asset_id, severity, disposition, owner, due_date, note, created_at, updated_at, tenant_id) VALUES ('vuln:c', 'asset-t-alpha', 'high', 'open', '', '', '', 'x', 'x', 't-beta')`); pgCode(err) != "WT002" {
			t.Errorf("显式租户与资产不一致应 WT002: %v", err)
		}
	})

	t.Run("用量与账本可为平台级", func(t *testing.T) {
		for _, table := range []string{"webapi_eval_usage", "webapi_compact_usage"} {
			insert := func(role, tenant, id, task string) error {
				_, err := execAs(ctx, db, role, tenant, `INSERT INTO `+table+` (id, session_id, task_id, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, created_at) VALUES (?, '', ?, 'm', 1, 1, 2, 0, 0, 'x')`, id, task)
				return err
			}
			for _, tc := range []struct{ role, tenant, id, task, want string }{
				{"system", "", table + "-null", "", ""},
				{"system", "t-alpha", table + "-guc", "", "t-alpha"},
				{"system", "", table + "-task", "task-t-beta", "t-beta"},
			} {
				if err := insert(tc.role, tc.tenant, tc.id, tc.task); err != nil {
					t.Fatalf("%s: %v", tc.id, err)
				}
				if got := tenantOf(t, db, `SELECT tenant_id FROM `+table+` WHERE id = ?`, tc.id); got != tc.want {
					t.Errorf("%s 租户 %q，期望 %q", tc.id, got, tc.want)
				}
			}
			if err := insert("system", "t-alpha", table+"-x", "task-t-beta"); pgCode(err) != "WT003" {
				t.Errorf("%s 他租户任务应 WT003: %v", table, err)
			}
			if got := countAs(t, db, "system", "t-alpha", "", table); got.total != 1 {
				t.Errorf("%s 平台级行对 system(t-alpha) 不可见: %+v", table, got)
			}
		}
		if _, err := execAs(ctx, db, "system", "", `INSERT INTO aop_request_ledger (request_id, method, request_hash, response_json, created_at) VALUES ('req-null', 'm', '\x00'::bytea, '{}', 'x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := execAs(ctx, db, "system", "t-beta", `INSERT INTO aop_request_ledger (request_id, method, request_hash, response_json, created_at) VALUES ('req-beta', 'm', '\x00'::bytea, '{}', 'x')`); err != nil {
			t.Fatal(err)
		}
		if a, b := tenantOf(t, db, `SELECT tenant_id FROM aop_request_ledger WHERE request_id = 'req-null'`), tenantOf(t, db, `SELECT tenant_id FROM aop_request_ledger WHERE request_id = 'req-beta'`); a != "" || b != "t-beta" {
			t.Errorf("账本租户 %q %q", a, b)
		}
	})

	t.Run("通知随任务继承", func(t *testing.T) {
		insert := func(role, tenant, id, task string) error {
			_, err := execAs(ctx, db, role, tenant, `INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, next_attempt_at, last_error, created_at, sent_at)
VALUES (?, ?, 'approval_pending', ?, '', '', '', 'queued', 0, 'x', '', 'x', NULL)`, id, "dk-"+id, task)
			return err
		}
		if err := insert("system", "", "n-task", "task-t-beta"); err != nil {
			t.Fatal(err)
		}
		if err := insert("system", "t-alpha", "n-digest", ""); err != nil {
			t.Fatal(err)
		}
		if a, b := tenantOf(t, db, `SELECT tenant_id FROM webapi_notifications WHERE id = 'n-task'`), tenantOf(t, db, `SELECT tenant_id FROM webapi_notifications WHERE id = 'n-digest'`); a != "t-beta" || b != "t-alpha" {
			t.Errorf("通知租户 %q %q", a, b)
		}
		if err := insert("system", "", "n-none", ""); pgCode(err) != "WT001" {
			t.Errorf("无任务且未设租户应 WT001: %v", err)
		}
		if err := insert("system", "t-alpha", "n-cross", "task-t-beta"); pgCode(err) != "WT003" {
			t.Errorf("他租户任务应 WT003: %v", err)
		}
	})
}
