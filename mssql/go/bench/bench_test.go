package bench

import (
	"errors"
	"testing"
)

func TestParseScanMode(t *testing.T) {
	for in, want := range map[string]ScanMode{"": ScanDriver, " SQL ": ScanSQL, "unbox": ScanUnbox, "driver": ScanDriver} {
		got, err := ParseScanMode(in)
		if err != nil || got != want {
			t.Errorf("ParseScanMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseScanMode("bogus"); err == nil {
		t.Errorf("expected error for invalid scan mode")
	}
}

func TestParsePartitionMode(t *testing.T) {
	for in, want := range map[string]PartitionMode{"": PartitionNone, "AUTO": PartitionAuto, "range": PartitionRange, "native": PartitionNative} {
		got, err := ParsePartitionMode(in)
		if err != nil || got != want {
			t.Errorf("ParsePartitionMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParsePartitionMode("bogus"); err == nil {
		t.Errorf("expected error for invalid partition mode")
	}
}

func TestSplitIntRange(t *testing.T) {
	chunks := splitIntRange(1, 10, 3)
	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(chunks))
	}
	// chunks must be contiguous and cover [1,10]
	prevEnd := int64(0)
	for i, c := range chunks {
		start, end := c.Args[0].(int64), c.Args[1].(int64)
		if start != prevEnd+1 || end < start {
			t.Fatalf("chunk %d [%d,%d] not contiguous after %d", i, start, end, prevEnd)
		}
		prevEnd = end
	}
	if prevEnd != 10 {
		t.Fatalf("chunks end at %d, want 10", prevEnd)
	}

	if got := splitIntRange(5, 5, 8); len(got) != 1 {
		t.Fatalf("single-value range should yield 1 chunk, got %d", len(got))
	}
	if got := splitIntRange(1, 3, 100); len(got) != 3 {
		t.Fatalf("chunk count must be capped by span, got %d", len(got))
	}
	if got := splitIntRange(10, 1, 3); got != nil {
		t.Fatalf("inverted range should yield nil, got %v", got)
	}
}

func TestDefaultRangeChunkCount(t *testing.T) {
	if got := defaultRangeChunkCount(7, 16); got != 7 {
		t.Fatalf("explicit request must win, got %d", got)
	}
	if got := defaultRangeChunkCount(0, 4); got != 64 {
		t.Fatalf("expected floor of 64, got %d", got)
	}
	if got := defaultRangeChunkCount(0, 32); got != 128 {
		t.Fatalf("expected concurrency*4=128, got %d", got)
	}
}

func TestMinDiscoverRows(t *testing.T) {
	if minDiscoverRows(0) != DefaultMinDiscoverRows || minDiscoverRows(50000) != 50000 {
		t.Fatalf("unexpected minDiscoverRows")
	}
}

func TestBuildSelectQuery(t *testing.T) {
	got := buildSelectQuery("[dbo].[T]", "", "", 0, false)
	if got != "SELECT * FROM [dbo].[T]" {
		t.Fatalf("got %q", got)
	}
	got = buildSelectQuery("[dbo].[T]", "[a], [b]", "[id] BETWEEN @p1 AND @p2", 100, true)
	want := "SELECT TOP (100) [a], [b] FROM [dbo].[T] WITH (NOLOCK) WHERE [id] BETWEEN @p1 AND @p2"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolvePartitionChunks(t *testing.T) {
	one := []queryChunk{{Args: []any{int64(1)}}}
	two := []queryChunk{{Args: []any{int64(1)}}, {Args: []any{int64(2)}}}
	native := func(c []queryChunk, err error) func() ([]queryChunk, string, error) {
		return func() ([]queryChunk, string, error) { return c, "native-where", err }
	}
	rng := func(c []queryChunk, err error) func() ([]queryChunk, string, string, error) {
		return func() ([]queryChunk, string, string, error) { return c, "key", "range-where", err }
	}

	mode, _, _, _, err := resolvePartitionChunks(PartitionNone, native(nil, nil), rng(nil, nil))
	if err != nil || mode != PartitionNone {
		t.Fatalf("none: %v %v", mode, err)
	}

	mode, c, wc, _, err := resolvePartitionChunks(PartitionAuto, native(two, nil), rng(one, nil))
	if err != nil || mode != PartitionNative || len(c) != 2 || wc != "native-where" {
		t.Fatalf("auto prefers native with >1 partitions: %v %v %v", mode, len(c), err)
	}

	mode, _, wc, key, err := resolvePartitionChunks(PartitionAuto, native(one, nil), rng(two, nil))
	if err != nil || mode != PartitionRange || wc != "range-where" || key != "key" {
		t.Fatalf("auto falls back to range: %v %v %v", mode, wc, err)
	}

	boom := errors.New("boom")
	mode, _, _, _, err = resolvePartitionChunks(PartitionNative, native(nil, boom), rng(two, nil))
	if !errors.Is(err, boom) || mode != PartitionNone {
		t.Fatalf("native error must surface: %v %v", mode, err)
	}

	if _, _, _, _, err = resolvePartitionChunks(PartitionRange, native(two, nil), rng(nil, nil)); err == nil {
		t.Fatalf("range with no chunks must fail")
	}
	if _, _, _, _, err = resolvePartitionChunks(PartitionMode("x"), native(two, nil), rng(two, nil)); err == nil {
		t.Fatalf("unsupported mode must fail")
	}
}

func TestOptionsWithDefaults(t *testing.T) {
	o := Options{}.withDefaults()
	if o.Concurrency != DefaultConcurrency || o.ScanMode != ScanDriver || o.PartitionMode != PartitionNone {
		t.Fatalf("unexpected defaults: %+v", o)
	}
}
