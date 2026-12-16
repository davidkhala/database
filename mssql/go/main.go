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
	"unicode"
)

const (
	defaultConcurrency          = 16
	defaultMinDiscoverRows      = 10000
	rowFlushBatch               = 1024
	defaultConnectTimeout       = 15 * time.Second
	defaultConnectRetries       = 12
	defaultConnectRetryInterval = 10 * time.Second
)

type tableCandidate struct {
	SchemaName  string
	TableName   string
	ColumnCount int64
	TotalWidth  int64
	EstRows     int64
	AvgRowLen   int64
}

type connConfig struct {
	DSN                string
	User               string
	Password           string
	Host               string
	Port               int
	Instance           string
	Database           string
	ReadOnly           bool
	AppName            string
	PacketSize         int
	PacketSizeExplicit bool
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

func parseConnConfig(getenv func(string) string) (connConfig, error) {
	rawPacketSize := strings.TrimSpace(getenv("MSSQL_PACKET_SIZE"))
	packetSize, err := parsePositiveIntEnv(getenv, "MSSQL_PACKET_SIZE", defaultPacketSize)
	if err != nil {
		return connConfig{}, err
	}
	if packetSize < minPacketSize || packetSize > maxPacketSize {
		return connConfig{}, fmt.Errorf("invalid MSSQL_PACKET_SIZE %d: must be between %d and %d", packetSize, minPacketSize, maxPacketSize)
	}

	readOnly, err := parseBoolEnv(getenv, "MSSQL_READONLY", false)
	if err != nil {
		return connConfig{}, err
	}

	appName := strings.TrimSpace(getenv("MSSQL_APP_NAME"))
	if appName == "" {
		appName = defaultAppName
	}

	cfg := connConfig{
		ReadOnly:           readOnly,
		AppName:            appName,
		PacketSize:         packetSize,
		PacketSizeExplicit: rawPacketSize != "",
	}

	if dsn := strings.TrimSpace(getenv("MSSQL_DSN")); dsn != "" {
		cfg.DSN = dsn
		return cfg, nil
	}

	user := strings.TrimSpace(getenv("MSSQL_USER"))
	password := getenv("MSSQL_PASSWORD")
	host := strings.TrimSpace(getenv("MSSQL_HOST"))
	if host == "" {
		host = "localhost"
	}
	instance := strings.TrimSpace(getenv("MSSQL_INSTANCE"))
	database := strings.TrimSpace(getenv("MSSQL_DATABASE"))

	portStr := strings.TrimSpace(getenv("MSSQL_PORT"))
	var port int
	if portStr == "" {
		if instance == "" {
			port = 1433
		}
	} else {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return connConfig{}, fmt.Errorf("invalid MSSQL_PORT %q: must be an integer between 1 and 65535", portStr)
		}
		port = p
	}

	var missing []string
	if user == "" {
		missing = append(missing, "MSSQL_USER")
	}
	if password == "" {
		missing = append(missing, "MSSQL_PASSWORD")
	}
	if len(missing) > 0 {
		return connConfig{}, fmt.Errorf("missing required environment variables: %s (or set MSSQL_DSN)", strings.Join(missing, ", "))
	}

	cfg.User = user
	cfg.Password = password
	cfg.Host = host
	cfg.Port = port
	cfg.Instance = instance
	cfg.Database = database
	return cfg, nil
}

func quoteMSSQLIdent(ident string) string {
	return "[" + strings.ReplaceAll(ident, "]", "]]") + "]"
}

