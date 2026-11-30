# 出口代理（PX，设计 11-26，用户已确认生效范围）

目标：平台访问**测试目标**的全部流量可以统一经用户配置的上游代理（HTTP / HTTPS / SOCKS4 / SOCKS4a / SOCKS5 / SOCKS5+TLS，可带账号口令）出网。典型场景：靶场或内网系统只能经跳板代理访问，平台所在机器本身连不到、甚至解析不了目标域名。

## 1. 现状：出网只有两条路

| 路径 | 覆盖的流量 | 现在怎么连 | 接代理的位置 |
|---|---|---|---|
| A. Hub 进程直发 | `webapi_http` 工具（研究/验证/复测/子 Agent）、`webapi_authz_compare` 越权对比、漏洞卡一键重放 | 全部经 `requestRecorder.send` → `directClient`（`directDialer` + `tls_chain.go` 自定义握手） | 只换**拨号**：`DialContext`/`dialTLSAt` 里把 `net.Dialer` 换成代理拨号器；TLS 握手、证书严格校验、AIA 补链、截取、存证都不变 |
| B. 全工具出口 MITM 代理（B2） | 终端（bash/tmux 里的全部动态链接程序：读代理变量的 curl 等直接用代理；nc、`/dev/tcp`、python socket 等经 proxychains 注入，PX1b）、浏览器 playwright、爬虫 katana | 工具 → 本机 ProxyHub（鉴权、按任务策略放行、记录）→ 上游直连 | 只换 ProxyHub 的**上游拨号**：上游 `State.SetProxyURL`/按租约 dial 已支持 socks/http 代理且按连接生效 |

不经过这两条路的出网**不走代理**：模型 API（`modeltransport` 固定直连模型网关）、企业微信推送、AIA 证书补链（公网 CA 地址）。理由：这些是平台自己的出网，不是对测试目标的访问，混进目标代理既无必要又会让模型/推送依赖跳板可用性。

代理协议实现复用已在依赖里的 `github.com/chainreactors/proxyclient`（上游 ProxyHub 也用它），不新增依赖。

## 2. 数据与配置

### 2.1 代理配置档（可多个）
**作用域：按租户**（`native/TENANCY.md` §4.3、§14.2）：代理档、“全局默认”（＝本租户默认出口）都是每租户一份，名字租户内唯一；每个代理请求按出口令牌对应会话推断租户，在该租户下解析代理档与默认出口；无令牌的拒绝不归任何租户（平台级审计 `egress.deny_untokened`）。

表 `webapi_proxies`（迁移 0004，带 `tenant_id`，RLS 强制）：

| 字段 | 说明 |
|---|---|
| `id` | `px-…` |
| `name` | 显示名，租户内唯一（如“靶场跳板”） |
| `type` | `http` \| `https` \| `socks4` \| `socks4a` \| `socks5` \| `socks5_tls` |
| `host`, `port` | 代理地址 |
| `username` | 可空 |
| `secret_cipher` | 口令，用现有 `secretBox`（AEAD，AAD=`proxy:<id>`）加密；接口只回 `has_password`，永不回显 |
| `note` | 备注 |
| `created_at`, `updated_at` | |

口令/地址变更、删除、设为默认都登记审计（`proxy.create/update/delete/default/test`，detail 只含 name/type/host:port，不含口令）。被资产/任务引用时禁止删除（409，列出引用数）。

### 2.2 生效规则：全局默认 + 资产/任务覆盖
- **全局默认**（本租户设置，每租户一份）：`直连` 或 本租户的某个代理档。
- **资产**：`出口代理 = 跟随全局 | 直连 | 指定代理档`；从资产建任务、周期任务继承。
- **任务**：建任务/任务设置里同样三选一（默认取资产值，无资产则“跟随全局”）。
- 生效值 = 任务设置 → 资产设置 → 全局默认，按**每次连接现查**（改了下一次连接就生效，在途连接不打断）。验证/复测/报告/子 Agent 会话用所属任务的生效值。
- 普通对话（非任务会话）的终端出网用会话所属租户的全局默认。

> 11-26 用户确认：全局默认 + 资产/任务可覆盖；模型 API、企业微信推送等平台自身出网不走代理，只代理测试目标流量。

## 3. 行为细节

