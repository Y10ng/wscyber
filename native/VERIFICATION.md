# 候选独立验证 · 原生实现

2026-11-15。后端3项专项/Hub构建与前端tsc/Vite通过；不带模型配置的隔离数据库副本已通过真实保存失联核对、原生Open/Run、未配置Provider的失败展示、再次显式新验证、会话重开/返回候选及桌面/窄屏检查。没有伪造模型成功，**尚未验证真实模型形成判读或再次访问靶场**。随后用户明确批准原预览升级，已先做一次恢复副本并给原库加两表，原业务行逐项保全；新版42453入口已打开，未点击保存启动，两新表均0行。准确范围/可操作入口见[STATUS](../docs/STATUS.md)与本机`var/verification-local-check.EUWFUzeg/result.md`。

## 语义与原生复用

- 验证固定同任务候选的一条不可变修订，保留原编号、正文及历史；仅存关系，不复制全部原研究聊天或原件。
- 保存验证生成独立原生session ID，但不启动执行。后续仍由原生SessionService Open/Run及其请求账本驱动，不新增Harness/Provider/调度器。
- HTTP授权仍来自父Task精确origins；新HTTP记录带独立验证session。父task相同请求指纹的unknown保护不因换session失效。旧HTTP调用键回读还核对session，不能串用其它验证的回执。
- 验证session不能通过`webapi_finding`改原候选。结果工具从原生Invocation取得可信session/turn/call，不接受模型自报归属。

## API

均复用原生Web Capability鉴权/路由装配，验证保存只写本地状态。

| 方法与路径 | 作用 |
|---|---|
| `PUT /api/webapi/tasks/{task}/findings/{finding}/verifications/{verification}` | body仅`source_revision_id`；客户端稳定提交ID，UI使用UUID；首次201，同ID同来源200回读，异来源409、错归属404、新提交过期来源409 |
| `GET` 同上 | `VerificationDetail`：固定身份、来源修订`source`及`result`或null |
| `GET /api/webapi/tasks/{task}/findings/{finding}/verifications?limit&cursor` | 分页摘要、可空verdict；结果空不等于执行失败 |
| `GET /api/webapi/verifications?session_id=...` | 只读找回验证上下文；不存在404 |

PUT回包为`{verification,created,idempotent}`。创建的身份/current revision检查在同一先写事务内；已存在提交的回放先于当前revision检查。保存、Open、Run接受、执行结束与形成判读是不同事实，UI必须沿用原request ID核对，不能因失联换ID盲发。

## 结果与证据

`webapi_verification_result`参数为`verdict`、`method`、`preconditions`、`summary`、`limitations`及`evidence[{evidence_id,relation}]`（条数不限，整体规范载荷 ≤24KiB；未知字段忽略，不报错）。`evidence_id` 可为本验证会话的新 `webapi_http` 证据，或所属任务已放行且已发送的终端/浏览器出口记录 `wx_…`（B-R4，有 HTTP 状态才可作支持/反证，契约见 `native/BOARD.md`「证据引用」）；`key_steps`/`contrast` 仍只接受本会话完整捕获的 `webapi_http` 证据。

- `supported`：本次新证据支持；`counterevidence`：本次实证反证；`inconclusive`：证据不足。这些是**模型判读**，不自动确认漏洞或认定修复。
- 引用须同task且来自本验证session。支持/反证至少有相应关系、已发送、completed、有实际HTTP响应、Flow完整且未捕获截断的原件；200/302/500本身都不是漏洞或资格判据。
- 未决/失败/截断不能作为有效支持或反证，仅可作为限制；inconclusive可无证据。工具既有unknown处理不被结果保存解除。
- 一个验证的结果不可变；同Invocation同规范载荷回读，变载荷/另一Invocation覆盖拒绝。保存错误与确定的覆盖冲突区分，不能用重发目标请求恢复数据库回执。

### 最小复现与 AI 建议等级（K1）

