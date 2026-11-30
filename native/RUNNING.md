# 构建与运行

在仓库根目录执行。Go 需 1.26、Node v24.16.0（本机已装）。

## 0. 前提：PostgreSQL

Hub 的全部数据（原生会话/事件、webapi 任务等）都在 PostgreSQL，没有连接串即启动失败。本机 PG18、开发角色 `wscyber_dev`（非超级用户、无 BYPASSRLS、可建库）与连接串文件 `~/.config/wscyber/pg-dev.url`、测试用 `~/.config/wscyber/pg-test.env` 的准备步骤见 `native/POSTGRES.md` §7.2。Hub 启动时自动迁移 schema；同一个库只能有一个 Hub（单实例锁，第二个启动即失败；运行中确认锁丢失则立即停止并以非 0 退出）。运行中每次锁检查独立限时 10 秒：查询超时/连接错误按周期重试，连续 3 次才停止，成功一次即清零，单次数据库变慢不会停服。升级前先 `pg_dump` 备份。

## 1. 构建 Hub（应用 overlay 替换文件）

```bash
env GOMAXPROCS=2 GOGC=30 GOTOOLCHAIN=local GOPROXY=off \
  python3 -I scripts/cyber-go-overlay.py -- build -p 1 \
  -o "$PWD/var/wscyber-hub" ./cmd/wscyber-hub
```

overlay 由清单驱动，派生文件只放在 `var/cyber-overlay/`；原生存储为 PostgreSQL（见 `native/patches/README.md`）。

普通 `go build` 不会应用 `native/patches/` 的替换文件（会编译失败），正式运行必须用上面的入口。定向测试同理，且需要测试库：`source ~/.config/wscyber/pg-test.env` 后 `python3 -I scripts/cyber-go-overlay.py -- test -p 1 ./webapi -run '^TestWebAPIVerification' -count=1`。

## 2. 构建前端

复用已准备好的工作区增量构建（刷新 `native/ui/source-overlay` → tsc → Vite）：

```bash
python3 -I scripts/cyber-ui-build.py rebuild --workspace "$PWD/var/ui-work"
# 产物：该工作区下 release/public
```

Node heap 默认 1536MB，可用环境变量 `WSCYBER_UI_HEAP_MB` 调整（仅接受 256–8192 的整数，不继承调用方 `NODE_OPTIONS`）。

工作区丢失时用 `prepare --workspace <新目录>` 重新准备（下载固定来源，见 `native/ui/README.md`）。

## 3. 启动

```bash
env -i PATH=/usr/bin:/bin HOME=/nonexistent LANG=C.UTF-8 \
  "$PWD/var/wscyber-hub" --local-hub --model-node \
  --listen 127.0.0.1:PORT --access-key-file KEY_FILE \
  --state-dir STATE_DIR --ui-dir UI_DIR \
  --database-url-file DB_URL_FILE
```

- `DB_URL_FILE`：属主私有（0600/0400）普通文件，单行 PostgreSQL 连接串（如 `~/.config/wscyber/pg-dev.url`，前提见 §0）。也可用环境变量 `WSCYBER_DATABASE_URL_FILE`（文件路径）或 `WSCYBER_DATABASE_URL`（连接串，读后即从进程环境删除）；优先级旗标 > 前者 > 后者，三者都没有则启动失败。连接串与口令不进日志/ready，ready 事件只给 `database` 的 host/port/database/user 与 `schema` 版本。
- `KEY_FILE`：0600 普通文件，内容为访问密钥（节点与脚本 bearer 用，P6a 起不能用于浏览器登录）；`STATE_DIR` 首次须不存在，之后用同一目录重开（state-dir 只放凭据密钥、出口 CA、模型配置等文件，数据在库里；重开时库与 state-dir 要配套）。key 不放在 state/UI 目录内。
- 不传 `--model-endpoint` 即正式模型节点。P6c 起研究模型**按用户**（见 §3.3）：每个用户在“我的模型”里配自己的模型档，管理员另可设平台默认档；保存不自动探测，“测试连接”才联网。
- 停止：对 Hub PID 发 SIGTERM，等待 `stopped` 输出。不要两个进程共用一个 state 目录；同一个库第二个 Hub 会因单实例锁启动失败。

## 3.1 单二进制运行（`serve`，前端已嵌入）

构建（把前端产物放进被 git 忽略的 embed 目录，再注入版本；`CGO_ENABLED=0` 可得静态二进制）：

```bash
find native/internal/uiembed/public -mindepth 1 ! -name .placeholder -delete
cp -a var/ui-work/release/public/. native/internal/uiembed/public/
env CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off python3 -I scripts/cyber-go-overlay.py -- build -p 1 \
  -ldflags "-s -w -X wscyber/native/internal/buildinfo.Version=v0.0.0-dev -X wscyber/native/internal/buildinfo.BuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o "$PWD/var/wscyber-hub" ./cmd/wscyber-hub
```

未放入前端时照常可编译，`serve` 只提供 API 并在 stderr 提示。嵌入内容按 `.wscyber-ui.json` 做与 `--ui-dir` 相同的固定来源/逐文件哈希校验，不符即启动失败。

