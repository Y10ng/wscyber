# 当前状态

只记录现在的状态和下一步；每完成一片改写本文件，不追加历史。历史记录（0.1–0.97）在 tag `legacy-snapshot` 的 `docs/STATUS.md`。

## 当前（2026-11-20）

**首版完整链已用真实模型跑通（R1，11-17 用户授权）：** 产品模型 + 本地靶场 `http://192.168.157.1:8000`，建任务 → 自主探索（18 HTTP、4 候选）→ 3 个候选独立验证均形成判读 → 报告（4 候选 + 3 验证，草稿写入，MD/JSON 导出 200）→ 复测得出结论。各步浏览器可操作。结构化结果见 `var/r1-real/result.md`；截图/导出物在 `var/r1-real/`（主会话不读）。预览库升级前备份 `var/preview/state.bak-20261117`。

R1 发现的两个问题（工具拒绝文案不指明字段、报告列表草稿后仍“未命名”）已分别由 F2（265e883）与 U2e（90dab4c）修复。

**长期方向（11-17 用户提出）：** 企业自动化渗透 Harness（资产登记、周期任务、审批拦截、全工具出口、企业微信/SDL 推送、审计）。分阶段计划见 [roadmap](roadmap.md)。

**预览：** 运行中 http://127.0.0.1:42453/（宿主 http://192.168.157.128:42453/；11-30 从 `b6544fd` 升级到 `1d24d1d`（P6d 之后：单实例锁检查容错、P8 节点隔离默认关闭及其 playwright 路径补丁），schema 14、前端 P6D 未变；升级后 2 条任务/counts/任务设置/模型档与升级前一致，ready 里 `node_isolation={enabled:false,available:false}`，首个 30 秒锁检查无告警；日志 `var/preview-restart-p8/hub-20261130T113906Z.log`；以 `serve --listen 0.0.0.0:42453` 运行，同 state/key/库/`--ui-dir`；wangsu-kimi-latest 部署，开发期不留备份）。旧旗标重开方式：

```bash
cd /root/桌面/wscyber
env -i PATH=/usr/bin:/bin HOME=/nonexistent LANG=C.UTF-8 var/wscyber-hub --local-hub --model-node \
  --listen 127.0.0.1:42453 --access-key-file var/preview/access.key \
  --state-dir var/preview/state --ui-dir var/ui-work/release/public \
  --database-url-file /root/.config/wscyber/pg-dev.url
```

前端增量构建工作区：`var/ui-work`（见 `native/RUNNING.md`）。

**发布 v0.1.0（11-30 用户要求，已完成）：** Docker Hub `yong29/wscyber`（标签 `0.1.0`/`0.1`/`latest`，digest `sha256:9cb55bf8…`，Linux amd64、含 Chromium、非 root 10001）；GitHub `Y10ng/wscyber` main 与标签 `v0.1.0` 已推送。安装最短路径：`docker compose up -d` 后 `docker compose exec hub wscyber-hub user add --admin --username admin`；升级 `docker compose pull && docker compose up -d`。单二进制安装包 `dist/v0.1.0/wscyber-hub_v0.1.0_linux_amd64.tar.gz`（42MB，含 SHA256SUMS/release.json，版本 `v0.1.0` commit `24c7c39d`）。构建：`scripts/release-build.py v0.1.0`（版本须与 HEAD 标签一致；`WSCYBER_DEBIAN_MIRROR` 可换 apt 源）。验证：单二进制对本机 PG 起 `serve`（health 200、首页 200、SIGTERM→stopped），compose 全栈起（ready `version=v0.1.0`、`browser=/usr/bin/chromium`、schema 14、healthy、建两个管理员）。环境事实：本机 Docker Hub 直连不可达，推送走代理 `192.168.157.1:9567` + `crane`（`docker save` 后 `crane push`），daemon 镜像拉取用已配置镜像源。GitHub Release `v0.1.0` 已建（11-30 用户提供临时 token，用完即删），附件：安装包 + SHA256SUMS。

**已知问题：**
- 原生终端等工具无强制出口；只有 `webapi_http` 强制 origin（roadmap B2）。
- 历史记录的事件持久化偶发 5s 写锁超时（原测试名已不存在）：09d559f 后整包 `-count=3` 前后均 0 失败，未复现；IMMEDIATE 不保证外部写锁超 5s 时不 BUSY。
- `scripts/cyber-ui-rebuild-check.py` 自检在清理前就失败（release 目录校验），未修；不影响实际 rebuild。
- 时间线“新记录浮出”按钮未在实时追加场景观察过；侧栏徽标为前端反查（每会话最多 4 次 by-session 请求，有缓存）。

## 进度（2026-11-20）

已提交：此前 U2a/U2b/U2c、D1、D2 后端等（见 git log）；本日 D2 前端集成页（c4ee2e4）、B3 审计后端（15cc413）、U2d 漏洞页+报告页（08f8e60）、V1 处置后端（4005fb2，契约 `native/TRIAGE.md`）。均经主会话代码+定向测试验收，前端在演示环境走过用户链。

路线（11-20 用户确认）：新增 **M 挖掘能力** 排在 V2 前——上游可复用循环/Goal 评估器/子 Agent，共享黑板（地图/事实/Oracle）须自建；场景内容自写（[scenarios](scenarios.md)）。M0 真实对比用户稍后自行建任务做。不抓取、不照抄线上 Cyber 平台的模板与提示词。

已提交（续）：V1 前端（548c57e）、M2 黑板后端（d741d40，`native/BOARD.md`）、M1 场景后端（46023e3，`native/SCENARIO.md`）、M4 黑板界面（c901021）；设计需求说明 `docs/design-brief.md`（用户找设计师出总览/漏洞卡高保真稿）；路线新增 K 漏洞卡、D3 改为 SDL 申请单入站 + 工单出站。

已提交（续 2）：M3 持续探索（3a3a260：研究会话走 Goal 评估循环，评估看黑板摘要；默认 8/12 轮；本机演示模型节点不开）、M1 场景前端（6ef1da8）；设计稿 `docs/设计稿.html` 与实现依据 `docs/ui-design.md`（含未覆盖页面统一规则，产品名 WScyber）。

**真实对比时机：** M3 后研究会话为“场景方法 + 黑板 + 持续探索”完整形态，用户可自建任务对比（M0）。已知：评估调用 token 不计入平台用量（上游行为）；评估器遵守提示词约束未经真实模型验证。

已提交（续 3）：OV2 总览后端（b85b1bf）、UI-A 设计基础（8d4fa64：Token、共享徽标、侧栏与漏洞列表按稿、品牌 WScyber）。

已提交（续 4）：K1 漏洞卡后端（9aa24b8，`native/VULN_CARD.md`）、UI-B 总览前端 + 总览 `recent_supported.suggested_severity`（b2703a4）、演示脚本分页用例带正常对照（30985e4）。UI-B 验收记下：总览“待定级 2”跳到漏洞页后列表含已修复/未支持共 4 条（筛选只按等级，未限未修复）；390 宽下 A 区四卡单列偏长。

已提交（续 5）：K1 漏洞卡前端（ffea214，经一轮 7 项纠正后验收：JSON 美化与折叠、紧凑 AI 徽标、窄屏对齐等）。验收记下：同资产其他漏洞不带 AI 建议等级（后端 related 无该字段）；总览资产覆盖“0 天未测”应显示“今天”。

已提交（续 6）：UI-C ①（163e1f5，经一轮纠正：超长单行正文折叠截断、流量详情内边距）——`lib/time.ts` 全站去 AM/PM、任务列表/计划队列按页面骨架、流量详情与候选证据引用改用 HttpPairBlock。预览 11-20 13:29 已重启加载该前端。

