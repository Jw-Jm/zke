package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// auditArchiveLockID serialises the archiver across Server processes. It is a
// session-level advisory lock held on a dedicated connection, like the Server
// PKI lock, because archive writing is not one transaction: the file is written
// first and the delivery rows are recorded afterwards.
const auditArchiveLockID int64 = 0x59434541524348

// AuditArchiveState is the archive failure and integrity state. The watermark
// is retained for display and older readers only; retention reads per-event
// deliveries, never this ordering fact.
type AuditArchiveState struct {
	WatermarkCreatedAt  time.Time
	WatermarkID         string
	LastSegment         string
	LastArchivedCount   int64
	LastArchivedAt      time.Time
	LastAttemptAt       time.Time
	ConsecutiveFailures int
	LastError           string
	IntegrityStatus     string
	IntegrityError      string
	IntegrityCheckedAt  time.Time
	HeartbeatAt         time.Time
	UpdatedAt           time.Time
}

// AuditArchiveSegment is the durable record of a written segment. Verification
// and retention both read it instead of inferring delivery from a watermark.
type AuditArchiveSegment struct {
	Segment         string
	EventCount      int64
	FirstEventID    string
	LastEventID     string
	FirstCreatedAt  time.Time
	LastCreatedAt   time.Time
	Digest          string
	KeyVersion      string
	IntegrityStatus string
	DeliveredAt     time.Time
	VerifiedAt      time.Time
}

type AuditArchiveLock struct {
	connection *pgxpool.Conn
}

// TryAcquireAuditArchiveLock reports a busy archiver rather than waiting: a
// second process has nothing to add and should let the active one finish.
func (store *AuditStore) TryAcquireAuditArchiveLock(
	ctx context.Context,
) (*AuditArchiveLock, bool, error) {
	connection, err := store.pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("acquire database connection for audit archive: %w", err)
	}
	var acquired bool
	if err := connection.QueryRow(
		ctx,
		"SELECT pg_try_advisory_lock($1)",
		auditArchiveLockID,
	).Scan(&acquired); err != nil {
		connection.Release()
		return nil, false, fmt.Errorf("lock audit archive: %w", err)
	}
	if !acquired {
		connection.Release()
		return nil, false, nil
	}
	return &AuditArchiveLock{connection: connection}, true, nil
}

func (lock *AuditArchiveLock) Close(ctx context.Context) error {
	if lock == nil || lock.connection == nil {
		return nil
	}
	connection := lock.connection
	lock.connection = nil
	defer connection.Release()
	if _, err := connection.Exec(
		ctx,
		"SELECT pg_advisory_unlock($1)",
		auditArchiveLockID,
	); err != nil {
		return fmt.Errorf("unlock audit archive: %w", err)
	}
	return nil
}

func (store *AuditStore) GetAuditArchiveState(
	ctx context.Context,
) (AuditArchiveState, error) {
	var state AuditArchiveState
	var watermarkTime *time.Time
	var watermarkID *string
	var lastArchivedAt *time.Time
	var lastAttemptAt *time.Time
	var integrityCheckedAt *time.Time
	var heartbeatAt *time.Time
	if err := store.pool.QueryRow(ctx, `
SELECT
    watermark_created_at,
    watermark_id::text,
    COALESCE(last_segment, ''),
    last_archived_count,
    last_archived_at,
    last_attempt_at,
    consecutive_failures,
    COALESCE(last_error, ''),
    integrity_status,
    COALESCE(integrity_error, ''),
    integrity_checked_at,
    archive_worker_heartbeat_at,
    updated_at
FROM audit_archive_state
WHERE singleton = true
`).Scan(
		&watermarkTime,
		&watermarkID,
		&state.LastSegment,
		&state.LastArchivedCount,
		&lastArchivedAt,
		&lastAttemptAt,
		&state.ConsecutiveFailures,
		&state.LastError,
		&state.IntegrityStatus,
		&state.IntegrityError,
		&integrityCheckedAt,
		&heartbeatAt,
		&state.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AuditArchiveState{}, nil
		}
		return AuditArchiveState{}, fmt.Errorf("load audit archive state: %w", err)
	}
	if watermarkTime != nil {
		state.WatermarkCreatedAt = *watermarkTime
	}
	if watermarkID != nil {
		state.WatermarkID = *watermarkID
	}
	if lastArchivedAt != nil {
		state.LastArchivedAt = *lastArchivedAt
	}
	if lastAttemptAt != nil {
		state.LastAttemptAt = *lastAttemptAt
	}
	if integrityCheckedAt != nil {
		state.IntegrityCheckedAt = *integrityCheckedAt
	}
	if heartbeatAt != nil {
		state.HeartbeatAt = *heartbeatAt
	}
	return state, nil
}

