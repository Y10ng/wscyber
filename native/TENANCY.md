# 登录与多租户：设计（P5–P7 权威）

> **11-29 起以 §16“个人工作区”为准**：界面不叫多租户，每个用户一个个人工作区（底层即租户），管理员可看全部。

状态：设计稿（2026-11-28，P5-D；同日补充 1：模型配置按用户，§13；补充 2：用户内隔离，§15；§12 已由主会话答复）。只写方案，不含实现。**P5–P7 以本文为准**；`POSTGRES.md` §4、§4.7、§9 中 P5–P7 部分作废（仅保留历史）。写作基线 HEAD `37571a0`（schema 9）；上游路径相对固定版本 `cyber-harness@f4b1fb2f`（模块缓存 `~/go/pkg/mod/github.com/chainreactors/cyber-harness@v0.0.0-20261109041610-f4b1fb2f3315/`）；本项目路径相对仓库根。

用户已定（11-22、11-28，不再讨论）：共享库 + `tenant_id` + RLS（FORCE），应用 DB 角色非超级用户、无 BYPASSRLS；两级角色（管理员＝平台级、不属租户、可切换进入任一租户；普通用户＝只属一个租户、可改本租户**共享设置**；**补充 2：普通用户只能看到、操作自己的业务数据**，§15），不加租户管理员；浏览器只做用户名口令（argon2id + 会话 cookie），认证层留扩展点；访问密钥只给节点/自动化（映射 system）；首个管理员 `wscyber-hub user add --admin`；漏洞编号租户内递增；企业微信 Webhook、运营通知、SLA 每租户；11-22 之后新增的配置全部按租户（代理档与默认出口、审批自定义规则〔原“全局”范围＝本租户范围〕、内置规则开关、审批判断模型连接与策略）；~~研究模型配置全局、仅管理员~~ → **11-28 补充改定：研究模型按用户配置**（每人自己的模型档，额度分开；会话用发起人的模型；管理员可另设可选的平台默认档；判断模型“沿用研究模型”＝沿用发起该调用的会话所有者的研究模型，见 §13）；开发期全新开始。

---

## 0. 结论速览

| # | 结论 | 节 |
|---|---|---|
| 1 | `wscyber_can_see` 改语义：**会话设了 `app.tenant_id` 就只见该租户（含 admin/system）**；未设租户时只有 admin/system 可见全部。否则 `WithSystem(ctx, t)` 不收窄，单行设置/“全局”规则会跨租户读到多行 | §2.1 |
| 2 | 新迁移 `0010_tenancy.tx.up.sql`：6 张单行设置表主键改 `(tenant_id, …)`、通知/审计改按任务/资产继承、请求账本与无归属用量可为平台级（NULL）、引用同租户触发器、漏洞编号计数器、索引前置 `tenant_id`、全部业务表 `ENABLE + FORCE RLS`。不改既有数据，现有行全属 `default` | §2.3 |
| 3 | **发现**：上游 Connect 路由（`/cyber.rpc.*`）不在 `/api/` 下，原生 `Auth.Middleware` 不鉴权也不设身份，只靠 `connectAuthInterceptor`（只返回 bool）；Application WS 与 `AOPService/Connect` 的连接 ctx 来自 `s.workContext`（`application.go:76-82`），**请求 ctx 上的身份全部丢失**。必须 overlay `auth.go`、`application.go`、`application_dispatch.go` | §3.3 |
| 4 | 无身份处理收紧：webapi 存储＝**报错**（例外：节点调用上下文按会话推断租户）；上游 overlay 存储＝`system` 跨租户（不再是 system+default），根表插入必须带租户；上游原生池会话级默认 `app.role=system` 兜住 `events.go:170` 的裸查询 | §3.7 |
| 5 | 管理员租户切换：**服务端会话内选中**（`user_sessions.active_tenant_id`，`POST /api/auth/tenant`），不用浏览器请求头——浏览器 WebSocket 不能带自定义头，且连接身份在升级时绑定。响应回显 `X-WSCyber-Tenant`，写请求带 `X-WSCyber-Expect-Tenant` 防多标签串写。请求头 `X-WSCyber-Tenant` 只对访问密钥 bearer（脚本）生效 | §6.5 |
| 6 | 管理员“全部租户视图”：列表/总览只读汇总；**对既有记录的操作按该记录的租户执行**（服务端把身份租户换成记录租户）；新建顶层对象与租户设置必须先选租户（409 `tenant_required`） | §7.2 |
| 7 | 普通用户不可用：平台默认模型档、节点 PTY、`agent-token`、节点 WS、平台管理接口；PTY 给 Hub 主机终端，必须仅管理员。普通用户可读写**自己的**模型档 | §7.1 |
| 8 | 全局写锁：**本期不收窄**，保留 `wscyber:webapi:write` + 等锁耗时日志；设计留作可选片 P5x | §9 |
| 9 | 最大残余风险：节点终端与 Hub 同主机同用户，Agent 可读 state-dir（访问密钥、连接串、加密密钥）——RLS 只隔离应用层，不是对恶意租户用户的安全边界 | §11 |
| 10 | 拆片：P5a 结构与 RLS → P5b 身份链路与入口 → P5c 后台与进程内状态 → P6a 登录后端 → P6b 登录前端（含租户切换器）→ **P6c/P6d 按用户模型（后端/前端）** → P7a 管理接口 → P7b 管理界面 → P8 节点隔离（部署） | §10 |
| 11 | **模型按用户**：上游节点是“每节点一个 Profile、全部会话共享一个 Provider 状态”（不是每会话一个 Profile），评估/压缩请求不带会话 ID，所以不用“单节点按请求路由 Provider”，而是**每个模型所有者一个进程内模型节点**（节点 = 所有者），会话按所有者开在其节点上；配置变化经 `ReloadProvider` 只影响之后的轮次；无需新增上游 overlay | §13 |
| 12 | **用户内隔离（补充 2）**：普通用户只见/只操作**自己的**任务、资产、普通对话及其下全部数据；租户内只共享设置（企业微信/运营通知、SLA、代理档与默认出口、本租户范围审批规则/内置开关/判断模型）。数据库层强制：根表 `owner_user_id` + 子表继承 + RLS（`role=user` 时租户且所有者）；落在独立片 **P6a2**（迁移 0012） | §15 |

术语：**身份** = `Identity{TenantID, UserID, Role}`（`patches/cyber/pkg/web/service/store_pg_identity.go`）；`system("")` = system 角色、不设租户（跨租户）；`system(t)` = `WithSystem(ctx, t)`；**全部租户视图** = admin 且未选租户；**T** = 需先选租户；**R** = 全部租户视图下只读汇总；**A** = 全部租户视图下可对既有记录操作（按记录租户执行）。

---

## 1. 现状事实（写作时）

| 事实 | 位置 |
|---|---|
| 0001 已有 `tenants/users/user_sessions/webapi_counters`、身份函数、继承/不可改触发器、各表 `tenant_rw` 策略（**未 ENABLE**）；种子租户 `default` | `native/pgschema/migrations/0001_baseline.tx.up.sql:7-124,747-895` |
| 0002–0009 新表沿用同写法（根表 `DEFAULT wscyber_require_tenant()`，子表继承触发器，策略已建未启用） | `0002`–`0009` |
| 现 `wscyber_can_see(x)` = `app.role IN ('admin','system') OR x = app.tenant_id`：admin/system **无论是否设租户都见全部** | `0001:28-31` |
| webapi `inTx` 每事务 `set_config` 身份；ctx 无身份＝`system + default` | `native/webapi/store_tx.go:46-90` |
| overlay 存储 `inTx` 同上；无身份＝`system + default` | `patches/cyber/pkg/web/service/store_pg_identity.go:58-79`、`store_sqlite.go:117-148` |
| webapi 代码里**没有任何** `WithSystem/WithIdentity` 调用；所有后台、节点路径都靠“无身份＝default” | `grep WithSystem native/webapi` 为 0 |
| 上游 `NewHandler` 用 `auth.Middleware(mux)` 包住全部路由；Middleware 只对 `/api/` 前缀鉴权，放行 `/health`、`/api/auth/{session,login,logout}` | 上游 `pkg/web/handler.go:52`、`pkg/web/service/auth.go:45-66` |
| Connect 各 Service 挂在根路径 `/cyber.rpc.<svc>/<Method>`，鉴权在 `connectAuthInterceptor`，用只含头的 `http.Request` 调 `Authenticate` 得到 bool | 上游 `pkg/web/connect.go:42-44,243-269`；本项目已注意到（`cmd/wscyber-hub/model_config.go:130`） |
| Application WS（`/api/aop/application/ws`）与 `AOPService/Connect` 都进 `ServeApplication(ctx, stream)`，但连接用 `aopconn.NewConnection(workCtx, …)`，`workCtx` 派生自 `context.Background()`；请求 ctx 只用于 `AfterFunc(ctx, connection.Close)` | 上游 `service/application.go:73-94`、`service/service.go:76,251-259`、`service/endpoints.go:19-35` |
| WS 内 OpenSession/RunTurn/CancelTurn/CloseSession/ListEvents/guardrail/JEV/Upload 都用连接 ctx 调 `store.GetSession(ctx, …)`；WatchEvents 先 `SubscribeSessionEvents(session_id)`（内存订阅，不经存储）；命令用 `ExecuteSessionCommand(session, line)`→`GetSession(context.Background())`；PTY 按 `node_id` 直通节点终端 | 上游 `application_dispatch.go:121-336`、`api/session.go:654-724`、`commands.go:227`、`guardrail.go:28`、`jev.go:24`、`session.go:176` |
| 上游后台路径一律 `context.Background()`：事件持久化、制品归档、recap 等；`events.go:170` 直接 `s.store.orm` 裸查询（无事务、无 GUC） | 上游 `events.go:70,88,93,128,165,170-175`、`agents_mux.go:262` |
| 单访问密钥：bearer 或 `cyber_session` cookie（值＝密钥派生）；`/api/auth/agent-token` 把密钥发给浏览器 | 上游 `service/auth.go:14-133` |
| 节点工作目录在 state-dir 内（`model-node-*`），终端工具以 Hub 进程用户运行 | `native/cmd/wscyber-hub/model_product.go:232`、`model_node.go:477` |
| 研究模型配置在 state-dir `model-config/cyber.yaml`，经上游 ConfigService 读写；判断模型“沿用研究模型”经 `SetResearchModelReader` 现读 | `cmd/wscyber-hub/main.go:329`、`webapi/judge.go:160-191` |
| 正式模型节点：一个进程内节点 `wscyber-model-node`，上游节点循环只建**一个** Profile（`PrimarySessionID=main REPL`），图变化才重建；节点内全部会话共用该 Profile 的 `provider.State`，会话在轮次边界读 `State.Current()`；Hub 配置广播走 `ReloadProvider` 原地替换 | `cmd/wscyber-hub/model_product.go:40-188,228-277`；上游 `pkg/node/agent.go:45-200`、`agent/session/session.go:575-607,1029-1036` |
| 执行请求带 `ChatCompletionRequest.SessionID`；Goal 评估（`agent/evaluator/evaluator.go:147`）与上下文压缩（`agent/compact.go:292`）请求不带——所以 `eval_usage.go`/`compact_usage.go` 只能按认领原文或“恰一个会话在压缩”归属 | 上游 `agent/retry.go:291-300` |

---

## 2. 数据层

### 2.1 身份函数新语义（0010 `CREATE OR REPLACE`）

```sql
-- 设了租户：任何角色都只见该租户（含 admin/system），NULL 租户行不可见。
-- 未设租户：只有 admin/system 见全部（全部租户视图、跨租户后台扫描）；user 不可能无租户（应用层拒绝）。
CREATE OR REPLACE FUNCTION wscyber_can_see(row_tenant text) RETURNS boolean
    LANGUAGE sql STABLE PARALLEL SAFE AS $$
  SELECT CASE WHEN wscyber_current_tenant() IS NOT NULL
              THEN COALESCE(row_tenant = wscyber_current_tenant(), false)
              ELSE COALESCE(current_setting('app.role', true), '') IN ('admin', 'system') END $$;
```

| 策略 | 新语义 |
|---|---|
| `tenant_rw`（全部业务表） | 用上式；`USING` 与 `WITH CHECK` 相同 |
| `tenant_self ON tenants` | `USING`：未设租户且 admin/system → 全部；否则 `id = 当前租户`。`WITH CHECK`：admin/system 且未设租户（管理接口以 `admin("")` 执行，§7.3） |
| `user_self ON users` | `USING`：未设租户且 admin/system → 全部；否则 `id = app.user_id`。`WITH CHECK`：同 tenants |
| `system_only ON user_sessions` | 不变（只有 system；登录、会话校验、踢下线都以 `system("")` 执行） |

后果（实施必须知道）：
- 继承触发器 `wscyber_inherit_tenant` 是 SECURITY INVOKER，父行查询受 RLS：设了租户 t 时找不到他租户父行 → `WT003`（不泄露存在性以外信息）；`system("")`/`admin("")` 能找到任意父行并继承其租户。
- `INSERT … ON CONFLICT DO UPDATE` 遇到不可见冲突行会直接报 RLS 错误；`DO NOTHING` 静默不插。两者都要按 §2.4 处理。
- 未设租户的 admin/system 插根表 → `WT001`；webapi 统一映射为 409 `{"error":"tenant_required"}`。

### 2.2 全表清单（0001–0009，共 70 张业务表 + 4 张身份表）

公共 P5 改动（每张业务表，表内不再重复）：`ALTER TABLE … ENABLE ROW LEVEL SECURITY; ALTER TABLE … FORCE ROW LEVEL SECURITY;`（策略已在各迁移建好，语义随 §2.1 更新）。“当前来源”指现在写入时 `tenant_id` 实际从哪来（P5 前全部等于 `default`）。“P5 来源”指 P5 后的权威来源。

缩写：根·GUC＝`DEFAULT wscyber_require_tenant()`；子·X(列)＝继承触发器从 X 取；+回退＝外键列为空时回退 GUC；会话推断＝节点调用按会话→租户解析出 `system(t)`（§3.6）。

**身份表（0001）**

| 表 | 归属 | P5/P6 改动 | 所有者归属（P6a2，§15） |
|---|---|---|---|
| `tenants` | 平台 | ENABLE+FORCE；`tenant_self` 新语义；P7 增 `updated_at text NOT NULL DEFAULT ''`（0011） | —（平台） |
| `users` | 平台（user 必有 `tenant_id`，admin 为 NULL） | ENABLE+FORCE；P6（0011）增 `must_change_password boolean NOT NULL DEFAULT false`、`password_changed_at text NOT NULL DEFAULT ''`、`last_login_at text NOT NULL DEFAULT ''` | —（平台；本人可见自己） |
| `user_sessions` | 平台（仅 system） | ENABLE+FORCE；P6（0011）增 `active_tenant_id text REFERENCES tenants(id)`（仅 admin 用，NULL＝全部租户视图）、`idle_expires_at text NOT NULL` | —（仅 system） |
| `webapi_counters` | 根（显式 `tenant_id`） | 启用；P5 用于漏洞编号（§2.4） | 租户共享（无列） |

**上游原生四表（0001）**

| 表 | 归属 | 当前来源 | P5 来源 | P5 额外改动 | 所有者归属（P6a2，§15） |
|---|---|---|---|---|---|
| `chat_sessions` | 根·GUC | 无身份＝default（WS 连接 ctx 无身份） | `OpenSession` 的 ctx 身份（WS/Connect 经 §3.3 携带；webapi 启动会话用记录租户） | overlay `CreateSession` 无租户直接报错（不等 WT001） | **根·所有者**：`DEFAULT wscyber_current_owner()`；研究/验证/复测/报告会话＝任务所有者，普通对话＝创建者 |
| `chat_aop_events` | 子·chat_sessions(session_id) | 触发器 | 同（overlay 无身份＝`system("")`，触发器取会话租户） | 无 | 子·chat_sessions |
| `aop_request_ledger` | 根·GUC | 请求 ctx（现无身份＝default） | 请求 ctx 身份；全部租户视图下为 NULL（平台级，仅 admin/system 可见） | 0010：`tenant_id` 去 NOT NULL，默认改 `wscyber_current_tenant()` | 根·所有者（发起请求者；全部租户视图下的管理员＝本人） |
| `raw_artifacts` | 根·GUC | 节点归档 `Background` ＝default；浏览器 `SyncArtifacts` ＝请求 | 节点归档：overlay 按事件 `session_id` 查会话租户，分组以 `system(t)` 写；浏览器：请求身份 | 无 DDL | 按事件会话所有者（overlay 与租户同法分组写） |

**webapi 0001（44 张）**

| 表 | 归属 | 当前来源 | P5 来源 / 额外改动 | 所有者归属（P6a2，§15） |
|---|---|---|---|---|
| `webapi_tasks` | 根·GUC | HTTP（无身份＝default）、计划 | HTTP 身份；资产发起/计划＝资产租户；`taskModel` 增 `TenantID bun:",scanonly"` | **根·所有者**：创建者；从资产发起/计划＝资产所有者 |
| `webapi_assets` | 根·GUC | HTTP | HTTP 身份；模型增 `TenantID` scanonly | **根·所有者**：创建者 |
| `webapi_asset_credentials` | 子·assets(asset_id) | 触发器 | 同；客户端 `cid` 撞库 → 409（§2.4） | 子·webapi_assets |
| `webapi_asset_explore` | 子·assets(asset_id) | 触发器 | 同 | 子·webapi_assets |
| `webapi_asset_scenarios` | 子·assets(asset_id) | 触发器 | 同 | 子·webapi_assets |
| `webapi_asset_schedules` | 子·assets(asset_id) | 触发器 | 同 | 子·webapi_assets |
| `webapi_asset_tasks` | 子·tasks(task_id) | 触发器 | 同；0010 加引用同租户：`asset_id`→assets | 子·webapi_tasks；引用同所有者：`asset_id` |
| `webapi_asset_vuln_members` | 子·assets(asset_id) | 触发器 | 同；0010 加引用同租户：`finding_id`→findings、`task_id`→tasks（人工归并由用户给 finding_id） | 子·webapi_assets；引用同所有者：`finding_id`、`task_id` |
| `webapi_asset_vulns` | 子·assets(asset_id) | 触发器 | 同 | 子·webapi_assets |
| `webapi_audit_events` | 根·`DEFAULT wscyber_current_tenant()`（可 NULL） | GUC（节点/后台 = default） | 0010：新触发器 `wscyber_audit_tenant`：`tenant_id` 为空时依次取 `task_id`→tasks、`asset_id`→assets、GUC，仍无＝NULL（平台级）；P6 增 `actor_user_id text NOT NULL DEFAULT ''`、`actor_name text NOT NULL DEFAULT ''`（0011） | 专用 `wscyber_audit_owner`：对象所有者（task→asset）；租户共享设置事件＝`''`（租户共享）；另有 `actor_user_id`；策略：本人是 actor 或 owner（或 `''`） |
| `webapi_authz_compares` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_board_endpoints` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_board_facts` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_board_ingest` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_board_oracle_events` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_board_oracles` | 子·tasks | 触发器 | 同（编号任务内，不变） | 子·webapi_tasks |
| `webapi_egress_flows` | 子·tasks +回退 | 触发器；普通对话 task 空＝GUC(default) | 普通对话＝会话推断 | 子·webapi_tasks +回退（普通对话＝会话所有者） |
| `webapi_finding_revisions` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_findings` | 子·tasks | 触发器；编号 `MAX(number)+1`（`finding_store.go:211`） | 编号改计数器（§2.4）；唯一 `(tenant_id, number)` 已在 | 子·webapi_tasks |
| `webapi_notification_ops` | 子·notifications(notification_id) | 触发器 | 同 | 子·webapi_notifications |
| `webapi_notifications` | 根·GUC | 节点/后台/HTTP（default） | 0010：去默认值，加继承触发器 `tasks(task_id)` +回退（周报等无任务＝GUC，周报以 `system(t)` 写） | 子·webapi_tasks +回退（资产类＝资产所有者；周报＝`''` 租户共享） |
| `webapi_notify_ops_settings` | 根·GUC，单行 PK `id` | HTTP | 0010：PK 改 `(tenant_id, id)`；`ON CONFLICT (tenant_id, id)`（`notify_ops_store.go:67`） | 租户共享（无列） |
| `webapi_notify_settings` | 根·GUC，单行 PK `id` | HTTP | 0010：PK 改 `(tenant_id, id)`；`notify_store.go:78`、`notify_ops_store.go:62`；Webhook 密文 AAD 见 §2.4 | 租户共享（无列） |
| `webapi_replays` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_report_drafts` | 子·reports(report_id) | 触发器 | 同 | 子·webapi_reports |
| `webapi_reports` | 子·tasks | 触发器 | 同；客户端 `report_id` 撞库 → 409 | 子·webapi_tasks |
| `webapi_requests` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_retest_results` | 子·retests(retest_id) | 触发器 | 同 | 子·webapi_retests |
| `webapi_retests` | 子·tasks | 触发器 | 同；客户端 `retest_id` 撞库 → 409 | 子·webapi_tasks |
| `webapi_schedule_followups` | 子·schedule_runs(run_id) | 触发器 | 同 | 子·webapi_schedule_runs |
| `webapi_schedule_options` | 子·assets | 触发器 | 同 | 子·webapi_assets |
| `webapi_schedule_run_followups` | 子·assets | 触发器 | 同 | 子·webapi_assets |
| `webapi_schedule_runs` | 子·assets | 触发器 | 同 | 子·webapi_assets |
| `webapi_subagent_reservations` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_subsession_usage` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_task_explore` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_task_policies` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_task_policy_events` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_task_scenarios` | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_task_subsessions` | 子·tasks | 触发器 | 同（也是“子会话→租户”推断来源，§3.6） | 子·webapi_tasks |
| `webapi_verification_results` | 子·verifications(verification_id) | 触发器 | 同 | 子·webapi_verifications |
| `webapi_verifications` | 子·tasks | 触发器 | 同；客户端 `verification_id` 撞库 → 409 | 子·webapi_tasks |
| `webapi_vuln_sla` | 根·GUC，单行 PK `id=1` | HTTP | 0010：PK 改 `(tenant_id, id)`；`triage.go:143` | 租户共享（无列） |
| `webapi_vuln_triage` | 子·assets +回退（`finding:` 条目 asset 为空＝GUC） | 触发器/GUC | 0010：换成专用触发器：asset 非空取资产，否则取 `finding:<id>` 的 finding 租户（解析 vuln_key 前缀）；全部租户视图下定级无资产候选才不会 WT001 | 专用（同租户：资产 / `finding:` 条目的 finding） |

**0002–0009（22 张）**

| 表 | 迁移 | 归属 | 当前来源 | P5 来源 / 额外改动 | 所有者归属（P6a2，§15） |
|---|---|---|---|---|---|
| `webapi_approvals` | 0002 | 子·tasks +回退 | 触发器；无任务调用＝GUC | 无任务＝会话推断；0010 索引 `webapi_approvals_status_created` 已含 tenant，不改 | 子·webapi_tasks +回退（普通对话＝会话所有者） |
| `webapi_notify_registrations` | 0002 | 子·approvals(approval_id) +回退 | 审批随审批；计划失败（approval 空）＝GUC | 计划失败在调度器 `system(asset.tenant)` 下写 | 子·webapi_approvals +回退（计划失败＝资产所有者） |
| `webapi_eval_usage` | 0003 | 子·tasks +回退 | 未归属＝GUC(default) | 归属＝会话推断；**未归属＝平台级 NULL**（0010 去 NOT NULL；触发器回退允许 NULL）——待决 Q2 | 子·webapi_tasks +回退（节点所有者） |
| `webapi_proxies` | 0004 | 根·GUC | HTTP | 唯一 `(tenant_id, name)` 已在；模型增 `TenantID` scanonly | 租户共享（无列）；引用计数以 `system(t)` 统计 |
| `webapi_egress_settings` | 0004 | 根·GUC，单行 `id='default'` | HTTP | 0010：PK 改 `(tenant_id, id)`；`egress_proxy.go:669`；引用同租户：`default_proxy_id`→proxies | 租户共享（无列） |
| `webapi_asset_egress` | 0004 | 子·assets | 触发器 | 0010 引用同租户：`proxy_id`→proxies | 子·webapi_assets |
| `webapi_task_egress` | 0004 | 子·tasks | 触发器 | 0010 引用同租户：`proxy_id`→proxies | 子·webapi_tasks |
| `webapi_record_egress_proxy` | 0004 | 子·tasks +回退 | 普通对话＝GUC | 普通对话＝会话推断 | 子·webapi_tasks +回退（会话所有者） |
| `webapi_record_tls_warning` | 0005 | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_compact_usage` | 0006 | 子·tasks +回退 | 未归属＝GUC | 同 `webapi_eval_usage`（未归属＝平台级 NULL） | 子·webapi_tasks +回退（节点所有者） |
| `webapi_task_auto_verify` | 0007 | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_auto_verify_runs` | 0007 | 子·tasks | 触发器 | 同 | 子·webapi_tasks |
| `webapi_approval_rules` | 0008 | 根·GUC | HTTP（scope=global 实为全表） | “全局”＝本租户范围（规则行本就带租户，靠 §2.1 收窄）；0010 索引改 `(tenant_id, scope, scope_id)`；引用同租户：scope=asset→assets、scope=task→tasks（专用触发器）。接口文案“全局”改“本租户全部任务” | 专用 `wscyber_rule_scope_owner`：scope=global＝`''`（租户共享）；asset/task＝该对象所有者 |
| `webapi_approval_builtin_state` | 0008 | 根·GUC，PK `rule_id` | HTTP | 0010：PK 改 `(tenant_id, rule_id)`；`approval_rules_http.go:392` `ON CONFLICT (tenant_id, rule_id)` | 租户共享（无列） |
| `webapi_gate_decisions` | 0008 | 子·tasks +回退 | 触发器/GUC | 无任务＝会话推断；0010 索引 `webapi_gate_decisions_created` 改 `(tenant_id, created_at DESC)` | 子·webapi_tasks +回退（会话所有者） |
| `webapi_approval_notes` | 0008 | 子·approvals | 触发器 | 同 | 子·webapi_approvals |
| `webapi_judge_settings` | 0009 | 根·GUC，单行 `id='default'` | HTTP | 0010：PK 改 `(tenant_id, id)`；`judge_http.go:222`；密钥 AAD 见 §2.4 | 租户共享（无列） |
| `webapi_judge_usage` | 0009 | 子·tasks +回退 | 测试连接/试一试 task 空＝GUC | 同（试一试/测试在用户租户内，GUC 即本租户） | 子·webapi_tasks +回退（调用者） |