func unquoteMSSQLIdent(ident string) string {
	s := strings.TrimSpace(ident)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && len(s) >= 2 {
		return strings.ReplaceAll(s[1:len(s)-1], "]]", "]")
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func splitDotParts(raw string) ([]string, error) {
	var parts []string
	var cur strings.Builder
	inBrackets := false
	inQuotes := false

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inBrackets {
			cur.WriteByte(ch)
			if ch == ']' {
				if i+1 < len(raw) && raw[i+1] == ']' {
					cur.WriteByte(raw[i+1])
					i++
				} else {
					inBrackets = false
				}
			}
			continue
		}
		if inQuotes {
			cur.WriteByte(ch)
			if ch == '"' {
				if i+1 < len(raw) && raw[i+1] == '"' {
					cur.WriteByte(raw[i+1])
					i++
				} else {
					inQuotes = false
				}
			}
			continue
		}

		switch ch {
		case '[':
			inBrackets = true
			cur.WriteByte(ch)
		case '"':
			inQuotes = true
			cur.WriteByte(ch)
		case '.':
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	if inBrackets || inQuotes {
		return nil, fmt.Errorf("unclosed quoted identifier in %q", raw)
	}
	parts = append(parts, cur.String())
	return parts, nil
}

func formatIdentPart(raw, envName string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("invalid %s %q: empty identifier", envName, raw)
	}
	if strings.HasPrefix(p, "[") && strings.HasSuffix(p, "]") && len(p) >= 2 {
		inner := strings.ReplaceAll(p[1:len(p)-1], "]]", "]")
		if inner == "" {
			return "", fmt.Errorf("invalid %s %q: empty bracketed identifier", envName, raw)
		}
		return quoteMSSQLIdent(inner), nil
	}
	if strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) && len(p) >= 2 {
		inner := strings.ReplaceAll(p[1:len(p)-1], `""`, `"`)
		if inner == "" {
			return "", fmt.Errorf("invalid %s %q: empty quoted identifier", envName, raw)
		}
		return quoteMSSQLIdent(inner), nil
	}
	for _, r := range p {
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("invalid %s %q: unquoted identifier cannot contain whitespace", envName, raw)
		}
	}
	for _, bad := range []string{";", `'`, `"`, "[", "]", "--", "/*", "*/"} {
		if strings.Contains(p, bad) {
			return "", fmt.Errorf("invalid %s %q: disallowed token %q", envName, raw, bad)
		}
	}
	return quoteMSSQLIdent(p), nil
}

func formatTableRef(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("MSSQL_TABLE cannot be empty")
	}
	parts, err := splitDotParts(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid MSSQL_TABLE %q: %w", raw, err)
	}
	if len(parts) > 3 {
		return "", fmt.Errorf("invalid MSSQL_TABLE %q: expected TABLE, SCHEMA.TABLE, or DATABASE.SCHEMA.TABLE", raw)
	}

	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		q, err := formatIdentPart(part, "MSSQL_TABLE")
		if err != nil {
			return "", err
		}
		quoted = append(quoted, q)
	}
	return strings.Join(quoted, "."), nil
}

func parseTableParts(tableRef string) (dbName, schemaName, tableName string) {
	parts, err := splitDotParts(tableRef)
	if err != nil {
		return "", "", unquoteMSSQLIdent(tableRef)
	}
	switch len(parts) {
	case 3:
		return unquoteMSSQLIdent(parts[0]), unquoteMSSQLIdent(parts[1]), unquoteMSSQLIdent(parts[2])
	case 2:
		return "", unquoteMSSQLIdent(parts[0]), unquoteMSSQLIdent(parts[1])
	default:
		return "", "", unquoteMSSQLIdent(parts[0])
	}
}

func catalogPrefix(dbName string) string {
	if dbName == "" {
		return ""
	}
	return quoteMSSQLIdent(dbName) + "."
}

func parsePositiveIntEnv(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a positive integer", key, raw)
	}
	return v, nil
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

func parseNonNegativeIntEnv(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a non-negative integer", key, raw)
	}
	return v, nil
}

func parseDurationEnv(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a non-negative duration (e.g. 0, 30s, 1m)", key, raw)
	}
	return d, nil
}

func parseBoolEnv(getenv func(string) string, key string, def bool) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(getenv(key)))
	if raw == "" {
		return def, nil
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid %s %q: must be true/false or 1/0", key, raw)
	}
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
		tableRef := quoteMSSQLIdent(cand.SchemaName) + "." + quoteMSSQLIdent(cand.TableName)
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

func resolveCurrentSchema(ctx context.Context, db *sql.DB) (string, error) {
	var schema sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT SCHEMA_NAME()").Scan(&schema); err != nil {
		return "", err
	}
	s := strings.TrimSpace(schema.String)
	if s == "" {
		return "dbo", nil
	}
	return s, nil
}

