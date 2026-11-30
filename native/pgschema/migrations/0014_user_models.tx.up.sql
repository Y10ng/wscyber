-- 0014（P6c，native/TENANCY.md §13.3、§16.1）：研究模型按用户。只增三张表，不改既有表与数据。
-- 三张表属于“用户/平台”而不是租户（没有 tenant_id）：个人模型档与当前档按用户，平台默认档是平台级单行。
-- 密钥只存密文（webapi secretBox，AES-256-GCM；个人档 AAD＝model:<档 id>，平台默认档 AAD＝model:platform:<档 id>），接口从不回显。
-- pgschema.UserTables 列出这三张表：不参与租户/所有者一致性测试与所有者回填（owner.go）。

CREATE TABLE webapi_model_profiles (
    id text PRIMARY KEY,
    owner_user_id text NOT NULL REFERENCES users (id),
    name text NOT NULL,
    provider text NOT NULL,
    base_url text NOT NULL DEFAULT '',
    api_key_cipher text NOT NULL DEFAULT '',
    model text NOT NULL,
    proxy text NOT NULL DEFAULT '',
    max_tokens integer NOT NULL DEFAULT 0,
    context_window integer NOT NULL DEFAULT 0,
    timeout integer NOT NULL DEFAULT 0,
    images boolean,
    created_at text NOT NULL,
    updated_at text NOT NULL,
    UNIQUE (owner_user_id, name)
);

-- 当前档与模型节点：active_profile_id ''＝未选（按规则回落平台默认或无可用模型）；node_id 为该用户的进程内模型节点 ID。
CREATE TABLE webapi_user_models (
    user_id text PRIMARY KEY REFERENCES users (id),
    active_profile_id text NOT NULL DEFAULT '',
    node_id text NOT NULL UNIQUE,
    updated_at text NOT NULL
);

-- 平台默认档（单行 id='default'）：llm_json 为上游 LLMConfig 的 protojson（多档 + 当前档，api_key 一律清空）；
-- keys_cipher 为 {档 id: 密文} 的 JSON。allow_users：没配个人档的普通用户可否用平台默认（§16.1 默认关闭）。
-- import_admin_pending：从旧 cyber.yaml 导入时还没有管理员，等首个管理员出现后再把档复制为其个人档（§13.7 步骤 2）。
CREATE TABLE webapi_platform_model (
    id text PRIMARY KEY CHECK (id = 'default'),
    llm_json text NOT NULL DEFAULT '',
    keys_cipher text NOT NULL DEFAULT '{}',
    allow_users boolean NOT NULL DEFAULT false,
    import_admin_pending boolean NOT NULL DEFAULT false,
    updated_at text NOT NULL
);

-- RLS：本人或 admin/system（管理员只经“各用户配置状态”接口读投影；接口从不回密文）。平台默认档：任何身份可读，只有 admin/system 可写。
ALTER TABLE webapi_model_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE webapi_model_profiles FORCE ROW LEVEL SECURITY;
CREATE POLICY owner_rw ON webapi_model_profiles
    USING (COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') OR owner_user_id = NULLIF(current_setting('app.user_id', true), ''))
    WITH CHECK (COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') OR owner_user_id = NULLIF(current_setting('app.user_id', true), ''));

ALTER TABLE webapi_user_models ENABLE ROW LEVEL SECURITY;
ALTER TABLE webapi_user_models FORCE ROW LEVEL SECURITY;
CREATE POLICY owner_rw ON webapi_user_models
    USING (COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') OR user_id = NULLIF(current_setting('app.user_id', true), ''))
    WITH CHECK (COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') OR user_id = NULLIF(current_setting('app.user_id', true), ''));

ALTER TABLE webapi_platform_model ENABLE ROW LEVEL SECURITY;
ALTER TABLE webapi_platform_model FORCE ROW LEVEL SECURITY;
CREATE POLICY platform_read ON webapi_platform_model FOR SELECT USING (true);
CREATE POLICY platform_write ON webapi_platform_model FOR ALL
    USING (COALESCE(current_setting('app.role', true), '') IN ('admin', 'system'))
    WITH CHECK (COALESCE(current_setting('app.role', true), '') IN ('admin', 'system'));

-- 会话所有者＝其模型节点的所有者（§13.2、§15.5：会话用谁的模型就记在谁名下）。chat_sessions 新行若开在某用户的模型节点上
-- （webapi_user_models.node_id），而身份给出的所有者是另一个人（管理员在他人会话上 ResetSession、按记录代他人发起），
-- admin/system 改记为节点所有者；普通用户不能在他人节点上建会话（应用层 OpenSession 已拒，这里兜底 42501）。
-- 所有者为 NULL（访问密钥、无主数据）保持 NULL；节点不是用户模型节点（外部节点）不处理。
CREATE FUNCTION wscyber_session_node_owner() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    node_owner text;
    caller_role text := COALESCE(current_setting('app.role', true), '');
BEGIN
    IF NEW.owner_user_id IS NULL OR NEW.owner_user_id = '' THEN
        RETURN NEW;
    END IF;
    -- 节点归属要看全部用户的行（普通用户在 RLS 下只看得到自己的）：本语句内临时以 system 查，查完还原。
    PERFORM set_config('app.role', 'system', true);
    SELECT user_id INTO node_owner FROM webapi_user_models WHERE node_id = NEW.node_id;
    PERFORM set_config('app.role', caller_role, true);
    IF node_owner IS NULL OR node_owner = NEW.owner_user_id THEN
        RETURN NEW;
    END IF;
    IF caller_role NOT IN ('admin', 'system') THEN
        RAISE EXCEPTION 'session node belongs to another user' USING ERRCODE = '42501';
    END IF;
    NEW.owner_user_id := node_owner;
    RETURN NEW;
END $$;
CREATE TRIGGER wscyber_session_node_owner BEFORE INSERT ON chat_sessions FOR EACH ROW EXECUTE FUNCTION wscyber_session_node_owner();
