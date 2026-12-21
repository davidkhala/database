package main

import (
	"database/sql"
	"net/url"
	"strings"

	"github.com/davidkhala/mssql-go"
)

func driverName() string {
	return "go-mssqldb"
}

// withProgramName sets the DSN "app name", which SQL Server exposes as
// sys.dm_exec_sessions.program_name. Non sqlserver:// DSNs (ADO/ODBC style) and DSNs that
// already carry an app name are returned untouched.
func withProgramName(dsn, programName string) (string, error) {
	if programName == "" || !strings.HasPrefix(strings.ToLower(dsn), "sqlserver://") {
		return dsn, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k := range q {
		if strings.EqualFold(k, "app name") {
			return dsn, nil
		}
	}
	q.Set("app name", programName)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func openMSSQLDB(cfg mssql.ConnConfig, programName string) (*sql.DB, error) {
	dsn, err := mssql.BuildDSN(cfg)
	if err != nil {
		return nil, err
	}
	dsn, err = withProgramName(dsn, programName)
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlserver", dsn)
}
