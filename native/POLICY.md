# 测试策略与危险操作审批（B1）

策略按任务保存，只由人经鉴权 API 设置：`PUT /api/webapi/tasks/{id}/policy` `{"scope","approval"}`（枚举校验，写 `webapi_task_policies` 当前值 + `webapi_task_policy_events` 变更记录，保存即生效，影响之后的调用）。`GET /api/webapi/tasks/{id}`、`GET /api/webapi/tasks?session_id=`、任务 PUT 响应带 `policy:{scope,approval,is_default,updated_at}`。无记录（旧任务）＝默认 `origins + off`，`is_default=true`（2026-11-27 用户定调：审批拦截是可选能力，默认不开；此前无记录任务按 high_risk，已有策略行的任务不变）；会话按现有映射（首会话/验证/复测/子 Agent 会话）找任务，映射不到按默认。模型、目标响应、资料、工具参数都没有改策略的途径。

- `scope`：`origins`（默认，`webapi_http` 只发授权 origins，越界记 `denied`）| `unrestricted`（任意 http/https，仍完整记证据）。同一 scope 也决定终端、浏览器（`playwright`）与爬虫（`katana`）的出口：`origins` 时经代理的请求越界即拒绝，`unrestricted` 时只记录，见下文「全工具出口（B2）」。这是**代理强制**，不是系统级隔离。
- `approval`：`off`（默认）| `high_risk` | `all`。**“需不需要审批”的判定自 AP1 起按 `native/APPROVAL_RULES.md`**（范围 → 自定义规则〔全局 + 资产 + 任务，可放行/需人工/拒绝，用户放行可覆盖内置与档位〕→ 内置规则〔可全局逐条停用〕→ 档位默认 → 人工；无人值守的计划任务需人工时直接拒绝），代码 `webapi/approval_rules.go`。`off` 只跳过内置规则与档位默认，自定义规则仍生效。**AP2 起可选“模型判断”**（默认关，`webapi/judge.go`，契约 §8/§10）：开启且连接就绪时，已启用的软内置规则、`all` 档位默认与自定义“交给模型”规则的命中交给审批判断模型（放行 / 拒绝 / 转人工），硬规则与范围越界不经模型；关闭或未就绪时三者照旧需人工。下面是内置规则与档位默认的现状清单（括号内为稳定 id，硬/软见契约 §2.2）。**内置规则默认状态按类别：硬规则启用，软规则（`http.destructive_signal`、`cmd.curl_destructive`、`cmd.playwright_destructive`、`cmd.katana_active`、`cmd.dynamic`、`cmd.nested_depth`）默认停用**，可在规则页逐条启用；所以 `high_risk` 默认只拦确定的破坏性操作，普通 GET/POST、curl/nmap/python 等不进审批：
  - high_risk（内置规则）：`webapi_http` 的 DELETE（`http.delete_method`）、路径/查询/方法覆盖头/正文破坏性信号（`http.destructive_signal`，`policy.go`）；`bash` 命令按**调用**逐条核对 `webapi/command_rules.go` 规则表：rm -r/-f（`cmd.rm`）、mkfs/wipefs/shred/mkswap（`cmd.mkfs`）、dd of=/dev/…（`cmd.dd_device`）、重定向写块设备（`cmd.redirect_blockdev`）、shutdown/reboot/halt/poweroff/init 0|6/systemctl reboot…（`cmd.shutdown`）、SQL DROP/TRUNCATE/DELETE FROM（`cmd.sql_destructive`）、curl/wget DELETE 或破坏性信号（`cmd.curl_destructive`）、find -delete（`cmd.find_delete`）；`playwright` 动作类子命令（open/goto/click/fill/press/evaluate/set-extra-headers 等）参数命中破坏性信号（`cmd.playwright_destructive`）、`katana` 带 -headless/-hybrid/-aff/-al（`cmd.katana_active`）（详见 `native/BROWSER.md`）；穿透 sudo/env/xargs/timeout 等包装、find -exec、sh/bash -c、eval、tmux send-keys（嵌套超过 3 层 `cmd.nested_depth`）。命令名为动态展开、或破坏性/解释执行类程序（rm、dd、shred、wipefs、mkswap、mkfs*、find、systemctl、init/telinit，以及 eval、sh/bash/zsh/dash/ksh/ash、tmux）参数含动态展开（无法静态核对，`cmd.dynamic`）也要求审批；curl/wget、数据库客户端、playwright/katana 等常规程序只按字面参数上的破坏性信号判定，参数含 `$VAR`/`$(...)` 本身不触发审批。
  - all（档位默认）：以上 + `webapi_http` 全部非 GET/HEAD/OPTIONS（`level.all.http_write`）+ 全部 `bash`（含 `playwright`、`katana`，`level.all.command`）+ `write`（`level.all.write`）。
  - 不审批：`read`/`ls`/`glob`、平台结果工具（`webapi_finding`、`webapi_verification_result`、`webapi_report_draft`、`webapi_retest_result`，只写平台库）、`webapi_authz_compare` 工具本身；compare 的每个变体仍逐个执行与 `webapi_http` 相同的 origin 与规则层判定，规则拒绝的变体记 `denied`，需审批的变体不发送、只记 `review_required` 并提示改用 `webapi_http` 走人工审批（见 `native/AUTHZ.md`）；`subagent` 只放行任务研究会话派出的命名子 Agent `oracle_explorer`（平台钩子 `wscyber-webapi-subagent`：须 async/sync、prompt 以 open Oracle 编号开头、同任务 ≤3 个；匿名/fork/其它名字/非研究会话一律拒绝，见 `native/SUBAGENT.md`），子会话按所属任务同样受本策略、审批与出口约束；tmux 在模型节点本就拒绝。

