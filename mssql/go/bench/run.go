package bench

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidkhala/mssql-go"
)

// DriverName labels the underlying driver in log output.
const DriverName = "go-mssqldb"

// Summary is the final result of Run.
type Summary struct {
	Elapsed time.Duration
	Rows    uint64
	Queries uint64
	Errors  uint64
}

// Ping runs db.PingContext under retry and returns the elapsed time.
// Retry notices are written to errW.
func Ping(ctx context.Context, db *sql.DB, cfg mssql.RetryConfig, errW io.Writer) (time.Duration, error) {
	start := time.Now()
	err := mssql.RetryConnect(ctx, cfg, func(attemptCtx context.Context) error {
		return db.PingContext(attemptCtx)
	}, func(attempt, maxAttempts int, err error, wait time.Duration) {
		fmt.Fprintf(errW, "ping attempt %d/%d failed (%v); retrying in %s...\n", attempt, maxAttempts, err, wait)
	})
	return time.Since(start), err
}

// WarmUp acquires and releases a pooled connection under retry, allowing auto-paused databases
// (e.g. Azure SQL Serverless) time to resume. Retry notices are written to errW.
func WarmUp(ctx context.Context, db *sql.DB, cfg mssql.RetryConfig, errW io.Writer) error {
	return mssql.RetryConnect(ctx, cfg, func(attemptCtx context.Context) error {
		conn, err := db.Conn(attemptCtx)
		if err != nil {
			return err
		}
		return conn.Close()
	}, func(attempt, maxAttempts int, err error, wait time.Duration) {
		fmt.Fprintf(errW, "connect attempt %d/%d failed (%v); retrying in %s...\n", attempt, maxAttempts, err, wait)
	})
}

