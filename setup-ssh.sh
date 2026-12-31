#!/bin/sh
# dockroll SSH credential setup for hosts already installed by install.sh.
#
# Idempotent: ensures the dockroll system user + home + .ssh, generates a
# dedicated deploy keypair (or imports an existing public key), and installs
# the forced-command line in authorized_keys.
#
#   curl -fsSL https://raw.githubusercontent.com/cuipeiyu/dockroll/main/setup-ssh.sh | sudo sh
#   sudo sh setup-ssh.sh --pubkey /path/to/ci_deploy.pub
set -eu

REPO="cuipeiyu/dockroll"
RAW_URL="https://raw.githubusercontent.com/${REPO}/main/setup-ssh.sh"

AGENT_BIN="/usr/local/bin/dockroll-agent"
KEY_PATH="/root/.dockroll/ci_deploy_ed25519"
PUBKEY_FILE=""
NEED_RESTART=0

die() { printf '%s\n' "Error: $*" >&2; exit 1; }
warn() { printf '%s\n' "Note: $*" >&2; }

usage() {
	cat <<'EOF'
dockroll SSH credential setup (for already-installed hosts)

Usage:
  curl -fsSL .../setup-ssh.sh | sudo sh
  sudo sh setup-ssh.sh [options]

Options:
  --pubkey <path>      Register an existing public key instead of generating a new keypair
  --key-path <path>    Generated keypair path (default: /root/.dockroll/ci_deploy_ed25519)
  --agent-bin <path>   dockroll-agent path in the forced command (default: /usr/local/bin/dockroll-agent)
  -h, --help           Show this help
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
	--pubkey)
		[ $# -ge 2 ] || die "--pubkey requires an argument"
		PUBKEY_FILE="$2"
		shift 2
		;;
	--key-path)
		[ $# -ge 2 ] || die "--key-path requires an argument"
		KEY_PATH="$2"
		shift 2
		;;
	--agent-bin)
		[ $# -ge 2 ] || die "--agent-bin requires an argument"
		AGENT_BIN="$2"
		shift 2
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

# Root is required to create the system user and its authorized_keys. When run
# as a local file, re-exec via sudo; when piped, stdin is the script itself.
if [ "$(id -u)" -ne 0 ]; then
	if [ -f "$0" ] && command -v sudo >/dev/null 2>&1; then
		exec sudo sh "$0" "$@"
	fi
	printf '%s\n' "This script needs root (creates user 'dockroll' and writes authorized_keys)." >&2
	printf '  curl -fsSL %s | sudo sh\n' "$RAW_URL" >&2
	exit 1
fi

# --- 1. system user + home + .ssh --------------------------------------------
if ! id -u dockroll >/dev/null 2>&1; then
	if command -v useradd >/dev/null 2>&1; then
		useradd --system --no-create-home --shell /bin/sh dockroll ||
			die "failed to create system user 'dockroll'"
	elif command -v adduser >/dev/null 2>&1; then
		adduser --system --no-create-home --shell /bin/sh --group dockroll ||
			die "failed to create system user 'dockroll'"
	else
		die "no useradd/adduser found; create system user 'dockroll' manually"
	fi
	printf '%s\n' "Created system user 'dockroll'."
	NEED_RESTART=1
fi

# install.sh uses --no-create-home, so /home/dockroll normally does not exist.
dockroll_home="$(getent passwd dockroll 2>/dev/null | cut -d: -f6 || true)"
[ -n "$dockroll_home" ] || dockroll_home="/home/dockroll"
if [ ! -d "$dockroll_home" ]; then
	install -d -m 755 -o dockroll -g dockroll "$dockroll_home"
	printf '%s\n' "Created home directory: $dockroll_home"
fi
if [ ! -d "$dockroll_home/.ssh" ]; then
	install -d -m 700 -o dockroll -g dockroll "$dockroll_home/.ssh"
fi
chown dockroll:dockroll "$dockroll_home/.ssh"
chmod 700 "$dockroll_home/.ssh"

AUTH_KEYS="$dockroll_home/.ssh/authorized_keys"
if [ ! -f "$AUTH_KEYS" ]; then
	install -m 600 -o dockroll -g dockroll /dev/null "$AUTH_KEYS"
fi
chown dockroll:dockroll "$AUTH_KEYS"
chmod 600 "$AUTH_KEYS"

# --- 2. keypair ---------------------------------------------------------------
key_blob() { # key_blob <authorized_keys line or .pub line> -> "<type> <base64>"
	printf '%s\n' "$1" | awk '
	{
		for (i = 1; i <= NF; i++) {
			if ($i ~ /^(ssh-(rsa|ed25519)|ecdsa-sha2-nistp(256|384|521)|sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com)$/ && (i + 1) <= NF) {
				print $i, $(i + 1)
				exit
			}
		}
	}
	'
}

if [ -n "$PUBKEY_FILE" ]; then
	[ -f "$PUBKEY_FILE" ] || die "public key not found: $PUBKEY_FILE"
	key_body="$(key_blob "$(sed -n '1p' "$PUBKEY_FILE")")"
	comment="ci@dockroll"
else
	if [ -f "$KEY_PATH" ] && [ -f "${KEY_PATH}.pub" ]; then
		printf '%s\n' "Reusing existing keypair: $KEY_PATH"
	else
		key_dir="$(dirname "$KEY_PATH")"
		[ "$key_dir" = "." ] || install -d -m 700 "$key_dir"
		command -v ssh-keygen >/dev/null 2>&1 || die "ssh-keygen not found; use --pubkey to register an existing key"
		ssh-keygen -q -t ed25519 -N '' -C "ci@dockroll" -f "$KEY_PATH"
		chmod 600 "$KEY_PATH"
		printf '%s\n' "Generated deploy keypair: $KEY_PATH"
	fi
	key_body="$(key_blob "$(cat "${KEY_PATH}.pub")")"
	comment="ci@dockroll"
fi
[ -n "$key_body" ] || die "could not parse a valid SSH public key"

FORCED_LINE="command=\"${AGENT_BIN} relay\",restrict ${key_body} ${comment}"

# --- 3. authorized_keys (append, de-duplicate by key blob) --------------------
tmp="$(mktemp "${dockroll_home}/.ssh/authorized_keys.tmp.XXXXXX")"
trap 'rm -f "$tmp"' 0
chmod 600 "$tmp"
chown dockroll:dockroll "$tmp"

# Drop any existing line carrying the same key blob (including one without the
# forced command) so we never leave a shell-capable duplicate behind.
awk -v kb="$key_body" -v line="$FORCED_LINE" '
	{
		dup = 0
		for (i = 1; i <= NF; i++) {
			if ($i ~ /^(ssh-|ecdsa-|sk-)/ && (i + 1) <= NF && $i " " $(i + 1) == kb) {
				dup = 1
				break
			}
		}
		if (!dup) print $0
	}
	END { print line }
' "$AUTH_KEYS" >"$tmp"

if cmp -s "$tmp" "$AUTH_KEYS"; then
	printf '%s\n' "authorized_keys already up to date: $AUTH_KEYS"
else
	cat "$tmp" >"$AUTH_KEYS"
	printf '%s\n' "Updated authorized_keys: $AUTH_KEYS"
fi
rm -f "$tmp"
trap - 0

# --- 4. sanity checks ---------------------------------------------------------
[ -x "$AGENT_BIN" ] || warn "$AGENT_BIN not executable; install dockroll first or pass --agent-bin"

if command -v sshd >/dev/null 2>&1; then
	sshd_cfg="$(sshd -T -C user=dockroll,host=localhost,addr=127.0.0.1 2>/dev/null || true)"
	if [ -n "$sshd_cfg" ]; then
		printf '%s\n' "$sshd_cfg" | grep -qi '^pubkeyauthentication yes' ||
			warn "sshd has PubkeyAuthentication disabled; SSH relay will fail"
		printf '%s\n' "$sshd_cfg" | grep -qi 'authorized_keys' ||
			warn "sshd AuthorizedKeysFile does not include .ssh/authorized_keys"
		printf '%s\n' "$sshd_cfg" | grep -Ei '^(allowusers|allowgroups|denyusers|denygroups) ' | while IFS= read -r rule; do
			printf '%s\n' "$rule" | grep -qiw dockroll ||
				warn "sshd access rule may exclude user 'dockroll': $rule"
		done
	fi
fi

SOCK="/run/dockroll/control.sock"
if [ -S "$SOCK" ] && command -v stat >/dev/null 2>&1; then
	sock_grp="$(stat -c '%G' "$SOCK" 2>/dev/null || true)"
	if [ -n "$sock_grp" ] && [ "$sock_grp" != "dockroll" ]; then
		warn "control socket group is '$sock_grp', not 'dockroll'; restart the daemon to re-chown it"
		NEED_RESTART=1
	fi
fi

# --- 5. summary ---------------------------------------------------------------
# Do not substitute `hostname -f`: it is often an internal/pod name that CI
# cannot resolve. Show a placeholder and state the actual requirement.
echo
printf '%s\n' "===== dockroll SSH access ready ====="
printf '%s\n' "  SSH target:      dockroll@<host>   (replace <host> with a domain or IP reachable from CI)"
printf '  authorized_keys: %s\n' "$AUTH_KEYS"
printf '  forced command:  %s relay\n' "$AGENT_BIN"
if [ -z "$PUBKEY_FILE" ]; then
	printf '  private key:     %s (0600, on this host)\n' "$KEY_PATH"
	printf '  public key:      %s.pub\n' "$KEY_PATH"
fi
if [ "$NEED_RESTART" -eq 1 ]; then
	printf '%s\n' "  Restart the daemon so the control socket gets group 'dockroll':"
	printf '    systemctl restart dockroll\n'
fi
if [ -z "$PUBKEY_FILE" ]; then
	printf '%s\n' "  Next: copy the private key into CI secrets, then delete this host's copy:"
	printf '    DOCKROLL_SSH_KEY=<contents of %s>\n' "$KEY_PATH"
	printf '    DOCKROLL_SSH_HOST=dockroll@<host>   (domain or IP reachable from CI)\n'
	printf '    rm -f %s %s.pub\n' "$KEY_PATH" "$KEY_PATH"
fi
