# dockroll

English | [简体中文](README_zh.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockroll/blob/main/.github/workflows/release.yml)

A zero-downtime deployment daemon for single-host Docker: takes a standard docker-compose file plus an image tag, rolls it out with a weighted canary window, then retires the old release. Runs under systemd on the host, drives Docker and docker compose directly, and manages nginx upstreams.

- Two static binaries, no CGO: `dockroll` (CLI) and `dockroll-agent` (daemon)
- Standard docker-compose defines the service; dockroll only rewrites image, published port and labels per slot
- Auto-detects host nginx or an nginx container and derives the upstream address scheme
- Weighted canary window (default 120s, new:old = 9:1) with automatic rollback
- State and deployment history in SQLite

## Architecture

![dockroll architecture](docs/architecture.svg)

Each pipeline runs its own `dockroll` CLI; the external CLIs are optional. The app CI does blue-green app releases (`dockroll deploy`), the site CI does nginx site config releases (`dockroll nginx push`), both over SSH relay. An on-host `dockroll` CLI drives the same agent locally over the control socket; external management CLIs use the same SSH relay path as CI. No client touches Docker or nginx directly. Image bytes never travel through the CLI: the app CI pushes them to a registry and `dockroll deploy` only sends the image tag, which the Docker engine pulls from the registry. `dockroll-agent` is the only component that drives the Docker engine, writes and reloads the nginx upstreams, and records deployment state; clients reach the app only through nginx.

## How a deployment works

`POST /internal/deploy`:

1. Validate the compose file (stored per service), pull the primary image; skip if image ID and compose hash already match the running container
2. Allocate a slot (free port from `port_pool` for the host-port scheme, or a short slot id), render the slot compose: primary image overridden, its host port bindings moved to `expose`, only `127.0.0.1:<slot>:<target>` published, `container_name` removed, dockroll labels added
3. `docker compose -p dockroll_<name>_<slot> up -d`, then poll the primary container's health endpoint until 2xx
4. Add the new slot to the nginx upstream (`weight=9` vs old `weight=1`), `nginx -t`, reload
5. Canary window (`canary_seconds`): re-check the new primary container; tear the new slot down and restore the old upstream if it turns unhealthy
6. Cut over to the new slot only, reload, then `docker compose down` the old slot and prune its image

> Long-lived connections (WebSocket, SSE): a reload keeps established connections and weights only affect new ones. Close them in your app on stop (e.g. a WebSocket close frame) so clients reconnect to the new slot; `stop_timeout` is the hard limit.

## One-line install

```bash
# Install / upgrade
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
```

- Detects OS/arch, downloads both release assets (`dockroll-<linux|darwin>-<amd64|arm64>` and `dockroll-agent-<linux|darwin>-<amd64|arm64>`), verifies `SHA256SUMS`
- Installs `/usr/local/bin/dockroll` (CLI) and `/usr/local/bin/dockroll-agent` (daemon), the config template (if absent), `/var/lib/dockroll`, and the `dockroll.service` unit (`dockroll-agent serve`) on Linux/systemd; the service is **not started or enabled**; creates the `dockroll` system user for SSH relay sessions
- Links `~/dockroll` in root's home to `/var/lib/dockroll/slots` so slot directories and logs are one `cd` away; skipped if something already exists at that path
- Checks the `docker compose` plugin; prompts to install it when missing (skipped confirmation with `--force`)
- Configures the nginx upstream include when a host nginx with `conf.d` is present, otherwise prints the line to add
- Re-running upgrades: a running service is stopped after confirmation on the terminal and restored to running afterwards; a stopped one stays stopped; enabled state is unchanged
- `--uninstall` stops and disables the service, removing the unit and binary (config and data are kept)
- macOS: binary only

The script needs root (writes `/usr/local/bin`, `/etc`, the unit, reloads nginx, installs compose when asked) — always run it through `| sudo sh`.

Extra options (via `sh -s --`):

```bash
# Uninstall (keeps config and data)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --uninstall
# Local debugging with a local binary
sudo ./install.sh --local ./dist/dockroll-linux-amd64
```

### Wiring up nginx

1. Upstream include — auto-configured by the installer when possible; otherwise add inside `http {}`:

   ```nginx
   include /etc/nginx/upstreams/*.conf;
   ```

2. Point your site at the generated upstream (`-` in service names becomes `_`):

   ```nginx
   location / {
       proxy_pass http://dockroll_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```

3. Trigger deploys from CI or an ops machine over SSH (`dockroll --host`); keep `127.0.0.1:9000` loopback-only and do not expose it publicly. The TCP API has no authentication of its own.

