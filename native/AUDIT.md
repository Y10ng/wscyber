# 审计记录（B3 后端）

谁在何时启动/批准/推送/改配置，可筛可查。本片只做后端：一张只追加的审计表、平台自有写操作生效后登记、只读查询接口；前端下一片做。仅临时库合成数据 Go 测试通过（`audit_test.go`），真实 Hub 数据未验。

代码：`native/webapi/audit.go`（表、登记 helper、查询）；各 handler/runtime 在业务操作成功后各调一行 helper。

## 表 `webapi_audit_events`

| 列 | 说明 |
|---|---|
| `id` TEXT PK | `au_<UTC 纳秒>_<随机>`；`schedule.run` 为确定性 `au_run_<UUIDv5(asset_id, scheduled_for)>` |
| `at` TEXT | 定宽 UTC 毫秒 `2006-01-02T15:04:05.000Z`（同 D2 `notifyTime`，字符串序即时间序） |
| `actor` | `user`（登录用户的操作）/ `system`（调度器、计划后续、推送 goroutine、审批超时、访问密钥 bearer、命令行） |
| `actor_user_id`（0011） | 操作者用户 ID；系统写入与访问密钥为空串 |
| `owner_user_id`（0012，P6a2） | 事件所属对象的所有者（TENANCY §15.2）：未显式给出时触发器按任务→资产→当前所有者填；租户共享设置事件（`proxy.*`、`notify.settings`、`notify.test`、`vuln.sla`、`judge.*`、不带任务/资产的 `approval_rule.*`）写 `''`；平台事件多为 NULL。普通用户可见＝自己是操作者、或事件属自己的对象、或共享设置事件 |
| `actor_name`（0011） | 写入时快照的展示名：用户为“显示名（用户名）”（显示名与用户名相同时只写用户名），用户改名不改历史；系统写入为固定文案：`计划任务`（计划发起/计划后续/`schedule.run`）、`自动验证`、`访问密钥`（bearer 脚本的人用操作，`actor` 记 `system`）、`命令行`（`wscyber-hub user/tenant`）、`登录限速`（`auth.login_locked`）、其它后台为 `系统`。0011 之前的旧行为空串 |
| `action`、`target_kind`、`target_id` | 见下表 |
| `task_id`、`asset_id` | 关联任务/资产；无则空串（登记时按 `webapi_asset_tasks` 补资产） |
| `summary` | 一行中文，前端直接显示（≤300 字） |
| `detail_json` | JSON 对象，不含任何密文/口令/webhook/测试账号 secret |

索引：`(at, id)`、`(action)`、`(task_id)`、`(asset_id)`。

**只追加**：仅有 `INSERT ... ON CONFLICT (id) DO NOTHING`；没有删除接口或代码路径。唯一的更新是任务删除（`native/TASK_DELETE.md`）：同一写事务内把该任务旧审计行的 `task_id` 置空（行与其余列不变，`target_id`/`detail` 里的任务 id 仍可追查），再追加 `task.delete`。

登记规则：业务操作**实际生效后**登记；幂等重放、未变化的保存、失败（4xx/5xx）不登记；登记失败只 `log.Printf`，不影响业务响应（登记用脱离请求取消的 5s 上下文）。

## 登记点