已提交（续 7）：后端小修 2d0afe0（漏洞卡 related 带 AI 建议、days_since 0=今天）；UI-C ②（e0ce0f2，经一轮纠正：补回漏洞人工归并入口到漏洞卡、总览“今天测过”、同资产 AI 徽标）。11-20 晚网关曾返回 407 中断执行会话，恢复后同会话续跑完成。

已提交（续 8）：UI-C ③（32c1e7a）：执行时间线撑满、HTTP 详情直接显示请求/响应、全部弹层统一。**UI-C 全站设计语言三批完成**，预览 11-21 03:00 已加载。验收记下：执行视图会显示其它任务的待审批行（待审批未按任务隔离）；处置 Sheet 日期输入为浏览器原生 mm/dd/yyyy。

已提交（续 9）：K2 一键重放后端（b43ce63，`native/REPLAY.md`：人触发、授权现读、越界/危险请求不发送、存证 source=replay、确定性对比、10s 限频、审计 vuln.replay）与前端（a6ded39）。K2 剩余：报告/推送从漏洞卡生成。

已提交（续 10）：K2 统一出口后端（65070d7，契约 `native/NOTIFY.md`、`native/VULN_CARD.md`）：推送标题/链接以漏洞卡为准；卡上人工推送 kind=manual（直接入队、终态后复用同行再推、409 not_configured/false_positive/no_supported/in_flight）与逐字预览；卡片 notify 段；按漏洞卡确定性导出单条/多条报告（MD/JSON `wscyber.vuln_report.v1`，遮盖版）。记下：manual 推过后该键不再自动登记 new；manual 与 new 并发登记可能多推一条（未加锁）。

已提交（续 11）：K2 统一出口前端（e4088c0，经一轮纠正：轮询刷新卡片会覆盖处置表单未保存输入 → 表单只在切换条目或服务端 updated_at 变化时回填）：漏洞卡“推送到企业微信”对话框（逐字预览+证据图、四种提示、409 文案）、“更多”菜单所有卡片可用（推送/导出 MD/JSON）、右栏推送卡（最近 5 条、确认/重试/忽略、未完成时 10s 刷新）；漏洞列表多选导出。主会话演示环境走过：多选导出按显示顺序、未配置只预览、待确认时禁推、忽略后人工推送入队、未保存输入经轮询保留、390/深色。**K2 完成。** 验收记下：@cyber/ui Checkbox 无半选态（部分选中显示未选）；>50 条上限未在演示触发。

已提交（续 12）：M5-0 安全小修（2a6e53a）：调研发现正式模型节点未拦上游 `subagent` 工具，子会话映射不到任务、其终端请求被出口代理按普通对话放行（不受 origins 限制）；现两种节点均拒绝，预览已重启加载。

已提交（续 13）：M5a 子 Agent 认领 Oracle 并行探索后端（30ada10，契约 `native/SUBAGENT.md`，经一轮纠正：会话轮换 /clear、/compact、恢复产生的续接会话曾被 FailClosed 拦截）：只放行 `oracle_explorer`（研究会话、async/sync、O-NNN、每任务≤3），预占→落表→释放，子会话全线归属任务，工具白名单无终端，黑板认领排他，子会话审批经父会话处理，用量计入任务，`GET /tasks/{id}/subsessions`。已知限制：子会话转录 Hub 不持久化（上游按 turn 找会话）；周期任务“上一次仍在运行”与后续自动验证就绪判定未计入子会话。`TestProductModelNativeEntryAndReopen` 基线即偶发失败（约 1/10）。

已提交（续 14）：M5a 补漏（201bae2：子 Agent 每会话≤24 次模型请求，经 ModelRequestPolicy 强制——上游 Continue Run 会覆盖 cfg.MaxTurns；计划任务“仍在运行”与后续自动验证/复测就绪计入 running 子会话）、演示剧本 `subagent-demo [--slow N]`（d1afae7）、M5a 前端（88fe67d，经一轮纠正：认领会话改显示完整 id）：黑板子 Agent 区（运行中 5s 自动刷新）、流量/候选详情/审批卡来源标签、用量“子 Agent”角色。主会话演示环境走过：慢速剧本下探索中→自动转已结束、认领会话完整 id 与说明、流量 O-NNN 标签与端点对应、任务用量按会话 1 研究 + 3 子 Agent、390 宽。**M5a 完成。** 未验：待审批卡子 Agent 标签（演示 approval=off）；候选列表不标来源（摘要接口无来源会话字段）；子会话转录 Hub 不保存（上游限制）。

已提交（续 15）：M5b 后端（d0c91d9，契约 `native/AUTHZ.md`；o-latest 执行会话读码时被安全分类器拦截 5 次〔cyber〕，用户决定改派 kimi 完成）：账号占位符 `{{cred:<id>.username|secret}}`（发送前替换、工具结果回替 secret；首条消息与计划验证/复测只给凭据 ID + 占位符，**测试账号明文进入会话事件的缺口已关**）；`webapi_authz_compare`（已发送证据换身份/匿名 1–4 变体、同一策略与存证、需审批不发送、hint 只作线索）；`GET /tasks/{id}/authz-compares`；补 M5a 旧库阶段 {41,37}。行为变化：关联资产的口令密钥读不出时该任务 `webapi_http` 全部不发送（无法替换/回替）。

已提交：M5b 演示剧本 `authz-demo`（71fb97d）、M5b 前端（20264a4，经一轮纠正：账号 ID 挤占用户名）：资产凭据 ID 与复制占位符、手动验证/复测账号占位符块（与后端逐字一致，6 组夹具核对）、流量身份对比小节与变体反查、时间线摘要。主会话演示环境走过：资产账号卡、流量“身份对比”标签、原请求小节（匿名被拒绝 401 / 用户 B 与原请求相同 200）、变体反查。**验收发现**：流量视图“遮盖敏感值”只遮敏感头，登录请求正文口令仍明文显示（既有缺口，M5b 后更显眼）→ 已修：后端 70af17f（证据详情/列表 `mask=1` 口令换占位符、省略原始 protobuf、图片默认遮盖口令）+ 前端 22a02cd（各证据视图开关接后端遮盖，显示“已遮盖口令 N 处”）；演示环境核对登录正文显示占位符、开关开时整页无口令明文。未验：hint 其余三态与 replay 标签（演示无数据）；构建脚本 Node 堆 768MB 在 Vite 阶段 OOM（执行者临时调大后还原，需另处理）。

已提交（续 16）：M5c 后端（b8afb6a，契约 `native/BROWSER.md`）：本项目注册 `playwright`/`katana`（复用上游实现），每会话独立无头 Chromium + 本机中继按调用注入出口令牌，流量经 B2 按任务策略放行/拒绝并记 `tool=browser|katana`；调用间后台请求不发送；绕过参数（--proxy-server/--cdp/--headed/attach、katana -proxy/-chrome-ws-url）拒绝；approval=all 挂起、high_risk 新规则；不运行时下载浏览器。依赖新增 107 模块（许可：MPL-2.0 3、UNKNOWN 1〔chainreactors/neutron〕），经 goproxy.cn 镜像获取、sum.golang.org 校验保留；Hub 二进制 69.8MB→124MB。已知限制：DNS/WebRTC/QUIC 只靠启动参数关闭未逐项验证、WebSocket 内层帧不记录、每会话一个 Chromium 无上限。

已提交 M5c 演示剧本 `browser-demo`（3c9ae4a）与 M5c 前端（aa13303：流量“工具出口”页签、终端/浏览器/爬虫标签与筛选、详情工具名与拒绝原文、出口说明文案）。**M5 完成**（子 Agent、多账号对比、浏览器/爬虫）。验收记下两处已修：浏览器后台降噪（1d2d9aa：netlog 定位为搜索引擎预连接，关 PreconnectToSearch 后 4→1；剩余 android.clients.google.com/checkin〔疑似 GCM〕1 条始终被拒，回归测试固定此上限）、工具出口 CONNECT 原文按 authority 形式显示（bfb861a）。构建脚本内存已修（默认 1536MB、`WSCYBER_UI_HEAP_MB` 可调、自动恢复 static/.gitkeep）。

