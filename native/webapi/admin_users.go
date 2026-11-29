package webapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/uptrace/bun"

	webservice "github.com/chainreactors/cyber/pkg/web/service"

	"wscyber/native/auth"
)

// 用户管理接口（native/TENANCY.md §16.2，P7a）。规则在认证组件（native/auth/admin.go）；这里只做 HTTP 契约、
// 权限（仅系统管理员与访问密钥；中间件路径策略已拦普通用户，这里再核一次）与列表的统计列（任务数、本月 token，按工作区汇总）。
// 以 system("") 读写身份表与统计（平台级，与所选工作区无关）。

// adminUserItem 是列表/详情/新建/修改的用户项。
type adminUserItem struct {
	ID                 string  `json:"id"`
	Username           string  `json:"username"`
	DisplayName        string  `json:"display_name"`
	Role               string  `json:"role"`
	WorkspaceID        string  `json:"workspace_id"`
	WorkspaceName      string  `json:"workspace_name"`
	OwnWorkspace       bool    `json:"own_workspace"`
	Disabled           bool    `json:"disabled"`
	MustChangePassword bool    `json:"must_change_password"`
	LastLoginAt        *string `json:"last_login_at"`
	CreatedAt          string  `json:"created_at"`
	IsSelf             bool    `json:"is_self"`
	TaskCount          int64   `json:"task_count"`
	MonthTokens        uint64  `json:"month_tokens"`
}

type adminUserList struct {
	Items []adminUserItem `json:"items"`
	// Month 是“本月”口径（Hub 本地时区的自然月，YYYY-MM）；用量按工作区汇总。
	Month    string `json:"month"`
	Timezone string `json:"timezone"`
}

type adminUserCreated struct {
	User adminUserItem `json:"user"`
	// TemporaryPassword 只在本响应里出现一次（未给口令时生成；库里只存哈希）。
	TemporaryPassword string `json:"temporary_password,omitempty"`
}

func adminAllowed(r *http.Request) (webservice.Identity, bool) {
	identity, ok := webservice.IdentityFrom(r.Context())
	return identity, ok && (identity.Role == identityRoleAdmin || identity.Role == identityRoleSystem)
}

func adminActor(r *http.Request) auth.Actor {
	if actor, ok := auth.ActorFrom(r.Context()); ok && actor.Kind != "" {
		return actor
	}
	identity, _ := webservice.IdentityFrom(r.Context())
	if identity.UserID != "" {
		return auth.Actor{Kind: auth.ActorKindUser, UserID: identity.UserID}
	}
	return auth.Actor{Kind: auth.ActorKindSystem, Name: auth.ActorNameAccessKey}
}

// adminGuard：非管理员 403（中间件已拦，防御性重复）。
func adminGuard(w http.ResponseWriter, r *http.Request) (webservice.Identity, bool) {
	identity, ok := adminAllowed(r)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": "仅系统管理员可管理用户"})
		return identity, false
	}
	return identity, true
}

func writeAdminError(w http.ResponseWriter, err error) {
	message := err.Error()
	if index := strings.Index(message, "："); index >= 0 {
		message = message[index+len("："):]
	}
	switch {
	case errors.Is(err, auth.ErrNoSuchUser):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user_not_found", "message": "用户不存在"})
	case errors.Is(err, auth.ErrUsernameTaken):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "username_taken", "message": "用户名已存在"})
	case errors.Is(err, auth.ErrLastAdmin):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "last_admin", "message": "不能停用或降级最后一个启用的系统管理员"})
	case errors.Is(err, auth.ErrSelfDisable):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "cannot_disable_self", "message": "不能停用自己"})
	case errors.Is(err, auth.ErrSelfDemote):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "cannot_demote_self", "message": "不能把自己降为普通用户"})
	case errors.Is(err, auth.ErrPasswordRule):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "password_rule", "message": message})
	case errors.Is(err, auth.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": message})
	default:
		log.Printf("用户管理失败：%v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal", "message": "用户管理操作失败"})
	}
}

// adminClock 是“本月”口径的时钟（测试可替换）。
var adminClock = time.Now

// monthStart 是 Hub 本地时区本月第一天 0 点。
func monthStart(now time.Time) time.Time {
	now = now.In(time.Local)
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)
}

