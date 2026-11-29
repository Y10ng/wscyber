// wscyber overlay：整文件替换上游 pkg/web/service/auth.go（固定版本 f4b1fb2f，
// 上游源 sha256 见 native/patches/cyber/manifest.json）。
//
// P6a 正式版（native/TENANCY.md §3.2、§3.3、§6）。与上游的差异：
//   - Middleware 对**所有路径**解析身份并挂到请求 ctx（WithIdentity），门禁覆盖
//     /api/ 与 /cyber.rpc. 前缀（上游只鉴权 /api/，Connect 路由不经门禁、不设身份）；
//     公开路径（/health、/api/auth/{session,login,logout}）不要求身份。
//   - 凭据解析委托给 RequestAuthenticator（auth_hook.go；本项目 native/auth 实现用户会话、
//     路径策略、在线登记）。未装入时只用内置策略 accessKeyAuthenticator：bearer 访问密钥 →
//     system(X-WSCyber-Tenant 或 "")，/api/aop/node/ws 一律 system("")。
//   - **浏览器不再接受访问密钥登录**：cookie 不再接受访问密钥派生值（SessionValue 只保留导出名），
//     内置 POST /api/auth/login 对 {token} 请求返回 400 access_key_login_disabled。装入认证器时
//     /api/auth/{session,login,logout,…} 全部由认证器注册（用户名口令登录），Auth 只保留 agent-token。
//   - 鉴权后先调 Authorize（路径策略、租户头校验），再 Track（在线登记，可取消 ctx 供踢下线）。
//   - 已鉴权的 /api/ 响应回显 X-WSCyber-Tenant（全部租户视图为 "*"）；请求带
//     X-WSCyber-Expect-Tenant 且与当前租户不符 → 409 tenant_changed。
//   - /api/auth/agent-token 只给 admin/system 身份。
//
// 保留：Auth 类型、NewAuth、web.Auth 四方法、CookieName、BearerToken、
// AccessKeyMatches、SessionValue、SessionMatches、RequestIsHTTPS 等导出名（显式 bearer 无效不回落 cookie）。

package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
)

const CookieName = "cyber_session"

// 租户相关请求/响应头（TENANCY §3.2、§6.5）。
const (
	// TenantHeader：访问密钥 bearer 请求用它选租户；响应用它回显当前租户。
	TenantHeader = "X-WSCyber-Tenant"
	// ExpectTenantHeader：写请求声明期望的当前租户（多标签保护）。
	ExpectTenantHeader = "X-WSCyber-Expect-Tenant"
	// allTenantsEcho 是全部租户视图下的回显值。
	allTenantsEcho = "*"
)

// Auth owns the access-key policy shared by HTTP, ConnectRPC and WebSocket.
type Auth struct {
	accessKey string

	mu     sync.RWMutex
	custom RequestAuthenticator
}

func NewAuth(accessKey string) *Auth {
	return &Auth{accessKey: accessKey}
}

// Enabled reports whether authentication is enforced.
func (a *Auth) Enabled() bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	custom := a.custom
	a.mu.RUnlock()
	return a.accessKey != "" || custom != nil
}

// Authenticate resolves an explicit bearer credential or browser session.
// An invalid explicit bearer never falls back to the cookie. It depends only on
// request headers (the Connect interceptor passes a header-only request).
func (a *Auth) Authenticate(r *http.Request) bool {
	if !a.Enabled() {
		return true
	}
	_, _, ok := a.authenticator().Authenticate(r)
	return ok
}

// Identify returns the identity resolved for r (ok=false when no valid credential).
func (a *Auth) Identify(r *http.Request) (Identity, bool) {
	if !a.Enabled() {
		return Identity{}, false
	}
	identity, _, ok := a.authenticator().Authenticate(r)
	return identity, ok
}

func isPublicPath(path string) bool {
	switch path {
	case "/health", "/api/auth/session", "/api/auth/login", "/api/auth/logout":
		return true
	}
	return false
}

func isGatedPath(path string) bool {
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/cyber.rpc.")
}

