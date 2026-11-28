# 架构与代码地图

## 1. 总体

```
浏览器 ── Cyber 原生 UI（固定 cyber-ui + 本项目 source-overlay）
   │  原生 AOP/WebSocket + /api/webapi/* (本项目 Web Capability)
Hub（cmd/wscyber-hub，调用上游 pkg/web/host.Serve）── PostgreSQL（原生表 + webapi_* 业务表，同库两连接池）
   │  原生节点协议
模型节点（同进程 --model-node）── 原生 Provider / Runtime / StandardLoop
   └─ 工具：原生工具 + webapi_http / webapi_finding / webapi_verification_result
```

- **底座**：Cyber Harness 固定提交 `f4b1fb2f…`（Go 模块 `github.com/chainreactors/cyber`，`replace` 指向 cyber-harness），cyber-ui 固定 `147423bd…`。版本与许可见 `native/DEPENDENCIES.md`、`native/ui/LICENSES.md`。
- **原生负责**：Agent 循环、会话/turn、工具调度、AOP 事件持久化、模型配置与 Provider、原生页面（聊天、Workflow、配置）。
- **本项目负责**：任务授权与两输入、HTTP 证据、候选与编号、独立验证、以及这些对象的页面。业务数据由 `native/webapi` 存同一 PostgreSQL 库（表由 `native/pgschema` 迁移建立，原生 `SchemaModule` 只做列校验；webapi 自有连接池，写事务持全局 advisory lock 串行，见 `native/POSTGRES.md` §5.3）。
- 原生运行事实只由原生记录；业务对象引用原生 session/turn/call，不双写执行状态。

## 2. 目录

| 路径 | 内容 |
|---|---|
| `native/cmd/wscyber-hub/` | 入口与装配：Hub、正式模型节点（`model_product.go`）、模型配置、UI 静态挂载。`--fixture-node`/`--model-endpoint` 为本机测试分支 |
| `native/cmd/wscyber-native/` | 早期 CLI fixture（原生会话/工具最小链），仅测试参考 |
| `native/webapi/` | Web Capability：任务、HTTP 工具与证据、候选、验证的存储/工具/HTTP API；`policy.go` 授权检查；`egress*.go` 全工具出口扩展与记录、出口代理（`egress_proxy*.go`/`egress_dial.go`，见 `native/PROXY.md`）；`browser*.go` 浏览器/爬虫命令包装与出口中继（见 `native/BROWSER.md`）；`notify*.go` 企业微信推送（配置、登记、后台投递）；`audit.go` 审计记录（只追加表、写操作生效后登记、查询）；`triage.go` 漏洞处置（严重度/处置/负责人/修复期限 SLA，逾期读时派生）；`board*.go` 任务黑板（地图/事实/Oracle，流量增量摄取，`boardDigest` 摘要）；`subagent.go` 命名子 Agent `oracle_explorer`（研究会话派出、认领一个 Oracle 并行探索，准入/预占/子会话→任务归属/结束释放，`GET /tasks/{id}/subsessions`，见 `native/SUBAGENT.md`） |
| `native/modeltransport/` | 本机测试用的模型连接目的地约束 |
| `native/patches/` | 清单驱动的上游 PostgreSQL 存储整文件 overlay，经 `scripts/cyber-go-overlay.py` 核对上游哈希后应用；原生池与 Web/API 池各自设置事务身份，Web/API 写事务持全局 advisory lock，锁等待上限 10s；表结构与迁移由 `native/pgschema/` 管理 |
| `native/ui/source-overlay/` | 对原生前端的覆盖文件（App、任务/候选/证据/验证面板、配置、i18n）；清单 `source-overlay.json` |
| `native/ui/` 其他 | 固定来源锁、依赖覆盖、构建说明 |
| `scripts/` | `cyber-go-overlay.py`（带补丁构建 Go）、`cyber-ui-build.py`（prepare/rebuild 前端）及其自检 |

## 3. 业务 API（`/api/webapi`，原生鉴权）