## 审批机制

`Capability.ApprovalExtension()` 订阅原生 `tool.before`，按统一判定（`APPROVAL_RULES.md` §1）：规则拒绝 → 不执行（`webapi_http` 记 `denied`，原因写规则名，不触发未决保护）；无人值守任务需人工 → 直接拒绝（`webapi_http` 记 `review_denied`）；有人值守需人工时以 `Emitter:"guardrail"` 发 `guardrail.Review{PENDING, ExpiresAt, Decision{REVIEW, Reason}}`（带 operation 引用，入 `chat_aop_events`，上游 `GuardrailReviewCard` 可渲染）并阻塞；批准放行，拒绝/超时（`ReviewTimeout`=10 分钟）/取消→拒绝并发终态事件（`ResolutionSource="control"`）。`webapi_http` 被拒/超时/取消按 `recordUnsent` 记 `review_denied`/`review_expired`/`review_canceled`（`sent=false`，原因写明），不阻断后续模型调用；工具发送前再复核一次：已批准的不二次拒绝；复核得“需人工”而本调用未经批准（规则刚变更、读取规则失败，或装配里没有审批扩展）时记**不阻断**的 `denied`（`sent=false`，原因“发送前复核：该请求按当前规则需人工审批，但本调用未经审批（规则可能刚变更或读取失败）；未发送，可重新发起以进入审批”），不进未决集合、不锁住本轮（AP1 纠正 3；此前记 `review_required` 会使同一轮后续模型调用全部被拒）。越权对比变体与一键重放不变。

两个模型节点 Profile 的协议集绑定 `Capability.ApprovalBinding()`（guardrail 命名空间 Pending/Resolve，按 session+operation 精确匹配）；Hub 经上游 `pkg/web/service/guardrail.go` 转发。上游 guardrail 扩展保持 provider=none，不绑定其 `NewProtocol`。

终端超时：模型节点 bash 5s 超时只计进程运行；审批在 `tool.before`（进程启动前）等待，不计入（`TestModelNodeApprovalThroughNativeBash` 等 6s 后批准仍执行）。`command.before` 兜底只对注册命令生效（本固定上游版本外部程序不经过它），同样走规则层（不再看档位默认）：自定义拒绝直接拒绝，自定义放行放行，命中内置规则且未批准的直接拒绝、不等待。

