#!/bin/sh
# dockroll one-line installer.
#
#   curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
#
# Output language: auto-detected from LC_ALL / LC_MESSAGES / LANG
# (zh* -> Simplified Chinese, anything else -> English).
# Override with DOCKROLL_LANG=en|zh.
#
# POSIX sh only: this script is meant to be piped into `sh`, so no bashisms,
# no interactive prompts, and no reliance on $0 being a path.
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

# --- i18n --------------------------------------------------------------------
LANG_CODE="en"
detect_lang() {
	lang="${DOCKROLL_LANG:-}"
	if [ -z "$lang" ]; then
		loc="${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}"
		case "$loc" in
		zh* | *_CN* | *_TW* | *_HK*) lang=zh ;;
		*) lang=en ;;
		esac
	fi
	case "$lang" in
	zh*) LANG_CODE="zh" ;;
	*) LANG_CODE="en" ;;
	esac
}
say() { # say <english> <chinese>
	if [ "$LANG_CODE" = "zh" ]; then
		printf '%s\n' "$2"
	else
		printf '%s\n' "$1"
	fi
}
say_err() {
	if [ "$LANG_CODE" = "zh" ]; then
		printf '%s\n' "$2" >&2
	else
		printf '%s\n' "$1" >&2
	fi
}
detect_lang

cleanup() {
	if [ "$STOPPED_FOR_UPGRADE" -eq 1 ]; then
		STOPPED_FOR_UPGRADE=0
		systemctl start dockroll >/dev/null 2>&1 ||
			say_err "Note: failed to restart dockroll; check: journalctl -u dockroll" \
				"提示: 重新启动 dockroll 失败，请查看: journalctl -u dockroll"
	fi
	if [ -n "${TMP:-}" ] && [ -d "$TMP" ]; then
		rm -rf "$TMP"
	fi
}

usage() {
	if [ "$LANG_CODE" = "zh" ]; then
		cat <<'EOF'
dockroll 一键安装脚本

用法:
  curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/install.sh | sudo sh
  curl -fsSL .../install.sh | sudo sh -s -- [选项]

选项:
  --version <tag>   安装指定版本（默认就是最新版，一般无需指定）
  --local <path>    使用本地二进制文件，不下载（调试用）
  --uninstall       卸载（保留 /etc/dockroll 与 /var/lib/dockroll）
  --force           跳过交互确认（升级时停止服务、自动安装 docker compose 插件）
  -h, --help        显示本帮助

环境变量:
  DOCKROLL_VERSION  同 --version
  DOCKROLL_LANG     en | zh（覆盖按系统 locale 自动选择的语言）
EOF
	else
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
  DOCKROLL_LANG     en | zh (override the language auto-detected from locale)
EOF
	fi
}

while [ $# -gt 0 ]; do
	case "$1" in
	--version)
		[ $# -ge 2 ] || { say_err "--version requires an argument" "--version 需要参数"; exit 1; }
		VERSION="$2"
		shift 2
		;;
	--local)
		[ $# -ge 2 ] || { say_err "--local requires an argument" "--local 需要参数"; exit 1; }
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
		say_err "Unknown option: $1" "未知参数: $1"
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
	say_err "This script needs root (writes $BIN_PATH, $CONFIG_DIR, systemd unit; reloads nginx)." \
		"此脚本需要 root 权限（写入 $BIN_PATH、$CONFIG_DIR、systemd 单元并重载 nginx）。"
	say_err "Run it through sudo, e.g.:" "请通过 sudo 执行，例如:"
	printf '  curl -fsSL %s | sudo sh\n' "$RAW_URL" >&2
	say_err "or download it first and run with sudo:" "或先下载脚本再执行:"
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
	say "dockroll uninstalled (kept $CONFIG_DIR and $DATA_DIR)" "已卸载 dockroll（保留 $CONFIG_DIR 与 $DATA_DIR）"
	exit 0
fi

# --- detect platform ---------------------------------------------------------
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
linux | darwin) ;;
*)
	say_err "Unsupported OS: $OS" "不支持的系统: $OS"
	exit 1
	;;
esac
case "$(uname -m)" in
x86_64 | amd64) ARCH="amd64" ;;
arm64 | aarch64) ARCH="arm64" ;;
*)
	say_err "Unsupported architecture: $(uname -m)" "不支持的架构: $(uname -m)"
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
		say_err "curl or wget is required" "需要 curl 或 wget"
		exit 1
	fi
}

