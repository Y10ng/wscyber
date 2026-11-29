package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	"wscyber/native/pgschema"
)

// Store 是认证组件的数据访问（tenants/users/user_sessions 与审计追加）。每个事务以 system("")
// 身份执行（TENANCY §2.1：user_sessions 仅 system 可见；登录、会话校验、踢下线都以 system("") 执行）。
type Store struct {
	db *bun.DB
}

// NewStore 包装一个连接池（调用方负责关闭）。
func NewStore(db *bun.DB) *Store { return &Store{db: db} }

// DB 返回底层连接池。
func (s *Store) DB() *bun.DB { return s.db }

// timeLayout 是定宽 UTC 毫秒（字符串序即时间序，与 webapi notifyTime 同）。
const timeLayout = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(value string) time.Time {
	t, err := time.Parse(timeLayout, value)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *Store) tx(ctx context.Context, readOnly bool, fn func(ctx context.Context, tx bun.Tx) error) error {
	return s.db.RunInTx(ctx, &sql.TxOptions{ReadOnly: readOnly}, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.role', 'system', true), set_config('app.tenant_id', '', true), set_config('app.user_id', '', true), set_config('app.owner_user_id', '', true)`); err != nil {
			return fmt.Errorf("设置认证存储身份: %w", err)
		}
		return fn(ctx, tx)
	})
}

// 角色。
const (
	RoleAdmin  = "admin"
	RoleUser   = "user"
	RoleSystem = "system" // 访问密钥、后台、命令行（不是 users.role 的取值）
)

// User 是用户行（不含口令哈希以外的敏感信息）。
type User struct {
	ID                 string
	TenantID           string // 个人工作区（0013 起管理员也有；仅 0013 之前建、尚未回填的管理员为空）
	Username           string
	DisplayName        string
	Role               string
	PasswordHash       string
	Disabled           bool
	MustChangePassword bool
	TenantArchived     bool
}

// Tenant 是租户（界面上叫“工作区”，TENANCY §16）。
type Tenant struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
	// OwnerUser 是个人工作区的主人（tenants.workspace_user_id）；null＝不是个人工作区（CLI tenant add 建的运维/演示租户）。
	OwnerUser *TenantOwner `json:"owner_user"`
	// Mine：这是当前登录用户自己的工作区（users.tenant_id）。
	Mine bool `json:"mine"`
}

// TenantOwner 是工作区主人（界面用显示名代替租户名）。
type TenantOwner struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Disabled    bool   `json:"disabled"`
}

// sessionRow 是登录会话与其用户的联合视图。
type sessionRow struct {
	UserID         string
	ActiveTenantID string
	ActiveName     string
	ExpiresAt      time.Time
	IdleExpiresAt  time.Time
	LastSeenAt     time.Time
	Username       string
	DisplayName    string
	Role           string
	UserTenantID   string
	UserTenantName string
	Disabled       bool
	MustChange     bool
	TenantArchived bool
}

// 错误。
var (
	ErrUsernameTaken = errors.New("username_taken")
	ErrTenantTaken   = errors.New("tenant_taken")
	ErrNoSuchTenant  = errors.New("tenant_not_found")
	ErrNoSuchUser    = errors.New("user_not_found")
	ErrInvalidInput  = errors.New("invalid_input")
)