// workspaceStats 按工作区统计任务数与本月 token（只统计 tenants 列表里出现的工作区）。
func (c *Capability) workspaceStats(ctx context.Context, tenants map[string]bool, now time.Time) (map[string]int64, map[string]uint64, error) {
	counts := map[string]int64{}
	tokens := map[string]uint64{}
	if len(tenants) == 0 {
		return counts, tokens, nil
	}
	err := c.store.read(scanCtx(ctx), func(ctx context.Context, db bun.IDB) error {
		rows, err := db.QueryContext(ctx, `SELECT tenant_id, count(*) FROM webapi_tasks GROUP BY tenant_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tenant string
			var n int64
			if err := rows.Scan(&tenant, &n); err != nil {
				return err
			}
			counts[tenant] = n
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	from := monthStart(now)
	for tenant := range tenants {
		report, err := c.store.Usage(webservice.WithSystem(ctx, tenant), "", from, time.Time{})
		if err != nil {
			return nil, nil, err
		}
		if report != nil {
			tokens[tenant] = report.Totals.TotalTokens
		}
	}
	return counts, tokens, nil
}

func adminItem(u auth.UserInfo, self string) adminUserItem {
	item := adminUserItem{ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role, WorkspaceID: u.TenantID, WorkspaceName: u.TenantName,
		OwnWorkspace: u.OwnWorkspace, Disabled: u.Disabled, MustChangePassword: u.MustChangePassword, CreatedAt: u.CreatedAt, IsSelf: self != "" && u.ID == self}
	if u.LastLoginAt != "" {
		at := u.LastLoginAt
		item.LastLoginAt = &at
	}
	return item
}

// adminItems 补统计列：工作区是本人个人工作区（或 CLI 放进的已有租户）时按该工作区汇总。
func (c *Capability) adminItems(ctx context.Context, users []auth.UserInfo, self string) ([]adminUserItem, error) {
	tenants := map[string]bool{}
	for _, u := range users {
		if u.TenantID != "" {
			tenants[u.TenantID] = true
		}
	}
	counts, tokens, err := c.workspaceStats(ctx, tenants, adminClock())
	if err != nil {
		return nil, err
	}
	items := make([]adminUserItem, 0, len(users))
	for _, u := range users {
		item := adminItem(u, self)
		item.TaskCount, item.MonthTokens = counts[u.TenantID], tokens[u.TenantID]
		items = append(items, item)
	}
	return items, nil
}

// GET /api/webapi/admin/users
func (c *Capability) handleAdminUserList(w http.ResponseWriter, r *http.Request) {
	identity, ok := adminGuard(w, r)
	if !ok {
		return
	}
	users, err := c.authAdmin().ListUsers(r.Context())
	if err != nil {
		writeAdminError(w, err)
		return
	}
	items, err := c.adminItems(r.Context(), users, identity.UserID)
	if err != nil {
		writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, adminUserList{Items: items, Month: monthStart(adminClock()).Format("2006-01"), Timezone: localZoneName()})
}

// GET /api/webapi/admin/users/{id}
func (c *Capability) handleAdminUserGet(w http.ResponseWriter, r *http.Request) {
	identity, ok := adminGuard(w, r)
	if !ok {
		return
	}
	c.writeAdminUser(w, r, http.StatusOK, r.PathValue("id"), identity.UserID, "")
}

func (c *Capability) writeAdminUser(w http.ResponseWriter, r *http.Request, status int, id, self, temp string) {
	u, err := c.authAdmin().GetUser(r.Context(), id)
	if err != nil {
		writeAdminError(w, err)
		return
	}
	items, err := c.adminItems(r.Context(), []auth.UserInfo{u}, self)
	if err != nil {
		writeAdminError(w, err)
		return
	}
	if temp != "" || status == http.StatusCreated {
		writeJSON(w, status, adminUserCreated{User: items[0], TemporaryPassword: temp})
		return
	}
	writeJSON(w, status, items[0])
}

// POST /api/webapi/admin/users {username, display_name?, role: admin|user, password?}
func (c *Capability) handleAdminUserCreate(w http.ResponseWriter, r *http.Request) {
	identity, ok := adminGuard(w, r)
	if !ok {
		return
	}
	var body struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Role        string `json:"role"`
		Password    string `json:"password"`
	}
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": err.Error()})
		return
	}
	if body.Role == "" {
		body.Role = auth.RoleUser
	}
	u, temp, err := c.authAdmin().AdminCreateUser(r.Context(), body.Username, body.DisplayName, body.Role, body.Password, adminActor(r))
	if err != nil {
		writeAdminError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store") // 临时口令只出现一次，不进任何缓存
	c.writeAdminUser(w, r, http.StatusCreated, u.ID, identity.UserID, temp)
}

// PUT /api/webapi/admin/users/{id} {display_name?, role?, disabled?}
func (c *Capability) handleAdminUserUpdate(w http.ResponseWriter, r *http.Request) {
	identity, ok := adminGuard(w, r)
	if !ok {
		return
	}
	var body struct {
		DisplayName *string `json:"display_name"`
		Role        *string `json:"role"`
		Disabled    *bool   `json:"disabled"`
	}
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": err.Error()})
		return
	}
	if _, err := c.authAdmin().AdminUpdateUser(r.Context(), r.PathValue("id"), auth.UserUpdate{DisplayName: body.DisplayName, Role: body.Role, Disabled: body.Disabled}, adminActor(r)); err != nil {
		writeAdminError(w, err)
		return
	}
	c.writeAdminUser(w, r, http.StatusOK, r.PathValue("id"), identity.UserID, "")
}

// POST /api/webapi/admin/users/{id}/password：生成临时口令（只回一次）、须首次改口令、删除其全部会话并踢线。
func (c *Capability) handleAdminUserPassword(w http.ResponseWriter, r *http.Request) {
	identity, ok := adminGuard(w, r)
	if !ok {
		return
	}
	if err := decodeJSONBody(r, &struct{}{}, true, true); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": err.Error()})
		return
	}
	u, temp, err := c.authAdmin().AdminResetPassword(r.Context(), r.PathValue("id"), adminActor(r))
	if err != nil {
		writeAdminError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	c.writeAdminUser(w, r, http.StatusOK, u.ID, identity.UserID, temp)
}
