-- 0012（P6a2，native/TENANCY.md §15）：用户内隔离。只增（新列、新函数/触发器/策略/索引；CREATE OR REPLACE 扩展既有函数）。
-- 约定（§15.2）：owner_user_id NULL＝无所有者（只有 admin/system 可见）；''＝租户共享（本租户成员可见）；其它＝该用户。
-- role=user 只见本租户内自己的行与 '' 共享行；admin/system 不受所有者限制（仍受租户限制，§2.1）。
-- 不改任何业务数据：既有行 owner_user_id 为 NULL，由建首个管理员时（或 Hub 启动时已有管理员）回填（§15.7，pgschema.BackfillOwners）。
-- 注意：bun 会格式化 `?`，本文件不得使用 jsonb `?` 运算符。

-- ===== 1. 函数 =====
-- 当前“代表谁落库”：app.owner_user_id（管理员按记录操作＝记录所有者、后台＝对象所有者）→ app.user_id（本人）→ NULL。
CREATE FUNCTION wscyber_current_owner() RETURNS text
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT COALESCE(NULLIF(current_setting('app.owner_user_id', true), ''), NULLIF(current_setting('app.user_id', true), '')) $$;

-- 归属用户的表的可见性：租户可见（§2.1）且（非普通用户，或行为租户共享 ''，或行属本人）；NULL 视为 false。
CREATE FUNCTION wscyber_can_see_owned(row_tenant text, row_owner text) RETURNS boolean
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT wscyber_can_see(row_tenant)
              AND (COALESCE(current_setting('app.role', true), '') <> 'user'
                   OR COALESCE(row_owner = '' OR row_owner = NULLIF(current_setting('app.user_id', true), ''), false)) $$;

-- 表是否有 owner_user_id 列（通用触发器函数据此决定是否处理所有者；租户共享表没有该列）。
CREATE FUNCTION wscyber_has_owner(rel regclass) RETURNS boolean
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = rel AND attname = 'owner_user_id' AND attnum > 0 AND NOT attisdropped) $$;

-- 子表继承（扩展 0001）：租户语义不变；有所有者列时同时从父行复制 owner_user_id（父行 NULL 则 NULL）。
-- 显式给出的所有者与父行不同 → WT006。外键列为空 → 所有者未给出时回退 wscyber_current_owner()（显式值保留，如周报 ''）。
CREATE OR REPLACE FUNCTION wscyber_inherit_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    parent_table text := TG_ARGV[0];
    parent_column text := TG_ARGV[1];
    child_column text := TG_ARGV[2];
    key text;
    parent_tenant text;
    parent_owner text;
    session_tenant text := wscyber_current_tenant();
    owned boolean := wscyber_has_owner(TG_RELID);
BEGIN
    -- 以参数传入整行再取列，避免 to_jsonb(NEW) 把大 bytea 列整体编码。
    EXECUTE format('SELECT ($1).%I::text', child_column) INTO key USING NEW;
    IF key IS NULL OR key = '' THEN
        IF NEW.tenant_id IS NULL THEN
            NEW.tenant_id := wscyber_require_tenant();
        ELSIF session_tenant IS NOT NULL AND NEW.tenant_id <> session_tenant THEN
            RAISE EXCEPTION 'wscyber: %.tenant_id 与会话租户不一致', TG_TABLE_NAME USING ERRCODE = 'WT002';
        END IF;
        -- 嵌套 IF：表没有该列时不能求值 NEW.owner_user_id（PL/pgSQL 解析整条表达式）。
        IF owned THEN
            IF NEW.owner_user_id IS NULL THEN
                NEW.owner_user_id := wscyber_current_owner();
            END IF;
        END IF;
        RETURN NEW;
    END IF;
    IF owned THEN
        EXECUTE format('SELECT tenant_id, owner_user_id FROM %I WHERE %I = $1', parent_table, parent_column)
            INTO parent_tenant, parent_owner USING key;
    ELSE
        EXECUTE format('SELECT tenant_id FROM %I WHERE %I = $1', parent_table, parent_column)
            INTO parent_tenant USING key;
    END IF;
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
    IF owned THEN
        IF NEW.owner_user_id IS NOT NULL AND NEW.owner_user_id IS DISTINCT FROM parent_owner THEN
            RAISE EXCEPTION 'wscyber: %.owner_user_id 与父行 % 不一致', TG_TABLE_NAME, parent_table USING ERRCODE = 'WT006';
        END IF;
        NEW.owner_user_id := parent_owner;
    END IF;
    RETURN NEW;
