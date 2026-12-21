package bench

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/davidkhala/mssql-go"
)

type queryChunk struct {
	Args []any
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
	mode PartitionMode,
	tryNative func() ([]queryChunk, string, error),
	tryRange func() ([]queryChunk, string, string, error),
) (resolvedMode PartitionMode, chunks []queryChunk, whereClause string, keyCol string, err error) {
	switch mode {
	case PartitionNone:
		return PartitionNone, nil, "", "", nil
	case PartitionNative:
		c, wc, nativeErr := tryNative()
		if nativeErr != nil {
			return PartitionNone, nil, "", "", nativeErr
		}
		if len(c) == 0 {
			return PartitionNone, nil, "", "", errors.New("no non-empty native partitions found")
		}
		return PartitionNative, c, wc, "", nil
	case PartitionRange:
		c, key, wc, rangeErr := tryRange()
		if rangeErr != nil {
			return PartitionNone, nil, "", "", rangeErr
		}
		if len(c) == 0 {
			return PartitionNone, nil, "", "", errors.New("no range chunks generated")
		}
		return PartitionRange, c, wc, key, nil
	case PartitionAuto:
		c, wc, nativeErr := tryNative()
		if nativeErr == nil && len(c) > 1 {
			return PartitionNative, c, wc, "", nil
		}
		rc, key, rwc, rangeErr := tryRange()
		if rangeErr == nil && len(rc) > 0 {
			return PartitionRange, rc, rwc, key, nil
		}
		if nativeErr != nil && rangeErr != nil {
			return PartitionNone, nil, "", "", fmt.Errorf("native: %v; range: %w", nativeErr, rangeErr)
		}
		if rangeErr != nil {
			return PartitionNone, nil, "", "", rangeErr
		}
		return PartitionNone, nil, "", "", errors.New("no partitions or range chunks available")
	default:
		return PartitionNone, nil, "", "", fmt.Errorf("unsupported partition mode %q", mode)
	}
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