（0001 原生 4 + webapi 44 + 0002–0009 共 22 = 70 张业务表；另有迁移表 `wscyber_migrations`、`wscyber_migration_locks` 不启用 RLS。）

### 2.3 迁移 0010（P5a）与 0011（P6a/P7a）内容

`0010_tenancy.tx.up.sql`（首发前最后一次修改既有对象；之后恢复“只增不改”）：

| 顺序 | 内容 |
|---|---|
| 1 | 数据步骤（**在 ENABLE 之前**，迁移以库属主运行，FORCE 后属主也受约束）：`INSERT INTO webapi_counters (tenant_id, name, value) SELECT tenant_id, 'finding_number', MAX(number) FROM webapi_findings GROUP BY tenant_id ON CONFLICT DO NOTHING` |
| 2 | 6 张单行表 PK：`ALTER TABLE … DROP CONSTRAINT …_pkey, ADD PRIMARY KEY (tenant_id, id)`（`webapi_notify_settings`、`webapi_notify_ops_settings`、`webapi_vuln_sla`、`webapi_egress_settings`、`webapi_judge_settings`）；`webapi_approval_builtin_state` 为 `(tenant_id, rule_id)` |
| 3 | 可空：`aop_request_ledger.tenant_id`、`webapi_eval_usage.tenant_id`、`webapi_compact_usage.tenant_id` 去 NOT NULL；`aop_request_ledger` 默认改 `wscyber_current_tenant()`；两张用量表的继承触发器换为“回退允许 NULL”的变体 `wscyber_inherit_tenant_nullable` |
| 4 | `webapi_notifications`：`ALTER COLUMN tenant_id DROP DEFAULT`，加 `wscyber_tenant_inherit`（tasks, id, task_id） |
| 5 | `webapi_audit_events`：加 `wscyber_audit_tenant` BEFORE INSERT（task → asset → GUC → NULL） |
| 6 | `webapi_vuln_triage`：替换继承触发器为 `wscyber_triage_tenant`（asset 非空 → 资产；`finding:` 前缀 → finding） |
| 7 | 引用同租户 `wscyber_ref_same_tenant(ref_table, ref_column, child_column)` BEFORE INSERT OR UPDATE（值为空跳过；引用行不存在或租户 ≠ `NEW.tenant_id` → `WT005`）。触发器名 `wscyber_tenant_zref_<col>`（字母序排在 `wscyber_tenant_inherit` 之后，PG 按名字序触发，保证先继承再核对）。挂：`webapi_task_egress.proxy_id`、`webapi_asset_egress.proxy_id`、`webapi_egress_settings.default_proxy_id`、`webapi_asset_tasks.asset_id`、`webapi_asset_vuln_members.finding_id`、`webapi_asset_vuln_members.task_id`；`webapi_approval_rules` 用专用 `wscyber_rule_scope_tenant`（按 scope 选表） |
| 8 | `CREATE OR REPLACE` `wscyber_can_see`；`DROP/CREATE POLICY` `tenant_self`、`user_self`（§2.1） |
| 9 | 索引：`webapi_approval_rules_scope` → `(tenant_id, scope, scope_id)`；`webapi_gate_decisions_created` → `(tenant_id, created_at DESC)` |
| 10 | 全部 70 张业务表 + `tenants`、`users`、`user_sessions`、`webapi_counters`：`ENABLE` + `FORCE ROW LEVEL SECURITY` |

`0011_login.tx.up.sql`（P6a，只增）：§2.2 身份表与审计的新列；`user_sessions_active_tenant` 索引。P7a 若需 `tenants.updated_at` 并入 0011 或 0012。

`0012_owner.tx.up.sql`（P6a2，§15.3）：所有者列、继承、策略、索引。`0013_user_models.tx.up.sql`（P6c，只增）：见 §13.3（模型档、用户模型选择、平台默认档）。

`buildinfo.SchemaVersion` 跟随迁移最大版本（既有机制）。

### 2.4 编号、唯一性、客户端指定 ID、密文

| 项 | 方案 |
|---|---|
| 漏洞编号 | `INSERT INTO webapi_counters (tenant_id, name, value) VALUES (?task.tenant, 'finding_number', 1) ON CONFLICT (tenant_id, name) DO UPDATE SET value = webapi_counters.value + 1 RETURNING value`，在候选首次落号的写事务内；`tenant_id` 显式给出（不依赖 RLS 范围下的 `MAX`） |
| Oracle 编号 | 任务内 `MAX+1`，在全局写锁下，不变 |
| 其它唯一索引 | 含随机/任务/会话 ID 的保持全局唯一；`webapi_proxies_name (tenant_id, name)` 已按租户；`users.username`、`tenants.name` 全局唯一 |
| 客户端指定 ID（`PUT /tasks/{id}`、`PUT /assets/{id}`、`…/credentials/{cid}`、`…/verifications/{vid}`、`…/retests/{rid}`、`…/reports/{rid}`、`PUT /assets/{id}/tasks/{task_id}`、上游 OpenSession 的 `session_id`） | 主键全局；他租户已占用时 `ON CONFLICT DO NOTHING` 插不进、回读不可见 → 统一返回 **409 `{"error":"id_taken"}`**（不区分“他租户占用”与其它，ID 由前端随机生成，碰撞即异常）。上游 OpenSession 撞库表现为 `OPEN_SESSION_FAILED`，接受 |
| 密文 AAD | 资产凭据（asset_id+cid）、代理（proxy:<id>）本就绑定随机行 ID，不改。Webhook（常量 AAD）与判断模型（`judge:default`）在多租户下同一密文可被挪到他租户行：新写入 AAD 改为 `…:<tenant_id>`；读取时先试新 AAD，`default` 租户再试旧 AAD（现有预览数据免重填） |

### 2.5 升级与 `default` 租户数据保留

- 0010/0011 不改任何业务数据；现有全部行 `tenant_id='default'`，升级后即“默认租户”的数据；`default` 可在 P7 改显示名，ID 不变。
- 升级步骤（预览/首发）：停 Hub → 换二进制 → `serve` 启动自动迁移到 11 → `wscyber-hub user add --admin …` 建首个管理员 → 管理员登录、在用户页给 `default` 建普通用户。开发期按 11-26 决定不 dump；首发时恢复“升级前 `pg_dump`”。
- 运行中的计划/自动验证不受影响（都属 `default`）。旧浏览器 `cyber_session`（访问密钥派生值）升级后查不到会话 → 401 → 登录页。

---

## 3. 身份链路

### 3.1 链路总览（P6 后）

```
浏览器 cookie / 脚本 bearer
  → overlay Auth.Middleware（包住整个 mux，handler.go:52）
      解析身份：用户会话 → user(t)/admin(active_tenant|"")；访问密钥 bearer → system(X-WSCyber-Tenant|"")
      鉴权门：/api/ 与 /cyber.rpc. 前缀无身份 → 401；路径策略（§7.1）不允许 → 403
      r = r.WithContext(WithIdentity(可取消 ctx, id))；登记可取消句柄（踢下线用）
  ├─ webapi HTTP 处理器：r.Context() → taskStore.read/write → inTx set_config
  ├─ Connect 一元/流：connect-go 以 r.Context() 调处理器 → api.* → overlay store inTx
  ├─ /api/aop/application/ws 与 AOPService/Connect：ServeApplication(ctx) → overlay application.go
  │     把 IdentityFrom(ctx) 复制到连接 ctx（workCtx 派生）→ 各消息处理用连接 ctx
  └─ /api/aop/node/ws：仅访问密钥 → system("")
节点内（同进程模型节点）工具/钩子/出口/观察者：ctx 无 HTTP 身份 → 按调用会话推断 system(t)（§3.6）
后台 goroutine：显式 system("") 扫描 + system(t) 逐条处理（§5）
上游后台 context.Background()：overlay 视为 system("")
```

### 3.2 HTTP 中间件

| 阶段 | 行为 |
|---|---|
| P5（占位，overlay `auth.go` 第一版） | 保留单访问密钥：浏览器 cookie（访问密钥派生值）→ `admin("default")`；bearer → `system(hdr)`，`hdr`=`X-WSCyber-Tenant`（须存在且未归档，否则 400），无头＝`system("")`；`/api/aop/node/ws` 一律 `system("")`。身份在**所有路径**上解析并挂 ctx（不止 `/api/`），门禁覆盖 `/api/` 与 `/cyber.rpc.` |
| P6（正式） | 用户会话 cookie → 查 `user_sessions`+`users`（`system("")` 身份，带 30s 进程内缓存，吊销时显式清除）；bearer 访问密钥同 P5；浏览器不再接受访问密钥登录 |
| 公开路径 | `/health`、`GET /api/auth/session`、`POST /api/auth/login`、`POST /api/auth/logout`、静态与 SPA 回退：不要求身份；这些处理器不读租户数据（会话接口内部以 `system("")` 查用户表） |
| 回显 | 已鉴权的 `/api/` 响应加 `X-WSCyber-Tenant: <租户 id>`（全部租户视图为 `*`） |
| 期望头 | 浏览器非 GET 请求带 `X-WSCyber-Expect-Tenant`；与当前会话租户不符 → 409 `tenant_changed`（防多标签切换后旧页面写入新租户） |

`connectAuthInterceptor` 仍会再调一次 `Authenticate(只含头的请求)`：overlay 的 `Authenticate` 必须只依赖请求头（cookie 头在内）工作，命中同一缓存，不额外查库。

### 3.3 Connect 与 WebSocket（必须的上游替换）

| 问题 | 修法（overlay 整文件替换，最小差异） |
|---|---|
| `/cyber.rpc.*` 不经 Middleware 鉴权、无身份 | `auth.go` 的 Middleware 对所有路径解析身份，门禁覆盖 `/cyber.rpc.` 前缀 |
| `ServeApplication` 用 `workCtx`，丢请求身份 | `application.go`：`workCtx, admitted := s.beginWork()` 之后 `if id, ok := IdentityFrom(ctx); ok { workCtx = WithIdentity(workCtx, id) }`（一处 hunk）；原有 `AfterFunc(ctx, connection.Close)` 保证 Middleware 取消请求 ctx 时连接关闭（踢下线） |
| WatchEvents 内存订阅不核对会话归属 | `application_dispatch.go` WatchEvents 分支：先 `s.store.GetSession(ctx, id)`，不可见 → `fail(…,"WATCH_EVENTS_FAILED", not found)`，不订阅 |
| 命令 `ExecuteSessionCommand` 用 `Background` 查会话 | 同文件 handleCommand：调用前 `s.store.GetSession(ctx, request.SessionId)` |
| PTY 直通节点终端（Hub 主机 shell） | 同文件 handlePTY：`IdentityFrom(ctx).Role` 不是 admin/system → `fail("PTY_DENIED")` |
| OpenSession 无租户 | 连接 ctx 带身份后由 GUC 填；全部租户视图 → `WT001` → `OPEN_SESSION_FAILED`（前端提示先选租户） |
| guardrail Pending/Resolve、JEV、Upload、RunTurn、CancelTurn、CloseSession、ListEvents、Reset/Delete/Update/GetSession | 已用 `store.GetSession(ctx, …)`；连接/请求 ctx 带身份后 RLS 自然拒绝他租户（NOT_FOUND）——无需改上游 |
| `SessionService/ListCommands` | 只返回会话所在节点的命令菜单，不含业务数据；接受（不改） |
| 子 Agent 会话 | Hub 无会话行，WatchEvents 守卫后任何人都订阅不到（UI 已不依赖） |

### 3.4 webapi 存储身份规则（`native/webapi/store_tx.go`）

| 情形 | 规则 |
|---|---|
| ctx 有显式身份 | 照用；`user` 必须带租户；admin 未选租户＝全部租户视图 |
| ctx 无显式身份，但有节点调用上下文（`operation.InvocationFromContext(ctx).SessionID` 非空） | 解析会话租户 → `system(t)`（§3.6） |
| 其它无身份 | **返回错误** `errNoIdentity`（编程错误，日志带调用点）；不再回退 default |
| 写事务 | 锁仍是全局 `wscyber:webapi:write`（§9） |
| 单行设置读写 | 函数签名改为显式 `tenantID`（`vulnSLA(ctx, t)`、`notifySettings(ctx, t)`、`opsSettings(ctx, t)`、`egressSettings(ctx, t)`、`judgeSettings(ctx, t)`、`builtinState(ctx, t)`），SQL 带 `tenant_id = ?`；全部租户视图需要聚合时按记录租户分组取（总览/漏洞列表的 SLA） |
| 全部租户视图下对既有记录操作 | 处理器读到记录后 `ctx = asRecordTenant(ctx, rec.TenantID)`：身份为 `admin("")` 时换成 `admin(rec.TenantID)`，后续写（含启动会话、推送入队、审计）落记录租户；其它身份不变 |
| 根表插入遇 `WT001` | 映射 409 `tenant_required`；`WT005`（引用他租户）→ 400 `{"error":"引用的对象不存在"}` |

### 3.5 上游 overlay 存储身份规则（`store_pg_identity.go` / `store_sqlite.go`）

| 情形 | 规则 |
|---|---|
| ctx 有身份 | 照用（同 webapi 校验） |
| 无身份 | `system("")`（跨租户）。原因：上游后台一律 `Background`（事件、制品、recap、会话查找），且需要跨租户 |
| `CreateSession` | 身份无租户 → 返回 `ErrTenantRequired`（不靠 WT001 报晦涩错误） |
| `archiveArtifactEvents`（节点制品） | 按事件 `SessionId` 分组，`SELECT tenant_id FROM chat_sessions WHERE id=?` 后在 `system(t)` 下插入；会话不存在的制品丢弃并记日志（与“删会话后迟到事件”一致） |
| 原生池会话默认 | `RuntimeParams["app.role"]="system"`（`store_sqlite.go` 打开池处）：兜住 `events.go:170` 不经事务的裸查询；事务内 `set_config(…, true)` 覆盖。实施时先测启动参数可设自定义 GUC，不行改 `options=-c app.role=system` |
| 事件游标 | 不变（`eventMu` + advisory lock） |

### 3.6 节点侧身份推断（webapi）

- 统一入口 `c.sessionTenant(ctx, sessionID) (string, error)`：`system("")` 下依次查 `chat_sessions.tenant_id`、`webapi_task_subsessions`（子会话无 Hub 会话行）→ 任务租户；结果进进程内 LRU（租户不可改，WT004 保证，缓存永不过期，只按容量淘汰）。
- `storeIdentity` 自动用于带调用上下文的 ctx（工具 `Execute`：`webapi_http`、`webapi_finding`、`webapi_authz_compare`、`board_*`×4、验证/复测/报告工具；`toolhooks.Before/BeforeCommand/Completed`；审批持久化与超时重试——ctx 都来自调用）。
- 无调用上下文但知道会话的入口显式包一层 `ctx = WithSystem(ctx, t)`：出口代理请求（`egressEndpoint` 按令牌路由的 `sessionID`，`egress.go:355,442,520`、`egress_tunnel.go:91,176,199`）、浏览器中继、事件观察者（子会话用量 `observeSubsessionUsage`、压缩 `compactions.observe`、RunEnd 唤醒自动验证）、评估/压缩用量 Provider（`eval_usage.go:170`、`compact_usage.go:144`，按认领到的会话）、AIA 审计（入队时捕获）。

### 3.7 无身份处理：收紧前后对照

| 位置 | 现在 | P5 后 |
|---|---|---|
| webapi `storeIdentity` | system + default | 调用上下文 → `system(会话租户)`；否则报错 |
| overlay `storeIdentity` | system + default | `system("")`；`CreateSession` 无租户报错；制品按会话租户 |
| 原生池裸查询 | 无 GUC（RLS 启用后不可见） | 会话默认 `app.role=system` |
| HTTP `/api/`、`/cyber.rpc.` | 中间件只鉴权 `/api/`，不设身份 | 必有身份，否则 401 |
| WS/AOP Connect 连接 | 无身份 | 携带升级请求的身份 |
| webapi 后台 goroutine | 无身份（default） | 显式 `system("")` 扫描 + `system(t)` 处理 |

---

## 4. 入口清单

### 4.1 上游原生路由

身份来源：除标注外均为 §3.2 中间件。“普通用户”列 ✓＝本租户内可用；**P6a2 起凡按会话的操作再按所有者过滤**：他人会话与不存在相同（`GetSession(ctx)` 受所有者 RLS，§15.4）。

| 路由 / 消息 | 普通用户 | 全部租户视图 | 租户核对 |
|---|---|---|---|
| `GET /health` | 公开 | — | 无数据 |
| `GET /api/auth/session` | 公开 | — | 见 §6.6 |
| `POST /api/auth/login`、`/logout` | 公开 | — | 见 §6 |
| `POST /api/auth/password`、`POST /api/auth/tenant`（新） | ✓ / ✗(仅 admin) | — | 见 §6 |
| `GET /api/auth/agent-token` | ✗ | admin ✓ | 返回访问密钥＝system 能力，仅 admin/system |
| `GET /api/wscyber/version` | ✓ | ✓ | 无数据 |
| `/api/aop/node/ws` | ✗（仅访问密钥） | — | `system("")` |
| `/api/aop/application/ws`、`/cyber.rpc.aop.AOPService/Connect` | ✓ | 见下 | 连接身份（§3.3） |
| ├ OpenSession | ✓ | T | GUC 填 `chat_sessions.tenant_id`、`owner_user_id`；客户端 session_id 撞库失败；P6c 起 dispatch 核对 `node_id` 是调用者自己的模型节点（admin 不限）（§13.4） |
| ├ RunTurn / CancelTurn / CloseSession / ListEvents | ✓ | A | `GetSession(ctx)` RLS |
| ├ WatchEvents | ✓ | A | dispatch 守卫（§3.3） |
| ├ CommandProtocol（斜杠命令） | ✓ | A | dispatch 守卫 |
| ├ guardrail Pending / Resolve | ✓ | A | `forwardGuardrail` `GetSession(ctx)`；节点侧 `handleApprovalProtocol` 再按会话精确匹配（`webapi/approval.go:543-584`） |
| ├ JEV 查询 | ✓ | A | `forwardJEV` `GetSession(ctx)` |
| ├ 文件上传 | ✓ | A | `Upload` `GetSession(ctx)` |
| ├ PTY | ✗ | admin ✓ | dispatch 守卫（角色） |
| └ Scan WatchEvents | — | — | Hub 未启用 Scans，不挂载 |
| `cyber.rpc.chat.SessionService/ListSessions` | ✓ | R | `ListSessionPage` RLS |
| `…/GetSession`、`/ListEvents` | ✓ | R | RLS |
| `…/UpdateSession`（改名/归档） | ✓ | A | RLS；请求账本平台级 NULL 行 |
| `…/ResetSession` | ✓ | T | 新会话根行需租户（旧会话 RLS 先查） |
| `…/DeleteSession` | ✓ | A | RLS |
| `…/ListCommands` | ✓ | ✓ | 无业务数据（接受） |
| `cyber.rpc.config.ConfigService/GetConfig` | ✓（只读脱敏，上游只回 `api_key_configured`；P6c 起返回**平台默认档**视图） | ✓ | 平台默认 |
| `…/UpdateConfig`、`/ActivateProfile`、`/TestLLM`、`/ListModels`、`/TestConnection` | ✗ | admin ✓ | P6c 起只编辑**平台默认档**（ConfigStore 改库存）；个人模型档走 webapi `/me/models`（§13.5）；中间件路径策略拦 |
| `cyber.rpc.agent.AgentService/ListAgents` | P6c 前 ✓；P6d 起 ✗（名册含各用户节点状态与模型名），普通用户经 `GET /api/webapi/me/model` 取自己的节点 | ✓ | 全局节点名册 |
| `cyber.rpc.system.SystemService/GetStatus` | ✓ | ✓ | 全局状态 |
| `cyber.rpc.artifact.ArtifactService/SyncArtifacts` | ✓ | R | 追加按请求身份；回读 RLS（游标按 `cursor > after`，跳号无害） |
| `cyber.rpc.scan.ScanService/*` | — | — | 未挂载 |
| 静态 `/`、SPA 回退 `/{service}…` | 公开 | — | 无数据（`cmd/wscyber-hub/ui.go:297-318`） |

### 4.2 webapi 路由（`native/webapi/capability.go:411-518`，108 条）

> 补充 2：P6a2 起本表“普通用户 ✓（本租户）”对**业务数据**改为“✓ 仅自己的”（按路径 ID 读到他人对象＝404）；“T”类租户共享设置（`vuln-sla`、`settings/egress`、`notify/wecom*`、`proxies*`、`approval-builtins`、`judge*`、`approval-rules` 的本租户范围）仍为本租户全体成员共用。分类细则见 §15.4。

全部：身份＝HTTP 中间件；普通用户 ✓（本租户）；按路径 ID 读取都经 RLS，他租户 → 404（与不存在相同）。下表只列“全部租户视图”分类与额外核对。

