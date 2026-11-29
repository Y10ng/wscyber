package webapi

import (
	"wscyber/native/auth"
)

// AuthService 返回正式认证组件（native/TENANCY.md §6，native/auth）：用户会话、访问密钥 bearer、路径策略、
// 在线登记与踢线。与 webapi 同一连接池（每个事务以 system("") 访问身份表）。Hub 在 host 服务前装入 overlay Auth，
// 并以 Hub 生命周期运行其 Run（在线复核与过期清理）。组件记在 Capability 上：管理接口（admin_users.go）改用户后
// 清同一组件的会话缓存并踢线。
func (c *Capability) AuthService(accessKey string) *auth.Service {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.authSvc == nil {
		c.authSvc = auth.NewService(auth.NewStore(c.store.orm), accessKey)
	}
	return c.authSvc
}

// authAdmin 是管理接口使用的认证组件：Hub 装入的那个；未装入（webapi 单测）时临时建一个（无在线连接可踢）。
func (c *Capability) authAdmin() *auth.Service {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.authSvc != nil {
		return c.authSvc
	}
	return auth.NewService(auth.NewStore(c.store.orm), "")
}
