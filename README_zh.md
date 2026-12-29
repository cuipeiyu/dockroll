# dockroll

[English](README.md) | 简体中文

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockroll/blob/main/.github/workflows/release.yml)

单机 Docker 的零停机部署守护进程：接收标准 docker-compose 配置 + 镜像 tag，按权重灰度上线，再回收旧版本。运行在宿主 systemd 下，直接驱动 Docker 与 docker compose，管理 nginx upstream。

- 两个静态二进制，无 CGO：`dockroll`（CLI）与 `dockroll-agent`（守护进程）
- 服务由标准 docker-compose 定义，dockroll 每个 slot 只改镜像、发布端口和标签
- 自动识别宿主 nginx 或 nginx 容器，并推导 upstream 地址方案
- 权重观察期（默认 120s，新:旧 = 9:1），异常自动回滚
- 状态与部署历史存 SQLite

## 架构

![dockroll 架构图](docs/architecture.zh.svg)

CI 与运维机只通过 SSH relay 调用 CLI，本机 CLI 走控制 socket。`dockroll-agent` 是唯一驱动 Docker 与 nginx、记录状态的组件。客户端流量经 nginx 进入应用，镜像经镜像仓库流转（不经过 CLI）。

## 工作流程

一次部署请求按 `x-dockroll.strategy` 选择策略执行（默认 `singleton`）：

- **所有策略共用**：校验 compose（按服务落盘），拉取主服务镜像；镜像 ID 与 compose 哈希都未变则跳过；然后渲染 compose。
- **`singleton`（默认）**：固定单一 slot/项目（`dockroll_<name>_singleton`）；`docker compose up -d --remove-orphans` 原地替换容器；轮询新主容器健康端点直到 2xx；写入单 server 的 nginx upstream，更新服务记录并清理旧镜像。旧容器先停、新容器后起，健康检查通过前有短暂空窗；失败时恢复上一份渲染的 compose，并把 upstream 刷新到实际容器。
- **`bluegreen`**（`x-dockroll.strategy: bluegreen`）：分配新 slot（`port_pool` 空闲端口或短随机 id），启动并等待健康检查，把新 slot 加入 upstream（`weight_new` 对 `weight_old`），观察期内（`canary_seconds`）复查，不健康则销毁新 slot 并恢复旧 upstream；随后只保留新 slot、重载，销毁旧 slot 并清理旧镜像。`canary_seconds: 0` 时完全跳过加权阶段：upstream 从仅旧 slot 直接切到仅新 slot。

> 长连接（WebSocket、SSE）：重载不断开已有连接，权重只影响新连接。旧连接在停止时由应用自行优雅关闭（如发 WebSocket close 帧）让客户端重连到新 slot；`stop_timeout` 是硬上限。

## 一键安装

```bash
# 新装/升级
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
```

- 识别系统/架构，下载两个 release 资产并校验 `SHA256SUMS`
- 安装 `/usr/local/bin/dockroll`、`/usr/local/bin/dockroll-agent`、配置模板（不存在才写）、`/var/lib/dockroll`、`dockroll.service` 与 `dockroll` 系统用户；**不启动、不 enable**
- 在 root 家目录建 `~/dockroll -> /var/lib/dockroll/slots` 软链；检查 `docker compose` 插件（缺失时询问安装）；宿主有 nginx 且含 `conf.d` 时自动配置 upstream include
- 重跑即升级：运行中的服务经终端确认后停止，升级完恢复；自启状态不变
- macOS：只安装 CLI 二进制

需要 root（统一用 `| sudo sh`）。

其他选项（`sh -s --`）：

```bash
# 卸载（保留配置与数据）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --uninstall
# 仓库内调试（本地二进制）
sudo ./install.sh --local ./dist/dockroll-linux-amd64
```

### nginx 接入

1. upstream include——安装时能自动配就自动配；否则在 `http {}` 里手动加：

   ```nginx
   include /etc/nginx/upstreams/*.conf;
   ```

2. 站点指向生成的 upstream（服务名 `-` 转 `_`）：

   ```nginx
   location / {
       proxy_pass http://dockroll_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```


### 站点配置发布