| 路由 | 视图 | 额外核对 / 说明 |
|---|---|---|
| `PUT /api/webapi/tasks/{id}` | T | 根行；ID 撞库 409 `id_taken`；`egress_proxy` 引用同租户 |
| `DELETE /api/webapi/tasks/{id}` | A | 删会话经上游 `DeleteSession`（ctx 带身份） |
| `GET /api/webapi/tasks?session_id=` | R | `taskForSession` RLS |
| `GET /api/webapi/tasks/{id}` | R | |
| `PUT /api/webapi/tasks/{id}/policy` | A | |
| `PUT /api/webapi/tasks/{id}/auto-verify` | A | |
| `PUT /api/webapi/tasks/{id}/scenario` | A | |
| `PUT /api/webapi/tasks/{id}/egress` | A | `proxy_id` 引用同租户（触发器兜底） |
| `GET /api/webapi/scenarios` | ✓ | 静态内容 |
| `GET /api/webapi/tasks/{id}/evidence` | R | |
| `GET /api/webapi/tasks/{id}/evidence/{evidence_id}` | R | |
| `GET /api/webapi/tasks/{id}/evidence/{evidence_id}/image.png` | R | |
| `POST /api/webapi/tasks/{id}/repeater/send` | A | 出口代理/证书设置按任务租户解析 |
| `GET /api/webapi/tasks/{id}/egress` | R | |
| `GET /api/webapi/tasks/{id}/egress/{flow_id}` | R | |
| `GET /api/webapi/tasks/{id}/egress/{flow_id}/image.png` | R | |
| `GET /api/webapi/tasks/{id}/authz-compares` | R | |
| `GET /api/webapi/tasks/{id}/subsessions` | R | |
| `GET /api/webapi/tasks/{id}/board` | R | |
| `GET /api/webapi/tasks/{id}/board/endpoints` | R | |
| `GET /api/webapi/tasks/{id}/board/facts` | R | |
| `GET /api/webapi/tasks/{id}/board/oracles` | R | |
| `POST /api/webapi/tasks/{id}/board/oracles` | A | |
| `PUT /api/webapi/tasks/{id}/board/oracles/{number}` | A | |
| `GET /api/webapi/tasks/{id}/activity` | R | |
| `GET /api/webapi/tasks/{id}/findings` | R | |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}` | R | |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}/history` | R | |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}/revisions/{revision_id}` | R | |
| `PUT /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}` | A | 启动会话＝记录租户；ID 撞库 409 |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}` | R | |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}/verifications` | R | |
| `GET /api/webapi/verifications?session_id=` | R | |
| `PUT /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}` | A | 同验证 |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}` | R | |
| `GET /api/webapi/tasks/{id}/findings/{finding_id}/retests` | R | |
| `GET /api/webapi/retests?session_id=` | R | |
| `PUT /api/webapi/tasks/{id}/reports/{report_id}` | A | 同验证 |
| `GET /api/webapi/tasks/{id}/reports` | R | |
| `GET /api/webapi/tasks/{id}/reports/{report_id}` | R | |
| `GET /api/webapi/tasks/{id}/reports/{report_id}/export` | R | |
| `GET /api/webapi/reports?session_id=` | R | |
| `POST /api/webapi/session-kinds` | R | 不可见会话按“普通”返回（不泄露是否属他租户任务） |
| `GET /api/webapi/usage` | R | 全部租户视图＝全平台，含平台级（NULL）用量 |
| `GET /api/webapi/task-list` | R | P7a 项加 `tenant_id` |
| `GET /api/webapi/vulns` | R | 读时 `syncAssetVulns` 写子行（落资产租户，允许）；SLA 按条目租户 |
| `PUT /api/webapi/vulns/{key}/triage` | A | `finding:` 条目按 finding 租户（0010 触发器） |
| `GET /api/webapi/vulns/{key}/card` | R | |
| `GET /api/webapi/vulns/{key}/card/curl` | R | 未遮盖时审计落条目租户 |
| `POST /api/webapi/vulns/{key}/card/replay` | A | |
| `POST /api/webapi/vulns/{key}/card/retest` | A | |
| `POST /api/webapi/vulns/{key}/card/notify` | A | 用条目租户的 Webhook/`base_url` |
| `GET /api/webapi/vulns/{key}/card/notify/preview` | R | 同上读设置 |
| `GET /api/webapi/vulns/{key}/card/export` | R | |
| `POST /api/webapi/vulns/export` | R | 多条可跨租户（逐条 RLS） |
| `GET /api/webapi/vuln-sla` | T | 单行设置 |
| `PUT /api/webapi/vuln-sla` | T | |
| `GET /api/webapi/report-list` | R | |
| `GET /api/webapi/overview` | R | 全部租户视图按租户分组取 SLA 后汇总 |
| `GET /api/webapi/assets` | R | |
| `GET /api/webapi/assets/{id}` | R | |
| `PUT /api/webapi/assets/{id}` | 新建 T / 更新 A | ID 撞库 409；出口设置引用同租户 |
| `PUT /api/webapi/assets/{id}/credentials/{cid}` | A | cid 撞库 409 |
| `DELETE /api/webapi/assets/{id}/credentials/{cid}` | A | |
| `GET /api/webapi/assets/{id}/tasks` | R | |
| `PUT /api/webapi/assets/{id}/tasks/{task_id}` | A | 以资产租户新建任务与会话；task_id 撞库 409 |
| `GET /api/webapi/assets/{id}/schedule` | R | |
| `PUT /api/webapi/assets/{id}/schedule` | A | |
| `DELETE /api/webapi/assets/{id}/schedule` | A | |
| `GET /api/webapi/assets/{id}/schedule/runs` | R | |
| `GET /api/webapi/assets/{id}/vulns` | R | |
| `GET /api/webapi/assets/{id}/vulns/{vid}` | R | |
| `PUT /api/webapi/assets/{id}/vulns/{vid}` | A | |
| `PUT /api/webapi/assets/{id}/vulns/{vid}/members/{finding_id}` | A | `finding_id` 引用同租户（触发器） |
| `POST /api/webapi/assets/{id}/vulns/{vid}/merge` | A | |
| `GET /api/webapi/schedules` | R | |
| `GET /api/webapi/schedule-runs/{run_id}/followups` | R | |
| `GET /api/webapi/proxies` | T | 列表含“默认”标记（单行设置） |
| `POST /api/webapi/proxies` | T | 名称租户内唯一 |
| `GET /api/webapi/proxies/{id}` | R | |
| `PUT /api/webapi/proxies/{id}` | A | |
| `DELETE /api/webapi/proxies/{id}` | A | 引用检查在该租户内 |
| `POST /api/webapi/proxies/{id}/test` | A | |
| `GET /api/webapi/settings/egress` | T | 单行设置 |
| `PUT /api/webapi/settings/egress` | T | `default_proxy_id` 引用同租户 |
| `GET /api/webapi/notify/wecom` | T | 单行设置（含运营通知开关） |
| `PUT /api/webapi/notify/wecom` | T | |
| `POST /api/webapi/notify/wecom/test` | T | |
| `GET /api/webapi/notifications` | R | |
| `POST /api/webapi/notifications/{id}/confirm` | A | |
| `POST /api/webapi/notifications/{id}/dismiss` | A | |
| `POST /api/webapi/notifications/{id}/retry` | A | |
| `GET /api/webapi/audit` | R | 用户只见本租户；admin 全部租户视图含平台级（NULL）行 |
| `GET /api/webapi/approvals` | R | |
| `GET /api/webapi/tasks/{id}/approvals` | R | |
| `POST /api/webapi/approvals/{id}/resolve` | A | 先 RLS 读审批行，再按会话+操作 ID 解运行时 |
| `GET /api/webapi/approvals/{id}/rule-draft` | R | |
| `GET /api/webapi/approval-rules` | T | 含内置开关（单行状态） |
| `POST /api/webapi/approval-rules` | T | scope_id 引用同租户 |
| `POST /api/webapi/approval-rules/test` | T | 用本租户规则/判断设置试判 |
| `PUT /api/webapi/approval-rules/{id}` | A | |
| `DELETE /api/webapi/approval-rules/{id}` | A | |
| `PUT /api/webapi/approval-builtins/{rule_id}` | T | |
| `GET /api/webapi/gate-decisions` | R | |
| `GET /api/webapi/gate-decisions/{id}/rule-draft` | R | |
| `GET /api/webapi/judge` | T | 单行设置；“沿用研究模型”的就绪状态按当前用户的生效档显示（实际判断时按被判会话所有者，§13.8），不回任何密钥 |
| `PUT /api/webapi/judge` | T | |
| `POST /api/webapi/judge/test` | T | |

新增（P6a/P7a，见 §6.6、§7.3）：`/api/auth/password`、`/api/auth/tenant`、`/api/webapi/admin/tenants`、`/api/webapi/admin/tenants/{id}`、`/api/webapi/admin/users`、`/api/webapi/admin/users/{id}`、`/api/webapi/admin/users/{id}/password`；P6c 起：`/api/webapi/me/models`、`/api/webapi/me/models/{id}`、`/api/webapi/me/models/{id}/test`、`/api/webapi/me/model`、`/api/webapi/admin/model-users`、`/api/webapi/admin/platform-model/policy`（§13.5，均与租户无关、按本人身份，全部租户视图不影响）。

### 4.3 绕过存储层的进程内状态

| 状态 | 位置 | 键 | 风险 | P5 隔离做法 |
|---|---|---|---|---|
| 审批运行时（挂起/已批准） | `webapi/approval.go:63-250` | operation_id；会话+turn+call | Pending/Resolve 只按会话精确匹配，入口在节点侧 | 不改：入口都先经 RLS（Hub `forwardGuardrail` `GetSession(ctx)`；HTTP resolve 先读审批行）。审批记录写入在调用 ctx（会话推断） |
| 审批终态补写 backlog | `approval_record.go:141-200` | 审批 ID | 重试用无身份 ctx | backlog 项带 `tenant`，重试 `system(t)` |
| 判断模型运行时：研究模型读取、单槽 LLM/JEV 客户端、判断缓存 | `webapi/judge.go:160-283,456-470` | 缓存键含连接+严格度+task_id+参数 | task_id 为空（测试/试一试）时可跨租户复用结论；单槽客户端在多租户不同配置下来回替换 | 缓存键加 `tenant_id`；客户端缓存改为按连接键的小 LRU（4 个）；“沿用研究模型”按会话所有者读取（§13.8） |
| ProxyHub 路由令牌 | `webapi/egress.go:166-238` | 令牌 → 会话/turn/call | 令牌只在进程内与子进程环境中 | 每个代理请求按 `route.sessionID` 推断租户，代理档/默认出口/证书放宽在 `system(t)` 下解析；令牌不跨会话 |
| 终端 proxychains 配置 | `webapi/egress_wrapper.go:68-73` | 代理 URL（含令牌） | 同上 | 不改（按令牌私有目录） |
| 浏览器会话/中继 | `webapi/browser.go:151-159`、`browser_relay.go:31-147` | 会话 ID | 每会话独立 Chromium | 不改；出口记录走 ProxyHub 推断 |
| 子会话映射与模型调用计数 | `capability.go:351-354`、`subagent.go` | 子会话 ID | 无 | 子会话→任务（DB）是推断来源之一；预占在 DB |
| 评估认领 / 压缩追踪 | `eval_usage.go:56-71`、`compact_usage.go` | 研究会话 ID | 用量归属 | 归属到会话→租户；不唯一→平台级 NULL |
| 自动验证队列 | `auto_verify.go:380-470` | 全局 kick 通道 + runMu | 一次扫描跨租户 | 扫描 `system("")`，逐任务 `system(t)`；跳过归档租户 |
| 计划调度器 | `schedule.go:70-174` | ticker | 全局并发上限 | 扫描 `system("")`，逐计划 `system(asset.t)`；出队按租户轮转（同一轮内按租户交错），上限不变 |
| 推送投递与频率窗口 | `notify.go:70-130` | 全局 `sent []time.Time` | 一个租户刷屏占满全平台额度 | 频率窗口按租户（企业微信限频本就按 Webhook）；投递逐条 `system(n.t)` |
| 运营通知登记/周报 | `notify_ops.go`、`notify_ops_store.go` | DB 驱动 + 唤醒通道 | 周报现为全平台一份 | 周报逐租户；登记逐行 `system(row.t)` |
| 一键重放进行中/限频 | `replay.go:57-90` | 漏洞键（含资产/finding ID，全局唯一） | 无 | 不改 |
| 资产发起锁、漏洞库锁、处置锁 | `capability.go:333-338` | 资产 ID；全局 `triageMu` | SLA 读改写现为全局 | 不改（`triageMu` 全局串行代价可忽略） |
| AIA 中间证书缓存 | `tls_chain.go` | 证书 URL | 公开证书材料 | 不改（跨租户共享无害） |
| AIA 审计 sink | `tls_trace.go:147-190` | — | `go s.write(context.Background())` | 入队时捕获 `system(t)`；无任务＝平台级 |
| Repeater | `repeater.go` | 无常驻状态 | — | 按任务租户 |
| 上游会话事件订阅 | 上游 `service` hub `SubscribeSessionEvents` | 会话 ID | 无归属核对 | WatchEvents 守卫（§3.3） |
| 上游事件状态 `eventState`、`taskSessions`、`lockOperations` 键 | 上游 `service/events.go`、`session.go`、`api/session_operations.go` | 会话/请求 ID | 不含可读业务数据 | 不改 |
| 上游节点池、PTY 路由 | 上游 `agents.go`、`application_dispatch.go:285-335` | 节点 ID / stream ID | PTY＝主机终端 | PTY 仅 admin |
| 访问密钥 | 上游 `auth.go`、state-dir `access.key` | — | 等同 system | `agent-token` 仅 admin |
| 加密密钥 `webapi-secrets.key` | `asset_secret.go:21` | 全平台一把 | — | 不按租户分钥（同一平台信任域）；AAD 绑定行（§2.4） |
| 研究模型配置 | state-dir `model-config/cyber.yaml` | 全局 | — | **P6c 起迁入库**：个人档按用户、平台默认档全局（§13）；`cyber.yaml` 导入后停用 |
| 模型节点表（P6c 新增） | `cmd/wscyber-hub` 模型节点管理器 | 用户 ID → 节点/Profile | 用户切档要通知其节点 | 进程内；按需启动、`ReloadProvider` 通知（§13.4） |
| 登录会话缓存、限速表、在线连接表（P6 新增） | 认证组件 | token 哈希、用户名、会话 ID | — | 单实例进程内；吊销时显式清除 |

---

## 5. 后台任务

| 任务 | 位置 | 扫描身份 | 处理身份 | 遍历方式 |
|---|---|---|---|---|
| 周期计划调度 | `schedule.go:92-174`（`dueSchedules`、`latestLaunchedRuns`、`loadFollowupStates`） | `system("")` | `system(asset.tenant)`，P6a2 起 `OwnerID`＝**资产所有者**（只有所有者或管理员能启用计划）：`recordRun`、`LaunchAssetTask`（会话根行）、审计；所有者停用或无可用模型 → 本次运行 failed 并登记 `schedule_failed` 运营通知，不换用他人模型 | 按记录租户；跳过归档租户；按租户轮转出队 |
| 计划后续（候选验证/复测） | `schedule_followup.go`（`processFollowups`） | `system("")` | `system(run.tenant)`，`OwnerID`＝资产所有者 | 按记录 |
| 候选自动验证 | `auto_verify.go:404-470`（reconcile、`autoVerifyPendingTaskIDs`） | `system("")` | `system(task.tenant)`，P6a2 起 `OwnerID`＝**任务所有者**（会话所有者、模型来源）：`startVerificationSession`；所有者停用或无可用模型 → 本次记 `failed(owner_unavailable)` | 按记录；跳过归档 |
| 推送投递 | `notify.go:110-135`、`deliverNotifications` | `system("")`（取到期） | `system(n.tenant)`：读本租户 Webhook/`base_url`（租户共享，发往同一个租户 Webhook，内容不变）、写状态 | 按记录；频率窗口按租户 |
| 中断的发送恢复 | `notify.go:120`（`resetSendingNotifications`，启动） | `system("")` | 同（UPDATE 跨租户） | 一次 |
| 运营通知待登记 | `retryOpsRegistrations` | `system("")` | `system(row.tenant)` | 按记录 |
| 每周摘要 | `tickWeeklyDigest`（`notify_ops.go:358`） | `system("")` 列未归档租户 | `system(t)`：读本租户开关、同口径总览、发往本租户 Webhook、推进本租户 `weekly_digest_since` | **逐租户** |
| 遗留子会话释放（启动） | `capability.go:399`、`subagent.go` | `system("")` | 同（子行 UPDATE、Oracle 释放） | 一次跨租户 |
| 遗留待审批取消（启动） | `capability.go:403`、`approval_record.go:203` | `system("")` | `system(row.tenant)`：终态 + 审计 | 按记录 |
| 审批持久化重试/超时 | `approval.go:109-180` | — | 调用 ctx（会话推断） | 每审批 |
| 审批终态 backlog | `approval_record.go:175` | — | `system(item.tenant)` | 按记录 |
| 出口隧道记录 | `egress_tunnel.go:91,176,199` | — | `system(route 会话租户)` | 每连接 |
| AIA 审计 | `tls_trace.go:168` | — | 捕获的 `system(t)`／平台级 | 每次获取 |
| 评估/压缩/判断用量 | `eval_usage.go:170`、`compact_usage.go:144`、`judge.go:725` | — | `system(会话租户)`；P6c 起 `user_id`＝节点所有者（总能确定）；租户：匹配到会话取会话租户，否则普通用户取其租户，管理员节点未匹配＝平台级 NULL（§13.6） | 每调用 |
| 子会话开始/结束与用量观察 | `subagent.go:399,480,510` | — | `system(父任务租户)` | 每事件 |
| 上游事件持久化、制品归档、recap、会话查找 | 上游 `events.go`、`agents_mux.go:262`、`session.go:230`、`commands.go:150` | overlay `system("")` | 事件随会话；制品按会话租户 | — |
| 过期登录会话清理（P6 新增） | 认证组件 | `system("")` | 同 | 每小时一次 `DELETE … WHERE expires_at < now OR idle_expires_at < now` |

---

## 6. 登录（P6）

### 6.1 上游替换文件清单（overlay，`native/patches/cyber/manifest.json`）

| 上游路径 | 上游 sha256（f4b1fb2f） | 片 | 改动 |
|---|---|---|---|
| `pkg/web/service/store_sqlite.go` | `2940d7c7bc40c8c0c099ca8eaecc987941eb7ad3695a9443f4ba97b76061c226`（已在清单） | P5a/P5b | 原生池默认 `app.role=system`；`CreateSession` 需租户；制品按会话租户 |
| `pkg/web/service/store_pg_identity.go` | 新文件（null，已在清单） | P5b | 无身份＝`system("")`；`ErrTenantRequired` |
| `pkg/web/service/auth.go` | `8a5260a18d0ba30f2b3bc57cf0cc62dd17d4c3fbb3b5b4858ca02f14a4c2fc46` | P5b（占位）→ P6a（正式） | 保留 `Auth` 类型、`NewAuth(accessKey)`、`web.Auth` 四方法、`CookieName`、`BearerToken`/`AccessKeyMatches`/`RequestIsHTTPS` 导出名；Middleware 解析并挂身份、门禁 `/api/`+`/cyber.rpc.`、路径策略、可取消 ctx；路由委托给注册的认证器 |
| `pkg/web/service/auth_hook.go` | 新文件（null） | P5b | `type RequestAuthenticator interface{ Authenticate(*http.Request) (Identity, Session, bool); Authorize(Identity, *http.Request) (int, error); Track(context.Context, Session) (context.Context, func()); RegisterRoutes(*http.ServeMux) }` 与 `SetRequestAuthenticator`（`main.go` 在 `host.Serve` 前调用）——用户表、策略、限速都在本项目代码里，overlay 只做转接；以后 LDAP/企业微信实现同一接口 |
| `pkg/web/service/application.go` | `850f48a3b6dfd5a6145201b9103cd6f9352c729ba5ca1dee6e9345d9bbfe969f` | P5b | 连接 ctx 携带身份（一处） |
| `pkg/web/service/application_dispatch.go` | `bc3bf285aad1f4048c68a3d61bbcdf4546ff484b713ca6d147500312aa7f599f` | P5b / P6c | WatchEvents/命令会话守卫、PTY 角色守卫（三处，P5b）；OpenSession 节点归属检查（第四处，P6c，经认证器钩子判定） |

不替换（已核对，依赖上面几处即可）：`pkg/web/handler.go`（`5b08d2eb2715938ea3cdef0c1784254f3bc33d1b209971615d47d643fe61d344`）、`pkg/web/connect.go`（`d681436b43001aa350f9629c153b4e0c8d81d3148df53227b9451bbd6238e863`）、`pkg/web/service/service.go`（`c999febac5338d1609c43fa4d2a7dd9c61b2792df662b4f41fe81fe2ad03d967`）、`events.go`（`a85fd370…`，靠池默认 GUC）、`api/session.go`（`6851e7ee…`）、`commands.go`（`5f358e30…`，在 dispatch 守卫）、`guardrail.go`（`b60af9a4…`）、`jev.go`（`62422d4b…`）。

前端（`native/ui/source-overlay.json`，P6b）：

| 上游路径 | 上游 sha256 | 改动 |
|---|---|---|
| `web/frontend/src/runtime/auth.ts` | `f09b435b9264f39c1969e60ba1d0afbf8fa806f07dfe04ba3eeb20224ac1757b` | 新纳入覆盖：`check()` 保存会话载荷（用户/角色/租户/可切换列表）；`login(username, password)`；`switchTenant(id)`；保持 `authenticated` 判定与 generation 机制 |
| `web/frontend/src/components/AuthGate.tsx` | `f031fe41562e61830f1d29af31a51443f2bfe7f8942dcb57332745b0318a730a`（已覆盖） | 用户名 + 口令表单；429/403 文案；`must_change_password` 时先改口令 |
| `src/api.ts`、`src/App.tsx`、`src/components/AppSidebar.tsx`（已覆盖） | 见清单 | `login()` 签名；`authenticatedFetch` 加期望头与回显检查；菜单按角色；账户菜单 |

### 6.2 认证组件（本项目，P6a 新包 `native/auth/`）

| 项 | 规定 |
|---|---|
| 口令哈希 | argon2id m=64MiB t=3 p=2、16 字节盐、32 字节输出，PHC 串；比较 `subtle.ConstantTimeCompare`；用户不存在也跑一次假哈希（等时）；全进程哈希并发信号量 2（防内存 DoS） |
| 口令规则 | 8–128 字符，无复杂度要求（不过度收紧）；不能与用户名相同 |
| 会话 token | 32 字节随机，base64url 进 cookie；库存 `sha256(token)` 于 `user_sessions.token_hash` |
| Cookie | 名沿用 `cyber_session`；`HttpOnly`、`SameSite=Strict`、`Path=/`、HTTPS（含 `X-Forwarded-Proto`）时 `Secure`、`Max-Age`=绝对期限剩余 |
| 期限 | 绝对 7 天（`expires_at`）；空闲 12 小时（`idle_expires_at`）；每次请求若距上次续期 >5 分钟则把 `idle_expires_at` 推到 now+12h、写 `last_seen_at`（写放大受控） |
| 登出 | 删除该行 + 清 cookie + 取消该会话在线连接 |
| 改口令 | 需当前口令；成功后删除该用户**其它**会话并取消其在线连接；清 `must_change_password` |
| 禁用即踢 | 管理员禁用：同事务 `users.disabled=true` + 删除该用户全部会话；提交后清缓存 + 取消其在线连接（Middleware 登记的可取消 ctx；WS 经 `AfterFunc` 关闭） |
| 租户归档 | 该租户用户登录返回 403 `tenant_archived`、现有会话删除并踢线；后台任务跳过；管理员仍可进入查看、取消归档 |
| 失败限速（进程内，单实例） | 按用户名：连续 5 次失败锁 15 分钟（锁内正确口令也拒，429 + `Retry-After`）；按来源地址（`RemoteAddr`）：15 分钟 50 次（反向代理后来源相同，故放宽）；成功清零；触发锁定记审计 `auth.login_locked` |
| 错误语义 | 用户不存在/口令错 → 401 `invalid_credentials`（同文案）；口令对但已禁用 → 403 `account_disabled`；租户归档 → 403 `tenant_archived` |
| 访问密钥 | bearer → `system(X-WSCyber-Tenant|"")`；**不能**用于浏览器登录（`{token}` 请求 → 400）；cookie 不再接受访问密钥派生值 |
| 扩展点 | `RequestAuthenticator`（§6.1）+ 本包内 `PasswordVerifier` 接口（以后 LDAP/企业微信只替换校验与用户来源，会话/租户/角色逻辑不变） |

### 6.3 身份解析（每请求）

| 凭据 | 身份 |
|---|---|
| 有效用户会话，role=user | `user(users.tenant_id)`，`UserID=users.id` |
| 有效用户会话，role=admin | `admin(user_sessions.active_tenant_id 或 "")` |
| bearer 访问密钥 | `system(X-WSCyber-Tenant 或 "")`，`UserID=""`；审计 actor 记 `system`，`actor_name="访问密钥"` |
| 显式 bearer 无效 | 401（不回落 cookie，沿用上游语义） |
| 无凭据 | 无身份（只能访问公开路径） |

### 6.4 CLI（`wscyber-hub` 子命令，P6a）

| 命令 | 说明 |
|---|---|
| `wscyber-hub user add --admin --username U [--display-name N] [--database-url-file F]` | 口令从终端两次输入或 `--password-stdin`；连库方式与 `serve` 相同（`--database-url-file`/`WSCYBER_DATABASE_URL`）；先执行迁移（与 `serve` 同一迁移锁，`pgschema.Start` 的迁移部分；Hub 运行中则只校验版本），使升级顺序可以是“停 Hub → 建首个管理员 → 起 Hub”；以 `system("")` 写；若这是**第一个管理员**且库里已有导入的平台默认档或无主数据，同事务执行 §13.7 的所有者回填；审计 `user.create`（actor=system，actor_name="命令行"） |
| `wscyber-hub user add --tenant T --username U …` | 建普通用户（T 须存在） |
| `wscyber-hub user set-password --username U` | 应急改口令（遗忘唯一管理员口令时）；删除其全部会话 |
| `wscyber-hub tenant add --id ID --name 名称` | 可选；正常用管理界面 |

Hub 运行中执行安全（只写用户表；Hub 缓存按 30s 过期，`set-password` 后旧会话已删，下次请求即 401）。

### 6.5 管理员租户切换

| 方案 | 结论 |
|---|---|
| A 请求头 `X-WSCyber-Tenant`（前端每个请求带） | **不用于浏览器**：浏览器 WebSocket 不能设自定义头；AOP 连接身份在升级时绑定；还要改上游 `connection.ts` 的 Connect 传输 |
| B 服务端会话内选中（推荐） | `POST /api/auth/tenant {"tenant_id":"x"}`（`""`＝全部租户视图）→ 更新 `user_sessions.active_tenant_id` → 清缓存 → 取消该会话在线连接（WS 重连后带新身份）→ 返回新会话载荷；前端随即整页重载。HTTP、Connect、WS 三种传输自动一致 |
| 多标签保护 | 响应回显 `X-WSCyber-Tenant`；前端 `authenticatedFetch` 发现与本页租户不同 → 重载；非 GET 带 `X-WSCyber-Expect-Tenant`，不符 → 409 `tenant_changed` |
| 脚本/自动化 | 访问密钥 bearer + 请求头 `X-WSCyber-Tenant`（只对 bearer 生效） |
| 审计 | 切换不记审计（高频、无副作用）；切换后的操作带 `tenant_id` 与 `actor_user_id` |

### 6.6 `/api/auth/*` 契约

