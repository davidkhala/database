package bench

import (
	"fmt"
	"strings"
	"time"
)

const (
	DefaultConcurrency     = 16
	DefaultMinDiscoverRows = 10000
	rowFlushBatch          = 1024
)

// ScanMode selects how rows are consumed by each worker.
type ScanMode string

const (
	// ScanDriver reads rows through driver.Rows.Next directly.
	ScanDriver ScanMode = "driver"
	// ScanSQL calls database/sql rows.Next without Scan.
	ScanSQL ScanMode = "sql"
	// ScanUnbox calls rows.Scan into []any.
	ScanUnbox ScanMode = "unbox"
)

// ParseScanMode validates s. An empty s yields ScanDriver.
func ParseScanMode(s string) (ScanMode, error) {
	mode := ScanMode(strings.ToLower(strings.TrimSpace(s)))
	switch mode {
	case "":
		return ScanDriver, nil
	case ScanDriver, ScanSQL, ScanUnbox:
		return mode, nil
	default:
		return "", fmt.Errorf("%q: must be driver, sql, or unbox", s)
	}
}

// PartitionMode selects how the target table is split into per-query chunks.
type PartitionMode string

const (
	PartitionNone   PartitionMode = "none"
	PartitionAuto   PartitionMode = "auto"
	PartitionRange  PartitionMode = "range"
	PartitionNative PartitionMode = "native"
)

// ParsePartitionMode validates s. An empty s yields PartitionNone.
func ParsePartitionMode(s string) (PartitionMode, error) {
	mode := PartitionMode(strings.ToLower(strings.TrimSpace(s)))
	switch mode {
	case "":
		return PartitionNone, nil
	case PartitionNone, PartitionAuto, PartitionRange, PartitionNative:
		return mode, nil
	default:
		return "", fmt.Errorf("%q: must be none, auto, range, or native", s)
	}
}

// Options configures Run. The zero value of each field selects its documented default.
type Options struct {
	// Table is a pre-formatted (bracket-quoted) table reference. When empty the widest readable
	// user table is auto-discovered.
	Table string
	// Database is the catalog used for metadata lookups when Table has no database part.
	Database string
	// PacketSize is only used for the log line.
	PacketSize int

	// Concurrency is the number of workers / pooled connections. Zero means DefaultConcurrency.
	Concurrency int
	// ConcurrencyExplicit disables capping Concurrency by sys.configurations "user connections".
	ConcurrencyExplicit bool
	// Duration limits the run. Zero runs until the context is cancelled.
	Duration time.Duration
	// FetchRows adds TOP (N) to each query. Zero means unlimited.
	FetchRows int

	ScanMode        ScanMode
	PartitionMode   PartitionMode
	PartitionKey    string
	PartitionChunks int
	ExcludeLobs     bool
	NoLock          bool
}

func (o Options) withDefaults() Options {
	if o.Concurrency <= 0 {
		o.Concurrency = DefaultConcurrency
	}
	if o.ScanMode == "" {
		o.ScanMode = ScanDriver
	}
	if o.PartitionMode == "" {
		o.PartitionMode = PartitionNone
	}
	return o
}