真正挂起/放行调用的仍是节点内存运行时（模型节点随 Hub 进程）：节点或 Hub 重启时挂起的调用随之取消；每次审批另有持久记录（见下文「审批记录」），重启后可查到其去向。子 Agent 会话的挂起审批经其研究会话的 Pending/Resolve 列出与处理（见 `native/SUBAGENT.md`）。演示：`scripts/demo-stack.py approval-demo`（任务目标含“审批演示”）。人工决定也可经 `POST /api/webapi/approvals/{id}/resolve {approve, note?}`（AP1，拒绝说明回传 Agent，见 `APPROVAL_RULES.md` §4）。

## 审批记录（R2）

表 `webapi_approvals`（迁移 `0002_approvals`，PostgreSQL）是审批的权威记录；guardrail `Pending`/`Resolve` 协议仍按会话从内存列出与处理（只有本进程挂起的调用可批准）。

**表结构**：`id`（`ap_…`，主键）、`operation_id`（guardrail operation，同一调用的 PENDING/终态事件用它关联）、`task_id`（无任务为 `""`）、`session_id`（发起调用的会话；子 Agent 为子会话）、`parent_session_id`（子 Agent 审批的父研究会话，否则 `""`）、`turn_id`、`call_id`、`tool`（`webapi_http`/`bash`/`write`）、`summary`、`reason`、`status`、`decided_by`（`""`/`user`/`system`）、`status_reason`、`hub_instance`（写入进程的随机实例 ID）、`created_at`、`expires_at`、`decided_at`（pending 为 NULL；时间均为定宽 UTC 毫秒 `2006-01-02T15:04:05.000Z`），`tenant_id` 随任务继承（无任务回退会话租户，同基线规则）。CHECK：`status ∈ {pending, approved, rejected, expired, canceled}`、`decided_by ∈ {"", user, system}`、`(status = pending) ⇔ decided_at IS NULL`。索引 `(task_id, created_at DESC, id DESC)`、`(session_id)`、`(parent_session_id)`、`(operation_id)`、`(tenant_id, status, created_at DESC, id DESC)`。

- `summary`：`webapi_http` 为 `方法 + URL`（去 userinfo）；`bash` 为命令单行前 200 字；`write` 为路径。`summary` 与 `reason` 先经任务资产测试账号回替（口令明文 → `{{cred:<id>.secret}}`），再经 guardrail `RedactText`（Bearer/Basic、`password=`/`token=` 等赋值、URL userinfo、`-u user:pass`）。请求头/正文不入库。读不到资产密钥时 `summary` 记为“（读取资产测试账号失败，摘要未保存）”，且不登记待审批运营通知。

**状态机**：

| 迁移 | 时机 | decided_by | status_reason | 审计 |
|---|---|---|---|---|
| → `pending` | PENDING 事件发出后落库（同事务插入 approval_pending 通知待登记，见 `NOTIFY.md`）；等 webapi 全局写锁不阻塞 PENDING 事件，失败每秒重试直到决定 | `""` | `""` | — |
| `pending → approved` / `rejected` | 经 Hub 控制通道批准/拒绝，工具边界拿到终态 | `user` | `""` | `approval.approve` / `approval.deny`（同事务） |
| `pending → expired` | 10 分钟未处理 | `system` | 超时未处理，视为拒绝 | `approval.expire`（同事务） |
| `pending → canceled` | 调用被取消（会话/轮次结束、节点关闭） | `system` | 调用已取消（会话或轮次结束、节点关闭） | 不登记（不是决定） |
| `pending → canceled` | Hub 启动时清理其它实例遗留的 pending | `system` | Hub 重启，调用已中断 | `approval.cancel`（system，同事务） |

- 终态写入与审计、删除该审批的待登记、把未发出的 approval_pending 通知改 `dismissed` 在**同一事务**内完成（全局写锁）。行已是终态时不再改写、不重复审计；挂起时落库一直失败的，终态写入时整行插入。
- 终态写库失败（如数据库不可用超过 10s）转入进程内补写，投递 goroutine 每轮重试。
- **重启语义**：Hub 启动（`Routes` 拿到原生管理 API，与遗留子会话清理同处）时，把 `hub_instance` 不是本进程的 pending 行改为 `canceled`（system，“Hub 重启，调用已中断”，`decided_at` 为清理时间），每行一条 `approval.cancel` 审计，删除其待登记、撤销未发出的待审批通知（不再登记、不再重试）。本进程自己的 pending 不受影响；再次执行不重复改写或审计。

