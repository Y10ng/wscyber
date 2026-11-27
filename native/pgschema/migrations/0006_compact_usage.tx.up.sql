-- 0006（B-R4）：上下文压缩调用的用量。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001–0005 的任何对象。
-- 契约见 native/USAGE.md「上下文压缩」。
--
-- 上游 agent/compact.go 直接调用模型生成摘要，响应 usage 被丢弃、不发 Usage 事件（chat_aop_events 里没有这部分 token）。
-- 模型节点在 Provider 处识别压缩请求并登记于此；列与 webapi_eval_usage 相同，角色由表区分（compactor）。
-- session_id 为被压缩的会话（以 compact_start/compact_end 事件判定，恰一个会话在压缩时才归属）；
-- 判定不到唯一会话时 session_id、task_id 均为空串（只计全局，不猜归属）。
CREATE TABLE webapi_compact_usage (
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
CREATE INDEX webapi_compact_usage_task_created ON webapi_compact_usage (task_id, created_at);

-- tenant_id 归属（同基线 §4.2）：随任务；未归属（task_id 为空）回退到 app.tenant_id。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_compact_usage FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_compact_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_compact_usage USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