最短运行：`./wscyber-hub serve --database-url-file DB_URL_FILE`（PG 前提见 §0），先用 `wscyber-hub user add --admin …` 建首个管理员（§3.2），看到 `"event":"ready"` 后用户名口令登录（浏览器登录页 P6b）。`access.key`（路径见 ready 事件 `access_key_file`）只给节点与脚本 bearer。

| 项 | 旗标 | 环境变量 | 默认 |
|---|---|---|---|
| 监听 | `--listen` | `WSCYBER_LISTEN` | `127.0.0.1:8080`；须为 IP:port，可 `0.0.0.0:8080`（对内网开放时经反向代理终止 TLS，保留 `Host`、传 `X-Forwarded-Proto`） |
| 状态目录 | `--state-dir` | `WSCYBER_STATE_DIR` | `${XDG_DATA_HOME:-$HOME/.local/share}/wscyber`（0700，可重开） |
| 访问密钥 | `--access-key-file` | `WSCYBER_ACCESS_KEY_FILE` | `<state>/access.key`，不存在时生成 32 字节随机 key（0600），之后复用 |
| 数据库连接串 | `--database-url-file` | `WSCYBER_DATABASE_URL_FILE`，或 `WSCYBER_DATABASE_URL`（读后即从进程环境删除） | 无；**必填**，三者都没有则启动失败（前提见 §0、`native/POSTGRES.md` §7.2） |
| 前端目录 | `--ui-dir` | — | 无；给出时优先于嵌入前端（前端迭代用） |
| Chromium | — | `CYBER_BROWSER_PATH` | 系统查找；找不到时 stderr 提示，浏览器/爬虫命令不可用，其余正常 |

优先级：旗标 > 环境变量 > 默认值。密钥/连接串文件须为非符号链接的普通文件，权限 0600 或 0400（旧旗标形式仍只接受 0600）。监听通配地址时进程内节点改连 `127.0.0.1:<port>`。

其它子命令（另见 §3.2 的 `user`、`tenant`）：

- `wscyber-hub version [--json]`：版本、提交、构建时间、上游提交、UI 提交与嵌入清单哈希、schema（内嵌迁移最大版本，当前 13）、Go 版本。登录后 `GET /api/wscyber/version` 返回同 JSON（两种启动形式都有）。
- `wscyber-hub healthcheck [--url http://127.0.0.1:8080]`：GET `/readyz`（404 时退回 `/health`），2 s 超时，健康退出 0，否则 1；默认地址取 `WSCYBER_LISTEN` 或 `127.0.0.1:8080`。

无子命令（首参以 `-` 开头）时仍是上面 §3 的旧旗标形式，行为不变（不使用嵌入前端、只许 loopback）；演示栈与测试照旧。

## 3.2 登录、账号、个人工作区与脚本访问（P6a/P7a，`native/TENANCY.md` §6、§16）

**浏览器**只用用户名口令登录（会话 cookie `cyber_session`：HttpOnly、SameSite=Strict、HTTPS 时 Secure；绝对 7 天、空闲 12 小时）。**访问密钥不能再用于浏览器登录**（`POST /api/auth/login {"token":…}` → 400 `access_key_login_disabled`），只给节点与脚本（bearer）。登录页是 P6b：在它完成之前，浏览器打开 Hub 会停在旧的访问密钥登录框且无法登录——这是预期，脚本与 curl 不受影响。

**个人工作区（P7a，§16）**：一套部署、每人一个个人工作区（底层是一个租户，界面不叫“租户”）。建用户即同事务建其工作区 `ws-<用户名>`（用户名里的 `. _ @` 换成 `-`，截到 32 位，重名加 `-2`…；名称＝显示名，改显示名同步）。普通用户在自己的工作区里用全部功能与全部设置（代理、审批规则、判断模型、企业微信、SLA），看不到别人；系统管理员也有自己的工作区，**登录后默认进自己的工作区**，可切到“全部用户”（`tenant_id:""`）或某用户的工作区。**第一个管理员接手 `default`**（升级库里 `default` 的既有数据就是他的，改名为其显示名、数据不动）；0013 之前已建的管理员由 Hub 启动时一次性补上（最早的接手 `default`，其余各建新工作区，审计 `workspace.backfill`）。

**首个管理员**（升级或新装后、Hub 停止或运行中均可）：

```bash
# 连库方式与 serve 相同；库上没有运行中的 Hub 时先迁移，Hub 运行中只校验 schema 版本
./wscyber-hub user add --admin --username admin --display-name 管理员 --database-url-file DB_URL_FILE   # 终端输入两次口令；接手 default
printf '%s\n' "$PASS" | ./wscyber-hub user add --username alice --display-name Alice --password-stdin --database-url-file DB_URL_FILE   # 建 ws-alice
./wscyber-hub user set-password --username admin --database-url-file DB_URL_FILE   # 应急重置：删除其全部会话，下次登录须改口令
./wscyber-hub user disable --username alice --database-url-file DB_URL_FILE        # 停用即删除其会话；运行中的 Hub 15 秒内断开其在线连接
./wscyber-hub user enable --username alice --database-url-file DB_URL_FILE
./wscyber-hub tenant add --id t-ops --name 运维租户 --database-url-file DB_URL_FILE      # 运维/演示用；--tenant t-ops 可把用户放进已有租户（不建工作区）
```

