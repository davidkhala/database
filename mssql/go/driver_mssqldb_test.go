package main

import (
	"net/url"
	"testing"
)

func TestBuildMSSQLDSN(t *testing.T) {
	cfg, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_USER":     "sa",
		"MSSQL_PASSWORD": "yourStrong(!)Password",
		"MSSQL_HOST":     "db.example.com",
		"MSSQL_PORT":     "1433",
		"MSSQL_DATABASE": "AdventureWorks",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig failed: %v", err)
	}
	if cfg.PacketSize != defaultPacketSize {
		t.Fatalf("expected default PacketSize=%d, got %d", defaultPacketSize, cfg.PacketSize)
	}
	if cfg.PacketSizeExplicit {
		t.Fatalf("expected PacketSizeExplicit=false")
	}

	dsn, err := buildMSSQLDSN(cfg)
	if err != nil {
		t.Fatalf("buildMSSQLDSN failed: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", dsn, err)
	}
	if u.Scheme != "sqlserver" || u.Host != "db.example.com:1433" {
		t.Fatalf("unexpected scheme/host in %q", dsn)
	}
	if got := u.Query().Get("packet size"); got != "16383" {
		t.Fatalf("expected packet size=16383, got %q in %q", got, dsn)
	}
	if got := u.Query().Get("app name"); got != defaultAppName {
		t.Fatalf("expected app name=%q, got %q in %q", defaultAppName, got, dsn)
	}
	if got := u.Query().Get("database"); got != "AdventureWorks" {
		t.Fatalf("expected database=AdventureWorks, got %q in %q", got, dsn)
	}
	if got := u.Query().Get("TrustServerCertificate"); got != "true" {
		t.Fatalf("expected TrustServerCertificate=true, got %q in %q", got, dsn)
	}

	// Named instance without explicit port omits :1433
	cfgInst, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_USER":     "sa",
		"MSSQL_PASSWORD": "pw",
		"MSSQL_HOST":     "db.example.com",
		"MSSQL_INSTANCE": "SQLEXPRESS",
		"MSSQL_READONLY": "true",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig instance failed: %v", err)
	}
	dsnInst, err := buildMSSQLDSN(cfgInst)
	if err != nil {
		t.Fatalf("buildMSSQLDSN instance failed: %v", err)
	}
	uInst, err := url.Parse(dsnInst)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", dsnInst, err)
	}
	if uInst.Host != "db.example.com" || uInst.Path != "/SQLEXPRESS" {
		t.Fatalf("expected host db.example.com and path /SQLEXPRESS, got host=%q path=%q", uInst.Host, uInst.Path)
	}
	if uInst.Query().Get("applicationintent") != "ReadOnly" {
		t.Fatalf("expected applicationintent=ReadOnly, got %q", dsnInst)
	}

	// Named instance with explicit port includes port and path
	cfgInstPort, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_USER":     "sa",
		"MSSQL_PASSWORD": "pw",
		"MSSQL_HOST":     "db.example.com",
		"MSSQL_PORT":     "14330",
		"MSSQL_INSTANCE": "SQLEXPRESS",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig instance+port failed: %v", err)
	}
	dsnInstPort, err := buildMSSQLDSN(cfgInstPort)
	if err != nil {
		t.Fatalf("buildMSSQLDSN instance+port failed: %v", err)
	}
	uInstPort, _ := url.Parse(dsnInstPort)
	if uInstPort.Host != "db.example.com:14330" || uInstPort.Path != "/SQLEXPRESS" {
		t.Fatalf("expected host db.example.com:14330 and path /SQLEXPRESS, got host=%q path=%q", uInstPort.Host, uInstPort.Path)
	}

	// MSSQL_DSN URL injection preserves existing packet size when MSSQL_PACKET_SIZE is not explicit
	cfgDSN, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_DSN": "sqlserver://u:p@host:1433?database=appdb",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig DSN failed: %v", err)
	}
	dsn2, err := buildMSSQLDSN(cfgDSN)
	if err != nil {
		t.Fatalf("buildMSSQLDSN DSN failed: %v", err)
	}
	u2, _ := url.Parse(dsn2)
	if u2.Query().Get("packet size") != "16383" {
		t.Fatalf("expected injected packet size=16383, got %q", dsn2)
	}
	if u2.Query().Get("app name") != defaultAppName {
		t.Fatalf("expected injected app name=%q, got %q", defaultAppName, dsn2)
	}
	if u2.Query().Get("TrustServerCertificate") != "true" {
		t.Fatalf("expected injected TrustServerCertificate=true, got %q", dsn2)
	}

	// Existing packet size in DSN is preserved when MSSQL_PACKET_SIZE is not explicit
	cfgDSNKeep, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_DSN": "sqlserver://u:p@host:1433?packet%20size=8192",
	}))
	if err != nil {
		t.Fatalf("parseConnConfig DSN keep failed: %v", err)
	}
	dsnKeep, err := buildMSSQLDSN(cfgDSNKeep)
	if err != nil {
		t.Fatalf("buildMSSQLDSN DSN keep failed: %v", err)
	}
	uKeep, _ := url.Parse(dsnKeep)
	if uKeep.Query().Get("packet size") != "8192" {
		t.Fatalf("expected preserved packet size=8192, got %q", dsnKeep)
	}

	// ADO/ODBC passthrough untouched
	adoDSN := "server=localhost;user id=sa;password=pw;database=master;"
	cfgADO, err := parseConnConfig(envFromMap(map[string]string{
		"MSSQL_DSN": adoDSN,
	}))
	if err != nil {
		t.Fatalf("parseConnConfig ADO failed: %v", err)
	}
	gotADO, err := buildMSSQLDSN(cfgADO)
	if err != nil || gotADO != adoDSN {
		t.Fatalf("expected untouched ADO DSN %q, got %q (err=%v)", adoDSN, gotADO, err)
	}

	// Reject packet size > 16383 when DSN explicitly enables encrypt
	for _, enc := range []string{"true", "strict", "mandatory"} {
		cfgBadTLS, err := parseConnConfig(envFromMap(map[string]string{
			"MSSQL_DSN":         "sqlserver://u:p@host:1433?encrypt=" + enc,
			"MSSQL_PACKET_SIZE": "32767",
		}))
		if err != nil {
			t.Fatalf("parseConnConfig failed for encrypt=%s: %v", enc, err)
		}
		if _, err := buildMSSQLDSN(cfgBadTLS); err == nil {
			t.Fatalf("expected buildMSSQLDSN to reject packet size 32767 with encrypt=%s", enc)
		}
	}

	// Allow packet size 32767 with component env vars (no explicit encrypt) or encrypt=disable DSN
	for _, env := range []map[string]string{
		{"MSSQL_USER": "sa", "MSSQL_PASSWORD": "pw", "MSSQL_PACKET_SIZE": "32767"},
		{"MSSQL_DSN": "sqlserver://u:p@host:1433?encrypt=disable", "MSSQL_PACKET_SIZE": "32767"},
	} {
		cfgUnenc, err := parseConnConfig(envFromMap(env))
		if err != nil {
			t.Fatalf("parseConnConfig failed for %v: %v", env, err)
		}
		dsnUnenc, err := buildMSSQLDSN(cfgUnenc)
		if err != nil {
			t.Fatalf("expected buildMSSQLDSN to allow packet size 32767 for %v, got err=%v", env, err)
		}
		uUnenc, _ := url.Parse(dsnUnenc)
		if uUnenc.Query().Get("packet size") != "32767" {
			t.Fatalf("expected packet size=32767, got %q", dsnUnenc)
		}
	}
}
