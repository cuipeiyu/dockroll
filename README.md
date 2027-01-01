# dockroll

English | [简体中文](README_zh.md)

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
[![Release](https://img.shields.io/github/v/release/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/cuipeiyu/dockroll)](https://github.com/cuipeiyu/dockroll/blob/main/go.mod)
[![Platform](https://img.shields.io/badge/platform-linux%20%7C%20darwin-lightgrey)](https://github.com/cuipeiyu/dockroll/blob/main/.github/workflows/release.yml)

A deployment daemon for single-host Docker: takes a standard docker-compose file plus an image tag, rolls it out and retires the old release. Runs on the host, drives Docker and docker compose directly, and manages nginx upstreams. Default strategy is `singleton` (in-place, short gap); `bluegreen` adds a weighted canary window with zero downtime.

- Two static binaries, no CGO: `dockroll` (CLI) and `dockroll-agent` (daemon)
- Standard docker-compose defines the service; dockroll only rewrites image, published port and labels per slot
- Detects a host nginx or runs its own managed nginx container, and derives the upstream address scheme
- Two strategies: singleton (default, in-place) and bluegreen (weighted canary window, automatic rollback on failure)
- State and deployment history in SQLite

## Quick start

```bash
# 1. install on the target host (does not start the service)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
sudo systemctl enable --now dockroll

# 2. write /etc/dockroll/config.yaml if needed (defaults are fine for a host nginx)

# 3. push the nginx config tree (site config + optional upstream seed)
dockroll nginx add ./nginx/conf.d ./nginx/upstreams
dockroll nginx push                       # prints sha1:<40 hex>; apply is async
dockroll nginx status                     # active config id + recent tasks (RESULT column is the job id)

# 4. deploy a service (the image comes from the compose primary service)
dockroll deploy add ./docker-compose.yml ./.env
dockroll deploy push                      # prints service + stable release id; deploy is async
dockroll nginx status                     # task list (RESULT column is the job id)
dockroll job <job_id>                     # deployment progress (job id from the RESULT column)

# 5. inspect / troubleshoot
dockroll services
dockroll status api
dockroll logs api                         # last 50 lines of deploy.log
dockroll logs api --full -n 200           # full operation log (dockroll.log)
```

With `nginx.mode: managed`, the first `nginx push` is what creates the site on
80/443; before that the managed container only serves its default config.
To go back to an earlier version, edit the compose image back to the previous
tag and run `deploy add` + `deploy push` again.

## Architecture

![dockroll architecture](docs/architecture.svg)

CI and ops machines only talk to the CLI over SSH relay; the on-host CLI uses the control socket. `dockroll-agent` is the only component that drives Docker and nginx and records state in SQLite. Clients reach the app through nginx, and images move through a registry (never through the CLI).

## How a deployment works

Deploys use the same upload bundle as nginx configs: `dockroll deploy add <files>` stages the compose file plus any extra files it references (`.env`, bind-mount sources), and `dockroll deploy push` uploads and verifies it, records a service release and returns (the service name and image come from the compose file: single service, or `x-dockroll.service` when several). The release record and internal queue entry are committed atomically. Repeating a push from the same staged bundle uses its persisted submission ID and returns the same release rather than scheduling a duplicate; running `deploy add` again creates a new intentional release, even when its content is unchanged. Active release inputs are protected from pruning, and the latest failed release input is retained until a later successful release. The uploaded directory becomes the service's project directory on the daemon (`/var/lib/dockroll/uploads/<id>`), so relative paths in the compose resolve there; older unreferenced bundles are pruned after success.

A deployment task runs the strategy selected by `x-dockroll.strategy` (default `singleton`):

- **All strategies**: validate the compose file (stored per service), pull the primary image, skip if image ID and compose hash already match the running container, then render the compose.
- **`singleton` (default)**: one fixed slot/project (`dockroll_<name>_singleton`); `docker compose up -d --remove-orphans` replaces the container in place; poll the new primary container's health endpoint until 2xx; write a single-server nginx upstream, update the service record and prune the old image. The old container stops before the new one starts, so expect a short gap until healthy; on failure the previous rendered compose is restored and the upstream refreshed to match.
- **`bluegreen`** (`x-dockroll.strategy: bluegreen`): allocate a new slot (a free port from `port_pool` or a short slot id), bring it up, wait healthy, add it to the upstream (`weight_new` vs `weight_old`), re-check during the `canary_seconds` window (tear the new slot down and restore the old upstream if unhealthy), cut over to the new slot only, `down` the old slot and prune its image. With `canary_seconds: 0` the weighted phase is skipped entirely: the upstream goes straight from old-only to new-only. Once the weighted upstream is in place, the canary observation runs in the background and releases the serial task queue, so it does not block other services' deploys or nginx config pushes.

> Long-lived connections (WebSocket, SSE): a reload keeps established connections and weights only affect new ones. Close them in your app on stop (e.g. a WebSocket close frame) so clients reconnect to the new slot; `stop_timeout` is the hard limit.

## One-line install

```bash
# Install / upgrade
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
```

- Prepares the Docker prerequisite first: asks before installing Docker Engine from `https://get.docker.com` when missing (`--force` skips the prompt), makes sure the engine is running, installs the `docker compose` plugin when absent, creates the `dockroll` network and pulls `nginx:stable-alpine` (without a terminal it refuses instead of installing silently)
- Detects OS/arch, downloads both release assets and verifies `SHA256SUMS`
- Installs `/usr/local/bin/dockroll`, `/usr/local/bin/dockroll-agent`, the config template (if absent), `/var/lib/dockroll`, the `dockroll.service` unit, and the `dockroll` system user; the service is **not started or enabled**
- Links `~/dockroll` (root) to `/var/lib/dockroll/slots`; configures the nginx upstream include when a host nginx with `conf.d` exists
- Re-running upgrades: an active service is stopped after terminal confirmation and restored afterwards; enabled state is unchanged
- macOS: can host the daemon (needs Docker Desktop / docker CLI + compose plugin) or be used as a CLI-only machine; the daemon is normally run under systemd on Linux but `dockroll-agent serve` also runs on macOS

Needs root (`| sudo sh`).

Extra options (via `sh -s --`):

```bash
# Uninstall (keeps config and data)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --uninstall
# Pin a release (or DOCKROLL_VERSION=<tag>)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --version v1.2.3
# Skip interactive confirmations (upgrade stop, docker compose install)
curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh -s -- --force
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
   # map $http_upgrade $connection_upgrade { default upgrade; '' close; }
   location / {
       proxy_pass http://dockroll_api;
       proxy_http_version 1.1;
       proxy_set_header Host $host;
       proxy_set_header Upgrade $http_upgrade;
       proxy_set_header Connection $connection_upgrade;
   }
   ```


### Nginx config bundles (`add` / `push`)

`dockroll nginx add <file-or-dir>...` stages files locally (by basename; dirs keep their tree) and `dockroll nginx push` uploads a gzip tar archive verified per file (path, size, sha256) against the meta. The daemon extracts it into `/var/lib/dockroll/uploads/<id>/`, injects a default `nginx.conf`/`mime.types` when absent (standard `conf.d/*.conf` + `/etc/nginx/upstreams/*.conf` layout; your own `nginx.conf` takes full control), generates `upstreams/<service>.conf` from the live state, validates with `docker run ... nginx -t`, then switches (managed: recreate the container with `/var/lib/dockroll/nginx/<id>:/etc/nginx:ro`; host: sync over `/etc/nginx` after a snapshot, then reload). Failure switches back to the previous config and deletes the candidate; success deletes the old directory. The bundle id is the sha1 digest of the archive (`sha1:<40 hex>`); a re-push of the same bundle skips the upload and re-runs the apply. All top-level directories (including `secrets/`) are copied as-is; `upstreams/` is the seed directory.

### Managed nginx

`nginx.mode: managed` makes dockroll run the entry nginx itself as its own compose project (`dockroll-nginx`, network `dockroll`, ports 80/443):

- the active working directory `<nginx.root_dir>/<id>` is mounted at `/etc/nginx:ro`; docker resolves bind mounts at container creation, so switching config (and `nginx reload`) recreates the container (short gap while 80/443 cannot be shared);
- service deploys only rewrite `<active_dir>/upstreams/<service>.conf` and reload via `docker exec nginx -s reload` — no container restart, zero downtime;
- app slots join the `dockroll` network and are addressed by container IP, no host port pool needed.

### Host nginx

`nginx.mode: host` drives a bare-metal nginx: a push overwrites `/etc/nginx` with the new tree (the previous config is snapshotted into `nginx.root_dir` first and restored if validation, reload or startup fails), then reloads through `reload_command` / `systemctl reload nginx` / `nginx -s reload`. Deploys write `upstreams/<service>.conf` under `/etc/nginx/upstreams` and reload; no container is created. The installer adds an `include /etc/nginx/upstreams/*.conf;` drop-in when a host nginx with `conf.d` exists.

### Upstream file ownership

At every config push, `upstreams/<service>.conf` inside the new working directory is generated from the live deployment state. When the bundle contains a seed `upstreams/<service>.conf`, the seed owns everything outside the markers and the marker body is filled with live servers; services without a seed get a standard file. During a deploy, dockroll only replaces the `server` lines between the markers, preserving everything else byte for byte. Missing upstream blocks or markers are inserted automatically (malformed markers are rejected).

## CLI

`dockroll` is the CLI; `dockroll-agent` is the daemon (`serve`, plus `relay` for SSH forced-command sessions). It serves the same HTTP API on `127.0.0.1:7333` (loopback only, no intrinsic auth) and on the control socket `/run/dockroll/control.sock` (0660 `root:dockroll`). The on-host CLI uses the socket; remote CI, external management CLIs and ops machines use `--host user@host` (or `DOCKROLL_SSH_HOST=user@host`), which runs `ssh -T user@host dockroll-agent relay` and pipes the API into the same socket (no shell; SSH is the authentication). Subcommand flags may appear before or after positional arguments.

```bash
# on the target: add to ~dockroll/.ssh/authorized_keys
# command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@host

dockroll deploy add ./docker-compose.yml
dockroll deploy push --host dockroll@prod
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
2. Store the private key and the target in CI secrets, e.g. `DOCKROLL_SSH_KEY` (file contents) and `DOCKROLL_SSH_HOST=dockroll@prod`.
3. In the pipeline, materialize the key and call the CLI:
   ```bash
   install -d -m 700 ~/.ssh
   printf '%s\n' "$DOCKROLL_SSH_KEY" > ~/.ssh/id_ed25519
   chmod 600 ~/.ssh/id_ed25519
   ./dockroll deploy add ./docker-compose.yml
   ./dockroll deploy push        # DOCKROLL_SSH_HOST selects the remote daemon
   ```

`known_hosts` needs no seeding (`StrictHostKeyChecking=accept-new` records the host key on first connect). The key must have no passphrase (the CLI runs `ssh` with `BatchMode=yes`), or be loaded into `ssh-agent` first. A target accepts any number of keys (one line each): CI and ops machines can share one key or use separate ones.

```bash
# Stage the compose file (plus any extra files it references, e.g. .env) and deploy:
# the image comes from the primary service's image: in the compose file
dockroll deploy add ./docker-compose.yml ./.env
dockroll deploy push

dockroll services                 # table of services
dockroll status api               # all effective fields for one service
dockroll job <job_id>             # progress of a deployment
dockroll logs api                 # last 50 lines of the current slot's deploy.log
dockroll logs api --full -n 200   # full operation log (dockroll.log)
dockroll logs api -f              # follow
dockroll nginx add ./nginx/conf.d ./nginx/upstreams  # stage the config bundle locally (add ./nginx/static if you serve static files)
dockroll nginx push                                              # upload and verify integrity (apply runs asynchronously)
dockroll nginx status             # active config id and recent tasks
dockroll nginx reload             # validate (nginx -t) and reload nginx under the global lock
dockroll upgrade                  # replace both binaries with the latest release
dockroll version
```

- `deploy push` prints the service and stable release id; `nginx push` prints the bundle id (`sha1:<40 hex>`, the archive digest). Both commands return before background work finishes. Release details are available from `GET /internal/releases/<release_id>`; legacy task/job inspection remains available through `dockroll nginx status --json` and `dockroll job <job_id>`
- `--json` (`deploy push` / `nginx push` / `services` / `status` / `job` / `nginx status`) prints the raw API response
- `logs` reads the slot directory on the daemon host's local disk; run it on the daemon host (`--host` is rejected)
- `upgrade` (needs root) verifies `SHA256SUMS` and atomically swaps both binaries (no previous copy kept). With work in progress it writes an empty `dockroll.prev` marker: the daemon rejects new deployments/uploads (`503`), lets queued tasks and active deployments (including canary windows) finish, then exits; systemd restarts it on the new binary, which deletes the marker. Idle: asks on the terminal before `systemctl restart dockroll`; a leftover marker is removed on every start
- `dockroll serve [flags]` / `dockroll agent ...` dispatch to `dockroll-agent` (`DOCKROLL_AGENT` overrides the path); bare `dockroll --config ...` still starts the agent

## Compose rules

- One file, every service uses `image:` (`build:` is rejected), no `network_mode`, and only the primary service may declare `ports`
- `container_name` is removed; the primary service's host port bindings are moved to `expose` and replaced by `127.0.0.1:<slot>:<target>`
- Primary selection: a single service is inferred; with several, set `x-dockroll.service`. Target port: `x-dockroll.port`, else the unique container port in `ports`/`expose`. Port entries with `${VAR}` are rejected
- `x-dockroll.strategy` picks the deployment strategy: `singleton` (default) or `bluegreen`:
  - `singleton`: one fixed slot/project (`dockroll_<name>_singleton`), `compose up` replaces the container in place, a single-server upstream is updated after the health check; no canary/weights. Short gap while the container is swapped; on failure the previous rendered compose is restored and the upstream/service record are restored.
  - `bluegreen`: two slots plus weighted canary (`canary_seconds`, `weight_new`, `weight_old` apply only here); failures during the window roll back automatically; zero downtime.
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

The config file is optional (`/etc/dockroll/config.yaml`); full commented example: [config.example.yaml](config.example.yaml). Key points: `listen` (default `127.0.0.1:7333`, loopback only), `control_socket` (`/run/dockroll/control.sock`), `db_path` (`/var/lib/dockroll/dockroll.db`), `port_pool` (`30000-50000`), `nginx.mode` (`auto` | `host` | `managed`), `nginx.root_dir`, `nginx.image`, `nginx.http_port`/`https_port`, `defaults.*` (health path, canary window, weights, timeouts, upstream parameters), `services.<name>` overrides over `x-dockroll`.

Service names match `^[a-z0-9][a-z0-9_-]{0,31}$`. Daemon flags (`serve`): `--config`, `--listen`, `--db`, `--docker-host`.

## Auto-detection

With `nginx.mode: auto`, dockroll uses a live host nginx process / systemd unit when present; otherwise it refuses to start and points at `nginx.mode: managed`. External nginx containers are not adopted. Host mode addresses upstreams on `127.0.0.1:<port from port_pool>`; managed mode joins slots to the `dockroll` network and addresses them by container IP (no host port). Host-mode reload tries `systemctl reload nginx`, falls back to `nginx -s reload`; override with `nginx.reload_command` / `nginx.validate_command`.

## Glossary

| Term | Meaning |
|---|---|
| bundle | The uploaded file set. Its id is the archive digest (`sha1:<40 hex>`). |
| seed | An optional `upstreams/<service>.conf` you ship to customise the upstream; dockroll only manages the lines between the `dockroll:begin/end servers` markers. |
| slot | One deployment instance of a service (`singleton`, or a short slot id for bluegreen); also the `127.0.0.1:<slot>` host port in host-port mode. |
| task | A queued unit of work (`deploy` or `nginx-apply`) handled by the serial worker. |
| job | One deployment execution, identified by job id; progress via `dockroll job <job_id>`. |

## Limitations

- Daemon runs on Linux (systemd recommended for boot start) or macOS (Docker Desktop / docker CLI); the CLI ships linux/darwin binaries
- One dockroll per nginx instance; nginx must be able to reach one of the two address schemes above
- Needs root (or access to `docker.sock` and nginx commands) and the `docker compose` plugin
- Single instance (SQLite single writer); no multi-node support

## License

Released under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) — see [LICENSE](LICENSE) for the full text, including the excluded-party terms.
