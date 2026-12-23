# dockworker

English | [简体中文](README_zh.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockworker/blob/main/.github/workflows/release.yml)

A zero-downtime deployment daemon for single-host Docker: pulls images, starts new containers, health-checks them, shifts traffic by weight, cuts over, and reclaims old containers and images — all automatically. It runs on the host under systemd, drives Docker directly, and takes over nginx's upstream configuration.

- Single static binary, no CGO, runs with zero config
- Auto-detects how nginx is deployed: host process or Docker container (host or bridge network)
- Automatically derives the upstream address scheme: `127.0.0.1:<port>` or `<containerIP>:<containerPort>`
- Weighted canary window (default 120s, new:old = 9:1), rolling back automatically when the new container turns unhealthy
- State and deployment history in SQLite (pure Go driver)
- Deploy API accepts JSON body or query string

## How a deployment works

A deployment (`POST /internal/deploy`):

1. Pull the image and inspect it; if its image ID matches the running container, succeed immediately (idempotent)
2. Pick a free port from the port pool for the host-port scheme (default `30000-50000`, random pick), then create and start the new container
3. Poll `http://<new endpoint><health_path>` until it returns 2xx
4. Write the nginx upstream: new `weight=9` + old `weight=1` → `nginx -t` → reload (on validation failure the file is restored and the old container is untouched)
5. Canary window (`canary_seconds`): periodically re-check that the new container is running and healthy; otherwise switch the upstream back to the old container and discard the new one
6. After the window: upstream keeps only the new container → reload → `docker stop` (graceful) and remove the old container
7. Delete the old image if no container uses it anymore

Container labels: `dockworker.service=<name>`, `dockworker.port=<host port>`, `dockworker.containerport=<container port>`. After a restart, dockworker reconciles SQLite against the actual Docker state and cleans up containers left behind by an interrupted deployment.

> WebSockets and other long-lived connections: an nginx reload does not drop established connections, and weights only affect new connections. Existing connections are closed by the application on `docker stop` (for example, send a WebSocket close frame and let clients reconnect); `stop_timeout` is the hard limit. Clients that reconnect automatically need no extra configuration.

## One-line install

```bash
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh
```

The script performs everything automatically:

- Detects OS and architecture via `uname`, downloads the matching release asset `dockworker-<linux|darwin>-<amd64|arm64>`, and verifies it against `SHA256SUMS`
- Installs `/usr/local/bin/dockworker`, writes the config template `/etc/dockworker/config.yaml` (skipped if present), creates `/var/lib/dockworker`
- Linux + systemd: writes `dockworker.service` and runs `daemon-reload`; the service is **not started and not enabled at boot** — follow the printed next steps with `systemctl enable --now dockworker`
- `--uninstall` disables and stops the service, then removes the unit and the binary
- When host nginx exists and `/etc/nginx/conf.d` exists: writes `/etc/nginx/conf.d/dockworker-upstreams.conf` (`include /etc/nginx/upstreams/*.conf;`), confirms via `nginx -T` that it is actually loaded and `nginx -t` passes, then reloads; otherwise the file is removed and a manual step is printed
- macOS (darwin) has no systemd: only the binary is installed

Output language is picked from the locale (`LC_ALL` / `LC_MESSAGES` / `LANG`): Chinese locales get Chinese messages, everything else gets English. Force it with `DOCKWORKER_LANG=en|zh`.

When done, the script prints "Next steps": `systemctl enable --now dockworker`, status/log commands, config file location, the nginx `proxy_pass` snippet, and a first-deploy `curl` example.

**Why sudo is required**: the script writes `/usr/local/bin`, `/etc`, the systemd unit and reloads nginx. When piped, stdin is occupied by the script itself, so it cannot elevate on its own — always use `| sudo sh`; forgetting sudo fails with the correct command printed. When executed as a local file (`sh ./install.sh`), a non-root run re-executes itself through `sudo`.

Extra options (via `sh -s --`, not needed for normal use):

```bash
# Uninstall (keeps config and data)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh -s -- --uninstall
# Local debugging with a local binary
sudo ./install.sh --local ./dist/dockworker-linux-amd64
```

### Wiring up nginx

1. Upstream include: the installer tries to configure this automatically; if it reports that it could not (for example the main config does not include `conf.d`, or nginx runs in a container), add this inside `http {}` manually:

   ```nginx
   include /etc/nginx/upstreams/*.conf;
   ```

2. Point your site upstream at the upstream block generated by dockworker (`-` in service names is turned into `_`):

   ```nginx
   location / {
       proxy_pass http://dockworker_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```

3. To trigger deployments from the public internet, expose the hook and set `auth_token`:

   ```nginx
   location = /internal/deploy {
       proxy_pass http://127.0.0.1:9000;
       proxy_set_header Authorization "Bearer <auth_token>";
   }
   ```

### Upstream file ownership

Each service has its own file `<upstream_dir>/<service>.conf`. dockworker only owns the **`server` lines** — everything else in the file (upstream header, `keepalive`, your own directives) is yours and stays untouched. Same idea as the `USER CODE BEGIN/END` sections in STM32CubeMX-generated code:

```nginx
upstream dockworker_api {
    # dockworker:begin servers dockworker_api
    server 127.0.0.1:30001 weight=9 max_fails=2 fail_timeout=10s;
    server 127.0.0.1:30002 weight=1 max_fails=2 fail_timeout=10s;
    # dockworker:end servers dockworker_api
    keepalive 16;
}
```

