# dockroll

[English](README.md) | 简体中文

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockroll/blob/main/.github/workflows/release.yml)

单机 Docker 的部署守护进程：接收标准 docker-compose 配置 + 镜像 tag，完成发布并回收旧版本。运行在宿主机上，直接驱动 Docker 与 docker compose，管理 nginx upstream。默认策略为 `singleton`（原地替换，有短暂空窗）；`bluegreen` 提供加权观察期与零停机。

- 两个静态二进制，无 CGO：`dockroll`（CLI）与 `dockroll-agent`（守护进程）
- 服务由标准 docker-compose 定义，dockroll 每个 slot 只改镜像、发布端口和标签
- 自动识别宿主 nginx 或 nginx 容器，并推导 upstream 地址方案
- 两种策略：singleton（默认，原地替换）与 bluegreen（加权观察期，失败自动回退）
- 状态与部署历史存 SQLite

## 快速开始

```bash
# 1. 在目标机安装（不会启动服务）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
sudo systemctl enable --now dockroll

# 2. 需要时写 /etc/dockroll/config.yaml（宿主 nginx 用默认值即可）

# 3. 推送 nginx 配置树（站点配置 + 可选 upstream 种子）
dockroll nginx add ./nginx/conf.d ./nginx/upstreams
dockroll nginx push                       # 打印 sha1:<40位hex>；apply 异步
dockroll nginx status                     # 当前生效 id 与最近任务（RESULT 列是 job id）

# 4. 部署服务（镜像取 compose 主服务）
dockroll deploy add ./docker-compose.yml ./.env
dockroll deploy push                      # 打印服务名与稳定 release id；部署异步
dockroll nginx status                     # 任务列表（RESULT 列即 job id）
dockroll job <job_id>                     # 部署进度（job id 取自 RESULT 列）

# 5. 查看 / 排障
dockroll services
dockroll status api
dockroll logs api                         # deploy.log 最后 50 行
dockroll logs api --full -n 200           # 完整操作日志（dockroll.log）
```

`nginx.mode: managed` 下，第一次 `nginx push` 才会把站点配置推到 80/443；
在此之前容器只有默认配置。要回到旧版本：把 compose 的 image 改回旧 tag，
再 `deploy add` + `deploy push` 即可。

## 架构

![dockroll 架构图](docs/architecture.zh.svg)

CI 与运维机只通过 SSH relay 调用 CLI，本机 CLI 走控制 socket。`dockroll-agent` 是唯一驱动 Docker 与 nginx、记录状态的组件。客户端流量经 nginx 进入应用，镜像经镜像仓库流转（不经过 CLI）。

## 工作流程

部署与 nginx 配置共用同一套上传包机制：`dockroll deploy add <文件...>` 暂存 compose 文件及其引用的额外文件（`.env`、bind mount 源等），`dockroll deploy push` 上传校验、记录服务 release 并立即返回（服务名与镜像取 compose 文件：单服务自动取，多服务用 `x-dockroll.service`）。release 记录与内部队列项在同一个事务中提交。对同一份暂存包重复 push 会复用持久化的 submission ID 并返回同一 release，不会重复排队；再次执行 `deploy add` 会创建新的有意发布，即使内容未变化。进行中的 release 输入不会被清理；每个服务最近一次失败 release 的输入会保留到后续某次 release 成功。上传目录会成为服务在宿主机上的项目目录（`/var/lib/dockroll/uploads/<id>`），compose 中的相对路径按此解析；成功后会清理更早且不再引用的上传包。

部署任务按 `x-dockroll.strategy` 选择策略执行（默认 `singleton`）：

- **所有策略共用**：校验 compose（按服务落盘），拉取主服务镜像；镜像 ID 与 compose 哈希都未变则跳过；然后渲染 compose。
- **`singleton`（默认）**：固定单一 slot/项目（`dockroll_<name>_singleton`）；`docker compose up -d --remove-orphans` 原地替换容器；轮询新主容器健康端点直到 2xx；写入单 server 的 nginx upstream，更新服务记录并清理旧镜像。旧容器先停、新容器后起，健康检查通过前有短暂空窗；失败时恢复上一份渲染的 compose，并把 upstream 刷新到实际容器。
- **`bluegreen`**（`x-dockroll.strategy: bluegreen`）：分配新 slot（`port_pool` 空闲端口或短随机 id），启动并等待健康检查，把新 slot 加入 upstream（`weight_new` 对 `weight_old`），观察期内（`canary_seconds`）复查，不健康则销毁新 slot 并恢复旧 upstream；随后只保留新 slot、重载，销毁旧 slot 并清理旧镜像。`canary_seconds: 0` 时完全跳过加权阶段：upstream 从仅旧 slot 直接切到仅新 slot。加权 upstream 写入后，观察期转入后台运行并释放串行任务队列，不阻塞其他服务的部署与 nginx 配置推送。