- **失败即失败，绝不回落直连**（fail-closed）：生效值指向代理而代理不可用时，请求失败，不偷偷直连目标。
- **失败分类**（`httpFailureReason` 新增固定类别，不含底层错误原文/口令）：`proxy_connect_failed`（连不上代理）、`proxy_auth_failed`（代理认证失败）、`proxy_target_refused`（代理拒绝或连不上目标）、`proxy_timeout`。这几类发生在**目标请求字节发出之前**，记为“未发送”（`sent=false`，不是 `unknown`），因此**不会触发未决 HTTP 保护**卡住模型下一步；模型拿到的工具结果写明“经代理连接失败，请求未发送”。
- **范围检查不变**：origins / 测试策略按**目标 URL** 判断，与是否走代理无关；B2 代理照旧在连上游前做放行/拒绝。
- **DNS**：`socks5` / `socks4a` / `http(s)` CONNECT 由代理端解析目标域名（满足“本机解析不了靶场内网域名”）；`socks4` 协议本身只能传 IP，需本机解析——界面选 socks4 时提示。IPv6 目标经 socks4 不支持，如实报错。
- **TLS**：代理只是 TCP 隧道，平台到目标的 TLS 端到端不变：按系统根库校验、AIA 补链照旧；校验不通过（自签/不受信/过期/主机名不符）时**照常发送并在证据上标注 `tls_warning`**（PX1b，见 `native/RUNNING.md` §6）；`https` / `socks5_tls` 指“到代理这一段”再套 TLS（校验代理证书，系统根库，不放宽）。
- **明文 HTTP 目标**：一律经代理建隧道（HTTP 代理用 CONNECT）后原样发请求，保证存证的请求字节就是实际发出的字节。少数 HTTP 代理禁止对非 443 端口 CONNECT——由“测试连通”提前暴露。
- **证据标注**：每条 `webapi_http`/越权对比/重放记录和每条出口流量记录带 `egress_proxy`（代理档 id+名称快照，“直连”为空），流量详情、证据详情显示“经代理：靶场跳板（socks5）”。不记口令。
- **超时预算**：沿用现有 30s 总预算；连代理+握手计入原拨号预算（10s）。
- **测试连通**：代理档上“测试”按钮：填一个目标 URL（默认取当前资产/任务的第一个 origin），经该代理发一次 `GET`（不跟随跳转、只读 4KiB），返回分阶段结果：连代理 / 代理认证 / 代理连目标 / TLS / HTTP 状态 + 耗时。人工动作，登记审计，不进任务证据。

## 4. 已知边界（如实）
- **终端工具全部经 ProxyHub（PX1b）**：每个终端进程（bash 与 tmux 共用）在注入代理变量的同一时机、同一令牌下再注入 `LD_PRELOAD=<libproxychains>`、`PROXYCHAINS_CONF_FILE=<本令牌配置>`、`PROXYCHAINS_QUIET_MODE=1`。配置在 `--state-dir/egress-tools/`（目录 0700、文件 0600；节点隔离启用时〔P8，`native/DEPLOY.md` §14〕改在节点工作根 `egress-tools/`，目录 2750、文件 0640，只给节点用户组读，出口 CA 证书副本为节点工作根 `egress-ca.pem`），令牌释放（进程结束）时删除；内容 `strict_chain`、`proxy_dns`、`remote_dns_subnet 224`、`tcp_read_time_out 30000`/`tcp_connect_time_out 10000`、`localnet 127.0.0.1:<ProxyHub 端口>/255.255.255.255`（**只排除 ProxyHub 自身端口**：读代理变量的 curl 等连 ProxyHub 时直连，不会二次 CONNECT；其它 127.0.0.1 目标照样经 ProxyHub 授权与记录）、`[ProxyList] http 127.0.0.1 <端口> <令牌>`（用户名＝令牌，与代理 URL 的 userinfo 一致，无口令段）。于是 `nc`、`bash /dev/tcp`、python/ruby 原始 socket、mysql/redis/ssh 客户端、`nmap -sT` 等动态链接程序的 TCP 连接与域名解析也经 ProxyHub → 按任务出口生效值直连或经上游代理，scope 照旧（CONNECT 按 host:port 与授权 origin 比较，见 `native/POLICY.md` B2），不新增规则。注入点：overlay 后的上游 `core/tool.EgressEnvironment`（`native/patches/cyber/core/tool/egress.go`，只加一个追加变量钩子；上游 `egress.Endpoint` 只能返回代理地址与 CA，无法按进程加变量）。
- **原始 TCP 的记录**：CONNECT 隧道里非 HTTP、非 TLS 的连接（上游原样直通）写一条出口记录 `method=CONNECT`、`url=tcp://host:port`，建立即 `sent=true`，连接关闭后补 `request_bytes`（客户端→目标）/`response_bytes` 与 `completed_at`；`egress_proxy` 标注照 §6.4。隧道里是 TLS（MITM 解密）或明文 HTTP（如 `/dev/tcp` 上手写 GET）时照旧记内层请求，不另记 CONNECT。隧道上游拨号失败（含代理阶段）记一条 `CONNECT`、`sent=false`、`error` 为固定类别（代理阶段同 §6.5，直连为“未建立隧道：连接目标失败（…）”）。授权拒绝照现有 denied 写法（`url` 为 host:port）。只记字节数，不存隧道载荷；Hub 在隧道中途退出时记录停在“建立时”（无字节数/完成时间）。
- **proxychains 覆盖不到的**：静态链接程序（多数 Go 工具，但它们通常读 `HTTP(S)_PROXY`）、setuid 程序（动态链接器忽略 `LD_PRELOAD`）、原始套接字（`nmap` SYN/ICMP 扫描、`ping`、`traceroute`）、UDP（含直接发 UDP 的 DNS 查询工具 `dig`/`nslookup`）。这些程序在“只能经代理到达”的目标上就是连不通，不会绕到别处；它们直连可达的目标不经授权检查、不留记录（同 B2 “非系统级隔离”）。进程也可以主动 `unset LD_PRELOAD`。
- **部署前提**：需安装 `proxychains4`（Debian/Ubuntu 包 `proxychains4`/`libproxychains4`，提供 `libproxychains.so.4`）。库不存在时只注入原有代理变量，Hub 启动时日志一行告警，`GET /api/webapi/settings/egress` 返回 `tool_wrapper.available=false`（前端据此提示“终端里不读代理变量的工具不会走出口”）。见 `native/RUNNING.md`。
- 不支持 UDP、不做代理链（多级跳板）、不做订阅/节点池（上游 clash 等协议能力不暴露）。
- 模型网关、企业微信推送、AIA 补链不走目标代理（见 §1）；若平台自身需要代理出公网，另行设计。