已提交：构建脚本内存（aa994de）。V2（AI 建议等级）已在 K1 完成。

已提交（续 17）：V3 后端（5596eb8）：`POST /vulns/{key}/card/retest` 在代表候选（repro 来源→最近 supported→最近成员）原任务下按当前修订新建复测并由后端启动（与计划后续共用 `startPinnedSession`），409 archived/false_positive/no_member/in_flight（任何来源未出结论且运行中）/no_model，审计 `vuln.retest_request`（申请记录即审计，不新表），卡片 `retest_request` 段与 lifecycle。

已提交：V3 前端（b040e66）：复测卡按钮改为真实“申请复测”、更多菜单入口、进行中行与打开会话、10s 自动刷新至结论、五种 409 卡内提示。执行会话演示环境实测：fix on 后申请→进行中→自动转“本次范围内已修复”，lifecycle“申请复测→复测→已修复”；in_flight、误报提示实测。**V3 完成。** 未实测：archived/no_member/no_model 文案（代码核对）。

已提交（续 18）：V4 运营通知后端（c0b90bf，`native/NOTIFY.md`「运营通知」）：approval_pending（挂起即推、口令占位符+通用遮盖、链接研究会话、已决未发出的 dismiss）、schedule_failed、weekly_digest（周一 09:00，总览 days=7 同口径）；三开关默认关、PUT 省略即保留、不受 require_confirm；补 M5b 旧库阶段 {42,39}（此前漏登记，新增表会使 M5b 库无法升级）。

已提交：V4 前端（74aff07）：集成页“运营通知”三开关与说明、推送记录类别与筛选、待审批记录打开会话。执行会话演示环境实测：开关落库、审批演示产生“待审批”记录、打开会话跳到对应研究会话、类别筛选、深色/390。**V 阶段完成。** 未实测：计划失败与每周摘要（演示难触发，代码核对）。

**验收发现**：审批挂起时登记 approval_pending 偶发 `SQLITE_BUSY`，该条提醒静默丢失 → 已修（b3bb495）：根因是 webapi deferred 事务先读后写，在 Hub 原生连接写入时升级写锁立即 BUSY（busy_timeout 不生效）；登记先取写锁、入进程内队列重试至成功或审批已决（重启会丢未落库的登记，已写 NOTIFY.md）。

**webapi 事务改 IMMEDIATE** 已完成（09d559f）：盘点 27 个事务入口，修复前仅通知去重登记、手动推送入队两处先读后写会立即 BUSY（两连接测试复现），DSN 加 `_txlock=immediate` 后等待成功；无显式只读事务。

**11-22 用户定方向**：全部存储迁 PostgreSQL 并删除 SQLite（全新开始、不导旧数据），共享库 + tenant_id + RLS，两级角色（管理员/普通用户），外部连接串（开发用本机 PG18）。P0 设计已完成（4cc8684，`native/POSTGRES.md`：原生存储用 overlay 整文件替换为 PG 版、bun/migrate 基线、tenant_id+RLS、P1–P7 拆片）；用户确认：编号/推送/SLA 按租户、模型全局；用户单租户、管理员可切换；口令登录、密钥只给节点。本机 PG18 已启用并建 `wscyber_dev` 角色与演示/预览库。**部署与更新**设计已完成（a8240b2，`native/DEPLOY.md`）：单静态二进制（前端 embed，`serve --database-url-file` 即可运行）与 Docker 镜像同源，一条命令升级；决定：GHCR 公开（首发前须完成许可核对）、反向代理终止 TLS、默认 8080、不做自动更新、允许 `.github/workflows/`。

**P1 PostgreSQL 基础设施已完成（52ccdf9）**：`native/pgschema`（连接串解析不泄露口令、拒绝超级用户/BYPASSRLS、单实例锁、迁移运行器、启动序列）、`0001_baseline.tx.up.sql`（54 表、tenant_id 默认值/继承触发器、RLS 策略已建未启用、默认租户）、`native/internal/testdb`。（P1 首个会话因额度中断、续跑被安全分类器拦截，按用户选择新会话限定读码范围后重做完成。）记下：`go mod tidy` 因网络未跑完，go.mod 手工整理，网络通时补跑确认；P3 合并 cmd 层 `loadDatabaseURL` 与 `pgschema.ResolveDatabaseURL` 为一份。

**P2 已完成（3d2d7a2，分支 pg-migration）**：overlay 改为清单驱动整文件替换（上游源/派生副本哈希校验）；上游原生存储三文件 PG 版 + `store_pg_identity`（每事务 set_config 身份，无身份＝system+default）；事件/制品游标 advisory lock；排序 `COLLATE "C"` 等价 SQLite 字节序；契约测试 32 个。记下（P5 必须处理）：上游 `events.go` 直接用 `s.store.orm` 查游标、后台一律 `context.Background()`，RLS 启用后与非默认租户会话冲突。

**P3a 已完成（1b0aa7e，分支 pg-migration）**：webapi 存储迁 PG——read/write 助手（每事务身份 GUC、写事务全局 advisory lock 复现单写者）、SQLite 方言全部改写、99 处 `COLLATE "C"`、删阶段机制与 19 个升级测试、busy 测试改写为 PG 锁语义、新增并发测试；`./webapi` 全过（主会话复跑 90s 通过）。行为变化：读不再排在写后面；等锁上限 10s；父行不存在的子行插入被触发器拒绝（验证/复测/报告 PUT 已映射回 404）；Oracle 事件 ID 改为可排序格式代替 rowid。

**P4 已完成（5cc49f0）**：SQLite 残留清理（Hub 闭包已无 sqlite/libc，`go mod tidy` 补跑；许可清单删 8 个不可达模块，新增 `scripts/cyber-dependency-check.py` 核对 214 模块完全相等），文档改为 PG 现状。**迁 PG（P1–P4）完成。**

**平台功能与打磨阶段（进行中，并行）**：**F1 已修（1c40681）**：Profile 的 Load/Close 串行，未加载的 Profile 不计活跃资源，端到端测试 ×20 稳定；**F2 已完成（6ff2ce1）**：工具参数错误逐条指明字段路径（规则不变）、推送并发去重测试固化、审批取消状态统一为 `canceled`；**R2 已完成（d5ae782）**：迁移 0002，审批记录落库（重启遗留 pending→cancelled 并审计）、运营通知登记改表驱动（重启后继续）、按任务/会话过滤的审批记录接口；“执行视图混入其它任务待审批”确认在前端（App.tsx 把全部在线会话的 pending 传给当前任务），待 U2e 后修；**U2e 已完成（f0f4dc1）**：390 顶栏、Oracle 编号字体、用量按角色排序、待定级跳转、审计“全部动作”、报告标题静默刷新、归档计数即时、工作区高亮“任务”；验证时间线复核已撑满无需改。

**P3b 已完成（03181d8），pg-migration 已合回 main（d993f54）**：Hub 两种启动形式都经 `pgschema.Start`，无连接串即失败，单实例锁看门狗；演示环境每次 up 重建 `wscyber_demo`，五个剧本在 PG 上全部通过；主会话演示环境复核（selftest --chain、approval-demo 后总览/漏洞/审计/任务执行视图正常，数据均 tenant=default）。**预览已切到 PG**（11-23 03:10 升级到 fbee7d8，schema 2）（`wscyber_preview` 库，全新开始；旧 SQLite 数据随 state 备份在 `var/preview/state.bak-sqlite-*`，旧二进制 `var/wscyber-hub.prev-sqlite`）。

