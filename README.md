# wscyber

公司内部、明确授权的 Web/API 安全研究平台，基于 [Cyber Harness](https://github.com/chainreactors/cyber-harness) 扩展：给出目标与授权范围，Agent 自主探索，平台保存真实 HTTP 证据，形成候选漏洞并独立验证、出报告、复测。

- 需求与功能状态：[docs/product.md](docs/product.md)
- 架构与代码地图：[docs/architecture.md](docs/architecture.md)
- 构建与运行：[native/RUNNING.md](native/RUNNING.md)
- 当前进度：[docs/STATUS.md](docs/STATUS.md)
- 开发规范：[AGENTS.md](AGENTS.md)

仅用于自有或获授权的系统与本地靶场。

## 部署与升级（最短路径）

### Docker（推荐，自带试用 PostgreSQL）

```bash
docker compose up -d          # 拉镜像并启动；数据在 Docker 卷里
# 首次创建管理员（按提示输入口令）：
docker compose exec hub wscyber-hub user add --admin --username admin
```

打开 <http://127.0.0.1:8080/>。默认只发布到本机回环；内网访问用
`WSCYBER_PUBLISH=0.0.0.0:8080 docker compose up -d`。

**升级**：`docker compose pull && docker compose up -d`（启动时自动迁移数据库，升级前请备份 PostgreSQL 卷）。
固定版本在 `compose.yaml` 的 `WSCYBER_IMAGE`；也可以 `WSCYBER_IMAGE=yong29/wscyber:<版本> docker compose up -d`。

生产环境把 `compose.yaml` 里的 `WSCYBER_DATABASE_URL` 换成外部数据库连接串（非超级用户角色），并停用 `postgres` 服务。

### 单二进制（不装 Docker）

```bash
tar xzf wscyber-hub_v0.1.0_linux_amd64.tar.gz && cd wscyber-hub_v0.1.0_linux_amd64
printf '%s\n' 'postgres://用户:口令@主机:5432/库?sslmode=disable' > db.url && chmod 600 db.url
./wscyber-hub serve --database-url-file db.url --state-dir ./state
```

升级只需停进程、替换 `wscyber-hub`、重新启动。浏览器/爬虫工具需要系统 Chromium（或设 `CYBER_BROWSER_PATH`）。
