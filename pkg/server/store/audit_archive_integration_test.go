package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"yce/pkg/server/audit"
	"yce/pkg/server/store"
)

func TestAuditArchiveDeliverySurvivesOutOfOrderAndEqualTimestamps(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	// A is inserted and archived first. B is committed later but carries an
	// earlier created_at, so a (created_at, id) watermark would have passed it
	// and retention would later have deleted it unarchived.
	insertAuditEvent(t, ctx, pool, "00000000-0000-4000-8000-000000000201", base)
	insertAuditEvent(t, ctx, pool, "00000000-0000-4000-8000-000000000202", base.Add(-30*24*time.Hour))
	// The higher UUID is inserted first. Equal timestamps must not let the
	// second event disappear behind an ordering cursor.
	insertAuditEvent(t, ctx, pool, "00000000-0000-4000-8000-000000000204", base)
	insertAuditEvent(t, ctx, pool, "00000000-0000-4000-8000-000000000203", base)

	recordAuditSegment(t, ctx, auditStore, "segment-later", []store.AuditRecord{{
		ID:        "00000000-0000-4000-8000-000000000201",
		CreatedAt: base,
	}}, base.Add(time.Hour))

	after, err := auditStore.ListUndeliveredAuditBatch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 3 {
		t.Fatalf("undelivered batch = %+v, want the earlier event and both equal-timestamp events", after)
	}
	if after[0].ID != "00000000-0000-4000-8000-000000000202" {
		t.Fatalf("earlier created_at was lost behind the delivery cursor: %+v", after)
	}
	// Equal created_at is still an unambiguous order, but delivery does not
	// depend on which UUID the database returns first: both are undelivered.
	if after[1].CreatedAt != after[2].CreatedAt {
		t.Fatalf("fixture times differ: %s and %s", after[1].CreatedAt, after[2].CreatedAt)
	}
	recordAuditSegment(t, ctx, auditStore, "segment-rest", after, base.Add(2*time.Hour))

	none, err := auditStore.ListUndeliveredAuditBatch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("undelivered after two successful segments = %+v", none)
	}
}

func TestAuditRetentionUsesPerEventDeliveryAndSixMonthFloor(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.AddDate(0, -7, 0)

	ids := []string{
		"00000000-0000-4000-8000-000000000301",
		"00000000-0000-4000-8000-000000000302",
		"00000000-0000-4000-8000-000000000303",
	}
	for _, id := range ids {
		insertAuditEvent(t, ctx, pool, id, old)
	}

	delivered, err := auditStore.ListUndeliveredAuditBatch(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	recordAuditSegment(t, ctx, auditStore, "segment-delivered", delivered, now)
	if err := auditStore.MarkAuditArchiveHeartbeat(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := auditStore.MarkAuditArchiveIntegrity(ctx, true, "", now); err != nil {
		t.Fatal(err)
	}

	// The caller asks for a cutoff one hour ago. The database must clamp it to
	// six calendar months, still delete the delivered seven-month-old events,
	// and leave the undelivered one alone.
	purged, err := auditStore.PurgeArchivedAuditBefore(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if purged != 2 {
		t.Fatalf("purged %d events, want the two delivered events", purged)
	}
	var remaining []string
	rows, err := pool.Query(ctx, `
SELECT id::text FROM audit_events ORDER BY id
`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		remaining = append(remaining, id)
	}
	if len(remaining) != 1 || remaining[0] != ids[2] {
		t.Fatalf("remaining events = %v, want only the undelivered event", remaining)
	}

	// Even a session that sets the old bypass variable cannot delete directly.
	if _, err := pool.Exec(ctx, "SELECT set_config('yce.audit_retention_purge', 'on', false)"); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, "DELETE FROM audit_events WHERE id = $1::uuid", ids[2])
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("a direct audit delete error = %v, want append-only", err)
	}
}

func TestAuditArchiveAdoptionBindsItsParameters(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)
	now := time.Now().UTC().Truncate(time.Second)
	first := "00000000-0000-4000-8000-000000000601"
	second := "00000000-0000-4000-8000-000000000602"
	for _, id := range []string{first, second} {
		insertAuditEvent(t, ctx, pool, id, now.AddDate(0, -7, 0))
	}

	// This is the statement a real pgx connection rejected with 42P18 when the
	// adopted update referenced only $3: pgx sends positional values and cannot
	// infer the type of a gap. A fake store hid it.
	err := auditStore.AdoptAuditArchiveSegment(ctx, store.AuditArchiveSegment{
		Segment:        "audit-adoption-regression.ndjson",
		EventCount:     2,
		FirstEventID:   first,
		LastEventID:    second,
		FirstCreatedAt: now.AddDate(0, -7, 0),
		LastCreatedAt:  now.AddDate(0, -7, 0),
		Digest:         "sha256:" + strings.Repeat("a", 64),
	}, []string{first, second}, now)
	if err != nil {
		t.Fatalf("adopt archive segment: %v", err)
	}

	var deliveries int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_archive_event_deliveries",
	).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 2 {
		t.Fatalf("deliveries = %d, want 2", deliveries)
	}
	state, err := auditStore.GetAuditArchiveState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !state.HeartbeatAt.Equal(now) {
		t.Fatalf("heartbeat = %s, want %s", state.HeartbeatAt, now)
	}

	// Delivery continues after the adoption and the old events are not repeated.
	third := "00000000-0000-4000-8000-000000000603"
	insertAuditEvent(t, ctx, pool, third, now.AddDate(0, -7, 0))
	recordAuditSegment(t, ctx, auditStore, "audit-after-adoption.ndjson",
		[]store.AuditRecord{{ID: third, CreatedAt: now.AddDate(0, -7, 0)}}, now)

	pending, err := auditStore.ListUndeliveredAuditBatch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("undelivered after adoption = %+v", pending)
	}
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_archive_event_deliveries WHERE event_id = $1::uuid",
		first,
	).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Fatalf("adopted event delivered %d times, want 1", deliveries)
	}
}