**D1 单二进制运行形态已完成（4da5710）**：`wscyber-hub serve`（前端已嵌入、默认 127.0.0.1:8080、自动生成 access.key、连接串文件只解析不连接）/`version`/`healthcheck`，旧旗标形式不变，可出静态二进制（strip 后约 103MB）；部署线到此暂停（用户定）。D1 记下：正式模型节点在 ready 后、节点 Profile 未加载完就收到停止信号时以 1 退出（既有问题，未修）；P3 接 PG 时连接串文件读取/权限只保留 cmd 层 `loadDatabaseURL` 一份，未配置连接串须启动失败，`buildinfo.SchemaVersion` 接迁移最大版本。

**B3 审计页前端**已完成（deb1603）：配置组“审计”，操作者/动作类别/资产/日期/关键词筛选、分页、展开 detail 与打开关联任务/资产。预览已升级到 deb1603（state 已备份）。

U2b 验收时记下的缺口：原侧栏的会话重命名/删除、非 Web/API 普通对话会话入口未迁移；工作区顶栏未放 token 合计与待审批；侧栏任务计数在归档后要等切页/60s 才更新；验证会话时间线下方空白未撑满；进入任务会话后侧栏仍高亮原页面。

## 当前补充（2026-11-23）

**用户真实任务早期失败已定位到 HTTP 传输阶段，尚未恢复：** Astra 只读排查确认模型已返回工具调用、黑板读取成功；首条 `webapi_http` 发送/接收错误被记为 `unknown`，随后未决 HTTP 保护阻止下一次模型调用。旧代码丢弃底层错误，无法追溯是超时、DNS、TLS 或其它传输问题；不归因于模型提供方。脱敏诊断见 `var/startup-failure-debug/diagnosis.md`。

**HTTP 错误可诊断性补丁已完成（ef1751a），经用户授权部署预览：** `http_tool.go` 将发送/响应头与响应体读取失败按固定安全类别写入现有 reason，不输出底层错误原文或秘密，不改变 unknown/sent/防重发/模型阻断逻辑，不追填历史数据。新增分类、防泄露及本机断连/短响应体落库回归；主会话复跑 9 项相关定向测试通过（7.238s）。Astra 部署前确认无活跃执行，完成备份/构建/重启，ready、health 与版本核验通过，结构化结果见 `var/http-diagnostics-deploy/result.md`。该诊断片未做浏览器验收或真实调用，本身不修复底层故障；后续用户授权的 TLS 定位与新目标复测见下段。原任务 unknown 保留，不自动重跑或清空。

**TLS 缺链定位与修复复测完成（a6dd8bc）：** 真实诊断确认目标只发叶证书；用原系统 CA 库补齐两级中间链即可严格验证通过，并非 Linux 缺根。HTTP 发送路径新增 AIA 自动补链，材料只作 intermediates，保留域名/有效期/serverAuth/系统根校验；主会话复跑补链、拒绝不可信证书、HTTP unknown 与 Replay 等定向测试通过（8.957s）。用户明确允许补链 URL/HTTP 跳转不逐次确认及不受任务 origins 限制，例外与限制已写 AGENTS/RUNNING。已备份并部署；Astra 以用户最新地址新建 `tls-retest-9da74546de43`，真实产品模型只调用一次 HTTP：`completed / sent=true / HTTP 200`，回合正常 completed，无 error/unknown/子 Agent，最终 idle。会话链接 http://127.0.0.1:42453/sessions/adc3a95c76c1be1a 。结构化结果 `var/tls-fix-deploy-retest/result.md`；主会话不读取原始资料。未访问换址前目标、不修改历史 unknown；仅首请求验证通过，不代表全部新挖掘能力已实测。

**任务删除已完成（后端 9b66b98、前端 605a2a0，契约 `native/TASK_DELETE.md`）：** 用户定语义“删任务本体，留审计与漏洞”。`DELETE /api/webapi/tasks/{id}`：运行中 409；先经原生 `Sessions.DeleteSession` 删全部任务会话，再单写事务删 28 类业务表；审计/推送/审批/计划运行保留并置空 `task_id`；只删本任务漏洞成员（空人工条目与无资产候选 `finding:` 处置随删）；同事务登记 `task.delete`。前端行菜单“删除任务”+ 勾选确认。主会话演示环境亲自走过：菜单 → 未勾选禁用 → 删除 → 列表与侧栏计数 2→1；API 删除全链任务（会话 8、HTTP 22、候选 4、验证 4、报告 1、复测 2），GET/再删 404，漏洞与用量归零，审计两条 `task.delete`。已知：会话删除中途失败会留“任务在、部分会话已删”的状态（重试幂等完成）；`raw_artifacts` 不清理。审计页补 `task.delete`/`tls.aia_fetch` 动作名与“证书补链”类别（be45103）。

**TLS 补链审计与超时预算（928d955）：** 每次实际 AIA 获取（含被拒地址）登记 `tls.aia_fetch`（system，只记 host 与固定结果枚举，缓存命中不登记，覆盖 webapi_http/身份对比/一键重放）；预算：拨号 10s、建连总上限 20s、补链总 8s、单次 5s，补链未完成归新分类 `tls_chain_incomplete`（不再误报 `timeout`）；顺带修复自定义 DialTLS 握手可无限挂起、请求放弃后补链仍出网。AGENTS 例外条款已同步。未用真实目标复测。

**真实任务复盘与放宽限制（11-24）：** 用户真实任务由 wangsu-kimi-latest 只读复盘（`var/real-tasks-review/result.md`，主会话未读数据）。主会话逐条判断后按“不过度收紧”原则只做放宽（7fd5bbd）：去掉结果工具无依据的条数/字数上限（证据 16、步骤 3、修复 3、各字数），保留字节上限与 marks；模型可见 HTTP 响应由 4KiB 扩到上游传输预算内（约 48KiB，存证仍 64KiB，截断如实标记，中文截断不再误判为二进制）；模型工具未知/无关字段忽略（非法值仍报错，人用接口仍严格）；研究会话误用验证/报告/复测工具时拒绝文案指明下一步（按会话过滤工具定义无扩展点，未做）；漏洞卡 curl/重放按实际步数。演示环境 selftest --chain 全链 4 候选通过（曾因工具结果超上游 50KiB 投影截断丢失 1 个候选，已修）。验证首条消息提示词已同步去掉“1–3 个请求”（8d046ef），预览已升级。

**11-24 合入 main 并推送；界面交外部模型打磨：** 用户安排其它模型（Gemini）只改前端打磨 UI，交接说明 `docs/ui-polish-brief.md`（只改 `native/ui/source-overlay`、在 `ui-polish/*` 分支分小提交、附 `docs/ui-polish-notes.md` 与截图）。主会话届时按页面审阅 diff、演示环境验收后合入。之后用户用更真实复杂的项目测试。推送前已改写未推送历史，去掉 AGENTS 中的模型网关完整地址（备份分支 `backup/pre-rewrite-20261124`，仅本地）。