// Middleware resolves the request identity on every path and gates the API and
// Connect prefixes, leaving health, login and static routes available.
func (a *Auth) Middleware(next http.Handler) http.Handler {
	if !a.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		authenticator := a.authenticator()
		identity, session, ok := authenticator.Authenticate(r)
		if !ok {
			if isGatedPath(r.URL.Path) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or missing access key"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if status, err := authenticator.Authorize(identity, r); status != 0 || err != nil {
			if status == 0 {
				status = http.StatusForbidden
			}
			message := http.StatusText(status)
			if err != nil {
				message = err.Error()
			}
			writeJSON(w, status, map[string]string{"error": message})
			return
		}
		echo := identity.TenantID
		if echo == "" {
			echo = allTenantsEcho
		}
		if expect := strings.TrimSpace(r.Header.Get(ExpectTenantHeader)); expect != "" && expect != echo {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant_changed"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set(TenantHeader, echo)
		}
		ctx, done := authenticator.Track(WithIdentity(r.Context(), identity), session)
		if done != nil {
			defer done()
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RegisterRoutes installs the browser session endpoints. With an installed
// authenticator, /api/auth/{session,login,logout,…} belong to it (username and
// password sessions); otherwise only the access-key fallback below is served,
// which never logs a browser in. agent-token always stays here (it returns the key).
func (a *Auth) RegisterRoutes(mux *http.ServeMux) {
	var custom RequestAuthenticator
	if a != nil {
		a.mu.RLock()
		custom = a.custom
		a.mu.RUnlock()
	}
	if custom != nil {
		custom.RegisterRoutes(mux)
	} else {
		mux.HandleFunc("GET /api/auth/session", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, map[string]bool{"authenticated": a.Authenticate(r)})
		})
		mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
			// 访问密钥只给节点与自动化（bearer）；浏览器登录需要用户认证器（TENANCY §6.2）。
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "access_key_login_disabled"})
		})
		mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
			ClearSessionCookie(w, r)
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		})
	}

	mux.HandleFunc("GET /api/auth/agent-token", func(w http.ResponseWriter, r *http.Request) {
		identity, ok := IdentityFrom(r.Context())
		if !ok {
			identity, ok = a.Identify(r)
		}
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or missing access key"})
			return
		}
		if identity.Role != identityRoleAdmin && identity.Role != identityRoleSystem {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		writeJSON(w, http.StatusOK, map[string]string{"token": a.key()})
	})
}

// ClearSessionCookie expires the browser session cookie with the attributes used to set it.
func ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	//nolint:gosec // Match the transport attributes used by the login cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Path:     "/",
		HttpOnly: true,
		Secure:   RequestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

func (a *Auth) key() string {
	if a == nil {
		return ""
	}
	return a.accessKey
}

// accessKeyAuthenticator 是内置策略（未装入 RequestAuthenticator 时使用）：只认 bearer 访问密钥。
type accessKeyAuthenticator struct{ key string }

// AccessKeyIdentity 解析 bearer 访问密钥，供装入的认证器复用：
// bearer 访问密钥 → system(X-WSCyber-Tenant 或 "")（节点 WS 一律 system("")）。
// present 表示请求带了显式 bearer（无效时 ok=false，调用方不得回落 cookie）。
// P6a 起 cookie（访问密钥派生值）不再被接受（TENANCY §6.2）。
func AccessKeyIdentity(key string, r *http.Request) (identity Identity, present, ok bool) {
	if r == nil {
		return Identity{}, false, false
	}
	token, present := BearerToken(r.Header.Get("Authorization"))
	if !present {
		return Identity{}, false, false
	}
	if key == "" || !AccessKeyMatches(key, token) {
		return Identity{}, true, false
	}
	tenant := strings.TrimSpace(r.Header.Get(TenantHeader))
	if r.URL != nil && r.URL.Path == NodeWebSocketPath {
		tenant = ""
	}
	return Identity{Role: identityRoleSystem, TenantID: tenant}, true, true
}

func (p accessKeyAuthenticator) Authenticate(r *http.Request) (Identity, AuthSession, bool) {
	identity, _, ok := AccessKeyIdentity(p.key, r)
	return identity, nil, ok
}

func (accessKeyAuthenticator) Authorize(Identity, *http.Request) (int, error) { return 0, nil }

func (accessKeyAuthenticator) Track(ctx context.Context, _ AuthSession) (context.Context, func()) {
	return ctx, nil
}

func (accessKeyAuthenticator) RegisterRoutes(*http.ServeMux) {}

func BearerToken(header string) (string, bool) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	return parts[1], true
}

func AccessKeyMatches(key, candidate string) bool {
	want := sha256.Sum256([]byte(key))
	got := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}

func SessionValue(key string) string {
	sum := sha256.Sum256([]byte("cyber-web-session\x00" + key))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func SessionMatches(key, candidate string) bool {
	return subtle.ConstantTimeCompare([]byte(SessionValue(key)), []byte(candidate)) == 1
}

func RequestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
