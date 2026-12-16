package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestValidateCompatibilityMode(t *testing.T) {
	for _, test := range []struct {
		mode    string
		wantErr bool
	}{
		{mode: ""},
		{mode: "pg"},
		{mode: "oracle", wantErr: true},
	} {
		err := validateCompatibilityMode(test.mode)
		if (err != nil) != test.wantErr {
			t.Errorf("validateCompatibilityMode(%q) error = %v, want error %v", test.mode, err, test.wantErr)
		}
	}
}

// TestOpenUsesPostgreSQLCompatibilityMode runs only against the integration
// database. It proves the startup connection check accepts an IvorySQL instance
// in pg mode; an Oracle-mode instance is covered by the unit test above.
func TestOpenUsesPostgreSQLCompatibilityMode(t *testing.T) {
	databaseURL := os.Getenv("YCE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("YCE_TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := Open(ctx, PoolConfig{URL: databaseURL, MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var version string
	if err := pool.QueryRow(ctx, "SELECT version()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(version, "IvorySQL") {
		var mode string
		if err := pool.QueryRow(ctx, "SHOW ivorysql.compatible_mode").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if mode != "pg" {
			t.Fatalf("integration IvorySQL runs in %q mode, want pg", mode)
		}
	}
}

// TestOpenRejectsMalformedURLWithoutEchoingCredentials proves a bad connection
// URL fails without the credential reaching a log or an error page.
func TestOpenRejectsMalformedURLWithoutEchoingCredentials(t *testing.T) {
	const secret = "not-a-real-password"
	_, err := Open(context.Background(), PoolConfig{
		URL: "postgres://yce:" + secret + "@[::1/yce",
	})
	if err == nil {
		t.Fatal("Open() accepted a malformed database URL")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("Open() error echoed the database credential: %v", err)
	}
}

// TestCompatibilityModeRejectsOracleSession proves the connection check refuses
// an IvorySQL session whose compatibility mode was switched to Oracle.
func TestCompatibilityModeRejectsOracleSession(t *testing.T) {
	databaseURL := os.Getenv("YCE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("YCE_TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())

	var version string
	if err := conn.QueryRow(ctx, "SELECT version()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(version, "IvorySQL") {
		t.Skip("compatibility mode is an IvorySQL setting")
	}
	if _, err := conn.Exec(ctx, "SET ivorysql.compatible_mode = 'oracle'"); err != nil {
		t.Fatal(err)
	}
	if err := requirePostgreSQLCompatibilityMode(ctx, conn); err == nil {
		t.Fatal("requirePostgreSQLCompatibilityMode() accepted an Oracle-mode session")
	}
}

// TestOpenDiscardsPooledSessionSwitchedToOracleMode mutates the only pooled
// session and checks the next acquire gets a clean connection instead of the
// polluted one. Without the per-acquire check the same session would be handed
// out again and every query would run in Oracle mode.
func TestOpenDiscardsPooledSessionSwitchedToOracleMode(t *testing.T) {
	databaseURL := os.Getenv("YCE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("YCE_TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := Open(ctx, PoolConfig{URL: databaseURL, MaxConnections: 1, MinConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var version string
	if err := pool.QueryRow(ctx, "SELECT version()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(version, "IvorySQL") {
		t.Skip("compatibility mode is an IvorySQL setting")
	}

	polluted, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pollutedPID int
	if err := polluted.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pollutedPID); err != nil {
		polluted.Release()
		t.Fatal(err)
	}
	if _, err := polluted.Exec(ctx, "SET ivorysql.compatible_mode = 'oracle'"); err != nil {
		polluted.Release()
		t.Fatal(err)
	}
	polluted.Release()

	clean, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire after polluting the only pooled session: %v", err)
	}
	defer clean.Release()

	var cleanPID int
	var mode string
	if err := clean.QueryRow(ctx, "SELECT pg_backend_pid(), current_setting('ivorysql.compatible_mode')").
		Scan(&cleanPID, &mode); err != nil {
		t.Fatal(err)
	}
	if cleanPID == pollutedPID {
		t.Fatalf("pool reused Oracle-mode session %d", pollutedPID)
	}
	if mode != "pg" {
		t.Fatalf("replacement session mode = %q, want pg", mode)
	}
}