// ListUndeliveredAuditBatch reads events that have no delivery row. Ordering is
// stable for the batch, but correctness does not depend on it: an event
// committed later with an earlier created_at is still found because the
// predicate is delivery, not a watermark. The archive lock makes concurrent
// archivers unnecessary; the delivery primary key makes a duplicate insert
// impossible if one appears anyway.
func (store *AuditStore) ListUndeliveredAuditBatch(
	ctx context.Context,
	limit int,
) ([]AuditRecord, error) {
	rows, err := store.pool.Query(ctx, `
SELECT
    event.id::text,
    event.actor_type,
    COALESCE(event.actor_user_id::text, ''),
    COALESCE(event.actor_user_name, ''),
    COALESCE(event.actor_agent_id::text, ''),
    event.scope_type,
    COALESCE(event.tenant_id::text, ''),
    COALESCE(event.tenant_name, ''),
    COALESCE(event.project_id::text, ''),
    COALESCE(event.project_name, ''),
    COALESCE(event.cluster_id::text, ''),
    COALESCE(event.cluster_name, ''),
    event.action,
    event.target_type,
    COALESCE(event.target_id::text, ''),
    COALESCE(event.target_name, ''),
    event.result,
    event.request_id,
    COALESCE(host(event.actor_ip), ''),
    event.detail,
    event.created_at
FROM audit_events AS event
WHERE NOT EXISTS (
    SELECT 1
    FROM audit_archive_event_deliveries AS delivery
    WHERE delivery.event_id = event.id
)
ORDER BY event.created_at, event.id
LIMIT $1
`, limit)
	if err != nil {
		return nil, fmt.Errorf("list undelivered audit batch: %w", err)
	}
	defer rows.Close()
	records := make([]AuditRecord, 0, limit)
	for rows.Next() {
		record, err := scanAuditRecord(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read undelivered audit batch: %w", err)
	}
	return records, nil
}

func (store *AuditStore) ListAuditArchiveSegments(
	ctx context.Context,
) ([]AuditArchiveSegment, error) {
	rows, err := store.pool.Query(ctx, `
SELECT
    segment,
    event_count,
    first_event_id::text,
    last_event_id::text,
    first_created_at,
    last_created_at,
    digest,
    key_version,
    integrity_status,
    delivered_at,
    verified_at
FROM audit_archive_segments
ORDER BY first_created_at, segment
`)
	if err != nil {
		return nil, fmt.Errorf("list audit archive segments: %w", err)
	}
	defer rows.Close()
	segments := make([]AuditArchiveSegment, 0)
	for rows.Next() {
		var item AuditArchiveSegment
		var verifiedAt *time.Time
		if err := rows.Scan(
			&item.Segment,
			&item.EventCount,
			&item.FirstEventID,
			&item.LastEventID,
			&item.FirstCreatedAt,
			&item.LastCreatedAt,
			&item.Digest,
			&item.KeyVersion,
			&item.IntegrityStatus,
			&item.DeliveredAt,
			&verifiedAt,
		); err != nil {
			return nil, fmt.Errorf("scan audit archive segment: %w", err)
		}
		if verifiedAt != nil {
			item.VerifiedAt = *verifiedAt
		}
		segments = append(segments, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read audit archive segments: %w", err)
	}
	return segments, nil
}

// RecordAuditArchiveSegment writes the delivery evidence for a segment whose
// file is already durable. The segment row, one delivery row per event and the
// state update commit together; a failure leaves the file as an orphan that the
// next reconciliation adopts.
func (store *AuditStore) RecordAuditArchiveSegment(
	ctx context.Context,
	segment AuditArchiveSegment,
	eventIDs []string,
	now time.Time,
) error {
	return store.recordAuditArchiveSegment(ctx, segment, eventIDs, now, false)
}

// AdoptAuditArchiveSegment records a verified segment file left by a crash
// between the durable rename and the delivery commit.
func (store *AuditStore) AdoptAuditArchiveSegment(
	ctx context.Context,
	segment AuditArchiveSegment,
	eventIDs []string,
	now time.Time,
) error {
	return store.recordAuditArchiveSegment(ctx, segment, eventIDs, now, true)
}

func (store *AuditStore) recordAuditArchiveSegment(
	ctx context.Context,
	segment AuditArchiveSegment,
	eventIDs []string,
	now time.Time,
	adopted bool,
) error {
	if len(eventIDs) == 0 || int64(len(eventIDs)) != segment.EventCount {
		return errors.New("audit archive segment delivery count does not match its events")
	}
	transaction, err := store.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin audit archive delivery: %w", err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	tag, err := transaction.Exec(ctx, `
INSERT INTO audit_archive_segments (
    segment,
    event_count,
    first_event_id,
    last_event_id,
    first_created_at,
    last_created_at,
    digest,
    key_version,
    integrity_status,
    delivered_at,
    verified_at
) VALUES ($1, $2, $3::uuid, $4::uuid, $5, $6, $7, $8, 'verified', $9, $9)
ON CONFLICT (segment) DO NOTHING
`, segment.Segment,
		segment.EventCount,
		segment.FirstEventID,
		segment.LastEventID,
		segment.FirstCreatedAt,
		segment.LastCreatedAt,
		segment.Digest,
		segment.KeyVersion,
		now,
	)
	if err != nil {
		return fmt.Errorf("record audit archive segment: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("audit archive segment %s is already recorded", segment.Segment)
	}

	deliveries, err := transaction.Exec(ctx, `
INSERT INTO audit_archive_event_deliveries (event_id, segment, delivered_at)
SELECT event_id, $2, $3
FROM unnest($1::uuid[]) AS delivery(event_id)
ON CONFLICT (event_id) DO NOTHING
`, eventIDs, segment.Segment, now)
	if err != nil {
		return fmt.Errorf("record audit archive deliveries: %w", err)
	}
	if deliveries.RowsAffected() != int64(len(eventIDs)) {
		return fmt.Errorf(
			"audit archive segment %s overlaps events that are already delivered",
			segment.Segment,
		)
	}

	// An adoption restores an earlier segment; it must not claim to be newer
	// than the segment that was delivered most recently.
	stateUpdate := `
UPDATE audit_archive_state
SET last_segment = $1,
    last_archived_count = $2,
    last_archived_at = $3,
    last_attempt_at = $3,
    watermark_created_at = $4,
    watermark_id = $5::uuid,
    consecutive_failures = 0,
    last_error = NULL,
    archive_worker_heartbeat_at = $3,
    updated_at = $3
WHERE singleton = true
`
	if adopted {
		stateUpdate = `
UPDATE audit_archive_state
SET archive_worker_heartbeat_at = $1,
    updated_at = $1
WHERE singleton = true
`
	}
	arguments := []any{
		segment.Segment,
		segment.EventCount,
		now,
		segment.LastCreatedAt,
		segment.LastEventID,
	}
	if adopted {
		// pgx sends positional parameters, so the adopted statement must use
		// 1..n with no gaps. Referencing $3 alone made the server reject the
		// query with 42P18 because it could not infer $1 or $2.
		arguments = []any{now}
	}
	if _, err := transaction.Exec(ctx, stateUpdate, arguments...); err != nil {
		return fmt.Errorf("update audit archive state: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit audit archive delivery: %w", err)
	}
	return nil
}

func (store *AuditStore) MarkAuditArchiveFailure(
	ctx context.Context,
	message string,
	now time.Time,
) error {
	if _, err := store.pool.Exec(ctx, `
UPDATE audit_archive_state
SET last_attempt_at = $1,
    consecutive_failures = consecutive_failures + 1,
    last_error = left($2, 1024),
    archive_worker_heartbeat_at = $1,
    updated_at = $1
WHERE singleton = true
`, now, message); err != nil {
		return fmt.Errorf("record audit archive failure: %w", err)
	}
	return nil
}

// ClearAuditArchiveFailure marks a successful attempt. It runs after a clean
// reconciliation even when there was nothing new to deliver, so a fixed disk
// does not leave the previous failure blocking retention forever.
func (store *AuditStore) ClearAuditArchiveFailure(
	ctx context.Context,
	now time.Time,
) error {
	if _, err := store.pool.Exec(ctx, `
UPDATE audit_archive_state
SET last_attempt_at = $1,
    consecutive_failures = 0,
    last_error = NULL,
    archive_worker_heartbeat_at = $1,
    updated_at = $1
WHERE singleton = true
`, now); err != nil {
		return fmt.Errorf("clear audit archive failure: %w", err)
	}
	return nil
}

func (store *AuditStore) MarkAuditArchiveHeartbeat(
	ctx context.Context,
	now time.Time,
) error {
	if _, err := store.pool.Exec(ctx, `
UPDATE audit_archive_state
SET archive_worker_heartbeat_at = $1,
    updated_at = $1
WHERE singleton = true
`, now); err != nil {
		return fmt.Errorf("record audit archive heartbeat: %w", err)
	}
	return nil
}

func (store *AuditStore) MarkAuditArchiveIntegrity(
	ctx context.Context,
	ok bool,
	message string,
	now time.Time,
) error {
	status := "failed"
	if ok {
		status = "ok"
	}
	if _, err := store.pool.Exec(ctx, `
UPDATE audit_archive_state
SET integrity_status = $1,
    integrity_error = CASE WHEN $1 = 'ok' THEN NULL ELSE left($2, 1024) END,
    integrity_checked_at = $3,
    updated_at = $3
WHERE singleton = true
`, status, message, now); err != nil {
		return fmt.Errorf("record audit archive integrity: %w", err)
	}
	return nil
}

func (store *AuditStore) MarkAuditArchiveSegmentIntegrity(
	ctx context.Context,
	segment string,
	status string,
	now time.Time,
) error {
	if status != "verified" && status != "missing" && status != "corrupt" {
		return errors.New("invalid audit archive segment integrity status")
	}
	if _, err := store.pool.Exec(ctx, `
UPDATE audit_archive_segments
SET integrity_status = $2,
    verified_at = $3
WHERE segment = $1
`, segment, status, now); err != nil {
		return fmt.Errorf("record audit archive segment integrity: %w", err)
	}
	return nil
}

// PurgeArchivedAuditBefore asks the database to delete events older than the
// cutoff. The function recomputes the six-month floor and checks a delivery row
// per event; this method deliberately passes no watermark because an ordering
// fact cannot prove delivery.
func (store *AuditStore) PurgeArchivedAuditBefore(
	ctx context.Context,
	cutoff time.Time,
) (int64, error) {
	if cutoff.IsZero() {
		return 0, nil
	}
	var removed int64
	if err := store.pool.QueryRow(ctx, `
SELECT yce_purge_archived_audit_events($1)
`, cutoff).Scan(&removed); err != nil {
		return 0, fmt.Errorf("purge archived audit events: %w", err)
	}
	return removed, nil
}

// ListAuditRecordsForExport reads one bounded set in ascending order. It is a
// separate query from the paged list because an export is a point-in-time
// snapshot: paging it would shift under inserts and the manifest would describe
// a set that never existed together.
func (store *AuditStore) ListAuditRecordsForExport(
	ctx context.Context,
	input ListAuditRecordsParams,
	limit int,
) ([]AuditRecord, error) {
	detailContains := []byte(`{}`)
	if len(input.DetailContains) > 0 {
		var err error
		detailContains, err = json.Marshal(input.DetailContains)
		if err != nil {
			return nil, fmt.Errorf("encode audit detail filter: %w", err)
		}
	}
	var since, until any
	if !input.Since.IsZero() {
		since = input.Since
	}
	if !input.Until.IsZero() {
		until = input.Until
	}
	rows, err := store.pool.Query(ctx, `
SELECT
    id::text,
    actor_type,
    COALESCE(actor_user_id::text, ''),
    COALESCE(actor_user_name, ''),
    COALESCE(actor_agent_id::text, ''),
    scope_type,
    COALESCE(tenant_id::text, ''),
    COALESCE(tenant_name, ''),
    COALESCE(project_id::text, ''),
    COALESCE(project_name, ''),
    COALESCE(cluster_id::text, ''),
    COALESCE(cluster_name, ''),
    action,
    target_type,
    COALESCE(target_id::text, ''),
    COALESCE(target_name, ''),
    result,
    request_id,
    COALESCE(host(actor_ip), ''),
    detail,
    created_at
FROM audit_events
WHERE (
        $1::boolean
        OR (
            scope_type <> 'global'
            AND (
                tenant_id = ANY($2::uuid[])
                OR project_id = ANY($3::uuid[])
            )
        )
    )
  AND ($4 = '' OR actor_type = $4)
  AND ($5 = '' OR result = $5)
  AND ($6 = '' OR action = $6)
  AND ($7 = '' OR target_type = $7)
  AND ($8 = '' OR request_id = $8)
  AND ($9 = '' OR tenant_id = $9::uuid)
  AND ($10 = '' OR project_id = $10::uuid)
  AND ($11 = '' OR cluster_id = $11::uuid)
  AND ($12::timestamptz IS NULL OR created_at >= $12::timestamptz)
  AND ($13::timestamptz IS NULL OR created_at < $13::timestamptz)
  AND (COALESCE(cardinality($14::text[]), 0) = 0 OR action = ANY($14::text[]))
  AND ($15::jsonb = '{}'::jsonb OR detail @> $15::jsonb)
ORDER BY created_at, id
LIMIT $16
`,
		input.GlobalVisible,
		input.TenantIDs,
		input.ProjectIDs,
		input.ActorType,
		input.Result,
		input.Action,
		input.TargetType,
		input.RequestID,
		input.TenantID,
		input.ProjectID,
		input.ClusterID,
		since,
		until,
		input.Actions,
		detailContains,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list audit export: %w", err)
	}
	defer rows.Close()
	records := make([]AuditRecord, 0, limit)
	for rows.Next() {
		record, err := scanAuditRecord(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read audit export: %w", err)
	}
	return records, nil
}
