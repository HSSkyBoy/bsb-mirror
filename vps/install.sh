#!/usr/bin/env bash
set -euo pipefail

INSTALL_DIR="${INSTALL_DIR:-/opt/bsb-mirror}"
PORT="${PORT:-9876}"
HOST="${HOST:-0.0.0.0}"
UPSTREAM_PRIMARY="${UPSTREAM_PRIMARY:-}"
NON_INTERACTIVE="${NON_INTERACTIVE:-0}"
SYNC_MODE="${SYNC_MODE:-}"
SYNC_DUMP_URL="${SYNC_DUMP_URL:-}"
SYNC_RATE_PER_SEC="${SYNC_RATE_PER_SEC:-2}"
SYNC_CONCURRENCY="${SYNC_CONCURRENCY:-1}"
SYNC_INTERVAL_HOURS="${SYNC_INTERVAL_HOURS:-24}"
SYNC_SUPPLEMENTARY="${SYNC_SUPPLEMENTARY:-false}"
SURVIVAL_WRITES="${SURVIVAL_WRITES:-true}"
NODE_VERSION="${NODE_VERSION:-22.14.0}"
NODE_MIRROR="${NODE_MIRROR:-https://nodejs.org/dist}"
REPO_RAW_BASE="${REPO_RAW_BASE:-https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main}"
FORCE="${FORCE:-0}"

APP_DIR="${INSTALL_DIR}/app"
DATA_DIR="${INSTALL_DIR}/data"
LOG_DIR="${INSTALL_DIR}/logs"
RUNTIME_DIR="${INSTALL_DIR}/runtime"
CONFIG_FILE="${INSTALL_DIR}/config.env"
CTL_BIN="${INSTALL_DIR}/bsb-mirrorctl"
SUPERVISOR_BIN="${INSTALL_DIR}/supervisor.sh"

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

download_file() {
	local url="$1"
	local dest="$2"
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL "$url" -o "$dest"
		return 0
	elif command -v wget >/dev/null 2>&1; then
		wget -qO "$dest" "$url"
		return 0
	elif command -v node >/dev/null 2>&1; then
		node -e "
			import('node:fs').then(async fs => {
				const res = await fetch(process.argv[1]);
				if (!res.ok) throw new Error('HTTP ' + res.status);
				const buf = Buffer.from(await res.arrayBuffer());
				fs.writeFileSync(process.argv[2], buf);
			}).catch(e => { console.error(e); process.exit(1); });
		" "$url" "$dest"
		return 0
	fi
	die "Neither curl, wget, nor node is available to download $url"
}

http_get_text() {
	local url="$1"
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -m 3 "$url"
		return $?
	elif command -v wget >/dev/null 2>&1; then
		wget -qO- -T 3 "$url"
		return $?
	else
		"${NODE_BIN}" -e "
			fetch(process.argv[1], { signal: AbortSignal.timeout(3000) })
				.then(async r => { if (!r.ok) process.exit(1); process.stdout.write(await r.text()); })
				.catch(() => process.exit(1));
		" "$url"
		return $?
	fi
}