# Every deployment goes through docker compose, so make sure the plugin exists.
ensure_compose() {
	if ! command -v docker >/dev/null 2>&1; then
		say_err "docker CLI not found. Install Docker Engine (with the compose plugin) first, then re-run." \
			"未检测到 docker 命令。请先安装 Docker Engine（含 compose 插件）后重试。"
		exit 1
	fi
	if docker compose version >/dev/null 2>&1; then
		return 0
	fi

	say "dockroll deployments require the docker compose plugin, which was not found." \
		"dockroll 的部署依赖 docker compose 插件，但当前未检测到。"
	confirmed=0
	if [ "$FORCE" -eq 1 ]; then
		confirmed=1
	elif [ -r /dev/tty ]; then
		if [ "$LANG_CODE" = "zh" ]; then
			printf '是否现在安装 docker compose 插件？[y/N] ' >&2
		else
			printf 'Install the docker compose plugin now? [y/N] ' >&2
		fi
		IFS= read -r ans < /dev/tty || ans=""
		case "$ans" in
		y | Y | yes | YES) confirmed=1 ;;
		esac
	else
		say_err "No terminal to confirm. Re-run with --force, or install the plugin manually." \
			"当前没有可交互终端。请加 --force 重新执行，或手动安装插件。"
		exit 1
	fi
	if [ "$confirmed" -ne 1 ]; then
		say_err "docker compose is required; installation aborted." "docker compose 是必需的，已中止安装。"
		exit 1
	fi
	if [ "$OS" != "linux" ]; then
		say_err "Automatic compose installation is only supported on Linux; install it with Docker Desktop or manually." \
			"自动安装 docker compose 仅支持 Linux，请用 Docker Desktop 或手动安装。"
		exit 1
	fi

	case "$(uname -m)" in
	x86_64 | amd64) compose_arch=x86_64 ;;
	aarch64 | arm64) compose_arch=aarch64 ;;
	*)
		say_err "Unsupported architecture for docker compose: $(uname -m)" "不支持的架构: $(uname -m)"
		exit 1
		;;
	esac
	url="https://github.com/docker/compose/releases/latest/download/docker-compose-linux-${compose_arch}"
	say "Installing docker compose plugin: $url" "正在安装 docker compose 插件: $url"
	plugin_dir="/usr/local/lib/docker/cli-plugins"
	mkdir -p "$plugin_dir"
	fetch "$url" "$TMP/docker-compose"
	install -m 0755 "$TMP/docker-compose" "$plugin_dir/docker-compose"
	if ! docker compose version >/dev/null 2>&1; then
		say_err "Failed to install the docker compose plugin. Install it manually, e.g. apt-get install docker-compose-plugin" \
			"docker compose 插件安装失败，请手动安装，例如 apt-get install docker-compose-plugin"
		exit 1
	fi
	say "docker compose plugin installed." "docker compose 插件已安装。"
}

# Local binary sources: --local first, then dist/ next to the script (only when
# the script runs as a file, not piped).
SRC=""
if [ -n "$LOCAL_BIN" ]; then
	[ -f "$LOCAL_BIN" ] || { say_err "Local binary not found: $LOCAL_BIN" "找不到本地二进制: $LOCAL_BIN"; exit 1; }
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
	say "Using local binary: $SRC" "使用本地二进制: $SRC"
	install -m 0755 "$SRC" "$TMP/dockroll"
else
	if [ "$VERSION" = "latest" ]; then
		BASE="${RELEASES_BASE}/latest/download"
	else
		BASE="${RELEASES_BASE}/download/${VERSION}"
	fi
	say "Downloading ${BASE}/${ASSET}" "下载 ${BASE}/${ASSET}"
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
				say_err "SHA256 mismatch: expected $want, got $got" "SHA256 校验失败: 期望 $want，实际 $got"
				exit 1
			fi
			[ -n "$got" ] && say "SHA256 verified" "SHA256 校验通过"
		fi
	else
		say_err "Note: could not fetch SHA256SUMS, skipping checksum verification" "提示: 未能获取 SHA256SUMS，跳过校验"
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
			say "dockroll is currently running. Upgrading needs to stop it; its previous state will be restored afterwards." \
				"dockroll 正在运行。升级需要先停止服务，升级完成后会恢复原来的运行/自启状态。"
			if [ "$LANG_CODE" = "zh" ]; then
				printf '同意先停止服务并继续升级吗？[y/N] ' >&2
			else
				printf 'Stop the service and continue the upgrade? [y/N] ' >&2
			fi
			IFS= read -r ans < /dev/tty || ans=""
			case "$ans" in
			y | Y | yes | YES) confirmed=1 ;;
			esac
		else
			say_err "dockroll is running, but there is no terminal to confirm stopping it." \
				"dockroll 正在运行，但当前没有可交互的终端来确认停止。"
			say_err "Re-run with --force, or stop the service first:" "请加 --force 重新执行（或先手动停止服务）:"
			printf '  systemctl stop dockroll\n' >&2
			printf '  curl -fsSL %s | sudo sh -s -- --force\n' "$RAW_URL" >&2
			exit 1
		fi
		if [ "$confirmed" -ne 1 ]; then
			say "Upgrade cancelled; nothing was changed." "已取消升级，未做任何改动。"
			exit 0
		fi
		say "Stopping dockroll for the upgrade..." "正在停止 dockroll 以进行升级..."
		if ! systemctl stop dockroll; then
			say_err "Failed to stop dockroll; aborted before changing anything." "停止 dockroll 失败，未做任何改动，已中止。"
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
	say "Slot shortcut created: $SLOT_SHORTCUT -> $SLOT_SHORTCUT_TARGET" \
		"已创建 slot 快捷入口: $SLOT_SHORTCUT -> $SLOT_SHORTCUT_TARGET"
