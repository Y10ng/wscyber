# wscyber

公司内部、明确授权的 Web/API 安全研究平台，基于 [Cyber Harness](https://github.com/chainreactors/cyber-harness) 扩展：给出目标与授权范围，Agent 自主探索，平台保存真实 HTTP 证据，形成候选漏洞并独立验证、出报告、复测。

仅用于自有或获授权的系统与本地靶场。

## 部署与升级

两种方式任选其一，都不需要从源码编译：

| | Docker | 单二进制 |
|---|---|---|
| 机器上要装的 | 只要 Docker（含 compose 插件 ≥2.23） | PostgreSQL + 可选工具（见下） |
| 数据库 | compose 自带 | 自己装，步骤见下 |
| 升级 | `docker compose pull && docker compose up -d` | 停进程、换文件、再启动 |

### 方式一：Docker（推荐，自带 PostgreSQL 和全部工具）

只需要一个文件：

```bash
mkdir wscyber && cd wscyber
curl -LO https://github.com/Y10ng/wscyber/releases/latest/download/compose.yaml
docker compose up -d
docker compose exec hub wscyber-hub user add --admin --username admin   # 首次：建管理员，按提示输入口令
```

打开 `http://<本机IP>:8080/`，用 admin 登录。

**改端口等配置**：在 `compose.yaml` 同目录建 `.env` 文件，再 `docker compose up -d` 生效：

```bash
WSCYBER_PORT=9000                 # 访问端口，默认 8080；只给本机访问写 127.0.0.1:9000
WSCYBER_DB_PASSWORD=换成随机口令    # 数据库口令，须在第一次启动前设置
WSCYBER_VERSION=0.1.1             # 固定版本；不写则用 latest
```

**升级**：`docker compose pull && docker compose up -d`（数据库自动迁移，数据保留在 Docker 卷里）。

**用外部数据库**：把 `compose.yaml` 里 `WSCYBER_DATABASE_URL` 换成你的连接串（角色不能是超级用户），删掉 `postgres` 服务和 `depends_on`。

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
curl -LO https://github.com/Y10ng/wscyber/releases/download/v0.1.1/wscyber-hub_v0.1.1_linux_amd64.tar.gz
tar xzf wscyber-hub_v0.1.1_linux_amd64.tar.gz && cd wscyber-hub_v0.1.1_linux_amd64
printf '%s\n' 'postgres://wscyber:换成你的口令@127.0.0.1:5432/wscyber?sslmode=disable' > db.url && chmod 600 db.url
./wscyber-hub user add --admin --username admin --database-url-file db.url   # 首次：建管理员，按提示输入口令
./wscyber-hub serve --database-url-file db.url --state-dir ./state --listen 0.0.0.0:8080
```

打开 `http://<本机IP>:8080/`，用 admin 登录。数据库表在首次启动时自动创建。换端口改 `--listen 0.0.0.0:9000`；只给本机访问时去掉 `--listen`（默认 `127.0.0.1:8080`）。

**升级**：停掉进程，用新版本的 `wscyber-hub` 覆盖旧文件，同样命令重新启动（数据库自动迁移；`db.url`、`state/` 保留不动）。

## 从源码构建

需要 Go 1.26、Node v24.16.0 + npm 11.16.0、Python ≥3.11；构建镜像还需要 Docker。

```bash
git clone https://github.com/Y10ng/wscyber.git && cd wscyber
python3 -I scripts/release-build.py v0.0.0-dev --snapshot --skip-image --no-push
# 产物：dist/v0.0.0-dev/wscyber-hub（前端已嵌入）与安装包
```

前端源码从固定公开版本下载并校验哈希；国内网络可设 `GOPROXY=https://goproxy.cn,direct`。正式发版：提交并打标签 `vX.Y.Z` 后运行 `python3 -I scripts/release-build.py vX.Y.Z`。

第三方依赖与许可见 `native/DEPENDENCIES.md` 和 `native/*licenses.json`。
