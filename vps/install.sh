#!/bin/sh
# BSB standalone VPS mirror installer.
# POSIX sh: runs on dash (Debian/Ubuntu), busybox ash (Alpine) and bash alike.
#   curl -fsSL https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main/vps/install.sh | sh
set -eu

INSTALL_DIR="${INSTALL_DIR:-/opt/bsb-mirror}"
PORT="${PORT:-9867}"
# "::" serves IPv6 and IPv4 (dual-stack); server.mjs falls back to 0.0.0.0 without IPv6.
HOST="${HOST:-::}"
UPSTREAM_PRIMARY="${UPSTREAM_PRIMARY:-}"
NON_INTERACTIVE="${NON_INTERACTIVE:-0}"
SYNC_MODE="${SYNC_MODE:-}"
SYNC_DUMP_URL="${SYNC_DUMP_URL:-}"
SYNC_RATE_PER_SEC="${SYNC_RATE_PER_SEC:-2}"
SYNC_CONCURRENCY="${SYNC_CONCURRENCY:-1}"
SYNC_INTERVAL_HOURS="${SYNC_INTERVAL_HOURS:-24}"
SYNC_SUPPLEMENTARY="${SYNC_SUPPLEMENTARY:-false}"
SURVIVAL_WRITES="${SURVIVAL_WRITES:-true}"
LOG_LEVEL="${LOG_LEVEL:-error}"
NODE_VERSION="${NODE_VERSION:-22.14.0}"
NODE_MIRROR="${NODE_MIRROR:-https://nodejs.org/dist}"
REPO_RAW_BASE="${REPO_RAW_BASE:-https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main}"
REPO_TARBALL_URL="${REPO_TARBALL_URL:-https://codeload.github.com/HSSkyBoy/bsb-mirror/tar.gz/refs/heads/main}"
FORCE="${FORCE:-0}"

APP_DIR="${INSTALL_DIR}/app"
DATA_DIR="${INSTALL_DIR}/data"
LOG_DIR="${INSTALL_DIR}/logs"
RUNTIME_DIR="${INSTALL_DIR}/runtime"
CONFIG_FILE="${INSTALL_DIR}/config.env"
CTL_BIN="${INSTALL_DIR}/bsb-mirrorctl"
SUPERVISOR_BIN="${INSTALL_DIR}/supervisor.sh"
RUN_BIN="${INSTALL_DIR}/run.sh"
SERVICE_NAME="bsb-mirror"
APP_FILES="db.mjs sync.mjs import-csv.mjs server.mjs"

NODE_BIN=""
NODE_SQLITE_FLAG=""
NODE_OPTIONS_AUTO=""
MEMORY_MAX_MB=""
MEM_LIMIT_MB=""
INIT_SYSTEM="watchdog"

log() {
	printf '[bsb-mirror] %s\n' "$*"
}

warn() {
	printf '[bsb-mirror][WARN] %s\n' "$*" >&2
}

die() {
	printf '[bsb-mirror][ERROR] %s\n' "$*" >&2
	exit 1
}

is_root() {
	[ "$(id -u)" -eq 0 ]
}

download_file() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL "$1" -o "$2"
	elif command -v wget >/dev/null 2>&1; then
		wget -qO "$2" "$1"
	elif [ -n "${NODE_BIN}" ]; then
		"${NODE_BIN}" -e "
			import('node:fs').then(async fs => {
				const res = await fetch(process.argv[1]);
				if (!res.ok) throw new Error('HTTP ' + res.status);
				fs.writeFileSync(process.argv[2], Buffer.from(await res.arrayBuffer()));
			}).catch(e => { console.error(e); process.exit(1); });
		" "$1" "$2"
	else
		die "Neither curl, wget, nor node is available to download $1"
	fi
}

http_get_text() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -m 3 "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -qO- -T 3 "$1"
	else
		"${NODE_BIN}" -e "
			fetch(process.argv[1], { signal: AbortSignal.timeout(3000) })
				.then(async r => { if (!r.ok) process.exit(1); process.stdout.write(await r.text()); })
				.catch(() => process.exit(1));
		" "$1"
	fi
}

# ---------------------------------------------------------------- init system

has_systemd() {
	[ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1
}

has_openrc() {
	# OpenRC must actually be booted (LXC / VM), not just installed in a container image.
	command -v openrc-run >/dev/null 2>&1 &&
		command -v rc-service >/dev/null 2>&1 &&
		command -v supervise-daemon >/dev/null 2>&1 &&
		[ -d /run/openrc ] && [ -d /etc/init.d ]
}

detect_init_system() {
	if is_root && has_systemd && [ -w /etc/systemd/system ]; then
		INIT_SYSTEM="systemd"
	elif is_root && has_openrc && [ -w /etc/init.d ]; then
		INIT_SYSTEM="openrc"
	else
		INIT_SYSTEM="watchdog"
	fi
}

# ---------------------------------------------------------------- memory

# Effective memory limit in MiB: MemTotal, capped by a cgroup limit when one is set.
detect_memory_limit_mb() {
	_mem=""
	if [ -r /proc/meminfo ]; then
		_mem="$(awk '/^MemTotal:/ {printf "%d", $2/1024}' /proc/meminfo)"
	fi
	_cg=""
	if [ -r /sys/fs/cgroup/memory.max ]; then
		_cg="$(cat /sys/fs/cgroup/memory.max 2>/dev/null || true)"
	elif [ -r /sys/fs/cgroup/memory/memory.limit_in_bytes ]; then
		_cg="$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null || true)"
	fi
	case "${_cg}" in
		'' | max | *[!0-9]*) _cg="" ;;
		*) _cg=$((_cg / 1048576)) ;;
	esac
	if [ -n "${_cg}" ] && [ "${_cg}" -gt 0 ] && { [ -z "${_mem}" ] || [ "${_cg}" -lt "${_mem}" ]; }; then
		_mem="${_cg}"
	fi
	MEM_LIMIT_MB="${_mem}"
}

