package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func envFromMap(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestParseConnConfig(t *testing.T) {
	cfg, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_USER":     "sa",
		"MSSQL_PASSWORD": "yourStrong(!)Password",
		"MSSQL_HOST":     "db.example.com",
		"MSSQL_DATABASE": "AdventureWorks",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig failed: %v", err)
	}
	if cfg.Port != 1433 {
		t.Fatalf("expected default Port=1433, got %d", cfg.Port)
	}
	if cfg.PacketSize != defaultPacketSize {
		t.Fatalf("expected default PacketSize=%d, got %d", defaultPacketSize, cfg.PacketSize)
	}
	if cfg.PacketSizeExplicit {
		t.Fatalf("expected PacketSizeExplicit=false")
	}
	if cfg.AppName != defaultAppName {
		t.Fatalf("expected default AppName=%q, got %q", defaultAppName, cfg.AppName)
	}

	// Named instance without port leaves Port=0
	cfgInst, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_USER":     "sa",
		"MSSQL_PASSWORD": "pw",
		"MSSQL_INSTANCE": "SQLEXPRESS",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig instance failed: %v", err)
	}
	if cfgInst.Port != 0 || cfgInst.Host != "localhost" {
		t.Fatalf("expected Port=0, Host=localhost, got Port=%d Host=%q", cfgInst.Port, cfgInst.Host)
	}

	// Missing required vars
	if _, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_HOST": "localhost",
	})); err == nil {
		t.Fatalf("expected error for missing MSSQL_USER/MSSQL_PASSWORD")
	}

	// Invalid MSSQL_PACKET_SIZE (< 512 or > 32767)
	for _, badPS := range []string{"256", "32768", "0", "-1", "abc"} {
		if _, err := parseConnConfig(envFromMap(map[string]string{
			"MSSQL_DSN":         "sqlserver://u:p@host:1433",
			"MSSQL_PACKET_SIZE": badPS,
		})); err == nil {
			t.Fatalf("expected error for MSSQL_PACKET_SIZE=%q", badPS)
		}
	}
}

