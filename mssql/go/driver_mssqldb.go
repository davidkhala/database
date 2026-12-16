package main

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	_ "github.com/microsoft/go-mssqldb"
)

const (
	minPacketSize          = 512
	maxEncryptedPacketSize = 16383
	maxPacketSize          = 32767
	defaultPacketSize      = 16383
	defaultAppName         = "mssql-bench"
)

func driverName() string {
	return "go-mssqldb"
}

func isEncryptExplicitlyEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "mandatory", "strict", "yes", "1", "t":
		return true
	default:
		return false
	}
}

func hasQueryKeyFold(q url.Values, target string) bool {
	for k := range q {
		if strings.EqualFold(k, target) {
			return true
		}
	}
	return false
}

func getQueryKeyFold(q url.Values, target string) string {
	for k, vals := range q {
		if strings.EqualFold(k, target) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func setQueryKeyFold(q url.Values, key, val string) {
	for k := range q {
		if strings.EqualFold(k, key) {
			q.Del(k)
		}
	}
	q.Set(key, val)
}

func buildMSSQLDSN(cfg connConfig) (string, error) {
	if cfg.PacketSize < minPacketSize || cfg.PacketSize > maxPacketSize {
		return "", fmt.Errorf("invalid MSSQL_PACKET_SIZE %d: must be between %d and %d", cfg.PacketSize, minPacketSize, maxPacketSize)
	}

	if cfg.DSN != "" {
		if !strings.HasPrefix(strings.ToLower(cfg.DSN), "sqlserver://") {
			return cfg.DSN, nil
		}
		u, err := url.Parse(cfg.DSN)
		if err != nil {
			return "", fmt.Errorf("invalid MSSQL_DSN: %w", err)
		}
		q := u.Query()

		effEncrypt := getQueryKeyFold(q, "encrypt")

		effPacketSize := cfg.PacketSize
		if !cfg.PacketSizeExplicit && hasQueryKeyFold(q, "packet size") {
			rawPS := strings.TrimSpace(getQueryKeyFold(q, "packet size"))
			if rawPS != "" {
				parsedPS, err := strconv.Atoi(rawPS)
				if err != nil || parsedPS < minPacketSize || parsedPS > maxPacketSize {
					return "", fmt.Errorf("invalid packet size %q in MSSQL_DSN: must be between %d and %d", rawPS, minPacketSize, maxPacketSize)
				}
				effPacketSize = parsedPS
			}
		}

		if isEncryptExplicitlyEnabled(effEncrypt) && effPacketSize > maxEncryptedPacketSize {
			return "", fmt.Errorf("invalid packet size %d with encrypt=%q: SQL Server TLS enforces a maximum packet size of %d", effPacketSize, effEncrypt, maxEncryptedPacketSize)
		}

		if cfg.PacketSizeExplicit || !hasQueryKeyFold(q, "packet size") {
			setQueryKeyFold(q, "packet size", strconv.Itoa(cfg.PacketSize))
		}
		if cfg.AppName != "" && !hasQueryKeyFold(q, "app name") {
			setQueryKeyFold(q, "app name", cfg.AppName)
		}
		if !hasQueryKeyFold(q, "TrustServerCertificate") {
			setQueryKeyFold(q, "TrustServerCertificate", "true")
		}

		u.RawQuery = q.Encode()
		return u.String(), nil
	}

	host := cfg.Host
	if cfg.Port > 0 {
		host = net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	}

	q := url.Values{}
	q.Set("packet size", strconv.Itoa(cfg.PacketSize))
	if cfg.AppName != "" {
		q.Set("app name", cfg.AppName)
	}
	if cfg.Database != "" {
		q.Set("database", cfg.Database)
	}
	q.Set("TrustServerCertificate", "true")
	if cfg.ReadOnly {
		q.Set("applicationintent", "ReadOnly")
	}

	u := url.URL{
		Scheme:   "sqlserver",
		User:     url.UserPassword(cfg.User, cfg.Password),
		Host:     host,
		RawQuery: q.Encode(),
	}
	if cfg.Instance != "" {
		u.Path = "/" + cfg.Instance
	}
	return u.String(), nil
}

func openMSSQLDB(cfg connConfig) (*sql.DB, error) {
	dsn, err := buildMSSQLDSN(cfg)
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlserver", dsn)
}