口令 8–128 字符、不能与用户名相同（argon2id m=64MiB t=3 p=2）。CLI 为他人建的普通用户、`set-password` 重置后的用户首次登录须先改口令（此前业务接口 403 `password_change_required`）；首个管理员由操作者自己设口令，不强制改。同用户名连续 5 次失败锁 15 分钟（429 + `Retry-After`）。重复用户名报“用户名已存在”。CLI 的 `disable` 不做“最后一个管理员”保护（应急用）；管理接口做。

**建用户（管理接口，仅系统管理员；访问密钥 bearer 亦可）**：

```bash
curl -sS -b jar -H 'Content-Type: application/json' -d '{"username":"dave","display_name":"戴夫","role":"user"}' http://127.0.0.1:8080/api/webapi/admin/users
# 201 {"user":{…,"workspace_id":"ws-dave","must_change_password":true},"temporary_password":"…"}   ← 临时口令只出现这一次
curl -sS -b jar http://127.0.0.1:8080/api/webapi/admin/users                       # 列表：工作区、停用、最近登录、任务数、本月 token（按工作区）
curl -sS -b jar -X PUT -H 'Content-Type: application/json' -d '{"disabled":true}' http://127.0.0.1:8080/api/webapi/admin/users/u-…   # 停用即踢线；也可改 display_name / role
curl -sS -b jar -X POST http://127.0.0.1:8080/api/webapi/admin/users/u-…/password  # 重置：新临时口令（只回一次）、须首次改口令、删其会话
```

规则：`role` 为 `admin|user`（默认 `user`）；不给 `password` 则生成 16 位临时口令；新用户一律须首次改口令；不能停用/降级自己（409 `cannot_disable_self`/`cannot_demote_self`），不能停用/降级最后一个启用的系统管理员（409 `last_admin`）；改角色同时删除其会话（已连 WebSocket 断开，重新登录即新角色）；不提供删除用户、改用户名、把用户放进别人的工作区（请求体带未知字段 → 400）。普通用户访问 `/api/webapi/admin/*` → 403。

**curl 登录与租户切换**（接口契约见 `native/TENANCY.md` §6.6）：

```bash
curl -sS -c jar -H 'Content-Type: application/json' -d '{"username":"admin","password":"…"}' http://127.0.0.1:8080/api/auth/login
curl -sS -b jar http://127.0.0.1:8080/api/auth/session
curl -sS -b jar -H 'Content-Type: application/json' -d '{"tenant_id":"ws-alice"}' http://127.0.0.1:8080/api/auth/tenant   # 仅管理员；"" = 全部用户视图
curl -sS -b jar -H 'Content-Type: application/json' -d '{"current_password":"…","new_password":"…"}' http://127.0.0.1:8080/api/auth/password
curl -sS -b jar -X POST http://127.0.0.1:8080/api/auth/logout
```

`GET /api/auth/session` 的 `tenants` 每项带 `owner_user`（工作区主人 `{id, username, display_name, disabled}`，运维租户为 null）与 `mine`（是否本人的工作区），`user.workspace_id` 是本人工作区。管理员的当前工作区保存在服务端会话里（登录时为自己的工作区；切换后该会话已连的 WebSocket 断开、重连即带新工作区）；普通用户固定在自己的工作区，带 `X-WSCyber-Tenant` 指向他租户 → 403 `tenant_header_not_allowed`。仅管理员：平台默认模型档写入与探测（`ConfigService/UpdateConfig|ActivateProfile|TestLLM|ListModels|TestConnection`；个人模型档见 §3.3）、`/api/auth/agent-token`、节点 PTY、`/api/webapi/admin/*`；节点 WS 只认访问密钥。

**脚本/自动化**用访问密钥 bearer，并用请求头 `X-WSCyber-Tenant` 选租户：

```bash
KEY=$(cat var/demo/access.key)
# 在 alice 的工作区 ws-alice 里建任务（HTTP、Connect、AOP WebSocket 同一规则；访问密钥建的数据无所有者，alice 看不到，管理员看得到）
curl -sS -X PUT http://127.0.0.1:42460/api/webapi/tasks/demo-1 \
  -H "Authorization: Bearer $KEY" -H 'X-WSCyber-Tenant: ws-alice' -H 'Content-Type: application/json' \
  -d '{"known_info":"演示","objective":"演示","authorization":{"confirmed":true,"origins":["http://127.0.0.1:18080"]}}'
```

| 请求头 | 身份 | 行为 |
|---|---|---|
| `X-WSCyber-Tenant: <id>` | system(该租户) | 只见/只写该租户；他租户对象 404（与不存在相同）；租户不存在或已归档 → 400 |
| 不带 | system("")＝全部租户视图 | 列表/汇总跨租户只读；对既有记录的操作按记录租户执行；新建任务/资产/会话与租户设置 → 409 `{"error":"tenant_required"}` |