# V8 heap cap by memory tier, so the default GC threshold cannot trigger the host OOM killer.
compute_node_options() {
	_heap=384
	if [ -n "${MEM_LIMIT_MB}" ]; then
		if [ "${MEM_LIMIT_MB}" -lt 512 ]; then
			_heap=96
		elif [ "${MEM_LIMIT_MB}" -le 1024 ]; then
			_heap=192
		fi
	fi
	NODE_OPTIONS_AUTO="--max-old-space-size=${_heap}"
	# Heap + native memory (V8, SQLite page cache, buffers) for the systemd MemoryMax guard.
	MEMORY_MAX_MB=$((_heap + 192))
}

check_system() {
	_os_name="unknown"
	if [ -f /etc/os-release ]; then
		_os_name="$(. /etc/os-release && printf '%s' "${PRETTY_NAME:-${ID:-unknown}}")"
	fi
	_mem_avail="unknown"
	if [ -r /proc/meminfo ]; then
		_mem_avail="$(awk '/^MemAvailable:/ {printf "%d", $2/1024}' /proc/meminfo)"
	fi

	mkdir -p "${INSTALL_DIR}"
	_disk_free="$(df -Pk "${INSTALL_DIR}" | awk 'NR==2 {print int($4/1024)}')"
	detect_init_system
	detect_memory_limit_mb
	compute_node_options

	log "System Diagnostics:"
	log "  OS:        ${_os_name} ($(uname -m))"
	log "  Memory:    ${_mem_avail} MiB available / ${MEM_LIMIT_MB:-unknown} MiB limit"
	log "  Disk Free: ${_disk_free} MiB at ${INSTALL_DIR}"
	log "  Init:      ${INIT_SYSTEM}"
	log "  Node heap: ${NODE_OPTIONS_AUTO}"

	if [ "${_disk_free}" -lt 256 ] && [ "${FORCE}" != "1" ]; then
		die "Free disk space (${_disk_free} MiB) is below 256 MiB. Set FORCE=1 to override."
	elif [ "${_disk_free}" -lt 1024 ]; then
		warn "Free disk space is tight (${_disk_free} MiB); MIN_FREE_DISK_MB=512 guard will pause sync before filling disk."
	fi
}

# ---------------------------------------------------------------- node

# Sets NODE_SQLITE_FLAG to "" (built in) or --experimental-sqlite (older Node 22).
test_node_sqlite() {
	if "$1" --no-warnings -e "import('node:sqlite').then(() => process.exit(0)).catch(() => process.exit(1))" >/dev/null 2>&1; then
		NODE_SQLITE_FLAG=""
		return 0
	fi
	if "$1" --experimental-sqlite --no-warnings -e "import('node:sqlite').then(() => process.exit(0)).catch(() => process.exit(1))" >/dev/null 2>&1; then
		NODE_SQLITE_FLAG="--experimental-sqlite"
		return 0
	fi
	return 1
}

is_musl() {
	[ -f /etc/alpine-release ] && return 0
	ls /lib/ld-musl-* >/dev/null 2>&1 && return 0
	ldd --version 2>&1 | grep -qi musl
}

# Alpine: distro Node.js from apk (official portable builds are glibc-only).
install_node_apk() {
	is_root || die "Installing Node.js with apk needs root (or preinstall nodejs >= 22.5)."
	log "Installing Node.js from apk (nodejs curl ca-certificates)..."
	apk add --no-cache nodejs curl ca-certificates >/dev/null ||
		die "apk add nodejs failed"
	if test_node_sqlite "$(command -v node)"; then
		return 0
	fi
	warn "apk nodejs ($(node -v)) has no node:sqlite; trying nodejs-current..."
	apk del --no-cache nodejs >/dev/null 2>&1 || true
	if apk add --no-cache nodejs-current >/dev/null 2>&1 && test_node_sqlite "$(command -v node)"; then
		return 0
	fi
	die "This Alpine release has no Node.js with node:sqlite (needs >= 22.5). Use Alpine 3.21 or newer."
}

