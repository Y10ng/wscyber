-- 0007（R-AV）：候选自动验证。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001–0006 的任何对象。
-- 契约见 native/VERIFICATION.md「候选自动验证」与 native/AUTOVERIFY.md。
--
-- 任务级开关：无行＝默认开。不改任务表（schema 升级只补表不 ALTER）。
CREATE TABLE webapi_task_auto_verify (
    task_id text NOT NULL,
    enabled boolean NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (task_id)
);

-- 自动验证尝试：每次平台发起的自动验证一行；started 在发起前写入，结束/失败/取消补终态。
-- 失败（status=failed）是“已记录的自动尝试失败”，同一候选修订不再自动重试；人工仍可再点验证。
-- verification_id 是自动创建的 webapi_verifications.id（确定性 UUIDv5，重复发起幂等）。
CREATE TABLE webapi_auto_verify_runs (
    id text NOT NULL,
    task_id text NOT NULL,
    finding_id text NOT NULL,
    finding_revision_id text NOT NULL,
    status text NOT NULL,
    verification_id text NOT NULL,
    error_kind text NOT NULL,
    started_at text NOT NULL,
    ended_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (id),
    CHECK (status IN ('started', 'completed', 'failed', 'canceled'))
);
CREATE INDEX webapi_auto_verify_runs_task_started ON webapi_auto_verify_runs (task_id, started_at DESC);
CREATE INDEX webapi_auto_verify_runs_finding_revision ON webapi_auto_verify_runs (finding_revision_id);

-- tenant_id 归属（同基线 §4.2）：随任务。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_task_auto_verify FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_auto_verify_runs FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_task_auto_verify FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_auto_verify_runs FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_task_auto_verify USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_auto_verify_runs USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