var (
	usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._@-]{1,63}$`)
	tenantIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)
)

// NormalizeUsername 去空白并转小写（用户名不区分大小写）。
func NormalizeUsername(username string) string { return strings.ToLower(strings.TrimSpace(username)) }

// ValidateUsername：2–64 位小写字母数字与 . _ @ -，字母数字开头。
func ValidateUsername(username string) error {
	if !usernamePattern.MatchString(username) {
		return fmt.Errorf("%w：用户名须为 2–64 位小写字母、数字或 . _ @ -，以字母或数字开头", ErrInvalidInput)
	}
	return nil
}

// ValidateTenantID：小写字母数字与 -，2–32 位（TENANCY §7.3）。
func ValidateTenantID(id string) error {
	if !tenantIDPattern.MatchString(id) {
		return fmt.Errorf("%w：租户 ID 须为 2–32 位小写字母、数字或 -，以字母或数字开头", ErrInvalidInput)
	}
	return nil
}

func randomHex(n int) string {
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *Store) userByName(ctx context.Context, username string) (*User, error) {
	var u User
	var tenant sql.NullString
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT u.id, u.tenant_id, u.username, u.display_name, u.role, u.password_hash, u.disabled, u.must_change_password, COALESCE(t.archived, false)
FROM users u LEFT JOIN tenants t ON t.id = u.tenant_id WHERE u.username = ?`, username).
			Scan(&u.ID, &tenant, &u.Username, &u.DisplayName, &u.Role, &u.PasswordHash, &u.Disabled, &u.MustChangePassword, &u.TenantArchived)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.TenantID = tenant.String
	return &u, nil
}

func (s *Store) userByID(ctx context.Context, id string) (*User, error) {
	var username string
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, id).Scan(&username)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.userByName(ctx, username)
}

func (s *Store) lookupSession(ctx context.Context, hash []byte) (*sessionRow, error) {
	var row sessionRow
	var active, userTenant sql.NullString
	var expires, idle, seen string
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT s.user_id, s.active_tenant_id, COALESCE(a.name, ''), s.expires_at, s.idle_expires_at, s.last_seen_at,
       u.username, u.display_name, u.role, u.tenant_id, COALESCE(t.name, ''), u.disabled, u.must_change_password, COALESCE(t.archived, false)
FROM user_sessions s JOIN users u ON u.id = s.user_id
LEFT JOIN tenants t ON t.id = u.tenant_id LEFT JOIN tenants a ON a.id = s.active_tenant_id
WHERE s.token_hash = ?`, hash).Scan(&row.UserID, &active, &row.ActiveName, &expires, &idle, &seen,
			&row.Username, &row.DisplayName, &row.Role, &userTenant, &row.UserTenantName, &row.Disabled, &row.MustChange, &row.TenantArchived)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.ActiveTenantID, row.UserTenantID = active.String, userTenant.String
	row.ExpiresAt, row.IdleExpiresAt, row.LastSeenAt = parseTime(expires), parseTime(idle), parseTime(seen)
	return &row, nil
}

// insertSession 建登录会话；activeTenant 是管理员会话的初始工作区（TENANCY §16：默认进自己的工作区；"" ＝全部用户），
// 普通用户传 ""（身份按 users.tenant_id）。
func (s *Store) insertSession(ctx context.Context, hash []byte, userID, activeTenant string, now, expires, idle time.Time, audit *auditRow) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		var active any
		if activeTenant != "" {
			active = activeTenant
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_sessions (token_hash, user_id, created_at, expires_at, idle_expires_at, last_seen_at, active_tenant_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			hash, userID, formatTime(now), formatTime(expires), formatTime(idle), formatTime(now), active); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, formatTime(now), userID); err != nil {
			return err
		}
		return insertAudit(ctx, tx, audit)
	})
}

func (s *Store) deleteSession(ctx context.Context, hash []byte, audit *auditRow) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE token_hash = ?`, hash); err != nil {
			return err
		}
		return insertAudit(ctx, tx, audit)
	})
}

func (s *Store) touchSession(ctx context.Context, hash []byte, now, idle time.Time) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE user_sessions SET idle_expires_at = ?, last_seen_at = ? WHERE token_hash = ?`, formatTime(idle), formatTime(now), hash)
		return err
	})
}

// touchSessions 续期仍有在线连接、且上次续期早于 before 的会话（Sweep 用，写放大受控）。
func (s *Store) touchSessions(ctx context.Context, hashes [][]byte, now, idle, before time.Time) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE user_sessions SET idle_expires_at = ?, last_seen_at = ? WHERE token_hash IN (?) AND last_seen_at < ? AND idle_expires_at > ? AND expires_at > ?`,
			formatTime(idle), formatTime(now), bun.In(hashes), formatTime(before), formatTime(now), formatTime(now))
		return err
	})
}