ensure_node() {
	if command -v node >/dev/null 2>&1; then
		_sys_node="$(command -v node)"
		if test_node_sqlite "${_sys_node}"; then
			NODE_BIN="${_sys_node}"
			log "Using existing Node.js ($("${NODE_BIN}" -v)) with node:sqlite ${NODE_SQLITE_FLAG:-built-in}"
			return 0
		fi
		warn "Existing Node.js ($("${_sys_node}" -v)) does not support node:sqlite."
	fi

	if [ -x "${RUNTIME_DIR}/node/bin/node" ] && test_node_sqlite "${RUNTIME_DIR}/node/bin/node"; then
		NODE_BIN="${RUNTIME_DIR}/node/bin/node"
		log "Using portable Node.js ($("${NODE_BIN}" -v)) in ${RUNTIME_DIR}/node"
		return 0
	fi

	if command -v apk >/dev/null 2>&1; then
		install_node_apk
		NODE_BIN="$(command -v node)"
		log "Using apk Node.js ($("${NODE_BIN}" -v)) with node:sqlite ${NODE_SQLITE_FLAG:-built-in}"
		return 0
	fi
	if is_musl; then
		die "musl libc detected without apk; install Node.js >= 22.5 from your distribution first."
	fi

	case "$(uname -m)" in
		x86_64 | amd64) _node_arch="x64" ;;
		aarch64 | arm64) _node_arch="arm64" ;;
		*) die "Unsupported CPU architecture: $(uname -m)" ;;
	esac

	_tarball="node-v${NODE_VERSION}-linux-${_node_arch}.tar.gz"
	_url="${NODE_MIRROR}/v${NODE_VERSION}/${_tarball}"
	_tmp_tgz="$(mktemp /tmp/bsb-node.XXXXXX)"

	log "Downloading portable Node.js v${NODE_VERSION} (${_node_arch}) from ${_url}..."
	download_file "${_url}" "${_tmp_tgz}"

	rm -rf "${RUNTIME_DIR}/node"
	mkdir -p "${RUNTIME_DIR}/node"
	tar -xzf "${_tmp_tgz}" -C "${RUNTIME_DIR}/node" --strip-components=1
	rm -f "${_tmp_tgz}"

	NODE_BIN="${RUNTIME_DIR}/node/bin/node"
	test_node_sqlite "${NODE_BIN}" || die "Downloaded Node.js failed node:sqlite verification"
	log "Installed portable Node.js ($("${NODE_BIN}" -v)) without system packages."
}

# ---------------------------------------------------------------- app files

copy_app_from() {
	for _f in ${APP_FILES}; do
		[ -f "$1/${_f}" ] || return 1
	done
	for _f in ${APP_FILES}; do
		cp -f "$1/${_f}" "${APP_DIR}/${_f}.new"
	done
	for _f in ${APP_FILES}; do
		mv -f "${APP_DIR}/${_f}.new" "${APP_DIR}/${_f}"
	done
}

# One GitHub tarball, no git/npm needed; only vps/ is extracted.
download_app_tarball() {
	_tmp="$(mktemp -d /tmp/bsb-mirror-src.XXXXXX)"
	if download_file "${REPO_TARBALL_URL}" "${_tmp}/src.tar.gz" 2>/dev/null &&
		tar -xzf "${_tmp}/src.tar.gz" -C "${_tmp}" 2>/dev/null; then
		for _dir in "${_tmp}"/*/vps; do
			if [ -d "${_dir}" ] && copy_app_from "${_dir}"; then
				rm -rf "${_tmp}"
				return 0
			fi
		done
	fi
	rm -rf "${_tmp}"
	return 1
}

install_app_files() {
	mkdir -p "${APP_DIR}" "${DATA_DIR}" "${LOG_DIR}"

	_script_dir=""
	case "$0" in
		*/install.sh | install.sh)
			[ -f "$0" ] && _script_dir="$(cd "$(dirname "$0")" && pwd)"
			;;
	esac

	if [ -n "${_script_dir}" ] && copy_app_from "${_script_dir}"; then
		log "Copied VPS mirror modules from ${_script_dir}"
	elif copy_app_from "$(pwd)/vps"; then
		log "Copied VPS mirror modules from $(pwd)/vps"
	elif download_app_tarball; then
		log "Installed VPS mirror modules from ${REPO_TARBALL_URL}"
	else
		log "Tarball unavailable; downloading modules from ${REPO_RAW_BASE}/vps/..."
		for _f in ${APP_FILES}; do
			download_file "${REPO_RAW_BASE}/vps/${_f}" "${APP_DIR}/${_f}.new"
		done
		for _f in ${APP_FILES}; do
			mv -f "${APP_DIR}/${_f}.new" "${APP_DIR}/${_f}"
		done
	fi
}

# ---------------------------------------------------------------- config

