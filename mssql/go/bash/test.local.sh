#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
GO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

export MSSQL_HOST="${MSSQL_HOST:-"sql-server-hk.database.windows.net"}"
export MSSQL_PORT="${MSSQL_PORT:-1433}"
export MSSQL_USER="${MSSQL_USER:-CloudSA7b5eda98}"
export MSSQL_PASSWORD="${MSSQL_PASSWORD:-}"
export MSSQL_DATABASE="${MSSQL_DATABASE:-mssql}"
# export MSSQL_TABLE="${MSSQL_TABLE:-dbo.MyTable}"
export MSSQL_PROGRAM_NAME="${MSSQL_PROGRAM_NAME:-mssql-bench}" # server side: sys.dm_exec_sessions.program_name


# Optional overrides:
# export MSSQL_INSTANCE="${MSSQL_INSTANCE:-}"
# export MSSQL_DURATION="${MSSQL_DURATION:-10s}"
# export MSSQL_FETCH_ROWS="${MSSQL_FETCH_ROWS:-10000}"
# export MSSQL_CONCURRENCY="${MSSQL_CONCURRENCY:-16}"
export MSSQL_PACKET_SIZE="${MSSQL_PACKET_SIZE:-16383}"
export MSSQL_SCAN_MODE="${MSSQL_SCAN_MODE:-driver}"         # driver | sql | unbox
export MSSQL_PARTITION_MODE="${MSSQL_PARTITION_MODE:-auto}" # none | auto | range | native
export MSSQL_READONLY="${MSSQL_READONLY:-true}" # When connect to AG Listener while server side has configured `Read-Only Routing` , traffic will be directed to Secondary Replica
export MSSQL_NOLOCK="${MSSQL_NOLOCK:-true}" # equivalent to "READ UNCOMMITTED"
# export MSSQL_PARTITION_KEY="${MSSQL_PARTITION_KEY:-}"
# export MSSQL_PARTITION_CHUNKS="${MSSQL_PARTITION_CHUNKS:-64}"
# export MSSQL_EXCLUDE_LOBS="${MSSQL_EXCLUDE_LOBS:-false}"
export MSSQL_CONNECT_TIMEOUT="${MSSQL_CONNECT_TIMEOUT:-15s}"
export MSSQL_CONNECT_RETRIES="${MSSQL_CONNECT_RETRIES:-4}"
export MSSQL_CONNECT_RETRY_INTERVAL="${MSSQL_CONNECT_RETRY_INTERVAL:-10s}"



if [ ! -x "$GO_DIR/dist/mssql-bench" ]; then
  "$SCRIPT_DIR/build.sh"
fi

exec "$GO_DIR/dist/mssql-bench" "$@"