> 长连接（WebSocket、SSE）：重载不断开已有连接，权重只影响新连接。旧连接在停止时由应用自行优雅关闭（如发 WebSocket close 帧）让客户端重连到新 slot；`stop_timeout` 是硬上限。

## 一键安装

```bash
# 新装/升级
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
```

- 先准备 Docker 前置条件：缺 Docker Engine 时询问后从 `https://get.docker.com` 安装（`--force` 跳过确认）、确保引擎在运行、补齐 `docker compose` 插件、创建 `dockroll` 网络、预拉 `nginx:stable-alpine` 镜像（无终端时默认不安装，直接报错退出）
- 识别系统/架构，下载两个 release 资产并校验 `SHA256SUMS`
- 安装 `/usr/local/bin/dockroll`、`/usr/local/bin/dockroll-agent`、配置模板（不存在才写）、`/var/lib/dockroll`、`dockroll.service` 与 `dockroll` 系统用户；**不启动、不 enable**
- 在 root 家目录建 `~/dockroll -> /var/lib/dockroll/slots` 软链；宿主有 nginx 且含 `conf.d` 时自动配置 upstream include
- 重跑即升级：运行中的服务经终端确认后停止，升级完恢复；自启状态不变
- macOS：可作为 daemon 宿主（需 Docker Desktop 或 docker CLI + compose 插件），也可只装 CLI；daemon 常规由 Linux 的 systemd 托管，但 `dockroll-agent serve` 在 macOS 上也能运行

需要 root（统一用 `| sudo sh`）。

其他选项（`sh -s --`）：

```bash
# 卸载（保留配置与数据）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --uninstall
# 固定版本（或 DOCKROLL_VERSION=<tag>）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --version v1.2.3
# 跳过交互确认（升级停服、安装 docker compose）
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --force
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
   # map $http_upgrade $connection_upgrade { default upgrade; '' close; }
   location / {
       proxy_pass http://dockroll_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```


### nginx 配置包（add / push）

`dockroll nginx add <文件或目录>...` 按 basename 在本地暂存（目录保留内部结构），`dockroll nginx push` 上传 gzip tar 包并按 meta 逐文件校验（路径、大小、sha256）。daemon 解包到 `/var/lib/dockroll/uploads/<id>/`，缺省时注入默认 `nginx.conf`/`mime.types`（标准 `conf.d/*.conf` + `/etc/nginx/upstreams/*.conf` 布局；自带 `nginx.conf` 则完全自定义），按实时状态生成 `upstreams/<service>.conf`，用 `docker run ... nginx -t` 预校验后切换（managed：按 `/var/lib/dockroll/nginx/<id>:/etc/nginx:ro` 重建容器；host：先快照 `/etc/nginx` 再同步覆盖并重载）。切换失败切回旧配置并删除候选，成功删除旧目录。bundle id 是归档的 sha1 摘要（`sha1:<40位hex>`）；同一 bundle 再次 push 会跳过上传并重新执行 apply。任意顶层目录（含 `secrets/`）原样拷贝，`upstreams/` 为种子目录。

### 托管 nginx

`nginx.mode: managed` 下 dockroll 自己运行入口 nginx（compose 项目 `dockroll-nginx`，网络 `dockroll`，端口 80/443）：

- 活动工作目录 `<nginx.root_dir>/<id>` 以只读挂到 `/etc/nginx`；docker bind mount 在容器创建时固定，因此切换配置（以及 `nginx reload`）会重建容器（80/443 无法共享，有短暂断流）；
- 服务部署只改写 `<active_dir>/upstreams/<service>.conf` 并 `docker exec nginx -s reload`，不重启容器、零停机；
- 应用容器加入 `dockroll` 网络，按容器 IP 访问，无需宿主端口池。

### 宿主 nginx（host 模式）

`nginx.mode: host` 驱动裸机 nginx：一次 push 会用新配置树覆盖 `/etc/nginx`（覆盖前把原配置快照到 `nginx.root_dir`，校验、重载或启动失败时还原），再经 `reload_command` / `systemctl reload nginx` / `nginx -s reload` 重载。部署只写 `/etc/nginx/upstreams/<service>.conf` 并重载，不创建容器。宿主有 nginx 且含 `conf.d` 时，安装脚本会写入 `include /etc/nginx/upstreams/*.conf;`。

### upstream 文件归属

每次配置 push 时，新工作目录中的 `upstreams/<service>.conf` 按实时部署状态重新生成。包里提供种子 `upstreams/<service>.conf` 时，marker 之外内容以种子为准、marker 之间填实时 servers；未提供种子的服务生成标准文件。部署时 dockroll 只替换 marker 之间的 server 行，其余逐字节保留；缺 upstream 块/marker 自动补齐（残缺 marker 报错）。