prompt_upstream() {
	if [ -f "${CONFIG_FILE}" ] || [ -n "${UPSTREAM_PRIMARY}" ] || [ "${NON_INTERACTIVE}" = "1" ]; then
		UPSTREAM_PRIMARY="$(printf '%s' "${UPSTREAM_PRIMARY}" | sed 's:/*$::')"
		return 0
	fi

	if ! (exec </dev/tty >/dev/tty) 2>/dev/null; then
		log "No interactive TTY and UPSTREAM_PRIMARY not set; configuring standalone local-only mode."
		return 0
	fi

	while :; do
		_raw=""
		printf '[bsb-mirror] Enter upstream server URL (e.g. https://your-upstream.example.com),\n' >/dev/tty
		printf '             or press Enter for standalone local-only mode (no remote connection): ' >/dev/tty
		IFS= read -r _raw </dev/tty || _raw=""
		_raw="$(printf '%s' "${_raw}" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//;s:/*$::')"
		if [ -z "${_raw}" ]; then
			log "No upstream configured; using standalone local-only mode."
			UPSTREAM_PRIMARY=""
			return 0
		fi
		case "${_raw}" in
			http://* | https://*)
				UPSTREAM_PRIMARY="${_raw}"
				log "Configured user-supplied upstream: ${UPSTREAM_PRIMARY}"
				return 0
				;;
			*)
				warn "Upstream URL must start with http:// or https:// (or leave empty)."
				;;
		esac
	done
}

read_config_value() {
	{ grep -E "^$1=" "$2" 2>/dev/null || true; } | tail -n 1 | cut -d= -f2- | tr -d '\r' | sed 's/^"//;s/"$//'
}

has_config_key() {
	grep -qE "^$1=" "${CONFIG_FILE}" 2>/dev/null
}

# Replace KEY=... in config.env (or append it), keeping mode 600.
set_config_value() {
	_tmpcfg="${CONFIG_FILE}.tmp"
	awk -v key="$1" -v val="$2" '
		BEGIN { done = 0 }
		index($0, key "=") == 1 { if (!done) { print key "=" val; done = 1 } next }
		{ print }
		END { if (!done) print key "=" val }
	' "${CONFIG_FILE}" >"${_tmpcfg}"
	chmod 600 "${_tmpcfg}"
	mv -f "${_tmpcfg}" "${CONFIG_FILE}"
}

update_existing_config() {
	log "Preserving existing ${CONFIG_FILE}"
	_v="$(read_config_value HOST "${CONFIG_FILE}")"
	[ -n "${_v}" ] && HOST="${_v}"
	_v="$(read_config_value PORT "${CONFIG_FILE}")"
	[ -n "${_v}" ] && PORT="${_v}"
	_v="$(read_config_value DATA_DIR "${CONFIG_FILE}")"
	[ -n "${_v}" ] && DATA_DIR="${_v}"
	if has_config_key UPSTREAM_PRIMARY; then
		UPSTREAM_PRIMARY="$(read_config_value UPSTREAM_PRIMARY "${CONFIG_FILE}" | sed 's:/*$::')"
	fi
	_v="$(read_config_value SYNC_MODE "${CONFIG_FILE}")"
	[ -n "${_v}" ] && SYNC_MODE="${_v}"
	_v="$(read_config_value SYNC_DUMP_URL "${CONFIG_FILE}")"
	[ -n "${_v}" ] && SYNC_DUMP_URL="${_v}"
	_v="$(read_config_value SYNC_RATE_PER_SEC "${CONFIG_FILE}")"
	[ -n "${_v}" ] && SYNC_RATE_PER_SEC="${_v}"

	# Node may have moved (apk upgrade, new portable build): re-detected on every run.
	set_config_value NODE_BIN "${NODE_BIN}"
	set_config_value NODE_SQLITE_FLAG "${NODE_SQLITE_FLAG}"

	# Re-tier the heap unless the user set their own value (160 was the old fixed default).
	_v="$(read_config_value NODE_OPTIONS "${CONFIG_FILE}")"
	if [ -z "${_v}" ] || [ "${_v}" = "--max-old-space-size=160" ]; then
		set_config_value NODE_OPTIONS "${NODE_OPTIONS_AUTO}"
		log "NODE_OPTIONS set to ${NODE_OPTIONS_AUTO} for ${MEM_LIMIT_MB:-unknown} MiB"
	elif [ "${_v}" != "${NODE_OPTIONS_AUTO}" ]; then
		log "Keeping custom NODE_OPTIONS=${_v} (auto tier would be ${NODE_OPTIONS_AUTO})"
	fi
	has_config_key LOG_LEVEL || set_config_value LOG_LEVEL "${LOG_LEVEL}"
	LOG_LEVEL="$(read_config_value LOG_LEVEL "${CONFIG_FILE}")"
}

