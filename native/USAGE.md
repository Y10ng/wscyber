# 用量 · 原生实现

2026-11-17 后端片（只读，不新增表/列）；2026-11-25 B-R3 增评估调用登记表 `webapi_eval_usage`；2026-11-27 B-R4 增上下文压缩调用登记表 `webapi_compact_usage`。仅临时库合成事件测试通过；前端、真实 Hub 数据未验。

`GET /api/webapi/usage?task_id=&from=YYYY-MM-DD&to=YYYY-MM-DD`（原生鉴权内）

- 数据源：`chat_aop_events.event_proto` 顶层 `Event_Usage`（上游 agent 每轮一条，轮内重试已合并）。`TurnEnded.Usage` 为轮累计，不计。损坏行计入 `skipped_events`，不进汇总。
- 会话归属：`webapi_tasks.initial_session_id`=research、`webapi_verifications`=verification、`webapi_reports`=report、`webapi_retests`=retest、`webapi_task_subsessions`=subagent。
- 子 Agent（M5a `oracle_explorer`）：Hub 不持久化子会话事件，其 `Event_Usage` 由节点侧事件流观察写入 `webapi_subsession_usage`（同字段，事件 id 去重），与 `chat_aop_events` 合并汇总，计入所属任务、角色 `subagent`；仅在模型节点与 Hub 同进程时有效，本项目两种节点均如此。
- 评估调用（B-R3，2026-11-25，表 `webapi_eval_usage`，迁移 0003，列同 `webapi_subsession_usage`）：持续探索（M3 Goal 模式）每轮由上游 `agent/evaluator` 直接调 Provider 判定，不发 `Event_Usage`。正式模型节点在 Provider 装配处包一层（`cmd/wscyber-hub/model_product.go` → `Capability.EvaluatorUsageProvider`，只拦 `ChatCompletion`，流式/可选接口透传），请求工具恰为上游 `verdict`（唯一工具，名与描述均为上游定义）即视为评估调用，其响应 `Usage` 登记一行（含失败重试的每次调用，只要响应带 usage）。归属：评估提示词构建时 `exploreTracker.claim` 认领到唯一研究会话后登记认领原文（目标、完成标准、执行轨迹、平台黑板段）；包装层在评估请求用户提示词中核对，**恰一条**认领全部命中才写 `session_id`=研究会话、`task_id`=该任务；零条/多条命中（非研究会话开 Goal、并发同标准同消息数等）仍登记，`session_id`/`task_id` 为空，只计全局（`by_task` 的 `task_id=""`），不猜归属。任务查询按 `task_id` 取数，`by_session` 中单独一行 `role="evaluator"`、`session_id`=研究会话（与研究会话的 Agent 轮分行，`finding_id/report_id` 为空），`calls` 为评估调用次数；任务列表 `total_tokens`、总览同口径计入。本机受控模型节点（脚本模型）不评估，也不包装。
- 上下文压缩（B-R4，2026-11-27，表 `webapi_compact_usage`，迁移 0006，列同 `webapi_eval_usage`）：上游 `agent/compact.go summarizeConversation` 直接调 Provider 生成摘要（自动压缩、Goal 评估判 `inherit_context=false` 后的压缩、`/compact` 命令三条路径），响应 usage 被丢弃、不发 `Event_Usage`。同一 Provider 包装（`EvaluatorUsageProvider`）识别压缩请求：**无工具、恰两条消息 system+user、user 文本以 `<conversation>\n` 开头且含 `</conversation>\n\n`**（上游把待压缩对话序列化进该标签再接压缩提示词；system 提示词可被扩展改写，不作判据），其响应 `Usage` 登记一行。归属：三条路径在调用前后都经会话事件流同步发 `Status compact_start` / `compact_end|compact_error`（带会话 id），本能力（审批扩展装配时）观察这两个事件维护“正在压缩的会话”；请求到达时**恰一个**会话在压缩才写 `session_id`=该会话、`task_id`=其所属任务（研究/验证/复测/子 Agent/报告会话均可映射），零个或多个（并发压缩）仍登记、`session_id`/`task_id` 为空，只计全局，不猜归属。任务查询 `by_session` 中单独一行 `role="compactor"`（前端显示“上下文压缩”，另片补），`calls` 为压缩调用次数；任务列表 `total_tokens`、总览同口径计入。评估登记只认 `verdict` 工具请求、压缩请求无工具，二者互斥；压缩调用没有 `Event_Usage`，不会与 Agent 轮重复。
- `task_id` 有值：只统计该任务会话，返回 `by_session[{session_id,role,finding_id,report_id,…U}]`（`role` 取 research/verification/report/retest/subagent/evaluator/compactor）；任务不存在 404。空/缺省：统计全部会话，返回 `by_task[{task_id,title,…U}]`，不属于任务的会话归 `task_id=""`；`title` 为 objective 首个非空行（≤120 字）。
- 日期按 Hub 进程本地时区（`timezone` 字段；`/etc/localtime` 场景从链接取 IANA 名），`from/to` 可选闭区间；格式非法或 from>to 400。
- U = `input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, calls`；total 缺失（0）时用 input+output；cache 取 `detail["cache_read"/"cache_write"]`；calls = Usage 事件数。
- 排序：`by_day` 升序；`by_model/by_task/by_session` 按 total 降序，同值按键升序。数组无数据时为 `[]`。
- 任务列表 `GET /task-list` 的每项 `total_tokens` 与同一任务 `/usage?task_id=`（不传日期过滤）的 `totals.total_tokens` 口径相同：共用会话映射与事件扫描，研究/验证/报告/复测读 `chat_aop_events`，子 Agent 只读 `webapi_subsession_usage`、评估调用只读 `webapi_eval_usage`、压缩调用只读 `webapi_compact_usage`，即使 Hub 有子会话事件也不重复计。损坏 proto、非法事件时间均跳过；total=0 时同样回退 input+output。列表按本页任务批量读取，不逐任务调用 Usage。独立请求之间若有新用量写入，数值可随之变化。
- 不做费用（上游无价格配置）。
- 未计入：recap 扩展、JEV（声明/编译/反射）模型调用均不发 `Event_Usage`；本机受控模型节点（脚本模型）不包装 Provider，其压缩调用也不登记；非 oracle_explorer 的子代理在平台准入即被拒绝，不产生用量。
