# dockworker

English | [简体中文](README_zh.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockworker)](https://github.com/cuipeiyu/dockworker/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockworker/blob/main/.github/workflows/release.yml)

A zero-downtime deployment daemon for single-host Docker: pulls images, starts new containers, health-checks them, shifts traffic by weight, cuts over, and reclaims old containers and images. Runs under systemd on the host, drives Docker directly, and manages nginx upstreams.

- Single static binary, no CGO, zero-config startup
- Auto-detects host nginx or an nginx container and derives the upstream address scheme
- Weighted canary window (default 120s, new:old = 9:1) with automatic rollback
- Deployment state and history in SQLite

## How a deployment works

`POST /internal/deploy`:

1. Pull and inspect the image; if it matches the running container, succeed (idempotent)
2. Pick a free port from `port_pool` (host-port scheme only) and start the new container
3. Poll `http://<new endpoint><health_path>` until 2xx
4. Write the nginx upstream (new `weight=9`, old `weight=1`), run `nginx -t` and reload; on failure the old config and container are kept
5. Canary window (`canary_seconds`): re-check the new container; roll back if it turns unhealthy
6. Cut over to the new container only, then `docker stop` and remove the old one
7. Remove the old image if nothing uses it

State lives in SQLite; container labels (`dockworker.service`, `dockworker.port`, `dockworker.containerport`) let dockworker reconcile with Docker after a restart.

> Long-lived connections (WebSocket, SSE): a reload keeps established connections and weights only affect new ones. Close them in your app on stop (e.g. a WebSocket close frame) so clients reconnect to the new container; `stop_timeout` is the hard limit.

## One-line install

```bash
# Install / upgrade
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh
```

- Detects OS/arch, downloads the matching release asset (`dockworker-<linux|darwin>-<amd64|arm64>`), verifies `SHA256SUMS`
- Installs `/usr/local/bin/dockworker`, the config template (if absent), `/var/lib/dockworker`, and the `dockworker.service` unit on Linux/systemd; the service is **not started or enabled**
- Configures the nginx upstream include when a host nginx with `conf.d` is present, otherwise prints the line to add
- Re-running upgrades: a running service is stopped after confirmation on the terminal and restored to running afterwards; a stopped one stays stopped; enabled state is unchanged
- `--uninstall` stops and disables the service, removing the unit and binary (config and data are kept)
- macOS: binary only

Output language follows the locale (`DOCKWORKER_LANG=en|zh` overrides). The script needs root (writes `/usr/local/bin`, `/etc`, the unit, reloads nginx) — always run it through `| sudo sh`; a local-file run (`sh ./install.sh`) re-executes through sudo automatically.

Extra options (via `sh -s --`):

```bash
# Uninstall (keeps config and data)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockworker/main/install.sh | sudo sh -s -- --uninstall
# Local debugging with a local binary
sudo ./install.sh --local ./dist/dockworker-linux-amd64
```

### Wiring up nginx

1. Upstream include — auto-configured by the installer when possible; otherwise add inside `http {}`:

   ```nginx
   include /etc/nginx/upstreams/*.conf;
   ```

2. Point your site at the generated upstream (`-` in service names becomes `_`):

   ```nginx
   location / {
       proxy_pass http://dockworker_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```

3. To trigger deploys from the public internet, expose the hook and set `auth_token`:

   ```nginx
   location = /internal/deploy {
       proxy_pass http://127.0.0.1:9000;
       proxy_set_header Authorization "Bearer <auth_token>";
   }
   ```

### Upstream file ownership

Each service has its own file `<upstream_dir>/<service>.conf`. dockworker only owns the `server` lines between the markers; everything else is yours and preserved byte for byte (like `USER CODE BEGIN/END`):

```nginx
upstream dockworker_api {
    # dockworker:begin servers dockworker_api
    server 127.0.0.1:30001 weight=9 max_fails=2 fail_timeout=10s;
    server 127.0.0.1:30002 weight=1 max_fails=2 fail_timeout=10s;
    # dockworker:end servers dockworker_api
    keepalive 16;
}
```

- New file: the `upstream` scaffold is created once; afterwards only the marked `server` lines are rewritten
- Existing file without markers: the deploy fails and the file is left untouched
- `server` lines you add outside the markers are never rewritten or removed by dockworker

## HTTP API

Listens on `127.0.0.1:9000` by default. With `auth_token` set, requests need `Authorization: Bearer <token>` or `X-Dockworker-Token`.

| Method | Path | Description |
|---|---|---|
| POST | `/internal/deploy` | Trigger a deployment with `{"name":"api","image":"repo/api:1.2.3"}`, or `?name=&image=`. Returns `202` with a `job_id`; a concurrent deploy of the same service returns `409` |
| GET | `/internal/jobs/{id}` | Deployment progress: `status` (queued/running/succeeded/failed), `step`, `error`, timestamps |
| GET | `/internal/services` | Services with effective settings, current container, endpoint and running state |
| GET | `/healthz` | Health check, returns the version |

```bash
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' \
  -d '{"name":"api","image":"nginx:alpine"}'

curl -s http://127.0.0.1:9000/internal/jobs/<job_id>
curl -s http://127.0.0.1:9000/internal/services
```

## Configuration

The config file is optional (`/etc/dockworker/config.yaml`); built-in defaults apply when absent. Full commented example: [config.example.yaml](config.example.yaml).

| Key | Default | Description |
|---|---|---|
| `listen` | `127.0.0.1:9000` | HTTP listen address |
| `db_path` | `/var/lib/dockworker/dockworker.db` | SQLite file |
| `auth_token` | empty | API token; empty disables auth |
| `docker_host` | `unix:///var/run/docker.sock` | `DOCKER_HOST` env var works too |
| `port_pool` | `30000-50000` | Host port pool (host-port scheme); a random free port is picked per deploy. Ranges and comma lists |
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

Service names match `^[a-z0-9][a-z0-9_-]{0,31}$` and are registered on first deploy; the `services` section only overrides defaults (env, volumes, etc.). CLI flags: `--config`, `--listen`, `--db`, `--docker-host`, `--version`.

## Auto-detection

With `nginx.mode: auto`, dockworker looks for a running nginx container (image name contains `nginx`, or `nginx.container`) or a live host nginx process / systemd unit; ambiguity or nothing found fails startup.

| nginx deployment | Upstream address | New container |
|---|---|---|
| Host process / host-network container | `127.0.0.1:<port from port_pool>` | Published with `-p 127.0.0.1:<port>:<container port>` |
| Container on bridge / custom network | `<containerIP>:<container port>` | Joined to the same network, no host port published |

Host-mode reload tries `systemctl reload nginx`, falling back to `nginx -s reload`; override with `nginx.reload_command` / `nginx.validate_command`.

## Build and release

Requires Go 1.26+. Pushing a `v*` tag runs `.github/workflows/release.yml`, which tests, cross-compiles and publishes a GitHub Release with `dockworker-{linux,darwin}-{amd64,arm64}` plus `SHA256SUMS`.

```bash
make build      # host platform -> dist/dockworker
make release    # four targets -> dist/dockworker-{linux,darwin}-{amd64,arm64} + SHA256SUMS
make test
```

Builds are static pure-Go (`CGO_ENABLED=0`, `-trimpath`, `-tags netgo,osusergo`, `-ldflags "-s -w -X main.version=<tag>"`); no musl toolchain needed.

## Limitations

- Linux only (systemd recommended for boot-time start)
- One dockworker per nginx instance; nginx must be able to reach one of the two address schemes above
- Needs root, or a user that can access `docker.sock` and run nginx commands
- Single instance (SQLite single writer); no multi-node support

## License

Released under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) — see [LICENSE](LICENSE) for the full text, including the excluded-party terms.
