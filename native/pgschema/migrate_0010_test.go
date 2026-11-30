package pgschema_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0010 在“停在 0009、已有业务数据”的库上应用：业务数据不变（全部仍属原租户），漏洞编号计数器按租户从现有最大编号接续，
// 单行设置表主键改为 (tenant_id, …)，账本/用量可空，全部表强制 RLS；升级后旧数据只对本租户身份可见。
func TestMigrate0010OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0010")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0009"); err != nil || len(result.Applied) != 9 {
		t.Fatalf("应用到 0009: %v %v", result.Applied, err)
	}
	// 0009 上的合成数据（RLS 尚未启用，以 system(t) 写，与 P5a 前应用一致）。
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t-alpha', '合成租户甲', now()), ('t-beta', '合成租户乙', now())`); err != nil {
		t.Fatal(err)
	}
	seed := func(tenant string, queries ...string) {
		t.Helper()
		if err := withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			for _, q := range queries {
				if _, err := tx.ExecContext(ctx, q); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", tenant, err)
		}
	}
	finding := func(id, task string, number int) string {
		return `INSERT INTO webapi_findings (id, task_id, number, status, current_revision, current_revision_id, created_at, updated_at) VALUES ('` + id + `', '` + task + `', ` + strconv.Itoa(number) + `, 'candidate', 1, 'r', 'x', 'x')`
	}
	seed("t-alpha",
		`INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-a', '合成', '合成目标', '["https://a.example.test"]', 'sess-a', 'x')`,
		finding("wf_a1", "task-a", 1), finding("wf_a2", "task-a", 2), finding("wf_a3", "task-a", 3),
		`INSERT INTO webapi_approval_rules (id, name, enabled, scope, scope_id, tool, action, match_json, note, source, source_approval_id, created_at, updated_at) VALUES ('r-a', '合成规则', true, 'task', 'task-a', 'http', 'deny', '{}', '', 'manual', '', 'x', 'x')`,
		`INSERT INTO webapi_eval_usage (id, session_id, task_id, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, created_at) VALUES ('eu-a', '', '', 'm', 1, 1, 2, 0, 0, 'x')`,
	)
	seed("t-beta",
		`INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-b', '合成', '合成目标', '["https://b.example.test"]', 'sess-b', 'x')`,
		finding("wf_b1", "task-b", 1), finding("wf_b2", "task-b", 2),
	)
	seed("default",
		`INSERT INTO webapi_notify_settings (id, webhook_cipher, enabled, require_confirm, base_url, updated_at) VALUES ('wecom', 'c', true, false, 'https://hub.example.test', 'x')`,
		`INSERT INTO webapi_notify_ops_settings (id, notify_approval, notify_schedule_failed, notify_weekly_digest, weekly_digest_since, updated_at) VALUES ('wecom', true, false, true, '', 'x')`,
		`INSERT INTO webapi_vuln_sla (id, critical_days, high_days, medium_days, low_days, updated_at) VALUES (1, 3, 7, 30, 90, 'x')`,
		`INSERT INTO webapi_egress_settings (id, default_proxy_id, updated_at) VALUES ('default', '', 'x')`,
		`INSERT INTO webapi_judge_settings (id, enabled, source, provider, base_url, model, api_key_cipher, timeout_seconds, strictness, on_error, updated_at) VALUES ('default', true, 'research_model', 'jev', '', '', '', 20, 'standard', 'review', 'x')`,
		`INSERT INTO webapi_approval_builtin_state (rule_id, enabled, updated_at) VALUES ('builtin.rm', false, 'x')`,
		`INSERT INTO aop_request_ledger (request_id, method, request_hash, response_json, created_at) VALUES ('req-1', 'm', '\x00'::bytea, '{}', 'x')`,
		`INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json) VALUES ('au-1', 'x', 'user', 'a', 'k', '', '', '', '', '{}')`,
	)

	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0010", "0011", "0012", "0013", "0014"}) {
		t.Fatalf("应用 0010: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}

	// 未设身份：迁移后什么都读不到（fail-closed）。
	var visible int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM webapi_tasks) + (SELECT count(*) FROM webapi_findings) + (SELECT count(*) FROM webapi_notify_settings) + (SELECT count(*) FROM tenants)`).Scan(ctx, &visible); err != nil || visible != 0 {
		t.Fatalf("未设身份应读为空: %d %v", visible, err)
	}

	// 计数器播种：每租户 = 现有最大编号；没有候选的租户不建行。
	counters := map[string]int64{}
	if err := asIdentity(ctx, db, "system", "", func(tx bun.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT tenant_id, value FROM webapi_counters WHERE name = 'finding_number'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tenant string
			var value int64
			if err := rows.Scan(&tenant, &value); err != nil {
				return err
			}
			counters[tenant] = value
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(counters) != 2 || counters["t-alpha"] != 3 || counters["t-beta"] != 2 {
		t.Fatalf("计数器播种 %v", counters)
	}
	// 新号接续（应用取号写法，在任务租户身份下）。
	next := func(tenant string) int64 {
		var value int64
		if err := asIdentity(ctx, db, "system", tenant, func(tx bun.Tx) error {
			return tx.NewRaw(`INSERT INTO webapi_counters (tenant_id, name, value) VALUES (?, 'finding_number', 1)
