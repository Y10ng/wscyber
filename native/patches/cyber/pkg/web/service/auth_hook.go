// wscyber overlay：上游 pkg/web/service 中不存在的新增文件（manifest.json 中
// sha256 为 null，脚本会确认上游没有同名文件）。
//
// 认证器扩展点（native/TENANCY.md §3.2、§6.1）：overlay 的 Auth 只做转接——
// 解析凭据得到身份、按路径策略放行、登记可取消的在线连接——具体策略（访问密钥、
// 将来的用户会话/LDAP/企业微信）由本项目代码实现 RequestAuthenticator，并在
// host 接管请求前经 (*Auth).SetRequestAuthenticator 装入。
//
// 与 TENANCY §6.1 文字的差异：注册是 *Auth 实例上的方法而不是包级函数——同一进程里
// 可能有多个 Hub（测试），包级全局会互相覆盖；Hub 用扩展在 Load 阶段取到本实例的 Auth
// 后装入（cmd/wscyber-hub），时机仍在 host 开始服务之前。会话句柄类型名用
// AuthSession（包内已有大量 Session 相关名字，避免混淆）。

package service

import (
	"context"
	"net/http"
)

// AuthSession 是认证器给出的不透明会话句柄（访问密钥＝nil；P6 起为登录会话）。
type AuthSession any

// RequestAuthenticator 是可替换的请求认证策略。
//
// Authenticate 只能依赖请求头（含 Cookie 头）：Connect 拦截器会用只含头的
// http.Request（URL 为 nil）再调一次。ok=false 表示无有效凭据（显式但无效的
// bearer 不回落 cookie）。
//
// Authorize 在已解析身份后按请求决定是否放行：返回 (0, nil) 放行；否则返回 HTTP
// 状态码与错误（错误文本进响应体 {"error": …}）。
//
// Track 登记一次已鉴权请求的在线状态（踢下线用），返回替换后的 ctx 与结束回调。
//
// RegisterRoutes 安装认证器自有的 /api/auth/* 路由；可为空实现（沿用 Auth 内置路由）。
type RequestAuthenticator interface {
	Authenticate(*http.Request) (Identity, AuthSession, bool)
	Authorize(Identity, *http.Request) (int, error)
	Track(context.Context, AuthSession) (context.Context, func())
	RegisterRoutes(*http.ServeMux)
}

// SetRequestAuthenticator 装入认证器；nil 恢复内置占位策略（P5，见 auth.go）。
// 必须在 host 开始服务前调用（NewHandler 之前）；之后调用对新请求立即生效。
func (a *Auth) SetRequestAuthenticator(authenticator RequestAuthenticator) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.custom = authenticator
	a.mu.Unlock()
}

func (a *Auth) authenticator() RequestAuthenticator {
	a.mu.RLock()
	custom := a.custom
	a.mu.RUnlock()
	if custom != nil {
		return custom
	}
	return accessKeyAuthenticator{key: a.accessKey}
}

// NodeAuthorizer 是认证器可选实现的节点归属检查（P6c，native/TENANCY.md §13.4）：Application WS 的 OpenSession
// 只能开在调用者有权使用的节点上（普通用户＝自己的模型节点；admin/system 不限）。认证器未实现时不限制。
type NodeAuthorizer interface {
	AllowNode(identity Identity, nodeID string) bool
}

// allowNode 按已装入认证器判定节点归属；未装入或未实现 NodeAuthorizer 时放行（与 P6c 之前一致）。
func (a *Auth) allowNode(identity Identity, nodeID string) bool {
	if a == nil {
		return true
	}
	authorizer, ok := a.authenticator().(NodeAuthorizer)
	return !ok || authorizer.AllowNode(identity, nodeID)
}