- 已鉴权的 `/api/` 响应回显 `X-WSCyber-Tenant`（全部租户视图为 `*`）；写请求可带 `X-WSCyber-Expect-Tenant`，与当前租户不符 → 409 `tenant_changed`。
- WebSocket（`/api/aop/application/ws`）在升级请求上带同一请求头，整条连接都按该租户；`/api/aop/node/ws` 一律跨租户 system。
- 客户端指定 ID（任务、资产、凭据、验证/复测/报告、资产发起的任务 ID）被他租户占用 → 409 `{"error":"id_taken"}`；原生 OpenSession 的 `session_id` 撞库表现为 `OPEN_SESSION_FAILED`。
- `/api/` 与 `/cyber.rpc.` 下无凭据一律 401。
- 审计操作者：用户操作记 `actor_user_id` 与“显示名（用户名）”；访问密钥记 `system`/“访问密钥”；CLI 记“命令行”（见 `native/AUDIT.md`）。

## 3.3 我的模型、平台默认与预览迁移（P6c，`native/TENANCY.md` §13、§16.1）

公司给每人分配各自的模型 key、额度各算各的：**研究模型按用户配置**。每个用户（含管理员）有自己的模型档（多档、选一档为当前档），会话用**会话所有者**的模型（研究/验证/复测/报告/自动验证/计划/子 Agent/普通对话都一样；管理员对他人任务发起验证等仍用所有者的模型，审计记操作者为管理员）。

**每个用户一个进程内模型节点**（节点 ID `wscyber-model-u-<用户 ID 前 12 位>`；首个管理员沿用旧节点 ID `wscyber-model-node`，升级前的会话仍绑在可用节点上）。节点只应用所有者的生效档：个人当前档 → （“允许使用平台默认”打开时）平台默认档 → 无可用模型。按需启动（`GET /api/webapi/me/model`、服务端发起会话时），Hub 启动只预启动近 7 天有会话的用户；不随空闲停止（旧会话下一轮要节点在线）；用户停用后立即拒绝新轮次、空闲后关闭其节点。普通用户只能在自己的节点上开会话（他人/外部节点 OpenSession → `PERMISSION_DENIED`），管理员不限。改档/切档提交即生效，**只影响之后的轮次**（进行中的轮次用已取的模型）。

**无可用模型**：建任务/从资产发起/验证/复测等返回 409 `{"stage":"no_model","error":"请先在「我的模型」里配置模型；…"}`（管理员代他人操作时提示“所有者没有可用模型”）；在节点上直接发消息时轮次被拒、不发模型请求；计划任务本次记 `failed`（`no_model：…`）并登记 `schedule_failed` 运营通知；自动验证记 `failed(no_model)`、同修订不重试，并按“计划运行失败”开关登记一条“自动验证未发起”运营通知（每个所有者每天至多一条）。

接口（只给登录用户本人；访问密钥没有个人模型 → 400 `user_required`；密钥只写不回显，只回 `api_key_set`）：

```bash
curl -sS -b jar http://127.0.0.1:8080/api/webapi/me/models                         # 我的档列表 + 当前档 + 平台默认摘要 + 生效来源 own/platform/none
curl -sS -b jar -H 'Content-Type: application/json' -d '{"name":"主力","provider":"openai","base_url":"https://…/v1","api_key":"…","model":"…"}' \
  http://127.0.0.1:8080/api/webapi/me/models                                        # 新建（名称本人内唯一，重名 409 name_taken）；第一档自动成为当前档
curl -sS -b jar -X PUT -H 'Content-Type: application/json' -d '{"name":"主力","provider":"openai","base_url":"…","model":"…","timeout":60}' \
  http://127.0.0.1:8080/api/webapi/me/models/mp_…                                   # 修改；api_key 省略＝保留原密钥
curl -sS -b jar -X DELETE http://127.0.0.1:8080/api/webapi/me/models/mp_…          # 删当前档 → 当前档清空（回落平台默认或无模型）
curl -sS -b jar -X PUT -H 'Content-Type: application/json' -d '{"active_profile_id":"mp_…"}' http://127.0.0.1:8080/api/webapi/me/model   # 切当前档（"" ＝不选）
curl -sS -b jar http://127.0.0.1:8080/api/webapi/me/model                          # 生效档摘要 + 本人节点 node_id/online/ready（按需启动）
curl -sS -b jar -X POST http://127.0.0.1:8080/api/webapi/me/models/mp_…/test       # 测试连接（发一次最小请求，用量记本人、不属任务）
```

**平台默认档（仅管理员）**：经上游配置接口（`ConfigService/GetConfig|UpdateConfig|ActivateProfile`，即原“模型”页）编辑，存数据库 `webapi_platform_model`（不再写 state-dir `cyber.yaml`；密钥加密存储）；普通用户写入 403。“允许没配模型的用户使用平台默认”开关**默认关闭**：`PUT /api/webapi/admin/platform-model/policy {"allow_users":true|false}`（规则对所有用户一致，管理员也一样）。`GET /api/webapi/admin/model-users` 列出各用户是否已配置、生效来源（own/platform/none）与生效档名称/供应商/模型、节点是否在运行，不含密钥。外部节点（“快速接入”）照旧收到平台默认档的配置下发。

**审批判断模型“沿用研究模型”**＝沿用被判调用所在会话所有者的生效档；“试一试/测试连接”用当前登录用户的生效档；所有者无可用模型时判断不可用，按“不可用时”设置处理。