| 接口 | 请求 | 响应 |
|---|---|---|
| `GET /api/auth/session` | — | 未登录：`{"authenticated":false}`；已登录：`{"authenticated":true,"auth_kind":"password"|"access_key","user":{"id","username","display_name","role":"admin"|"user"},"tenant":{"id","name"}|null,"tenants":[{"id","name","archived"}],"must_change_password":bool,"expires_at":"RFC3339"}`。`tenants`：admin＝全部（含归档，标记）；user＝仅自己的一个。`tenant=null` 仅 admin（全部租户视图）。`Cache-Control: no-store` |
| `POST /api/auth/login` | `{"username","password"}` | 200 同 session 载荷 + Set-Cookie；401/403/429（§6.2）；审计 `auth.login`（成功） |
| `POST /api/auth/logout` | — | 200；删会话、清 cookie；审计 `auth.logout` |
| `POST /api/auth/password` | `{"current_password","new_password"}` | 200；400 规则不符；401 当前口令错（计入限速）；审计 `auth.password_change` |
| `POST /api/auth/tenant` | `{"tenant_id":""|"<id>"}` | 仅 admin；200 新载荷；404 租户不存在 |
| `GET /api/auth/agent-token` | — | 仅 admin/system；其余 403 |

前端（P6b）：`AuthService` 快照增加 `session` 字段；`AuthGate` 未登录→登录页，`must_change_password`→改口令页；`useObservable(auth)` 供侧栏/菜单取角色与租户；401 沿用上游 `invalidate`。

---

## 7. 角色与权限

### 7.1 权限矩阵

| 接口类别 | 管理员 | 普通用户 | 执行位置 |
|---|---|---|---|
| 业务数据（任务、资产、证据、候选、验证、复测、报告、漏洞、黑板、重放、计划、审批待办/记录、推送记录、用量、普通对话） | ✓ 全部（须在某租户或按记录；按记录操作以记录所有者身份落库，§15.5） | ✓ **仅自己的** | RLS（租户 + 所有者）+ §4.2 |
| 审计查看 | ✓ 全部 | 自己的操作 + 自己对象上的事件 + 本租户共享设置事件 | RLS（§15.2） |
| 本租户共享设置（网络代理档与默认出口、企业微信与运营通知、SLA、本租户范围审批规则、内置开关、判断模型） | ✓（须选租户） | ✓ 本租户共用 | RLS（按租户）+ 单行设置显式租户；资产/任务范围的审批规则随对象所有者 |
| 自己的模型档（增删改、选当前档、测试连接）`/api/webapi/me/models*` | ✓ 自己的 | ✓ 自己的 | webapi，`owner_user_id = 本人` |
| 平台默认模型档（`ConfigService` 写入与探测）、“允许租户用户使用平台默认”开关、各用户是否已配置（不含密钥） | ✓ | ✗ 403 | 中间件路径策略 + `adminOnly` |
| 平台默认档视图（`GetConfig`）、状态（`GetStatus`） | ✓ | ✓ 只读 | — |
| 节点名册（`ListAgents`） | ✓ | P6d 起 ✗（用 `/me/model`） | 中间件路径策略 |
| 用量按用户 | 全平台按用户 | **只看自己的** | RLS + 会话所有者 |
| 节点 PTY | ✓ | ✗ | dispatch 守卫 |
| `agent-token`、节点 WS | ✓ / 仅访问密钥 | ✗ | 中间件 |
| 平台管理（租户、用户） | ✓ | ✗ 403 | webapi `adminOnly`，以 `admin("")` 执行 |
| 自己的账户（改口令、登出） | ✓ | ✓ | 认证组件 |
| 全部租户视图 | ✓ | — | §7.2 |

路径策略集中一处（认证组件 `Authorize`）：上游 Connect 过程按完整路径表；webapi 管理路由前缀 `/api/webapi/admin/`；其余放行到 RLS。

### 7.2 管理员“全部租户视图”页面

| 页面 | 全部租户视图 | 说明 |
|---|---|---|
| 总览 | 汇总只读 | 按租户分组取 SLA 后合计 |
| 任务（列表、任务工作区） | 汇总 + 按记录操作 | 列表加“租户”“所有者”列；进入任务后操作落该任务租户与所有者；“新建任务”禁用并提示先选租户 |
| 资产 | 汇总 + 按记录操作 | 新建禁用 |
| 漏洞、漏洞卡 | 汇总 + 按记录操作 | 定级/推送/复测/重放按条目租户 |
| 审批 · 待审批 / 记录 | 汇总 + 批准/拒绝 | |
| 审批 · 规则（含内置、判断模型） | 须先选租户 | 页内提示 + 租户选择 |
| 报告 | 汇总只读 | |
| 普通对话 | 汇总 + 按记录（改名/删除/继续对话，用所有者模型） | 新建对话须先选租户；列表加“所有者”列 |
| 网络代理 | 须先选租户 | |
| 集成（企业微信、运营通知、推送记录） | 设置须先选租户；推送记录汇总 | |
| 审计 | 汇总（含平台级） | 加“租户”列与筛选 |
| 用量 | 汇总（含平台级） | |
| 我的模型 | 与租户无关 | 每个用户只管理自己的档；管理员另见“平台默认”页签 |
| 节点、平台管理 | 与租户无关 | 仅管理员 |

### 7.3 管理接口（P7a）

| 接口 | 说明 |
|---|---|
| `GET /api/webapi/admin/tenants` | 列表：id、名称、归档、用户数、任务数、创建时间 |
| `POST /api/webapi/admin/tenants` | `{"id","name"}`：id 小写字母数字与 `-`，2–32 位；名称唯一；审计 `tenant.create` |
| `PUT /api/webapi/admin/tenants/{id}` | `{"name"?,"archived"?}`；归档时踢该租户用户；`default` 可改名不可归档；审计 `tenant.update`/`tenant.archive`/`tenant.unarchive` |
| `GET /api/webapi/admin/users` | 列表（`?tenant_id=` 筛选）：用户名、显示名、角色、租户、停用、最近登录 |
| `POST /api/webapi/admin/users` | `{"username","display_name","role","tenant_id"?,"password"?}`：未给口令则生成临时口令并只返回一次；新用户 `must_change_password=true`；审计 `user.create` |
| `PUT /api/webapi/admin/users/{id}` | `{"display_name"?,"disabled"?}`；不能停用自己、不能停用最后一个未停用管理员；不提供改租户与删除（审计引用保留）；审计 `user.update`/`user.disable`/`user.enable` |
| `POST /api/webapi/admin/users/{id}/password` | 生成临时口令（只返回一次）、`must_change_password=true`、删除其会话；审计 `user.reset_password` |

---

## 8. 审计与界面

| 项 | 设计 |
|---|---|
| `tenant_id` | 业务事件落所涉任务/资产的租户（0010 触发器）；平台事件（租户/用户管理、研究模型配置、登录失败锁定于未知用户名、无归属 AIA）为 NULL，仅管理员全部租户视图可见 |
| `actor` | 保留 `user`/`system`；人用操作从身份取，不再硬编码 `auditActorUser`（如 `triage.go:608`）；访问密钥＝`system` |
| `actor_user_id`、`actor_name` | P6 新列；`actor_name` 写入时快照 `显示名（用户名）`，用户改名不改历史；系统写入为 `计划任务`/`自动验证`/`访问密钥`/`命令行` 等固定文案 |
| 新增动作 | `auth.login`、`auth.logout`、`auth.login_locked`、`auth.password_change`、`tenant.create/update/archive/unarchive`、`user.create/update/disable/enable/reset_password`、`model_config.update`、`model_config.activate`（中间件对 admin 的 Config 写过程登记，无请求体细节） |
| 审计页 | 新“操作者”列（显示名或系统文案）；管理员全部租户视图加“租户”列与筛选；动作类别加“账号与租户”；普通用户只看自己的操作、自己对象上的事件与本租户共享设置事件（§15.2） |
| 普通用户隐藏 | 侧栏配置组“节点”；新分组“平台管理”；侧栏 `QuickConnect`（取 agent-token）；节点 PTY 入口（若有）。**“模型”不隐藏，改名“我的模型”**（全部用户可见）；侧栏档位切换（`switchLLMProfile`）改为切换**自己的**当前档 |
| 管理员新增入口 | 侧栏配置组之后新分组“平台管理”：租户、用户；侧栏顶部品牌下方“租户切换器”（下拉：全部租户 + 各租户；归档租户灰显）；普通用户该位置只显示租户名 |
| 用户内隔离（补充 2） | 普通用户的任务、资产、漏洞、报告、审批、推送记录、普通对话、用量、总览都只含自己的数据，不出现“同事”的条目，不加“所有者”列；管理员列表加“所有者”列与按用户筛选；共享设置页（网络代理、集成、SLA、审批规则·本租户范围、判断模型）页内注明“本租户共用，修改影响本租户所有成员” |
| 账户菜单（全部用户） | 侧栏底部用户区：显示名、角色、租户；修改口令；登出（替换现登出按钮 `AppSidebar.tsx:266`） |
| 全部租户视图提示 | 顶部细横条“当前为全部租户视图：只读汇总，新建与租户设置需先选择租户”；对应按钮禁用并悬停说明 |

---

## 9. 全局写锁收窄（`POSTGRES.md` §5.3 第 3 条）

**结论：本期不做。** 保留 `wscyber:webapi:write`；P5b 把锁键计算收进 `write()` 内一个函数并在等锁 >1s 时打日志（带入口名），作为以后是否收窄的依据。

| 理由 / 风险 | 说明 |
|---|---|
| 收益小 | 单实例内部平台，写事务短；事件持久化走上游池不受此锁；真正长事务（任务删除、漏洞库同步）按租户收窄后仍串行同租户 |
| 开头不知道租户 | 全部租户视图、`system("")` 扫描、节点推断前的写，事务开始时没有租户键，只能取全局排他键 → 需要“全局共享 + 租户排他、未知租户取全局排他”两级锁，增加死锁面与测试量 |
| 正确性前提要逐处复核 | `claim` 同指纹未决（任务内，安全）、漏洞编号（改计数器后与锁无关）、Oracle 编号（任务内）、推送去重（键含任务/漏洞）——已知无跨租户不变量，但 27 个写入口逐一证明的成本与 P5 主线冲突 |
| 何时做（可选片 P5x） | 等锁日志在多租户并发下频繁 >1s；方案按上面两级锁 + 每处并发测试；执行 o-latest |

---

## 10. 拆片

每片：一个执行会话；后端片跑定向 Go 测试（`scripts/cyber-go-overlay.py -- test …`，临时库 + 中性合成数据）；前端片 tsc/Vite；主会话在演示环境走用户链。执行模型按 AGENTS.md §4：后端核心 `wangsu-o-latest`，前端 `wangsu-chat-gemini-flash`（不可用 `wangsu-ds-flash-latest`），修复 `wangsu-kimi-latest`。认证相关代码若触发安全分类器拦截，按“拦截改派”停下请用户定。

| 片 | 用户链 / 终点 | 可写文件 | 验证 | 依赖 | 执行 |
|---|---|---|---|---|---|
| **P5a** 结构与 RLS | 现有单租户全链不回退，库已强制 RLS | `native/pgschema/**`（0010、测试）、`native/patches/cyber/pkg/web/service/store_sqlite.go`（池默认 `app.role=system`）、`native/patches/cyber/manifest.json`、`native/webapi/**`（7 处单行表 `ON CONFLICT` 键：`notify_ops_store.go:62,67`、`notify_store.go:78`、`egress_proxy.go:669`、`judge_http.go:222`、`triage.go:143`、`approval_rules_http.go:392`；漏洞编号改计数器）、`native/internal/buildinfo/**` | pgschema：两租户合成数据逐表互不可见/不可写、未设身份读写为空/失败、`system("")`/`admin("")` 全见、`system(t)` 只见 t、继承/引用同租户/审计/定级触发器、计数器播种、单行表两租户各一行；`./webapi` 全包；演示 `selftest --chain`、`approval-demo`、`proxy-demo` 回归 | — | o-latest |
| **P5b** 身份链路与入口 | 脚本以访问密钥 + `X-WSCyber-Tenant` 在两租户各建任务并跑通，互相 404；浏览器（占位 admin@default）不回退 | `native/patches/cyber/**`（`auth.go` 占位版、`auth_hook.go`、`application.go`、`application_dispatch.go`、`store_pg_identity.go`、`store_sqlite.go`）、`native/webapi/**`（`storeIdentity` 收紧、会话推断、`asRecordTenant`、单行设置显式租户、`tenant_required`/`id_taken`/`WT005` 映射）、`native/cmd/wscyber-hub/**`（注册认证器）、`scripts/demo-stack.py`（bearer 请求带租户头）、`scripts/cyber-go-overlay.py`（如需） | 定向：WS/Connect 身份携带、WatchEvents/命令/PTY 守卫、他租户 session_id 的 Run/Cancel/Close/guardrail/JEV/Upload 全 NOT_FOUND、`/cyber.rpc.*` 无凭据 401、每个 webapi 路由两租户 404 表驱动、全部租户视图 T/A 行为、客户端 ID 撞库 409；`./webapi ./cmd/wscyber-hub` 全包；演示全部剧本回归 | P5a | o-latest |
| **P5c** 后台与进程内状态 | 两租户各配计划、自动验证、推送、周报，各自独立运行并发往各自 Webhook | `native/webapi/**`（§5 全部、§4.3 判断缓存键/客户端 LRU/推送限频按租户/调度轮转/AIA 与隧道 ctx/用量归属）、`scripts/demo-stack.py`（新剧本 `tenant-demo`）、`native/*.md`（NOTIFY/USAGE/APPROVAL_RULES/PROXY 的作用域文字） | 定向：每个后台任务两租户用例（含归档租户跳过、无归属用量平台级）；演示 `tenant-demo` 全过 + 既有剧本回归 | P5b | o-latest |
| **P6a** 登录与角色（后端） | 管理员 CLI 建号 → curl 登录 → 切换租户 → 普通用户越权 403/404 → 禁用即断线 | `native/auth/**`（新包）、`native/patches/cyber/pkg/web/service/auth.go`（正式版）、`native/pgschema/**`（0011）、`native/webapi/**`（审计 actor、模型配置审计、`agent-token` 策略）、`native/cmd/wscyber-hub/**`（`user`/`tenant` 子命令、装配）、`scripts/demo-stack.py`（`up` 建两租户与三用户，口令写演示目录 0600 文件）、`native/RUNNING.md`、`native/AUDIT.md` | 定向：登录/登出/错误口令/锁定/空闲与绝对过期/续期节流/改口令踢其它会话/禁用踢 WS/归档租户/访问密钥 bearer 与浏览器拒绝/Connect 拦截器双查命中缓存/路径策略矩阵；演示 `selftest --chain` 用 bearer 回归 | P5c | o-latest |
| **P6a2** 用户内隔离（后端） | 同租户两个普通用户各建资产与任务：互相看不到对方的任务/资产/漏洞/会话/审批/推送记录/用量（404 / NOT_FOUND / 列表不含），共享设置双方都能改；管理员看全部并能按记录操作；计划以资产所有者、自动验证以任务所有者运行 | `native/pgschema/**`（0012 所有者列/继承/策略/索引）、`native/patches/cyber/pkg/web/service/store_pg_identity.go`（`Identity.OwnerID`、`set_config('app.owner_user_id')`）、`native/webapi/**`（`asRecord` 改为租户+所有者、共享对象引用计数以 `system(t)` 统计、后台所有者身份、审计 owner、列表项 `owner_user_id`）、`native/cmd/wscyber-hub/**`（CLI 首个管理员回填）、`scripts/demo-stack.py`（`tenant-demo` 增同租户第二用户 `carol` 与交叉核对） | pgschema：两用户逐表互不可见/不可写、子表继承所有者、引用同所有者、`''` 共享行、NULL 行仅管理员；webapi 每路由“同租户他人对象 404”表驱动；后台任务所有者；演示 `tenant-demo` 全过 | P6a | o-latest |
| **P6b** 登录界面与租户切换（前端） | 用户名口令登录 → 账户菜单改口令/登出 → 管理员切换租户整页重载 → 普通用户看不到模型/节点 | `native/ui/source-overlay/**`（`runtime/auth.ts` 新覆盖、`AuthGate.tsx`、`api.ts`、`App.tsx`、`AppSidebar.tsx`、i18n）、`native/ui/source-overlay.json` | tsc/Vite；主会话演示环境：三用户各登录、错误口令/锁定文案、切换租户后列表变化、多标签期望头 409 后重载、390 宽与深色 | P6a | gemini-flash／ds-flash |
| **P6c** 按用户模型（后端） | 两个用户各配不同模型档 → 各自建任务、验证、普通对话分别走自己的模型（模拟模型按档区分回应）→ 切档只影响下一轮 → 用量按用户分开；管理员设平台默认档、关“允许使用平台默认”后无档用户被提示 | `native/webapi/**`（`model_profile*.go`、`/me/models`、`/me/model`、`/admin/model-users`、用量按用户、判断模型沿用所有者模型、自动验证/计划的所有者）、`native/cmd/wscyber-hub/**`（模型节点管理器、`model_product.go`/`model_node.go` 按所有者解析 Provider、DB 版 ConfigStore、`cyber.yaml` 导入、CLI 首个管理员回填）、`native/pgschema/**`（0012）、`native/patches/cyber/pkg/web/service/application_dispatch.go`（OpenSession 节点归属）、`scripts/demo-stack.py`（模拟模型按档区分、两用户各一档）、`native/USAGE.md`、`native/RUNNING.md` | 定向：所有者解析（研究/验证/复测/报告/子 Agent/自动验证/计划/普通对话）、切档只影响后续轮次、节点按需启动与重启恢复、他人节点 OpenSession 拒绝、资产所有者停用时计划运行记失败并登记运营通知、平台默认开关、判断模型沿用所有者模型、评估/压缩用量按节点所有者归属、`cyber.yaml` 导入与回填；演示 `selftest --chain` 与 `tenant-demo` 回归 | P6a2 | o-latest |
| **P6d** 我的模型与按用户用量（前端） | 用户在“我的模型”增删档、选当前档、测试连接；任务用量页按用户；管理员见“平台默认”与各用户配置状态 | `native/ui/source-overlay/**`（模型页改“我的模型”、侧栏档位切换、`session-agent.ts`/`useChatSession.ts` 改用 `/me/model` 的节点、用量按用户、无可用模型提示）、`native/ui/source-overlay.json` | tsc/Vite；主会话演示环境两用户各配档并对比任务用量、390/深色 | P6b、P6c | gemini-flash／ds-flash |
| **P7a** 管理接口（后端） | 管理员经 API 建租户与用户、重置口令、停用、归档；列表带租户列 | `native/webapi/**`（`admin_*.go`、列表项 `tenant_id`/`tenant_name`）、`native/pgschema/**`（若需 0012）、`native/AUDIT.md` | 定向：权限（普通用户 403）、最后管理员保护、临时口令只回一次、归档踢线、`default` 不可归档、审计 | P6a | o-latest |
| **P7b** 管理界面（前端） | 平台管理 · 租户/用户页完成建号到登录；全部租户视图提示与禁用新建；审计操作者/租户列 | `native/ui/source-overlay/**` | tsc/Vite；主会话演示环境两角色各走一遍 | P7a、P6b | gemini-flash／ds-flash |
| **P8** 节点隔离（部署） | 模型节点以独立 OS 用户/容器运行，state-dir 密钥、连接串、访问密钥对节点不可读，工作目录按会话隔离；Agent 在终端里 `cat` 平台密钥失败。**已完成（11-30）**：`--node-user`/`$WSCYBER_NODE_USER` 配置后终端外部命令、重定向、PTY（tmux 会话）、Chromium 以节点用户运行（root 用 Credential/setpriv，非 root 用 sudo），终端环境白名单（不传 `DATABASE_URL`/`WSCYBER_*`，隔离关闭时也生效），浏览器/爬虫只接受 http/https；工作目录仍按节点所有者分（未做按会话/按用户 OS 隔离，见 §11 风险 1 残余） | `native/cmd/wscyber-hub/**`、`native/patches/cyber/**`、`native/webapi/**`、`native/DEPLOY.md`（§14） | 定向测试（root + nobody：终端/重定向/tmux/PTY/Chromium/proxychains，credential 与 sudo 两种方式）+ 演示环境以 `--node-user nobody` 跑 `proxy-demo`/`selftest --chain`/`browser-demo`/`egress-demo` | P7b | o-latest |
| P5x（可选） | 写锁收窄到租户 | `native/webapi/store_tx.go` 及并发测试 | 两租户并发写测试 | P5c + 等锁日志证据 | o-latest |

**演示环境两租户数据（P5c 起，`scripts/demo-stack.py`）：**
- `up`：建租户 `default`（默认租户）与 `demo-b`（演示租户 B）；P6a 起再建用户 `demo-admin`（管理员）、`alice`（default）、`bob`（demo-b），随机口令写 `var/demo/users.txt`（0600，主会话浏览器验收用），不打印到日志。
- `tenant-demo` 剧本（访问密钥 + `X-WSCyber-Tenant`）：两租户各建一个资产与任务（同名代理档“演示代理”各一份以验证租户内唯一）、各跑一次模拟模型研究链得候选（两租户漏洞编号都从 1 开始）、A 建“全局”审批规则而 B 没有（同一命令 A 被拦 B 放行）、只有 B 配企业微信演示 Webhook（推送只出现在 B）、两租户 SLA 不同；最后交叉读对方任务/证据/漏洞/会话事件订阅全部 404/NOT_FOUND，打印逐项核对表。
- 全部数据为中性合成（`*.example.test`/本地模拟目标），与现有剧本同。

---

## 11. 风险

| # | 风险 | 处理 |
|---|---|---|
| 1 | 节点终端与 Hub 同主机同用户，工作目录在 state-dir 内：Agent（或普通对话）可执行 `cat` 读取 `access.key`、连接串文件、`webapi-secrets.key`，拿到 system 能力或直连数据库，绕过全部租户隔离 | **已由 P8 关闭（需部署时配置节点用户，见 `DEPLOY.md` §14）**：终端外部命令、重定向、tmux/PTY、Chromium 以独立节点用户运行，state-dir 0700 下的密钥/连接串/访问密钥对其不可读，终端环境不含连接串与 `WSCYBER_*`。**残余风险**：①未配置节点用户（开发/演示默认）时仍是原状；②所有平台用户的节点共用一个节点 OS 用户，节点工作根组内互相可读写（用户 A 的终端可读用户 B 节点工作区里的文件，不含平台密钥）；③katana、playwright、文件工具在 Hub 进程内以 Hub 用户运行：katana 在隔离时拒绝本机文件参数（按已存在路径判断，检查与打开之间有竞态窗口）；playwright 的截图/状态/HAR 等文件路径在隔离时限定在本次会话工作目录内（含解析符号链接，拒绝目录外目标；检查与写入之间的竞态窗口同样存在，最坏是覆盖工作区外文件造成损坏），文件工具限定在节点工作区（`os.Root`，不跟随越界符号链接）；④节点用户仍可访问本机回环服务（Hub 端口需访问密钥、ProxyHub 需令牌、浏览器中继会补令牌）与 PostgreSQL（若 `pg_hba` 对本机信任则可直连）；⑤sudo 形态下本次调用的代理令牌出现在 `sudo` 进程命令行（本机其它用户可见，建议 `/proc` 挂载 `hidepid=2`） |
| 2 | 上游传输层身份缺口（Connect 不经中间件、WS 连接丢身份、WatchEvents/命令/PTY 不核对） | P5b 三个上游文件替换 + 表驱动测试；上游升级时清单哈希保护 |
| 3 | 单行设置/“全局”规则在跨租户身份下静默读到他租户行 | §2.1 新语义 + 单行读取显式租户 + 两租户测试逐个单行表 |
| 4 | 节点侧漏网的无身份路径：RLS 下表现为写失败或空读（fail-closed 但功能坏） | webapi 无身份报错并带调用点日志；P5b/P5c 每个工具与观察者两租户用例；演示全剧本回归 |
| 5 | 管理员全部租户视图下的跨租户引用与客户端 ID 撞库 | 引用同租户触发器（WT005）、`asRecordTenant`、409 `id_taken` |
| 6 | 上游 overlay 文件从 5 个增至 8 个（后端），升级重移植面变大 | 每个替换只含必要 hunk，文件头注释列出差异；哈希保护 |
| 7 | 计划/自动验证/推送的全局并发与限频被单租户占满 | 调度按租户轮转、推送限频按租户 |
| 8 | 认证代码由执行模型编写可能触发安全分类器拦截 | 按“拦截改派”规则停下请用户定 |
| 9 | 每个模型所有者一个进程内节点：节点数随有会话的用户数增长（每个节点一套 Harness、出口端点、浏览器扩展、工作目录） | 按需启动、不随空闲停止（避免旧会话“节点不在线”）；启动时只拉起近 7 天有会话的用户；内部平台用户量下可接受，P6c 测资源占用并写 RUNNING.md（§13.4） |
| 10 | 同租户成员可在他人会话里继续发消息，消耗的是会话所有者的模型额度 | 按已定规则“会话用所有者模型”；界面标明“此会话使用 X 的模型”，用量按会话所有者计（§13.2） |
| 11 | 平台默认档被多人共用时，额度不再按人分开 | 用量仍按会话所有者统计；管理员可关“允许使用平台默认” |
| 12 | 用户停用后其任务、资产、漏洞只有管理员可见（同租户同事接不了手） | 本期接受；管理员可按记录操作（用所有者模型时所有者已停用 → 无可用模型，提示）；转交另立（Q16） |
| 13 | 漏洞编号租户内递增、用户只见自己的：普通用户看到的编号有空洞（V-1、V-4…） | 按已定“编号租户内递增”保留；界面不做“连续编号”承诺（Q17） |
| 14 | 租户共享对象（代理档、本租户范围规则）被同事修改/删除会影响我的任务，而引用方对他不可见 | 引用计数与删除前检查以 `system(t)` 统计全租户（只回计数不回明细）；共享设置事件对本租户成员可见（§15.2） |
| 15 | 所有者维度遗漏：某子表忘了继承或某入口以错误所有者落库（如管理员按记录操作落成管理员自己） | 数据库层强制（继承触发器 + 引用同所有者 + RLS），一致性测试“每张业务表要么有 owner 列要么在租户共享白名单”；`asRecord` 统一入口 |