write_config() {
	if [ -f "${CONFIG_FILE}" ]; then
		update_existing_config
		return 0
	fi

	if [ -z "${SYNC_MODE}" ]; then
		if [ -n "${SYNC_DUMP_URL}" ]; then
			SYNC_MODE="dump"
		else
			SYNC_MODE="on-demand"
		fi
	fi

	_sync_enabled="false"
	if [ "${SYNC_MODE}" = "dump" ] || [ "${SYNC_MODE}" = "once" ]; then
		_sync_enabled="true"
	fi

	log "Creating ${CONFIG_FILE}..."
	umask 077
	cat >"${CONFIG_FILE}" <<EOF
NODE_BIN=${NODE_BIN}
NODE_SQLITE_FLAG=${NODE_SQLITE_FLAG}
NODE_OPTIONS=${NODE_OPTIONS_AUTO}
HOST=${HOST}
PORT=${PORT}
DATA_DIR=${DATA_DIR}
LOG_LEVEL=${LOG_LEVEL}
UPSTREAM_PRIMARY=${UPSTREAM_PRIMARY}
UPSTREAM_TIMEOUT_MS=5000
SERVE_STRATEGY=local-first
CACHE_TTL_SEC=300
KV_TTL_SEC=300
KV_MAX_ENTRIES=5000
KV_MAX_ENTRIES_CONTENT_LABELS=50000
SURVIVAL_WRITES=${SURVIVAL_WRITES}
SYNC_MODE=${SYNC_MODE}
SYNC_DUMP_URL=${SYNC_DUMP_URL}
SYNC_ENABLED=${_sync_enabled}
SYNC_RATE_PER_SEC=${SYNC_RATE_PER_SEC}
SYNC_CONCURRENCY=${SYNC_CONCURRENCY}
SYNC_INTERVAL_HOURS=${SYNC_INTERVAL_HOURS}
SYNC_SUPPLEMENTARY=${SYNC_SUPPLEMENTARY}
MIN_FREE_DISK_MB=512
# SQLite tuning (defaults suit 256 MB+ hosts):
# SQLITE_CACHE_SIZE_KB=8000
# SQLITE_SYNCHRONOUS=NORMAL
# SQLITE_WAL_AUTOCHECKPOINT=500
# SQLITE_BUSY_TIMEOUT_MS=5000
EOF
	umask 022
	chmod 600 "${CONFIG_FILE}"
}

# ---------------------------------------------------------------- runtime scripts

write_runtime_scripts() {
	# run.sh: the one entry point every init system starts.
	cat >"${RUN_BIN}.tmp" <<'EOF'
#!/bin/sh
INSTALL_DIR="$(cd "$(dirname "$0")" && pwd)"
set -a
. "${INSTALL_DIR}/config.env"
set +a
echo "$$" >"${INSTALL_DIR}/server.pid"
# At LOG_LEVEL=error only stderr (errors, crashes) is kept.
case "${LOG_LEVEL:-error}" in
	error | silent) exec >/dev/null ;;
esac
# node:sqlite prints an ExperimentalWarning on every start; keep the error log for real errors.
if [ -n "${NODE_SQLITE_FLAG:-}" ]; then
	exec "${NODE_BIN}" --disable-warning=ExperimentalWarning "${NODE_SQLITE_FLAG}" "${INSTALL_DIR}/app/server.mjs"
fi
exec "${NODE_BIN}" --disable-warning=ExperimentalWarning "${INSTALL_DIR}/app/server.mjs"
EOF
	chmod 755 "${RUN_BIN}.tmp"
	mv -f "${RUN_BIN}.tmp" "${RUN_BIN}"

	# supervisor.sh: watchdog for hosts without systemd/OpenRC (containers).
	cat >"${SUPERVISOR_BIN}.tmp" <<'EOF'
#!/bin/sh
INSTALL_DIR="$(cd "$(dirname "$0")" && pwd)"
LOG_FILE="${INSTALL_DIR}/logs/bsb-mirror.log"
PID_FILE="${INSTALL_DIR}/server.pid"
SUP_PID_FILE="${INSTALL_DIR}/supervisor.pid"

mkdir -p "${INSTALL_DIR}/logs"
echo "$$" >"${SUP_PID_FILE}"

STOP_REQUESTED=0
CHILD_PID=""

cleanup() {
	STOP_REQUESTED=1
	if [ -n "${CHILD_PID}" ] && kill -0 "${CHILD_PID}" 2>/dev/null; then
		kill -TERM "${CHILD_PID}" 2>/dev/null || true
		wait "${CHILD_PID}" 2>/dev/null || true
	fi
	rm -f "${PID_FILE}" "${SUP_PID_FILE}"
	exit 0
}

trap cleanup TERM INT

rotate_log() {
	if [ -f "${LOG_FILE}" ] && [ "$(wc -c <"${LOG_FILE}" 2>/dev/null || echo 0)" -gt 5242880 ]; then
		mv -f "${LOG_FILE}" "${LOG_FILE}.old"
	fi
}

while [ "${STOP_REQUESTED}" -eq 0 ]; do
	rotate_log
	printf '[%s] Starting bsb-mirror server...\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >>"${LOG_FILE}"
	"${INSTALL_DIR}/run.sh" >>"${LOG_FILE}" 2>&1 &
	CHILD_PID="$!"
	wait "${CHILD_PID}" || true
	rm -f "${PID_FILE}"
	[ "${STOP_REQUESTED}" -eq 1 ] && break
	printf '[%s] Server exited unexpectedly; restarting in 3s...\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >>"${LOG_FILE}"
	sleep 3
done
EOF
	chmod 755 "${SUPERVISOR_BIN}.tmp"
	mv -f "${SUPERVISOR_BIN}.tmp" "${SUPERVISOR_BIN}"

	write_ctl
}