func queryUserConnectionsLimit(ctx context.Context, db *sql.DB) (int, error) {
	qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var limit sql.NullInt64
	err := db.QueryRowContext(qCtx, "SELECT CAST(value_in_use AS INT) FROM sys.configurations WHERE name = N'user connections'").Scan(&limit)
	if err != nil {
		return 0, err
	}
	if !limit.Valid || limit.Int64 <= 0 {
		return 0, nil
	}
	return int(limit.Int64), nil
}

func resolveNonLobColumns(ctx context.Context, db *sql.DB, dbName, tableRef string) (string, int, error) {
	prefix := catalogPrefix(dbName)
	query := fmt.Sprintf(`
SELECT c.name, ty.name, c.max_length
FROM %ssys.columns c
JOIN %ssys.types ty ON ty.user_type_id = c.system_type_id
WHERE c.object_id = OBJECT_ID(@p1)
ORDER BY c.column_id`, prefix, prefix)

	rows, err := db.QueryContext(ctx, query, tableRef)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()

	var cols []string
	var skipped int
	for rows.Next() {
		var colName, typeName string
		var maxLength int16
		if err := rows.Scan(&colName, &typeName, &maxLength); err != nil {
			return "", 0, err
		}
		if maxLength < 0 {
			skipped++
			continue
		}
		switch strings.ToLower(strings.TrimSpace(typeName)) {
		case "text", "ntext", "image", "xml":
			skipped++
		default:
			cols = append(cols, quoteMSSQLIdent(colName))
		}
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if len(cols) == 0 {
		return "", skipped, fmt.Errorf("table %s has no non-LOB columns", tableRef)
	}
	return strings.Join(cols, ", "), skipped, nil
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
	prefix := catalogPrefix(dbName)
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
	prefix := catalogPrefix(dbName)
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
		keyCol, err = validateRangeKeyColumn(ctx, db, dbName, tableRef, unquoteMSSQLIdent(explicitKey))
	} else {
		keyCol, err = discoverRangeKeyColumn(ctx, db, dbName, tableRef)
	}
	if err != nil {
		return nil, "", "", err
	}

	quotedKey := quoteMSSQLIdent(keyCol)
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
	prefix := catalogPrefix(dbName)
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

	whereClause := fmt.Sprintf("%s$PARTITION.%s(%s) = @p1", prefix, quoteMSSQLIdent(pfName), quoteMSSQLIdent(partCol))
	return chunks, whereClause, nil
}

