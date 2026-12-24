#!/bin/sh
# dockroll one-line installer.
#
#   curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
#
# POSIX sh only: this script is meant to be piped into `sh`, so no bashisms
# and no reliance on $0 being a path.
set -eu

REPO="cuipeiyu/dockroll"
RELEASES_BASE="https://github.com/${REPO}/releases"
RAW_URL="https://raw.githubusercontent.com/${REPO}/main/install.sh"

VERSION="${DOCKROLL_VERSION:-latest}"
LOCAL_BIN=""
UNINSTALL=0
FORCE=0

# Upgrade bookkeeping: remember the pre-upgrade state so it can be restored.
IS_UPGRADE=0
WAS_ENABLED=""
WAS_ACTIVE=""
STOPPED_FOR_UPGRADE=0

CONFIG_DIR="/etc/dockroll"
CONFIG_FILE="${CONFIG_DIR}/config.yaml"
DATA_DIR="/var/lib/dockroll"
NGINX_UPSTREAM_DIR="/etc/nginx/upstreams"
NGINX_INCLUDE_FILE="/etc/nginx/conf.d/dockroll-upstreams.conf"
BIN_PATH="/usr/local/bin/dockroll"
UNIT_PATH="/etc/systemd/system/dockroll.service"

# Convenience shortcut in root's home: ~root/dockroll -> $DATA_DIR/slots
SLOT_SHORTCUT_TARGET="${DATA_DIR}/slots"
root_home="$(getent passwd 0 2>/dev/null | cut -d: -f6 || true)"
if [ -z "$root_home" ]; then
	root_home="${HOME:-/root}"
fi
SLOT_SHORTCUT="${root_home}/dockroll"

cleanup() {
	if [ "$STOPPED_FOR_UPGRADE" -eq 1 ]; then
		STOPPED_FOR_UPGRADE=0
		systemctl start dockroll >/dev/null 2>&1 ||
			printf '%s\n' "Note: failed to restart dockroll; check: journalctl -u dockroll" >&2
	fi
	if [ -n "${TMP:-}" ] && [ -d "$TMP" ]; then
		rm -rf "$TMP"
	fi
}

usage() {
	cat <<'EOF'
dockroll one-line installer

Usage:
  curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
  curl -fsSL .../install.sh | sudo sh -s -- [options]

Options:
  --version <tag>   Install a specific version (defaults to latest; usually unnecessary)
  --local <path>    Use a local binary instead of downloading (for debugging)
  --uninstall       Uninstall (keeps /etc/dockroll and /var/lib/dockroll)
  --force           Skip interactive confirmations (stopping a service for upgrade; installing docker compose)
  -h, --help        Show this help

Environment:
  DOCKROLL_VERSION  Same as --version
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
	--version)
		[ $# -ge 2 ] || { printf '%s\n' "--version requires an argument" >&2; exit 1; }
		VERSION="$2"
		shift 2
		;;
	--local)
		[ $# -ge 2 ] || { printf '%s\n' "--local requires an argument" >&2; exit 1; }
		LOCAL_BIN="$2"
		shift 2
		;;
	--uninstall)
		UNINSTALL=1
		shift
		;;
	--force)
		FORCE=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		printf '%s\n' "Unknown option: $1" >&2
		usage >&2
		exit 1
		;;
	esac
done

# Root is required: the script writes /usr/local/bin, /etc and the systemd unit,
# and reloads nginx. When run as a local file it re-executes itself via sudo;
# when piped, stdin is the script itself so auto-elevation is impossible and we
# can only tell the user to pipe into `sudo sh`.
if [ "$(id -u)" -ne 0 ]; then
	if [ -f "$0" ] && command -v sudo >/dev/null 2>&1; then
		exec sudo sh "$0" "$@"
	fi
	printf '%s\n' "This script needs root (writes $BIN_PATH, $CONFIG_DIR, systemd unit; reloads nginx)." >&2
	printf '%s\n' "Run it through sudo, e.g.:" >&2
	printf '  curl -fsSL %s | sudo sh\n' "$RAW_URL" >&2
	printf '%s\n' "or download it first and run with sudo:" >&2
	printf '  curl -fsSL %s -o install.sh && sudo sh install.sh\n' "$RAW_URL" >&2
	exit 1
fi

if [ "$UNINSTALL" -eq 1 ]; then
	if command -v systemctl >/dev/null 2>&1; then
		systemctl disable --now dockroll 2>/dev/null || true
		rm -f "$UNIT_PATH"
		systemctl daemon-reload 2>/dev/null || true
	fi
	# Remove the shortcut only when it is our own symlink.
	if [ -L "$SLOT_SHORTCUT" ] && [ "$(readlink "$SLOT_SHORTCUT" 2>/dev/null || true)" = "$SLOT_SHORTCUT_TARGET" ]; then
		rm -f "$SLOT_SHORTCUT"
	fi
	rm -f "$BIN_PATH" "$NGINX_INCLUDE_FILE"
	printf '%s\n' "dockroll uninstalled (kept $CONFIG_DIR and $DATA_DIR)"
	exit 0
