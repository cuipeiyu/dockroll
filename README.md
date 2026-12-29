# dockroll

English | [简体中文](README_zh.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockroll/blob/main/.github/workflows/release.yml)

A zero-downtime deployment daemon for single-host Docker: takes a standard docker-compose file plus an image tag, rolls it out with a weighted canary window, then retires the old release. Runs under systemd on the host, drives Docker and docker compose directly, and manages nginx upstreams.

- Two static binaries, no CGO: `dockroll` (CLI) and `dockroll-agent` (daemon)
- Standard docker-compose defines the service; dockroll only rewrites image, published port and labels per slot
- Detects a host nginx or runs its own managed nginx container, and derives the upstream address scheme
- Weighted canary window (default 120s, new:old = 9:1) with automatic rollback
- State and deployment history in SQLite

## Architecture

![dockroll architecture](docs/architecture.svg)

CI and ops machines only talk to the CLI over SSH relay; the on-host CLI uses the control socket. `dockroll-agent` is the only component that drives Docker and nginx and records state in SQLite. Clients reach the app through nginx, and images move through a registry (never through the CLI).

## How a deployment works

Deploys use the same upload bundle as nginx configs: `dockroll deploy add <files>` stages the compose file plus any extra files it references (`.env`, bind-mount sources), and `dockroll deploy push <service> --image <ref>` uploads and verifies it, queues a task and starts the deployment. The uploaded directory becomes the service's project directory on the daemon (`/var/lib/dockroll/uploads/<id>`), so relative paths in the compose resolve there; earlier bundles are pruned after a successful deploy.

A deployment task runs the strategy selected by `x-dockroll.strategy` (default `singleton`):

- **All strategies**: validate the compose file (stored per service), pull the primary image, skip if image ID and compose hash already match the running container, then render the compose.
- **`singleton` (default)**: one fixed slot/project (`dockroll_<name>_singleton`); `docker compose up -d --remove-orphans` replaces the container in place; poll the new primary container's health endpoint until 2xx; write a single-server nginx upstream, update the service record and prune the old image. The old container stops before the new one starts, so expect a short gap until healthy; on failure the previous rendered compose is restored and the upstream refreshed to match.
- **`bluegreen`** (`x-dockroll.strategy: bluegreen`): allocate a new slot (a free port from `port_pool` or a short slot id), bring it up, wait healthy, add it to the upstream (`weight_new` vs `weight_old`), re-check during the `canary_seconds` window (tear the new slot down and restore the old upstream if unhealthy), cut over to the new slot only, `down` the old slot and prune its image. With `canary_seconds: 0` the weighted phase is skipped entirely: the upstream goes straight from old-only to new-only. Once the weighted upstream is in place, the canary observation runs in the background and releases the serial task queue, so it does not block other services' deploys or nginx config pushes; `--wait` still follows the deployment to its final outcome.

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


### Nginx config bundles (`add` / `push`)

nginx config is pushed as a complete `/etc/nginx` tree assembled from an upload bundle. The bundle is staged locally and never modified by the daemon:

```text
<tmpdir>/dockroll-bundle-<uid>/   # 0700, files 0600: added files (files by basename, dirs keep their tree)
<tmpdir>/bundle-meta-<uid>        # 0600: id, kind, file list, sizes, sha256
```

