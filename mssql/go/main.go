package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/davidkhala/mssql-go"
)

const (
	defaultConcurrency     = 16
	defaultMinDiscoverRows = 10000
	rowFlushBatch          = 1024
)

type tableCandidate struct {
	SchemaName  string
	TableName   string
	ColumnCount int64
	TotalWidth  int64
	EstRows     int64
	AvgRowLen   int64
}

type queryChunk struct {
	Args []any
}

type benchCounters struct {
	totalRows    atomic.Uint64
	totalQueries atomic.Uint64
	totalErrors  atomic.Uint64
	firstErrOnce sync.Once
}

func (c *benchCounters) recordError(stage string, err error) {
	if err == nil {
		return
	}
	c.totalErrors.Add(1)
	c.firstErrOnce.Do(func() {
		fmt.Fprintf(os.Stderr, "first %s error: %v\n", stage, err)
	})
}

type workerConfig struct {
	Query    string
	ScanMode string
	Chunks   []queryChunk
	ChunkSeq *atomic.Uint64
}

func parseConcurrencyEnv(getenv func(string) string) (int, bool, error) {
	raw := strings.TrimSpace(getenv("MSSQL_CONCURRENCY"))
	if raw == "" {
		return defaultConcurrency, false, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, false, fmt.Errorf("invalid MSSQL_CONCURRENCY %q: must be a positive integer", raw)
	}
	return v, true, nil
}

func parseScanMode(getenv func(string) string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(getenv("MSSQL_SCAN_MODE")))
	if mode == "" {
		return "driver", nil
	}
	switch mode {
	case "driver", "sql", "unbox":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid MSSQL_SCAN_MODE %q: must be driver, sql, or unbox", mode)
	}
}

func parsePartitionMode(getenv func(string) string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(getenv("MSSQL_PARTITION_MODE")))
	if mode == "" {
		return "none", nil
	}
	switch mode {
	case "none", "auto", "range", "native":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid MSSQL_PARTITION_MODE %q: must be none, auto, range, or native", mode)
	}
}

func defaultRangeChunkCount(requested, concurrency int) int {
	if requested > 0 {
		return requested
	}
	chunks := concurrency * 4
	if chunks < 64 {
		chunks = 64
	}
	return chunks
}

func resolvePartitionChunks(
	mode string,
	tryNative func() ([]queryChunk, string, error),
	tryRange func() ([]queryChunk, string, string, error),
) (resolvedMode string, chunks []queryChunk, whereClause string, keyCol string, err error) {
	switch mode {
	case "none":
		return "none", nil, "", "", nil
	case "native":
		c, wc, nativeErr := tryNative()
		if nativeErr != nil {
			return "none", nil, "", "", nativeErr
		}
		if len(c) == 0 {
			return "none", nil, "", "", errors.New("no non-empty native partitions found")
		}
		return "native", c, wc, "", nil
	case "range":
		c, key, wc, rangeErr := tryRange()
		if rangeErr != nil {
			return "none", nil, "", "", rangeErr
		}
		if len(c) == 0 {
			return "none", nil, "", "", errors.New("no range chunks generated")
		}
		return "range", c, wc, key, nil
	case "auto":
		c, wc, nativeErr := tryNative()
		if nativeErr == nil && len(c) > 1 {
			return "native", c, wc, "", nil
		}
		rc, key, rwc, rangeErr := tryRange()
		if rangeErr == nil && len(rc) > 0 {
			return "range", rc, rwc, key, nil
		}
		if nativeErr != nil && rangeErr != nil {
			return "none", nil, "", "", fmt.Errorf("native: %v; range: %w", nativeErr, rangeErr)
		}
		if rangeErr != nil {
			return "none", nil, "", "", rangeErr
		}
		return "none", nil, "", "", errors.New("no partitions or range chunks available")
	default:
		return "none", nil, "", "", fmt.Errorf("unsupported partition mode %q", mode)
	}
}

func minDiscoverRows(fetchRows int) int {
	if fetchRows > defaultMinDiscoverRows {
		return fetchRows
	}
	return defaultMinDiscoverRows
}