## 5. 拆片

| 片 | 内容 | 执行 |
|---|---|---|
| PX1 后端 | 迁移 0004（`webapi_proxies` + 全局默认 + 资产/任务 `egress_proxy` 字段）；代理档 CRUD/默认/测试 API 与审计；生效值解析（按连接现查，带短缓存与变更失效）；路径 A 拨号替换 + 失败分类为“未发送”；路径 B ProxyHub 上游按租约→任务现查；证据 `egress_proxy` 标注；契约写本文 §6。测试：用例内起本机 SOCKS5 / HTTP CONNECT 代理替身（含认证、拒绝、只认某虚构域名）覆盖四类失败、远端解析、fail-closed、范围检查不变、证据标注。 | wangsu-o-latest |
| PX2 演示环境 | `demo-stack.py` 增加本机演示代理（SOCKS5+HTTP，带口令），并让演示靶场额外以虚构域名 `inventory.lab.example` 暴露、**只有经代理才能解析/到达**；新增 `proxy-demo` 剧本：配代理 → 任务走代理全链 → 关掉代理后请求“未发送”且不卡住。 | wangsu-o-latest（可与 PX1 同片） |
| PX3 前端 | 设置“网络代理”页（列表、新建/编辑抽屉：类型/地址/端口/账号/口令〔只写〕/备注、测试连通分阶段结果、设为全局默认）；资产表单与任务设置“出口代理”三选一；流量/证据详情“经代理”标注；审计页动作名。 | wangsu-ds-flash-latest |

验收：主会话只用演示环境（演示代理 + 虚构域名靶场）走用户链；之后由你在预览上用真实靶场代理自测。

## 6. 接口契约（PX1 已落地）

实现：`native/webapi/egress_proxy.go`（表模型、生效值解析、口令加解密、CRUD/默认/校验）、`egress_proxy_http.go`（HTTP 与测试连通）、`egress_dial.go`（拨号与失败分类）、`egress.go`（ProxyHub 上游、记录标注）；迁移 `0004_egress_proxy.tx.up.sql`。所有接口在原生鉴权内，JSON，错误体 `{"error": "…"}`。

### 6.1 代理档对象

```json
{"id":"px-…","name":"靶场跳板","type":"socks5","host":"10.0.0.8","port":1080,"username":"lab","has_password":true,"note":"","is_default":false,"references":{"assets":1,"tasks":2},"created_at":"…","updated_at":"…"}
```

`type` = `http | https | socks4 | socks4a | socks5 | socks5_tls`；`host` 只填主机名/IP（不带 scheme/路径/端口，IPv6 可带方括号），保存时小写；`port` 1–65535；`name` 每租户唯一（同租户重名 409）。口令只写不读：响应与审计永不出现口令或密文，只有 `has_password`。

