package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// /api/auth/* 契约（native/TENANCY.md §6.6）。session/login/logout 是公开路径（中间件不鉴权、不登记在线），
// password/tenant 经中间件鉴权与在线登记；agent-token 留在 overlay Auth（返回访问密钥，仅 admin/system）。

// SessionUser 是会话载荷里的用户。
type SessionUser struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	// WorkspaceID 是本人的个人工作区（TENANCY §16；管理员“我的工作区”）。
	WorkspaceID string `json:"workspace_id"`
}

// SessionTenant 是会话载荷里的当前工作区（null＝管理员“全部用户”视图）。
type SessionTenant struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	OwnerUser *TenantOwner `json:"owner_user"`
	Mine      bool         `json:"mine"`
}

// SessionPayload 是 GET /api/auth/session 与 login/password/tenant 的响应。
type SessionPayload struct {
	Authenticated      bool           `json:"authenticated"`
	AuthKind           string         `json:"auth_kind,omitempty"`
	User               *SessionUser   `json:"user,omitempty"`
	Tenant             *SessionTenant `json:"tenant"`
	Tenants            []Tenant       `json:"tenants,omitempty"`
	MustChangePassword bool           `json:"must_change_password"`
	ExpiresAt          *string        `json:"expires_at"`
}

// RegisterRoutes 安装 /api/auth/{session,login,logout,password,tenant}。
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/session", s.handleSession)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /api/auth/password", s.handlePassword)
	mux.HandleFunc("POST /api/auth/tenant", s.handleTenant)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	body := map[string]string{"error": code}
	if message != "" {
		body["message"] = message
	}
	writeJSON(w, status, body)
}

// decodeBody 读 ≤16KB 的 JSON 对象到 map（保留未知字段以识别 {token} 访问密钥登录）。
func decodeBody(r *http.Request) (map[string]json.RawMessage, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
	if err != nil || len(raw) > 16<<10 {
		return nil, errors.New("请求体过大或不可读")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, errors.New("请求体须为 JSON 对象")
	}
	return body, nil
}