func TestArchiverAdoptsTheOrphanAfterADeliveryFailureRecovers(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)
	directory := t.TempDir()
	archiver, err := audit.NewArchiver(auditStore, audit.ArchiveConfig{
		Directory: directory,
		BatchSize: 10,
		HMACKeys:  [][]byte{[]byte("recovery-archive-key")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	first := "00000000-0000-4000-8000-000000000611"
	insertAuditEvent(t, ctx, pool, first, now.AddDate(0, -7, 0))

	if _, err := pool.Exec(ctx, `
CREATE FUNCTION reject_archive_delivery() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'injected archive delivery failure';
END
$$;
CREATE TRIGGER reject_archive_delivery
BEFORE INSERT ON audit_archive_segments
FOR EACH ROW EXECUTE FUNCTION reject_archive_delivery();
`); err != nil {
		t.Fatal(err)
	}
	if _, err := archiver.ArchiveOnce(ctx); err == nil ||
		!strings.Contains(err.Error(), "injected archive delivery failure") {
		t.Fatalf("injected delivery failure = %v", err)
	}

	// The file is durable while the delivery row is not, which is the crash
	// window adoption exists for.
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("segments after failed delivery = %v, err = %v", entries, err)
	}
	var deliveries int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_archive_event_deliveries",
	).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 0 {
		t.Fatalf("deliveries after failed commit = %d, want 0", deliveries)
	}
	state, err := auditStore.GetAuditArchiveState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.ConsecutiveFailures == 0 ||
		!strings.Contains(state.LastError, "injected archive delivery failure") {
		t.Fatalf("failure state = %+v", state)
	}

	if _, err := pool.Exec(ctx,
		"DROP TRIGGER reject_archive_delivery ON audit_archive_segments",
	); err != nil {
		t.Fatal(err)
	}

	// A second event with an earlier created_at arrives while delivery is down.
	second := "00000000-0000-4000-8000-000000000612"
	insertAuditEvent(t, ctx, pool, second, now.AddDate(0, -7, 0).Add(-time.Hour))

	result, err := archiver.ArchiveOnce(ctx)
	if err != nil {
		t.Fatalf("archive after recovery: %v", err)
	}
	if result.EventCount != 1 {
		t.Fatalf("archive after recovery delivered %d events, want only the new one", result.EventCount)
	}

	segments, err := auditStore.ListAuditArchiveSegments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 2 {
		t.Fatalf("segments = %+v, want the adopted file and one new segment", segments)
	}
	pending, err := auditStore.ListUndeliveredAuditBatch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("undelivered after recovery = %+v", pending)
	}
	for _, id := range []string{first, second} {
		if err := pool.QueryRow(ctx,
			"SELECT count(*) FROM audit_archive_event_deliveries WHERE event_id = $1::uuid",
			id,
		).Scan(&deliveries); err != nil {
			t.Fatal(err)
		}
		if deliveries != 1 {
			t.Fatalf("event %s delivered %d times, want 1", id, deliveries)
		}
	}
	state, err = auditStore.GetAuditArchiveState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.ConsecutiveFailures != 0 || state.LastError != "" {
		t.Fatalf("failure state after recovery = %+v", state)
	}

	third, err := archiver.ArchiveOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if third.EventCount != 0 {
		t.Fatalf("third archive wrote %d events", third.EventCount)
	}
}