func queryWidestCandidates(ctx context.Context, db *sql.DB, minRows int) ([]tableCandidate, error) {
	minRowsFilter := ""
	if minRows > 0 {
		minRowsFilter = fmt.Sprintf("\n  AND ISNULL(pr.est_rows, 0) >= %d", minRows)
	}

	query := fmt.Sprintf(`
WITH part_rows AS (
    SELECT p.object_id, SUM(CAST(p.rows AS BIGINT)) AS est_rows
    FROM sys.partitions p
    WHERE p.index_id IN (0, 1)
    GROUP BY p.object_id
),
part_bytes AS (
    SELECT p.object_id, SUM(CAST(a.used_pages AS BIGINT)) * 8192 AS used_bytes
    FROM sys.partitions p
    JOIN sys.allocation_units a
      ON (a.type IN (1, 3) AND a.container_id = p.hobt_id)
      OR (a.type = 2 AND a.container_id = p.partition_id)
    WHERE p.index_id IN (0, 1)
    GROUP BY p.object_id
),
col_stats AS (
    SELECT c.object_id,
           COUNT(*) AS col_cnt,
           SUM(CAST(CASE WHEN c.max_length < 0 THEN 8000 ELSE c.max_length END AS BIGINT)) AS total_width
    FROM sys.columns c
    GROUP BY c.object_id
)
SELECT TOP (50)
       s.name AS schema_name,
       t.name AS table_name,
       cs.col_cnt,
       cs.total_width,
       ISNULL(pr.est_rows, 0) AS est_rows,
       CASE
           WHEN ISNULL(pr.est_rows, 0) > 0 THEN ISNULL(pb.used_bytes, 0) / pr.est_rows
           ELSE 0
       END AS avg_row_len
FROM sys.tables t
JOIN sys.schemas s ON s.schema_id = t.schema_id
JOIN col_stats cs ON cs.object_id = t.object_id
LEFT JOIN part_rows pr ON pr.object_id = t.object_id
LEFT JOIN part_bytes pb ON pb.object_id = t.object_id
WHERE t.is_ms_shipped = 0
  AND t.type = 'U'
  AND HAS_PERMS_BY_NAME(QUOTENAME(s.name) + N'.' + QUOTENAME(t.name), N'OBJECT', N'SELECT') = 1%s
ORDER BY cs.total_width DESC, cs.col_cnt DESC, ISNULL(pr.est_rows, 0) DESC`, minRowsFilter)

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []tableCandidate
	for rows.Next() {
		var c tableCandidate
		if err := rows.Scan(&c.SchemaName, &c.TableName, &c.ColumnCount, &c.TotalWidth, &c.EstRows, &c.AvgRowLen); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func probeTableReadable(ctx context.Context, db *sql.DB, tableRef string, nolock bool) (int, bool, error) {
	nolockHint := ""
	if nolock {
		nolockHint = " WITH (NOLOCK)"
	}
	query := fmt.Sprintf("SELECT TOP (1) * FROM %s%s", tableRef, nolockHint)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return 0, false, err
	}
	if len(cols) == 0 {
		return 0, false, errors.New("table returned 0 columns")
	}

	var hasRow bool
	if rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return len(cols), false, err
		}
		hasRow = true
	}
	if err := rows.Err(); err != nil {
		return len(cols), hasRow, err
	}
	return len(cols), hasRow, nil
}

func discoverWidestReadableTable(ctx context.Context, db *sql.DB, minRows int, nolock bool) (tableCandidate, int, error) {
	candidates, err := queryWidestCandidates(ctx, db, minRows)
	if err != nil {
		return tableCandidate{}, 0, fmt.Errorf("failed to query table metadata: %w", err)
	}
	for _, cand := range candidates {
		tableRef := mssql.QuoteIdent(cand.SchemaName) + "." + mssql.QuoteIdent(cand.TableName)
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		colCount, hasRow, err := probeTableReadable(probeCtx, db, tableRef, nolock)
		cancel()
		if err != nil {
			continue
		}
		if hasRow {
			return cand, colCount, nil
		}
	}

	return tableCandidate{}, 0, fmt.Errorf("no readable table found with at least %d rows (set MSSQL_TABLE to specify one explicitly)", minRows)
}

