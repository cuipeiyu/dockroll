# dockworker

[English](README.md) | 简体中文

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockworker/blob/main/.github/workflows/release.yml)

单机 Docker 的零停机部署守护进程：拉镜像、起新容器、健康检查、灰度加权、切流、回收旧容器与旧镜像，全流程自动完成。由宿主上的 systemd 托管，直接驱动 Docker，接管 nginx 的 upstream 配置。

- 单个静态二进制，无 CGO，零配置即可启动
- 自动识别 nginx 形态：宿主机进程 / Docker 容器（`host` 网络或 bridge 网络）
- 自动决定 upstream 地址方案：`127.0.0.1:<port>` 或 `<containerIP>:<containerPort>`
- 权重观察期（默认 120 秒，新:旧 = 9:1），期间新容器不健康自动回滚
- 状态与部署历史存 SQLite（纯 Go 驱动）
- 部署 API 支持 JSON 或查询串

## 工作流程

一次部署（`POST /internal/deploy`）：

1. 拉取镜像并 inspect，与当前容器镜像 ID 相同则直接成功（幂等）
2. 从端口池随机取空闲端口（仅 host 端口方案；默认 `30000-50000`），创建并启动新容器
3. 轮询健康检查 `http://<新端点><health_path>` 直到 2xx
4. 写 nginx upstream：新 `weight=9` + 旧 `weight=1` → `nginx -t` → 重载（校验失败自动回滚配置，不动旧容器）
5. 观察期（`canary_seconds`）：周期性复查新容器存活与健康，异常则把 upstream 切回旧容器并销毁新容器
6. 观察期结束：upstream 只留新容器 → 重载 → `docker stop`（优雅退出）并移除旧容器
7. 旧镜像若不再被任何容器使用则删除

容器标签：`dockworker.service=<name>`、`dockworker.port=<宿主机端口>`、`dockworker.containerport=<容器端口>`。重启后以 Docker 实际状态为准对齐 SQLite，并清理中断部署遗留的容器。

> 关于 WebSocket 等长连接：nginx 重载不会断开存量连接，权重只影响新连接。旧连接在 `docker stop` 时由应用自行优雅关闭（例如发 WebSocket close 帧并等待重连），`stop_timeout` 是硬上限。客户端具备重连能力时无需额外配置。

## 一键安装

```bash
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh
```

脚本全自动完成：

- 按 `uname` 识别系统与架构，下载对应的 Release 资产 `dockworker-<linux|darwin>-<amd64|arm64>`，并用 `SHA256SUMS` 校验
- 放置 `/usr/local/bin/dockworker`，写入配置模板 `/etc/dockworker/config.yaml`（已存在则跳过），创建数据目录 `/var/lib/dockworker`
- Linux + systemd：写入 `dockworker.service` 并 `daemon-reload`；**不启动服务、不设置开机自启**，安装完按末尾提示执行 `systemctl enable --now dockworker`
- 卸载分支（`--uninstall`）会 `disable --now` 并移除 unit 与二进制
- 宿主机装有 nginx 且有 `/etc/nginx/conf.d` 时：自动写入 `/etc/nginx/conf.d/dockworker-upstreams.conf`（`include /etc/nginx/upstreams/*.conf;`），经 `nginx -T` 确认确实生效且 `nginx -t` 通过后重载；任一不满足则撤回并提示手动添加
- macOS（darwin）无 systemd：只安装二进制

安装完成后脚本会在末尾打印「下一步」：`systemctl enable --now dockworker`、状态与日志命令、配置文件位置、nginx 站点 `proxy_pass` 写法和首次部署的 `curl` 示例。

脚本输出语言按系统 locale（`LC_ALL` / `LC_MESSAGES` / `LANG`）自动选择：中文环境输出中文，其他环境输出英文；可用 `DOCKWORKER_LANG=en|zh` 强制指定。

**为什么必须 sudo**：脚本要写 `/usr/local/bin`、`/etc`、systemd 单元并重载 nginx。管道执行时标准输入已被脚本本身占用，无法在脚本内自动提权，所以正式用法统一是 `| sudo sh`；忘记加 sudo 会直接报错并打印正确命令。以本地文件方式执行（`sh ./install.sh`）时，检测到非 root 会自动通过 `sudo` 重新执行。