| action | 触发（文件） | actor | detail |
|---|---|---|---|
| `task.create` | `PUT /tasks/{id}` 新建（`capability.go`）；从资产发起新建任务（`asset_launch.go`，HTTP 与调度共用） | user / 调度发起为 system | `origins`、`policy{scope,approval}`、`session_id`；从资产发起另带 `asset_id` |
| `task.delete` | `DELETE /tasks/{id}` 删除成功（`task_delete.go`，与业务数据删除同一写事务；400/404/409/500 不登记） | user | `task_id`、`title`（objective 首行摘要）、`requests`/`findings`/`verifications`/`reports`/`retests`/`egress_flows`/`board_endpoints`/`board_facts`/`board_oracles`/`authz_compares`/`subsessions`/`sessions` 计数、`orphan_vulns_removed`；行 `task_id`/`asset_id` 为空、target_id = 任务 id；summary 如“删除任务：检查越权” |
| `task.policy` | `PUT /tasks/{id}/policy` 值有变化 | user | `from`/`to` `{scope, approval}`；summary 如“修改任务测试策略：仅授权 origins/仅高危 → 不限制/仅高危” |
| `task.autoverify` | `PUT /tasks/{id}/auto-verify` 值有变化（`auto_verify.go`） | user | `from`/`to`（布尔）；summary 如“修改研究结束后自动验证候选：开 → 关” |
| `verification.start` / `retest.start` | 新建验证/复测（HTTP PUT 201；计划后续新建为 system） | user / system | `finding_id`、`finding_number`、`session_id` |
| `report.start` | 新建报告（PUT 201） | user | `finding_numbers`、`session_id` |
| `approval.approve` / `approval.deny` | 审批经 Hub 控制通道或 `POST /approvals/{id}/resolve`（AP1）批准/拒绝后，工具边界拿到终态（`approval.go admitTool`；R2 起与审批记录 `webapi_approvals` 终态同一事务写入，见 `POLICY.md`「审批记录」） | user | `tool`、`operation`、`session_id`、`approval_id`，填写了说明时另有 `note`；target_id = operation_id |
| `approval.auto_reject` | 无人值守（计划任务及其验证/复测会话）中需人工审批的操作被直接拒绝（AP1，`gate_decisions.go recordAutoReject`，与拦截记录同一事务） | system | `tool`、`operation`（已遮盖摘要）、`session_id`、`gate_decision_id`、`rule_id`、`rule_name`、`reason`；target_kind = `gate_decision`，target_id = 拦截记录 id；summary 如“无人值守自动拒绝：bash rm -rf /tmp/x” |
| `approval_rule.create` / `.update` / `.delete` | 自定义审批规则新建 / 整份覆盖且有变化 / 删除成功（`approval_rules_http.go`；400/404 与未变化的覆盖不登记） | user | `before`/`after`（规则内容 `{name, enabled, scope, scope_id, tool, action, match, note, source, source_approval_id}`，新建 before 为 null、删除 after 为 null）；target_kind = `approval_rule`，target_id = 规则 id；任务规则关联 task_id（与其资产），资产规则关联 asset_id；summary 如“新建审批规则：禁止删除（拒绝 · 全局）” |
| `approval_rule.builtin` | 内置审批规则开关有变化（`PUT /approval-builtins/{rule_id}`） | user | `rule_id`、`name`、`from`/`to`（布尔）；target_kind = `approval_builtin`；summary 如“停用内置审批规则：递归/强制删除（rm -r / -f）” |
| `judge.update` | 审批判断模型配置有变化（AP2，`PUT /api/webapi/judge`，`judge_http.go`；400 与无变化的保存不登记） | user | `before`/`after`（`{enabled, source, provider, base_url, model, api_key_set, timeout_seconds, strictness, on_error}`，**不含密钥**）、`api_key_changed`（布尔）；target_kind = `judge_settings`，target_id = `default`；summary 如“更新审批判断模型配置（开启，自定义 jev）” |
| `approval.expire` | 审批超时（视为拒绝） | system | 同上 |
| `approval.cancel` | Hub 启动时把上次进程遗留的待审批判为中断（R2，`approval_record.go recoverInterruptedApprovals`；运行中会话/轮次取消不登记） | system | 同上 + `reason`（“Hub 重启，调用已中断”）；summary 如“审批中断（Hub 重启，调用已中断）：write /tmp/x” |
| `asset.create` / `asset.update` / `asset.archive` / `asset.unarchive` | `PUT /assets/{id}` 有变化（归档位翻转优先记 archive/unarchive） | user | `changed`（字段名列表）、`values`（仅非敏感字段新值：name、owner、environment、origins、scope、approval、archived；不含已知信息/目标/禁止行为正文） |
| `credential.save` / `credential.delete` | 测试账号保存（有变化）/删除成功 | user | `label`、`username`、`changed`、`created`、`secret_replaced`（布尔，本次是否提交了新 secret） |
| `schedule.save` / `schedule.delete` | 计划保存（有变化）/删除成功 | user | `to`（及非首次的 `from`）`{cron, enabled, auto_verify, auto_retest}`、`created`；删除为删除前值 |
| `schedule.run` | 到点处理写入运行记录（`schedule.go` 经 `recordRun`）：launched / failed / skipped 均登记 | system | `scheduled_for`、`status`、`error`、`task_id`、`cron`、`enabled`（到期时读到的计划） |
| `vuln.rename` / `vuln.move` / `vuln.merge` | 漏洞库人工改动成功且有变化 | user | rename：`from_title`/`to_title`；move：`finding_id`、`finding_number`、`from_vuln_id`、`to_vuln_id`、`created`；merge：`from_vuln_id`、`from_title`、`into_vuln_id`、`into_title` |
| `vuln.triage` | `PUT /vulns/{key}/triage` 保存成功且有变化（`triage.go`） | user | `vuln_key`、`title`、`changes`（变化字段 severity/owner/due_date/disposition 的 `{from,to}`）、`note_changed`（不含备注正文）；target_kind = `vuln`，target_id = key，关联 asset_id |
| `vuln.sla` | `PUT /vuln-sla` 配置保存成功且有变化（`triage.go`） | user | `from`/`to` `{critical_days,high_days,medium_days,low_days}`；target_kind = `vuln_sla`，target_id = `default` |
| `vuln.curl_unmasked` | `GET /vulns/{key}/card/curl?mask=0` 成功生成未遮盖 curl（`vuln_card.go`） | user | `vuln_key`、`step`、`evidence_id`、`verification_id`（不含请求内容）；target_kind = `vuln`，target_id = key，关联验证 task_id 与条目 asset_id |
| `vuln.replay` | `POST /vulns/{key}/card/replay` 实际发送了一次请求（`replay.go`；收到响应或结果未知均登记；denied/review_required/归档/限频/进行中/同请求未决 unknown 未发送，不登记） | user | `vuln_key`、`step`、`evidence_id`（新证据）、`original_evidence_id`、`status_code`（结果未知为 null）、`verdict_hint`（结果未知为空串，另带 `outcome`: unknown/capture_failed/lost）；不含请求/响应内容；target_kind = `vuln`，target_id = key，关联证据任务与条目资产 |
| `repeater.send` | `POST /tasks/{id}/repeater/send` 产生了一条证据（`repeater.go`）：completed、unknown、capture_failed、proxy_failed、`scope=origins` 越界 denied 均登记；400/404/409（归档、同请求未决 unresolved）/413/422 未产生证据，不登记 | user | `method`、`host_port`（去 userinfo，总带端口）、`status`（证据状态）、`http_status`（无响应为 null）、`elapsed_ms`（denied 为 0）、`destructive`（布尔，破坏性信号：DELETE/路径或正文破坏性关键词等，同审批判定 `requestReview`）、`evidence_id`、`tab`、`turn_id`（`rp_…`）；不含路径/查询、请求头、正文、口令；target_kind = `evidence`，target_id = 证据 id，关联任务与资产；summary 如“Repeater 发送：DELETE 10.0.0.8:8443 → 200（破坏性请求）” |
| `vuln.retest_request` | `POST /vulns/{key}/card/retest` 新建复测且会话启动成功（`vuln_retest.go`；400/404/409 不登记；同时按新建复测登记 `retest.start`（user），`startSession` 失败时只有 `retest.start`） | user | `vuln_key`、`retest_id`、`session_id`、`task_id`、`finding_id`；target_kind = `vuln`，target_id = key，关联复测任务与条目资产 |
| `vuln.notify` | `POST /vulns/{key}/card/notify` 人工推送登记成功（`vuln_notify.go`；409/400/404 不登记；之后的投递结果另记 `notification.sent/failed`） | user | `vuln_key`、`notification_id`、`verification_id`、`kind`（`manual`）；target_kind = `vuln`，target_id = key，关联验证 task_id 与条目 asset_id |
| `notify.settings` | 企业微信配置保存且有变化（含 V4 运营通知三个开关） | user | `from`/`to` `{enabled, require_confirm, base_url, notify_approval, notify_schedule_failed, notify_weekly_digest}`、`webhook_changed`（提交了与原值不同的 webhook）、`webhook_cleared`（`"-"` 清除了已有 webhook） |
| `notify.test` | 测试推送实际发出（未配置 409、限频 429 不登记） | user | `ok`、`errcode`（网络错误为 -1） |
| `proxy.create` / `proxy.update` / `proxy.delete` | 代理档新建 / 有变化（`egress_proxy_http.go`；无变化不登记）/ 删除成功（409 被引用或全局默认不登记） | user | `name`、`type`、`host_port`；update 另带 `changed`（字段名列表，口令只记 `password_changed`/`password_cleared` 布尔）、名称或地址变化时 `from`；不含口令与密文，target_kind = `proxy`，target_id = 代理 id |
| `proxy.default` | 全局出口默认变化（`PUT /settings/egress`） | user | `from`/`to`（`{id,name,type,host_port}`，null＝直连） |
| `proxy.test` | 测试连通实际执行（`POST /proxies/{id}/test`；400/404 不登记） | user | `name`、`type`、`host_port`、`target_origin`、`ok`、`failed_stage`（失败阶段名或空串）、`status_code`（未走到 HTTP 为 null） |
| `asset.egress` / `task.egress` | 资产/任务出口代理设置有变化（`egress_proxy.go`；保存 inherit 且原本未设置时不登记） | user | `from`/`to` `{mode,proxy_id}`；task.egress 的 task_id = 任务 id，asset.egress 关联 asset_id |
| `notification.confirm` / `.dismiss` / `.retry` | 人工处理成功（409/404 不登记） | user | `notification_id`、`title` |
| `tls.aia_fetch` | HTTPS 目标缺中间证书时按证书 AIA 实际发起一次补取（`tls_chain.go`；`webapi_http`、`webapi_authz_compare` 变体、一键重放与人工 Repeater 共用 `requestRecorder.send`）：成功、失败、地址被拒（非公网/非 http/带凭据 URL）都登记；URL 缓存命中未出网不登记；补链预算耗尽后不再出网也不登记 | system | `aia_host`（发布点 host，含端口）、`target_host`（被访问目标 host/IP）、`result`（`ok`/`refused_address`/`unsupported_url`/`http_status`/`too_large`/`parse_failed`/`timeout`/`network` 固定枚举）、`redirects`（实际跟随次数）、`bytes`（仅成功）、`session_id`（有则填；重放为 `replay`，人工 Repeater 为 `repeater`）；不含 URL 路径、证书内容、目标请求内容或错误原文；target_kind = `host`，target_id = aia_host，task_id = 触发握手的任务；summary 如“证书补链：获取 aia.example.test 的中间证书（失败：超时）”。握手中只入内存，发送（Do）返回后写库（`at` 为实际获取时刻），之后才到达的条目异步写入 |
| `egress.deny_untokened` | 出口代理收到无令牌或令牌已失效的请求并拒绝（`egress.go denyUntokened`，未连目标）：无会话可确定租户，P5c 起不写 `webapi_egress_flows`，改登记本审计 | system | `method`、`host`（目标主机名，不含端口/路径）、`reason`；**租户 NULL（平台级）**，仅管理员全部租户视图可见；task_id/asset_id 空，target_kind = `host`，target_id = host；不含 URL 路径、请求头或伪造的令牌 |
| `notification.sent` / `.failed` | 投递终态：两段都成功 → sent；第 3 次失败 → failed（中间重试、45009 推迟不登记）；运营通知（V4）同规则，`title` 为任务标题/资产名/“每周摘要 <周>”；审批已决或挂起丢失而改为 dismissed 的不登记 | system | `notification_id`、`title`、`attempts`、`last_error`（D2 已去除 webhook 地址） |

