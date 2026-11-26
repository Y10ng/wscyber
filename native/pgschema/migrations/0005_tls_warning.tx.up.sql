-- 0005（PX1b）：证据的 HTTPS 证书标注。首发后只增不改：本迁移只新建表、索引、触发器与策略，不改 0001–0004 的任何对象。
-- 契约见 native/RUNNING.md §6、native/PROXY.md §6.4。路径 A（webapi_http/越权对比/一键重放）在目标证书不受信、
-- 过期或主机名不符时照常发送，问题记在此旁表（无问题不写）。subject/issuer 为证书摘要（应用层截断到 200 字符）。
CREATE TABLE webapi_record_tls_warning (
    record_id text NOT NULL,
    task_id text NOT NULL,
    category text NOT NULL,
    subject text NOT NULL,
    issuer text NOT NULL,
    not_after text NOT NULL,
    created_at text NOT NULL,
    tenant_id text NOT NULL REFERENCES tenants (id),
    PRIMARY KEY (record_id),
    CHECK (category IN ('tls_unknown_authority', 'tls_expired', 'tls_hostname_mismatch', 'tls_other')),
    CHECK (char_length(subject) <= 1024 AND char_length(issuer) <= 1024 AND char_length(not_after) <= 64)
);
CREATE INDEX webapi_record_tls_warning_task ON webapi_record_tls_warning (task_id);

-- tenant_id 归属（同基线 §4.2）：随任务继承、不可改。
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_record_tls_warning FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');
CREATE TRIGGER wscyber_tenant_immutable BEFORE UPDATE OF tenant_id ON webapi_record_tls_warning FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

-- RLS 策略（P5 才 ENABLE/FORCE，同基线）。
CREATE POLICY tenant_rw ON webapi_record_tls_warning USING (wscyber_can_see(tenant_id)) WITH CHECK (wscyber_can_see(tenant_id));
