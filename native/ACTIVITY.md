# 任务活动流（B-A1 后端）

把任务时间线从逐条模型/工具事件改为**按业务语义的活动流**的只读聚合接口：一次读取 Oracle 事件、事实、候选、验证、复测、报告、研究会话模型最终文字回复与会话结束，按探索方向（lane）分组所需字段一并给出。只读：不改任何已有接口与表、无迁移、不摄取流量（不写黑板）。

代码：`native/webapi/activity.go`（读取、组装、HTTP），路由在 `capability.go`（与黑板路由同处），测试 `activity_http_test.go`（临时库合成数据）。前端类型：`native/ui/source-overlay/src/api.ts` 末尾 `WebApiActivityItem` / `WebApiActivityList` / `listWebApiActivity`。

## 接口

`GET /api/webapi/tasks/{id}/activity?limit=200&cursor=<opaque>`（原生鉴权内，租户身份/RLS 与其它读接口相同：`taskStore.read`）

- 任务不存在 404；任务 id 非法 400；错误体 `{error}`。
- `limit` 默认 200，1..500，超出 400（`limit须为1至500`）。
- 排序：`at` 倒序，同一时刻按 `id` 倒序（字符串比较），稳定确定。
- `cursor`：上页 `next_cursor`（不透明；非法 400 `cursor非法`），返回排在游标条目之后的条目；末页 `has_more=false`、`next_cursor=null`。
- `counts` 是整个任务（不随分页变化）的计数。

```jsonc
{ "task_id": "…", "items": [ActivityItem], "has_more": false, "next_cursor": null,
  "counts": { "total": 0,
              "by_kind": {"oracle":0,"fact":0,"finding":0,"verification":0,"retest":0,"report":0,"reasoning":0,"session":0},
              "by_lane": {"main":0,"authz":0,"authn":0,"injection":0,"ssrf":0,"file":0,"logic":0,"info_disclosure":0,"config":0,"other":0},
              "findings_by_severity": {"critical":0,"high":0,"medium":0,"low":0,"info":0,"unrated":0} } }
```

`findings_by_severity` 按**候选**计（每个候选一次，取其 `severity`，空为 `unrated`），不是按条目计。

### ActivityItem

```jsonc
{ "id": "oracle:<oracle_id>:<n>",            // 稳定、全局唯一，格式见下表
  "kind": "oracle|fact|finding|verification|retest|report|reasoning|session",
  "at": "RFC3339Nano",                         // UTC
  "ended_at": "RFC3339Nano|null",              // 仅 verification / retest / report 在有结论/草稿时给出
  "lane": "main|<oracle category>",
  "status": "…",                               // 各 kind 枚举见下表
  "title": "…", "summary": "…", "summary_truncated": false,
  "severity": "critical|high|medium|low|info|",
  "oracle_number": "O-001|", "category": "authz|…|",
  "refs": { "session_id": "", "finding_id": "", "finding_number": "", "verification_id": "", "retest_id": "",
            "report_id": "", "oracle_id": "", "fact_id": "", "evidence_ids": [] } }
```

- `title` ≤160 字符、`summary` ≤800 字符（按 rune，先去首尾空白；超出时截到上限并以 `…` 结尾）。`summary_truncated` 表示 summary 被截断；title 截断不另标。
- `lane`：Oracle 条目与子 Agent 会话条目为对应 Oracle 的 `category`（`authz|authn|injection|ssrf|file|logic|info_disclosure|config|other`）；其余一律 `main`。`oracle_number` / `category` 只在这两类条目上非空。
- `refs.evidence_ids` 恒为数组（无则 `[]`）；未用到的 refs 字段为空串。
- 来源行时间无法解析（非 RFC3339）时跳过该条，不计数。