## CLI

`dockroll` 是 CLI，`dockroll-agent` 是守护进程（`serve`，以及给 SSH forced-command 会话用的 `relay`）。它在 `127.0.0.1:7333`（仅回环、无内置鉴权）和 Unix 控制 socket `/run/dockroll/control.sock`（0660 `root:dockroll`）上提供同一套 HTTP API。本机 CLI 走控制 socket；远程 CI、外部管理 CLI 与运维机用 `--host user@host`（或 `DOCKROLL_SSH_HOST=user@host`），执行 `ssh -T user@host dockroll-agent relay` 把 API 经中继管道送进同一个 socket（不经过 shell，SSH 即认证）。子命令参数可以写在位置参数前后任意位置。

```bash
# 目标机 ~dockroll/.ssh/authorized_keys 中加一行
# command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@host

dockroll deploy add ./docker-compose.yml
dockroll deploy push --host dockroll@prod
dockroll services --host ops@prod   # 外部管理 CLI 走 SSH
```

#### CI 接入

每台目标机、每个 CI 工程配置一次：

1. 在目标机创建 `dockroll` 的 `.ssh` 目录（安装脚本只创建用户，不建家目录），生成专用部署 key，把公钥加上 forced command 写进 `/home/dockroll/.ssh/authorized_keys`：
   ```bash
   # 目标机上
   sudo install -d -m 700 -o dockroll -g dockroll /home/dockroll/.ssh
   # CI 或运维机上
   ssh-keygen -t ed25519 -N '' -C ci@dockroll -f ci_deploy
   # 追加到目标机 /home/dockroll/.ssh/authorized_keys：
   # command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@dockroll
   ```
2. 把私钥和目标地址放进 CI secrets，例如 `DOCKROLL_SSH_KEY`（私钥全文）与 `DOCKROLL_SSH_HOST=dockroll@prod`。
3. 流水线里落 key 并调用 CLI：
   ```bash
   install -d -m 700 ~/.ssh
   printf '%s\n' "$DOCKROLL_SSH_KEY" > ~/.ssh/id_ed25519
   chmod 600 ~/.ssh/id_ed25519
   ./dockroll deploy add ./docker-compose.yml
   ./dockroll deploy push        # 由 DOCKROLL_SSH_HOST 选择远端 daemon
   ```

`known_hosts` 不用预置（`StrictHostKeyChecking=accept-new` 首次连接自动记录）。私钥不能带 passphrase（CLI 用 `BatchMode=yes` 调 `ssh`），要带就先用 `ssh-agent` 加载。目标机可接受任意多把 key（每行一把）：CI 与运维机可以共用一把，也可以分开。

```bash
# 暂存 compose（以及它引用的额外文件，如 .env），再部署：
# 镜像取 compose 主服务的 image:
dockroll deploy add ./docker-compose.yml ./.env
dockroll deploy push

dockroll services                 # 服务表格
dockroll status api               # 单个服务的全部生效字段
dockroll job <job_id>             # 部署进度
dockroll logs api                 # 当前 slot 的 deploy.log 最后 50 行
dockroll logs api --full -n 200   # 完整操作日志（dockroll.log）
dockroll logs api -f              # 跟随
dockroll nginx add ./nginx/conf.d ./nginx/upstreams  # 本地暂存配置包（有静态目录再加 ./nginx/static）
dockroll nginx push                                              # 仅上传并校验完整性（apply 异步执行）
dockroll nginx status             # 当前生效 id 与最近任务
dockroll nginx reload             # 在全局锁下校验（nginx -t）并重载 nginx
dockroll upgrade                  # 用最新 release 替换两个二进制
dockroll version
```

- `deploy push` 打印服务名与稳定 release id；`nginx push` 打印 bundle id（`sha1:<40位hex>`，即归档摘要）。两条命令都会在后台工作完成前返回。可通过 `GET /internal/releases/<release_id>` 查看 release；旧 task/job 检查仍可使用 `dockroll nginx status --json` 与 `dockroll job <job_id>`
- `--json`（`deploy push` / `nginx push` / `services` / `status` / `job` / `nginx status`）输出原始 API 响应
- `logs` 读宿主机本地磁盘上的 slot 目录，需在宿主机执行（带 `--host` 或设了 `DOCKROLL_SSH_HOST` 都会被拒绝）
- `upgrade`（需要 root）校验 `SHA256SUMS` 后原子替换两个二进制，不留上一版副本。有任务进行中：写入空的 `dockroll.prev` 标记，守护进程拒绝新部署/上传（`503`）、等队列任务与活跃部署（含观察期）全部结束后退出，systemd 用新二进制拉起并删除标记。空闲：终端询问是否 `systemctl restart dockroll`；每次启动都会清理残留标记
- `dockroll serve [flags]` / `dockroll agent ...` 派发到 `dockroll-agent`（`DOCKROLL_AGENT` 可改路径）；旧的 `dockroll --config ...` 仍会启动 agent