has_systemd() {
	[ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1
}

can_use_systemd() {
	has_systemd && [ "$(id -u)" -eq 0 ] && [ -w /etc/systemd/system ]
}

check_system() {
	local os_name="unknown"
	if [ -f /etc/os-release ]; then
		os_name="$(. /etc/os-release && printf '%s' "${PRETTY_NAME:-$ID}")"
	fi
	local arch
	arch="$(uname -m)"

	local mem_total_mb="unknown"
	local mem_avail_mb="unknown"
	if [ -r /proc/meminfo ]; then
		mem_total_mb="$(awk '/MemTotal:/ {printf "%.0f", $2/1024}' /proc/meminfo)"
		mem_avail_mb="$(awk '/MemAvailable:/ {printf "%.0f", $2/1024}' /proc/meminfo)"
	fi

	mkdir -p "${INSTALL_DIR}"
	local disk_free_mb
	disk_free_mb="$(df -Pk "${INSTALL_DIR}" | awk 'NR==2 {print int($4/1024)}')"
	local init_mode="no-systemd/container"
	if can_use_systemd; then
		init_mode="systemd"
	fi

	log "System Diagnostics:"
	log "  OS:        ${os_name} (${arch})"
	log "  Memory:    ${mem_avail_mb} MiB available / ${mem_total_mb} MiB total"
	log "  Disk Free: ${disk_free_mb} MiB at ${INSTALL_DIR}"
	log "  Init:      ${init_mode}"

	if [ "${disk_free_mb}" -lt 256 ] && [ "${FORCE}" != "1" ]; then
		die "Free disk space (${disk_free_mb} MiB) is below 256 MiB. Set FORCE=1 to override."
	elif [ "${disk_free_mb}" -lt 1024 ]; then
		warn "Free disk space is tight (${disk_free_mb} MiB); MIN_FREE_DISK_MB=512 guard will pause sync before filling disk."
	fi
}

test_node_sqlite() {
	local bin="$1"
	if "${bin}" --no-warnings -e "import('node:sqlite').then(() => process.exit(0)).catch(() => process.exit(1))" >/dev/null 2>&1; then
		NODE_SQLITE_FLAG=""
		return 0
	fi
	if "${bin}" --experimental-sqlite --no-warnings -e "import('node:sqlite').then(() => process.exit(0)).catch(() => process.exit(1))" >/dev/null 2>&1; then
		NODE_SQLITE_FLAG="--experimental-sqlite"
		return 0
	fi
	return 1
}

ensure_node() {
	NODE_BIN=""
	NODE_SQLITE_FLAG=""

	if command -v node >/dev/null 2>&1; then
		local sys_node
		sys_node="$(command -v node)"
		if test_node_sqlite "${sys_node}"; then
			NODE_BIN="${sys_node}"
			log "Using existing Node.js ($(${NODE_BIN} -v)) with node:sqlite ${NODE_SQLITE_FLAG:-built-in}"
			return 0
		fi
		warn "Existing Node.js ($(${sys_node} -v)) does not support node:sqlite; installing portable Node v${NODE_VERSION}."
	fi

	if [ -x "${RUNTIME_DIR}/node/bin/node" ] && test_node_sqlite "${RUNTIME_DIR}/node/bin/node"; then
		NODE_BIN="${RUNTIME_DIR}/node/bin/node"
		log "Using portable Node.js ($(${NODE_BIN} -v)) in ${RUNTIME_DIR}/node"
		return 0
	fi

	local raw_arch
	raw_arch="$(uname -m)"
	local node_arch
	case "${raw_arch}" in
		x86_64|amd64) node_arch="x64" ;;
		aarch64|arm64) node_arch="arm64" ;;
		*) die "Unsupported CPU architecture: ${raw_arch}" ;;
	esac

	local tarball="node-v${NODE_VERSION}-linux-${node_arch}.tar.gz"
	local url="${NODE_MIRROR}/v${NODE_VERSION}/${tarball}"
	local tmp_tgz="/tmp/${tarball}"

	log "Downloading portable Node.js v${NODE_VERSION} (${node_arch}) from ${url}..."
	download_file "${url}" "${tmp_tgz}"

	rm -rf "${RUNTIME_DIR}/node"
	mkdir -p "${RUNTIME_DIR}/node"
	tar -xzf "${tmp_tgz}" -C "${RUNTIME_DIR}/node" --strip-components=1
	rm -f "${tmp_tgz}"

	NODE_BIN="${RUNTIME_DIR}/node/bin/node"
	test_node_sqlite "${NODE_BIN}" || die "Downloaded Node.js failed node:sqlite verification"
	log "Installed portable Node.js ($(${NODE_BIN} -v)) with zero apt bloat."
}

install_app_files() {
	mkdir -p "${APP_DIR}" "${DATA_DIR}" "${LOG_DIR}"

	local script_dir=""
	if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
		script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
	fi

	local files=("db.mjs" "sync.mjs" "import-csv.mjs" "server.mjs")
	if [ -n "${script_dir}" ] && [ -f "${script_dir}/server.mjs" ] && [ -f "${script_dir}/db.mjs" ]; then
		log "Copying VPS mirror modules from local directory ${script_dir}..."
		for f in "${files[@]}"; do
			cp -f "${script_dir}/${f}" "${APP_DIR}/${f}"
		done
	elif [ -f "$(pwd)/vps/server.mjs" ] && [ -f "$(pwd)/vps/db.mjs" ]; then
		log "Copying VPS mirror modules from $(pwd)/vps..."
		for f in "${files[@]}"; do
			cp -f "$(pwd)/vps/${f}" "${APP_DIR}/${f}"
		done
	else
		log "Downloading VPS mirror modules from ${REPO_RAW_BASE}/vps/..."
		for f in "${files[@]}"; do
			download_file "${REPO_RAW_BASE}/vps/${f}" "${APP_DIR}/${f}"
		done
	fi
}

