# dockworker

[English](README.md) | 简体中文

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockworker/blob/main/.github/workflows/release.yml)

单机 Docker 的零停机部署守护进程：拉镜像、起新容器、健康检查、权重灰度、切流、回收旧容器与旧镜像。运行在宿主 systemd 下，直接驱动 Docker，管理 nginx upstream。

- 单个静态二进制，无 CGO，零配置启动
- 自动识别宿主 nginx 或 nginx 容器，并推导 upstream 地址方案
- 权重观察期（默认 120s，新:旧 = 9:1），异常自动回滚
- 状态与部署历史存 SQLite

## 工作流程

`POST /internal/deploy`：

1. 拉取并 inspect 镜像，与现役容器相同则直接成功（幂等）
2. 从 `port_pool`（默认 `30000-50000`，随机取空闲端口；仅 host 端口方案）取端口并启动新容器
3. 轮询 `http://<新端点><health_path>` 直到 2xx
4. 写 nginx upstream（新 `weight=9`、旧 `weight=1`），`nginx -t` 后重载；失败保留旧配置与旧容器
5. 观察期（`canary_seconds`）：复查新容器，不健康则回滚
6. 切到仅新容器，`docker stop` 并移除旧容器
7. 删除不再被使用的旧镜像

状态存 SQLite；容器标签（`dockworker.service`、`dockworker.port`、`dockworker.containerport`）用于重启后与 Docker 实际状态对齐。

> 长连接（WebSocket、SSE）：重载不断开已有连接，权重只影响新连接。旧连接在停止时由应用自行优雅关闭（如发 WebSocket close 帧）让客户端重连到新容器；`stop_timeout` 是硬上限。

## 一键安装

```bash
# 新装/升级
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh
```

- 识别系统/架构，下载对应 release 资产（`dockworker-<linux|darwin>-<amd64|arm64>`），校验 `SHA256SUMS`
- 安装 `/usr/local/bin/dockworker`、配置模板（不存在才写）、`/var/lib/dockworker` 与 `dockworker.service`（Linux/systemd）；**不启动、不 enable**
- 宿主有 nginx 且含 `conf.d` 时自动配置 upstream include，否则打印需手动添加的行
- 重跑即升级：运行中的服务经终端确认后停止，升级完恢复运行；未运行的保持停止；自启状态不变
- `--uninstall` 停用并移除 unit 与二进制（保留配置与数据）
- macOS：只安装二进制

输出语言随 locale（`DOCKWORKER_LANG=en|zh` 可覆盖）。脚本需要 root（写 `/usr/local/bin`、`/etc`、unit 并重载 nginx），统一用 `| sudo sh`；本地文件方式执行会自动通过 sudo 提权。

其他选项（`sh -s --`）：

```bash
# 卸载（保留配置与数据）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh -s -- --uninstall
# 仓库内调试（本地二进制）
sudo ./install.sh --local ./dist/dockworker-linux-amd64
```

### nginx 接入

1. upstream include——安装时能自动配就自动配；否则在 `http {}` 里手动加：

   ```nginx
   include /etc/nginx/upstreams/*.conf;
   ```

2. 站点指向生成的 upstream（服务名 `-` 转 `_`）：

   ```nginx
   location / {
       proxy_pass http://dockworker_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```

3. 公网触发部署：暴露钩子并设置 `auth_token`：

   ```nginx
   location = /internal/deploy {
       proxy_pass http://127.0.0.1:9000;
       proxy_set_header Authorization "Bearer <auth_token>";
   }
   ```

### upstream 文件归属

每个服务一份 `<upstream_dir>/<service>.conf`。dockworker 只管两条标记之间的 `server` 行，其余内容逐字节保留（类似 `USER CODE BEGIN/END`）：

```nginx
upstream dockworker_api {
    # dockworker:begin servers dockworker_api
    server 127.0.0.1:30001 weight=9 max_fails=2 fail_timeout=10s;
    server 127.0.0.1:30002 weight=1 max_fails=2 fail_timeout=10s;
    # dockworker:end servers dockworker_api
    keepalive 16;
}
```

- 文件不存在：一次性创建 `upstream` 骨架并带标记，之后只重写标记内的 `server` 行
- 已有文件但没有标记：部署报错，文件不动
- 标记外自己加的 `server` 行不归 dockworker 管，不会被改写或删除

## HTTP API

