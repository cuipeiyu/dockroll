# AGENTS.md

Guide for coding agents and contributors working on dockroll. Keep changes small, follow the existing boundaries, and do not turn this into a general orchestrator or platform.

## What dockroll is

A single-host, zero-downtime deployer for Docker services described by a standard `docker-compose` file, sitting behind nginx:

- pulls the image, renders a per-slot compose file, brings it up, health-checks it
- routes traffic with nginx upstream weights (canary window, auto rollback on failure)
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
| `internal/nginx` | Detect host/container/managed nginx, derive the address scheme, resolve the nginx container dynamically on every validate/reload (exec `nginx -s reload`), marker-based upstream editing, `WithLock` global transaction lock, managed container bootstrap (`managed.go`) |
| `internal/compose` | Parse/validate the compose file, select primary service, infer target port, render the per-slot compose |
| `internal/deployer` | Deploy lifecycle, canary/rollback, teardown, reconcile, draining/active job tracking, per-deployment logs (`joblog.go`) |
| `internal/server` | HTTP API (`/internal/deploy`, `/internal/jobs/{id}`, `/internal/services`, `/internal/active`, `/healthz`) |
| `internal/agent` | Stateless relay (`relay` mode) and control-socket listener helper |
| `internal/sites` | Versioned site config releases (conf/ + static/, tar stream, `nginx -t`/reload/check/rollback, `current` symlink) and 0600 secrets |
| `internal/cli` | `dockroll deploy|services|status|job|logs|nginx|upgrade|serve|agent|version|help`; talks to the daemon over the control socket, loopback TCP (`--url`), or SSH (`--host`) |
| `internal/upgrader` | Release asset download (both binaries) + `SHA256SUMS` verification + atomic binary replacement + restart marker helpers |
| `install.sh` | POSIX sh installer/upgrader (English only); re-running upgrades in place |
| `.github/workflows/release.yml` | Pushing a `v*` tag runs tests, cross-compiles both binaries for 4 targets, publishes a GitHub Release + `SHA256SUMS` |

## Invariants (do not break)