prompt_upstream() {
	if [ -f "${CONFIG_FILE}" ] || [ -n "${UPSTREAM_PRIMARY}" ] || [ "${NON_INTERACTIVE}" = "1" ]; then
		UPSTREAM_PRIMARY="${UPSTREAM_PRIMARY%/}"
		return 0
	fi

	if ! (exec </dev/tty >/dev/tty) 2>/dev/null; then
		log "No interactive TTY and UPSTREAM_PRIMARY not set; configuring standalone local-only mode."
		return 0
	fi

	while true; do
		local raw=""
		printf '[bsb-mirror] Enter upstream server URL (e.g. https://your-upstream.example.com),\n' >/dev/tty
		printf '             or press Enter for standalone local-only mode (no remote connection): ' >/dev/tty
		IFS= read -r raw < /dev/tty || raw=""
		# Trim whitespace and trailing slashes
		raw="$(printf '%s' "${raw}" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//;s:/*$::')"
		if [ -z "${raw}" ]; then
			log "No upstream configured; using standalone local-only mode."
			UPSTREAM_PRIMARY=""
			return 0
		fi
		case "${raw}" in
			http://*|https://*)
				UPSTREAM_PRIMARY="${raw}"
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
	local key="$1"
	local file="$2"
	{ grep -E "^${key}=" "${file}" 2>/dev/null || true; } | tail -n 1 | cut -d= -f2- | tr -d '\r' | sed 's/^"//;s/"$//'
}

write_config_if_missing() {
	if [ -f "${CONFIG_FILE}" ]; then
		log "Preserving existing ${CONFIG_FILE}"
		local cfg_val=""
		cfg_val="$(read_config_value "HOST" "${CONFIG_FILE}")"
		[ -n "${cfg_val}" ] && HOST="${cfg_val}"
		cfg_val="$(read_config_value "PORT" "${CONFIG_FILE}")"
		[ -n "${cfg_val}" ] && PORT="${cfg_val}"
		cfg_val="$(read_config_value "DATA_DIR" "${CONFIG_FILE}")"
		[ -n "${cfg_val}" ] && DATA_DIR="${cfg_val}"
		if grep -qE '^UPSTREAM_PRIMARY=' "${CONFIG_FILE}" 2>/dev/null; then
			cfg_val="$(read_config_value "UPSTREAM_PRIMARY" "${CONFIG_FILE}")"
			UPSTREAM_PRIMARY="${cfg_val%/}"
		fi
		cfg_val="$(read_config_value "SYNC_MODE" "${CONFIG_FILE}")"
		[ -n "${cfg_val}" ] && SYNC_MODE="${cfg_val}"
		cfg_val="$(read_config_value "SYNC_DUMP_URL" "${CONFIG_FILE}")"
		[ -n "${cfg_val}" ] && SYNC_DUMP_URL="${cfg_val}"
		cfg_val="$(read_config_value "SYNC_RATE_PER_SEC" "${CONFIG_FILE}")"
		[ -n "${cfg_val}" ] && SYNC_RATE_PER_SEC="${cfg_val}"
		return 0
	fi

	local effective_sync_mode="${SYNC_MODE}"
	if [ -z "${effective_sync_mode}" ]; then
		if [ -n "${SYNC_DUMP_URL}" ]; then
			effective_sync_mode="dump"
		else
			effective_sync_mode="on-demand"
		fi
	fi
	SYNC_MODE="${effective_sync_mode}"

	local sync_enabled="false"
	if [ "${effective_sync_mode}" = "dump" ] || [ "${effective_sync_mode}" = "once" ]; then
		sync_enabled="true"
	fi

	log "Creating ${CONFIG_FILE}..."
	cat > "${CONFIG_FILE}" <<EOF
NODE_BIN=${NODE_BIN}
NODE_SQLITE_FLAG=${NODE_SQLITE_FLAG}
NODE_OPTIONS=--max-old-space-size=160
HOST=${HOST}
PORT=${PORT}
DATA_DIR=${DATA_DIR}
UPSTREAM_PRIMARY=${UPSTREAM_PRIMARY}
UPSTREAM_TIMEOUT_MS=5000
SERVE_STRATEGY=local-first
CACHE_TTL_SEC=300
KV_TTL_SEC=300
KV_MAX_ENTRIES=5000
KV_MAX_ENTRIES_CONTENT_LABELS=50000
SURVIVAL_WRITES=${SURVIVAL_WRITES}
SYNC_MODE=${effective_sync_mode}
SYNC_DUMP_URL=${SYNC_DUMP_URL}
SYNC_ENABLED=${sync_enabled}
SYNC_RATE_PER_SEC=${SYNC_RATE_PER_SEC}
SYNC_CONCURRENCY=${SYNC_CONCURRENCY}
SYNC_INTERVAL_HOURS=${SYNC_INTERVAL_HOURS}
SYNC_SUPPLEMENTARY=${SYNC_SUPPLEMENTARY}
MIN_FREE_DISK_MB=512
EOF
	chmod 600 "${CONFIG_FILE}"
}