nginx 业务配置（`server` / `location`）由 dockroll 按站点 release 版本化，不再手改文件：

```
<nginx.sites_dir>/<site>/
  releases/<id>/conf/*.conf      # http{} 上下文配置
  releases/<id>/static/**        # 可选静态文件
  releases/<id>/manifest.json
  current -> releases/<id>
  .previous                      # 回滚用的上一版 id
```

`dockroll nginx push <site> <dir>` 把 `<dir>` 打包（只接受 `conf/` 与 `static/`，拒绝符号链接与路径逃逸）以 tar 流上传；守护进程在全局 nginx 锁下：

- 把候选存成内容寻址的 release（内容相同直接 no-op）
- 把 `current` 指向候选，执行 `nginx -t`，仅当 conf 有变化才 reload
- 可选 `--check <url>` 探测（期望 2xx）
- 提交并保留最多 3 版

任一步失败都会还原软链并重载旧配置；`nginx rollback <site>` 切回上一版。纯静态变化只切软链、不 reload。

让 nginx 引入站点根目录（managed 模式已自动写好）：

```nginx
include /etc/nginx/upstreams/*.conf;
include /etc/nginx/dockroll/sites/*/current/conf/*.conf;
```

release 路径随 nginx 形态不同：`managed` 容器里站点根目录是 `/etc/nginx/dockroll/sites`；裸机或外部 nginx 使用宿主路径 `<nginx.sites_dir>/<site>/current/...`（外部容器需按相同路径挂载）。

secret（TLS 私钥、htpasswd 等）走 `dockroll nginx secret put <name>` 从 stdin 读取，以 0600 写入 `nginx.secrets_dir`（managed 模式只读挂载），不进日志，也不随 release 回滚。轮换后执行 `dockroll nginx reload`。

### 托管 nginx

`nginx.mode: managed` 时 dockroll 用独立 compose 项目管理入口 nginx（项目 `dockroll-nginx`，网络 `dockroll`，端口 80/443），与部署策略无关：

- 启动时创建宿主目录、写入稳定的 `00-dockroll.conf` include（`upstreams/*.conf` + `sites/*/current/conf/*.conf`），并对该容器执行 `docker compose up -d`
- 应用 slot 加入 `dockroll` 网络，upstream 写容器 IP，不再需要宿主机端口池
- sites 根目录、`static/`、`secrets/` 都被挂载，发布站点只是切软链 + reload
- nginx 自身镜像升级通过配置完成：改 `nginx.image` 后重启 dockroll，启动时会重写 compose 并原地重建容器（80/443 不能共存，有几秒端口空窗）

### upstream 文件归属

每个服务一份 `<upstream_dir>/<service>.conf`。dockroll 只管两条标记之间的 `server` 行，其余内容逐字节保留：

```nginx
upstream dockroll_api {
    # dockroll:begin servers dockroll_api
    server 127.0.0.1:30001 weight=9 max_fails=2 fail_timeout=10s;
    server 127.0.0.1:30002 weight=1 max_fails=2 fail_timeout=10s;
    # dockroll:end servers dockroll_api
    keepalive 16;
}
```

新文件会一次性创建带标记的 `upstream` 骨架；已有文件但没有标记时部署报错、文件不动；标记外自己加的 `server` 行不会被改写或删除。

## CLI

`dockroll` 是 CLI，`dockroll-agent` 是守护进程（`serve`，以及给 SSH forced-command 会话用的 `relay`）。它在 `127.0.0.1:7333`（仅回环、无内置鉴权）和 Unix 控制 socket `/run/dockroll/control.sock`（0660 `root:dockroll`）上提供同一套 HTTP API。本机 CLI 默认走控制 socket（`--url` 可让单次调用改走回环 TCP）；远程 CI、外部管理 CLI 与运维机用 `--host user@host`，执行 `ssh -T user@host dockroll-agent relay` 把 API 经中继管道送进同一个 socket（不经过 shell，SSH 即认证）。子命令参数可以写在位置参数前后任意位置。

