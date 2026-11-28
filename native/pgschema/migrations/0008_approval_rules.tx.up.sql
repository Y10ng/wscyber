-- 0008（AP1）：审批规则、内置规则开关、拦截记录与审批说明。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001–0007 的任何对象。
-- 契约见 native/APPROVAL_RULES.md。

-- 自定义审批规则：scope=global 的 scope_id 为空串；asset/task 为资产/任务 id。match_json 按 tool 的条件对象（见契约 §2.1）。
-- action 预留 judge（AP2 交给模型判断），本期接口不接受。
CREATE TABLE webapi_approval_rules (
    id text NOT NULL,
    name text NOT NULL,
    enabled boolean NOT NULL,
    scope text NOT NULL,
    scope_id text NOT NULL,
    tool text NOT NULL,
    action text NOT NULL,
    match_json text NOT NULL,
    note text NOT NULL,
    source text NOT NULL,
    source_approval_id text NOT NULL,
    created_at text NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL DEFAULT wscyber_require_tenant() REFERENCES tenants (id),
    PRIMARY KEY (id),
    CHECK (scope IN ('global', 'asset', 'task')),
    CHECK ((scope = 'global') = (scope_id = '')),
    CHECK (tool IN ('http', 'command', 'write')),
    CHECK (action IN ('allow', 'review', 'deny', 'judge')),
    CHECK (source IN ('manual', 'approval'))
);
CREATE INDEX webapi_approval_rules_scope ON webapi_approval_rules (scope, scope_id);

-- 内置规则全局开关：无行＝启用。
CREATE TABLE webapi_approval_builtin_state (
    rule_id text NOT NULL,
    enabled boolean NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL DEFAULT wscyber_require_tenant() REFERENCES tenants (id),
    PRIMARY KEY (rule_id)
);

-- 拦截记录：判定结果不是“无任何命中的放行”时记一行（规则拒绝、人工、无人值守拒绝、自定义放行覆盖内置/档位、AP2 模型判断）。
-- summary/reason 同审批记录的遮盖规则；不存请求头/正文。人工那行 approval_id 关联 webapi_approvals.id。
-- 时间列为定宽 UTC 毫秒文本（同 webapi_approvals）。
CREATE TABLE webapi_gate_decisions (
    id text NOT NULL,
    task_id text NOT NULL,
    session_id text NOT NULL,
    parent_session_id text NOT NULL,
    turn_id text NOT NULL,
    call_id text NOT NULL,
    tool text NOT NULL,
    summary text NOT NULL,
    outcome text NOT NULL,
    decided_by text NOT NULL,
    rule_id text NOT NULL,
    rule_name text NOT NULL,
    would_be text NOT NULL,
    reason text NOT NULL,
    approval_id text NOT NULL,
    model_json text NOT NULL,
    created_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (id),
    CHECK (outcome IN ('allow', 'review', 'deny')),
    CHECK (decided_by IN ('user_rule', 'builtin', 'level', 'unattended', 'model'))
);
CREATE INDEX webapi_gate_decisions_task_created ON webapi_gate_decisions (task_id, created_at DESC);
CREATE INDEX webapi_gate_decisions_rule_created ON webapi_gate_decisions (rule_id, created_at DESC);
CREATE INDEX webapi_gate_decisions_created ON webapi_gate_decisions (created_at DESC);
CREATE INDEX webapi_gate_decisions_approval ON webapi_gate_decisions (approval_id);

-- 审批说明：人工批准/拒绝时填写的说明（拒绝说明回传给 Agent）。
CREATE TABLE webapi_approval_notes (
    approval_id text NOT NULL,
    note text NOT NULL,
    created_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (approval_id)
);

-- tenant_id 归属（同基线 §4.2）：规则与内置开关是根表（默认值取 app.tenant_id，同 0004 代理档）；
-- 拦截记录随任务（无任务回退到 app.tenant_id，同审批记录）；说明随审批记录。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_gate_decisions FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_approval_notes FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_approvals', 'id', 'approval_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_approval_rules FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_approval_builtin_state FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_gate_decisions FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_approval_notes FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_approval_rules USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_approval_builtin_state USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_gate_decisions USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_approval_notes USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