func splitIntRange(minVal, maxVal int64, numChunks int) []queryChunk {
	if numChunks <= 0 {
		numChunks = 1
	}
	if minVal > maxVal {
		return nil
	}
	if minVal == maxVal {
		return []queryChunk{{Args: []any{minVal, maxVal}}}
	}

	span := uint64(maxVal) - uint64(minVal)
	k := uint64(numChunks)
	if span < ^uint64(0) && k > span+1 {
		k = span + 1
	}

	q := span / k
	r := (span % k) + 1
	if r == k {
		q++
		r = 0
	}

	chunks := make([]queryChunk, 0, int(k))
	var curOff uint64
	for i := uint64(0); i < k; i++ {
		size := q
		if i < r {
			size++
		}
		endOff := curOff + (size - 1)
		startVal := int64(uint64(minVal) + curOff)
		endVal := int64(uint64(minVal) + endOff)
		chunks = append(chunks, queryChunk{Args: []any{startVal, endVal}})
		if i+1 < k {
			curOff = endOff + 1
		}
	}
	return chunks
}

func isIntegerMSSQLType(typeName string) bool {
	switch strings.ToLower(strings.TrimSpace(typeName)) {
	case "bigint", "int", "smallint", "tinyint":
		return true
	default:
		return false
	}
}

func validateRangeKeyColumn(ctx context.Context, db *sql.DB, dbName, tableRef, colName string) (string, error) {
	prefix := mssql.CatalogPrefix(dbName)
	query := fmt.Sprintf(`
SELECT c.name, ty.name
FROM %ssys.columns c
JOIN %ssys.types ty ON ty.user_type_id = c.system_type_id
WHERE c.object_id = OBJECT_ID(@p1)
  AND c.name = @p2`, prefix, prefix)

	var actualName, typeName string
	if err := db.QueryRowContext(ctx, query, tableRef, colName).Scan(&actualName, &typeName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("partition key column %q not found on %s", colName, tableRef)
		}
		return "", err
	}
	if !isIntegerMSSQLType(typeName) {
		return "", fmt.Errorf("partition key column %q on %s has unsupported type %q (must be bigint, int, smallint, or tinyint)", actualName, tableRef, typeName)
	}
	return actualName, nil
}

func discoverRangeKeyColumn(ctx context.Context, db *sql.DB, dbName, tableRef string) (string, error) {
	prefix := mssql.CatalogPrefix(dbName)
	query := fmt.Sprintf(`
SELECT TOP (1) c.name
FROM %ssys.indexes i
JOIN %ssys.index_columns ic
  ON ic.object_id = i.object_id
 AND ic.index_id = i.index_id
 AND ic.key_ordinal = 1
 AND ic.is_included_column = 0
JOIN %ssys.columns c
  ON c.object_id = ic.object_id
 AND c.column_id = ic.column_id
JOIN %ssys.types ty
  ON ty.user_type_id = c.system_type_id
WHERE i.object_id = OBJECT_ID(@p1)
  AND i.type IN (1, 2)
  AND ty.name IN ('bigint', 'int', 'smallint', 'tinyint')
ORDER BY CASE WHEN i.type = 1 THEN 0 ELSE 1 END,
         CASE WHEN i.is_primary_key = 1 THEN 0 ELSE 1 END,
         CASE WHEN i.is_unique = 1 THEN 0 ELSE 1 END,
         i.index_id`, prefix, prefix, prefix, prefix)

	var colName string
	if err := db.QueryRowContext(ctx, query, tableRef).Scan(&colName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("no leading integer index key column found on %s (set MSSQL_PARTITION_KEY explicitly)", tableRef)
		}
		return "", err
	}
	return colName, nil
}

