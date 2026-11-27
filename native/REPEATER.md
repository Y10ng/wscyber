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

## 3. 发送（后端）
- `POST /api/webapi/tasks/{id}/repeater/send`
  ```json
  {"target":{"url":"https://10.0.0.8:8443"},"raw_base64":"...","tab":"t1","mask":false}
  ```
  - `raw_base64` 为原始请求字节（请求行 + 头部 + 空行 + 正文；接受 CRLF 或 LF）。请求行目标为绝对 URL 时以它为准；为 origin-form 时必须给 `target.url`，拼接为完整 URL。两者都给且 origin 不同 → 422。
  - `tab` 为前端标签标识（≤64 字节，仅用于证据归属与审计展示）。
  - 正文按原始字节发送（可非 UTF-8）；服务器忽略请求里给的 `Content-Length` 并按正文字节重算，响应体 `content_length_recomputed: true`。
  - 校验沿用一键重放：不允许 `Transfer-Encoding`/`Connection`/`Proxy-Authorization`；头名/值合法；`Host` 与 URL authority 不一致 422（URL 是唯一 Host 来源）。
- 授权：与 `webapi_http` 同一 `httpPolicyDecision`，每次现读；`scope=origins` 越界 403 + 记 `denied` 证据（同现有语义）。**人工动作不做审批拦截**（11-27 用户确认）：DELETE/破坏性方法照常发送，响应带 `destructive: true` 提示，审计 `repeater.send` 如实记录方法与目标。
- 发送与存证复用 `requestRecorder`（同一 claim→send→finish）：证据 `source=repeater`、`session_id="repeater"`、`turn_id=<rp_ id>`、`call_id=<tab>`；未决保护、unknown、不重试、限频语义与模型请求一致（同指纹未决时 409 `unresolved`）。
- 出口：任务生效出口代理、证书放宽（`tls_warning`）、AIA 补链、超时 30s、响应体上限 64KiB 全部与 `webapi_http` 相同；响应返回 `egress_proxy`。
- 响应 200：`{evidence_id, status, sent, http_status, elapsed_ms, request_bytes, response_bytes, capture_truncated, tls_warning, egress_proxy, destructive, content_length_recomputed, response_headers, body_base64}`（正文最多 64KiB，base64 传输）；失败语义同证据状态（`unknown`/`capture_failed`/`proxy_failed` 等，同时给出 `status`）。
- 统一响应大小：请求原始字节上限 1MiB，超 413。

## 4. 解码区（前端）
- 侧栏或底部抽屉：Base64、URL 编码、Hex、HTML 实体、Unicode 转义、JWT 解析（不验签）、Unix 时间戳。选中文本可编码/解码并回填；不调用后端。

## 5. 记录与审计
- 每次发送一条 `webapi_requests` 证据与一条审计 `repeater.send`（方法、host:port（去 userinfo）、状态、耗时、是否破坏性）；不记录口令/正文。
- 输出可被候选/事实/验证引用（与 `webapi_http` 证据同样规则）。

## 6. 测试
- 原始包解析（CRLF/LF、origin-form + target、绝对 URL、Host 不一致、非法头、Content-Length 重算、非 UTF-8 正文、1MiB 上限）。
- http/https（自签目标照发并标 `tls_warning`）、经出口代理、scope 越界拒绝、DELETE 放行且 `destructive=true`、未决同指纹 409、证据 `source=repeater`、审计、候选引用。
- 前端：三视图往返一致（格式化修改回写 RAW）、多标签持久化、从证据/漏洞卡发送到重放、解码区、遮蔽导出。