write_ctl() {
	cat >"${CTL_BIN}.tmp" <<'EOF'
#!/bin/sh
set -eu

INSTALL_DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
CONFIG_FILE="${INSTALL_DIR}/config.env"
LOG_FILE="${INSTALL_DIR}/logs/bsb-mirror.log"
PID_FILE="${INSTALL_DIR}/server.pid"
SUP_PID_FILE="${INSTALL_DIR}/supervisor.pid"
SERVICE_NAME="bsb-mirror"

set -a
. "${CONFIG_FILE}"
set +a

# Same commands on every distro: systemd, OpenRC, or the built-in watchdog.
service_mode() {
	if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1 &&
		[ -f "/etc/systemd/system/${SERVICE_NAME}.service" ]; then
		echo systemd
	elif command -v rc-service >/dev/null 2>&1 && [ -d /run/openrc ] &&
		[ -f "/etc/init.d/${SERVICE_NAME}" ]; then
		echo openrc
	else
		echo watchdog
	fi
}
MODE="$(service_mode)"

run_node() {
	if [ -n "${NODE_SQLITE_FLAG:-}" ]; then
		"${NODE_BIN}" "${NODE_SQLITE_FLAG}" "$@"
	else
		"${NODE_BIN}" "$@"
	fi
}

pid_alive() {
	[ -f "$1" ] || return 1
	_pid="$(cat "$1" 2>/dev/null || true)"
	[ -n "${_pid}" ] && kill -0 "${_pid}" 2>/dev/null
}

cmd_start() {
	case "${MODE}" in
		systemd) systemctl start "${SERVICE_NAME}" ;;
		openrc) rc-service "${SERVICE_NAME}" start ;;
		*)
			if pid_alive "${SUP_PID_FILE}" || pid_alive "${PID_FILE}"; then
				echo "bsb-mirror is already running."
				return 0
			fi
			nohup "${INSTALL_DIR}/supervisor.sh" </dev/null >/dev/null 2>&1 &
			sleep 1
			echo "bsb-mirror started (watchdog mode)."
			;;
	esac
}

cmd_stop() {
	case "${MODE}" in
		systemd) systemctl stop "${SERVICE_NAME}" || true ;;
		openrc) rc-service "${SERVICE_NAME}" stop || true ;;
		*)
			if pid_alive "${SUP_PID_FILE}"; then
				_spid="$(cat "${SUP_PID_FILE}")"
				kill -TERM "${_spid}" 2>/dev/null || true
				for _ in 1 2 3 4 5; do
					kill -0 "${_spid}" 2>/dev/null || break
					sleep 1
				done
				kill -KILL "${_spid}" 2>/dev/null || true
			fi
			if pid_alive "${PID_FILE}"; then
				kill -TERM "$(cat "${PID_FILE}")" 2>/dev/null || true
			fi
			rm -f "${SUP_PID_FILE}" "${PID_FILE}"
			echo "bsb-mirror stopped."
			;;
	esac
}

cmd_restart() {
	case "${MODE}" in
		systemd) systemctl restart "${SERVICE_NAME}" ;;
		openrc) rc-service "${SERVICE_NAME}" restart ;;
		*)
			cmd_stop
			cmd_start
			;;
	esac
}

cmd_status() {
	echo "Init: ${MODE}"
	case "${MODE}" in
		systemd) systemctl --no-pager status "${SERVICE_NAME}" || true ;;
		openrc) rc-service "${SERVICE_NAME}" status || true ;;
	esac
	if pid_alive "${PID_FILE}"; then
		_pid="$(cat "${PID_FILE}")"
		_rss="$(awk '/^VmRSS:/ {printf "%d", $2/1024}' "/proc/${_pid}/status" 2>/dev/null || echo "?")"
		echo "Status: RUNNING (PID ${_pid}, RSS ${_rss} MiB, ${NODE_OPTIONS:-no heap cap})"
	else
		echo "Status: STOPPED"
	fi

	_db="${DATA_DIR}/bsb-mirror.sqlite"
	if [ -f "${_db}" ]; then
		echo "SQLite DB: $(du -h "${_db}" | cut -f1) (${_db})"
	fi

	echo "--- Live /mirror endpoint ---"
	if command -v curl >/dev/null 2>&1; then
		curl -fsS -m 3 "http://127.0.0.1:${PORT}/mirror" || echo "(not reachable)"
		echo ""
	else
		run_node -e "
			fetch('http://127.0.0.1:${PORT}/mirror')
				.then(async r => console.log(await r.text()))
				.catch(() => console.log('(not reachable)'));
		"
	fi
}

cmd_logs() {
	if [ "${MODE}" = systemd ]; then
		journalctl -u "${SERVICE_NAME}" -n 100 -f
	else
		touch "${LOG_FILE}"
		tail -n 100 -f "${LOG_FILE}"
	fi
}