// Run executes the read-throughput benchmark on an already-connected db until ctx is done or
// opts.Duration elapses. Progress goes to out and warnings / first errors to errW.
func Run(ctx context.Context, db *sql.DB, opts Options, out, errW io.Writer) (Summary, error) {
	opts = opts.withDefaults()
	concurrency := opts.Concurrency

	if !opts.ConcurrencyExplicit {
		limit, limitErr := mssql.QueryUserConnectionsLimit(ctx, db)
		if limitErr != nil {
			fmt.Fprintf(errW, "warning: failed to query user connections (%v); falling back to default concurrency=%d\n", limitErr, DefaultConcurrency)
		} else if limit > 0 && limit < DefaultConcurrency {
			concurrency = limit
			fmt.Fprintf(out, "auto-detected concurrency=%d (capped by sys.configurations user connections=%d)\n", concurrency, limit)
		}
	}

	db.SetMaxOpenConns(concurrency)
	db.SetMaxIdleConns(concurrency)

	durationLabel := "unlimited"
	if opts.Duration > 0 {
		durationLabel = opts.Duration.String()
	}
	fetchRowsLabel := "unlimited"
	if opts.FetchRows > 0 {
		fetchRowsLabel = strconv.Itoa(opts.FetchRows)
	}

	tableRef := opts.Table
	dbName := opts.Database
	if tableRef != "" {
		parsedDB, _, _ := mssql.ParseTableParts(tableRef)
		if parsedDB != "" {
			dbName = parsedDB
		}
		fmt.Fprintf(out, "driver=%s | target table (from MSSQL_TABLE): %s | packet_size=%d | scan_mode=%s | partition_mode=%s | nolock=%t | fetch_rows=%s | concurrency=%d | duration=%s\n",
			DriverName, tableRef, opts.PacketSize, opts.ScanMode, opts.PartitionMode, opts.NoLock, fetchRowsLabel, concurrency, durationLabel)
	} else {
		discoverCtx, discoverCancel := context.WithTimeout(ctx, 45*time.Second)
		cand, colCount, err := discoverWidestReadableTable(discoverCtx, db, minDiscoverRows(opts.FetchRows), opts.NoLock)
		discoverCancel()
		if err != nil {
			return Summary{}, fmt.Errorf("auto-discovery error: %w", err)
		}
		tableRef = mssql.QuoteIdent(cand.SchemaName) + "." + mssql.QuoteIdent(cand.TableName)
		fmt.Fprintf(out, "driver=%s | target table (auto-discovered widest): %s | columns=%d | total_width=%d | est_rows=%d | avg_row_len=%d | packet_size=%d | scan_mode=%s | partition_mode=%s | nolock=%t | fetch_rows=%s | concurrency=%d | duration=%s\n",
			DriverName, tableRef, colCount, cand.TotalWidth, cand.EstRows, cand.AvgRowLen, opts.PacketSize, opts.ScanMode, opts.PartitionMode, opts.NoLock, fetchRowsLabel, concurrency, durationLabel)
	}

	var columnsExpr string
	if opts.ExcludeLobs {
		colCtx, colCancel := context.WithTimeout(ctx, 15*time.Second)
		nonLobCols, skipped, err := mssql.ResolveNonLobColumns(colCtx, db, dbName, tableRef)
		colCancel()
		if err != nil {
			return Summary{}, fmt.Errorf("failed to resolve non-LOB columns: %w", err)
		}
		columnsExpr = nonLobCols
		fmt.Fprintf(out, "exclude_lobs=true | skipped_lob_columns=%d\n", skipped)
	}

	resolvedMode, chunks, whereClause, keyCol, partErr := resolvePartitionChunks(
		opts.PartitionMode,
		func() ([]queryChunk, string, error) {
			chunkCtx, chunkCancel := context.WithTimeout(ctx, 30*time.Second)
			defer chunkCancel()
			return discoverNativePartitionChunks(chunkCtx, db, dbName, tableRef)
		},
		func() ([]queryChunk, string, string, error) {
			targetChunks := defaultRangeChunkCount(opts.PartitionChunks, concurrency)
			chunkCtx, chunkCancel := context.WithTimeout(ctx, 30*time.Second)
			defer chunkCancel()
			return discoverRangeChunks(chunkCtx, db, dbName, tableRef, opts.PartitionKey, targetChunks, opts.NoLock)
		},
	)
	prefixLabel := ""
	if opts.PartitionMode == PartitionAuto && resolvedMode != PartitionNone {
		prefixLabel = "auto -> "
	}
	switch resolvedMode {
	case PartitionNative:
		fmt.Fprintf(out, "%spartition_mode=native | native_partitions=%d\n", prefixLabel, len(chunks))
	case PartitionRange:
		fmt.Fprintf(out, "%spartition_mode=range | partition_key=%s | range_chunks=%d\n", prefixLabel, mssql.QuoteIdent(keyCol), len(chunks))
	default:
		if opts.PartitionMode != PartitionNone {
			fmt.Fprintf(errW, "warning: partition discovery (%s) failed (%v); falling back to partition_mode=none\n", opts.PartitionMode, partErr)
		}
	}

	query := buildSelectQuery(tableRef, columnsExpr, whereClause, opts.FetchRows, opts.NoLock)
	fmt.Fprintf(out, "query: %s\n", query)

	counters := benchCounters{errW: errW}
	var chunkSeq atomic.Uint64

	var runCtx context.Context
	var cancel context.CancelFunc
	if opts.Duration > 0 {
		runCtx, cancel = context.WithTimeout(ctx, opts.Duration)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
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
			case <-runCtx.Done():
				return
			case <-ticker.C:
				curRows := counters.totalRows.Load()
				curQueries := counters.totalQueries.Load()
				curErrors := counters.totalErrors.Load()
				fmt.Fprintf(out, "time=%s | rows/s=%d | qps=%d | err/s=%d | total_rows=%d | total_errors=%d\n",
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
		ScanMode: opts.ScanMode,
		Chunks:   chunks,
		ChunkSeq: &chunkSeq,
	}

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runWorker(runCtx, db, wCfg, &counters)
		}()
	}

	wg.Wait()
	cancel()
	statsWG.Wait()

	summary := Summary{
		Elapsed: time.Since(startTime),
		Rows:    counters.totalRows.Load(),
		Queries: counters.totalQueries.Load(),
		Errors:  counters.totalErrors.Load(),
	}
	var avgRowsPerSec, avgQPS float64
	if secs := summary.Elapsed.Seconds(); secs > 0 {
		avgRowsPerSec = float64(summary.Rows) / secs
		avgQPS = float64(summary.Queries) / secs
	}
	fmt.Fprintf(out, "summary | elapsed=%.2fs | total_rows=%d | total_queries=%d | total_errors=%d | avg_rows/s=%.2f | avg_qps=%.2f\n",
		summary.Elapsed.Seconds(), summary.Rows, summary.Queries, summary.Errors, avgRowsPerSec, avgQPS,
	)
	return summary, nil
}