- File does not exist: dockworker creates the `upstream` block with the markers (the scaffold is written once, only the marked lines are owned afterwards).
- File exists with markers: only the lines between the markers are replaced (atomic temp file + rename); upstream header, `keepalive`, and anything before/after the markers is preserved byte for byte.
- File exists without markers: the deploy fails with an explicit error and the file is left untouched — either add the marker lines around the server list you want managed, or remove the file so dockworker recreates it. Files in the old whole-file format (`# managed by dockworker, do not edit`) are migrated automatically.
- Edits inside the markers are overwritten on the next deploy; keep your own directives outside them.
- `server` lines you add outside the markers (in this upstream or in any other upstream block in the same file) are never rewritten or removed by dockworker — they simply become permanent backends. Only the marked server list is tool-managed.

## HTTP API

Listens on `127.0.0.1:9000` by default. When `auth_token` is set, requests must carry `Authorization: Bearer <token>` or `X-Dockworker-Token`.

| Method | Path | Description |
|---|---|---|
| POST | `/internal/deploy` | Trigger a deployment with `{"name":"api","image":"repo/api:1.2.3"}`, or `?name=&image=`. Returns `202` with a `job_id`; a concurrent deploy of the same service returns `409` |
| GET | `/internal/jobs/{id}` | Deployment progress: `status` (queued/running/succeeded/failed), `step`, `error`, timestamps |
| GET | `/internal/services` | Services with effective settings, current container, endpoint and running state |
| GET | `/healthz` | Health check, returns the version |

Example:

```bash
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' \
  -d '{"name":"api","image":"nginx:alpine"}'

curl -s http://127.0.0.1:9000/internal/jobs/<job_id>
curl -s http://127.0.0.1:9000/internal/services
```

## Configuration

The config file is optional: defaults to `/etc/dockworker/config.yaml` and built-in defaults apply when absent. See [config.example.yaml](config.example.yaml) for the full commented example. Key options:

| Key | Default | Description |
|---|---|---|
| `listen` | `127.0.0.1:9000` | HTTP listen address |
| `db_path` | `/var/lib/dockworker/dockworker.db` | SQLite file |
| `auth_token` | empty | API token; empty disables auth |
| `docker_host` | `unix:///var/run/docker.sock` | `DOCKER_HOST` env var works too |
| `port_pool` | `30000-50000` | Host port pool for the host-port scheme; one free port is picked randomly per deploy. Supports `a-b` ranges and comma lists |
| `nginx.mode` | `auto` | `auto` detect; or force `host` / `docker` |
| `nginx.container` | empty | nginx container name when several exist |
| `nginx.network` | empty | Network name when the nginx container has several |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | Upstream conf dir, must be included by nginx |
| `defaults.health_path` | `/healthz` | Health check path |
| `defaults.canary_seconds` | `120` | Canary window (0 cuts over immediately) |
| `defaults.weight_new` / `weight_old` | `9` / `1` | Weights during the window |
| `defaults.stop_timeout` | `15` | Graceful stop timeout for `docker stop` |
| `defaults.health_timeout` | `60` | Health check timeout for new containers |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | Parameters written into the upstream |
| `services.<name>` | | Per-service overrides: `container_port`, `health_path`, `env`, `volumes`, `canary_seconds`, `weight_new`, `weight_old`, `stop_timeout` |

Service name rule: `^[a-z0-9][a-z0-9_-]{0,31}$`. Services do not need to be declared up front — they are registered on first deploy; the `services` section only overrides defaults (env vars, volumes, etc.).

CLI flags: `--config`, `--listen`, `--db`, `--docker-host`, `--version` (take precedence over config and environment).

## Auto-detection rules

At startup dockworker detects the nginx deployment (`nginx.mode: auto`):

- **docker**: a running container whose image name contains `nginx`, or the one named by `nginx.container`. Multiple containers, or a host nginx alongside, fail startup with an explicit hint
- **host**: `/run/nginx.pid` (or `/var/run/nginx.pid`) points to a live nginx process, or the systemd `nginx` unit is active

The address scheme follows from the detected mode:

| nginx deployment | Upstream address | New container |
|---|---|---|
| Host process / container with `network_mode: host` | `127.0.0.1:<port from port_pool>` | Published with `-p 127.0.0.1:<port>:<container port>` |
| Container on bridge / custom network | `<containerIP>:<container port>` | Joined to the same network, no host port published |

In host mode reload tries `systemctl reload nginx` then falls back to `nginx -s reload`; override with `nginx.reload_command` / `nginx.validate_command`.

## Build and release

Requires Go 1.26+.

**Release**: pushing a `v*` tag (e.g. `git tag v0.1.0 && git push --tags`) triggers `.github/workflows/release.yml`, which tests, cross-compiles and creates a GitHub Release with four static binaries plus `SHA256SUMS`:

```
dockworker-linux-amd64   dockworker-linux-arm64
dockworker-darwin-amd64  dockworker-darwin-arm64
```

The `dockworker-linux-<arch>` asset name is what `install.sh` downloads.

**Local build** (equivalent to the workflow):

```bash
make build      # host platform -> dist/dockworker
make release    # four targets -> dist/dockworker-{linux,darwin}-{amd64,arm64} + SHA256SUMS
make test
```

Build flags: `CGO_ENABLED=0`, `-trimpath`, `-tags netgo,osusergo`, `-ldflags "-s -w -X main.version=<tag>"`. The project has no CGO dependencies, so the binaries are fully static and glibc-independent (equivalent to a musl static build); no musl cross toolchain is needed.

## Limitations

- Linux only (systemd recommended for boot-time start)
- One dockworker per nginx instance; nginx must be able to reach one of the two address schemes above
- Needs root, or a user that can access `docker.sock` and run nginx commands
- Single instance (SQLite single writer); no multi-node support

## License

Released under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) — see [LICENSE](LICENSE) for the full text, including the excluded-party terms.
