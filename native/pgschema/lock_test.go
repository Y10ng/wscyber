package pgschema_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"wscyber/native/internal/testdb"
	"wscyber/native/pgschema"
)

func TestInstanceLockSingleHolder(t *testing.T) {
	ctx := context.Background()
	database := testdb.New(t)
	first := database.Open(t, "lock-a")
	second := database.Open(t, "lock-b")

	lock, err := pgschema.AcquireInstanceLock(ctx, first.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Check(ctx); err != nil {
		t.Fatal(err)
	}
	// 另一个池（另一个“进程”）与同一个池里的另一条连接都拿不到。
	if _, err := pgschema.AcquireInstanceLock(ctx, second.DB); !errors.Is(err, pgschema.ErrInstanceLocked) {
		t.Fatalf("第二个持有者应失败: %v", err)
	}
	if _, err := pgschema.AcquireInstanceLock(ctx, first.DB); !errors.Is(err, pgschema.ErrInstanceLocked) {
		t.Fatalf("同池第二条连接应失败: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal("重复 Release 应无害")
	}
	if err := lock.Check(ctx); !errors.Is(err, pgschema.ErrInstanceLockLost) {
		t.Fatalf("释放后 Check 应返回锁丢失哨兵: %v", err)
	}
	again, err := pgschema.AcquireInstanceLock(ctx, second.DB)
	if err != nil {
		t.Fatalf("释放后应可再取: %v", err)
	}
	if err := lock.Check(ctx); !errors.Is(err, pgschema.ErrInstanceLockLost) {
		t.Fatalf("锁已被他人取得时 Check 应返回锁丢失哨兵: %v", err)
	}
	defer again.Release()

	// 锁按库隔离：另一个库不受影响。
	other := testdb.New(t).Open(t, "lock-other")
	otherLock, err := pgschema.AcquireInstanceLock(ctx, other.DB)
	if err != nil {
		t.Fatalf("不同库的锁应互不影响: %v", err)
	}
	_ = otherLock.Release()
}

func TestInstanceLockConnectionFailureIsNotLossSentinel(t *testing.T) {
	ctx := context.Background()
	database := testdb.New(t)
	db := database.Open(t, "lock-connection-failure")
	lock, err := pgschema.AcquireInstanceLock(ctx, db.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	var lockPID int
	if err := db.QueryRowContext(ctx, `SELECT pid FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND classid = ?::int::oid AND objid = ?::int::oid
		AND objsubid = 2 AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		int32(0x77736379), int32(1)).Scan(&lockPID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_terminate_backend(?)`, lockPID); err != nil {
		t.Fatal(err)
	}

	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err = lock.Check(checkCtx)
		if err == nil {
			t.Fatal("被终止的锁连接不应检查成功")
		}
		if errors.Is(err, pgschema.ErrInstanceLockLost) {
			t.Fatalf("连接失败不应误报锁丢失哨兵: %v", err)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "57P01" {
			break // 原样保留 PostgreSQL 终止会话错误。
		}
		if checkCtx.Err() != nil {
			t.Fatalf("未收到连接错误: %v", err)
		}
	}

	// 已丢失的锁可被另一个 Hub 取得；这不会被上面的连接错误混淆。
	other, err := pgschema.AcquireInstanceLock(ctx, db.DB)
	if err != nil {
		t.Fatalf("原连接终止后新持有者应可获取锁: %v", err)
	}
	_ = other.Release()
}

func TestInstanceLockQueryTimeoutIsNotLossSentinel(t *testing.T) {
	database := testdb.New(t)
	db := database.Open(t, "lock-query-timeout")
	lock, err := pgschema.AcquireInstanceLock(t.Context(), db.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // 在驱动发起查询前取消，稳定模拟检查上下文失效（驱动可能先报坏连接）。
	err = lock.Check(ctx)
	if err == nil || errors.Is(err, pgschema.ErrInstanceLockLost) {
		t.Fatalf("查询未完成不应成功或误报锁丢失: %v", err)
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("检查应保留上下文或连接错误: %v", err)
	}
}

func TestStartSequence(t *testing.T) {
	ctx := context.Background()
	database := testdb.NewEmpty(t)
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	instance, err := pgschema.Start(ctx, database.URL, logf)
	if err != nil {
		t.Fatal(err)
	}
	if err := pgschema.RequireCurrent(ctx, instance.DB()); err != nil {
		t.Fatal(err)
	}
	if err := instance.Lock().Check(ctx); err != nil {
		t.Fatal(err)
	}
	// 控制池只用 2 条（单实例锁连接兼作迁移锁连接 + 迁移连接）；空库迁移不自锁。
	if got := instance.DB().Stats().MaxOpenConnections; got != 2 {
		t.Fatalf("控制池上限 %d", got)
	}
	// 迁移锁已释放：另一个池可立即取得。
	probe, err := database.Open(t, "migrate-lock-probe").DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var gotMigrateLock bool
	if err := probe.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1, $2)`, int32(0x77736379), int32(2)).Scan(&gotMigrateLock); err != nil || !gotMigrateLock {
		t.Fatalf("Start 后迁移锁应已释放: %v %v", gotMigrateLock, err)
	}
	if _, err := probe.ExecContext(ctx, `SELECT pg_advisory_unlock($1, $2)`, int32(0x77736379), int32(2)); err != nil {
		t.Fatal(err)
	}
	_ = probe.Close()
	if _, err := pgschema.Start(ctx, database.URL, nil); !errors.Is(err, pgschema.ErrInstanceLocked) {
		t.Fatalf("同库第二个 Hub 应因单实例锁失败: %v", err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal("重复 Close 应无害")
	}
	restarted, err := pgschema.Start(ctx, database.URL, nil)
	if err != nil {
		t.Fatalf("前一个关闭后应可再启动: %v", err)
	}
	defer restarted.Close()
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "PostgreSQL") {
		t.Fatalf("日志 %q", joined)
	}
	if strings.Contains(joined, database.DSN()) {
		t.Fatal("日志不得包含连接串")
	}
}
