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

CI and ops machines only talk to the CLI over SSH relay; the on-host CLI uses the control socket. `dockroll-agent` is the only component that drives Docker and nginx and records state in SQLite. Clients reach the app through nginx, and images move through a registry (never through the CLI).

## How a deployment works

A deploy request runs the strategy selected by `x-dockroll.strategy` (default `singleton`):

- **All strategies**: validate the compose file (stored per service), pull the primary image, skip if image ID and compose hash already match the running container, then render the compose.
- **`singleton` (default)**: one fixed slot/project (`dockroll_<name>_singleton`); `docker compose up -d --remove-orphans` replaces the container in place; poll the new primary container's health endpoint until 2xx; write a single-server nginx upstream, update the service record and prune the old image. The old container stops before the new one starts, so expect a short gap until healthy; on failure the previous rendered compose is restored and the upstream refreshed to match.
- **`bluegreen`** (`x-dockroll.strategy: bluegreen`): allocate a new slot (a free port from `port_pool` or a short slot id), bring it up, wait healthy, add it to the upstream (`weight_new` vs `weight_old`), re-check during the `canary_seconds` window (tear the new slot down and restore the old upstream if unhealthy), cut over to the new slot only, `down` the old slot and prune its image. With `canary_seconds: 0` the weighted phase is skipped entirely: the upstream goes straight from old-only to new-only.

> Long-lived connections (WebSocket, SSE): a reload keeps established connections and weights only affect new ones. Close them in your app on stop (e.g. a WebSocket close frame) so clients reconnect to the new slot; `stop_timeout` is the hard limit.

## One-line install

```bash
# Install / upgrade
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
```

- Detects OS/arch, downloads both release assets and verifies `SHA256SUMS`
- Installs `/usr/local/bin/dockroll`, `/usr/local/bin/dockroll-agent`, the config template (if absent), `/var/lib/dockroll`, the `dockroll.service` unit, and the `dockroll` system user; the service is **not started or enabled**
- Links `~/dockroll` (root) to `/var/lib/dockroll/slots`; checks the `docker compose` plugin (prompts to install when missing); configures the nginx upstream include when a host nginx with `conf.d` exists
- Re-running upgrades: an active service is stopped after terminal confirmation and restored afterwards; enabled state is unchanged
- macOS: CLI binary only

Needs root (`| sudo sh`).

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

`dockroll nginx push <site> <dir>` packs `<dir>` (only `conf/` and `static/`; symlinks and path escapes are rejected) and uploads it as a tar stream. Under the global nginx lock the daemon:

- stores the candidate as a content-addressed release (identical content is a no-op)
- points `current` at it, runs `nginx -t`, and reloads only when conf changed
- runs optional `--check <url>` probes (2xx expected)
- commits and keeps at most 3 releases

Any failure restores the previous symlink and reloads the old config; `nginx rollback <site>` switches back. Static-only changes move the symlink without a reload.

Point nginx at the sites root (managed mode does this for you):

```nginx
include /etc/nginx/upstreams/*.conf;
include /etc/nginx/dockroll/sites/*/current/conf/*.conf;
```

Release paths differ by nginx form: `managed` sees the sites root at `/etc/nginx/dockroll/sites`; a bare-metal or external nginx references the host path `<nginx.sites_dir>/<site>/current/...` (mount it into an external container at the same path).

Secrets (TLS keys, htpasswd) go through `dockroll nginx secret put <name>` reading stdin; they are written 0600 under `nginx.secrets_dir` (mounted read-only in managed mode), never logged, and not rolled back with releases. Run `dockroll nginx reload` after rotating a secret.

### Managed nginx

`nginx.mode: managed` makes dockroll run the entry nginx itself as its own compose project (`dockroll-nginx`, network `dockroll`, ports 80/443), independent of the deploy strategies:

