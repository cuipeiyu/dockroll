# AGENTS.md

Guide for coding agents and contributors working on dockroll. Keep changes small, follow the existing boundaries, and do not turn this into a general orchestrator or platform.

## What dockroll is

A single-host, zero-downtime deployer for Docker services described by a standard `docker-compose` file, sitting behind nginx:

- pulls the image, renders a per-slot compose file, brings it up, health-checks it
- routes traffic with nginx upstream weights (canary window, auto rollback on failure for bluegreen)
- cuts over, tears down the old slot and prunes old images
- persists state in SQLite and logs every deployment in the slot directory

Not in scope: Kubernetes/Swarm, multi-node, image builds (`build:` is rejected), UI dashboards, arbitrary `docker run` options.

## Layout

| Path | Responsibility |
|---|---|
| `cmd/dockroll` | CLI entry: subcommand dispatch, `--host` SSH transport, `serve`/`agent` plugin dispatch to `dockroll-agent` |
| `cmd/dockroll-agent` | Daemon entry: `serve` (startup checks, reconcile, HTTP server on loopback + control socket, restart-marker watcher) and `relay` (SSH stdio to control socket) |
| `internal/config` | Optional YAML config, defaults, flags > env > file > defaults precedence, `port_pool` parsing |
| `internal/store` | SQLite (modernc.org/sqlite), schema and additive column migrations (`ensureColumn`), deployments/services persistence |
| `internal/docker` | Minimal Docker Engine HTTP client over the Unix socket (no moby SDK); inspect/list/exec/logs/pull/remove |
| `internal/nginx` | Detect host vs managed nginx (external nginx containers are not supported), derive the address scheme, resolve the managed container dynamically on every validate/reload (exec `nginx -s reload`), marker-based upstream editing, `WithLock` global transaction lock, managed container bootstrap (`managed.go`) |
| `internal/compose` | Parse/validate the compose file, select primary service, infer target port, render the per-slot compose |
| `internal/deployer` | Deploy lifecycle, canary/rollback, teardown, reconcile, draining/active job tracking, per-deployment logs (`joblog.go`) |
| `internal/server` | HTTP API (`/internal/deploy`, `/internal/jobs/{id}`, `/internal/services`, `/internal/active`, `/healthz`) |
| `internal/agent` | Stateless relay (`relay` mode) and control-socket listener helper |
| `internal/bundle` | Local upload bundle (per-UID `<tmpdir>/dockroll-bundle-<uid>` 0700 + `bundle-meta-<uid>` 0600), `add` basename staging, streaming archive build and server-side per-file verification |
| `internal/nginxconf` | Pushed nginx config working directories (`nginx/<id>`), default `nginx.conf`/`mime.types` injection, live upstream generation, `docker run ... nginx -t` pre-check, managed container switch / host `/etc/nginx` sync + reload |
| `internal/worker` | Single serial FIFO task queue shared by deploy and nginx-apply jobs |
| `internal/cli` | `dockroll deploy|services|status|job|logs|nginx|upgrade|serve|agent|version|help`; talks to the daemon over the control socket or SSH (`--host`, default `DOCKROLL_SSH_HOST`) |
| `internal/upgrader` | Release asset download (both binaries) + `SHA256SUMS` verification + atomic binary replacement + restart marker helpers |
| `install.sh` | POSIX sh installer/upgrader (English only); re-running upgrades in place |
| `.github/workflows/release.yml` | Pushing a `v*` tag runs tests, cross-compiles both binaries for 4 targets, publishes a GitHub Release + `SHA256SUMS` |

## Invariants (do not break)

