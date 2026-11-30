package pgschema

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"
)

// 用户内隔离（native/TENANCY.md §15，迁移 0012）的数据层约定，供 webapi、认证组件与测试共用。

// SharedTables 是“租户共享”的业务表（§15.1）：没有 owner_user_id 列，本租户成员共用。
// 其余每张业务表都必须有 owner_user_id（pgschema 一致性测试：新加的表两边都不在即失败）。
var SharedTables = []string{
	"webapi_counters",
	"webapi_notify_settings",
	"webapi_notify_ops_settings",
	"webapi_vuln_sla",
	"webapi_proxies",
	"webapi_egress_settings",
	"webapi_approval_builtin_state",
	"webapi_judge_settings",
}

// UserTables 是按用户/平台的表（迁移 0014，TENANCY §13.3）：不带 tenant_id，属于用户（个人模型档、当前档）或平台
// （平台默认档）。不参与租户/所有者一致性检查与所有者回填（webapi_model_profiles 的 owner_user_id 是 NOT NULL 的“档的主人”，
// 不是业务数据所有者语义）。
var UserTables = []string{"webapi_model_profiles", "webapi_user_models", "webapi_platform_model"}

// sharedAuditActions：租户共享设置的审计动作（前缀以 "." 结尾时按前缀匹配）。这些事件不涉及任务/资产时
// owner_user_id 写 ”（本租户成员都可见，§15.2、Q18）；审批规则只有“本租户范围”（不带任务/资产）的才共享。
var sharedAuditActions = []string{"proxy.", "notify.settings", "notify.test", "vuln.sla", "judge.", "approval_rule."}

// IsSharedAuditEvent 判断一条审计是否为租户共享设置事件（owner_user_id 应写 ”）。
func IsSharedAuditEvent(action, taskID, assetID string) bool {
	if taskID != "" || assetID != "" {
		return false
	}
	for _, shared := range sharedAuditActions {
		if action == shared || strings.HasSuffix(shared, ".") && strings.HasPrefix(action, shared) {
			return true
		}
	}
	return false
}

// sharedAuditSQL 是 IsSharedAuditEvent 的 SQL 形式（回填用）。
func sharedAuditSQL() string {
	var parts []string
	for _, shared := range sharedAuditActions {
		if strings.HasSuffix(shared, ".") {
			parts = append(parts, "action LIKE '"+shared+"%'")
		} else {
			parts = append(parts, "action = '"+shared+"'")
		}
	}
	return "(task_id = '' AND asset_id = '' AND (" + strings.Join(parts, " OR ") + "))"
}

// SharedNotificationKinds：不属于任何对象的通知（周报），owner_user_id 写 ”。
var SharedNotificationKinds = []string{"weekly_digest"}

// OwnerBackfillAction 是回填审计动作；其存在即“已回填过”的标记（只做一次）。
const OwnerBackfillAction = "owner.backfill"

// OwnerBackfill 是一次回填的结果。
type OwnerBackfill struct {
	Done    bool             // 本次执行了回填（false：已回填过或还没有管理员）
	OwnerID string           // 回填给的管理员（最早创建的管理员）
	Rows    map[string]int64 // 表 → 回填行数（0 行的表不列）
}