- startup creates the host directories, writes the stable `00-dockroll.conf` include (`upstreams/*.conf` + `sites/*/current/conf/*.conf`) and runs `docker compose up -d` for the container;
- app slots join the `dockroll` network and are addressed by container IP, no host port pool needed;
- `static/` and `secrets/` and the sites root are bind-mounted, so releasing a site only moves a symlink and reloads;
- updating nginx's own image is a config change: set `nginx.image` and restart dockroll; startup regenerates the compose and recreates the container (short port gap while 80/443 cannot be shared).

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

New files are scaffolded once with the markers; an existing file without markers fails the deploy and is left untouched; `server` lines you add outside the markers are never touched.

## CLI

`dockroll` is the CLI; `dockroll-agent` is the daemon (`serve`, plus `relay` for SSH forced-command sessions). It serves the same HTTP API on `127.0.0.1:7333` (loopback only, no intrinsic auth) and on the control socket `/run/dockroll/control.sock` (0660 `root:dockroll`). The on-host CLI uses the socket by default (`--url` forces loopback TCP for one invocation); remote CI, external management CLIs and ops machines use `--host user@host`, which runs `ssh -T user@host dockroll-agent relay` and pipes the API into the same socket (no shell; SSH is the authentication). Subcommand flags may appear before or after positional arguments.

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
dockroll nginx secret put tls/api.key --host ops@prod < api.key   # stdin only, 0600, never logged
dockroll upgrade                  # replace both binaries with the latest release
dockroll version
```

- `--json` (`deploy` / `services` / `status` / `job`) prints the raw API response; `--wait` follows the job, prints each step, and exits 1 on failure or `--wait-timeout` (default 15m)
- `logs` reads the slot directory on the daemon host's local disk; run it on the daemon host (`--host` is rejected)
- `upgrade` (needs root) verifies `SHA256SUMS` and atomically swaps both binaries (no previous copy kept). With deployments in progress it writes an empty `dockroll.prev` marker: the daemon rejects new deploys (`503`), exits when active jobs finish, and systemd restarts it on the new binary, which deletes the marker. Idle: asks on the terminal before `systemctl restart dockroll`; a leftover marker is removed on every start
- `dockroll serve [flags]` / `dockroll agent ...` dispatch to `dockroll-agent` (`DOCKROLL_AGENT` overrides the path); bare `dockroll --config ...` still starts the agent

## Compose rules

- One file, every service uses `image:` (`build:` is rejected), no `network_mode`, and only the primary service may declare `ports`
- `container_name` is removed; the primary service's host port bindings are moved to `expose` and replaced by `127.0.0.1:<slot>:<target>`
- Primary selection: a single service is inferred; with several, set `x-dockroll.service`. Target port: `x-dockroll.port`, else the unique container port in `ports`/`expose`. Port entries with `${VAR}` are rejected
- `x-dockroll.strategy` picks the deployment strategy: `singleton` (default) or `bluegreen`:
  - `singleton`: one fixed slot/project (`dockroll_<name>_singleton`), `compose up` replaces the container in place, a single-server upstream is updated after the health check; no canary/weights. Short gap while the container is swapped; on failure the previous rendered compose is restored and the upstream/service record are restored.
  - `bluegreen`: two slots plus weighted canary (`canary_seconds`, `weight_new`, `weight_old` apply only here), automatic rollback during the canary window, zero downtime.
- This block sets per-service defaults (all optional; `config.yaml` overrides win):

  ```yaml
  x-dockroll:
    service: web
    port: 80
    health_path: /healthz
    stop_timeout: 15
    # strategy: singleton    # default; bluegreen for zero-downtime
    # canary_seconds: 120    # bluegreen only
    # weight_new: 9          # bluegreen only
    # weight_old: 1          # bluegreen only
  ```

- Runs as its own compose project: `dockroll_<name>_singleton` for singleton, `dockroll_<name>_<slot>` for bluegreen; relative paths resolve against `workdir` (or the stored compose dir). Named volumes without an explicit `name:` are stable for singleton (fixed project) but per-slot for bluegreen — use `name:`/external for persistent data, and keep stateful services out of the managed compose
- Your own compose file is never modified, and you can still run `docker compose` yourself for other projects

## Slot directory and logs

Each slot is rendered to `<db dir>/slots/<name>-<slot>/docker-compose.yml` (root: also `~/dockroll/<name>-<slot>`), with a top-level `name:` matching its compose project (`dockroll_<name>_singleton` for singleton, `dockroll_<name>_<slot>` for bluegreen), so you can `cd` in and run `docker compose ps | logs | down` directly (add `--project-directory <workdir>` when bringing it up manually). Singleton always uses the fixed slot `singleton`; its logs live in `<name>-singleton/`.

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
| `listen` | `127.0.0.1:7333` | HTTP listen address (loopback only; non-loopback is rejected) |
| `control_socket` | `/run/dockroll/control.sock` | Unix socket for local CLI and SSH relay sessions; set `off` to disable |
| `db_path` | `/var/lib/dockroll/dockroll.db` | SQLite file; its directory also stores `compose/` and `slots/` |
| `docker_host` | `unix:///var/run/docker.sock` | `DOCKER_HOST` env var works too |
| `port_pool` | `30000-50000` | Host port pool (host-port scheme); a random free port is picked per deploy |
| `nginx.mode` | `auto` | `auto` detect; or force `host` / `docker` / `managed` |
| `nginx.image` | `nginx:stable-alpine` | Image for `mode: managed`; apply changes by editing this and restarting dockroll |
| `nginx.sites_dir` | `/var/lib/dockroll/sites` | Host directory of site releases (`<site>/releases/<id>/` + `current` symlink); mounted at `/etc/nginx/dockroll/sites` in managed mode |
| `nginx.secrets_dir` | `/var/lib/dockroll/secrets` | Host directory for secrets written via the API (0600); mounted read-only at `/etc/nginx/dockroll/secrets` in managed mode |
| `nginx.bootstrap_dir` | `/var/lib/dockroll/nginx/bootstrap` | Host directory holding the managed container's stable `00-dockroll.conf` (mounted at `/etc/nginx/conf.d`) |
| `nginx.http_port` / `https_port` | `80` / `443` | Published ports of the managed nginx container |
| `nginx.container` | empty | nginx container name when several exist |
| `nginx.network` | empty | Network name when the nginx container has several |
| `nginx.upstream_dir` | `/etc/nginx/upstreams` | Upstream conf dir, must be included by nginx |
| `defaults.health_path` | `/healthz` | Health check path |
| `defaults.container_port` | `0` | Fallback target port when compose does not resolve one |
| `defaults.canary_seconds` | `120` | Canary window (0 skips the weighted phase, cuts over immediately) |
| `defaults.weight_new` / `weight_old` | `9` / `1` | Weights during the window |
| `defaults.stop_timeout` | `15` | Graceful stop timeout used for `compose down` |
| `defaults.health_timeout` | `60` | Health check timeout for new containers |
| `defaults.max_fails` / `fail_timeout` / `keepalive` | `2` / `10` / `16` | Parameters written into the upstream |
| `services.<name>` | | Per-service overrides over `x-dockroll`: `container_port`, `health_path`, `canary_seconds`, `weight_new`, `weight_old`, `stop_timeout` |

Service names match `^[a-z0-9][a-z0-9_-]{0,31}$`. Daemon flags (`serve`): `--config`, `--listen`, `--db`, `--docker-host`.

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

Builds are static pure-Go (`CGO_ENABLED=0`) and stripped (`-ldflags "-s -w"`).

## Limitations

- Daemon runs on Linux (systemd recommended for boot start); the CLI ships linux/darwin binaries
- One dockroll per nginx instance; nginx must be able to reach one of the two address schemes above
- Needs root (or access to `docker.sock` and nginx commands) and the `docker compose` plugin
- Single instance (SQLite single writer); no multi-node support

## A note

Built by making wishes to DeepSeek, one requirement at a time — with plenty of “no, not like that” and a few arguments about nginx along the way.

Made with ❤️ and DeepSeek from Hangzhou, China 🇨🇳.

## License

Released under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) — see [LICENSE](LICENSE) for the full text, including the excluded-party terms.
