# GitHub Actions: nginx config push

This example pushes a complete nginx config tree from a GitHub Actions
workflow to a remote dockroll daemon over SSH.

## Layout

```
nginx/
  conf.d/web.conf        # example site config (proxies to http://dockroll_web)
  upstreams/web.conf     # OPTIONAL upstream seed (see below)
.github/workflows/nginx-push.yml
```

`nginx add` stages directories by basename, so the bundle arrives on the
daemon as `conf.d/...` and `upstreams/...`.

### The upstream seed is optional

If the bundle has no `upstreams/<service>.conf`, dockroll creates a standard
file automatically for every referenced/deployed service. Provide a seed only
when you want to add your own settings (e.g. `keepalive`, extra server lines).

A seed must satisfy these rules:

- path `upstreams/<service>.conf`, `<service>` matching
  `^[a-z0-9][a-z0-9_-]{0,31}$`;
- one `upstream dockroll_<service> { ... }` block (a `-` in `<service>` maps to
  `_`, so `web-gateway` becomes `dockroll_web_gateway`); the block name must
  match the service — the file is looked up per service, a second block for
  the same name is rejected;
- one `# dockroll:begin servers dockroll_<service>` before one
  `# dockroll:end servers dockroll_<service>`. Missing block or markers are
  inserted automatically (block appended at the bottom, markers at the top of
  the block); duplicate or malformed markers fail the push.

### Ownership: only the marker region is managed

dockroll owns **only** the lines between the two markers. That region is wiped
and re-rendered from the live deployment state on every push and every deploy,
so do not put your own directives there. Everything outside the markers —
`keepalive`, extra server entries, comments — is kept verbatim.

What the marker region looks like (examples, not literal config):

```
# singleton deploy (one server, no weights)
    server 127.0.0.1:30001 max_fails=2 fail_timeout=10s;
# bluegreen canary window (new:old = 9:1, weight_new/weight_old)
    server 10.0.0.12:8080 weight=9 max_fails=2 fail_timeout=10s;
    server 10.0.0.11:8080 weight=1 max_fails=2 fail_timeout=10s;
# after cutover, or bluegreen with canary_seconds: 0
    server 10.0.0.12:8080 max_fails=2 fail_timeout=10s;
# referenced in nginx config but not deployed yet
    server 127.0.0.1:1 down;
```

## Prerequisites

- dockroll installed and running on the target host.
- The optional wait step uses the `jq` preinstalled on GitHub-hosted `ubuntu-latest` runners.
- A deploy key with a forced command in `~dockroll/.ssh/authorized_keys`:

  ```
  command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@dockroll
  ```

- Repository secrets (Settings → Secrets and variables → Actions):

  | Secret | Content |
  |---|---|
  | `DOCKROLL_SSH_HOST` | `dockroll@your-host` (also accepted by the CLI as `--host`) |
  | `DOCKROLL_SSH_KEY` | private key file contents (no passphrase) |
  | `DOCKROLL_SSH_KNOWN_HOSTS` | optional `ssh-keyscan` output; when empty the CLI records the host key on first connect (`StrictHostKeyChecking=accept-new`) |

## Workflow flow

1. Downloads the `dockroll` release asset matching the runner's OS/arch.
2. Materializes the deploy key at `~/.ssh/id_ed25519` (the CLI invokes plain
   `ssh`, so the key must be the default identity or loaded in `ssh-agent`).
3. `dockroll nginx add ./nginx/conf.d ./nginx/upstreams` stages the bundle.
4. `dockroll nginx push` uploads and verifies it; the command returns once the
   upload is verified.
5. The apply runs asynchronously on the daemon. The workflow polls
   `dockroll nginx status --json` until the newest `nginx-apply` task reaches
   `succeeded` or `failed`.

`nginx.mode: managed` recreates the container on switch (short gap); `host`
mode syncs `/etc/nginx` and reloads. Service deploys do not recreate anything:
they only rewrite `upstreams/<service>.conf` and reload.
