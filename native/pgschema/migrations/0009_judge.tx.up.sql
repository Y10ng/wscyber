-- 0009（AP2）：审批判断模型的配置与用量。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001–0008 的任何对象。
-- 契约见 native/APPROVAL_RULES.md §8。

-- 判断模型配置（全局单行 id='default'，同 webapi_egress_settings 的单行写法）。无行＝默认（关闭、沿用研究模型、标准、不可用转人工）。
-- source=research_model 时 provider/base_url/model/api_key_cipher 不参与判断（保留便于切回自定义）。
-- 密钥只存 secretBox 密文（AAD=judge:default），空串＝未设置；接口只回 api_key_set。
CREATE TABLE webapi_judge_settings (
    id text NOT NULL,
    enabled boolean NOT NULL,
    source text NOT NULL,
    provider text NOT NULL,
    base_url text NOT NULL,
    model text NOT NULL,
    api_key_cipher text NOT NULL,
    timeout_seconds bigint NOT NULL,
    strictness text NOT NULL,
    on_error text NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL DEFAULT wscyber_require_tenant() REFERENCES tenants (id),
    PRIMARY KEY (id),
    CHECK (source IN ('research_model', 'custom')),
    CHECK (provider IN ('jev', 'openai', 'anthropic')),
    CHECK (timeout_seconds BETWEEN 1 AND 120),
    CHECK (strictness IN ('lenient', 'standard', 'strict')),
    CHECK (on_error IN ('review', 'deny'))
);

-- 判断调用用量（列同 webapi_eval_usage；角色由表区分：judge）。session_id 为发起被判调用的会话；
-- 连接测试与试一试（不属于任何会话）session_id 为空串，task_id 为空串或试一试指定的任务。
CREATE TABLE webapi_judge_usage (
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
CREATE INDEX webapi_judge_usage_task_created ON webapi_judge_usage (task_id, created_at);

-- tenant_id 归属（同基线 §4.2）：配置是根表（默认值取 app.tenant_id，同 0004 全局默认）；用量随任务（无任务回退到 app.tenant_id，同 0003）。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_judge_usage FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_judge_settings FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_judge_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_judge_settings USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_judge_usage USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
