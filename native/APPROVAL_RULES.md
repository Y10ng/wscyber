# 审批规则、审批中心与模型判断（AP）

2026-11-27 用户提出：审批条例要能自己设置、审批记录要有专门地方看、JEV 模型审批归入审批模块，三者协调，用起来顺手。用户已定：分两期；JEV 用公司内部部署（接口地址/模型/密钥可配，同 LLM 配置一样自管）；无人值守任务遇到需人工的操作直接拒绝并记录，配置了推送就推送。

**同日用户补充（定调）：审批拦截是可选能力，默认不开；开了也不能“什么都拦”。** 大多数任务跑在测试环境，要求没那么高。所以：任务/资产默认审批档位为 `off`；`high_risk` 只拦硬规则（确定的破坏性操作），关键词类软规则默认停用（用户可在规则页启用，AP2 起交给模型判断）；`all` 是用户显式选择的“全部人工”，界面上如实说明它会拦下大部分写操作与终端命令。被拒的调用只是不执行，Agent 收到原因后继续，不终止本轮。

本文是 AP1（规则 + 审批中心 + 从审批学规则 + 无人值守拒绝）与 AP2（模型判断）的契约。现有范围（scope）、审批挂起/记录（`POLICY.md`）机制不变，本文在其上替换“需不需要审批”的判定。

## 1. 一次工具调用怎么判

每个受控调用（`webapi_http`、`bash`〔含 playwright/katana〕、`write`，以及共用判定的越权对比变体、一键重放）按固定顺序，前一层能定就不往后：

```
① 范围      scope=origins 越界 → 拒绝（不变，任何规则/模型都不能推翻）
② 规则      自定义规则层 → 内置规则层 → 档位默认，得到：拒绝 / 人工 / 模型(AP2) / 放行
③ 模型判断  只处理“模型”结果（AP2）：放行 / 转人工 / 拒绝
④ 人工      挂起等人批（不变）；无人值守任务不挂起，直接拒绝并记录、推送
```

### 1.1 规则层（AP1 核心）

1. **自定义规则层**（全局 + 本任务所属资产 + 本任务三个范围的规则合在一起）：命中的规则里取最严格：拒绝 > 人工 > 模型 > 放行。只要自定义层有命中就以它为准，**不再看内置与档位**（用户写的放行可以覆盖内置规则与“全部人工”档）。
2. **内置规则层**（现有 `policy.go` 与 `command_rules.go` 的各条规则，每条有稳定 id，可全局逐条停用）：命中 → 人工（AP2 起：软规则命中 → 模型）。
3. **档位默认**：`all` 时非只读 HTTP / 全部终端 / 文件写入 → 人工（AP2 起 → 模型）；否则放行。

档位 `off`：跳过内置层与档位默认，**自定义规则仍生效**（用户自己写的拒绝/人工规则一直有效）。`high_risk`、`all` 照上。

### 1.2 终端命令按“调用”逐条判

一条命令可能含多个调用（`a; b`、管道、`sh -c`、`find -exec`、sudo/env/xargs 包装等，沿用现有解析）。对**每个调用**分别走 1.1 得到结果，整条命令取最严格。所以“放行 curl”的规则不会连带放行同一行里的 `rm -rf`。
重定向写块设备、动态展开等内置判定也按所在调用计。正则条件同样**按调用**匹配该调用自身的命令文本（含包装命令，如 `sudo rm -rf x`；`sh -c`/eval/tmux 携带的命令与 `find -exec` 子命令各自是独立调用）；**放行规则的正则须匹配整个调用文本**（隐式 `^…$`），拒绝/人工规则的正则为包含匹配。所以放行 `curl .*` 只放行 curl 调用，不放行 `curl a; rm -rf x` 里的 rm。

## 2. 规则

### 2.1 自定义规则

| 字段 | 说明 |
|---|---|
| `id` | `ar_…` |
| `name` | 必填，≤80 字 |
| `enabled` | 默认 true |
| `scope` | `global` / `asset` / `task`；`scope_id` 为资产/任务 id（global 为 `""`）。资产规则作用于该资产发起的全部任务（`webapi_asset_tasks`） |
| `tool` | `http` / `command` / `write` |
| `action` | `allow` / `review` / `deny`（AP2 加 `judge`＝交给模型） |
| `match` | 见下；条件之间为“且”，空条件＝任意；至少一个条件非空 |
| `note` | 可选备注 |
| `source` | `manual` / `approval`（从审批生成，带 `source_approval_id`） |