### Site config releases

nginx business config (`server` / `location`) is versioned by dockroll as site releases instead of hand-edited files:

```
<nginx.sites_dir>/<site>/
  releases/<id>/conf/*.conf      # http{} context config
  releases/<id>/static/**        # optional static files
  releases/<id>/manifest.json
  current -> releases/<id>
  .previous                      # id used by rollback
```

`dockroll nginx push <site> <dir>` packs `<dir>` (only `conf/` and `static/` are accepted serverside; symlinks and path escapes are rejected), posts it as a tar stream, and the daemon runs under the global nginx lock: materialize candidate release (content-addressed id, identical content is a no-op) -> point `current` at it -> `nginx -t` -> reload only when conf changed -> optional `--check <url>` probes (2xx expected) -> commit and keep the newest 3 releases. Any failure restores the previous symlink (and reloads the old config); `nginx rollback <site>` switches back and reloads. Static-only changes swap the symlink without a reload.

Point nginx at the sites root (managed mode does this for you):

```nginx
include /etc/nginx/upstreams/*.conf;
include /etc/nginx/dockroll/sites/*/current/conf/*.conf;
```

Release paths differ by nginx form: `managed` sees the sites root at `/etc/nginx/dockroll/sites` (the host `<nginx.sites_dir>` is bind-mounted there); a bare-metal nginx and an external nginx container reference the host path `<nginx.sites_dir>/<site>/current/...` (mount that directory into an external container at the same path).

Secrets (TLS keys, htpasswd) go through `dockroll nginx secret put <name>` reading stdin; they are written 0600 under `nginx.secrets_dir` (mounted read-only in managed mode), never logged, and not rolled back with releases. Run `dockroll nginx reload` after rotating a secret.

### Managed nginx

`nginx.mode: managed` makes dockroll run the entry nginx itself as a compose-managed singleton container (`dockroll-nginx`, project `dockroll-nginx`, network `dockroll`, ports 80/443):

- startup creates the host directories, writes the stable `00-dockroll.conf` include (`upstreams/*.conf` + `sites/*/current/conf/*.conf`) and brings the container up;
- app slots join the `dockroll` network and are addressed by container IP, no host port pool needed;
- `static/` and `secrets/` and the sites root are bind-mounted, so releasing a site only moves a symlink and reloads;
- updating nginx's own image is a `singleton` deploy (`x-dockroll.strategy: singleton`); expect a short port gap while the container is replaced.

### Upstream file ownership

Each service has its own file `<upstream_dir>/<service>.conf`. dockroll only owns the `server` lines between the markers; everything else is yours and preserved byte for byte:

```nginx
upstream dockroll_api {
    # dockroll:begin servers dockroll_api
    server 127.0.0.1:30001 weight=9 max_fails=2 fail_timeout=10s;
    server 127.0.0.1:30002 weight=1 max_fails=2 fail_timeout=10s;
    # dockroll:end servers dockroll_api
    keepalive 16;
}
```

- New file: the `upstream` scaffold is created once; afterwards only the marked `server` lines are rewritten
- Existing file without markers: the deploy fails and the file is left untouched
- `server` lines you add outside the markers are never rewritten or removed by dockroll

## CLI

`dockroll` is the CLI; `dockroll-agent` is the daemon (`serve`, plus `relay` for SSH forced-command sessions). The daemon serves the same HTTP API on `127.0.0.1:9000` and on the unix control socket `/run/dockroll/control.sock` (`control_socket`). The on-host CLI connects to that socket by default (`--url`, `DOCKROLL_URL`, or an explicit `control_url` switch it to loopback TCP). Remote use goes through SSH with `--host user@host`. The TCP API has no authentication of its own and only listens on loopback; the control socket is gated by its 0660 `root:dockroll` permissions, and SSH is its own authentication. Subcommand flags may appear before or after positional arguments.

Remote CI, external management CLIs and operations workstations all use the same SSH path: `--host user@host` starts `ssh -T user@host dockroll-agent relay`, which pipes the same HTTP API into the control socket; no shell is involved and the daemon stays loopback-only. The same commands, flags and output work everywhere (one forced-command line in `~dockroll/.ssh/authorized_keys` per client key):

```bash
# on the target: add to ~dockroll/.ssh/authorized_keys
# command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@host

dockroll deploy api --image ghcr.io/me/api:$SHA --host dockroll@prod --wait
dockroll services --host ops@prod   # external management CLI over SSH
```

#### CI setup

Once per target and CI project:

1. Create a dedicated deploy key and add its public half to the target's `~dockroll/.ssh/authorized_keys` with the forced command:
   ```bash
   ssh-keygen -t ed25519 -N '' -C ci@dockroll -f ci_deploy
   # authorized_keys line:
   # command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@dockroll
   ```
2. Store the private key and the target in CI secrets, e.g. `DOCKROLL_SSH_KEY` (file contents) and `DOCKROLL_HOST=dockroll@prod`.
3. In the pipeline, materialize the key and call the CLI:
   ```bash
   install -d -m 700 ~/.ssh
   printf '%s\n' "$DOCKROLL_SSH_KEY" > ~/.ssh/id_ed25519
   chmod 600 ~/.ssh/id_ed25519
   ./dockroll deploy api --image ghcr.io/me/api:$SHA --host "$DOCKROLL_HOST" --wait
   ```

`known_hosts` needs no seeding (`StrictHostKeyChecking=accept-new` records the host key on first connect). The key must have no passphrase (the CLI runs `ssh` with `BatchMode=yes`), or be loaded into `ssh-agent` first. A target accepts any number of keys (one line each): CI and ops machines can share one key or use separate ones.

```bash
# First deploy: send the compose file (or --compose - for stdin); later deploys only need --image
dockroll deploy api --image ghcr.io/me/api:1.2.3 --compose ./docker-compose.yml --workdir /srv/api --wait

dockroll services                 # table of services
dockroll status api               # all effective fields for one service
dockroll job <job_id>             # progress of a deployment
dockroll logs api                 # last 50 lines of the current slot's deploy.log
dockroll logs api --full -n 200   # full operation log (dockroll.log)
dockroll logs api -f              # follow
dockroll nginx push api ./nginx/api --check https://api.example.com/   # versioned site config release
dockroll nginx status             # current/previous releases per site
dockroll nginx rollback api       # switch back to the previous release
dockroll nginx reload             # validate (nginx -t) and reload nginx under the global lock
ssh deploy@prod 'dockroll nginx secret put tls/api.key' < api.key   # stdin only, 0600, never logged
dockroll upgrade                  # replace both binaries with the latest release
dockroll version
```

- `--json` on `deploy` / `services` / `status` / `job` prints the raw API response
- `--wait` follows the job, prints each step, and exits 1 when the deployment fails or `--wait-timeout` (default 15m) expires
- `logs` reads the slot directory on the daemon host's local disk (it does not fetch logs over `--host`); run it on the daemon host
- `upgrade` (needs root) downloads both release binaries for this platform, verifies them against `SHA256SUMS` and swaps `/usr/local/bin/dockroll` and `/usr/local/bin/dockroll-agent` atomically; no previous copy is kept
  - deployments in progress: writes an empty `dockroll.prev` restart marker (not a backup binary). The daemon then rejects new deployments (`503`), exits once the active jobs finish, systemd restarts it on the new binary, and the new process deletes the marker on startup
  - idle service: asks on the terminal before `systemctl restart dockroll`; declining or having no terminal leaves the manual command. A leftover `dockroll.prev` is removed on every start
- `dockroll serve [flags]` dispatches to `dockroll-agent serve`; `dockroll agent ...` runs the agent binary directly (plugin-style dispatch, `DOCKROLL_AGENT` overrides the path); bare `dockroll --config ...` is kept for old units and starts the agent too

## Deploy API

Listens on `127.0.0.1:9000` by default; a non-loopback `listen` is rejected at startup. The API has no authentication: local tools use it on loopback or the control socket, remote callers come through the SSH relay (`--host`). `GET /healthz` returns the version for local probes.

| Method | Path | Description |
|---|---|---|
| POST | `/internal/nginx/reload` | Run `nginx -t` and reload under the global nginx lock (used after out-of-band config changes; shared with upstream writes and image swaps) |
| POST | `/internal/sites/{site}/push` | Body: tar(.gz) of `conf/` and/or `static/`; versioned release, validate, reload if conf changed, optional `?check=<url>` probes. Returns release ids |
| POST | `/internal/sites/{site}/rollback` | Switch the site to its previous release, validate and reload |
| GET | `/internal/sites` | Sites with current/previous release ids and stored releases |
| PUT | `/internal/secrets/{name}` | Body: secret bytes, stored 0600 under `nginx.secrets_dir`; content never logged |
| POST | `/internal/deploy` | Body: `name` (required), `image` (overrides the primary service image; required unless `compose` in the same request provides one), `compose` (standard compose YAML; stored per service and optional on later deploys), `workdir` (optional absolute dir for relative paths / `.env`, defaults to the stored compose dir). Returns `202` with a `job_id`; a concurrent deploy of the same service returns `409` |
| GET | `/internal/jobs/{id}` | Deployment progress: `status`, `step`, `error`, timestamps |
| GET | `/internal/services` | Services with effective settings, current container, endpoint and running state |
| GET | `/internal/active` | Deployments still queued or running (`{"active":[...]}`); used by `dockroll upgrade` to defer its restart until they finish |
| GET | `/healthz` | Health check, returns the version |

