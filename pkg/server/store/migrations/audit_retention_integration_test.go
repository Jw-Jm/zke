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

// TestAuditRetentionRequiresDeliveryEvidenceAndSixMonths proves the retention
// function does not trust the caller: a future cutoff is clamped, an event
// without a delivery row survives, and the old session-variable trigger bypass
// no longer works.
func TestAuditRetentionRequiresDeliveryEvidenceAndSixMonths(t *testing.T) {
	databaseURL := requireMigrationTestDatabaseURL(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	adminPool, ownerPool, schema := openIsolatedSchema(t, ctx, databaseURL, "yce_retention")
	if _, err := Apply(ctx, ownerPool); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	old := now.AddDate(0, -7, 0)
	recent := now.AddDate(0, -1, 0)
	ids := map[string]string{
		"delivered_old":    "00000000-0000-4000-8000-000000000401",
		"delivered_recent": "00000000-0000-4000-8000-000000000402",
		"undelivered_old":  "00000000-0000-4000-8000-000000000403",
	}
	for name, id := range ids {
		createdAt := old
		if name == "delivered_recent" {
			createdAt = recent
		}
		if _, err := ownerPool.Exec(ctx, `
INSERT INTO audit_events (
    id, actor_type, scope_type, action, target_type, result, request_id, created_at
) VALUES ($1, 'system', 'global', 'audit.retention.purge', 'audit_archive',
          'succeeded', $2, $3)
`, id, "retention-"+name, createdAt); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := ownerPool.Exec(ctx, `
INSERT INTO audit_archive_segments (
    segment, event_count, first_event_id, last_event_id, first_created_at,
    last_created_at, digest, integrity_status, verified_at
) VALUES ('segment-1', 2, $1::uuid, $2::uuid, $3, $4, $5, 'verified', $6)
`, ids["delivered_old"], ids["delivered_recent"], old, recent,
		"sha256:"+strings.Repeat("0", 64), now); err != nil {
		t.Fatal(err)
	}
	if _, err := ownerPool.Exec(ctx, `
INSERT INTO audit_archive_event_deliveries (event_id, segment)
VALUES ($1::uuid, 'segment-1'), ($2::uuid, 'segment-1')
`, ids["delivered_old"], ids["delivered_recent"]); err != nil {
		t.Fatal(err)
	}

	// Without a heartbeat or an integrity verdict nothing may be deleted.
	if removed := purge(t, ctx, ownerPool, now); removed != 0 {
		t.Fatalf("purge without a heartbeat removed %d events", removed)
	}
	if _, err := ownerPool.Exec(ctx, `
UPDATE audit_archive_state
SET integrity_status = 'ok', archive_worker_heartbeat_at = $1, integrity_checked_at = $1
`, now); err != nil {
		t.Fatal(err)
	}

	// A cutoff of "now" is clamped to six calendar months: the seven-month-old
	// delivered event goes, the one-month-old delivered event and the
	// undelivered seven-month-old event stay.
	if removed := purge(t, ctx, ownerPool, now); removed != 1 {
		t.Fatalf("purge removed %d events, want 1", removed)
	}
	remaining := remainingAuditIDs(t, ctx, ownerPool)
	if len(remaining) != 2 {
		t.Fatalf("remaining events = %v", remaining)
	}
	if !contains(remaining, ids["delivered_recent"]) || !contains(remaining, ids["undelivered_old"]) {
		t.Fatalf("wrong events survived retention: %v", remaining)
	}

	// A failed integrity verdict blocks the next sweep even when the event is
	// old and has a delivery row.
	if _, err := ownerPool.Exec(ctx, `
UPDATE audit_archive_state SET integrity_status = 'failed', integrity_error = 'segment missing'
`); err != nil {
		t.Fatal(err)
	}
	if removed := purge(t, ctx, ownerPool, now); removed != 0 {
		t.Fatalf("purge ran with a failed integrity verdict: %d", removed)
	}
	if _, err := ownerPool.Exec(ctx, `
UPDATE audit_archive_state
SET integrity_status = 'ok', integrity_error = NULL,
    consecutive_failures = 1, last_error = 'disk full'
`); err != nil {
		t.Fatal(err)
	}
	if removed := purge(t, ctx, ownerPool, now); removed != 0 {
		t.Fatalf("purge ran while archive delivery was failing: %d", removed)
	}
	if _, err := ownerPool.Exec(ctx, `
UPDATE audit_archive_state
SET consecutive_failures = 0, last_error = NULL
`); err != nil {
		t.Fatal(err)
	}

	// The old escape hatch was a session variable any role could set.
	if _, err := ownerPool.Exec(ctx, "SELECT set_config('yce.audit_retention_purge', 'on', false)"); err != nil {
		t.Fatal(err)
	}
	_, err := ownerPool.Exec(ctx, "DELETE FROM audit_events WHERE id = $1::uuid", ids["undelivered_old"])
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("direct delete error = %v, want append-only", err)
	}
	_, err = ownerPool.Exec(ctx, "UPDATE audit_events SET result = 'failed'")
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("direct update error = %v, want append-only", err)
	}

	testRuntimeAuditPrivileges(t, ctx, adminPool, ownerPool, schema, ids, now)
}

