package bench

import (
	"net/url"
	"strings"
	"testing"
)

func TestWithProgramName(t *testing.T) {
	// Injected into sqlserver:// DSN (sys.dm_exec_sessions.program_name)
	got, err := WithProgramName("sqlserver://u:p@host:1433?database=appdb", "mssql-bench")
	if err != nil {
		t.Fatalf("WithProgramName failed: %v", err)
	}
	u, _ := url.Parse(got)
	if u.Query().Get("app name") != "mssql-bench" || u.Query().Get("database") != "appdb" {
		t.Fatalf("unexpected DSN %q", got)
	}

	// Existing app name (any case) is preserved
	in := "sqlserver://u:p@host:1433?App%20Name=custom"
	got, err = WithProgramName(in, "mssql-bench")
	if err != nil || got != in {
		t.Fatalf("expected untouched %q, got %q (err=%v)", in, got, err)
	}

	// Empty program name leaves DSN untouched
	in = "sqlserver://u:p@host:1433"
	got, err = WithProgramName(in, "")
	if err != nil || got != in {
		t.Fatalf("expected untouched %q, got %q (err=%v)", in, got, err)
	}

	// ADO/ODBC passthrough untouched
	in = "server=localhost;user id=sa;password=pw;database=master;"
	got, err = WithProgramName(in, "mssql-bench")
	if err != nil || got != in {
		t.Fatalf("expected untouched %q, got %q (err=%v)", in, got, err)
	}
}

func TestWithProgramNameErrorDoesNotLeakPassword(t *testing.T) {
	_, err := WithProgramName("sqlserver://sa:SuperSecret@host:notaport", "mssql-bench")
	if err == nil {
		t.Fatalf("expected an error for an invalid URL")
	}
	if strings.Contains(err.Error(), "SuperSecret") {
		t.Fatalf("error leaks the password: %v", err)
	}
}
