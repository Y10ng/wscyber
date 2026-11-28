package webapi

import (
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// 0010 起全部表强制 RLS：测试里绕过存储层直接核对/改写行时，必须带身份，否则读空。
// sysORM 返回同库的另一个连接池，会话默认 app.role=system、不设租户（system("")，跨租户可见）；
// 存储自己的池保持生产语义（无会话默认身份），生产代码漏设身份仍会在测试里暴露。
var sysORMs sync.Map // *taskStore → *bun.DB

func (s *taskStore) sysORM(t testing.TB) *bun.DB {
	t.Helper()
	if db, ok := sysORMs.Load(s); ok {
		return db.(*bun.DB)
	}
	cfg, err := pgx.ParseConfig(s.database.DSN())
	if err != nil {
		t.Fatalf("sysORM: 解析连接串: %v", err)
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["application_name"] = "webapi-test-system"
	cfg.RuntimeParams["timezone"] = "UTC"
	cfg.RuntimeParams["app.role"] = identityRoleSystem
	sqldb := stdlib.OpenDB(*cfg)
	sqldb.SetMaxOpenConns(2)
	db := bun.NewDB(sqldb, pgdialect.New())
	if existing, loaded := sysORMs.LoadOrStore(s, db); loaded {
		_ = db.Close()
		return existing.(*bun.DB)
	}
	t.Cleanup(func() {
		sysORMs.Delete(s)
		_ = db.Close()
	})
	return db
}
