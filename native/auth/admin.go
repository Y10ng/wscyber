package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/uptrace/bun"
)

// 用户管理（native/TENANCY.md §16.2，P7a）：管理接口 /api/webapi/admin/users* 经 webapi 调用这里；
// 业务规则（最后一个启用的管理员、不能停用/降级自己、停用与改角色即踢线、临时口令只回一次）集中在本文件。

// 管理操作的错误（webapi 映射为 409）。
var (
	ErrLastAdmin   = errors.New("last_admin")          // 不能停用/降级最后一个启用的管理员
	ErrSelfDisable = errors.New("cannot_disable_self") // 不能停用自己
	ErrSelfDemote  = errors.New("cannot_demote_self")  // 不能把自己降为普通用户
)

// UserInfo 是管理列表里的一个用户（不含口令哈希）。
type UserInfo struct {
	ID                 string
	Username           string
	DisplayName        string
	Role               string
	TenantID           string // 个人工作区
	TenantName         string
	OwnWorkspace       bool // 该租户是其个人工作区（tenants.workspace_user_id＝本人）；CLI --tenant 放进已有租户的为 false
	Disabled           bool
	MustChangePassword bool
	LastLoginAt        string // 定宽 UTC 毫秒；"" ＝从未登录
	CreatedAt          string
	UpdatedAt          string
}

const userInfoSelect = `SELECT u.id, u.username, u.display_name, u.role, COALESCE(u.tenant_id, ''), COALESCE(t.name, ''),
       COALESCE(t.workspace_user_id = u.id, false), u.disabled, u.must_change_password, u.last_login_at, u.created_at, u.updated_at
FROM users u LEFT JOIN tenants t ON t.id = u.tenant_id`

func scanUserInfo(scan func(dest ...any) error) (UserInfo, error) {
	var u UserInfo
	err := scan(&u.ID, &u.Username, &u.DisplayName, &u.Role, &u.TenantID, &u.TenantName, &u.OwnWorkspace, &u.Disabled, &u.MustChangePassword,
		&u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt)
	return u, err
}

// ListUsers 列出全部用户（创建时间升序）。
func (s *Store) ListUsers(ctx context.Context) ([]UserInfo, error) {
	out := []UserInfo{}
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		rows, err := tx.QueryContext(ctx, userInfoSelect+` ORDER BY u.created_at COLLATE "C", u.id COLLATE "C"`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			u, err := scanUserInfo(rows.Scan)
			if err != nil {
				return err
			}
			out = append(out, u)
		}
		return rows.Err()
	})
	return out, err
}

// GetUser 读一个用户；不存在返回 ErrNoSuchUser。
func (s *Store) GetUser(ctx context.Context, id string) (UserInfo, error) {
	var u UserInfo
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		var err error
		u, err = scanUserInfo(tx.QueryRowContext(ctx, userInfoSelect+` WHERE u.id = ?`, id).Scan)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return UserInfo{}, ErrNoSuchUser
	}
	return u, err
}

// UserUpdate 是 PUT /admin/users/{id} 的可选字段（nil＝不改）。
type UserUpdate struct {
	DisplayName *string
	Role        *string
	Disabled    *bool
}

// updateResult 是一次修改的结果。
type updateResult struct {
	removed [][]byte // 被删除的登录会话（停用、改角色）
	changed bool
}