func TestIdentifierAndTableRefFormatting(t *testing.T) {
	// Case preservation, 1/2/3-part refs, bracket/double-quote escaping
	cases := []struct {
		in   string
		want string
	}{
		{"Users", "[Users]"},
		{"dbo.SalesOrderDetail", "[dbo].[SalesOrderDetail]"},
		{"AdventureWorks.Sales.SalesOrderDetail", "[AdventureWorks].[Sales].[SalesOrderDetail]"},
		{`[My DB].[dbo].[My]Table]`, `[My DB].[dbo].[My]]Table]`},
		{`"MixedCase"."Table.Name"`, `[MixedCase].[Table.Name]`},
	}
	for _, tc := range cases {
		got, err := formatTableRef(tc.in)
		if err != nil {
			t.Fatalf("formatTableRef(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("formatTableRef(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{"", "a.b.c.d", "dbo.tbl;drop table x", "dbo.bad name", "[unclosed"} {
		if _, err := formatTableRef(bad); err == nil {
			t.Fatalf("expected formatTableRef(%q) to fail", bad)
		}
	}

	dbName, schemaName, tblName := parseTableParts("[AdventureWorks].[Sales].[OrderDetail]")
	if dbName != "AdventureWorks" || schemaName != "Sales" || tblName != "OrderDetail" {
		t.Fatalf("unexpected parseTableParts 3-part: %q %q %q", dbName, schemaName, tblName)
	}
	db2, sc2, tb2 := parseTableParts("[dbo].[Users]")
	if db2 != "" || sc2 != "dbo" || tb2 != "Users" {
		t.Fatalf("unexpected parseTableParts 2-part: %q %q %q", db2, sc2, tb2)
	}
	db3, sc3, tb3 := parseTableParts("[Users]")
	if db3 != "" || sc3 != "" || tb3 != "Users" {
		t.Fatalf("unexpected parseTableParts 1-part: %q %q %q", db3, sc3, tb3)
	}
}

func TestConfigParsersAndQueryBuilder(t *testing.T) {
	if m, err := parseScanMode(envFromMap(map[string]string{})); err != nil || m != "driver" {
		t.Fatalf("expected default scan mode driver, got %q, err=%v", m, err)
	}
	for _, valid := range []string{"driver", "sql", "unbox"} {
		if m, err := parseScanMode(envFromMap(map[string]string{"MSSQL_SCAN_MODE": valid})); err != nil || m != valid {
			t.Fatalf("expected scan mode %q, got %q, err=%v", valid, m, err)
		}
	}
	if _, err := parseScanMode(envFromMap(map[string]string{"MSSQL_SCAN_MODE": "invalid"})); err == nil {
		t.Fatalf("expected error for invalid scan mode")
	}

	if m, err := parsePartitionMode(envFromMap(map[string]string{})); err != nil || m != "none" {
		t.Fatalf("expected default partition mode none, got %q, err=%v", m, err)
	}
	for _, valid := range []string{"none", "auto", "range", "native"} {
		if m, err := parsePartitionMode(envFromMap(map[string]string{"MSSQL_PARTITION_MODE": valid})); err != nil || m != valid {
			t.Fatalf("expected partition mode %q, got %q, err=%v", valid, m, err)
		}
	}
	for _, invalid := range []string{"partition", "rowid", "bad"} {
		if _, err := parsePartitionMode(envFromMap(map[string]string{"MSSQL_PARTITION_MODE": invalid})); err == nil {
			t.Fatalf("expected error for invalid partition mode %q", invalid)
		}
	}

	if b, err := parseBoolEnv(envFromMap(map[string]string{"K": "true"}), "K", false); err != nil || !b {
		t.Fatalf("expected true, got %v, err=%v", b, err)
	}
	if _, err := parseBoolEnv(envFromMap(map[string]string{"K": "maybe"}), "K", false); err == nil {
		t.Fatalf("expected error for invalid bool")
	}

	q := buildSelectQuery(`[dbo].[Sales]`, `[ID], [Amount]`, `[ID] BETWEEN @p1 AND @p2`, 500, 8, true)
	want := `SELECT TOP (500) [ID], [Amount] FROM [dbo].[Sales] WITH (NOLOCK) WHERE [ID] BETWEEN @p1 AND @p2 OPTION (MAXDOP 8)`
	if q != want {
		t.Fatalf("unexpected query:\ngot:  %s\nwant: %s", q, want)
	}

	qPlain := buildSelectQuery(`[dbo].[EMP]`, "", "", 0, 0, false)
	if qPlain != `SELECT * FROM [dbo].[EMP]` {
		t.Fatalf("unexpected plain query: %s", qPlain)
	}
}

func TestResolvePartitionChunks(t *testing.T) {
	twoParts := []queryChunk{{Args: []any{int64(1)}}, {Args: []any{int64(2)}}}
	onePart := []queryChunk{{Args: []any{int64(1)}}}
	rangeChunks := []queryChunk{{Args: []any{int64(1), int64(10)}}, {Args: []any{int64(11), int64(20)}}}

	// none invokes neither callback
	mode, chunks, wc, key, err := resolvePartitionChunks("none",
		func() ([]queryChunk, string, error) {
			t.Fatal("tryNative should not be called for none")
			return nil, "", nil
		},
		func() ([]queryChunk, string, string, error) {
			t.Fatal("tryRange should not be called for none")
			return nil, "", "", nil
		},
	)
	if err != nil || mode != "none" || len(chunks) != 0 || wc != "" || key != "" {
		t.Fatalf("unexpected none result: mode=%s chunks=%d wc=%q key=%q err=%v", mode, len(chunks), wc, key, err)
	}

	// native success & fallback
	mode, chunks, wc, _, err = resolvePartitionChunks("native",
		func() ([]queryChunk, string, error) { return twoParts, "$PARTITION.pf(c) = @p1", nil },
		func() ([]queryChunk, string, string, error) { return nil, "", "", nil },
	)
	if err != nil || mode != "native" || len(chunks) != 2 || wc == "" {
		t.Fatalf("unexpected native success: mode=%s len=%d err=%v", mode, len(chunks), err)
	}
	mode, _, _, _, err = resolvePartitionChunks("native",
		func() ([]queryChunk, string, error) { return nil, "", errors.New("not partitioned") },
		func() ([]queryChunk, string, string, error) { return rangeChunks, "id", "id BETWEEN @p1 AND @p2", nil },
	)
	if err == nil || mode != "none" {
		t.Fatalf("expected native fallback to none, got mode=%s err=%v", mode, err)
	}

	// range success & fallback
	mode, chunks, wc, key, err = resolvePartitionChunks("range",
		func() ([]queryChunk, string, error) { return nil, "", nil },
		func() ([]queryChunk, string, string, error) { return rangeChunks, "id", "id BETWEEN @p1 AND @p2", nil },
	)
	if err != nil || mode != "range" || len(chunks) != 2 || key != "id" || wc == "" {
		t.Fatalf("unexpected range success: mode=%s len=%d key=%q err=%v", mode, len(chunks), key, err)
	}
	mode, _, _, _, err = resolvePartitionChunks("range",
		func() ([]queryChunk, string, error) { return nil, "", nil },
		func() ([]queryChunk, string, string, error) { return nil, "", "", errors.New("no int key") },
	)
	if err == nil || mode != "none" {
		t.Fatalf("expected range fallback to none, got mode=%s err=%v", mode, err)
	}

	// auto picks native when >= 2 partitions
	mode, chunks, _, _, err = resolvePartitionChunks("auto",
		func() ([]queryChunk, string, error) { return twoParts, "$PARTITION.pf(c) = @p1", nil },
		func() ([]queryChunk, string, string, error) {
			t.Fatal("tryRange should not be called when native has >= 2 partitions")
			return nil, "", "", nil
		},
	)
	if err != nil || mode != "native" || len(chunks) != 2 {
		t.Fatalf("expected auto->native, got mode=%s len=%d err=%v", mode, len(chunks), err)
	}

	// auto falls through to range when native has <= 1 partition or errors
	for _, nativeRes := range []struct {
		c   []queryChunk
		err error
	}{
		{c: onePart, err: nil},
		{c: nil, err: errors.New("not partitioned")},
	} {
		mode, chunks, _, key, err = resolvePartitionChunks("auto",
			func() ([]queryChunk, string, error) { return nativeRes.c, "$PARTITION.pf(c) = @p1", nativeRes.err },
			func() ([]queryChunk, string, string, error) { return rangeChunks, "id", "id BETWEEN @p1 AND @p2", nil },
		)
		if err != nil || mode != "range" || len(chunks) != 2 || key != "id" {
			t.Fatalf("expected auto->range, got mode=%s len=%d key=%q err=%v", mode, len(chunks), key, err)
		}
	}

	// auto falls back to none when both fail
	mode, _, _, _, err = resolvePartitionChunks("auto",
		func() ([]queryChunk, string, error) { return nil, "", errors.New("no partitions") },
		func() ([]queryChunk, string, string, error) { return nil, "", "", errors.New("no int key") },
	)
	if err == nil || mode != "none" {
		t.Fatalf("expected auto->none on double failure, got mode=%s err=%v", mode, err)
	}
}

func TestSplitIntRange(t *testing.T) {
	// Single value
	single := splitIntRange(42, 42, 8)
	if len(single) != 1 || single[0].Args[0].(int64) != 42 || single[0].Args[1].(int64) != 42 {
		t.Fatalf("unexpected single range: %#v", single)
	}

	// Fewer values than chunks
	small := splitIntRange(1, 3, 10)
	if len(small) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(small))
	}
	for i, c := range small {
		want := int64(i + 1)
		if c.Args[0].(int64) != want || c.Args[1].(int64) != want {
			t.Fatalf("chunk %d: got [%v, %v], want [%d, %d]", i, c.Args[0], c.Args[1], want, want)
		}
	}

	// Negative to positive contiguous coverage
	negPos := splitIntRange(-5, 4, 3)
	if len(negPos) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(negPos))
	}
	if negPos[0].Args[0].(int64) != -5 || negPos[len(negPos)-1].Args[1].(int64) != 4 {
		t.Fatalf("unexpected endpoints: %#v", negPos)
	}
	for i := 1; i < len(negPos); i++ {
		prevEnd := negPos[i-1].Args[1].(int64)
		curStart := negPos[i].Args[0].(int64)
		if curStart != prevEnd+1 {
			t.Fatalf("gap or overlap between chunk %d (%d) and %d (%d)", i-1, prevEnd, i, curStart)
		}
	}

	// Extreme int64 bounds without overflow
	extreme := splitIntRange(math.MinInt64, math.MaxInt64, 4)
	if len(extreme) != 4 {
		t.Fatalf("expected 4 chunks, got %d", len(extreme))
	}
	if extreme[0].Args[0].(int64) != math.MinInt64 || extreme[3].Args[1].(int64) != math.MaxInt64 {
		t.Fatalf("unexpected extreme endpoints: %#v", extreme)
	}
	for i := 1; i < len(extreme); i++ {
		prevEnd := extreme[i-1].Args[1].(int64)
		curStart := extreme[i].Args[0].(int64)
		if curStart != prevEnd+1 {
			t.Fatalf("extreme gap/overlap at %d: prevEnd=%d curStart=%d", i, prevEnd, curStart)
		}
	}
}