---

## 12. 已定问题（11-28 主会话答复）

| # | 问题 | 已定 |
|---|---|---|
| Q1 | 节点终端可读平台密钥 | 本期接受为**已知限制**，在本文、`DEPLOY.md`、管理界面说明里如实写；P7 后做 **P8 节点隔离**（独立 OS 用户/容器、密钥与连接串对节点不可读、工作目录按会话隔离），已列入 §10 |
| Q2 | 无法归属会话的评估/压缩用量 | 先按会话所有者归属：P6c 起这些调用发生在所有者自己的模型节点，用户总能确定；租户匹配到会话取会话租户、普通用户取其所属租户；只有管理员节点上无法匹配会话的调用记平台级（`tenant_id` NULL，带 `user_id`）（§13.6） |
| Q3 | 管理员切换租户 | 服务端会话 `active_tenant_id` + 响应头回显 + 写请求带期望租户头；`X-WSCyber-Tenant` 只给访问密钥脚本（§6.5） |
| Q4 | 全局写锁 | 本期不收窄，加等锁耗时日志（§9） |
| Q5 | 普通用户与模型配置/节点名册 | 改为**模型按用户**：普通用户读写自己的模型档（§13）；节点名册 P6d 起只给管理员，普通用户经 `/me/model` 看自己的节点 |
| Q6 | PTY 与普通对话 | PTY 只给管理员；普通对话保留给普通用户，按租户隔离，用会话发起人的模型 |
| Q7 | 首个管理员 | CLI 直连数据库创建；浏览器不再接受访问密钥登录；访问密钥只给节点/自动化 |
| Q8 | 会话期限与锁定 | 绝对 7 天、空闲 12 小时；同用户名连续失败 5 次锁 15 分钟；不做配置项 |
| Q9 | 新建/重置口令后强制改口令 | 是 |
| Q10 | 改所属租户、删除用户 | 不提供，用停用 + 新建 |

补充 1 的 Q11 已被补充 2 取消；Q12–Q14（§13.9）与补充 2 的 Q15–Q18（§15.9）**均按推荐已定（主会话 11-28）**。


---

## 13. 模型配置按用户（11-28 补充 1）

用户原话：“模型应该是用户可以自己配置的，因为每个人可能选择的模型不一样，毕竟额度也是分开计算的。”本节取代“研究模型配置全局、仅管理员”。

### 13.1 规则

| 项 | 规则 |
|---|---|
| 个人模型档 | 每个用户（含管理员）可有多档、选一档为当前档；字段沿用上游 `LLMProviderConfig`：`name`、`provider`、`base_url`、`api_key`（只写不回显，接口只回 `api_key_set`；改其它字段不要求重填）、`model`、`proxy`、`max_tokens`、`context_window`、`timeout`、`images`。存数据库，密钥用 `secretBox` 加密（AAD＝`model:<profile_id>`），不再写 state-dir `cyber.yaml` |
| 平台默认档（可选） | 管理员设一档（同字段）；开关“允许租户用户使用平台默认模型”，默认**允许**。用户没有当前档时：允许 → 用平台默认，界面标“使用平台默认模型”；不允许或没有平台默认 → 无可用模型，发起会话 409 `no_model`（提示去“我的模型”配置） |
| 生效顺序 | 用户当前档 → （允许时）平台默认档 → 无可用模型 |
| 配置变化 | 保存即生效；只影响**之后的轮次**（进行中的轮次保留已取的 Provider 快照，上游语义） |
| 可见性 | 用户只能看、改自己的档；管理员能看各用户“是否已配置、当前用哪档（名称/供应商/模型）、是否在用平台默认”，看不到密钥；管理员管理平台默认档 |
| 额度 | 本期只统计、不设上限（§13.6） |

### 13.2 会话所有者（会话用谁的模型）

`chat_sessions.owner_user_id` 记所有者；所有者决定模型（及其节点，§13.4）与用量归属。

| 会话 | 所有者 | 写入方式 |
|---|---|---|
| 研究会话（新建任务、从资产发起、点“开始”） | 任务所有者（＝创建者；从资产发起＝资产所有者） | 身份 `OwnerID`（§15.3） |
| 验证 / 复测 / 报告会话（人工点击） | **任务所有者**（补充 2：只有所有者或管理员能点） | 身份 `OwnerID`＝任务所有者 |
| 漏洞卡“申请复测” | 代表候选所在任务的所有者 | 同上 |
| 自动验证（R-AV） | 任务所有者 | 后台 `Identity{Role:system, TenantID, OwnerID: 任务所有者}` |
| 计划任务的研究会话与计划后续（自动验证/复测） | **资产所有者**（补充 2：只有所有者或管理员能启用计划，不另记启用人） | 后台同上；该用户被停用或无可用模型 → 本次运行 `failed`，登记 `schedule_failed` 运营通知，**不换用他人模型** |
| 子 Agent 会话 | 父会话所有者（子会话在父会话的节点里运行） | Hub 无会话行；`webapi_task_subsessions` 增 `owner_user_id` 同父会话 |
| 普通对话 | 新建的用户 | WS 连接身份 |
| ResetSession / 会话轮换（/clear、/compact 产生的续接会话） | 原会话所有者 | 续接会话在同一节点产生，所有者沿用；ResetSession 新会话由调用者 Open，P6c 在 dispatch 节点归属检查里规定“重置只能开在原会话节点上” |
| 管理员在他人会话里继续发消息 / 管理员对他人任务发起验证等 | 不变（仍是会话/任务所有者） | **用所有者的模型**（§15.5）；审计 actor 记管理员。同租户其他普通用户看不到该会话（补充 2，原 Q11 取消） |

升级前已有的会话/任务/计划所有者为空 → §13.7 回填。

### 13.3 数据（`0013_user_models.tx.up.sql`，P6c，只增；补充 2 后编号顺延，所有者列在 0012）

| 对象 | 内容 | RLS |
|---|---|---|
| `webapi_model_profiles` | `id`（随机）、`owner_user_id NOT NULL REFERENCES users(id)`、上游 LLM 字段（`api_key_cipher`）、`created_at`、`updated_at`；唯一 `(owner_user_id, name)` | 不带 `tenant_id`（属于用户而不是租户；一致性测试白名单）；策略 `owner_rw`：`owner_user_id = app.user_id` 或 `app.role IN ('admin','system')`（管理员只经“是否已配置”接口读投影，接口从不回密文） |
| `webapi_user_models` | `user_id PK REFERENCES users(id)`、`active_profile_id`（空＝不选，走平台默认）、`node_id`（该用户模型节点 ID，§13.4）、`updated_at` | 同 `owner_rw`（按 `user_id`） |
| `webapi_platform_model` | 单行 `id='default'`：上游 LLM 字段 + `allow_users boolean NOT NULL DEFAULT true`、`updated_at` | 读：任何已登录身份（只经接口投影）；写：admin/system 未设租户 |
| `chat_sessions.owner_user_id` | 补充 2：移到 0012（§15.3），默认 `wscyber_current_owner()`；上游模型不知道这一列，`CreateSession` 插入时由事务 GUC 填 | `owner_rw`（§15.2） |
| ~~`webapi_tasks.created_by_user_id`、`webapi_asset_schedules.enabled_by_user_id`~~ | 补充 2 取消：所有者统一用 §15 的 `owner_user_id`（0012） | — |
| 用量表所有者 | 补充 2：统一为 §15 的 `owner_user_id`（继承任务，回退节点所有者/调用者），不另加 `user_id` | 随表 |

研究会话主用量来自 `chat_aop_events` 的 Usage 事件，按 `chat_sessions.owner_user_id` 归属，不加列。

### 13.4 接到原生节点

**事实（纠正任务包前提）**：节点不是“每会话一个 Profile”。上游节点循环 `RunWebSocketWithCapabilities` 只建一个 Profile（`pkg/node/agent.go:45-70`），图变化才重建；节点内全部会话共用这个 Profile 的 `provider.State`，会话在轮次边界 `refreshProvider` 读 `State.Current()`（`agent/session/session.go:1029-1036`），新会话按 `Current()` 取 `Model/MaxTokens/ContextWindow`（`session.go:580-590`）。`productModelProfile.desired()` 只用于状态核对，真正下发靠 `ReloadProvider`（`model_product.go:145-188`）。

| 方案 | 做法 | 结论 |
|---|---|---|
| A 单节点 + 路由 Provider | 节点 `State` 里放一个“路由 Provider”，按请求的会话找所有者 Provider | **不采用**：评估与压缩请求不带 `SessionID`（`evaluator.go:147`、`compact.go:292`），并发时无法确定该用谁的模型（只能失败或猜）；`ContextWindow/MaxTokens` 来自共享快照，不同用户的上下文窗口无法各自正确；还要转发流式/图片等可选接口 |
| B 改上游会话按会话取 Provider | overlay `agent/session/*` 加“每会话 Provider 解析”钩子 | 不采用：改上游运行循环核心，升级面大 |
| **C 每个模型所有者一个进程内节点（推荐）** | 节点 = 所有者；该节点的 Profile 只解析所有者的生效档；会话按所有者开在其节点上 | 采用：执行、评估、压缩、recap、子 Agent 都在同一 `State` 内，天然正确；`ContextWindow` 按用户；**不需要新增上游 overlay** |

方案 C 细节：

| 项 | 设计 |
|---|---|
| 节点 ID | `webapi_user_models.node_id`：新用户 `wscyber-model-u-<user_id 前 12 位>`；**首个管理员沿用旧 `wscyber-model-node`**，使升级前的会话仍绑在可用节点上（§13.7）。节点名对外显示“<显示名> 的模型节点” |
| 节点管理器（`cmd/wscyber-hub`，新） | `Ensure(ctx, userID) (nodeID, error)`：未运行则启动一个进程内节点（同 `serveProductModelNode` 的 `node.RunWebSocketWithCapabilities` 调用，独立工作目录 `model-node-<user>-*`，同一 Capability）并等到出现在节点名册（≤10s）；`Reload(userID)`；`Stop(userID)`。Hub 启动时只为近 7 天有会话的用户预启动；其余按需。**不随空闲停止**（否则旧会话 RunTurn 得“节点不在线”）；用户停用时：拒绝新轮次、运行中的轮次自然结束后关闭节点 |
| Profile 解析 | `newProductModelProfile` 带 `ownerUserID`；`desired()` 改为读该用户生效档（个人当前档 → 允许时平台默认 → 空）；`ReloadProvider(ctx, config)` **忽略上游广播传入的 config**，一律按 `desired()` 解析再 `state.Set`（Hub 广播只是“该刷新了”的信号）；`AgentStatus` 照旧对比 `desired()` |
| 配置变化通知 | webapi 保存个人档/切当前档 → 提交后调 `Reload(userID)`；平台默认档或允许开关变化 → 对所有“在用平台默认”的用户 `Reload`；变化只影响之后的轮次（上游 `refreshProvider` 在轮次边界取新实例） |
| Provider 实例缓存 | 每节点 `clients` 已按配置相等复用（`model_product.go:164-169`），即按 (用户, 档) 缓存；旧实例在节点关闭时统一关闭（现有逻辑） |
| 会话开在哪个节点 | webapi `startSession`（`asset_launch.go:399-450`）把 `pickWebAPINode(agents)` 换成 `Ensure(ctx, owner)`；已存在会话找不到节点时也先 `Ensure(owner)`；前端普通对话与工作区不再从名册挑节点，改用 `GET /api/webapi/me/model` 返回的 `node_id`（会先 `Ensure`） |
| 防用他人模型 | 已替换的 `application_dispatch.go` 在 OpenSession 增第四处检查：`node_id` 必须是调用者的节点（经认证器钩子 `AllowNode(identity, nodeID)` 判定；admin/system 不限）；ResetSession 新会话必须与原会话同节点。RunTurn 等操作已绑定会话，不再单独查 |
| 演示/测试模式（`--model-node`，`model_node.go`） | 同样按所有者起节点；模拟模型端点作为平台默认档；`demo-stack.py` 给两个演示用户各配一档（模拟模型按档名返回不同前缀，便于肉眼核对“走了谁的模型”） |
| 外部节点（管理员“快速接入”的节点） | 不属于任何用户；收到的上游配置广播＝平台默认档（下条），只供管理员使用（OpenSession 节点归属检查对普通用户拒绝外部节点） |

上游 Config Service 与配置下发：

| 上游件 | 多用户下处理 |
|---|---|
| `ConfigStore`（`cmd/wscyber-hub/model_config.go` 包装 `host.FileConfigStore`） | 改为**数据库版**：读写 `webapi_platform_model`（平台默认档），不再读写 `cyber.yaml`。本项目代码实现接口（`webservice.ConfigStore` 四方法），无需 overlay |
| `ConfigService/GetConfig`、`UpdateConfig`、`ActivateProfile`、`TestLLM`、`ListModels`、`TestConnection`（上游 `pkg/web/api/config.go`） | 保留为**管理员编辑平台默认档**的入口（复用上游配置面板）；普通用户写入 403、`GetConfig` 只读；个人档不走它 |
| 节点配置下发（`service/node_config.go` `nodeConfig`、`agents.go:457` `BroadcastConfigReload`） | 保留：下发内容＝平台默认档；正式模型节点忽略内容只当刷新信号；外部节点照常使用 |
| `SetResearchModelReader`（判断模型沿用研究模型） | 改为按会话所有者解析（§13.8） |
| 需 overlay 的上游文件 | **无新增**；只在 P5b 已替换的 `application_dispatch.go` 多一处 hunk（OpenSession 节点归属）。`connect.go`、`config.go`、`node_config.go`、`agents.go`、`agent/session/*` 均不改 |

### 13.5 接口

| 接口 | 谁 | 说明 |
|---|---|---|
| `GET /api/webapi/me/models` | 本人 | 自己的档列表（不回密钥，`api_key_set`）+ 当前档 ID + 平台默认是否可用（名称/供应商/模型，不回密钥）+ 生效来源 `own`/`platform`/`none` |
| `POST /api/webapi/me/models` | 本人 | 新建档；名称本人内唯一 |
| `PUT /api/webapi/me/models/{id}` | 本人 | 改档；`api_key` 省略＝保留 |
| `DELETE /api/webapi/me/models/{id}` | 本人 | 删当前档 → 当前档清空（回落平台默认） |
| `PUT /api/webapi/me/model` | 本人 | `{"active_profile_id": "<id>"|""}` 切当前档；触发 `Reload` |
| `GET /api/webapi/me/model` | 本人 | 生效档摘要 + 本人节点 `node_id` 与在线/就绪状态（先 `Ensure`） |
| `POST /api/webapi/me/models/{id}/test` | 本人 | 测试连接（同判断模型测试的做法，计用量角色 `probe`，不计入任务） |
| `GET /api/webapi/admin/model-users` | admin | 各用户：是否已配置、当前档名称/供应商/模型、是否在用平台默认；不含密钥 |
| `PUT /api/webapi/admin/platform-model/policy` | admin | `{"allow_users": bool}`；平台默认档本身经上游 ConfigService 编辑 |
| 审计 | — | `model.profile_create/update/delete`、`model.select`（用户，平台级 NULL 租户；只记名称/供应商/模型，不记密钥）、`model_config.update`（平台默认）、`model.policy` |

### 13.6 用量与额度

| 项 | 设计 |
|---|---|
| 归属 | 研究会话 Usage 事件 → `chat_sessions.owner_user_id`；子 Agent → 父会话所有者（`webapi_subsession_usage.user_id`）；评估/压缩 → **节点所有者**（模型节点按所有者划分，调用发生在哪个节点就是谁的模型，`user_id` 总能确定）；判断模型 → 被判调用所在会话的所有者（沿用研究模型时消耗的就是其额度） |
| 租户 | 匹配到会话 → 会话租户；匹配不到 → 普通用户取其所属租户；管理员节点上匹配不到 → 平台级（`tenant_id` NULL，带 `user_id`） |
| 查询 | `GET /api/webapi/usage` 增 `by_user`（用户 ID、显示名、各角色 token）；任务用量 `GET …/usage?task_id=` 增“按用户”；管理员全部租户视图＝全平台按用户汇总；普通用户**只看自己的**（补充 2） |
| 额度上限 | 本期不做。以后要做：表 `webapi_model_quotas(user_id, period, token_limit)`；执行请求在上游 `hooks.ModelRequestPolicy`（子 Agent 已用它限次，`retry.go:281`）按节点所有者拒绝；评估/压缩在节点 Provider 包装层（`EvaluatorUsageProvider` 同位置）拒绝；按用户统计口径与上面一致 |

### 13.7 现有单用户预览的迁移

| 步骤 | 内容 |
|---|---|
| 1 | P6c 版本 Hub 启动：`webapi_platform_model` 为空且 `model-config/cyber.yaml` 存在 → 把 yaml 的当前启用档导入为**平台默认档**（`allow_users=true`） |
| 2 | 若已有管理员：把 yaml 的**全部档**复制为最早创建的管理员的个人档，当前档＝yaml 当前档；`webapi_user_models.node_id='wscyber-model-node'`（沿用旧节点 ID，旧会话绑定不变）。若还没有管理员：步骤 2–3 推迟到 `user add --admin` 建第一个管理员时在同一事务完成 |
| 3 | 所有者回填：补充 2 后由 P6a2 完成（§15.7），本片只核对已回填 |
| 4 | yaml 改名 `cyber.yaml.imported`，之后不再读；开发期不另做备份（11-26 决定） |
| 5 | 现有 3 个预览任务的计划/自动验证继续以该管理员身份与模型运行 |

### 13.8 审批判断模型“沿用研究模型”

| 项 | 规则 |
|---|---|
| 来源 | `source=research_model` ＝ **沿用发起该被判调用的会话所有者的研究模型**（其生效档：个人当前档或允许时的平台默认）；所有者无可用模型 → 判断不可用，按 `on_error` 处理（转人工；无人值守拒绝） |
| 自定义连接 | `source=custom`（JEV/OpenAI/Anthropic）仍按租户配置（`webapi_judge_settings`，§2.2），不随用户 |
| 试一试 / 测试连接 | 无会话：用当前登录用户的生效档 |
| 实现 | `ResearchModelReader` 签名改为 `func(ctx, ownerUserID string) (ProviderConfig, error)`；`judgeInput` 带会话所有者；判断缓存键已含连接与密钥摘要，天然按用户分开 |

### 13.9 补充 1 新增待决（附推荐）

| # | 问题 | 推荐 |
|---|---|---|
| Q11 | ~~同租户成员能否在他人会话里继续发消息~~ | **补充 2 取消**：普通用户看不到他人会话；只有所有者与管理员能操作，管理员操作时用所有者模型（§15.5） |
| Q12 | 接入方式用“每所有者一个进程内模型节点”（方案 C） | **已定（主会话 11-28）**：采用 C；资源占用在 P6c 实测并写进 RUNNING.md，若用户数大再考虑空闲回收 |
| Q13 | 节点名册是否对普通用户隐藏（名册含各用户节点的模型名） | **已定**：P6d 起隐藏，普通用户只看自己的节点（`/me/model`） |
| Q14 | 用户被停用后其模型节点 | **已定**：立即拒绝新轮次；运行中的轮次自然结束（不强杀，避免证据半写）后关闭节点；其计划按 §13.2 记失败并通知 |

---

## 14. P5a 实现说明（11-28）

实现 §10 P5a 行：`native/pgschema/migrations/0010_tenancy.tx.up.sql`（§2.3 十步）、webapi 7 处单行表 `ON CONFLICT (tenant_id, …)` 与漏洞编号计数器（`finding_store.go` `nextFindingNumber`）、overlay `store_sqlite.go` 池会话默认 `app.role=system`。身份链路未动（P5b）：webapi 与 overlay 存储“无身份＝system+default”照旧，因此现有单租户全链在强制 RLS 下不回退。既定语义未改，下列为实现细节与偏差。

| # | 项 | 说明 |
|---|---|---|
| 1 | 表数 | 实际 **66 张业务表 + 4 张身份表 = 70 张**强制 RLS（0001 原生 4 + webapi 44，0002–0009 为 18 张而非 §2.2 合计里写的 22；§2.2 逐表清单本身是 18 行）。§2.2“70 张业务表 + 4 张身份表”为计数笔误，意图（除迁移表外全部 ENABLE+FORCE）不变。测试从 `pg_class` 取全部 public 表断言 `relrowsecurity AND relforcerowsecurity`（迁移表除外、且必须未启用），并断言共 70 张 |
| 2 | 计数器播种 | `ON CONFLICT (tenant_id, name) DO UPDATE SET value = GREATEST(现值, MAX(number))` 代替 `DO NOTHING`：万一已有更小的计数器行也不会发出重复编号；P5a 前应用从未写过该计数器，结果相同 |
| 3 | 取号 | 写事务内先 `SELECT tenant_id FROM webapi_tasks WHERE id = 任务`，再按 §2.4 的 `INSERT … ON CONFLICT … RETURNING value`；编号不再随候选删除回收（原 `MAX+1` 删光后会退回 1） |
| 4 | 审计归属 | 保留列默认值 `wscyber_current_tenant()`，触发器 `wscyber_audit_tenant` 只在 `tenant_id` 仍为 NULL 时依次取任务、资产、GUC。设了租户时他租户任务/资产本就不可见，结果与“任务→资产→GUC”一致；未设租户（`system("")`/`admin("")`）时默认值为 NULL，由触发器按任务→资产补，都没有＝NULL（平台级） |
| 5 | 定级归属 | 触发器名沿用 `wscyber_tenant_inherit`（函数 `wscyber_triage_tenant`），使“每表恰有默认值或继承触发器”的一致性测试与“先继承再 zref”的名字序都成立。asset 非空 → 资产；`finding:<id>` → 候选；其它键 → GUC（未设 `WT001`）；来源行不存在/不可见 `WT003`，显式或会话租户不一致 `WT002`（与 `wscyber_inherit_tenant` 一致） |
| 6 | 引用同租户 | `wscyber_ref_same_tenant` 与 `wscyber_rule_scope_tenant`（触发器 `wscyber_tenant_zref_scope_id`）在 UPDATE 时**只在引用列变化时复核**：引用行事后被删（如任务删除后残留的规则、代理档删除）不妨碍改同一行其它列。引用行不存在或在 RLS 下不可见均 `WT005` |
| 7 | 可空用量 | `wscyber_inherit_tenant_nullable` 是 `wscyber_inherit_tenant` 的副本，仅“外键列为空且未设租户”时允许 NULL；`aop_request_ledger` 默认值改 `wscyber_current_tenant()` |
| 8 | 通知继承 | `webapi_notifications` 去默认值、加继承触发器后，`task_id` 非空但任务行不存在/不可见即 `WT003`（原为根表不核对）。现有路径都在任务存在时登记；若任务删除与登记并发，登记会失败并按既有重试/放弃逻辑处理（P5c 后台按租户时再复核） |
| 9 | P5a 期间的身份效果 | `wscyber_can_see` 新语义下 `system(default)` 只见 default：P5b 前所有路径都落 default，行为不变；但上游 `Background()` 路径（仍是 system+default）对他租户会话追加事件得 `WT003`（原为 `WT002`）——P5b 改为 `system("")` 后消失（`pgschema/storetest` 已记录） |
| 10 | 池会话默认 | `RuntimeParams["app.role"]="system"` 作为启动参数直接生效（PG 接受带点的占位参数），无需改用 `options=-c …`；事务内 `set_config(…, true)` 覆盖、事务结束回到 system。测试覆盖：存储池裸查询跨租户可见、普通池无身份读空、连接归还后只剩会话默认 |
| 11 | 测试侧 | 绕过存储层直接核对行的测试一律带身份：webapi 测试改用 `store.sysORM(t)`（同库另开会话默认 system 的池，存储自己的池保持生产语义）；`taskStore` 为此记下打开时的连接串（不回显）。0002–0009 的增量迁移测试停在 0009（其后无身份读会读空），0010 在有数据库上的升级由 `migrate_0010_test.go` 覆盖。`cmd/wscyber-hub` 版本断言 9→10、`internal/testdb` 自测读表改带身份（两处均只改测试，超出 §10 可写清单但属版本号与 RLS 的机械跟随） |
| 12 | 未在 P5a | §2.4 Webhook/判断模型密文 AAD 按租户（P5a 行未列，留 P5b/P5c）；单行设置读取显式 `tenant_id = ?`（§3.4，P5b）；`tenant_required`/`WT005` 的 HTTP 映射（P5b） |