```bash
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' -d '{
    "name": "api",
    "image": "ghcr.io/me/api:1.2.3",
    "workdir": "/srv/api",
    "compose": "services:\n  web:\n    image: ghcr.io/me/api:1.2.3\n    ports: [\"8080:80\"]\n"
  }'

# later deploys only need the new image
curl -s -X POST http://127.0.0.1:9000/internal/deploy \
  -H 'Content-Type: application/json' -d '{"name":"api","image":"ghcr.io/me/api:1.2.4"}'

curl -s http://127.0.0.1:9000/internal/jobs/<job_id>
curl -s http://127.0.0.1:9000/internal/services
```

### Compose rules

- One file, every service uses `image:` (`build:` is rejected), no `network_mode`, and only the primary service may declare `ports`
- `container_name` is removed; the primary service's host port bindings are moved to `expose` and replaced by `127.0.0.1:<slot>:<target>`
- Primary selection: a single service is inferred; with several, set `x-dockroll.service`. Target port: `x-dockroll.port`, else the unique container port in `ports`/`expose`. Port entries with `${VAR}` are rejected
- `x-dockroll.strategy: singleton` (default `bluegreen`) is for the entry nginx itself: the original `ports`, `container_name` and networks are kept, no slot is allocated and no upstream is written. Deploy = pull new image, run `x-dockroll.validate` (default `nginx -t`) in a throwaway compose container, `docker compose -p dockroll_<name> up -d` in place, then roll back to the previous image on failure. Expect a short port gap during the container swap; 80/443 cannot be shared by two instances
- This block sets per-service defaults (all optional; `config.yaml` overrides win):

  ```yaml
  x-dockroll:
    service: web
    port: 80
    health_path: /healthz
    canary_seconds: 120
    weight_new: 9
    weight_old: 1
    stop_timeout: 15
    # strategy: singleton    # for the entry nginx itself (keeps ports/container_name)
    # validate: "nginx -t"   # singleton pre-validation command
  ```

- Runs as its own compose project `dockroll_<name>_<slot>`; relative paths resolve against `workdir` (or the stored compose dir). Named volumes without an explicit `name:` are per-slot — use `name:`/external for persistent data, and keep stateful services out of the managed compose
- Your own compose file is never modified, and you can still run `docker compose` yourself for other projects

### Slot directory and logs

Each slot is rendered to `<db dir>/slots/<name>-<slot>/docker-compose.yml` (also reachable as `~/dockroll/<name>-<slot>` for root) with a top-level `name: dockroll_<name>_<slot>`, so you can `cd` into that directory and run `docker compose ps | logs | down` directly (add `--project-directory <workdir>` if you bring it up manually, so relative paths resolve as before).

The same directory is the troubleshooting dump for that deployment:

| File | Content |
|---|---|
| `docker-compose.yml` | Rendered compose for this slot (removed when the slot is retired) |
| `deploy.log` | Deployment log: steps, timing, routing/canary decisions, final result |
| `dockroll.log` | Full operation log: compose commands with their complete output, every health probe, upstream writes, nginx validation/reload, errors |

Both logs start with the same header block: dockroll version, job id, service, requested and effective image, image ID and repo digests, target port / health path / canary / weights / workdir, and the slot id, host port, compose project and directory.

Logs are kept after the old slot is torn down (a later deploy reusing the same slot id starts fresh logs). A deploy that ends before a slot exists (validation/pull failure, or "already up to date") writes its logs to `slots/<name>-job-<job_id>/`.

## Configuration

The config file is optional (`/etc/dockroll/config.yaml`); built-in defaults apply when absent. Full commented example: [config.example.yaml](config.example.yaml).