**现有预览升级（schema 13 → 14）**：停 Hub → 换二进制 → 启动。迁移 0014 只建三张表。正式模式 Hub 启动时若 state-dir 有旧的 `model-config/cyber.yaml`：把它导入为**平台默认档**（开关关闭），并把其全部档复制为**最早的管理员的个人档**（当前档同 yaml 的当前档，节点 ID 沿用 `wscyber-model-node`），原文件改名 `cyber.yaml.imported`、之后不再读（开发期不另做备份）；stderr 一行提示。幂等：平台默认档已存在时只改名、不重复复制。库里还没有管理员时只导入平台默认档，首个管理员建出后（Hub 启动时或其节点首次启动前）自动补上个人档。升级后管理员原来的计划/自动验证照常以管理员的模型运行；普通用户从“我的模型”开始配。还没有任何管理员的新库（只用访问密钥的验收/测试）起一个“无主节点”（`wscyber-model-node`），用平台默认档。

**资源（实测，演示环境，2026-11-30）**：每个模型节点是一套进程内 Harness（工具、出口端点、浏览器扩展、工作目录 `state-dir/model-node-u-…`），同在 Hub 进程内。Hub 起好 3 个节点（admin/alice/bob）时 RSS 约 277 MB；再按需起第 4 个空闲节点（carol）RSS 只增约 1 MB（空闲节点几乎不占内存，开销主要来自会话与工具实际运行）；4 个节点跑完 `model-demo` 与全部既有剧本后 RSS 约 320 MB（峰值约 350 MB）。节点数随“近 7 天有会话的用户”增长，内部平台规模可接受；用户多到需要时再加空闲回收。

## 4. 演示环境（全部测试数据）

`python3 scripts/demo-stack.py up`：启动本地进程——模拟目标“演示库存 API” `http://127.0.0.1:18080`、按脚本回复的模拟模型 `http://127.0.0.1:18081/v1`、两个演示出口代理（SOCKS5 `18082`、HTTP CONNECT `18083`，见下）、模拟企业微信接收端（HTTPS `18084`，见 `tenant-demo`），以及独立临时 Hub `http://127.0.0.1:42460/`（走 `--model-endpoint` 受控分支；每次 `up` 新建 `var/demo/state-<时间戳>`）。**模型（P6c）**：`up` 以管理员经 Hub API 保存平台默认档（`demo-scripted-model`，“允许使用平台默认”保持关闭），并给 `admin`、`alice`、`bob` 各配一个个人模型档（`demo-scripted-model`、`demo-model-alice`、`demo-model-bob`，都指向同一个本机模拟模型）；`carol` 不配，用来演示“无可用模型”。本模式下个人档与平台默认档只能是 openai 兼容、地址为本机模拟端点、不设代理（保存即校验）。模拟模型对非默认 model 名的回复加前缀“【model 名】”，日志 `var/demo/model.log` 每行带 `model=`，便于核对“走了谁的模型”。数据库：`up` 用 `~/.config/wscyber/pg-dev.url` 的主机/角色/口令，以该角色重建库 `wscyber_demo`（`DROP … WITH (FORCE)` + `CREATE`，psql 凭据经 `PG*` 环境变量），演示连接串写 `var/demo/database.url`（0600）并以 `--database-url-file` 启动 Hub；`down` 不删库，下次 `up` 重建。访问密钥在 `var/demo/access.key`（0600，脚本 bearer 用）。**演示用户（P7a 个人工作区）**：`up` 用 Hub CLI 建系统管理员 `admin`（首个管理员，接手 `default` 作为其个人工作区），再以 admin 的口令会话调管理接口 `POST /api/webapi/admin/users` 建 `alice`、`bob`、`carol`（各自的工作区 `ws-alice`、`ws-bob`、`ws-carol`），随机口令与工作区 ID 写 `var/demo/users.json`（0600，不打印到日志；`status` 打印该路径）；演示库里清掉了三名普通用户的“首次须改口令”标记，口令文件一直可用。浏览器用这些用户名口令登录：普通用户只见自己的工作区（数据与全部设置都是个人的）；admin 默认进自己的工作区，可切“全部用户”或某人的工作区。剧本默认用访问密钥 bearer（system 身份）在 `default`（admin 的工作区）里建数据——这些数据**没有所有者**（`owner_user_id` 为 NULL），只有管理员与访问密钥看得到。新建任务时 origin 填 `http://127.0.0.1:18080`。

