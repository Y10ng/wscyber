package webapi

import (
	"wscyber/native/auth"
)

// AuthService 返回正式认证组件（native/TENANCY.md §6，native/auth）：用户会话、访问密钥 bearer、路径策略、
// 在线登记与踢线。与 webapi 同一连接池（每个事务以 system("") 访问身份表）。Hub 在 host 服务前装入 overlay Auth，
// 并以 Hub 生命周期运行其 Run（在线复核与过期清理）。
func (c *Capability) AuthService(accessKey string) *auth.Service {
	return auth.NewService(auth.NewStore(c.store.orm), accessKey)
}
