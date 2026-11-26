-- 0003（B-R3）：持续探索评估调用的用量。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001/0002 的任何对象。
-- 契约见 native/USAGE.md「评估调用」与 native/SCENARIO.md「持续探索」。
--
-- 上游 Goal 模式每轮由 agent/evaluator 直接调用模型判定，不发 Usage 事件（chat_aop_events 里没有这部分 token）。
-- 模型节点在 Provider 处观察评估调用的响应 usage 并登记于此；列与 webapi_subsession_usage 相同，角色由表区分（evaluator）。
-- session_id 为认领到的研究会话；认领不到唯一会话时 session_id、task_id 均为空串（只计全局，不猜归属）。
-- 不复用 webapi_subsession_usage：那张表的行在任务“按会话”里按 session_id 归并，评估行会并入研究会话行而失去角色；
-- 本项目 schema 升级只补表不 ALTER，故新建同列表。
CREATE TABLE webapi_eval_usage (
    id text NOT NULL,
    session_id text NOT NULL,
    task_id text NOT NULL,
    model text NOT NULL,
    input_tokens bigint NOT NULL,
    output_tokens bigint NOT NULL,
    total_tokens bigint NOT NULL,
    cache_read_tokens bigint NOT NULL,
    cache_write_tokens bigint NOT NULL,
    created_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (id)
);
CREATE INDEX webapi_eval_usage_task_created ON webapi_eval_usage (task_id, created_at);

-- tenant_id 归属（同基线 §4.2）：随任务；未归属（task_id 为空）回退到 app.tenant_id。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_eval_usage FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_eval_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_eval_usage USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