| kind | id | 来源 / 一条代表 | at / ended_at | status 枚举 | title / summary | 其它 |
|---|---|---|---|---|---|---|
| `oracle` | `oracle:<oracle_id>:<n>`（n＝该 Oracle 第 n 个事件，从 1 起，按 `at, id` 升序） | `webapi_board_oracle_events` 每次状态变化（含创建） | 事件 `at` / null | 变化后的状态：`open\|in_progress\|holds\|refuted\|blocked\|dropped` | 问题 / 事件 summary；**产生当前结论的那次完成事件**（holds/refuted/blocked 且为该 Oracle 最后一个事件）用完整 `result_summary` | lane=category；refs：`oracle_id`、事件 `session_id`；上述完成事件另带结论 `evidence_ids` 与关联候选 `finding_id/finding_number` |
| `fact` | `fact:<fact_id>`；撤回另加 `fact:<fact_id>:retracted` | `webapi_board_facts` 每条创建；已撤回的再加一条 | 创建 `created_at`；撤回条为 `updated_at`（撤回时刻）/ null | `confirmed\|inferred`（创建条＝confidence）；`retracted`（撤回条） | subject / statement | refs：`fact_id`、`session_id`、`evidence_ids` |
| `finding` | `finding:<finding_id>` | 候选创建 | 候选 `created_at` / null | 候选现状态（现有存储仅 `candidate`） | 当前修订标题 / 当前修订描述 | `severity`＝建议等级：该候选最新一条（按结果时间）带建议等级的 `supported` 验证的 `suggested_severity`（与漏洞 K1 同口径），无为空串；refs：`finding_id`、`finding_number`、当前修订 `evidence_ids` |
| `verification` | `verification:<verification_id>` | 每次独立验证 | 发起 `created_at` / 判读保存时间（无判读 null） | `running`（尚无判读）\|`supported\|counterevidence\|inconclusive` | 固定修订的候选标题 / 判读 `summary` | `severity`＝本次判读 `suggested_severity`（仅 supported 可能有）；refs：`session_id`、`finding_id`、`finding_number`、`verification_id`、判读 `evidence_ids` |
| `retest` | `retest:<retest_id>` | 每次复测 | 发起 / 结论保存时间（无结论 null） | `running`\|`reproducible\|fixed_in_scope\|inconclusive` | 固定修订的候选标题 / 结论 `summary` | refs：`session_id`、`finding_id`、`finding_number`、`retest_id`、结论 `evidence_ids` |
| `report` | `report:<report_id>` | 每份报告 | 创建 / 草稿保存时间（无草稿 null） | `running`（`has_draft=false`）\|`drafted`（`has_draft=true`） | 草稿标题（无草稿为空串）/ 草稿概述首段（首个非空段落，以空行分段） | refs：`session_id`、`report_id` |
| `reasoning` | `reasoning:<session_id>:<turn_id>:<round>` | 研究会话 `chat_aop_events` 中每个 turn（Goal 模式按轮）模型的**最终文字回复** | 该回复消息事件时间 / null | `completed\|error\|interrupted` | 首行 / 全文 | lane=main；refs：`session_id` |
| `session` | Hub 会话 `session:<session_id>:<turn_id>`；子 Agent `session:<session_id>` | 研究、验证、复测、报告会话的每次 `TurnEnded`（运行结束）；子 Agent 会话结束（`webapi_task_subsessions` 已结束行） | 结束时刻 / null | 上游 `stop_reason` 原值：`completed\|terminated\|stopped\|budget\|error\|canceled`；子 Agent 另有 `interrupted`（Hub 重启遗留） | 会话类型名（`研究会话`/`子 Agent 会话`/`独立验证会话`/`复测会话`/`报告会话`）/ 错误信息（无为空串） | 子 Agent lane=其 Oracle category，带 `oracle_id/oracle_number/category`；验证/复测会话带 `verification_id\|retest_id`、`finding_id`、`finding_number`；报告会话带 `report_id` |

### reasoning 的识别

- 会话→任务映射与用量相同（`usageSessionsTx`：研究 > 验证 > 报告 > 复测 > 子 Agent）。只有 `research` 角色会话产出 reasoning；子 Agent 转录 Hub 不持久化（见 `SUBAGENT.md`），不做。
- 按 `chat_aop_events` 的 `(session_id, cursor)` 顺序扫描，只顶层解码 `message`/`turn_ended`/`status` 负载（工具结果等只跳过）。
- 一“轮”的最终文字回复 = 该轮**最后一条 `role=assistant` 消息**的文字部分（上游 `provider.MessageText`：只拼 Text 部分，**不含思维链、工具调用参数、工具结果**）；最后一条 assistant 消息没有文字则该轮不出条目。
- 轮的边界：持久化的 `eval_end` 状态事件（持续探索 Goal 模式多轮共用一个 turn_id，每轮评估结束分一轮，status=`completed`），以及 `TurnEnded`（status：`completed`/`terminated`/`stopped`→`completed`，`error`→`error`，其它 `budget`/`canceled` 及未知值→`interrupted`）。`round` 在 turn 内从 1 计。
- 没有 `TurnEnded` 的 turn：若之后会话已有新 turn → 该 turn 最后一轮记 `interrupted`；若是会话最后一个 turn（仍在进行）→ 当前轮尚无最终回复，不出条目。
- 同一 turn 只取第一个 `TurnEnded`。

## 遮盖口径

与现有 board / findings / verification / retest / reports 读接口一致：返回这些接口已返回的原文字段（摘要化、截断），不额外暴露请求/响应原文；口令占位符（`{{cred:…}}`）保持原样，不做解引用。reasoning 只含研究会话事件流（原生会话接口已可读）中的模型文字部分。

## 已知边界

- 每次请求整任务读取再排序分页（研究会话事件全量扫描，与用量统计同量级）；未加索引、无缓存。
- 验证/复测会话结束但未保存结论时，条目仍为 `running`（同时会有对应 `session` 结束条目可见）。
