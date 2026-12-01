# wscyber

公司内部、明确授权的 Web/API 安全研究平台，基于 [Cyber Harness](https://github.com/chainreactors/cyber-harness) 扩展：给出目标与授权范围，Agent 自主探索，平台保存真实 HTTP 证据，形成候选漏洞并独立验证、出报告、复测。

- 需求与功能状态：[docs/product.md](docs/product.md)
- 架构与代码地图：[docs/architecture.md](docs/architecture.md)
- 构建与运行：[native/RUNNING.md](native/RUNNING.md)
- 当前进度：[docs/STATUS.md](docs/STATUS.md)
- 开发规范：[AGENTS.md](AGENTS.md)

仅用于自有或获授权的系统与本地靶场。

## 部署与升级（最短路径）

两种方式任选其一，都不需要从源码编译：

| | Docker | 单二进制 |
|---|---|---|
| 机器上要装的 | 只要 Docker | PostgreSQL + 可选工具（见下） |
| 数据库 | compose 自带 | 自己装，步骤见下 |
| 升级 | `docker compose pull && docker compose up -d` | 停进程、换文件、再启动 |

### 方式一：Docker（推荐，自带 PostgreSQL 和全部工具）

```bash
git clone https://github.com/Y10ng/wscyber.git && cd wscyber
docker compose up -d          # 拉镜像并启动；数据在 Docker 卷里
# 首次创建管理员（按提示输入口令）：
docker compose exec hub wscyber-hub user add --admin --username admin
```

打开 <http://127.0.0.1:8080/>。默认只发布到本机回环；内网访问用
`WSCYBER_PUBLISH=0.0.0.0:8080 docker compose up -d`。

**升级**：`docker compose pull && docker compose up -d`（启动时自动迁移数据库，升级前请备份 PostgreSQL 卷）。
固定版本在 `compose.yaml` 的 `WSCYBER_IMAGE`；也可以 `WSCYBER_IMAGE=yong29/wscyber:<版本> docker compose up -d`。

生产环境把 `compose.yaml` 里的 `WSCYBER_DATABASE_URL` 换成外部数据库连接串（非超级用户角色），并停用 `postgres` 服务。

### 方式二：单二进制（不用 Docker）

程序本身是一个文件（前端已打包在内），但需要本机有 PostgreSQL。以下步骤在全新 Debian 12 上实测通过（系统自带 PostgreSQL 15）；Ubuntu 22.04/24.04 命令相同，Chromium 见下方说明。

**1. 装依赖**

```bash
sudo apt-get update
sudo apt-get install -y postgresql chromium fonts-droid-fallback proxychains4
```

| 依赖 | 是否必需 | 作用；不装会怎样 |
|---|---|---|
| `postgresql` | **必需**（≥15） | 存全部数据；没有无法启动。也可以用已有的外部 PostgreSQL，跳过安装 |
| `chromium` | 可选 | AI 的浏览器/爬虫工具（playwright、katana）；不装则这两个工具不可用，其余正常 |
| `fonts-droid-fallback` | 可选 | 证据截图里的中文；不装则中文显示为方框 |
| `proxychains4` | 可选 | 配置了出口代理时，让终端里的 nc、原始 socket 等也走代理；不装则只有读代理环境变量的工具走代理 |

AI 在终端里会按需调用 `curl`、`python3`、`jq` 等常见命令，机器上有就能用，没有也不影响平台本身。

Ubuntu 的 `chromium` 是 snap 包：改用 `sudo snap install chromium`，启动前设 `export CYBER_BROWSER_PATH=/snap/bin/chromium`（或装 Google Chrome，会自动找到）。

**2. 建数据库**（角色不能是超级用户，程序会拒绝）

```bash
sudo -u postgres psql -c "CREATE ROLE wscyber LOGIN PASSWORD '换成你的口令';" \
                      -c "CREATE DATABASE wscyber OWNER wscyber;"
```

**3. 下载并启动**

```bash
curl -LO https://github.com/Y10ng/wscyber/releases/download/v0.1.0/wscyber-hub_v0.1.0_linux_amd64.tar.gz
tar xzf wscyber-hub_v0.1.0_linux_amd64.tar.gz && cd wscyber-hub_v0.1.0_linux_amd64
printf '%s\n' 'postgres://wscyber:换成你的口令@127.0.0.1:5432/wscyber?sslmode=disable' > db.url && chmod 600 db.url
./wscyber-hub user add --admin --username admin --database-url-file db.url   # 首次：建管理员，按提示输入口令
./wscyber-hub serve --database-url-file db.url --state-dir ./state --listen 0.0.0.0:8080
```

打开 `http://<本机IP>:8080/`，用 admin 登录。数据库表在首次启动时自动创建。只给本机访问时去掉 `--listen`（默认 `127.0.0.1:8080`）。

**升级**：停掉进程，用新版本的 `wscyber-hub` 覆盖旧文件，同样命令重新启动（数据库自动迁移；`db.url`、`state/` 保留不动）。