```bash
# 目标机 ~dockroll/.ssh/authorized_keys 中加一行
# command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@host

dockroll deploy api --image ghcr.io/me/api:$SHA --host dockroll@prod --wait
dockroll services --host ops@prod   # 外部管理 CLI 走 SSH
```

#### CI 接入

每台目标机、每个 CI 工程配置一次：

1. 生成专用部署 key，把公钥加上 forced command 写进目标机 `/home/dockroll/.ssh/authorized_keys`：
   ```bash
   ssh-keygen -t ed25519 -N '' -C ci@dockroll -f ci_deploy
   # authorized_keys 行：
   # command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@dockroll
   ```
2. 把私钥和目标地址放进 CI secrets，例如 `DOCKROLL_SSH_KEY`（私钥全文）与 `DOCKROLL_HOST=dockroll@prod`。
3. 流水线里落 key 并调用 CLI：
   ```bash
   install -d -m 700 ~/.ssh
   printf '%s\n' "$DOCKROLL_SSH_KEY" > ~/.ssh/id_ed25519
   chmod 600 ~/.ssh/id_ed25519
   ./dockroll deploy api --image ghcr.io/me/api:$SHA --host "$DOCKROLL_HOST" --wait
   ```

`known_hosts` 不用预置（`StrictHostKeyChecking=accept-new` 首次连接自动记录）。私钥不能带 passphrase（CLI 用 `BatchMode=yes` 调 `ssh`），要带就先用 `ssh-agent` 加载。目标机可接受任意多把 key（每行一把）：CI 与运维机可以共用一把，也可以分开。

```bash
# 首次部署：传 compose 文件（--compose - 从 stdin 读）；后续部署只需 --image
dockroll deploy api --image ghcr.io/me/api:1.2.3 --compose ./docker-compose.yml --workdir /srv/api --wait

dockroll services                 # 服务表格
dockroll status api               # 单个服务的全部生效字段
dockroll job <job_id>             # 部署进度
dockroll logs api                 # 当前 slot 的 deploy.log 最后 50 行
dockroll logs api --full -n 200   # 完整操作日志（dockroll.log）
dockroll logs api -f              # 跟随
dockroll nginx push api ./nginx/api --check https://api.example.com/   # 发布一版站点配置
dockroll nginx status             # 查看各站点当前/上一版
dockroll nginx rollback api       # 切回上一版
dockroll nginx reload             # 在全局锁下校验（nginx -t）并重载 nginx
dockroll nginx secret put tls/api.key --host ops@prod < api.key   # 仅 stdin 输入，0600，不记日志
dockroll upgrade                  # 用最新 release 替换两个二进制
dockroll version
```

- `--json`（`deploy` / `services` / `status` / `job`）输出原始 API 响应；`--wait` 跟随到部署结束、逐步打印 step，失败或超过 `--wait-timeout`（默认 15m）退出码为 1
- `logs` 读宿主机本地磁盘上的 slot 目录，需在宿主机执行（带 `--host` 会被直接拒绝）
- `upgrade`（需要 root）校验 `SHA256SUMS` 后原子替换两个二进制，不留上一版副本。有部署进行中：写入空的 `dockroll.prev` 标记，守护进程拒绝新部署（`503`）、等活跃任务结束后退出，systemd 用新二进制拉起并删除标记。空闲：终端询问是否 `systemctl restart dockroll`；每次启动都会清理残留标记
- `dockroll serve [flags]` / `dockroll agent ...` 派发到 `dockroll-agent`（`DOCKROLL_AGENT` 可改路径）；旧的 `dockroll --config ...` 仍会启动 agent

## compose 约定

- 单文件；所有 service 必须写 `image:`（拒绝 `build:`），不允许 `network_mode`，只有主服务可以写 `ports`
- `container_name` 会被删掉；主服务原有宿主端口映射搬到 `expose`，只保留 `127.0.0.1:<slot>:<target>`
- 主服务：只有一个 service 时自动推断；多 service 用 `x-dockroll.service` 指定。目标端口：`x-dockroll.port`，否则取 `ports`/`expose` 里唯一的容器端口；端口里含 `${VAR}` 会被拒绝
- `x-dockroll.strategy` 选择部署策略：`singleton`（默认）或 `bluegreen`：
  - `singleton`：固定单一 slot/项目（`dockroll_<name>_singleton`），`compose up` 原地替换容器，健康检查通过后更新单 server upstream；没有观察期与权重。容器替换期间有短暂空窗；失败时恢复上一份渲染的 compose，并恢复 upstream/服务记录。
  - `bluegreen`：双 slot + 加权观察期（`canary_seconds`、`weight_new`、`weight_old` 只在此策略生效），观察期内自动回滚，零停机。
