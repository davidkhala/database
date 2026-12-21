package main

import (
	"net/url"
	"testing"
)

func TestWithProgramName(t *testing.T) {
	// Injected into sqlserver:// DSN (sys.dm_exec_sessions.program_name)
	got, err := withProgramName("sqlserver://u:p@host:1433?database=appdb", "mssql-bench")
	if err != nil {
		t.Fatalf("withProgramName failed: %v", err)
	}
	u, _ := url.Parse(got)
	if u.Query().Get("app name") != "mssql-bench" || u.Query().Get("database") != "appdb" {
		t.Fatalf("unexpected DSN %q", got)
	}

	// Existing app name (any case) is preserved
	in := "sqlserver://u:p@host:1433?App%20Name=custom"
	got, err = withProgramName(in, "mssql-bench")
	if err != nil || got != in {
		t.Fatalf("expected untouched %q, got %q (err=%v)", in, got, err)
	}

	// Empty program name leaves DSN untouched
	in = "sqlserver://u:p@host:1433"
	got, err = withProgramName(in, "")
	if err != nil || got != in {
		t.Fatalf("expected untouched %q, got %q (err=%v)", in, got, err)
	}

	// ADO/ODBC passthrough untouched
	in = "server=localhost;user id=sa;password=pw;database=master;"
	got, err = withProgramName(in, "mssql-bench")
	if err != nil || got != in {
		t.Fatalf("expected untouched %q, got %q (err=%v)", in, got, err)
	}
}