ON CONFLICT (tenant_id, name) DO UPDATE SET value = webapi_counters.value + 1 RETURNING value`, tenant).Scan(ctx, &value)
		}); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if a, b, d := next("t-alpha"), next("t-beta"), next("default"); a != 4 || b != 3 || d != 1 {
		t.Fatalf("升级后新号 t-alpha=%d t-beta=%d default=%d", a, b, d)
	}

	// 单行设置表主键改为 (tenant_id, …)。
	for table, want := range map[string][]string{
		"webapi_notify_settings": {"tenant_id", "id"}, "webapi_notify_ops_settings": {"tenant_id", "id"}, "webapi_vuln_sla": {"tenant_id", "id"},
		"webapi_egress_settings": {"tenant_id", "id"}, "webapi_judge_settings": {"tenant_id", "id"}, "webapi_approval_builtin_state": {"tenant_id", "rule_id"},
	} {
		var cols []string
		if err := db.NewRaw(`SELECT array_agg(a.attname::text ORDER BY k.ord) FROM pg_index i
CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
WHERE i.indrelid = ?::regclass AND i.indisprimary`, table).Scan(ctx, pgdialect.Array(&cols)); err != nil || !slices.Equal(cols, want) {
			t.Errorf("%s 主键 %v，期望 %v（%v）", table, cols, want, err)
		}
	}
	// 索引前置 tenant_id。
	for index, want := range map[string]string{
		"webapi_approval_rules_scope":   "(tenant_id, scope, scope_id)",
		"webapi_gate_decisions_created": "(tenant_id, created_at DESC)",
	} {
		var def string
		if err := db.NewRaw(`SELECT pg_get_indexdef(?::regclass)`, index).Scan(ctx, &def); err != nil || !strings.HasSuffix(def, want) {
			t.Errorf("索引 %s = %q %v", index, def, err)
		}
	}

	// 旧数据不变，只对本租户身份可见。
	for _, tc := range []struct {
		tenant string
		query  string
		want   int
	}{
		{"default", `SELECT count(*) FROM webapi_notify_settings WHERE base_url = 'https://hub.example.test' AND webhook_cipher = 'c'`, 1},
		{"default", `SELECT count(*) FROM webapi_vuln_sla WHERE critical_days = 3`, 1},
		{"default", `SELECT count(*) FROM webapi_judge_settings WHERE enabled`, 1},
		{"default", `SELECT count(*) FROM webapi_approval_builtin_state WHERE NOT enabled`, 1},
		{"default", `SELECT count(*) FROM aop_request_ledger`, 1},
		{"default", `SELECT count(*) FROM webapi_audit_events`, 1},
		{"default", `SELECT count(*) FROM webapi_findings`, 0},
		{"t-alpha", `SELECT count(*) FROM webapi_findings`, 3},
		{"t-alpha", `SELECT count(*) FROM webapi_approval_rules WHERE scope_id = 'task-a'`, 1},
		{"t-alpha", `SELECT count(*) FROM webapi_eval_usage`, 1},
		{"t-alpha", `SELECT count(*) FROM webapi_notify_settings`, 0},
		{"t-beta", `SELECT count(*) FROM webapi_findings`, 2},
		{"t-beta", `SELECT count(*) FROM webapi_tasks WHERE id = 'task-a'`, 0},
	} {
		var n int
		if err := asIdentity(ctx, db, "system", tc.tenant, func(tx bun.Tx) error { return tx.NewRaw(tc.query).Scan(ctx, &n) }); err != nil || n != tc.want {
			t.Errorf("system(%s) %s = %d，期望 %d（%v）", tc.tenant, tc.query, n, tc.want, err)
		}
	}
	// 升级后他租户可以有自己的同 id 单行设置。
	if _, err := execAs(ctx, db, "system", "t-alpha", `INSERT INTO webapi_notify_settings (id, webhook_cipher, enabled, require_confirm, base_url, updated_at) VALUES ('wecom', '', false, false, '', 'x')
ON CONFLICT (tenant_id, id) DO UPDATE SET updated_at = EXCLUDED.updated_at`); err != nil {
		t.Fatal(err)
	}
	if got := countAs(t, db, "system", "", "", "webapi_notify_settings"); got.total != 2 || got.alpha != 1 {
		t.Fatalf("单行设置两租户各一行: %+v", got)
	}

	// 可空：账本与两张用量表；通知去掉默认值改继承。
	actual := loadColumns(t, db)
	for _, table := range []string{"aop_request_ledger", "webapi_eval_usage", "webapi_compact_usage"} {
		if !actual[table]["tenant_id"].nullable {
			t.Errorf("%s.tenant_id 应可空", table)
		}
	}
	if def := actual["webapi_notifications"]["tenant_id"].def; def != "" {
		t.Errorf("webapi_notifications.tenant_id 不应再有默认值: %q", def)
	}

	// 重复启动幂等。
	for range 2 {
		instance, err := pgschema.Start(ctx, database.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := instance.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var migrations int
	if err := db.NewRaw(`SELECT count(*) FROM wscyber_migrations`).Scan(ctx, &migrations); err != nil || migrations != 14 {
		t.Fatalf("迁移表行数 %d %v", migrations, err)
	}
}
