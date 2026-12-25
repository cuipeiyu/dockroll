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

每个流水线各自运行自己的 `dockroll` CLI，外部 CLI 是可选的：应用发布 CI 做蓝绿应用发布（`dockroll deploy`），站点配置 CI 做 nginx 站点配置发布（`dockroll nginx push`），都走 SSH relay。宿主机上另有一个本机 `dockroll` CLI，经控制 socket 驱动同一个 agent；外部管理 CLI 与 CI 一样走 SSH relay。任何客户端都不直接接触 Docker 和 nginx。镜像内容不经过 CLI：应用 CI 先把镜像 `docker push` 到镜像仓库，`dockroll deploy` 只传镜像 tag，由 Docker 引擎从仓库拉取。`dockroll-agent` 是唯一驱动 Docker 引擎、写入并重载 nginx upstream、记录部署状态的组件；客户端流量只经 nginx 反向代理进入应用。

## 工作流程

`POST /internal/deploy`：

1. 校验 compose（按服务落盘），拉取主服务镜像；镜像 ID 与 compose 哈希都未变则跳过
2. 分配 slot（host 端口方案从 `port_pool` 随机取空闲端口，网络方案取短随机 id），渲染 slot compose：覆盖主服务镜像、原宿主端口绑定转 `expose`、只发布 `127.0.0.1:<slot>:<target>`、去掉 `container_name`、注入 dockroll 标签
3. `docker compose -p dockroll_<name>_<slot> up -d`，然后轮询主容器健康端点直到 2xx
4. 把新 slot 加入 nginx upstream（新 `weight=9` 对旧 `weight=1`），`nginx -t` 后重载
5. 观察期（`canary_seconds`）：复查新主容器；不健康则销毁新 slot 并恢复旧 upstream
6. 切到仅新 slot，重载，`docker compose down` 旧 slot 并清理旧镜像

> 长连接（WebSocket、SSE）：重载不断开已有连接，权重只影响新连接。旧连接在停止时由应用自行优雅关闭（如发 WebSocket close 帧）让客户端重连到新 slot；`stop_timeout` 是硬上限。

## 一键安装

```bash
# 新装/升级
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
```

- 识别系统/架构，下载两个 release 资产（`dockroll-<linux|darwin>-<amd64|arm64>` 与 `dockroll-agent-<linux|darwin>-<amd64|arm64>`），校验 `SHA256SUMS`
- 安装 `/usr/local/bin/dockroll`（CLI）与 `/usr/local/bin/dockroll-agent`（守护进程）、配置模板（不存在才写）、`/var/lib/dockroll` 与 `dockroll.service`（`dockroll-agent serve`，Linux/systemd）；**不启动、不 enable**；创建 `dockroll` 系统用户供 SSH 中继使用
- 在 root 家目录创建 `~/dockroll` 软链指向 `/var/lib/dockroll/slots`，一步进入 slot 目录和日志；该路径已存在则跳过
- 检查 `docker compose` 插件，缺失时询问是否安装（加 `--force` 跳过确认直接装）
- 宿主有 nginx 且含 `conf.d` 时自动配置 upstream include，否则打印需手动添加的行
- 重跑即升级：运行中的服务经终端确认后停止，升级完恢复运行；未运行的保持停止；自启状态不变
- `--uninstall` 停用并移除 unit 与二进制（保留配置与数据）
- macOS：只安装二进制

脚本需要 root（写 `/usr/local/bin`、`/etc`、unit，重载 nginx，并在确认后安装 compose），统一用 `| sudo sh`。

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

3. 从 CI 或运维机经 SSH 触发部署（`dockroll --host`）；`127.0.0.1:9000` 保持只监听回环，不要暴露公网——TCP API 本身没有鉴权。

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

`dockroll nginx push <site> <dir>` 把 `<dir>` 打包（服务端只接受 `conf/` 与 `static/`，拒绝符号链接与路径逃逸）以 tar 流上传；守护进程在全局 nginx 锁下执行：物化候选 release（内容寻址 id，内容相同直接 no-op）→ `current` 指向候选 → `nginx -t` → 仅当 conf 有变化才 reload → 可选 `--check <url>` 探测（期望 2xx）→ 提交并保留最近 3 版。任一步失败都会还原软链（并重载旧配置）；`nginx rollback <site>` 切回上一版并重载。纯静态文件变化只切软链、不 reload。

