-- 0010（P5a，native/TENANCY.md §2.1–§2.4）：多租户结构与强制 RLS。
-- 首发前最后一次修改既有对象（单行表主键、可空、默认值、触发器、身份函数与策略、索引）；之后恢复“只增不改”。
-- 不改任何业务数据：现有行全部属 default 租户。
-- 迁移以库属主运行；第 10 步 FORCE 之后属主也受策略约束，所以数据步骤（第 1 步）必须在最前。
-- 注意：bun 会格式化 `?`，本文件不得使用 jsonb `?` 运算符。

-- ===== 1. 漏洞编号计数器播种（§2.4）：每租户从现有最大编号接续 =====
-- GREATEST 而不是 DO NOTHING：万一已有更小的计数器行，也不会发出重复编号。
INSERT INTO webapi_counters (tenant_id, name, value)
SELECT tenant_id, 'finding_number', MAX(number) FROM webapi_findings GROUP BY tenant_id
ON CONFLICT (tenant_id, name) DO UPDATE SET value = GREATEST(webapi_counters.value, EXCLUDED.value);

-- ===== 2. 单行设置表：每租户一行 =====
ALTER TABLE webapi_notify_settings DROP CONSTRAINT webapi_notify_settings_pkey, ADD PRIMARY KEY (tenant_id, id);
ALTER TABLE webapi_notify_ops_settings DROP CONSTRAINT webapi_notify_ops_settings_pkey, ADD PRIMARY KEY (tenant_id, id);
ALTER TABLE webapi_vuln_sla DROP CONSTRAINT webapi_vuln_sla_pkey, ADD PRIMARY KEY (tenant_id, id);
ALTER TABLE webapi_egress_settings DROP CONSTRAINT webapi_egress_settings_pkey, ADD PRIMARY KEY (tenant_id, id);
ALTER TABLE webapi_judge_settings DROP CONSTRAINT webapi_judge_settings_pkey, ADD PRIMARY KEY (tenant_id, id);
ALTER TABLE webapi_approval_builtin_state DROP CONSTRAINT webapi_approval_builtin_state_pkey, ADD PRIMARY KEY (tenant_id, rule_id);

-- ===== 3. 平台级（NULL 租户）行：请求账本与两张无法归属的用量表 =====
ALTER TABLE aop_request_ledger ALTER COLUMN tenant_id DROP NOT NULL, ALTER COLUMN tenant_id SET DEFAULT wscyber_current_tenant();
ALTER TABLE webapi_eval_usage ALTER COLUMN tenant_id DROP NOT NULL;
ALTER TABLE webapi_compact_usage ALTER COLUMN tenant_id DROP NOT NULL;

-- 同 wscyber_inherit_tenant，唯一区别：外键列为空且未设租户时允许 NULL（平台级），不报 WT001。
CREATE FUNCTION wscyber_inherit_tenant_nullable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    parent_table text := TG_ARGV[0];
    parent_column text := TG_ARGV[1];
    child_column text := TG_ARGV[2];
    key text;
    parent_tenant text;
    session_tenant text := wscyber_current_tenant();
BEGIN
    EXECUTE format('SELECT ($1).%I::text', child_column) INTO key USING NEW;
    IF key IS NULL OR key = '' THEN
        IF NEW.tenant_id IS NULL THEN
            NEW.tenant_id := session_tenant;
        ELSIF session_tenant IS NOT NULL AND NEW.tenant_id <> session_tenant THEN
            RAISE EXCEPTION 'wscyber: %.tenant_id 与会话租户不一致', TG_TABLE_NAME USING ERRCODE = 'WT002';
        END IF;
        RETURN NEW;
    END IF;
    EXECUTE format('SELECT tenant_id FROM %I WHERE %I = $1', parent_table, parent_column)
        INTO parent_tenant USING key;
    IF parent_tenant IS NULL THEN
        RAISE EXCEPTION 'wscyber: %.% = % 没有对应的 % 父行，无法确定租户', TG_TABLE_NAME, child_column, key, parent_table
            USING ERRCODE = 'WT003';
    END IF;
    IF NEW.tenant_id IS NOT NULL AND NEW.tenant_id <> parent_tenant THEN
        RAISE EXCEPTION 'wscyber: %.tenant_id 与父行 % 不一致', TG_TABLE_NAME, parent_table USING ERRCODE = 'WT002';
    END IF;
    IF session_tenant IS NOT NULL AND session_tenant <> parent_tenant THEN
        RAISE EXCEPTION 'wscyber: 会话租户与父行 % 的租户不一致', parent_table USING ERRCODE = 'WT002';
    END IF;
    NEW.tenant_id := parent_tenant;
    RETURN NEW;