### 14.1 P5b 实现说明（11-28）

实现 §10 P5b 行：§3 身份链路（3.2 占位中间件、3.3 Connect/WS、3.4 webapi 存储、3.5 overlay 存储、3.6 会话推断、3.7 无身份收紧）、§4.1/§4.2 入口、§2.4 `id_taken` 与密文 AAD、`tenant_required` 映射。后台任务按租户（§5）未做，留 P5c；登录未做（P6a）；所有者隔离未做（P6a2），身份结构已预留 `UserID`/`OwnerID`。

| # | 项 | 说明 |
|---|---|---|
| 1 | overlay 清单 | 新增 4 项：`auth.go`（`8a5260a1…`）、`auth_hook.go`（新文件）、`application.go`（`850f48a3…`）、`application_dispatch.go`（`bc3bf285…`），哈希均与 §6.1 一致。`store_pg_identity.go`、`store_sqlite.go` 原已在清单 |
| 2 | 认证器注册（偏差） | §6.1 写的是包级 `SetRequestAuthenticator`；实现为 `(*Auth).SetRequestAuthenticator` 实例方法——同进程可有多个 Hub（测试），包级全局会互相覆盖。Hub 用扩展 `authenticatorExtension` 在 `Load` 阶段经 `extension.Use[web.Auth]` 取到本实例 Auth 装入，时机仍在 host 开始服务前。会话句柄类型名 `AuthSession`（§6.1 写 `Session`，包内已有大量会话类名字） |
| 3 | 占位认证器 | overlay 内置 `AccessKeyIdentity`（bearer → `system(X-WSCyber-Tenant|"")`、`/api/aop/node/ws` 恒 `system("")`、cookie → `admin("default")`）；webapi `AccessKeyAuthenticator` 复用它并在 `Authorize` 核对租户存在且未归档（不存在/归档 400，10 秒缓存）。Middleware：所有路径解析身份、`/api/`+`/cyber.rpc.` 无身份 401、回显 `X-WSCyber-Tenant`（全部租户视图 `*`）、`X-WSCyber-Expect-Tenant` 不符 409 `tenant_changed`、`agent-token` 仅 admin/system。`connectAuthInterceptor` 的只含头请求照常可判定（只依赖头） |
| 4 | dispatch 守卫 | 三处之外**多一处 ListEvents**：上游 `Sessions.ListEvents` 不先 `GetSession`，直接按 session_id 读事件（RLS 下他租户为空列表，不泄露但语义与 Run/Close 的 NOT_FOUND 不一致），WS 路径加同一守卫 → `LIST_EVENTS_FAILED`。Connect `SessionService/ListEvents` 走上游 API 未改：他租户返回空列表（§3.3 已接受“RLS 自然拒绝”） |
| 5 | overlay 存储 | 无身份＝`system("")`；`CreateSession` 无租户返回 `ErrTenantRequired`；`archiveArtifactEvents` 无租户时按事件 `SessionId` 查会话租户分组写，会话不存在的制品丢弃并 `slog.Warn`。新增仅测试用导出 `ArchiveArtifactEventsForTest`（storetest 在包外） |
| 6 | webapi 身份（`webapi/identity.go`） | 显式身份 → 照用；有调用上下文 → `sessionTenant`（`chat_sessions` → 任务首会话 → 验证/复测/报告会话 → 子会话，按此优先级取一行；容量 4096、只按容量淘汰）；**会话尚无任何记录时推断为 `system("")`（偏差）**：§3.6 未写这种情况；本机直连/测试会话与尚未落库的普通对话会走到，按会话 ID 的精确查询查不到即“非任务会话”，与 P5b 前语义一致，需新建根表行的写在 `system("")` 下仍 WT001，不会落错租户。其余无身份 → `errNoIdentity`（日志带 webapi 内调用链）|
| 7 | 节点侧入口 | 调用上下文自动推断；事件自带会话的钩子（`RunEnd`/`BeforeRun`/`ModelRequestPolicy`/子会话 `SessionStart/End`，后者按父会话）用 `sessionScoped` 包一层；出口代理（授权、拨号、denyUnrouted、flow 完成、隧道记录）、子会话用量观察者、节点 guardrail Pending/Resolve 用 `withSessionTenant`；评估/压缩用量：认领到会话 → 会话租户，认领不到 → `system("")`（行 `tenant_id` NULL，平台级）；AIA 审计 sink 入队时捕获调用 ctx；审批终态 backlog 项带入队租户、重试 `system(t)` |
| 8 | 后台（P5b 过渡） | 计划调度、推送/运营登记/周报、自动验证三个 goroutine 入口显式 `WithSystem(ctx, "default")`（常量 `legacyBackgroundTenant`，P5c 改为 §5 的扫描 + 逐条）；启动恢复（遗留子会话、遗留待审批）已按 §5 用 `system("")`。无令牌的出口拒绝记录（无会话可推断）暂记 default |
| 9 | 路由租户分类 | `webapi/route_tenancy.go` 一张表登记 108 条路由（静态 / R / T / A / “记录或新建”），`Routes` 统一包装：只在未选租户的身份（admin("") 或不带租户头的 system("")）下生效——T 类 409 `tenant_required`；A 类按路径参数查记录租户后 `asRecordTenant`（记录不存在交处理器 404；`PUT /tasks/{id}`、`PUT /assets/{id}` 不存在＝新建 → 409）。`asRecordTenant` 对 `system("")` 同样切换（§3.4 只写 admin；访问密钥不带租户头的脚本按记录操作也需要落记录租户）。§4.2 “T”中的读（`GET /vuln-sla`、`/proxies`、`/settings/egress`、`/notify/wecom`、`/approval-rules`、`/judge`）在全部租户视图下也 409，与 §7.2“须先选租户”一致 |
| 10 | 单行设置 | 未改函数签名为显式 `tenantID`（偏差，等效）：读取统一加 `tenant_id = wscyber_current_tenant()`（`currentTenantClause`），即“当前身份的租户”；全部租户视图读到无行＝默认值，写入口先 `requireTenant`/路由 T 类拒绝。审批“全局”规则与内置开关的判定读取同样收窄。总览/漏洞列表在全部租户视图下的 SLA 仍取默认值（按条目租户分组取留 P5c/P7b，界面在全部租户视图下本就只读汇总） |
| 11 | `id_taken` | 任务、资产（插不进又改不到）、凭据（他租户占用）、资产发起的 task_id、验证/复测/报告（插不进又读不到）→ 409 `{"error":"id_taken"}`；原生 OpenSession 撞库为 `OPEN_SESSION_FAILED`（接受）。`WT001`/`ErrTenantRequired` → 409 `tenant_required`，`WT005` → 400 |
| 12 | 密文 AAD | Webhook `notify:wecom:<tenant>`、判断模型 `judge:default:<tenant>`；读取先新 AAD，`default` 再试旧常量 AAD。两张设置表模型加 `tenant_id` scanonly，读取显式 `?TableAlias.*` 带出 |
| 13 | 其它行为修正 | `GET /tasks/{id}/evidence` 原不核对任务存在（不存在/他租户返回 200 空列表），改为先读任务、不可见 404；与 §4.2“按路径 ID 读取他租户 → 404”一致 |
| 14 | 写锁日志 | §9：等全局写锁 >1s 打日志（带调用链）；锁键未改 |
| 15 | 测试 | `webapi/tenant_routes_test.go`：从 `Capability.Routes` 枚举、与 `routeTenancies` 数量一致，B 以 A 的路径 ID 访问每条路由（404 / `id_taken` / 无路径 ID 的路由响应不含 A 的任何标识），A 同路径读 200 作对照；全部租户视图 R/T/A；ID 撞库；单行设置两租户、AAD 挪行不可解与 default 旧 AAD 回退；存储身份规则与会话推断（含子会话）。`cmd/wscyber-hub/tenant_transport_test.go`：真实 Hub + fixture 节点，`/cyber.rpc.*`/`/api/` 无凭据 401、未知租户 400、回显头、WS 连接身份（OpenSession 落租户、无租户 `tenant_required`、撞库失败）、他租户 Run/Cancel/Close/ListEvents/WatchEvents/命令/guardrail/JEV/Upload 全部 NOT_FOUND 类失败、Connect GetSession/ListSessions/DeleteSession 按租户；PTY 角色守卫（user 拒、admin/system 放）。既有测试：webapi 测试进程设 `testFallbackIdentity`＝system(default)（生产恒 nil；新租户测试用 `strictIdentity` 关掉，且生产 goroutine 用到回退会打日志——全包跑一遍为 0）；直接建原生会话、直接调处理器的测试改带 default 身份；`ui_test` 无凭据 `/cyber.rpc.unknown…` 由 404 改为 401（§3.3 目标行为）；评估用量测试改为“未归属＝平台级 NULL，仅全部租户视图可见” |

### 14.2 P5c 实现说明（11-28）

实现 §10 P5c 行：§5 全部后台任务按“`system("")` 扫描 + 逐租户/逐条 `system(记录租户)` 处理”、§4.3 进程内状态（判断缓存键、判断客户端 LRU、推送限频按租户、调度轮转、AIA 与隧道 ctx、用量归属）、§14.1 #8/#10 收尾。所有者维度未做（P6a2），结构已留：后台处理身份统一经 `recordScope{TenantID, OwnerID}.bind(ctx)`（`webapi/identity.go`），P6a2 只需在扫描结果里多带对象所有者、填 `OwnerID`，判断缓存键已含 `OwnerID`。

| # | 项 | 说明 |
|---|---|---|
| 1 | 共用助手 | `scanCtx`＝`system("")`（只读扫描，不用它写业务行）；`tenantScope(ctx, t)`＝`recordScope{TenantID:t}.bind`；`taskStore.workTenants(ctx, activeOnly, 子查询)` 在 `system("")` 下返回有待处理行的租户（`activeOnly` 排除归档租户；平台级 NULL 不返回）；`detachedCtx` 固定调用身份、去掉取消（显式身份 → 按会话推断 → `system("")`）。P5b 的 `backgroundCtx`/`legacyBackgroundTenant` 删除：三个后台 goroutine 的根 ctx 不再带身份，每次处理时按上表决定 |
| 2 | 计划调度 | `dueSchedules`、`latestLaunchedRuns`、`followupRuns` 在 `system("")` 下扫描并经 `scanonly` 列带出 `tenant_id`；SQL 内排除归档租户（到期计划**保持到期、不记运行、不推进** `next_run_at`——取消归档后按“错过多次只补最近一次”处理，与停机一致）。每个计划/后续/运行核对以记录租户处理（发起、记运行、审计、计划失败待登记都落记录租户）。出队 `interleaveByTenant`：租户按首个到期项先后排，轮流各取一项（A1 B1 A2 B2…）；全局并发上限 2 与“研究优先、剩余名额给后续”不变 |
| 3 | 自动验证 | `autoVerifyPendingTasks` 返回 (任务, 租户)、排除归档租户，同样按租户轮转；`startedAutoVerifyRuns` 带租户，收尾以记录租户（归档租户的进行中尝试照样收尾，只写终态） |
| 4 | 推送投递 | `deliverNotifications`：`workTenants` 找出有到期 `queued` 的未归档租户，逐租户 `deliverTenantNotifications`（读本租户配置与 Webhook、取本租户到期项）；某租户未配置/45009/名额用尽只停该租户。`resetSendingNotifications` 启动时 `system("")` 一次跨租户 |
| 5 | 频率窗口 | `notifyRuntime.sent` 改为 `map[租户][]time.Time`，`reserve(tenant, now, n)`；测试推送按设置行租户计。每租户每分钟 18 条（企业微信限频按机器人，每租户一个 Webhook） |
| 6 | 运营登记 | `dueRegistrations` 带租户、排除归档租户；逐行 `tenantScope(row.tenant)` 登记与删除/推迟。`registerOps` 发现关联任务已删除（P5a #8 复核）时改为不关联任务、落处理身份租户，避免 `WT003` 无限重试 |
| 7 | 周报（偏差：去重键） | `tickWeeklyDigest` 用 `workTenants` 列出开了每周摘要的未归档租户，逐租户 `registerWeeklyDigest`（本租户开关、同口径总览、本租户 Webhook）；失败推迟按租户（`digestNext` 改为按租户的 map）。**去重键**：`webapi_notifications` 的唯一索引 `(dedupe_key, kind, verification_id)` 是全平台的，而周报键 `digest:<周>` 不含任何对象 ID——两租户同周会撞唯一索引。非 `default` 租户键加后缀 `@<租户>`（`digest:2026-W48@t-beta`），`default` 保持原键（升级后不重发本周）。没有改索引（0010 之后只增不改） |
| 8 | 启动恢复 | 遗留子会话：`system("")` 一次跨租户（子行 UPDATE、Oracle 释放随行继承）；遗留待审批：`workTenants`（含归档租户）列出租户后逐租户 `cancelInterruptedApprovals`，审计与通知撤销落记录租户（无任务的审批其 `approval.cancel` 审计归本租户，原为平台级 NULL） |
| 9 | 出口（偏差：无令牌拒绝） | 有令牌的拒绝/隧道/flow 已按会话推断（P5b）。**无令牌拒绝**：没有会话可推断租户，而 `webapi_egress_flows.tenant_id` 不可空——记在任何租户都是错归属。改为不写出口记录，登记平台级审计 `egress.deny_untokened`（租户 NULL，只记方法、host、原因，仅全部租户视图可见；`AUDIT.md`、`POLICY.md` 已改） |
| 10 | AIA 审计 | sink 的 `base` 用 `detachedCtx(ctx)`：显式身份照用、节点调用上下文按会话推断，都没有＝`system("")`（审计按任务/资产补租户，仍无为平台级 NULL） |
| 11 | 用量归属 | 评估/压缩：认领到会话＝会话租户，否则 `system("")` → 行 NULL（P5b 已做，本片补两租户与 NULL 用例）。判断用量随调用 ctx（会话推断或请求身份） |
| 12 | 判断缓存与客户端 | 缓存键加租户与所有者（`judgeScope` 取当前身份；task_id 为空的试一试也不跨租户）；Provider 与 JEV 客户端由单槽改为按连接键的 LRU（各 4 个，`judgeClientMax`），淘汰最久未用的并只关空闲连接 |
| 13 | SLA 按条目租户（§14.1 #10） | `loadTriageContext` 在全部租户视图（身份无租户）下读全部租户的 SLA，`triageContext.slaFor(key, asset)` 按条目租户（资产租户；独立候选按候选租户）取，无行＝默认；单租户身份行为不变。总览、漏洞列表、周报、卡片共用 |
| 14 | 未改 | 审批运行时、审批 backlog（P5b 已按条目租户）、出口令牌路由、浏览器中继、重放限频、资产/漏洞库锁、AIA 证书缓存——同 §4.3“不改”行 |
| 15 | 测试 | `webapi/tenant_background_test.go`（`strictIdentity` 下直接调用后台入口，生产路径不依赖测试回退身份）：计划调度两租户 + 轮转出队 + 归档跳过 + 计划后续落各自租户；自动验证两租户发起与按记录租户收尾 + 归档跳过；推送/周报两租户各发各的 Webhook、周报键按租户、频率窗口按租户（A 用尽 B 照发）、计划失败运营通知待登记/登记/投递都只在 B；启动恢复两租户（含无任务审批）；AIA 迟到审计（会话推断/平台级 NULL）与用量身份（认领/平台级）；判断缓存不跨租户、客户端 LRU；全部租户视图 SLA 按条目租户。既有测试仅机械跟随：`digestKey` 多一个参数、`digestNext` 改 map、无令牌拒绝断言改为平台级审计。全包 `test-fallback` 日志 0 次、“存储无身份” 0 次 |
| 16 | 演示 | `scripts/demo-stack.py`：`up` 另起本机模拟企业微信接收端（HTTPS 18084，自签 `127.0.0.1`，只有演示 Hub 进程经 `SSL_CERT_FILE` 信任它；Webhook 仍须 https，生产校验未放宽），按租户路径记录到 `var/demo/wecom/<租户>.jsonl`；新剧本 `tenant-demo`（见 `RUNNING.md` §4）。§10“演示环境两租户数据”中 `tenant-demo` 的原设想（同名代理档、A 的“全局”审批规则、只有 B 配 Webhook、SLA 不同）按 P5c 任务包改为“两租户各配 Webhook + 计划 + 自动验证 + 周报、归档租户计划跳过”；代理档/审批规则/SLA 等单行设置的租户隔离已由 P5b 路由表驱动测试（`tenant_routes_test.go` 单行设置两租户）覆盖，SLA 按条目租户由本片 #13 测试覆盖，未在剧本里重复 |

### 14.3 P6a 实现说明（11-28）

实现 §10 P6a 行：§6（6.2 新包 `native/auth`、6.3 每请求身份、6.4 CLI、6.5 管理员租户切换、6.6 `/api/auth/*`）、§2.3 迁移 0011、§7.1 “仅管理员”校验、§8 审计 actor。所有者隔离（P6a2）未做；身份已带 `UserID`（用户会话），`OwnerID` 仍空。

| # | 项 | 说明 |
|---|---|---|
| 1 | 0011 | `users` 加 `must_change_password`/`password_changed_at`/`last_login_at`；`user_sessions` 加 `active_tenant_id`（引用 tenants）、`idle_expires_at`（NOT NULL，默认 `''`＝已过期；组件写入总给值）与索引 `user_sessions_active_tenant`；`tenants.updated_at`（§2.3 允许并入 0011，P7a 用）；`webapi_audit_events` 加 `actor_user_id`/`actor_name`（默认 `''`）。只增，不改策略与数据 |
| 2 | 组件位置 | `native/auth`：`password.go`（argon2id PHC、并发闸门 2、等时假哈希、规则 8–128 字符且≠用户名）、`store.go`（每事务 `system("")`；用户/租户/会话/审计追加）、`limiter.go`、`service.go`（`RequestAuthenticator` 实现、缓存、在线登记、复核）、`routes.go`（§6.6）、`actor.go`（审计操作者经 ctx 传给 webapi）。扩展点 `PasswordVerifier`（`SetPasswordVerifier`）。webapi 只经 `Capability.AuthService(key)` 与 webapi 共用连接池构造；`webapi/auth_placeholder.go` 删除 |
| 3 | overlay `auth.go` | 装入认证器时 `/api/auth/{session,login,logout,password,tenant}` 全由认证器注册，Auth 只保留 `agent-token`（返回密钥，仍仅 admin/system）；未装入时内置策略只认 bearer，`POST /api/auth/login` 恒 400 `access_key_login_disabled`。cookie 不再接受访问密钥派生值（`SessionValue`/`SessionMatches` 只保留导出名）。`AccessKeyIdentity` 签名改为 `(identity, present, ok)`：显式 bearer 无效不回落 cookie。新增导出 `ClearSessionCookie` |
| 4 | 错误语义 | 401 `invalid_credentials`（不存在/口令错同文案，不存在也跑一次假哈希）；403 `account_disabled`（口令对才判）、`tenant_archived`；429 `too_many_attempts` + `Retry-After`；400 `access_key_login_disabled`/`password_rule`/`invalid_request`；404 `tenant_not_found`。响应体 `{"error":码,"message":中文}`（多一个 `message` 字段，前端可直接显示）。未认证门禁的 401 文本沿用上游 `invalid or missing access key` |
| 5 | 会话载荷（偏差，补充） | 与 §6.6 一致；未登录为 `{"authenticated":false,"tenant":null,"must_change_password":false,"expires_at":null}`（字段恒在，便于前端解构）。访问密钥 bearer 调 `GET /session` 返回 `auth_kind:"access_key"`、`tenant`＝租户头、`tenants`＝全部，无 `user` |
| 6 | 须先改口令（补充） | `must_change_password=true` 时除 `/api/auth/{session,logout,password}` 外的 `/api/` 与 `/cyber.rpc.` 一律 403 `password_change_required`（§12 Q9“强制”在服务端执行，不只靠前端）。CLI 为他人建的普通用户与 `set-password` 重置后为 true；`user add --admin`（操作者自己设口令）为 false |
| 7 | 普通用户的 `X-WSCyber-Tenant`（补充） | 用户会话请求带了与会话租户不同的 `X-WSCyber-Tenant` → 403 `tenant_header_not_allowed`（§6.5：该头只对访问密钥生效；显式拒绝而不是静默忽略，越权尝试可见） |
| 8 | 路径策略 | `Service.Authorize`：admin/system 放行；普通用户拒 `ConfigService/{UpdateConfig,ActivateProfile,TestLLM,ListModels,TestConnection}`、`/api/auth/agent-token`、`/api/webapi/admin/*`；节点 WS 只给访问密钥（admin 会话亦 403）；PTY 仍在 P5b dispatch 守卫 |
| 9 | 缓存与 Connect 双查 | 会话按 `sha256(token)` 缓存 30s（行快照），登出/改口令/停用/切换/复核失效时显式清除；Connect 拦截器的只含头请求命中同一缓存（测试 `TestConnectInterceptorHitsCache`：3 次拦截器调用 0 次额外查库） |
| 10 | 续期 | 请求 `Track` 时距 `last_seen_at` >5 分钟才写 `idle_expires_at=now+12h`；缓存快照同步更新，不额外查库。绝对期限不随续期延长 |
| 11 | 踢线 | `Track` 把请求 ctx 换成可取消 ctx 并按会话登记；登出、改口令（其它会话）、Hub 内停用（`Service.DisableUser`，P7a 接口复用）、管理员切换租户（本会话其它连接，含 WS）在提交后立即取消。**Hub 外改库（CLI `disable`/`set-password`、归档）**：认证组件每 15s 复核在线连接与缓存中的会话，失效即清缓存并断线（演示实测停用 → 已连 WS 断开约 10 秒）。§6.4 写的“缓存 30s 过期、下次请求 401”仍成立，复核使其更快且覆盖长连接 |
| 12 | 在线续期（补充） | 长连接（WS）期间没有新 HTTP 请求，复核时对仍在线的会话按同一 5 分钟节流续期空闲期限——否则打开页面挂着 WebSocket 12 小时后被判空闲过期。绝对 7 天不变 |
| 13 | 过期清理 | 认证组件 `Run`：启动一次 + 每小时 `DELETE … WHERE expires_at < now OR idle_expires_at < now`（§5 末行）；随 Hub 生命周期，在连接池关闭前停止 |
| 14 | 限速 | 进程内：同用户名连续 5 次失败锁 15 分钟（锁内正确口令也 429）、成功清零；来源（`RemoteAddr` 主机部分）15 分钟 50 次失败即拒；改口令的“当前口令错”同样计入。锁定时登记 `auth.login_locked`（未知用户名为平台级） |
| 15 | CLI | `user add --admin|--tenant T`、`user set-password`、`user disable|enable`（§6.4 只列 add/set-password；停用/启用是任务包要求）、`tenant add`。口令 `--password-stdin` 或终端两次输入。连库后：取得单实例锁（无运行中 Hub）→ 迁移；锁被占用（Hub 运行中）→ 只 `RequireCurrent`。用户名规范为小写，2–64 位 `[a-z0-9._@-]`；租户 ID 规则同 §7.3。§6.4/§15.7 的“首个管理员回填”属 P6a2/P6c，本片未做 |
| 16 | 审计 actor | webapi `insertAuditTx` 统一 `stampAuditActor`：行标 `user` 且请求是用户会话 → `actor_user_id`+“显示名（用户名）”；行标 `user` 而请求是访问密钥 → `actor` 改 `system`、`actor_name` “访问密钥”；后台 → `计划任务`/`自动验证`/`系统`。审批经 HTTP resolve 的决定把决定人随运行时带到终态审计；经 Hub 控制通道（guardrail Resolve）的决定无 HTTP 身份，`actor_name` 空。查询接口返回 `actor_user_id`、`actor_name`。`actor=user|system` 筛选不变 |
| 17 | 模型配置审计 | 三种模型配置存储（`--model-config`、正式节点、演示 `--model-endpoint`）提交成功后登记 `model_config.update`/`model_config.activate`（按 Connect 过程名区分），平台级、只记过程名 |
| 18 | 演示 | `demo-stack.py up` 用 Hub CLI 建 `admin`、`alice@default`、`bob@t-beta`（随机口令 → `var/demo/users.json` 0600，`status` 打印路径）；为让口令文件一直可用，演示库里以 system 清掉两名普通用户的“须先改口令”。剧本照旧走访问密钥 bearer。浏览器在 P6b 前登不进演示环境（RUNNING.md 已写） |
| 19 | 未做 | P7a 管理接口（`/api/webapi/admin/*` 目前不存在，路径策略已先拦）；所有者（P6a2）；`last_login_at` 已写，管理列表 P7a 读 |