// BackfillOwners 把升级前（0012 之前）的无主数据回填给最早创建的管理员（§15.7）：
// 每张有 owner_user_id 的表 UPDATE … WHERE owner_user_id IS NULL；共享语义的行（本租户范围审批规则、
// 周报通知及其运营载荷、租户共享设置的审计）写 ”。只执行一次：已有 owner.backfill 审计即跳过；还没有
// 管理员也跳过（建第一个管理员时再做）。
//
// tx 必须已设 system("") 身份（app.role=system、不设租户）；调用方负责事务（CLI 建管理员与插用户同事务）。
// actorName 是审计操作者文案（“命令行”/“系统”）。
func BackfillOwners(ctx context.Context, tx bun.IDB, actorName string, now time.Time) (OwnerBackfill, error) {
	var result OwnerBackfill
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wscyber:owner-backfill', 0))`); err != nil {
		return result, fmt.Errorf("回填所有者取锁: %w", err)
	}
	var done bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM webapi_audit_events WHERE action = ?)`, OwnerBackfillAction).Scan(&done); err != nil {
		return result, err
	}
	if done {
		return result, nil
	}
	var adminID, adminName, adminUser string
	err := tx.QueryRowContext(ctx, `SELECT id, display_name, username FROM users WHERE role = 'admin' ORDER BY created_at COLLATE "C", id COLLATE "C" LIMIT 1`).
		Scan(&adminID, &adminName, &adminUser)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	tables, err := OwnedTables(ctx, tx)
	if err != nil {
		return result, err
	}
	result = OwnerBackfill{Done: true, OwnerID: adminID, Rows: map[string]int64{}}
	exec := func(table, query string, args ...any) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("回填 %s: %w", table, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			result.Rows[table] += n
		}
		return nil
	}
	for _, table := range tables {
		var err error
		switch table {
		case "webapi_approval_rules":
			err = exec(table, `UPDATE webapi_approval_rules SET owner_user_id = CASE WHEN scope = 'global' OR scope_id = '' THEN '' ELSE ? END WHERE owner_user_id IS NULL`, adminID)
		case "webapi_notifications":
			err = exec(table, `UPDATE webapi_notifications SET owner_user_id = CASE WHEN task_id = '' AND kind IN (?) THEN '' ELSE ? END WHERE owner_user_id IS NULL`, bun.In(SharedNotificationKinds), adminID)
		case "webapi_notification_ops":
			continue // 随父通知，见下
		case "webapi_audit_events":
			err = exec(table, `UPDATE webapi_audit_events SET owner_user_id = CASE WHEN `+sharedAuditSQL()+` THEN '' ELSE ? END WHERE owner_user_id IS NULL`, adminID)
		default:
			err = exec(table, `UPDATE ? SET owner_user_id = ? WHERE owner_user_id IS NULL`, bun.Ident(table), adminID)
		}
		if err != nil {
			return OwnerBackfill{}, err
		}
	}
	if err := exec("webapi_notification_ops", `UPDATE webapi_notification_ops AS o SET owner_user_id = COALESCE(n.owner_user_id, ?)
FROM webapi_notifications AS n WHERE n.id = o.notification_id AND o.owner_user_id IS NULL`, adminID); err != nil {
		return OwnerBackfill{}, err
	}
	if err := exec("webapi_notification_ops", `UPDATE webapi_notification_ops SET owner_user_id = ? WHERE owner_user_id IS NULL`, adminID); err != nil {
		return OwnerBackfill{}, err
	}
	var total int64
	for _, n := range result.Rows {
		total += n
	}
	detail, err := json.Marshal(map[string]any{"owner_user_id": adminID, "rows": result.Rows, "total": total})
	if err != nil {
		return OwnerBackfill{}, err
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	id := "au_" + now.UTC().Format("20060102T150405.000000000") + "_" + hex.EncodeToString(suffix)
	label := adminName + "（" + adminUser + "）"
	if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_audit_events (id, at, actor, action, target_kind, target_id, task_id, asset_id, summary, detail_json, tenant_id, actor_user_id, actor_name, owner_user_id)
VALUES (?, ?, 'system', ?, 'user', ?, '', '', ?, ?, NULL, '', ?, ?)`,
		id, now.UTC().Format("2006-01-02T15:04:05.000Z"), OwnerBackfillAction, adminID,
		fmt.Sprintf("升级前的数据（%d 行）归属首个管理员 %s", total, label), string(detail), actorName, adminID); err != nil {
		return OwnerBackfill{}, fmt.Errorf("登记回填审计: %w", err)
	}
	return result, nil
}

// OwnedTables 列出 public 下有 owner_user_id 列的业务表（按名字排序；UserTables 除外）。
func OwnedTables(ctx context.Context, db bun.IDB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.relname::text FROM pg_attribute AS a JOIN pg_class AS c ON c.oid = a.attrelid
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND a.attname = 'owner_user_id' AND a.attnum > 0 AND NOT a.attisdropped
  AND c.relname::text NOT IN (?)
ORDER BY c.relname`, bun.In(UserTables))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
