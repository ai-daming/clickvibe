#!/bin/sh
# board-observe-daemon.sh — end-to-end real-browser board QA (issue #484).
#
# Builds the actual Web Console into the daemon embed dir, compiles the
# actual clickvibe-daemon from the current HEAD, and serves it on loopback
# with a disposable config and SQLite state file:
#
#   1. build console (pnpm, into apps/daemon/internal/webui/dist) + daemon
#   2. first daemon start: product migrations create the board tables, then
#      the daemon stops again
#   3. board-observe-seed.py populates the synthetic fixture (strict bounds)
#   4. counts snapshot (board_posts/board_reads/board_read_posts/board_quotes)
#   5. real Control account created with the CLI (`user reset-password`),
#      daemon restarted on 127.0.0.1:<free port>
#   6. counts snapshot immediately before the browser run
#   7. board-observe-real.mjs drives real Chromium through the actual login,
#      menu walk, replay interactions, 390px/theme passes (bounded by
#      `timeout`; the browser gets a fresh profile and its own watchdog)
#   8. daemon stopped; counts snapshot again — the four board tables must be
#      byte-identical to before the browser activity
#
# Bounds: the daemon runs under `timeout 12m`, the browser under
# `timeout 6m` plus its internal watchdog, and every readiness poll has a
# deadline. All child processes live in this script's process group; the
# EXIT trap terminates the daemon and any survivor. State is disposable
# (mktemp under /tmp, deleted unless KEEP_STATE=1). Credentials and
# evidence stay OUTSIDE the repository (default $HOME/.local/share/…);
# nothing generated ever enters Git. No network is touched: repos are
# configured disabled, and the QA base URL is loopback only.
#
# Usage: apps/web-console/qa/board-observe-daemon.sh
# Environment:
#   BOARD_QA_SKIP_BUILD=1   reuse the existing console dist + daemon build
#   BOARD_QA_OUT_DIR=DIR    evidence directory (default under ~/.local/share)
#   KEEP_STATE=1            keep the disposable SQLite state dir for debugging
#   BOARD_QA_TIMEOUT_MS=…   forwarded to board-observe-real.mjs (default 240000)

set -eu

QA_DIR=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$QA_DIR/../../.." && pwd)
STAMP=$(date +%Y%m%d-%H%M%S)
OUT=${BOARD_QA_OUT_DIR:-"$HOME/.local/share/clickvibe-qa/board-observe/$STAMP"}
mkdir -p "$OUT"

BIN="$OUT/clickvibe-daemon"
STATE=$(mktemp -d /tmp/cvqa-board.XXXXXX)
CONFIG="$STATE/config.json"
DB="$STATE/daemon.sqlite"
USERNAME="qa-observer"
# Disposable secrets for a loopback-only daemon that is destroyed with its
# state dir; kept in the OUTSIDE-REPO evidence dir for reproduction only.
PASSWORD=$(od -An -N18 -tx1 /dev/urandom | tr -d ' \n')
TOKEN=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')

log() { printf '[board-observe-qa] %s\n' "$*"; }
die() { printf '[board-observe-qa] FAIL: %s\n' "$*" >&2; exit 1; }

DAEMON_PID=
cleanup() {
	status=$?
	if [ -n "$DAEMON_PID" ]; then
		kill -TERM "$DAEMON_PID" 2>/dev/null || true
		wait "$DAEMON_PID" 2>/dev/null || true
	fi
	if [ "$KEEP_STATE" = "1" ]; then
		log "state kept: $STATE"
	else
		rm -rf "$STATE"
	fi
	exit "$status"
}
trap cleanup EXIT INT TERM

printf '%s\n' "$TOKEN" > "$OUT/control-token.txt"
printf 'username=%s\npassword=%s\n' "$USERNAME" "$PASSWORD" > "$OUT/credentials.txt"
chmod 600 "$OUT/control-token.txt" "$OUT/credentials.txt"

# --- 1. build ---------------------------------------------------------------
if [ "${BOARD_QA_SKIP_BUILD:-0}" != "1" ]; then
	log "building Web Console into the daemon embed dir…"
	pnpm --dir "$ROOT/apps/web-console" build > "$OUT/build-console.log" 2>&1 ||
		die "console build failed; see $OUT/build-console.log"
	log "building clickvibe-daemon from $(git -C "$ROOT" rev-parse --short HEAD)…"
	(cd "$ROOT/apps/daemon" && go build -o "$BIN" ./cmd/clickvibe-daemon) > "$OUT/build-daemon.log" 2>&1 ||
		die "daemon build failed; see $OUT/build-daemon.log"
else
	[ -x "$BIN" ] || BOARD_QA_SKIP_BUILD=0