1. **Upstream file ownership.** Each service owns `<active_nginx_dir>/upstreams/<service>.conf`. Only the `server` lines between `# dockroll:begin servers <upstream>` and `# dockroll:end servers <upstream>` belong to dockroll; everything else (upstream header, `keepalive`, user `server` lines, other blocks) must be preserved byte for byte. Files missing the upstream block or markers get them inserted layer by layer (block appended at bottom, markers at the top of the block); malformed/duplicate markers are rejected. Writes are atomic (`tmp` + `rename`) and require a successful `nginx -t` before reload; on reload failure restore the previous file. Upstream files are generated fresh from the live deployment state at every nginx config push; bundle `upstreams/<service>.conf` seeds own the content outside the markers.
2. **Slot directory layout.** Each slot is rendered to `<data_dir>/slots/<name>-<slot>/docker-compose.yml` with a top-level `name:` matching its project (`dockroll_<name>_singleton` for singleton, `dockroll_<name>_<slot>` for bluegreen) so `cd` + `docker compose ps|logs|down` works. The same directory holds `deploy.log` (steps/timing/decisions) and `dockroll.log` (full operations). Both logs start with a header block: dockroll version, job, service, requested/effective image, image ID/digest, target port/health path/canary/weights/workdir, slot/host port/project/dir. Retiring a slot removes only `docker-compose.yml` and keeps logs.
3. **Compose rules.** One file; every service must use `image:` (reject `build:`), reject `network_mode`; only the primary service may declare `ports`; `${VAR}` in ports is rejected. Primary is inferred when single, otherwise requires `x-dockroll.service`. Target port comes from `x-dockroll.port` or the unique container port. Render step: override primary image, move its original host bindings to `expose`, publish only `127.0.0.1:<slot>:<target>`, strip `container_name`, inject `dockroll.*` labels, attach the nginx network when needed.
4. **Ports.** Host-port scheme picks a free port from `port_pool` (default `"30000-50000"`) starting at a random offset, skipping reserved, Docker-bound and DB-recorded ports and requiring a successful `net.Listen` probe. Container-network scheme uses the container IP and publishes no host port. Singleton reuses the recorded singleton-slot host port on in-place replacement and allocates a fresh port only on first deploy or when switching from a bluegreen slot.
5. **Singleton strategy (default).** `x-dockroll.strategy` defaults to `singleton`: fixed slot `singleton`, project `dockroll_<name>_singleton`, same compose render rules as bluegreen, no second instance/canary. In-place `compose up -d --remove-orphans`, wait healthy, rewrite the upstream to one unweighted server, update the service record, prune the old image. On failure restore the previous rendered compose (or recreate the previous image), refresh the upstream to the returned container endpoint and restore the service record; a documented short gap is acceptable.
6. **Blue-green opt-in + canary.** `x-dockroll.strategy: bluegreen` is the only zero-downtime strategy: dual slots, new slot healthy first, then during `canary_seconds` (default 120) new:old weights are `weight_new:weight_old` (9:1). Health/container failures roll back (tear down new slot, restore old upstream). `SetServiceCurrent` happens only at cutover. Once canary routing is written the deploy task releases the serial task queue and the observation continues in the background (`WaitDeploymentDetached`); the deployment row stays `running` until cutover/rollback and the deployer active counter still covers it. Keep-alive/WebSocket connections are not migrated by nginx reload; document graceful close expectations instead of pretending they are drained.
7. **Upgrade / restart marker.** `dockroll upgrade` replaces both binaries (`dockroll` and `dockroll-agent`) atomically and never stores the previous binary. When deployments or tasks are active it writes an empty `<binary>.prev` marker (the path is a marker, not a backup): the daemon rejects new API uploads/deploys with HTTP 503 (`ErrDraining`), lets queued/running tasks and active deployments (including canary observation) finish, exits, systemd restarts the new binary, and startup deletes the marker (`RemoveStalePrev`). When idle it asks on `/dev/tty` before `systemctl restart dockroll`.
8. **API/CLI contract.** `/internal/services` includes full effective `ServiceView` fields (including `strategy`) plus `slot` and `slot_dir`. Errors are JSON `{"error": "..."}`. There is no one-shot deploy endpoint: bundles are uploaded via `POST /internal/uploads` (meta) + `PUT /internal/uploads/{id}` (archive), verified, then queued as a task (`deploy` or `nginx-apply`). Status codes: `202` task queued, `503` draining for upgrade, `400` validation; deploy task results record the deployment job id (`dockroll job <id>`). The TCP API has no authentication and must bind loopback only (`ValidateServer` rejects non-loopback); remote access goes through the control socket (0660 `root:dockroll`) via the SSH relay (`--host`). The CLI uses the control socket on the host and `--host user@host` (default `DOCKROLL_SSH_HOST`) for remote/CI/ops; there is no `--url` TCP mode and no fallback to `listen` when the socket is missing. Flags may appear before or after positional arguments. The deploy image always comes from the compose primary service's `image:`; deploy push has no `--image`/`--wait` flags and takes no service-name argument (the service name and image come from the compose file); it ends once the upload is verified and the task is queued.
9. **Nginx config bundles & secrets.** Every push is a complete `/etc/nginx` tree staged in a per-UID local bundle (`<tmpdir>/dockroll-bundle-<uid>` 0700 + `bundle-meta-<uid>` 0600), sent as bundle-meta pre-request plus a gzip tar archive, and verified per-file (path, size, sha256) into `/var/lib/dockroll/uploads/<id>/` (raw content only, never modified by the daemon). The bundle id is the sha1 digest of the deterministic archive, written `sha1:<40 hex>` (legacy random ids remain accepted); the receiver picks the digest algorithm from the prefix and verifies the archive. If the daemon already holds a bundle with that id, the upload is skipped and the bundle state is reset so nginx re-applies / the deploy task is queued again. The upload request returns as soon as verification succeeds; a background scan claims verified nginx uploads and queues the async apply task on the single serial FIFO task queue shared with deploys (push itself never creates or waits for a task). The worker builds `/var/lib/dockroll/nginx/<id>/` (verbatim tree + injected default nginx.conf/mime.types + live-generated upstreams), validates with a one-off `docker run ... nginx -t`, then switches (managed: recreate the container with the new mount; host: sync over `/etc/nginx` + reload), and deletes the old directory and upload. There is no release history; failures restore the previous config, and when that restore also fails the candidate directory is kept so a live mount is never deleted. Successful deploy tasks drop their bundle meta and prune upload directories not referenced as a service workdir. All top-level directories (including `secrets/`) are allowed in a bundle; there is no secret store API or CLI (`nginx.secrets_dir` in an old config is ignored).
10. **Nginx modes (`host` / `managed` only).** `nginx.mode: managed` creates a compose project `dockroll-nginx` (network `dockroll`, ports 80/443) mounting the active working directory `<nginx.root_dir>/<id>` at `/etc/nginx:ro`. Docker resolves bind mounts at container creation, so switching config recreates the container; service deploys only rewrite the active upstream file and reload inside the container. `nginx.mode: host` drives a bare-metal nginx: a push snapshots `/etc/nginx` into `nginx.root_dir/initial` when no previous push exists, syncs the candidate tree over `/etc/nginx` and reloads; failures sync the previous tree back. Host-mode deploys write `/etc/nginx/upstreams/<service>.conf` and reload. `auto` only accepts a host nginx; external nginx containers are rejected with a hint to use `managed`.
11. **install.sh** is POSIX `sh`, English-only (no i18n helpers or locale detection), and must stay pipeable (`curl ... | sudo sh`). Fresh install does not start or enable the service; re-running upgrades while preserving the previous running/enabled state; creates `~root/dockroll -> /var/lib/dockroll/slots` (skips if path exists); checks/installs the docker compose plugin (prompts, `--force` skips confirmations).