fi

# --- detect platform ---------------------------------------------------------
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
linux | darwin) ;;
*)
	printf '%s\n' "Unsupported OS: $OS" >&2
	exit 1
	;;
esac
case "$(uname -m)" in
x86_64 | amd64) ARCH="amd64" ;;
arm64 | aarch64) ARCH="arm64" ;;
*)
	printf '%s\n' "Unsupported architecture: $(uname -m)" >&2
	exit 1
	;;
esac
ASSET="dockroll-${OS}-${ARCH}"

fetch() { # fetch <url> <dest>
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 3 --connect-timeout 15 "$1" -o "$2"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -T 30 -t 3 -O "$2" "$1"
	else
		printf '%s\n' "curl or wget is required" >&2
		exit 1
	fi
}

# Every deployment goes through docker compose, so make sure the plugin exists.
ensure_compose() {
	if ! command -v docker >/dev/null 2>&1; then
		printf '%s\n' "docker CLI not found. Install Docker Engine (with the compose plugin) first, then re-run." >&2
		exit 1
	fi
	if docker compose version >/dev/null 2>&1; then
		return 0
	fi

	printf '%s\n' "dockroll deployments require the docker compose plugin, which was not found."
	confirmed=0
	if [ "$FORCE" -eq 1 ]; then
		confirmed=1
	elif [ -r /dev/tty ]; then
		printf 'Install the docker compose plugin now? [y/N] ' >&2
		IFS= read -r ans < /dev/tty || ans=""
		case "$ans" in
		y | Y | yes | YES) confirmed=1 ;;
		esac
	else
		printf '%s\n' "No terminal to confirm. Re-run with --force, or install the plugin manually." >&2
		exit 1
	fi
	if [ "$confirmed" -ne 1 ]; then
		printf '%s\n' "docker compose is required; installation aborted." >&2
		exit 1
	fi
	if [ "$OS" != "linux" ]; then
		printf '%s\n' "Automatic compose installation is only supported on Linux; install it with Docker Desktop or manually." >&2
		exit 1
	fi

	case "$(uname -m)" in
	x86_64 | amd64) compose_arch=x86_64 ;;
	aarch64 | arm64) compose_arch=aarch64 ;;
	*)
		printf '%s\n' "Unsupported architecture for docker compose: $(uname -m)" >&2
		exit 1
		;;
	esac
	url="https://github.com/docker/compose/releases/latest/download/docker-compose-linux-${compose_arch}"
	printf '%s\n' "Installing docker compose plugin: $url"
	plugin_dir="/usr/local/lib/docker/cli-plugins"
	mkdir -p "$plugin_dir"
	fetch "$url" "$TMP/docker-compose"
	install -m 0755 "$TMP/docker-compose" "$plugin_dir/docker-compose"
	if ! docker compose version >/dev/null 2>&1; then
		printf '%s\n' "Failed to install the docker compose plugin. Install it manually, e.g. apt-get install docker-compose-plugin" >&2
		exit 1
	fi
	printf '%s\n' "docker compose plugin installed."
}

# Local binary sources: --local first, then dist/ next to the script (only when
# the script runs as a file, not piped).
SRC=""
if [ -n "$LOCAL_BIN" ]; then
	[ -f "$LOCAL_BIN" ] || { printf '%s\n' "Local binary not found: $LOCAL_BIN" >&2; exit 1; }
	SRC="$LOCAL_BIN"
