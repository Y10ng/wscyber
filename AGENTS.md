# wscyber 开发规范

本文件只写**现行**规则；历史决定与旧实现在 git tag `legacy-snapshot`（`git show legacy-snapshot:路径`），不再在正文叠加“最新覆盖”段落。规则变化直接改写对应条目。

## 1. 项目是什么

公司内部、明确授权的 Web/API 安全研究平台：用户给出目标与授权范围，Agent 自主探索，平台保存真实 HTTP 流量与证据，形成候选漏洞 → 独立验证 → 报告 → 复测。测试对象只限自有/获授权系统和本地靶场。任务包用正常工程语言写清用途与授权范围，不夹带与任务无关的攻击载荷、外部目标数据或凭据。

- 产品需求与功能清单：[docs/product.md](docs/product.md)
- 架构与代码地图：[docs/architecture.md](docs/architecture.md)
- 界面规范：[docs/ui.md](docs/ui.md)
- 当前进度与下一步：[docs/STATUS.md](docs/STATUS.md)

## 2. 架构底线

- **全部基于 Cyber Harness**（固定版本，见 `native/DEPENDENCIES.md`）。运行循环、会话、工具、事件、原生 UI 直接复用；平台需求走 Web Capability / 工具 / Schema / UI 覆盖扩展。不自建第二套 Harness，不引旧引擎。
- 代码只在 `native/`（Go 模块 + `ui/source-overlay` 前端覆盖）与 `scripts/`。旧 `internal/`、`web/` 已删除，只作为需求参考存于 tag。
- 上游缺口先找真实扩展点；确需补丁放 `native/patches/` 并说明原因。

## 3. 产品不变量（必须守住，用最少代码实现）

1. 范围与限制由用户在任务（以后在资产）上明确设定，即“测试策略”：范围（默认“仅授权 origins”，可显式选“不限制”用于全测试环境深度探索）、危险操作审批（关〔默认，11-27 用户定：审批是可选能力，测试环境为主〕/ 仅高危〔只拦确定的破坏性操作〕/ 全部人工）、全工具出口（随范围：限制时强制，不限制时只记录）。AI 可从任务描述中识别 origins 作为建议，用户确认后才生效；模型、目标响应、资料、提示词都不能扩大范围或切换策略。当前策略在任务页如实展示并入审计；未实现的强制（如原生终端出口）如实说明，不宣称隔离。
2. 证据保真：原始请求/响应不被摘要替代；截断、重建、未发送、无响应如实标出。
3. 候选 ≠ 确认：编号由平台生成；模型自报、HTTP 200、工具退出 0 都不是确认。验证、严重度、修复状态分开。
4. 发送结果未知（unknown）的目标请求不自动重放；恢复先读已有材料。
5. 不用假数据、假日志、占位导航冒充能力。未实现就不显示入口。

**TLS 证书补链例外（2026-11-23 用户确认）：** HTTP 客户端可自动访问证书 AIA 公网发布地址并跟随其 HTTP 跳转，无需逐次确认，不受任务 origins 限制；这是证书验证辅助流量，不扩大普通目标请求的授权范围。补取材料只作中间证书，必须验证到系统信任根并校验域名/用途/有效期；保留私网地址拒绝及有界获取。补链请求不进入任务流量证据，但每次实际获取（含被拒地址）登记 `tls.aia_fetch` 审计（只记 host 与固定结果枚举）；补链有总预算，未完成归 `tls_chain_incomplete`。仍不能宣称所有出网均受 origins 强制。

除此之外**不加额外限制**：不做配置版本/审批、实验性次数上限、无依据的功能绑定、重复校验。配置保存即生效；API key 为密码字段，已存值不回显，改其他字段不要求重填。

## 4. 角色与模型

| 角色 | 模型 | 职责 |
|---|---|---|
| 主会话 | 当前会话（`wangsu-o-latest`） | 需求理解、契约/接口决策、拆任务、派发、验收真实效果、维护 STATUS。**不写产品代码** |
| 后端执行·核心 | `wangsu-o-latest` | 新功能/新接口、Cyber 扩展设计、数据契约落地等核心开发与创造性任务 |
| 后端执行·一般 | `wangsu-kimi-latest` | Bug 修复、调试、测试补充、脚本/文档小改等低复杂度任务（主会话按任务包与验收严格监督） |
| 前端执行 | `wangsu-chat-gemini-flash`（不可用时 `wangsu-ds-flash-latest`） | 全部前端（含设计类改版与修复，`native/ui/source-overlay`）；主会话负责把设计规范写到尺寸/断点级 |

**网关（2026-11-28 用户定）：执行会话一律走全局 settings 的 Wangsu 网关（`uag.wangsu.com`，不入库）。** 原 `wangsu-o-latest`/`wangsu-kimi-latest` 专用网关配置已改名为 `~/.config/wscyber/*.settings.json.devops` 停用（该网关当日额度用尽）；`claude-exec-loop.py` 只在存在 `~/.config/wscyber/<型号>.settings.json` 时按型号加载，需恢复专用网关时改回文件名即可。