- 这个顶层块设置每服务默认值（都可选，`config.yaml` 优先）：

  ```yaml
  x-dockroll:
    service: web
    port: 80
    health_path: /healthz
    stop_timeout: 15
    # strategy: singleton    # 默认；bluegreen 为零停机
    # canary_seconds: 120    # 仅 bluegreen
    # weight_new: 9          # 仅 bluegreen
    # weight_old: 1          # 仅 bluegreen
  ```

- 项目名：singleton 为 `dockroll_<name>_singleton`，bluegreen 为 `dockroll_<name>_<slot>`；相对路径按 `workdir`（或缺省时的落盘目录）解析。未显式 `name:` 的命名卷在 singleton 下固定不变，在 bluegreen 下按 slot 各自独立——需要持久化的卷请写 `name:`/external，有状态服务不要放进被管理的 compose
- 你自己的 compose 文件不会被修改，其他项目照旧可以自己跑 `docker compose`

## slot 目录与日志

每个 slot 渲染到 `<db 所在目录>/slots/<name>-<slot>/docker-compose.yml`（root 下也可经 `~/dockroll/<name>-<slot>` 进入），顶层 `name:` 与 compose 项目一致（singleton 为 `dockroll_<name>_singleton`，bluegreen 为 `dockroll_<name>_<slot>`），可直接 `docker compose ps | logs | down` 管理（手动 `up` 时加 `--project-directory <workdir>`）。singleton 固定使用 `singleton` slot，日志在 `<name>-singleton/`。

该目录同时是这次部署的排查转储：

| 文件 | 内容 |
|---|---|
| `docker-compose.yml` | 该 slot 渲染后的 compose（slot 回收时删除） |
| `deploy.log` | 部署日志：步骤、耗时、路由/观察期决策、最终结果 |
| `dockroll.log` | 程序完整操作日志：compose 命令及完整输出、每次健康探测、upstream 写入、nginx 校验/重载、错误 |

两份日志开头有同一段首部：dockroll 版本、job id、服务名、请求镜像与实际镜像、镜像 ID 与 repo digest、目标端口 / 健康路径 / 观察期 / 权重 / workdir，以及 slot、宿主端口、compose 项目名和目录。

旧 slot 回收后日志保留（之后若有部署复用同一 slot id，日志重新开始）。slot 产生之前就结束的部署（校验/拉取失败或「已是最新」）日志写到 `slots/<name>-job-<job_id>/`。

## 配置

配置文件可选（`/etc/dockroll/config.yaml`），缺失时用内置默认值。完整注释示例：[config.example.yaml](config.example.yaml)。

