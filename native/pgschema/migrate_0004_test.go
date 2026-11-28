package pgschema_test

import (
	"context"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0004 在“停在 0003、已有业务数据”的库上应用：旧数据不变，代理表可用，
// 资产/任务出口设置与记录标注的租户随父行继承、不可改；全局默认与代理档为根表（取 app.tenant_id）。
func TestMigrate0004OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0004")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0003"); err != nil || !slices.Equal(result.Applied, []string{"0001", "0002", "0003"}) {
		t.Fatalf("应用到 0003: %v %v", result.Applied, err)
	}
	for _, table := range []string{"webapi_proxies", "webapi_egress_settings", "webapi_asset_egress", "webapi_task_egress", "webapi_record_egress_proxy"} {
		var exists bool
		if err := db.NewRaw(`SELECT to_regclass(?) IS NOT NULL`, "public."+table).Scan(ctx, &exists); err != nil || exists {
			t.Fatalf("0003 不应有 %s: %v %v", table, exists, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t2', '合成租户', now())`); err != nil {
		t.Fatal(err)
	}
	// 停在 0003 的旧数据：任务与资产（租户 t2）。
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '合成', '合成目标', '["http://a.example.test"]', 'sess-old', '2026-11-20T00:00:00Z')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_assets (id, name, owner, environment, known_info, objective, origins_json, forbidden, scope, approval, archived, created_at, updated_at) VALUES ('asset-old', '合成资产', '', '', '', '', '[]', '', 'origins', 'high_risk', false, '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0004", "0005", "0006", "0007", "0008", "0009"}) {
		t.Fatalf("应用 0004（及之后的 0005、0006）: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}

	// 旧数据不变。
	var objective, assetName string
	if err := db.NewRaw(`SELECT objective FROM webapi_tasks WHERE id = 'task-old'`).Scan(ctx, &objective); err != nil || objective != "合成目标" {
		t.Fatalf("旧任务 = %q %v", objective, err)
	}
	if err := db.NewRaw(`SELECT name FROM webapi_assets WHERE id = 'asset-old'`).Scan(ctx, &assetName); err != nil || assetName != "合成资产" {
		t.Fatalf("旧资产 = %q %v", assetName, err)
	}

	// 代理档（根表）：取会话租户；类型与端口约束；同名同租户唯一。
	insertProxy := func(tenant, id, name, kind string, port int) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_proxies (id, name, type, host, port, username, secret_cipher, note, created_at, updated_at)
VALUES (?, ?, ?, 'jump.example.test', ?, '', '', '', '2026-11-26T00:00:00Z', '2026-11-26T00:00:00Z')`, id, name, kind, port)
			return err
		})
	}
	if err := insertProxy("t2", "px-1", "靶场跳板", "socks5", 1080); err != nil {
		t.Fatal(err)
	}
	if err := insertProxy("t2", "px-2", "靶场跳板", "socks5", 1080); err == nil {
		t.Fatal("同租户重名应被唯一索引拒绝")
	}
	if err := insertProxy("default", "px-d", "靶场跳板", "socks5", 1080); err != nil {
		t.Fatalf("不同租户可同名: %v", err)
	}
	if err := insertProxy("t2", "px-3", "坏类型", "ftp", 1080); err == nil {
		t.Fatal("type 约束应拒绝未知类型")
	}
	if err := insertProxy("t2", "px-4", "坏端口", "http", 70000); err == nil {
		t.Fatal("port 约束应拒绝越界端口")
	}

	// 全局默认（根表）。
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_egress_settings (id, default_proxy_id, updated_at) VALUES ('default', 'px-1', '2026-11-26T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 资产/任务出口设置随父行继承租户；跨租户被拒；mode/proxy_id 一致性由 CHECK 保证。
	insertTask := func(tenant, taskID, mode, proxyID string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_task_egress (task_id, mode, proxy_id, updated_at) VALUES (?, ?, ?, '2026-11-26T00:00:00Z')`, taskID, mode, proxyID)
			return err
		})
	}
	if err := insertTask("default", "task-old", "proxy", "px-1"); err == nil {
		t.Fatal("跨租户写任务出口设置应被拒绝")
	}
	if err := insertTask("t2", "task-old", "proxy", "px-1"); err != nil {
		t.Fatal(err)
	}
	if err := insertTask("t2", "task-old", "direct", "px-1"); err == nil {
		t.Fatal("mode=direct 时 proxy_id 必须为空")
	}
	if err := insertTask("t2", "task-old", "proxy", ""); err == nil {
		t.Fatal("mode=proxy 时 proxy_id 不能为空")
	}
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_asset_egress (asset_id, mode, proxy_id, updated_at) VALUES ('asset-old', 'direct', '', '2026-11-26T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// 记录标注随任务；kind 受约束。
	insertMark := func(tenant, kind, recordID, taskID, proxyID string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_record_egress_proxy (record_kind, record_id, task_id, proxy_id, proxy_name, proxy_type, created_at)
VALUES (?, ?, ?, ?, '靶场跳板', 'socks5', '2026-11-26T00:00:00Z')`, kind, recordID, taskID, proxyID)
			return err
		})
	}
	if err := insertMark("t2", "request", "we-1", "task-old", "px-1"); err != nil {
		t.Fatal(err)
	}
	if err := insertMark("t2", "egress_flow", "wx-1", "", "px-1"); err != nil {
		t.Fatalf("普通对话的出口记录标注回退到会话租户: %v", err)
	}
	if err := insertMark("t2", "bogus", "x-1", "task-old", "px-1"); err == nil {
		t.Fatal("record_kind 约束应拒绝未知类型")
	}
	if err := insertMark("default", "request", "we-1", "task-old", "px-1"); err == nil {
		t.Fatal("跨租户写标注应被拒绝")
	}

	tenantOf := func(table, where, arg string) string {
		var tenant string
		if err := db.NewRaw(`SELECT tenant_id FROM `+table+` WHERE `+where+` = ?`, arg).Scan(ctx, &tenant); err != nil {
			t.Fatal(err)
		}
		return tenant
	}
	for _, item := range []struct{ table, where, arg, want string }{
		{"webapi_proxies", "id", "px-1", "t2"},
		{"webapi_task_egress", "task_id", "task-old", "t2"},
		{"webapi_asset_egress", "asset_id", "asset-old", "t2"},
		{"webapi_record_egress_proxy", "record_id", "wx-1", "t2"},
	} {
		if got := tenantOf(item.table, item.where, item.arg); got != item.want {
			t.Fatalf("%s %s 租户 %q，期望 %q", item.table, item.arg, got, item.want)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE webapi_proxies SET tenant_id = 'default' WHERE id = 'px-1'`); err == nil {
		t.Fatal("tenant_id 不可改")
	}
	if _, err := db.ExecContext(ctx, `UPDATE webapi_record_egress_proxy SET tenant_id = 'default' WHERE record_id = 'we-1'`); err == nil {
		t.Fatal("标注 tenant_id 不可改")
	}
}