- Hub 二进制默认用 `var/demo/wscyber-hub`，不存在时用 `var/wscyber-hub`，也可用 `--hub` 指定。日志在 `var/demo/{target,model,hub,proxy-socks5,proxy-http}.log`（代理连接记录另见 `proxy.log`），pid 在 `var/demo/pids.json`。
- `status`；`fix on|off` 切换目标“已修复”模式（`/api/admin/config` 返回 401 或 200，供复测得出两种结论）；`down` 停止全部进程并释放端口。
- `selftest [--chain]`：经 Hub API 跑一遍研究，加 `--chain` 时再跑验证、报告和两次复测，只输出数量和状态。
- `approval-demo`：经 Hub API 跑“审批演示”剧本（模拟模型并行发一条测试 DELETE 与一条命中高危规则的无害命令），一轮全部批准、一轮全部拒绝，输出审批与请求状态。页面上首条目标文本含“审批演示”即触发同一剧本。
- 模拟模型按首条消息识别会话类型（研究/独立验证/报告/复测，复测首行须含“复测”），在原生 3 回合上限内推进：同一阶段的工具调用并行发出。不读写 `var/preview`，不连接真实模型。
- **演示出口代理（PX2）**：`up` 同时启动两个本机代理——SOCKS5 `127.0.0.1:18082`（RFC 1929 口令认证，支持域名型 CONNECT）与 HTTP CONNECT `127.0.0.1:18083`（`Proxy-Authorization: Basic`，错凭据 407），账号 `demo` / `demo-proxy-pass`（脚本常量，演示用，非秘密）。两者只认虚构域名 `inventory.lab.example`（443 映射到自签 HTTPS 演示目标 `127.0.0.1:18443`——与 18080 同内容，证书由 `up` 首次运行时用 `openssl` 生成到 `var/demo/tls-target.{crt,key}`，CN/SAN=inventory.lab.example，不注入任何信任根；其它端口映射到模拟目标 18080），其它目标拒绝（SOCKS5 应答 0x02、HTTP 403）；只做 CONNECT 隧道。该域名本机无法解析，**只有经演示代理才能到达**——页面上新建任务 origin 填 `http://inventory.lab.example`、出口选演示代理即可演示。每个连接在 `var/demo/proxy.log` 记一行（时间、类型、目标、认证结果、放行/拒绝，不记口令），进程输出在 `var/demo/proxy-{socks5,http}.log`；`status` 显示两者 pid/端口，`down` 一起停止。
- **工作区与请求头**：脚本的 bearer 请求默认带 `X-WSCyber-Tenant: default`（admin 的工作区），`with as_tenant('<工作区>'):` 块内改带别的，`as_tenant('')` 不带（全部用户视图）；`with as_user('alice'):` 块内改用该演示用户的口令会话（HTTP 与 AOP WebSocket 都带 cookie）。
- `tenant-idem`（P7a 改写）：alice、bob 以口令会话各在自己的工作区建任务并跑一次研究（登录即在自己的工作区、只见一个），交叉读对方任务/证据/候选/按会话查任务一律 404、任务列表不含对方、对方会话事件订阅 `WATCH_EVENTS_FAILED`、Connect `GetSession` NotFound、用对方任务 ID 新建 409 `id_taken`、普通用户切工作区 403；漏洞编号工作区内连号；admin 的会话列出各工作区主人，在自己的工作区看不到两人的任务、切“全部用户”两条都在且可读、新建 409 `tenant_required`、进入 bob 的工作区只见 bob 的；访问密钥带不存在的工作区头 400。打印逐项核对表，有失败非 0 退出。可重复运行。
- `tenant-demo`（P5c → P7a 改写）：alice、bob 以口令会话在各自的工作区配企业微信 Webhook（指向 `up` 启动的本机模拟企业微信接收端 `https://127.0.0.1:18084/tenant/<工作区>/cgi-bin/webhook/send`，自签证书 `var/demo/wecom-mock.{crt,key}`，只有演示 Hub 经 `SSL_CERT_FILE=var/demo/hub-roots.pem`〔系统根 + 该证书〕信任它；收到的消息逐行记 `var/demo/wecom/<工作区>.jsonl`，图片只记 md5）、各一个资产与 cron 计划（自动验证开）；运维租户 `t-archived` 以访问密钥同样配好后归档；以 system 身份把三个计划的 `next_run_at` 拨到现在；等后台以资产所有者调度发起研究（任务归本人、落其工作区）→ 自动验证 → 推送，断言两人各自 Webhook 收到自己的新确认漏洞推送、不含对方资产/任务、推送记录与资产互相不可见；再把 `weekly_digest_since` 拨早，断言两人各收到恰好一份只含自己工作区资产的周报；归档租户无运行记录、计划保持到期、Webhook 无消息。最后 alice/carol 交叉核对用户间隔离：各建资产与任务（均归本人），alice 跑一次研究（会话归 alice、在其工作区）；carol 读 alice 的任务/证据/候选/资产/按会话查任务 404、列表只含自己的（不含访问密钥在 `default` 建的无主任务）、漏洞/用量/推送记录/审批/总览不含 alice 的数据、订阅与 Connect 被拒、ID 撞库 409；**设置全部个人**：alice 改 SLA 不影响 carol，carol 建的审批规则与代理档 alice 看不到、改不了（404），审计互不可见；admin 切“全部用户”后任务列表含两人的任务并带 `owner_user_id`，按记录改 alice 任务的设置后审计所有者是 alice、操作者是管理员、落 alice 的工作区。打印逐项核对表，有失败非 0 退出。可重复运行（每次新资产；重跑前清掉已登记的周报）。
- `model-demo`（P6c 我的模型）：alice、bob 以口令会话核对各自有档（密钥不回显）、各自节点就绪且不同；各从资产发起任务（服务端开在本人节点）→ 研究 → 自动验证（后台以任务所有者开在本人节点）→ 一次普通对话（客户端用 `/me/model` 的本人节点）；按模拟模型日志断言 alice 的请求只打到 `demo-model-alice`、bob 的只打到 `demo-model-bob`；bob 在 alice 的节点 OpenSession 被拒；用量 `by_user` 各自只有自己且本轮增长、管理员全部用户视图按用户分开；alice 新建第二档并切换，同一对话下一轮走新档（切回并删除）；carol 无模型发起任务 409 `no_model`、`/me/model` 标明无可用模型、改平台开关 403；管理员打开“允许使用平台默认”后 carol 走平台默认档、`admin/model-users` 显示各人来源，关回后 carol 又无模型。打印逐项核对表，有失败非 0 退出。可重复运行。
- 既有剧本（访问密钥 bearer、无主数据）P6c 起开在最早管理员（`admin`）的节点上、用 admin 的个人档（`demo-scripted-model`），行为不变；`tenant-idem`/`tenant-demo` 里 alice、bob 的研究开在各自节点上。
- `proxy off|on`：只停止 / 重新启动两个演示代理（pid 写回 `pids.json`），演示“代理宕机”：此时经代理的请求记 `proxy_failed`、`sent=false`、`proxy_connect_failed`，回合照常结束。
- `proxy-demo`：经 Hub API 跑出口代理全链并打印每步“期望/实际/通过”摘要——建（或同名复用）代理档 `演示 SOCKS5`、`演示 HTTP` 并测试连通（另建临时错口令档演示 `proxy_auth_failed` 后删除，及代理拒绝非白名单目标 `proxy_target_refused`）；任务 origin `http://inventory.lab.example` 出口设 `演示 SOCKS5` 跑研究（证据均标注经代理）；同任务改 `演示 HTTP` 跑终端 curl（路径 B，靶场 allowed 并标注，18089 仍 denied）；g) 剧本“代理演示·工具”：终端里不读代理变量的原始 TCP（`python3 -I` socket 到 `inventory.lab.example:80`，经 proxychains）与 `curl -sk https://inventory.lab.example/api/health`，出口记录含 `CONNECT tcp://inventory.lab.example:80` 且标注代理（PX1b）；h) 剧本“代理演示·HTTPS”：`webapi_http` 访问 `https://inventory.lab.example/api/health` 照常完成、证据 `tls_warning=tls_unknown_authority`、工具结果首行固定提示；任务 origins 为 `http://inventory.lab.example` 与 `https://inventory.lab.example`；全局默认设 SOCKS5 时任务级“直连”对照（本机 DNS 失败、无标注）；`proxy off` 后同任务再发一次请求验证 fail-closed，随后 `proxy on`；最后全局默认回直连，保留代理档与任务供页面查看。可重复运行。模拟模型的可选剧本标记“代理演示·单请求”“代理演示·终端”“代理演示·工具”“代理演示·HTTPS”可出现在首条或同一会话后续用户消息中，不影响其它剧本。

