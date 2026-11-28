package pgschema_test

import (
	"context"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

// 0005 在“停在 0004、已有业务数据”的库上应用：旧数据不变，证书标注旁表可用，
// 租户随任务继承、不可改；类别与摘要长度受约束。
func TestMigrate0005OnPreviousWithData(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	db := database.Open(t, "migrate-0005")
	if result, err := pgschema.MigrateUpTo(ctx, db, "0004"); err != nil || !slices.Equal(result.Applied, []string{"0001", "0002", "0003", "0004"}) {
		t.Fatalf("应用到 0004: %v %v", result.Applied, err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT to_regclass('public.webapi_record_tls_warning') IS NOT NULL`).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("0004 不应有 webapi_record_tls_warning: %v %v", exists, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES ('t2', '合成租户', now())`); err != nil {
		t.Fatal(err)
	}
	// 停在 0004 的旧数据：任务与代理标注（租户 t2）。
	if err := withTenant(t, db, "t2", func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_tasks (id, known_info, objective, origins_json, initial_session_id, created_at) VALUES ('task-old', '合成', '合成目标', '["https://a.example.test"]', 'sess-old', '2026-11-20T00:00:00Z')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_record_egress_proxy (record_kind, record_id, task_id, proxy_id, proxy_name, proxy_type, created_at) VALUES ('request', 'we-old', 'task-old', 'px-1', '靶场跳板', 'socks5', '2026-11-26T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := pgschema.Migrate(ctx, db); err != nil || !slices.Equal(result.Applied, []string{"0005", "0006", "0007", "0008", "0009"}) {
		t.Fatalf("应用 0005: %v %v", result.Applied, err)
	}
	if err := pgschema.RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	var objective, proxyName string
	if err := db.NewRaw(`SELECT objective FROM webapi_tasks WHERE id = 'task-old'`).Scan(ctx, &objective); err != nil || objective != "合成目标" {
		t.Fatalf("旧任务 = %q %v", objective, err)
	}
	if err := db.NewRaw(`SELECT proxy_name FROM webapi_record_egress_proxy WHERE record_id = 'we-old'`).Scan(ctx, &proxyName); err != nil || proxyName != "靶场跳板" {
		t.Fatalf("旧标注 = %q %v", proxyName, err)
	}

	insert := func(tenant, recordID, category, subject string) error {
		return withTenant(t, db, tenant, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO webapi_record_tls_warning (record_id, task_id, category, subject, issuer, not_after, created_at)
VALUES (?, 'task-old', ?, ?, 'CN=合成自签', '2027-01-01T00:00:00Z', '2026-11-26T00:00:00Z')`, recordID, category, subject)
			return err
		})
	}
	if err := insert("t2", "we-1", "tls_unknown_authority", "CN=inventory.lab.example"); err != nil {
		t.Fatal(err)
	}
	for _, category := range []string{"tls_expired", "tls_hostname_mismatch", "tls_other"} {
		if err := insert("t2", "we-"+category, category, "CN=x"); err != nil {
			t.Fatalf("%s: %v", category, err)
		}
	}
	if err := insert("t2", "we-bad", "tls_certificate", "CN=x"); err == nil {
		t.Fatal("category 约束应拒绝未知类别")
	}
	long := make([]byte, 1100)
	for i := range long {
		long[i] = 'a'
	}
	if err := insert("t2", "we-long", "tls_other", string(long)); err == nil {
		t.Fatal("subject 长度应有界")
	}
	if err := insert("default", "we-2", "tls_other", "CN=x"); err == nil {
		t.Fatal("跨租户写标注应被拒绝")
	}
	var tenant string
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_record_tls_warning WHERE record_id = 'we-1'`).Scan(ctx, &tenant); err != nil || tenant != "t2" {
		t.Fatalf("标注租户 %q %v", tenant, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE webapi_record_tls_warning SET tenant_id = 'default' WHERE record_id = 'we-1'`); err == nil {
		t.Fatal("标注 tenant_id 不可改")
	}
}
