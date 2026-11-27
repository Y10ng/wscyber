# Repeater（重放）设计（11-27 用户确认）

## 目标
工作区内像 Burp Repeater 一样编辑并重发 HTTP/HTTPS 请求：可粘贴原始数据包、可从流量/漏洞卡一键发送到重放、多标签对照；支持 RAW / 格式化 / HEX 视图；响应同样可查看。所有发送走平台既有出口（授权范围、上游代理、证书放宽、证据记录一致），便于在界面内直接验证 Web 漏洞，不必导出到外部工具。

## 1. 位置与入口
- 任务工作区二级导航新增“重放”（多标签，标签在本机按任务持久化）。
- 入口：`webapi_http` 证据列表/详情“发送到重放”；工具出口记录详情“发送到重放”；漏洞卡关键请求“发送到重放”；重放页“新建”（空白，可粘贴）。
- 复制到重放时填入原始请求（方法、路径、头部、正文），目标地址由证据 URL 得出。

## 2. 编辑（前端）
- 三视图：
  - RAW：原文编辑（等宽字体，保留 CRLF/LF）。
  - 格式化：请求行（方法、目标、HTTP 版本）+ 头部表格（可增删改，同名多值保序）+ 正文（按 Content-Type 选文本/JSON/表单编辑器）；修改回写 RAW。
  - HEX：只读字节查看（偏移 + 十六进制 + ASCII），编辑在 RAW。
- 目标：独立“目标”栏（scheme://host:port），默认由粘贴内容/来源证据推断；可手改为 http/https 切换。
- 敏感内容：默认显示原文、不遮蔽；手动“遮蔽”开关只在显示与导出（复制为图片/截图）时替换，证据存储不因此改变。

## 3. 发送（后端，契约已落地 `native/webapi/repeater.go`）
`POST /api/webapi/tasks/{id}/repeater/send`（原生鉴权）

```json
{"target":{"url":"https://10.0.0.8:8443"},"raw_base64":"...","tab":"t1","mask":false}
```

### 请求体
| 字段 | 说明 |
|---|---|
| `raw_base64` | 原始请求字节的标准 base64：请求行 + 头部 + 空行 + 正文。接受 CRLF、LF 或混用；请求行前的空行忽略；没有空行时整段为头部、正文为空。解码后 ≤1MiB（超出 413）。 |
| `target.url` | `scheme://host[:port]`（可带结尾 `/`，不可带路径/查询；`http`/`https`）。请求行为 origin-form（以 `/` 开头）时必填，拼成完整 URL；请求行为绝对 URL 时可省略，给出则规范化后 origin 必须相同（默认端口写法视为相同），否则 422。 |
| `tab` | 前端标签标识，≤64 字节、无控制字符（否则 400）；空串按 `default`。写入证据 `call_id` 与审计 detail。 |
| `mask` | `true` 时返回的 `response_headers` 值与 `body_base64` 内容把本任务资产测试账号口令替换为 `{{cred:<id>.secret}}` 占位符（同证据 `mask=1`），另回 `masked_secrets` 次数；证据存储与审计不受影响。默认 `false`。 |

未知字段 400；JSON 体上限约 1.4MiB（1MiB 原始字节的 base64 加余量），超出 413。

### 解析与校验（沿用一键重放/`webapi_http` 同一套）
- 请求行 `METHOD 目标 [HTTP/版本]`：方法须为合法 token；版本只解析不强制，发送一律 HTTP/1.1（与 `webapi_http` 相同）。目标只接受绝对 `http(s)` URL 或 origin-form；`*`（asterisk-form）、`host:port`（authority-form / CONNECT）422。URL 不允许 userinfo/fragment（422）。
- 头部 `Name: value`（值去首尾空白）；无冒号行、头部折行（以空格/Tab 开头的续行）422。HTTP/2 伪头（`:authority` 等）跳过。
- `Host`：与 URL authority 规范化后（小写、默认端口省略）相同才接受，然后由客户端从 URL 生成；不一致 422（URL 是唯一 Host 来源）。
- `Content-Length`：忽略并按正文字节重算（客户端生成）；原始包里出现过即回 `content_length_recomputed: true`。
- `Transfer-Encoding`/`Connection`/`Proxy-Authorization` 与非法头名/值 422。
- 同名多值按原顺序发送；原始包给了 `User-Agent`/`Accept-Encoding` 用原值，没给时同 `webapi_http` 默认值（`wscyber-webapi/1`、`identity`）。不同名头之间的线上顺序由 Go `net/http` 规范化（同 `webapi_http`/一键重放）。
- 正文按原始字节发送（可非 UTF-8，证据原件逐字节保存）。
- 不解析账号占位符：`{{cred:…}}` 原样发送（人工编辑的是实际要发的字节）。

### 授权与发送
- 任务、资产归档、测试策略每次现读。授权**只取 `scope` 部分**（`httpScopeDecision`，即 `httpPolicyDecision` 去掉审批判定）：`scope=origins` 且 URL origin 不在任务授权 origins 内 → 记 `denied` 证据（`sent=false`）并 403。**人工动作不做审批拦截**（11-27 用户确认）：DELETE/破坏性请求在任何 `approval` 下照常发送，响应带 `destructive: true` 与 `destructive_reason`（同审批判定的破坏性信号 `requestReview`），审计如实记录。
- 发送与存证复用 `requestRecorder`（claim→send→finish，`trusted` 认领）：证据 `session_id="repeater"`、`turn_id="rp_"+32 位十六进制`（每次新）、`call_id=<tab>`；证据列表/详情 `source: "repeater"`。不自动重试；同任务同指纹已有未决（claimed/unknown/capture_failed）→ 不发送、409 `unresolved`（与模型 `webapi_http`、一键重放共享保护：指纹相同即互相阻止）。无限频（与模型请求一致）。
- 出口：任务生效出口代理（任务→资产→全局，失败不回落直连）、证书放宽（`tls_warning`）、AIA 补链、30s 超时、响应体上限 64KiB，与 `webapi_http` 同一 `directClient`。
- 人工触发后发送与存证不随页面断开取消（`directClient` 30s 兜底）。