1. `dockroll nginx add <file-or-dir>...` stages files locally under their basename (directories keep their basename plus internal structure) and updates `bundle-meta-<uid>` in the temp dir.
2. `dockroll nginx push` sends `bundle-meta` as a pre-request; the daemon creates `/var/lib/dockroll/uploads/<id>/` (raw content only), then receives the gzip tar archive and verifies every file's path, size and sha256 against the meta. The upload request returns once verification succeeds: the config is marked pending and an async task is queued (the queue is a single serial FIFO shared with service deploys).
3. The worker prepares `/var/lib/dockroll/nginx/<id>/`: copies the bundle tree verbatim (top-level `upstreams/` seeds are excluded), injects the built-in default `nginx.conf` (include `conf.d/*.conf` + `/etc/nginx/upstreams/*.conf`) and `mime.types` when absent, then generates `upstreams/*.conf` from the live deployment state (seeded services use the seed's outer content with live servers in the marker body; referenced but undeployed `dockroll_*` upstreams get a disabled placeholder (`server 127.0.0.1:1 down;`)).
4. Candidate validation runs `docker run --rm ... nginx -t` against `<id>`; failure deletes the candidate and leaves the active config untouched.
5. Switching: in `managed` mode the container is recreated with `/var/lib/dockroll/nginx/<id>:/etc/nginx:ro`, then waits for it to run; in `host` mode the tree is synced over `/etc/nginx` (the previous `/etc/nginx` is snapshotted first) and host nginx is reloaded. Optional `--check` probes run afterwards; failure switches back to the previous config. Success deletes the old working directory and the upload. There is no release history or rollback.

Without a bundle `nginx.conf` the default follows the standard `conf.d/*.conf` convention (a stray top-level `*.conf` is rejected with a clear error); providing your own `nginx.conf` gives full control over the layout. `secrets/` is reserved and never accepted in a bundle.

### Managed nginx

`nginx.mode: managed` makes dockroll run the entry nginx itself as its own compose project (`dockroll-nginx`, network `dockroll`, ports 80/443):

- the active working directory `<nginx.root_dir>/<id>` is mounted at `/etc/nginx:ro` and `<nginx.secrets_dir>` at `/etc/nginx-secrets:ro`; docker resolves bind mounts at container creation, so switching config recreates the container (short gap while 80/443 cannot be shared);
- service deploys only rewrite `<active_dir>/upstreams/<service>.conf` and reload via `docker exec nginx -s reload` — no container restart, zero downtime;
- app slots join the `dockroll` network and are addressed by container IP, no host port pool needed;
- `dockroll nginx secret put <name>` writes 0600 files under `nginx.secrets_dir`; secrets are never logged, never part of a bundle, and not touched by config switches.

### Host nginx

`nginx.mode: host` drives a bare-metal nginx: a push overwrites `/etc/nginx` with the new tree (the previous config is snapshotted into `nginx.root_dir` first and restored if validation, reload or a `--check` fails), then reloads through `reload_command` / `systemctl reload nginx` / `nginx -s reload`. Deploys write `upstreams/<service>.conf` under `/etc/nginx/upstreams` and reload; no container is created. The installer adds an `include /etc/nginx/upstreams/*.conf;` drop-in when a host nginx with `conf.d` exists. Secrets written by `nginx secret put` land in `nginx.secrets_dir` on the host; reference that path directly in host config (`/etc/nginx-secrets` exists only inside the managed container and the validation container).

### Upstream file ownership

At every config push, `upstreams/<service>.conf` inside the new working directory is generated from the live deployment state. When the bundle contains a seed `upstreams/<service>.conf`, the seed owns everything outside the markers and the marker body is filled with live servers; services without a seed get a standard file. During a deploy, dockroll only replaces the `server` lines between the markers, preserving everything else byte for byte. Missing upstream blocks or markers are inserted automatically (malformed markers are rejected).

## CLI

`dockroll` is the CLI; `dockroll-agent` is the daemon (`serve`, plus `relay` for SSH forced-command sessions). It serves the same HTTP API on `127.0.0.1:7333` (loopback only, no intrinsic auth) and on the control socket `/run/dockroll/control.sock` (0660 `root:dockroll`). The on-host CLI uses the socket by default (`--url` forces loopback TCP for one invocation); remote CI, external management CLIs and ops machines use `--host user@host`, which runs `ssh -T user@host dockroll-agent relay` and pipes the API into the same socket (no shell; SSH is the authentication). Subcommand flags may appear before or after positional arguments.

```bash
# on the target: add to ~dockroll/.ssh/authorized_keys
# command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@host

dockroll deploy add ./docker-compose.yml
dockroll deploy push api --image ghcr.io/me/api:$SHA --host dockroll@prod --wait
dockroll services --host ops@prod   # external management CLI over SSH
```

#### CI setup

Once per target and CI project:

1. Create a dedicated deploy key and add its public half to the target's `~dockroll/.ssh/authorized_keys` with the forced command (the installer creates the `dockroll` user but not its home directory):
   ```bash
   # on the target
   sudo install -d -m 700 -o dockroll -g dockroll /home/dockroll/.ssh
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
   ./dockroll deploy add ./docker-compose.yml
   ./dockroll deploy push api --image ghcr.io/me/api:$SHA --host "$DOCKROLL_HOST" --wait
   ```

`known_hosts` needs no seeding (`StrictHostKeyChecking=accept-new` records the host key on first connect). The key must have no passphrase (the CLI runs `ssh` with `BatchMode=yes`), or be loaded into `ssh-agent` first. A target accepts any number of keys (one line each): CI and ops machines can share one key or use separate ones.

```bash
# Stage the compose file (plus any extra files it references, e.g. .env) and deploy:
dockroll deploy add ./docker-compose.yml ./.env
dockroll deploy push api --image ghcr.io/me/api:1.2.3 --wait

dockroll services                 # table of services
dockroll status api               # all effective fields for one service
dockroll job <job_id>             # progress of a deployment
dockroll logs api                 # last 50 lines of the current slot's deploy.log
dockroll logs api --full -n 200   # full operation log (dockroll.log)
dockroll logs api -f              # follow
dockroll nginx add ./nginx/conf.d ./nginx/static ./nginx/upstreams  # stage the config bundle locally
dockroll nginx push --check https://api.example.com/ --wait        # upload, verify, queue async apply
dockroll nginx status             # active config id and recent tasks
dockroll nginx reload             # validate (nginx -t) and reload nginx under the global lock
dockroll nginx secret put tls/api.key --host ops@prod < api.key   # stdin only, 0600, never logged
dockroll upgrade                  # replace both binaries with the latest release
dockroll version
```

- `--json` (`deploy push` / `nginx push` / `services` / `status` / `job`) prints the raw API response; `--wait` follows the task (and the deployment job, including a background canary window), prints each step, and exits 1 on failure or `--wait-timeout` (default 15m)
- `logs` reads the slot directory on the daemon host's local disk; run it on the daemon host (`--host` is rejected)
- `upgrade` (needs root) verifies `SHA256SUMS` and atomically swaps both binaries (no previous copy kept). With work in progress it writes an empty `dockroll.prev` marker: the daemon rejects new deployments/uploads (`503`), lets queued tasks and active deployments (including canary windows) finish, then exits; systemd restarts it on the new binary, which deletes the marker. Idle: asks on the terminal before `systemctl restart dockroll`; a leftover marker is removed on every start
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

- Runs as its own compose project: `dockroll_<name>_singleton` for singleton, `dockroll_<name>_<slot>` for bluegreen; relative paths resolve against the uploaded deploy bundle directory (`/var/lib/dockroll/uploads/<id>`), which holds the compose file and any extra files added with `deploy add`. Named volumes without an explicit `name:` are stable for singleton (fixed project) but per-slot for bluegreen — use `name:`/external for persistent data, and keep stateful services out of the managed compose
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
| `nginx.mode` | `auto` | `auto` (host nginx if present, otherwise fail with a hint); or force `host` / `managed` |
| `nginx.image` | `nginx:stable-alpine` | Image for `mode: managed`; apply changes by editing this and restarting dockroll |
| `nginx.root_dir` | `/var/lib/dockroll/nginx` | Working directories for pushed nginx config trees (`<root_dir>/<id>`); the active one is mounted at `/etc/nginx` in managed mode |
| `nginx.secrets_dir` | `/var/lib/dockroll/secrets` | Host directory for secrets written via the API (0600); mounted read-only at `/etc/nginx-secrets` in managed mode |
| `nginx.http_port` / `https_port` | `80` / `443` | Published ports of the managed nginx container |
| `nginx.container` / `nginx.network` | empty | Overrides for the managed container name / network |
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

With `nginx.mode: auto`, dockroll uses a live host nginx process / systemd unit when present; if none is found it refuses to start and points at `nginx.mode: managed`. External nginx containers are not adopted. In managed mode the container is resolved again on every validate/reload, so recreating it does not require restarting dockroll.

| nginx deployment | Upstream address | New slot |
|---|---|---|
| Host nginx process (`mode: host`) | `127.0.0.1:<port from port_pool>` | Primary service published on `127.0.0.1:<port>` |
| Managed nginx container (`mode: managed`) | `<containerIP>:<container port>` | Primary service joined to the `dockroll` network, no host port published |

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
