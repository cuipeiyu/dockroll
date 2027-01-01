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
SETUP_SSH_DONE=0
SSH_KEY_PATH="/root/.dockroll/ci_deploy_ed25519"

CONFIG_DIR="/etc/dockroll"
CONFIG_FILE="${CONFIG_DIR}/config.yaml"
DATA_DIR="/var/lib/dockroll"
NGINX_UPSTREAM_DIR="/etc/nginx/upstreams"
NGINX_INCLUDE_FILE="/etc/nginx/conf.d/dockroll-upstreams.conf"
BIN_PATH="/usr/local/bin/dockroll"
AGENT_BIN_PATH="/usr/local/bin/dockroll-agent"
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
  --force           Skip interactive confirmations (installing Docker Engine / compose plugin, stopping a service for upgrade, SSH setup defaults to Yes)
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
	rm -f "$BIN_PATH" "$AGENT_BIN_PATH" "$NGINX_INCLUDE_FILE"
	printf '%s\n' "dockroll uninstalled (kept $CONFIG_DIR and $DATA_DIR)"
	printf '%s\n' "Still on the host on purpose (remove manually if unwanted):"
	if id -u dockroll >/dev/null 2>&1; then
		printf '%s\n' "  - system user 'dockroll' (and its /home/dockroll/.ssh if created)"
	fi
	if [ -d "$NGINX_UPSTREAM_DIR" ]; then
		printf '%s\n' "  - $NGINX_UPSTREAM_DIR (written upstreams); host-mode /etc/nginx is not restored either"
	fi
	printf '%s\n' "  - running slots / the managed nginx container, if any (docker compose projects dockroll_*)"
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
AGENT_ASSET="dockroll-agent-${OS}-${ARCH}"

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

# Ask a yes/no question on the controlling terminal. Returns 0 for yes.
# With --force the answer defaults to yes; when there is no usable terminal
# (a piped `curl | sh` run, CI, setsid) the answer is no, so nothing is
# installed behind the user's back. An empty answer from a real terminal means
# the default (yes), as in "press Enter to accept".
confirm() { # confirm <prompt>
	if [ "$FORCE" -eq 1 ]; then
		printf '%s [Y/n] y (--force)\n' "$1" >&2
		return 0
	fi
	if [ -r /dev/tty ]; then
		printf '%s [Y/n] ' "$1" >&2
		if IFS= read -r ans < /dev/tty; then
			case "$ans" in
			"" | y | Y | yes | YES) return 0 ;;
			*) return 1 ;;
			esac
		fi
	fi
	return 1
}

