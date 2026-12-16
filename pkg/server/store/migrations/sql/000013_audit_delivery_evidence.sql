-- Task 07: per-event archive delivery evidence and database-enforced audit
-- retention.
--
-- 000012 advanced one watermark after a segment was written. A watermark is an
-- ordering fact, not a delivery fact: an event inserted later with an earlier
-- created_at sorts before the watermark and was never archived, yet the purge
-- function would delete it because it was older than the cutoff. Delivery is
-- now recorded per event, so reordering, equal timestamps and retries cannot
-- turn an undelivered event into a deletable one.
--
-- An archived segment is also a durable record now. Verification compares the
-- files on disk with these rows, so an emptied or truncated directory is a
-- reported failure instead of an empty success.

ALTER TABLE audit_archive_state
    ADD COLUMN integrity_status text NOT NULL DEFAULT 'unknown'
        CHECK (integrity_status IN ('unknown', 'ok', 'failed')),
    ADD COLUMN integrity_error text,
    ADD COLUMN integrity_checked_at timestamptz,
    -- The archiver refreshes this while it can deliver. Retention requires a
    -- fresh heartbeat, so a Server whose archive is disabled or wedged cannot
    -- delete already-delivered evidence merely because older deliveries exist.
    ADD COLUMN archive_worker_heartbeat_at timestamptz;

CREATE TABLE audit_archive_segments (
    segment text PRIMARY KEY CHECK (length(segment) > 0),
    event_count bigint NOT NULL CHECK (event_count > 0),
    first_event_id uuid NOT NULL,
    last_event_id uuid NOT NULL,
    first_created_at timestamptz NOT NULL,
    last_created_at timestamptz NOT NULL,
    digest text NOT NULL CHECK (digest LIKE 'sha256:%'),
    key_version text NOT NULL DEFAULT '',
    integrity_status text NOT NULL DEFAULT 'verified'
        CHECK (integrity_status IN ('verified', 'missing', 'corrupt')),
    delivered_at timestamptz NOT NULL DEFAULT now(),
    verified_at timestamptz
);

-- One row per archived event. This is the delivery credential retention reads.
CREATE TABLE audit_archive_event_deliveries (
    event_id uuid PRIMARY KEY REFERENCES audit_events (id) ON DELETE CASCADE,
    segment text NOT NULL REFERENCES audit_archive_segments (segment) ON DELETE RESTRICT,
    delivered_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX audit_archive_event_deliveries_segment_idx
    ON audit_archive_event_deliveries (segment);

-- A segment's event set and digest are evidence. Only its integrity verdict may
-- change, and only to a value from the closed vocabulary above. The runtime
-- role gets no DELETE on this table at all.
CREATE FUNCTION audit_archive_segments_reject_rewrite() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'audit archive segments are append-only';
    END IF;
    IF ROW(
        NEW.segment,
        NEW.event_count,
        NEW.first_event_id,
        NEW.last_event_id,
        NEW.first_created_at,
        NEW.last_created_at,
        NEW.digest,
        NEW.key_version,
        NEW.delivered_at
    ) IS DISTINCT FROM ROW(
        OLD.segment,
        OLD.event_count,
        OLD.first_event_id,
        OLD.last_event_id,
        OLD.first_created_at,
        OLD.last_created_at,
        OLD.digest,
        OLD.key_version,
        OLD.delivered_at
    ) THEN
        RAISE EXCEPTION 'audit archive segment evidence is immutable';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER audit_archive_segments_append_only
BEFORE UPDATE OR DELETE ON audit_archive_segments
FOR EACH ROW EXECUTE FUNCTION audit_archive_segments_reject_rewrite();

-- 000010/000012 let the trigger be bypassed by a session variable any role can
-- set for itself. That made "append-only" advisory. The trigger is now
-- unconditional; the one deletion path below temporarily disables it as the
-- migration owner, inside a transaction that rolls the whole change back if the
-- delete fails.
CREATE OR REPLACE FUNCTION audit_events_reject_mutation() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'audit_events are append-only';
END;
$$;

-- The old signature trusted the caller's watermark. Drop it so no caller can
-- keep using the weaker path after this migration.
DROP FUNCTION IF EXISTS yce_purge_archived_audit_events(timestamptz, timestamptz, uuid);

-- The fresh function recomputes both guards itself: it never deletes anything
-- less than six calendar months old, and it only deletes an event that has a
-- delivery row pointing at a segment the database still considers verified.
-- The body is generated because the schema name is not always `public`
-- (integration tests run the same migration in an isolated schema), and a
-- SECURITY DEFINER function must not resolve its tables through the caller's
-- search_path.
DO $migration$
DECLARE
    schema_name text := current_schema();
BEGIN
    EXECUTE format($create$
CREATE OR REPLACE FUNCTION %1$I.yce_purge_archived_audit_events(cutoff timestamptz)
RETURNS bigint
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $purge$
DECLARE
    effective_cutoff timestamptz;
    removed bigint;
    archive_ready boolean;
BEGIN
    IF cutoff IS NULL THEN
        RETURN 0;
    END IF;

    SELECT (state.integrity_status = 'ok'
            AND state.consecutive_failures = 0
            AND state.last_error IS NULL
            AND state.archive_worker_heartbeat_at IS NOT NULL
            AND state.archive_worker_heartbeat_at
                > statement_timestamp() - interval '25 hours')
      INTO archive_ready
      FROM %1$I.audit_archive_state AS state
     WHERE state.singleton = true;
    IF NOT COALESCE(archive_ready, false) THEN
        RETURN 0;
    END IF;

    -- The caller may ask for a shorter retention window, never a longer one.
    -- PostgreSQL clamps month arithmetic at month end, unlike Go's AddDate.
    effective_cutoff := LEAST(cutoff, statement_timestamp() - interval '6 months');

    ALTER TABLE %1$I.audit_events DISABLE TRIGGER audit_events_append_only;
    DELETE FROM %1$I.audit_events AS event
     WHERE event.created_at < effective_cutoff
       AND EXISTS (
           SELECT 1
             FROM %1$I.audit_archive_event_deliveries AS delivery
             JOIN %1$I.audit_archive_segments AS segment
               ON segment.segment = delivery.segment
            WHERE delivery.event_id = event.id
              AND segment.integrity_status = 'verified'
       );
    GET DIAGNOSTICS removed = ROW_COUNT;
    ALTER TABLE %1$I.audit_events ENABLE TRIGGER audit_events_append_only;

    RETURN removed;
END;
$purge$;
$create$, schema_name);

    EXECUTE format(
        'REVOKE ALL ON FUNCTION %1$I.yce_purge_archived_audit_events(timestamptz) FROM PUBLIC',
        schema_name
    );
END
$migration$;

-- These grants silence the default PUBLIC execute privilege that a new
-- function otherwise carries. The runtime role is granted EXECUTE by the
-- minimal-privileges script after the owner applies the migration.
REVOKE ALL ON TABLE audit_archive_segments FROM PUBLIC;
REVOKE ALL ON TABLE audit_archive_event_deliveries FROM PUBLIC;