### 14.4 P6a2 实现说明（11-29）

实现 §10 P6a2 行与 §15 全部（15.1–15.7）：迁移 `0012_owner.tx.up.sql`、身份 `OwnerID`、webapi 所有者落库/统计口径/后台身份/审计所有者/列表项 `owner_user_id`、首个管理员回填、演示 `carol`。下列为实现细节与偏差。

| # | 项 | 说明 |
|---|---|---|
| 1 | 表划分 | 66 张业务表 = **59 张归属用户**（有 `owner_user_id`）+ **7 张租户共享**；连同身份组的 `webapi_counters`，共享白名单 `pgschema.SharedTables` 共 8 张：`webapi_counters`、`webapi_notify_settings`、`webapi_notify_ops_settings`、`webapi_vuln_sla`、`webapi_proxies`、`webapi_egress_settings`、`webapi_approval_builtin_state`、`webapi_judge_settings`。一致性测试 `TestOwnerColumnConsistency`：每张业务表恰居其一、归属表只有 `owner_rw`（审计 `audit_rw`）、都挂 `wscyber_owner_immutable`、新行所有者有来源（根表默认值或继承/专用触发器），共享表只有 `tenant_rw` |
| 2 | 0012 写法 | 先 `ADD COLUMN owner_user_id text`（无默认，旧行 NULL），再对 5 张根表（`chat_sessions`、`aop_request_ledger`、`raw_artifacts`、`webapi_tasks`、`webapi_assets`）`SET DEFAULT wscyber_current_owner()`，避免按 STABLE 默认值改写全表。通用触发器函数靠新函数 `wscyber_has_owner(regclass)`（查 `pg_attribute`）决定是否处理所有者；PL/pgSQL 里对 `NEW/OLD.owner_user_id` 的引用都放在嵌套 IF 内（表没有该列时整条表达式不能求值） |
| 3 | 继承/不可改/引用 | `wscyber_inherit_tenant`（及 `_nullable`、`wscyber_triage_tenant`）`CREATE OR REPLACE`：外键非空复制父行所有者（父行 NULL 即 NULL），显式不同值 `WT006`；外键为空且未给值回退 `wscyber_current_owner()`，**显式值保留**（周报 `''`）。不可改：0001 的触发器是 `UPDATE OF tenant_id`，所有者另挂 `wscyber_owner_immutable BEFORE UPDATE OF owner_user_id`（同一函数）：NULL→值允许，值→他值/NULL `WT007`。引用同所有者：双方都有列时核对；**被引用行所有者为 NULL 时只核对租户**（无主旧数据/访问密钥建的对象可被管理员按记录引用）；不一致同为 `WT005`（不区分“他人的”与“不存在”） |
| 4 | 审批规则所有者 | 触发器 `wscyber_rule_owner`（函数 `wscyber_rule_scope_owner`，名字序在 `wscyber_tenant_zref_scope_id` 之前）：`global`＝`''`，`asset`/`task`＝该对象所有者；UPDATE 仅在 scope/scope_id 变化时重算（例如把自己的任务规则改成本租户范围 → `''`）。`UPDATE OF owner_user_id` 只看语句目标列，BEFORE 触发器改所有者不触发不可改检查，所以改范围可行；直接 `SET owner_user_id` 仍 `WT007` |
| 5 | 审计 | `wscyber_audit_owner`：未显式给出时任务→资产→`wscyber_current_owner()`。租户共享设置事件由应用显式写 `''`：`pgschema.IsSharedAuditEvent`（`proxy.*`、`notify.settings`、`notify.test`、`vuln.sla`、`judge.*`、`approval_rule.*`，且不带任务/资产——任务/资产范围的规则事件随对象所有者）。`audit_rw`：本人是 actor，或 owner 为本人或 `''`。无任务审批（普通对话）的启动收尾 `approval.cancel` 审计显式写会话所有者 |
| 6 | 不加 `''` 约束（偏差） | §15.2 说 `WITH CHECK` 保证普通用户只能写出自己的行或（仅限规则/通知/审计）`''`；实现只用 `wscyber_can_see_owned` 做 `WITH CHECK`，**没有**再加“其它表不得为 `''`”的约束：`''` 只会来自应用显式写入（规则触发器、周报、共享设置审计），根表默认与继承都不会产生 `''`，加约束只增加迁移面（不过度收紧） |
| 7 | 身份 | `Identity.OwnerID` 生效：每事务第 4 个 GUC `app.owner_user_id`（webapi `store_tx.go`、overlay `identityGUCQuery`、认证组件写空）；`role=user` 时 OwnerID 为空即本人、给了他人即报错（webapi `validIdentity` 与 overlay `storeIdentity` 都校验，认证组件 `identityOf` 直接填本人）；数据库层另由 `WITH CHECK` 兜底（user 把 owner GUC 设成他人 → 根表 42501） |
| 8 | overlay（偏差：多改一个文件） | §10 可写清单只列 `store_pg_identity.go`；`set_config` 与制品归档都在已替换的 `store_sqlite.go` 里，所以该文件也改了两处：事务首句改用 `identityGUCQuery`；`archiveArtifactEvents` 无租户时按事件会话的 **(租户, 所有者)** 分组写（`sessionScope`）。两者都已在清单里（上游哈希不变），不新增 overlay |
| 9 | 按记录操作 `asRecord` | `route_tenancy.go`：A 类路由对 **admin/system**（不论是否已选租户）先 `recordScopeOf` 读记录 (租户, 所有者)，未选租户时补记录租户，OwnerID 换成记录所有者（代理档无所有者列＝空）；新根表行（从资产发起的任务、验证/复测/报告会话、启动会话）落所有者名下，审计 actor 仍是本人。记录无所有者（NULL）→ OwnerID 空＝按本人。普通用户直通（只看得到自己的）。T 类与“新建”照旧：管理员在所选租户新建＝自己的 |
| 10 | 会话推断 | 缓存“会话→租户”扩为“会话→(租户, 所有者)”（`sessionScope`），节点侧工具/钩子/出口/观察者/用量的身份＝`system(t)`+会话所有者：无任务子表行（普通对话出口记录、审批、拦截记录、用量）落会话所有者名下 |
| 11 | 共享对象统计 | `tenantWideTx`：同一事务内临时把 `app.role` 换成 system（租户不变）统计后还原——代理档引用数（列表/详情/删除前检查，`proxyReferencesTx`）与审批规则命中数（`ruleHits`）算全租户，只回计数 |
| 12 | 后台所有者 | 计划调度、计划后续、计划失败待登记＝资产所有者（`assetScheduleModel`/`scheduleRunModel` scanonly 带出）；自动验证发起＝任务所有者（候选继承任务所有者）；运营通知待登记逐行带所有者；审批终态 backlog 带入队所有者。**所有者停用**（或用户行不存在）：计划本次 `failed`（“资产所有者已停用，计划未发起”）并登记 `schedule_failed`；自动验证记 `failed(owner_unavailable)`、同修订不重试。“无可用模型”留 P6c（模型按用户后才有该状态）。推送投递、周报、启动恢复、收尾仍 `system(t)`（只改已有行或写 `''`） |
| 13 | 周报 | 周报通知（`weekly_digest`、无任务）显式写 `''`（`pgschema.SharedNotificationKinds`），运营载荷随父行继承；本租户成员都可见 |
| 14 | 列表项 | `owner_user_id`：任务（`GET/PUT /tasks/{id}`、`task-list` 项）、资产（详情、列表）；无所有者为 `""`。其余列表（审批、推送记录、漏洞……）的所有者列与按用户筛选留 P7a/P7b |
| 15 | 访问密钥数据 | bearer = `system(租户头)`，`UserID` 空：建出的根行 **无所有者（NULL）**，只有管理员与访问密钥可见、普通用户看不到；访问密钥对他人对象按记录操作（A 类）时与管理员相同落记录所有者。既有剧本照旧用访问密钥，行为不变 |
| 16 | 回填 | `pgschema.BackfillOwners`（须在 `system("")` 事务内调用）：advisory lock → 已有 `owner.backfill` 审计即跳过（**只做一次**）→ 还没有管理员也跳过 → 取**最早创建的管理员** → 对每张有所有者列的表 `UPDATE … WHERE owner_user_id IS NULL`：本租户范围规则、周报及其运营载荷、共享设置审计写 `''`，其余归该管理员 → 登记平台级审计 `owner.backfill`（detail 含逐表行数）。调用点：CLI `user add --admin` 与插用户**同事务**（审计操作者“命令行”）；Hub 启动（`authService.BackfillOwners`，操作者“系统”，有回填时 notice 一行）。新库（演示/首发）建首个管理员时回填 0 行、只落标记，此后访问密钥建的无主数据保持 NULL |
| 17 | 原生会话 | 无新增 overlay：RunTurn/CancelTurn/CloseSession 等经 `GetSession(ctx)` 受 `owner_rw`，WS ListEvents/WatchEvents/命令/guardrail/JEV/Upload 经 P5b 守卫，同租户他人一律 NOT_FOUND 类；Connect `ListEvents`（无守卫）对他人会话为空列表（同 P5b #4）。**偏差**：上游 `ResetSession` 的新会话由调用者 Open，管理员重置他人会话时新会话归管理员（§13.2 要求沿用原会话所有者）——需 P6c 在 dispatch 节点归属检查一并处理；普通用户只能重置自己的会话，不受影响 |
| 18 | 请求 ID | 请求账本 `request_id` 全局唯一：他人已用的 ID 再用会得到 `save request ledger: duplicate key`（只泄露“该随机 ID 被用过”，与 §2.4 客户端 ID 撞库同类，接受）；测试里各连接的请求 ID 已错开 |
| 19 | 测试 | `pgschema`：`owner_test.go`（一致性；同租户 u1/u2 逐表互不可见/不可改删/不可越权插入、子表继承、admin/system 全见、共享表双方可改、`WT007`；默认所有者来源、NULL 仅 admin/system、user 代表他人 42501、`WT006`、引用同所有者、规则所有者与改范围、周报/审计可见性、回填）、`migrate_0012_test.go`（停在 0011 有数据升级 + 回填）；`rls_test` 普通用户口径随 0012 调整。`pgschema/storetest/owner_test.go`（overlay：会话/事件/制品/账本所有者、他人不可见、user 代表他人报错）。`webapi`：`owner_routes_test.go`（从 `Capability.Routes` 枚举，carol 以 alice 的路径 ID 访问每条路由 404/`id_taken`/列表不含，alice 与管理员同路径 200；管理员按记录操作落所有者、审计 actor；共享设置双方可改、引用数与命中数全租户；审计可见性）、`owner_background_test.go`（计划以资产所有者、自动验证以任务所有者开会话；停用所有者失败）；`tenant_routes_test` 的种子抽成 `seedAs`。`cmd/wscyber-hub`：`owner_transport_test.go`（CLI 首个管理员回填、第二个管理员不重复；口令会话下 carol 对 alice 会话的 WS/Connect 全部 NOT_FOUND 类；Hub 启动回填）；schema 版本断言 11→12 |
| 20 | 演示 | `demo-stack.py up` 增 `carol@default`（口令同写 `var/demo/users.json`，免首次改口令）；脚本支持 `with as_user(...)`（登录取 cookie，HTTP 与 AOP WebSocket 都带）；`tenant-demo` 末尾新增同租户交叉核对（见 `RUNNING.md` §4） |


### 14.5 P7a 实现说明（11-29）

实现 §16.1 后端部分与 §16.2 全部管理接口：迁移 `0013_workspace.tx.up.sql`、建用户即建工作区（管理接口与 CLI）、管理员默认进自己的工作区、会话载荷带工作区主人、`default` 回填给最早的管理员、`/api/webapi/admin/users*`。下列为实现细节与偏差。

| # | 项 | 说明 |
|---|---|---|
| 1 | 0013 改了什么 | 只改身份表、不改数据：① `tenants.workspace_user_id text REFERENCES users(id)`＋部分唯一索引 `tenants_workspace_user`（一个用户至多一个个人工作区；NULL＝不是个人工作区，即 CLI `tenant add` 建的运维/演示租户，或尚未回填的 `default`）。列名刻意不叫 `owner_user_id`：`pgschema.OwnedTables` 按该列名识别“归属用户的业务表”并参与 `owner.backfill`。② 去掉 `tenants.name` 唯一约束（`tenants_name_key`）：工作区名称＝显示名，显示名可以重复；租户 ID 仍唯一。③ `users` 的 `CHECK (role = 'admin' OR tenant_id IS NOT NULL)` **不变**：数据库层本来就允许管理员有租户；语义改为“管理员属于自己的工作区”（`users.tenant_id`＝其工作区），同时仍可经 `active_tenant_id` 切到全部用户/他人工作区。NULL 只出现在 0013 之前建的管理员身上，由 #3 回填补上，之后不再出现；没有改成 NOT NULL，因为补工作区要按用户名生成 ID 并写审计，放 Go 回填（与 `owner.backfill` 同一做法）。**编号**：§13.3 预留给 P6c 的 0013 顺延为 0014 |
| 2 | 建用户即建工作区 | `auth.Store.CreateUser`（CLI 与管理接口共用）同事务：先 `BackfillWorkspaces`（保证“最早的管理员”拿到 `default`）→ 新用户是第一个管理员且 `default` 无主 → 接手 `default`（`ClaimWorkspaceTx`：设 `workspace_user_id`、改名为显示名）；否则 `NewWorkspaceTx` 建 `ws-<用户名>`（用户名里 `. _ @` 换 `-`、合并连续 `-`、截到 32 位；ID 已占用加 `-2`…`-49`，再不行随机后缀）→ 插用户 → 认领。普通用户与管理员都建。CLI `user add` 不再要求 `--admin`/`--tenant` 二选一：默认普通用户、默认建工作区；`--tenant T` 仍可放进已有租户（运维/演示，不建工作区，管理员也可）。新库（演示/首发）第一个管理员接手 `default`，因此其工作区 ID 是 `default` 而不是 `ws-admin` |
| 3 | `default` 回填 | `pgschema.BackfillWorkspaces`（advisory lock；处理 `role='admin' AND tenant_id IS NULL`，按创建时间：最早的一个在 `default` 无主时接手 `default`，其余各建 `ws-*`）。幂等：处理完的管理员不再是 NULL，再调用什么都不做；有变动时登记一条平台级审计 `workspace.backfill`（detail `assignments`）。调用点同 `owner.backfill`：Hub 启动（`authService.BackfillWorkspaces`，有回填时 notice 一行）与 CLI/管理接口建号（同事务、先于新用户落库）。`default` 里已有的普通用户（P6a2 的 `alice@default`）不动——仍在 `default`，所有者隔离照旧，只看得到自己的 |
| 4 | 登录默认工作区 | 登录建会话时管理员 `active_tenant_id`＝其 `users.tenant_id`（§6.5 原为 NULL＝全部租户视图）；`POST /api/auth/tenant` 语义不变（`""`＝全部用户）。仅 0013 之前、尚未回填的管理员登录仍是全部用户视图。管理员的 `auth.login`/`auth.logout`/`auth.password_change` 审计随之落在其工作区（原为平台级 NULL），与普通用户一致 |
| 5 | 会话载荷（§6.6 增字段） | `user.workspace_id`（本人工作区）；`tenant` 与 `tenants[]` 每项增 `owner_user`（`{id, username, display_name, disabled}`，运维租户为 null）与 `mine`（是否本人工作区）。`tenants` 排序：`default` 在前，其余按主人显示名（无主按名称）、ID。普通用户 `tenants` 仍只有自己的一个。访问密钥 `GET /session` 的 `tenants` 同样带 `owner_user`，`mine` 恒 false。错误文案“租户”改“工作区”（错误码不变） |
| 6 | 管理接口 | `GET /api/webapi/admin/users`（`items[]`：`id, username, display_name, role, workspace_id, workspace_name, own_workspace, disabled, must_change_password, last_login_at|null, created_at, is_self, task_count, month_tokens`；另 `month`〔`YYYY-MM`〕、`timezone`）；`GET /admin/users/{id}`（同项）；`POST /admin/users` `{username, display_name?, role?=user, password?}` → 201 `{user, temporary_password?}`（未给口令生成 16 位临时口令，只在本响应出现，`Cache-Control: no-store`；新用户一律 `must_change_password=true`）；`PUT /admin/users/{id}` `{display_name?, role?, disabled?}` → 200 同项；`POST /admin/users/{id}/password` → 200 `{user, temporary_password}`。请求体严格解析（未知字段如 `tenant_id`/`username` → 400 `invalid_request`，即“不提供改用户名、把用户放进别人的工作区”）。错误：400 `invalid_request`/`password_rule`、404 `user_not_found`、409 `username_taken`/`last_admin`/`cannot_disable_self`/`cannot_demote_self`，体 `{error, message}`。权限：中间件路径策略（P6a 已有）＋处理器内再核 `admin|system`；普通用户 403 `forbidden`。访问密钥 bearer 可用（操作者“访问密钥”，无“自己”）。路由分类新增 `routePlatform`（直通、与所选工作区无关；租户/所有者隔离的路由表驱动测试跳过这一类，另有 `admin_users_test.go`） |
| 7 | 统计列 | 任务数＝该工作区 `webapi_tasks` 行数（按工作区，不按所有者）；本月 token＝`Usage(system(工作区), from=本地时区本月 1 日)` 的 `totals.total_tokens`（与 `GET /usage?from=…` 同口径），逐工作区一次扫描——用户多时列表变慢，届时再加汇总表 |
| 8 | 修改规则 | `auth.Store.updateUser`：同一事务、咨询锁 `wscyber:user-admin`＋`FOR UPDATE` 下判断（两个管理员同时互相降级不会都成功）。不能停用自己/降级自己（自己优先报）；目标是启用的管理员且改后不再是启用的管理员、而其他启用的管理员为 0 → `last_admin`。改显示名同步其个人工作区名称；**改角色也删除其全部会话并断线**（WebSocket 身份在升级时绑定，不踢就带着旧角色继续用；§16.2 只写了停用即踢线，这里补上）；停用同事务删会话、提交后清缓存并断线（`Service.DisableUser` 改为走同一规则）。审计 `user.update`（每改一项一条，`field/from/to`）、`user.disable`/`user.enable`，平台级（P6a CLI 写的停用/重置审计仍随用户租户，未改）。CLI `user disable` 不做最后管理员保护（应急工具） |
| 9 | 重置口令 | `Service.AdminResetPassword`：新临时口令、`must_change_password=true`、删其全部会话并断线、`user.reset_password`（不含口令）。允许管理员重置自己（会被登出、用临时口令重登） |
| 10 | 停用用户的计划 | 不另做：沿用 P6a2（§14.4 #12）——资产所有者停用 → 计划本次 `failed` + `schedule_failed` 运营通知；自动验证 `failed(owner_unavailable)`。归档租户接口不对外，P5c“归档工作区后台跳过”保留 |
| 11 | 认证组件共用 | `Capability.AuthService` 改为记住同一个组件（Hub 装入的那个），管理接口改用户后清的是中间件实际用的缓存与在线登记；webapi 单测未装入时 `authAdmin()` 临时建一个 |
| 12 | 测试 | `auth/admin_test.go`（工作区一一对应、ID 规范化与撞名、临时口令登录须改口令、管理员默认工作区与 `owner_user/mine`、切换、修改规则全组合、改角色/停用/重置踢长连接、回填最早管理员与幂等、CLI 建号先回填）；`pgschema/migrate_0013_test.go`（停在 0012 有数据升级、名称不唯一、主人唯一、回填与审计、幂等）；`webapi/admin_users_test.go`（五个接口的契约与错误、统计列与本月口径、普通用户 403、审计；两个新用户各在自己的工作区建任务并改 SLA/企业微信/判断模型/代理/审批规则/内置开关只影响自己，管理员自己的工作区不含、全部用户视图含、进入他人工作区读到其设置）；`cmd/wscyber-hub`：CLI 无 `--tenant` 建工作区、首个管理员接手 `default`、登录默认工作区；既有测试机械跟随（schema 12→13、管理员登录后先切 `""` 再测全部用户视图） |
| 13 | 演示 | `demo-stack.py up`：CLI 建 `admin`（接手 `default`），再以 admin 口令会话调管理接口建 `alice`/`bob`/`carol`（`ws-*`），`users.json` 记 `workspace_id`；不再建 `t-beta`。`tenant-idem`/`tenant-demo` 按个人工作区改写（见 `RUNNING.md` §4）：用户间互不可见、设置全部个人、管理员自己的工作区不含他人数据、全部用户视图全见 |

### 14.6 P6c 实现说明（11-30）

实现 §10 P6c 行与 §13 全部后端（13.1–13.8），按 §16 理解（一个工作区一个人）：迁移 `0014_user_models.tx.up.sql`、个人模型档与当前档、平台默认档（数据库版 ConfigStore，开关默认关闭）、每所有者一个进程内模型节点、OpenSession 节点归属、无可用模型、判断模型沿用所有者模型、用量按用户、`cyber.yaml` 导入。下列为实现细节与偏差。