fi

if [ ! -f "$CONFIG_FILE" ]; then
	cat >"$CONFIG_FILE" <<'YAML'
# dockroll config. Every key is optional; the values below are the defaults.
# listen: 127.0.0.1:9000
# db_path: /var/lib/dockroll/dockroll.db
# auth_token: ""            # set this before exposing /internal/deploy publicly via nginx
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
	say "Config template written: $CONFIG_FILE" "已写入配置模板: $CONFIG_FILE"
fi

if [ "$OS" != "linux" ] || ! command -v systemctl >/dev/null 2>&1; then
	say "Installed $BIN_PATH (no systemd here, no service created)" "已安装 $BIN_PATH（当前环境没有 systemd，未创建服务）"
	echo
	say "Next step: run it manually" "下一步: 手动运行它"
	printf '  %s --config %s\n' "$BIN_PATH" "$CONFIG_FILE"
	exit 0
fi

# --- nginx include (best effort, falls back to notes) -------------------------
init_nginx() {
	[ -d /etc/nginx ] || return 0
	mkdir -p "$NGINX_UPSTREAM_DIR"
	if ! command -v nginx >/dev/null 2>&1; then
		say "Note: no host nginx found (if nginx runs in a container, add 'include $NGINX_UPSTREAM_DIR/*.conf' manually)" \
			"提示: 未安装宿主机 nginx（若 nginx 在容器里，请手动 include $NGINX_UPSTREAM_DIR/*.conf）"
		return 0
	fi
	if [ ! -d /etc/nginx/conf.d ]; then
		say "Note: add 'include $NGINX_UPSTREAM_DIR/*.conf;' to nginx http {} manually" \
			"提示: 请手动在 nginx 的 http {} 中添加: include $NGINX_UPSTREAM_DIR/*.conf;"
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
			say "Configured nginx include ($NGINX_INCLUDE_FILE) and reloaded nginx" \
				"已自动配置 nginx include（$NGINX_INCLUDE_FILE）并重载"
		else
			say "Configured nginx include ($NGINX_INCLUDE_FILE), but reloading nginx failed; please check nginx" \
				"已配置 nginx include（$NGINX_INCLUDE_FILE），nginx 重载失败，请手动检查"
		fi
	else
		[ "$created" -eq 1 ] && rm -f "$NGINX_INCLUDE_FILE"
		say_err "Note: could not confirm nginx includes conf.d; add 'include $NGINX_UPSTREAM_DIR/*.conf;' to http {} manually" \
			"提示: 无法自动确认 nginx 的 conf.d include，请手动在 http {} 添加: include $NGINX_UPSTREAM_DIR/*.conf;"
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
		say "Restoring service state (start)..." "正在恢复服务状态（启动）..."
		if systemctl start dockroll; then
			STOPPED_FOR_UPGRADE=0
			say "dockroll is running again." "dockroll 已恢复运行。"
		else
			STOPPED_FOR_UPGRADE=0
			say_err "Failed to start dockroll after upgrade; check: journalctl -u dockroll" \
				"升级后启动 dockroll 失败，请查看: journalctl -u dockroll"
			exit 1
		fi
	fi
fi

echo
"$BIN_PATH" --version
if [ "$IS_UPGRADE" -eq 1 ]; then
	if [ "$WAS_ACTIVE" = "active" ]; then
		say "Upgraded. The service was running before; it was stopped and restored to running." \
			"升级完成。服务原来在运行，已在升级后恢复运行。"
	else
		say "Upgraded. The service was not running before; it was left stopped (enabled state unchanged)." \
			"升级完成。服务原来未运行，保持停止状态（开机自启状态未变）。"
	fi
else
	say "Installed. Files and the systemd unit are in place; the service was NOT started and NOT enabled at boot." \
		"安装完成。仅完成文件放置与 systemd 单元注册，未启动服务，也未设置开机自启。"
fi

if [ "$LANG_CODE" = "zh" ]; then
	cat <<EOF

===== 下一步 =====
1) 启动服务并设为开机自启:
   systemctl enable --now dockroll   # 立即启动 + 开机自启
   systemctl status dockroll         # 查看运行状态
   journalctl -u dockroll -f         # 实时查看日志
   systemctl restart dockroll        # 修改配置后重启生效
   systemctl disable --now dockroll  # 取消开机自启并停止
2) 配置文件: ${CONFIG_FILE}（改完执行 systemctl restart dockroll）
3) nginx 站点接入: 在 server/location 中写
   proxy_pass http://dockroll_<service>;   # 服务名里的 - 写成 _，如 api-gateway → dockroll_api_gateway
4) 部署与管理:
   dockroll deploy api --image nginx:alpine --compose ./docker-compose.yml --workdir /srv/api --wait
   dockroll services
   dockroll status api
   dockroll logs api                 # 当前 slot 的 deploy.log；--full 看完整操作日志
   dockroll help                     # 全部子命令
EOF
else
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
fi
