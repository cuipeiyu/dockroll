# GitHub Actions: deploy push (a real, visitable service)

This example deploys a tiny HTTP service (`app/web.py`, stdlib only) from a
GitHub Actions workflow. Each push builds the image, stamps a version and
build time, and deploys it with dockroll. Visiting `/` returns the version and
build time, so a redeploy is visible immediately:

```json
{"version": "3f2a9c1", "build_time": "2026-12-30T10:15:00Z", "env": {"APP_GREETING": "hello from .env"}}
```

`env` lists the variables loaded from `.env` through `env_file`; change a
value there and the next deploy shows it on the wire.

## Layout

```
app/web.py                # tiny HTTP service: / (version + build time + env), /healthz
Dockerfile                # python:3.12-alpine + web.py
docker-compose.yml        # image + environment placeholders + env_file: .env
.env                      # variables injected into the container by `env_file`
.github/workflows/deploy-push.yml
```

`env_file: .env` is how a compose file pulls extra variables in without
hard-coding them: the file must travel in the same deploy bundle
(`dockroll deploy add ./docker-compose.yml ./.env`), exactly like any other
file the compose references (`./data`, `./config`, …).

## Prerequisites

- dockroll installed and running on the target host, plus an nginx config that
  proxies to the service upstream (use the `github-action-nginx-push` example:
  its `nginx/conf.d/web.conf` forwards `web.example.com` to `dockroll_web`).
- The optional wait step uses the `jq` preinstalled on GitHub-hosted `ubuntu-latest` runners.
- Registry access: the workflow pushes to `ghcr.io/<owner>/dockroll-deploy-push`
  using the built-in `GITHUB_TOKEN` (first push creates the package as private,
  so make it public or add a `docker login` secret for the daemon host).
- A deploy key with a forced command in `~dockroll/.ssh/authorized_keys`:

  ```
  command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@dockroll
  ```

- Repository secrets (Settings → Secrets and variables → Actions):

  | Secret | Content |
  |---|---|
  | `DOCKROLL_SSH_HOST` | `dockroll@your-host` |
  | `DOCKROLL_SSH_KEY` | private key file contents (no passphrase) |
  | `DOCKROLL_SSH_KNOWN_HOSTS` | optional `ssh-keyscan` output |

## How the version is visible

1. `Set build metadata` derives `version` from the commit SHA (`${GITHUB_SHA::7}`)
   and `build_time` from `date -u`.
2. `Build and push image` builds and pushes `ghcr.io/<owner>/dockroll-deploy-push:<sha>`.
3. `Render compose` rewrites three lines in `docker-compose.yml` as literals:
   the `image:` tag, `APP_VERSION`, and `BUILD_TIME`. dockroll's parser only
   accepts literal ports and a literal primary `image:`; environment values can
   stay literal too, so nothing depends on shell interpolation on the daemon.
4. `dockroll deploy add ./docker-compose.yml ./.env` → `dockroll deploy push`.
   The `.env` is staged with the compose so `env_file` resolves on the daemon.
   `push` has no `--image` flag (the image comes from the compose file) and no
   `--wait` flag (it ends once the upload is verified and the deploy task is
   queued).
5. `Wait for deployment task` polls `dockroll nginx status --json` until the
   newest `deploy` task finishes, then prints `dockroll job <job_id>`.

## Visit it

Once the workflow succeeds, the service is reachable through the nginx config
you pushed for this service:

```bash
curl https://web.example.com/          # {"version":"3f2a9c1","build_time":"...","env":{"APP_GREETING":"hello from .env"}}
curl https://web.example.com/healthz   # {"status":"ok","version":"3f2a9c1"}
```

Change a line in `app/web.py` (or just rerun the workflow) and the version
changes on the next request — no rebuild of the nginx config needed.

## Compose rules reminder

- `image:` is required on the primary service (`build:` is rejected).
- Only the primary service may declare `ports`; `network_mode` is rejected.
- `x-dockroll.port` and `x-dockroll.health_path` drive the health check;
  `x-dockroll.strategy: singleton` is the default (use `bluegreen` for
  zero-downtime).