审批操作摘要 `operation` 即审批记录的 `summary`：`webapi_http` 为 `方法 + URL`（去 userinfo）；`bash` 为命令单行前 200 字；`write` 为路径；先按任务资产测试账号回替口令占位符，再经上游 `guardrail.RedactText` 脱敏 `token=` 等赋值。请求头/请求体不入审计。

## 账号与租户（P6a，`native/auth`；`native/TENANCY.md` §6、§8）

由认证组件与 `wscyber-hub user|tenant` 命令行在同一事务内追加（与登录会话/用户表写入一起提交）。`tenant_id`：普通用户的事件落其租户；管理员、租户管理与未知用户名的锁定为平台级（NULL，仅管理员全部租户视图可见）。不记口令、哈希、会话 token。

| action | 触发 | actor / actor_name | detail |
|---|---|---|---|
| `auth.login` | 用户名口令登录成功 | user / 该用户 | `username`、`remote`（来源地址） |
| `auth.logout` | 登出（会话仍有效时） | user / 该用户 | `username` |
| `auth.login_locked` | 同一用户名连续第 5 次失败、开始锁 15 分钟 | system / `登录限速` | `username`、`remote`、`failures`、`lock_minutes`；target_id = 用户 ID（未知用户名为输入的用户名，平台级） |
| `auth.password_change` | 本人改口令成功（同时删除其它会话） | user / 该用户 | `username` |
| `user.create` | `wscyber-hub user add` 或管理接口 `POST /api/webapi/admin/users`（P7a，同事务建其个人工作区） | system / `命令行`；管理接口为操作的管理员（访问密钥为 system / `访问密钥`） | `username`、`display_name`、`role`、`tenant_id`（其工作区）、`workspace_created`（新建了 `ws-*`）、`default_claimed`（首个管理员接手 `default`）、`must_change_password`；平台级；不含口令 |
| `user.update` | 管理接口 `PUT /api/webapi/admin/users/{id}` 改显示名或角色（每改一项一条） | user / 操作的管理员（或 system / `访问密钥`） | `username`、`field`（`display_name` \| `role`）、`from`、`to`；平台级。改角色同时删除其全部会话并断线 |
| `user.reset_password` | `wscyber-hub user set-password`；管理接口 `POST /api/webapi/admin/users/{id}/password`（生成临时口令） | system / `命令行`；管理接口为操作的管理员 | `username`、`must_change_password`；不含口令（临时口令只在接口响应里出现一次） |
| `user.disable` / `user.enable` | `wscyber-hub user disable|enable`；管理接口 `PUT …/admin/users/{id} {"disabled":…}`（停用同事务删除其全部会话并断线） | system / `命令行`；管理接口为操作的管理员 | `username`；管理接口写的为平台级（CLI 写的随用户所在工作区） |
| `tenant.create` | `wscyber-hub tenant add`（运维/演示租户；个人工作区随建用户自动建，不另记） | system / `命令行` | `id`、`name`；平台级 |
| `workspace.backfill` | 给 0013 之前建的管理员补个人工作区（P7a，TENANCY §16.1）：最早的接手 `default`（改显示名、数据不动），其余新建 `ws-<用户名>`；Hub 启动时或 CLI/管理接口建号时同事务，只在有管理员被补上时登记 | system / `系统` 或 `命令行`（管理接口建号时为操作的管理员展示名） | `assignments`：`[{user_id, username, tenant_id, created}]`；target_id = 第一个被补的管理员；平台级 |
| `owner.backfill` | 首个管理员出现时一次性把 0012 之前的无主数据归给最早的管理员（CLI `user add --admin` 同事务，或 Hub 启动时已有管理员，TENANCY §15.7） | system / `命令行` 或 `系统` | `owner_user_id`、`rows`（表 → 行数）、`total`；target_id = 该管理员 ID；平台级；存在即“已回填过” |
| `model_config.update` / `model_config.activate` | 管理员经原生 ConfigService 保存研究模型配置 / 切换当前档（提交成功后，`cmd/wscyber-hub/model_config.go`） | user / 该管理员 | `procedure`（Connect 过程名）；不记请求体与密钥；平台级 |

