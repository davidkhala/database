package bench

import (
	"database/sql"
	"errors"
	"net/url"
	"strings"

	"github.com/davidkhala/mssql-go"
)

// WithProgramName sets the DSN "app name", which SQL Server exposes as
// sys.dm_exec_sessions.program_name. Non sqlserver:// DSNs (ADO/ODBC style) and DSNs that
// already carry an app name are returned untouched.
func WithProgramName(dsn, programName string) (string, error) {
	if programName == "" || !strings.HasPrefix(strings.ToLower(dsn), "sqlserver://") {
		return dsn, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		// url.Parse errors embed the full URL, including the password, so they must not be returned.
		return "", errors.New("invalid DSN: not a valid sqlserver:// URL")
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

// Open builds the DSN for cfg, applies programName and opens a *sql.DB.
func Open(cfg mssql.ConnConfig, programName string) (*sql.DB, error) {
	dsn, err := mssql.BuildDSN(cfg)
	if err != nil {
		return nil, err
	}
	dsn, err = WithProgramName(dsn, programName)
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlserver", dsn)
}