func stringField(body map[string]json.RawMessage, name string) (string, bool) {
	raw, ok := body[name]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func (s *Service) payload(ctx context.Context, row *sessionRow) (SessionPayload, error) {
	out := SessionPayload{Authenticated: true, AuthKind: "password", MustChangePassword: row.MustChange,
		User: &SessionUser{ID: row.UserID, Username: row.Username, DisplayName: row.DisplayName, Role: row.Role, WorkspaceID: row.UserTenantID}}
	expires := row.ExpiresAt.UTC().Format(time.RFC3339)
	out.ExpiresAt = &expires
	current := row.UserTenantID
	if row.Role == RoleAdmin {
		// 管理员：全部工作区（每项带主人与“是否我的”）；当前＝会话所选（"" ＝全部用户）。
		tenants, err := s.store.tenants(ctx)
		if err != nil {
			return out, err
		}
		out.Tenants = tenants
		current = row.ActiveTenantID
	} else {
		// 普通用户：只有自己的一个。
		tenant, err := s.store.tenant(ctx, row.UserTenantID)
		if err != nil {
			return out, err
		}
		if tenant == nil {
			tenant = &Tenant{ID: row.UserTenantID, Name: row.UserTenantName, Archived: row.TenantArchived}
		}
		out.Tenants = []Tenant{*tenant}
	}
	for index := range out.Tenants {
		t := &out.Tenants[index]
		t.Mine = t.ID != "" && t.ID == row.UserTenantID
		if t.ID == current && current != "" {
			out.Tenant = &SessionTenant{ID: t.ID, Name: t.Name, OwnerUser: t.OwnerUser, Mine: t.Mine}
		}
	}
	return out, nil
}

func (s *Service) handleSession(w http.ResponseWriter, r *http.Request) {
	if identity, present, ok := webservice.AccessKeyIdentity(s.accessKey, r); present {
		if !ok {
			writeJSON(w, http.StatusOK, SessionPayload{Authenticated: false})
			return
		}
		out := SessionPayload{Authenticated: true, AuthKind: "access_key"}
		if identity.TenantID != "" {
			if tenant, err := s.store.tenant(r.Context(), identity.TenantID); err == nil && tenant != nil {
				out.Tenant = &SessionTenant{ID: tenant.ID, Name: tenant.Name, OwnerUser: tenant.OwnerUser}
			}
		}
		if tenants, err := s.store.tenants(r.Context()); err == nil {
			out.Tenants = tenants
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	sess, err := s.sessionFromRequest(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取会话失败")
		return
	}
	if sess == nil {
		writeJSON(w, http.StatusOK, SessionPayload{Authenticated: false})
		return
	}
	out, err := s.payload(r.Context(), sess.row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取会话失败")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	body, err := decodeBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if _, ok := body["token"]; ok {
		// 访问密钥只给节点与自动化（bearer），浏览器不能用它登录（TENANCY §6.2）。
		writeError(w, http.StatusBadRequest, "access_key_login_disabled", "访问密钥不能用于浏览器登录，请使用用户名和口令")
		return
	}
	rawName, _ := stringField(body, "username")
	password, _ := stringField(body, "password")
	username := NormalizeUsername(rawName)
	if username == "" || password == "" || len(username) > 64 || len(password) > 4*PasswordMaxRunes {
		writeError(w, http.StatusBadRequest, "invalid_request", "用户名和口令必填")
		return
	}
	now, addr := s.now(), remoteHost(r)
	if wait := s.limiter.blocked(username, addr, now); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)+1))
		writeError(w, http.StatusTooManyRequests, "too_many_attempts", "登录失败次数过多，请稍后再试")
		return
	}
	ctx := r.Context()
	user, err := s.store.userByName(ctx, username)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "登录失败")
		return
	}
	ok := false
	if user == nil {
		burnDummy(ctx, password) // 等时：不存在的用户也算一次哈希
	} else if ok, err = s.verifier.Verify(ctx, user, password); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "登录失败")
		return
	}
	if !ok {
		s.recordFailure(ctx, username, user, addr, now)
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "用户名或口令错误")
		return
	}
	s.limiter.success(username)
	if user.Disabled {
		writeError(w, http.StatusForbidden, "account_disabled", "账号已停用")
		return
	}
	if user.Role == RoleUser && user.TenantArchived {
		writeError(w, http.StatusForbidden, "tenant_archived", "所属工作区已归档")
		return
	}
	hash, token, err := newToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "登录失败")
		return
	}
	expires := now.Add(SessionAbsolute)
	actor := Actor{Kind: ActorKindUser, UserID: user.ID, Name: UserActorName(user.DisplayName, user.Username)}
	// 管理员默认进自己的工作区（TENANCY §16.1）；可经 POST /api/auth/tenant 切到“全部用户”或他人工作区。
	active := ""
	if user.Role == RoleAdmin {
		active = user.TenantID
	}
	if err := s.store.insertSession(ctx, hash, user.ID, active, now, expires, now.Add(SessionIdle), &auditRow{Actor: actor, Action: "auth.login", TargetKind: "user",
		TargetID: user.ID, TenantID: user.TenantID, Summary: "登录：" + actor.Name, Detail: map[string]any{"username": user.Username, "remote": addr}, At: now}); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "登录失败")
		return
	}
	row, err := s.store.lookupSession(ctx, hash)
	if err != nil || row == nil {
		writeError(w, http.StatusInternalServerError, "internal", "登录失败")
		return
	}
	out, err := s.payload(ctx, row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "登录失败")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: webservice.CookieName, Value: token, Path: "/", HttpOnly: true,
		Secure: webservice.RequestIsHTTPS(r), SameSite: http.SameSiteStrictMode, MaxAge: int(SessionAbsolute / time.Second)})
	writeJSON(w, http.StatusOK, out)
}

// recordFailure 计一次失败；触发用户名锁定时登记审计 auth.login_locked（未知用户名为平台级）。
func (s *Service) recordFailure(ctx context.Context, username string, user *User, addr string, now time.Time) {
	if !s.limiter.fail(username, addr, now) {
		return
	}
	row := &auditRow{Actor: Actor{Kind: ActorKindSystem, Name: "登录限速"}, Action: "auth.login_locked", TargetKind: "user", TargetID: username,
		Summary: fmt.Sprintf("登录锁定：%s 连续失败 %d 次，锁定 %d 分钟", username, UserFailureLimit, int(UserLockDuration/time.Minute)),
		Detail:  map[string]any{"username": username, "remote": addr, "failures": UserFailureLimit, "lock_minutes": int(UserLockDuration / time.Minute)}, At: now}
	if user != nil {
		row.TargetID, row.TenantID = user.ID, user.TenantID
	}
	if err := s.store.appendAudit(context.WithoutCancel(ctx), row); err != nil {
		log.Printf("认证：登记 auth.login_locked 失败：%v", err)
	}
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	webservice.ClearSessionCookie(w, r)
	hash, ok := tokenFromCookie(r)
	if ok {
		sess, _ := s.sessionFromRequest(r)
		var audit *auditRow
		if sess != nil {
			actor := Actor{Kind: ActorKindUser, UserID: sess.row.UserID, Name: UserActorName(sess.row.DisplayName, sess.row.Username)}
			tenant := sess.row.UserTenantID
			audit = &auditRow{Actor: actor, Action: "auth.logout", TargetKind: "user", TargetID: sess.row.UserID, TenantID: tenant,
				Summary: "登出：" + actor.Name, Detail: map[string]any{"username": sess.row.Username}, At: s.now()}
		}
		if err := s.store.deleteSession(r.Context(), hash, audit); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "登出失败")
			return
		}
		s.revoke(hexKey(hash), 0)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func currentSession(r *http.Request) (requestSession, bool) {
	value, ok := r.Context().Value(requestKey{}).(requestSession)
	return value, ok && value.sess != nil
}