## compose 约定

- 单文件；所有 service 必须写 `image:`（拒绝 `build:`），不允许 `network_mode`，只有主服务可以写 `ports`
- `container_name` 会被删掉；主服务原有宿主端口映射搬到 `expose`，只保留 `127.0.0.1:<slot>:<target>`
- 主服务：只有一个 service 时自动推断；多 service 用 `x-dockroll.service` 指定。目标端口：`x-dockroll.port`，否则取 `ports`/`expose` 里唯一的容器端口；端口里含 `${VAR}` 会被拒绝
- `x-dockroll.strategy` 选择部署策略：`singleton`（默认）或 `bluegreen`：
  - `singleton`：固定单一 slot/项目（`dockroll_<name>_singleton`），`compose up` 原地替换容器，健康检查通过后更新单 server upstream；没有观察期与权重。容器替换期间有短暂空窗；失败时恢复上一份渲染的 compose，并恢复 upstream/服务记录。
  - `bluegreen`：双 slot + 加权观察期（`canary_seconds`、`weight_new`、`weight_old` 只在此策略生效），观察期内失败自动回退，零停机。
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

- 项目名：singleton 为 `dockroll_<name>_singleton`，bluegreen 为 `dockroll_<name>_<slot>`；相对路径按上传的部署包目录（`/var/lib/dockroll/uploads/<id>`，含 compose 与 `deploy add` 添加的额外文件）解析。未显式 `name:` 的命名卷在 singleton 下固定不变，在 bluegreen 下按 slot 各自独立——需要持久化的卷请写 `name:`/external，有状态服务不要放进被管理的 compose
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

配置文件可选（`/etc/dockroll/config.yaml`）；带注释的完整示例见 [config.example.yaml](config.example.yaml)。要点：`listen`（默认 `127.0.0.1:7333`，仅回环）、`control_socket`（`/run/dockroll/control.sock`）、`db_path`（`/var/lib/dockroll/dockroll.db`）、`port_pool`（`30000-50000`）、`nginx.mode`（`auto` | `host` | `managed`）、`nginx.root_dir`、`nginx.image`、`nginx.http_port`/`https_port`、`defaults.*`（健康路径、观察窗口、权重、超时、upstream 参数）、`services.<name>`（覆盖 `x-dockroll`）。

服务名匹配 `^[a-z0-9][a-z0-9_-]{0,31}$`。daemon 参数（`serve`）：`--config`、`--listen`、`--db`、`--docker-host`。

## 自动探测

`nginx.mode: auto` 下，检测到宿主 nginx 进程/systemd 单元就使用 host 模式，否则拒绝启动并提示改用 `nginx.mode: managed`；不接管外部 nginx 容器。host 模式 upstream 地址为 `127.0.0.1:<port_pool 端口>`；managed 模式把 slot 加入 `dockroll` 网络并按容器 IP 访问（不发布宿主端口）。host 重载先试 `systemctl reload nginx`，退回 `nginx -s reload`；可用 `nginx.reload_command` / `nginx.validate_command` 覆盖。

## 术语

| 术语 | 含义 |
|---|---|
| bundle | 上传的文件集合，其 id 为归档摘要（`sha1:<40 位hex>`）。 |
| 种子（seed） | 可选的 `upstreams/<service>.conf`，用于自定义 upstream；dockroll 只管理 `dockroll:begin/end servers` marker 之间的行。 |
| slot | 服务的一次部署实例（`singleton`，或 bluegreen 的短 slot id）；host-port 模式下也指 `127.0.0.1:<slot>` 的宿主端口。 |
| task | 队列中的任务单元（`deploy` 或 `nginx-apply`），由串行 worker 执行。 |
| job | 一次部署执行，用 job id 标识；用 `dockroll job <job_id>` 查看进度。 |

## 限制

- 守护进程可运行在 Linux（建议 systemd 管理开机启动）或 macOS（Docker Desktop / docker CLI）；CLI 提供 linux/darwin 二进制
- 一个 nginx 实例对应一个 dockroll；nginx 需能访问上述两种地址方案之一
- 需要 root（或可访问 `docker.sock`、可执行 nginx 命令的权限）以及 `docker compose` 插件
- 单实例（SQLite 单写者）；不支持多节点

## 许可证

采用 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE)，完整条款（含排除方条款）见 [LICENSE](LICENSE)。