让 nginx 引入站点根目录（managed 模式已自动写好）：

```nginx
include /etc/nginx/upstreams/*.conf;
include /etc/nginx/dockroll/sites/*/current/conf/*.conf;
```

release 路径随 nginx 形态不同：`managed` 容器里站点根目录是 `/etc/nginx/dockroll/sites`（宿主 `<nginx.sites_dir>` 挂在这里）；裸机 nginx 和外部 nginx 容器使用宿主路径 `<nginx.sites_dir>/<site>/current/...`（外部容器需把该目录按相同路径挂进去）。

secret（TLS 私钥、htpasswd 等）走 `dockroll nginx secret put <name>` 从 stdin 读取，以 0600 写入 `nginx.secrets_dir`（managed 模式只读挂载），不进日志，也不随 release 回滚。轮换后执行 `dockroll nginx reload`。

### 托管 nginx

`nginx.mode: managed` 时 dockroll 用 compose 自建并管理入口 nginx（singleton 容器 `dockroll-nginx`，项目 `dockroll-nginx`，网络 `dockroll`，端口 80/443）：

- 启动时创建宿主目录、写入稳定的 `00-dockroll.conf` include（`upstreams/*.conf` + `sites/*/current/conf/*.conf`）并拉起容器
- 应用 slot 加入 `dockroll` 网络，upstream 写容器 IP，不再需要宿主机端口池
- sites 根目录、`static/`、`secrets/` 都被挂载，发布站点只是切软链 + reload
- nginx 自身镜像升级走 `singleton` 部署（`x-dockroll.strategy: singleton`）；容器替换期间有几秒端口空窗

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

- 文件不存在：一次性创建 `upstream` 骨架并带标记，之后只重写标记内的 `server` 行
- 已有文件但没有标记：部署报错，文件不动
- 标记外自己加的 `server` 行不归 dockroll 管，不会被改写或删除

## CLI

`dockroll` 是 CLI，`dockroll-agent` 是守护进程（`serve`，以及给 SSH forced-command 会话用的 `relay`）。守护进程在 `127.0.0.1:9000` 和 Unix 控制 socket `/run/dockroll/control.sock`（`control_socket`）上提供同一套 HTTP API。本机 CLI 默认走控制 socket（`--url`、`DOCKROLL_URL` 或显式 `control_url` 才改走回环 TCP）；远程使用走 SSH `--host user@host`。TCP API 自身没有鉴权且只监听回环；控制 socket 由 0660 `root:dockroll` 文件权限把关，SSH 本身就是认证。子命令参数可以写在位置参数前后任意位置。