默认监听 `127.0.0.1:9000`。设置 `auth_token` 后需带 `Authorization: Bearer <token>` 或 `X-Dockworker-Token`。

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/internal/deploy` | 触发部署，`{"name":"api","image":"repo/api:1.2.3"}`，也接受 `?name=&image=`；返回 `202` 与 `job_id`，同一服务并发部署返回 `409` |
| GET | `/internal/jobs/{id}` | 部署进度：`status`（queued/running/succeeded/failed）、`step`、`error`、时间 |
| GET | `/internal/services` | 服务及生效配置、当前容器、端点、运行状态 |
| GET | `/healthz` | 健康检查，返回版本 |

```bash
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' \
  -d '{"name":"api","image":"nginx:alpine"}'

curl -s http://127.0.0.1:9000/internal/jobs/<job_id>
curl -s http://127.0.0.1:9000/internal/services
```

## 配置

配置文件可选（`/etc/dockworker/config.yaml`），缺失时用内置默认值。完整注释示例：[config.example.yaml](config.example.yaml)。

| 配置 | 默认 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:9000` | HTTP 监听地址 |
| `db_path` | `/var/lib/dockworker/dockworker.db` | SQLite 文件 |
| `auth_token` | 空 | API 令牌，空则不校验 |
| `docker_host` | `unix:///var/run/docker.sock` | 也可用 `DOCKER_HOST` 环境变量 |
| `port_pool` | `30000-50000` | 宿主机端口池（仅 host 端口方案）；每次部署随机取空闲端口，支持区间与逗号列表 |
| `nginx.mode` | `auto` | `auto` 自动探测；或强制 `host` / `docker` |
| `nginx.container` | 空 | 多个 nginx 容器时指定名称 |
| `nginx.network` | 空 | nginx 容器多个网络时指定 |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | upstream 目录，需被 nginx include |
| `defaults.health_path` | `/healthz` | 健康检查路径 |
| `defaults.canary_seconds` | `120` | 观察期（0 则直接切换） |
| `defaults.weight_new` / `weight_old` | `9` / `1` | 观察期权重 |
| `defaults.stop_timeout` | `15` | `docker stop` 优雅退出等待秒数 |
| `defaults.health_timeout` | `60` | 新容器健康检查超时 |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | 写入 upstream 的参数 |
| `services.<name>` | | 按服务覆盖：`container_port`、`health_path`、`env`、`volumes`、`canary_seconds`、`weight_new`、`weight_old`、`stop_timeout` |

服务名规则 `^[a-z0-9][a-z0-9_-]{0,31}$`，首次部署时自动登记，`services` 段只用于覆盖默认值（环境变量、挂载卷等）。命令行参数：`--config`、`--listen`、`--db`、`--docker-host`、`--version`。

## 自动探测

`nginx.mode: auto` 时，找运行中的 nginx 容器（镜像名含 `nginx`，或 `nginx.container` 指定），或宿主活的 nginx 进程 / systemd 单元；有歧义或都没有则启动失败。

| nginx 形态 | upstream 地址 | 新容器 |
|---|---|---|
| 宿主进程 / host 网络容器 | `127.0.0.1:<port_pool 中的端口>` | 发布 `-p 127.0.0.1:<port>:<容器端口>` |
| bridge / 自定义网络容器 | `<容器IP>:<容器端口>` | 加入同一网络，不发布宿主端口 |

host 模式重载先试 `systemctl reload nginx`，退回 `nginx -s reload`；可用 `nginx.reload_command` / `nginx.validate_command` 覆盖。

## 从源码构建与发布

需要 Go 1.26+。推送 `v*` 标签会触发 `.github/workflows/release.yml`，测试、交叉编译并发布 GitHub Release：`dockworker-{linux,darwin}-{amd64,arm64}` 与 `SHA256SUMS`。

```bash
make build      # 本机平台 → dist/dockworker
make release    # 四个平台 → dist/dockworker-{linux,darwin}-{amd64,arm64} + SHA256SUMS
make test
```

纯 Go 静态构建（`CGO_ENABLED=0`、`-trimpath`、`-tags netgo,osusergo`、`-ldflags "-s -w -X main.version=<tag>"`），不需要 musl 工具链。

## 限制

- 仅支持 Linux（systemd 建议用于开机自启）
- 一个 nginx 实例对应一个 dockworker；nginx 需能访问上述两种地址方案之一
- 需要 root，或可访问 `docker.sock`、可执行 nginx 命令的权限
- 单实例（SQLite 单写者）；不支持多节点

## 许可证

采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)，完整条款（含排除方条款）见 [LICENSE](LICENSE)。