| # | 项 | 说明 |
|---|---|---|
| 1 | 0014 | 三张表 `webapi_model_profiles`（`owner_user_id NOT NULL`，唯一 `(owner_user_id, name)`，密钥列 `api_key_cipher`）、`webapi_user_models`（`active_profile_id` ''＝未选，`node_id` 唯一）、`webapi_platform_model`（单行 `default`：`llm_json`＝上游 `LLMConfig` 的 protojson 且不含密钥，`keys_cipher`＝{档 id: 密文}，`allow_users DEFAULT false`〔§16.1，§13.3 原写 true〕，`import_admin_pending`）。三表 ENABLE+FORCE RLS：前两张 `owner_rw`（本人或 admin/system），平台默认档任何身份可读、admin/system 可写。不带 `tenant_id`：`pgschema.UserTables` 列出，一致性测试（租户列、所有者白名单、`OwnedTables`/所有者回填）排除；强制 RLS 表数 70→73。另加触发器 `wscyber_session_node_owner`（见 #6） |
| 2 | 密文 | 个人档 AAD `model:<档 id>`、平台默认档 `model:platform:<档 id>`（§13.1 只写了个人档）；同 `secretBox`（state-dir `webapi-secrets.key`） |
| 3 | 生效档 | 个人当前档（模型与密钥都在）→ `allow_users` 时平台默认当前档 → 无。**开关对所有用户一致**（管理员也受限；§16.1 的“给还没配 key 的人临时用”不区分角色）。第一档自动成为当前档（还没有当前档时），免得“建了档仍无模型” |
| 4 | 节点管理器（`cmd/wscyber-hub/model_nodes.go`） | 每所有者一次 `node.RunWebSocketWithCapabilities`（正式＝`productModelProfile`，`--model-endpoint` 验收＝`modelNodeProfile`，两者都只加了 `desired/owner/admit` 三个字段）。`desired`＝`Capability.ResolveModel(owner)`（10 s 内存缓存，Reload 立即失效；节点每秒的 AgentStatus 核对用它）；`ReloadProvider` 有 `desired` 时**忽略广播内容**一律按所有者生效档解析；Profile `Load` 后主动应用一次（平台默认为空时上游首个广播走“重建”而不调 `ReloadProvider`，不能只靠广播）。节点名册里“节点 ID→所有者”由管理器维护（`Owner`），不另存表。按需启动＝`Ensure`（≤10 s 等出现在名册）；Hub 启动预启动近 7 天有会话的用户；30 s 巡检关闭“所有者已停用且不忙”的节点（Q14）。**还没有任何管理员**（新装、只用访问密钥的验收/单测）：起一个无主节点（旧 ID `wscyber-model-node`）用平台默认档；首个管理员出现后其节点接管该 ID（管理器先停无主节点） |
| 5 | 新轮次准入 | 正式节点的核心命名空间包一层 `handleCore`（RunTurn 前：所有者已停用 → 拒；当前无 Provider → 拒“请先在「我的模型」里配置模型（…未发送模型请求）”），其余原样交原生 Runtime；验收节点原有准入加同两条。这样“无可用模型”在节点上也是明确拒绝，而不是上游的“provider is not configured”运行期错误 |
| 6 | 会话所有者＝节点所有者 | §14.4 #17 留下的 ResetSession 偏差：上游 `ResetSession` 由调用者 Open 新会话、开在原会话节点上，管理员重置他人会话时新会话会落在管理员名下。实现为 0014 触发器 `wscyber_session_node_owner`：`chat_sessions` 新行开在某用户模型节点上而身份所有者是另一人时，admin/system 改记为节点所有者，普通用户 42501（应用层 OpenSession 已先拒，触发器兜底）；无所有者（访问密钥）与外部节点不处理。同一规则也覆盖“管理员代他人按记录发起”的全部路径，**没有改 overlay 里 ResetSession 的逻辑**（§13.4 写的“ResetSession 新会话必须与原会话同节点”上游本来就是） |
| 7 | OpenSession 节点归属（overlay） | `auth_hook.go` 新增可选接口 `NodeAuthorizer{AllowNode(identity, nodeID)}`；`application_dispatch.go` OpenSession 前调用，不允许 → `OpenSessionResponse.Rejected{PERMISSION_DENIED}`。`auth.Service` 实现它并委托 webapi（`SetModelNodes` 时装入）：admin/system 不限；普通用户只能用 `Owner(node)==本人` 的节点（外部节点、他人节点拒绝）；未装入节点管理器（fixture/单测）不限。清单上游哈希不变（两个文件本来就在清单里），**无新增 overlay 文件**。Connect `SessionService/ResetSession` 不经此检查（同节点，见 #6） |
| 8 | 服务端发起会话 | `startSession` 统一：所有者＝已有会话的所有者，否则身份 `OwnerID`→`UserID`（本人/记录所有者/后台对象所有者）；**无所有者（访问密钥建的、未回填旧数据）＝最早的启用管理员**（其节点即 P6c 前唯一正式节点，既有剧本与升级前任务行为不变；§13 没写这种情况）。先判所有者可运行（停用→409 `no_model`“所有者已停用…”，无模型→409 `no_model`），再 `Ensure` 所有者节点并开会话；已有会话节点不在线时先 `Ensure`（Hub 重启后旧会话按需恢复）。只在装了节点管理器时检查（fixture 模式沿用按名册挑节点） |
| 9 | 计划/自动验证 | 计划：所有者停用（P6a2 已有）之后再判无可用模型 → 本次 `failed`、`error` 以 `no_model：` 开头（运营通知“失败阶段”显示 `no_model`），经既有 `recordRun` 登记 `schedule_failed`。自动验证：判定在建验证之前 → `failed(no_model)` 或 `failed(owner_unavailable)`、同修订不重试，并登记新运营通知类型 `auto_verify_no_model`（**新增**，§15.6 只写了计划；复用 `notify_schedule_failed` 开关；去重键按所有者+本地日期，每人每天至多一条） |
| 10 | 普通对话与人工验证/报告 | 由前端开会话：前端 P6d 改用 `GET /me/model` 返回的本人节点（§13.4）；后端在 OpenSession 处保证只能用本人节点。演示剧本已按此做 |
| 11 | 判断模型 | `ResearchModelReader` 签名改 `(ctx, ownerUserID)`；`judgeConnection` 的所有者＝身份 `OwnerID`（节点侧＝会话所有者，P6a2 会话推断已填）→ `UserID`（试一试/测试连接）→ 最早管理员（访问密钥/无主）。Hub 注入 `researchModelReaderFor`＝`ResolveModel`（所有者空＝平台默认档）。`--model-config` 仅配置管理模式仍读文件、忽略所有者 |
| 12 | 用量 | 评估/压缩：Provider 包装 `OwnedUsageProvider(inner, owner)` 在 ctx 标明节点所有者；认领（评估原文、唯一压缩会话）只在该所有者的会话里找；找不到 → 记所有者工作区（`users.tenant_id`）+ 所有者（§13.6“匹配不到→普通用户取其所属租户”；工作区制下管理员也有工作区，只有 0013 前未回填的管理员才落平台级带所有者）。`/usage` 增 `by_user`（扫描时带出各行 `owner_user_id`，用户名/显示名 system 下补）。“测试连接”用量记 `webapi_judge_usage`、`session_id="model-probe"`（§13.5 写“角色 probe”，未新增角色列，按会话 ID 区分；不属任务） |
| 13 | 平台默认 ConfigStore | `webapi.PlatformConfigStore`（`webservice.ConfigStore` 四方法，无 overlay）：只接受 LLM 章节；`Prepare` 沿用上游 `host.PreserveLLMProfileSecrets`（未给密钥保留原密钥）；`Commit` 写库后审计 `model_config.*` 并通知全部运行中节点 Reload；`Get` 返回含密钥的配置（上游 View 只回 `api_key_configured`；外部节点广播要密钥）。验收模式的 `Validate` 限本机模拟端点；个人档在该模式下也按同一规则保存即校验（`SetModelEndpointRule`） |
| 14 | `cyber.yaml` 导入（§13.7） | 正式模式启动时：state-dir `model-config/cyber.yaml` 存在 → 用原生文件存储解析（含密钥）→ 平台默认档为空才导入（`allow_users=false`；§13.7 原写 true，按 §16.1 默认关闭——首个管理员另有个人档，升级前的行为不变）→ 已有管理员则在同一事务把全部档复制为最早管理员的个人档（当前档同 yaml、节点 ID `wscyber-model-node`）→ 文件改名 `.imported`。没有管理员时标 `import_admin_pending`，首个管理员出现后（Hub 启动、或其节点首次启动前）补复制；**CLI `user add --admin` 不在同事务补**（§13.7 步骤 2 原写同事务，CLI 不读 state-dir，交给 Hub）。幂等：已有平台默认档只改名；管理员已有个人档不重复复制 |
| 15 | 接口 | §13.5 全部：`GET/POST /me/models`、`PUT/DELETE /me/models/{id}`、`POST /me/models/{id}/test`、`GET/PUT /me/model`、`GET /admin/model-users`、`PUT /admin/platform-model/policy`；路由分类 `routePlatform`（与所选工作区无关）。错误 400 `user_required`（访问密钥）/校验文案、404 `not_found`、409 `name_taken`；`/admin/*` 普通用户 403（中间件路径策略 + 处理器）。审计 `model.profile_create/update/delete`、`model.select`、`model.policy`（只记名称/供应商/模型，不含密钥）；平台默认档沿用 `model_config.update/activate` |
| 16 | 测试 | `pgschema/migrate_0014_test.go`（RLS 本人/他人/管理员、档名唯一、平台默认档读写、开关默认关、会话节点所有者触发器）；`webapi/model_p6c_test.go`（假节点管理器：任务会话开在所有者节点、无模型 409 与管理员代发提示、平台默认开关、Reload 通知、`AllowNode` 矩阵、计划 `no_model` 失败与 `schedule_failed` 通知载荷、自动验证 `failed:no_model` 与运营通知、判断模型所有者四种身份、评估用量按节点所有者与 `by_user` 可见性）；`cmd/wscyber-hub/p6c_models_test.go`（真实 Hub + 本机模拟模型：两用户建档/密钥不回显/改字段不需重填/同名 409/非本机端点 400，各自节点、普通对话各走各的模型、他人节点 `PERMISSION_DENIED`、切档下一轮生效、用量按用户、无模型 409 与节点拒轮、平台默认 403/开关/走平台默认、`model-users`、审计与库内无明文、Hub 重启后旧会话按需恢复；`cyber.yaml` 导入有/无管理员两种与幂等）。既有测试机械跟随：schema 版本 13→14、`ResearchModelReader` 新签名、评估认领 `match` 多一个参数 |
| 17 | 演示 | `demo-stack.py up` 给 admin/alice/bob 各配个人档（不同 model 名）、平台默认档开关关闭、carol 不配；模拟模型按 model 名加回复前缀、日志记 `model=`；新剧本 `model-demo`（25 项核对）；既有剧本 bearer 无主数据开在 admin 节点，`tenant-idem`/`tenant-demo` 的研究开在本人节点（`RUNNING.md` §4） |
| 18 | 未做 | 额度上限（§13.6 只统计）；前端“我的模型”与节点名册对普通用户隐藏（P6d）；节点空闲回收（Q12：用户多时再做）；节点隔离（P8） |

---

## 15. 用户内隔离（11-28 补充 2）

用户原话：“应该是每个人只能看到自己的任务呀，不要搞混了，每个人都是只能看到自己的，怎么会能操作别人的会话发消息呢，除了管理员之外。”本节覆盖前文“普通用户可见/可改本租户全部数据”的假设：**租户内只共享设置，业务数据按用户隔离**。（§14 由 P5a 执行会话编写，本节不涉及。）

### 15.1 归属划分

| 类别 | 范围 | 谁能看/改 |
|---|---|---|
| **归属用户** | 任务及其下全部（会话、证据、出口记录、候选与修订、验证、复测、报告、黑板、子 Agent、用量、审批记录与拦截记录、Repeater/一键重放、身份对比、自动验证记录）；**资产**及其下全部（凭据、场景、探索轮数、出口设置、计划、计划运行与后续、资产漏洞库、成员、定级处置）；全局漏洞列表（来自自己任务/资产的条目）；普通对话会话；运营/漏洞通知记录（属于自己任务/资产的）；资产/任务范围的审批规则 | 普通用户：仅自己的；管理员：全部（在所选租户或全部租户视图下） |
| **租户共享** | 企业微信 Webhook 与运营通知开关、SLA、网络代理档与默认出口、审批自定义规则的“本租户”范围（原“全局”）、内置规则开关、审批判断模型连接与策略、漏洞编号计数器；周报等不属于任何对象的通知记录 | 本租户全部成员都能看、都能改（两级角色不变）；管理员亦可 |
| **按用户（不属租户）** | 研究模型档（§13） | 本人；管理员看配置状态 |
| **平台** | 租户、用户、平台默认模型档、平台级审计 | 管理员 |

会话所有者＝任务所有者＝唯一能操作它的普通用户；他人会话对普通用户根本不可见（原 Q11 取消）。

### 15.2 数据库层强制

| 对象 | 设计 |
|---|---|
| 身份 | `Identity` 增 `OwnerID`（“代表谁落库”）；事务首句多设 `set_config('app.owner_user_id', …, true)`。`role=user` 时 `OwnerID` 强制等于 `UserID`（不接受他值）；admin 按记录操作时＝记录所有者（§15.5）；后台＝对象所有者（§15.6） |
| 函数 | `wscyber_current_owner()` ＝ `COALESCE(NULLIF(app.owner_user_id,''), NULLIF(app.user_id,''))` |
| 可见性函数 | `wscyber_can_see_owned(row_tenant, row_owner)` ＝ `wscyber_can_see(row_tenant) AND (role <> 'user' OR row_owner = '' OR row_owner = app.user_id)`，结果 NULL 视为 false。约定：`owner_user_id` **NULL＝无所有者（只有 admin/system 可见）**，**`''`＝租户共享（本租户成员可见）**，其它＝该用户 |
| 策略 | 归属用户的表：`tenant_rw` 换成 `owner_rw`（`USING`/`WITH CHECK` 都用 `wscyber_can_see_owned`）；租户共享表（无 owner 列）保持 `tenant_rw`；`WITH CHECK` 保证普通用户只能写出自己所有（或 `''` 共享，仅限审批规则/通知/审计这几张允许 `''` 的表）的行 |
| 根表默认 | `owner_user_id text DEFAULT wscyber_current_owner()`（可空：升级前数据为 NULL，回填前只有管理员可见） |
| 子表继承 | `wscyber_inherit_tenant` 扩展为同时从父行复制 `owner_user_id`（父表有该列时）；外键列为空时回退 `wscyber_current_owner()`；子表只取父行所有者，不接受显式不同值（不同 → `WT006`） |
| 不可改 | `wscyber_tenant_immutable` 扩展：`owner_user_id` 只允许 NULL → 值（回填），值 → 他值拒绝（`WT007`；以后做“转交”时再开口子） |
| 引用同所有者 | §2.3 的 `wscyber_ref_same_tenant` 对“双方都有 owner 列”的引用同时核对所有者：`asset_tasks.asset_id`、`asset_vuln_members.finding_id/task_id`、审批规则 scope=asset/task 的 `scope_id`；引用租户共享对象（`proxy_id`、`default_proxy_id`）只核对租户 |
| 审计 | 专用触发器 `wscyber_audit_owner`：`owner_user_id` 为空时按 `task_id`→任务所有者、`asset_id`→资产所有者；租户共享设置的事件（`proxy.*`、`notify.*`、`vuln.sla`、`judge.update`、`approval_rule.builtin`、本租户范围规则）写 `''`；平台事件 `tenant_id` NULL。普通用户可见＝`actor_user_id = 本人` OR `owner_user_id IN (本人, '')`（单独策略 `audit_rw`） |
| 每张表的所有者来源 | 见 §2.2 新列“所有者归属” |
| 一致性测试 | 每张业务表要么有 `owner_user_id`、要么在“租户共享白名单”里；新表漏列即测试失败 |

### 15.3 迁移 `0012_owner.tx.up.sql`（P6a2，只增）

| 顺序 | 内容 |
|---|---|
| 1 | 函数 `wscyber_current_owner`、`wscyber_can_see_owned`；扩展 `wscyber_inherit_tenant`、`wscyber_tenant_immutable`、`wscyber_ref_same_tenant`；新增 `wscyber_audit_owner`、`wscyber_rule_scope_owner` |
| 2 | 归属用户的表全部 `ADD COLUMN owner_user_id text`（根表带默认 `wscyber_current_owner()`，子表由继承触发器填；`webapi_audit_events` 的值由 `wscyber_audit_owner` 填，NULL/`''` 语义见 §15.2）；`chat_sessions` 也加（上游模型不知道该列，插入时由 GUC 默认填） |
| 3 | 策略：归属用户的表 `DROP POLICY tenant_rw` → `CREATE POLICY owner_rw`；审计 `audit_rw` |
| 4 | 索引：`webapi_tasks (tenant_id, owner_user_id, created_at DESC)`、`webapi_assets (tenant_id, owner_user_id, updated_at DESC)`、`chat_sessions (tenant_id, owner_user_id, updated_at DESC)`、`webapi_notifications (tenant_id, owner_user_id, created_at DESC, id DESC)`、`webapi_approvals (tenant_id, owner_user_id, status, created_at DESC)`、`webapi_audit_events (tenant_id, owner_user_id, at)` |
| 5 | 不改数据（回填见 §15.7） |

放在**独立的 0012 / 独立片 P6a2**，不并进 0011 登录迁移：0011 只是身份表的小改动，所有者维度要改约 60 张表的列、触发器、策略，加上 webapi 每个创建入口与后台任务，测试矩阵大，与登录混在一片难以验收。模型按用户顺延为 0013（§13.3）。

### 15.4 入口与进程内状态的“所有者”维度

| 入口 / 状态 | 做法 |
|---|---|
| webapi 108 条路由 | 业务数据路由：RLS 自动按所有者过滤，他人对象 404、列表不含；“T”类租户共享设置路由不变。创建资产/任务：所有者＝当前用户（admin 在所选租户下新建＝admin 自己；管理员替别人建不在本期） |
| 共享对象的引用 | 代理档“引用数”与删除前引用检查、本租户范围审批规则命中统计：以 `system(t)` 统计全租户，只回计数不回明细（否则普通用户删得掉被同事任务引用的代理档） |
| 上游会话类操作（RunTurn/CancelTurn/CloseSession/ListEvents/WatchEvents/命令/Upload/guardrail/JEV、SessionService 各方法） | 全部经 `GetSession(ctx)`（或 P5b 加的守卫），受 `owner_rw` → 他人会话 NOT_FOUND；无需再改上游 |
| OpenSession 节点归属（§13.4） | 不变：普通用户只能用自己的节点 |
| 待审批列表、侧栏“待审批 N” | 来自 `webapi_approvals`（RLS 按所有者）；节点侧 `approvalRuntime.Pending(session)` 只经会话入口到达 |
| guardrail Pending/Resolve | Hub `forwardGuardrail` 先 `GetSession(ctx)`（所有者 RLS）；HTTP resolve 先读审批行（所有者 RLS） |
| 节点侧会话推断（§3.6） | 缓存从“会话→租户”扩为“会话→(租户, 所有者)”，结果作 `system(t)` + `OwnerID`；所有者不可改，缓存不过期 |
| 自动验证队列 | 扫描 `system("")`，逐任务以 `system(t)` + `OwnerID=任务所有者` 处理 |
| 判断模型缓存 | 键再加所有者（“沿用研究模型”本就按所有者连接，试一试/测试按调用者） |
| 推送投递 / 运营通知 | 通知行所有者＝对象所有者（周报＝`''` 共享）；投递发往**租户共享 Webhook**，内容不变；推送记录页普通用户只见自己的（及共享的周报） |
| 出口路由令牌、浏览器、重放限频 | 按会话/漏洞键，已隐含所有者；不改 |
| 节点名册 | 普通用户隐藏（已定，P6d） |
| 会话种类 `POST /session-kinds` | 他人会话按“普通”返回（与他租户相同） |

### 15.5 管理员操作他人数据时用谁的模型

**推荐：用记录所有者的模型**（`asRecord(ctx, rec)`：身份仍是 admin、审计 actor＝管理员，`OwnerID`＝记录所有者，会话开在所有者节点上）。理由：
1. 会话在所有者的节点上运行，内存中的对话历史在该节点；改用管理员模型就要把会话挪到管理员节点，已有会话做不到（只能新开，上下文丢失）。
2. 同一任务的全部用量都记在所有者名下，与“额度按人”一致；管理员介入（审批、补一次验证）是少数情况，审计里能看到是谁触发的。
3. 规则只有一条（“会话/任务用所有者的模型”），后台任务、管理员、所有者本人行为一致。

另一种做法（用管理员自己的模型）需要“会话所有者”和“模型来源”拆成两个字段、按轮次切节点，复杂且历史不连续，不推荐。所有者已停用或无可用模型时，管理员的操作得到 409 `no_model`（提示“所有者没有可用模型”）。

### 15.6 后台任务的所有者身份

| 任务 | 身份 |
|---|---|
| 周期计划（研究会话、计划后续） | `system(asset.tenant)` + `OwnerID=资产所有者`（只有所有者或管理员能启用计划，不另记启用人）；所有者停用或无可用模型 → 本次运行 failed + `schedule_failed` 运营通知 |
| 自动验证 / 自动复测 | `system(task.tenant)` + `OwnerID=任务所有者` |
| 推送、运营登记、周报 | `system(n.tenant)`；行所有者见 §15.4；按租户 Webhook 发 |
| 启动恢复（遗留子会话、遗留待审批）、backlog | 按记录；`OwnerID` 取记录所有者（子行 UPDATE 不改所有者） |
| 用量登记 | 继承任务所有者；无任务时回退节点所有者（评估/压缩）或调用者（判断模型测试） |

### 15.7 现有数据回填

| 步骤 | 内容 |
|---|---|
| 1 | 0012 应用后，全部旧行 `owner_user_id` 为 NULL（只有管理员可见） |
| 2 | 建**第一个管理员**时（`wscyber-hub user add --admin`，或 0012 应用时已有管理员则 Hub 启动时）在一个事务里：以 `system("")` 对每张归属用户的表 `UPDATE … SET owner_user_id = <首个管理员> WHERE owner_user_id IS NULL`（升级前只有一个使用者，全量归给他无歧义；共享语义的行——本租户范围规则、周报通知、共享设置审计——写 `''`）；审计 `owner.backfill` |
| 3 | 之后普通用户从零开始；管理员看得到并能按记录操作这些旧数据，模型用管理员（所有者）自己的 |
| 4 | 与 §13.7 合并：P6c 导入 `cyber.yaml` 时不再回填所有者，只核对 |
| 5 | **现有预览库升级（P6a2 实现，11-29）**：预览库在 0012 之前已由 CLI 建好管理员 `admin`。升级＝停 Hub → 换二进制 → 启动：迁移到 12 后旧行全部 NULL；Hub 启动时发现“已有管理员、尚未回填”（无 `owner.backfill` 审计）→ 同一事务把全部无主数据归**最早创建的管理员**（即 `admin`），共享语义行写 `''`，登记 `owner.backfill`（操作者“系统”）。结果：`admin` 看得到并能按记录操作全部旧任务/资产/计划（计划与自动验证以 `admin` 为所有者继续运行，P6c 起用 `admin` 的模型）；普通用户从零开始，看不到旧数据。若之后要把旧数据交给某个普通用户，属“转交”（Q16，本期不做）。CLI 在 Hub 停止时先建管理员也一样（CLI 同事务回填，Hub 启动时见标记跳过）。回填只做一次：之后访问密钥建的无主数据保持 NULL（仅管理员可见） |

### 15.8 拆片影响

| 片 | 影响 |
|---|---|
| P5a–P5c | 不变：只按租户。P5b 的身份结构先带 `UserID`/`OwnerID` 字段（占位为空），后续片不再改身份链路 |
| P6a 登录 | 不变；身份里 `UserID` 开始有值 |
| **P6a2 用户内隔离（新，推荐独立成片）** | 0012 + webapi 所有者落库/统计口径/后台身份 + 回填；验收链“同租户两用户互不可见、共享设置共用、管理员全见”（§10） |
| P6b 登录前端 | 无额外改动（列表自然只含自己的） |
| P6c 按用户模型 | 会话所有者统一用 0012 的 `owner_user_id`；依赖 P6a2 |
| P7a/P7b | 列表项带 `owner_user_id`/所有者显示名、管理员按用户筛选 |

### 15.9 补充 2 新增待决（附推荐）

| # | 问题 | 推荐 |
|---|---|---|
| Q15 | 管理员操作他人任务/会话时用谁的模型 | **已定**：用记录所有者的模型（§15.5） |
| Q16 | 是否提供“管理员把某用户的资产/任务转给另一用户” | **已定**：本期不做；用户停用后其数据只有管理员可见、可按记录操作；以后做转交时放开 `WT007` 并整棵对象树一起改所有者 |
| Q17 | 漏洞编号仍租户内递增，普通用户看到的编号会有空洞 | **已定**：保留租户内编号（已定），不改按用户编号；界面不承诺连续 |
| Q18 | 租户共享设置的审计事件是否对本租户全部成员可见 | **已定**：可见（设置是共用的，谁都能改，应看到谁改过）；其它审计只看自己的操作与自己对象上的事件 |

---

## 16. 个人工作区（11-29 用户定调，覆盖界面上的“多租户”概念）

用户 11-29：“不叫多租户其实，就是一个管理员然后新增用户（系统管理员、普通用户）”；“每个普通用户都可以使用全部功能，包括自己配置东西，只是不能看别人的，额度都是用自己的，管理员可以看全部”；场景是“部署在一台机器上多人使用，公司给每人分配了各自的模型 key，每个人的渗透任务也不一样”；问“是不是应该每个人独立的一套”。

**结论：一套部署、每人一个个人工作区。** 数据库层已有的“租户”就是个人工作区：每个用户自己的一个租户，界面上不出现“租户”二字。

| 方案 | 结论 |
|---|---|
| 每人单独部署一套 | 不推荐：每人一套 Hub/库/端口/升级，管理员看不到全局，资源翻倍；隔离强度唯一更好的一点（终端读不到他人密钥）由 P8 节点隔离补上 |
| **一套部署 + 个人工作区（采用）** | 现有租户机制正好覆盖：数据、设置（网络代理、审批规则与内置开关、判断模型、企业微信与运营通知、SLA）、模型、用量全部按人独立；管理员可查看全部 |

### 16.1 规则
- **建用户即建工作区**：`POST /admin/users` 建普通用户或系统管理员时，同事务建一个租户（`id = ws-<username>`，`name = 显示名`），用户属于它。用户与工作区一一对应，不提供“把用户放进别人的工作区”。
- **角色两种**：系统管理员 / 普通用户。普通用户：在自己工作区用全部业务功能与全部设置（自己的代理、审批规则、判断模型、企业微信、SLA、我的模型）；看不到任何他人数据与他人设置。系统管理员：也有自己的工作区，日常在自己工作区工作；另可“查看全部用户”或“进入某用户的工作区”（只读浏览与按记录操作，审计记操作者为管理员本人）；管理用户。
- **原“全部租户视图”改名“全部用户”**；原租户切换器只对管理员显示，选项为“我的工作区 / 全部用户 / 各用户（显示名）”。普通用户侧栏不显示任何工作区信息。
- **设置全部个人**：§2.2 中“租户共享”的表在个人工作区下就是个人设置，无需改表；界面上去掉“本租户共用”提示。
- **模型**：每人自己的模型档（§13 不变），用量按人。“平台默认模型”保留为管理员可选项（给还没配 key 的人临时用），默认关闭。
- **现有数据**：`default` 租户改名为首个管理员的工作区（显示名＝该管理员显示名），数据不动。演示 `t-beta` 等保留给演示用户。
- **用户内隔离（§15）保留**：个人工作区内只有一个普通用户，所有者列冗余但无害；将来若要“团队共享工作区”可直接复用。

### 16.2 管理接口（替代 §7.3）
| 接口 | 说明 |
|---|---|
| `GET /api/webapi/admin/users` | 用户名、显示名、角色、工作区 id、停用、最近登录、创建时间、任务数、本月 token |
| `POST /api/webapi/admin/users` | `{username, display_name, role: admin|user, password?}`：同事务建工作区；未给口令生成临时口令只返回一次；`must_change_password=true`；审计 `user.create` |
| `PUT /api/webapi/admin/users/{id}` | `{display_name?, role?, disabled?}`：可改角色（不能把最后一个启用的管理员降级/停用、不能停用自己）；停用即踢线；审计 |
| `POST /api/webapi/admin/users/{id}/password` | 生成临时口令只返回一次、须首次改口令、删其会话；审计 |
| 不提供 | 删除用户、改用户名、改工作区归属；租户 CRUD 接口不对外（CLI `tenant add` 保留给运维） |

### 16.3 拆片调整
P7a/P7b 改为“用户管理 + 个人工作区”（下一片），P6c/P6d（我的模型）随后，P8 节点隔离最后。