func (s *Service) handlePassword(w http.ResponseWriter, r *http.Request) {
	current, ok := currentSession(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "not_a_user_session", "访问密钥没有口令；请用用户会话修改口令")
		return
	}
	body, err := decodeBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	oldPassword, _ := stringField(body, "current_password")
	newPassword, _ := stringField(body, "new_password")
	ctx, now, addr := r.Context(), s.now(), remoteHost(r)
	user, err := s.store.userByID(ctx, current.sess.row.UserID)
	if err != nil || user == nil {
		writeError(w, http.StatusInternalServerError, "internal", "修改口令失败")
		return
	}
	if wait := s.limiter.blocked(user.Username, addr, now); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)+1))
		writeError(w, http.StatusTooManyRequests, "too_many_attempts", "失败次数过多，请稍后再试")
		return
	}
	if ok, err := s.verifier.Verify(ctx, user, oldPassword); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "修改口令失败")
		return
	} else if !ok {
		s.recordFailure(ctx, user.Username, user, addr, now)
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "当前口令错误")
		return
	}
	s.limiter.success(user.Username)
	if err := CheckPasswordRule(user.Username, newPassword); err != nil {
		writeError(w, http.StatusBadRequest, "password_rule", strings.TrimPrefix(err.Error(), ErrPasswordRule.Error()+"："))
		return
	}
	if newPassword == oldPassword {
		writeError(w, http.StatusBadRequest, "password_rule", "新口令不能与当前口令相同")
		return
	}
	hash, err := HashPassword(ctx, newPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "修改口令失败")
		return
	}
	actor := Actor{Kind: ActorKindUser, UserID: user.ID, Name: UserActorName(user.DisplayName, user.Username)}
	removed, err := s.store.updatePassword(ctx, user.ID, hash, false, current.sess.hash, now, &auditRow{Actor: actor, Action: "auth.password_change",
		TargetKind: "user", TargetID: user.ID, TenantID: user.TenantID, Summary: "修改口令：" + actor.Name, Detail: map[string]any{"username": user.Username}, At: now})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "修改口令失败")
		return
	}
	// 其它会话删除并断线；本会话保留（清缓存与“须改口令”标记）。
	s.revokeHashes(removed)
	s.invalidate(current.sess.key)
	s.mu.Lock()
	s.mustPwd[user.ID] = false
	s.mu.Unlock()
	s.respondFresh(w, r, current.sess.hash)
}

func (s *Service) respondFresh(w http.ResponseWriter, r *http.Request, hash []byte) {
	row, err := s.store.lookupSession(r.Context(), hash)
	if err != nil || row == nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取会话失败")
		return
	}
	out, err := s.payload(r.Context(), row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取会话失败")
		return
	}
	echo := row.ActiveTenantID
	if row.Role == RoleUser {
		echo = row.UserTenantID
	}
	if echo == "" {
		echo = "*"
	}
	w.Header().Set(webservice.TenantHeader, echo)
	writeJSON(w, http.StatusOK, out)
}

// handleTenant：管理员切换当前工作区（"" = 全部用户视图）；更新会话、清缓存、断开该会话其它在线连接（WS 重连后带新身份）。
func (s *Service) handleTenant(w http.ResponseWriter, r *http.Request) {
	current, ok := currentSession(r)
	if !ok || current.sess.row.Role != RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "仅管理员可切换工作区")
		return
	}
	body, err := decodeBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	tenantID, present := stringField(body, "tenant_id")
	if !present {
		writeError(w, http.StatusBadRequest, "invalid_request", "tenant_id 必填（\"\" 表示全部用户）")
		return
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID != "" {
		tenant, err := s.store.tenant(r.Context(), tenantID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "读取租户失败")
			return
		}
		if tenant == nil {
			writeError(w, http.StatusNotFound, "tenant_not_found", "工作区不存在")
			return
		}
	}
	if err := s.store.setActiveTenant(r.Context(), current.sess.hash, tenantID); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "切换租户失败")
		return
	}
	s.revoke(current.sess.key, current.id)
	s.respondFresh(w, r, current.sess.hash)
}

func hexKey(hash []byte) string { return fmt.Sprintf("%x", hash) }