**查询（原生鉴权，错误体 `{error}`）**：
- `GET /api/webapi/tasks/{id}/approvals?session_id=&status=&limit=&cursor=`（任务不存在 404）与 `GET /api/webapi/approvals?task_id=&session_id=&status=&limit=&cursor=`。
- `task_id` 精确匹配记录的 `task_id`（不串其它任务）；`session_id` 匹配 `session_id` 或 `parent_session_id`（研究会话可看到经它处理的子 Agent 审批）；`status` 为上述五值之一；`limit` 1..200（默认 50）；按 `created_at`、`id` 倒序，键游标 `base64url(created_at \n id)`。task_id/session_id 非法、status 非法、limit 越界、cursor 非法 400。
- 响应 `{items:[ApprovalView], pending_count, has_more, next_cursor}`；`pending_count` 是同一 `task_id`/`session_id` 范围内 `status=pending` 的总数（不受 `status` 过滤与分页影响），可直接作“待审批 N”计数。
- `ApprovalView = {id, operation_id, task_id, session_id, parent_session_id, review_session_id（Resolve 应使用的会话：子 Agent 为父研究会话，否则同 session_id）, turn_id, call_id, tool, summary, reason, status, decided_by, status_reason, created_at, expires_at, decided_at|null, actionable}`；`actionable` = pending 且仍在本进程挂起（可经 guardrail Resolve 处理）。

**任务删除**：`DELETE /tasks/{id}` 保留该任务的审批记录、把 `task_id` 置空（见 `native/TASK_DELETE.md`）。

**已知限制**：PENDING 事件先于落库发出，落库等待全局写锁期间列表暂时查不到该项（Pending 协议可见）；Hub 在落库成功前崩溃则该次挂起无记录。终态补写成功前进程退出时，该行在下次启动会按“Hub 重启”记为 canceled（实际结果以当时的终态事件与工具记录为准）。

## 全工具出口（B2）

测试目标的上游出口代理（PX1）也作用在本节的终端/浏览器/爬虫：ProxyHub 的上游拨号按连接现查 任务→资产→全局 的生效值，直连或经用户配置的代理，失败不回落直连；契约见 `native/PROXY.md`。

**机制。** 两个模型节点（正式 `model_product.go`、本机验收 `model_node.go`）用 `Capability.EgressExtension()` 替代 `harness.NoEgress()`：随节点 Load 启动一个上游 `tools/proxy.NewProxyHub`（监听 `127.0.0.1:随机端口`，capture+decrypt 开，直连上游），Close 停止；不用 `exts/proxy`，不注册 `proxy/mitm` 命令。扩展发布包装后的 `egress.Endpoint`，上游终端（bash 与 tmux 共用 BashTool）对每个进程调用 `Egress(ctx)`：上游生成 `cyber-route-*` 令牌放进代理 URL，终端把 `ALL_PROXY/HTTP_PROXY/HTTPS_PROXY`（含小写）与 `CURL_CA_BUNDLE/SSL_CERT_FILE/NODE_EXTRA_CA_CERTS/REQUESTS_CA_BUNDLE/GIT_SSL_CAINFO` 注入该进程，并（PX1b，本机有 libproxychains 时）同一令牌注入 `LD_PRELOAD=libproxychains` + 本令牌私有 proxychains 配置，让不读代理变量的动态链接程序（nc、`/dev/tcp`、原始 socket、数据库/SSH 客户端等）的 TCP 连接与域名解析也经 ProxyHub（配置只排除 ProxyHub 自身端口，读代理变量的程序不会二次 CONNECT；细节与部署前提见 `native/PROXY.md` §4）；本扩展同时登记 令牌→(session, turn, call)，进程结束时上游释放令牌（等在途 flow 写完）、本扩展删除登记。浏览器 `playwright` 与爬虫 `katana`（M5c，见 `native/BROWSER.md`）由本项目包装注册：每次调用以 `tool=browser`/`katana` 登记自己的令牌；浏览器每会话一个无头 Chromium + 本机中继（Chrome 代理不能带口令，由中继补令牌），调用之间的后台请求不发送、记 denied；katana 强制 `-proxy=<本次令牌>`，无头/混合模式用平台启动的 Chromium；拒绝模型传入的改代理/外部浏览器/headed 参数。会话→任务：任务首会话、验证会话、复测会话、报告会话、oracle_explorer 子会话（后四者用所属任务的策略与 origins）。fixture 节点（`fixture_node.go`、`cmd/wscyber-native`）不装 webapi 能力，保持 `NoEgress()`。

