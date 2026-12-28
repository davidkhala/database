# mssql-bench

Pure-Go Microsoft SQL Server read throughput benchmark tool powered by [`github.com/microsoft/go-mssqldb`](https://github.com/microsoft/go-mssqldb), modeled after `oracle-bench`.

## Quick Start

```bash
# Build binary (dist/mssql-bench)
./bash/build.sh

# Connectivity check only (-ping)
MSSQL_HOST=localhost MSSQL_USER=sa MSSQL_PASSWORD='yourStrong(!)Password' \
  MSSQL_ENCRYPT=false ./dist/mssql-bench -ping

# Run benchmark (auto-discovers widest readable table if MSSQL_TABLE is unset)
MSSQL_HOST=localhost MSSQL_USER=sa MSSQL_PASSWORD='yourStrong(!)Password' \
  MSSQL_DATABASE=AdventureWorks MSSQL_DURATION=30s ./dist/mssql-bench
```

Or use the local wrapper script:

```bash
MSSQL_PASSWORD='yourStrong(!)Password' ./bash/test.local.sh -ping
MSSQL_PASSWORD='yourStrong(!)Password' MSSQL_DATABASE=AdventureWorks MSSQL_DURATION=15s ./bash/test.local.sh
```

## Environment Variables

### Connection
| Variable | Default | Description |
|---|---|---|
| `MSSQL_DSN` | _(empty)_ | Full `sqlserver://...` URL or ADO/ODBC connection string (overrides host/port/user/password). |
| `MSSQL_HOST` | `localhost` | SQL Server hostname or IP. |
| `MSSQL_PORT` | `1433` (or omitted if `MSSQL_INSTANCE` is set) | TCP port (`1..65535`). |
| `MSSQL_INSTANCE` | _(empty)_ | Named instance (e.g. `SQLEXPRESS`). |
| `MSSQL_USER` | _(required unless `MSSQL_DSN`)_ | Login username. |
| `MSSQL_PASSWORD` | _(required unless `MSSQL_DSN`)_ | Login password. |
| `MSSQL_DATABASE` | _(empty)_ | Target database name. |
| `MSSQL_READONLY` | `false` | Sets `applicationintent=ReadOnly`. |
| `MSSQL_PROGRAM_NAME` | _(empty)_ | Sent as the connection's `app name`; SQL Server exposes it as `sys.dm_exec_sessions.program_name`. Not set when empty. `bash/test.local.sh` defaults it to `mssql-bench`. |
| `MSSQL_PACKET_SIZE` | `16383` | TDS packet size (`512..32767`). Note: `TrustServerCertificate=true` is enabled by default, and SQL Server TLS caps packet size at `16383`. |
| `MSSQL_CONNECT_TIMEOUT` | `15s` | Per-attempt timeout for initial connection / `-ping`. |
| `MSSQL_CONNECT_RETRIES` | `12` | Number of retries after an initial connection failure (helpful for Azure SQL Serverless cold start). |
| `MSSQL_CONNECT_RETRY_INTERVAL` | `10s` | Wait interval between connection retries. |

### Benchmark
| Variable | Default | Description |
|---|---|---|
| `MSSQL_TABLE` | _(auto-discover)_ | Target table (`TABLE`, `SCHEMA.TABLE`, or `DATABASE.SCHEMA.TABLE`). When unset, auto-discovers the widest readable user table with at least `max(10000, MSSQL_FETCH_ROWS)` rows. |
| `MSSQL_CONCURRENCY` | `16` (or `user connections` cap) | Number of concurrent worker goroutines / pooled connections. |
| `MSSQL_DURATION` | `0` (unlimited) | Benchmark duration (e.g. `30s`, `2m`). `0` runs until `SIGINT`/`SIGTERM`. |
| `MSSQL_FETCH_ROWS` | `0` (unlimited) | Adds `TOP (N)` to each query. |
| `MSSQL_SCAN_MODE` | `driver` | Row consumption mode: `driver` (direct `driver.Rows.Next`), `sql` (`rows.Next` without `Scan`), or `unbox` (`rows.Scan` into `any`). |
| `MSSQL_PARTITION_MODE` | `none` | Chunking mode: `none`, `auto` (tries `native` -> `range` -> `none`), `range` (integer key `BETWEEN @p1 AND @p2`), or `native` (`$PARTITION.pf(col) = @p1`). |
| `MSSQL_PARTITION_KEY` | _(auto-detect)_ | Explicit integer column (`bigint`/`int`/`smallint`/`tinyint`) for `range` mode. |
| `MSSQL_PARTITION_CHUNKS` | `max(concurrency*4, 64)` | Target number of integer range chunks for `range` mode. |
| `MSSQL_EXCLUDE_LOBS` | `false` | Excludes `MAX` (`varchar(max)`, `nvarchar(max)`, `varbinary(max)`), `text`, `ntext`, `image`, and `xml` columns. |
| `MSSQL_NOLOCK` | `false` | Adds `WITH (NOLOCK)` table hint when `true`. |

## Exit Status

The process exits with `0` when the run finishes with no query errors, and `1` when `total_errors` in the final `summary` line is greater than zero or a configuration or connection error stops it.

## Layout

| Path | Description |
|---|---|
| `main.go` | CLI entrypoint. Reads `MSSQL_*` environment variables (including `MSSQL_PASSWORD` / `MSSQL_DSN`) and calls the `bench` package. |
| `bench/` | Reusable benchmark engine: `Open`, `Ping`, `WarmUp` and `Run`, configured through `bench.Options`. It never reads environment variables or secrets, so other programs can import it and supply credentials from any source. |
| `bash/` | Build and local test wrapper scripts. |

Connection, DSN, identifier and retry helpers live in [`github.com/davidkhala/mssql-go`](https://github.com/davidkhala/mssql-go).

## Cross-Compilation

```bash
GOOS=linux   GOARCH=amd64 OUTPUT=dist/mssql-bench-linux-amd64 ./bash/build.sh
GOOS=linux   GOARCH=arm64 OUTPUT=dist/mssql-bench-linux-arm64 ./bash/build.sh
GOOS=darwin  GOARCH=arm64 OUTPUT=dist/mssql-bench-darwin-arm64 ./bash/build.sh
GOOS=windows GOARCH=amd64 OUTPUT=dist/mssql-bench-windows-amd64.exe ./bash/build.sh
```