func purge(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cutoff time.Time) int64 {
	t.Helper()
	var removed int64
	if err := pool.QueryRow(ctx, "SELECT yce_purge_archived_audit_events($1)", cutoff).Scan(&removed); err != nil {
		t.Fatal(err)
	}
	return removed
}

func remainingAuditIDs(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(ctx, "SELECT id::text FROM audit_events ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func testRuntimeAuditPrivileges(
	t *testing.T,
	ctx context.Context,
	adminPool *pgxpool.Pool,
	ownerPool *pgxpool.Pool,
	schema string,
	ids map[string]string,
	now time.Time,
) {
	t.Helper()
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

	role := "yce_app_" + strings.TrimPrefix(schema, "yce_retention_")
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
	runMinimalPrivileges(t, ctx, ownerPool, role, schema)

	restricted := newRestrictedPool(t, ctx, ownerPool, quotedRole)
	t.Cleanup(restricted.Close)

	// The runtime role still records events and can call the guarded retention
	// function; everything that would rewrite evidence is denied.
	if _, err := restricted.Exec(ctx, `
INSERT INTO audit_events (
    id, actor_type, scope_type, action, target_type, result, request_id, created_at
) VALUES (gen_random_uuid(), 'system', 'global', 'audit.archive.verify',
          'audit_archive', 'succeeded', 'runtime-insert', $1)
`, now); err != nil {
		t.Fatalf("runtime role cannot record an audit event: %v", err)
	}
	var removed int64
	if err := restricted.QueryRow(ctx,
		"SELECT yce_purge_archived_audit_events($1)", now,
	).Scan(&removed); err != nil {
		t.Fatalf("runtime role cannot run the guarded retention function: %v", err)
	}

	_, err := restricted.Exec(ctx, "DELETE FROM audit_events WHERE id = $1::uuid", ids["undelivered_old"])
	requireSQLState(t, err, "42501")
	_, err = restricted.Exec(ctx, "UPDATE audit_events SET result = 'failed'")
	requireSQLState(t, err, "42501")
	_, err = restricted.Exec(ctx, "DELETE FROM audit_archive_event_deliveries")
	requireSQLState(t, err, "42501")
	_, err = restricted.Exec(ctx, "UPDATE audit_archive_event_deliveries SET segment = segment")
	requireSQLState(t, err, "42501")
	_, err = restricted.Exec(ctx, "DELETE FROM audit_archive_segments")
	requireSQLState(t, err, "42501")
	_, err = restricted.Exec(ctx, "TRUNCATE audit_events")
	requireSQLState(t, err, "42501")

	// The segment integrity verdict is the one allowed update, because it is
	// what the verifier records; its identity and digest stay immutable.
	if _, err := restricted.Exec(ctx, `
UPDATE audit_archive_segments SET integrity_status = 'corrupt', verified_at = $1
WHERE segment = 'segment-1'
`, now); err != nil {
		t.Fatalf("runtime role cannot record a segment integrity verdict: %v", err)
	}
	_, err = restricted.Exec(ctx, `
UPDATE audit_archive_segments SET digest = 'sha256:' || repeat('1', 64)
WHERE segment = 'segment-1'
`)
	requireSQLState(t, err, "42501")
}