**强制（`ProxyHub.SetProxyAuth`，在转发 HTTP / 建 CONNECT 隧道之前执行，拒绝即 407、不连目标）：**
- 无令牌、令牌未登记或已释放 → 拒绝。
- 会话不属于任何 Web/API 任务（普通对话）→ 放行并记录（`task_id` 空）。
- 任务 `scope=origins`：HTTP 取请求 URL 的 origin；CONNECT 只有 host:port，443 视为 https、80 视为 http，其它端口与授权 origin 的 host:port 比较（不分 scheme）；不在授权 origins 内 → 拒绝，原因如“不在任务授权 origins 内：https://x.example.test”（CONNECT 其它端口显示 host:port）。`unrestricted` → 放行。
- 策略每个请求都读库（保存即生效，同一进程的下一次请求即按新策略）；读会话任务或策略失败按拒绝。

**记录。** 表 `webapi_egress_flows(id, task_id, session_id, turn_id, call_id, tool, method, url, host, decision allowed|denied, sent, http_status, error, flow_pb, request_bytes, response_bytes, preview_truncated, created_at, completed_at)`，索引 `(task_id, created_at)`、`(session_id)`。放行请求由上游 `FlowCompletedObserved` 写入（`flow_pb` 为 `proto.Marshal(traffic.Flow)`，与 `webapi_requests.flow_pb` 同序列化；HTTPS 记的是 MITM 解密后的内层请求，隧道里的明文 HTTP 记内层请求，这两种 CONNECT 本身不单独记）；CONNECT 隧道里非 HTTP、非 TLS 的原始 TCP（上游原样直通、没有内层请求）由本项目在上游拨号处记一条 `method=CONNECT`、`url=tcp://host:port`、建立即 `sent=true`、关闭后补上下行字节数与 `completed_at`，隧道上游拨号失败记 `sent=false`（PX1b，`native/PROXY.md` §4）；`sent=true` 仅当收到响应，无响应时 `sent=null`（未知，不推断）。拒绝在鉴权回调写一条：`decision=denied`、`sent=false`、只有请求行与请求头（`Proxy-Authorization` 已去除）。body 只保留每侧前 4096 字节预览（上游未落盘模式），`request_bytes/response_bytes` 为观察到的原始字节数，`preview_truncated` 如实标出，上游截断说明保留在 Flow 的 `error` 里、不计入记录的 `error`。无令牌的拒绝没有会话可确定租户，P5c 起不写本表，改登记平台级审计 `egress.deny_untokened`（租户 NULL，只记方法、host 与原因，仅管理员全部租户视图可见；`native/TENANCY.md` §14.2）。不发 observe AOP 事件。B-R4 起事实/候选/验证/复测可直接引用 `decision=allowed` 且 `sent=true` 的记录（`wx_…`，契约见 `native/BOARD.md`「证据引用」）；bash 工具结果末尾附本次调用产生的记录 `egress_records: wx_…(GET 200 url), …`（≤20 条，超出写总数；上游 `tool.after` 结果变换点，见 `webapi/evidence_ref.go`）。旧库：C3 阶段（二十二表）补表。

**人工 Repeater（R-RP）同出口与授权。** 任务工作区“重放”页的人工发送（`POST /tasks/{id}/repeater/send`，`native/REPEATER.md`）走 `webapi_http` 同一发送路径：任务生效出口代理（失败不回落直连、记 `proxy_failed`）、证书放宽与 AIA 补链、30s 超时、64KiB 响应体上限、`webapi_requests` 存证；授权只取本测试策略的 `scope` 部分（`origins` 越界 403 并记 `denied`），不经审批（人工动作，用户 11-27 确认），破坏性请求照发并在响应与审计 `repeater.send` 标 `destructive`。