远程 CI、外部管理 CLI 与运维机都走同一条 SSH 路子：`--host user@host` 执行 `ssh -T user@host dockroll-agent relay`，把同一套 HTTP API 经中继管道送进控制 socket，不经过 shell，守护进程保持只监听回环。同一套命令、参数和输出处处一致（每个客户端 key 在 `~dockroll/.ssh/authorized_keys` 占一行 forced-command）：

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
ssh deploy@prod 'dockroll nginx secret put tls/api.key' < api.key   # 仅 stdin 输入，0600，不记日志
dockroll upgrade                  # 用最新 release 替换两个二进制
dockroll version
```

- `--json`（`deploy` / `services` / `status` / `job`）输出原始 API 响应
- `--wait` 跟随到部署结束、逐步打印 step；失败或超过 `--wait-timeout`（默认 15m）时退出码为 1
- `logs` 读的是守护进程所在机器的本地磁盘上的 slot 目录（不走 `--host` 远程拉取）；请在宿主机上执行
- `upgrade`（需要 root）下载当前平台的两个 release 二进制、按 `SHA256SUMS` 校验后一起原子替换 `/usr/local/bin/dockroll` 与 `/usr/local/bin/dockroll-agent`，不留上一版副本
  - 有部署进行中：写入空的 `dockroll.prev` 重启标记（不是旧二进制备份）。守护进程随即拒绝新部署（`503`），等活跃任务结束后退出，systemd 用新二进制拉起，新进程启动时删除该标记
  - 服务空闲：在终端询问是否 `systemctl restart dockroll`；拒绝或无终端则只打印手动命令。每次启动都会清理残留的 `dockroll.prev`
- `dockroll serve [flags]` 派发给 `dockroll-agent serve`；`dockroll agent ...` 直接运行 agent 二进制（插件式派发，`DOCKROLL_AGENT` 可改路径）；旧的 `dockroll --config ...` 调用方式保留，也会启动 agent

## 部署 API

默认监听 `127.0.0.1:9000`；`listen` 为非回环地址时守护进程拒绝启动。API 本身没有鉴权：本机工具走回环或控制 socket，远程调用方走 SSH relay（`--host`）。`GET /healthz` 返回版本号用于本机探活。

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/internal/nginx/reload` | 在全局 nginx 锁下执行 `nginx -t` 并重载（带外改配置后使用；与 upstream 写入、镜像切换共用锁） |
| POST | `/internal/sites/{site}/push` | 请求体为 `conf/`、`static/` 的 tar(.gz)；生成 release、校验、conf 变化才 reload、可用 `?check=<url>` 探测。返回 release id |
| POST | `/internal/sites/{site}/rollback` | 切回上一版 release、校验并重载 |
| GET | `/internal/sites` | 各站点当前/上一版及已存 release 列表 |
| PUT | `/internal/secrets/{name}` | 请求体为 secret 内容，以 0600 写入 `nginx.secrets_dir`；内容不进日志 |
| POST | `/internal/deploy` | 请求体：`name`（必填）、`image`（覆盖主服务镜像；同一次请求里带了 `compose` 且其中有镜像时可省）、`compose`（标准 compose YAML，按服务落盘，后续部署可省）、`workdir`（可选绝对路径，用于相对路径 / `.env`，默认取落盘 compose 所在目录）。返回 `202` 与 `job_id`；同一服务并发部署返回 `409` |
| GET | `/internal/jobs/{id}` | 部署进度：`status`、`step`、`error`、时间 |
| GET | `/internal/services` | 服务及生效配置、当前容器、端点、运行状态 |
| GET | `/internal/active` | 仍在排队或运行中的部署（`{"active":[...]}`）；`dockroll upgrade` 用它决定是否把重启延后到任务完成 |
| GET | `/healthz` | 健康检查，返回版本 |

```bash
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' -d '{
    "name": "api",
    "image": "ghcr.io/me/api:1.2.3",
    "workdir": "/srv/api",
    "compose": "services:\n  web:\n    image: ghcr.io/me/api:1.2.3\n    ports: [\"8080:80\"]\n"
  }'

# 后续部署只需给新镜像
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' -d '{"name":"api","image":"ghcr.io/me/api:1.2.4"}'

curl -s http://127.0.0.1:9000/internal/jobs/<job_id>
curl -s http://127.0.0.1:9000/internal/services
```

### compose 约定

- 单文件；所有 service 必须写 `image:`（拒绝 `build:`），不允许 `network_mode`，只有主服务可以写 `ports`
- `container_name` 会被删掉；主服务原有宿主端口映射搬到 `expose`，只保留 `127.0.0.1:<slot>:<target>`
- 主服务：只有一个 service 时自动推断；多 service 用 `x-dockroll.service` 指定。目标端口：`x-dockroll.port`，否则取 `ports`/`expose` 里唯一的容器端口；端口里含 `${VAR}` 会被拒绝
- `x-dockroll.strategy: singleton`（默认 `bluegreen`）用于入口 nginx 自身：保留原 `ports`、`container_name` 与网络，不分配 slot、不写 upstream。部署 = 拉新镜像 → 临时 compose 容器执行 `x-dockroll.validate`（默认 `nginx -t`）预校验 → `docker compose -p dockroll_<name> up -d` 原地重建 → 失败则用旧镜像回滚。容器替换期间有几秒端口空窗（80/443 不能两份共存），文档已写明
- 这个顶层块设置每服务默认值（都可选，`config.yaml` 优先）：

  ```yaml
  x-dockroll:
    service: web
    port: 80
    health_path: /healthz
    canary_seconds: 120
    weight_new: 9
    weight_old: 1
    stop_timeout: 15
    # strategy: singleton    # 用于入口 nginx 自身（保留端口与 container_name）
    # validate: "nginx -t"   # singleton 预校验命令
  ```

- 每个 slot 是独立项目的 compose：`dockroll_<name>_<slot>`；相对路径按 `workdir`（或缺省时的落盘目录）解析。未显式 `name:` 的命名卷按 slot 各自独立——需要持久化的卷请写 `name:`/external，有状态服务不要放进被管理的 compose
- 你自己的 compose 文件不会被修改，其他项目照旧可以自己跑 `docker compose`