type mockConnector struct {
	rowsPerQuery int
	maxQueries   int
	queriesRun   atomic.Int64
	mu           sync.Mutex
	seenArgs     [][]driver.NamedValue
	cancelAfter  context.CancelFunc
}

func (m *mockConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockConn{m: m}, nil
}

func (m *mockConnector) Driver() driver.Driver { return nil }

type mockConn struct{ m *mockConnector }

func (c *mockConn) Prepare(query string) (driver.Stmt, error) {
	return &mockStmt{m: c.m}, nil
}
func (c *mockConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return &mockStmt{m: c.m}, nil
}
func (c *mockConn) Close() error              { return nil }
func (c *mockConn) Begin() (driver.Tx, error) { return nil, nil }

type mockStmt struct{ m *mockConnector }

func (s *mockStmt) Close() error                               { return nil }
func (s *mockStmt) NumInput() int                              { return -1 }
func (s *mockStmt) Exec([]driver.Value) (driver.Result, error) { return nil, nil }
func (s *mockStmt) Query([]driver.Value) (driver.Rows, error)  { return nil, nil }
func (s *mockStmt) CheckNamedValue(nv *driver.NamedValue) error {
	return nil
}
func (s *mockStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	n := int(s.m.queriesRun.Add(1))
	if n > s.m.maxQueries {
		if s.m.cancelAfter != nil {
			s.m.cancelAfter()
		}
		return nil, context.Canceled
	}
	s.m.mu.Lock()
	cp := make([]driver.NamedValue, len(args))
	copy(cp, args)
	s.m.seenArgs = append(s.m.seenArgs, cp)
	s.m.mu.Unlock()

	return &mockRows{total: s.m.rowsPerQuery}, nil
}