| 配置 | 默认 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:7333` | HTTP 监听地址（仅回环；非回环拒绝启动） |
| `control_socket` | `/run/dockroll/control.sock` | 本机 CLI 与 SSH 中继使用的 Unix socket；设为 `off` 关闭 |
| `db_path` | `/var/lib/dockroll/dockroll.db` | SQLite 文件；其所在目录同时存放 `compose/` 与 `slots/` |
| `docker_host` | `unix:///var/run/docker.sock` | 也可用 `DOCKER_HOST` 环境变量 |
| `port_pool` | `30000-50000` | 宿主机端口池（仅 host 端口方案）；每次部署随机取空闲端口 |
| `nginx.mode` | `auto` | `auto` 自动探测；或强制 `host` / `docker` / `managed` |
| `nginx.image` | `nginx:stable-alpine` | `mode: managed` 使用的镜像；修改后重启 dockroll 生效 |
| `nginx.sites_dir` | `/var/lib/dockroll/sites` | 站点 release 宿主目录（`<site>/releases/<id>/` + `current` 软链）；managed 模式挂到 `/etc/nginx/dockroll/sites` |
| `nginx.secrets_dir` | `/var/lib/dockroll/secrets` | 通过 API 写入的 secret 目录（0600）；managed 模式只读挂到 `/etc/nginx/dockroll/secrets` |
| `nginx.bootstrap_dir` | `/var/lib/dockroll/nginx/bootstrap` | 托管容器稳定 `00-dockroll.conf` 的宿主目录（挂到 `/etc/nginx/conf.d`） |
| `nginx.http_port` / `https_port` | `80` / `443` | 托管 nginx 对外发布的端口 |
| `nginx.container` | 空 | 多个 nginx 容器时指定名称 |
| `nginx.network` | 空 | nginx 容器多个网络时指定 |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | upstream 目录，需被 nginx include |
| `defaults.health_path` | `/healthz` | 健康检查路径 |
| `defaults.container_port` | `0` | compose 无法推断目标端口时的兜底 |
| `defaults.canary_seconds` | `120` | 观察期（0 跳过加权阶段，直接切换） |
| `defaults.weight_new` / `weight_old` | `9` / `1` | 观察期权重 |
| `defaults.stop_timeout` | `15` | `compose down` 的优雅停止等待秒数 |
| `defaults.health_timeout` | `60` | 新容器健康检查超时 |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | 写入 upstream 的参数 |
| `services.<name>` | | 覆盖 `x-dockroll`：`container_port`、`health_path`、`canary_seconds`、`weight_new`、`weight_old`、`stop_timeout` |

服务名规则 `^[a-z0-9][a-z0-9_-]{0,31}$`。守护进程参数（`serve`）：`--config`、`--listen`、`--db`、`--docker-host`。

## 自动探测

`nginx.mode: auto` 时，找运行中的 nginx 容器（镜像名含 `nginx`，或 `nginx.container` 指定），或宿主活的 nginx 进程 / systemd 单元；有歧义或都没有则启动失败。如果应用容器本身也基于 nginx 镜像，自动探测会出现多个候选——请显式设置 `nginx.container`（和/或 `nginx.mode`）。docker 模式下每次校验/重载都会重新解析容器，容器重建后无需重启 dockroll。

| nginx 形态 | upstream 地址 | 新 slot |
|---|---|---|
| 宿主进程 / host 网络容器 | `127.0.0.1:<port_pool 中的端口>` | 主服务发布到 `127.0.0.1:<port>` |
| bridge / 自定义网络容器 | `<容器IP>:<容器端口>` | 主服务加入同一网络，不发布宿主端口 |

host 模式重载先试 `systemctl reload nginx`，退回 `nginx -s reload`；可用 `nginx.reload_command` / `nginx.validate_command` 覆盖。

## 从源码构建与发布

需要 Go 1.26+。推送 `v*` 标签会触发 `.github/workflows/release.yml`，测试、交叉编译并发布 GitHub Release：`dockroll-{linux,darwin}-{amd64,arm64}`、`dockroll-agent-{linux,darwin}-{amd64,arm64}` 与 `SHA256SUMS`。

```bash
make build      # 本机平台 → dist/dockroll + dist/dockroll-agent
make release    # 四个平台 → 每平台两个二进制 + SHA256SUMS
make test
```

构建为纯 Go 静态二进制（`CGO_ENABLED=0`），已 strip（`-ldflags "-s -w"`）。

## 限制

- 守护进程运行在 Linux（建议 systemd 管理开机启动）；CLI 提供 linux/darwin 二进制
- 一个 nginx 实例对应一个 dockroll；nginx 需能访问上述两种地址方案之一
- 需要 root（或可访问 `docker.sock`、可执行 nginx 命令的权限）以及 `docker compose` 插件
- 单实例（SQLite 单写者）；不支持多节点

## 说明

说到底，这就是对着 DeepSeek 许愿许出来的：一条条提需求，时不时来句“不是这个意思”，再跟它掰扯几轮 nginx，东西就有了。

❤️ 爱来自中国·杭州 🇨🇳

## 许可证

采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)，完整条款（含排除方条款）见 [LICENSE](LICENSE)。