**UI-H1 任务工作区整理（11-25，用户反馈 6 项，ds-flash 实现，一轮纠正）：** 进入会话不再自动收起主菜单；会话类型解析期间只显示加载圈，不再先闪控制流；会话工作区底色改白（`.workspace-surface`，深色 #111114），与其它页一致；任务内导航按用户选定方案重排——顶部页签“时间线 / 控制流 / 流量 / 黑板 / 候选 / 报告 / 用量”为唯一视图导航，删除时间线左侧筛选栏，时间线上方只留“全部/模型/工具”+ 多轮时的轮次下拉，布局改容器查询（≥880 两栏）；验证/复测/报告会话栏内有“时间线 | 控制流”切换；漏洞卡关键请求逐步展开收起（≥2 步有全部收起、长内容底部“收起第 N 步”）；快速接入 Agent 改为居中弹窗（原下拉在侧栏底部被裁切）。顺带修：时间线视图输入框去掉控制流用的左缩进、请求/响应原文 4 位行号不再折行。主会话演示环境复核 1440 时间线/控制流/流量/候选与无闪现。记下：<1536 宽 TaskBar 页签换到第二行；演示无多步漏洞，“全部收起”与待审批定位未实机点；候选列表状态列对已支持的候选仍显示“候选”（既有）。外部模型打磨暂停；前端执行模型改为首选 `wangsu-chat-gemini-flash`（11-25 两次实测：两个网关均映射到 `gemini-3.7-flash` 并返回 model_not_found，仍用 ds-flash）。预览前端已重建（含 UI-H1、UI-P1、UI-H2；旧产物备份 `var/preview-upgrade-uih1/`）；11-25 13:42 UTC 应用户要求改用 `serve --listen 0.0.0.0:42453`（同 state/key/库/`--ui-dir`），宿主 Windows 经 http://192.168.157.128:42453/ 访问，明文 HTTP、仅 access key 保护；日志 `var/preview-upgrade-br3/hub-serve-20261126T031928Z.log`。恢复仅本机时换回下方旧旗标命令。注意：Hub 缓存前端，重建后必须重启，否则白屏。

**UI-P1 全站打磨第一轮（11-25，ds-flash，一轮纠正）：** 主会话演示环境走查全站（1440/2048/390、深色）后修 9 处：HTTP 原文行号与正文留 1ch 空隙、只在放不下时断词；任务候选列表显示最近一次独立验证判读（模型判读徽标，无判读仍“候选”）；候选/报告/资产宽屏首次进入自动选中第一项（不抢焦点，外部定位优先，窄屏不选）；漏洞卡一键重放/复制 curl、集成发送测试在缺前置条件时悬停/聚焦提示原因；黑板无 Oracle 时显示居中空态 + 提出 Oracle；总览风险态势加“未定级”卡；<768 任务/漏洞列表改行列表（≥768 表格不变）；流量表结果列对齐。主会话复核 1440 候选/报告/黑板/时间线详情/总览（亮暗）与 390 任务/漏洞列表。记下：2048 宽候选详情正文限宽后与右栏间留白约 370px（未改）；演示数据无“无判读候选”，该分支只按代码路径确认。

**UI-H2 工作区分区卡片化 + 默认控制流（11-25，用户反馈，ds-flash，一轮纠正）：** 任务内页签改为“灰底画布（新变量 `--canvas`）+ 白卡片”，与漏洞详情页、列表页同一层次：候选/报告列表与详情各一卡，时间线与右详情两卡、底部输入框与卡片对齐且不再有白底横带，流量记录表与请求响应两卡（分割手柄在间距内），黑板统计+子页签一卡、Oracle 列表/详情两卡，用量合计/按会话/按模型/按日期分卡；控制流（原生）不变。页签顺序改为控制流第一，进入任务及验证/复测/报告会话默认控制流；“待审批 N”仍跳时间线定位。主会话复核 1440 候选/报告/时间线/流量/控制流与深色时间线。

**UI-P2a 趋势曲线与请求/响应等高（11-25，用户反馈，ds-flash，一轮纠正）：** 用户在 Windows 正常缩放下确认字号合适，不改字号。总览风险态势按设计稿改为单调平滑曲线（Fritsch–Carlson，不越过数据点）+ 面积 + 数据点（>45 点不画）+ 悬停竖线与放大点，点与日期标签按日列居中；请求/响应并排时两框等高，任务流量页两框各自滚动、随分割手柄变高，漏洞卡/时间线只等高。演示数据只有当天有漏洞，曲线形态只在 7 天视图看得出。

**UI-P2b 弹层白底、资产页卡片化（11-25，ds-flash，一次通过）：** 主会话走查新建任务/新建资产/SLA/定级抽屉/推送/更多菜单与 520 宽后修：弹窗、抽屉、下拉面板内容层由画布灰改为卡片白（深色 #111114，与设计稿抽屉 `--bg-surface` 一致，CSS 变量覆盖、不改组件）；资产列表改为白卡片与详情同层次；漏洞卡步骤摘要窄屏不再把状态码拆行。走查中其余弹窗结构、窄屏布局无明显问题。

**B-R3 真实任务复盘遗留（11-25，o-latest，一次通过）：** ① `webapi_http` 工具结果与证据详情 `capture` 增加 `response_body_bytes`（实际保存的响应体字节数）与可选 `content_length`（响应头声明值），从已存 Flow 现算不加列，工具描述写明 `preview_truncated` 只指预览截取——针对复盘 P3（正文异常短时模型误以为被截断、转用终端 curl 绕开证据）。② 持续探索评估调用计入用量：正式模型节点包一层 Provider 识别上游 verdict 评估调用，按认领原文唯一匹配归属研究会话，写新表 `webapi_eval_usage`（迁移 0003，schema 3），任务/全局/任务列表/总览同口径，用量“按会话”新增角色 `evaluator`；归属不唯一只计全局。主会话复跑定向测试与 pgschema 通过。预览已于 11-26 03:19 UTC 升级到 f8b056d（schema 3，kimi 部署，用户授权；备份 `var/preview-upgrade-br3/backup-20261126T031928Z/`〔旧二进制、在线/停机 state 与 PG dump〕）。

**11-26 三片（主会话验收，均已提交）：** ① UI-T1（470d4c4，ds-flash）任务流量页两张表改 Burp 式可拖动列宽（`useResizableColumns`：拖动/双击贴合/键盘 ±16/localStorage 按来源分键/重置按钮，路径列弹性），HTTP 来源加方法筛选。主会话演示环境亲自拖动 Host 240→540、刷新保持、重置回 240 且清键、行点击选中与详情正常、390 宽表格横向滚动（372/922）doc=390。② B-A1（d850b21，o-latest + kimi 修 stopped 映射）只读聚合接口 `GET /api/webapi/tasks/{id}/activity`（契约 `native/ACTIVITY.md`）：Oracle 事件/事实/候选/验证/复测/报告/研究会话模型最终文字/会话结束统一成 ActivityItem，`at` 倒序 + 不透明游标分页 + 整任务 counts，RLS 同现有读接口；主会话复跑 Activity/Board/Usage/TaskList/Overview/Capability 定向测试通过，vet 仅旧 copylocks 两条；演示 Hub（当前源码构建 `var/demo/wscyber-hub-ba1`，`demo-stack.py up --hub`）实调返回 20 条、按 kind/lane/severity 计数正确、limit=0 与不存在任务 400/404。原把上游 `stopped`（MaxTurns 正常收尾）记为 interrupted 的问题已改（kimi，B-A1f）。③ UI-T2（ab8f56d，ds-flash）任务顶栏 7 页签收为控制流/时间线/黑板/工作区，工作区 188px 二级导航（结果/可观测/统计，带计数，<1024 转顶部横条），记住上次子视图，计数 hook 提到 App 单次请求，删除 WebApiTaskNav。主会话复核 1440 工作区/候选、子视图记忆、token 合计→工作区·用量、768 横条（528×852→navH 42）、390 无溢出（doc=390）、深色。记下：演示数据 4 候选未覆盖已定级人工项；`var/demo/wscyber-hub` 旧二进制仍为 11-23 构建，本日演示用 `wscyber-hub-ba1`。