# Docker is a hard prerequisite: every deployment runs docker compose, and the
# nginx config validation / managed container need the engine and the
# nginx:stable-alpine image. Prepare all of it here, before dockroll itself is
# installed, so a fresh host does not fail later on missing engine, compose
# plugin, image or network.
ensure_docker() {
	# 1) Docker Engine. Missing -> install via the official convenience script
	#    after an explicit confirmation; a piped run without a tty stops here.
	if ! command -v docker >/dev/null 2>&1; then
		printf '%s\n' "Docker Engine is required for dockroll (deployments, nginx validation and the managed nginx container)." >&2
		if [ "$OS" != "linux" ]; then
			printf '%s\n' "Automatic Docker installation is only supported on Linux; install Docker Desktop manually, then re-run." >&2
			exit 1
		fi
		if ! confirm "Install Docker Engine and the compose plugin from https://get.docker.com now?"; then
			printf '%s\n' "Docker is required; re-run with --force or install Docker Engine manually, then re-run." >&2
			exit 1
		fi
		printf '%s\n' "Installing Docker Engine from https://get.docker.com ..."
		fetch "https://get.docker.com" "$TMP/get-docker.sh"
		sh "$TMP/get-docker.sh"
		if ! command -v docker >/dev/null 2>&1; then
			printf '%s\n' "Docker installation did not provide the docker CLI; install Docker Engine manually, then re-run." >&2
			exit 1
		fi
	fi

	# 2) Engine must actually be running for deploy and managed nginx.
	if ! docker info >/dev/null 2>&1; then
		if command -v systemctl >/dev/null 2>&1; then
			printf '%s\n' "Starting the Docker Engine..."
			systemctl enable --now docker >/dev/null 2>&1 ||
				systemctl start docker >/dev/null 2>&1 || true
		fi
		if ! docker info >/dev/null 2>&1; then
			printf '%s\n' "Docker Engine is installed but not reachable. Start it, then re-run:" >&2
			printf '  systemctl enable --now docker\n' >&2
			exit 1
		fi
	fi

	# 3) Compose plugin (the docker install script ships it, but a pre-installed
	#    engine may lack it).
	ensure_compose

	# 4) The dockroll network (managed nginx joins slots to it). Creating it here
	#    keeps a later managed switch from warning about a foreign network.
	if ! docker network inspect dockroll >/dev/null 2>&1; then
		docker network create dockroll >/dev/null 2>&1 ||
			printf '%s\n' "Note: could not create the dockroll network; managed nginx will create it." >&2
	fi

	# 5) nginx:stable-alpine: used by nginx -t pre-checks and the managed nginx
	#    container. Pull it here so the first push/deploy does not stall on a
	#    slow registry pull.
	if ! docker image inspect nginx:stable-alpine >/dev/null 2>&1; then
		printf '%s\n' "Pulling nginx:stable-alpine (needed for nginx config validation and managed nginx)..."
		if ! docker pull nginx:stable-alpine >/dev/null 2>&1; then
			printf '%s\n' "Note: could not pull nginx:stable-alpine now; the first nginx config push will retry." >&2
		fi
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
	if ! confirm "Install the docker compose plugin now?"; then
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
# the script runs as a file, not piped). Both binaries are installed.
CLI_SRC=""
AGENT_SRC=""
if [ -n "$LOCAL_BIN" ]; then
	[ -f "$LOCAL_BIN" ] || { printf '%s\n' "Local binary not found: $LOCAL_BIN" >&2; exit 1; }
	CLI_SRC="$LOCAL_BIN"
	local_dir="$(dirname "$LOCAL_BIN")"
	for cand in "$local_dir/$AGENT_ASSET" "$local_dir/dockroll-agent"; do
		if [ -f "$cand" ]; then
			AGENT_SRC="$cand"
			break
		fi
	done
	if [ -z "$AGENT_SRC" ]; then
		printf '%s\n' "Local dockroll-agent binary not found next to $LOCAL_BIN (expected $local_dir/$AGENT_ASSET or $local_dir/dockroll-agent)" >&2
		exit 1
	fi
else
	case "$0" in
	*/*)
		SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
		if [ -f "$SCRIPT_DIR/dist/$ASSET" ] && [ -f "$SCRIPT_DIR/dist/$AGENT_ASSET" ]; then
			CLI_SRC="$SCRIPT_DIR/dist/$ASSET"
			AGENT_SRC="$SCRIPT_DIR/dist/$AGENT_ASSET"
		fi
		;;
	esac
fi

TMP="$(mktemp -d)"
trap 'cleanup' 0
trap 'exit 130' INT TERM

ensure_docker

sha256_of() { # sha256_of <file>
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$1" | awk '{print $NF}'
	fi
}

if [ -n "$CLI_SRC" ]; then
	printf '%s\n' "Using local binaries: $CLI_SRC, $AGENT_SRC"
	install -m 0755 "$CLI_SRC" "$TMP/dockroll"
	install -m 0755 "$AGENT_SRC" "$TMP/dockroll-agent"
else
	if [ "$VERSION" = "latest" ]; then
		BASE="${RELEASES_BASE}/latest/download"
	else
		BASE="${RELEASES_BASE}/download/${VERSION}"
	fi
	have_sums=0
	if fetch "$BASE/SHA256SUMS" "$TMP/SHA256SUMS" 2>/dev/null; then
		have_sums=1
	else
		printf '%s\n' "Note: could not fetch SHA256SUMS, skipping checksum verification" >&2
	fi
	for pair in "dockroll:$ASSET" "dockroll-agent:$AGENT_ASSET"; do
		local_name="${pair%%:*}"
		asset_name="${pair#*:}"
		printf '%s\n' "Downloading ${BASE}/${asset_name}"
		fetch "$BASE/$asset_name" "$TMP/$local_name"
		chmod 0755 "$TMP/$local_name"
		if [ "$have_sums" -eq 1 ]; then
			want="$(awk -v a="$asset_name" '$2==a {print $1}' "$TMP/SHA256SUMS" | head -n 1)"
			if [ -n "$want" ]; then
				got="$(sha256_of "$TMP/$local_name")"
				if [ -n "$got" ] && [ "$got" != "$want" ]; then
					printf '%s\n' "SHA256 mismatch for $asset_name: expected $want, got $got" >&2
					exit 1
				fi
				[ -n "$got" ] && printf '%s\n' "SHA256 verified: $asset_name"
			fi
		fi
	done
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

# --- install binaries, config template, data dir -------------------------------
mkdir -p "$(dirname "$BIN_PATH")"
install -m 0755 "$TMP/dockroll" "$BIN_PATH"
install -m 0755 "$TMP/dockroll-agent" "$AGENT_BIN_PATH"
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
# listen: 127.0.0.1:7333
# control_socket: /run/dockroll/control.sock   # local CLI + SSH relay; "off" disables
# db_path: /var/lib/dockroll/dockroll.db
# docker_host: unix:///var/run/docker.sock
# port_pool: "30000-50000"  # host-port scheme; random free port picked per deploy
# nginx:
#   mode: auto              # auto (host nginx if present) | host | managed
#   # image: nginx:stable-alpine   # managed container image
#   # container: dockroll-nginx   # managed container name
#   # network: dockroll           # managed network name
#   # root_dir: /var/lib/dockroll/nginx
#   # http_port: 80
#   # https_port: 443
# defaults:
#   health_path: /healthz
#   container_port: 0
#   canary_seconds: 120
#   weight_new: 9
#   weight_old: 1
#   stop_timeout: 15
#   health_timeout: 60
#   max_fails: 2
#   fail_timeout: 10
#   keepalive: 16
# services:                       # per-service overrides over x-dockroll
#   api:
#     container_port: 80
#     health_path: /healthz
YAML
	printf '%s\n' "Config template written: $CONFIG_FILE"
fi

if [ "$OS" != "linux" ] || ! command -v systemctl >/dev/null 2>&1; then
	printf '%s\n' "Installed $BIN_PATH and $AGENT_BIN_PATH (no systemd here, no service created)"
	echo
	printf '%s\n' "Next step: run the daemon manually"
	printf '  %s serve --config %s\n' "$AGENT_BIN_PATH" "$CONFIG_FILE"
	exit 0
fi

# System user for SSH relay sessions (owns the control socket group). The shell
# is /bin/sh because sshd runs the authorized_keys forced command through it;
# the account has no password and only the forced-command key can use it.
if ! id -u dockroll >/dev/null 2>&1 && command -v useradd >/dev/null 2>&1; then
	useradd --system --no-create-home --shell /bin/sh dockroll 2>/dev/null || true
fi

# --- nginx include (best effort, falls back to notes) -------------------------
init_nginx() {
	[ -d /etc/nginx ] || return 0
	mkdir -p "$NGINX_UPSTREAM_DIR"
	if ! command -v nginx >/dev/null 2>&1; then
		printf '%s\n' "Note: no host nginx found; for the managed nginx container use nginx.mode: managed (no manual include needed)"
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
ExecStart=/usr/local/bin/dockroll-agent serve --config /etc/dockroll/config.yaml
Restart=always
RestartSec=2
RuntimeDirectory=dockroll
RuntimeDirectoryMode=0755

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
"$AGENT_BIN_PATH" --version
if [ "$IS_UPGRADE" -eq 1 ]; then
	if [ "$WAS_ACTIVE" = "active" ]; then
		printf '%s\n' "Upgraded. The service was running before; it was stopped and restored to running."
	else
		printf '%s\n' "Upgraded. The service was not running before; it was left stopped (enabled state unchanged)."
	fi
else
	printf '%s\n' "Installed. Files and the systemd unit are in place; the service was NOT started and NOT enabled at boot."
fi

# --- default SSH credentials (Y/n, default Yes) -------------------------------
# setup-ssh.sh creates the dockroll home/.ssh, a dedicated deploy keypair and
# the forced-command authorized_keys line. Re-running on upgrade is skipped when
# credentials already exist.
setup_ssh_ref="main"
[ "$VERSION" = "latest" ] || setup_ssh_ref="$VERSION"
SETUP_SSH_URL="https://raw.githubusercontent.com/${REPO}/${setup_ssh_ref}/setup-ssh.sh"

existing_ssh_home="/home/dockroll"
if command -v getent >/dev/null 2>&1; then
	got_home="$(getent passwd dockroll 2>/dev/null | cut -d: -f6 || true)"
	[ -n "$got_home" ] && existing_ssh_home="$got_home"
fi

if [ "$IS_UPGRADE" -eq 1 ] && [ -f "${existing_ssh_home}/.ssh/authorized_keys" ]; then
	SETUP_SSH_DONE=1
else
	want_ssh=1
	if [ "$FORCE" -ne 1 ] && [ -r /dev/tty ]; then
		printf 'Create default SSH access credentials for dockroll? [Y/n] ' >&2
		IFS= read -r ans < /dev/tty || ans=""
		case "$ans" in
		n | N | no | NO | No) want_ssh=0 ;;
		esac
	fi
	if [ "$want_ssh" -eq 1 ]; then
		setup_script=""
		case "$0" in
		*/*)
			candidate="$(cd "$(dirname "$0")" && pwd)/setup-ssh.sh"
			[ -f "$candidate" ] && setup_script="$candidate"
			;;
		esac
		if [ -z "$setup_script" ]; then
			if fetch "$SETUP_SSH_URL" "$TMP/setup-ssh.sh" >/dev/null 2>&1; then
				setup_script="$TMP/setup-ssh.sh"
			else
				printf '%s\n' "Note: could not fetch setup-ssh.sh; skipping automatic SSH setup." >&2
			fi
		fi
		if [ -n "$setup_script" ] && sh "$setup_script"; then
			SETUP_SSH_DONE=1
		fi
	fi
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
   dockroll deploy add ./docker-compose.yml
   dockroll deploy push
   dockroll services
   dockroll status api
   dockroll logs api                 # current slot's deploy.log; --full for the full operation log
   dockroll help                     # all subcommands
EOF

if [ "$SETUP_SSH_DONE" -eq 1 ]; then
	cat <<EOF
5) Remote CI over SSH (configured; forced command, no shell):
EOF
	if [ -f "$SSH_KEY_PATH" ]; then
		cat <<EOF
   copy ${SSH_KEY_PATH} to CI secrets, then delete it from this host
EOF
	fi
	cat <<EOF
   from CI:
     dockroll deploy add ./docker-compose.yml
     dockroll deploy push --host dockroll@<host>   # domain or IP reachable from CI
EOF
else
	cat <<EOF
5) Remote CI over SSH (forced command, no shell):
   create the credentials now:
     curl -fsSL ${SETUP_SSH_URL} | sudo sh
   or manually add to ~dockroll/.ssh/authorized_keys:
     command="/usr/local/bin/dockroll-agent relay",restrict ssh-ed25519 AAAA... ci@host
   then from CI:
     dockroll deploy add ./docker-compose.yml
     dockroll deploy push --host dockroll@<host>   # domain or IP reachable from CI
EOF
fi