write_supervisor_and_ctl() {
	cat > "${SUPERVISOR_BIN}.tmp" <<'EOF'
#!/usr/bin/env bash
set -u

INSTALL_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONFIG_FILE="${INSTALL_DIR}/config.env"
LOG_FILE="${INSTALL_DIR}/logs/bsb-mirror.log"
PID_FILE="${INSTALL_DIR}/server.pid"
SUP_PID_FILE="${INSTALL_DIR}/supervisor.pid"

set -a
. "${CONFIG_FILE}"
set +a

mkdir -p "${INSTALL_DIR}/logs" "${DATA_DIR}"
echo "$$" > "${SUP_PID_FILE}"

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
	if [ -f "${LOG_FILE}" ]; then
		local size
		size="$(wc -c < "${LOG_FILE}" 2>/dev/null || echo 0)"
		if [ "${size}" -gt 5242880 ]; then
			mv -f "${LOG_FILE}" "${LOG_FILE}.old"
		fi
	fi
}

while [ "${STOP_REQUESTED}" -eq 0 ]; do
	rotate_log
	printf '[%s] Starting bsb-mirror server...\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >> "${LOG_FILE}"
	if [ -n "${NODE_SQLITE_FLAG:-}" ]; then
		"${NODE_BIN}" "${NODE_SQLITE_FLAG}" "${INSTALL_DIR}/app/server.mjs" >> "${LOG_FILE}" 2>&1 &
	else
		"${NODE_BIN}" "${INSTALL_DIR}/app/server.mjs" >> "${LOG_FILE}" 2>&1 &
	fi
	CHILD_PID="$!"
	echo "${CHILD_PID}" > "${PID_FILE}"
	wait "${CHILD_PID}" || true
	rm -f "${PID_FILE}"
	if [ "${STOP_REQUESTED}" -eq 1 ]; then
		break
	fi
	printf '[%s] Server exited unexpectedly; restarting in 3s...\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >> "${LOG_FILE}"
	sleep 3
done
EOF
	chmod +x "${SUPERVISOR_BIN}.tmp"
	mv -f "${SUPERVISOR_BIN}.tmp" "${SUPERVISOR_BIN}"

	cat > "${CTL_BIN}.tmp" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

INSTALL_DIR="$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
CONFIG_FILE="${INSTALL_DIR}/config.env"
LOG_FILE="${INSTALL_DIR}/logs/bsb-mirror.log"
PID_FILE="${INSTALL_DIR}/server.pid"
SUP_PID_FILE="${INSTALL_DIR}/supervisor.pid"
SERVICE_NAME="bsb-mirror"

set -a
. "${CONFIG_FILE}"
set +a