**平台自身的证书补链出网。** `webapi_http` 及共用发送路径（authz 变体、一键重放、人工 Repeater）在 HTTPS 缺中间证书时按 AIA 直连获取公网 HTTP 证书（补不全或证书本身不受信/过期/主机名不符时照常发送并在证据上标注 `tls_warning`，PX1b，见 `native/RUNNING.md` §6）（证书验证出网例外，不经本代理、不受 origins 限制，见 `native/RUNNING.md` §6）；这类出网不进 `webapi_egress_flows`，但每次实际获取（含被拒地址）都登记审计 `tls.aia_fetch`（`native/AUDIT.md`）。

**API（原生鉴权，错误体 `{error}`）：**
- `GET /api/webapi/tasks/{id}/egress?session_id=&decision=allowed|denied&limit=1..200(默认50)&cursor=` → `{items:[{id, session_id, turn_id, call_id, tool, method, url, decision, sent, http_status, error, created_at, completed_at}], has_more, next_cursor}`，按 `created_at` 倒序（放行流取请求开始时间）；任务不存在 404。
- `GET /api/webapi/tasks/{id}/egress/{flow_id}` → `{summary, host, flow(protojson：请求/响应头与 body 预览，base64), flow_protobuf_base64, capture:{request_bytes, response_bytes, preview_limit:4096, preview_truncated, note}}`。

**已知可绕过方式（如实说明，非系统级隔离）：** 进程可以 `unset` 代理变量与 `LD_PRELOAD`、用 `curl --noproxy '*'`/`NO_PROXY`；proxychains 注入（PX1b）覆盖动态链接程序的 TCP 与域名解析，但**静态链接程序**（多数 Go 工具，不过它们通常读 `HTTP(S)_PROXY`）、**setuid 程序**、**原始套接字**（`nmap` SYN/ICMP 扫描、`ping`）、**UDP**（含直接发 UDP 的 `dig`/`nslookup`）不经 proxychains——它们在“只能经代理到达”的目标上就是连不通，不会绕到别处，但对直连可达的目标不经授权检查、不留记录；本机没有 libproxychains 时（`settings/egress` 的 `tool_wrapper.available=false`）不读代理变量的程序一律直连；已建立的 CONNECT 隧道内后续请求不再复核（连接目标仍是被授权的 host:port，但隧道内 Host 头可与之不同）；持有令牌的进程把代理 URL 交给别的进程，在令牌释放前同样生效。没有 netns/iptables；独立用户（P8 节点隔离，部署时配置 `--node-user`，见 `native/DEPLOY.md` §14）只隔离文件与进程身份，不限制网络：节点用户进程同样可以绕开上述代理变量直连。浏览器与爬虫已接入（M5c），其额外限制（WebRTC/QUIC/DNS 旁路仅以启动参数关闭、未逐项验证，Chromium 自身少量 Google 后台请求按策略拒绝/记录，同会话并发调用归属可能互串）见 `native/BROWSER.md`「已知限制」。

**CA 与副作用。** MITM CA 在 Hub `--state-dir/egress-ca/`（目录 0700，私钥 `mitmproxy-ca.pem` 0600，导出证书 `mitmproxy-ca-cert.pem`），不在节点工作区内，文件工具读不到；未配置节点用户时终端进程与 Hub 同一 OS 用户，刻意读取仍可读到私钥——**已由 P8 关闭**：配置节点用户后终端/浏览器以独立 OS 用户运行，读不到 state-dir（只拿到节点工作根里的 CA 证书副本 `egress-ca.pem`，不含私钥）；残余风险见 `native/DEPLOY.md` §14.6。终端进程的 `SSL_CERT_FILE` 等被替换为只含该 CA 的文件：绕开代理直连 HTTPS 的程序会因不信任真实证书而失败；只认系统证书库、不读这些变量的程序经代理访问 HTTPS 会因不信任 MITM 证书而失败（此类连接只有 CONNECT 被鉴权，内层没有记录）。上游 mitmproxy 每次拒绝会在 Hub 标准错误打一条 logrus error 日志。

