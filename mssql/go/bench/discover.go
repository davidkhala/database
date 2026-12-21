package bench

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/davidkhala/mssql-go"
)

type tableCandidate struct {
	SchemaName  string
	TableName   string
	ColumnCount int64
	TotalWidth  int64
	EstRows     int64
	AvgRowLen   int64
}

func minDiscoverRows(fetchRows int) int {
	if fetchRows > DefaultMinDiscoverRows {
		return fetchRows
	}
	return DefaultMinDiscoverRows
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