| 方法 | 路径 | 请求 | 响应 |
|---|---|---|---|
| GET | `/api/webapi/proxies` | — | `{proxies:[ProxyView], default_proxy_id: id|null}` |
| POST | `/api/webapi/proxies` | `{name,type,host,port,username?,password?,note?}` | 201 ProxyView；400 校验失败；409 `代理名称已被使用` |
| GET | `/api/webapi/proxies/{id}` | — | ProxyView；404 |
| PUT | `/api/webapi/proxies/{id}` | 同 POST（整份替换可编辑字段；`password` 省略＝不变、`""`＝清除） | 200 ProxyView；400/404/409 |
| DELETE | `/api/webapi/proxies/{id}` | 空 body 或 `{}` | 200 `{id,deleted:true}`；**409** `{error,code:"in_use",references:{assets,tasks},is_default}`（被资产/任务引用或是全局默认） |
| POST | `/api/webapi/proxies/{id}/test` | `{url}`（http/https，无账号信息） | 200 `{proxy_id,url,ok,stages:[{stage,ok,ms,reason}],status_code,total_ms}`；400 URL 非法；404 |

校验：`socks4/socks4a` 不支持账号口令（带 `username` 或非空口令 400；已是口令的代理改为 socks4 时须同时 `password:""`）。

### 6.2 全局默认

- `GET /api/webapi/settings/egress` → `{default_proxy_id: id|null, mode: "direct"|"proxy", proxy: {id,name,type}|null, updated_at: ts|null, tool_wrapper: {available: bool}}`（PUT 响应同形）。`tool_wrapper.available`：本机是否有 libproxychains（终端不读代理变量的工具能否走出口，§4）。
- `PUT /api/webapi/settings/egress` body 只含一个字段 `{"default_proxy_id": id|null}`（null/""＝直连）；未知 id 400，多余字段 400。

### 6.3 资产/任务出口设置

`egress_proxy = {mode: "inherit"|"direct"|"proxy", proxy_id: string|null}`；`proxy_id` 只在 `mode=proxy` 时非空，且必须指向已存在的代理档（否则 400）。没有设置记录＝`inherit`。

- 资产：`PUT /api/webapi/assets/{id}` 增加可选 `egress_proxy`（省略＝保留原值；新资产为 inherit）；`Asset` 视图（列表/详情/保存响应）返回 `egress_proxy`。
- 任务：`PUT /api/webapi/tasks/{id}` 新建时可带 `egress_proxy`（只在新建时保存，不参与规范比较；幂等/409 不修改）；`PUT /api/webapi/tasks/{id}/egress` body `{mode,proxy_id}` 随时保存、**下一次连接即生效**，响应 `{task_id, egress_proxy, egress_effective}`。任务视图（GET/PUT 任务、按会话查任务、资产发起响应）附：
  ```json
  "egress_proxy": {"mode":"inherit","proxy_id":null},
  "egress_effective": {"mode":"proxy","source":"global|asset|task","proxy":{"id":"px-…","name":"靶场跳板","type":"socks5"}}
  ```
- 从资产发起任务/周期任务：`PUT /api/webapi/assets/{id}/tasks/{task_id}` body 可带 `egress_proxy` 覆盖；不带则**新建时拷贝资产设置**（之后不随资产重算）；已存在的任务不改。

生效值＝任务 → 资产 → 全局默认，每次连接现查（无缓存，写入即生效，在途连接不打断）。验证/复测/报告/子 Agent 会话用所属任务的生效值，普通对话用会话所属租户的全局默认。

### 6.4 证据与出口流量的标注

- `GET /api/webapi/tasks/{id}/evidence` 每项、`GET …/evidence/{evidence_id}` 的 `metadata` 与顶层：`egress_proxy: {id,name,type} | null`（经代理发送才有；名称/类型是发送时快照）。直连不写旁表。
- `GET /api/webapi/tasks/{id}/egress` 每项、`GET …/egress/{flow_id}` 顶层：`egress_proxy: {id,name,type} | null`。只标注实际经代理拨号建立的记录；拒绝（denied）与直连为 null。
- 越权对比变体、一键重放的证据与 `webapi_http` 同规则。
- **证书标注（PX1b）**：同上两个证据接口的每项/`metadata` 与详情顶层另有 `tls_warning: {category, subject, issuer, not_after} | null`（旁表 `webapi_record_tls_warning`，迁移 0005）。`category` = `tls_unknown_authority`（不受信签发者/自签/AIA 补链后仍不受信或未补完）| `tls_expired`（过期或未生效）| `tls_hostname_mismatch` | `tls_other`（如用途不符）；`subject`/`issuer` 为叶证书 DN（≤200 字符），`not_after` RFC3339。`webapi_http` 工具结果在证据 JSON 前加一行 `注意：目标证书未通过校验（<类别中文>），已按不校验继续发送`；越权对比结果表前同样一行，变体项带 `tls_warning`。
- 出口流量的原始 TCP 记录（`method=CONNECT`、`url=tcp://host:port`）见 §4。

