-- 0004（PX1）：出口代理。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001–0003 的任何对象。
-- 契约见 native/PROXY.md。资产/任务的出口设置与证据/出口记录的代理标注都是旁表（schema 升级只补表不 ALTER）。

-- 代理配置档。口令只存 secretBox 密文（AAD=proxy:<id>），空串＝未设置；接口只回 has_password。
CREATE TABLE webapi_proxies (
    id text NOT NULL,
    name text NOT NULL,
    type text NOT NULL,
    host text NOT NULL,
    port bigint NOT NULL,
    username text NOT NULL,
    secret_cipher text NOT NULL,
    note text NOT NULL,
    created_at text NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL DEFAULT wscyber_require_tenant() REFERENCES tenants (id),
    PRIMARY KEY (id),
    CHECK (type IN ('http', 'https', 'socks4', 'socks4a', 'socks5', 'socks5_tls')),
    CHECK (port BETWEEN 1 AND 65535)
);
CREATE UNIQUE INDEX webapi_proxies_name ON webapi_proxies (tenant_id, name);

-- 全局默认（单行 id='default'，同 webapi_notify_settings 的单行设置写法）：default_proxy_id 空串＝直连。
CREATE TABLE webapi_egress_settings (
    id text NOT NULL,
    default_proxy_id text NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL DEFAULT wscyber_require_tenant() REFERENCES tenants (id),
    PRIMARY KEY (id)
);

-- 资产/任务出口设置：无行＝inherit（跟随上一级）；有行只取 direct 或 proxy(proxy_id)。
CREATE TABLE webapi_asset_egress (
    asset_id text NOT NULL,
    mode text NOT NULL,
    proxy_id text NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (asset_id),
    CHECK (mode IN ('direct', 'proxy')),
    CHECK ((mode = 'proxy') = (proxy_id <> ''))
);
CREATE INDEX webapi_asset_egress_proxy ON webapi_asset_egress (proxy_id);

CREATE TABLE webapi_task_egress (
    task_id text NOT NULL,
    mode text NOT NULL,
    proxy_id text NOT NULL,
    updated_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (task_id),
    CHECK (mode IN ('direct', 'proxy')),
    CHECK ((mode = 'proxy') = (proxy_id <> ''))
);
CREATE INDEX webapi_task_egress_proxy ON webapi_task_egress (proxy_id);

-- 记录的出口代理标注（直连不写）：record_kind = request（webapi_requests：webapi_http/越权对比/一键重放）
-- 或 egress_flow（webapi_egress_flows：终端/浏览器/爬虫）。名称与类型是写入时快照，代理档改名/删除不影响历史标注。
-- task_id 随记录（出口记录可为空串＝普通对话），用于租户归属与任务删除。
CREATE TABLE webapi_record_egress_proxy (
    record_kind text NOT NULL,
    record_id text NOT NULL,
    task_id text NOT NULL,
    proxy_id text NOT NULL,
    proxy_name text NOT NULL,
    proxy_type text NOT NULL,
    created_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (record_kind, record_id),
    CHECK (record_kind IN ('request', 'egress_flow'))
);
CREATE INDEX webapi_record_egress_proxy_task ON webapi_record_egress_proxy (task_id);

-- tenant_id 归属（同基线 §4.2）：代理档与全局默认是根表（默认值取 app.tenant_id）；资产设置随资产、任务设置随任务；
-- 标注随任务（无任务的出口记录回退到 app.tenant_id）。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_asset_egress FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_assets', 'id', 'asset_id');
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_task_egress FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_record_egress_proxy FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_proxies FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_egress_settings FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_asset_egress FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_task_egress FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_record_egress_proxy FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_proxies USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_egress_settings USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_asset_egress USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_task_egress USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
CREATE POLICY tenant_rw ON webapi_record_egress_proxy USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