cmd_update() {
	_url="${REPO_RAW_BASE:-https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main}/vps/install.sh"
	_tmp="$(mktemp /tmp/bsb-mirror-install.XXXXXX)"
	trap 'rm -f "${_tmp}"' EXIT

	echo "Downloading latest installer from ${_url}..."
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL "${_url}" -o "${_tmp}"
	elif command -v wget >/dev/null 2>&1; then
		wget -qO "${_tmp}" "${_url}"
	else
		run_node -e "
			import('node:fs').then(async fs => {
				const res = await fetch(process.argv[1]);
				if (!res.ok) throw new Error('HTTP ' + res.status);
				fs.writeFileSync(process.argv[2], Buffer.from(await res.arrayBuffer()));
			}).catch(e => { console.error(e); process.exit(1); });
		" "${_url}" "${_tmp}"
	fi

	if [ ! -s "${_tmp}" ]; then
		echo "Error: downloaded installer is empty." >&2
		return 1
	fi
	# Older installers were bash scripts; check and run with the shell they declare.
	_shell=sh
	head -n 1 "${_tmp}" | grep -q bash && _shell=bash
	if ! "${_shell}" -n "${_tmp}"; then
		echo "Error: downloaded installer failed syntax check." >&2
		return 1
	fi
	INSTALL_DIR="${INSTALL_DIR}" NON_INTERACTIVE=1 "${_shell}" "${_tmp}"
}

cmd_uninstall() {
	cmd_stop
	case "${MODE}" in
		systemd)
			systemctl disable "${SERVICE_NAME}" || true
			rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
			systemctl daemon-reload
			;;
		openrc)
			rc-update del "${SERVICE_NAME}" default >/dev/null 2>&1 || true
			rm -f "/etc/init.d/${SERVICE_NAME}"
			;;
	esac
	rm -f /usr/local/bin/bsb-mirrorctl
	echo "Service stopped and removed. Data preserved in ${INSTALL_DIR}."
	echo "To wipe everything: rm -rf ${INSTALL_DIR}"
}

_cmd="${1:-status}"
[ "$#" -gt 0 ] && shift
case "${_cmd}" in
	start) cmd_start ;;
	stop) cmd_stop ;;
	restart) cmd_restart ;;
	status) cmd_status ;;
	logs) cmd_logs ;;
	sync) run_node "${INSTALL_DIR}/app/sync.mjs" --once "$@" ;;
	import)
		if [ -z "${1:-}" ]; then
			echo "Usage: bsb-mirrorctl import <dir-or-database.zip>" >&2
			exit 1
		fi
		run_node "${INSTALL_DIR}/app/import-csv.mjs" "$1"
		;;
	update) cmd_update ;;
	uninstall) cmd_uninstall ;;
	*)
		echo "Usage: bsb-mirrorctl {start|stop|restart|status|logs|sync|import <path>|update|uninstall}"
		exit 1
		;;
esac
EOF
	chmod 755 "${CTL_BIN}.tmp"
	mv -f "${CTL_BIN}.tmp" "${CTL_BIN}"

	if [ -w /usr/local/bin ]; then
		ln -sf "${CTL_BIN}" /usr/local/bin/bsb-mirrorctl
	fi
}

# ---------------------------------------------------------------- services

stop_watchdog_if_running() {
	if [ -f "${INSTALL_DIR}/supervisor.pid" ]; then
		_spid="$(cat "${INSTALL_DIR}/supervisor.pid" 2>/dev/null || true)"
		if [ -n "${_spid}" ] && kill -0 "${_spid}" 2>/dev/null; then
			log "Stopping previous watchdog (PID ${_spid})..."
			kill -TERM "${_spid}" 2>/dev/null || true
			sleep 2
		fi
		rm -f "${INSTALL_DIR}/supervisor.pid"
	fi
}

configure_systemd() {
	log "Configuring systemd service ${SERVICE_NAME}.service (MemoryMax=${MEMORY_MAX_MB}M)..."
	cat >"/etc/systemd/system/${SERVICE_NAME}.service" <<EOF
[Unit]
Description=BilibiliSponsorBlock Standalone VPS Mirror
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${INSTALL_DIR}
ExecStart=${RUN_BIN}
Restart=always
RestartSec=5
MemoryMax=${MEMORY_MAX_MB}M
StandardOutput=journal
StandardError=journal
LogRateLimitIntervalSec=30s
LogRateLimitBurst=200

[Install]
WantedBy=multi-user.target
EOF
	systemctl daemon-reload
	systemctl enable "${SERVICE_NAME}" >/dev/null 2>&1 || true
}

configure_openrc() {
	log "Configuring OpenRC service /etc/init.d/${SERVICE_NAME} (supervise-daemon)..."
	cat >"/etc/init.d/${SERVICE_NAME}" <<EOF
#!/sbin/openrc-run
description="BilibiliSponsorBlock Standalone VPS Mirror"

supervisor=supervise-daemon
command="${RUN_BIN}"
directory="${INSTALL_DIR}"
pidfile="/run/\${RC_SVCNAME}.pid"
respawn_delay=5
respawn_max=0
output_log="${LOG_DIR}/bsb-mirror.log"
error_log="${LOG_DIR}/bsb-mirror.log"

depend() {
	need net
	after firewall
}

start_pre() {
	checkpath -d -m 0755 "${LOG_DIR}"
	# supervise-daemon does not rotate; keep at most 5 MiB + one old file.
	if [ -f "${LOG_DIR}/bsb-mirror.log" ] &&
		[ "\$(wc -c <"${LOG_DIR}/bsb-mirror.log")" -gt 5242880 ]; then
		mv -f "${LOG_DIR}/bsb-mirror.log" "${LOG_DIR}/bsb-mirror.log.old"
	fi
}
EOF
	chmod 755 "/etc/init.d/${SERVICE_NAME}"
	rc-update add "${SERVICE_NAME}" default >/dev/null 2>&1 || true
}

