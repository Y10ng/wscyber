package webapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/uptrace/bun"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// P5 占位认证器（native/TENANCY.md §3.2）：在 overlay 内置访问密钥策略之上，
// 核对 bearer 请求头 X-WSCyber-Tenant 指向的租户存在且未归档（否则 400）。
// P6a 换成正式认证组件（用户会话、路径策略、在线登记）。
type accessKeyAuthenticator struct {
	key     string
	store   *taskStore
	mu      sync.Mutex
	tenants map[string]tenantCheck
}

// tenantCheck 是租户状态的短缓存（归档后最多 tenantCheckTTL 生效）。
type tenantCheck struct {
	ok  bool
	at  time.Time
	msg string
}

const tenantCheckTTL = 10 * time.Second

// AccessKeyAuthenticator 返回 P5 占位认证器；Hub 在 host 服务前装入 overlay Auth。
func (c *Capability) AccessKeyAuthenticator(accessKey string) webservice.RequestAuthenticator {
	return &accessKeyAuthenticator{key: accessKey, store: c.store, tenants: map[string]tenantCheck{}}
}

func (a *accessKeyAuthenticator) Authenticate(r *http.Request) (webservice.Identity, webservice.AuthSession, bool) {
	identity, ok := webservice.AccessKeyIdentity(a.key, r)
	return identity, nil, ok
}

// Authorize 只核对访问密钥带的租户头；其余路径策略 P6a 起才有。
func (a *accessKeyAuthenticator) Authorize(identity webservice.Identity, _ *http.Request) (int, error) {
	if identity.Role != identityRoleSystem || identity.TenantID == "" {
		return 0, nil
	}
	if msg := a.checkTenant(identity.TenantID); msg != "" {
		return http.StatusBadRequest, errors.New(msg)
	}
	return 0, nil
}

func (a *accessKeyAuthenticator) Track(ctx context.Context, _ webservice.AuthSession) (context.Context, func()) {
	return ctx, nil
}

func (a *accessKeyAuthenticator) RegisterRoutes(*http.ServeMux) {}

// checkTenant 返回空串表示租户可用；否则返回错误文本。
func (a *accessKeyAuthenticator) checkTenant(id string) string {
	now := time.Now()
	a.mu.Lock()
	cached, ok := a.tenants[id]
	a.mu.Unlock()
	if ok && now.Sub(cached.at) < tenantCheckTTL {
		return cached.msg
	}
	msg := ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var archived bool
	err := a.store.read(webservice.WithSystem(ctx, ""), func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Table("tenants").Column("archived").Where("id = ?", id).Limit(1).Scan(ctx, &archived)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		msg = fmt.Sprintf("租户 %q 不存在", strings.TrimSpace(id))
	case err != nil:
		return "读取租户失败" // 不缓存
	case archived:
		msg = fmt.Sprintf("租户 %q 已归档", strings.TrimSpace(id))
	}
	a.mu.Lock()
	if len(a.tenants) > 256 {
		a.tenants = map[string]tenantCheck{}
	}
	a.tenants[id] = tenantCheck{ok: msg == "", at: now, msg: msg}
	a.mu.Unlock()
	return msg
}