type mockRows struct {
	total int
	pos   int
}

func (r *mockRows) Columns() []string { return []string{"C1", "C2"} }
func (r *mockRows) Close() error      { return nil }
func (r *mockRows) Next(dest []driver.Value) error {
	if r.pos >= r.total {
		return io.EOF
	}
	r.pos++
	dest[0] = int64(r.pos)
	dest[1] = "val"
	return nil
}

func TestRunWorkerModes(t *testing.T) {
	for _, tc := range []struct {
		mode         string
		rowsPerQuery int
		maxQueries   int
	}{
		{mode: "driver", rowsPerQuery: 2500, maxQueries: 2},
		{mode: "sql", rowsPerQuery: 300, maxQueries: 3},
		{mode: "unbox", rowsPerQuery: 1025, maxQueries: 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			mc := &mockConnector{
				rowsPerQuery: tc.rowsPerQuery,
				maxQueries:   tc.maxQueries,
				cancelAfter:  cancel,
			}
			db := sql.OpenDB(mc)
			defer db.Close()

			var counters benchCounters
			var chunkSeq atomic.Uint64
			cfg := workerConfig{
				Query:    "SELECT [C1], [C2] FROM [dbo].[T] WHERE [ID] BETWEEN @p1 AND @p2",
				ScanMode: tc.mode,
				Chunks: []queryChunk{
					{Args: []any{int64(1), int64(100)}},
					{Args: []any{int64(101), int64(200)}},
				},
				ChunkSeq: &chunkSeq,
			}

			runWorker(ctx, db, cfg, &counters)

			wantRows := uint64(tc.rowsPerQuery * tc.maxQueries)
			if got := counters.totalRows.Load(); got != wantRows {
				t.Fatalf("mode=%s: expected %d rows, got %d (errors=%d)", tc.mode, wantRows, got, counters.totalErrors.Load())
			}
			if got := counters.totalErrors.Load(); got != 0 {
				t.Fatalf("mode=%s: unexpected errors: %d", tc.mode, got)
			}

			mc.mu.Lock()
			defer mc.mu.Unlock()
			if len(mc.seenArgs) != tc.maxQueries {
				t.Fatalf("mode=%s: expected %d queries, got %d", tc.mode, tc.maxQueries, len(mc.seenArgs))
			}
			if len(mc.seenArgs[0]) != 2 || mc.seenArgs[0][0].Value != int64(1) || mc.seenArgs[0][1].Value != int64(100) {
				t.Fatalf("mode=%s: unexpected chunk bind args: %#v", tc.mode, mc.seenArgs[0])
			}
			if tc.maxQueries > 1 {
				if len(mc.seenArgs[1]) != 2 || mc.seenArgs[1][0].Value != int64(101) || mc.seenArgs[1][1].Value != int64(200) {
					t.Fatalf("mode=%s: unexpected second chunk bind args: %#v", tc.mode, mc.seenArgs[1])
				}
			}
		})
	}
}