## 5. 浏览器依赖（M5c）

模型节点的 `playwright`/`katana -headless` 需要本机 Chrome/Chromium（系统包，不随仓库分发，**不自动下载**）。路径：环境变量 `CYBER_BROWSER_PATH`（显式优先，须可执行）→ 系统查找（go-rod `launcher.LookPath`，含 `/usr/bin/chromium`、`chromium-browser`、`google-chrome` 等）。找不到时命令返回“未找到 Chromium 可执行文件…”。本机：Debian `chromium 145.0.7632.159-1`（`chromium --version`）。上面 `env -i` 启动方式需要时加 `CYBER_BROWSER_PATH=/usr/bin/chromium`。katana 的配置目录：未设 `XDG_CONFIG_HOME` 时 Hub 用 `STATE_DIR/tool-config`。见 `native/BROWSER.md`。

## 6. TLS 证书：缺链兼容与不受信证书放宽

`webapi_http` 及共用发送路径在证书无法链到系统信任根时，会按 AIA caIssuers 自动获取公网 HTTP 证书并跟随 HTTP 跳转；无需额外配置或逐次确认（用户确认的证书验证出网例外，不受任务 origins 限制）。补取材料只作中间证书，按系统根、目标域名/IP、有效期、用途与签名链校验，不安装新信任根；能补全即视为受信、不标注。

**不受信证书照常发送（PX1b，用户要求不要太严格，无“严格模式”开关）：** 校验仍不通过——自签、签发者不受信（含补链后仍不受信、补链预算耗尽而握手仍在预算内）、过期/未生效、主机名不符、用途不符——时**照常完成握手并发送**，问题如实记在证据上：旁表 `webapi_record_tls_warning`（迁移 0005），证据列表/详情 `tls_warning: {category, subject, issuer, not_after}`，类别 `tls_unknown_authority | tls_expired | tls_hostname_mismatch | tls_other`；模型工具结果首行固定提示 `注意：目标证书未通过校验（<类别中文>），已按不校验继续发送`（越权对比结果同）。代理“测试连通”的 `tls` 阶段同样 `ok=true` 并在 `reason` 写类别“已继续”。只有**握手本身失败**（对端非 TLS、协议/版本不兼容、超时、本次发送已截止或被取消）才按下面的分类失败。到 `https`/`socks5_tls` 代理那一段的 TLS 不放宽。

单次握手最多补取 4 次，每次最多 5 秒/64KB、最多跟随 2 次 http 跳转，URL 缓存最多 64 项；仅支持 DER/PEM，不支持 PKCS#7、HTTPS/LDAP AIA 或私网发布点。补链也使用直连；任何情况都不重发目标请求。

