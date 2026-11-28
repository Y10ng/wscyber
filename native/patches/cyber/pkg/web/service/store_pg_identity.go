// wscyber overlay：上游 pkg/web/service 中不存在的新增文件（manifest.json 中
// sha256 为 null，脚本会确认上游没有同名文件）。
//
// 存储身份（native/POSTGRES.md §4.4、native/TENANCY.md §3.5）：身份随 ctx 传递，
// SQLiteStore 的每个读写方法在自己的事务开头执行 set_config('app.role'/'app.tenant_id'/
// 'app.user_id', …, true)。is_local=true 使设置只在本事务内有效，连接归还连接池后不残留。
//
// ctx 没有身份时视为 system("")（不设租户，跨租户可见，P5b 起）：上游后台路径
// （事件持久化、制品归档、recap、会话查找）一律用 context.Background()，且需要跨租户。
// 新建根表行（会话）必须带租户：CreateSession 无租户返回 ErrTenantRequired；节点制品
// 按事件所属会话的租户分组写（store_sqlite.go archiveArtifactEvents）。

package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	aop "github.com/chainreactors/cyber/aop"
)

// Identity 是一次存储访问的身份。Role 取 "admin"、"user" 或 "system"；
// TenantID 为空表示不限定租户（admin/system 的跨租户视图，此时不能新建根表行）。
// UserID/OwnerID 为后续片预留（P6a 登录填 UserID；P6a2 用户内隔离用 OwnerID＝“代表谁
// 落库”），P5 恒为空，存储层暂不据此设置 GUC 之外的任何东西。
type Identity struct {
	TenantID string
	UserID   string
	Role     string
	OwnerID  string
}

// ErrTenantRequired：新建根表行（如会话）时身份未选租户（全部租户视图或 system("")）。
var ErrTenantRequired = errors.New("tenant_required: 请先选择租户")

const (
	identityRoleAdmin  = "admin"
	identityRoleUser   = "user"
	identityRoleSystem = "system"
	// identityDefaultTenant 是基线种子里的默认租户 ID。
	identityDefaultTenant = "default"
)

type identityContextKey struct{}

// WithIdentity 返回携带身份的 ctx。
func WithIdentity(ctx context.Context, identity Identity) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, identityContextKey{}, identity)
}

// IdentityFrom 取 ctx 上显式设置的身份；没有时 ok=false（本存储随后按 system("")
// 处理；webapi 存储另有规则）。
func IdentityFrom(ctx context.Context) (Identity, bool) {
	if ctx == nil {
		return Identity{}, false
	}
	identity, ok := ctx.Value(identityContextKey{}).(Identity)
	return identity, ok
}

// WithSystem 返回后台任务用的 system 身份；tenantID 为空表示跨租户。
func WithSystem(ctx context.Context, tenantID string) context.Context {
	return WithIdentity(ctx, Identity{TenantID: tenantID, Role: identityRoleSystem})
}

// storeIdentity 解析本次存储访问实际使用的身份并校验取值。
func storeIdentity(ctx context.Context) (Identity, error) {
	identity, ok := IdentityFrom(ctx)
	if !ok {
		return Identity{Role: identityRoleSystem}, nil
	}
	identity.TenantID = strings.TrimSpace(identity.TenantID)
	identity.UserID = strings.TrimSpace(identity.UserID)
	identity.OwnerID = strings.TrimSpace(identity.OwnerID)
	switch identity.Role {
	case identityRoleAdmin, identityRoleSystem:
	case identityRoleUser:
		if identity.TenantID == "" {
			return Identity{}, fmt.Errorf("store identity: role %q requires a tenant", identity.Role)
		}
	default:
		return Identity{}, fmt.Errorf("store identity: unknown role %q", identity.Role)
	}
	return identity, nil
}

// ArchiveArtifactEventsForTest 暴露节点制品归档路径（上游 agents_mux.go 以 Background 调用的
// archiveArtifactEvents）给 native/pgschema/storetest；生产代码不调用。
func ArchiveArtifactEventsForTest(store *SQLiteStore, ctx context.Context, events []*aop.Event) error {
	return store.archiveArtifactEvents(ctx, events)
}