END
$$;

-- 可空用量表的继承（扩展 0010）：同上，唯一区别仍是“外键列为空且未设租户”时允许 NULL 租户。
CREATE OR REPLACE FUNCTION wscyber_inherit_tenant_nullable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    parent_table text := TG_ARGV[0];
    parent_column text := TG_ARGV[1];
    child_column text := TG_ARGV[2];
    key text;
    parent_tenant text;
    parent_owner text;
    session_tenant text := wscyber_current_tenant();
    owned boolean := wscyber_has_owner(TG_RELID);
BEGIN
    EXECUTE format('SELECT ($1).%I::text', child_column) INTO key USING NEW;
    IF key IS NULL OR key = '' THEN
        IF NEW.tenant_id IS NULL THEN
            NEW.tenant_id := session_tenant;
        ELSIF session_tenant IS NOT NULL AND NEW.tenant_id <> session_tenant THEN
            RAISE EXCEPTION 'wscyber: %.tenant_id 与会话租户不一致', TG_TABLE_NAME USING ERRCODE = 'WT002';
        END IF;
        -- 嵌套 IF：表没有该列时不能求值 NEW.owner_user_id（PL/pgSQL 解析整条表达式）。
        IF owned THEN
            IF NEW.owner_user_id IS NULL THEN
                NEW.owner_user_id := wscyber_current_owner();
            END IF;
        END IF;
        RETURN NEW;
    END IF;
    IF owned THEN
        EXECUTE format('SELECT tenant_id, owner_user_id FROM %I WHERE %I = $1', parent_table, parent_column)
            INTO parent_tenant, parent_owner USING key;
    ELSE
        EXECUTE format('SELECT tenant_id FROM %I WHERE %I = $1', parent_table, parent_column)
            INTO parent_tenant USING key;
    END IF;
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
    IF owned THEN
        IF NEW.owner_user_id IS NOT NULL AND NEW.owner_user_id IS DISTINCT FROM parent_owner THEN
            RAISE EXCEPTION 'wscyber: %.owner_user_id 与父行 % 不一致', TG_TABLE_NAME, parent_table USING ERRCODE = 'WT006';
        END IF;
        NEW.owner_user_id := parent_owner;
    END IF;
    RETURN NEW;
END
$$;

-- 定级（扩展 0010）：所有者与租户同源——asset 非空取资产所有者；`finding:<id>` 取候选所有者；其它键回退 wscyber_current_owner()。
CREATE OR REPLACE FUNCTION wscyber_triage_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    source_table text;
    source_key text;
    source_tenant text;
    source_owner text;
    session_tenant text := wscyber_current_tenant();
BEGIN
    IF NEW.asset_id <> '' THEN
        source_table := 'webapi_assets';
        source_key := NEW.asset_id;
        SELECT tenant_id, owner_user_id INTO source_tenant, source_owner FROM webapi_assets WHERE id = NEW.asset_id;
    ELSIF NEW.vuln_key LIKE 'finding:%' THEN
        source_table := 'webapi_findings';
        source_key := substr(NEW.vuln_key, length('finding:') + 1);
        SELECT tenant_id, owner_user_id INTO source_tenant, source_owner FROM webapi_findings WHERE id = source_key;
    ELSE
        IF NEW.tenant_id IS NULL THEN
            NEW.tenant_id := wscyber_require_tenant();
        ELSIF session_tenant IS NOT NULL AND NEW.tenant_id <> session_tenant THEN
            RAISE EXCEPTION 'wscyber: %.tenant_id 与会话租户不一致', TG_TABLE_NAME USING ERRCODE = 'WT002';
        END IF;
        IF NEW.owner_user_id IS NULL THEN
            NEW.owner_user_id := wscyber_current_owner();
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
    IF NEW.owner_user_id IS NOT NULL AND NEW.owner_user_id IS DISTINCT FROM source_owner THEN
        RAISE EXCEPTION 'wscyber: webapi_vuln_triage.owner_user_id 与 % 不一致', source_table USING ERRCODE = 'WT006';
    END IF;
    NEW.tenant_id := source_tenant;
    NEW.owner_user_id := source_owner;
    RETURN NEW;