// updateUser 在一个事务里按规则修改用户：
//   - 显示名：同步其个人工作区名称（名称＝显示名，§16.1）；
//   - 角色：不能降级自己；不能把最后一个启用的管理员降级；改角色删除其全部会话（已连 WebSocket 的身份在升级时绑定，
//     不踢线就会带着旧角色继续用）；
//   - 停用：不能停用自己；不能停用最后一个启用的管理员；停用删除其全部会话（禁用即踢）。
//
// “最后一个管理员”判定与修改在同一事务、同一咨询锁下（两个管理员同时互相降级不会都成功）。
func (s *Store) updateUser(ctx context.Context, id string, in UserUpdate, actor Actor, now time.Time) (updateResult, error) {
	var result updateResult
	if in.DisplayName != nil {
		name := strings.TrimSpace(*in.DisplayName)
		if err := validateDisplayName(name); err != nil {
			return result, err
		}
		in.DisplayName = &name
	}
	if in.Role != nil && *in.Role != RoleAdmin && *in.Role != RoleUser {
		return result, fmt.Errorf("%w：角色须为 admin 或 user", ErrInvalidInput)
	}
	err := s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		result = updateResult{}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wscyber:user-admin', 0))`); err != nil {
			return err
		}
		u, err := scanUserInfo(tx.QueryRowContext(ctx, userInfoSelect+` WHERE u.id = ? FOR UPDATE OF u`, id).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchUser
		}
		if err != nil {
			return err
		}
		self := actor.UserID != "" && actor.UserID == u.ID
		newRole, newDisabled := u.Role, u.Disabled
		if in.Role != nil {
			newRole = *in.Role
		}
		if in.Disabled != nil {
			newDisabled = *in.Disabled
		}
		if self && newDisabled && !u.Disabled {
			return ErrSelfDisable
		}
		if self && u.Role == RoleAdmin && newRole != RoleAdmin {
			return ErrSelfDemote
		}
		if u.Role == RoleAdmin && !u.Disabled && (newRole != RoleAdmin || newDisabled) {
			var others int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE role = 'admin' AND NOT disabled AND id <> ?`, u.ID).Scan(&others); err != nil {
				return err
			}
			if others == 0 {
				return ErrLastAdmin
			}
		}
		if newRole == RoleUser && u.TenantID == "" {
			return fmt.Errorf("%w：该管理员还没有个人工作区（重启 Hub 完成回填后再改）", ErrInvalidInput)
		}
		label := UserActorName(u.DisplayName, u.Username)
		kick := false
		if in.DisplayName != nil && *in.DisplayName != u.DisplayName {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET display_name = ?, updated_at = ? WHERE id = ?`, *in.DisplayName, formatTime(now), u.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tenants SET name = ?, updated_at = ? WHERE workspace_user_id = ?`, *in.DisplayName, formatTime(now), u.ID); err != nil {
				return err
			}
			if err := insertAudit(ctx, tx, &auditRow{Actor: actor, Action: "user.update", TargetKind: "user", TargetID: u.ID,
				Summary: fmt.Sprintf("修改显示名：%s → %s", label, UserActorName(*in.DisplayName, u.Username)),
				Detail:  map[string]any{"username": u.Username, "field": "display_name", "from": u.DisplayName, "to": *in.DisplayName}, At: now}); err != nil {
				return err
			}
			result.changed = true
		}
		if newRole != u.Role {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET role = ?, updated_at = ? WHERE id = ?`, newRole, formatTime(now), u.ID); err != nil {
				return err
			}
			if err := insertAudit(ctx, tx, &auditRow{Actor: actor, Action: "user.update", TargetKind: "user", TargetID: u.ID,
				Summary: fmt.Sprintf("修改角色：%s %s → %s", label, roleLabel(u.Role), roleLabel(newRole)),
				Detail:  map[string]any{"username": u.Username, "field": "role", "from": u.Role, "to": newRole}, At: now}); err != nil {
				return err
			}
			kick, result.changed = true, true
		}
		if newDisabled != u.Disabled {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled = ?, updated_at = ? WHERE id = ?`, newDisabled, formatTime(now), u.ID); err != nil {
				return err
			}
			action, summary := "user.enable", "启用用户："
			if newDisabled {
				action, summary = "user.disable", "停用用户："
				kick = true
			}
			if err := insertAudit(ctx, tx, &auditRow{Actor: actor, Action: action, TargetKind: "user", TargetID: u.ID,
				Summary: summary + label, Detail: map[string]any{"username": u.Username}, At: now}); err != nil {
				return err
			}
			result.changed = true
		}
		if kick {
			if result.removed, err = deleteUserSessionsTx(ctx, tx, u.ID, nil); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

// 临时口令字母表：去掉易混的 0/O、1/l/I。
const tempAlphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// TempPasswordLength 是临时口令长度（约 93 位熵）。
const TempPasswordLength = 16

// NewTempPassword 生成临时口令（只返回给管理员一次，库里只存哈希）。
func NewTempPassword() (string, error) {
	var b strings.Builder
	max := big.NewInt(int64(len(tempAlphabet)))
	for b.Len() < TempPasswordLength {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(tempAlphabet[n.Int64()])
	}
	return b.String(), nil
}

// ---- Service：管理操作（提交后清缓存、踢线） ----

// AdminCreateUser 新建用户并建其个人工作区（TENANCY §16.2）：password 为空时生成临时口令（第二个返回值，只返回这一次）；
// 新用户一律须首次登录后改口令。
func (s *Service) AdminCreateUser(ctx context.Context, username, displayName, role, password string, actor Actor) (UserInfo, string, error) {
	temp := ""
	if password == "" {
		var err error
		if temp, err = NewTempPassword(); err != nil {
			return UserInfo{}, "", err
		}
		password = temp
	}
	created, err := s.store.CreateUser(ctx, NewUser{Username: username, DisplayName: displayName, Role: role, Password: password, MustChangePassword: true}, actor, s.now())
	if err != nil {
		return UserInfo{}, "", err
	}
	info, err := s.store.GetUser(ctx, created.ID)
	return info, temp, err
}

// AdminUpdateUser 修改显示名/角色/停用（规则见 Store.updateUser）；提交后清该用户的会话缓存并断开被删会话的在线连接。
func (s *Service) AdminUpdateUser(ctx context.Context, id string, in UserUpdate, actor Actor) (UserInfo, error) {
	result, err := s.store.updateUser(ctx, id, in, actor, s.now())
	if err != nil {
		return UserInfo{}, err
	}
	s.revokeHashes(result.removed)
	if result.changed {
		s.forgetUser(id)
	}
	return s.store.GetUser(ctx, id)
}

// AdminResetPassword 重置口令：生成临时口令（只返回这一次）、须首次登录后改口令、删除其全部会话并断线。
func (s *Service) AdminResetPassword(ctx context.Context, id string, actor Actor) (UserInfo, string, error) {
	u, err := s.store.userByID(ctx, id)
	if err != nil {
		return UserInfo{}, "", err
	}
	if u == nil {
		return UserInfo{}, "", ErrNoSuchUser
	}
	temp, err := NewTempPassword()
	if err != nil {
		return UserInfo{}, "", err
	}
	hash, err := HashPassword(ctx, temp)
	if err != nil {
		return UserInfo{}, "", err
	}
	now := s.now()
	removed, err := s.store.updatePassword(ctx, u.ID, hash, true, nil, now, &auditRow{Actor: actor, Action: "user.reset_password", TargetKind: "user", TargetID: u.ID,
		Summary: "重置口令：" + UserActorName(u.DisplayName, u.Username), Detail: map[string]any{"username": u.Username, "must_change_password": true}, At: now})
	if err != nil {
		return UserInfo{}, "", err
	}
	s.revokeHashes(removed)
	s.forgetUser(u.ID)
	s.mu.Lock()
	s.mustPwd[u.ID] = true
	s.mu.Unlock()
	info, err := s.store.GetUser(ctx, u.ID)
	return info, temp, err
}

// ListUsers / GetUser 透传存储（webapi 管理列表用）。
func (s *Service) ListUsers(ctx context.Context) ([]UserInfo, error) { return s.store.ListUsers(ctx) }
func (s *Service) GetUser(ctx context.Context, id string) (UserInfo, error) {
	return s.store.GetUser(ctx, id)
}

// forgetUser 清掉该用户全部缓存会话（显示名/角色变化后下次请求重读）。
func (s *Service) forgetUser(userID string) {
	s.mu.Lock()
	for key, cached := range s.cache {
		if cached.row.UserID == userID {
			delete(s.cache, key)
		}
	}
	s.mu.Unlock()
}