func (s *Store) setActiveTenant(ctx context.Context, hash []byte, tenantID string) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		var value any
		if tenantID != "" {
			value = tenantID
		}
		_, err := tx.ExecContext(ctx, `UPDATE user_sessions SET active_tenant_id = ? WHERE token_hash = ?`, value, hash)
		return err
	})
}

// deleteUserSessions 删除用户全部会话（except 非空时保留该会话），返回被删会话的哈希。
func deleteUserSessionsTx(ctx context.Context, tx bun.Tx, userID string, except []byte) ([][]byte, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM user_sessions WHERE user_id = ? AND token_hash <> ? RETURNING token_hash`, userID, nonNil(except))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var hash []byte
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out = append(out, hash)
	}
	return out, rows.Err()
}

func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// updatePassword 写新哈希、清强制修改标记（mustChange 指定新值），删除该用户除 keep 外的全部会话。
func (s *Store) updatePassword(ctx context.Context, userID, hash string, mustChange bool, keep []byte, now time.Time, audit *auditRow) ([][]byte, error) {
	var removed [][]byte
	err := s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change_password = ?, password_changed_at = ?, updated_at = ? WHERE id = ?`,
			hash, mustChange, formatTime(now), formatTime(now), userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNoSuchUser
		}
		if removed, err = deleteUserSessionsTx(ctx, tx, userID, keep); err != nil {
			return err
		}
		return insertAudit(ctx, tx, audit)
	})
	return removed, err
}