END
$$;

-- 不可改（扩展 0001）：tenant_id 任何变化 WT004；owner_user_id 只允许 NULL → 值（回填），值 → 他值（含 → NULL）WT007。
-- 0001 的触发器是 UPDATE OF tenant_id；所有者另挂 UPDATE OF owner_user_id 触发器（第 3 步），同一函数。
CREATE OR REPLACE FUNCTION wscyber_tenant_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id THEN
        RAISE EXCEPTION 'wscyber: 不允许修改 %.tenant_id', TG_TABLE_NAME USING ERRCODE = 'WT004';
    END IF;
    IF wscyber_has_owner(TG_RELID) THEN
        IF OLD.owner_user_id IS NOT NULL AND NEW.owner_user_id IS DISTINCT FROM OLD.owner_user_id THEN
            RAISE EXCEPTION 'wscyber: 不允许修改 %.owner_user_id', TG_TABLE_NAME USING ERRCODE = 'WT007';
        END IF;
    END IF;
    RETURN NEW;
END
$$;

-- 引用同租户（扩展 0010）：双方都有所有者列时同时核对所有者（被引用行所有者为 NULL＝无所有者，只核对租户）；
-- 引用租户共享对象（代理档）只核对租户。不一致同为 WT005（不区分“他人的”与“不存在”）。
CREATE OR REPLACE FUNCTION wscyber_ref_same_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    ref_table text := TG_ARGV[0];
    ref_column text := TG_ARGV[1];
    child_column text := TG_ARGV[2];
    key text;
    old_key text;
    ref_tenant text;
    ref_owner text;
    check_owner boolean;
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
    check_owner := wscyber_has_owner(TG_RELID) AND wscyber_has_owner(ref_table::regclass);
    IF check_owner THEN
        EXECUTE format('SELECT tenant_id, owner_user_id FROM %I WHERE %I = $1', ref_table, ref_column) INTO ref_tenant, ref_owner USING key;
    ELSE
        EXECUTE format('SELECT tenant_id FROM %I WHERE %I = $1', ref_table, ref_column) INTO ref_tenant USING key;
    END IF;
    IF ref_tenant IS NULL OR ref_tenant IS DISTINCT FROM NEW.tenant_id THEN
        RAISE EXCEPTION 'wscyber: %.% = % 引用的 % 不存在或不属同一租户', TG_TABLE_NAME, child_column, key, ref_table
            USING ERRCODE = 'WT005';
    END IF;
    IF check_owner THEN
        -- 嵌套：本表无所有者列时不能求值 NEW.owner_user_id。
        IF ref_owner IS NOT NULL AND ref_owner IS DISTINCT FROM NEW.owner_user_id THEN
            RAISE EXCEPTION 'wscyber: %.% = % 引用的 % 不属同一所有者', TG_TABLE_NAME, child_column, key, ref_table
                USING ERRCODE = 'WT005';
        END IF;
    END IF;
    RETURN NEW;
END
$$;

-- 审批规则（扩展 0010 的 wscyber_rule_scope_tenant）：引用核对所有者（同上口径）。
CREATE OR REPLACE FUNCTION wscyber_rule_scope_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    ref_table text;
    ref_tenant text;
    ref_owner text;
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
    EXECUTE format('SELECT tenant_id, owner_user_id FROM %I WHERE id = $1', ref_table) INTO ref_tenant, ref_owner USING NEW.scope_id;
    IF ref_tenant IS NULL OR ref_tenant IS DISTINCT FROM NEW.tenant_id
       OR (ref_owner IS NOT NULL AND ref_owner IS DISTINCT FROM NEW.owner_user_id) THEN
        RAISE EXCEPTION 'wscyber: webapi_approval_rules.scope_id = % 引用的 % 不存在或不属同一租户/所有者', NEW.scope_id, ref_table
            USING ERRCODE = 'WT005';
    END IF;
    RETURN NEW;
