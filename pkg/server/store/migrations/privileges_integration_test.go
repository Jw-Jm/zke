package migrations

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const minimalPrivilegesFile = "../../../../deploy/database/yce-minimal-privileges.sql"

// TestRuntimeRoleVerifiesCompleteSchemaAndFailsClosedOnDrift runs the shipped
// least-privilege script against a migrated schema and proves the runtime role
// can restart the Server without DDL, while business DML works and schema,
// ledger and PUBLIC privileges stay closed.
func TestRuntimeRoleVerifiesCompleteSchemaAndFailsClosedOnDrift(t *testing.T) {
	databaseURL := requireMigrationTestDatabaseURL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	adminPool, ownerPool, schema := openIsolatedSchema(t, ctx, databaseURL, "yce_privilege")

	var superuser bool
	if err := adminPool.QueryRow(ctx, `
SELECT rolsuper FROM pg_roles WHERE rolname = current_user
`).Scan(&superuser); err != nil {
		t.Fatal(err)
	}
	if !superuser {
		if os.Getenv("CI") != "" {
			t.Fatal("runtime role test requires a superuser to create the role")
		}
		t.Skip("runtime role test requires a superuser to create the role")
	}

	available, err := load()
	if err != nil {
		t.Fatal(err)
	}
	expectedVersion := int64(len(available))
	latest := available[len(available)-1]

	initialized, err := Apply(ctx, ownerPool)
	if err != nil {
		t.Fatal(err)
	}
	if initialized.CurrentVersion != expectedVersion || len(initialized.AppliedVersions) != len(available) {
		t.Fatalf(
			"owner initialization = version %d, applied %v; want version %d and all migrations",
			initialized.CurrentVersion,
			initialized.AppliedVersions,
			expectedVersion,
		)
	}

	ownerRows, ownerAppliedAt := countMigrationRows(t, ctx, ownerPool)
	if ownerRows != len(available) {
		t.Fatalf("owner initialization recorded %d migrations, want %d", ownerRows, len(available))
	}

	// Repeated initialization as the owner is read-only: nothing is applied and
	// the ledger is not rewritten.
	repeated, err := Apply(ctx, ownerPool)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.CurrentVersion != expectedVersion || len(repeated.AppliedVersions) != 0 {
		t.Fatalf(
			"repeated owner initialization = version %d, applied %v",
			repeated.CurrentVersion,
			repeated.AppliedVersions,
		)
	}
	if rows, appliedAt := countMigrationRows(t, ctx, ownerPool); rows != ownerRows || !appliedAt.Equal(ownerAppliedAt) {
		t.Fatalf("repeated owner initialization rewrote the ledger")
	}

	role := "yce_app_" + strings.TrimPrefix(schema, "yce_privilege_")
	quotedRole := pgx.Identifier{role}.Sanitize()
	if _, err := adminPool.Exec(ctx, "CREATE ROLE "+quotedRole+" LOGIN"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if _, err := adminPool.Exec(cleanupContext, "DROP OWNED BY "+quotedRole); err != nil {
			t.Errorf("drop objects owned by the runtime role: %v", err)
		}
		if _, err := adminPool.Exec(cleanupContext, "DROP ROLE "+quotedRole); err != nil {
			t.Errorf("drop runtime role: %v", err)
		}
	})

	// Simulate the pre-15 PUBLIC default so the script's revoke is exercised
	// rather than a schema that never granted CREATE to PUBLIC.
	if _, err := ownerPool.Exec(ctx, "GRANT CREATE ON SCHEMA "+pgx.Identifier{schema}.Sanitize()+" TO PUBLIC"); err != nil {
		t.Fatal(err)
	}
	runMinimalPrivileges(t, ctx, ownerPool, role, schema)

	restrictedPool := newRestrictedPool(t, ctx, ownerPool, quotedRole)
	t.Cleanup(restrictedPool.Close)

	// A complete ledger must be usable without CREATE on the schema. This is the
	// actual Server startup path with the runtime account.
	restarted, err := Apply(ctx, restrictedPool)
	if err != nil {
		t.Fatalf("runtime role could not start against a complete schema: %v", err)
	}
	if restarted.CurrentVersion != expectedVersion || len(restarted.AppliedVersions) != 0 {
		t.Fatalf(
			"runtime role restart = version %d, applied %v; want version %d and no DDL",
			restarted.CurrentVersion,
			restarted.AppliedVersions,
			expectedVersion,
		)
	}
	if rows, appliedAt := countMigrationRows(t, ctx, ownerPool); rows != ownerRows || !appliedAt.Equal(ownerAppliedAt) {
		t.Fatalf("runtime role restart rewrote the ledger")
	}

	var canSelect, canInsert, canUpdate, canDelete, canCreate bool
	if err := restrictedPool.QueryRow(ctx, `
SELECT
    has_table_privilege(current_user, 'yce_schema_migrations', 'SELECT'),
    has_table_privilege(current_user, 'yce_schema_migrations', 'INSERT'),
    has_table_privilege(current_user, 'yce_schema_migrations', 'UPDATE'),
    has_table_privilege(current_user, 'yce_schema_migrations', 'DELETE'),
    COALESCE(has_schema_privilege(current_user, current_schema(), 'CREATE'), false)
`).Scan(&canSelect, &canInsert, &canUpdate, &canDelete, &canCreate); err != nil {
		t.Fatal(err)
	}
	if !canSelect || canInsert || canUpdate || canDelete {
		t.Fatalf(
			"migration ledger privileges: select=%v insert=%v update=%v delete=%v",
			canSelect,
			canInsert,
			canUpdate,
			canDelete,
		)
	}
	if canCreate {
		t.Fatal("runtime role still has CREATE on the schema")
	}

	tenantID := "00000000-0000-0000-0000-0000000000aa"
	if _, err := restrictedPool.Exec(ctx, `
INSERT INTO tenants (id, name, status) VALUES ($1, 'runtime-tenant', 'active')
`, tenantID); err != nil {
		t.Fatalf("runtime role can no longer write business rows: %v", err)
	}
	var tenantName string
	if err := restrictedPool.QueryRow(ctx, "SELECT name FROM tenants WHERE id = $1", tenantID).Scan(&tenantName); err != nil {
		t.Fatalf("runtime role can no longer read business rows: %v", err)
	}
	if tenantName != "runtime-tenant" {
		t.Fatalf("read tenant name = %q", tenantName)
	}
	if _, err := restrictedPool.Exec(ctx, "UPDATE tenants SET name = 'runtime-renamed' WHERE id = $1", tenantID); err != nil {
		t.Fatalf("runtime role can no longer update business rows: %v", err)
	}

	_, err = restrictedPool.Exec(ctx, "CREATE TABLE privilege_escalation (id integer)")
	requireSQLState(t, err, "42501")
	_, err = restrictedPool.Exec(ctx, "DROP TABLE tenants")
	requireSQLState(t, err, "42501")
	_, err = restrictedPool.Exec(ctx, "TRUNCATE tenants")
	requireSQLState(t, err, "42501")

	// The migration ledger is read-only, so a compromised runtime account cannot
	// forge applied versions or hide a pending migration.
	_, err = restrictedPool.Exec(ctx, "DELETE FROM yce_schema_migrations")
	requireSQLState(t, err, "42501")
	_, err = restrictedPool.Exec(ctx, "UPDATE yce_schema_migrations SET name = name")
	requireSQLState(t, err, "42501")
	_, err = restrictedPool.Exec(ctx, "INSERT INTO yce_schema_migrations (version, name, checksum) VALUES (999, 'x', repeat('0', 64))")
	requireSQLState(t, err, "42501")
	_, err = restrictedPool.Exec(ctx, "TRUNCATE yce_schema_migrations")
	requireSQLState(t, err, "42501")

	assertPublicCannotCreate(t, ctx, adminPool, schema)

	// A checksum mismatch is reported before any pending-migration decision, so
	// the runtime role cannot start over drifted history.
	if _, err := ownerPool.Exec(ctx, `
UPDATE yce_schema_migrations SET checksum = repeat('0', 64) WHERE version = $1
`, latest.version); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(ctx, restrictedPool); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("runtime role accepted a tampered checksum: %v", err)
	}
	if _, err := ownerPool.Exec(ctx, `
UPDATE yce_schema_migrations SET checksum = $1 WHERE version = $2
`, latest.checksum, latest.version); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(ctx, restrictedPool); err != nil {
		t.Fatalf("runtime role could not start after the checksum was restored: %v", err)
	}

	// A pending migration needs DDL. The runtime role must fail with a directed
	// error and must not create anything or record a version.
	tableCount := countNonLedgerTables(t, ctx, adminPool, schema)
	if _, err := ownerPool.Exec(ctx, "DELETE FROM yce_schema_migrations WHERE version = $1", latest.version); err != nil {
		t.Fatal(err)
	}
	_, err = Apply(ctx, restrictedPool)
	if err == nil {
		t.Fatal("runtime role applied a pending migration without CREATE")
	}
	if !strings.Contains(err.Error(), "missing migrations") || !strings.Contains(err.Error(), "migration owner") {
		t.Fatalf("pending migration error = %v, want a directed migration owner message", err)
	}
	if got := countNonLedgerTables(t, ctx, adminPool, schema); got != tableCount {
		t.Fatalf("failed runtime migration changed table count from %d to %d", tableCount, got)
	}
	if rows, _ := countMigrationRows(t, ctx, ownerPool); rows != ownerRows-1 {
		t.Fatalf("failed runtime migration recorded a version: %d rows", rows)
	}
}