均为可选字段，存在结果 payload JSON 内（不加表、不改列）；旧结果无这些字段照常读取。**仅 `verdict=supported` 时生效**，且 supported 时 `impact` 与 `key_steps` 必填；counterevidence/inconclusive 时填写的这些字段（含空数组）被忽略：不报错、不保存。

| 字段 | 约束 |
|---|---|
| `impact` | 必填：一句话影响（谁、什么条件下、能做什么）；前置条件沿用 `preconditions` |
| `key_steps[]` | 必填，至少 1 项 `{title, evidence_id, request_marks?[], response_marks?[]}`；evidence_id 不得重复；marks 每侧 ≤5 个，非空单行、≤100 字（同证据图片 `mark`） |
| `contrast?` | `{normal_evidence_id, abnormal_evidence_id, note?}`，两者不得相同；越权类应提供 |
| `remediation?` | 每条非空 |
| `retest_method?` | 重放哪一步、期望什么结果 |
| `suggested_severity?` + `severity_reason` | critical/high/medium/low/info；给等级时理由必填，只给理由拒绝。AI 建议，**不写处置（triage）** |

- key_steps 与 contrast 引用的证据同现有规则：须为本验证 session 在本任务的新 HTTP 证据，且已发送、收到响应、完整捕获（不接受限制类证据）；不满足按字段路径报错，结果不保存。
- 文字字段只校验有效 UTF-8、无 NUL 与必填；条数、字数不设上限（11-24 放宽），整体规范载荷 ≤24KiB 兜底。marks 仍按 rune 计 ≤100 字（证据图渲染依赖）。
- marks 只用于高亮：保存时不要求在原件中找到；漏洞卡读时在原件（请求行/头/正文、状态行/头/正文，未遮盖）中逐行查找，找不到的丢弃并标 `mark_missing`。
- 工具描述已补充：supported 时须给出最小复现（删去非必要步骤，只留能证明问题的请求，越权类给正常对照）与建议等级；验证首条消息“要求”段（提示词，本次未改）仍写“1–3 个请求”。首条消息 Go（`schedule_followup.go`）与前端（`useChatSession.ts`）逐行一致，`TestVerificationFirstMessageMatchesFrontend` 读前端源码比对。
- 消费方：漏洞卡（`native/VULN_CARD.md`，步骤与修复要点全部展示；curl/重放接口的 `step` 为 1..该条目实际步数）、列表 `suggested_severity`、企业微信推送（`native/NOTIFY.md`，仍按推送自身上限截取步骤）、漏洞导出（全部步骤）。

## 候选自动验证（R-AV，2026-11-27）

设计见 [AUTOVERIFY.md](AUTOVERIFY.md)；本片只做后端，前端未改。

- **开关**：任务视图带 `auto_verify`（无 `webapi_task_auto_verify` 行＝默认开）；`PUT /api/webapi/tasks/{id}/auto-verify` body `{enabled}` 保存即生效，关闭时把该任务进行中的自动尝试收尾为 `canceled`；有变化才审计 `task.autoverify`（detail `{from,to}`）。
- **触发**：注册在 `Capability.ToolExtension()` 的 `agenthooks.RunEnd`（研究轮结束/Goal 每个轮次结束，任何 stop_reason；验证会话结束也触发）非阻塞唤醒队列；候选保存成功后（`webapi_finding`）也唤醒一次；另有 15s 周期检查覆盖 Hub 重启。当前没有独立的正向“轮结束”事件订阅，实际是否发起由队列读原生会话状态判定（研究会话与子 Agent 都不在运行、任务未归档、开关开）。
- **待验证**：候选当前修订没有同修订的验证判读、该候选没有尚无判读的验证（进行中）、且没有已记录的自动尝试（`started/completed/failed`；`canceled` 不阻断）。按候选创建时间取最早一个。
- **队列**：每任务同时最多 1 个自动验证（`webapi_auto_verify_runs.status=started`）；不同任务不设全局上限。发起走与计划验证相同的服务端路径 `startVerificationSession`：确定性验证 ID（UUIDv5(task,finding,revision)）认领修订 → 与人工验证逐字相同的首条消息 → `startPinnedSession`。自动验证会话与人工验证同规则（仅本会话新 HTTP 证据、同任务出口记录），不改变判读语义。
- **失败/中止**：发起失败、会话结束无判读（`no_result`）、会话已不运行且超过 2 分钟（`interrupted`）、任务删除/归档或关闭开关（`canceled`）都收尾在 `webapi_auto_verify_runs`；`failed` 不再自动重试（人工仍可发起）。任务删除随任务清理两表；归档只阻止发起与收尾，不强制中断已开始的会话。
- **候选视图**：`GET …/findings/{fid}`（及验证详情的 `source`）新增 `auto_verify:{enabled,state,error_kind,run_id,verification_id,started_at,ended_at}` 与 `severity_effective`/`severity_source`；列表接口不变。