END
$$;

-- 审批规则所有者（§15.2）：scope=global（或无 scope_id）＝''（租户共享）；asset/task＝该对象所有者（对象不存在/不可见时留 NULL，
-- 随后的 wscyber_tenant_zref_scope_id 报 WT005）。UPDATE 仅在 scope/scope_id 变化时重算。触发器名字序排在 zref 之前。
CREATE FUNCTION wscyber_rule_scope_owner() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    found_owner text;
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.scope = NEW.scope AND OLD.scope_id = NEW.scope_id THEN
        RETURN NEW;
    END IF;
    IF NEW.scope = 'asset' AND NEW.scope_id <> '' THEN
        SELECT owner_user_id INTO found_owner FROM webapi_assets WHERE id = NEW.scope_id;
    ELSIF NEW.scope = 'task' AND NEW.scope_id <> '' THEN
        SELECT owner_user_id INTO found_owner FROM webapi_tasks WHERE id = NEW.scope_id;
    ELSE
        found_owner := '';
    END IF;
    NEW.owner_user_id := found_owner;
    RETURN NEW;
END
$$;

-- 审计所有者（§15.2）：未显式给出时依次取任务所有者、资产所有者，仍无＝wscyber_current_owner()（平台事件多为 NULL）。
-- 租户共享设置的事件由应用显式写 ''（webapi auditSharedActions）。
CREATE FUNCTION wscyber_audit_owner() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.owner_user_id IS NULL AND NEW.task_id <> '' THEN
        SELECT owner_user_id INTO NEW.owner_user_id FROM webapi_tasks WHERE id = NEW.task_id;
    END IF;
    IF NEW.owner_user_id IS NULL AND NEW.asset_id <> '' THEN
        SELECT owner_user_id INTO NEW.owner_user_id FROM webapi_assets WHERE id = NEW.asset_id;
    END IF;
    IF NEW.owner_user_id IS NULL THEN
        NEW.owner_user_id := wscyber_current_owner();
    END IF;
    RETURN NEW;
END
$$;