func runMinimalPrivileges(t *testing.T, ctx context.Context, pool *pgxpool.Pool, role, schema string) {
	t.Helper()

	grants, err := os.ReadFile(minimalPrivilegesFile)
	if err != nil {
		t.Fatalf("read %s: %v", minimalPrivilegesFile, err)
	}
	statements := strings.ReplaceAll(string(grants), "yce_app", role)
	statements = strings.ReplaceAll(statements, "public", schema)
	for _, statement := range strings.Split(stripSQLLineComments(statements), ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("apply minimal privileges: %v", err)
		}
	}
}

func newRestrictedPool(t *testing.T, ctx context.Context, pool *pgxpool.Pool, quotedRole string) *pgxpool.Pool {
	t.Helper()

	config := pool.Config()
	config.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, "SET ROLE "+quotedRole)
		return err
	}
	restricted, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	return restricted
}

func countMigrationRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (int, time.Time) {
	t.Helper()

	var count int
	var appliedAt time.Time
	if err := pool.QueryRow(ctx, `
SELECT count(*), COALESCE(max(applied_at), to_timestamp(0))
FROM yce_schema_migrations
`).Scan(&count, &appliedAt); err != nil {
		t.Fatal(err)
	}
	return count, appliedAt
}

func countNonLedgerTables(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string) int {
	t.Helper()

	var count int
	if err := pool.QueryRow(ctx, `
SELECT count(*)
FROM information_schema.tables
WHERE table_schema = $1
  AND table_name <> 'yce_schema_migrations'
`, schema).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// assertPublicCannotCreate grants a fresh role only USAGE, then proves the grant
// script removed the default PUBLIC CREATE on the schema.
func assertPublicCannotCreate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string) {
	t.Helper()

	probe := "yce_public_probe_" + strings.TrimPrefix(schema, "yce_privilege_")
	quotedProbe := pgx.Identifier{probe}.Sanitize()
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE ROLE "+quotedProbe+" LOGIN"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupContext, "DROP OWNED BY "+quotedProbe)
		if _, err := pool.Exec(cleanupContext, "DROP ROLE "+quotedProbe); err != nil {
			t.Errorf("drop PUBLIC probe role: %v", err)
		}
	})
	if _, err := pool.Exec(ctx, "GRANT USAGE ON SCHEMA "+quotedSchema+" TO "+quotedProbe); err != nil {
		t.Fatal(err)
	}

	connection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	if _, err := connection.Exec(ctx, "SET ROLE "+quotedProbe); err != nil {
		t.Fatal(err)
	}
	defer connection.Exec(context.Background(), "RESET ROLE")

	_, err = connection.Exec(ctx, "CREATE TABLE "+quotedSchema+".public_create_probe (id integer)")
	requireSQLState(t, err, "42501")
}

func stripSQLLineComments(script string) string {
	var builder strings.Builder
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		builder.WriteString(line)
		builder.WriteString("\n")
	}
	return builder.String()
}