func discoverRangeChunks(ctx context.Context, db *sql.DB, dbName, tableRef, explicitKey string, numChunks int, nolock bool) ([]queryChunk, string, string, error) {
	var keyCol string
	var err error
	if explicitKey != "" {
		keyCol, err = validateRangeKeyColumn(ctx, db, dbName, tableRef, mssql.UnquoteIdent(explicitKey))
	} else {
		keyCol, err = discoverRangeKeyColumn(ctx, db, dbName, tableRef)
	}
	if err != nil {
		return nil, "", "", err
	}

	quotedKey := mssql.QuoteIdent(keyCol)
	nolockHint := ""
	if nolock {
		nolockHint = " WITH (NOLOCK)"
	}
	minMaxQuery := fmt.Sprintf("SELECT MIN(CAST(%s AS BIGINT)), MAX(CAST(%s AS BIGINT)) FROM %s%s", quotedKey, quotedKey, tableRef, nolockHint)

	var minVal, maxVal sql.NullInt64
	if err := db.QueryRowContext(ctx, minMaxQuery).Scan(&minVal, &maxVal); err != nil {
		return nil, "", "", err
	}
	if !minVal.Valid || !maxVal.Valid {
		return nil, keyCol, "", fmt.Errorf("table %s has no non-NULL values in %s", tableRef, quotedKey)
	}

	chunks := splitIntRange(minVal.Int64, maxVal.Int64, numChunks)
	whereClause := fmt.Sprintf("%s BETWEEN @p1 AND @p2", quotedKey)
	return chunks, keyCol, whereClause, nil
}