-- ===== 2. 所有者列（归属用户的 59 张表；租户共享的 8 张表不加，见 pgschema owner.go SharedTables） =====
-- 先加列（不带默认值：已有行为 NULL＝无所有者、只有管理员/system 可见，回填见 §15.7），再给根表设默认值，避免按 STABLE 默认值改写全表。
ALTER TABLE aop_request_ledger ADD COLUMN owner_user_id text;
ALTER TABLE chat_aop_events ADD COLUMN owner_user_id text;
ALTER TABLE chat_sessions ADD COLUMN owner_user_id text;
ALTER TABLE raw_artifacts ADD COLUMN owner_user_id text;
ALTER TABLE webapi_approval_notes ADD COLUMN owner_user_id text;
ALTER TABLE webapi_approval_rules ADD COLUMN owner_user_id text;
ALTER TABLE webapi_approvals ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_credentials ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_egress ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_explore ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_scenarios ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_schedules ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_tasks ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_vuln_members ADD COLUMN owner_user_id text;
ALTER TABLE webapi_asset_vulns ADD COLUMN owner_user_id text;
ALTER TABLE webapi_assets ADD COLUMN owner_user_id text;
ALTER TABLE webapi_audit_events ADD COLUMN owner_user_id text;
ALTER TABLE webapi_authz_compares ADD COLUMN owner_user_id text;
ALTER TABLE webapi_auto_verify_runs ADD COLUMN owner_user_id text;
ALTER TABLE webapi_board_endpoints ADD COLUMN owner_user_id text;
ALTER TABLE webapi_board_facts ADD COLUMN owner_user_id text;
ALTER TABLE webapi_board_ingest ADD COLUMN owner_user_id text;
ALTER TABLE webapi_board_oracle_events ADD COLUMN owner_user_id text;
ALTER TABLE webapi_board_oracles ADD COLUMN owner_user_id text;
ALTER TABLE webapi_compact_usage ADD COLUMN owner_user_id text;
ALTER TABLE webapi_egress_flows ADD COLUMN owner_user_id text;
ALTER TABLE webapi_eval_usage ADD COLUMN owner_user_id text;
ALTER TABLE webapi_finding_revisions ADD COLUMN owner_user_id text;
ALTER TABLE webapi_findings ADD COLUMN owner_user_id text;
ALTER TABLE webapi_gate_decisions ADD COLUMN owner_user_id text;
ALTER TABLE webapi_judge_usage ADD COLUMN owner_user_id text;
ALTER TABLE webapi_notification_ops ADD COLUMN owner_user_id text;
ALTER TABLE webapi_notifications ADD COLUMN owner_user_id text;
ALTER TABLE webapi_notify_registrations ADD COLUMN owner_user_id text;
ALTER TABLE webapi_record_egress_proxy ADD COLUMN owner_user_id text;
ALTER TABLE webapi_record_tls_warning ADD COLUMN owner_user_id text;
ALTER TABLE webapi_replays ADD COLUMN owner_user_id text;
ALTER TABLE webapi_report_drafts ADD COLUMN owner_user_id text;
ALTER TABLE webapi_reports ADD COLUMN owner_user_id text;
ALTER TABLE webapi_requests ADD COLUMN owner_user_id text;
ALTER TABLE webapi_retest_results ADD COLUMN owner_user_id text;
ALTER TABLE webapi_retests ADD COLUMN owner_user_id text;
ALTER TABLE webapi_schedule_followups ADD COLUMN owner_user_id text;
ALTER TABLE webapi_schedule_options ADD COLUMN owner_user_id text;
ALTER TABLE webapi_schedule_run_followups ADD COLUMN owner_user_id text;
ALTER TABLE webapi_schedule_runs ADD COLUMN owner_user_id text;
ALTER TABLE webapi_subagent_reservations ADD COLUMN owner_user_id text;
ALTER TABLE webapi_subsession_usage ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_auto_verify ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_egress ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_explore ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_policies ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_policy_events ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_scenarios ADD COLUMN owner_user_id text;
ALTER TABLE webapi_task_subsessions ADD COLUMN owner_user_id text;
ALTER TABLE webapi_tasks ADD COLUMN owner_user_id text;
ALTER TABLE webapi_verification_results ADD COLUMN owner_user_id text;
ALTER TABLE webapi_verifications ADD COLUMN owner_user_id text;
ALTER TABLE webapi_vuln_triage ADD COLUMN owner_user_id text;

-- 根表：新行默认代表当前所有者落库（app.owner_user_id → app.user_id）。子表由继承触发器从父行复制；审计、审批规则用专用触发器。
ALTER TABLE chat_sessions ALTER COLUMN owner_user_id SET DEFAULT wscyber_current_owner();
ALTER TABLE aop_request_ledger ALTER COLUMN owner_user_id SET DEFAULT wscyber_current_owner();
ALTER TABLE raw_artifacts ALTER COLUMN owner_user_id SET DEFAULT wscyber_current_owner();
ALTER TABLE webapi_tasks ALTER COLUMN owner_user_id SET DEFAULT wscyber_current_owner();
ALTER TABLE webapi_assets ALTER COLUMN owner_user_id SET DEFAULT wscyber_current_owner();

-- ===== 3. 触发器 =====
-- 不可改：owner_user_id 只允许 NULL → 值（回填），值 → 他值 WT007（函数见第 1 步）。
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON aop_request_ledger FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON chat_aop_events FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON chat_sessions FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON raw_artifacts FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_approval_notes FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_approval_rules FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_approvals FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_credentials FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_egress FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_explore FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_scenarios FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_schedules FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_tasks FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_vuln_members FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_asset_vulns FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_assets FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_audit_events FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_authz_compares FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_auto_verify_runs FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_board_endpoints FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_board_facts FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_board_ingest FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_board_oracle_events FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_board_oracles FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_compact_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_egress_flows FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_eval_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_finding_revisions FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_findings FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_gate_decisions FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_judge_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_notification_ops FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_notifications FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_notify_registrations FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_record_egress_proxy FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_record_tls_warning FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_replays FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_report_drafts FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_reports FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_requests FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_retest_results FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_retests FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_schedule_followups FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_schedule_options FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_schedule_run_followups FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_schedule_runs FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_subagent_reservations FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_subsession_usage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_auto_verify FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_egress FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_explore FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_policies FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_policy_events FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_scenarios FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_task_subsessions FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_tasks FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_verification_results FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_verifications FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();
CREATE TRIGGER wscyber_owner_immutable BEFORE UPDATE OF owner_user_id ON webapi_vuln_triage FOR EACH ROW EXECUTE FUNCTION wscyber_tenant_immutable();