| 方法 | 路径 | 作用 |
|---|---|---|
| PUT/GET | `/tasks/{id}`、`/tasks` | 保存/读取任务（两输入 + origins + 初始 session）；保存不启动，启动走原生 Open/Run；响应带 `policy:{scope,approval,is_default,updated_at}`、`asset:{id,name}\|null` 与任务级 `auto_verify`（候选自动验证开关，无记录默认开） |
| DELETE | `/tasks/{id}`（空 body） | 不可恢复删除任务（`webapi/task_delete.go`）：运行中 409 `in_flight`；先经原生 `DeleteSession` 删全部任务会话，再单写事务删任务业务表、置空审计/推送/计划运行/审批记录的 `task_id`、删本任务漏洞成员与被移空的人工条目及无资产候选（`finding:<id>`）的处置，同事务登记 `task.delete`；200 `{task_id, deleted:{…计数}, orphan_vulns_removed}`；见 `native/TASK_DELETE.md` |
| PUT | `/tasks/{id}/policy` | 设置测试策略 `{scope: origins\|unrestricted, approval: off\|high_risk\|all}`，写当前值＋变更记录，保存即生效；见 `native/POLICY.md` |
| PUT | `/tasks/{id}/auto-verify` | 任务级候选自动验证开关 `{enabled}`，保存即生效；研究轮结束/Goal 结束后由 `webapi/auto_verify.go` 按任务串行自动发起验证，失败不自动重试，审计 `task.autoverify`；见 `native/VERIFICATION.md`「候选自动验证」 |
| GET/PUT | `/scenarios`（GET 选项）、`/tasks/{id}/scenario`（PUT `{scenario?, done_criteria?, max_rounds?}`） | 研究场景（`webapi_pentest` 默认 \| `autonomous`）与完成标准：任务/任务列表/资产响应带 `scenario`，资产默认场景在发起与计划发起时拷贝到任务；研究会话每次 Run 经 `BeforeRun` 替换身份段并追加边界/黑板纪律/证据标准/方法/完成标准；持续探索（M3，`webapi/explore.go`）：研究会话 RunTurn 带 `AgentRunOptions{EvalCriteria=生效完成标准, EvalRounds=max_rounds}` 走上游 Goal 评估循环（本机受控模型节点、验证/复测/报告会话不带），评估请求经 `EvaluatorRequest` Contribution 追加平台黑板段；见 `native/SCENARIO.md` |
| GET | `/tasks/{id}/evidence[/{evidence_id}]` | HTTP 证据列表与原件 |
| GET | `/tasks/{id}/egress?session_id=&decision=&limit=&cursor=`、`/tasks/{id}/egress/{flow_id}` | 全工具出口记录（终端经代理的放行/拒绝请求，倒序分页；详情含 Flow 头与 4KiB body 预览），见 `native/POLICY.md`「全工具出口（B2）」 |
| GET | `/tasks/{id}/evidence/{evidence_id}/image.png`、`/tasks/{id}/egress/{flow_id}/image.png`（`?mark=&max_lines=&mask=`） | 由 Flow 原件确定性渲染请求/响应 PNG（遮盖敏感头、mark 高亮、截断如实标注；404/400/422），包内 `renderEvidenceImage` 供推送调用；见 `native/VERIFICATION.md`「证据图片」 |
| GET | `/tasks/{id}/findings[/{fid}[/history\|/revisions/{rid}]]` | 候选、修订 |
| PUT/GET | `/tasks/{id}/findings/{fid}/verifications[/{vid}]` | 发起/读取独立验证（客户端稳定 UUID，幂等） |
| GET | `/verifications?session_id=` | 由验证会话反查上下文 |
| PUT/GET | `/tasks/{id}/reports[/{rid}]` | 保存/读取报告（固定候选修订＋同修订验证；客户端稳定 UUID，幂等；保存不启动） |
| GET | `/tasks/{id}/reports/{rid}/export?format=markdown\|json` | 由已存草稿＋固定来源确定性导出，无草稿 409 |
| GET | `/reports?session_id=` | 由报告会话反查上下文 |
| PUT/GET | `/tasks/{id}/findings/{fid}/retests[/{rtid}]` | 发起/读取复测（固定候选修订；客户端稳定 UUID，幂等；保存不启动；结论与验证分开记录） |
| GET | `/retests?session_id=` | 由复测会话反查上下文 |
| POST | `/session-kinds` | 批量会话归属（1–500 个 session_ids，去重；返回 task/verification/report/retest 的 kind、所属任务、编号/标题/created_at；只含可识别会话），见 `native/VERIFICATION.md`「会话归属批量查询」 |
| GET/PUT | `/assets?archived=0\|1`、`/assets/{id}` | 资产登记（名称、负责人、环境、已知信息、默认目标、origins、禁止行为、默认策略、归档）；保存即生效；凭据只回 `has_secret`；见 `native/ASSETS.md` |
| PUT/DELETE | `/assets/{id}/credentials/{cid}` | 测试账号（secret 写-only，AES-GCM 落库，省略/空串保留原值） |
| PUT/GET | `/assets/{id}/tasks[/{task_id}]` | 从资产一次发起任务（建任务+策略+关联→Open→Run，按 task_id 幂等、可续完；Go 层 `Capability.LaunchAssetTask`）/ 关联任务列表 |
| GET/PUT/DELETE | `/assets/{id}/schedule` | 资产周期计划 `{cron, enabled, auto_verify, auto_retest}`（5 字段 cron，按 Hub 本地时区；保存即生效并重算 `next_run_at`，响应带下 3 次预计时间；两开关省略＝true）；Hub 内单 goroutine 每 30s 到点经 `LaunchAssetTask` 发起，研究结束后自动做候选验证与已知漏洞复测，见 `native/ASSETS.md`「周期计划」「计划后续」 |
| GET | `/assets/{id}/schedule/runs?limit=&cursor=`、`/schedules` | 计划运行记录（launched/failed/skipped，按 scheduled_for 倒序分页，每项带 `followups` 摘要）/ 全部计划（资产名、cron、enabled、开关、next_run_at、最近一次 run） |
| GET/PUT/POST | `/assets/{id}/vulns[?status=]`、`/assets/{id}/vulns/{vid}`、`…/vulns/{vid}/members/{finding_id}`、`…/vulns/{vid}/merge` | 资产漏洞库：各轮候选按端点键（`METHOD origin/路径`，ID 段归一为 `{id}`）归并成条目，状态 new/present/pending/unconfirmed/fixed 由验证/复测结果读时派生；标题覆盖、移动/拆分、合并为人工归并（同步不覆盖）；计划后续复测按条目去重；见 `native/ASSETS.md`「资产漏洞库」 |
| GET | `/schedule-runs/{run_id}/followups` | 计划运行的后续明细：kind（verify/retest）、候选编号/标题、task_id、target_id、session_id、status、error、已有的 verdict/conclusion |
| GET | `/usage?task_id=&from=&to=` | 只读 token 用量汇总（按日/模型，全局按任务、任务内按会话角色）；解 `chat_aop_events` 中 `Event_Usage`，不含费用，见 `native/USAGE.md` |
| GET | `/task-list?q=&status=&asset_id=&limit=&cursor=` | 全局任务列表（标题、origins、资产、是否计划发起、状态 running/idle/not_started/unknown、最近活动、候选/验证/supported/报告/复测数、total_tokens、策略；counts 不受 status 过滤），见 `native/OVERVIEW.md` |
| GET | `/vulns?status=&asset_id=&task_id=&q=&limit=&cursor=` | 全局漏洞：未归档资产的 C3 条目 + 无资产任务候选（`finding:<id>`，同一状态派生），C3 排序，counts 不受 status 过滤；`task_id` 精确过滤本任务条目；等级用生效等级（人工处置 > 验证 AI 建议），见 `native/TRIAGE.md` |
| GET | `/report-list?q=&asset_id=&limit=&cursor=` | 全部任务的报告（任务标题、资产、草稿标题、条目数），created_at 倒序 |
| GET | `/overview?days=7\|30\|90` | 运营总览：资产/任务/漏洞/token 汇总与按本地日补 0 的趋势、即将运行的计划与最近计划运行、最近 supported |
| GET/PUT/POST | `/notify/wecom`、`/notify/wecom/test` | 企业微信群机器人配置（webhook 加密存储、只回 host+末 4 位、`""` 保留 `"-"` 清除；enabled、require_confirm、base_url；V4 运营通知开关 notify_approval/notify_schedule_failed/notify_weekly_digest，省略即保留）与测试推送 |
| GET/POST | `/notifications?status=&limit=&cursor=`、`/notifications/{id}/confirm\|dismiss\|retry` | 推送记录：验证 supported 后按 C3 条目（无资产按候选）去重登记（已修复后再确认为 regression），Hub 内 goroutine 每 10s 发 markdown+证据图片，重试 1/5 分钟、3 次失败、45009 推迟、全局 18 条/分钟；V4 运营通知 kind `approval_pending`/`schedule_failed`/`weekly_digest`（审批挂起、计划运行失败、每周一 09:00 摘要；同表同投递、不受 require_confirm 影响，内容存 `webapi_notification_ops`）；见 `native/NOTIFY.md` |
| GET/PUT | `/vulns/{key}/triage`（PUT）、`/vuln-sla` | 漏洞处置：按全局漏洞 id（`vid` / `finding:<id>`）部分更新严重度、处置（open/fixing/risk_accepted/false_positive）、负责人、修复期限、备注；SLA 天数（默认 3/7/30/90）；`/vulns`、资产漏洞库、总览随之带 `triage` 与逾期计数；见 `native/TRIAGE.md` |
| GET | `/vulns/{key}/card`、`/vulns/{key}/card/curl?step=&mask=` | 漏洞卡（K1，只读）：标题区（`V-` 短编号、模板化标题、处置与 AI 建议等级）、最小复现（最新 supported 且带 key_steps 的验证；无则 `repro_missing_reason`）、复测、生命周期、附录、同资产未修复、上一条/下一条；curl 由关键步骤证据原件确定性生成，默认遮盖，`mask=0` 审计 `vuln.curl_unmasked`；见 `native/VULN_CARD.md` |
| POST | `/vulns/{key}/card/replay` `{"step":N}` | 一键重放（K2）：人工触发对最小复现第 N 步证据请求原样重放一次（授权与 `webapi_http` 同判定，危险请求 409 不发；同条目 10 秒限频、同步骤单飞），新证据入 `webapi_requests`（合成 session `replay`，`source=replay`），`webapi_replays` 记对比提示 `still_reproducible/changed/unknown`；不改状态/处置/推送，审计 `vuln.replay`；见 `native/REPLAY.md` |
| POST | `/tasks/{id}/repeater/send` `{target:{url},raw_base64,tab,mask}` | 人工 Repeater（R-RP）：粘贴/编辑的原始 HTTP 请求（CRLF/LF，origin-form + target 或绝对 URL，≤1MiB，Content-Length 重算）发送一次；授权只取 `scope` 部分（越界 403 + denied 证据），人工动作不做审批拦截（破坏性照发并标 `destructive`）；出口代理/证书放宽/AIA/30s/64KiB 与发送存证（`requestRecorder`、同指纹未决 409）同 `webapi_http`，证据合成 session `repeater`（`source=repeater`），审计 `repeater.send`；见 `native/REPEATER.md` |
| POST | `/vulns/{key}/card/retest`（空 body 或 `{}`） | 申请复测（V3）：后端在代表候选（repro 来源 → 最近 supported → 最近成员）原任务下按当前修订新建复测（UUID）并 Open+Run（与计划后续共用 `startPinnedSession`），201 `{retest_id,session_id,task_id,finding_id,revision_id}`；409 `archived/false_positive/no_member/in_flight/no_model`；卡片 `retest_request` 段与 lifecycle `retest_request`，审计 `vuln.retest_request`；见 `native/VULN_CARD.md`「申请复测」 |
| POST/GET | `/vulns/{key}/card/notify`、`/vulns/{key}/card/notify/preview`、`/vulns/{key}/card/export?format=`、`POST /vulns/export` `{keys,format}` | 统一出口（K2）：推送标题取漏洞卡 `header.title`、链接为漏洞卡 URL；卡上人工推送 `kind=manual`（直接 queued、忽略 require_confirm，409 `not_configured/false_positive/no_supported/in_flight`，审计 `vuln.notify`）与逐字相同的预览；卡片 `notify` 段；漏洞报告由漏洞卡确定性导出（Markdown/JSON `wscyber.vuln_report.v1`，单条/1–50 条，只出遮盖版，不经模型）；见 `native/NOTIFY.md`、`native/VULN_CARD.md` |
| GET/POST/PUT | `/tasks/{id}/board`、`/tasks/{id}/board/endpoints\|facts\|oracles`（GET 列表，键游标）、`/tasks/{id}/board/oracles`（POST 用户提出）、`/tasks/{id}/board/oracles/{number}`（PUT 优先级/重开/放弃） | 任务黑板：地图（已发送且有响应的流量按端点键增量摄取 + 模型补充）、事实、Oracle（O-001 编号、去重、状态与事件）；总览含 `boardDigest` 摘要与计数；用户操作入审计；见 `native/BOARD.md` |
| GET | `/tasks/{id}/authz-compares?evidence_id=` | 多账号越权对比记录（新到旧、≤100）：`webapi_authz_compare` 把已存证请求换其它账号/匿名逐个重发并存证，账号用 `{{cred:<id>.username|secret}}` 占位符，hint 只作线索；见 `native/AUTHZ.md` |
| GET | `/audit?action=&actor=&task_id=&asset_id=&q=&from=&to=&limit=&cursor=` | 审计记录（只读）：任务/策略/会话发起、审批决定、资产/测试账号/计划/漏洞库/推送配置改动、计划运行与推送终态，actor user/system，`at` 倒序键游标；见 `native/AUDIT.md` |
| GET/POST/PUT/DELETE | `/approval-rules`（`?scope=&scope_id=&tool=`）、`/approval-rules/{id}`、`/approval-rules/test`、`/approval-builtins/{rule_id}`、`/gate-decisions?…`、`/gate-decisions/{id}/rule-draft`、`/approvals/{id}/rule-draft`、`/approvals/{id}/resolve` | 审批规则与审批中心（AP1）：自定义规则 CRUD（审计 `approval_rule.*`）、内置规则开关、试一试（与真实判定同一函数）、拦截记录（最终结果筛选）、由审批生成规则草稿、带说明的人工决定；见 `native/APPROVAL_RULES.md` |
| GET | `/approvals?task_id=&session_id=&status=&limit=&cursor=`、`/tasks/{id}/approvals?session_id=&status=&limit=&cursor=` | 审批记录（R2，表 `webapi_approvals`，迁移 0002）：按任务精确过滤、session 含经父会话处理的子 Agent 审批，`pending_count` 为同范围待审批数，`actionable` 标出本进程仍挂起可处理的项；Hub 重启时遗留 pending 记为 cancelled；见 `native/POLICY.md`「审批记录」 |