### 6.5 失败类别（发送前、未发送）

代理阶段失败发生在目标请求字节发出前：请求证据 `status="proxy_failed"`、`sent=false`（与 denied/review_* 同为“未发送”，记录即完成）、`http_status=null`，**不进未决 HTTP 保护**（下一步模型调用不被卡住）；工具结果为普通错误（非终止）：`经出口代理连接失败…请求未发送；不是目标响应，可修正代理后重试`。固定类别（记录 reason 与测试连通 stage.reason 的前缀）：

| 类别 | 含义 |
|---|---|
| `proxy_connect_failed` | 连不上代理（TCP/DNS/到 https、socks5_tls 代理的 TLS 失败） |
| `proxy_auth_failed` | 代理认证失败（SOCKS5 无可接受方法/口令被拒、HTTP CONNECT 407） |
| `proxy_target_refused` | 已连上代理但代理拒绝或连不上目标（含 socks4 本机解析失败、握手无应答/EOF） |
| `proxy_timeout` | 连代理或代理握手超时 |
| `egress_config_unavailable` | 读取出口设置/解密代理口令失败（配置损坏或密钥文件被替换），按 fail-closed 不发送 |

分类只给固定类别，不含底层错误原文、代理地址或口令。已知限制：`https`/`socks5_tls` 到代理的应答在 TLS 内无法观察，认证失败表现为 `proxy_target_refused`；`proxyclient` 固定版本会吞掉 SOCKS5 口令认证失败的错误，本项目通过观察代理明文握手应答（方法选择与认证结果）补回 `proxy_auth_failed`。

出口流量（路径 B）在上游隧道未建立时 `sent=false`、`error` 写同类固定文案；连目标后中断仍按原语义 `sent=null`。

### 6.6 测试连通

`POST /api/webapi/proxies/{id}/test`：经该代理对 `url` 发一次 `GET`（不跟随跳转、最多读 4 KiB、总超时 15 s），人工动作，不受任务 origins 约束，不进任务证据，登记审计 `proxy.test`。阶段按顺序**失败即停**：

| stage | 含义 | ms |
|---|---|---|
| `proxy_connect` | 到代理的 TCP（含到 https/socks5_tls 代理的 TLS，失败归在本阶段） | 有 |
| `proxy_auth` | 认证结果 | null（与连目标为同一次握手，耗时计入 target_connect） |
| `target_connect` | 代理建立到目标的隧道 | 有（认证+连目标合计） |
| `tls` | 仅 https 目标，按系统根库校验；证书不受信/过期/主机名不符时**照常继续**（`ok=true`，`reason` 为 `<类别>：目标证书未通过校验（<类别中文>），已继续`，类别同 §6.4 `tls_warning`），只有握手本身失败才 `ok=false` | 有 |
| `http` | 发出 GET、读到响应头 | 有 |

`ok` 仅当走到 `http` 且成功；`status_code` 为目标 HTTP 状态（未走到为 null）；`reason` 为固定类别文案（`tls_timeout`/`tls_failed`/`http_failed`/`http_timeout` 或上表类别；tls 阶段成功但证书未通过校验时为上面的“已继续”文案）。

### 6.7 审计

| action | 触发 | detail |
|---|---|---|
| `proxy.create` / `proxy.update` / `proxy.delete` | 代理档新建 / 有变化 / 删除成功 | `name`、`type`、`host_port`；update 另带 `changed` 字段名、`password_changed`/`password_cleared` 布尔、地址/名称变化时 `from` |
| `proxy.default` | 全局默认变化 | `from`/`to`（`{id,name,type,host_port}` 或 null＝直连） |
| `proxy.test` | 测试连通实际执行 | `name`、`type`、`host_port`、`target_origin`、`ok`、`failed_stage`、`status_code` |
| `asset.egress` | 资产出口设置有变化 | `from`/`to` `{mode,proxy_id}` |
| `task.egress` | 任务出口设置有变化 | 同上；`task_id` = 目标 id |

绝不写口令、密文或底层错误原文。