configure_service() {
	case "${INIT_SYSTEM}" in
		systemd)
			stop_watchdog_if_running
			configure_systemd
			;;
		openrc)
			stop_watchdog_if_running
			configure_openrc
			;;
		*) log "No systemd/OpenRC available; using the built-in watchdog (${SUPERVISOR_BIN})." ;;
	esac
}

start_and_verify() {
	log "Starting bsb-mirror service..."
	"${CTL_BIN}" restart

	_ready=0
	_i=0
	while [ "${_i}" -lt 15 ]; do
		if http_get_text "http://127.0.0.1:${PORT}/api/ready" >/dev/null 2>&1; then
			_ready=1
			break
		fi
		_i=$((_i + 1))
		sleep 1
	done

	if [ "${_ready}" -ne 1 ]; then
		warn "Service did not respond on http://127.0.0.1:${PORT}/api/ready within 15s."
		warn "Check logs with: bsb-mirrorctl logs"
		return 1
	fi

	log "Health check passed: http://127.0.0.1:${PORT}/api/ready"
	_uptime="$(http_get_text "http://127.0.0.1:${PORT}/api/status/uptime" 2>/dev/null || true)"
	if printf '%s' "${_uptime}" | grep -Eq '^[0-9]+(\.[0-9]+)?$'; then
		log "Health check passed: http://127.0.0.1:${PORT}/api/status/uptime (${_uptime}s)"
	else
		warn "Unexpected /api/status/uptime response: '${_uptime}'"
	fi
	http_get_text "http://127.0.0.1:${PORT}/mirror" || true
	printf '\n'
}

print_summary() {
	_mode="${SYNC_MODE:-on-demand}"
	if [ -n "${SYNC_DUMP_URL}" ] && [ "${_mode}" = "dump" ]; then
		_note="Periodic single-file dump sync enabled from ${SYNC_DUMP_URL} (conditional 304 every ${SYNC_INTERVAL_HOURS}h)."
	elif [ -n "${UPSTREAM_PRIMARY}" ] && [ "${_mode}" = "once" ]; then
		_note="One-time prefix seed enabled against ${UPSTREAM_PRIMARY} (runs once at ${SYNC_RATE_PER_SEC} req/s, no periodic full scan)."
	elif [ -n "${UPSTREAM_PRIMARY}" ]; then
		_note="Serving upstream (${UPSTREAM_PRIMARY}) via on-demand read-through + SQLite SWR cache (SYNC_MODE=${_mode}, zero periodic 65,536-prefix scanning)."
	else
		_note="Running in standalone local-only mode (no remote upstream configured). To add an upstream later, edit UPSTREAM_PRIMARY in ${CONFIG_FILE} and run 'bsb-mirrorctl restart'."
	fi
	case "${HOST}" in
		*:*) _listen="http://[${HOST}]:${PORT}" ;;
		*) _listen="http://${HOST}:${PORT}" ;;
	esac

	cat <<EOF

========================================================================
BSB Standalone VPS Mirror installed successfully!
========================================================================
Install Dir:  ${INSTALL_DIR}
Listen Addr:  ${_listen}
Init System:  ${INIT_SYSTEM}
Log Level:    ${LOG_LEVEL}
SQLite Data:  ${DATA_DIR}/bsb-mirror.sqlite
Config File:  ${CONFIG_FILE}
Control CLI:  bsb-mirrorctl {start|stop|restart|status|logs|sync|import <path>|update|uninstall}

Next Steps:
1. Expose port ${PORT} via HTTPS:
   - Caddy (auto TLS):
       your-vps-domain.example.com {
           reverse_proxy 127.0.0.1:${PORT}
       }
   - Nginx: standard proxy_pass http://127.0.0.1:${PORT}; (no custom /api/status/uptime override needed).
2. (Optional) If using the EdgeOne Makers edge proxy (e.g. bsb.nkbe.top or your own domain):
   Set Environment Variables in EdgeOne:
     BSB_VPS_ORIGIN = https://your-vps-domain.example.com
     BSB_PRIMARY_ORIGIN = https://your-upstream.example.com  (optional)
3. ${_note}
   To seed offline from a database.zip or CSV folder:
     bsb-mirrorctl import /path/to/database.zip
========================================================================
EOF
}

main() {
	check_system
	ensure_node
	install_app_files
	prompt_upstream
	write_config
	write_runtime_scripts
	configure_service
	start_and_verify
	print_summary
}

main "$@"