工具：`webapi_http`（scope=origins 时只发授权 origins，unrestricted 时任意 http/https；均保存完整 Flow；存证响应体与证据详情预览为前 64KiB，超出标 `capture_truncated`；给模型的工具结果按上游传输预算（约 48KiB）装配，preview 再缩短时标 `preview_truncated`；收到响应时结果与证据详情 `capture` 均带 `response_body_bytes`〔实际保存的响应体字节数，读取中断时为中断前已收到字节〕与可选 `content_length`〔响应头声明值，无/不可解析/多值不一致时省略〕，从存证 Flow 现算，未发送/无响应时两者都省略；B-R4 起另带 `response_headers`〔存证 Flow 响应头 `Name: value` 行，按原顺序、同名多值各一行，≤8KiB，超出截断并标 `response_headers_truncated: true`；预算不够时先缩 preview 再缩头部；测试账号回替同工具结果〕；文本类 content-type〔text/*、json、xml、javascript、form-urlencoded 或缺省〕的非 UTF-8 正文按 BOM / `charset=` / 前 1KiB `<meta charset>` 或 XML 声明转码，无声明时依次试 GBK、GB18030、Big5、Shift_JIS、EUC-KR、Windows-1252〔首个无替换字符、无控制字符者胜出〕，转码后的预览在工具结果与证据详情 `capture` 标 `preview_charset`，存证原始字节与截断标记不变，真正二进制仍 `base64:`；参数非法、占位符无法解析、请求构造失败、超出 origins 等可修正的 0 发送输入错误返回普通错误结果、不终止本轮，缺可信上下文/无任务授权/读策略或密钥失败/存储失败/unknown 仍终止；越权对比同理，且每个变体结果附 ≤2KiB 响应头）、`webapi_finding`（保存/更新候选，引用同任务证据：`webapi_http` 的 `we_…` 或终端/浏览器出口记录 `wx_…`，见 `native/BOARD.md`「证据引用」）、`webapi_verification_result`（验证会话写判读，引用本会话新证据）、`webapi_report_draft`（报告会话写不可变草稿）、`webapi_retest_result`（复测会话写不可变结论，引用本会话新证据）、`webapi_board_read|map|fact|oracle`（任务黑板：任务内会话可读，仅研究会话可写；Oracle 成立须关联候选，不等于确认）。模型工具参数中的未知字段与本操作用不到的字段忽略、不报错（人用 HTTP 接口仍严格解码）。验证细节见 `native/VERIFICATION.md`，报告见 `native/REPORT.md`，复测见 `native/RETEST.md`。

## 4. 关键约束与已知缺口

- 授权：`webapi_http` 按任务测试策略强制 origin（scope=unrestricted 时不限制、仍完整记录）。
- 出口代理（PX1）：测试目标流量（`requestRecorder.send` 与 ProxyHub 上游）可按 任务→资产→全局 设置经用户配置的 http/https/socks4/socks4a/socks5/socks5_tls 代理出网，fail-closed，代理阶段失败记为“未发送”；模型 API、企业微信推送、AIA 补链不走。见 `native/PROXY.md`。
- 出口（B2）：模型节点装 `Capability.EgressExtension()`（复用上游 `tools/proxy.NewProxyHub`，CA 在 `state-dir/egress-ca/`），终端（bash/tmux）每个进程注入带令牌的代理与 CA 变量；代理在连目标前按会话所属任务策略放行/拒绝（origins 时越界 407，unrestricted 只记录，普通对话放行记录），放行与拒绝都写 `webapi_egress_flows`。是代理强制，可被刻意绕过（unset 代理变量、`--noproxy`、nc/原始 socket、DNS、已建隧道内不复核），不是 netns/iptables 隔离。浏览器 `playwright` 与爬虫 `katana`（M5c，`webapi/browser*.go`）由本项目包装注册：每会话无头 Chromium + 本机中继补调用令牌，记 `tool=browser|katana`，拒绝改代理/外部浏览器参数。见 `native/POLICY.md`、`native/BROWSER.md`。
- 审批：任务测试策略 approval（默认 off，可选开启；high_risk 默认只拦硬规则，软规则默认停用）经原生 `tool.before` 挂起高危 `webapi_http` / 终端命令（all 时还有全部非只读 HTTP、终端与 `write`），以 `guardrail.Review` 事件出卡片，人经 Hub guardrail 命名空间 Pending/Resolve 批准；拒绝/超时（10 分钟）不执行，HTTP 记 `review_denied/review_expired` 未发送。每次审批持久记录在 `webapi_approvals`（pending → approved/rejected/expired/cancelled，决定人 user/system），Hub 重启时遗留挂起记为 cancelled 并审计。终端规则是静态表，见 `native/POLICY.md`。AP1 起“需不需要审批”统一由 `webapi/approval_rules.go` 判定（范围 → 自定义规则〔全局/资产/任务〕→ 内置规则〔可停用〕→ 档位默认 → 人工，命令按调用逐条判；计划任务无人值守需人工时直接拒绝），非放行结果记拦截记录 `webapi_gate_decisions`，规则/内置开关/试一试/拦截记录/resolve/规则草稿接口见 `native/APPROVAL_RULES.md`。AP2 可选模型判断（默认关）：`webapi/judge.go` 在 tool.before 把软规则/all 档位/“交给模型”规则的命中交给审批判断模型（JEV 或通用大模型，或沿用研究模型——Hub 经 `Capability.SetResearchModelReader` 注入模型配置读取），结论放行/拒绝/转人工，配置表 `webapi_judge_settings`、用量 `webapi_judge_usage`（角色 judge），接口 `/api/webapi/judge`。
- unknown：同任务相同请求指纹的发送未知状态阻止自动重发。
- 旧库升级：新 Hub 打开已知旧结构库（四/六/八/十/十二/十五/十七/二十/二十二表阶段）时事务性补齐到完整结构（含测试策略、资产、周期计划、计划后续、漏洞库、出口记录表）；其他结构报错。没有通用迁移框架。
- 未做：出口流量被候选/验证引用、模型报告、复测、用量/原文记录、资料库接入、图谱/时间线。

## 5. 扩展原则

先查上游是否已有（固定源码在 `var/` 的 prepare 工作区或模块缓存），再找扩展点（Web Capability、工具注册、SchemaModule、UI 覆盖/插件组合），最后才是补丁。前端优先复用原生组件（TrafficPanel、HttpViewPanels、JEVControlFlow、Markdown 等），只覆盖必须改的文件。
