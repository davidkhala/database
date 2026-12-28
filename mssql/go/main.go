package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/davidkhala/mssql-go"

	"github.com/davidkhala/database/mssql/go/bench"
)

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

func parseConcurrencyEnv(getenv func(string) string) (int, bool, error) {
	if strings.TrimSpace(getenv("MSSQL_CONCURRENCY")) == "" {
		return bench.DefaultConcurrency, false, nil
	}
	v, err := mssql.ParsePositiveIntEnv(getenv, "MSSQL_CONCURRENCY", bench.DefaultConcurrency)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// parseBenchOptions reads the benchmark settings from MSSQL_* environment variables.
func parseBenchOptions(getenv func(string) string, connCfg mssql.ConnConfig) (bench.Options, error) {
	opts := bench.Options{
		Database: connCfg.Database,
	}
	var err error

	if opts.Concurrency, opts.ConcurrencyExplicit, err = parseConcurrencyEnv(getenv); err != nil {
		return bench.Options{}, err
	}
	if opts.Duration, err = mssql.ParseDurationEnv(getenv, "MSSQL_DURATION", 0); err != nil {
		return bench.Options{}, err
	}
	if opts.FetchRows, err = mssql.ParseNonNegativeIntEnv(getenv, "MSSQL_FETCH_ROWS", 0); err != nil {
		return bench.Options{}, err
	}
	if opts.ScanMode, err = bench.ParseScanMode(getenv("MSSQL_SCAN_MODE")); err != nil {
		return bench.Options{}, fmt.Errorf("invalid MSSQL_SCAN_MODE: %w", err)
	}
	if opts.PartitionMode, err = bench.ParsePartitionMode(getenv("MSSQL_PARTITION_MODE")); err != nil {
		return bench.Options{}, fmt.Errorf("invalid MSSQL_PARTITION_MODE: %w", err)
	}
	opts.PartitionKey = strings.TrimSpace(getenv("MSSQL_PARTITION_KEY"))
	if opts.PartitionChunks, err = mssql.ParsePositiveIntEnv(getenv, "MSSQL_PARTITION_CHUNKS", 0); err != nil {
		return bench.Options{}, err
	}
	if opts.ExcludeLobs, err = mssql.ParseBoolEnv(getenv, "MSSQL_EXCLUDE_LOBS", false); err != nil {
		return bench.Options{}, err
	}
	if opts.NoLock, err = mssql.ParseBoolEnv(getenv, "MSSQL_NOLOCK", false); err != nil {
		return bench.Options{}, err
	}
	if rawTable := strings.TrimSpace(getenv("MSSQL_TABLE")); rawTable != "" {
		if opts.Table, err = mssql.FormatTableRef(rawTable, "MSSQL_TABLE"); err != nil {
			return bench.Options{}, err
		}
	}
	return opts, nil
}

func main() {
	log.SetFlags(0)

	cli, err := parseCLIOptions(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}

	// Credentials come from MSSQL_* environment variables (MSSQL_PASSWORD or MSSQL_DSN).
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

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cli.Ping {
		pingDB, err := bench.Open(connCfg, programName)
		if err != nil {
			log.Fatalf("failed to open mssql connection: %v", err)
		}
		defer pingDB.Close()

		elapsed, err := bench.Ping(sigCtx, pingDB, retryCfg, os.Stderr)
		if err != nil {
			log.Fatalf("ping failed | driver=%s | elapsed=%s | error=%v", bench.DriverName, elapsed.Round(time.Millisecond), err)
		}
		fmt.Printf("ping ok | driver=%s | elapsed=%s\n", bench.DriverName, elapsed.Round(time.Millisecond))
		return
	}

	opts, err := parseBenchOptions(os.Getenv, connCfg)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	db, err := bench.Open(connCfg, programName)
	if err != nil {
		log.Fatalf("failed to open mssql connection: %v", err)
	}
	defer db.Close()
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := bench.WarmUp(sigCtx, db, retryCfg, os.Stderr); err != nil {
		log.Fatalf("failed to connect to mssql database: %v", err)
	}

	fmt.Printf("packet_size=%d\n", connCfg.PacketSize)
	summary, err := bench.Run(sigCtx, db, opts, os.Stdout, os.Stderr)
	if err != nil {
		log.Fatalf("%v", err)
	}
	if summary.Errors > 0 {
		fmt.Fprintf(os.Stderr, "benchmark finished with %d errors\n", summary.Errors)
		db.Close()
		stop()
		os.Exit(1)
	}
}