| Key | Default | Description |
|---|---|---|
| `listen` | `127.0.0.1:9000` | HTTP listen address (loopback only; non-loopback is rejected) |
| `control_socket` | `/run/dockroll/control.sock` | Unix socket for local CLI and SSH relay sessions; set `off` to disable |
| `control_url` | `http://127.0.0.1:9000` | Loopback TCP endpoint for the local CLI when not using the control socket; setting it explicitly forces TCP. Remote targets use `--host` (SSH). `DOCKROLL_URL` env var works too |
| `db_path` | `/var/lib/dockroll/dockroll.db` | SQLite file; its directory also stores `compose/` and `slots/` |
| `docker_host` | `unix:///var/run/docker.sock` | `DOCKER_HOST` env var works too |
| `port_pool` | `30000-50000` | Host port pool (host-port scheme); a random free port is picked per deploy |
| `nginx.mode` | `auto` | `auto` detect; or force `host` / `docker` / `managed` |
| `nginx.image` | `nginx:stable-alpine` | Image for `mode: managed` (also the target of singleton image upgrades) |
| `nginx.sites_dir` | `/var/lib/dockroll/sites` | Host directory of site releases (`<site>/releases/<id>/` + `current` symlink); mounted at `/etc/nginx/dockroll/sites` in managed mode |
| `nginx.secrets_dir` | `/var/lib/dockroll/secrets` | Host directory for secrets written via the API (0600); mounted read-only at `/etc/nginx/dockroll/secrets` in managed mode |
| `nginx.bootstrap_dir` | `/var/lib/dockroll/nginx/bootstrap` | Host directory holding the managed container's stable `00-dockroll.conf` (mounted at `/etc/nginx/conf.d`) |
| `nginx.http_port` / `https_port` | `80` / `443` | Published ports of the managed nginx container |
| `nginx.container` | empty | nginx container name when several exist |
| `nginx.network` | empty | Network name when the nginx container has several |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | Upstream conf dir, must be included by nginx |
| `defaults.health_path` | `/healthz` | Health check path |
| `defaults.container_port` | `0` | Fallback target port when compose does not resolve one |
| `defaults.canary_seconds` | `120` | Canary window (0 cuts over immediately) |
| `defaults.weight_new` / `weight_old` | `9` / `1` | Weights during the window |
| `defaults.stop_timeout` | `15` | Graceful stop timeout used for `compose down` |
| `defaults.health_timeout` | `60` | Health check timeout for new containers |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | Parameters written into the upstream |
| `services.<name>` | | Per-service overrides over `x-dockroll`: `container_port`, `health_path`, `canary_seconds`, `weight_new`, `weight_old`, `stop_timeout` |

Service names match `^[a-z0-9][a-z0-9_-]{0,31}$`. CLI flags: `--config`, `--listen`, `--db`, `--docker-host`, `--version`.

## Auto-detection

With `nginx.mode: auto`, dockroll looks for a running nginx container (image name contains `nginx`, or `nginx.container`) or a live host nginx process / systemd unit; ambiguity or nothing found fails startup. If application containers also use nginx-based images, auto detection sees several candidates — set `nginx.container` (and/or `nginx.mode`) explicitly. In docker mode the container is resolved again on every validate/reload, so recreating it does not require restarting dockroll.

| nginx deployment | Upstream address | New slot |
|---|---|---|
| Host process / host-network container | `127.0.0.1:<port from port_pool>` | Primary service published on `127.0.0.1:<port>` |
| Container on bridge / custom network | `<containerIP>:<container port>` | Primary service joined to the same network, no host port published |

Host-mode reload tries `systemctl reload nginx`, falling back to `nginx -s reload`; override with `nginx.reload_command` / `nginx.validate_command`.

## Build and release

Requires Go 1.26+. Pushing a `v*` tag runs `.github/workflows/release.yml`, which tests, cross-compiles and publishes a GitHub Release with `dockroll-{linux,darwin}-{amd64,arm64}`, `dockroll-agent-{linux,darwin}-{amd64,arm64}` plus `SHA256SUMS`.

```bash
make build      # host platform -> dist/dockroll + dist/dockroll-agent
make release    # four targets -> both binaries per platform + SHA256SUMS
make test
```

Builds are static pure-Go (`CGO_ENABLED=0`, `-trimpath`, `-tags netgo,osusergo`, `-ldflags "-s -w -X main.version=<tag>"`); no musl toolchain needed.

## Limitations

- Linux only (systemd recommended for boot-time start)
- One dockroll per nginx instance; nginx must be able to reach one of the two address schemes above
- Needs root (or access to `docker.sock` and nginx commands) and the `docker compose` plugin
- Single instance (SQLite single writer); no multi-node support

## A note

Built by making wishes to DeepSeek, one requirement at a time — with plenty of “no, not like that” and a few arguments about nginx along the way.

Made with ❤️ and DeepSeek from Hangzhou, China 🇨🇳.

## License

Released under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) — see [LICENSE](LICENSE) for the full text, including the excluded-party terms.