1. **Upstream file ownership.** Each service owns `<upstream_dir>/<service>.conf`. Only the `server` lines between `# dockroll:begin servers <upstream>` and `# dockroll:end servers <upstream>` belong to dockroll; everything else (upstream header, `keepalive`, user `server` lines, other blocks) must be preserved byte for byte. Files without markers are refused and left untouched. Writes are atomic (`tmp` + `rename`) and require a successful `nginx -t` before reload; on reload failure restore the previous file. Old whole-file format (`# managed by dockroll, do not edit`) is migrated once.
2. **Slot directory layout.** Each slot is rendered to `<data_dir>/slots/<name>-<slot>/docker-compose.yml` with a top-level `name:` matching its project (`dockroll_<name>_singleton` for singleton, `dockroll_<name>_<slot>` for bluegreen) so `cd` + `docker compose ps|logs|down` works. The same directory holds `deploy.log` (steps/timing/decisions) and `dockroll.log` (full operations). Both logs start with a header block: dockroll version, job, service, requested/effective image, image ID/digest, target port/health path/canary/weights/workdir, slot/host port/project/dir. Retiring a slot removes only `docker-compose.yml` and keeps logs.
3. **Compose rules.** One file; every service must use `image:` (reject `build:`), reject `network_mode`; only the primary service may declare `ports`; `${VAR}` in ports is rejected. Primary is inferred when single, otherwise requires `x-dockroll.service`. Target port comes from `x-dockroll.port` or the unique container port. Render step: override primary image, move its original host bindings to `expose`, publish only `127.0.0.1:<slot>:<target>`, strip `container_name`, inject `dockroll.*` labels, attach the nginx network when needed.
4. **Ports.** Host-port scheme picks a free port from `port_pool` (default `"30000-50000"`) starting at a random offset, skipping reserved, Docker-bound and DB-recorded ports and requiring a successful `net.Listen` probe. Container-network scheme uses the container IP and publishes no host port. Singleton reuses the recorded singleton-slot host port on in-place replacement and allocates a fresh port only on first deploy or when switching from a bluegreen slot.
5. **Singleton strategy (default).** `x-dockroll.strategy` defaults to `singleton`: fixed slot `singleton`, project `dockroll_<name>_singleton`, same compose render rules as bluegreen, no second instance/canary. In-place `compose up -d --remove-orphans`, wait healthy, rewrite the upstream to one unweighted server, update the service record, prune the old image. On failure restore the previous rendered compose (or recreate the previous image), refresh the upstream to the returned container endpoint and restore the service record; a documented short gap is acceptable.
6. **Blue-green opt-in + canary.** `x-dockroll.strategy: bluegreen` is the only zero-downtime strategy: dual slots, new slot healthy first, then during `canary_seconds` (default 120) new:old weights are `weight_new:weight_old` (9:1). Health/container failures roll back (tear down new slot, restore old upstream). `SetServiceCurrent` happens only at cutover. Keep-alive/WebSocket connections are not migrated by nginx reload; document graceful close expectations instead of pretending they are drained.
7. **Upgrade / restart marker.** `dockroll upgrade` replaces both binaries (`dockroll` and `dockroll-agent`) atomically and never stores the previous binary. When deployments are active it writes an empty `<binary>.prev` marker (the path is a marker, not a backup): the daemon rejects new deployments with HTTP 503 (`ErrDraining`), waits for active jobs to finish, exits, systemd restarts the new binary, and startup deletes the marker (`RemoveStalePrev`). When idle it asks on `/dev/tty` before `systemctl restart dockroll`.
8. **API/CLI contract.** `/internal/services` includes full effective `ServiceView` fields (including `strategy`) plus `slot` and `slot_dir`. Errors are JSON `{"error": "..."}`. Status codes: `202` accepted deploy, `409` same-service deploy busy, `503` draining, `400` validation. The TCP API has no authentication and must bind loopback only (`ValidateServer` rejects non-loopback); remote access goes through the control socket (0660 `root:dockroll`) via the SSH relay (`--host`). The CLI uses the control socket by default on the host, `--host user@host` for remote/CI/ops, or loopback TCP derived from `listen` when the socket is absent or `--url` is given; flags may appear before or after positional arguments.
9. **Site releases & secrets.** Releases live under `<nginx.sites_dir>/<site>/releases/<id>/` with a `current` symlink; only `conf/` and `static/` regular files are accepted from the tar stream. Activation runs under the nginx lock: symlink -> Validate -> Reload only when conf changed -> checks -> commit; failures restore the previous symlink. 3 newest releases kept. Secrets go to `<nginx.secrets_dir>` 0600, never logged, never in SQLite, and are not rolled back.
10. **Managed nginx.** `nginx.mode: managed` creates the stable bootstrap include and a compose project `dockroll-nginx` (network `dockroll`, ports 80/443, bind-mounted upstreams/sites/secrets/bootstrap) before detection; the manager then drives it in docker mode.
11. **install.sh** is POSIX `sh`, English-only (no i18n helpers or locale detection), and must stay pipeable (`curl ... | sudo sh`). Fresh install does not start or enable the service; re-running upgrades while preserving the previous running/enabled state; creates `~root/dockroll -> /var/lib/dockroll/slots` (skips if path exists); checks/installs the docker compose plugin (prompts, `--force` skips confirmations).

## Development

Go 1.26 (`go.mod`). Dependencies are intentionally minimal: `gopkg.in/yaml.v3` and `modernc.org/sqlite`. Do not add frameworks (e.g. viper) for small needs.

```sh
gofmt -l .                                   # must be empty
go vet ./...
go test ./internal/cli ./internal/deployer ./internal/compose ./internal/config \
       ./internal/docker ./internal/nginx ./internal/store ./internal/upgrader \
       ./internal/sites ./internal/server ./internal/agent
make build                                   # host platform -> dist/dockroll
make release VERSION=v0.1.3                  # linux/darwin x amd64/arm64 + SHA256SUMS (dist/ is ignored)
dash -n install.sh && sh -n install.sh
```

- Add focused unit tests for changed packages; use `httptest`/temp dirs instead of live Docker or systemd.
- Unit tests cover config/compose/nginx/deployer helpers/CLI/upgrader, not a real Linux + Docker + nginx end-to-end run. Do not claim end-to-end verification you have not performed; say what was only unit-tested.
- `dist/` is gitignored; release binaries are produced by the tag workflow or `make release`.
- Version is injected via `-ldflags "-X main.version=<tag>"`.

## Conventions

- Keep user-facing docs English-first: `README.md` primary, `README_zh.md` in sync structurally. Code, comments, logs and errors in English.
- Comments explain what/why only: no internal task IDs, no references to other projects or borrowed implementations.
- Prefer standard library; keep new config keys optional with safe defaults. Do not silently guess ambiguous nginx/compose inputs — fail with a clear message naming the key to set.
- Never commit secrets (SSH keys, TLS material, credentials).
- Do not create git tags or pushes unless explicitly asked.
