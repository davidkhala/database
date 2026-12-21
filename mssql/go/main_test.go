package main

import (
	"testing"

	"github.com/davidkhala/mssql-go"
)

func envFromMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

var testConn = mssql.ConnConfig{Database: "appdb", PacketSize: 16383}

func TestParseBenchOptionsDefaults(t *testing.T) {
	opts, err := parseBenchOptions(envFromMap(nil), testConn)
	if err != nil {
		t.Fatalf("parseBenchOptions failed: %v", err)
	}
	if opts.Concurrency != 16 || opts.ConcurrencyExplicit || opts.Table != "" || opts.NoLock || opts.ExcludeLobs {
		t.Fatalf("unexpected defaults: %+v", opts)
	}
}

func TestParseBenchOptionsValues(t *testing.T) {
	opts, err := parseBenchOptions(envFromMap(map[string]string{
		"MSSQL_CONCURRENCY":      "4",
		"MSSQL_DURATION":         "30s",
		"MSSQL_FETCH_ROWS":       "100",
		"MSSQL_SCAN_MODE":        "unbox",
		"MSSQL_PARTITION_MODE":   "range",
		"MSSQL_PARTITION_KEY":    "id",
		"MSSQL_PARTITION_CHUNKS": "8",
		"MSSQL_EXCLUDE_LOBS":     "true",
		"MSSQL_NOLOCK":           "1",
		"MSSQL_TABLE":            "dbo.T",
	}), testConn)
	if err != nil {
		t.Fatalf("parseBenchOptions failed: %v", err)
	}
	if opts.Concurrency != 4 || !opts.ConcurrencyExplicit || opts.Duration.String() != "30s" || opts.FetchRows != 100 ||
		opts.ScanMode != "unbox" || opts.PartitionMode != "range" || opts.PartitionKey != "id" || opts.PartitionChunks != 8 ||
		!opts.ExcludeLobs || !opts.NoLock || opts.Table != "[dbo].[T]" || opts.Database != "appdb" || opts.PacketSize != 16383 {
		t.Fatalf("unexpected options: %+v", opts)
	}
}

func TestParseBenchOptionsInvalid(t *testing.T) {
	for k, v := range map[string]string{
		"MSSQL_CONCURRENCY":    "0",
		"MSSQL_DURATION":       "-1s",
		"MSSQL_SCAN_MODE":      "bogus",
		"MSSQL_PARTITION_MODE": "bogus",
		"MSSQL_NOLOCK":         "maybe",
		"MSSQL_TABLE":          "a;drop",
	} {
		if _, err := parseBenchOptions(envFromMap(map[string]string{k: v}), testConn); err == nil {
			t.Errorf("expected error for %s=%q", k, v)
		}
	}
}