use_systemd() {
	[ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1 && [ -f "/etc/systemd/system/${SERVICE_NAME}.service" ]
}

run_node() {
	if [ -n "${NODE_SQLITE_FLAG:-}" ]; then
		"${NODE_BIN}" "${NODE_SQLITE_FLAG}" "$@"
	else
		"${NODE_BIN}" "$@"
	fi
}

is_running_pid() {
	local file="$1"
	[ -f "$file" ] || return 1
	local pid
	pid="$(cat "$file" 2>/dev/null || true)"
	[ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

cmd_start() {
	if use_systemd; then
		systemctl start "${SERVICE_NAME}"
		return
	fi
	if is_running_pid "${SUP_PID_FILE}" || is_running_pid "${PID_FILE}"; then
		echo "bsb-mirror is already running."
		return 0
	fi
	nohup "${INSTALL_DIR}/supervisor.sh" </dev/null >/dev/null 2>&1 &
	sleep 1
	echo "bsb-mirror started (container watchdog mode)."
}

cmd_stop() {
	if use_systemd; then
		systemctl stop "${SERVICE_NAME}" || true
		return
	fi
	if is_running_pid "${SUP_PID_FILE}"; then
		local spid
		spid="$(cat "${SUP_PID_FILE}")"
		kill -TERM "${spid}" 2>/dev/null || true
		for _ in 1 2 3 4 5; do
			kill -0 "${spid}" 2>/dev/null || break
			sleep 1
		done
		kill -KILL "${spid}" 2>/dev/null || true
	fi
	if is_running_pid "${PID_FILE}"; then
		local pid
		pid="$(cat "${PID_FILE}")"
		kill -TERM "${pid}" 2>/dev/null || true
	fi
	rm -f "${SUP_PID_FILE}" "${PID_FILE}"
	echo "bsb-mirror stopped."
}

cmd_restart() {
	if use_systemd; then
		systemctl restart "${SERVICE_NAME}"
		return
	fi
	cmd_stop
	cmd_start
}

cmd_status() {
	if use_systemd; then
		systemctl --no-pager status "${SERVICE_NAME}" || true
	else
		if is_running_pid "${PID_FILE}"; then
			local pid rss_kb
			pid="$(cat "${PID_FILE}")"
			rss_kb="$(ps -o rss= -p "${pid}" 2>/dev/null | tr -d ' ' || echo 0)"
			echo "Status: RUNNING (PID ${pid}, RSS $((rss_kb / 1024)) MiB)"
		else
			echo "Status: STOPPED"
		fi
	fi

	local db_file="${DATA_DIR}/bsb-mirror.sqlite"
	if [ -f "${db_file}" ]; then
		echo "SQLite DB: $(du -h "${db_file}" | cut -f1) (${db_file})"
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
	if use_systemd; then
		journalctl -u "${SERVICE_NAME}" -n 100 -f
	else
		touch "${LOG_FILE}"
		tail -n 100 -f "${LOG_FILE}"
	fi
}

cmd_sync() {
	shift || true
	run_node "${INSTALL_DIR}/app/sync.mjs" --once "$@"
}

cmd_import() {
	local target="${1:-}"
	if [ -z "${target}" ]; then
		echo "Usage: bsb-mirrorctl import <dir-or-database.zip>" >&2
		exit 1
	fi
	run_node "${INSTALL_DIR}/app/import-csv.mjs" "${target}"
}

cmd_update() {
	local update_url="${REPO_RAW_BASE:-https://raw.githubusercontent.com/HSSkyBoy/bsb-mirror/main}/vps/install.sh"
	local tmp_script
	tmp_script="$(mktemp /tmp/bsb-mirror-install.XXXXXX.sh)"
	trap 'rm -f "${tmp_script:-}"' EXIT

	echo "Downloading latest installer from ${update_url}..."
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL "${update_url}" -o "${tmp_script}"
	elif command -v wget >/dev/null 2>&1; then
		wget -qO "${tmp_script}" "${update_url}"
	else
		run_node -e "
			import('node:fs').then(async fs => {
				const res = await fetch(process.argv[1]);
				if (!res.ok) throw new Error('HTTP ' + res.status);
				fs.writeFileSync(process.argv[2], Buffer.from(await res.arrayBuffer()));
			}).catch(e => { console.error(e); process.exit(1); });
		" "${update_url}" "${tmp_script}"
	fi

	if [ ! -s "${tmp_script}" ]; then
		echo "Error: downloaded installer is empty." >&2
		rm -f "${tmp_script}"
		return 1
	fi
	if ! bash -n "${tmp_script}"; then
		echo "Error: downloaded installer failed syntax check." >&2
		rm -f "${tmp_script}"
		return 1
	fi

	INSTALL_DIR="${INSTALL_DIR}" NON_INTERACTIVE=1 bash "${tmp_script}"
	rm -f "${tmp_script}"
	trap - EXIT
}

cmd_uninstall() {
	cmd_stop
	if use_systemd && [ -f "/etc/systemd/system/${SERVICE_NAME}.service" ]; then
		systemctl disable "${SERVICE_NAME}" || true
		rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
		systemctl daemon-reload
	fi
	rm -f /usr/local/bin/bsb-mirrorctl
	echo "Service stopped and removed. Data preserved in ${INSTALL_DIR}."
	echo "To wipe everything: rm -rf ${INSTALL_DIR}"
}

case "${1:-status}" in
	start) cmd_start ;;
	stop) cmd_stop ;;
	restart) cmd_restart ;;
	status) cmd_status ;;
	logs) cmd_logs ;;
	sync) cmd_sync "$@" ;;
	import) shift; cmd_import "$@" ;;
	update) cmd_update ;;
	uninstall) cmd_uninstall ;;
	*)
		echo "Usage: bsb-mirrorctl {start|stop|restart|status|logs|sync|import <path>|update|uninstall}"
		exit 1
		;;
