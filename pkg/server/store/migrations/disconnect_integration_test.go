package migrations

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestApplySurvivesDisconnectMidTransaction kills the migration backend after
// the first migration's DDL has run but before its metadata row is written.
// The restart must see a rolled-back schema rather than a half-applied one:
// no objects from the aborted transaction, no leftover advisory lock and no
// duplicated seed rows.
func TestApplySurvivesDisconnectMidTransaction(t *testing.T) {
	databaseURL := requireMigrationTestDatabaseURL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	adminPool, pool, schema := openIsolatedSchema(t, ctx, databaseURL, "yce_migration_disconnect")

	// The trigger pauses every metadata insert, which opens a deterministic
	// window in which the migration transaction is in flight.
	const metadataDDL = `
CREATE TABLE IF NOT EXISTS yce_schema_migrations (
    version bigint PRIMARY KEY,
    name text NOT NULL,
    checksum char(64) NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now()
)`
	if _, err := pool.Exec(ctx, metadataDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
CREATE FUNCTION yce_pause_migration_metadata() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    PERFORM pg_sleep(30);
    RETURN NEW;
END;
$$`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
CREATE TRIGGER yce_pause_migration_metadata
BEFORE INSERT ON yce_schema_migrations
FOR EACH ROW EXECUTE FUNCTION yce_pause_migration_metadata()`); err != nil {
		t.Fatal(err)
	}

	type applyOutcome struct {
		result Result
		err    error
	}
	outcomes := make(chan applyOutcome, 1)
	go func() {
		result, err := Apply(ctx, pool)
		outcomes <- applyOutcome{result: result, err: err}
	}()

	migrationPID := waitForMigrationMetadataInsert(t, ctx, adminPool, schema)
	if _, err := adminPool.Exec(ctx, "SELECT pg_terminate_backend($1)", migrationPID); err != nil {
		t.Fatalf("terminate migration backend: %v", err)
	}

	var outcome applyOutcome
	select {
	case outcome = <-outcomes:
	case <-time.After(60 * time.Second):
		t.Fatal("Apply did not return after its connection was terminated")
	}
	if outcome.err == nil {
		t.Fatal("Apply succeeded although its connection was terminated mid-transaction")
	}

	// The aborted transaction must have rolled back completely: the seeded
	// schema and its data are gone, and the advisory lock died with the session.
	if tableCount := countSchemaTables(t, ctx, adminPool, schema); tableCount != 0 {
		t.Fatalf("aborted migration left %d tables behind", tableCount)
	}
	assertMigrationLockIsFree(t, ctx, adminPool)

	var appliedCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM yce_schema_migrations").Scan(&appliedCount); err != nil {
		t.Fatal(err)
	}
	if appliedCount != 0 {
		t.Fatalf("aborted migration recorded %d versions", appliedCount)
	}

	if _, err := pool.Exec(ctx, "DROP TRIGGER yce_pause_migration_metadata ON yce_schema_migrations"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DROP FUNCTION yce_pause_migration_metadata()"); err != nil {
		t.Fatal(err)
	}

	available, err := load()
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := Apply(ctx, pool)
	if err != nil {
		t.Fatalf("apply after the aborted transaction: %v", err)
	}
	if restarted.CurrentVersion != int64(len(available)) {
		t.Fatalf("current version = %d, want %d", restarted.CurrentVersion, len(available))
	}
	if len(restarted.AppliedVersions) != len(available) {
		t.Fatalf("restart applied %v, want all %d versions", restarted.AppliedVersions, len(available))
	}

	assertSeedRowsAreNotDuplicated(t, ctx, pool)
	assertMigrationLockIsFree(t, ctx, adminPool)
}

func requireMigrationTestDatabaseURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("YCE_TEST_DATABASE_URL")
	if databaseURL == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("YCE_TEST_DATABASE_URL is required in CI")
		}
		t.Skip("YCE_TEST_DATABASE_URL is not configured")
	}
	return databaseURL
}

func waitForMigrationMetadataInsert(
	t *testing.T,
	ctx context.Context,
	adminPool *pgxpool.Pool,
	applicationName string,
) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var pid int
		err := adminPool.QueryRow(ctx, `
SELECT pid
FROM pg_stat_activity
WHERE application_name = $1
  AND state = 'active'
  AND query LIKE 'INSERT INTO yce_schema_migrations%'
ORDER BY query_start DESC NULLS LAST
LIMIT 1`, applicationName).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("migration transaction never reached its metadata insert")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func countSchemaTables(t *testing.T, ctx context.Context, adminPool *pgxpool.Pool, schema string) int {
	t.Helper()
	var count int
	if err := adminPool.QueryRow(ctx, `
SELECT count(*)
FROM information_schema.tables
WHERE table_schema = $1
  AND table_name <> 'yce_schema_migrations'
`, schema).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// assertMigrationLockIsFree retries because the advisory lock is database-wide:
// other packages' integration tests may hold the same key while this one checks.
// A lock leaked by the aborted session would never be released and still fails.
func assertMigrationLockIsFree(t *testing.T, ctx context.Context, adminPool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var acquired bool
		if err := adminPool.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", migrationLockID).Scan(&acquired); err != nil {
			t.Fatal(err)
		}
		if acquired {
			if _, err := adminPool.Exec(ctx, "SELECT pg_advisory_unlock($1)", migrationLockID); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("migration advisory lock is still held after the aborted transaction")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func assertSeedRowsAreNotDuplicated(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	for table, want := range map[string]int{
		"agent_endpoint_profiles":    2,
		"platform_settings":          1,
		"platform_workload_settings": 5,
		"ai_model_settings":          1,
		"helm_repositories":          1,
	} {
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != want {
			t.Fatalf("%s rows = %d, want %d", table, count, want)
		}
	}
}