// setDisabled 改停用位；停用时同事务删除该用户全部会话（TENANCY §6.2“禁用即踢”）。
func (s *Store) setDisabled(ctx context.Context, userID string, disabled bool, now time.Time, audit *auditRow) ([][]byte, error) {
	var removed [][]byte
	err := s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE users SET disabled = ?, updated_at = ? WHERE id = ?`, disabled, formatTime(now), userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNoSuchUser
		}
		if disabled {
			if removed, err = deleteUserSessionsTx(ctx, tx, userID, nil); err != nil {
				return err
			}
		}
		return insertAudit(ctx, tx, audit)
	})
	return removed, err
}

// NewUser 是新建用户的输入。
type NewUser struct {
	Username    string
	DisplayName string
	Role        string
	// TenantID 为空＝同事务新建个人工作区 ws-<用户名>（TENANCY §16.1；首个管理员接手 default）；
	// 非空＝放进已有租户（只给 CLI 运维/演示用，管理接口不提供）。
	TenantID           string
	Password           string
	MustChangePassword bool
}

// CreatedUser 是新建结果。
type CreatedUser struct {
	ID       string
	TenantID string // 用户的工作区
	// WorkspaceCreated：本次新建了 ws-* 工作区；Claimed default 时为 false 且 DefaultClaimed 为 true。
	WorkspaceCreated bool
	DefaultClaimed   bool
}

// normalizeNewUser 校验并规范输入（不含口令哈希）。
func normalizeNewUser(in NewUser) (NewUser, error) {
	in.Username = NormalizeUsername(in.Username)
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.TenantID = strings.TrimSpace(in.TenantID)
	if err := ValidateUsername(in.Username); err != nil {
		return in, err
	}
	if in.DisplayName == "" {
		in.DisplayName = in.Username
	}
	if err := validateDisplayName(in.DisplayName); err != nil {
		return in, err
	}
	if in.Role != RoleAdmin && in.Role != RoleUser {
		return in, fmt.Errorf("%w：角色须为 admin 或 user", ErrInvalidInput)
	}
	if err := CheckPasswordRule(in.Username, in.Password); err != nil {
		return in, err
	}
	return in, nil
}

func validateDisplayName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return fmt.Errorf("%w：显示名须为 1–64 字", ErrInvalidInput)
	}
	return nil
}

// CreateUser 新建用户（口令按 §6.2 规则校验后哈希）并同事务建其个人工作区（TENANCY §16.1）；actor 为审计操作者。
//
// 工作区：in.TenantID 非空 → 放进该已有租户（CLI 运维/演示）；否则先给 0013 之前的管理员补工作区（BackfillWorkspaces，
// 保证“最早的管理员”拿到 default），再：新用户是第一个管理员且 default 无主 → 接手 default（改名为其显示名、数据不动）；
// 其余一律新建 ws-<用户名>（名称＝显示名）。
func (s *Store) CreateUser(ctx context.Context, in NewUser, actor Actor, now time.Time) (CreatedUser, error) {
	in, err := normalizeNewUser(in)
	if err != nil {
		return CreatedUser{}, err
	}
	hash, err := HashPassword(ctx, in.Password)
	if err != nil {
		return CreatedUser{}, err
	}
	out := CreatedUser{ID: "u-" + randomHex(8)}
	err = s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		out = CreatedUser{ID: out.ID}
		label := actorLabel(actor)
		if _, err := pgschema.BackfillWorkspaces(ctx, tx, label, now); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE username = ?)`, in.Username).Scan(&taken); err != nil {
			return err
		} else if taken {
			return ErrUsernameTaken
		}
		switch {
		case in.TenantID != "":
			var archived bool
			if err := tx.QueryRowContext(ctx, `SELECT archived FROM tenants WHERE id = ?`, in.TenantID).Scan(&archived); errors.Is(err, sql.ErrNoRows) {
				return ErrNoSuchTenant
			} else if err != nil {
				return err
			}
			out.TenantID = in.TenantID
		default:
			claim := false
			if in.Role == RoleAdmin {
				var admins int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE role = 'admin'`).Scan(&admins); err != nil {
					return err
				}
				unclaimed, err := pgschema.DefaultUnclaimedTx(ctx, tx)
				if err != nil {
					return err
				}
				claim = admins == 0 && unclaimed
			}
			if claim {
				out.TenantID, out.DefaultClaimed = pgschema.DefaultTenant, true
			} else {
				if out.TenantID, err = pgschema.NewWorkspaceTx(ctx, tx, in.Username, in.DisplayName, now); err != nil {
					return err
				}
				out.WorkspaceCreated = true
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, disabled, created_at, updated_at, must_change_password, password_changed_at)
VALUES (?, ?, ?, ?, ?, ?, false, ?, ?, ?, ?)`, out.ID, out.TenantID, in.Username, in.DisplayName, in.Role, hash, formatTime(now), formatTime(now), in.MustChangePassword, formatTime(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrUsernameTaken
			}
			return err
		}
		if out.WorkspaceCreated || out.DefaultClaimed {
			if err := pgschema.ClaimWorkspaceTx(ctx, tx, out.TenantID, out.ID, in.DisplayName, now); err != nil {
				return err
			}
		}
		if err := insertAudit(ctx, tx, &auditRow{Actor: actor, Action: "user.create", TargetKind: "user", TargetID: out.ID, TenantID: "",
			Summary: fmt.Sprintf("新建%s：%s", roleLabel(in.Role), UserActorName(in.DisplayName, in.Username)),
			Detail: map[string]any{"username": in.Username, "display_name": in.DisplayName, "role": in.Role, "tenant_id": out.TenantID,
				"workspace_created": out.WorkspaceCreated, "default_claimed": out.DefaultClaimed, "must_change_password": in.MustChangePassword}, At: now}); err != nil {
			return err
		}
		if in.Role != RoleAdmin {
			return nil
		}
		// 首个管理员（TENANCY §15.7）：同事务把升级前的无主数据回填给最早的管理员（已回填过则跳过）。
		_, err := pgschema.BackfillOwners(ctx, tx, label, now)
		return err
	})
	if err != nil {
		return CreatedUser{}, err
	}
	return out, nil
}