**B-R4 真实任务复盘后放宽（11-27）：** 用户真实新任务（18 分半完成，2 轮 Goal，3 候选，未用代理）由 wangsu-kimi-latest 只读复盘；主会话逐条核对代码后按“只修平台挡路/少给信息、不评价探索路径”取舍，B-R4 已提交（`0942d02` 后端 + `3fbb57a` 前端）：
- 审批：`high_risk` 下动态展开只对破坏性/解释执行类程序（rm/dd/shred/find/systemctl/eval/sh/bash/tmux 等）审批；curl/wget/数据库客户端/playwright/katana 只按字面参数信号（实测真实任务 15 次 curl 动态展开全部挂起、全部获批后用户关闭审批）。
- `webapi_http` 模型结果附有界响应头（≤8KiB、经遮盖、入 48KiB 预算）；越权对比每变体 ≤2KiB。
- 文本类非 UTF-8 响应按 BOM/charset/meta/常见回退转码预览并标 `preview_charset`（真实任务 25/37 预览为 base64）；原始字节不变，二进制仍 base64。
- 终端/浏览器/爬虫出口记录（`wx_…`）可直接作为事实/候选/验证证据引用（同任务、allowed 且 sent），快照带 `source_kind/egress_tool/egress_preview`，bash 结果末尾附 `egress_records`；前端候选/漏洞卡显示来源徽标、预览与跳转。
- 可修正的 0 发送输入错误（参数、占位符、URL 构造、越界）不再终止本轮；仅缺上下文/无授权/读策略密钥失败/unknown 等仍终止。
- 上下文压缩调用登记为用量角色 `compactor`（迁移 0006，schema 6）。
- 未做（主会话判定）：Goal 完成标准与评估提示词、Oracle 认领纪律、每轮内层 stop_reason 持久化；不因“探索多/换方向”提修复。
- 主会话：全包测试与依赖检查通过；演示环境 `proxy-demo`/`selftest --chain`/`egress-demo`/`approval-demo` 回归通过，`证据引用演示` 剧本可产生引用 `wx_` 的候选并实机验收。未验：真实模型是否会用 `wx_` 引用与响应头、真实压缩用量、浏览器/katana 出口记录作证据、390 深色。预览已升级到 B-R4（schema 6）。

**R-AV 候选自动验证 + AI 初判等级（11-27，已提交 525f72c）：** 用户诉求“候选 AI 自动验证、漏洞等级 AI 初步定级”。任务级开关 `auto_verify`（默认开，`PUT /tasks/{id}/auto-verify`，审计 `task.autoverify`）；研究一轮结束（RunEnd，含 Goal 每轮）与候选保存（研究空闲时）唤醒串行队列，每任务同时 1 个，按编号顺序把尚无同修订判读的候选走与人工验证完全相同的服务端路径（抽出 `startVerificationSession`，计划后续共用）；失败/无判读/中断只记一次不重试（迁移 0007 两表，schema 7）。生效等级 `effectiveSeverity`：人工 triage 优先，否则最新验证 `suggested_severity`，返回 `severity_effective`/`severity_source`，列表/资产/筛选/计数/总览/推送标题/SLA 逾期统一按它；`PUT triage` 空串回落 AI。`GET /vulns` 加 `task_id=` 过滤（工作区漏洞 tab 用）。执行者自决：候选按编号排序、SLA 也按生效等级、canceled 不挡重开、会话结束无判读记 failed(no_result)。主会话：全包测试通过；演示 `selftest --chain` 4 候选依次自动验证完成（3 supported/1 inconclusive），开关关闭不触发、重开恢复；`proxy-demo`/`egress-demo`/`approval-demo` 回归通过。未验：真实模型 Goal 多轮触发时机、Hub 重启中断路径、跨任务并发排队。前端未做（开关、AI/人工徽标、全部验证按钮、工作区漏洞 tab）。

**R-RP Repeater（11-27，后端已提交 fd5b6a4）：** `POST /api/webapi/tasks/{id}/repeater/send` 解析原始包（CRLF/LF、origin-form+`target.url` 或绝对 URL、Content-Length 重算、头校验同一键重放、≤1MiB），复用 `requestRecorder`（证据 `source=repeater`、同指纹未决保护、unknown 不重试），出口代理/证书放宽/AIA/30s/64KiB 与 `webapi_http` 一致；人工动作不走审批拦截，DELETE 照发并标 `destructive`，审计 `repeater.send`；证据可被候选/事实引用。主会话：全包测试通过；演示冒烟（普通 GET、DELETE、越界 denied、Host 不一致 422、自签 HTTPS 经 SOCKS5 代理）通过。契约 `native/REPEATER.md`。顺带：`internal/buildinfo` 测试 schema 改为跟随迁移版本；proxy-demo h 只取本步 HTTPS 证据（R-AV 自动验证会在同任务产生证据）。前端已提交 be1cc7f（多标签、左右两栏、RAW/格式化/HEX、响应美化、解码 Sheet 插入光标处、遮蔽仅显示、从流量/出口记录/漏洞卡发送到重放；两轮纠正）。未目测：502/409/413 失败文案、HTML 渲染、表单/XML 美化样本、原始 TCP 记录无入口。

**R-AV 前端（11-27，已提交 c52bcb3）：** 任务栏策略弹窗“研究结束后自动验证候选”开关（切换即存、失败回滚）；候选行自动验证徽标（待验证/验证中/失败）与详情“AI 初判/人工定级”；“全部验证”串行按钮带进度；工作区新增“漏洞”tab（`vulns?task_id=`）；全局漏洞页与漏洞卡显示等级来源。主会话演示环境看截图：漏洞 tab 4 条含 AI 初判低/中危与未定级、开关 Popover、候选状态正常。未目测：started/failed 徽标（演示验证 <1s 且总能给出判读）、开关保存失败回滚、候选列表自动轮询（后台验证完成后需手动刷新）。

**UI-RV 用户反馈三处（11-27，已提交 dc68332）：** 重放改为共享工具条（发送/目标/解码/遮蔽）+ 左右等高标题行 + 两栏正文，1440 实测标题与正文首行对齐 0px；请求/响应“美化”改为 HTTP 原文只格式化 body（JSON 缩进、表单逐行、轻量着色），请求美化可编辑回写 RAW，删除头部表格表单；工作区漏洞 tab 点条目在工作区内打开 embedded 漏洞卡（容器查询 ≥1100 并排，上/下一条、← 漏洞返回、“在全局漏洞页打开”才跳主菜单，同任务发送到重放留在工作区），全局页不变。预览已重启加载。

**UI-RV2 / UI-TY / UI-CF（11-27，用户使用反馈，均 ds-flash、主会话截图验收后提交）：**
- UI-RV2（a5e2445）：重放行号、可拖动分隔、响应 `RAW|美化|渲染|HEX`、提示不占正文、响应自动/手选编码（BOM/charset/meta/UTF-8→GBK）与请求 UTF-8/GBK（未改动按原字节发送、编不进报错定位）、离开回来与刷新后保留响应（内存 + 证据回取）、区域 Ctrl/Cmd+A（重放、HttpPairBlock、工具/Markdown 代码块）；演示目标加 `/api/gbk`。
- UI-TY（da1a8b2）：阅读区统一层级 `.ws-read-l1/l2/l3/body`（候选、报告、漏洞卡、验证复测、黑板）；时间线去掉指向研究会话自身的“打开会话”，按类型显示打开验证/复测/报告会话；子 Agent 会话 Hub 不存，改为“查看探索方向 O-xxx”定位黑板。
- UI-CF（d0b43f3）：控制流分 `流程图|对话流`（localStorage 记忆、各自滚动）；流程图按轮区块（最近一轮展开）、紧凑 64px 节点（调用与结果 anchor 合并为一张卡，研究第 1 轮 31→17 张）、摘要按工具、右侧详情 Sheet（JSON 缩进、区域全选、上一个/下一个）；对话流不嵌流程图。未目测：进行中/中断状态点、bash 非 0 exit 摘要、board claim/close 摘要。
预览已重启加载（后端仍 be1cc7f）。