审批人工决定（`approval.approve`/`approval.deny`，经 `POST /approvals/{id}/resolve`）记决定人；经 Hub 控制通道（guardrail Resolve）转发的决定拿不到 HTTP 身份，`actor_name` 为空。

## 查询 `GET /api/webapi/audit?action=&actor=&task_id=&asset_id=&q=&from=&to=&limit=&cursor=`

- 按 `at` 倒序，同时间按 `id` 倒序；键游标 = base64url(`at`\n`id`)（同 OVERVIEW `task-list`）。
- `action`：精确名，或以 `.` 结尾表示前缀（如 `asset.`）；须为小写点分名、≤64 字，否则 400。
- `actor`：`user|system`，其他值 400。`task_id`、`asset_id`：路径 id 规则，非法 400、不存在为空结果。
- `from`/`to`：本地日期 `YYYY-MM-DD`，含两端，Hub 本地时区（同 USAGE `parseUsageDay`）；`from > to` 400。
- `q`：去首尾空白、≤200 字、不区分大小写子串，匹配 `summary` / `target_id`。
- `limit` 1..200（默认 50），`cursor` 非法 400；错误体 `{error}`（同 OVERVIEW 通用约定）。
- 响应 `{items:[{id,at,actor,actor_user_id,actor_name,action,target_kind,target_id,task_id,asset_id,summary,detail}], has_more, next_cursor}`；`detail` 为对象，末页 `next_cursor` 为 null。

