-- 0013（P7a 个人工作区，native/TENANCY.md §16、§14.5）：只改身份表，不改业务表与数据。
-- 每个用户建号即得一个个人工作区（底层就是一个租户）；管理员也有自己的工作区（users.tenant_id），
-- 同时保留切到“全部用户”（active_tenant_id NULL）与他人工作区的能力。
--
-- 1. tenants.workspace_user_id：该工作区属于哪个用户（NULL＝不是个人工作区：CLI tenant add 建的运维/演示租户，
--    或尚未回填的 default）。一个用户至多一个个人工作区（部分唯一索引）。列名刻意不用 owner_user_id：
--    pgschema.OwnedTables 按 owner_user_id 列识别“归属用户的业务表”并参与所有者回填，身份表不在其内。
-- 2. 去掉 tenants.name 的唯一约束：个人工作区名称＝显示名，不同用户的显示名可以相同；租户 ID 仍唯一。
-- 3. users 的 CHECK (role = 'admin' OR tenant_id IS NOT NULL) 不变：数据库层本来就允许管理员有租户；
--    语义改为“管理员属于自己的工作区”，NULL 只出现在 0013 之前建的管理员身上，Hub 启动/CLI 建号时由
--    pgschema.BackfillWorkspaces 一次性补上（最早的管理员接手 default，其余各建 ws-<用户名>），之后不再出现。
--    不在迁移里改成 NOT NULL：补工作区要写审计并按用户名生成租户 ID，放在 Go 回填里与 owner.backfill 同一做法。

ALTER TABLE tenants
    ADD COLUMN workspace_user_id text REFERENCES users (id);
CREATE UNIQUE INDEX tenants_workspace_user ON tenants (workspace_user_id) WHERE workspace_user_id IS NOT NULL;

ALTER TABLE tenants DROP CONSTRAINT tenants_name_key;