func discoverNativePartitionChunks(ctx context.Context, db *sql.DB, dbName, tableRef string) ([]queryChunk, string, error) {
	prefix := mssql.CatalogPrefix(dbName)
	query := fmt.Sprintf(`
SELECT pf.name AS pf_name,
       c.name AS part_col,
       p.partition_number
FROM %ssys.indexes i
JOIN %ssys.partition_schemes ps ON ps.data_space_id = i.data_space_id
JOIN %ssys.partition_functions pf ON pf.function_id = ps.function_id
JOIN %ssys.index_columns ic
  ON ic.object_id = i.object_id
 AND ic.index_id = i.index_id
 AND ic.partition_ordinal = 1
JOIN %ssys.columns c
  ON c.object_id = ic.object_id
 AND c.column_id = ic.column_id
JOIN %ssys.partitions p
  ON p.object_id = i.object_id
 AND p.index_id = i.index_id
WHERE i.object_id = OBJECT_ID(@p1)
  AND i.index_id IN (0, 1)
  AND p.rows > 0
ORDER BY p.partition_number`, prefix, prefix, prefix, prefix, prefix, prefix)

	rows, err := db.QueryContext(ctx, query, tableRef)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var pfName, partCol string
	var chunks []queryChunk
	for rows.Next() {
		var rowPF, rowCol string
		var partNum int64
		if err := rows.Scan(&rowPF, &rowCol, &partNum); err != nil {
			return nil, "", err
		}
		if pfName == "" {
			pfName = rowPF
			partCol = rowCol
		}
		chunks = append(chunks, queryChunk{Args: []any{partNum}})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(chunks) == 0 {
		return nil, "", fmt.Errorf("table %s is not partitioned or has no non-empty partitions", tableRef)
	}

	whereClause := fmt.Sprintf("%s$PARTITION.%s(%s) = @p1", prefix, mssql.QuoteIdent(pfName), mssql.QuoteIdent(partCol))
	return chunks, whereClause, nil
}

func buildSelectQuery(tableRef, columnsExpr, whereClause string, fetchRows int, nolock bool) string {
	cols := "*"
	if columnsExpr != "" {
		cols = columnsExpr
	}
	topClause := ""
	if fetchRows > 0 {
		topClause = fmt.Sprintf("TOP (%d) ", fetchRows)
	}
	nolockHint := ""
	if nolock {
		nolockHint = " WITH (NOLOCK)"
	}
	query := fmt.Sprintf("SELECT %s%s FROM %s%s", topClause, cols, tableRef, nolockHint)
	if whereClause != "" {
		query += " WHERE " + whereClause
	}
	return query
}

func nextChunkNamedArgs(cfg workerConfig) []driver.NamedValue {
	if len(cfg.Chunks) == 0 || cfg.ChunkSeq == nil {
		return nil
	}
	idx := cfg.ChunkSeq.Add(1) - 1
	chunk := cfg.Chunks[idx%uint64(len(cfg.Chunks))]
	args := make([]driver.NamedValue, len(chunk.Args))
	for i, v := range chunk.Args {
		args[i] = driver.NamedValue{
			Name:    fmt.Sprintf("p%d", i+1),
			Ordinal: i + 1,
			Value:   v,
		}
	}
	return args
}

func nextChunkArgs(cfg workerConfig) []any {
	if len(cfg.Chunks) == 0 || cfg.ChunkSeq == nil {
		return nil
	}
	idx := cfg.ChunkSeq.Add(1) - 1
	chunk := cfg.Chunks[idx%uint64(len(cfg.Chunks))]
	args := make([]any, len(chunk.Args))
	copy(args, chunk.Args)
	return args
}

func filterNamedArgs(checker driver.NamedValueChecker, args []driver.NamedValue) ([]driver.NamedValue, error) {
	if checker == nil || len(args) == 0 {
		return args, nil
	}
	filtered := make([]driver.NamedValue, 0, len(args))
	for i := range args {
		nv := args[i]
		err := checker.CheckNamedValue(&nv)
		if errors.Is(err, driver.ErrRemoveArgument) {
			continue
		}
		if err != nil {
			return nil, err
		}
		filtered = append(filtered, nv)
	}
	return filtered, nil
}

func runDriverModeOnConn(ctx context.Context, conn *sql.Conn, cfg workerConfig, counters *benchCounters) error {
	return conn.Raw(func(driverConn any) error {
		var stmt driver.Stmt
		var stmtQuery driver.StmtQueryContext
		var queryer driver.QueryerContext

		if prep, ok := driverConn.(driver.ConnPrepareContext); ok {
			prepared, err := prep.PrepareContext(ctx, cfg.Query)
			if err != nil {
				return err
			}
			if sq, ok := prepared.(driver.StmtQueryContext); ok {
				stmt = prepared
				stmtQuery = sq
				defer stmt.Close()
			} else {
				_ = prepared.Close()
			}
		}
		if stmtQuery == nil {
			qc, ok := driverConn.(driver.QueryerContext)
			if !ok {
				return errors.New("driver does not implement StmtQueryContext or QueryerContext")
			}
			queryer = qc
		}

		var dest []driver.Value
		for ctx.Err() == nil {
			rawArgs := nextChunkNamedArgs(cfg)
			var checker driver.NamedValueChecker
			if stmt != nil {
				checker, _ = stmt.(driver.NamedValueChecker)
			} else {
				checker, _ = driverConn.(driver.NamedValueChecker)
			}
			execArgs, err := filterNamedArgs(checker, rawArgs)
			if err != nil {
				return err
			}

			var rows driver.Rows
			if stmtQuery != nil {
				rows, err = stmtQuery.QueryContext(ctx, execArgs)
			} else {
				rows, err = queryer.QueryContext(ctx, cfg.Query, execArgs)
			}
			if err != nil {
				return err
			}

			colCount := len(rows.Columns())
			if len(dest) != colCount {
				dest = make([]driver.Value, colCount)
			}

			var localRows uint64
			for {
				err = rows.Next(dest)
				if err != nil {
					break
				}
				localRows++
				if localRows >= rowFlushBatch {
					counters.totalRows.Add(localRows)
					localRows = 0
					if ctx.Err() != nil {
						break
					}
				}
			}
			if localRows > 0 {
				counters.totalRows.Add(localRows)
			}
			_ = rows.Close()

			if err != nil && !errors.Is(err, io.EOF) {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if ctx.Err() == nil {
				counters.totalQueries.Add(1)
			}
		}
		return nil
	})
}

func runSQLModeOnConn(ctx context.Context, conn *sql.Conn, cfg workerConfig, counters *benchCounters) error {
	stmt, err := conn.PrepareContext(ctx, cfg.Query)
	if err != nil {
		return err
	}
	defer stmt.Close()

	var vals []any
	var ptrs []any

	for ctx.Err() == nil {
		args := nextChunkArgs(cfg)
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return err
		}

		if cfg.ScanMode == "unbox" && ptrs == nil {
			cols, colErr := rows.Columns()
			if colErr != nil {
				_ = rows.Close()
				return colErr
			}
			vals = make([]any, len(cols))
			ptrs = make([]any, len(cols))
			for j := range vals {
				ptrs[j] = &vals[j]
			}
		}

		var localRows uint64
		for rows.Next() {
			if cfg.ScanMode == "unbox" {
				if err := rows.Scan(ptrs...); err != nil {
					counters.recordError("unbox", err)
					continue
				}
			}
			localRows++
			if localRows >= rowFlushBatch {
				counters.totalRows.Add(localRows)
				localRows = 0
				if ctx.Err() != nil {
					break
				}
			}
		}
		if localRows > 0 {
			counters.totalRows.Add(localRows)
		}
		rowsErr := rows.Err()
		_ = rows.Close()

		if rowsErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			return rowsErr
		}
		if ctx.Err() == nil {
			counters.totalQueries.Add(1)
		}
	}
	return nil
}

