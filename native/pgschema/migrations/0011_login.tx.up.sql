-- 0011（P6a 登录，native/TENANCY.md §2.2、§2.3、§6）：只增。
-- 身份表新列：口令强制修改、口令修改时间、最近登录；登录会话的管理员当前租户与空闲期限；
-- 审计操作者（用户 ID 与写入时快照的展示名）；租户 updated_at（P7a 管理接口用，按 §2.3 并入本迁移）。
-- 不改任何既有数据（登录会话表此前从未写入）。

ALTER TABLE users
    ADD COLUMN must_change_password boolean NOT NULL DEFAULT false,
    ADD COLUMN password_changed_at text NOT NULL DEFAULT '',
    ADD COLUMN last_login_at text NOT NULL DEFAULT '';

-- active_tenant_id：仅管理员会话使用，NULL＝全部租户视图（§6.5）。
-- idle_expires_at：空闲期限（§6.2）；NOT NULL，默认空串（空串视为已过期，认证组件写入时总是显式给值）。
ALTER TABLE user_sessions
    ADD COLUMN active_tenant_id text REFERENCES tenants (id),
    ADD COLUMN idle_expires_at text NOT NULL DEFAULT '';
CREATE INDEX user_sessions_active_tenant ON user_sessions (active_tenant_id);

ALTER TABLE tenants
    ADD COLUMN updated_at text NOT NULL DEFAULT '';

-- 审计操作者（§8）：人用操作记用户 ID 与“显示名（用户名）”快照；系统写入为固定文案（计划任务/自动验证/访问密钥/命令行…），用户 ID 为空。
ALTER TABLE webapi_audit_events
    ADD COLUMN actor_user_id text NOT NULL DEFAULT '',
    ADD COLUMN actor_name text NOT NULL DEFAULT '';