fi
if [ ! -x "$BIN" ]; then
	log "building clickvibe-daemon (SKIP_BUILD had no binary)…"
	(cd "$ROOT/apps/daemon" && go build -o "$BIN" ./cmd/clickvibe-daemon) > "$OUT/build-daemon.log" 2>&1 ||
		die "daemon build failed; see $OUT/build-daemon.log"
fi

PORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')
cat > "$CONFIG" <<EOF
{
  "node_id": "qa-board-observe",
  "state_dir": "$STATE",
  "listen": "127.0.0.1:$PORT",
  "board_enabled": true,
  "repos": [
    { "repo": "qa-alpha/demo", "base_branch": "main", "enabled": false },
    { "repo": "qa-beta/demo", "base_branch": "main", "enabled": false }
  ]
}
EOF
# Repos disabled: no discovery, no GitHub, nothing leaves the machine.

start_daemon() {
	# One stated bound for the whole daemon lifetime; -k guarantees SIGKILL
	# if a graceful stop ever hangs. The process stays in this group.
	env CLICKVIBE_DAEMON_TOKEN="$TOKEN" timeout --kill-after=10s 12m "$BIN" --config "$CONFIG" \
		> "$OUT/daemon.log" 2>&1 &
	DAEMON_PID=$!
}

await_ready() {
	deadline=$(( $(date +%s) + 60 ))
	while :; do
		if curl -fsS --max-time 2 "http://127.0.0.1:$PORT/api/v1/auth/status" > /dev/null 2>&1; then
			return 0
		fi
		kill -0 "$DAEMON_PID" 2>/dev/null || die "daemon exited during startup; see $OUT/daemon.log"
		[ "$(date +%s)" -lt "$deadline" ] || die "daemon not ready within 60s; see $OUT/daemon.log"
		sleep 0.3
	done
}

stop_daemon() {
	if [ -n "$DAEMON_PID" ]; then
		kill -TERM "$DAEMON_PID" 2>/dev/null || true
		wait "$DAEMON_PID" 2>/dev/null || true
		DAEMON_PID=
	fi
}

# --- 2. product migrations on a fresh state file -----------------------------
log "starting daemon once to run the product migrations…"
start_daemon
await_ready
log "migrations done; stopping daemon for seeding"
stop_daemon

# --- 3. synthetic fixture ------------------------------------------------------
log "seeding the synthetic board fixture…"
python3 "$QA_DIR/board-observe-seed.py" --db "$DB" | tee "$OUT/seed-manifest.json"

# --- 4. counts before ----------------------------------------------------------
python3 "$QA_DIR/board-observe-seed.py" --db "$DB" --verify > "$OUT/counts-before-seed.json"
log "counts before: $(cat "$OUT/counts-before-seed.json")"

# --- 5. real Control account + serve -------------------------------------------
printf '%s\n' "$PASSWORD" | "$BIN" user reset-password "$USERNAME" --config "$CONFIG" > "$OUT/user-setup.log" 2>&1 ||
	die "web user creation failed; see $OUT/user-setup.log"
log "starting daemon on 127.0.0.1:$PORT (timeout 12m)…"
start_daemon
await_ready
log "daemon serving the compiled console at http://127.0.0.1:$PORT/"

# --- 6. counts immediately before the browser ----------------------------------
python3 "$QA_DIR/board-observe-seed.py" --db "$DB" --verify > "$OUT/counts-before-browser.json"

# --- 7. real browser walk -------------------------------------------------------
QA_RC=0
log "running the real-browser walk (timeout 6m)…"
BOARD_QA_BASE_URL="http://127.0.0.1:$PORT" \
BOARD_QA_USERNAME="$USERNAME" \
BOARD_QA_PASSWORD="$PASSWORD" \
BOARD_QA_OUT_DIR="$OUT/browser" \
BOARD_QA_TIMEOUT_MS="${BOARD_QA_TIMEOUT_MS:-240000}" \
timeout --kill-after=10s 6m node "$QA_DIR/board-observe-real.mjs" 2>&1 | tee "$OUT/browser-run.log" ||
QA_RC=$?
if [ "$QA_RC" != "0" ]; then
	log "browser walk FAILED (exit $QA_RC); report: $OUT/browser/report.json"
else
	log "browser walk passed; report: $OUT/browser/report.json"
fi

# --- 8. stop and verify persisted counts unchanged ------------------------------
stop_daemon
python3 "$QA_DIR/board-observe-seed.py" --db "$DB" --verify > "$OUT/counts-after-browser.json"
if cmp -s "$OUT/counts-before-browser.json" "$OUT/counts-after-browser.json"; then
	log "board counts unchanged by browser activity: $(cat "$OUT/counts-after-browser.json")"
else
	die "board counts changed during the browser run: before=$(cat "$OUT/counts-before-browser.json") after=$(cat "$OUT/counts-after-browser.json")"
fi

log "evidence in $OUT (outside Git)"
exit "$QA_RC"