esac
EOF
	chmod +x "${CTL_BIN}.tmp"
	mv -f "${CTL_BIN}.tmp" "${CTL_BIN}"

	if [ -w /usr/local/bin ]; then
		ln -sf "${CTL_BIN}" /usr/local/bin/bsb-mirrorctl
	fi
}

configure_systemd_if_available() {
	if ! can_use_systemd; then
		return 0
	fi

	log "Configuring systemd service bsb-mirror.service..."
	local exec_cmd="${NODE_BIN} ${INSTALL_DIR}/app/server.mjs"
	if [ -n "${NODE_SQLITE_FLAG}" ]; then
		exec_cmd="${NODE_BIN} ${NODE_SQLITE_FLAG} ${INSTALL_DIR}/app/server.mjs"
	fi

	cat > /etc/systemd/system/bsb-mirror.service <<EOF
[Unit]
Description=BilibiliSponsorBlock Standalone VPS Mirror
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${INSTALL_DIR}
EnvironmentFile=${CONFIG_FILE}
ExecStart=${exec_cmd}
Restart=always
RestartSec=5
MemoryMax=384M
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF
	systemctl daemon-reload
	systemctl enable bsb-mirror >/dev/null 2>&1 || true
}

start_and_verify() {
	log "Starting bsb-mirror service..."
	"${CTL_BIN}" restart

	local ready=0
	for _ in $(seq 1 15); do
		if http_get_text "http://127.0.0.1:${PORT}/api/ready" >/dev/null 2>&1; then
			ready=1
			break
		fi
		sleep 1
	done

	if [ "${ready}" -ne 1 ]; then
		warn "Service did not respond on http://127.0.0.1:${PORT}/api/ready within 15s."
		warn "Check logs at ${LOG_DIR}/bsb-mirror.log"
		return 1
	fi

	log "Health check passed: http://127.0.0.1:${PORT}/api/ready"
	local uptime_val=""
	uptime_val="$(http_get_text "http://127.0.0.1:${PORT}/api/status/uptime" 2>/dev/null || true)"
	if printf '%s' "${uptime_val}" | grep -Eq '^[0-9]+(\.[0-9]+)?$'; then
		log "Health check passed: http://127.0.0.1:${PORT}/api/status/uptime (${uptime_val}s)"
	else
		warn "Unexpected /api/status/uptime response: '${uptime_val}'"
	fi
	http_get_text "http://127.0.0.1:${PORT}/mirror" || true
	printf '\n'
}

print_summary() {
	local sync_note
	local mode_display="${SYNC_MODE:-on-demand}"
	if [ -n "${SYNC_DUMP_URL}" ] && [ "${mode_display}" = "dump" ]; then
		sync_note="Periodic single-file dump sync enabled from ${SYNC_DUMP_URL} (conditional 304 every ${SYNC_INTERVAL_HOURS}h)."
	elif [ -n "${UPSTREAM_PRIMARY}" ] && [ "${mode_display}" = "once" ]; then
		sync_note="One-time prefix seed enabled against ${UPSTREAM_PRIMARY} (runs once at ${SYNC_RATE_PER_SEC} req/s, no periodic full scan)."
	elif [ -n "${UPSTREAM_PRIMARY}" ]; then
		sync_note="Serving upstream (${UPSTREAM_PRIMARY}) via on-demand read-through + SQLite SWR cache (SYNC_MODE=${mode_display}, zero periodic 65,536-prefix scanning)."
	else
		sync_note="Running in standalone local-only mode (no remote upstream configured). To add an upstream later, edit UPSTREAM_PRIMARY in ${CONFIG_FILE} and run 'bsb-mirrorctl restart'."
	fi

	cat <<EOF

========================================================================
BSB Standalone VPS Mirror installed successfully!
========================================================================
Install Dir:  ${INSTALL_DIR}
Listen Addr:  http://${HOST}:${PORT}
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
3. ${sync_note}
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
	write_config_if_missing
	write_supervisor_and_ctl
	configure_systemd_if_available
	start_and_verify
	print_summary
}

main "$@"
