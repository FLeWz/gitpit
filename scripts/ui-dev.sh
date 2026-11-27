#!/usr/bin/env bash
# Throwaway Gitpit for UI work. NEVER touches the live deployment: own DB (gitpit_ui in the
# gitpit-test-pg container), own data dir (.ui-data), own port (127.0.0.1:13001).
#   scripts/ui-dev.sh [run]   build + run in the foreground (keeps data); seed with: scripts/ui-dev.sh seed
#   scripts/ui-dev.sh seed    seed users/repos into the running instance
#   scripts/ui-dev.sh test    fresh DB + data, start, seed, run Playwright, stop (exit code = test result)
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD
# UI_SLOT=N runs an isolated copy (port 13001+N, DB gitpit_ui_N, .ui-data-N, .playwright-profile-N) so agents can work in parallel.
SLOT=${UI_SLOT:-}
PORT=$((13001 + ${SLOT:-0}))
DB=gitpit_ui${SLOT:+_$SLOT}
DATA=$ROOT/.ui-data${SLOT:+-$SLOT}
BIN=bin/gitpit-ui${SLOT}
export UI_PROFILE=$ROOT/.playwright-profile${SLOT:+-$SLOT}
export UI_OUT=$ROOT/ui-tests/out${SLOT:+-$SLOT}   # screenshots, results, report
export UI_BASE=http://127.0.0.1:$PORT
export UI_LOG=$DATA/server.log
PG=gitpit-test-pg
psql_() { docker exec -e PGPASSWORD=test "$PG" psql -U gitpit -h 127.0.0.1 -d postgres -v ON_ERROR_STOP=1 -qtAc "$1"; }

ensure_db() {
  docker inspect "$PG" >/dev/null 2>&1 || { echo "start Postgres first: make test-db-up" >&2; exit 1; }
  [ "$(psql_ "SELECT 1 FROM pg_database WHERE datname='$DB'")" = 1 ] || psql_ "CREATE DATABASE $DB"
}
fresh() {
  psql_ "DROP DATABASE IF EXISTS $DB WITH (FORCE)"
  psql_ "CREATE DATABASE $DB"
  rm -rf "$DATA" "$UI_PROFILE"
}
build() { go build -o "$BIN" ./cmd/gitpit 2>&1 | grep -v sframe || true; }
server_env() {
  export GITPIT_DATABASE_URL="postgres://gitpit:test@127.0.0.1:54329/$DB?sslmode=disable"
  export GITPIT_HTTP_ADDR=127.0.0.1:$PORT GITPIT_SSH_ADDR= GITPIT_BUILTIN_RUNNER=off
  export GITPIT_DATA_DIR=$DATA GITPIT_BASE_URL=$UI_BASE GITPIT_SECRET=ui-dev-secret-not-for-production-0123456789
  export GITPIT_BIN=$ROOT/$BIN   # hooks (eager code indexing) call this binary; not on PATH in dev
  mkdir -p "$GITPIT_DATA_DIR"
}
npm_ready() { [ -d node_modules ] || npm install --silent; }
seed() { (cd ui-tests && npm_ready && node seed.mjs); }

case "${1:-run}" in
  run)
    ensure_db; build; server_env
    echo "Gitpit UI dev on $UI_BASE (log: $UI_LOG)"
    "./$BIN" 2>&1 | tee "$UI_LOG" ;;
  seed) seed ;;
  test)
    ensure_db; fresh; build; server_env
    "./$BIN" >"$UI_LOG" 2>&1 &
    SRV=$!
    trap 'kill $SRV 2>/dev/null || true; wait $SRV 2>/dev/null || true' EXIT
    for _ in $(seq 60); do curl -fs "$UI_BASE/healthz" >/dev/null && break; sleep 0.5; done
    curl -fs "$UI_BASE/healthz" >/dev/null || { echo "server did not start"; tail -20 "$UI_LOG"; exit 1; }
    seed
    cd ui-tests
    npm_ready
    npx playwright test "${@:2}" ;;
  *) echo "usage: $0 [run|seed|test]" >&2; exit 2 ;;
esac
