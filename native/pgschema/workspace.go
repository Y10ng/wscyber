package pgschema

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"
)

// 个人工作区（native/TENANCY.md §16，迁移 0013）：每个用户一个工作区（底层是一个租户，tenants.workspace_user_id＝该用户）。
// 供认证组件（建号、回填）与测试共用；所有函数都要求 tx 已设 system("") 身份（tenants/users 全可见、可写）。

// DefaultTenant 是 0001 种下的默认租户；0013 起它是最早的管理员的个人工作区（§16.1“现有数据”）。
const DefaultTenant = "default"

// WorkspaceBackfillAction 是工作区回填的审计动作（平台级）。
const WorkspaceBackfillAction = "workspace.backfill"

// workspaceIDMax 是租户 ID 的最大长度（认证组件 ValidateTenantID：2–32 位 [a-z0-9-]）。
const workspaceIDMax = 32

// WorkspaceBaseID 由用户名推出个人工作区的租户 ID：ws-<用户名>，用户名里租户 ID 不允许的字符（. _ @）换成 -、
// 连续的 - 合并，截到 32 位。重名时 NewWorkspaceTx 再加 -2、-3…
func WorkspaceBaseID(username string) string {
	var b strings.Builder
	b.WriteString("ws-")
	lastDash := true
	for _, r := range strings.ToLower(username) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
	}
	id := b.String()
	if len(id) > workspaceIDMax {
		id = id[:workspaceIDMax]
	}
	id = strings.TrimRight(id, "-")
	if id == "ws" {
		id = "ws-user"
	}
	return id
}

// NewWorkspaceTx 新建一个个人工作区租户（名称＝显示名，workspace_user_id 暂空——用户行插入后由 ClaimWorkspaceTx 认领；
// 普通用户的 tenant_id 不能为空，所以租户必须先于用户行存在）。返回租户 ID。
func NewWorkspaceTx(ctx context.Context, tx bun.IDB, username, name string, now time.Time) (string, error) {
	base := WorkspaceBaseID(username)
	at := now.UTC().Format("2006-01-02T15:04:05.000Z")
	for attempt := 1; attempt <= 50; attempt++ {
		id := base
		if attempt > 1 {
			suffix := fmt.Sprintf("-%d", attempt)
			if attempt == 50 {
				raw := make([]byte, 3)
				_, _ = rand.Read(raw)
				suffix = "-" + hex.EncodeToString(raw)
			}
			if len(id)+len(suffix) > workspaceIDMax {
				id = strings.TrimRight(id[:workspaceIDMax-len(suffix)], "-")
			}
			id += suffix
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at, archived, updated_at) VALUES (?, ?, ?, false, ?) ON CONFLICT (id) DO NOTHING`, id, name, at, at)
		if err != nil {
			return "", fmt.Errorf("新建个人工作区: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return id, nil
		}
	}
	return "", errors.New("新建个人工作区：租户 ID 无可用值")
}

// ClaimWorkspaceTx 把租户设为 userID 的个人工作区，名称改为 name（显示名）。
func ClaimWorkspaceTx(ctx context.Context, tx bun.IDB, tenantID, userID, name string, now time.Time) error {
	at := now.UTC().Format("2006-01-02T15:04:05.000Z")
	res, err := tx.ExecContext(ctx, `UPDATE tenants SET workspace_user_id = ?, name = ?, updated_at = ? WHERE id = ?`, userID, name, at, tenantID)
	if err != nil {
		return fmt.Errorf("认领个人工作区: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("认领个人工作区：租户 %q 不存在", tenantID)
	}
	return nil
}

// DefaultUnclaimedTx：default 租户存在且还不是任何人的个人工作区。
func DefaultUnclaimedTx(ctx context.Context, tx bun.IDB) (bool, error) {
	var unclaimed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tenants WHERE id = ? AND workspace_user_id IS NULL)`, DefaultTenant).Scan(&unclaimed)
	return unclaimed, err
}