CREATE TRIGGER wscyber_audit_owner BEFORE INSERT ON webapi_audit_events FOR EACH ROW EXECUTE FUNCTION wscyber_audit_owner();
CREATE TRIGGER wscyber_rule_owner BEFORE INSERT OR UPDATE ON webapi_approval_rules FOR EACH ROW EXECUTE FUNCTION wscyber_rule_scope_owner();

-- ===== 4. 策略：归属用户的表 tenant_rw → owner_rw；审计 audit_rw =====
DROP POLICY tenant_rw ON aop_request_ledger;
CREATE POLICY owner_rw ON aop_request_ledger USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON chat_aop_events;
CREATE POLICY owner_rw ON chat_aop_events USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON chat_sessions;
CREATE POLICY owner_rw ON chat_sessions USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON raw_artifacts;
CREATE POLICY owner_rw ON raw_artifacts USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_approval_notes;
CREATE POLICY owner_rw ON webapi_approval_notes USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_approval_rules;
CREATE POLICY owner_rw ON webapi_approval_rules USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_approvals;
CREATE POLICY owner_rw ON webapi_approvals USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_credentials;
CREATE POLICY owner_rw ON webapi_asset_credentials USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_egress;
CREATE POLICY owner_rw ON webapi_asset_egress USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_explore;
CREATE POLICY owner_rw ON webapi_asset_explore USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_scenarios;
CREATE POLICY owner_rw ON webapi_asset_scenarios USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_schedules;
CREATE POLICY owner_rw ON webapi_asset_schedules USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_tasks;
CREATE POLICY owner_rw ON webapi_asset_tasks USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_vuln_members;
CREATE POLICY owner_rw ON webapi_asset_vuln_members USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_asset_vulns;
CREATE POLICY owner_rw ON webapi_asset_vulns USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_assets;
CREATE POLICY owner_rw ON webapi_assets USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_authz_compares;
CREATE POLICY owner_rw ON webapi_authz_compares USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_auto_verify_runs;
CREATE POLICY owner_rw ON webapi_auto_verify_runs USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_board_endpoints;
CREATE POLICY owner_rw ON webapi_board_endpoints USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_board_facts;
CREATE POLICY owner_rw ON webapi_board_facts USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_board_ingest;
CREATE POLICY owner_rw ON webapi_board_ingest USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_board_oracle_events;
CREATE POLICY owner_rw ON webapi_board_oracle_events USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_board_oracles;
CREATE POLICY owner_rw ON webapi_board_oracles USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_compact_usage;
CREATE POLICY owner_rw ON webapi_compact_usage USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_egress_flows;
CREATE POLICY owner_rw ON webapi_egress_flows USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_eval_usage;
CREATE POLICY owner_rw ON webapi_eval_usage USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_finding_revisions;
CREATE POLICY owner_rw ON webapi_finding_revisions USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_findings;
CREATE POLICY owner_rw ON webapi_findings USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_gate_decisions;
CREATE POLICY owner_rw ON webapi_gate_decisions USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_judge_usage;
CREATE POLICY owner_rw ON webapi_judge_usage USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_notification_ops;
CREATE POLICY owner_rw ON webapi_notification_ops USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_notifications;
CREATE POLICY owner_rw ON webapi_notifications USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_notify_registrations;
CREATE POLICY owner_rw ON webapi_notify_registrations USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_record_egress_proxy;
CREATE POLICY owner_rw ON webapi_record_egress_proxy USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_record_tls_warning;
CREATE POLICY owner_rw ON webapi_record_tls_warning USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_replays;
CREATE POLICY owner_rw ON webapi_replays USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_report_drafts;
CREATE POLICY owner_rw ON webapi_report_drafts USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_reports;
CREATE POLICY owner_rw ON webapi_reports USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_requests;
CREATE POLICY owner_rw ON webapi_requests USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_retest_results;
CREATE POLICY owner_rw ON webapi_retest_results USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_retests;
CREATE POLICY owner_rw ON webapi_retests USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_schedule_followups;
CREATE POLICY owner_rw ON webapi_schedule_followups USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_schedule_options;
CREATE POLICY owner_rw ON webapi_schedule_options USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_schedule_run_followups;
CREATE POLICY owner_rw ON webapi_schedule_run_followups USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_schedule_runs;
CREATE POLICY owner_rw ON webapi_schedule_runs USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_subagent_reservations;
CREATE POLICY owner_rw ON webapi_subagent_reservations USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_subsession_usage;
CREATE POLICY owner_rw ON webapi_subsession_usage USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_auto_verify;
CREATE POLICY owner_rw ON webapi_task_auto_verify USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_egress;
CREATE POLICY owner_rw ON webapi_task_egress USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_explore;
CREATE POLICY owner_rw ON webapi_task_explore USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_policies;
CREATE POLICY owner_rw ON webapi_task_policies USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_policy_events;
CREATE POLICY owner_rw ON webapi_task_policy_events USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_scenarios;
CREATE POLICY owner_rw ON webapi_task_scenarios USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_task_subsessions;
CREATE POLICY owner_rw ON webapi_task_subsessions USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_tasks;
CREATE POLICY owner_rw ON webapi_tasks USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_verification_results;
CREATE POLICY owner_rw ON webapi_verification_results USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_verifications;
CREATE POLICY owner_rw ON webapi_verifications USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));
DROP POLICY tenant_rw ON webapi_vuln_triage;
CREATE POLICY owner_rw ON webapi_vuln_triage USING (wscyber_can_see_owned(tenant_id, owner_user_id)) WITH CHECK (wscyber_can_see_owned(tenant_id, owner_user_id));