`match` 按工具：
- **http**：`methods`（列表，大写）、`host`（通配，`*` 任意字符，不分大小写；带 `:端口` 时比较 host:port）、`path`（通配：`*` 一段内任意字符，`**` 跨段；匹配解码后的路径，不含查询）、`contains`（列表，全部出现；不分大小写，在“路径?查询 + 正文”中找）、`regex`（高级，RE2，对 `方法 URL\n\n正文` 匹配）。
- **command**：`programs`（列表，按调用的实际程序名，即去掉包装与路径后的 basename）、`args_contains`（列表，全部出现在该调用参数中，子串匹配）、`regex`（高级，按调用文本匹配，见 1.2）。
- **write**：`path`（通配，同 http.path 规则，匹配写入的文件路径）。

校验：正则可编译、≤1000 字；各列表 ≤20 项、每项 ≤200 字；scope_id 存在；不合法 400 `{error}`。

### 2.2 内置规则

把现有规则拆成带 id 的条目（名称沿用现有原因文案），分两类：
- **硬**（AP2 后仍直接人工，模型不能降级）：`cmd.rm`、`cmd.mkfs`、`cmd.dd_device`、`cmd.redirect_blockdev`、`cmd.shutdown`、`cmd.sql_destructive`、`cmd.find_delete`、`http.delete_method`。
- **软**（AP2 起交给模型；没开模型时同硬）：`http.destructive_signal`（路径/查询/方法覆盖头/正文的关键词信号）、`cmd.curl_destructive`、`cmd.playwright_destructive`、`cmd.katana_active`、`cmd.dynamic`（动态展开无法静态核对）、`cmd.nested_depth`（嵌套过深）。
- 档位默认也给 id：`level.all.http_write`、`level.all.command`、`level.all.write`（软）。

内置规则只能全局停用/启用（不改内容）；停用后该条不再命中。**默认状态按类别：硬规则默认启用，软规则默认停用**（无状态行＝默认值；列表返回 `enabled` 与 `default_enabled`）。

### 2.3 判定结果与记录

判定函数返回 `{outcome: allow|review|deny|judge, source: user|builtin|level|none, rule_id, rule_name, reason}`；命令另带每个调用的结果。原因文案对模型与审批卡都可读，如“自定义规则「禁止删除订单」（全局）”“内置规则「递归/强制删除（rm -r / -f）」”。

**拦截记录**（新表，见 §5）：凡结果不是“无任何命中的放行”，都记一行：规则拒绝、人工（关联审批记录）、无人值守拒绝、**自定义放行覆盖了内置/档位**（记下“本来会怎样”）、AP2 的模型判断。普通未命中放行不记。规则命中次数与最近命中时间由本表统计。

## 3. 无人值守

**无人值守任务**＝计划任务（`webapi_schedule_runs.task_id` 指向的任务）及其后续验证/复测会话。任务视图加 `unattended: bool`。
需人工时：不挂起、不等 10 分钟；工具不执行（`webapi_http` 记未发送 `review_denied`，原因写明），告诉 Agent：“无人值守任务中该操作需人工审批，已拒绝、未执行；请换不需要该操作的方式继续，无法绕开就在结论里说明需人工复核。”记拦截记录（`decided_by=unattended`）、审计 `approval.auto_reject`（system），并登记运营通知 `approval_auto_rejected`（复用“审批通知”开关 `notify_approval`；内容：任务、操作摘要、原因、平台审批记录链接 `/?page=approvals&tab=log`）。

## 4. 从审批学规则 + 拒绝说明