func TestMinDiscoverRows(t *testing.T) {
	for _, tc := range []struct {
		fetchRows int
		want      int
	}{
		{fetchRows: 0, want: 10000},
		{fetchRows: 500, want: 10000},
		{fetchRows: 10000, want: 10000},
		{fetchRows: 50000, want: 50000},
	} {
		if got := minDiscoverRows(tc.fetchRows); got != tc.want {
			t.Fatalf("minDiscoverRows(%d) = %d, want %d", tc.fetchRows, got, tc.want)
		}
	}
}

func TestParseCLIOptions(t *testing.T) {
	opts, err := parseCLIOptions([]string{"local", "-ping"})
	if err != nil {
		t.Fatalf("parseCLIOptions failed: %v", err)
	}
	if !opts.Ping {
		t.Fatalf("expected Ping=true")
	}

	optsEmpty, err := parseCLIOptions(nil)
	if err != nil {
		t.Fatalf("parseCLIOptions(nil) failed: %v", err)
	}
	if optsEmpty.Ping {
		t.Fatalf("expected Ping=false")
	}
}

func TestParseRetryConfig(t *testing.T) {
	cfg, err := parseRetryConfig(envFromMap(map[string]string{}))
	if err != nil {
		t.Fatalf("parseRetryConfig defaults failed: %v", err)
	}
	if cfg.Timeout != defaultConnectTimeout || cfg.Retries != defaultConnectRetries || cfg.Interval != defaultConnectRetryInterval {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	custom, err := parseRetryConfig(envFromMap(map[string]string{
		"MSSQL_CONNECT_TIMEOUT":        "20s",
		"MSSQL_CONNECT_RETRIES":        "0",
		"MSSQL_CONNECT_RETRY_INTERVAL": "0s",
	}))
	if err != nil {
		t.Fatalf("parseRetryConfig custom failed: %v", err)
	}
	if custom.Timeout != 20*time.Second || custom.Retries != 0 || custom.Interval != 0 {
		t.Fatalf("unexpected custom retry config: %+v", custom)
	}

	for _, env := range []map[string]string{
		{"MSSQL_CONNECT_TIMEOUT": "0s"},
		{"MSSQL_CONNECT_TIMEOUT": "-5s"},
		{"MSSQL_CONNECT_TIMEOUT": "bad"},
		{"MSSQL_CONNECT_RETRIES": "-1"},
		{"MSSQL_CONNECT_RETRY_INTERVAL": "bad"},
	} {
		if _, err := parseRetryConfig(envFromMap(env)); err == nil {
			t.Fatalf("expected error for env %v", env)
		}
	}
}

func TestRetryConnect(t *testing.T) {
	// Succeeds on first attempt
	var attempts int
	var retries int
	err := retryConnect(context.Background(), retryConfig{
		Timeout:  time.Second,
		Retries:  3,
		Interval: time.Millisecond,
	}, func(context.Context) error {
		attempts++
		return nil
	}, func(int, int, error, time.Duration) {
		retries++
	})
	if err != nil || attempts != 1 || retries != 0 {
		t.Fatalf("unexpected immediate success result: err=%v attempts=%d retries=%d", err, attempts, retries)
	}

	// Fails twice then succeeds on 3rd attempt
	attempts = 0
	retries = 0
	err = retryConnect(context.Background(), retryConfig{
		Timeout:  time.Second,
		Retries:  3,
		Interval: time.Millisecond,
	}, func(context.Context) error {
		attempts++
		if attempts < 3 {
			return errors.New("warming up")
		}
		return nil
	}, func(int, int, error, time.Duration) {
		retries++
	})
	if err != nil || attempts != 3 || retries != 2 {
		t.Fatalf("unexpected eventual success result: err=%v attempts=%d retries=%d", err, attempts, retries)
	}

	// Exhausts all attempts
	attempts = 0
	retries = 0
	sentinel := errors.New("still paused")
	err = retryConnect(context.Background(), retryConfig{
		Timeout:  time.Second,
		Retries:  2,
		Interval: time.Millisecond,
	}, func(context.Context) error {
		attempts++
		return sentinel
	}, func(int, int, error, time.Duration) {
		retries++
	})
	if !errors.Is(err, sentinel) || attempts != 3 || retries != 2 {
		t.Fatalf("unexpected exhaustion result: err=%v attempts=%d retries=%d", err, attempts, retries)
	}

	// Parent context canceled during retry interval
	ctx, cancel := context.WithCancel(context.Background())
	attempts = 0
	err = retryConnect(ctx, retryConfig{
		Timeout:  time.Second,
		Retries:  5,
		Interval: 5 * time.Second,
	}, func(context.Context) error {
		attempts++
		return errors.New("paused")
	}, func(int, int, error, time.Duration) {
		cancel()
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("expected immediate cancellation on wait, got err=%v attempts=%d", err, attempts)
	}
}