-- 审计（§15.2、Q18）：普通用户可见＝本人是操作者，或事件属本人对象，或租户共享设置事件（''）。
DROP POLICY tenant_rw ON webapi_audit_events;
CREATE POLICY audit_rw ON webapi_audit_events
    USING (wscyber_can_see(tenant_id) AND (COALESCE(current_setting('app.role', true), '') <> 'user'
           OR COALESCE(actor_user_id = NULLIF(current_setting('app.user_id', true), '') OR owner_user_id = '' OR owner_user_id = NULLIF(current_setting('app.user_id', true), ''), false)))
    WITH CHECK (wscyber_can_see(tenant_id) AND (COALESCE(current_setting('app.role', true), '') <> 'user'
           OR COALESCE(actor_user_id = NULLIF(current_setting('app.user_id', true), '') OR owner_user_id = '' OR owner_user_id = NULLIF(current_setting('app.user_id', true), ''), false)));

-- ===== 5. 索引（§15.3 第 4 步） =====
CREATE INDEX webapi_tasks_tenant_owner_created ON webapi_tasks (tenant_id, owner_user_id, created_at DESC);
CREATE INDEX webapi_assets_tenant_owner_updated ON webapi_assets (tenant_id, owner_user_id, updated_at DESC);
CREATE INDEX chat_sessions_tenant_owner_updated ON chat_sessions (tenant_id, owner_user_id, updated_at DESC);
CREATE INDEX webapi_notifications_tenant_owner_created ON webapi_notifications (tenant_id, owner_user_id, created_at DESC, id DESC);
CREATE INDEX webapi_approvals_tenant_owner_status ON webapi_approvals (tenant_id, owner_user_id, status, created_at DESC);
CREATE INDEX webapi_audit_events_tenant_owner_at ON webapi_audit_events (tenant_id, owner_user_id, at);