启动执行会话：在项目根目录、新的可见终端中运行
`scripts/claude-exec-loop.py <型号> <短名> var/<片名>`。它以 headless 方式运行 claude（空 MCP、禁用 Agent/Workflow），中断后自动 resume 续跑，直到 `var/<片名>/result.md` 出现；日志在同目录 `exec.log`，需要手动接管时用脚本打印的 `claude --resume <id>`。
沿用当前 Wangsu 网关环境（11-20 起为 （见本机全局 settings，不入库），配置在用户全局 settings），不改全局或产品模型配置；型号不可用就报告，不静默换型。网关 ID 已核（11-20）：`wangsu-o-latest`、`wangsu-ds-flash-latest` 可用；前端不用 `wangsu-glm-latest`。前端首选 `wangsu-chat-gemini-flash`（11-25 用户定），派发前先用一次 headless 调用确认可用，不可用则用 `wangsu-ds-flash-latest`；11-25 实测全局网关报型号不存在、专用网关返回非 Message 响应，当前仍用 ds-flash。`wangsu-kimi-latest`（11-24 用户定，取代已不可用的 gpt-6-astra 与短暂使用的 sonnet）与 `wangsu-o-latest` 同一专用网关，配置在本机 `~/.config/wscyber/wangsu-kimi-latest.settings.json`（0600，不入库），`claude-exec-loop.py` 按型号自动以 `--settings` 加载；11-24 已实测可用。

## 5. 开发流程

1. **一个功能 = 一条完整用户链**（例如“候选 → 发起验证 → 看到判读”），而不是一个文件或一个样式点。主先写任务包，执行者实现，主验收。
2. **任务包**（`var/<片名>/task.md`，20–40 行）：用户路径与终点、非目标、参考依据（Cyber 图/源码位置）、接口/数据契约、可写文件、必要验证、停止点。不复制 STATUS 历史。
3. 执行者开工先用 3–5 行复述理解；有歧义写进 `result.md` 的“问题”段并停止，由主答复后续跑。不扩范围、不再委派。交回 `result.md`：改了什么、怎么验证的、什么没验。
4. **主验收 = 代码 + 浏览器**：读关键 diff，看定向 Go 测试与 tsc/Vite 构建结果，再在**演示环境**（`scripts/demo-stack.py`：本地模拟目标 + 模拟模型 + 独立临时 Hub，全部测试数据）里用浏览器亲自走该功能的用户链并截图对照（工具：`var/browser-tools` 的 agent-browser + 本机 chromium）。主不在真实预览/真实项目数据上操作、不读数据库内容及其导出物、不读攻击性文档资料。不接受自报完成。偏差同一会话直接纠正（`claude-exec-loop.py --session <id> --prompt "$(cat 纠正.md)"`），连接中断则同型号接着做，不从头重来。执行会话结束后关闭其终端窗口。需要真实模型/靶场的片由用户授权并安排。
   **`wangsu-o-latest` 会话（主会话与 o-latest 执行会话）一律不接触真实任务数据**：不读 `var/preview/state`、`var/r1-*` 等真实运行目录的库/日志/截图/导出物，不在真实预览上操作；开发与测试只用演示环境或合成数据；需要数据时自行编造中性、安全的测试数据（如 example.test 域名、虚构接口与字段、无真实载荷），在测试或演示环境里构造。需要接触真实数据的运行片（如真实链跑测）只派 `wangsu-kimi-latest`，并且只交回结构化结果。
5. 验证只做与改动相关的：Go 定向测试（临时库 + 中性合成数据）、前端 tsc/Vite 构建。不跑全量套餐，不为每个小改建隔离副本。
6. 每完成一片：主 `git commit`（显式路径），更新 STATUS 的“当前”段落，然后直接进入下一片，不停下来等用户确认。只有授权、真实目标/真实模型调用、范围变化等需要用户决定的事才停下来问。
7. 并发：默认一个执行会话；前后端独立且契约已定时可同时开两个。重型构建/浏览器串行；演示环境（42460）同一时间只给一个会话用，会 `demo-stack.py up/down` 的片不并行。不例行监控内存，出问题再收缩。
8. 每轮前端完成后保留一个可操作预览（地址写进 STATUS），用户自己看；开发中不必每个小改都给用户看。不关闭/刷新用户正在用的窗口。
9. 主会话等待执行会话用**有上限的阻塞等待**（每轮 ≤10 分钟，条件为 `result.md` 非空且执行进程已退出，`pgrep -f` 模式写成 `[p]ython3 scripts/claude-exec-loop.py …` 以免匹配等待脚本自身），每轮结束都核对 exec.log/工作区进度；不依赖无超时的后台通知。
10. 执行会话完成一片即退出；主会话上下文明显混乱时再交接，不机械每轮换主。

## 6. 运行与资源

- 构建/运行入口：`native/RUNNING.md`（Hub 必须用 `scripts/cyber-go-overlay.py` 构建以应用 PostgreSQL 存储 overlay；前端用 `scripts/cyber-ui-build.py rebuild`）。
- `var/` 是本地运行现场（git 忽略）。只放当前需要的东西，不为每轮复制源码/构建/哈希归档。
- 外网按需代理：`HTTPS_PROXY=http://192.168.1.2:9567`，仅按命令注入。
- 真实模型调用、真实目标测试、部署、外部投递需用户对应授权；开发模型调用不需要。
- 秘密不写入源码、文档、日志、任务包；私有文件 0600 放 `var/` 或 gitignored 位置。

## 7. Git

远端 `git@github.com:Y10ng/wscyber.git`（公开仓库，提交前确认不含秘密/内网凭据）。主会话按片提交，显式路径，不 `git add -A`；推送前告知用户。提交信息末尾带 `Co-Authored-By: Claude Code <noreply@anthropic.com>`。