**时间预算**（`native/webapi/tls_chain.go` 常量；`directClient` 总超时 `httpTimeout` 30s 覆盖拨号到读完响应体）：TCP 拨号 ≤ 10s；整个 HTTPS 建连（拨号 + 握手 + 补链）≤ 20s；其中补链总耗时 ≤ 8s，单次 ≤ 5s 且不超过剩余补链预算，并在建连截止前留 0.5s 余量。握手阶段最晚 20s 结束，至少留 10s 给请求发送与响应头。本次发送截止或取消时，进行中的补取随之中止（Go transport 的拨号上下文本身脱离请求取消，平台把发送上下文接回建连）。

**TLS 相关失败分类（PX1b 后）：**
- 证书校验不通过不再是失败（见上）；`tls_certificate` 类别只在极少数无法继续的情形出现（保留分类，正常路径不再产生）。
- `tls_chain_incomplete：证书链补全未完成`——补链进行中本次发送已到截止（握手无法完成）。优先于通用 `timeout`，因为真因是证书链不完整。补链进行中被人为取消仍记 `context_canceled`；未进入补链的握手/响应超时仍记 `timeout`。补链预算耗尽但握手仍在预算内时按上文继续发送并标注 `tls_unknown_authority`。
失败都是 `unknown`、不自动重试、不重放，与其它发送失败相同。

**审计：** 每次实际发起的补取登记一条 `tls.aia_fetch`（actor `system`，target 为发布点 host，task_id 为触发握手的任务；detail 只有 host、目标 host、固定结果枚举、跳转次数、成功字节数、会话 id，不含 URL 路径/证书/错误原文）；缓存命中不登记，地址被拒也登记。登记在发送返回后写库，不阻塞握手；写库失败只记日志。补链请求仍不记为任务 HTTP 证据，也不等于普通目标请求获准越界。见 `native/AUDIT.md`。

## 6.1 终端工具出口包装（proxychains4，PX1b）

终端里不读代理变量的程序（nc、`bash /dev/tcp`、原始 socket、数据库/SSH 客户端等）经 `LD_PRELOAD` 注入 proxychains 走 ProxyHub（契约 `native/PROXY.md` §4）。**部署需安装 proxychains4**：
- 本机/安装包：Debian/Ubuntu `apt-get install proxychains4`（提供 `/usr/lib/<arch>-linux-gnu/libproxychains.so.4`）；RHEL 系 `proxychains-ng`。Hub 按常见路径查找（`/usr/lib/x86_64-linux-gnu/libproxychains.so.4`、`/usr/lib/aarch64-linux-gnu/…`、`/usr/lib{,64}/libproxychains4.so`、`/usr/local/lib/…` 等）。
- Docker：镜像里同样安装 `proxychains4`（如 `RUN apt-get install -y --no-install-recommends proxychains4`）。
- 缺库时：Hub 启动日志一行告警“未找到 libproxychains…”，终端只注入原有代理变量；`GET /api/webapi/settings/egress` 返回 `tool_wrapper.available=false`。装好后重启 Hub 生效。本机：`proxychains4 4.17-3+b1`。

## 6.2 节点工具进程隔离（P8，`native/DEPLOY.md` §14）

`--node-user <用户>`（或 `$WSCYBER_NODE_USER`）让终端外部命令、重定向、tmux/PTY、Chromium 以该 OS 用户运行；`--node-work-root` 默认 `<state-dir 父目录>/wscyber-node-work`。未配置＝关闭（演示环境默认不配）。ready 事件 `node_isolation` 给出关闭 / 已启用（`available:true`）/ 启用但不可用（`available:false` + `reason`，stderr 告警一次，平台照常工作）。

本机验证（root 运行，用现成的 `nobody`；仓库在 `/root` 下，工作根须放 nobody 能进入的位置）：

```sh
# 定向测试（非 root 自动跳过隔离用例）
source ~/.config/wscyber/pg-test.env
GOMAXPROCS=2 GOGC=30 python3 -I scripts/cyber-go-overlay.py -- test -p 1 ./webapi ./cmd/wscyber-hub -count=1 \
  -run 'TestNodeIsolation|TestTerminalEnvironmentWhitelist|TestKatanaLocalFileDenied|TestBrowserArgumentGuards|TestLegacyFlagsUnchanged'
# 演示 Hub 以节点用户启动（结束后 down 并删工作根）
python3 scripts/demo-stack.py up --node-user nobody --node-work-root /tmp/wscyber-demo-node-work
grep '"event":"ready"' var/demo/hub.log | tail -1      # node_isolation.available=true、mechanism=credential
python3 scripts/demo-stack.py proxy-demo                # 终端 curl/原始 TCP 以 nobody 运行并经 ProxyHub
python3 scripts/demo-stack.py browser-demo              # Chromium 以 nobody 运行（ps -o user= -C chromium）
python3 scripts/demo-stack.py down && rm -rf /tmp/wscyber-demo-node-work
# 手工核对：节点用户读不到 state-dir（期望 Permission denied）
sudo -n -u nobody -- cat var/demo/state-*/webapi-secrets.key
```

## 7. 限制

- `webapi_http` 按任务测试策略：scope=origins（默认）只发授权 origins，unrestricted 不限；危险操作审批见 `native/POLICY.md`。终端、浏览器、爬虫经全工具出口代理强制（非系统级隔离，见 `native/POLICY.md`、`native/BROWSER.md`）。
- 正式入口不自动恢复/重放历史任务。