func buildSelectQuery(tableRef, columnsExpr, whereClause string, fetchRows, maxdop int, nolock bool) string {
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
	if maxdop > 0 {
		query += fmt.Sprintf(" OPTION (MAXDOP %d)", maxdop)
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

type retryConfig struct {
	Timeout  time.Duration
	Retries  int
	Interval time.Duration
}

func parseRetryConfig(getenv func(string) string) (retryConfig, error) {
	timeout, err := parseDurationEnv(getenv, "MSSQL_CONNECT_TIMEOUT", defaultConnectTimeout)
	if err != nil {
		return retryConfig{}, err
	}
	if timeout <= 0 {
		return retryConfig{}, fmt.Errorf("invalid MSSQL_CONNECT_TIMEOUT %q: must be a positive duration", getenv("MSSQL_CONNECT_TIMEOUT"))
	}
	retries, err := parseNonNegativeIntEnv(getenv, "MSSQL_CONNECT_RETRIES", defaultConnectRetries)
	if err != nil {
		return retryConfig{}, err
	}
	interval, err := parseDurationEnv(getenv, "MSSQL_CONNECT_RETRY_INTERVAL", defaultConnectRetryInterval)
	if err != nil {
		return retryConfig{}, err
	}
	return retryConfig{
		Timeout:  timeout,
		Retries:  retries,
		Interval: interval,
	}, nil
}

func retryConnect(
	ctx context.Context,
	cfg retryConfig,
	attemptFn func(context.Context) error,
	onRetry func(attempt, maxAttempts int, err error, wait time.Duration),
) error {
	maxAttempts := cfg.Retries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		err := attemptFn(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == maxAttempts {
			return fmt.Errorf("failed after %d attempt(s): %w", maxAttempts, err)
		}
		if onRetry != nil {
			onRetry(attempt, maxAttempts, err, cfg.Interval)
		}
		if cfg.Interval > 0 {
			timer := time.NewTimer(cfg.Interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

func runPing(ctx context.Context, db *sql.DB, cfg retryConfig) (time.Duration, error) {
	start := time.Now()
	err := retryConnect(ctx, cfg, func(attemptCtx context.Context) error {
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

	connCfg, err := parseConnConfig(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	retryCfg, err := parseRetryConfig(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	if opts.Ping {
		pingSigCtx, pingStop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer pingStop()

		pingDB, err := openMSSQLDB(connCfg)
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
	duration, err := parseDurationEnv(os.Getenv, "MSSQL_DURATION", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	fetchRows, err := parseNonNegativeIntEnv(os.Getenv, "MSSQL_FETCH_ROWS", 0)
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
	partitionChunks, err := parsePositiveIntEnv(os.Getenv, "MSSQL_PARTITION_CHUNKS", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	excludeLobs, err := parseBoolEnv(os.Getenv, "MSSQL_EXCLUDE_LOBS", false)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	maxdop, err := parseNonNegativeIntEnv(os.Getenv, "MSSQL_MAXDOP", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	nolock, err := parseBoolEnv(os.Getenv, "MSSQL_NOLOCK", false)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	rawTable := strings.TrimSpace(os.Getenv("MSSQL_TABLE"))
	var tableRef string
	if rawTable != "" {
		tableRef, err = formatTableRef(rawTable)
		if err != nil {
			log.Fatalf("configuration error: %v", err)
		}
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := openMSSQLDB(connCfg)
	if err != nil {
		log.Fatalf("failed to open mssql connection: %v", err)
	}
	defer db.Close()

	db.SetConnMaxLifetime(5 * time.Minute)

	// Warm up with a pooled connection rather than db.PingContext, retrying to
	// allow auto-paused databases (e.g. Azure SQL Serverless) time to resume.
	warmErr := retryConnect(sigCtx, retryCfg, func(attemptCtx context.Context) error {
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
		limit, limitErr := queryUserConnectionsLimit(sigCtx, db)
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
		dbName, schemaName, tableName = parseTableParts(tableRef)
		if dbName == "" {
			dbName = connCfg.Database
		}
		fmt.Printf("driver=%s | target table (from MSSQL_TABLE): %s | packet_size=%d | scan_mode=%s | partition_mode=%s | maxdop=%d | nolock=%t | fetch_rows=%s | concurrency=%d | duration=%s\n",
			driverName(), tableRef, connCfg.PacketSize, scanMode, partitionMode, maxdop, nolock, fetchRowsLabel, concurrency, durationLabel)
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
		tableRef = quoteMSSQLIdent(cand.SchemaName) + "." + quoteMSSQLIdent(cand.TableName)
		fmt.Printf("driver=%s | target table (auto-discovered widest): %s | columns=%d | total_width=%d | est_rows=%d | avg_row_len=%d | packet_size=%d | scan_mode=%s | partition_mode=%s | maxdop=%d | nolock=%t | fetch_rows=%s | concurrency=%d | duration=%s\n",
			driverName(), tableRef, colCount, cand.TotalWidth, cand.EstRows, cand.AvgRowLen, connCfg.PacketSize, scanMode, partitionMode, maxdop, nolock, fetchRowsLabel, concurrency, durationLabel)
	}

	if excludeLobs || partitionMode != "none" {
		if schemaName == "" {
			metaCtx, metaCancel := context.WithTimeout(context.Background(), 10*time.Second)
			resolvedSchema, err := resolveCurrentSchema(metaCtx, db)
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
		nonLobCols, skipped, err := resolveNonLobColumns(colCtx, db, dbName, tableRef)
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
		fmt.Printf("%spartition_mode=range | partition_key=%s | range_chunks=%d\n", prefixLabel, quoteMSSQLIdent(keyCol), len(chunks))
	default:
		if partitionMode != "none" {
			fmt.Fprintf(os.Stderr, "warning: partition discovery (%s) failed (%v); falling back to partition_mode=none\n", partitionMode, partErr)
		}
	}
	partitionMode = resolvedMode
	_ = schemaName

	query := buildSelectQuery(tableRef, columnsExpr, whereClause, fetchRows, maxdop, nolock)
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