func runWorker(ctx context.Context, db *sql.DB, cfg workerConfig, counters *benchCounters) {
	for ctx.Err() == nil {
		conn, err := db.Conn(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			counters.recordError("conn", err)
			continue
		}

		if cfg.ScanMode == "driver" {
			err = runDriverModeOnConn(ctx, conn, cfg, counters)
		} else {
			err = runSQLModeOnConn(ctx, conn, cfg, counters)
		}
		_ = conn.Close()

		if err != nil && ctx.Err() == nil {
			counters.recordError("query", err)
		}
	}
}

type cliOptions struct {
	Ping bool
}

// parseCLIOptions parses command line flags. Positional arguments (e.g. an env name
// forwarded by wrapper scripts) are ignored, and flags may appear anywhere.
func parseCLIOptions(args []string) (cliOptions, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("mssql-bench", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.BoolVar(&opts.Ping, "ping", false, "only run a single db.Ping (connectivity check) and exit; skips the benchmark")

	var flagArgs []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return cliOptions{}, err
	}
	return opts, nil
}

func runPing(ctx context.Context, db *sql.DB, cfg mssql.RetryConfig) (time.Duration, error) {
	start := time.Now()
	err := mssql.RetryConnect(ctx, cfg, func(attemptCtx context.Context) error {
		return db.PingContext(attemptCtx)
	}, func(attempt, maxAttempts int, err error, wait time.Duration) {
		fmt.Fprintf(os.Stderr, "ping attempt %d/%d failed (%v); retrying in %s...\n", attempt, maxAttempts, err, wait)
	})
	return time.Since(start), err
}