// BackfillOwners 在 Hub 启动时执行一次所有者回填（TENANCY §15.7：0012 应用时已有管理员的库，如预览）；
// 没有管理员或已回填过时什么都不做。
func (s *Store) BackfillOwners(ctx context.Context, now time.Time) (pgschema.OwnerBackfill, error) {
	var result pgschema.OwnerBackfill
	err := s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		var err error
		result, err = pgschema.BackfillOwners(ctx, tx, ActorNameSystem, now)
		return err
	})
	return result, err
}

// BackfillWorkspaces 在 Hub 启动时给 0013 之前建的管理员补个人工作区（最早的接手 default，其余新建；幂等）。
func (s *Store) BackfillWorkspaces(ctx context.Context, now time.Time) (pgschema.WorkspaceBackfill, error) {
	var result pgschema.WorkspaceBackfill
	err := s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		var err error
		result, err = pgschema.BackfillWorkspaces(ctx, tx, ActorNameSystem, now)
		return err
	})
	return result, err
}

func actorLabel(actor Actor) string {
	if actor.Name != "" {
		return actor.Name
	}
	return ActorNameSystem
}

func roleLabel(role string) string {
	if role == RoleAdmin {
		return "管理员"
	}
	return "用户"
}

// CreateTenant 新建租户（CLI tenant add，运维/演示用；个人工作区由建用户自动建，TENANCY §16.2 不对外提供租户接口）。
// 0013 起名称不再唯一（个人工作区名称＝显示名）。
func (s *Store) CreateTenant(ctx context.Context, id, name string, actor Actor, now time.Time) error {
	id, name = strings.TrimSpace(id), strings.TrimSpace(name)
	if err := ValidateTenantID(id); err != nil {
		return err
	}
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return fmt.Errorf("%w：租户名称须为 1–64 字", ErrInvalidInput)
	}
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at, archived, updated_at) VALUES (?, ?, ?, false, ?)`, id, name, formatTime(now), formatTime(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrTenantTaken
			}
			return err
		}
		return insertAudit(ctx, tx, &auditRow{Actor: actor, Action: "tenant.create", TargetKind: "tenant", TargetID: id,
			Summary: "新建租户：" + name, Detail: map[string]any{"id": id, "name": name}, At: now})
	})
}

const tenantSelect = `SELECT t.id, t.name, t.archived, o.id, o.username, o.display_name, COALESCE(o.disabled, false)
FROM tenants t LEFT JOIN users o ON o.id = t.workspace_user_id`

func scanTenant(scan func(dest ...any) error) (Tenant, error) {
	var t Tenant
	var ownerID, ownerName, ownerDisplay sql.NullString
	var ownerDisabled bool
	if err := scan(&t.ID, &t.Name, &t.Archived, &ownerID, &ownerName, &ownerDisplay, &ownerDisabled); err != nil {
		return t, err
	}
	if ownerID.Valid {
		t.OwnerUser = &TenantOwner{ID: ownerID.String, Username: ownerName.String, DisplayName: ownerDisplay.String, Disabled: ownerDisabled}
	}
	return t, nil
}

// tenants 列出全部工作区：default 在前，其余按主人显示名（无主按名称）、ID。
func (s *Store) tenants(ctx context.Context) ([]Tenant, error) {
	out := []Tenant{}
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		rows, err := tx.QueryContext(ctx, tenantSelect+` ORDER BY (t.id <> 'default'), COALESCE(o.display_name, t.name), t.id COLLATE "C"`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanTenant(rows.Scan)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) tenant(ctx context.Context, id string) (*Tenant, error) {
	var t Tenant
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		var err error
		t, err = scanTenant(tx.QueryRowContext(ctx, tenantSelect+` WHERE t.id = ?`, id).Scan)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// liveSessions 返回 hashes 中仍有效（存在、未过期、用户未停用、普通用户租户未归档）的会话哈希（十六进制）。
func (s *Store) liveSessions(ctx context.Context, hashes [][]byte, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	if len(hashes) == 0 {
		return out, nil
	}
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.token_hash FROM user_sessions s JOIN users u ON u.id = s.user_id LEFT JOIN tenants t ON t.id = u.tenant_id
WHERE s.token_hash IN (?) AND NOT u.disabled AND NOT COALESCE(t.archived, false) AND s.expires_at > ? AND s.idle_expires_at > ?`,
			bun.In(hashes), formatTime(now), formatTime(now))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var hash []byte
			if err := rows.Scan(&hash); err != nil {
				return err
			}
			out[hex.EncodeToString(hash)] = true
		}
		return rows.Err()
	})
	return out, err
}