// WorkspaceAssignment 是回填里的一项：用户 → 工作区。
type WorkspaceAssignment struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	TenantID string `json:"tenant_id"`
	Created  bool   `json:"created"` // true：新建的 ws-*；false：接手 default
}

// WorkspaceBackfill 是一次工作区回填的结果。
type WorkspaceBackfill struct {
	Done        bool // 本次有管理员被补上工作区
	Assignments []WorkspaceAssignment
}

// BackfillWorkspaces 给 0013 之前建的、还没有工作区的管理员（users.tenant_id IS NULL）补个人工作区（§16.1“现有数据”）：
// 按创建时间，最早的一个接手 default（default 尚无主时：改名为其显示名、设为其工作区，数据不动），其余各建 ws-<用户名>。
// 幂等：只处理 tenant_id 仍为 NULL 的管理员，处理完再调用什么都不做；有变动时登记一条平台级审计 workspace.backfill。
// 调用点与 BackfillOwners 相同：CLI/管理接口建号时同事务（先于新用户落库，保证“最早的管理员”拿到 default）、Hub 启动时。
func BackfillWorkspaces(ctx context.Context, tx bun.IDB, actorName string, now time.Time) (WorkspaceBackfill, error) {
	var result WorkspaceBackfill
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wscyber:workspace-backfill', 0))`); err != nil {
		return result, fmt.Errorf("回填工作区取锁: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, username, display_name FROM users WHERE role = 'admin' AND tenant_id IS NULL ORDER BY created_at COLLATE "C", id COLLATE "C"`)
	if err != nil {
		return result, err
	}
	type pending struct{ id, username, name string }
	var admins []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.username, &p.name); err != nil {
			rows.Close()
			return result, err
		}
		admins = append(admins, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, err
	}
	if len(admins) == 0 {
		return result, nil
	}
	at := now.UTC().Format("2006-01-02T15:04:05.000Z")
	for _, admin := range admins {
		unclaimed, err := DefaultUnclaimedTx(ctx, tx)
		if err != nil {
			return WorkspaceBackfill{}, err
		}
		item := WorkspaceAssignment{UserID: admin.id, Username: admin.username, TenantID: DefaultTenant}
		if !unclaimed {
			if item.TenantID, err = NewWorkspaceTx(ctx, tx, admin.username, admin.name, now); err != nil {
				return WorkspaceBackfill{}, err
			}
			item.Created = true
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET tenant_id = ?, updated_at = ? WHERE id = ?`, item.TenantID, at, admin.id); err != nil {
			return WorkspaceBackfill{}, fmt.Errorf("回填管理员工作区: %w", err)
		}
		if err := ClaimWorkspaceTx(ctx, tx, item.TenantID, admin.id, admin.name, now); err != nil {
			return WorkspaceBackfill{}, err
		}
		result.Assignments = append(result.Assignments, item)
	}
	result.Done = true
	detail, err := json.Marshal(map[string]any{"assignments": result.Assignments})
	if err != nil {
		return WorkspaceBackfill{}, err
	}
	parts := make([]string, 0, len(result.Assignments))
	for _, item := range result.Assignments {
		parts = append(parts, item.Username+"→"+item.TenantID)
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	id := "au_" + now.UTC().Format("20060102T150405.000000000") + "_" + hex.EncodeToString(suffix)
	if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json, tenant_id, actor_user_id, actor_name)
VALUES (?, ?, 'system', ?, 'user', ?, '', '', ?, ?, NULL, '', ?)`,
		id, at, WorkspaceBackfillAction, result.Assignments[0].UserID, "管理员个人工作区："+strings.Join(parts, "，"), string(detail), actorName); err != nil {
		return WorkspaceBackfill{}, fmt.Errorf("登记工作区回填审计: %w", err)
	}
	return result, nil
}
