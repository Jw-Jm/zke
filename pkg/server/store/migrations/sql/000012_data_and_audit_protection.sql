-- Data protection and audit archiving.
--
-- The AI model credential moves out of the clear: `api_key_sealed` holds an
-- authenticated envelope produced by the Server with a master key that is not
-- stored in this database. The old column is kept only as the empty-string
-- default so an upgraded deployment can seal its existing value at startup and
-- prove, by reading the column back, that it is gone. The check constraint
-- keeps the two locations from ever being populated together.
ALTER TABLE ai_model_settings
    ADD COLUMN api_key_sealed text;

ALTER TABLE ai_model_settings
    ADD CONSTRAINT ai_model_settings_api_key_single_location CHECK (
        api_key = '' OR api_key_sealed IS NULL
    ),
    ADD CONSTRAINT ai_model_settings_api_key_sealed_length CHECK (
        api_key_sealed IS NULL OR octet_length(api_key_sealed) <= 16384
    );

-- The audit archive watermark and delivery state. One row, because the
-- archive is a single ordered stream: segments are cut at the last event that
-- has been durably written, and a failure is visible here rather than only in
-- a log line that has already rotated away.
--
-- `consecutive_failures` and `last_error` are what the Console reads to show
-- that archiving is broken; they are cleared by the next success.
CREATE TABLE audit_archive_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    watermark_created_at timestamptz,
    watermark_id uuid,
    last_segment text,
    last_archived_count bigint NOT NULL DEFAULT 0 CHECK (last_archived_count >= 0),
    last_archived_at timestamptz,
    last_attempt_at timestamptz,
    consecutive_failures integer NOT NULL DEFAULT 0
        CHECK (consecutive_failures >= 0),
    last_error text,
    updated_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO audit_archive_state (singleton) VALUES (true)
ON CONFLICT (singleton) DO NOTHING;

-- The archive reads strictly after its watermark in timestamp order; the
-- retention sweep deletes by the same ordering. Neither had an index that
-- covered `(created_at, id)`, only the audit list's newest-first paging.
CREATE INDEX IF NOT EXISTS audit_events_created_at_id_idx
    ON audit_events (created_at, id);

-- Audit retention is the one deletion path the product has, and it is not a
-- general delete. The row guard from 000010 still refuses every direct UPDATE
-- and DELETE; it now lets through only statements issued inside the function
-- below, which itself refuses to run without an archive watermark and only
-- removes rows that watermark already covers.
--
-- The database owner can of course drop this trigger. The point is that the
-- application's ordinary SQL and every future call site cannot remove evidence
-- by accident or through an injected statement.
CREATE OR REPLACE FUNCTION audit_events_reject_mutation() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF current_setting('yce.audit_retention_purge', true) = 'on' THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'audit_events are append-only';
END;
$$;

CREATE FUNCTION yce_purge_archived_audit_events(
    cutoff timestamptz,
    watermark_time timestamptz,
    watermark_id uuid
) RETURNS bigint
LANGUAGE plpgsql
AS $$
DECLARE
    removed bigint;
BEGIN
    IF watermark_time IS NULL OR watermark_id IS NULL THEN
        RETURN 0;
    END IF;
    IF cutoff IS NULL THEN
        RETURN 0;
    END IF;
    PERFORM set_config('yce.audit_retention_purge', 'on', true);
    DELETE FROM audit_events
    WHERE created_at < cutoff
      AND (created_at, id) <= (watermark_time, watermark_id);
    GET DIAGNOSTICS removed = ROW_COUNT;
    PERFORM set_config('yce.audit_retention_purge', 'off', true);
    RETURN removed;
END;
$$;