**AP 审批规则与模型判断（11-27 用户提出并定）：** 审批条例可自设、审批记录有专门入口、规则/人工/JEV 模型三者协调。设计与契约 `native/APPROVAL_RULES.md`：判定顺序 范围 → 自定义规则（全局/资产/任务，最严格优先，可覆盖内置与档位）→ 内置规则（带 id，可逐条停用，分硬/软）→ 档位默认 → 人工；命令按调用逐条判；从审批一键生成规则草稿；拒绝可填说明回传 Agent；独立“审批”页（待审批/记录/规则 + 试一试）。用户定：分两期（AP1 规则+审批中心+无人值守；AP2 模型判断）；JEV 用公司内部部署，接口地址/模型/密钥可配，放“模型”页；无人值守任务需人工的操作直接拒绝并记录、配了推送就推送。同日用户补充定调：**审批是可选能力，默认关**，开了也不能什么都拦——默认档位 off，`high_risk` 只拦硬规则（rm -rf/DROP/DELETE 方法等），关键词类软规则默认停用；被拒只是本次不执行，不锁轮。**AP1 后端已提交 1a62785**（o-latest，三轮纠正：命令正则按调用匹配、默认关+软规则默认停用、发送前复核改记不阻断的 denied）。主会话审：判定代码、全包测试、演示 approval-demo/selftest --chain/egress-demo 回归、默认值实测。未验：无人值守在演示环境端到端（无计划任务剧本，Go 测试覆盖）、真实企业微信。演示 Hub 尚是纠正 2 二进制（纠正 3 待下次重建）。**AP1 前端已提交 cd20ad1**（ds-flash，两轮纠正：内置类别文案与列宽、待审批卡任务名、记录工具短标签、决定方按最终结果）。主会话演示环境亲自走：待审批卡 → 批准并添加放行规则（预填正确）→ 规则页可见；带说明拒绝 → 记录抽屉可见。**预览 http://192.168.157.128:42453/ 已升级到 cd20ad1（schema 8）**，3 个任务策略不变（均已有策略行，无默认档位变化）。

**AP2 审批判断模型（11-28，用户：手上暂无 JEV，先把能力做好）：** 后端 c3f8ba3（o-latest，一次通过）、前端 c74b38f（ds-flash，一次通过）。判断模型支持 JEV（内部地址可配）与 OpenAI/Anthropic 兼容或沿用研究模型；只处理灰区（启用的软规则、全部人工档位、交给模型规则），硬规则与自定义规则不经模型；放行/转人工/拒绝，不可用默认转人工、无人值守一律拒绝；同调用 10 分钟复用；用量角色 judge；默认关。主会话演示环境亲自走：开模型判断 + 启用软规则 → 试一试 purge-demo 交给模型 → 调用模型试判得模型拒绝；`judge-demo`（研究模型 / 模拟 JEV 两种来源）三条请求放行/拒绝/转人工获批。未验：真实 JEV 与外部大模型、Anthropic 后端、正式节点模式下沿用研究模型、cached/error 记录的界面。**预览已升级到 c74b38f（schema 9）**。下一步：用户使用反馈（审批相关）；有内部 JEV 后在模型页配置测试连接。

**登录与多租户（11-28 用户启动）：** 用户定：11-22 后新增配置全部按租户；研究模型按用户配置（会话用所有者的模型）；业务数据按用户隔离（普通用户只见自己的任务/资产/会话/漏洞，管理员看全部，租户只共享设置）；两级角色；先只做用户名口令。权威设计 `native/TENANCY.md`（fd7e1d2 / a121af1，拆片 P5a→P5b→P5c→P6a→P6a2→P6b→P6c→P6d→P7a→P7b→P8）。**P5a 已提交 0ccf2d6**（迁移 0010：70 表强制 RLS、can_see 收紧、单行设置按租户、漏洞编号租户计数器、引用同租户触发器；两租户表驱动测试 + 变异自查；演示全剧本回归）。**P5b 已提交 d077b6e**（身份链路、Connect/WS 携带身份、108 路由两租户表驱动、演示 tenant-idem）。**P5c 已提交 971bfaf**（后台任务按租户，演示 tenant-demo 两租户各自计划→研究→自动验证→推送到各自 Webhook）。**P6a 已提交 ec72ab0**（新包 native/auth 口令登录、会话期限、锁定、禁用即断线、管理员租户切换、CLI、审计 actor；主会话 curl 抽查 alice/bob 各见本租户、错口令 401、访问密钥浏览器登录 400）。11-28 晚执行会话改走全局 uag 网关（专用网关额度用尽）。**P6b 已提交 a6bd2d3**（登录页、首次改口令、租户切换、账户菜单、全部租户提示条、多标签期望租户头；主会话看截图验收）。**预览已升级到 a6bd2d3（schema 11）**，首个管理员 `admin` 口令在 `var/preview/admin-password.txt`（0600）。遗留到后续片：普通用户侧栏仍显示全局模型档切换（P6d 改我的模型）；全部租户视图“新建任务”按钮未禁用（409 有提示，P7b 处理）。**P6a2 已提交 e46cf10**（用户内隔离，迁移 0012）。**11-29 用户最终定调：个人工作区**（不叫多租户；建用户即建工作区；普通用户全部功能与设置个人化、看不到别人；管理员看全部并管理用户；TENANCY §16）。**P7a 已提交 cadb205**（用户管理接口、工作区、迁移 0013）、**P7b 已提交 8936058**（用户管理页、工作区切换器、去掉租户字样）。**预览已冷启动升级到 8936058（schema 13）**——此前预览 Hub 在内存紧张时因 PG 单实例锁检查超时自行停止，待修：短暂超时应重试而非立即停机。**P6c 已提交 0af82c7**（我的模型后端：每用户多档加密存库、每所有者一个模型节点、切档只影响下一轮、无模型 409 与计划/自动验证失败通知、平台默认档默认关闭、用量 by_user、cyber.yaml 导入；迁移 0014）。**P6d 已提交 b6544fd**（我的模型前端：三页签、个人档增删改测切、所有前端发起的会话改用本人节点、无模型前置提示、用量按用户）。**预览已升级到 b6544fd（schema 14）**，旧全局模型配置导入为 admin 个人档+平台默认档，admin 节点 ready。执行脚本已修（7e15b4d：复述写 recap.md、API 错误不算完成、10 分钟后同会话续跑）。**单实例锁检查容错已提交 44b7a11**（kimi）：`InstanceLock.Check` 只在确认未持锁时返回哨兵 `ErrInstanceLockLost`，查询超时/连接错误原样返回；看门狗确认丢失立即停服，其它错误连续 3 次才停、成功清零（单次数据库变慢不再停服）。未实现坏连接自动重建锁，真断线仍会在约 3 个检查周期后停服；预览尚未部署该二进制。**P8 节点隔离已提交 8e6c92c**（o-latest）：可选 `--node-user`/`$WSCYBER_NODE_USER`（默认关）；配置后终端外部命令、shell 重定向、PTY（tmux 会话/窗格）与 Chromium 以节点用户运行（root 用 Credential/setpriv，非 root 用 `sudo -n -u … -- env -i`），读不到 state-dir 密钥与连接串文件，启动自检失败只告警并记 `node_isolation.available=false`；终端子进程环境改白名单（不再带 `DATABASE_URL`/`WSCYBER_*`，开关都生效）；playwright/katana 只接受 http/https（拒绝 `file:` 等本机读取）；节点工作根 `<state-dir 父目录>/wscyber-node-work`（2770），proxychains 配置与 CA 证书副本对节点用户可读；DEPLOY §14 给系统用户/组/sudoers/systemd 与容器限制。验收：定向测试 root+`nobody` 实际跑（id、cat 失败、环境无密钥、tmux、Chromium uid、proxychains 仍生效），主会话复跑新增用例通过；演示环境默认关闭下 selftest/proxy-demo 回归通过，`--node-user nobody` 下 proxy-demo 17/17、selftest/browser/egress 通过。已知残余：所有用户共用一个节点 OS 用户（彼此能读对方节点工作区文件，读不到平台密钥）；katana 在 Hub 进程内（隔离时拒绝本机文件参数，有竞态窗口）、playwright 输出路径由 Hub 写；sudo 形态下 Hub 非 root 发信号路径与 systemd 片段未实测；容器形态只写文档。