## Development

Go 1.26 (`go.mod`). Dependencies are intentionally minimal: `gopkg.in/yaml.v3` and `modernc.org/sqlite`. Do not add frameworks (e.g. viper) for small needs.

```sh
gofmt -l .                                   # must be empty
go vet ./...
go test ./internal/cli ./internal/deployer ./internal/compose ./internal/config \
       ./internal/docker ./internal/nginx ./internal/store ./internal/upgrader \
       ./internal/nginxconf ./internal/bundle ./internal/worker ./internal/server ./internal/agent
make build                                   # host platform -> dist/dockroll
make release VERSION=v0.1.3                  # linux/darwin x amd64/arm64 + SHA256SUMS (dist/ is ignored)
dash -n install.sh && sh -n install.sh
```

- Add focused unit tests for changed packages; use `httptest`/temp dirs instead of live Docker or systemd.
- Unit tests cover config/compose/nginx/deployer helpers/CLI/upgrader, not a real Linux + Docker + nginx end-to-end run. Do not claim end-to-end verification you have not performed; say what was only unit-tested.
- `dist/` is gitignored; release binaries are produced by the tag workflow or `make release`.
- Version is injected via `-ldflags "-X main.version=<tag>"`.

## End-to-end verification

Unit tests do not prove the daemon works against a real Docker + nginx host. Run this flow on a throwaway Linux host before claiming a full-flow change works.