## 生效等级（R-AV）

`effectiveSeverity(human, suggested)`（`webapi/triage.go`）：人工处置 `severity` 非空 → `human`；否则该漏洞最新可用验证的 `suggested_severity`（仅 supported 且有等级）→ `ai`；都没有 → `none`。`/vulns`、资产漏洞、`severity=` 筛选与 `counts.by_severity`、总览计数/逾期/未定级、推送标题都按生效等级；原 `suggested_severity` 字段保留。处置视图新增 `severity_effective`/`severity_source`，`PUT triage` 传空串清除人工等级并回落 AI（审计记来源变化）。SLA 默认期限也按生效等级计算（人工与 AI 一致对待）。

## 两表与已知旧结构

新增`webapi_verifications`、`webapi_verification_results`。`PrepareVerificationSchema`在宿主能力装配前运行：空库交原生建完整结构；完整新结构沿原生校验；已知旧core＋四业务表经原生校验后，在一个事务内只新增两表和索引。未知或半成结构拒绝，不DROP/ALTER旧表、不补造历史行。随后仍保留原生完整结构校验；没有新增通用迁移框架或上游schema补丁。

**启动新Hub指向已知旧库会执行这次加表。** 已先通过临时库和隔离副本检查，随后于2026-11-15在用户明确批准、原Hub正常退出并保存恢复副本后，应用到当前预览库；原任务/HTTP/候选及修订逐行保全，新验证表为空。其他旧库的升级/切换仍须单独按实际范围安排，不能把构建成功当作已升级。构建仍须使用包含事件锁修补的[`cyber-go-overlay.py`](../scripts/cyber-go-overlay.py)，见[运行说明](RUNNING.md)。

## 已验与未验

仅`^TestWebAPIVerification`三个临时库专项最终通过（0.128s）：固定来源/提交回放与冲突、HTTP归属与候选写保护、同时间分页、跨session调用冲突零新增发送、三种判读实际保存、伪造/跨session/原候选证据拒绝、HTTP500有效证据、截断限制、不可变结果，以及已知旧结构少量合成行保全/未知或半成结构拒绝。Hub独立编译通过。

未实际构造unknown/claimed资格矩阵；未跑旧suite或全仓。随后真实宿主新API鉴权与隔离前端的保存/失联核对/Open/Run失败/重开返回/窄屏路径已验证，原预览也已按授权完成本地加表与只读展示。真实模型完整验证链、非空判读浏览器链、完整恢复/研究质量及全工具出口仍未验。没有真实模型/目标重跑、公开部署或commit/push。

## 会话归属批量查询

`POST /api/webapi/session-kinds`，体 `{"session_ids":[...]}`（1–500 个，去重；空数组、超过 500 或未知字段 400）。响应 `{"items":{session_id: Item}}`，只含能识别的会话。
Item 字段：`kind`（task/verification/report/retest）、`task_id`、`task_session_id`（任务 `initial_session_id`）、`task_objective`、`number`、`title`、`created_at`（该业务记录时间）。
- task：number 空，title=objective；verification/retest：number/title 取固定候选修订（`source_revision_id`），与 by-session 接口 `source` 一致；report：number 空，title=最新草稿标题（无草稿为空）。
- 每类一次 `IN (...)` 批量查询（共 4–5 条 SQL），供前端侧栏会话归组，替代每会话最多 4 次 by-session 反查。只读，不改任何已有接口行为。