else
	case "$0" in
	*/*)
		SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
		if [ -f "$SCRIPT_DIR/dist/$ASSET" ]; then
			SRC="$SCRIPT_DIR/dist/$ASSET"
		fi
		;;
	esac
fi

TMP="$(mktemp -d)"
trap 'cleanup' 0
trap 'exit 130' INT TERM

ensure_compose

if [ -n "$SRC" ]; then
	printf '%s\n' "Using local binary: $SRC"
	install -m 0755 "$SRC" "$TMP/dockroll"
else
	if [ "$VERSION" = "latest" ]; then
		BASE="${RELEASES_BASE}/latest/download"
	else
		BASE="${RELEASES_BASE}/download/${VERSION}"
	fi
	printf '%s\n' "Downloading ${BASE}/${ASSET}"
	fetch "$BASE/$ASSET" "$TMP/dockroll"
	chmod 0755 "$TMP/dockroll"

	# Verify SHA256 (skipped with a note when the release has no SHA256SUMS).
	if fetch "$BASE/SHA256SUMS" "$TMP/SHA256SUMS" 2>/dev/null; then
		want="$(awk -v a="$ASSET" '$2==a {print $1}' "$TMP/SHA256SUMS" | head -n 1)"
		if [ -n "$want" ]; then
			got=""
			if command -v sha256sum >/dev/null 2>&1; then
				got="$(sha256sum "$TMP/dockroll" | awk '{print $1}')"
			elif command -v shasum >/dev/null 2>&1; then
				got="$(shasum -a 256 "$TMP/dockroll" | awk '{print $1}')"
			elif command -v openssl >/dev/null 2>&1; then
				got="$(openssl dgst -sha256 "$TMP/dockroll" | awk '{print $NF}')"
			fi
			if [ -n "$got" ] && [ "$got" != "$want" ]; then
				printf '%s\n' "SHA256 mismatch: expected $want, got $got" >&2
				exit 1
			fi
			[ -n "$got" ] && printf '%s\n' "SHA256 verified"
		fi
	else
		printf '%s\n' "Note: could not fetch SHA256SUMS, skipping checksum verification" >&2
	fi
fi

# --- upgrade: remember state, confirm stopping a running service ---------------
if [ "$OS" = "linux" ] && command -v systemctl >/dev/null 2>&1 && [ -f "$UNIT_PATH" ]; then
	IS_UPGRADE=1
	WAS_ENABLED="$(systemctl is-enabled dockroll 2>/dev/null || true)"
	WAS_ACTIVE="$(systemctl is-active dockroll 2>/dev/null || true)"

	if [ "$WAS_ACTIVE" = "active" ]; then
		confirmed=0
		if [ "$FORCE" -eq 1 ]; then
			confirmed=1
		elif [ -r /dev/tty ]; then
			printf '%s\n' "dockroll is currently running. Upgrading needs to stop it; its previous state will be restored afterwards."
			printf 'Stop the service and continue the upgrade? [y/N] ' >&2
			IFS= read -r ans < /dev/tty || ans=""
			case "$ans" in
			y | Y | yes | YES) confirmed=1 ;;
			esac
		else
			printf '%s\n' "dockroll is running, but there is no terminal to confirm stopping it." >&2
			printf '%s\n' "Re-run with --force, or stop the service first:" >&2
			printf '  systemctl stop dockroll\n' >&2
			printf '  curl -fsSL %s | sudo sh -s -- --force\n' "$RAW_URL" >&2
			exit 1
		fi
		if [ "$confirmed" -ne 1 ]; then
			printf '%s\n' "Upgrade cancelled; nothing was changed."
			exit 0
		fi
		printf '%s\n' "Stopping dockroll for the upgrade..."
		if ! systemctl stop dockroll; then
			printf '%s\n' "Failed to stop dockroll; aborted before changing anything." >&2
			exit 1
		fi
		STOPPED_FOR_UPGRADE=1
	fi
fi

# --- install binary, config template, data dir --------------------------------
mkdir -p "$(dirname "$BIN_PATH")"
install -m 0755 "$TMP/dockroll" "$BIN_PATH"
mkdir -p "$CONFIG_DIR" "$DATA_DIR" "$SLOT_SHORTCUT_TARGET"

# Shortcut to the slot directories; leave anything already at that path alone.
if [ -e "$SLOT_SHORTCUT" ] || [ -L "$SLOT_SHORTCUT" ]; then
	:
elif ln -s "$SLOT_SHORTCUT_TARGET" "$SLOT_SHORTCUT" 2>/dev/null; then
	printf '%s\n' "Slot shortcut created: $SLOT_SHORTCUT -> $SLOT_SHORTCUT_TARGET"
fi

if [ ! -f "$CONFIG_FILE" ]; then
	cat >"$CONFIG_FILE" <<'YAML'
# dockroll config. Every key is optional; the values below are the defaults.
# listen: 127.0.0.1:9000
# control_url: http://127.0.0.1:9000   # CLI endpoint; remote needs auth_token + https
# allow_insecure: false               # permit plain http to a non-loopback control_url
# db_path: /var/lib/dockroll/dockroll.db
# auth_token: ""            # required for remote listen/control_url; empty is loopback-only
# docker_host: unix:///var/run/docker.sock
# port_pool: "30000-50000"  # host-port scheme; random free port picked per deploy
# nginx:
#   mode: auto              # auto | host | docker
#   # container: nginx
#   # network: mynet
#   upstream_dir: /etc/nginx/upstreams
# defaults:
#   health_path: /healthz
#   canary_seconds: 120
#   weight_new: 9
#   weight_old: 1
#   stop_timeout: 15
#   health_timeout: 60
#   max_fails: 2
#   fail_timeout: 10
#   keepalive: 16
YAML
	printf '%s\n' "Config template written: $CONFIG_FILE"
fi

if [ "$OS" != "linux" ] || ! command -v systemctl >/dev/null 2>&1; then
	printf '%s\n' "Installed $BIN_PATH (no systemd here, no service created)"
	echo
	printf '%s\n' "Next step: run it manually"
	printf '  %s --config %s\n' "$BIN_PATH" "$CONFIG_FILE"
	exit 0
fi

# --- nginx include (best effort, falls back to notes) -------------------------
init_nginx() {
	[ -d /etc/nginx ] || return 0
	mkdir -p "$NGINX_UPSTREAM_DIR"
	if ! command -v nginx >/dev/null 2>&1; then
		printf '%s\n' "Note: no host nginx found (if nginx runs in a container, add 'include $NGINX_UPSTREAM_DIR/*.conf' manually)"
		return 0
	fi
	if [ ! -d /etc/nginx/conf.d ]; then
		printf '%s\n' "Note: add 'include $NGINX_UPSTREAM_DIR/*.conf;' to nginx http {} manually"
		return 0
	fi

	created=0
	if [ ! -f "$NGINX_INCLUDE_FILE" ]; then
		cat >"$NGINX_INCLUDE_FILE" <<EOF
# managed by dockroll installer
include ${NGINX_UPSTREAM_DIR}/*.conf;
EOF
		created=1
	fi

	# Keep the file only if conf.d is really included by the main config (in the
	# http{} context) and nginx -t still passes.
	if nginx -T 2>/dev/null | grep -q "dockroll-upstreams.conf" && nginx -t >/dev/null 2>&1; then
		if systemctl reload nginx >/dev/null 2>&1 || nginx -s reload >/dev/null 2>&1; then
			printf '%s\n' "Configured nginx include ($NGINX_INCLUDE_FILE) and reloaded nginx"
		else
			printf '%s\n' "Configured nginx include ($NGINX_INCLUDE_FILE), but reloading nginx failed; please check nginx"
		fi
	else
		[ "$created" -eq 1 ] && rm -f "$NGINX_INCLUDE_FILE"
		printf '%s\n' "Note: could not confirm nginx includes conf.d; add 'include $NGINX_UPSTREAM_DIR/*.conf;' to http {} manually" >&2
	fi
}
init_nginx

# --- systemd unit (written only; the service is not enabled or started) -------
cat >"$UNIT_PATH" <<'UNIT'
[Unit]
Description=dockroll - zero-downtime docker deployer for nginx
After=network-online.target docker.service
Wants=network-online.target docker.service

[Service]
Type=simple
ExecStart=/usr/local/bin/dockroll --config /etc/dockroll/config.yaml
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
UNIT

systemctl daemon-reload

# --- restore state after an upgrade -------------------------------------------
if [ "$IS_UPGRADE" -eq 1 ]; then
	# Enabled state is never changed during upgrade: enabled stays enabled,
	# disabled stays disabled. Re-assert enable in case the unit was missing.
	if [ "$WAS_ENABLED" = "enabled" ]; then
		systemctl enable dockroll >/dev/null 2>&1 || true
	fi
	if [ "$STOPPED_FOR_UPGRADE" -eq 1 ]; then
		printf '%s\n' "Restoring service state (start)..."
		if systemctl start dockroll; then
			STOPPED_FOR_UPGRADE=0
			printf '%s\n' "dockroll is running again."
		else
			STOPPED_FOR_UPGRADE=0
			printf '%s\n' "Failed to start dockroll after upgrade; check: journalctl -u dockroll" >&2
			exit 1
		fi
	fi
fi

echo
"$BIN_PATH" --version
if [ "$IS_UPGRADE" -eq 1 ]; then
	if [ "$WAS_ACTIVE" = "active" ]; then
		printf '%s\n' "Upgraded. The service was running before; it was stopped and restored to running."
	else
		printf '%s\n' "Upgraded. The service was not running before; it was left stopped (enabled state unchanged)."
	fi
else
	printf '%s\n' "Installed. Files and the systemd unit are in place; the service was NOT started and NOT enabled at boot."
fi

cat <<EOF

===== Next steps =====
1) Start the service and enable it on boot:
   systemctl enable --now dockroll   # start now + enable at boot
   systemctl status dockroll         # check status
   journalctl -u dockroll -f         # follow logs
   systemctl restart dockroll        # apply config changes
   systemctl disable --now dockroll  # disable at boot and stop
2) Config file: ${CONFIG_FILE} (run systemctl restart dockroll after editing)
3) Point your nginx site at the generated upstream:
   proxy_pass http://dockroll_<service>;   # '-' in service names becomes '_', e.g. api-gateway → dockroll_api_gateway
4) Deploy and manage:
   dockroll deploy api --image nginx:alpine --compose ./docker-compose.yml --workdir /srv/api --wait
   dockroll services
   dockroll status api
   dockroll logs api                 # current slot's deploy.log; --full for the full operation log
   dockroll help                     # all subcommands
EOF
