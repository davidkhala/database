package bench

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

type benchCounters struct {
	errW         io.Writer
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
		fmt.Fprintf(c.errW, "first %s error: %v\n", stage, err)
	})
}

type workerConfig struct {
	Query    string
	ScanMode ScanMode
	Chunks   []queryChunk
	ChunkSeq *atomic.Uint64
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

		if cfg.ScanMode == ScanUnbox && ptrs == nil {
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
			if cfg.ScanMode == ScanUnbox {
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

		if cfg.ScanMode == ScanDriver {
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