// deleteExpired 清理过期登录会话（TENANCY §5，每小时一次）。
func (s *Store) deleteExpired(ctx context.Context, now time.Time) (int64, error) {
	var n int64
	err := s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE expires_at < ? OR idle_expires_at < ?`, formatTime(now), formatTime(now))
		if err == nil {
			n, _ = res.RowsAffected()
		}
		return err
	})
	return n, err
}

// ---- 审计追加（表属 webapi，见 native/AUDIT.md；本组件只追加 auth.*/user.*/tenant.* 行） ----

type auditRow struct {
	Actor      Actor
	Action     string
	TargetKind string
	TargetID   string
	TenantID   string // 空＝平台级（NULL）
	Summary    string
	Detail     map[string]any
	At         time.Time
}

func insertAudit(ctx context.Context, tx bun.Tx, row *auditRow) error {
	if row == nil {
		return nil
	}
	detail := row.Detail
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	at := row.At
	if at.IsZero() {
		at = time.Now()
	}
	actor := row.Actor
	if actor.Kind == "" {
		actor.Kind = ActorKindSystem
	}
	var tenant any
	if row.TenantID != "" {
		tenant = row.TenantID
	}
	id := "au_" + at.UTC().Format("20060102T150405.000000000") + "_" + randomHex(4)
	_, err = tx.ExecContext(ctx, `INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json, tenant_id, actor_user_id, actor_name)
VALUES (?, ?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		id, formatTime(at), actor.Kind, row.Action, row.TargetKind, row.TargetID, row.Summary, string(raw), tenant, actor.UserID, actor.Name)
	return err
}

// appendAudit 单独追加一条（失败返回错误，调用方只记日志）。
func (s *Store) appendAudit(ctx context.Context, row *auditRow) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error { return insertAudit(ctx, tx, row) })
}

// ---- CLI 用的按用户名操作 ----

// SetPasswordByName 应急改口令（CLI）：删除其全部会话。返回被删会话哈希。
func (s *Store) SetPasswordByName(ctx context.Context, username, password string, mustChange bool, actor Actor, now time.Time) ([][]byte, error) {
	u, err := s.userByName(ctx, NormalizeUsername(username))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrNoSuchUser
	}
	if err := CheckPasswordRule(u.Username, password); err != nil {
		return nil, err
	}
	hash, err := HashPassword(ctx, password)
	if err != nil {
		return nil, err
	}
	return s.updatePassword(ctx, u.ID, hash, mustChange, nil, now, &auditRow{Actor: actor, Action: "user.reset_password", TargetKind: "user", TargetID: u.ID,
		TenantID: u.TenantID, Summary: "重置口令：" + UserActorName(u.DisplayName, u.Username), Detail: map[string]any{"username": u.Username, "must_change_password": mustChange}, At: now})
}

// SetDisabledByName 停用/启用（CLI）；停用时删除其全部会话。
func (s *Store) SetDisabledByName(ctx context.Context, username string, disabled bool, actor Actor, now time.Time) ([][]byte, error) {
	u, err := s.userByName(ctx, NormalizeUsername(username))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, ErrNoSuchUser
	}
	action, label := "user.enable", "启用用户："
	if disabled {
		action, label = "user.disable", "停用用户："
	}
	return s.setDisabled(ctx, u.ID, disabled, now, &auditRow{Actor: actor, Action: action, TargetKind: "user", TargetID: u.ID, TenantID: u.TenantID,
		Summary: label + UserActorName(u.DisplayName, u.Username), Detail: map[string]any{"username": u.Username}, At: now})
}
