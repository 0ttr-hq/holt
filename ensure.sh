#!/bin/sh
# Keep the Global Shared Memory Service (ops/memory-service/server.py) running.
# Idempotent: exits 0 if already running and healthy on /healthz.
# Usage:
#   sh ops/memory-service/ensure.sh          # start if not running or unhealthy
#   sh ops/memory-service/ensure.sh restart  # stop existing process and restart
#
# Run from a no-agent cron job every 5 minutes (see ops/memory-service/README.md).
set -eu

REPO=${MEMORY_SERVICE_REPO:-$(cd "$(dirname "$0")" && pwd)}
HOST=${MEMORY_SERVICE_HOST:-127.0.0.1}
PORT=${MEMORY_SERVICE_PORT:-8790}
DB=${MEMORY_SERVICE_DB:-$HOME/.memory-service/memory.db}
TOKEN_FILE=${MEMORY_SERVICE_TOKEN_FILE:-$HOME/.memory-service/token}
LOG_FILE=${MEMORY_SERVICE_LOG:-$HOME/.memory-service/memory-service.log}
HEALTH_URL="http://${HOST}:${PORT}/healthz"
MODE=${1:-ensure}

is_healthy() {
  curl -sf --max-time 2 "$HEALTH_URL" >/dev/null 2>&1
}

stop_existing() {
  pids=$(pgrep -f "ops/memory-service/server\.py" 2>/dev/null || true)
  if [ -n "$pids" ]; then
    for pid in $pids; do
      kill "$pid" 2>/dev/null || true
    done
    i=0
    while [ "$i" -lt 20 ]; do
      if ! pgrep -f "ops/memory-service/server\.py" >/dev/null 2>&1; then
        break
      fi
      sleep 0.25
      i=$((i + 1))
    done
    pids=$(pgrep -f "ops/memory-service/server\.py" 2>/dev/null || true)
    if [ -n "$pids" ]; then
      for pid in $pids; do
        kill -9 "$pid" 2>/dev/null || true
      done
    fi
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

if [ ! -f "$REPO/server.py" ]; then
  echo "memory service server.py not found under $REPO" >&2
  exit 1
fi

if [ -z "${MEMORY_SERVICE_TOKEN:-}" ]; then
  if [ ! -r "$TOKEN_FILE" ]; then
    echo "memory service token file not readable: $TOKEN_FILE" >&2
    exit 1
  fi
  MEMORY_SERVICE_TOKEN=$(cat "$TOKEN_FILE" | tr -d '\r\n')
  export MEMORY_SERVICE_TOKEN
fi

if [ -z "$MEMORY_SERVICE_TOKEN" ]; then
  echo "memory service token is empty" >&2
  exit 1
fi

export MEMORY_SERVICE_HOST="$HOST"
export MEMORY_SERVICE_PORT="$PORT"
export MEMORY_SERVICE_DB="$DB"

mkdir -p "$(dirname "$LOG_FILE")"
cd "$REPO"
nohup setsid python3 "$REPO/server.py" >>"$LOG_FILE" 2>&1 < /dev/null &
NEW_PID=$!

i=0
while [ "$i" -lt 20 ]; do
  if is_healthy; then
    echo "started memory-service pid $NEW_PID on ${HOST}:${PORT}"
    exit 0
  fi
  if ! kill -0 "$NEW_PID" 2>/dev/null; then
    echo "memory-service exited early (pid $NEW_PID); check $LOG_FILE" >&2
    exit 1
  fi
  sleep 0.25
  i=$((i + 1))
done

echo "memory-service pid $NEW_PID did not pass $HEALTH_URL in time; check $LOG_FILE" >&2
exit 1