func TestRetentionVerifiesSegmentContentBeforePurge(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)
	directory := t.TempDir()
	archiver, err := audit.NewArchiver(auditStore, audit.ArchiveConfig{
		Directory: directory,
		BatchSize: 10,
		HMACKeys:  [][]byte{[]byte("retention-archive-key")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	first := "00000000-0000-4000-8000-000000000621"
	second := "00000000-0000-4000-8000-000000000622"
	insertAuditEvent(t, ctx, pool, first, now.AddDate(0, -10, 0))
	if result, err := archiver.ArchiveOnce(ctx); err != nil || result.EventCount != 1 {
		t.Fatalf("first archive = %+v, err = %v", result, err)
	}
	// The second event is committed later but is older, so it lands in its own
	// segment. Both segments are delivered before the corruption.
	insertAuditEvent(t, ctx, pool, second, now.AddDate(0, -11, 0))
	if result, err := archiver.ArchiveOnce(ctx); err != nil || result.EventCount != 1 {
		t.Fatalf("second archive = %+v, err = %v", result, err)
	}

	segments, err := auditStore.ListAuditArchiveSegments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 2 {
		t.Fatalf("segments = %+v", segments)
	}
	var damaged store.AuditArchiveSegment
	for _, segment := range segments {
		if segment.FirstEventID == second {
			damaged = segment
		}
	}
	if damaged.Segment == "" {
		t.Fatal("segment holding the older event was not found")
	}
	path := filepath.Join(directory, damaged.Segment)
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents[:8], 0o600); err != nil {
		t.Fatal(err)
	}

	// No explicit verify call: this is exactly the retention gate the sweep uses.
	healthy, err := archiver.CheckIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a truncated delivered segment passed the retention gate")
	}
	state, err := auditStore.GetAuditArchiveState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.IntegrityStatus != "failed" || !strings.Contains(state.IntegrityError, damaged.Segment) {
		t.Fatalf("integrity state = %+v", state)
	}
	segments, err = auditStore.ListAuditArchiveSegments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, segment := range segments {
		want := "verified"
		if segment.Segment == damaged.Segment {
			want = "corrupt"
		}
		if segment.IntegrityStatus != want {
			t.Fatalf("segment %s verdict = %q, want %q",
				segment.Segment, segment.IntegrityStatus, want)
		}
	}

	purged, err := auditStore.PurgeArchivedAuditBefore(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if purged != 0 {
		t.Fatalf("retention deleted %d events behind a corrupt segment", purged)
	}
	var remaining int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM audit_events").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatalf("remaining events = %d, want 2", remaining)
	}

	// A configured key that no longer matches is refused as well, even though
	// the files are intact.
	wrongKey, err := audit.NewArchiver(auditStore, audit.ArchiveConfig{
		Directory: directory,
		BatchSize: 10,
		HMACKeys:  [][]byte{[]byte("wrong-retention-key")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	healthy, err = wrongKey.CheckIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a wrong archive key passed the retention gate")
	}

	// A disabled archive cannot confirm delivery and must not allow retention.
	disabled, err := audit.NewArchiver(auditStore, audit.ArchiveConfig{
		BatchSize: 10,
		HMACKeys:  [][]byte{[]byte("retention-archive-key")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	healthy, err = disabled.CheckIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a disabled archive passed the retention gate")
	}

	// Restoring the file and the key is a safe recovery: the gate passes and
	// ordinary retention then removes the delivered, expired events.
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	healthy, err = archiver.CheckIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !healthy {
		t.Fatal("the restored archive did not recover")
	}
	purged, err = auditStore.PurgeArchivedAuditBefore(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if purged != 2 {
		t.Fatalf("retention purged %d events after recovery, want 2", purged)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM audit_events").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("remaining events after retention = %d, want 0", remaining)
	}
}

func insertAuditEvent(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	id string,
	createdAt time.Time,
) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
INSERT INTO audit_events (
    id, actor_type, scope_type, action, target_type, result, request_id, created_at
) VALUES ($1, 'system', 'global', 'audit.retention.purge', 'audit_archive',
          'succeeded', $2, $3)
`, id, "archive-store-"+id, createdAt); err != nil {
		t.Fatal(err)
	}
}

func TestArchiverDeliversOutOfOrderEventsAndStopsRetentionAfterFileLoss(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)
	directory := t.TempDir()
	archiver, err := audit.NewArchiver(auditStore, audit.ArchiveConfig{
		Directory: directory,
		BatchSize: 10,
		HMACKeys:  [][]byte{[]byte("integration-archive-key")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	base := now.AddDate(0, -7, 0)

	insertAuditEvent(t, ctx, pool, "00000000-0000-4000-8000-000000000501", base)
	if result, err := archiver.ArchiveOnce(ctx); err != nil || result.EventCount != 1 {
		t.Fatalf("first archive = %+v, err = %v", result, err)
	}

	// A later commit with an earlier created_at must still be delivered. A
	// watermark would have skipped it permanently.
	insertAuditEvent(t, ctx, pool, "00000000-0000-4000-8000-000000000502", base.Add(-48*time.Hour))
	if result, err := archiver.ArchiveOnce(ctx); err != nil || result.EventCount != 1 {
		t.Fatalf("out-of-order archive = %+v, err = %v", result, err)
	}
	pending, err := auditStore.ListUndeliveredAuditBatch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("undelivered after out-of-order commit = %+v", pending)
	}

	// Losing the directory is visible and blocks retention. The delivery rows
	// still exist, so a watermark-only purge would have deleted the events.
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 2 {
		t.Fatalf("segments = %v, err = %v", entries, err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	healthy, err := archiver.CheckIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a missing archive directory was reported healthy")
	}
	status, err := archiver.Status(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if status.Verification == nil || len(status.Verification.Failures) != 2 {
		t.Fatalf("verification = %+v", status.Verification)
	}
	if status.State.IntegrityStatus != "failed" {
		t.Fatalf("integrity status = %q", status.State.IntegrityStatus)
	}
	purged, err := auditStore.PurgeArchivedAuditBefore(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if purged != 0 {
		t.Fatalf("retention deleted %d events after the archive was lost", purged)
	}
}

func TestAuditArchiveLockIsExclusive(t *testing.T) {
	databaseURL := requireAuthTestDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := openIsolatedDatabase(t, ctx, databaseURL)
	applyMigrations(t, ctx, pool)
	auditStore := store.NewAuditStore(pool)

	lock, acquired, err := auditStore.TryAcquireAuditArchiveLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !acquired {
		t.Fatal("first archive lock was refused")
	}
	second, secondAcquired, err := auditStore.TryAcquireAuditArchiveLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if secondAcquired {
		t.Fatal("second archive lock was granted while the first was held")
	}
	_ = second
	if err := lock.Close(ctx); err != nil {
		t.Fatal(err)
	}
	third, thirdAcquired, err := auditStore.TryAcquireAuditArchiveLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !thirdAcquired {
		t.Fatal("archive lock was not released")
	}
	if err := third.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func recordAuditSegment(
	t *testing.T,
	ctx context.Context,
	auditStore *store.AuditStore,
	name string,
	records []store.AuditRecord,
	now time.Time,
) {
	t.Helper()
	if len(records) == 0 {
		t.Fatal("empty audit segment")
	}
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	first := records[0]
	last := records[len(records)-1]
	err := auditStore.RecordAuditArchiveSegment(ctx, store.AuditArchiveSegment{
		Segment:        name,
		EventCount:     int64(len(records)),
		FirstEventID:   first.ID,
		LastEventID:    last.ID,
		FirstCreatedAt: first.CreatedAt,
		LastCreatedAt:  last.CreatedAt,
		Digest:         "sha256:" + strings.Repeat("0", 64),
	}, ids, now)
	if err != nil {
		t.Fatal(err)
	}
}