### 响应
200（证据 `status=completed`）与 502（已产生证据但未完成：`unknown`/`capture_failed`/`proxy_failed`，另带 `error`）同形：

| 字段 | 说明 |
|---|---|
| `evidence_id`、`status`、`reason` | 证据 id、状态（`completed`/`unknown`/`capture_failed`/`proxy_failed`；已发送但保存也失败时为 `unknown`）、证据原因文案 |
| `sent` | `true` 已发送；`false` 未发送（`proxy_failed`）；`null` 结果未知 |
| `http_status`、`reason_phrase` | 响应状态码（无响应 `null`）与原因短语 |
| `elapsed_ms` | 本次发送耗时（毫秒） |
| `request_bytes`、`request_body_bytes` | 原始请求字节数、正文字节数 |
| `response_bytes`、`capture_truncated` | 已捕获响应体字节数（≤64KiB）、是否截断 |
| `response_headers` | `[{name,value}]`（同名多值保留，按名排序，同证据原件） |
| `body_base64` | 已捕获响应体（≤64KiB）base64 |
| `tls_warning` | `{category,subject,issuer,not_after}` 或 `null`（同证据） |
| `egress_proxy` | `{id,name,type}` 或 `null`（直连） |
| `destructive`、`destructive_reason` | 破坏性信号布尔与原因（无则空串） |
| `content_length_recomputed` | 原始包里的 `Content-Length` 被忽略并重算 |
| `turn_id`、`tab`、`source` | `rp_…`、实际使用的 tab、固定 `repeater` |
| `masked_secrets` | 仅 `mask=true` 且有响应时：替换次数 |

### 错误码
| 情况 | 响应 | 发送 | 证据 | 审计 |
|---|---|---|---|---|
| 任务 id 非法、请求体非 JSON/未知字段、`raw_base64` 非 base64、`tab` 过长/含控制字符 | 400 `{error}` | 否 | 无 | 否 |
| 任务不存在 | 404 `{error}` | 否 | 无 | 否 |
| 原始请求 >1MiB 或 JSON 体过大 | 413 `{error}` | 否 | 无 | 否 |
| 解析/校验失败（见上） | 422 `{error}` | 否 | 无 | 否 |
| 任务所属资产已归档 | 409 `{error, status:"archived"}` | 否 | 无 | 否 |
| `scope=origins` 越界 | 403 `{error, status:"denied", evidence_id}` | 否 | `denied`，`sent=false` | 是 |
| 同指纹未决 | 409 `{error, status:"unresolved", evidence_id}`（指向那条未决证据） | 否 | 无新证据 | 否 |
| 出口代理阶段失败 | 502（同形，`status:"proxy_failed"`，`sent:false`） | 否 | `proxy_failed` | 是 |
| 发送/读取失败、超时 | 502（同形，`status:"unknown"`，`sent:null`） | 结果未知 | `unknown`（此后同请求 409 unresolved） | 是 |
| 已收到响应但保存失败 | 502（同形，`status:"capture_failed"`） | 是 | `capture_failed` | 是 |
| 完成 | 200 | 是 | `completed` | 是 |

`mask=true` 但读不到资产口令时 500 且不发送。

## 4. 解码区（前端）
- 侧栏或底部抽屉：Base64、URL 编码、Hex、HTML 实体、Unicode 转义、JWT 解析（不验签）、Unix 时间戳。选中文本可编码/解码并回填；不调用后端。

## 5. 记录与审计
- 每次产生证据的发送（含 denied/proxy_failed/unknown）一条 `webapi_requests` 证据与一条审计 `repeater.send`：detail `method`、`host_port`（去 userinfo，总带端口）、`status`、`http_status`、`elapsed_ms`、`destructive`、`evidence_id`、`tab`、`turn_id`；不记路径/查询、头、正文、口令（`native/AUDIT.md`）。校验失败（400/404/413/422）、归档 409、未决 409 没有新证据，不登记。
- 证据可被引用的规则与 `webapi_http` 证据完全相同（只按任务与发送状态校验，测试覆盖）：候选（`webapi_finding`）可引用本任务任意 Repeater 证据；黑板事实/Oracle 关闭可引用已发送的；独立验证/复测结果的支持/反证仍只接受**该验证/复测会话自己**产生的新证据（与研究会话的 `webapi_http` 证据一样，Repeater 证据在那里不可作支持/反证）。
- 黑板地图摄取照常并入已发送且有响应的 Repeater 记录（与其它请求一视同仁）。

## 6. 测试
- 原始包解析（CRLF/LF、origin-form + target、绝对 URL、Host 不一致、非法头、Content-Length 重算、非 UTF-8 正文、1MiB 上限）。
- http/https（自签目标照发并标 `tls_warning`）、经出口代理、scope 越界拒绝、DELETE 放行且 `destructive=true`、未决同指纹 409、证据 `source=repeater`、审计、候选引用。
- 前端：三视图往返一致（格式化修改回写 RAW）、多标签持久化、从证据/漏洞卡发送到重放、解码区、遮蔽导出。