## 下一步

1. **（11-22 用户定顺序）先把平台做好，部署更新与登录放后**：P1 ∥ D1（进行中，做完即停部署线）→ P2 → P3（Hub 接 PG，演示全链）→ P4 删 SQLite → **平台功能与打磨**（真实模型验证新能力〔用户自测〕、真实任务复盘遗留 B-R3、E 阶段按需；审批记录与通知登记持久化已由 R2 b112762 完成，R1 遗留的报告列表标题与工具拒绝文案已由 U2e/F2/7fd5bbd 修复，U2b 遗留缺口已由 U2e/U2g 补齐）→ 之后再做 D2–D4 部署更新与 P5–P7 租户/RLS/登录/管理界面。D3 SDL 需接口文档。
3. 小打磨（U2e 已做大部分）：（F3 已修 ad37396：unrestricted 首条消息按策略写范围）；（U2f 已修 fbee7d8：执行视图按任务隔离待审批、顶栏“待审批 N”。）（U2g 已完成 cccc33f：普通对话页〔重命名/删除/归档筛选，只列非任务会话〕、任务顶栏 token 合计。）（F4 计数口径已完成：后端 c691988 任务列表 token 与 /usage 同口径〔计入子 Agent〕、资产 `overdue_vulns`、推送 `status_counts`；前端接入随后提交。）**下一项：真实模型验证新能力——用户自行在预览建任务，报错交主会话，主会话派 astra 查真实数据定位。**
4. D3 SDL（需接口文档）。

已知缺口：挂起中的审批调用随 Hub 重启中断（审批记录已持久化，重启时记为 canceled 并审计，见 `native/POLICY.md`；调用本身在进程内运行，无法跨重启续跑）；（资产测试账号进入会话首条消息事件的问题已由 M5b 占位符关闭，历史会话不追溯清理）B2 出口为代理强制（可被刻意绕过），浏览器/爬虫已接入（M5c），新增 GPL-3.0、MPL-2.0 与许可不明依赖未做法律评估；终端规则为静态启发式；C2b 后续只在单测与替身中覆盖；无人值守的后续遇高危操作仍走审批，10 分钟超时拒绝（V4 推送待审批缓解）；审计无保留期、无用户名（单 key）。

## 验收方式

主会话在演示环境（`python3 scripts/demo-stack.py up`，本地模拟目标 + 模拟模型 + 临时 Hub 42460，纯测试数据）用 `var/browser-tools/b.sh`（agent-browser + chromium）亲自走用户链。真实模型/靶场运行由执行会话在用户授权下进行，主会话只读结构化结果。

## 执行会话

- UI-A1 活动流前端（已提交 0400724，ds-flash，一轮纠正）：任务会话“时间线”改为业务活动流——lane 筛选（全部+有计数的方向）、按 lane 分组、宽屏详情卡/窄屏 Sheet、kind/status/severity/Oracle 徽标、summary 原文与截断标记、4 类引用跳转（证据/候选/报告/会话）、置顶待审批卡复用与顶栏定位、running 5s 刷新、加载更多。主会话演示环境亲自看并行任务（19 条、4 lane）与全链任务（20 条），点候选→证据跳流量选中，抽看 390 Sheet 与深色；纠正一轮：摘要为空或与标题相同不显示第二行、会话结束改灰色紧凑单行带编号。记下：空任务时后端 `items` 为 null（前端已兜底，PX1 顺手改空数组）。
- PX1 出口代理后端（已提交 65a7c6b，o-latest）：设计与契约 `native/PROXY.md`（11-26 用户确认：全局默认 + 资产/任务覆盖；只代理测试目标流量，模型/推送/AIA 不走）。迁移 0004（全旁表）、代理档 CRUD/默认/测试连通、三级生效值每连接现查、路径 A（webapi_http/越权对比/重放）与路径 B（ProxyHub 上游）经代理拨号 fail-closed、代理阶段失败五类固定类别记“未发送”（不触发未决保护）、证据/出口记录 `egress_proxy` 标注。主会话审：无令牌/无路由时上游拒绝而非直连，模型无法切换 ProxyHub 上游；定向测试 + webapi/cmd 全包通过。已知边界：proxyclient 固定版本吞 SOCKS5 认证错（靠握手嗅探补回）；https/socks5_tls 代理认证失败只能归 `proxy_target_refused`；socks4/https/socks5_tls 无端到端用例；路径 B 未测 HTTPS MITM 经代理。另记：`TestTLSChainDirectTransportUsesSystemRoots` 全包偶发失败（真实 AIA 获取受本机网络影响，既有问题，待另片 stub）。
- PX2 出口代理演示环境（已提交 b90310b，o-latest）：demo-stack 加本机 SOCKS5/HTTP CONNECT 演示代理（18082/18083，demo/demo-proxy-pass，只认 `inventory.lab.example`）、`proxy on|off`、`proxy-demo` 剧本 14/14 通过（幂等重跑通过；selftest --chain、egress-demo 回归通过）；演示 Hub 已重建（旧版备份 `var/demo/wscyber-hub.bak-20261123`）。主会话抽查：代理日志与接口无口令。
- PX1b 终端工具全走出口 + HTTPS 证书放宽（已提交，o-latest；11-26 用户确认“不能太严格、工具也得走代理”）：终端进程注入 proxychains（overlay 最小替换 `core/tool/egress.go` 加追加变量钩子；localnet 只排除 ProxyHub 端口），nc/python socket/`/dev/tcp` 等经 ProxyHub→上游代理，原始 TCP 记 `CONNECT tcp://host:port`（含字节数、代理标注）；`webapi_http`/越权对比/重放证书不受信/自签/过期/主机名不符照常发送，证据 `tls_warning`（迁移 0005），测试连通 tls 阶段同样放宽，无严格开关；AIA 偶发测试改本机替身。主会话：全包测试、依赖检查通过，演示 proxy-demo 17/17。边界：静态链接/setuid/原始套接字/UDP 不经 proxychains；tmux、nmap -sT、ssh/db 客户端未实测；部署需装 proxychains4（缺失时设置接口 `tool_wrapper.available=false`）。
- PX3 出口代理前端（已提交，ds-flash，一轮纠正）：配置区“网络代理”页（列表、编辑抽屉、测试连通分阶段、删除 409 卡内提示、全局默认、proxychains 缺失提示）；任务栏策略弹窗与资产表单出口三选一（跟随上级/直连/代理）+ 生效值来源；证据“出口代理失败”状态、“证书未校验”徽标与详情证书摘要；详情“经代理「名称」”；工具出口原始 TCP 行（TCP/主机/:端口/已连接）与键值详情；审计“出口代理”分类与动作名。主会话演示环境亲自看设置页、HTTPS 自签测试连通、任务弹窗、流量与 TCP 详情；纠正一轮：引用数隐藏 0、抽屉去重复按钮与成功阶段内部说明、列表去掉每行“经代理”噪音、TCP 行改主机/端口/已连接并给键值详情。未目测：proxychains 缺失提示、https/socks5_tls/socks4 类型实例。**出口代理（PX1/PX2/PX1b/PX3）完成**；下一步：用户在预览上用真实跳板靶场自测（预览需升级到含迁移 0004/0005 的新二进制与前端，升级前 pg_dump 备份；部署机需装 proxychains4），然后做“真实模型验证新能力”。