## 证据图片

服务端把已保存的 traffic.Flow（`webapi_requests.flow_pb` 与 B2 `webapi_egress_flows.flow_pb`）确定性渲染成 Burp 风格请求/响应 PNG，供推送与报告使用；不经模型，不改原件。

- `GET /api/webapi/tasks/{id}/evidence/{evidence_id}/image.png?mark=&mark=&max_lines=&mask=`、`GET /api/webapi/tasks/{id}/egress/{flow_id}/image.png`（同参数），原生鉴权内。200 为 `image/png`，`Cache-Control: private, max-age=300`；记录不存在或不属于该任务 404，参数非法 400，Flow 无法解码 422，错误体 `{error}`。
- 证据接口另支持资产口令遮盖：详情/列表显式 `mask=1` 返回占位符与 `masked_secrets`（详情省略 `flow_protobuf_base64`），证据图片缺省/`mask=1` 在敏感头遮盖前也替换 URL、正文等处的全部非空资产 secret，`mask=0` 不变，具体见 [AUTHZ.md“存证与遮盖”](AUTHZ.md#2-存证与遮盖含模型可见文本)（不改变出口记录图片）。
- 参数：`mark` 最多 5 个、每个最多 100 字、单行（空值忽略）：含该子串的行浅黄底、子串加粗橙色；`max_lines` 10–200，默认 60，按折行后的显示行计；`mask` 默认 1，`0`/`false` 关闭。
- 版式：宽 1200，页眉 `METHOD URL` 与右侧 `证据 <id>`（出口记录为 `出口记录 <id>`），左 Request / 右 Response 两栏，gomono 13px、行高 18、灰色行号（续行无行号），请求行与状态行浅黄底；页脚 `wscyber · 证据 <id> · <created_at UTC>` 加截断/遮盖/缺字说明。
- 如实：超出行数写“… 其余 N 行未显示”（逻辑行，含被截一半的那行）；`capture_truncated` 时响应栏写“原件已截断（仅保存前 X 字节）”，出口记录 `preview_truncated` 时按侧写“仅保存前 X 字节，共 Y 字节”；`webapi_requests.preview_truncated` 只涉及工具文本预览，Flow 原件未截断，不标。无响应写“（无响应：<状态 · 原因>）”，`sent=false` 写“（未发送：<原因>）”；含 NUL 或非 UTF-8 字节超过 10% 的 body 写“（二进制内容 N 字节，未渲染）”。JSON 不重排。响应协议版本 Flow 未保存，状态行沿用请求协议（缺省 HTTP/1.1）。
- 遮盖只作用于图片：`Authorization`、`Proxy-Authorization`、`Cookie`、`Set-Cookie`、`X-Api-Key`、`X-Auth-Token` 的值保留前 6 字符（值不足 12 字符时最多保留一半）+ `…（已遮盖）`，页脚“已遮盖敏感头”；`mask=0` 且存在敏感头时页脚“敏感头未遮盖”。
- 字体：gomono/gomonobold 内嵌；非 ASCII 逐字形回退到首个存在的系统字体（`WSCYBER_EVIDENCE_FONT` → Droid Sans Fallback → Noto Sans CJK → 文泉驿微米黑），宽字符占两格；都没有该字形时画方框并在页脚写“缺少可显示该字符的字体”。
- 包内 `renderEvidenceImage(flow, evidenceImageMeta, evidenceImageOptions)` 供推送直接调用；拆为 `layoutEvidenceLines`（行模型）与 `drawEvidenceLayout`（像素）。
- 验证：`^TestEvidenceImage` 定向测试（合成 example.test Flow）覆盖 JSON/中文/超长行/超行数/二进制/无响应/未发送/遮盖开关/mark/参数校验/缺字/API 404·400·422·200 与 Content-Type，PNG 可解码、宽 1200、两次渲染 sha256 相同、API 与包内函数字节相同。未在演示环境浏览器中查看。