END
$$;

DROP TRIGGER wscyber_tenant_inherit ON webapi_eval_usage;
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_eval_usage FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant_nullable('webapi_tasks', 'id', 'task_id');
DROP TRIGGER wscyber_tenant_inherit ON webapi_compact_usage;
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_compact_usage FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant_nullable('webapi_tasks', 'id', 'task_id');

-- ===== 4. 推送通知随任务继承（周报等无任务的回退 app.tenant_id） =====
ALTER TABLE webapi_notifications ALTER COLUMN tenant_id DROP DEFAULT;
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_notifications FOR EACH ROW EXECUTE FUNCTION wscyber_inherit_tenant('webapi_tasks', 'id', 'task_id');

-- ===== 5. 审计：tenant_id 为空时依次取任务、资产（默认值已取 app.tenant_id），仍无＝NULL（平台级） =====
-- 默认值 wscyber_current_tenant() 保留：设了租户时父行查询本就受 RLS 收窄到该租户，与“先任务后资产再 GUC”结果一致；
-- 未设租户（system("")/admin("")）时默认值为 NULL，由本触发器按任务→资产补上。
CREATE FUNCTION wscyber_audit_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.tenant_id IS NULL AND NEW.task_id <> '' THEN
        SELECT tenant_id INTO NEW.tenant_id FROM webapi_tasks WHERE id = NEW.task_id;
    END IF;
    IF NEW.tenant_id IS NULL AND NEW.asset_id <> '' THEN
        SELECT tenant_id INTO NEW.tenant_id FROM webapi_assets WHERE id = NEW.asset_id;
    END IF;
    IF NEW.tenant_id IS NULL THEN
        NEW.tenant_id := wscyber_current_tenant();
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER wscyber_audit_tenant BEFORE INSERT ON webapi_audit_events FOR EACH ROW EXECUTE FUNCTION wscyber_audit_tenant();

-- ===== 6. 定级：asset 非空取资产；`finding:<id>` 取候选；否则回退 app.tenant_id =====
-- 一致性检查同 wscyber_inherit_tenant（显式/会话租户与来源不一致 WT002，来源行不存在 WT003）。
CREATE FUNCTION wscyber_triage_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    source_table text;
    source_key text;
    source_tenant text;
    session_tenant text := wscyber_current_tenant();
BEGIN
    IF NEW.asset_id <> '' THEN
        source_table := 'webapi_assets';
        source_key := NEW.asset_id;
        SELECT tenant_id INTO source_tenant FROM webapi_assets WHERE id = NEW.asset_id;
    ELSIF NEW.vuln_key LIKE 'finding:%' THEN
        source_table := 'webapi_findings';
        source_key := substr(NEW.vuln_key, length('finding:') + 1);
        SELECT tenant_id INTO source_tenant FROM webapi_findings WHERE id = source_key;
    ELSE
        IF NEW.tenant_id IS NULL THEN
            NEW.tenant_id := wscyber_require_tenant();
        ELSIF session_tenant IS NOT NULL AND NEW.tenant_id <> session_tenant THEN
            RAISE EXCEPTION 'wscyber: %.tenant_id 与会话租户不一致', TG_TABLE_NAME USING ERRCODE = 'WT002';
        END IF;
        RETURN NEW;
    END IF;
    IF source_tenant IS NULL THEN
        RAISE EXCEPTION 'wscyber: webapi_vuln_triage.vuln_key = % 没有对应的 % 行，无法确定租户', NEW.vuln_key, source_table
            USING ERRCODE = 'WT003';
    END IF;
    IF NEW.tenant_id IS NOT NULL AND NEW.tenant_id <> source_tenant THEN
        RAISE EXCEPTION 'wscyber: webapi_vuln_triage.tenant_id 与 % 不一致', source_table USING ERRCODE = 'WT002';
    END IF;
    IF session_tenant IS NOT NULL AND session_tenant <> source_tenant THEN
        RAISE EXCEPTION 'wscyber: 会话租户与 % 的租户不一致', source_table USING ERRCODE = 'WT002';
    END IF;
    NEW.tenant_id := source_tenant;
    RETURN NEW;