### slot 目录与日志

每个 slot 渲染到 `<db 所在目录>/slots/<name>-<slot>/docker-compose.yml`（root 下也可通过 `~/dockroll/<name>-<slot>` 访问），顶层带 `name: dockroll_<name>_<slot>`，进入该目录即可直接 `docker compose ps | logs | down` 管理（手动 `up` 时加 `--project-directory <workdir>`，让相对路径按原目录解析）。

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
| `listen` | `127.0.0.1:9000` | HTTP 监听地址（仅回环；非回环拒绝启动） |
| `control_socket` | `/run/dockroll/control.sock` | 本机 CLI 与 SSH 中继使用的 Unix socket；设为 `off` 关闭 |
| `control_url` | `http://127.0.0.1:9000` | 本机 CLI 不走控制 socket 时使用的回环 TCP 地址；显式设置后改走 TCP。远程目标用 `--host`（SSH）。也可用 `DOCKROLL_URL` 环境变量 |
| `db_path` | `/var/lib/dockroll/dockroll.db` | SQLite 文件；其所在目录同时存放 `compose/` 与 `slots/` |
| `docker_host` | `unix:///var/run/docker.sock` | 也可用 `DOCKER_HOST` 环境变量 |
| `port_pool` | `30000-50000` | 宿主机端口池（仅 host 端口方案）；每次部署随机取空闲端口 |
| `nginx.mode` | `auto` | `auto` 自动探测；或强制 `host` / `docker` / `managed` |
| `nginx.image` | `nginx:stable-alpine` | `mode: managed` 使用的镜像（也是 singleton 镜像升级目标） |
| `nginx.sites_dir` | `/var/lib/dockroll/sites` | 站点 release 宿主目录（`<site>/releases/<id>/` + `current` 软链）；managed 模式挂到 `/etc/nginx/dockroll/sites` |
| `nginx.secrets_dir` | `/var/lib/dockroll/secrets` | 通过 API 写入的 secret 目录（0600）；managed 模式只读挂到 `/etc/nginx/dockroll/secrets` |
| `nginx.bootstrap_dir` | `/var/lib/dockroll/nginx/bootstrap` | 托管容器稳定 `00-dockroll.conf` 的宿主目录（挂到 `/etc/nginx/conf.d`） |
| `nginx.http_port` / `https_port` | `80` / `443` | 托管 nginx 对外发布的端口 |
| `nginx.container` | 空 | 多个 nginx 容器时指定名称 |
| `nginx.network` | 空 | nginx 容器多个网络时指定 |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | upstream 目录，需被 nginx include |
| `defaults.health_path` | `/healthz` | 健康检查路径 |
| `defaults.container_port` | `0` | compose 无法推断目标端口时的兜底 |
| `defaults.canary_seconds` | `120` | 观察期（0 则直接切换） |
| `defaults.weight_new` / `weight_old` | `9` / `1` | 观察期权重 |
| `defaults.stop_timeout` | `15` | `compose down` 的优雅停止等待秒数 |
| `defaults.health_timeout` | `60` | 新容器健康检查超时 |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | 写入 upstream 的参数 |
| `services.<name>` | | 覆盖 `x-dockroll`：`container_port`、`health_path`、`canary_seconds`、`weight_new`、`weight_old`、`stop_timeout` |

服务名规则 `^[a-z0-9][a-z0-9_-]{0,31}$`。命令行参数：`--config`、`--listen`、`--db`、`--docker-host`、`--version`。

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

纯 Go 静态构建（`CGO_ENABLED=0`、`-trimpath`、`-tags netgo,osusergo`、`-ldflags "-s -w -X main.version=<tag>"`），不需要 musl 工具链。

## 限制

- 仅支持 Linux（systemd 建议用于开机自启）
- 一个 nginx 实例对应一个 dockroll；nginx 需能访问上述两种地址方案之一
- 需要 root（或可访问 `docker.sock`、可执行 nginx 命令的权限）以及 `docker compose` 插件
- 单实例（SQLite 单写者）；不支持多节点

## 说明

说到底，这就是对着 DeepSeek 许愿许出来的：一条条提需求，时不时来句“不是这个意思”，再跟它掰扯几轮 nginx，东西就有了。

❤️ 爱来自中国 🇨🇳
杭州制造，断桥不断线。

## 许可证

采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)，完整条款（含排除方条款）见 [LICENSE](LICENSE)。