带参数（经 `sh -s --`，日常不需要）：

```bash
# 卸载（保留配置与数据）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh -s -- --uninstall
# 仓库内调试（本地二进制）
sudo ./install.sh --local ./dist/dockworker-linux-amd64
```

### nginx 接入

1. upstream include：一键脚本已尝试自动配置；若提示未生效（例如主配置没有 include `conf.d`，或 nginx 跑在容器里），在 `http {}` 中手动加入：

   ```nginx
   include /etc/nginx/upstreams/*.conf;
   ```

2. 站点中把上游指向 dockworker 生成的 upstream（服务名 `-` 会转成 `_`）：

   ```nginx
   location / {
       proxy_pass http://dockworker_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```

3. 需要从公网触发部署时，再暴露钩子并配置 `auth_token`：

   ```nginx
   location = /internal/deploy {
       proxy_pass http://127.0.0.1:9000;
       proxy_set_header Authorization "Bearer <auth_token>";
   }
   ```

### upstream 文件归属

每个服务一份文件 `<upstream_dir>/<service>.conf`。dockworker **只拥有 `server` 行**——文件里的其他内容（upstream 头、`keepalive`、你自己的指令）都是你的，不会被碰。思路同 STM32CubeMX 生成的 `USER CODE BEGIN/END` 区块：

```nginx
upstream dockworker_api {
    # dockworker:begin servers dockworker_api
    server 127.0.0.1:30001 weight=9 max_fails=2 fail_timeout=10s;
    server 127.0.0.1:30002 weight=1 max_fails=2 fail_timeout=10s;
    # dockworker:end servers dockworker_api
    keepalive 16;
}
```

- 文件不存在：由 dockworker 新建 `upstream` 块并带标记（脚手架只写这一次，之后只托管标记内的行）
- 文件已存在且含标记：只替换两条标记之间的行（临时文件 + rename 原子替换），upstream 头、`keepalive` 以及标记之前/之后的内容逐字节保留
- 文件已存在但没有标记：部署直接报错、文件保持原样——要么自己用标记行包住要托管的 server 列表，要么删掉文件让 dockworker 重建；旧版整文件格式（`# managed by dockworker, do not edit`）会自动迁移
- 标记内部改的内容下次部署会被覆盖，自己的指令请写在标记之外
- 你在标记之外加的 `server` 行（同一 upstream 内或其他 upstream 块）dockworker 永远不改写、不删除，它们就是常驻后端；只有标记内的 server 列表由工具托管

## HTTP API

监听 `127.0.0.1:9000`（默认）。设置了 `auth_token` 时需带 `Authorization: Bearer <token>` 或 `X-Dockworker-Token`。

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/internal/deploy` | 触发部署，`{"name":"api","image":"repo/api:1.2.3"}`，也接受 `?name=&image=`；返回 `202` 与 `job_id`，同一服务并发部署返回 `409` |
| GET | `/internal/jobs/{id}` | 查询部署进度：`status`（queued/running/succeeded/failed）、`step`、`error` 等 |
| GET | `/internal/services` | 列出服务及生效配置、当前容器、端点、运行状态 |
| GET | `/healthz` | 健康检查，返回版本 |

示例：

```bash
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' \
  -d '{"name":"api","image":"nginx:alpine"}'