END
$$;
DROP TRIGGER wscyber_tenant_inherit ON webapi_vuln_triage;
CREATE TRIGGER wscyber_tenant_inherit BEFORE INSERT ON webapi_vuln_triage FOR EACH ROW EXECUTE FUNCTION wscyber_triage_tenant();

-- ===== 7. 引用同租户（WT005） =====
-- 参数 (被引用表, 被引用列, 本表列)。本表列为空跳过；UPDATE 且该列未变时跳过（引用行事后删除不妨碍改其它列）。
-- 被引用行不存在（含 RLS 下不可见的他租户行）或租户 ≠ NEW.tenant_id → WT005。
-- 触发器名 wscyber_tenant_zref_<col>：PG 同一时机的触发器按名字序执行，排在 wscyber_tenant_inherit 之后，先继承再核对。
CREATE FUNCTION wscyber_ref_same_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    ref_table text := TG_ARGV[0];
    ref_column text := TG_ARGV[1];
    child_column text := TG_ARGV[2];
    key text;
    old_key text;
    ref_tenant text;
BEGIN
    EXECUTE format('SELECT ($1).%I::text', child_column) INTO key USING NEW;
    IF key IS NULL OR key = '' THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        EXECUTE format('SELECT ($1).%I::text', child_column) INTO old_key USING OLD;
        IF old_key IS NOT DISTINCT FROM key THEN
            RETURN NEW;
        END IF;
    END IF;
    EXECUTE format('SELECT tenant_id FROM %I WHERE %I = $1', ref_table, ref_column) INTO ref_tenant USING key;
    IF ref_tenant IS NULL OR ref_tenant IS DISTINCT FROM NEW.tenant_id THEN
        RAISE EXCEPTION 'wscyber: %.% = % 引用的 % 不存在或不属同一租户', TG_TABLE_NAME, child_column, key, ref_table
            USING ERRCODE = 'WT005';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER wscyber_tenant_zref_proxy_id BEFORE INSERT OR UPDATE ON webapi_task_egress FOR EACH ROW EXECUTE FUNCTION wscyber_ref_same_tenant('webapi_proxies', 'id', 'proxy_id');
CREATE TRIGGER wscyber_tenant_zref_proxy_id BEFORE INSERT OR UPDATE ON webapi_asset_egress FOR EACH ROW EXECUTE FUNCTION wscyber_ref_same_tenant('webapi_proxies', 'id', 'proxy_id');
CREATE TRIGGER wscyber_tenant_zref_default_proxy_id BEFORE INSERT OR UPDATE ON webapi_egress_settings FOR EACH ROW EXECUTE FUNCTION wscyber_ref_same_tenant('webapi_proxies', 'id', 'default_proxy_id');
CREATE TRIGGER wscyber_tenant_zref_asset_id BEFORE INSERT OR UPDATE ON webapi_asset_tasks FOR EACH ROW EXECUTE FUNCTION wscyber_ref_same_tenant('webapi_assets', 'id', 'asset_id');
CREATE TRIGGER wscyber_tenant_zref_finding_id BEFORE INSERT OR UPDATE ON webapi_asset_vuln_members FOR EACH ROW EXECUTE FUNCTION wscyber_ref_same_tenant('webapi_findings', 'id', 'finding_id');
CREATE TRIGGER wscyber_tenant_zref_task_id BEFORE INSERT OR UPDATE ON webapi_asset_vuln_members FOR EACH ROW EXECUTE FUNCTION wscyber_ref_same_tenant('webapi_tasks', 'id', 'task_id');

-- 审批规则：scope=asset 引用资产、scope=task 引用任务（global 无引用）；规则是根表，tenant_id 来自默认值。
CREATE FUNCTION wscyber_rule_scope_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    ref_table text;
    ref_tenant text;
