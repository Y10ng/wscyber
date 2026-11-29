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
	TenantID           string // 管理员为空
	Username           string
	DisplayName        string
	Role               string
	PasswordHash       string
	Disabled           bool
	MustChangePassword bool
	TenantArchived     bool
}

// Tenant 是租户。
type Tenant struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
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

func (s *Store) insertSession(ctx context.Context, hash []byte, userID string, now, expires, idle time.Time, audit *auditRow) error {
	return s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_sessions (token_hash, user_id, created_at, expires_at, idle_expires_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?)`,
			hash, userID, formatTime(now), formatTime(expires), formatTime(idle), formatTime(now)); err != nil {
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
	Username           string
	DisplayName        string
	Role               string
	TenantID           string
	Password           string
	MustChangePassword bool
}

// CreateUser 新建用户（口令按 §6.2 规则校验后哈希）；actor 为审计操作者。返回用户 ID。
func (s *Store) CreateUser(ctx context.Context, in NewUser, actor Actor, now time.Time) (string, error) {
	in.Username = NormalizeUsername(in.Username)
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.TenantID = strings.TrimSpace(in.TenantID)
	if err := ValidateUsername(in.Username); err != nil {
		return "", err
	}
	if in.DisplayName == "" {
		in.DisplayName = in.Username
	}
	if utf8.RuneCountInString(in.DisplayName) > 64 {
		return "", fmt.Errorf("%w：显示名不超过 64 字", ErrInvalidInput)
	}
	switch in.Role {
	case RoleAdmin:
		if in.TenantID != "" {
			return "", fmt.Errorf("%w：管理员不属于任何租户", ErrInvalidInput)
		}
	case RoleUser:
		if in.TenantID == "" {
			return "", fmt.Errorf("%w：普通用户必须指定租户", ErrInvalidInput)
		}
	default:
		return "", fmt.Errorf("%w：未知角色 %q", ErrInvalidInput, in.Role)
	}
	if err := CheckPasswordRule(in.Username, in.Password); err != nil {
		return "", err
	}
	hash, err := HashPassword(ctx, in.Password)
	if err != nil {
		return "", err
	}
	id := "u-" + randomHex(8)
	err = s.tx(ctx, false, func(ctx context.Context, tx bun.Tx) error {
		var tenant any
		if in.TenantID != "" {
			var archived bool
			if err := tx.QueryRowContext(ctx, `SELECT archived FROM tenants WHERE id = ?`, in.TenantID).Scan(&archived); errors.Is(err, sql.ErrNoRows) {
				return ErrNoSuchTenant
			} else if err != nil {
				return err
			}
			tenant = in.TenantID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, disabled, created_at, updated_at, must_change_password, password_changed_at)
VALUES (?, ?, ?, ?, ?, ?, false, ?, ?, ?, ?)`, id, tenant, in.Username, in.DisplayName, in.Role, hash, formatTime(now), formatTime(now), in.MustChangePassword, formatTime(now)); err != nil {
			if isUniqueViolation(err) {
				return ErrUsernameTaken
			}
			return err
		}
		if err := insertAudit(ctx, tx, &auditRow{Actor: actor, Action: "user.create", TargetKind: "user", TargetID: id, TenantID: "",
			Summary: fmt.Sprintf("新建%s：%s", roleLabel(in.Role), UserActorName(in.DisplayName, in.Username)),
			Detail:  map[string]any{"username": in.Username, "display_name": in.DisplayName, "role": in.Role, "tenant_id": in.TenantID, "must_change_password": in.MustChangePassword}, At: now}); err != nil {
			return err
		}
		if in.Role != RoleAdmin {
			return nil
		}
		// 首个管理员（TENANCY §15.7）：同事务把升级前的无主数据回填给最早的管理员（已回填过则跳过）。
		_, err := pgschema.BackfillOwners(ctx, tx, actorLabel(actor), now)
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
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

// CreateTenant 新建租户（管理接口 P7a 前由 CLI 使用）。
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

func (s *Store) tenants(ctx context.Context) ([]Tenant, error) {
	out := []Tenant{}
	err := s.tx(ctx, true, func(ctx context.Context, tx bun.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, name, archived FROM tenants ORDER BY (id <> 'default'), id COLLATE "C"`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t Tenant
			if err := rows.Scan(&t.ID, &t.Name, &t.Archived); err != nil {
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
		return tx.QueryRowContext(ctx, `SELECT id, name, archived FROM tenants WHERE id = ?`, id).Scan(&t.ID, &t.Name, &t.Archived)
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
