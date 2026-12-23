#!/bin/sh
# Keep the Holt memory service binary running.
# Idempotent: exits 0 if already running and healthy on /healthz.
# Build the binary first with:
#   CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/holt ./cmd/holt
#
# Usage:
#   sh ensure.sh          # start if not running or unhealthy
#   sh ensure.sh restart  # stop existing process and restart
set -eu

REPO=${MEMORY_SERVICE_REPO:-$(cd "$(dirname "$0")" && pwd)}
BIN=${HOLT_BIN:-$REPO/build/holt}
HOST=${MEMORY_SERVICE_HOST:-127.0.0.1}
PORT=${MEMORY_SERVICE_PORT:-8790}
DB=${MEMORY_SERVICE_DB:-$HOME/.memory-service/memory.db}
TOKEN_FILE=${MEMORY_SERVICE_TOKEN_FILE:-$HOME/.memory-service/token}
LOG_FILE=${MEMORY_SERVICE_LOG:-$HOME/.memory-service/memory-service.log}
PID_FILE=${MEMORY_SERVICE_PID_FILE:-$HOME/.memory-service/holt.pid}
HEALTH_URL="http://${HOST}:${PORT}/healthz"
MODE=${1:-ensure}

is_healthy() {
  curl -sf --max-time 2 "$HEALTH_URL" >/dev/null 2>&1
}

stop_existing() {
  pids=""
  if [ -r "$PID_FILE" ]; then
    pid=$(cat "$PID_FILE" 2>/dev/null || true)
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      pids="$pid"
    fi
    rm -f "$PID_FILE"
  fi
  if [ -z "$pids" ]; then
    pids=$(pgrep -f "$BIN serve" 2>/dev/null || true)
  fi
  if [ -n "$pids" ]; then
    for pid in $pids; do
      kill "$pid" 2>/dev/null || true
    done
    i=0
    while [ "$i" -lt 20 ]; do
      alive=0
      for pid in $pids; do
        if kill -0 "$pid" 2>/dev/null; then
          alive=1
        fi
      done
      if [ "$alive" -eq 0 ]; then
        break
      fi
      sleep 0.25
      i=$((i + 1))
    done
    for pid in $pids; do
      if kill -0 "$pid" 2>/dev/null; then
        kill -9 "$pid" 2>/dev/null || true
      fi
    done
  fi
}

if [ "$MODE" = "restart" ]; then
  stop_existing
elif [ "$MODE" != "ensure" ]; then
  echo "usage: $0 [ensure|restart]" >&2
  exit 2
fi

if [ "$MODE" = "ensure" ] && is_healthy; then
  exit 0
fi

# If a stale process is running without answering /healthz, clear it before restarting.
stop_existing

if [ ! -x "$BIN" ]; then
  echo "holt binary not found or not executable at $BIN (build with: CGO_ENABLED=0 go build -trimpath -ldflags=\"-s -w\" -o build/holt ./cmd/holt)" >&2
  exit 1
fi

if [ -z "${MEMORY_SERVICE_TOKEN:-}" ]; then
  if [ ! -r "$TOKEN_FILE" ]; then
    echo "memory service token file not readable: $TOKEN_FILE" >&2
    exit 1
  fi
  MEMORY_SERVICE_TOKEN=$(tr -d '\r\n' < "$TOKEN_FILE")
  export MEMORY_SERVICE_TOKEN
fi

if [ -z "$MEMORY_SERVICE_TOKEN" ]; then
  echo "memory service token is empty" >&2
  exit 1
fi

export MEMORY_SERVICE_HOST="$HOST"
export MEMORY_SERVICE_PORT="$PORT"
export MEMORY_SERVICE_DB="$DB"

mkdir -p "$(dirname "$LOG_FILE")" "$(dirname "$PID_FILE")"
cd "$REPO"
nohup setsid "$BIN" serve >>"$LOG_FILE" 2>&1 < /dev/null &
NEW_PID=$!
echo "$NEW_PID" > "$PID_FILE"

i=0
while [ "$i" -lt 20 ]; do
  if is_healthy; then
    echo "started holt pid $NEW_PID on ${HOST}:${PORT}"
    exit 0
  fi
  if ! kill -0 "$NEW_PID" 2>/dev/null; then
    rm -f "$PID_FILE"
    echo "holt exited early (pid $NEW_PID); check $LOG_FILE" >&2
    exit 1
  fi
  sleep 0.25
  i=$((i + 1))
done

echo "holt pid $NEW_PID did not pass $HEALTH_URL in time; check $LOG_FILE" >&2
exit 1