BEGIN
    IF NEW.scope = 'asset' THEN
        ref_table := 'webapi_assets';
    ELSIF NEW.scope = 'task' THEN
        ref_table := 'webapi_tasks';
    ELSE
        RETURN NEW;
    END IF;
    IF NEW.scope_id = '' THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.scope = NEW.scope AND OLD.scope_id = NEW.scope_id THEN
        RETURN NEW;
    END IF;
    EXECUTE format('SELECT tenant_id FROM %I WHERE id = $1', ref_table) INTO ref_tenant USING NEW.scope_id;
    IF ref_tenant IS NULL OR ref_tenant IS DISTINCT FROM NEW.tenant_id THEN
        RAISE EXCEPTION 'wscyber: webapi_approval_rules.scope_id = % 引用的 % 不存在或不属同一租户', NEW.scope_id, ref_table
            USING ERRCODE = 'WT005';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER wscyber_tenant_zref_scope_id BEFORE INSERT OR UPDATE ON webapi_approval_rules FOR EACH ROW EXECUTE FUNCTION wscyber_rule_scope_tenant();

-- ===== 8. 身份函数与身份表策略新语义（§2.1） =====
-- 设了租户：任何角色都只见该租户（含 admin/system），NULL 租户行不可见。
-- 未设租户：只有 admin/system 见全部（全部租户视图、跨租户后台扫描）；user 不可能无租户（应用层拒绝）。
CREATE OR REPLACE FUNCTION wscyber_can_see(row_tenant text) RETURNS boolean
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT CASE WHEN wscyber_current_tenant() IS NOT NULL
                      THEN COALESCE(row_tenant = wscyber_current_tenant(), false)
                      ELSE COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') END $$;

DROP POLICY tenant_self ON tenants;
CREATE POLICY tenant_self ON tenants
    USING (CASE WHEN wscyber_current_tenant() IS NOT NULL THEN id = wscyber_current_tenant()
                ELSE COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') END)
    WITH CHECK (wscyber_current_tenant() IS NULL AND COALESCE(current_setting('app.role', true), '') IN ('admin', 'system'));
DROP POLICY user_self ON users;
CREATE POLICY user_self ON users
    USING ((wscyber_current_tenant() IS NULL AND COALESCE(current_setting('app.role', true), '') IN ('admin', 'system'))
           OR id = NULLIF(current_setting('app.user_id', true), ''))
    WITH CHECK (wscyber_current_tenant() IS NULL AND COALESCE(current_setting('app.role', true), '') IN ('admin', 'system'));
-- system_only ON user_sessions 不变。

-- ===== 9. 索引前置 tenant_id =====
DROP INDEX webapi_approval_rules_scope;
CREATE INDEX webapi_approval_rules_scope ON webapi_approval_rules (tenant_id, scope, scope_id);
DROP INDEX webapi_gate_decisions_created;
CREATE INDEX webapi_gate_decisions_created ON webapi_gate_decisions (tenant_id, created_at DESC);

-- ===== 10. 全部业务表与身份表 ENABLE + FORCE RLS（迁移表 wscyber_migrations/wscyber_migration_locks 除外） =====
-- 身份表
ALTER TABLE tenants ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE users ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE user_sessions ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_counters ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
-- 上游原生四表（0001）
ALTER TABLE chat_sessions ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE chat_aop_events ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE aop_request_ledger ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE raw_artifacts ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
-- webapi（0001，44 张）
ALTER TABLE webapi_asset_credentials ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_explore ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_scenarios ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_schedules ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_tasks ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_vuln_members ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_vulns ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_assets ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_audit_events ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_authz_compares ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_board_endpoints ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_board_facts ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_board_ingest ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_board_oracle_events ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_board_oracles ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_egress_flows ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_finding_revisions ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_findings ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_notification_ops ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_notifications ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_notify_ops_settings ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_notify_settings ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_replays ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_report_drafts ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_reports ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_requests ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_retest_results ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_retests ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_schedule_followups ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_schedule_options ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_schedule_run_followups ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_schedule_runs ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_subagent_reservations ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_subsession_usage ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_explore ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_policies ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_policy_events ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_scenarios ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_subsessions ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_tasks ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_verification_results ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_verifications ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_vuln_sla ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_vuln_triage ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
-- 0002–0009（18 张）
ALTER TABLE webapi_approvals ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_notify_registrations ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_eval_usage ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_proxies ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_egress_settings ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_asset_egress ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_egress ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_record_egress_proxy ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_record_tls_warning ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_compact_usage ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_task_auto_verify ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_auto_verify_runs ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_approval_rules ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_approval_builtin_state ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_gate_decisions ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_approval_notes ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_judge_settings ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
ALTER TABLE webapi_judge_usage ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