Setup (throwaway host; no credentials or host-specific paths belong in this file):

1. Install a Docker engine with the compose plugin and an nginx (for `host` mode).
2. Cross-compile `dockroll` and `dockroll-agent` for the host, install them to `/usr/local/bin`, write the minimal config (`nginx.mode` matching the nginx under test), create the `dockroll` system user, add the `include /etc/nginx/upstreams/*.conf;` line to the host nginx, and start the daemon under a systemd unit (`dockroll-agent serve --config ...`).
3. Serve test images from a local Docker registry on the host so the deployer's image pull path is exercised with a real registry, not a locally-tagged image. Build a tiny app image that answers `/healthz` and returns a version string; tag two versions; also build images that are permanently unhealthy and one that starts healthy then flips unhealthy (for the canary-failure path).
4. Use `dockroll deploy add` + `push` for bundles; clear the local staging state (`/tmp/dockroll-bundle-*`, `/tmp/bundle-meta-*`) between scenarios so `ContentID` does not hit the already-present shortcut unintentionally.

Scenarios (each must be observed, not assumed):

| Area | Scenario | What to check |
|---|---|---|
| nginx push | push a config tree, then apply | `nginx status` shows active dir and a succeeded `nginx-apply`; `/etc/nginx` synced; a request to the site returns the upstream placeholder 502 |
| deploy singleton | first deploy, then a second version | container up on a pool port, service RUNNING=yes, port reused on the in-place replace, HTTP 200 through nginx |
| deploy failure | image pull error; health timeout | task fails at the right step, previous version still serves, upstream/service record restored |
| deploy bluegreen | first bg deploy, canary window, cutover | dual slots during canary with configured weights; after the window the old slot is torn down and the service points at the new slot |
| bluegreen edge | `canary_seconds: 0`; unhealthy new slot during canary; a second deploy while the canary window is open | direct cutover; automatic rollback to the old slot; the queue stays usable while the canary job runs in the background |
| compose validation | `build:`, `network_mode`, `${VAR}` port | rejected with a clear error before any container starts |
| upload edge | same bundle pushed twice; deploy bundle without compose; bad upstream seed name | already-present requeues; clear validation error; 400 on the bad seed |
| state/API | `services`/`status`/`job`/`logs`/`services --json`, unknown ids | full fields present, errors are JSON `{"error": ...}` |
| reconcile | restart the daemon with running services; remove a service container and restart | state matches reality; a service whose container is gone ends up with no dead server in its upstream, and `nginx -t` passes |
| drain | open a canary job, write the restart marker, try a new upload | 503 while active; daemon exits after the job finishes; new process starts and removes the marker |
| SSH relay | run the CLI from another host with `--host` | works over SSH; the key must be loadable by the CLI's ssh call |

Run the scenario list against both `nginx.mode: host` and `nginx.mode: managed`; managed adds the container-recreate path and a different upstream address scheme.

## Conventions

- **README is user-facing only.** No contributor/development notes there. Development constraints live in code (package doc comments) and in this file; put a new invariant next to the code it protects.
- Keep user-facing docs English-first: `README.md` primary, `README_zh.md` in sync structurally. Code, comments, logs and errors in English.
- Comments explain what/why only: no internal task IDs, no references to other projects or borrowed implementations.
- Prefer standard library; keep new config keys optional with safe defaults. Do not silently guess ambiguous nginx/compose inputs — fail with a clear message naming the key to set.
- Never commit secrets (SSH keys, TLS material, credentials).
- Do not create git tags or pushes unless explicitly asked.