func main() {
	log.SetFlags(0)

	opts, err := parseCLIOptions(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}

	connCfg, err := mssql.ParseConnConfig(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	retryCfg, err := mssql.ParseRetryConfig(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	// Sent as the connection's "app name"; read server-side from sys.dm_exec_sessions.program_name.
	programName := strings.TrimSpace(os.Getenv("MSSQL_PROGRAM_NAME"))

	if opts.Ping {
		pingSigCtx, pingStop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer pingStop()

		pingDB, err := openMSSQLDB(connCfg, programName)
		if err != nil {
			log.Fatalf("failed to open mssql connection: %v", err)
		}
		defer pingDB.Close()

		elapsed, err := runPing(pingSigCtx, pingDB, retryCfg)
		if err != nil {
			log.Fatalf("ping failed | driver=%s | elapsed=%s | error=%v", driverName(), elapsed.Round(time.Millisecond), err)
		}
		fmt.Printf("ping ok | driver=%s | elapsed=%s\n", driverName(), elapsed.Round(time.Millisecond))
		return
	}

	concurrency, concurrencyExplicit, err := parseConcurrencyEnv(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	duration, err := mssql.ParseDurationEnv(os.Getenv, "MSSQL_DURATION", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	fetchRows, err := mssql.ParseNonNegativeIntEnv(os.Getenv, "MSSQL_FETCH_ROWS", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	scanMode, err := parseScanMode(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	partitionMode, err := parsePartitionMode(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	partitionKey := strings.TrimSpace(os.Getenv("MSSQL_PARTITION_KEY"))
	partitionChunks, err := mssql.ParsePositiveIntEnv(os.Getenv, "MSSQL_PARTITION_CHUNKS", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	excludeLobs, err := mssql.ParseBoolEnv(os.Getenv, "MSSQL_EXCLUDE_LOBS", false)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	nolock, err := mssql.ParseBoolEnv(os.Getenv, "MSSQL_NOLOCK", false)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	rawTable := strings.TrimSpace(os.Getenv("MSSQL_TABLE"))
	var tableRef string
	if rawTable != "" {
		tableRef, err = mssql.FormatTableRef(rawTable, "MSSQL_TABLE")
		if err != nil {
			log.Fatalf("configuration error: %v", err)
		}
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := openMSSQLDB(connCfg, programName)
	if err != nil {
		log.Fatalf("failed to open mssql connection: %v", err)
	}
	defer db.Close()

	db.SetConnMaxLifetime(5 * time.Minute)

	// Warm up with a pooled connection rather than db.PingContext, retrying to
	// allow auto-paused databases (e.g. Azure SQL Serverless) time to resume.
	warmErr := mssql.RetryConnect(sigCtx, retryCfg, func(attemptCtx context.Context) error {
		conn, dialErr := db.Conn(attemptCtx)
		if dialErr != nil {
			return dialErr
		}
		return conn.Close()
	}, func(attempt, maxAttempts int, err error, wait time.Duration) {
		fmt.Fprintf(os.Stderr, "connect attempt %d/%d failed (%v); retrying in %s...\n", attempt, maxAttempts, err, wait)
	})
	if warmErr != nil {
		log.Fatalf("failed to connect to mssql database: %v", warmErr)
	}

	if !concurrencyExplicit {
		limit, limitErr := mssql.QueryUserConnectionsLimit(sigCtx, db)
		if limitErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to query user connections (%v); falling back to default concurrency=%d\n", limitErr, defaultConcurrency)
		} else if limit > 0 && limit < defaultConcurrency {
			concurrency = limit
			fmt.Printf("auto-detected concurrency=%d (capped by sys.configurations user connections=%d)\n", concurrency, limit)
		}
	}

	db.SetMaxOpenConns(concurrency)
	db.SetMaxIdleConns(concurrency)

	durationLabel := "unlimited"
	if duration > 0 {
		durationLabel = duration.String()
	}
	fetchRowsLabel := "unlimited"
	if fetchRows > 0 {
		fetchRowsLabel = strconv.Itoa(fetchRows)
	}

	var dbName, schemaName, tableName string
	if tableRef != "" {
		dbName, schemaName, tableName = mssql.ParseTableParts(tableRef)
		if dbName == "" {
			dbName = connCfg.Database
		}
		fmt.Printf("driver=%s | target table (from MSSQL_TABLE): %s | packet_size=%d | scan_mode=%s | partition_mode=%s | nolock=%t | fetch_rows=%s | concurrency=%d | duration=%s\n",
			driverName(), tableRef, connCfg.PacketSize, scanMode, partitionMode, nolock, fetchRowsLabel, concurrency, durationLabel)
	} else {
		discoverCtx, discoverCancel := context.WithTimeout(context.Background(), 45*time.Second)
		cand, colCount, err := discoverWidestReadableTable(discoverCtx, db, minDiscoverRows(fetchRows), nolock)
		discoverCancel()
		if err != nil {
			log.Fatalf("auto-discovery error: %v", err)
		}
		dbName = connCfg.Database
		schemaName = cand.SchemaName
		tableName = cand.TableName
		tableRef = mssql.QuoteIdent(cand.SchemaName) + "." + mssql.QuoteIdent(cand.TableName)
		fmt.Printf("driver=%s | target table (auto-discovered widest): %s | columns=%d | total_width=%d | est_rows=%d | avg_row_len=%d | packet_size=%d | scan_mode=%s | partition_mode=%s | nolock=%t | fetch_rows=%s | concurrency=%d | duration=%s\n",
			driverName(), tableRef, colCount, cand.TotalWidth, cand.EstRows, cand.AvgRowLen, connCfg.PacketSize, scanMode, partitionMode, nolock, fetchRowsLabel, concurrency, durationLabel)
	}

	if excludeLobs || partitionMode != "none" {
		if schemaName == "" {
			metaCtx, metaCancel := context.WithTimeout(context.Background(), 10*time.Second)
			resolvedSchema, err := mssql.ResolveCurrentSchema(metaCtx, db)
			metaCancel()
			if err != nil {
				schemaName = "dbo"
			} else {
				schemaName = resolvedSchema
			}
		}
		_ = tableName
	}

	var columnsExpr string
	if excludeLobs {
		colCtx, colCancel := context.WithTimeout(context.Background(), 15*time.Second)
		nonLobCols, skipped, err := mssql.ResolveNonLobColumns(colCtx, db, dbName, tableRef)
		colCancel()
		if err != nil {
			log.Fatalf("failed to resolve non-LOB columns: %v", err)
		}
		columnsExpr = nonLobCols
		fmt.Printf("exclude_lobs=true | skipped_lob_columns=%d\n", skipped)
	}

	resolvedMode, chunks, whereClause, keyCol, partErr := resolvePartitionChunks(
		partitionMode,
		func() ([]queryChunk, string, error) {
			chunkCtx, chunkCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer chunkCancel()
			return discoverNativePartitionChunks(chunkCtx, db, dbName, tableRef)
		},
		func() ([]queryChunk, string, string, error) {
			targetChunks := defaultRangeChunkCount(partitionChunks, concurrency)
			chunkCtx, chunkCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer chunkCancel()
			return discoverRangeChunks(chunkCtx, db, dbName, tableRef, partitionKey, targetChunks, nolock)
		},
	)
	prefixLabel := ""
	if partitionMode == "auto" && resolvedMode != "none" {
		prefixLabel = "auto -> "
	}
	switch resolvedMode {
	case "native":
		fmt.Printf("%spartition_mode=native | native_partitions=%d\n", prefixLabel, len(chunks))
	case "range":
		fmt.Printf("%spartition_mode=range | partition_key=%s | range_chunks=%d\n", prefixLabel, mssql.QuoteIdent(keyCol), len(chunks))
	default:
		if partitionMode != "none" {
			fmt.Fprintf(os.Stderr, "warning: partition discovery (%s) failed (%v); falling back to partition_mode=none\n", partitionMode, partErr)
		}
	}
	partitionMode = resolvedMode
	_ = schemaName

	query := buildSelectQuery(tableRef, columnsExpr, whereClause, fetchRows, nolock)
	fmt.Printf("query: %s\n", query)

	var counters benchCounters
	var chunkSeq atomic.Uint64

	var ctx context.Context
	var cancel context.CancelFunc
	if duration > 0 {
		ctx, cancel = context.WithTimeout(sigCtx, duration)
	} else {
		ctx, cancel = context.WithCancel(sigCtx)
	}
	defer cancel()

	startTime := time.Now()

	var statsWG sync.WaitGroup
	statsWG.Add(1)
	// Report Rows/s and QPS every second
	go func() {
		defer statsWG.Done()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		var prevRows, prevQueries, prevErrors uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				curRows := counters.totalRows.Load()
				curQueries := counters.totalQueries.Load()
				curErrors := counters.totalErrors.Load()
				fmt.Printf("time=%s | rows/s=%d | qps=%d | err/s=%d | total_rows=%d | total_errors=%d\n",
					time.Now().Format("15:04:05"),
					curRows-prevRows,
					curQueries-prevQueries,
					curErrors-prevErrors,
					curRows,
					curErrors,
				)
				prevRows = curRows
				prevQueries = curQueries
				prevErrors = curErrors
			}
		}
	}()

	wCfg := workerConfig{
		Query:    query,
		ScanMode: scanMode,
		Chunks:   chunks,
		ChunkSeq: &chunkSeq,
	}

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runWorker(ctx, db, wCfg, &counters)
		}()
	}

	wg.Wait()
	cancel()
	statsWG.Wait()

	elapsed := time.Since(startTime).Seconds()
	finalRows := counters.totalRows.Load()
	finalQueries := counters.totalQueries.Load()
	finalErrors := counters.totalErrors.Load()
	var avgRowsPerSec, avgQPS float64
	if elapsed > 0 {
		avgRowsPerSec = float64(finalRows) / elapsed
		avgQPS = float64(finalQueries) / elapsed
	}
	fmt.Printf("summary | elapsed=%.2fs | total_rows=%d | total_queries=%d | total_errors=%d | avg_rows/s=%.2f | avg_qps=%.2f\n",
		elapsed, finalRows, finalQueries, finalErrors, avgRowsPerSec, avgQPS,
	)
}