## 旧库

持续探索阶段（三十七表）旧库补 K2 的 `webapi_replays` 表与索引（见 `native/REPLAY.md`）。

`PrepareWebAPISchema` 已知阶段新增 D2（二十五表、二十五索引）一档；B2/U2a/D1（二十三表）及更早阶段照旧单事务补到完整结构（含本表与 4 个索引），不 DROP/ALTER。

## 未覆盖（如实说明）

- 原生操作不经本能力、无法拦截，本片不登记：会话归档/取消归档/重命名/删除、原生 GuardrailToggle 等原生页面操作（研究模型配置保存 P6a 起登记 `model_config.*`）。
- 研究会话首条消息由前端经原生 Open/Run 发起（非资产任务），本片只登记 `task.create`，不登记原生 Run。
- 审批取消（会话/轮次被取消）不是人工决定，不登记（审批记录里仍有 `canceled` 终态）；审批决定的登记点在工具边界拿到终态之后，若 Hub 在批准后、工具边界返回前退出，该次决定不登记，下次启动该审批按 `approval.cancel`（Hub 重启中断）登记。
- 只有登录与锁定记来源地址（反向代理后为代理地址）；其它事件不记来源 IP。
- 无保留期/清理；数据量增大后再考虑归档策略（仍保持不改写已有行）。