curl -s http://127.0.0.1:9000/internal/jobs/<job_id>
curl -s http://127.0.0.1:9000/internal/services
```

## 配置

配置文件可选，默认 `/etc/dockworker/config.yaml`，缺失时用内置默认值。完整示例见 [config.example.yaml](config.example.yaml)。关键项：

| 配置 | 默认 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:9000` | HTTP 监听地址 |
| `db_path` | `/var/lib/dockworker/dockworker.db` | SQLite 文件 |
| `auth_token` | 空 | API 令牌，空则不校验 |
| `docker_host` | `unix:///var/run/docker.sock` | 也可用 `DOCKER_HOST` 环境变量 |
| `port_pool` | `30000-50000` | 宿主机端口池（仅 host 端口方案）；每次部署随机取一个空闲端口，支持 `a-b` 区间与逗号列表 |
| `nginx.mode` | `auto` | `auto` 自动探测；`host` / `docker` 显式指定 |
| `nginx.container` | 空 | 多个 nginx 容器时指定名称 |
| `nginx.network` | 空 | nginx 容器多个网络时指定 |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | upstream 文件目录，需被 nginx include |
| `defaults.health_path` | `/healthz` | 健康检查路径 |
| `defaults.canary_seconds` | `120` | 灰度观察期（0 则直接切换） |
| `defaults.weight_new` / `weight_old` | `9` / `1` | 观察期权重 |
| `defaults.stop_timeout` | `15` | `docker stop` 优雅退出等待秒数 |
| `defaults.health_timeout` | `60` | 新容器健康检查超时 |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | 写入 upstream 的参数 |
| `services.<name>` | | 按服务覆盖：`container_port`、`health_path`、`env`、`volumes`、`canary_seconds`、`weight_new`、`weight_old`、`stop_timeout` |

服务名规则：`^[a-z0-9][a-z0-9_-]{0,31}$`。服务定义不需要提前建，首次部署时自动落库；`services` 段只用于覆盖默认值（环境变量、挂载卷等）。

命令行参数：`--config`、`--listen`、`--db`、`--docker-host`、`--version`（优先级高于配置与环境变量）。

## 自动探测规则

启动时探测 nginx 形态（`nginx.mode: auto`）：

- **docker**：存在运行中的 nginx 容器（镜像名包含 `nginx`，或由 `nginx.container` 指定）。若宿主 nginx 同时存在或容器多于一个，启动失败并提示显式设置
- **host**：`/run/nginx.pid`（或 `/var/run/nginx.pid`）指向存活 nginx 进程，或 systemd 的 `nginx` 单元处于 active

地址方案由形态推导：

| nginx 形态 | upstream 地址 | 新容器 |
|---|---|---|
| 宿主进程 / 容器 `network_mode: host` | `127.0.0.1:<port_pool 中的端口>` | 发布 `-p 127.0.0.1:<port>:<容器端口>` |
| 容器 bridge/自定义网络 | `<containerIP>:<容器端口>` | 加入同一网络，不发布宿主机端口 |

宿主模式下重载依次尝试 `systemctl reload nginx` → `nginx -s reload`，可用 `nginx.reload_command` / `nginx.validate_command` 覆盖。

## 从源码构建与发布

需要 Go 1.26+。

**发布**：推送 `v*` 标签（如 `git tag v0.1.0 && git push --tags`）触发 `.github/workflows/release.yml`，自动测试、交叉编译并创建 GitHub Release。产物为四个静态二进制加 `SHA256SUMS`：

```
dockworker-linux-amd64   dockworker-linux-arm64
dockworker-darwin-amd64  dockworker-darwin-arm64
```

`install.sh` 默认下载的 `dockworker-linux-<arch>` 即 Release 资产名。

**本地构建**（与 workflow 等价）：

```bash
make build      # 本机平台 → dist/dockworker
make release    # 四个平台 → dist/dockworker-{linux,darwin}-{amd64,arm64} + SHA256SUMS
make test
```

构建参数：`CGO_ENABLED=0`、`-trimpath`、`-tags netgo,osusergo`、`-ldflags "-s -w -X main.version=<tag>"`。工程无 CGO 依赖，产物是完全静态链接的二进制，不依赖 glibc（等同 musl 静态构建的效果），因此不需要 musl 交叉工具链。

## 限制

- 仅支持 Linux（systemd 建议，用于开机自启）
- 一个 nginx 实例对应一个 dockworker；nginx 需能访问上述两种地址方案之一
- 需要 root 或可访问 docker.sock、可执行 nginx 命令的权限
- 单实例部署（SQLite 单写者）；不支持多节点

## 许可证

采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)，完整条款（含排除方条款）见 [LICENSE](LICENSE)。