- 待审批卡三个主动作：**拒绝…**（可填说明）、**批准**、**批准并添加放行规则**；拒绝弹出处可选“拒绝并添加拒绝规则”。添加规则＝先完成审批，再打开规则编辑抽屉，预填由该次调用生成的草稿，用户改完保存。
- 草稿 `GET /api/webapi/approvals/{id}/rule-draft?action=allow|deny|review`（也可用于拦截记录 `GET /api/webapi/gate-decisions/{id}/rule-draft`）：范围默认本任务；http：方法 + host + 路径（纯数字、UUID、≥16 位十六进制、长 base64 段替换为 `*`），去查询；command：实际程序 + 路径类参数的父目录（如 `rm -rf /tmp/work/build` → programs `[rm]`、args_contains `[/tmp/work/]`）；write：父目录 `/**`；名称如“放行 DELETE /api/cart/items/*”。摘要缺失（读账号失败未保存）时 422。
- 人工决定改用 `POST /api/webapi/approvals/{id}/resolve` `{approve: bool, note?: string ≤500}`（原生鉴权，只对 `actionable` 的审批有效，否则 409）；拒绝说明回传给 Agent（附在拒绝文案里）并存档，在审批记录中显示。原 guardrail Resolve 协议继续可用（无说明）。

## 5. 数据（迁移 0008，只补表）

- `webapi_approval_rules`（自定义规则；`match_json`）。
- `webapi_approval_builtin_state(rule_id PK, enabled, updated_at)`：无行＝启用。
- `webapi_gate_decisions(id gd_…, task_id, session_id, parent_session_id, turn_id, call_id, tool, summary, outcome allow|review|deny, decided_by user_rule|builtin|level|unattended|model, rule_id, rule_name, would_be, reason, approval_id, model_json, created_at)`；摘要与原因同审批记录的遮盖规则（资产口令回替 + RedactText），不存请求头/正文。索引 `(task_id, created_at DESC)`、`(rule_id, created_at DESC)`、`(created_at DESC)`。
- `webapi_approval_notes(approval_id PK, note, created_at)`：拒绝/批准说明。
- 租户：规则与内置开关为全局表（`DEFAULT wscyber_require_tenant()`，同 0004 代理表）；拦截记录与说明同审批记录的租户写法。RLS 策略同基线（P5 才启用）。

## 6. 接口（原生鉴权，错误体 `{error}`）

- `GET /api/webapi/approval-rules?scope=&scope_id=&tool=` → `{items:[RuleView], builtins:[{id, name, tool, class:hard|soft, enabled, description}]}`；`RuleView`＝字段 + `hits`（拦截记录计数）+ `last_hit_at` + `scope_label`（资产/任务名）。不传 scope＝全部。
- `POST /api/webapi/approval-rules`（创建）、`PUT /api/webapi/approval-rules/{id}`（整份覆盖）、`DELETE /api/webapi/approval-rules/{id}`；审计 `approval_rule.create|update|delete`（detail 含规则内容前后）。
- `PUT /api/webapi/approval-builtins/{rule_id}` `{enabled}`；审计 `approval_rule.builtin`。
- `POST /api/webapi/approval-rules/test` `{tool, input, task_id?, approval?, draft_rule?}`：`input` 为 http 原始请求文本（同 Repeater 解析，可仅写 `方法 URL`）/ 命令 / 路径；`task_id` 给出时按该任务的范围、档位、全部规则层判，不给按全局规则 + `approval`（缺省 off，同任务默认）；`draft_rule` 为未保存的规则（编辑中预览，按 id 替换同 id 规则或作为新增）。返回 `{outcome, final_text, unattended, steps:[{layer: scope|user|builtin|level|model|human, result, rule_id?, rule_name?, text}], invocations?:[{text, outcome, rule_name}]}`。不执行任何东西、不写记录。
- `GET /api/webapi/gate-decisions?task_id=&tool=&outcome=&decided_by=&status=&q=&limit=&cursor=` → `{items:[{…行字段, approval: ApprovalView|null, note}], has_more, next_cursor}`；`status` 是“最终结果”筛选：`pending|approved|rejected|expired|canceled|rule_allowed|rule_denied|auto_rejected|model_allowed|model_denied`。
- `GET /api/webapi/approvals?…` 不变；`ApprovalView` 加 `gate_decision_id`、`rule_name`、`note`。
- 任务视图加 `unattended`；任务策略视图加 `rule_counts:{global, asset, task}`。

## 7. 界面（AP1）

主菜单运营组在“漏洞”后加 **审批**（盾牌勾图标，待审批数琥珀徽标）。页面三个页签：

1. **待审批（N）**：卡片列表，每张：工具徽标 + 操作摘要（等宽，可全选）、任务名 · 会话类型 · 时间、命中依据（规则名，可点到规则）、剩余时间倒计时；按钮 拒绝… / 批准 / 批准并添加放行规则、打开会话。无人值守自动拒绝的不在这里（在记录）。空态一句“没有等待审批的操作”。
2. **审批记录**：表格 时间 | 工具 | 操作摘要 | 任务 | 结果徽标 | 决定方（人工/规则/内置/无人值守/超时/模型）| 依据；筛选 结果、决定方、工具、任务、搜索；点行右侧抽屉：完整摘要、判定路径、说明、关联规则、“以此生成规则”“打开会话”。
3. **规则**：顶部一行说明判定顺序（范围 → 自定义 → 内置 → 档位 → 人工）与 [新建规则] [试一试]；范围筛选 全部/全局/某资产/某任务；自定义规则表（启用开关 | 名称 | 工具 | 条件摘要 | 动作徽标 放行绿/人工琥珀/拒绝红 | 范围 | 命中 N · 最近）；内置规则分组（HTTP / 终端）可折叠，每条名称、硬/软、说明、启用开关。
   - 规则编辑抽屉（右侧 ~480px）：名称、范围、工具分段、按工具的条件字段（列表用标签输入）、高级（正则）、动作三选卡、备注；底部“试一试”内联：输入一条请求/命令即时显示该草稿下的结果。
   - 试一试抽屉：工具分段、输入框、任务（可选）、档位；结果卡＝最终结果大徽标 + 判定路径逐步 + 命令逐调用结果。
- 任务策略弹窗审批档位下一行：“审批规则：全局 N · 资产 N · 本任务 N　管理 →”（跳审批页规则页签并筛到本任务）；档位 `off` 文案改“关（自定义规则仍生效）”；无人值守任务显示“无人值守：需人工审批的操作直接拒绝”。
- 任务工作区内待审批卡与侧栏待审批弹层复用同一卡片组件（含三个动作）。
- 集成页运营通知“待审批”开关文案改为“审批通知（待审批、无人值守自动拒绝）”。

## 8. AP2 模型判断（第二期，先定方向）

- **连接**：设置“模型”页新增“判断模型（JEV）”区：启用、接口地址（公司内部 JEV 的 systemone 地址）、模型名、密钥（密码字段，已存不回显）、超时、测试连接。平台自存（新表 + `secretBox` 加密），不走上游 guardrail 扩展配置、不重载节点；复用上游 `agent/provider/jev` 客户端（设置 `Client.Endpoint`），不启用上游 guardrail 扩展。
- **策略**（审批页规则页签顶部“模型判断”卡）：开关（未配置连接时禁用并指向“模型”页）、严格程度 宽松/标准/严格、模型不可用时 转人工/拒绝（无人值守一律拒绝）。
- **交给模型的**：软内置规则命中、档位默认、自定义 `judge` 规则。硬内置与自定义 `review`/`deny` 不经模型。
- **输入**：工具名与参数（经 `SanitizeCall` + 资产口令回替）、任务授权 origins/范围、资产禁止行为、命中的规则；参数与目标数据标注为不可信。**输出**：record→放行、review→人工（无人值守→拒绝）、block→拒绝；理由、模型、策略版本写入拦截记录 `model_json`；token 计入用量（新角色 `judge`）。
- 界面：内置规则显示硬/软说明“软规则命中后交给模型判断”；规则动作加“交给模型”；记录里决定方“模型”并显示理由。

## 9. AP1 实现说明（后端，2026-11-27）

代码：`webapi/approval_rules.go`（规则模型、匹配、统一判定 `gateRules.decide`、加载）、`webapi/command_rules.go`（按调用拆分 `commandInvocations`）、`webapi/gate_decisions.go`（拦截记录、无人值守拒绝、resolve、拦截记录列表、`approval_auto_rejected` 通知）、`webapi/approval_rules_http.go`（规则/内置/试一试/草稿接口、规则计数）。迁移 `0008_approval_rules`。

实现中的细化（不改变上文语义）：
- **programs 匹配**：放行规则只认调用的实际程序（跳过 sudo/env/xargs/timeout 等包装及其选项值、`timeout` 时长等固定位置参数）；拒绝/人工规则另核对包装链上每个可能的起点（与内置规则同样保守）。`args_contains` 在实际程序之后的参数里做子串匹配（区分大小写）。
- **命令正则按调用文本匹配**（2026-11-28 主会话纠正）：对 `cmdInvocation.Text` 匹配——简单命令取其原文（保留引号与包装命令、赋值前缀，如 `sudo rm -rf x`、`curl -H "X-A: 1" a`），`sh -c`/eval/tmux 携带的命令解析出的内层调用为其自身文本，`find -exec` 子命令为其词以空格连接（如 `rm -rf {}`）；调用文本为空时退回整条命令。放行隐式 `^…$`（对该调用文本），拒绝/人工为包含匹配；与 programs/args_contains 一样按调用判，放行 `curl .*` 不连带放行同一行的 rm。草稿生成从不产生正则。
- **command.before 兜底**（只有注册命令经过）：同一判定但不看档位默认；自定义拒绝即使已获批也拒绝。
- **档位默认** `level.*` 不在内置规则清单里、不能单独停用（`PUT /approval-builtins/level.*` 400，改任务档位）。
- **读规则失败**按“需人工”（`decided_by=builtin`、`rule_name=读取审批规则失败`）；无人值守任务同样直接拒绝。核对“是否无人值守”本身读失败时按有人值守挂起（不执行、等人决定）。
- **拦截记录**：`tool` 为实际工具名 `webapi_http`/`bash`/`write`；无人值守拒绝记 `outcome=deny, decided_by=unattended, would_be=review`；人工那行在挂起时与 pending 审批行同一事务写入（`approval_id` 关联）。越权对比变体与一键重放走同一判定（规则拒绝记 `denied` 证据），但不写拦截记录；command.before 兜底也不写。`status=pending` 包含关联审批尚未落库的人工行。
- **试一试**：`outcome` 是最终效果（无人值守任务的“需人工”为 `deny`，`steps` 末尾 `human: auto_rejected`）；给 `task_id` 时草稿规则只在其范围作用于该任务时参与，不给任务时草稿总参与；http 输入须为绝对 URL（`方法 URL` 一行即可，可接请求头与正文）。`steps[].result` 取 `pass|allow|review|deny|none|skipped|pending|auto_rejected`。
- **规则草稿**响应 `{draft:{name, enabled, scope, scope_id, tool, action, match, note, source:"approval", source_approval_id}}`，可直接作为 `POST /approval-rules` 请求体；拦截记录草稿的 `source_approval_id` 为关联审批 id（无则拦截记录 id）。长 base64 段＝≥24 字、字母数字混合；资产账号占位符段也泛化为 `*`。`action` 省略为 allow。
- **resolve** 响应 `{approval: ApprovalView, approve, note}`（短暂等待终态落库，通常已是 approved/rejected）；说明与终态同一事务存 `webapi_approval_notes`，拒绝说明以“审批说明：…”附在返回给 Agent 的拒绝文案末尾。
- **默认值（同日用户定调）**：`defaultTaskPolicy`（无策略行的任务）、资产缺省档位、从资产发起任务的继承值、试一试不给任务时的缺省档位都是 `off`；已有策略行的任务不改。内置规则无状态行＝按类别默认（`builtinRule.defaultEnabled`：hard 启用、soft 停用），判定的停用集合＝显式停用 ∪ 无状态行的软规则（`disabledBuiltins`）；`PUT /approval-builtins/{rule_id}` 总是写显式行，列表 `builtins[]` 带 `enabled`（生效值）与 `default_enabled`，审计 `from` 取生效值。无需迁移。
- **发送前复核不锁轮**（纠正 3）：`webapi_http` 的 `Execute` 发送前复核得“需人工”而本调用未获批（tool.before 之后规则刚变更、读规则失败、或无审批扩展的装配）时记不阻断的 `denied`（`sent=false`，原因 `reviewRecheckDenied` 并附命中依据），不再记 `review_required`；tool.before 已挂起并获批的照常发送。越权对比变体（`review_required` 只在对比结果里、不写证据）与一键重放（409）不变。
- **RuleView.match** 按工具给出全部条件键（空列表/空串＝不限）；`rule_counts` 只计启用的规则。
